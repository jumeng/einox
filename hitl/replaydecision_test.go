package hitl

// 审批续流重放只按人的决议（设计件 findings/2026-12-11-replay-honors-decision-design.md）。
//
// 缺口：重放是「同一次工具调用」的 checkpoint 重入，Invoke 整个重跑——修前判定
// （ArgsForceBy → ArgsForce → ArgsSkip → needsApproval）排在恢复流之前，挂起期间
// 授权只要变松，重放就被判成免审直接执行、不消费决议：人在卡上点了拒绝，被拒的
// 调用照样执行；被绕过的决议还残留在会话里（让该会话后续挂起卡的超时兜底失效）。
// 对位上游：权限确认是 await 式——人应答之后放行 / 拒绝的是同一次调用，不重新
// 过规则（core/src/tool/executor/permission-flow.ts:373-413，call-runner.ts:406）。
//
// H1–H3 缺口本体（旧缝 / 新缝 / 会话域授权在挂起后放行 + 拒绝决议 → 不执行）；
// H4 重放不重算判定（判定缝零调用、用保存态入参）；H5 续流语义不变；H6 旧单卡
// 保存态；H7 他源恢复态逐项不变；H8 强制卡只按决议。另钉首次调用的判定顺序
// （入口判定只在「恢复态是本包装的 approvalState」时改变控制流）。

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/jumeng/einox/contract"
)

// replayTool 记录实收调用的工具桩：次数 = 执行了几次，入参 = 用哪份参数执行的。
type replayTool struct {
	name string
	seen []string
}

func (r *replayTool) Info() *contract.ToolInfo {
	return &contract.ToolInfo{Name: r.name, Desc: "stub"}
}

func (r *replayTool) Invoke(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
	r.seen = append(r.seen, string(args))
	return json.RawMessage(`{}`), nil
}

// pendingItem 本包装挂起项的标识（保存态与决议槽共用）。
const pendingItem = "i1"

// replayWith 「本包装挂起过（保存态带项标识）→ 项上登记 dec（nil = 无决议）→
// 重放」。mode / cfg / src 描述挂起之后、重放之前的授权状态（各场景自己给）。
func replayWith(mode string, cfg ApprovalConfig, src *stubDecisions, dec *contract.ApprovalDecision) (*replayTool, string, error) {
	src.byItem = map[string]*contract.ApprovalDecision{}
	if dec != nil {
		src.byItem[pendingItem] = dec
	}
	tool := &replayTool{name: "delete_file"}
	wrapped := WrapTools([]contract.Tool{tool}, src, mode, cfg)
	ctx := contract.WithResumeState(context.Background(), approvalState{Args: `{}`, ItemID: pendingItem})
	out, err := wrapped[0].Invoke(ctx, json.RawMessage(`{}`))
	return tool, string(out), err
}

// assertRejected 重放按拒绝决议收场：内层零执行、不上抛、回喂 ok=false 的
// disapproved 信封带理由、决议被取走。
func assertRejected(t *testing.T, tool *replayTool, out string, err error, src *stubDecisions, reason string) {
	t.Helper()
	if len(tool.seen) != 0 {
		t.Fatalf("被拒的重放不得执行，实得 %d 次（实收 %q）", len(tool.seen), tool.seen)
	}
	if err != nil {
		t.Fatalf("拒绝应回喂信封不上抛：%v", err)
	}
	var env map[string]any
	if json.Unmarshal([]byte(out), &env) != nil {
		t.Fatalf("拒绝信封应为合法 JSON：%s", out)
	}
	if ok, _ := env["ok"].(bool); ok || !strings.Contains(out, "disapproved") || !strings.Contains(out, reason) {
		t.Fatalf("拒绝应回喂带理由 %q 的 disapproved 信封，实得 %s", reason, out)
	}
	if len(src.byItem) != 0 {
		t.Fatalf("决议应被取走（残留会让会话后续挂起卡的超时兜底失效），实得 %v", src.byItem)
	}
}

// replayRejected replayWith 的拒绝形态（项上登记拒绝决议「不要执行」）。
func replayRejected(mode string, cfg ApprovalConfig, src *stubDecisions) (*replayTool, string, error) {
	return replayWith(mode, cfg, src, &contract.ApprovalDecision{Approve: false, Reason: "不要执行"})
}

