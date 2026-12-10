package engine

// 审批观察点带逐项入参原文回归：OnPermissionRequest 看到的 Args 与 Req.Items
// 同序同长——第 i 项是发起 Items[i] 这次审批的工具调用的入参原文（与 Pre
// 钩子 ToolHookCall.Args 是同一份：都来自工具节点给本次调用的实参）。上游
// PermissionRequest 钩子的 stdin 必带 toolInput（hook-flow.ts:74
// `toolInput: input`；docs/hooks-runtime-contract.md:141），应用侧据 Args 填
// tool_input。入参原文只走观察点这个内存载荷，不进事件面（事件面只出
// plan[].summary 摘要）。观察点本身——路由裁决后、发卡前、只观察——不变。
// 设计真源 findings/2026-12-10-permission-args-design.md。

import (
	"context"
	"encoding/json"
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
	"github.com/jumeng/einox/tools"
)

// approvalArgsIn 带可见入参的写工具参数。Note 用来区分「原文」与「摘要」：
// 事件面的摘要里字符串值截 40 字符，原文第 40 字符之后的内容摘要里没有。
type approvalArgsIn struct {
	Path string `json:"path"`
	N    int    `json:"n,omitempty"`
	Note string `json:"note,omitempty"`
}

// argsWriteTool 带可见入参的计数写工具（进审批名单用；挂起期不得被执行）。
func argsWriteTool(t *testing.T, name string, calls *int32) contract.Tool {
	t.Helper()
	wt, err := tools.InferTool(name, "写桩", func(context.Context, approvalArgsIn) (map[string]any, error) {
		atomic.AddInt32(calls, 1)
		return map[string]any{"ok": true}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return wt
}

// approvalArgsCapture 观察点看到的逐次载荷。断言要用回调返回之后的值：
// Args 逐项拷字节留证（不依赖引擎之后还持有什么）。
type approvalArgsCapture struct {
	mu   sync.Mutex
	seen []PermissionRequestEvent
}

func (ac *approvalArgsCapture) lifecycle() *LifecycleHooksConfig {
	return &LifecycleHooksConfig{OnPermissionRequest: func(ev PermissionRequestEvent) {
		cp := PermissionRequestEvent{Req: ev.Req}
		for _, raw := range ev.Args {
			cp.Args = append(cp.Args, append(json.RawMessage(nil), raw...))
		}
		ac.mu.Lock()
		defer ac.mu.Unlock()
		ac.seen = append(ac.seen, cp)
	}}
}

func (ac *approvalArgsCapture) snapshot() []PermissionRequestEvent {
	ac.mu.Lock()
	defer ac.mu.Unlock()
	return append([]PermissionRequestEvent(nil), ac.seen...)
}

// preArgsTrace Pre 钩子见到的「调用 id → 实参原文」（并行调用下回调在不同
// goroutine 触发——锁内读写，同 callIDTrace 纪律）。
type preArgsTrace struct {
	mu   sync.Mutex
	args map[string]string
}

func (p *preArgsTrace) hooks() *ToolHooks {
	return &ToolHooks{Pre: func(c ToolHookCall) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.args == nil {
			p.args = map[string]string{}
		}
		p.args[c.CallID] = string(c.Args)
		return nil
	}}
}

func (p *preArgsTrace) argsOf(callID string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.args[callID]
}

// rawArgsAt ev.Args[i] 的字符串形态（越界 = 占位符：断言信息里看得出「缺项」，
// 与「入参为空」区分开）。
func rawArgsAt(ev PermissionRequestEvent, i int) string {
	if i < 0 || i >= len(ev.Args) {
		return "<缺项>"
	}
	return string(ev.Args[i])
}

// approvalArgsRun 跑到审批挂起，返回观察点看到的那一次载荷（夹具自检：恰观察
// 一次、聚合一卡 items 项、挂起期写工具没执行）。
func approvalArgsRun(t *testing.T, m *Manager, s *session.Session, prompt string, ac *approvalArgsCapture, items int) PermissionRequestEvent {
	t.Helper()
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, prompt, nil, func(session.Event) {})
	t.Cleanup(func() { stopApprovalTimer(s.SID) })
	seen := ac.snapshot()
	if len(seen) != 1 {
		t.Fatalf("夹具自检：一次挂起应观察一次，实得 %d 次", len(seen))
	}
	if st := s.StateOf(); st != session.StatePendingApproval {
		t.Fatalf("夹具自检：应挂起审批，实得 %s", st)
	}
	if len(seen[0].Req.Items) != items {
		t.Fatalf("夹具自检：应聚合一卡 %d 项，实得 %+v", items, seen[0].Req)
	}
	return seen[0]
}

