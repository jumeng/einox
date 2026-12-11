package engine

// 审批续流重放只按人的决议——引擎级端到端（设计件
// findings/2026-12-11-replay-honors-decision-design.md；单元面见
// hitl/replaydecision_test.go）。
//
// 剧本：同工具两次调用（a / b）聚成一卡两项 → 挂起期间授权变松 → 登记
// 「批准 a / 拒绝 b」→ Resume 一次 → 看工具实收。修前重放重算判定，十种变松
// 里九种越过拒绝（a、b 都执行）；修后只执行 a。被绕过的决议还会残留在会话的
// 决议表里，让该会话后续挂起卡的超时兜底失效（TestReplayDecisionNoResidue）。
//
// 合并卡的逐项混合决议只能走白盒路径登记（SetDecisionFor × N + Resume 一次）：
// 走 Channels().Approve 两次，第二笔拿 ErrNoPendingDecision（既有相邻缺口，
// 不在本缝范围）。

import (
	"context"
	"encoding/json"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/hitl"
	"github.com/jumeng/einox/internal/tstore"
	"github.com/jumeng/einox/session"
)

const (
	replayArgsA = `{"path":"a.md"}`
	replayArgsB = `{"path":"b.md"}`
	replayArgsC = `{"path":"c.md"}`
)

// decideApproveARejectB 按挂起项入参登记「批准 a / 拒绝 b」（白盒：逐项各登一笔）。
func decideApproveARejectB(s *session.Session) {
	for id, raw := range s.PendingItemArgs() {
		s.SetDecisionFor(id, contract.ApprovalDecision{Approve: raw == replayArgsA, Reason: "不要 b"})
	}
}

// loosenedReplay 一组「挂起期间变松」的端到端场景。on 是「挂起期间才出现」的
// 外部状态开关（外部授权缝的规则放行与否）；setup / loosen 按需读写。
type loosenedReplay struct {
	name   string
	mode   string
	setup  func(o *Options, on *atomic.Bool)                     // 装配期差异（缝 / 名单）
	loosen func(m *Manager, s *session.Session, on *atomic.Bool) // 挂起之后、决议之前
}

// runLoosenedReplay 跑一组场景，回工具实收的入参序列。
func runLoosenedReplay(t *testing.T, c loosenedReplay) []string {
	t.Helper()
	var on atomic.Bool
	wt := &rawWriteTool{name: "write_tool"}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		if c.setup != nil {
			c.setup(o, &on)
		}
		o.NewModel = factoryOf(hooksTurnModel(tcOf("c1", "write_tool", replayArgsA), tcOf("c2", "write_tool", replayArgsB)))
	})
	s := m.Registry().Create("张三", "重放-"+c.name, c.mode, contract.UserPrefs{Model: "p/m"})
	pendingArgsRun(t, m, s, "写两个", 2)
	if c.loosen != nil {
		c.loosen(m, s, &on)
	}
	decideApproveARejectB(s)
	m.Resume(context.Background(), s, func(session.Event) {})
	waitTurnSettled(t, m, s, "续流后应收口")
	return wt.argsSeen()
}

// assertOnlyA 被拒的 b 不得执行：工具实收恰为 [a]。
func assertOnlyA(t *testing.T, name string, got []string) {
	t.Helper()
	if !slices.Equal(got, []string{replayArgsA}) {
		t.Fatalf("%s：挂起期间变松不得越过拒绝——应只执行被批准的 a，工具实收 %q", name, got)
	}
}

// externalGrantSeam 外部授权缝「挂起期间开始放行」的装配（新缝 / 旧缝二选一）。
func externalGrantSeam(argsSeam bool) func(o *Options, on *atomic.Bool) {
	return func(o *Options, on *atomic.Bool) {
		if argsSeam {
			o.ArgsGrantSource = func(SessionBrief, string, json.RawMessage) bool { return on.Load() }
			return
		}
		o.WriteGrantSource = func(SessionBrief, string) bool { return on.Load() }
	}
}

