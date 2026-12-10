package engine

// ToolHooks × 上下文回喂回归：ToolHookCall.AddContext 回喂的文本在本轮下一次
// 模型调用前作为一条 user 消息注入（这批工具结果之后），经轮内消息序列入史
// ——史序 = 模型所见。对位上游：工具 Hook 的 additionalContext 不进 tool
// result，作为这批 tool result 之后的 tool_hook_context 附件，随历史持久化、
// resume 后位置不变（hooks-runtime-contract.md:205-211）。设计真源
// findings/2026-12-10-tool-hook-context-design.md。

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/hitl"
	"github.com/jumeng/einox/internal/tstore"
	"github.com/jumeng/einox/llm"
	"github.com/jumeng/einox/session"
)

// hookCtxPrefix 回喂文本的公共前缀（断言按它认消息；引擎原样透传——不加框、
// 不改写、不去重）。
const hookCtxPrefix = "HOOKCTX:"

// hookCtxFeed 回喂钩子集：Pre / Post 各按开关回喂「<面>:<调用 id>」，preErr =
// Pre 的返回值（Pre 拒绝场景），onPre / onPost = 用例附加动作（存回喂口 /
// 取消运行 / 晚到回喂）；nilAt 记钩子载荷上回喂口为 nil 的面与次数，feeds
// 记实际回喂的「面:调用 id」。并行调用下回调在不同 goroutine 触发——一律
// 锁内读写。
type hookCtxFeed struct {
	mu     sync.Mutex
	pre    bool
	post   bool
	preErr error
	onPre  func(c ToolHookCall)
	onPost func(c ToolHookCall)
	nilAt  map[string]int
	feeds  []string
}

func (h *hookCtxFeed) toolHooks() *ToolHooks {
	return &ToolHooks{
		Pre: func(c ToolHookCall) error {
			h.note("pre", c)
			return h.preErr
		},
		Post: func(c ToolHookCall, _ ToolHookResult) {
			h.note("post", c)
		},
	}
}

// note 一次钩子触发的公共动作：回喂口为 nil 只记账（子代理面 / 拓扑装配 /
// 手工 Invoke 的判据）；否则先回喂再跑用例附加动作——附加动作里的取消运行、
// 存回喂口都发生在回喂之后。
func (h *hookCtxFeed) note(face string, c ToolHookCall) {
	if c.AddContext == nil {
		h.mu.Lock()
		if h.nilAt == nil {
			h.nilAt = map[string]int{}
		}
		h.nilAt[face]++
		h.mu.Unlock()
		return
	}
	if face == "pre" && h.pre || face == "post" && h.post {
		h.mu.Lock()
		h.feeds = append(h.feeds, face+":"+c.CallID)
		h.mu.Unlock()
		c.AddContext(hookCtxPrefix + face + ":" + c.CallID)
	}
	if on := h.onPre; face == "pre" && on != nil {
		on(c)
	}
	if on := h.onPost; face == "post" && on != nil {
		on(c)
	}
}

func (h *hookCtxFeed) feedsOf() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.feeds...)
}

func (h *hookCtxFeed) nilAtOf() map[string]int {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]int, len(h.nilAt))
	for k, v := range h.nilAt {
		out[k] = v
	}
	return out
}

// hookCtxTool 回喂测试的探针工具（可配执行体：慢工具 / 回调存下的回喂口 /
// 执行期排队补充）。
type hookCtxTool struct {
	name string
	run  func(ctx context.Context)
}

func (t *hookCtxTool) Info() *contract.ToolInfo {
	return &contract.ToolInfo{Name: t.name, Desc: "探针", Behavior: contract.BehaviorRead}
}

func (t *hookCtxTool) Invoke(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	if t.run != nil {
		t.run(ctx)
	}
	return json.RawMessage(`{"ok":true,"v":"ran"}`), nil
}

// hookCtxTurnModel 剧本模型：前 len(batches) 次调用各发一批工具调用，其后每次
// 都以纯文本收口（跨 Run / Resume / 门回灌 / 超窗重装配共用一个计数）。
func hookCtxTurnModel(batches ...[]schema.ToolCall) *scriptedModel {
	return &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n <= len(batches) {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: batches[n-1]})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
}

// hookShape 消息序列的紧凑形状（断言用）：S=系统指令、U=用户消息、U:HOOKCTX=
// 回喂的上下文消息、A=assistant（带 tool_calls 时列调用 id）、T:<id>=工具
// 结果。用户消息不记正文（提示词 / 任务锚 / 回灌反馈的文案不属本测试面）。
func hookShape(msgs []*schema.Message) []string {
	out := make([]string, 0, len(msgs))
	for _, m := range msgs {
		switch m.Role {
		case schema.System:
			out = append(out, "S")
		case schema.User:
			if strings.HasPrefix(m.Content, hookCtxPrefix) {
				out = append(out, "U:HOOKCTX")
			} else {
				out = append(out, "U")
			}
		case schema.Assistant:
			if len(m.ToolCalls) == 0 {
				out = append(out, "A")
				continue
			}
			ids := make([]string, 0, len(m.ToolCalls))
			for _, tc := range m.ToolCalls {
				ids = append(ids, tc.ID)
			}
			out = append(out, "A["+strings.Join(ids, ",")+"]")
		case schema.Tool:
			out = append(out, "T:"+m.ToolCallID)
		default:
			out = append(out, "?"+string(m.Role))
		}
	}
	return out
}

// hookCtxMsgs 序列里的回喂上下文消息（按前缀认）。
func hookCtxMsgs(msgs []*schema.Message) []*schema.Message {
	var out []*schema.Message
	for _, m := range msgs {
		if m != nil && m.Role == schema.User && strings.HasPrefix(m.Content, hookCtxPrefix) {
			out = append(out, m)
		}
	}
	return out
}

func hookCtxTexts(msgs []*schema.Message) []string {
	var out []string
	for _, m := range hookCtxMsgs(msgs) {
		out = append(out, m.Content)
	}
	return out
}

func assertShape(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s 的消息形状应为 %v，实得 %v", what, want, got)
	}
}

func assertTexts(t *testing.T, what string, msgs []*schema.Message, want ...string) {
	t.Helper()
	if got := hookCtxTexts(msgs); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s 的上下文消息文本应为 %q，实得 %q", what, want, got)
	}
}

// countShape 形状序列里某记号的出现次数。
func countShape(shape []string, token string) int {
	n := 0
	for _, s := range shape {
		if s == token {
			n++
		}
	}
	return n
}

// TestHookContextSerialSteps ① 串行两步：每步的上下文在同轮下一次模型调用前
// 可见（紧跟那一步的工具结果）；历史 = 模型所见；次轮输入仍含。
func TestHookContextSerialSteps(t *testing.T) {
	tool := &hookCtxTool{name: "probe"}
	h := &hookCtxFeed{post: true}
	fm := hookCtxTurnModel(
		[]schema.ToolCall{tcOf("c1", "probe", `{}`)},
		[]schema.ToolCall{tcOf("c2", "probe", `{}`)},
	)
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tool} }
		o.Hooks = h.toolHooks()
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "回喂", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "问", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("应正常收口，终态 %s", s.StateOf())
	}

	ins := fm.inputsOf()
	if len(ins) != 3 {
		t.Fatalf("应 3 次模型调用（工具→工具→收口），实得 %d", len(ins))
	}
	assertShape(t, "第 2 次模型输入（同轮可见）", hookShape(ins[1]), "S", "U", "A[c1]", "T:c1", "U:HOOKCTX")
	assertShape(t, "第 3 次模型输入", hookShape(ins[2]), "S", "U", "A[c1]", "T:c1", "U:HOOKCTX", "A[c2]", "T:c2", "U:HOOKCTX")
	assertShape(t, "历史（= 模型所见）", hookShape(s.CloneHistory()), "U", "A[c1]", "T:c1", "U:HOOKCTX", "A[c2]", "T:c2", "U:HOOKCTX", "A")
	assertTexts(t, "历史", s.CloneHistory(), "HOOKCTX:post:c1", "HOOKCTX:post:c2")

	m.Run(context.Background(), s, "继续", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	ins = fm.inputsOf()
	if len(ins) != 4 {
		t.Fatalf("次轮应有第 4 次模型调用，实得 %d", len(ins))
	}
	assertShape(t, "次轮模型输入（仍含）", hookShape(ins[3]), "S", "U", "A[c1]", "T:c1", "U:HOOKCTX", "A[c2]", "T:c2", "U:HOOKCTX", "A", "U")
}