// TestApprovalArgsSingleCard ① 单卡：观察点带一项，是这次调用的入参原文
// （模型给的实参逐字——不是摘要，也不是重新序列化的）。
func TestApprovalArgsSingleCard(t *testing.T) {
	var calls int32
	wt := argsWriteTool(t, "write_tool", &calls)
	ac := &approvalArgsCapture{}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.LifecycleHooks = ac.lifecycle()
		o.NewModel = factoryOf(hooksTurnModel(tcOf("c1", "write_tool", `{"path":"a.txt","n":1}`)))
	})
	s := m.Registry().Create("张三", "写", "manual", contract.UserPrefs{Model: "p/m"})
	ev := approvalArgsRun(t, m, s, "写一个", ac, 1)
	if len(ev.Args) != 1 {
		t.Fatalf("Args 应与 Items 同长（各一项）：Args %d 项", len(ev.Args))
	}
	if got := rawArgsAt(ev, 0); got != `{"path":"a.txt","n":1}` {
		t.Fatalf("Args[0] 应是这次调用的入参原文，实得 %q", got)
	}
	if ev.Req.Items[0].CallID != "c1" {
		t.Fatalf("夹具自检：审批项应带调用 id c1，实得 %+v", ev.Req.Items[0])
	}
	if n := atomic.LoadInt32(&calls); n != 0 {
		t.Fatalf("挂起期不得执行写工具，实得 %d 次", n)
	}
}

// TestApprovalArgsMergedCardPairs ② 合并卡：Args 与 Items 同序配对——第 i 项
// 就是 Items[i] 那次调用的入参原文（两个调用入参形态不同，错位即红）；且与
// Pre 钩子看到的实参是同一份（审批面与钩子面同源于工具节点给本次调用的
// 实参——应用侧把两处填进用户钩子 stdin 时必须是同一个值）。项序本身不进
// 断言（同 TestApprovalCallIDMergedCard）：钉的是「同下标配对」。
func TestApprovalArgsMergedCardPairs(t *testing.T) {
	var callsA, callsB int32
	wa := argsWriteTool(t, "write_a", &callsA)
	wb := argsWriteTool(t, "write_b", &callsB)
	const argsA, argsB = `{"path":"a.txt","n":1}`, `{"path":"b.txt"}`
	want := map[string]string{"ca": argsA, "cb": argsB}
	tr := &preArgsTrace{}
	ac := &approvalArgsCapture{}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wa, wb} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_a": true, "write_b": true}}
		o.Hooks = tr.hooks()
		o.LifecycleHooks = ac.lifecycle()
		o.NewModel = factoryOf(hooksTurnModel(tcOf("ca", "write_a", argsA), tcOf("cb", "write_b", argsB)))
	})
	s := m.Registry().Create("张三", "双写", "manual", contract.UserPrefs{Model: "p/m"})
	ev := approvalArgsRun(t, m, s, "写两个", ac, 2)
	if len(ev.Args) != len(ev.Req.Items) {
		t.Fatalf("Args 应与 Items 同长：Items %d 项 / Args %d 项", len(ev.Req.Items), len(ev.Args))
	}
	for i, it := range ev.Req.Items {
		if want[it.CallID] == "" {
			t.Fatalf("夹具自检：第 %d 项应带模型给的调用 id（ca / cb），实得 %q", i, it.CallID)
		}
		got := rawArgsAt(ev, i)
		if got != want[it.CallID] || got != tr.argsOf(it.CallID) {
			t.Fatalf("第 %d 项（%s，调用 %s）的入参应 = 模型给的 %q = Pre 钩子看到的 %q，实得 %q",
				i, it.Tool, it.CallID, want[it.CallID], tr.argsOf(it.CallID), got)
		}
	}
	if rawArgsAt(ev, 0) == rawArgsAt(ev, 1) {
		t.Fatalf("两个调用入参互不相同，两项原文不得相同：%q", rawArgsAt(ev, 0))
	}
	if a, b := atomic.LoadInt32(&callsA), atomic.LoadInt32(&callsB); a != 0 || b != 0 {
		t.Fatalf("挂起期不得执行写工具，实得 a=%d b=%d", a, b)
	}
}

