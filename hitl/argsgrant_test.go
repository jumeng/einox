package hitl

// 带入参的外部授权咨询（ArgsGrantSource）回归——设计件
// findings/2026-12-11-args-grant-source-design.md：
// ①缝拿得到工具名与入参原文（逐字），粒度到入参；②与 WriteGrantSource 取
// 并集（先问新缝，放行即短路）；③会话域授权已覆盖时不咨询；④ArgsForce /
// ArgsForceBy 不被豁免；⑤两缝都 nil 零变化，edit 回落分支也咨询新缝。
// 旧缝行为不变由既有五条 TestWriteGrantSource*（writegrant_test.go）钉——
// 那个文件一字不改。

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/jumeng/einox/contract"
)

// grantRawArgs 模型给的入参原文：带空格、键序特定——解析后重新序列化就变了，
// 用来区分「原文」与「重建的 JSON」。
const grantRawArgs = `{ "path" : "a.md" , "n" : 1 }`

// invoke 挂起返回 true（写调用被拦下等审批），否则 false。
func suspendsOn(wrapped []contract.Tool, args string) (suspended bool) {
	_, err := wrapped[0].Invoke(context.Background(), json.RawMessage(args))
	_, suspended = err.(*contract.Suspend)
	return suspended
}

// TestArgsGrantSourceSeesRawArgs ① 缝拿到工具名与入参原文（逐字）；同一
// 工具名、入参不同 → 不放行（粒度到入参——按工具名咨询的旧缝做不到）。
func TestArgsGrantSourceSeesRawArgs(t *testing.T) {
	cfg := testConfig()
	var seenTool, seenArgs string
	cfg.ArgsGrantSource = func(tool, args string) bool {
		seenTool, seenArgs = tool, args
		return args == grantRawArgs
	}
	stub := &countingTool{name: "delete_file"}
	wrapped := WrapTools([]contract.Tool{stub}, &stubDecisions{}, "manual", cfg)
	if suspend := suspendsOn(wrapped, grantRawArgs); suspend || stub.calls != 1 {
		t.Fatalf("入参命中应放行（suspended=%v calls=%d）", suspend, stub.calls)
	}
	if seenTool != "delete_file" || seenArgs != grantRawArgs {
		t.Fatalf("缝应拿到工具名与入参原文，实得 %q / %q", seenTool, seenArgs)
	}
	other := &countingTool{name: "delete_file"}
	wrapped2 := WrapTools([]contract.Tool{other}, &stubDecisions{}, "manual", cfg)
	if suspend := suspendsOn(wrapped2, `{"path":"b.md"}`); !suspend || other.calls != 0 {
		t.Fatalf("同一工具名、入参不命中应照常挂起（suspended=%v calls=%d）", suspend, other.calls)
	}
}

// TestArgsGrantSourceUnionWithLegacy ② 两缝并集：新缝放行即短路（不再问旧
// 缝）；新缝不放行再问旧缝，旧缝放行也放行；都不放行照常挂起（fail-closed）。
func TestArgsGrantSourceUnionWithLegacy(t *testing.T) {
	cfg := testConfig()
	var newCalled, legacyCalled int
	cfg.ArgsGrantSource = func(_, args string) bool { newCalled++; return args == grantRawArgs }
	cfg.WriteGrantSource = func(tool string) bool { legacyCalled++; return tool == "data_sync" }

	yes := &countingTool{name: "delete_file"}
	if suspend := suspendsOn(WrapTools([]contract.Tool{yes}, &stubDecisions{}, "manual", cfg), grantRawArgs); suspend || yes.calls != 1 {
		t.Fatalf("新缝命中应放行（suspended=%v calls=%d）", suspend, yes.calls)
	}
	if newCalled != 1 || legacyCalled != 0 {
		t.Fatalf("新缝放行即短路——新缝 %d 次 / 旧缝 %d 次", newCalled, legacyCalled)
	}

	legacy := &countingTool{name: "data_sync"}
	if suspend := suspendsOn(WrapTools([]contract.Tool{legacy}, &stubDecisions{}, "manual", cfg), `{}`); suspend || legacy.calls != 1 {
		t.Fatalf("新缝未放行、旧缝放行应放行（suspended=%v calls=%d）", suspend, legacy.calls)
	}
	if newCalled != 2 || legacyCalled != 1 {
		t.Fatalf("新缝未放行应再问旧缝——新缝 %d 次 / 旧缝 %d 次", newCalled, legacyCalled)
	}

	neither := &countingTool{name: "delete_file"}
	if suspend := suspendsOn(WrapTools([]contract.Tool{neither}, &stubDecisions{}, "manual", cfg), `{"path":"b.md"}`); !suspend || neither.calls != 0 {
		t.Fatalf("两缝都不放行应照常挂起（suspended=%v calls=%d）", suspend, neither.calls)
	}
	if newCalled != 3 || legacyCalled != 2 {
		t.Fatalf("两缝都应被咨询过——新缝 %d 次 / 旧缝 %d 次", newCalled, legacyCalled)
	}
}