// TestReplayDecisionSessionGrant E1 挂起期间出现会话域授权（写授权 / plan 档轮
// 授权 / 任务期授权）→ 只执行 a。对照 = 什么都不变（修前修后都只执行 a——证明
// 「只执行 a」不是夹具自带的）。
func TestReplayDecisionSessionGrant(t *testing.T) {
	t.Run("对照 无变化", func(t *testing.T) {
		assertOnlyA(t, "无变化", runLoosenedReplay(t, loosenedReplay{name: "无变化", mode: "manual"}))
	})
	write := func(_ *Manager, s *session.Session, _ *atomic.Bool) { s.GrantWrite("write_tool") }
	for _, c := range []loosenedReplay{
		{"manual 会话域写授权", "manual", nil, write},
		{"plan 会话域写授权", "plan", nil, write},
		{"edit 会话域写授权", "edit", nil, write},
		{"plan 轮授权", "plan", nil, func(_ *Manager, s *session.Session, _ *atomic.Bool) { s.GrantTurn() }},
		{"plan 任务期授权", "plan", nil, func(_ *Manager, s *session.Session, _ *atomic.Bool) { s.GrantTask() }},
	} {
		t.Run(c.name, func(t *testing.T) { assertOnlyA(t, c.name, runLoosenedReplay(t, c)) })
	}
}

// TestReplayDecisionExternalGrant E2 挂起期间外部授权缝开始放行（新缝 / 旧缝）
// → 只执行 a。这是现役产品的可达路径：同项目的另一会话在卡上点了「本项目始终
// 允许」，读侧每次咨询都 stat 规则文件——本会话的下一次咨询立即可见。
func TestReplayDecisionExternalGrant(t *testing.T) {
	for _, c := range []loosenedReplay{
		{"manual 新缝放行", "manual", externalGrantSeam(true), nil},
		{"manual 旧缝放行", "manual", externalGrantSeam(false), nil},
		{"plan 新缝放行", "plan", externalGrantSeam(true), nil},
		{"edit 旧缝放行", "edit", externalGrantSeam(false), nil},
	} {
		c.loosen = func(_ *Manager, _ *session.Session, on *atomic.Bool) { on.Store(true) }
		t.Run(c.name, func(t *testing.T) { assertOnlyA(t, c.name, runLoosenedReplay(t, c)) })
	}
}

// TestReplayDecisionModeSwitch E3 挂起期间换档（SteerBy 在挂起态直接换）→ 只
// 执行 a。对照 = 换到 edit：非编辑类工具在 edit 档回落逐审，修前修后都只执行 a。
func TestReplayDecisionModeSwitch(t *testing.T) {
	t.Run("对照 换到 edit", func(t *testing.T) {
		assertOnlyA(t, "换到 edit", runLoosenedReplay(t, loosenedReplay{name: "换到 edit", mode: "manual",
			loosen: func(_ *Manager, s *session.Session, _ *atomic.Bool) { s.SetMode("edit") }}))
	})
	for _, mode := range []string{"auto", "guarded"} {
		c := loosenedReplay{name: "换到 " + mode, mode: "manual",
			loosen: func(_ *Manager, s *session.Session, _ *atomic.Bool) { s.SetMode(mode) }}
		t.Run(c.name, func(t *testing.T) { assertOnlyA(t, c.name, runLoosenedReplay(t, c)) })
	}
}

