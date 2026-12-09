package engine

// 审批请求带调用 id 回归：ApprovalReq / ApprovalItem 的 CallID = 发起该审批的
// 那次工具调用的 tool call id（PermissionRequest 钩子 tool_use_id 的数据源；
// 上游 hook-flow.ts 的 PermissionRequest 同样带 toolCallId: toolCall.id）。
// 数据源 = 中断地址段（engine/timers.go 的 approvalCardsOf）；审批面本身——
// 卡怎么弹、决议怎么领、续流怎么走——不变。设计真源
// findings/2026-12-10-tool-call-id-design.md。

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/hitl"
	"github.com/jumeng/einox/llm"
	"github.com/jumeng/einox/session"
)

// approvalCapture 审批请求的两个出口：D10 观察点（OnPermissionRequest）与
// EvApprovalRequest 事件载荷。
type approvalCapture struct {
	mu       sync.Mutex
	observed []contract.ApprovalReq
	cards    []contract.ApprovalReq
}

func (ac *approvalCapture) lifecycle() *LifecycleHooksConfig {
	return &LifecycleHooksConfig{OnPermissionRequest: func(ev PermissionRequestEvent) {
		ac.mu.Lock()
		defer ac.mu.Unlock()
		ac.observed = append(ac.observed, ev.Req)
	}}
}

func (ac *approvalCapture) emit(ev session.Event) {
	if ev.Event != contract.EvApprovalRequest {
		return
	}
	if req, ok := ev.Data.(contract.ApprovalReq); ok {
		ac.mu.Lock()
		defer ac.mu.Unlock()
		ac.cards = append(ac.cards, req)
	}
}

func (ac *approvalCapture) snapshot() (observed, cards []contract.ApprovalReq) {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	return append([]contract.ApprovalReq(nil), ac.observed...), append([]contract.ApprovalReq(nil), ac.cards...)
}

// itemCallIDs 审批卡的「工具名 → 调用 id」（项序不进断言：并行调用的项序
// 不该成为契约）。
func itemCallIDs(req *contract.ApprovalReq) map[string]string {
	out := make(map[string]string, len(req.Items))
	for _, it := range req.Items {
		out[it.Tool] = it.CallID
	}
	return out
}

// TestApprovalCallIDSingleCard ① 单卡：观察点与事件载荷都带模型给的调用 id
// （顶层与首项同值）；事件载荷的 JSON 带 call_id。
func TestApprovalCallIDSingleCard(t *testing.T) {
	var calls int32
	wt := gateWriteTool(t, "write_tool", &calls)
	ac := &approvalCapture{}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.LifecycleHooks = ac.lifecycle()
		o.NewModel = factoryOf(hooksTurnModel(tcOf("c1", "write_tool", `{}`)))
	})
	s := m.Registry().Create("张三", "写", "manual", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "写一个", nil, ac.emit)
	t.Cleanup(func() { stopApprovalTimer(s.SID) })
	observed, cards := ac.snapshot()
	if len(cards) != 1 || len(observed) != 1 {
		t.Fatalf("夹具自检：应恰发一次审批请求（观察点 %d 次、事件 %d 次）", len(observed), len(cards))
	}
	req := cards[0]
	if req.CallID != "c1" {
		t.Fatalf("单卡的调用 id 应 = 模型给的 c1，实得 %q", req.CallID)
	}
	if len(req.Items) != 1 || req.Items[0].CallID != "c1" {
		t.Fatalf("首项的调用 id 应 = 模型给的 c1，实得 %+v", req.Items)
	}
	if !reflect.DeepEqual(observed[0], req) {
		t.Fatalf("观察点看到的应就是随后发出的那一份，实得观察 %+v / 事件 %+v", observed[0], req)
	}
	b, err := json.Marshal(req)
	if err != nil || !strings.Contains(string(b), `"call_id":"c1"`) {
		t.Fatalf("事件载荷的 JSON 应带 call_id（err=%v）：%s", err, b)
	}
}