// TestArgsGrantSourceAfterSessionGrants ③ 会话域授权已覆盖时不咨询新缝
// （与旧缝同位：plan 的轮授权 / 任务期授权，manual 的会话域写授权）——已有
// 授权时不外呼（无信息泄露面，也省一次回调）。
func TestArgsGrantSourceAfterSessionGrants(t *testing.T) {
	srcs := map[string]*stubDecisions{
		"plan 轮授权":      {granted: true},
		"plan 任务期授权":    {taskGrant: true},
		"manual 会话域写授权": {grants: map[string]bool{"delete_file": true}},
	}
	for name, src := range srcs {
		t.Run(name, func(t *testing.T) {
			mode := "manual"
			if src.granted || src.taskGrant {
				mode = "plan"
			}
			called := 0
			cfg := testConfig()
			cfg.ArgsGrantSource = func(string, string) bool { called++; return true }
			stub := &countingTool{name: "delete_file"}
			wrapped := WrapTools([]contract.Tool{stub}, src, mode, cfg)
			if suspend := suspendsOn(wrapped, grantRawArgs); suspend || stub.calls != 1 {
				t.Fatalf("%s 已覆盖应直落（suspended=%v calls=%d）", name, suspend, stub.calls)
			}
			if called != 0 {
				t.Fatalf("%s 已覆盖时不应咨询新缝，实得 %d 次", name, called)
			}
		})
	}
}

// TestArgsGrantSourceNotExemptArgsForce ④ 强制审批在前：ArgsForce / ArgsForceBy
// 命中仍挂起（判断权在人的写值，任何授权不豁免），新缝根本不被咨询；bg 档
// 照旧直接拒绝。
func TestArgsGrantSourceNotExemptArgsForce(t *testing.T) {
	alwaysGrant := func(called *int) func(string, string) bool {
		return func(string, string) bool { *called++; return true }
	}
	t.Run("manual ArgsForce 挂起", func(t *testing.T) {
		called := 0
		cfg := testConfig()
		cfg.ArgsGrantSource = alwaysGrant(&called)
		cfg.ArgsForce = map[string]func(args string) bool{"delete_file": func(string) bool { return true }}
		stub := &countingTool{name: "delete_file"}
		_, err := WrapTools([]contract.Tool{stub}, &stubDecisions{}, "manual", cfg)[0].Invoke(context.Background(), json.RawMessage(grantRawArgs))
		su, ok := err.(*contract.Suspend)
		if !ok || stub.calls != 0 {
			t.Fatalf("ArgsForce 不被带入参的外部授权豁免，得到：%v（calls=%d）", err, stub.calls)
		}
		if card, ok := su.Info.(contract.ApprovalCard); !ok || card.Note == "" {
			t.Fatalf("强制卡应带说明文案：%+v", su.Info)
		}
		if called != 0 {
			t.Fatalf("强制判定先于授权咨询，新缝不应被调用，实得 %d 次", called)
		}
	})
	t.Run("manual ArgsForceBy 挂起", func(t *testing.T) {
		called := 0
		cfg := testConfig()
		cfg.ArgsGrantSource = alwaysGrant(&called)
		cfg.ArgsForceBy = map[string]func(speakerID string, args string) bool{"delete_file": func(string, string) bool { return true }}
		stub := &countingTool{name: "delete_file"}
		if suspend := suspendsOn(WrapTools([]contract.Tool{stub}, &stubDecisions{}, "manual", cfg), grantRawArgs); !suspend || stub.calls != 0 {
			t.Fatalf("ArgsForceBy 不被带入参的外部授权豁免（suspended=%v calls=%d）", suspend, stub.calls)
		}
		if called != 0 {
			t.Fatalf("强制判定先于授权咨询，新缝不应被调用，实得 %d 次", called)
		}
	})
	t.Run("bg ArgsForce 拒绝", func(t *testing.T) {
		called := 0
		cfg := testConfig()
		cfg.ArgsGrantSource = alwaysGrant(&called)
		cfg.ArgsForce = map[string]func(args string) bool{"delete_file": func(string) bool { return true }}
		stub := &countingTool{name: "delete_file"}
		out, err := WrapTools([]contract.Tool{stub}, &stubDecisions{}, "bg", cfg)[0].Invoke(context.Background(), json.RawMessage(grantRawArgs))
		if err != nil || stub.calls != 0 {
			t.Fatalf("后台子代理内强制审批应直接拒绝（calls=%d err=%v）", stub.calls, err)
		}
		if string(out) == "{}" {
			t.Fatalf("应回喂拒绝信封而不是工具结果：%s", out)
		}
		if called != 0 {
			t.Fatalf("强制判定先于授权咨询，新缝不应被调用，实得 %d 次", called)
		}
	})
}

