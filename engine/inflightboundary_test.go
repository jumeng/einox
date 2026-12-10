package engine

// 在途界订正的端到端回归（设计件 findings/2026-12-10-in-flight-boundary-design.md；
// 规则面在 llm/shape_inflight_test.go）：工具结果之后插入的 user 消息不再把本轮带
// tool_calls 的 assistant 判成已结算轮——出站的在途 reasoning 不被剥。Anthropic（manual
// 模式：tool_use 轮必须以 thinking 块开头）与 DeepSeek（带 tools 必须回传
// reasoning_content，否则 400）都要求在途轮原样回传。

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/session"
)

// reasoningTurnModel 前 steps 次调用各发「思考 + 一次 probe 调用（c<序号>）」，其后纯文本
// 收口（跨 Run 共用一个计数）。
func reasoningTurnModel(steps int) *scriptedModel {
	return &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n <= steps {
			send(&schema.Message{Role: schema.Assistant, ReasoningContent: fmt.Sprintf("思考-c%d", n)})
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{tcOf(fmt.Sprintf("c%d", n), "probe", `{}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
}

// inflightReasoning 模型输入里带 tool_calls 的 assistant 的出站 reasoning（键 = 调用 id）。
func inflightReasoning(msgs []*schema.Message) map[string]string {
	out := map[string]string{}
	for _, m := range msgs {
		if m != nil && m.Role == schema.Assistant && len(m.ToolCalls) > 0 {
			out[m.ToolCalls[0].ID] = m.ReasoningContent
		}
	}
	return out
}

// TestInFlightReasoningKeptAfterHookContext A6：钩子上下文注入后的第 2 次模型输入里，在途
// assistant(tool_calls) 的 reasoning 还在（历史原文也在）；轮收口后的下一轮照剥。
func TestInFlightReasoningKeptAfterHookContext(t *testing.T) {
	tool := &hookCtxTool{name: "probe"}
	h := &hookCtxFeed{post: true}
	fm := reasoningTurnModel(1)
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tool} }
		o.Hooks = h.toolHooks()
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "在途", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "问", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("应正常收口，终态 %s", s.StateOf())
	}
	ins := fm.inputsOf()
	if len(ins) != 2 {
		t.Fatalf("应 2 次模型调用（工具→收口），实得 %d", len(ins))
	}
	assertShape(t, "第 2 次模型输入", hookShape(ins[1]), "S", "U", "A[c1]", "T:c1", "U:HOOKCTX")
	if got := inflightReasoning(ins[1])["c1"]; got != "思考-c1" {
		t.Fatalf("工具结果之后注入了 user 消息，在途 assistant 的 reasoning 仍应回传，实得 %q", got)
	}
	if hist := s.CloneHistory(); len(hist) < 2 || hist[1].ReasoningContent != "思考-c1" {
		t.Fatalf("历史原文应不动（整形只改出站视图），实得 %+v", hist)
	}

	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "继续", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	ins = fm.inputsOf()
	if len(ins) != 3 {
		t.Fatalf("次轮应有第 3 次模型调用，实得 %d", len(ins))
	}
	if got := inflightReasoning(ins[2])["c1"]; got != "" {
		t.Fatalf("轮收口后的下一轮：上一轮照剥，实得 %q", got)
	}
}

// TestInFlightReasoningKeptAfterSteering A7：运行中补充（steering）落在工具结果之后——连带
// 变化明示（T6 台账 R3）：工具循环内的 reasoning 保留，与没有补充时同律；两步都在途。
func TestInFlightReasoningKeptAfterSteering(t *testing.T) {
	var s *session.Session
	var queued atomic.Bool
	tool := &hookCtxTool{name: "probe", run: func(context.Context) {
		if queued.CompareAndSwap(false, true) {
			s.Steer("优先看中文资料", nil, "")
		}
	}}
	fm := reasoningTurnModel(2)
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tool} }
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
	assertShape(t, "第 2 次模型输入", hookShape(ins[1]), "S", "U", "A[c1]", "T:c1", "U")
	if got := inflightReasoning(ins[1])["c1"]; got != "思考-c1" {
		t.Fatalf("运行中补充之后的第一次模型调用：在途 reasoning 应保留，实得 %q", got)
	}
	got := inflightReasoning(ins[2])
	if got["c1"] != "思考-c1" || got["c2"] != "思考-c2" {
		t.Fatalf("补充之后的工具循环仍在途：两步的 reasoning 都应保留，实得 %v", got)
	}
}
