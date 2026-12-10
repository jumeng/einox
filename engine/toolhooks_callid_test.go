package engine

// ToolHooks × 调用 id 回归：钩子载荷带 ToolHookCall.CallID（Pre / Post 两个
// 面），值 = 该次调用的 tool call id——与 EvToolCall / EvToolResult / 审批项
// 的 call_id 是同一个键。对位上游：四个工具事件的 stdin 都带 toolCallId /
// tool_use_id = 模型返回的 tool call id 原样透传。设计真源
// findings/2026-12-10-tool-call-id-design.md。

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/hitl"
	"github.com/jumeng/einox/internal/tstore"
	"github.com/jumeng/einox/llm"
	"github.com/jumeng/einox/session"
)

// callIDTrace 钩子回调见到的「面:工具名#调用 id」时序。并行调用下回调在不同
// goroutine 触发——一律锁内读写（同 hookCounter 纪律）。
type callIDTrace struct {
	mu    sync.Mutex
	trace []string
}

func (tr *callIDTrace) add(s string) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.trace = append(tr.trace, s)
}

func (tr *callIDTrace) hooks() *ToolHooks {
	return &ToolHooks{
		Pre: func(c ToolHookCall) error {
			tr.add("pre:" + c.Name + "#" + c.CallID)
			return nil
		},
		Post: func(c ToolHookCall, _ ToolHookResult) {
			tr.add("post:" + c.Name + "#" + c.CallID)
		},
	}
}

// of 该工具的时序快照（保序）。按工具名切分：并行调用之间读 / 写的相对次序
// 不确定，单个工具内部的 pre → post 次序确定。
func (tr *callIDTrace) of(name string) []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var out []string
	for _, s := range tr.trace {
		if strings.Contains(s, ":"+name+"#") {
			out = append(out, s)
		}
	}
	return out
}

func (tr *callIDTrace) all() []string {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	return append([]string(nil), tr.trace...)
}

func assertTrace(t *testing.T, tr *callIDTrace, name string, want []string) {
	t.Helper()
	if got := tr.of(name); !reflect.DeepEqual(got, want) {
		t.Fatalf("%s 的钩子时序应为 %v，实得 %v", name, want, got)
	}
}

// TestHookCallIDPlainCall ① 普通调用：Pre / Post 带同一个调用 id（= 模型给的）。
func TestHookCallIDPlainCall(t *testing.T) {
	var calls int32
	wt := gateWriteTool(t, "write_tool", &calls)
	tr := &callIDTrace{}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Hooks = tr.hooks()
		o.NewModel = factoryOf(hooksTurnModel(tcOf("c1", "write_tool", `{}`)))
	})
	s := m.Registry().Create("张三", "写", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "写一个", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("应正常收口，终态 %s", s.StateOf())
	}
	assertTrace(t, tr, "write_tool", []string{"pre:write_tool#c1", "post:write_tool#c1"})
}

// TestHookCallIDApprovalResume ② ③ 审批挂起 → 批准 / 拒绝续流：挂起前 Pre 一次、
// Post 两次（挂起观测 + 终局观测），三次都是同一个调用 id——续流重放与挂起前
// 是同一次调用。
func TestHookCallIDApprovalResume(t *testing.T) {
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
			tr := &callIDTrace{}
			m := newTestManager(t, func(o *Options) {
				o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
				o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
				o.Hooks = tr.hooks()
				o.NewModel = factoryOf(hooksTurnModel(tcOf("c1", "write_tool", `{}`)))
			})
			s := m.Registry().Create("张三", "写", "manual", contract.UserPrefs{Model: "p/m"})
			s.SetState(session.StateRunning)
			card := runUntilApproval(t, m, s, "写一个")
			for _, it := range card.Items {
				s.SetDecisionFor(it.ItemID, contract.ApprovalDecision{Approve: tc.approve})
			}
			m.Resume(context.Background(), s, func(session.Event) {})
			waitTitleFlight(t, s)
			if s.StateOf() != session.StateEnded {
				t.Fatalf("续流后应正常收口，终态 %s", s.StateOf())
			}
			assertTrace(t, tr, "write_tool", []string{"pre:write_tool#c1", "post:write_tool#c1", "post:write_tool#c1"})
		})
	}
}

