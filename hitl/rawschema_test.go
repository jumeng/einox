package hitl

// 审批前的入参预检（设计件 findings/2026-12-11-tool-input-schema-validation-design.md）：
// 参数声明带原文的写工具，入参过不了原文 schema 时不挂起——直接交给内层链回喂（Guard 照常
// 计同参次数、ErrFeed 转信封），人不必为一次注定失败的调用点批准；合法入参照旧按档位判定；
// 无原文的工具零影响。对位上游：schema 校验（call-runner.ts:238）在权限确认（:406）之前。

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/jumeng/einox/contract"
)

// rawWriteTool 带原文 schema 的写工具桩（calls 记内层触达次数，seen 记实收入参）。
type rawWriteTool struct {
	name  string
	raw   string
	calls int
	seen  []string
}

func (r *rawWriteTool) Info() *contract.ToolInfo {
	return &contract.ToolInfo{Name: r.name, Params: &contract.Schema{Type: "object", Raw: json.RawMessage(r.raw)}}
}

func (r *rawWriteTool) Invoke(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
	r.calls++
	r.seen = append(r.seen, string(args))
	return json.RawMessage(`{"ok":true}`), nil
}

// projWriteTool 只有投影、没有原文的写工具桩（内置工具 / legacy 路径的形态）。
type projWriteTool struct {
	params *contract.Schema
	calls  int
}

func (p *projWriteTool) Info() *contract.ToolInfo {
	return &contract.ToolInfo{Name: "delete_file", Params: p.params}
}

func (p *projWriteTool) Invoke(context.Context, json.RawMessage) (json.RawMessage, error) {
	p.calls++
	return json.RawMessage(`{"ok":true}`), nil
}

const (
	rawPathSchema = `{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`
	rawValidArgs  = `{"path":"a"}`
	rawBadArgs    = `{"other":1}` // 缺必填 path → $.path is required
)

// assertFedEnvelope 预检拒绝的收场：不挂起、不上抛、回喂 ok=false 的校验信封、内层零触达。
func assertFedEnvelope(t *testing.T, tool *rawWriteTool, out json.RawMessage, err error, what string) {
	t.Helper()
	if _, suspended := err.(*contract.Suspend); suspended || err != nil {
		t.Fatalf("%s：入参不合法不应挂起、也不应上抛：err=%v", what, err)
	}
	if !strings.Contains(string(out), `"ok":false`) || !strings.Contains(string(out), "$.path is required") {
		t.Fatalf("%s：应回喂校验信封：out=%s", what, out)
	}
	if tool.calls != 0 {
		t.Fatalf("%s：入参不合法不得触达工具：calls=%d（实收 %q）", what, tool.calls, tool.seen)
	}
}

// TestApprovalSkippedWhenRawArgsInvalid 入参不合法：六个档位都不挂起、回喂校验信封、工具
// 没被触达——manual / plan / edit 的回落分支本来会挂起；guarded / auto / bg 本来直落，
// 直落的也要先过预检，不合法同样到不了工具。合法入参照旧按档位判定。
func TestApprovalSkippedWhenRawArgsInvalid(t *testing.T) {
	for _, mode := range []string{"manual", "plan", "edit", "guarded", "auto", "bg"} {
		t.Run(mode, func(t *testing.T) {
			cfg := testConfig()
			if mode == "guarded" {
				cfg = guardedConfig()
			}
			if mode == "edit" {
				cfg = editConfig()
			}
			tool := &rawWriteTool{name: "delete_file", raw: rawPathSchema}
			w := WrapTools([]contract.Tool{tool}, &stubDecisions{}, mode, cfg)[0]
			out, err := w.Invoke(context.Background(), json.RawMessage(rawBadArgs))
			assertFedEnvelope(t, tool, out, err, mode)

			_, err = w.Invoke(context.Background(), json.RawMessage(rawValidArgs))
			_, suspended := err.(*contract.Suspend)
			if want := mode == "manual" || mode == "plan" || mode == "edit"; suspended != want || (!want && err != nil) {
				t.Fatalf("合法入参的挂起与否应与档位一致（期望挂起 %v）：err=%v", want, err)
			}
		})
	}
}

// TestRawArgsInvalidKeepsGuardRepeat 预检拒绝走的是内层链，不是自己写信封：Guard 的同参
// 计数照常——连续第 3 次起 repeat_note 在信封里（模型反复发同一份不合法入参时靠它提醒
// 换思路；前两次没有）。
func TestRawArgsInvalidKeepsGuardRepeat(t *testing.T) {
	tool := &rawWriteTool{name: "delete_file", raw: rawPathSchema}
	w := WrapTools([]contract.Tool{tool}, &stubDecisions{}, "manual", testConfig())[0]
	for i := 1; i <= 4; i++ {
		out, err := w.Invoke(context.Background(), json.RawMessage(rawBadArgs))
		if err != nil || !strings.Contains(string(out), `"ok":false`) {
			t.Fatalf("第 %d 次：应回喂信封不上抛：out=%s err=%v", i, out, err)
		}
		if got := strings.Contains(string(out), "repeat_note"); got != (i >= 3) {
			t.Fatalf("第 %d 次：repeat_note 在场应为 %v：out=%s", i, i >= 3, out)
		}
	}
	if tool.calls != 0 {
		t.Fatalf("全程不得触达工具：calls=%d", tool.calls)
	}
}

