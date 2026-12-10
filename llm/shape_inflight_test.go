package llm

// 在途界按位置判的回归（设计件 findings/2026-12-10-in-flight-boundary-design.md）：
// 在途界 = 最近一条「开轮」的 user 消息；工具结果之后插入的 user 消息（钩子上下文 /
// 运行中补充 / 系统通知 / 打断标记……引擎里十处注入、五处不带任何 Extra 标记）不结住
// 在途区。协议依据（2026-08-26 探针结论之外，2026-12-10 取回的官方文档原文）：
// Anthropic「when you return tool results, you must pass the thinking blocks … back to
// the API, complete and unmodified」，manual 模式另强制 tool_use 轮以 thinking 块开头；
// DeepSeek 带 tools 的请求必须回传 reasoning_content，否则 400。
// 旧界 = 最后一条 user：工具结果之后注入一条，本轮全部带 tool_calls 的 assistant 就被
// 判成已结算轮——开着 thinking 的模型在每个回喂步都违规。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"testing"

	"github.com/cloudwego/eino/schema"
)

// toolCallAssistant 带 tool_calls 与 reasoning 的 assistant（Extra 双键同文——anthropic
// 入站路径的形态；kind 空时不动 Extra，kind=anthropic 时靠双键发 thinking 块）。
func toolCallAssistant(id, reasoning string) *schema.Message {
	m := schema.AssistantMessage("", []schema.ToolCall{{ID: id, Type: "function", Function: schema.FunctionCall{Name: "f", Arguments: "{}"}}})
	m.ReasoningContent = reasoning
	m.Extra = map[string]any{keyClaudeThinking: reasoning, keyClaudeThinkingSignature: "sig-" + id}
	return m
}

// TestLastTurnStart 白盒：在途界下标 = 最近一条开轮 user；工具结果之后的连续 user 段
// 整段跳过。
func TestLastTurnStart(t *testing.T) {
	S, U, A, T := schema.System, schema.User, schema.Assistant, schema.Tool
	cases := []struct {
		name  string
		roles []schema.RoleType
		want  int
	}{
		{"常规多步：界在开轮 user", []schema.RoleType{S, U, A, T, A, T, A}, 1},
		{"工具结果之后注入一条：不结住", []schema.RoleType{S, U, A, T, U, A, T, U, A}, 1},
		{"连续两条注入：整段不结住", []schema.RoleType{S, U, A, T, U, U, A, T}, 1},
		{"轮收口后的下一轮：界在新问", []schema.RoleType{U, A, T, U, A, U, A}, 5},
		{"跨轮（上一轮没注入）", []schema.RoleType{U, A, T, A, U, A, T}, 4},
		{"注入之后紧跟新问：两段相连，界落回更早的开轮", []schema.RoleType{U, A, T, U, U}, 0},
		{"无 user", []schema.RoleType{S, A}, -1},
		{"空", nil, -1},
	}
	for _, tc := range cases {
		in := make([]*schema.Message, len(tc.roles))
		for i, r := range tc.roles {
			in[i] = &schema.Message{Role: r}
		}
		if got := lastTurnStart(in); got != tc.want {
			t.Errorf("%s：在途界应为 %d，实得 %d", tc.name, tc.want, got)
		}
	}
}

// TestShapeInjectedUserKeepsInFlight A1：工具结果之后注入一条 user，在途 assistant 的
// reasoning 保留（anthropic 连 Extra 双键）——没有任何消息被改写时出站视图就是入参本身。
func TestShapeInjectedUserKeepsInFlight(t *testing.T) {
	a1 := toolCallAssistant("c1", "r1")
	in := []*schema.Message{
		schema.UserMessage("问"), a1, schema.ToolMessage("结果", "c1"),
		schema.UserMessage("PostToolUse:probe hook additional context: ctx"),
	}
	for _, kind := range []string{"", "anthropic"} {
		got := ShapeMessagesForKind(in, kind)
		if len(got) != 4 || got[1] != a1 {
			t.Fatalf("kind=%q：工具结果之后的 user 消息不得结住在途区（在途 assistant 应原样透传），实得 %d 条、原指针=%v",
				kind, len(got), len(got) > 1 && got[1] == a1)
		}
	}
}