// TestReplayDecisionForcedCard E4 强制卡与只读豁免：挂起期间强制判定（ArgsForce /
// ArgsForceBy）被撤、或 ArgsSkip 开始放行 → 只执行 a。强制与否以挂起时的判定
// 为准（保存态的 Forced），重放不重算。
func TestReplayDecisionForcedCard(t *testing.T) {
	force := func(byVariant bool) func(o *Options, on *atomic.Bool) {
		return func(o *Options, _ *atomic.Bool) {
			if byVariant {
				o.Approval.ArgsForceBy = map[string]func(string, string) bool{"write_tool": func(string, string) bool { return true }}
				return
			}
			o.Approval.ArgsForce = map[string]func(string) bool{"write_tool": func(string) bool { return true }}
		}
	}
	for _, c := range []loosenedReplay{
		{"auto 强制判定被撤", "auto", force(false),
			func(m *Manager, _ *session.Session, _ *atomic.Bool) { delete(m.Opt.Approval.ArgsForce, "write_tool") }},
		{"auto 按人强制被撤", "auto", force(true),
			func(m *Manager, _ *session.Session, _ *atomic.Bool) { delete(m.Opt.Approval.ArgsForceBy, "write_tool") }},
		{"plan 强制判定被撤 + 轮授权出现", "plan", force(false),
			func(m *Manager, s *session.Session, _ *atomic.Bool) {
				delete(m.Opt.Approval.ArgsForce, "write_tool")
				s.GrantTurn()
			}},
		{"manual 只读豁免出现", "manual",
			func(o *Options, _ *atomic.Bool) { o.Approval.ArgsSkip = map[string]func(string) bool{} },
			func(m *Manager, _ *session.Session, _ *atomic.Bool) {
				m.Opt.Approval.ArgsSkip["write_tool"] = func(string) bool { return true }
			}},
	} {
		t.Run(c.name, func(t *testing.T) { assertOnlyA(t, c.name, runLoosenedReplay(t, c)) })
	}
}

// waitPersistedState 等会话记录在盘上到达给定状态——给「终态由别的 goroutine
// 翻」的路径收尾用（审批超时在计时器 goroutine 里跑完「登记决议 → 事件 →
// 翻终态 → 落盘」）。终态先于落盘可观测：看到终态就返回，t.TempDir 的清理会
// 和那次落盘相撞（`-count=30` 实测 1 次 directory not empty）；waitTurnSettled
// 的「再落一次盘」只在对方已经在写时 join 得到，挡不住「刚翻终态、还没拿写
// 锁」。落盘写的是单个文件，写完不再碰文件系统——盘上记录到达终态即那次写
// 已完成（调用前先 join 标题写：它是另一个会在终态之后落盘的写者）。落盘不是
// 原子写，读到半截按未就绪重试；连续两次读到同一终态才算稳定。
func waitPersistedState(t *testing.T, st session.Store, owner, sid, want string) {
	t.Helper()
	rel := "sessions/" + sid + "/session.json"
	deadline := time.Now().Add(3 * time.Second)
	stable, last := false, ""
	for time.Now().Before(deadline) {
		var rec struct {
			State string `json:"state"`
		}
		raw, ok := st.ReadUserTreeFile(owner, rel)
		if ok && json.Unmarshal(raw, &rec) == nil {
			if rec.State == want && rec.State == last {
				stable = true
				break
			}
			last = rec.State
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !stable {
		t.Fatalf("等待超时：会话记录在盘上应到 %s（末次读到 %q）", want, last)
	}
}

// TestReplayDecisionNoResidue E5 连带后果：决议被消费、无残留。残留的决议会让
// ClearPendingIf 让位（它见决议表非空即认为「决议已到达」）——该会话后续所有
// 挂起卡的超时兜底全部失效。
//
// 剧本：第一张卡（a / b）挂起 → 新缝放行 a、b（c 永远要审）→ 批 a 拒 b →
// Resume → 第二次模型调用发 c → 第二张卡挂起 → 等超时。修前 b 的重放免审直落、
// 拒绝决议残留在决议表里，第二张卡过了超时点仍停在挂起态。
func TestReplayDecisionNoResidue(t *testing.T) {
	old := approvalTimeout
	approvalTimeout = 300 * time.Millisecond
	t.Cleanup(func() { approvalTimeout = old })

	var on atomic.Bool
	wt := &rawWriteTool{name: "write_tool"}
	st := tstore.New(t.TempDir())
	m := newTestManagerOn(t, st, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.ArgsGrantSource = func(_ SessionBrief, _ string, args json.RawMessage) bool {
			return string(args) != replayArgsC && on.Load() // 放行 a / b；c 永远要审
		}
		o.NewModel = factoryOf(&scriptedModel{onStream: func(n int, send func(*schema.Message)) {
			switch n {
			case 1:
				send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
					tcOf("c1", "write_tool", replayArgsA), tcOf("c2", "write_tool", replayArgsB)}})
			case 2:
				send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{tcOf("c3", "write_tool", replayArgsC)}})
			default:
				send(&schema.Message{Role: schema.Assistant, Content: "完成"})
			}
		}})
	})
	s := m.Registry().Create("张三", "残留", "manual", contract.UserPrefs{Model: "p/m"})
	pendingArgsRun(t, m, s, "写两个", 2)
	waitTitleFlight(t, s)
	on.Store(true)
	decideApproveARejectB(s)
	m.Resume(context.Background(), s, func(session.Event) {})
	waitFor(t, "第二次调用应再次挂起（第二张卡）", func() bool {
		return s.StateOf() == session.StatePendingApproval && countApprovals(s) == 2
	})
	// 超时兜底：到点仍无决议 → 自动拒绝 → 终态。决议表里若有上一张卡留下的
	// 残留，ClearPendingIf 让位，卡停在挂起态——waitFor 在此超时。
	waitFor(t, "第二张卡超时兜底应翻终态", func() bool { return s.StateOf() == session.StateEnded })
	waitTitleFlight(t, s)
	waitPersistedState(t, st, s.Owner, s.SID, session.StateEnded)
	assertOnlyA(t, "残留", wt.argsSeen())
	timedOut := false
	for _, ev := range s.SnapshotEvents() {
		if ev.Event == contract.EvApprovalTimeout {
			timedOut = true
		}
	}
	if !timedOut {
		t.Fatal("第二张卡的超时兜底应落 approval_timeout 事件")
	}
}