// TestApprovalArgsNotInEventPayload ③ 入参原文不进事件载荷：观察点拿得到
// 原文，随后发出的 approval_request 事件载荷里没有 args 键、不含原文——
// 事件面只出 plan[].summary 的摘要。标记放在 note 的第 120 个字符之后：摘要
// 里字符串值截 40 字符，标记不可能经摘要漏进载荷。
func TestApprovalArgsNotInEventPayload(t *testing.T) {
	const marker = "RAW-ARGS-MUST-STAY-OFF-THE-EVENT-STREAM"
	args := `{"path":"secret.txt","note":"` + strings.Repeat("x", 120) + marker + `"}`
	var calls int32
	wt := argsWriteTool(t, "write_tool", &calls)
	ac := &approvalArgsCapture{}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.LifecycleHooks = ac.lifecycle()
		o.NewModel = factoryOf(hooksTurnModel(tcOf("c1", "write_tool", args)))
	})
	s := m.Registry().Create("张三", "写", "manual", contract.UserPrefs{Model: "p/m"})
	var payload []byte
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "写一个", nil, func(ev session.Event) {
		if ev.Event == contract.EvApprovalRequest {
			payload, _ = json.Marshal(ev.Data)
		}
	})
	t.Cleanup(func() { stopApprovalTimer(s.SID) })
	seen := ac.snapshot()
	if len(seen) != 1 || !strings.Contains(rawArgsAt(seen[0], 0), marker) {
		t.Fatalf("夹具自检：观察点应拿得到入参原文，实得观察 %d 次、Args[0] %q", len(seen), rawArgsAt(seen[0], 0))
	}
	if len(payload) == 0 {
		t.Fatal("夹具自检：应发出一条 approval_request 事件")
	}
	var doc map[string]json.RawMessage
	var items []map[string]json.RawMessage
	if err := json.Unmarshal(payload, &doc); err != nil {
		t.Fatalf("事件载荷应是合法 JSON：%v（%s）", err, payload)
	}
	_ = json.Unmarshal(doc["items"], &items)
	if _, ok := doc["args"]; ok {
		t.Fatalf("事件载荷不得带 args 键：%s", payload)
	}
	for i, it := range items {
		if _, ok := it["args"]; ok {
			t.Fatalf("事件载荷第 %d 项不得带 args 键：%s", i, payload)
		}
	}
	if strings.Contains(string(payload), marker) {
		t.Fatalf("事件载荷不得含入参原文：%s", payload)
	}
	// 事件面照旧出摘要（路径在摘要里；原文才有的长 note 不在）
	var plan []contract.PlanItem
	_ = json.Unmarshal(doc["plan"], &plan)
	if len(plan) == 0 || !strings.Contains(plan[0].Summary, "secret.txt") {
		t.Fatalf("事件面应照旧带 plan[].summary 摘要：%s", payload)
	}
}