// TestReplayHonorsDecisionLegacyGrant H1 缺口本体（旧缝）：挂起之后
// WriteGrantSource 开始放行（另一会话点了「本项目始终允许」），项上的决议是
// 拒绝 → 重放只按决议：不执行、回喂 disapproved。manual / plan / edit 三个
// 回落分支同律。
func TestReplayHonorsDecisionLegacyGrant(t *testing.T) {
	for _, mode := range []string{"manual", "plan", "edit"} {
		t.Run(mode, func(t *testing.T) {
			cfg := testConfig()
			cfg.WriteGrantSource = func(string) bool { return true } // 挂起之后整工具放行
			src := &stubDecisions{}
			tool, out, err := replayRejected(mode, cfg, src)
			assertRejected(t, tool, out, err, src, "不要执行")
		})
	}
}

// TestReplayHonorsDecisionArgsGrant H2 缺口本体（新缝）：同 H1，挂起之后
// ArgsGrantSource 开始放行。
func TestReplayHonorsDecisionArgsGrant(t *testing.T) {
	for _, mode := range []string{"manual", "plan", "edit"} {
		t.Run(mode, func(t *testing.T) {
			cfg := testConfig()
			cfg.ArgsGrantSource = func(_, _ string) bool { return true }
			src := &stubDecisions{}
			tool, out, err := replayRejected(mode, cfg, src)
			assertRejected(t, tool, out, err, src, "不要执行")
		})
	}
}

// TestReplayHonorsDecisionSessionGrant H3 缺口本体（会话域授权）：挂起之后
// 出现会话域写授权（「本会话内始终允许」）/ plan 档轮授权 / 任务期授权——
// needsApproval 先看这些、后问外部缝，它们命中同样让修前的重放免审直落。
func TestReplayHonorsDecisionSessionGrant(t *testing.T) {
	cases := []struct {
		name string
		mode string
		src  *stubDecisions
	}{
		{"manual 会话域写授权", "manual", &stubDecisions{grants: map[string]bool{"delete_file": true}}},
		{"edit 会话域写授权", "edit", &stubDecisions{grants: map[string]bool{"delete_file": true}}},
		{"plan 会话域写授权", "plan", &stubDecisions{grants: map[string]bool{"delete_file": true}}},
		{"plan 轮授权", "plan", &stubDecisions{granted: true}},
		{"plan 任务期授权", "plan", &stubDecisions{taskGrant: true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tool, out, err := replayRejected(c.mode, testConfig(), c.src)
			assertRejected(t, tool, out, err, c.src, "不要执行")
		})
	}
}

// TestReplaySkipsJudgement H4 重放不重算判定：五个判定缝（ArgsForceBy /
// ArgsForce / ArgsSkip / ArgsGrantSource / WriteGrantSource）在重放时零调用，
// 执行用的是保存态入参（不是重放时带的）。对照 = 同一份配置下的首次调用把五个
// 缝按序问到（计数器接上了，且首次调用的判定顺序没被入口判定挪动）。
func TestReplaySkipsJudgement(t *testing.T) {
	const saved = `{ "path" : "a.md" }`
	const replay = `{"path":"a.md"}` // 与保存态入参不同：用哪份执行，看工具实收
	var order []string
	cfg := testConfig()
	cfg.ArgsForceBy = map[string]func(string, string) bool{"delete_file": func(string, string) bool {
		order = append(order, "ArgsForceBy")
		return false
	}}
	cfg.ArgsForce = map[string]func(string) bool{"delete_file": func(string) bool {
		order = append(order, "ArgsForce")
		return false
	}}
	cfg.ArgsSkip["delete_file"] = func(string) bool {
		order = append(order, "ArgsSkip")
		return false
	}
	cfg.ArgsGrantSource = func(_, _ string) bool {
		order = append(order, "ArgsGrantSource")
		return false
	}
	cfg.WriteGrantSource = func(string) bool {
		order = append(order, "WriteGrantSource")
		return false
	}
	src := &stubDecisions{}
	tool := &replayTool{name: "delete_file"}
	wrapped := WrapTools([]contract.Tool{tool}, src, "manual", cfg)

	_, err := wrapped[0].Invoke(context.Background(), json.RawMessage(saved))
	if _, ok := err.(*contract.Suspend); !ok {
		t.Fatalf("首次调用应挂起，得到：%v", err)
	}
	if want := []string{"ArgsForceBy", "ArgsForce", "ArgsSkip", "ArgsGrantSource", "WriteGrantSource"}; !slices.Equal(order, want) {
		t.Fatalf("首次调用应按序问到五个判定缝，实得 %q", order)
	}
	order = nil

	src.byItem = map[string]*contract.ApprovalDecision{pendingItem: {Approve: true}}
	ctx := contract.WithResumeState(context.Background(), approvalState{Args: saved, ItemID: pendingItem})
	if _, err := wrapped[0].Invoke(ctx, json.RawMessage(replay)); err != nil {
		t.Fatalf("批准的重放应执行不上抛：%v", err)
	}
	if len(order) != 0 {
		t.Fatalf("重放不得重算判定，实得调用 %q", order)
	}
	if !slices.Equal(tool.seen, []string{saved}) {
		t.Fatalf("重放应用保存态入参执行，工具实收 %q", tool.seen)
	}
}