// TestShapeConsecutiveInjectionsDontSettle A2：连续两条注入（运行中补充 + 系统注入）与
// 「第一步之后注入、第二步在其后」——本轮全部带 tool_calls 的 assistant 都算在途。
func TestShapeConsecutiveInjectionsDontSettle(t *testing.T) {
	a1, a2 := toolCallAssistant("c1", "r1"), toolCallAssistant("c2", "r2")
	cases := []struct {
		name string
		in   []*schema.Message
	}{
		{"连续两条注入", []*schema.Message{
			schema.UserMessage("问"), a1, schema.ToolMessage("r1", "c1"), schema.UserMessage("运行中补充"), schema.UserMessage("系统通知"), a2, schema.ToolMessage("r2", "c2"),
		}},
		{"第一步之后注入、第二步在其后", []*schema.Message{
			schema.UserMessage("问"), a1, schema.ToolMessage("r1", "c1"), schema.UserMessage("钩子上下文"), a2, schema.ToolMessage("r2", "c2"),
		}},
	}
	for _, kind := range []string{"", "anthropic"} {
		for _, tc := range cases {
			got := ShapeMessagesForKind(tc.in, kind)
			if len(got) != len(tc.in) || got[1] != a1 || got[len(got)-2] != a2 {
				t.Fatalf("kind=%q %s：两步都应在途（原样透传），实得 %d 条、原指针=%v/%v",
					kind, tc.name, len(got), got[1] == a1, len(got) > 1 && got[len(got)-2] == a2)
			}
		}
	}
}

// TestShapeSettledTurnStillStripped A3 A4：界只放宽「工具结果之后的插入段」——轮收口后的
// 下一轮（上一轮照剥）与跨轮（两分规则的另一半）不变。
func TestShapeSettledTurnStillStripped(t *testing.T) {
	a1, a2 := toolCallAssistant("c1", "r1"), toolCallAssistant("c2", "r2")
	cases := []struct {
		name string
		in   []*schema.Message
		// 各下标的期望：true = 在途（原指针透传），false = 已结算（剥后克隆）
		want map[int]bool
	}{
		{"收口前被注入、下一轮照剥", []*schema.Message{
			schema.UserMessage("问"), a1, schema.ToolMessage("r1", "c1"), schema.UserMessage("钩子上下文"),
			schema.AssistantMessage("答", nil), schema.UserMessage("新问"),
		}, map[int]bool{1: false}},
		{"跨轮（上一轮没注入）", []*schema.Message{
			schema.UserMessage("问"), a1, schema.ToolMessage("r1", "c1"),
			schema.AssistantMessage("答", nil), schema.UserMessage("新问"), a2, schema.ToolMessage("r2", "c2"),
		}, map[int]bool{1: false, 5: true}},
	}
	for _, kind := range []string{"", "anthropic"} {
		for _, tc := range cases {
			got := ShapeMessagesForKind(tc.in, kind)
			if len(got) != len(tc.in) {
				t.Fatalf("kind=%q %s：消息数应不变，实得 %d", kind, tc.name, len(got))
			}
			for i, inFlight := range tc.want {
				// 在途 = 原指针透传；已结算 = 剥后的克隆（reasoning 清空）
				m := got[i]
				if inFlight && m != tc.in[i] || !inFlight && (m == tc.in[i] || m.ReasoningContent != "") {
					t.Fatalf("kind=%q %s：下标 %d 在途=%v 不符，实得原指针=%v reasoning=%q",
						kind, tc.name, i, inFlight, m == tc.in[i], m.ReasoningContent)
				}
			}
		}
	}
}

// TestShapeInjectedThenNextTurnKeeps 边界（钉现状，设计件「边界」）：收口前被注入、下一轮
// 紧跟（中间没有收口回复——打断标记后直接再问就是这形态）——两段 user 相连、前一段的前一条
// 是 tool，界落回更早的开轮 user：被打断那轮的 reasoning 多留一条。两家协议都合法
// （Anthropic「可以省」不是「必须省」；DeepSeek 本就要求回传），只略费 token；位置规则
// 分不出「插入」与「打断后再问」，不为省 token 把界收紧。
func TestShapeInjectedThenNextTurnKeeps(t *testing.T) {
	a1 := toolCallAssistant("c1", "r1")
	in := []*schema.Message{
		schema.UserMessage("问"), a1, schema.ToolMessage("r1", "c1"), schema.UserMessage("（系统注记）上一轮执行被中断"), schema.UserMessage("新问"),
	}
	for _, kind := range []string{"", "anthropic"} {
		if got := ShapeMessagesForKind(in, kind); len(got) != 5 || got[1] != a1 {
			t.Fatalf("kind=%q：多留一条（原样透传）是既定边界，实得 %d 条、原指针=%v", kind, len(got), len(got) > 1 && got[1] == a1)
		}
	}
}

