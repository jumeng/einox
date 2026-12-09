package engine

// ToolHooks × 挂起续流回归：一次工具调用、Pre 只跑一次。对位上游 call-runner
// ——PreToolUse → 审批（同一调用内等待答复）→ handler，Pre 不重跑。基座的
// 挂起续流 = 引擎重放工具节点、包装随每次 assemble 重建，钩子面不判定则 Pre
// 跑两遍（挂起前一遍、重放一遍）。设计真源 findings/2026-12-09-hooks-pre-once-design.md。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/einoext"
	"github.com/jumeng/einox/hitl"
	"github.com/jumeng/einox/internal/tstore"
	"github.com/jumeng/einox/session"
)

// hookCounter 钩子计数器（闭包持有共享态，跨 Run/Resume/引擎重建存续——包装
// 随每次 assemble 重建，计数必须在包装外，同 wrapGate 纪律）。并行调用下各
// 包装在不同 goroutine 触发，一律锁内读写。
type hookCounter struct {
	mu   sync.Mutex
	pre  map[string]int
	post map[string][]ToolHookResult
}

func newHookCounter() *hookCounter {
	return &hookCounter{pre: map[string]int{}, post: map[string][]ToolHookResult{}}
}

func (h *hookCounter) hooks() *ToolHooks {
	return &ToolHooks{
		Pre: func(c ToolHookCall) error {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.pre[c.Name]++
			return nil
		},
		Post: func(c ToolHookCall, r ToolHookResult) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.post[c.Name] = append(h.post[c.Name], r)
		},
	}
}

func (h *hookCounter) preOf(name string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.pre[name]
}

func (h *hookCounter) postOf(name string) []ToolHookResult {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]ToolHookResult(nil), h.post[name]...)
}

// assertPostUnchanged Post 面维持现状（不在本缝范围——钉住现状，防 Pre 的判定
// 波及 Post）：挂起那一刻以 Err=Suspend 观测一次，续流后以终局结果（含
// wantFinal）观测一次。挂起观测无上游对位——上游审批在同一调用内等待、不挂起。
func assertPostUnchanged(t *testing.T, hc *hookCounter, name, wantFinal string) {
	t.Helper()
	posts := hc.postOf(name)
	if len(posts) != 2 {
		t.Fatalf("%s 的 Post 应维持现状两次（挂起观测 + 终局观测），实得 %d", name, len(posts))
	}
	var su *contract.Suspend
	if !errors.As(posts[0].Err, &su) {
		t.Fatalf("%s 首次 Post 应为挂起观测（Err=Suspend），实得 %+v", name, posts[0])
	}
	if posts[1].Err != nil || !strings.Contains(string(posts[1].Result), wantFinal) {
		t.Fatalf("%s 续流后的 Post 应为终局结果（含 %q），实得 %+v", name, wantFinal, posts[1])
	}
}

// hooksTurnModel 首轮发给定工具调用、其后纯文本收口的剧本模型。
func hooksTurnModel(calls ...schema.ToolCall) *scriptedModel {
	return &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: calls})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
}

// runUntilApproval 跑首轮至审批挂起，回审批卡（夹具自检：确有挂起）。
func runUntilApproval(t *testing.T, m *Manager, s *session.Session, prompt string) *contract.ApprovalReq {
	t.Helper()
	var card *contract.ApprovalReq
	m.Run(context.Background(), s, prompt, nil, func(ev session.Event) {
		if ev.Event == contract.EvApprovalRequest {
			req := ev.Data.(contract.ApprovalReq)
			card = &req
		}
	})
	t.Cleanup(func() { stopApprovalTimer(s.SID) })
	if card == nil || len(card.Items) == 0 {
		t.Fatal("夹具自检：首轮应挂起审批")
	}
	return card
}