// orderedDecisions 记录会话域授权查询的决议源桩（嵌入门票桩，只加一笔顺序记录）。
type orderedDecisions struct {
	stubDecisions
	onWriteGranted func()
}

func (d *orderedDecisions) WriteGranted(tool string) bool {
	d.onWriteGranted()
	return d.stubDecisions.WriteGranted(tool)
}

// TestFirstCallJudgementOrder 首次调用的判定顺序不动：ArgsForceBy → ArgsForce
// → ArgsSkip → 会话域写授权 → ArgsGrantSource → WriteGrantSource，逐级短路
// （前面命中，后面的不再问）。入口的恢复态判定只拦「恢复态是本包装的
// approvalState」那一种——不带恢复态的调用走的就是这张表。
func TestFirstCallJudgementOrder(t *testing.T) {
	const toolName = "delete_file"
	all := []string{"ArgsForceBy", "ArgsForce", "ArgsSkip", "WriteGranted", "ArgsGrantSource", "WriteGrantSource"}
	// run 配齐五个判定缝（各自可开关）与会话域写授权，做一次不带恢复态的调用；
	// 回判定缝调用序、内层执行次数、是否挂起。
	run := func(forceBy, force, skip, writeGrant, argsGrant, legacyGrant bool) (order []string, runs int, suspended bool) {
		src := &orderedDecisions{stubDecisions: stubDecisions{}}
		if writeGrant {
			src.grants = map[string]bool{toolName: true}
		}
		src.onWriteGranted = func() { order = append(order, "WriteGranted") }
		cfg := testConfig()
		cfg.ArgsForceBy = map[string]func(string, string) bool{toolName: func(string, string) bool {
			order = append(order, "ArgsForceBy")
			return forceBy
		}}
		cfg.ArgsForce = map[string]func(string) bool{toolName: func(string) bool {
			order = append(order, "ArgsForce")
			return force
		}}
		cfg.ArgsSkip[toolName] = func(string) bool {
			order = append(order, "ArgsSkip")
			return skip
		}
		cfg.ArgsGrantSource = func(_, _ string) bool {
			order = append(order, "ArgsGrantSource")
			return argsGrant
		}
		cfg.WriteGrantSource = func(string) bool {
			order = append(order, "WriteGrantSource")
			return legacyGrant
		}
		tool := &replayTool{name: toolName}
		_, err := WrapTools([]contract.Tool{tool}, src, "manual", cfg)[0].Invoke(context.Background(), json.RawMessage(`{}`))
		_, suspended = err.(*contract.Suspend)
		return order, len(tool.seen), suspended
	}
	cases := []struct {
		name      string
		switches  [6]bool // ArgsForceBy / ArgsForce / ArgsSkip / 会话域写授权 / ArgsGrantSource / WriteGrantSource
		upto      int     // 期望的调用序 = all 的前 upto 个
		runs      int
		suspended bool
	}{
		{"全不命中 → 挂起", [6]bool{}, len(all), 0, true},
		{"新缝未放行、旧缝放行 → 直落", [6]bool{false, false, false, false, false, true}, len(all), 1, false},
		{"新缝放行即短路 → 直落", [6]bool{false, false, false, false, true, true}, len(all) - 1, 1, false},
		{"会话域写授权命中 → 不问外部缝，直落", [6]bool{false, false, false, true, true, true}, 4, 1, false},
		{"ArgsSkip 命中 → 不问授权，直落", [6]bool{false, false, true, true, true, true}, 3, 1, false},
		{"ArgsForce 命中 → 其余不问，挂起", [6]bool{false, true, true, true, true, true}, 2, 0, true},
		{"ArgsForceBy 命中 → 其余不问，挂起", [6]bool{true, true, true, true, true, true}, 1, 0, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			order, runs, suspended := run(c.switches[0], c.switches[1], c.switches[2], c.switches[3], c.switches[4], c.switches[5])
			if !slices.Equal(order, all[:c.upto]) {
				t.Fatalf("判定缝调用序应为 %q，实得 %q", all[:c.upto], order)
			}
			if runs != c.runs || suspended != c.suspended {
				t.Fatalf("应执行 %d 次 / 挂起 %v，实得 %d 次 / %v", c.runs, c.suspended, runs, suspended)
			}
		})
	}
}