// TestReplayDecisionAfterRestart E7 重启续接同律：挂起态经 checkpoint 落盘，
// 同 store 重建引擎（注册表从盘恢复）后续流。「挂起 → 重启 → 规则变松 → 决议
// → 续流」——决议到达在新进程里。剧本模型建在 mut 之外：重启后的引擎再拿到
// 一个从 1 起的新模型，测的就不是重放了。
func TestReplayDecisionAfterRestart(t *testing.T) {
	var on atomic.Bool
	wt := &rawWriteTool{name: "write_tool"}
	fm := hooksTurnModel(tcOf("c1", "write_tool", replayArgsA), tcOf("c2", "write_tool", replayArgsB))
	mut := func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.ArgsGrantSource = func(SessionBrief, string, json.RawMessage) bool { return on.Load() }
		o.NewModel = factoryOf(fm)
	}
	st := tstore.New(t.TempDir())
	m1 := newTestManagerOn(t, st, mut)
	s1 := m1.Registry().Create("张三", "重启重放", "manual", contract.UserPrefs{Model: "p/m"})
	pendingArgsRun(t, m1, s1, "写两个", 2)
	waitTitleFlight(t, s1)

	// 模拟重启：同 store 新引擎，会话经 Reattach 从盘续接。
	m2 := newTestManagerOn(t, st, mut)
	s2 := m2.Registry().Reattach(s1.Owner, s1.SID)
	if s2 == nil || s2.StateOf() != session.StatePendingApproval || len(s2.PendingItemArgs()) != 2 {
		t.Fatalf("夹具自检：重启后应续接挂起会话（两项挂起），实得 %v", s2)
	}
	t.Cleanup(func() { stopApprovalTimer(s2.SID) })
	on.Store(true) // 新进程里规则开始放行
	decideApproveARejectB(s2)
	m2.Resume(context.Background(), s2, func(session.Event) {})
	waitTurnSettled(t, m2, s2, "重启后批准续流应收口")
	assertOnlyA(t, "重启重放", wt.argsSeen())
}