// TestHookCallIDAfterRestart ④ 进程重启后的 checkpoint 重放：重放那次调用的
// Post 带的仍是挂起前的调用 id（调用 id 随 checkpoint 里的工具节点输入落盘）。
func TestHookCallIDAfterRestart(t *testing.T) {
	var calls int32
	wt := gateWriteTool(t, "write_tool", &calls)
	tr := &callIDTrace{}
	// 剧本模型建在 mut 之外：mut 每个引擎调用一次，建在里面 = 重启后的引擎拿到
	// 计数从 1 起的新模型（同 TestHookPreOnceAfterRestart 的夹具坑）。
	fm := hooksTurnModel(tcOf("c1", "write_tool", `{}`))
	mut := func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.Hooks = tr.hooks()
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
	assertTrace(t, tr, "write_tool", []string{"pre:write_tool#c1", "post:write_tool#c1", "post:write_tool#c1"})
}

// TestHookCallIDParallelCalls ⑤ 并行调用（读 + 写，只有写挂起）：各调用带各的
// 调用 id——id 是按调用给的，不是按工具名。
func TestHookCallIDParallelCalls(t *testing.T) {
	var reads, writes int32
	rt := gateWriteTool(t, "read_tool", &reads)
	wt := gateWriteTool(t, "write_tool", &writes)
	tr := &callIDTrace{}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{rt, wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.Hooks = tr.hooks()
		o.NewModel = factoryOf(hooksTurnModel(
			tcOf("c-r", "read_tool", `{}`),
			tcOf("c-w", "write_tool", `{}`),
		))
	})
	s := m.Registry().Create("张三", "读写", "manual", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	card := runUntilApproval(t, m, s, "读一个写一个")
	for _, it := range card.Items {
		s.SetDecisionFor(it.ItemID, contract.ApprovalDecision{Approve: true})
	}
	m.Resume(context.Background(), s, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("续流后应正常收口，终态 %s", s.StateOf())
	}
	assertTrace(t, tr, "read_tool", []string{"pre:read_tool#c-r", "post:read_tool#c-r"})
	assertTrace(t, tr, "write_tool", []string{"pre:write_tool#c-w", "post:write_tool#c-w", "post:write_tool#c-w"})
}

// TestHookCallIDNonApprovalSuspend ⑥ 非审批类挂起（工具自行上抛 Suspend）续流：
// 同一个调用 id 贯穿挂起前与重放。
func TestHookCallIDNonApprovalSuspend(t *testing.T) {
	probe := &askProbeTool{}
	tr := &callIDTrace{}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{probe} }
		o.Hooks = tr.hooks()
		o.NewModel = factoryOf(hooksTurnModel(tcOf("c1", "ask_probe", `{}`)))
	})
	s := m.Registry().Create("张三", "问", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "问一下", nil, func(session.Event) {})
	t.Cleanup(func() { stopApprovalTimer(s.SID) })
	if s.StateOf() != session.StatePendingApproval {
		t.Fatalf("夹具自检：首轮应挂起提问，实得 %s", s.StateOf())
	}
	m.Resume(context.Background(), s, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("续流后应正常收口，终态 %s", s.StateOf())
	}
	assertTrace(t, tr, "ask_probe", []string{"pre:ask_probe#c1", "post:ask_probe#c1", "post:ask_probe#c1"})
}

// TestHookCallIDOnPreDeny ⑦ Pre 拒绝时补发的 Post 也带调用 id（同一个载荷）。
func TestHookCallIDOnPreDeny(t *testing.T) {
	var calls int32
	wt := gateWriteTool(t, "write_tool", &calls)
	tr := &callIDTrace{}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Hooks = &ToolHooks{
			Pre: func(c ToolHookCall) error {
				tr.add("pre:" + c.Name + "#" + c.CallID)
				return errors.New("策略拦截")
			},
			Post: func(c ToolHookCall, _ ToolHookResult) {
				tr.add("post:" + c.Name + "#" + c.CallID)
			},
		}
		o.NewModel = factoryOf(hooksTurnModel(tcOf("c1", "write_tool", `{}`)))
	})
	s := m.Registry().Create("张三", "写", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "写一个", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	assertTrace(t, tr, "write_tool", []string{"pre:write_tool#c1", "post:write_tool#c1"})
}