// TestReplayDecisionSemantics H5 续流语义不变：批准照常执行；拒绝回喂理由；
// 无决议 fail-closed；plan 档批准普通卡授本轮、manual 档不授。
func TestReplayDecisionSemantics(t *testing.T) {
	t.Run("批准照常执行", func(t *testing.T) {
		src := &stubDecisions{}
		tool, out, err := replayWith("manual", testConfig(), src, &contract.ApprovalDecision{Approve: true})
		if err != nil || !slices.Equal(tool.seen, []string{`{}`}) {
			t.Fatalf("批准应执行一次：%v（实收 %q）", err, tool.seen)
		}
		if string(out) != "{}" {
			t.Fatalf("应透传内层结果：%s", out)
		}
		if len(src.byItem) != 0 {
			t.Fatalf("决议应被取走，实得 %v", src.byItem)
		}
		if src.granted {
			t.Fatal("manual 批准不授本轮写")
		}
	})
	t.Run("拒绝回喂理由", func(t *testing.T) {
		src := &stubDecisions{}
		tool, out, err := replayWith("manual", testConfig(), src, &contract.ApprovalDecision{Approve: false, Reason: "范围不对"})
		assertRejected(t, tool, out, err, src, "范围不对")
	})
	t.Run("拒绝未填理由用缺省文案", func(t *testing.T) {
		src := &stubDecisions{}
		tool, out, err := replayWith("manual", testConfig(), src, &contract.ApprovalDecision{Approve: false})
		assertRejected(t, tool, out, err, src, "用户未提供原因")
	})
	t.Run("无决议 fail-closed", func(t *testing.T) {
		src := &stubDecisions{}
		tool, out, err := replayWith("manual", testConfig(), src, nil)
		if len(tool.seen) != 0 || err != nil || !strings.Contains(out, "fail-closed") {
			t.Fatalf("无决议应拒绝不执行（fail-closed）：%d 次（实收 %q）out=%s err=%v", len(tool.seen), tool.seen, out, err)
		}
	})
	t.Run("plan 批准普通卡授本轮", func(t *testing.T) {
		src := &stubDecisions{}
		replayWith("plan", testConfig(), src, &contract.ApprovalDecision{Approve: true})
		if !src.granted {
			t.Fatal("plan 批准普通卡应授本轮写")
		}
	})
}