// TestHookContextParallelBatch ② 并行两调用（一快一慢）：合成一条 user 消息；
// 消息内的序 = assistant 消息里的调用序（同一调用 Pre 在前、Post 在后），与
// 工具结果到达泵的次序无关；消息落在两条工具结果之后。
func TestHookContextParallelBatch(t *testing.T) {
	fastDone := make(chan struct{})
	var once sync.Once
	fast := &hookCtxTool{name: "fast", run: func(context.Context) { once.Do(func() { close(fastDone) }) }}
	slow := &hookCtxTool{name: "slow", run: func(context.Context) {
		<-fastDone
		time.Sleep(30 * time.Millisecond)
	}}
	h := &hookCtxFeed{pre: true, post: true}
	fm := hookCtxTurnModel([]schema.ToolCall{tcOf("c1", "slow", `{}`), tcOf("c2", "fast", `{}`)})
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{slow, fast} }
		o.Hooks = h.toolHooks()
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "并行", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	var arrival []string // 工具结果到达泵的次序（记录用——快慢只拉开完成序，到达序由 eino 的 goroutine 调度定）
	m.Run(context.Background(), s, "问", nil, func(ev session.Event) {
		if ev.Event == contract.EvToolResult {
			arrival = append(arrival, ev.Data.(contract.ToolResult).CallID)
		}
	})
	waitTitleFlight(t, s)
	t.Logf("工具结果到达序 %v（调用序 [c1 c2]）", arrival)

	ins := fm.inputsOf()
	if len(ins) != 2 {
		t.Fatalf("应 2 次模型调用，实得 %d", len(ins))
	}
	shape := hookShape(ins[1])
	if len(shape) != 6 || shape[2] != "A[c1,c2]" || shape[5] != "U:HOOKCTX" {
		t.Fatalf("并行批：两条工具结果之后应恰合成一条上下文消息，实得 %v", shape)
	}
	gotTools := []string{shape[3], shape[4]}
	sort.Strings(gotTools)
	if !reflect.DeepEqual(gotTools, []string{"T:c1", "T:c2"}) {
		t.Fatalf("夹具自检：两条工具结果都应在输入里，实得 %v", shape)
	}
	// 消息内序 = 调用序；同一调用 Pre 在前、Post 在后
	last := ins[1][len(ins[1])-1]
	if last.Role != schema.User || last.Content != "HOOKCTX:pre:c1\n\nHOOKCTX:post:c1\n\nHOOKCTX:pre:c2\n\nHOOKCTX:post:c2" {
		t.Fatalf("上下文消息应按调用序合成一条（同一调用 Pre 在前），实得 %q", last.Content)
	}
	// 历史：同序；上下文消息在末条工具结果之后、收口 assistant 之前
	assertTexts(t, "历史", s.CloneHistory(), "HOOKCTX:pre:c1\n\nHOOKCTX:post:c1\n\nHOOKCTX:pre:c2\n\nHOOKCTX:post:c2")
	hist := hookShape(s.CloneHistory())
	if len(hist) != 6 || hist[1] != "A[c1,c2]" || hist[4] != "U:HOOKCTX" || hist[5] != "A" {
		t.Fatalf("历史的上下文消息应在两条工具结果之后、收口之前，实得 %v", hist)
	}
}

// TestHookContextApprovalResume ③ 审批挂起 → 批准 / 拒绝续流：挂起观测那次
// Post 回喂的不注入（没有后续模型调用）；续流后终局那次 Post 的在续流后的
// 首次模型调用前；史序合法（工具结果与 assistant 之间不夹 user）；次轮输入
// 里那次调用的 tool_calls 与结果都在。
func TestHookContextApprovalResume(t *testing.T) {
	for _, tc := range []struct {
		name    string
		approve bool
	}{
		{"批准续流", true},
		{"拒绝续流", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			wt := gateWriteTool(t, "write_tool", &calls)
			h := &hookCtxFeed{post: true}
			fm := hooksTurnModel(tcOf("c1", "write_tool", `{}`))
			m := newTestManager(t, func(o *Options) {
				o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
				o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
				o.Hooks = h.toolHooks()
				o.NewModel = factoryOf(fm)
			})
			s := m.Registry().Create("张三", "写", "manual", contract.UserPrefs{Model: "p/m"})
			s.SetState(session.StateRunning)
			card := runUntilApproval(t, m, s, "写一个")
			// 挂起前回喂的不入史：此时历史里没有上下文消息
			assertShape(t, "挂起时的历史", hookShape(s.CloneHistory()), "U", "A[c1]")
			for _, it := range card.Items {
				s.SetDecisionFor(it.ItemID, contract.ApprovalDecision{Approve: tc.approve})
			}
			m.Resume(context.Background(), s, func(session.Event) {})
			waitTitleFlight(t, s)
			if s.StateOf() != session.StateEnded {
				t.Fatalf("续流后应正常收口，终态 %s", s.StateOf())
			}

			ins := fm.inputsOf()
			if len(ins) != 2 {
				t.Fatalf("应 2 次模型调用，实得 %d", len(ins))
			}
			assertShape(t, "续流后的首次模型输入", hookShape(ins[1]), "S", "U", "A[c1]", "T:c1", "U:HOOKCTX")
			assertShape(t, "续流后的历史", hookShape(s.CloneHistory()), "U", "A[c1]", "T:c1", "U:HOOKCTX", "A")
			assertTexts(t, "续流后的历史", s.CloneHistory(), "HOOKCTX:post:c1")

			m.Run(context.Background(), s, "继续", nil, func(session.Event) {})
			waitTitleFlight(t, s)
			ins = fm.inputsOf()
			if len(ins) != 3 {
				t.Fatalf("次轮应有第 3 次模型调用，实得 %d", len(ins))
			}
			assertShape(t, "次轮模型输入（tool_calls 与结果都在）", hookShape(ins[2]), "S", "U", "A[c1]", "T:c1", "U:HOOKCTX", "A", "U")
		})
	}
}