// TestApprovalArgsSubagentFace ④ 子代理面里挂起的调用（子面跑 auto 档、按名
// 的写审批不生效，只有参数级强制审批会挂起，同步路径走父审批链）：带的是
// 子那次调用的入参，不是父的 spawn 调用的入参——这种中断的地址上有两个
// 工具段，卡取自子那一段。
func TestApprovalArgsSubagentFace(t *testing.T) {
	var writes int32
	wt := argsWriteTool(t, "write_tool", &writes)
	const spawnArgs = `{"task":"替我写","tools":"write_tool","expect":"写完"}`
	const childArgs = `{"path":"child.txt","n":7}`
	parent := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{tcOf("p-spawn", "spawn", spawnArgs)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
	sub := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{tcOf("sub-w1", "write_tool", childArgs)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "子完成"})
	}}
	n := 0 // 构造序：主模型 → spawn 子代理
	ac := &approvalArgsCapture{}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{
			WriteTools: map[string]bool{"write_tool": true},
			ArgsForce:  map[string]func(args string) bool{"write_tool": func(string) bool { return true }},
		}
		o.SubAgents = &SubAgentsConfig{Tools: []string{"write_tool"}}
		o.LifecycleHooks = ac.lifecycle()
		o.NewModel = func(context.Context, llm.ProviderSpec, llm.ModelSpec, string) (model.BaseModel[*schema.Message], error) {
			n++
			if n == 2 {
				return sub, nil
			}
			return parent, nil
		}
	})
	s := m.Registry().Create("张三", "派子写", "auto", contract.UserPrefs{Model: "p/m"})
	ev := approvalArgsRun(t, m, s, "替我写", ac, 1)
	if len(ev.Req.Items) != 1 || ev.Req.Items[0].CallID != "sub-w1" {
		t.Fatalf("夹具自检：子面的强制审批应挂起一卡一项、带子那次调用的 id sub-w1，实得 %+v", ev.Req)
	}
	if got := rawArgsAt(ev, 0); got != childArgs {
		t.Fatalf("Args[0] 应是子那次调用的入参 %q（不是父的 spawn 调用 %q），实得 %q", childArgs, spawnArgs, got)
	}
	if n := atomic.LoadInt32(&writes); n != 0 {
		t.Fatalf("挂起期不得执行写工具，实得 %d 次", n)
	}
}

// TestApprovalArgsObserveBeforeCard ⑤ 观察点次序不变：仍在发卡之前（路由
// 裁决后 → 观察 → 发卡 → 挂起），且到观察点时逐项入参已经齐——不是发卡后
// 才补。
func TestApprovalArgsObserveBeforeCard(t *testing.T) {
	var callsA, callsB int32
	wa := argsWriteTool(t, "write_a", &callsA)
	wb := argsWriteTool(t, "write_b", &callsB)
	var order []string // 观察点与发卡同在泵 goroutine 里先后发生（同 TestLifecyclePermissionRequestObserve）
	var got PermissionRequestEvent
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wa, wb} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_a": true, "write_b": true}}
		o.LifecycleHooks = &LifecycleHooksConfig{OnPermissionRequest: func(ev PermissionRequestEvent) {
			order = append(order, "hook")
			got = ev
		}}
		o.NewModel = factoryOf(hooksTurnModel(tcOf("ca", "write_a", `{"path":"a.txt"}`), tcOf("cb", "write_b", `{"path":"b.txt"}`)))
	})
	s := m.Registry().Create("张三", "双写", "manual", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "写两个", nil, func(ev session.Event) {
		if ev.Event == contract.EvApprovalRequest {
			order = append(order, "approval_request")
		}
	})
	t.Cleanup(func() { stopApprovalTimer(s.SID) })
	if strings.Join(order, ",") != "hook,approval_request" {
		t.Fatalf("观察点应在发卡之前：%v", order)
	}
	if len(got.Req.Items) != 2 || len(got.Args) != len(got.Req.Items) {
		t.Fatalf("到观察点时逐项入参应已齐全：Items %d 项 / Args %d 项", len(got.Req.Items), len(got.Args))
	}
	if st := s.StateOf(); st != session.StatePendingApproval {
		t.Fatalf("观察钩子不得改变挂起：state=%s", st)
	}
}