// TestArgsGrantSourceNilAndEditFallback ⑤ 零变化与三分支同：两缝都 nil →
// 照常挂起；edit 档回落 manual 的分支也咨询新缝（EditPass 直落的分支与旧缝
// 同位——不咨询）。
func TestArgsGrantSourceNilAndEditFallback(t *testing.T) {
	t.Run("两缝都 nil 照常挂起", func(t *testing.T) {
		stub := &countingTool{name: "delete_file"}
		if suspend := suspendsOn(WrapTools([]contract.Tool{stub}, &stubDecisions{}, "manual", testConfig()), grantRawArgs); !suspend || stub.calls != 0 {
			t.Fatalf("nil 缝应零变化（manual 照常挂起）：suspended=%v calls=%d", suspend, stub.calls)
		}
	})
	t.Run("edit 回落分支咨询新缝", func(t *testing.T) {
		called := 0
		cfg := testConfig()
		cfg.ArgsGrantSource = func(_, args string) bool { called++; return args == grantRawArgs }
		stub := &countingTool{name: "delete_file"} // 不在 EditPass 名单 → 回落 manual 逐审
		wrapped := WrapTools([]contract.Tool{stub}, &stubDecisions{}, "edit", cfg)
		if suspend := suspendsOn(wrapped, grantRawArgs); suspend || stub.calls != 1 || called != 1 {
			t.Fatalf("edit 回落分支应经新缝放行（suspended=%v calls=%d 咨询 %d 次）", suspend, stub.calls, called)
		}
		other := &countingTool{name: "delete_file"}
		if suspend := suspendsOn(WrapTools([]contract.Tool{other}, &stubDecisions{}, "edit", cfg), `{"path":"b.md"}`); !suspend || other.calls != 0 || called != 2 {
			t.Fatalf("edit 回落分支新缝不命中应照常挂起（suspended=%v calls=%d 咨询 %d 次）", suspend, other.calls, called)
		}
	})
	t.Run("EditPass 直落不咨询", func(t *testing.T) {
		called := 0
		cfg := testConfig()
		cfg.ArgsGrantSource = func(string, string) bool { called++; return true }
		cfg.EditPass = map[string]bool{"delete_file": true}
		stub := &countingTool{name: "delete_file"}
		if suspend := suspendsOn(WrapTools([]contract.Tool{stub}, &stubDecisions{}, "edit", cfg), grantRawArgs); suspend || stub.calls != 1 {
			t.Fatalf("EditPass 名单应直落（suspended=%v calls=%d）", suspend, stub.calls)
		}
		if called != 0 {
			t.Fatalf("EditPass 直落不应咨询新缝，实得 %d 次", called)
		}
	})
}