// TestReplayLegacySingleCard H6 旧单卡保存态（升级前 checkpoint 重放：保存态无
// ItemID）→ 按 "" 槽决议；批准用保存态入参执行。第三条 = 缺口本体在旧单卡
// 路径上的形态（「挂起 → 重启 → 规则变松 → 决议 → 续流」）。
func TestReplayLegacySingleCard(t *testing.T) {
	const saved = `{ "path" : "old.md" }`
	replay := func(cfg ApprovalConfig, dec *contract.ApprovalDecision) (*replayTool, string, error) {
		src := &stubDecisions{decision: dec}
		tool := &replayTool{name: "delete_file"}
		wrapped := WrapTools([]contract.Tool{tool}, src, "manual", cfg)
		ctx := contract.WithResumeState(context.Background(), approvalState{Args: saved})
		out, err := wrapped[0].Invoke(ctx, json.RawMessage(saved))
		return tool, string(out), err
	}
	t.Run("批准执行", func(t *testing.T) {
		tool, _, err := replay(testConfig(), &contract.ApprovalDecision{Approve: true})
		if err != nil || !slices.Equal(tool.seen, []string{saved}) {
			t.Fatalf("旧单卡批准应按保存态入参执行：%v（实收 %q）", err, tool.seen)
		}
	})
	t.Run("拒绝回喂信封", func(t *testing.T) {
		tool, out, err := replay(testConfig(), &contract.ApprovalDecision{Approve: false, Reason: "旧卡拒绝"})
		if len(tool.seen) != 0 || err != nil || !strings.Contains(out, "disapproved: 旧卡拒绝") {
			t.Fatalf("旧单卡拒绝应回喂信封不执行：%d 次 out=%s err=%v", len(tool.seen), out, err)
		}
	})
	t.Run("挂起后旧缝放行仍按决议", func(t *testing.T) {
		cfg := testConfig()
		cfg.WriteGrantSource = func(string) bool { return true }
		tool, out, err := replay(cfg, &contract.ApprovalDecision{Approve: false, Reason: "旧卡拒绝"})
		if len(tool.seen) != 0 || err != nil || !strings.Contains(out, "disapproved: 旧卡拒绝") {
			t.Fatalf("旧单卡的被拒重放不得执行：%d 次（实收 %q）out=%s err=%v", len(tool.seen), tool.seen, out, err)
		}
	})
}

// selfSuspendTool 写面里的「内层自己挂起」工具桩——他源恢复态的来源（写名单
// 里的 ask_user / submit_plan 这一类）：首次调用挂起自己的形态，带恢复态的
// 重放才执行。
type selfSuspendTool struct {
	name   string
	calls  int // 首次调用（挂起前）
	resume int // 带恢复态的重放
}

func (c *selfSuspendTool) Info() *contract.ToolInfo {
	return &contract.ToolInfo{Name: c.name, Desc: "自挂起桩"}
}

func (c *selfSuspendTool) Invoke(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	if _, ok := contract.ResumeStateOf(ctx); ok {
		c.resume++
		return json.RawMessage(`{"ok":"resumed"}`), nil
	}
	c.calls++
	return nil, &contract.Suspend{Info: map[string]any{"kind": "self"}, State: foreignState{X: 1}}
}

// foreignState 他源挂起态（不是 approvalState）。
type foreignState struct{ X int }

func foreignCtx() context.Context {
	return contract.WithResumeState(context.Background(), foreignState{X: 1})
}