// TestHookContextAfterRestart ④ 同 store 重建引擎后续流（checkpoint 重放）：
// 同 ③——续流后的首次模型调用前注入，史序合法。
func TestHookContextAfterRestart(t *testing.T) {
	var calls int32
	wt := gateWriteTool(t, "write_tool", &calls)
	h := &hookCtxFeed{post: true}
	// 剧本模型建在 mut 之外：mut 每个引擎调用一次，建在里面 = 重启后的引擎拿到
	// 计数从 1 起的新模型（同 TestHookPreOnceAfterRestart 的夹具坑）。
	fm := hooksTurnModel(tcOf("c1", "write_tool", `{}`))
	mut := func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.Hooks = h.toolHooks()
		o.NewModel = factoryOf(fm)
	}
	st := tstore.New(t.TempDir())
	m1 := newTestManagerOn(t, st, mut)
	s1 := m1.Registry().Create("张三", "写", "manual", contract.UserPrefs{Model: "p/m"})
	s1.SetState(session.StateRunning)
	card := runUntilApproval(t, m1, s1, "写一个")
	waitTitleFlight(t, s1)

	m2 := newTestManagerOn(t, st, mut)
	s2 := m2.Registry().Reattach(s1.Owner, s1.SID)
	if s2 == nil {
		t.Fatal("夹具自检：重启后应能续接挂起会话")
	}
	t.Cleanup(func() { stopApprovalTimer(s2.SID) })
	for _, it := range card.Items {
		s2.SetDecisionFor(it.ItemID, contract.ApprovalDecision{Approve: true})
	}
	m2.Resume(context.Background(), s2, func(session.Event) {})
	waitTitleFlight(t, s2)
	if s2.StateOf() != session.StateEnded {
		t.Fatalf("重启后批准续流应正常收口，终态 %s", s2.StateOf())
	}

	ins := fm.inputsOf()
	if len(ins) != 2 {
		t.Fatalf("应 2 次模型调用，实得 %d", len(ins))
	}
	assertShape(t, "重启续流后的首次模型输入", hookShape(ins[1]), "S", "U", "A[c1]", "T:c1", "U:HOOKCTX")
	assertShape(t, "重启续流后的历史", hookShape(s2.CloneHistory()), "U", "A[c1]", "T:c1", "U:HOOKCTX", "A")
}

// TestHookContextParallelSuspendDropsBefore ⑤ 挂起前并行已完成的调用：挂起前
// 回喂的（已完成调用的 Pre / Post、被挂起调用的 Pre、挂起观测那次 Post）随
// 执行体丢弃——不跨执行体、不残留、不重复；续流后只有终局那次 Post 的上下文。
func TestHookContextParallelSuspendDropsBefore(t *testing.T) {
	var reads, writes int32
	rt := gateWriteTool(t, "read_tool", &reads)
	wt := gateWriteTool(t, "write_tool", &writes)
	h := &hookCtxFeed{pre: true, post: true}
	fm := hooksTurnModel(tcOf("c-r", "read_tool", `{}`), tcOf("c-w", "write_tool", `{}`))
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{rt, wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.Hooks = h.toolHooks()
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "读写", "manual", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	card := runUntilApproval(t, m, s, "读一个写一个")
	assertShape(t, "挂起时的历史", hookShape(s.CloneHistory()), "U", "A[c-r,c-w]", "T:c-r")
	for _, it := range card.Items {
		s.SetDecisionFor(it.ItemID, contract.ApprovalDecision{Approve: true})
	}
	m.Resume(context.Background(), s, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("续流后应正常收口，终态 %s", s.StateOf())
	}

	ins := fm.inputsOf()
	if len(ins) != 2 {
		t.Fatalf("应 2 次模型调用，实得 %d", len(ins))
	}
	assertShape(t, "续流后的首次模型输入", hookShape(ins[1]), "S", "U", "A[c-r,c-w]", "T:c-r", "T:c-w", "U:HOOKCTX")
	assertShape(t, "续流后的历史", hookShape(s.CloneHistory()), "U", "A[c-r,c-w]", "T:c-r", "T:c-w", "U:HOOKCTX", "A")
	assertTexts(t, "续流后的历史", s.CloneHistory(), "HOOKCTX:post:c-w")
}

// TestHookContextOnPreDeny ⑥ Pre 拒绝：Pre 与补发 Post 的上下文都随拒绝信封
// 那一步注入。
func TestHookContextOnPreDeny(t *testing.T) {
	tool := &hookCtxTool{name: "probe"}
	h := &hookCtxFeed{pre: true, post: true, preErr: errors.New("策略拦截")}
	fm := hookCtxTurnModel([]schema.ToolCall{tcOf("c1", "probe", `{}`)})
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tool} }
		o.Hooks = h.toolHooks()
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "拒绝", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "问", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("拒绝信封回喂后应正常收口，终态 %s", s.StateOf())
	}

	ins := fm.inputsOf()
	if len(ins) != 2 {
		t.Fatalf("应 2 次模型调用，实得 %d", len(ins))
	}
	assertShape(t, "第 2 次模型输入", hookShape(ins[1]), "S", "U", "A[c1]", "T:c1", "U:HOOKCTX")
	assertTexts(t, "第 2 次模型输入", ins[1], "HOOKCTX:pre:c1\n\nHOOKCTX:post:c1")
	assertShape(t, "历史", hookShape(s.CloneHistory()), "U", "A[c1]", "T:c1", "U:HOOKCTX", "A")
}