// callIDMergedSetup 双写并发中断（合并卡两项）+ 审批请求捕获。模型给的调用
// id：write_a = ca、write_b = cb。返回挂起卡与两工具的执行计数。
func callIDMergedSetup(t *testing.T, emit func(session.Event), mut func(*Options)) (*Manager, *session.Session, *contract.ApprovalReq, *int32, *int32) {
	t.Helper()
	var callsA, callsB int32
	wa := gateWriteTool(t, "write_a", &callsA)
	wb := gateWriteTool(t, "write_b", &callsB)
	fm := hooksTurnModel(tcOf("ca", "write_a", `{}`), tcOf("cb", "write_b", `{}`))
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wa, wb} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_a": true, "write_b": true}}
		o.NewModel = factoryOf(fm)
		if mut != nil {
			mut(o)
		}
	})
	s := m.Registry().Create("张三", "双写", "manual", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	var card *contract.ApprovalReq
	m.Run(context.Background(), s, "写两个", nil, func(ev session.Event) {
		if emit != nil {
			emit(ev)
		}
		if ev.Event == contract.EvApprovalRequest {
			req := ev.Data.(contract.ApprovalReq)
			card = &req
		}
	})
	t.Cleanup(func() { stopApprovalTimer(s.SID) })
	if card == nil || len(card.Items) != 2 {
		t.Fatalf("夹具自检：双写并发中断应聚合一卡两项，实得 %+v", card)
	}
	return m, s, card, &callsA, &callsB
}

// TestApprovalCallIDMergedCard ② 合并卡：各项带各的调用 id，顶层 = 首项镜像。
func TestApprovalCallIDMergedCard(t *testing.T) {
	ac := &approvalCapture{}
	_, _, card, _, _ := callIDMergedSetup(t, ac.emit, func(o *Options) { o.LifecycleHooks = ac.lifecycle() })
	if got := itemCallIDs(card); !reflect.DeepEqual(got, map[string]string{"write_a": "ca", "write_b": "cb"}) {
		t.Fatalf("合并卡各项应带各的调用 id，实得 %v", got)
	}
	if card.CallID == "" || card.CallID != card.Items[0].CallID {
		t.Fatalf("顶层调用 id 应 = 首项镜像，实得顶层 %q / 首项 %q", card.CallID, card.Items[0].CallID)
	}
	observed, _ := ac.snapshot()
	if len(observed) != 1 || !reflect.DeepEqual(observed[0], *card) {
		t.Fatalf("合并卡只观察一次、载荷同事件，实得观察 %d 次 %+v", len(observed), observed)
	}
}

// TestApprovalCallIDMatchesHook ③ 与钩子面对得上：同一次调用，Pre 钩子里的
// CallID = 审批项的 CallID（两个面同源于工具节点的调用 id——应用侧把两处填
// 进 tool_use_id 时必须是同一个值）。
func TestApprovalCallIDMatchesHook(t *testing.T) {
	tr := &callIDTrace{}
	_, _, card, _, _ := callIDMergedSetup(t, nil, func(o *Options) { o.Hooks = tr.hooks() })
	hookIDs := map[string]string{}
	for _, e := range tr.all() {
		if name, id, ok := strings.Cut(e, "#"); ok && strings.HasPrefix(name, "pre:") {
			hookIDs[strings.TrimPrefix(name, "pre:")] = id
		}
	}
	for _, it := range card.Items {
		if it.CallID == "" || hookIDs[it.Tool] != it.CallID {
			t.Fatalf("%s：审批项的调用 id（%q）应 = Pre 钩子里的（%q）", it.Tool, it.CallID, hookIDs[it.Tool])
		}
	}
}

// TestApprovalCallIDOldPayloadCompat ④ 旧载荷兼容：不带 call_id 的审批载荷
// 反序列化不报错、值为空；空值序列化时省略 call_id（旧事件流形态不变）。
func TestApprovalCallIDOldPayloadCompat(t *testing.T) {
	const old = `{"approval_id":"a1","tool":"write_tool","plan":[{"action":"写","summary":"s","count":1}],` +
		`"timeout_at":"2026-12-10T00:00:00Z","items":[{"item_id":"i1","tool":"write_tool","plan":[]}]}`
	var req contract.ApprovalReq
	if err := json.Unmarshal([]byte(old), &req); err != nil {
		t.Fatalf("旧载荷反序列化不应报错：%v", err)
	}
	if req.CallID != "" || req.ApprovalID != "a1" || len(req.Items) != 1 || req.Items[0].CallID != "" {
		t.Fatalf("旧载荷的调用 id 应为空、其余照旧，实得 %+v", req)
	}
	b, err := json.Marshal(req)
	if err != nil || strings.Contains(string(b), "call_id") {
		t.Fatalf("空值应省略 call_id（err=%v）：%s", err, b)
	}
}