// TestReplayForeignResumeState H7 他源恢复态逐项不变：写面里的工具内层自己挂起
// 之后的续流。入口判定看的是「保存态类型是 approvalState」，不是「ResumeStateOf
// 命中」——这类调用照旧走判定：判定说直落就直落（内层拿得到恢复态），判定说
// 要审才进恢复流，按 "" 槽决议（无决议 fail-closed）。删掉判定之后的恢复流分支
// 会让 manual 档下它从 fail-closed 变成重新挂起一张新卡。
func TestReplayForeignResumeState(t *testing.T) {
	const pass, reject = 1, 0 // 内层带恢复态执行 / 不执行
	cases := []struct {
		name    string
		mode    string
		src     *stubDecisions
		cfg     func(c *ApprovalConfig)
		resume  int    // 内层带恢复态执行的次数
		out     string // 回喂应含（空 = 内层结果）
		granted bool   // 调用后本轮写授权的期望值(直落不改写;plan 档 "" 槽批准照旧授轮)
	}{
		{"auto 档直落执行", "auto", &stubDecisions{}, nil, pass, "", false},
		{"guarded 风险未命中直落", "guarded", &stubDecisions{}, func(c *ApprovalConfig) {
			c.GuardedRisk = map[string]func(string) bool{"self_tool": func(string) bool { return false }}
		}, pass, "", false},
		{"guarded 风险命中无决议 fail-closed", "guarded", &stubDecisions{}, func(c *ApprovalConfig) {
			c.GuardedRisk = map[string]func(string) bool{"self_tool": func(string) bool { return true }}
		}, reject, "fail-closed", false},
		{"edit 名单直落", "edit", &stubDecisions{}, func(c *ApprovalConfig) { c.EditPass = map[string]bool{"self_tool": true} }, pass, "", false},
		{"edit 回落无授权无决议 fail-closed", "edit", &stubDecisions{}, nil, reject, "fail-closed", false},
		{"edit 回落会话域写授权直落", "edit", &stubDecisions{grants: map[string]bool{"self_tool": true}}, nil, pass, "", false},
		{"manual 无授权无决议 fail-closed", "manual", &stubDecisions{}, nil, reject, "fail-closed", false},
		{"manual 会话域写授权直落", "manual", &stubDecisions{grants: map[string]bool{"self_tool": true}}, nil, pass, "", false},
		{"manual 外部授权直落", "manual", &stubDecisions{}, func(c *ApprovalConfig) {
			c.WriteGrantSource = func(string) bool { return true }
		}, pass, "", false},
		{"manual 旧单槽有拒绝决议按它拒绝", "manual", &stubDecisions{decision: &contract.ApprovalDecision{Approve: false, Reason: "旧槽拒绝"}}, nil, reject, "旧槽拒绝", false},
		{"manual 旧单槽有批准决议按它执行", "manual", &stubDecisions{decision: &contract.ApprovalDecision{Approve: true}}, nil, pass, "", false},
		{"plan 无授权无决议 fail-closed", "plan", &stubDecisions{}, nil, reject, "fail-closed", false},
		{"plan 轮授权直落", "plan", &stubDecisions{granted: true}, nil, pass, "", true},
		{"plan 任务期授权直落", "plan", &stubDecisions{taskGrant: true}, nil, pass, "", false},
		{"plan 旧单槽有批准决议按它执行并授轮", "plan", &stubDecisions{decision: &contract.ApprovalDecision{Approve: true}}, nil, pass, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := testConfig()
			cfg.WriteTools = map[string]bool{"self_tool": true}
			if c.cfg != nil {
				c.cfg(&cfg)
			}
			tool := &selfSuspendTool{name: "self_tool"}
			wrapped := WrapTools([]contract.Tool{tool}, c.src, c.mode, cfg)
			out, err := wrapped[0].Invoke(foreignCtx(), json.RawMessage(`{}`))
			if tool.resume != c.resume || tool.calls != 0 || err != nil {
				t.Fatalf("内层带恢复态执行 %d 次 / 挂起 %d 次 / err=%v，应为 %d / 0 / nil（out=%s）",
					tool.resume, tool.calls, err, c.resume, out)
			}
			if c.out != "" && !strings.Contains(string(out), c.out) {
				t.Fatalf("回喂应含 %q，实得 %s", c.out, out)
			}
			if c.out == "" && string(out) != `{"ok":"resumed"}` {
				t.Fatalf("直落应透传内层结果，实得 %s", out)
			}
			if c.src.granted != c.granted {
				t.Fatalf("本轮写授权应为 %v，实得 %v", c.granted, c.src.granted)
			}
		})
	}
}

// suspendOnce 首次调用挂起，返回保存态（夹具自检：确是本包装发起的挂起）。
func suspendOnce(t *testing.T, wrapped []contract.Tool, args string) approvalState {
	t.Helper()
	_, err := wrapped[0].Invoke(context.Background(), json.RawMessage(args))
	su, ok := err.(*contract.Suspend)
	if !ok {
		t.Fatalf("首次调用应挂起，得到：%v", err)
	}
	st, ok := su.State.(approvalState)
	if !ok {
		t.Fatalf("保存态应为 approvalState，实得 %T", su.State)
	}
	return st
}