// TestRawArgsValidSuspendResume 预检不在重放路径上：入参在挂起前就验过，重放只按人的决议
// （T7b 的不变量）。重放时带的入参与保存态不同、且不合法——批准仍用保存态入参执行，拒绝
// 仍回喂 disapproved，都不是校验信封。
func TestRawArgsValidSuspendResume(t *testing.T) {
	suspend := func(t *testing.T) (*rawWriteTool, *stubDecisions, contract.Tool, *contract.Suspend) {
		t.Helper()
		tool := &rawWriteTool{name: "delete_file", raw: rawPathSchema}
		src := &stubDecisions{}
		w := WrapTools([]contract.Tool{tool}, src, "manual", testConfig())[0]
		_, err := w.Invoke(context.Background(), json.RawMessage(rawValidArgs))
		su, ok := err.(*contract.Suspend)
		if !ok {
			t.Fatalf("合法入参应挂起：err=%v", err)
		}
		return tool, src, w, su
	}
	t.Run("批准：按保存态入参执行", func(t *testing.T) {
		tool, src, w, su := suspend(t)
		src.byItem = map[string]*contract.ApprovalDecision{su.State.(approvalState).ItemID: {Approve: true}}
		out, err := w.Invoke(contract.WithResumeState(context.Background(), su.State), json.RawMessage(rawBadArgs))
		if err != nil || string(out) != `{"ok":true}` || !slices.Equal(tool.seen, []string{rawValidArgs}) {
			t.Fatalf("批准的重放应以保存态入参执行一次：out=%s err=%v 实收 %q", out, err, tool.seen)
		}
	})
	t.Run("拒绝：disapproved 信封", func(t *testing.T) {
		tool, src, w, su := suspend(t)
		src.byItem = map[string]*contract.ApprovalDecision{su.State.(approvalState).ItemID: {Approve: false, Reason: "不要执行"}}
		out, err := w.Invoke(contract.WithResumeState(context.Background(), su.State), json.RawMessage(rawBadArgs))
		if err != nil || !strings.Contains(string(out), "disapproved") || strings.Contains(string(out), "$.path is required") {
			t.Fatalf("拒绝的重放应回喂 disapproved 信封：out=%s err=%v", out, err)
		}
		if tool.calls != 0 {
			t.Fatalf("被拒的重放不得执行：calls=%d", tool.calls)
		}
	})
}

// TestNoRawSchemaUnaffected 无原文的写工具：预检恒放行、不改变判定——照旧挂起，哪怕入参
// 连投影子集都过不了（校验在内层，批准之后才报；入参面不校验 required 的裁决不动）。
func TestNoRawSchemaUnaffected(t *testing.T) {
	proj := &contract.Schema{Type: "object", Properties: map[string]*contract.Schema{"path": {Type: "string"}}}
	for _, c := range []struct {
		name   string
		params *contract.Schema
		args   string
	}{
		{"无参数声明", nil, `{}`},
		{"入参凑投影", proj, rawValidArgs},
		{"缺必填（投影不校验 required）", proj, `{}`},
		{"类型错（投影会拦，但拦在内层）", proj, `{"path":5}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			tool := &projWriteTool{params: c.params}
			w := WrapTools([]contract.Tool{tool}, &stubDecisions{}, "manual", testConfig())[0]
			_, err := w.Invoke(context.Background(), json.RawMessage(c.args))
			if _, suspended := err.(*contract.Suspend); !suspended {
				t.Fatalf("无原文的写工具照旧挂起（预检不改变判定）：实收 %q", c.args)
			}
			if tool.calls != 0 {
				t.Fatalf("挂起时内层不得被触达：calls=%d", tool.calls)
			}
		})
	}
}

// TestRawArgsInvalidSkipsJudgement 预检的位置：恢复态判定之后、首次调用判定之前。入参不
// 合法的调用不问任何判定缝（ArgsForceBy / ArgsForce / ArgsSkip / 会话域写授权 /
// ArgsGrantSource / WriteGrantSource）；对照 = 同一份配置下合法入参按序问到六个缝
// （TestFirstCallJudgementOrder 钉的首次调用判定序，带原文的工具同样不变）。
func TestRawArgsInvalidSkipsJudgement(t *testing.T) {
	const toolName = "delete_file"
	all := []string{"ArgsForceBy", "ArgsForce", "ArgsSkip", "WriteGranted", "ArgsGrantSource", "WriteGrantSource"}
	run := func(args string) (order []string, suspended bool) {
		src := &orderedDecisions{stubDecisions: stubDecisions{}}
		src.onWriteGranted = func() { order = append(order, "WriteGranted") }
		cfg := testConfig()
		cfg.ArgsForceBy = map[string]func(string, string) bool{toolName: func(string, string) bool {
			order = append(order, "ArgsForceBy")
			return false
		}}
		cfg.ArgsForce = map[string]func(string) bool{toolName: func(string) bool {
			order = append(order, "ArgsForce")
			return false
		}}
		cfg.ArgsSkip[toolName] = func(string) bool {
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
		tool := &rawWriteTool{name: toolName, raw: rawPathSchema}
		_, err := WrapTools([]contract.Tool{tool}, src, "manual", cfg)[0].Invoke(context.Background(), json.RawMessage(args))
		_, suspended = err.(*contract.Suspend)
		return order, suspended
	}
	if order, suspended := run(rawBadArgs); len(order) != 0 || suspended {
		t.Fatalf("入参不合法不应走到判定：判定缝调用序应为空、不应挂起，实得 %q / 挂起 %v", order, suspended)
	}
	if order, suspended := run(rawValidArgs); !suspended || !slices.Equal(order, all) {
		t.Fatalf("合法入参应按序问到六个判定缝并挂起：实得 %q / 挂起 %v", order, suspended)
	}
}