// TestHookPreOnceApprovalResume 审批续流：挂起前 Pre 已跑过一次，批准与拒绝
// 两条续流重放都不得重跑 Pre。批准 → 工具执行一次、正常收口；拒绝 → 不执行、
// 拒绝信封入史（模型可见可自纠）、轮次正常收口。
func TestHookPreOnceApprovalResume(t *testing.T) {
	for _, tc := range []struct {
		name      string
		approve   bool
		postFinal string
	}{
		{"批准续流", true, `"ok":true`},
		{"拒绝续流", false, "disapproved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls int32
			wt := gateWriteTool(t, "write_tool", &calls)
			hc := newHookCounter()
			m := newTestManager(t, func(o *Options) {
				o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
				o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
				o.Hooks = hc.hooks()
				o.NewModel = factoryOf(hooksTurnModel(tcOf("c1", "write_tool", `{}`)))
			})
			s := m.Registry().Create("张三", "写", "manual", contract.UserPrefs{Model: "p/m"})
			s.SetState(session.StateRunning)
			card := runUntilApproval(t, m, s, "写一个")
			if got := hc.preOf("write_tool"); got != 1 {
				t.Fatalf("挂起前 Pre 应恰跑一次，实得 %d", got)
			}
			for _, it := range card.Items {
				s.SetDecisionFor(it.ItemID, contract.ApprovalDecision{Approve: tc.approve})
			}
			m.Resume(context.Background(), s, func(session.Event) {})
			waitTitleFlight(t, s)

			if got := hc.preOf("write_tool"); got != 1 {
				t.Fatalf("续流重放不得重跑 Pre（一次调用、Pre 只跑一次），实得 %d", got)
			}
			if s.StateOf() != session.StateEnded {
				t.Fatalf("续流后应正常收口，终态 %s", s.StateOf())
			}
			seenDenied := false
			for _, msg := range s.CloneHistory() {
				if msg.Role == schema.Tool && strings.Contains(msg.Content, "disapproved") {
					seenDenied = true
				}
			}
			if tc.approve {
				if atomic.LoadInt32(&calls) != 1 {
					t.Fatalf("批准后应执行一次，实得 %d", calls)
				}
				if seenDenied {
					t.Fatal("批准续流不得入拒绝信封")
				}
			} else {
				if atomic.LoadInt32(&calls) != 0 {
					t.Fatalf("拒绝后不得执行，实得 %d", calls)
				}
				if !seenDenied {
					t.Fatal("拒绝信封应入史（模型可见可自纠）")
				}
			}
			assertPostUnchanged(t, hc, "write_tool", tc.postFinal)
		})
	}
}

// TestHookPreOncePlainCall 无挂起的普通调用（回归）：Pre、工具、Post 各一次
// ——判定只在恢复流生效，不碰常规路径。
func TestHookPreOncePlainCall(t *testing.T) {
	var calls int32
	wt := gateWriteTool(t, "write_tool", &calls)
	hc := newHookCounter()
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Hooks = hc.hooks()
		o.NewModel = factoryOf(hooksTurnModel(tcOf("c1", "write_tool", `{}`)))
	})
	s := m.Registry().Create("张三", "写", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "写一个", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("应正常收口，终态 %s", s.StateOf())
	}
	if got := hc.preOf("write_tool"); got != 1 {
		t.Fatalf("普通调用 Pre 应恰跑一次，实得 %d", got)
	}
	if got := len(hc.postOf("write_tool")); got != 1 {
		t.Fatalf("普通调用 Post 应恰跑一次，实得 %d", got)
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("工具应执行一次，实得 %d", calls)
	}
}

// TestHookPreDenyBeforeSuspend 不新增放宽分支：挂起前那次 Pre 的拒绝照常拦下
// 调用——不弹审批卡（Pre 先于审批决策）、工具不执行、拒绝信封入史。
func TestHookPreDenyBeforeSuspend(t *testing.T) {
	var calls int32
	var pre atomic.Int32
	wt := gateWriteTool(t, "write_tool", &calls)
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.Hooks = &ToolHooks{Pre: func(ToolHookCall) error {
			pre.Add(1)
			return errors.New("策略拦截")
		}}
		o.NewModel = factoryOf(hooksTurnModel(tcOf("c1", "write_tool", `{}`)))
	})
	s := m.Registry().Create("张三", "写", "manual", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	var carded bool
	m.Run(context.Background(), s, "写一个", nil, func(ev session.Event) {
		if ev.Event == contract.EvApprovalRequest {
			carded = true
		}
	})
	waitTitleFlight(t, s)
	if carded {
		t.Fatal("Pre 拒绝先于审批决策：不得弹审批卡")
	}
	if got := pre.Load(); got != 1 {
		t.Fatalf("Pre 应恰跑一次，实得 %d", got)
	}
	if atomic.LoadInt32(&calls) != 0 {
		t.Fatalf("Pre 拒绝后工具不得执行，实得 %d", calls)
	}
	if s.StateOf() != session.StateEnded {
		t.Fatalf("拒绝信封回喂后应正常收口，终态 %s", s.StateOf())
	}
	seenDeny := false
	for _, msg := range s.CloneHistory() {
		if msg.Role == schema.Tool && strings.Contains(msg.Content, "pre-hook") {
			seenDeny = true
		}
	}
	if !seenDeny {
		t.Fatal("Pre 拒绝信封应入史")
	}
}

// askProbeState 自挂起探针的中断保存态（过 checkpoint 须 gob 注册）。
type askProbeState struct{ Q string }

func init() { einoext.RegisterSuspendState[askProbeState]() }

// askProbeTool 非审批类挂起探针（ask_user 同构：工具自行上抛 Suspend，续流
// 读恢复态走续跑分支）。Info 取 AskCard——引擎按提问卡挂起，answer 端点续流。
type askProbeTool struct {
	suspended int32 // 上抛挂起次数
	resumed   int32 // 续跑分支次数
}

