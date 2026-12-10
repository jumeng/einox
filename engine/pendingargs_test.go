package engine

// 挂起项入参映射（Session.PendingItemArgs）端到端回归——设计件
// findings/2026-12-11-args-grant-source-design.md：泵发卡时把「挂起项 → 入参
// 原文」随会话登记（与 PendingItemTools 同键、同生命周期），给「本项目始终
// 允许」的决议端点按入参建规则用；不进事件载荷。
// ① 单卡：恰一项、值 = 入参原文、与 PendingItemTools 同键；快照是副本；
// ② 合并卡：两项各归各的入参；③ 落盘 → 换一个注册表从盘上恢复后仍在；
// ④ 续流 / 超时后清空；⑤ approval_request 载荷不含入参原文 JSON 串。
// 三处清挂起点、盘面形态与旧记录兼容的白盒测试在 session 包。

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/hitl"
	"github.com/jumeng/einox/internal/tstore"
	"github.com/jumeng/einox/session"
)

const (
	pendingRawA = `{ "path" : "a.md" , "n" : 1 }` // 模型给的原文:带空格、键序特定
	pendingRawB = `{"path":"b.md"}`
)

// sameKeys 两个映射的键集合相同。
func sameKeys(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if _, ok := b[k]; !ok {
			return false
		}
	}
	return true
}

// waitTurnSettled 等执行体收尾，并把在途的那次落盘 join 掉。终态（State=
// ended）先于最后那次落盘可观测——只等终态就返回，t.TempDir 的清理会和
// 那次落盘撞（审批超时路径实测 60 次里 1 次 `directory not empty`：超时在
// 计时器 goroutine 里跑完「登记决议 → 事件 → 终态落盘」才结束）。落盘全程
// 持会话写锁——这里再落一次，拿到锁时前一次已写完。
func waitTurnSettled(t *testing.T, m *Manager, s *session.Session, what string) {
	t.Helper()
	waitFor(t, what, func() bool { return s.StateOf() == session.StateEnded })
	waitTitleFlight(t, s)
	m.Registry().Persist(s)
}

// pendingArgsRun 跑首轮到审批挂起并停表（自检：发了一卡 wantItems 项）。
func pendingArgsRun(t *testing.T, m *Manager, s *session.Session, prompt string, wantItems int) {
	t.Helper()
	var items int
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, prompt, nil, func(ev session.Event) {
		if ev.Event == contract.EvApprovalRequest {
			items = len(ev.Data.(contract.ApprovalReq).Items)
		}
	})
	t.Cleanup(func() { stopApprovalTimer(s.SID) })
	if items != wantItems {
		t.Fatalf("夹具自检：应发一卡 %d 项，实得 %d 项", wantItems, items)
	}
}

// pendingArgsMergedSetup 双写工具并发中断挂起（manual 档一轮两调用，入参互不
// 相同），返回管理器 / 会话 / 两个工具桩。
func pendingArgsMergedSetup(t *testing.T, st session.Store) (*Manager, *session.Session, *rawWriteTool, *rawWriteTool) {
	t.Helper()
	wa, wb := &rawWriteTool{name: "write_a"}, &rawWriteTool{name: "write_b"}
	m := newTestManagerOn(t, st, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wa, wb} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_a": true, "write_b": true}}
		o.NewModel = factoryOf(hooksTurnModel(tcOf("ca", "write_a", pendingRawA), tcOf("cb", "write_b", pendingRawB)))
	})
	s := m.Registry().Create("张三", "双写", "manual", contract.UserPrefs{Model: "p/m"})
	pendingArgsRun(t, m, s, "写两个", 2)
	return m, s, wa, wb
}