// TestReplayForcedCard H8 强制卡只按决议：强制与否以挂起时的判定为准（保存态
// 的 Forced），重放不重算 ArgsForce / ArgsForceBy。挂起之后强制判定被撤，
// auto / guarded 档的重放在修前就被判成免审直落——拒绝的调用照样执行。
func TestReplayForcedCard(t *testing.T) {
	const name, args = "update_issue_fields", forceArgs
	never := func(string) bool { return false }
	cases := []struct {
		name      string
		mode      string
		byVariant bool // 用 ArgsForceBy 发起强制卡（否则 ArgsForce）
		loosen    func(cfg *ApprovalConfig, src *stubDecisions)
		dec       *contract.ApprovalDecision
		runs      int
		granted   bool // 批准后是否授本轮
	}{
		{"auto 强制判定被撤 + 拒绝 → 不执行", "auto", false,
			func(c *ApprovalConfig, _ *stubDecisions) { c.ArgsForce[name] = never },
			&contract.ApprovalDecision{Approve: false, Reason: "不要"}, 0, false},
		{"auto 按人强制被撤 + 拒绝 → 不执行", "auto", true,
			func(c *ApprovalConfig, _ *stubDecisions) {
				c.ArgsForceBy[name] = func(string, string) bool { return false }
			},
			&contract.ApprovalDecision{Approve: false, Reason: "不要"}, 0, false},
		{"guarded 强制判定被撤 + 拒绝 → 不执行", "guarded", false,
			func(c *ApprovalConfig, _ *stubDecisions) { c.ArgsForce[name] = never },
			&contract.ApprovalDecision{Approve: false, Reason: "不要"}, 0, false},
		{"manual 强制判定被撤 + 批准 → 执行", "manual", false,
			func(c *ApprovalConfig, _ *stubDecisions) { c.ArgsForce[name] = never },
			&contract.ApprovalDecision{Approve: true}, 1, false},
		{"plan 强制判定被撤 + 批准 → 执行且不授轮", "plan", false,
			func(c *ApprovalConfig, _ *stubDecisions) { c.ArgsForce[name] = never },
			&contract.ApprovalDecision{Approve: true}, 1, false},
		{"plan 强制判定被撤 + 轮授权出现 + 拒绝 → 不执行", "plan", false,
			func(c *ApprovalConfig, src *stubDecisions) { c.ArgsForce[name] = never; src.granted = true },
			&contract.ApprovalDecision{Approve: false, Reason: "不要"}, 0, true},
		{"对照 plan 强制判定仍在 + 批准 → 执行且不授轮", "plan", false,
			func(*ApprovalConfig, *stubDecisions) {},
			&contract.ApprovalDecision{Approve: true}, 1, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := forceConfig()
			if c.byVariant {
				// 只用按人变体发起强制卡：ArgsForce 得让位——否则撤掉 ArgsForceBy
				// 之后它仍命中，重放照旧走恢复流，钉不到「强制判定被撤」。
				cfg.ArgsForce = nil
				cfg.ArgsForceBy = map[string]func(string, string) bool{name: func(string, string) bool { return true }}
			}
			src := &stubDecisions{}
			tool := &replayTool{name: name}
			wrapped := WrapTools([]contract.Tool{tool}, src, c.mode, cfg)
			st := suspendOnce(t, wrapped, args)
			if !st.Forced {
				t.Fatal("夹具自检：保存态应标记强制卡")
			}
			c.loosen(&cfg, src)
			src.byItem = map[string]*contract.ApprovalDecision{st.ItemID: c.dec}
			out, err := wrapped[0].Invoke(contract.WithResumeState(context.Background(), st), json.RawMessage(args))
			if len(tool.seen) != c.runs || err != nil {
				t.Fatalf("内层应执行 %d 次 / 不上抛，实得 %d 次（实收 %q）err=%v（out=%s）", c.runs, len(tool.seen), tool.seen, err, out)
			}
			if !c.dec.Approve && !strings.Contains(string(out), "disapproved") {
				t.Fatalf("拒绝应回喂 disapproved 信封，实得 %s", out)
			}
			if src.granted != c.granted {
				t.Fatalf("本轮写授权应为 %v，实得 %v", c.granted, src.granted)
			}
			if len(src.byItem) != 0 {
				t.Fatalf("决议应被取走，实得 %v", src.byItem)
			}
		})
	}
}