// TestApprovalCallIDDecisionsUnchanged ⑤ 决议与续流不受影响（合并卡：批一拒一 /
// 全批 / 全拒）——各项决议仍按 ItemID 领、各归各的调用。
func TestApprovalCallIDDecisionsUnchanged(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		approveA, approveB       bool
		wantA, wantB, wantDenied int32
	}{
		{"批一拒一", true, false, 1, 0, 1},
		{"全批", true, true, 1, 1, 0},
		{"全拒", false, false, 0, 0, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m, s, card, callsA, callsB := callIDMergedSetup(t, nil, nil)
			for _, it := range card.Items {
				if it.CallID == "" {
					t.Fatalf("夹具自检：%s 的审批项应带调用 id", it.Tool)
				}
				approve := tc.approveA
				if it.Tool == "write_b" {
					approve = tc.approveB
				}
				s.SetDecisionFor(it.ItemID, contract.ApprovalDecision{Approve: approve})
			}
			m.Resume(context.Background(), s, func(session.Event) {})
			waitTitleFlight(t, s)
			if s.StateOf() != session.StateEnded {
				t.Fatalf("续流后应正常收口，终态 %s", s.StateOf())
			}
			if atomic.LoadInt32(callsA) != tc.wantA || atomic.LoadInt32(callsB) != tc.wantB {
				t.Fatalf("决议应按项各归各的，期望 a=%d b=%d，实得 a=%d b=%d",
					tc.wantA, tc.wantB, *callsA, *callsB)
			}
			var denied int32
			for _, msg := range s.CloneHistory() {
				if msg.Role == schema.Tool && strings.Contains(msg.Content, "disapproved") {
					denied++
				}
			}
			if denied != tc.wantDenied {
				t.Fatalf("拒绝信封应入史 %d 条，实得 %d", tc.wantDenied, denied)
			}
		})
	}
}

// TestApprovalCallIDSubagentFace ⑥ 子代理面里挂起的调用（子面跑 auto 档、按名
// 的写审批不生效，只有参数级强制审批会挂起，同步路径走父审批链）：带的是子
// 那次调用的 id，不是父的 spawn 调用 id——这种中断的地址上有两个工具段
// （父的 spawn + 子的那次），取最后一个才对。
func TestApprovalCallIDSubagentFace(t *testing.T) {
	var writes int32
	wt := gateWriteTool(t, "write_tool", &writes)
	parent := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("p-spawn", "spawn", `{"task":"替我写","tools":"write_tool","expect":"写完"}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
	sub := &subCallOnceModel{id: "sub-w1", call: "write_tool"}
	n := 0 // 构造序：主模型 → spawn 子代理
	ac := &approvalCapture{}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{
			WriteTools: map[string]bool{"write_tool": true},
			ArgsForce:  map[string]func(args string) bool{"write_tool": func(string) bool { return true }},
		}
		o.SubAgents = &SubAgentsConfig{Tools: []string{"write_tool"}}
		o.NewModel = func(context.Context, llm.ProviderSpec, llm.ModelSpec, string) (model.BaseModel[*schema.Message], error) {
			n++
			if n == 2 {
				return sub, nil
			}
			return parent, nil
		}
	})
	s := m.Registry().Create("张三", "派子写", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	var card *contract.ApprovalReq
	m.Run(context.Background(), s, "替我写", nil, func(ev session.Event) {
		ac.emit(ev)
		if ev.Event == contract.EvApprovalRequest {
			req := ev.Data.(contract.ApprovalReq)
			card = &req
		}
	})
	t.Cleanup(func() { stopApprovalTimer(s.SID) })
	if card == nil || len(card.Items) != 1 {
		t.Fatalf("夹具自检：子面的强制审批应挂起一卡一项，实得 %+v", card)
	}
	if card.CallID != "sub-w1" || card.Items[0].CallID != "sub-w1" {
		t.Fatalf("审批项应带子那次调用的 id sub-w1（不是父的 spawn 调用 p-spawn），实得顶层 %q / 项 %+v", card.CallID, card.Items[0])
	}
	if atomic.LoadInt32(&writes) != 0 {
		t.Fatalf("挂起期不得执行写工具，实得 %d", writes)
	}
}