// TestPendingItemArgsSingleCard ① 单卡：恰一项、值是这次调用的入参原文（不是
// 摘要，也不是重新序列化的）、与 PendingItemTools 同键；快照是副本——调用方
// 改它影响不到会话域。
func TestPendingItemArgsSingleCard(t *testing.T) {
	wt := &rawWriteTool{name: "write_tool"}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.NewModel = factoryOf(hooksTurnModel(tcOf("c1", "write_tool", pendingRawA)))
	})
	s := m.Registry().Create("张三", "写一个", "manual", contract.UserPrefs{Model: "p/m"})
	pendingArgsRun(t, m, s, "写一个", 1)
	items := s.PendingItems()
	if len(items) != 1 {
		t.Fatalf("夹具自检：应有一项挂起项，实得 %v", items)
	}
	item := items[0]
	args, tools := s.PendingItemArgs(), s.PendingItemTools()
	if len(args) != 1 || args[item] != pendingRawA {
		t.Fatalf("挂起项入参应是这次调用的原文 %q，实得 %v", pendingRawA, args)
	}
	if tools[item] != "write_tool" || !sameKeys(args, tools) {
		t.Fatalf("入参映射应与工具映射同键：args=%v tools=%v", args, tools)
	}
	args[item] = "改坏了"
	delete(args, item)
	if got := s.PendingItemArgs()[item]; got != pendingRawA {
		t.Fatalf("快照应是副本（改快照影响不到会话域），实得 %q", got)
	}
	if got := wt.argsSeen(); len(got) != 0 {
		t.Fatalf("挂起期不得执行写工具，实收 %q", got)
	}
}

// TestPendingItemArgsMergedCard ② 合并卡：两项各归各的入参（两个调用入参形态
// 不同，错位即红）。项序不进断言——按工具名配对。
func TestPendingItemArgsMergedCard(t *testing.T) {
	_, s, _, _ := pendingArgsMergedSetup(t, tstore.New(t.TempDir()))
	args, tools := s.PendingItemArgs(), s.PendingItemTools()
	if len(args) != 2 || !sameKeys(args, tools) {
		t.Fatalf("合并卡两项都应登记、与工具映射同键：args=%v tools=%v", args, tools)
	}
	want := map[string]string{"write_a": pendingRawA, "write_b": pendingRawB}
	for id, tool := range tools {
		if args[id] != want[tool] {
			t.Fatalf("项 %s（%s）的入参应 = 模型给的 %q，实得 %q", id, tool, want[tool], args[id])
		}
	}
}

// TestPendingItemArgsPersistedAcrossReattach ③ 落盘：泵挂起时的落盘就带上入
// 参映射——同一 store 上换一个注册表从盘续接（模拟进程重启，不显式 Persist，
// 走真实路径）仍在，且与工具映射同键。不落盘的话，重启后的「本项目始终
// 允许」只能退化成整工具规则，或者干脆拒绝。
func TestPendingItemArgsPersistedAcrossReattach(t *testing.T) {
	st := tstore.New(t.TempDir())
	_, s, _, _ := pendingArgsMergedSetup(t, st)
	before := s.PendingItemArgs()
	restored := session.NewRegistry(st).Reattach(s.Owner, s.SID)
	if restored == nil {
		t.Fatal("Reattach 应续接挂起中的会话")
	}
	if st := restored.StateOf(); st != session.StatePendingApproval {
		t.Fatalf("夹具自检：续接后应仍在挂起态，实得 %s", st)
	}
	after, tools := restored.PendingItemArgs(), restored.PendingItemTools()
	if !sameKeys(after, before) {
		t.Fatalf("重启续接后挂起项入参应仍在：before=%v after=%v", before, after)
	}
	for id, raw := range before {
		if after[id] != raw {
			t.Fatalf("项 %s 的入参应原样带回：%q，实得 %q", id, raw, after[id])
		}
	}
	if !sameKeys(after, tools) {
		t.Fatalf("续接后入参映射应与工具映射同键：args=%v tools=%v", after, tools)
	}
}

// TestPendingItemArgsClearedOnResume ④ 续流收束后清空（批准与拒绝两条续流
// 同律——挂起态解除即不留陈旧入参）。
func TestPendingItemArgsClearedOnResume(t *testing.T) {
	for _, tc := range []struct {
		name    string
		approve bool
	}{{"批准续流", true}, {"拒绝续流", false}} {
		t.Run(tc.name, func(t *testing.T) {
			m, s, _, _ := pendingArgsMergedSetup(t, tstore.New(t.TempDir()))
			if got := len(s.PendingItemArgs()); got != 2 {
				t.Fatalf("夹具自检：挂起期应有两项入参，实得 %d 项", got)
			}
			if err := m.Channels().Approve(s.SID, "", nil, contract.ApprovalDecision{Approve: tc.approve}); err != nil {
				t.Fatalf("决议应成功：%v", err)
			}
			waitTurnSettled(t, m, s, "续流后应收口")
			if got := s.PendingItemArgs(); len(got) != 0 {
				t.Fatalf("续流收束后挂起项入参应清空，实得 %v", got)
			}
		})
	}
}