// hookCtxSpawnFixture 父派子的装配（spawnSubFixture 同构，另回父剧本模型——
// 断言父模型输入用）：父首调派发 spawn、其后收口；子模型 = 第 2 个构造的
// 模型；子面白名单只放 read_tool。
func hookCtxSpawnFixture(t *testing.T, sub model.BaseModel[*schema.Message], mut func(*Options)) (*Manager, *session.Session, *scriptedModel, *int32) {
	t.Helper()
	var reads int32
	rt := gateWriteTool(t, "read_tool", &reads)
	parent := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("c1", "spawn", `{"task":"勘察","tools":"read_tool","expect":"文件数"}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
	n := 0
	m, _ := newReductionManager(t, 0, []contract.Tool{rt}, func(context.Context, llm.ProviderSpec, llm.ModelSpec, string) (model.BaseModel[*schema.Message], error) {
		n++
		if n == 2 {
			return sub, nil
		}
		return parent, nil
	}, func(o *Options) {
		o.SubAgents = &SubAgentsConfig{Tools: []string{"read_tool"}}
		if mut != nil {
			mut(o)
		}
	})
	s := m.Registry().Create("张三", "派子", "plan", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	return m, s, parent, &reads
}

// TestHookContextSubagentFaceNil ⑦ 子代理面（spawn）：子面的 AddContext 为 nil
// （上游子代理内不跑钩子；基座照跑观察 / 拒绝，但不回喂）；父模型输入与
// 历史都没有上下文。
func TestHookContextSubagentFaceNil(t *testing.T) {
	h := &hookCtxFeed{pre: true, post: true}
	m, s, parent, reads := hookCtxSpawnFixture(t, &subCallOnceModel{id: "sc1", call: "read_tool"}, func(o *Options) {
		o.Hooks = h.toolHooks()
	})
	m.Run(context.Background(), s, "帮我勘察", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("应正常收口，终态 %s", s.StateOf())
	}
	if atomic.LoadInt32(reads) != 1 {
		t.Fatalf("夹具自检：子面的 read_tool 应执行一次，实得 %d", *reads)
	}
	if got, want := h.nilAtOf(), map[string]int{"pre": 1, "post": 1}; !reflect.DeepEqual(got, want) {
		t.Fatalf("子面两次钩子触发的回喂口都应为 nil，实得 nil 面=%v；实际回喂 %v", got, h.feedsOf())
	}
	if got := h.feedsOf(); len(got) != 0 {
		t.Fatalf("子面不得回喂，实得 %v", got)
	}
	for i, in := range parent.inputsOf() {
		if n := len(hookCtxMsgs(in)); n != 0 {
			t.Fatalf("父模型第 %d 次输入不应有上下文，实得 %d 条", i+1, n)
		}
	}
	if n := len(hookCtxMsgs(s.CloneHistory())); n != 0 {
		t.Fatalf("历史不应有上下文，实得 %d 条", n)
	}
}

// TestHookContextTopologyNotWired 拓扑装配（supervisor / deep）不挂回喂：两个
// 面的 AddContext 都是 nil（Topology 是未用面——登记限制，不测注入；读到的
// 事实是 buildTopology 复用主配置 handler，要去掉这条限制只差放开装配判定）。
func TestHookContextTopologyNotWired(t *testing.T) {
	for _, tc := range []struct{ kind, mainTool, mainArgs string }{
		{TopologySupervisor, "transfer_to_agent", `{"agent_name":"researcher"}`},
		{TopologyDeep, "task", `{"subagent_type":"researcher","description":"勘察"}`},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			h := &hookCtxFeed{pre: true, post: true}
			s, _, evNames := runTopology(t, tc.kind, tc.mainTool, tc.mainArgs, &topologySubModel{reply: "子结论"}, func(o *Options) {
				o.Hooks = h.toolHooks()
			})
			if s.StateOf() != session.StateEnded {
				t.Fatalf("拓扑会话应正常收口，终态 %s（事件 %v）", s.StateOf(), evNames)
			}
			if got, want := h.nilAtOf(), map[string]int{"pre": 1, "post": 1}; !reflect.DeepEqual(got, want) {
				t.Fatalf("拓扑装配下钩子载荷的回喂口应为 nil，实得 nil 面=%v；实际回喂 %v", got, h.feedsOf())
			}
			if n := len(hookCtxMsgs(s.CloneHistory())); n != 0 {
				t.Fatalf("拓扑装配不应注入上下文，历史实得 %d 条", n)
			}
		})
	}
}

// TestHookContextCancelledNotInjected ⑧ 取消：回调回喂后运行被取消 → 不注入
// （任何模型输入里都没有）、不入史。
func TestHookContextCancelledNotInjected(t *testing.T) {
	tool := &hookCtxTool{name: "probe"}
	h := &hookCtxFeed{post: true}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.onPost = func(ToolHookCall) { cancel() } // 回喂之后取消运行
	fm := hookCtxTurnModel([]schema.ToolCall{tcOf("c1", "probe", `{}`)})
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tool} }
		o.Hooks = h.toolHooks()
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "取消", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(ctx, s, "问", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if got := h.feedsOf(); !reflect.DeepEqual(got, []string{"post:c1"}) {
		t.Fatalf("夹具自检：回喂应已发生一次，实得 %v", got)
	}
	for i, in := range fm.inputsOf() {
		if n := len(hookCtxMsgs(in)); n != 0 {
			t.Fatalf("取消后第 %d 次模型输入不应有上下文，实得 %d 条", i+1, n)
		}
	}
	if n := len(hookCtxMsgs(s.CloneHistory())); n != 0 {
		t.Fatalf("取消后不应入史，实得 %d 条", n)
	}
}

// TestHookContextFeedExpiresAfterCallback ⑨ 回调返回后失效：Pre 的回调里存下
// AddContext，回调返回后（工具执行期）再调 = no-op；Post 自己起的 goroutine
// 晚到（回调返回之后）= no-op——都不污染同轮后续模型调用。两步串行：第一步
// 的晚到回喂若有生效，会出现在第二步的注入里。
func TestHookContextFeedExpiresAfterCallback(t *testing.T) {
	var mu sync.Mutex
	var saved func(string)
	tool := &hookCtxTool{name: "probe", run: func(context.Context) {
		mu.Lock()
		f := saved
		mu.Unlock()
		if f != nil {
			f(hookCtxPrefix + "late-invoke") // Pre 的回调已返回
		}
	}}
	h := &hookCtxFeed{post: true}
	h.onPre = func(c ToolHookCall) {
		mu.Lock()
		saved = c.AddContext
		mu.Unlock()
	}
	h.onPost = func(c ToolHookCall) {
		f := c.AddContext
		go func() {
			time.Sleep(20 * time.Millisecond)
			f(hookCtxPrefix + "late-goroutine") // Post 的回调已返回
		}()
	}
	fm := hookCtxTurnModel(
		[]schema.ToolCall{tcOf("c1", "probe", `{}`)},
		[]schema.ToolCall{tcOf("c2", "probe", `{}`)},
	)
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tool} }
		o.Hooks = h.toolHooks()
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "失效", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "问", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("应正常收口，终态 %s", s.StateOf())
	}

	ins := fm.inputsOf()
	if len(ins) != 3 {
		t.Fatalf("应 3 次模型调用，实得 %d", len(ins))
	}
	assertTexts(t, "第 2 次模型输入", ins[1], "HOOKCTX:post:c1")
	assertTexts(t, "第 3 次模型输入", ins[2], "HOOKCTX:post:c1", "HOOKCTX:post:c2")
	assertTexts(t, "历史", s.CloneHistory(), "HOOKCTX:post:c1", "HOOKCTX:post:c2")

	// 运行结束后再调存下的回喂口：no-op，不 panic
	mu.Lock()
	saved(hookCtxPrefix + "late-after-run")
	mu.Unlock()
	assertTexts(t, "运行结束后的历史", s.CloneHistory(), "HOOKCTX:post:c1", "HOOKCTX:post:c2")
}

// TestHookContextBlankIgnored ⑩ 空值：空串 / 全空白忽略；一步内没有回喂 →
// 不多出消息。
func TestHookContextBlankIgnored(t *testing.T) {
	for _, tc := range []struct {
		name   string
		feeds  []string
		wantIn []string
		want   []string // 上下文消息文本；nil = 没有消息
	}{
		{"只回喂空与全空白", []string{"", "  \n\t", "\n"}, []string{"S", "U", "A[c1]", "T:c1"}, nil},
		{"空白与有效值混喂", []string{"", "  ", "HOOKCTX:real"}, []string{"S", "U", "A[c1]", "T:c1", "U:HOOKCTX"}, []string{"HOOKCTX:real"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := &hookCtxTool{name: "probe"}
			fm := hookCtxTurnModel([]schema.ToolCall{tcOf("c1", "probe", `{}`)})
			m := newTestManager(t, func(o *Options) {
				o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tool} }
				o.Hooks = &ToolHooks{Post: func(c ToolHookCall, _ ToolHookResult) {
					if c.AddContext == nil {
						return
					}
					for _, txt := range tc.feeds {
						c.AddContext(txt)
					}
				}}
				o.NewModel = factoryOf(fm)
			})
			s := m.Registry().Create("张三", "空值", "auto", contract.UserPrefs{Model: "p/m"})
			s.SetState(session.StateRunning)
			m.Run(context.Background(), s, "问", nil, func(session.Event) {})
			waitTitleFlight(t, s)
			if s.StateOf() != session.StateEnded {
				t.Fatalf("应正常收口，终态 %s", s.StateOf())
			}
			ins := fm.inputsOf()
			if len(ins) != 2 {
				t.Fatalf("应 2 次模型调用，实得 %d", len(ins))
			}
			assertShape(t, "第 2 次模型输入", hookShape(ins[1]), tc.wantIn...)
			assertShape(t, "历史", hookShape(s.CloneHistory()), append(append([]string{}, tc.wantIn[1:]...), "A")...)
			assertTexts(t, "历史", s.CloneHistory(), tc.want...)
		})
	}
}

// TestHookContextExtraMarks ⑪ Extra 标记：上下文消息带 hookCtxExtra（值区别于
// 生命周期事件名）与 sysExtraSource——C5 评审权威分类据此把它当 fact、不当
// 人类指令；与 SessionStart 上下文的去重判据互不串台。
func TestHookContextExtraMarks(t *testing.T) {
	tool := &hookCtxTool{name: "probe"}
	h := &hookCtxFeed{post: true}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tool} }
		o.Hooks = h.toolHooks()
		o.NewModel = factoryOf(hookCtxTurnModel([]schema.ToolCall{tcOf("c1", "probe", `{}`)}))
	})
	s := m.Registry().Create("张三", "标记", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "问", nil, func(session.Event) {})
	waitTitleFlight(t, s)

	msgs := hookCtxMsgs(s.CloneHistory())
	if len(msgs) != 1 {
		t.Fatalf("历史应恰一条上下文消息，实得 %d", len(msgs))
	}
	msg := msgs[0]
	if msg.Role != schema.User {
		t.Fatalf("上下文消息应是 user 角色，实得 %s", msg.Role)
	}
	if got := msg.Extra[hookCtxExtra]; got != "ToolHook" {
		t.Fatalf("上下文消息应带 hookCtxExtra=ToolHook，实得 %#v（Extra=%v）", got, msg.Extra)
	}
	if got := msg.Extra[sysExtraSource]; got != "hook" {
		t.Fatalf("上下文消息应带 sysExtraSource=hook，实得 %#v", got)
	}
	// C5 评审权威分类的前提：带系统注入标记 = fact
	entries := reviewHistory(s.CloneHistory())
	var ctxEntry *reviewHistEntry
	for i := range entries {
		if strings.HasPrefix(entries[i].Text, hookCtxPrefix) {
			ctxEntry = &entries[i]
		}
	}
	if ctxEntry == nil {
		t.Fatalf("评审历史投影应含上下文消息，实得 %+v", entries)
	}
	if ctxEntry.Role != "fact" {
		t.Fatalf("上下文消息在评审历史投影里应为 fact（非人类指令），实得 %s", ctxEntry.Role)
	}
	// 与生命周期钩子上下文互不串台
	if got := lastHookContext(s.CloneHistory(), hookEventSessionStart); got != "" {
		t.Fatalf("SessionStart 的去重判据不应读到工具钩子上下文，实得 %q", got)
	}
}

// TestHookContextGateReinject ⑫a 收束门回灌（新 acc、同一缓冲）：已注入的
// 上下文不重复入史、不丢失；回灌后的模型输入里恰一条。
func TestHookContextGateReinject(t *testing.T) {
	tool := &hookCtxTool{name: "probe"}
	h := &hookCtxFeed{post: true}
	fm := hookCtxTurnModel([]schema.ToolCall{tcOf("c1", "probe", `{}`)})
	var checks atomic.Int32
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tool} }
		o.Hooks = h.toolHooks()
		o.NewModel = factoryOf(fm)
		o.FinalGate = func(SessionBrief) *GateConfig {
			return &GateConfig{MaxRetries: 2, Checkers: []GateChecker{func(context.Context, string) error {
				if checks.Add(1) == 1 {
					return errors.New("构建失败：main.go 未通过编译")
				}
				return nil
			}}}
		}
	})
	s := m.Registry().Create("张三", "门回灌", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "做", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded || checks.Load() != 2 {
		t.Fatalf("门应拒一次后过、正常收束，实得 state=%s checks=%d", s.StateOf(), checks.Load())
	}

	ins := fm.inputsOf()
	if len(ins) != 3 {
		t.Fatalf("应 3 次模型调用（工具→收口→回灌收口），实得 %d", len(ins))
	}
	assertShape(t, "回灌后的模型输入", hookShape(ins[2]), "S", "U", "A[c1]", "T:c1", "U:HOOKCTX", "A", "U")
	assertShape(t, "历史", hookShape(s.CloneHistory()), "U", "A[c1]", "T:c1", "U:HOOKCTX", "A", "U", "A")
	if got := h.feedsOf(); !reflect.DeepEqual(got, []string{"post:c1"}) {
		t.Fatalf("工具只执行一次，回喂应恰一次，实得 %v", got)
	}
}

// hookCtxOverflowModel 第 failAt 次 Stream 调用以超窗错误收流（其余走内层
// 剧本；Generate 恒委托内层——genTitle 路径不消费错误预算）。
type hookCtxOverflowModel struct {
	mu     sync.Mutex
	n      int
	failAt int
	inner  *scriptedModel
}

func (o *hookCtxOverflowModel) Stream(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	o.mu.Lock()
	o.n++
	n := o.n
	o.mu.Unlock()
	if n == o.failAt {
		sr, sw := schema.Pipe[*schema.Message](2)
		go func() {
			defer sw.Close()
			sw.Send(nil, overflowErr())
		}()
		return sr, nil
	}
	return o.inner.Stream(ctx, in, opts...)
}

func (o *hookCtxOverflowModel) Generate(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	return o.inner.Generate(ctx, in, opts...)
}

// TestHookContextOverflowReassembly ⑫b 超窗重装配（新 acc、同一缓冲）：注入后
// 的那次模型调用超窗 → 重装配重试；上下文不重复入史、不丢失，重试输入里
// 恰一条。带既有历史——恢复成立靠裁掉旧轮，不依赖裁剪点落在哪（裁剪点落到
// 上下文消息上是另一条登记的行为，见 TestHookContextIsOverflowCutPoint）。
func TestHookContextOverflowReassembly(t *testing.T) {
	tool := &hookCtxTool{name: "probe"}
	h := &hookCtxFeed{post: true}
	om := &hookCtxOverflowModel{failAt: 2, inner: hookCtxTurnModel([]schema.ToolCall{tcOf("c1", "probe", `{}`)})}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tool} }
		o.Hooks = h.toolHooks()
		o.NewModel = func(context.Context, llm.ProviderSpec, llm.ModelSpec, string) (model.BaseModel[*schema.Message], error) {
			return om, nil
		}
	})
	s := m.Registry().Create("张三", "超窗", "auto", contract.UserPrefs{Model: "p/m"})
	s.AppendHistory(sumHist(4, 8000)...)
	s.SetState(session.StateRunning)
	var evs []session.Event
	m.Run(context.Background(), s, "继续", nil, func(e session.Event) { evs = append(evs, e) })
	waitTitleFlight(t, s)
	sawNote, sawErr := false, false
	for _, e := range evs {
		switch e.Event {
		case contract.EvHarnessNote:
			if n, ok := e.Data.(contract.HarnessNote); ok && n.Kind == "compaction" && strings.Contains(n.Title, "超窗") {
				sawNote = true
			}
		case contract.EvError:
			sawErr = true
		}
	}
	if !sawNote || sawErr || s.StateOf() != session.StateEnded {
		t.Fatalf("应超窗后重装配恢复成功，实得 note=%v err=%v state=%s", sawNote, sawErr, s.StateOf())
	}

	ins := om.inner.inputsOf()
	if len(ins) != 2 {
		t.Fatalf("应 2 次成功模型调用（工具调用 + 重试收口），实得 %d", len(ins))
	}
	if n := countShape(hookShape(ins[1]), "U:HOOKCTX"); n != 1 {
		t.Fatalf("重试输入里上下文应恰一条，实得 %d（形状 %v）", n, hookShape(ins[1]))
	}
	hist := hookShape(s.CloneHistory())
	assertShape(t, "历史尾段", hist[len(hist)-5:], "U", "A[c1]", "T:c1", "U:HOOKCTX", "A")
	if got := h.feedsOf(); !reflect.DeepEqual(got, []string{"post:c1"}) {
		t.Fatalf("重装配不重跑工具，回喂应恰一次，实得 %v", got)
	}
}

// TestHookContextIsOverflowCutPoint 登记的行为（钉住现状，不是新契约；设计件
// §五）：超窗重装配按「自最后一条 user 起的尾段」裁剪，回喂的上下文消息是
// user 消息——本轮没有更早历史可裁时，裁剪点落到它上面，恢复因此成立；代价
// 是本轮更早的工具结果不在重试输入里。与 steering 注入同律；T6 评估是否对位。
// 对照：同一夹具不回喂时无从下降（after ≥ before），如实发超窗错误卡。
func TestHookContextIsOverflowCutPoint(t *testing.T) {
	for _, tc := range []struct {
		name     string
		hooks    *ToolHooks
		recover  bool
		wantTail []string // 重试输入去掉系统指令后的形状
	}{
		{"不回喂：无从下降", &ToolHooks{Post: func(c ToolHookCall, _ ToolHookResult) {
			if c.AddContext == nil {
				t.Error("夹具自检：主面回喂口应可用（对照组只是不用它）")
			}
		}}, false, nil},
		{"回喂：裁剪点落到上下文消息上", &ToolHooks{Post: func(c ToolHookCall, _ ToolHookResult) {
			if c.AddContext != nil {
				c.AddContext(hookCtxPrefix + "post:c1")
			}
		}}, true, []string{"U:HOOKCTX", "U"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := &hookCtxTool{name: "probe"}
			om := &hookCtxOverflowModel{failAt: 2, inner: hookCtxTurnModel([]schema.ToolCall{tcOf("c1", "probe", `{}`)})}
			m := newTestManager(t, func(o *Options) {
				o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tool} }
				o.Hooks = tc.hooks
				o.NewModel = func(context.Context, llm.ProviderSpec, llm.ModelSpec, string) (model.BaseModel[*schema.Message], error) {
					return om, nil
				}
			})
			s := m.Registry().Create("张三", "裁剪点", "auto", contract.UserPrefs{Model: "p/m"})
			s.SetState(session.StateRunning)
			var sawErr bool
			m.Run(context.Background(), s, strings.Repeat("背景", 2000), nil, func(e session.Event) {
				if e.Event == contract.EvError {
					sawErr = true
				}
			})
			waitTitleFlight(t, s)
			ins := om.inner.inputsOf()
			if tc.recover {
				if sawErr || s.StateOf() != session.StateEnded || len(ins) != 2 {
					t.Fatalf("回喂时裁剪点落到上下文消息上，应恢复成功，实得 err=%v state=%s 成功调用=%d", sawErr, s.StateOf(), len(ins))
				}
				// 重试输入 = 上下文 + 任务锚；本轮更早的工具结果不在其中
				assertShape(t, "重试输入", hookShape(ins[1])[1:], tc.wantTail...)
				return
			}
			if !sawErr || s.StateOf() != session.StateError || len(ins) != 1 {
				t.Fatalf("不回喂时无从下降，应如实报超窗，实得 err=%v state=%s 成功调用=%d", sawErr, s.StateOf(), len(ins))
			}
		})
	}
}

// TestHookContextPlaceSlot 泵侧插入的就绪判据与插入位（白盒：直接摆轮内序列）。
// A=带 tool_calls 的 assistant、T=工具结果；表里的次序都是「泵滞后于图」时
// 真实会出现的中间态。
func TestHookContextPlaceSlot(t *testing.T) {
	A := func(ids ...string) *schema.Message {
		calls := make([]schema.ToolCall, 0, len(ids))
		for _, id := range ids {
			calls = append(calls, tcOf(id, "probe", `{}`))
		}
		return schema.AssistantMessage("", calls)
	}
	T := func(id string) *schema.Message { return schema.ToolMessage("r", id) }
	for _, tc := range []struct {
		name    string
		msgs    []*schema.Message
		members []string
		wantPos int
		wantOK  bool
	}{
		{"批未到齐（到达序与调用序无关）", []*schema.Message{A("c1", "c2"), T("c2")}, []string{"c1", "c2"}, 0, false},
		{"一批里只有部分调用回喂：只等到 c1 不得就绪", []*schema.Message{A("c1", "c2"), T("c1")}, []string{"c1"}, 0, false},
		{"到齐：插在最后一个之后", []*schema.Message{A("c1", "c2"), T("c2"), T("c1")}, []string{"c1"}, 3, true},
		{"图已到下一步、泵还在上一步：上一批完整不算就绪", []*schema.Message{A("c1"), T("c1")}, []string{"c2"}, 0, false},
		{"续流批（acc 里没有那一批的 assistant）：等成员到齐", []*schema.Message{T("w1")}, []string{"w1"}, 1, true},
		{"续流批成员未到齐", []*schema.Message{T("w1")}, []string{"w1", "w2"}, 0, false},
		{"续流批续流后模型又发了新调用：新批未到齐不得插到它前面", []*schema.Message{T("w1"), A("c9")}, []string{"w1"}, 0, false},
		{"调用 id 跨批撞名：只认当前批 assistant 之后的", []*schema.Message{A("c1"), T("c1"), A("c1")}, []string{"c1"}, 0, false},
		{"成员的调用 id 全空：随当前批到齐后落位", []*schema.Message{A("c1"), T("c1")}, nil, 2, true},
		{"没有当前批也没有成员：排尾", []*schema.Message{T("c1")}, nil, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acc := &runAccum{msgs: append([]*schema.Message{}, tc.msgs...)}
			pos, ok := acc.toolBatchSlot(tc.members)
			if ok != tc.wantOK || (ok && pos != tc.wantPos) {
				t.Fatalf("应为 (pos=%d, ok=%v)，实得 (pos=%d, ok=%v)", tc.wantPos, tc.wantOK, pos, ok)
			}
		})
	}
}

// TestHookContextNoEvent 可见性同上游：回喂不新增事件、不进会话事件流——
// 回喂的一轮与只观察的一轮事件名序列逐条相同，任何事件载荷都不含上下文
// 文本（UI 看不到钩子上下文，上游同律：App 工具卡不显示 Hook 文本）。
func TestHookContextNoEvent(t *testing.T) {
	run := func(h *hookCtxFeed) (*session.Session, []string) {
		tool := &hookCtxTool{name: "probe"}
		m := newTestManager(t, func(o *Options) {
			o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tool} }
			o.Hooks = h.toolHooks()
			o.NewModel = factoryOf(hookCtxTurnModel([]schema.ToolCall{tcOf("c1", "probe", `{}`)}))
		})
		s := m.Registry().Create("张三", "无事件", "auto", contract.UserPrefs{Model: "p/m"})
		s.SetState(session.StateRunning)
		var names []string
		m.Run(context.Background(), s, "问", nil, func(ev session.Event) { names = append(names, ev.Event) })
		waitTitleFlight(t, s)
		return s, names
	}
	sFeeding, namesFeeding := run(&hookCtxFeed{post: true})
	sObserve, namesObserve := run(&hookCtxFeed{})
	if !reflect.DeepEqual(namesFeeding, namesObserve) {
		t.Fatalf("回喂不得改变事件名序列：\n回喂 %v\n观察 %v", namesFeeding, namesObserve)
	}
	for _, s := range []*session.Session{sFeeding, sObserve} {
		for _, ev := range s.SnapshotEvents() {
			raw, err := json.Marshal(ev.Data)
			if err != nil {
				t.Fatalf("事件载荷序列化：%v", err)
			}
			if strings.Contains(string(raw), hookCtxPrefix) {
				t.Fatalf("事件 %s 的载荷不得含上下文文本：%s", ev.Event, raw)
			}
		}
	}
	if n := len(hookCtxMsgs(sFeeding.CloneHistory())); n != 1 {
		t.Fatalf("夹具自检：回喂轮的历史应恰一条上下文，实得 %d", n)
	}
	if n := len(hookCtxMsgs(sObserve.CloneHistory())); n != 0 {
		t.Fatalf("只观察轮不应有上下文，实得 %d", n)
	}
}

// TestHookContextAfterSteering 同一次模型调用既有运行中补充又有钩子上下文：
// 补充在前、钩子上下文在后（steering 中间件在链首、本注入在链末）。steering
// 消息的入史位置是既有行为（注入即入史），不在本测试断言面。
func TestHookContextAfterSteering(t *testing.T) {
	var s *session.Session
	var queued atomic.Bool
	tool := &hookCtxTool{name: "probe", run: func(context.Context) {
		if queued.CompareAndSwap(false, true) {
			s.Steer("优先看中文资料", nil, "")
		}
	}}
	h := &hookCtxFeed{post: true}
	fm := hookCtxTurnModel(
		[]schema.ToolCall{tcOf("c1", "probe", `{}`)},
		[]schema.ToolCall{tcOf("c2", "probe", `{}`)},
	)
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tool} }
		o.Hooks = h.toolHooks()
		o.NewModel = factoryOf(fm)
	})
	s = m.Registry().Create("张三", "补充", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "问", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	ins := fm.inputsOf()
	if len(ins) != 3 {
		t.Fatalf("应 3 次模型调用，实得 %d", len(ins))
	}
	assertShape(t, "第 2 次模型输入", hookShape(ins[1]), "S", "U", "A[c1]", "T:c1", "U", "U:HOOKCTX")
}

// entriesOf 待取走的回喂（锁内快照）。
func (b *toolHookContexts) entriesOf() []toolHookContextEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]toolHookContextEntry(nil), b.entries...)
}

// TestHookContextPlaceRecordsInOrder 记录级（两条记录、泵一路滞后于图）：两
// 条都已登记后泵才消费到第一步——第一条插在第一步工具结果之后，第二条不得
// 跟着插到那里；等第二步的工具结果进了轮内序列再插在它之后。每条至多插一
// 次，插进去的就是模型所见的那条消息。
func TestHookContextPlaceRecordsInOrder(t *testing.T) {
	A := func(ids ...string) *schema.Message {
		calls := make([]schema.ToolCall, 0, len(ids))
		for _, id := range ids {
			calls = append(calls, tcOf(id, "probe", `{}`))
		}
		return schema.AssistantMessage("", calls)
	}
	T := func(id string) *schema.Message { return schema.ToolMessage("r", id) }
	b := &toolHookContexts{}
	b.add("c1", "HOOKCTX:one")
	first := b.take([]*schema.Message{A("c1")})
	b.add("c2", "HOOKCTX:two")
	second := b.take([]*schema.Message{A("c1"), T("c1"), A("c2")})

	acc := &runAccum{msgs: []*schema.Message{A("c1")}}
	b.placeInto(acc)
	assertShape(t, "第一步未到齐", hookShape(acc.msgs), "A[c1]")
	acc.msgs = append(acc.msgs, T("c1"))
	b.placeInto(acc)
	assertShape(t, "第一条落位", hookShape(acc.msgs), "A[c1]", "T:c1", "U:HOOKCTX")
	acc.msgs = append(acc.msgs, A("c2"))
	b.placeInto(acc)
	assertShape(t, "第二条不得跟到第一步后面", hookShape(acc.msgs), "A[c1]", "T:c1", "U:HOOKCTX", "A[c2]")
	acc.msgs = append(acc.msgs, T("c2"))
	b.placeInto(acc)
	assertShape(t, "第二条落位", hookShape(acc.msgs), "A[c1]", "T:c1", "U:HOOKCTX", "A[c2]", "T:c2", "U:HOOKCTX")
	acc.msgs = append(acc.msgs, schema.AssistantMessage("完成", nil))
	b.placeInto(acc)
	assertShape(t, "不重复", hookShape(acc.msgs), "A[c1]", "T:c1", "U:HOOKCTX", "A[c2]", "T:c2", "U:HOOKCTX", "A")
	if acc.msgs[2] != first || acc.msgs[5] != second {
		t.Fatal("插进轮内序列的应是模型所见的那条消息（同一个指针）")
	}
}

// TestHookContextTakeComposes 合成与排序：一步一条、多条以 \\n\\n 连接、原样
// 不去重；序 = 末条带 tool_calls 的 assistant 消息里的调用序（同一调用按回喂
// 序——Pre 在前）；取不到位置的排最后；取走后缓冲清空。
func TestHookContextTakeComposes(t *testing.T) {
	view := []*schema.Message{schema.UserMessage("问"), schema.AssistantMessage("", []schema.ToolCall{
		tcOf("c2", "slow", `{}`), tcOf("c1", "fast", `{}`),
	})}
	b := &toolHookContexts{}
	b.add("c1", "HOOKCTX:post:c1") // 到达序在前、调用序在后
	b.add("c2", "HOOKCTX:pre:c2")
	b.add("c2", "HOOKCTX:post:c2")
	b.add("", "HOOKCTX:no-id") // 没有调用 id：取不到位置
	msg := b.take(view)
	if msg == nil || msg.Role != schema.User {
		t.Fatalf("应合成一条 user 消息，实得 %+v", msg)
	}
	if want := "HOOKCTX:pre:c2\n\nHOOKCTX:post:c2\n\nHOOKCTX:post:c1\n\nHOOKCTX:no-id"; msg.Content != want {
		t.Fatalf("合成文本应为 %q，实得 %q", want, msg.Content)
	}
	if got := msg.Extra[hookCtxExtra]; got != hookEventToolHook {
		t.Fatalf("应带 hookCtxExtra=%s，实得 %#v", hookEventToolHook, got)
	}
	if got := b.records[0].members; !reflect.DeepEqual(got, []string{"c2", "c1"}) {
		t.Fatalf("记录的成员应为注入序去重后的调用 id，实得 %v", got)
	}
	if b.take(view) != nil || len(b.entriesOf()) != 0 {
		t.Fatal("取走后缓冲应清空，再取为空")
	}

	// 视图里没有带 tool_calls 的 assistant（被压缩 / 清窗清掉）：全按回喂序
	b.add("c1", "a")
	b.add("c2", "b")
	b.add("c2", "b") // 不去重
	if got := b.take(nil).Content; got != "a\n\nb\n\nb" {
		t.Fatalf("取不到调用序时应按回喂序，实得 %q", got)
	}
}

// TestHookFaceContextFeedFaces 回喂口的开闭（直接调包装，不经工具节点）：
// 主面且 ctx 带缓冲才开；子代理面、主面但没有缓冲（拓扑装配 / 手工 Invoke）
// 都是 nil。Pre 拒绝时补发的 Post 另起一个口——Pre 与 Post 的都收得上。
func TestHookFaceContextFeedFaces(t *testing.T) {
	deny := errors.New("策略拦截")
	hooks := &ToolHooks{
		Pre: func(c ToolHookCall) error {
			if c.AddContext != nil {
				c.AddContext("pre")
			}
			return deny
		},
		Post: func(c ToolHookCall, _ ToolHookResult) {
			if c.AddContext != nil {
				c.AddContext("post")
			}
		},
	}
	m := &Manager{Opt: Options{Hooks: hooks}}
	tool := &hookProbeTool{name: "probe"}
	texts := func(entries []toolHookContextEntry) []string {
		var out []string
		for _, e := range entries {
			out = append(out, e.text)
		}
		return out
	}

	withBuf := withToolHookContexts(context.Background())
	sub := m.hookFace(withBuf, []contract.Tool{tool}, SessionBrief{}, false)
	if _, err := sub[0].Invoke(withBuf, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("夹具自检：子面包装应执行：%v", err)
	}
	if n := len(toolHookContextsFrom(withBuf).entriesOf()); n != 0 {
		t.Fatalf("子代理面不回喂，实得 %v", texts(toolHookContextsFrom(withBuf).entriesOf()))
	}

	main := m.hookFace(withBuf, []contract.Tool{tool}, SessionBrief{}, true)
	if _, err := main[0].Invoke(withBuf, json.RawMessage(`{}`)); err != nil {
		t.Fatalf("夹具自检：主面包装应执行：%v", err)
	}
	if got, want := texts(toolHookContextsFrom(withBuf).entriesOf()), []string{"pre", "post"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("主面 Pre 拒绝：Pre 与补发 Post 的上下文都应收，实得 %v", got)
	}

	noBuf := m.hookFace(context.Background(), []contract.Tool{tool}, SessionBrief{}, true)
	if _, err := noBuf[0].Invoke(context.Background(), json.RawMessage(`{}`)); err != nil {
		t.Fatalf("夹具自检：无缓冲的主面包装应执行：%v", err)
	}
}

// TestHookContextFeedUnit 回喂口本体：空 / 全空白忽略、文本原样（不 trim）、
// close 之后 no-op、nil 口可调。
func TestHookContextFeedUnit(t *testing.T) {
	b := &toolHookContexts{}
	f := &hookContextFeed{open: true, buf: b, callID: "c1"}
	f.add("  \n")
	f.add("")
	f.add(" x ")
	f.close()
	f.add("late")
	if got, want := b.entriesOf(), []toolHookContextEntry{{callID: "c1", text: " x "}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("应只收到非空白的那一段且原样，实得 %v", got)
	}
	var none *hookContextFeed
	none.close()
}

// TestHookContextZeroChangeWhenOff 零变化的结构面：工具钩子面不在场（nil
// Hooks / 双 nil 回调）或拓扑装配 → 回喂不生效（不挂中间件、执行体 ctx 里
// 没有缓冲）；Pre / Post 任一在场才生效。
func TestHookContextZeroChangeWhenOff(t *testing.T) {
	observe := &ToolHooks{Post: func(ToolHookCall, ToolHookResult) {}}
	for _, tc := range []struct {
		name string
		mut  func(*Options)
		on   bool
	}{
		{"nil Hooks", nil, false},
		{"双 nil 回调", func(o *Options) { o.Hooks = &ToolHooks{} }, false},
		{"只有 Pre", func(o *Options) { o.Hooks = &ToolHooks{Pre: func(ToolHookCall) error { return nil }} }, true},
		{"只有 Post", func(o *Options) { o.Hooks = observe }, true},
		{"拓扑装配", func(o *Options) { o.Hooks = observe; o.Topology = &TopologyConfig{Kind: TopologyDeep} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newTestManager(t, tc.mut)
			if got := m.toolHookContextOn(); got != tc.on {
				t.Fatalf("回喂生效判定应为 %v，实得 %v", tc.on, got)
			}
			s := m.Registry().Create("张三", "零变化", "auto", contract.UserPrefs{Model: "p/m"})
			runCtx, endTurn := m.beginTurn(context.Background(), s, noopEmit)
			defer endTurn()
			if got := toolHookContextsFrom(runCtx) != nil; got != tc.on {
				t.Fatalf("执行体 ctx 里%s有缓冲，实得有=%v", map[bool]string{false: "不应", true: "应"}[tc.on], got)
			}
		})
	}
}

// TestHookContextPostPanicAfterFeed Post 回喂之后 panic：panic 由引擎兜底（观察
// 不破坏运行——既有语义），已回喂的上下文照收。firePost 的两个 defer 都要
// 执行：recover 在先、回喂口 close 在后——口不失效的话晚到的回喂会漏进后续
// 模型调用。
func TestHookContextPostPanicAfterFeed(t *testing.T) {
	tool := &hookCtxTool{name: "probe"}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tool} }
		o.Hooks = &ToolHooks{Post: func(c ToolHookCall, _ ToolHookResult) {
			if c.AddContext != nil {
				c.AddContext(hookCtxPrefix + "post:c1")
			}
			panic("观察崩")
		}}
		o.NewModel = factoryOf(hookCtxTurnModel([]schema.ToolCall{tcOf("c1", "probe", `{}`)}))
	})
	s := m.Registry().Create("张三", "panic", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "问", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("Post panic 不应破坏运行，终态 %s", s.StateOf())
	}
	assertShape(t, "历史", hookShape(s.CloneHistory()), "U", "A[c1]", "T:c1", "U:HOOKCTX", "A")
	assertTexts(t, "历史", s.CloneHistory(), "HOOKCTX:post:c1")
}

// TestHookContextMiddlewareUnit 注入中间件本体（白盒）：有回喂 → 合成一条追加
// 到 state 尾部且不动入参（copy-on-write）；运行已取消 → 不注入、回喂不被取走
// （随执行体丢弃）。取消这一条端到端的 ⑧ 钉不住——取消后 eino 不再进模型节点，
// 走不到这段判定（反向对照实测：摘掉判定 ⑧ 仍绿），只能在这里钉。没开 / 没
// 回喂 → 原样返回同一个 state。
func TestHookContextMiddlewareUnit(t *testing.T) {
	mw := &toolHookContextMiddleware{}
	state := func() *adk.TypedChatModelAgentState[*schema.Message] {
		return &adk.TypedChatModelAgentState[*schema.Message]{Messages: []*schema.Message{
			schema.UserMessage("问"),
			schema.AssistantMessage("", []schema.ToolCall{tcOf("c1", "probe", `{}`)}),
			schema.ToolMessage("r", "c1"),
		}}
	}

	// 没开：原样返回
	off := state()
	if _, out, err := mw.BeforeModelRewriteState(context.Background(), off, nil); err != nil || out != off {
		t.Fatalf("没开回喂应原样返回，实得 err=%v same=%v", err, out == off)
	}

	// 运行已取消：不注入、不取走
	cancelled, cancel := context.WithCancel(withToolHookContexts(context.Background()))
	dropped := toolHookContextsFrom(cancelled)
	dropped.add("c1", "HOOKCTX:post:c1")
	cancel()
	before := state()
	if _, out, err := mw.BeforeModelRewriteState(cancelled, before, nil); err != nil || out != before {
		t.Fatalf("运行已取消不得注入，实得 err=%v 形状=%v", err, hookShape(out.Messages))
	}
	if n := len(dropped.entriesOf()); n != 1 {
		t.Fatalf("运行已取消时回喂应原样留在缓冲里（随执行体丢弃），实得 %d 段", n)
	}

	// 正常：取走并追加到尾部，入参不动
	live := withToolHookContexts(context.Background())
	b := toolHookContextsFrom(live)
	b.add("c1", "HOOKCTX:post:c1")
	in := state()
	_, out, err := mw.BeforeModelRewriteState(live, in, nil)
	if err != nil {
		t.Fatalf("注入不应报错：%v", err)
	}
	assertShape(t, "注入后的 state", hookShape(out.Messages), "U", "A[c1]", "T:c1", "U:HOOKCTX")
	assertShape(t, "入参 state（copy-on-write）", hookShape(in.Messages), "U", "A[c1]", "T:c1")
	if n := len(b.entriesOf()); n != 0 {
		t.Fatalf("回喂应被取走，实得余 %d 段", n)
	}
	if len(b.records) != 1 || b.records[0].msg != out.Messages[3] {
		t.Fatal("待入史记录应恰一条，且就是追加进 state 的那条消息")
	}
	// 下一步没有回喂：原样返回
	if _, again, err := mw.BeforeModelRewriteState(live, out, nil); err != nil || again != out {
		t.Fatalf("没有回喂应原样返回，实得 err=%v same=%v", err, again == out)
	}
}