// legacyShape T6 之前的整形规则（界 = 最后一条 user），只作对照——别跟着 shape.go 改。
func legacyShape(input []*schema.Message, kind string) []*schema.Message {
	lastUser := -1
	for i := len(input) - 1; i >= 0; i-- {
		if input[i].Role == schema.User {
			lastUser = i
			break
		}
	}
	anthropic := kind == kindAnthropic
	changed := false
	out := make([]*schema.Message, 0, len(input))
	for i, m := range input {
		inFlight := i > lastUser && len(m.ToolCalls) > 0
		if m.Role == schema.Assistant && !inFlight && (m.ReasoningContent != "" || (anthropic && hasExtraThinking(m))) {
			clone := *m
			clone.ReasoningContent = ""
			if anthropic && len(clone.Extra) > 0 {
				ex := make(map[string]any, len(clone.Extra))
				for k, v := range clone.Extra {
					if k != keyClaudeThinking && k != keyClaudeThinkingSignature {
						ex[k] = v
					}
				}
				clone.Extra = ex
			}
			if clone.Content != "" || len(clone.ToolCalls) > 0 {
				out = append(out, &clone)
			}
			changed = true
			continue
		}
		out = append(out, m)
	}
	if !changed {
		return input
	}
	return out
}

// TestShapeZeroChangeWithoutToolThenUser 红线：消息序列里没有「工具结果之后紧跟 user 消息」
// 这种形态时，出站视图与旧界逐消息相同——穷举长度 1~7 的全部角色序列（4^n，两种 kind）。
// 有这种形态时新界只会多留、不会少留（多留合法，见设计件）。
func TestShapeZeroChangeWithoutToolThenUser(t *testing.T) {
	roles := []schema.RoleType{schema.System, schema.User, schema.Assistant, schema.Tool}
	// 序号 → 消息：assistant 一律带 tool_calls 与 reasoning（剥离面全覆盖）
	build := func(seq []schema.RoleType) []*schema.Message {
		in := make([]*schema.Message, len(seq))
		for i, r := range seq {
			switch r {
			case schema.System:
				in[i] = schema.SystemMessage("s")
			case schema.User:
				in[i] = schema.UserMessage("u")
			case schema.Assistant:
				in[i] = toolCallAssistant(fmt.Sprintf("c%d", i), "r")
			case schema.Tool:
				in[i] = schema.ToolMessage("t", fmt.Sprintf("c%d", i-1))
			}
		}
		return in
	}
	// 保留 = 出站视图里该下标仍是入参的原指针（被剥 = 换成克隆）。这里的 assistant 都带
	// tool_calls，不会有「剥后零负载整条剔除」，下标对齐。
	kept := func(msgs, in []*schema.Message) map[int]bool {
		out := map[int]bool{}
		for i, m := range msgs {
			if len(m.ToolCalls) > 0 && m == in[i] {
				out[i] = true
			}
		}
		return out
	}
	n, changed := 0, 0
	var walk func(seq []schema.RoleType, hasInj bool)
	walk = func(seq []schema.RoleType, hasInj bool) {
		if len(seq) > 0 {
			n++
			in := build(seq)
			for _, kind := range []string{"", "anthropic"} {
				got := ShapeMessagesForKind(in, kind)
				if !hasInj {
					if !reflect.DeepEqual(got, legacyShape(in, kind)) {
						t.Fatalf("无「工具结果之后紧跟 user」的序列 %v（kind=%q）出站视图变了", seq, kind)
					}
					continue
				}
				changed++
				now, before := kept(got, in), kept(legacyShape(in, kind), in)
				for i := range before {
					if !now[i] {
						t.Fatalf("序列 %v（kind=%q）：下标 %d 新界少留了旧界保留的 reasoning", seq, kind, i)
					}
				}
			}
		}
		if len(seq) == 7 {
			return
		}
		for _, r := range roles {
			last := schema.Tool
			if len(seq) > 0 {
				last = seq[len(seq)-1]
			}
			walk(append(seq, r), hasInj || (last == schema.Tool && r == schema.User))
		}
	}
	walk(nil, false)
	if n != (4+16+64+256+1024+4096+16384) || changed == 0 {
		t.Fatalf("穷举规模不对：序列 %d、含注入形态 %d", n, changed)
	}
}