// TestHookCallIDEmptyOutsideToolsNode ⑧ 不经 eino 工具节点、直接调包装：没有
// 调用 id 可取（空）。空值语义 = 本次调用不是工具节点发起的（手工 Invoke /
// 测试夹具），不是一个待补的洞。
func TestHookCallIDEmptyOutsideToolsNode(t *testing.T) {
	var preGot, postGot ToolHookCall
	m := &Manager{Opt: Options{Hooks: &ToolHooks{
		Pre:  func(c ToolHookCall) error { preGot = c; return nil },
		Post: func(c ToolHookCall, _ ToolHookResult) { postGot = c },
	}}}
	face := m.hookFace(context.Background(), []contract.Tool{&hookProbeTool{name: "probe"}}, SessionBrief{SID: "s1"}, false)
	if _, err := face[0].Invoke(context.Background(), json.RawMessage(`{}`)); err != nil {
		t.Fatalf("直接调包装应执行：%v", err)
	}
	if preGot.CallID != "" || postGot.CallID != "" {
		t.Fatalf("不经工具节点的调用没有调用 id，实得 pre=%q post=%q", preGot.CallID, postGot.CallID)
	}
	if preGot.Name != "probe" || postGot.Name != "probe" {
		t.Fatalf("夹具自检：钩子应触发，实得 pre=%+v post=%+v", preGot.Name, postGot.Name)
	}
}

// subCallOnceModel 子代理面的剧本模型：首调发起一次工具调用（调用 id 可配），
// 其后纯文本收口（toolCallOnceModel 的同构——那个的调用 id 写死）。
type subCallOnceModel struct {
	id, call string
	n        atomic.Int32
}

func (m *subCallOnceModel) Generate(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	if m.n.Add(1) == 1 {
		return schema.AssistantMessage("", []schema.ToolCall{tcOf(m.id, m.call, `{}`)}), nil
	}
	return schema.AssistantMessage("子完成", nil), nil
}

func (m *subCallOnceModel) Stream(ctx context.Context, in []*schema.Message, o ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := m.Generate(ctx, in, o...)
	if err != nil {
		return nil, err
	}
	sr, sw := schema.Pipe[*schema.Message](1)
	sw.Send(msg, nil)
	sw.Close()
	return sr, nil
}

// spawnSubFixture 父派子的装配：父首调派发 spawn、其后收口；子模型 = 第 2 个
// 构造的模型（assemble 里父模型先构造）；子面白名单只放 read_tool。返回的
// 计数器 = read_tool 的执行次数。
func spawnSubFixture(t *testing.T, sub model.BaseModel[*schema.Message], mut func(*Options)) (*Manager, *session.Session, *int32) {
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
	return m, s, &reads
}

// TestHookCallIDSubagentFace ⑨ 子代理面（spawn）：同序同挂（wrapFace 共用）——
// 子面里的调用带子模型给的调用 id；父面的 spawn 派发本体不经钩子。
func TestHookCallIDSubagentFace(t *testing.T) {
	tr := &callIDTrace{}
	m, s, reads := spawnSubFixture(t, &subCallOnceModel{id: "sc1", call: "read_tool"}, func(o *Options) {
		o.Hooks = tr.hooks()
	})
	m.Run(context.Background(), s, "帮我勘察", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("应正常收口，终态 %s", s.StateOf())
	}
	if atomic.LoadInt32(reads) != 1 {
		t.Fatalf("夹具自检：子面的 read_tool 应执行一次，实得 %d", *reads)
	}
	assertTrace(t, tr, "read_tool", []string{"pre:read_tool#sc1", "post:read_tool#sc1"})
	if got := tr.all(); len(got) != 2 {
		t.Fatalf("spawn 派发本体不经钩子——时序里只应有子面那一次调用的两条，实得 %v", got)
	}
}