func (p *askProbeTool) Info() *contract.ToolInfo {
	return &contract.ToolInfo{Name: "ask_probe", Desc: "自挂起探针", Behavior: contract.BehaviorRead}
}

func (p *askProbeTool) Invoke(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	if _, ok := contract.ResumeStateOf(ctx); ok {
		atomic.AddInt32(&p.resumed, 1)
		return json.RawMessage(`{"ok":true,"v":"resumed"}`), nil
	}
	atomic.AddInt32(&p.suspended, 1)
	return nil, &contract.Suspend{
		Info:  contract.AskCard{Question: "继续？", AllowFreeText: true},
		State: askProbeState{Q: "继续？"},
	}
}

// TestHookPreOnceNonApprovalSuspend 非审批类挂起：不变量属于钩子面本身，不
// 分挂起种类——工具自行挂起（提问类）的续流重放同样不重跑 Pre。
func TestHookPreOnceNonApprovalSuspend(t *testing.T) {
	probe := &askProbeTool{}
	hc := newHookCounter()
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{probe} }
		o.Hooks = hc.hooks()
		o.NewModel = factoryOf(hooksTurnModel(tcOf("c1", "ask_probe", `{}`)))
	})
	s := m.Registry().Create("张三", "问", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	var asked bool
	m.Run(context.Background(), s, "问一下", nil, func(ev session.Event) {
		if ev.Event == contract.EvAskRequest {
			asked = true
		}
	})
	t.Cleanup(func() { stopApprovalTimer(s.SID) })
	if !asked {
		t.Fatal("夹具自检：首轮应挂起提问")
	}
	if got := hc.preOf("ask_probe"); got != 1 {
		t.Fatalf("挂起前 Pre 应恰跑一次，实得 %d", got)
	}
	m.Resume(context.Background(), s, func(session.Event) {})
	waitTitleFlight(t, s)
	if got := hc.preOf("ask_probe"); got != 1 {
		t.Fatalf("非审批挂起的续流重放同样不得重跑 Pre，实得 %d", got)
	}
	if atomic.LoadInt32(&probe.suspended) != 1 || atomic.LoadInt32(&probe.resumed) != 1 {
		t.Fatalf("应挂起一次、续跑一次，实得 suspended=%d resumed=%d", probe.suspended, probe.resumed)
	}
	if s.StateOf() != session.StateEnded {
		t.Fatalf("续流后应正常收口，终态 %s", s.StateOf())
	}
	assertPostUnchanged(t, hc, "ask_probe", "resumed")
}