// TestPendingItemArgsClearedOnTimeout ④ 超时清挂起后清空（超时批量拒走
// ClearPendingIf——漏清就是陈旧入参：下一张卡决议时可能拿到上一张卡的入参）。
func TestPendingItemArgsClearedOnTimeout(t *testing.T) {
	old := approvalTimeout
	approvalTimeout = 300 * time.Millisecond
	t.Cleanup(func() { approvalTimeout = old })

	wa, wb := &rawWriteTool{name: "write_a"}, &rawWriteTool{name: "write_b"}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wa, wb} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_a": true, "write_b": true}}
		o.NewModel = factoryOf(hooksTurnModel(tcOf("ca", "write_a", pendingRawA), tcOf("cb", "write_b", pendingRawB)))
	})
	s := m.Registry().Create("张三", "双写", "manual", contract.UserPrefs{Model: "p/m"})
	pendingArgsRun(t, m, s, "写两个", 2)
	if got := len(s.PendingItemArgs()); got != 2 {
		t.Fatalf("夹具自检：挂起期应有两项入参，实得 %d 项", got)
	}
	waitTurnSettled(t, m, s, "超时应自动拒绝终态")
	if got := s.PendingItemArgs(); len(got) != 0 {
		t.Fatalf("超时清挂起后挂起项入参应清空，实得 %v", got)
	}
}

// TestPendingItemArgsNotInEventPayload ⑤ 事件面零变化：登记面拿得到原文，
// approval_request 载荷里没有——没有 args / pending_args 键（顶层与逐项），不
// 含原文（标记放在 note 的第 120 个字符之后：摘要里字符串值截 40 字符，标记
// 不可能经摘要漏进载荷；另查原文 JSON 串本身的转义形态）。事件面照旧出
// plan[].summary 摘要。
func TestPendingItemArgsNotInEventPayload(t *testing.T) {
	const marker = "PENDING-ARGS-MUST-STAY-OFF-THE-EVENT-STREAM"
	raw := `{"path":"secret.txt","note":"` + strings.Repeat("x", 120) + marker + `"}`
	wt := &rawWriteTool{name: "write_tool"}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.NewModel = factoryOf(hooksTurnModel(tcOf("c1", "write_tool", raw)))
	})
	s := m.Registry().Create("张三", "写一个", "manual", contract.UserPrefs{Model: "p/m"})
	var payload []byte
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "写一个", nil, func(ev session.Event) {
		if ev.Event == contract.EvApprovalRequest {
			payload, _ = json.Marshal(ev.Data)
		}
	})
	t.Cleanup(func() { stopApprovalTimer(s.SID) })
	if args := s.PendingItemArgs(); len(args) != 1 || args[s.PendingItems()[0]] != raw {
		t.Fatalf("夹具自检：登记面应拿得到入参原文，实得 %v", args)
	}
	if len(payload) == 0 {
		t.Fatal("夹具自检：应发出一条 approval_request 事件")
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(payload, &doc); err != nil {
		t.Fatalf("事件载荷应是合法 JSON：%v（%s）", err, payload)
	}
	for _, key := range []string{"args", "pending_args", "pending_tools"} {
		if _, ok := doc[key]; ok {
			t.Fatalf("事件载荷不得带 %s 键：%s", key, payload)
		}
	}
	var items []map[string]json.RawMessage
	_ = json.Unmarshal(doc["items"], &items)
	for i, it := range items {
		if _, ok := it["args"]; ok {
			t.Fatalf("事件载荷第 %d 项不得带 args 键：%s", i, payload)
		}
	}
	if strings.Contains(string(payload), marker) {
		t.Fatalf("事件载荷不得含入参原文：%s", payload)
	}
	if strings.Contains(string(payload), `\"path\":\"secret.txt\"`) {
		t.Fatalf("事件载荷不得含入参原文 JSON 串：%s", payload)
	}
	var plan []contract.PlanItem
	_ = json.Unmarshal(doc["plan"], &plan)
	if len(plan) == 0 || !strings.Contains(plan[0].Summary, "secret.txt") {
		t.Fatalf("事件面应照旧带 plan[].summary 摘要：%s", payload)
	}
}
