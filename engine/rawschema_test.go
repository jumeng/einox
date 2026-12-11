package engine

// MCP 面形态的工具（参数声明带原文）在引擎里的端到端（设计件
// findings/2026-12-11-tool-input-schema-validation-design.md）：入参不合法 → 不出审批卡、校验
// 信封回喂模型、工具没被触达、本轮照常收束；合法 → 出卡 → 批准 → 执行。对位上游
// call-runner.ts:238（schema 校验在权限确认之前）。

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/session"
)

// rawFaceTool 参数声明带原文的工具桩（einoext MCP 新面登记的形态：投影与 Raw 并存）。
type rawFaceTool struct {
	name  string
	raw   string
	calls int
	seen  []string
}

func (r *rawFaceTool) Info() *contract.ToolInfo {
	return &contract.ToolInfo{Name: r.name, Desc: "带原文 schema 的工具", Params: &contract.Schema{
		Type: "object", Properties: map[string]*contract.Schema{"path": {Type: "string"}}, Raw: json.RawMessage(r.raw)}}
}

func (r *rawFaceTool) Invoke(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
	r.calls++
	r.seen = append(r.seen, string(args))
	return json.RawMessage(`{"ok":true}`), nil
}

func TestRawSchemaRejectedBeforeApproval(t *testing.T) {
	tool := &rawFaceTool{name: "write_tool", raw: `{"type":"object","properties":{"path":{"type":"string"}},"required":["path"],"additionalProperties":false}`}
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		switch n {
		case 1: // 首轮：入参不合法（类型错 + 多余键）
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("c1", "write_tool", `{"path":123,"oops":1}`)}})
		case 3: // 第二轮：合法
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("c2", "write_tool", `{"path":"a"}`)}})
		default:
			send(&schema.Message{Role: schema.Assistant, Content: "完成"})
		}
	}}
	m, _ := newRunManager(t, []contract.Tool{tool}, factoryOf(fm))
	s := m.Registry().Create("张三", "原文 schema 预检", "manual", contract.UserPrefs{Model: "p/m"})
	t.Cleanup(func() { stopApprovalTimer(s.SID) })
	cards := 0
	onCard := func(ev session.Event) {
		if ev.Event == contract.EvApprovalRequest {
			cards++
		}
	}

	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "写", nil, onCard)
	waitTitleFlight(t, s)
	m.Registry().Persist(s) // join 在途落盘（见 waitTurnSettled 头注）
	if cards != 0 || s.StateOf() != session.StateEnded {
		t.Fatalf("入参不合法不应出审批卡、本轮应照常收束：cards=%d state=%v", cards, s.StateOf())
	}
	if tool.calls != 0 {
		t.Fatalf("入参不合法不得触达工具：calls=%d（实收 %q）", tool.calls, tool.seen)
	}
	ins := fm.inputsOf()
	if len(ins) < 2 {
		t.Fatalf("入参不合法的那轮至少应有两次模型输入（首次 + 回喂后），实得 %d", len(ins))
	}
	fed := strings.Join(toolMsgOf(ins[1]), "\n") // 第二次模型输入里的 tool 消息 = 首次回喂
	for _, want := range []string{`"ok":false`, "$.path must be string", "$.oops is not allowed"} {
		if !strings.Contains(fed, want) {
			t.Fatalf("模型应收到校验信封（缺 %q）：%s", want, fed)
		}
	}

	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "再写", nil, onCard)
	if cards != 1 {
		t.Fatalf("合法入参应出一张审批卡：cards=%d", cards)
	}
	if err := m.Channels().Approve(s.SID, "", nil, contract.ApprovalDecision{Approve: true}); err != nil {
		t.Fatalf("决议回写应成功：%v", err)
	}
	waitTurnSettled(t, m, s, "决议续流应收束")
	if tool.calls != 1 || !slices.Equal(tool.seen, []string{`{"path":"a"}`}) {
		t.Fatalf("批准后应以合法入参执行一次：calls=%d seen=%q", tool.calls, tool.seen)
	}
}