// TestShapeClaudeWireInjectedUser A5：claude 适配器出站报文（httptest 抓包）——工具结果
// 之后跟一条 user 消息（钩子上下文）时，带 tool_use 的 assistant 仍带 thinking 块（含
// signature）。基座走 manual 模式（thinking enabled + 预算），官方协议对这种请求强制
// 「最后一个 assistant 轮以 thinking 块开头」；旧界下 wire 上没有 thinking 块而
// thinking 配置是开着的。其后是 tool_result 与文本两条连续 user——适配器只合并相邻的
// tool-result（mergeAdjacentToolResults），不合并文本：与上游「折进最后一个 tool_result」
// 的登记差异（台账 R10），本测试钉现状、不是对位。
func TestShapeClaudeWireInjectedUser(t *testing.T) {
	var mu sync.Mutex
	var bodies [][]byte
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, raw)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`))
	}))
	defer ts.Close()
	p := ProviderSpec{Kind: "anthropic", BaseURL: ts.URL, APIKey: "k"}
	spec := ModelSpec{ID: "m"}
	a1 := toolCallAssistant("c1", "在途思考")
	cases := []struct {
		name string
		in   []*schema.Message
	}{
		{"无注入（对照）", []*schema.Message{schema.UserMessage("问"), a1, schema.ToolMessage("结果", "c1")}},
		{"工具结果之后注入 user（钩子上下文）", []*schema.Message{schema.UserMessage("问"), a1, schema.ToolMessage("结果", "c1"),
			schema.UserMessage("PostToolUse:probe hook additional context: ctx")}},
	}
	for _, tc := range cases {
		raw, err := newClaudeModel(context.Background(), p, spec, "low")
		if err != nil {
			t.Fatalf("%s：%v", tc.name, err)
		}
		mu.Lock()
		before := len(bodies)
		mu.Unlock()
		if _, err := NewHistoryShapeModel(raw, "anthropic").Generate(context.Background(), tc.in); err != nil {
			t.Fatalf("%s：%v", tc.name, err)
		}
		mu.Lock()
		if len(bodies) != before+1 {
			mu.Unlock()
			t.Fatalf("%s：应恰一次出站请求，实得 %d", tc.name, len(bodies)-before)
		}
		body := bodies[before]
		mu.Unlock()

		var req struct {
			Thinking *struct {
				Type string `json:"type"`
			} `json:"thinking"`
			Messages []struct {
				Role    string `json:"role"`
				Content []struct {
					Type      string  `json:"type"`
					Text      *string `json:"text"`
					Thinking  *string `json:"thinking"`
					Signature *string `json:"signature"`
				} `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			t.Fatalf("%s：出站报文不是 JSON：%v", tc.name, err)
		}
		if req.Thinking == nil || req.Thinking.Type != "enabled" {
			t.Fatalf("%s：前置——thinking 配置应 enabled（manual 模式），实得 %+v", tc.name, req.Thinking)
		}
		if len(req.Messages) < 2 || req.Messages[1].Role != "assistant" || len(req.Messages[1].Content) < 2 ||
			req.Messages[1].Content[0].Type != "thinking" || req.Messages[1].Content[1].Type != "tool_use" {
			t.Fatalf("%s：带 tool_use 的 assistant 应以 thinking 块开头：%s", tc.name, wireShape(req.Messages))
		}
		if sig := req.Messages[1].Content[0].Signature; sig == nil || *sig == "" || *sig != "sig-c1" {
			t.Fatalf("%s：thinking 块应带 signature（complete and unmodified）：%s", tc.name, wireShape(req.Messages))
		}
		if len(tc.in) == 4 {
			if len(req.Messages) != 4 || req.Messages[2].Role != "user" || req.Messages[2].Content[0].Type != "tool_result" ||
				req.Messages[3].Role != "user" || req.Messages[3].Content[0].Type != "text" {
				t.Fatalf("%s：其后应是 tool_result 与文本两条连续 user：%s", tc.name, wireShape(req.Messages))
			}
		}
	}
}

// wireShape 出站报文的紧凑形状（断言失败时打印）。
func wireShape(msgs []struct {
	Role    string `json:"role"`
	Content []struct {
		Type      string  `json:"type"`
		Text      *string `json:"text"`
		Thinking  *string `json:"thinking"`
		Signature *string `json:"signature"`
	} `json:"content"`
}) string {
	out := ""
	for _, m := range msgs {
		out += m.Role + "{"
		for _, c := range m.Content {
			out += c.Type + ","
		}
		out += "} "
	}
	return out
}