// TestHookPreOnceParallelCalls 并行调用：同一条消息两个工具调用、其中一个
// 挂起审批。续流只重放挂起的那个（已执行完的调用不重入），各调用的 Pre 都
// 恰一次——与上游一致（并行组内各调用各跑一次 Pre、审批在各自调用内等待）。
func TestHookPreOnceParallelCalls(t *testing.T) {
	var reads, writes int32
	rt := gateWriteTool(t, "read_tool", &reads)
	wt := gateWriteTool(t, "write_tool", &writes)
	hc := newHookCounter()
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{rt, wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.Hooks = hc.hooks()
		o.NewModel = factoryOf(hooksTurnModel(
			tcOf("c1", "read_tool", `{}`),
			tcOf("c2", "write_tool", `{}`),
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
	for _, name := range []string{"read_tool", "write_tool"} {
		if got := hc.preOf(name); got != 1 {
			t.Fatalf("%s 的 Pre 应恰跑一次（并行组内各调用各一次），实得 %d", name, got)
		}
	}
	if atomic.LoadInt32(&reads) != 1 || atomic.LoadInt32(&writes) != 1 {
		t.Fatalf("两个工具应各执行一次（已执行的不重入），实得 read=%d write=%d", reads, writes)
	}
	if got := len(hc.postOf("read_tool")); got != 1 {
		t.Fatalf("已执行完的调用续流时不得重入（read 的 Post 应一次），实得 %d", got)
	}
	assertPostUnchanged(t, hc, "write_tool", `"ok":true`)
}

// TestHookPreOnceParallelBothSuspend 并行调用且都挂起审批（合并决议卡 N 项）：
// 两个调用都在续流时重放，Pre 各恰一次。
func TestHookPreOnceParallelBothSuspend(t *testing.T) {
	var a, b int32
	wa := gateWriteTool(t, "write_a", &a)
	wb := gateWriteTool(t, "write_b", &b)
	hc := newHookCounter()
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wa, wb} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_a": true, "write_b": true}}
		o.Hooks = hc.hooks()
		o.NewModel = factoryOf(hooksTurnModel(
			tcOf("c1", "write_a", `{}`),
			tcOf("c2", "write_b", `{}`),
		))
	})
	s := m.Registry().Create("张三", "双写", "manual", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	card := runUntilApproval(t, m, s, "写两个")
	if len(card.Items) != 2 {
		t.Fatalf("夹具自检：两个写调用应合并为一卡两项，实得 %d", len(card.Items))
	}
	for _, it := range card.Items {
		s.SetDecisionFor(it.ItemID, contract.ApprovalDecision{Approve: true})
	}
	m.Resume(context.Background(), s, func(session.Event) {})
	waitTitleFlight(t, s)

	if s.StateOf() != session.StateEnded {
		t.Fatalf("续流后应正常收口，终态 %s", s.StateOf())
	}
	for _, name := range []string{"write_a", "write_b"} {
		if got := hc.preOf(name); got != 1 {
			t.Fatalf("%s 的 Pre 应恰跑一次，实得 %d", name, got)
		}
		assertPostUnchanged(t, hc, name, `"ok":true`)
	}
	if atomic.LoadInt32(&a) != 1 || atomic.LoadInt32(&b) != 1 {
		t.Fatalf("两个工具应各执行一次，实得 a=%d b=%d", a, b)
	}
}

// TestHookPreRunsForNewCallAfterResume 跳过只限重放那一次：续流后模型在同一轮
// 里发起的**新调用**照常过 Pre（各调用各一次）——防恢复态泄漏到后续调用造成
// 过度跳过。剧本：c1 挂起 → 批准续流 → 模型再发 c2 → 再次挂起 → 批准续流 → 收口。
func TestHookPreRunsForNewCallAfterResume(t *testing.T) {
	var calls int32
	wt := gateWriteTool(t, "write_tool", &calls)
	hc := newHookCounter()
	ids := []string{"c1", "c2"}
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n <= len(ids) {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{tcOf(ids[n-1], "write_tool", `{}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.Hooks = hc.hooks()
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "连写", "manual", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	card := runUntilApproval(t, m, s, "写两个")
	for _, it := range card.Items {
		s.SetDecisionFor(it.ItemID, contract.ApprovalDecision{Approve: true})
	}
	m.Resume(context.Background(), s, func(session.Event) {})
	waitTitleFlight(t, s)
	items := s.PendingItems()
	if s.StateOf() != session.StatePendingApproval || len(items) != 1 {
		t.Fatalf("夹具自检：续流后的新调用应再次挂起审批，实得 state=%s items=%v", s.StateOf(), items)
	}
	if got := hc.preOf("write_tool"); got != 2 {
		t.Fatalf("c1 重放不重跑、新调用 c2 跑一次——此处应共两次，实得 %d", got)
	}
	s.SetDecisionFor(items[0], contract.ApprovalDecision{Approve: true})
	m.Resume(context.Background(), s, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("应正常收口，终态 %s", s.StateOf())
	}
	if got := hc.preOf("write_tool"); got != 2 {
		t.Fatalf("两次调用 Pre 各一次、重放不重跑，实得 %d", got)
	}
	if atomic.LoadInt32(&calls) != 2 {
		t.Fatalf("两个调用应各执行一次，实得 %d", calls)
	}
}

// TestHookPreOnceAfterRestart 进程重启后的 checkpoint 重放：挂起态经 checkpoint
// 落盘，同 store 重建引擎（注册表从盘恢复）后续流——重放同样不重跑 Pre（Pre
// 在挂起前那个进程里已经跑过；计数器跨引擎重建存续）。
func TestHookPreOnceAfterRestart(t *testing.T) {
	var calls int32
	wt := gateWriteTool(t, "write_tool", &calls)
	hc := newHookCounter()
	// 剧本模型建在 mut 之外：mut 每个引擎调用一次，建在里面 = 重启后的引擎拿到
	// 计数从 1 起的新模型、再发一次工具调用（测的就不是重放了）。
	fm := hooksTurnModel(tcOf("c1", "write_tool", `{}`))
	mut := func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.Hooks = hc.hooks()
		o.NewModel = factoryOf(fm)
	}
	st := tstore.New(t.TempDir())
	m1 := newTestManagerOn(t, st, mut)
	s1 := m1.Registry().Create("张三", "写", "manual", contract.UserPrefs{Model: "p/m"})
	s1.SetState(session.StateRunning)
	card := runUntilApproval(t, m1, s1, "写一个")
	waitTitleFlight(t, s1)

	// 模拟重启：同 store 新引擎，会话经 Reattach 从盘续接；决议到达在新进程里。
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
	if got := hc.preOf("write_tool"); got != 1 {
		t.Fatalf("重启后的 checkpoint 重放不得重跑 Pre，实得 %d", got)
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("批准后应执行一次，实得 %d", calls)
	}
	assertPostUnchanged(t, hc, "write_tool", `"ok":true`)
}
