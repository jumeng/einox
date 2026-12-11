package einoext

// MCP 工具富 schema 透传（设计件 findings/2026-12-11-mcp-raw-schema-design.md）。
// 契约面带原文（contract.Schema.Raw），模型可见面 = server 声明的 schema（经
// mcp-go 解码面之后）。模型可见面取 Adapt 后工具的 Info(ctx)——引擎喂给模型的
// 那一份；两种协议的线上形状用 httptest 假端点截请求体；真实 stdio 传输用
// 测试二进制自身当 server（EINOX_MCP_HELPER_RICH=1 追加富 schema 工具）。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/cloudwego/eino-ext/components/model/claude"
	einoopenai "github.com/cloudwego/eino-ext/components/model/openai"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/mid"
)

// richSchema 富 schema 样例（server 声明的 inputSchema）：富关键字全占（$defs /
// $ref / oneOf / anyOf / const / default / format / pattern /
// additionalProperties / 数量约束）+ 一个可空参数（type 数组）——后者会让最小
// 子集投影整体失败。
const richSchema = `{
  "type": "object",
  "properties": {
    "mode":   {"type": "string", "enum": ["fast", "slow"], "default": "fast", "description": "模式"},
    "n":      {"type": "integer", "minimum": 1, "maximum": 10},
    "when":   {"type": ["string", "null"], "description": "可空字符串"},
    "target": {"oneOf": [
      {"type": "string", "format": "uri"},
      {"type": "object", "properties": {"ref": {"$ref": "#/$defs/ref"}}, "required": ["ref"], "additionalProperties": false}
    ]},
    "tags":   {"type": "array", "items": {"type": "string", "pattern": "^[a-z]+$"}, "minItems": 1, "uniqueItems": true},
    "meta":   {"$ref": "#/$defs/meta"},
    "const":  {"const": "fixed"},
    "anyof":  {"anyOf": [{"type": "string"}, {"type": "integer"}]}
  },
  "$defs": {
    "ref":  {"type": "object", "properties": {"kind": {"type": "string"}, "id": {"type": "string"}}, "required": ["kind", "id"]},
    "meta": {"type": "object", "properties": {"labels": {"type": "object", "additionalProperties": {"type": "string"}}}}
  },
  "required": ["mode"],
  "additionalProperties": false
}`

type rawSchemaCase struct{ name, schema string }

// richSchemaCases 富 schema 工具样例：名称 → server 声明的 inputSchema。
//   - rich：见上；
//   - nullable / numenum：单看就是「投影失败 → Params nil」的两种形状（嵌套
//     type 数组、非字符串 enum）；
//   - notype：未声明根层 type；
//   - defs7：draft-07 的 definitions + #/definitions/… 引用。
var richSchemaCases = []rawSchemaCase{
	{"rich", richSchema},
	{"nullable", `{"type":"object","properties":{"q":{"type":["string","null"],"description":"可空"}}}`},
	{"numenum", `{"type":"object","properties":{"level":{"type":"integer","enum":[1,2,3]}}}`},
	{"notype", `{"properties":{"a":{"type":"string"}}}`},
	{"defs7", `{"type":"object","definitions":{"pet":{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}},"properties":{"pet":{"$ref":"#/definitions/pet"}},"required":["pet"]}`},
}

// richEdgeCases 依赖面的三个事实（钉现状——改红先看依赖是否变了通道；见
// TestMCPSchemaStdioTransport）：
//   - free：布尔属性 schema（jsonschema 认，到模型是 true）；
//   - root-anyof：根层 anyOf——mcp-go 客户端解码只留五个根层键，到不了基座；
//   - choice：非标准 nullable——不在 jsonschema.Schema 字段集，ParamsOf 被丢。
var richEdgeCases = []rawSchemaCase{
	{"free", `{"type":"object","properties":{"free":true}}`},
	{"root-anyof", `{"type":"object","anyOf":[{"type":"object"},{"type":"null"}],"properties":{"a":{"type":"string"}}}`},
	{"choice", `{"type":"object","properties":{"choice":{"type":"string","nullable":true}}}`},
}

// echoArgs 替身工具处理器：把收到的入参回成文本（「参数原样透传到 server」
// 的判据面）。
func echoArgs(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	b, err := json.Marshal(req.GetArguments())
	if err != nil {
		return nil, err
	}
	return mcp.NewToolResultText(string(b)), nil
}

// addRichSchemaTools 往替身 server 登记富 schema 工具（同进程替身与 stdio
// 替身共用一份清单）。
func addRichSchemaTools(srv *server.MCPServer) {
	for _, cs := range [][]rawSchemaCase{richSchemaCases, richEdgeCases} {
		for _, c := range cs {
			srv.AddTool(mcp.NewToolWithRawSchema(c.name, "工具 "+c.name, json.RawMessage(c.schema)), echoArgs)
		}
	}
}

// richFaces 带富 schema 工具的同进程替身面（server 名 rich → 工具名
// mcp__rich__<name>）。
func richFaces(t *testing.T) []contract.Tool {
	t.Helper()
	srv := server.NewMCPServer("rich", "1.0")
	addRichSchemaTools(srv)
	d := newDialCounter()
	d.stub("rich", srv)
	return newTestFaces(t, context.Background(), d.dial, inProcSpec("rich")).Tools()
}

// richTool 按名取面内工具。
func richTool(t *testing.T, ts []contract.Tool, name string) contract.Tool {
	t.Helper()
	for _, tl := range ts {
		if tl.Info().Name == name {
			return tl
		}
	}
	t.Fatalf("工具 %s 不在面内（有：%v）", name, toolNames(ts))
	return nil
}

// parseObject JSON 对象 → map。
func parseObject(t *testing.T, b []byte, what string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil || m == nil {
		t.Errorf("%s：应是 JSON 对象，实得 %s（err=%v）", what, b, err)
		return nil
	}
	return m
}

// schemaView 模型可见 schema 的 JSON 视图（ParamsOneOf → JSON Schema →
// map）；ParamsOneOf 为 nil = nil。
func schemaView(t *testing.T, po *schema.ParamsOneOf) map[string]any {
	t.Helper()
	if po == nil {
		return nil
	}
	js, err := po.ToJSONSchema()
	if err != nil || js == nil {
		t.Fatalf("ToJSONSchema：js=%v err=%v", js, err)
	}
	b, err := json.Marshal(js)
	if err != nil {
		t.Fatalf("模型可见 schema 序列化失败：%v", err)
	}
	return parseObject(t, b, "模型可见 schema")
}

// modelInfos 引擎喂给模型的那一份：每个适配后工具的 Info(ctx)。
func modelInfos(t *testing.T, ts []contract.Tool) []*schema.ToolInfo {
	t.Helper()
	var out []*schema.ToolInfo
	for _, bt := range Adapt(ts) {
		info, err := bt.Info(context.Background())
		if err != nil || info == nil {
			t.Fatalf("Info：err=%v info=%v", err, info)
		}
		out = append(out, info)
	}
	return out
}

// modelSchema 模型可见 schema：Adapt → Info(ctx) → ParamsOneOf。
func modelSchema(t *testing.T, ts []contract.Tool, name string) map[string]any {
	t.Helper()
	for _, info := range modelInfos(t, ts) {
		if info.Name == name {
			return schemaView(t, info.ParamsOneOf)
		}
	}
	t.Fatalf("模型工具表里没有 %s", name)
	return nil
}

// schemaPath 沿嵌套对象取值（seg[idx] 走数组下标）；到不了 = false。
func schemaPath(v any, path ...string) (any, bool) {
	cur := v
	for _, p := range path {
		seg, idx := p, ""
		if i := strings.IndexByte(p, '['); i >= 0 {
			seg, idx = p[:i], strings.TrimSuffix(p[i+1:], "]")
		}
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[seg]; !ok {
			return nil, false
		}
		if idx != "" {
			arr, ok := cur.([]any)
			if !ok {
				return nil, false
			}
			n, err := strconv.Atoi(idx)
			if err != nil || n >= len(arr) {
				return nil, false
			}
			cur = arr[n]
		}
	}
	return cur, true
}

func assertSchemaValue(t *testing.T, m map[string]any, want any, what string, path ...string) {
	t.Helper()
	if got, ok := schemaPath(m, path...); !ok || !reflect.DeepEqual(got, want) {
		t.Errorf("%s：期望 %v，实得 %v（在=%v）", what, want, got, ok)
	}
}

func assertSchemaAbsent(t *testing.T, m map[string]any, what string, path ...string) {
	t.Helper()
	if got, ok := schemaPath(m, path...); ok {
		t.Errorf("%s：应不存在，实得 %v", what, got)
	}
}

// jsonEq 两段 JSON 语义相等。
func jsonEq(a, b []byte) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// assertRichKeywords 富 schema 的关键字是否都在「这份 map」里（模型可见面与
// OpenAI 线上共用）。
func assertRichKeywords(t *testing.T, m map[string]any, face string) {
	t.Helper()
	assertSchemaValue(t, m, "object", face+" 根层 type", "type")
	assertSchemaValue(t, m, false, face+" 根层 additionalProperties", "additionalProperties")
	assertSchemaValue(t, m, []any{"mode"}, face+" 根层 required", "required")
	assertSchemaValue(t, m, "fast", face+" default", "properties", "mode", "default")
	assertSchemaValue(t, m, []any{"fast", "slow"}, face+" 字符串 enum", "properties", "mode", "enum")
	assertSchemaValue(t, m, 1.0, face+" minimum", "properties", "n", "minimum")
	assertSchemaValue(t, m, 10.0, face+" maximum", "properties", "n", "maximum")
	assertSchemaValue(t, m, []any{"string", "null"}, face+" 可空参数 type 数组", "properties", "when", "type")
	assertSchemaValue(t, m, "uri", face+" oneOf 里的 format", "properties", "target", "oneOf[0]", "format")
	assertSchemaValue(t, m, false, face+" oneOf 里的 additionalProperties", "properties", "target", "oneOf[1]", "additionalProperties")
	assertSchemaValue(t, m, "#/$defs/ref", face+" oneOf 里的 $ref", "properties", "target", "oneOf[1]", "properties", "ref", "$ref")
	assertSchemaValue(t, m, "^[a-z]+$", face+" pattern", "properties", "tags", "items", "pattern")
	assertSchemaValue(t, m, 1.0, face+" minItems", "properties", "tags", "minItems")
	assertSchemaValue(t, m, true, face+" uniqueItems", "properties", "tags", "uniqueItems")
	assertSchemaValue(t, m, "#/$defs/meta", face+" 属性上的 $ref", "properties", "meta", "$ref")
	assertSchemaValue(t, m, "fixed", face+" const", "properties", "const", "const")
	assertSchemaValue(t, m, "integer", face+" anyOf", "properties", "anyof", "anyOf[1]", "type")
	assertSchemaValue(t, m, []any{"kind", "id"}, face+" $defs 里的 required", "$defs", "ref", "required")
}

// TestMCPSchemaCarriesRaw MCP 面登记原文（契约面的两份内容）：
//   - Raw：模型可见面的原文，根层 type 恒 object；
//   - 投影：可表示的与此前一致；不可表示的（嵌套 type 数组 / 非字符串 enum）
//     整体留空——不是 nil，也不是解到一半的半截（此前是整个 Params 变 nil）。
func TestMCPSchemaCarriesRaw(t *testing.T) {
	ts := richFaces(t)
	// 投影按 JSON 形比（Raw 是 json:"-"，不进投影的 JSON）：不可表示的三个
	// 整体留空、只剩根层 type；可表示的两个与此前一致。
	wantProj := map[string]string{
		"rich":     `{"type":"object"}`,
		"nullable": `{"type":"object"}`,
		"numenum":  `{"type":"object"}`,
		"notype":   `{"type":"object","properties":{"a":{"type":"string"}}}`,
		"defs7":    `{"type":"object","properties":{"pet":{}},"required":["pet"]}`,
	}
	for _, c := range richSchemaCases {
		t.Run(c.name, func(t *testing.T) {
			p := richTool(t, ts, "mcp__rich__"+c.name).Info().Params
			if p == nil {
				t.Fatal("Params 不应为 nil（原文在；投影字段另有或留空）")
			}
			raw := parseObject(t, p.Raw, "原文")
			assertSchemaValue(t, raw, "object", "原文根层 type", "type")

			proj, err := json.Marshal(p)
			if err != nil {
				t.Fatalf("投影序列化失败：err=%v", err)
			}
			if want := wantProj[c.name]; !jsonEq(proj, []byte(want)) {
				t.Errorf("投影不符：期望 %s，实得 %s", want, proj)
			}
			switch c.name {
			case "notype":
				assertSchemaValue(t, raw, "string", "原文的属性", "properties", "a", "type")
			case "defs7":
				// mcp-go 解码面：definitions 改名 $defs、#/definitions/… 引用同步改写（不悬空）
				assertSchemaValue(t, raw, "#/$defs/pet", "原文的 $ref", "properties", "pet", "$ref")
				assertSchemaValue(t, raw, "string", "原文 $defs 里的属性", "$defs", "pet", "properties", "name", "type")
			}
		})
	}

	t.Run("根层归一的边角", func(t *testing.T) {
		// 经 mcp.Tool.RawInputSchema 喂精确字节：客户端侧它恒空（mcp-go 没有
		// Tool.UnmarshalJSON），这里当注入点用——也是唯一不经 float64 往返就能
		// 喂原文的地方。
		for _, c := range []struct{ name, in, wantRaw string }{
			{"缺 type 补 object", `{"properties":{}}`, `{"type":"object","properties":{}}`},
			{"type 是空串补 object", `{"type":"","properties":{}}`, `{"type":"object","properties":{}}`},
			{"type 是数组补 object（上游恒强制 object）", `{"type":["object","null"]}`, `{"type":"object"}`},
			{"声明了别的字符串不动（与投影一致）", `{"type":"string","properties":{}}`, `{"type":"string","properties":{}}`},
		} {
			p := mcpToolParams(&mcp.Tool{RawInputSchema: json.RawMessage(c.in)})
			if p == nil {
				t.Errorf("%s：应拿到原文，实得 nil", c.name)
				continue
			}
			if !jsonEq(p.Raw, []byte(c.wantRaw)) {
				t.Errorf("%s：原文期望 %s，实得 %s", c.name, c.wantRaw, p.Raw)
			}
		}
		// 数字字面量原样：不经 map[string]any（encoding/json 会解成 float64——
		// 大整数精度丢、1e2 改形）
		p := mcpToolParams(&mcp.Tool{RawInputSchema: json.RawMessage(`{"properties":{"n":{"const":9007199254740993,"minimum":1e2}}}`)})
		if p == nil {
			t.Error("数字字面量：应拿到原文，实得 nil")
		} else {
			var obj map[string]json.RawMessage
			if err := json.Unmarshal(p.Raw, &obj); err != nil {
				t.Fatalf("原文不是 JSON 对象：err=%v（%s）", err, p.Raw)
			}
			if got := string(obj["properties"]); got != `{"n":{"const":9007199254740993,"minimum":1e2}}` {
				t.Errorf("数字字面量应原样，实得 %s", got)
			}
		}
		// 整体不是 JSON 对象：原文拿不到——投影拿得到就只给投影，拿不到 = nil
		// （= 此前投影失败的行为）；不 panic。
		if p := mcpToolParams(&mcp.Tool{RawInputSchema: json.RawMessage(`null`)}); p == nil || p.Type != "object" || len(p.Raw) != 0 {
			t.Errorf("null 原文：应只有投影 {type:object}，实得 %+v", p)
		}
		for _, in := range []string{`[]`, `"x"`, `5`, `{bad`} {
			if p := mcpToolParams(&mcp.Tool{RawInputSchema: json.RawMessage(in)}); p != nil {
				t.Errorf("原文 %s 不是对象且投影不可表示：应 nil，实得 %+v", in, p)
			}
		}
	})
}

// TestMCPSchemaModelSeesRaw 主判据：模型可见面（Adapt → Info(ctx) →
// ToJSONSchema）= 原文的关键字逐项在。此前 nullable / numenum 这两种形状的
// 模型可见 schema 是 null（模型看到「这个工具没有参数」），$ref 属性是 true
// （不限）。
func TestMCPSchemaModelSeesRaw(t *testing.T) {
	ts := richFaces(t)
	assertRichKeywords(t, modelSchema(t, ts, "mcp__rich__rich"), "模型可见面")

	m := modelSchema(t, ts, "mcp__rich__nullable")
	assertSchemaValue(t, m, []any{"string", "null"}, "可空参数 type 数组", "properties", "q", "type")
	m = modelSchema(t, ts, "mcp__rich__numenum")
	assertSchemaValue(t, m, []any{1.0, 2.0, 3.0}, "数字 enum", "properties", "level", "enum")
	m = modelSchema(t, ts, "mcp__rich__notype")
	assertSchemaValue(t, m, "object", "未声明 type 补 object", "type")
	assertSchemaValue(t, m, "string", "未声明 type 的属性", "properties", "a", "type")
	m = modelSchema(t, ts, "mcp__rich__defs7")
	assertSchemaValue(t, m, "#/$defs/pet", "$ref", "properties", "pet", "$ref")
	assertSchemaValue(t, m, "string", "$defs 里的属性", "$defs", "pet", "properties", "name", "type")
}

// captureModelRequests 用 httptest 假端点收下模型请求体（每个请求一条；reply
// 是假端点的回包）。call 拿到端点 base URL 后发起模型调用。
func captureModelRequests(t *testing.T, reply string, call func(base string)) [][]byte {
	t.Helper()
	var mu sync.Mutex
	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	}))
	defer srv.Close()
	call(srv.URL)
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) == 0 {
		t.Fatal("假端点没收到模型请求")
	}
	return bodies
}

// generateWithTools 带工具表发一次模型调用（引擎喂给模型的那一份 = 适配后
// 工具的 Info）。
func generateWithTools(t *testing.T, cm model.ToolCallingChatModel, infos []*schema.ToolInfo) {
	t.Helper()
	bound, err := cm.WithTools(infos)
	if err != nil {
		t.Fatalf("WithTools：err=%v", err)
	}
	if _, err := bound.Generate(context.Background(), []*schema.Message{schema.UserMessage("hi")}); err != nil {
		t.Fatalf("Generate：err=%v", err)
	}
}

// wireParameters OpenAI 协议请求体 → 工具名 → function.parameters 原文。
func wireParameters(t *testing.T, body []byte) map[string]json.RawMessage {
	t.Helper()
	var req struct {
		Tools []struct {
			Function *struct {
				Name       string          `json:"name"`
				Parameters json.RawMessage `json:"parameters"`
			} `json:"function"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(body, &req); err != nil {
		t.Fatalf("OpenAI 请求体不是 JSON：err=%v", err)
	}
	out := map[string]json.RawMessage{}
	for _, tl := range req.Tools {
		if tl.Function != nil {
			out[tl.Function.Name] = tl.Function.Parameters
		}
	}
	return out
}

// TestMCPSchemaWireOpenAI OpenAI 协议线上：tools[].function.parameters = 完整
// schema（适配器把整个 jsonschema.Schema 上线）。此前 nullable 这种形状在线上
// 是 "parameters":null。
func TestMCPSchemaWireOpenAI(t *testing.T) {
	const reply = `{"id":"x","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`
	infos := modelInfos(t, richFaces(t))
	bodies := captureModelRequests(t, reply, func(base string) {
		cm, err := einoopenai.NewChatModel(context.Background(), &einoopenai.ChatModelConfig{BaseURL: base, APIKey: "k", Model: "m"})
		if err != nil {
			t.Fatalf("NewChatModel：err=%v", err)
		}
		generateWithTools(t, cm, infos)
	})
	params := wireParameters(t, bodies[0])
	assertRichKeywords(t, parseObject(t, params["mcp__rich__rich"], "OpenAI 线上 rich 的 parameters"), "OpenAI 线上")
	assertSchemaValue(t, parseObject(t, params["mcp__rich__nullable"], "OpenAI 线上 nullable 的 parameters"),
		[]any{"string", "null"}, "OpenAI 线上 可空参数 type 数组", "properties", "q", "type")
}

// TestMCPSchemaWireClaudePinsAdapterLimit Claude 协议线上——钉的是 eino-ext
// claude 适配器的限制，不是正确形状：toAnthropicToolParam 只取根层
// properties / required（claude.go:545-562；SDK 的 ToolInputSchemaParam.
// ExtraFields 没被用上）。根层 $defs / additionalProperties 不上线，嵌套
// $ref: "#/$defs/…" 悬空（登记差异，执行提示词台账 R8）。本条改红先看
// eino-ext 是否补了根层通道，再更新登记。
func TestMCPSchemaWireClaudePinsAdapterLimit(t *testing.T) {
	const reply = `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":1,"output_tokens":1}}`
	infos := modelInfos(t, richFaces(t))
	bodies := captureModelRequests(t, reply, func(base string) {
		// MaxTokens 协议必填
		cm, err := claude.NewChatModel(context.Background(), &claude.Config{BaseURL: &base, APIKey: "k", Model: "m", MaxTokens: 64})
		if err != nil {
			t.Fatalf("NewChatModel：err=%v", err)
		}
		generateWithTools(t, cm, infos)
	})
	var req struct {
		Tools []struct {
			Name        string          `json:"name"`
			InputSchema json.RawMessage `json:"input_schema"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(bodies[0], &req); err != nil {
		t.Fatalf("Claude 请求体不是 JSON：err=%v", err)
	}
	inputSchemas := map[string]json.RawMessage{}
	for _, tl := range req.Tools {
		inputSchemas[tl.Name] = tl.InputSchema
	}
	m := parseObject(t, inputSchemas["mcp__rich__rich"], "Claude 线上 rich 的 input_schema")
	assertSchemaValue(t, m, "object", "Claude 线上 根层 type", "type")
	assertSchemaValue(t, m, []any{"string", "null"}, "Claude 线上 嵌套富关键字", "properties", "when", "type")
	assertSchemaValue(t, m, []any{"mode"}, "Claude 线上 根层 required", "required")
	assertSchemaAbsent(t, m, "根层 $defs（适配器限制）", "$defs")
	assertSchemaAbsent(t, m, "根层 additionalProperties（适配器限制）", "additionalProperties")
	assertSchemaValue(t, m, "#/$defs/meta", "悬空的 $ref（适配器限制）", "properties", "meta", "$ref")
	assertSchemaValue(t, parseObject(t, inputSchemas["mcp__rich__nullable"], "Claude 线上 nullable 的 input_schema"),
		[]any{"string", "null"}, "Claude 线上 可空参数 type 数组", "properties", "q", "type")
}

// TestMCPSchemaInvokeUnchanged 调用照旧：入参原样到 server、结果照旧（上游
// McpToolOutput 形状的文本块）。本条测的是面本身（mcpFaceTool.Invoke 不校验、
// 不改写——含 null 值与未声明的键）；校验是另一层（hitl.WrapTools 里的
// mid.Validate），带原文的工具按原文校验，见 TestMCPSchemaValidateSurface。
func TestMCPSchemaInvokeUnchanged(t *testing.T) {
	ts := richFaces(t)
	for _, c := range []struct{ tool, args string }{
		{"mcp__rich__nullable", `{"q":null}`},
		{"mcp__rich__nullable", `{"q":"x"}`},
		{"mcp__rich__numenum", `{"level":2}`},
		{"mcp__rich__rich", `{"mode":"fast","when":null,"meta":{"labels":{"k":"v"}},"undeclared":"未声明的键照旧透传"}`},
	} {
		if got := callText(t, ts, c.tool, c.args); !jsonEq([]byte(got), []byte(c.args)) {
			t.Errorf("%s 入参应原样到 server：期望 %s，实得 %s", c.tool, c.args, got)
		}
	}
}

// TestMCPSchemaValidateSurface 校验面与 MCP 面组合的结果：T9b 起带原文的工具按
// 原文校验（mid/rawschema.go，设计件 findings/2026-12-11-tool-input-schema-validation-
// design.md）——原文就是模型可见的 schema，这里的 nullable 工具是 type 数组的可空
// 参数 q：q 为 null / 字符串放行到 server，q 为数字被拦（上游行文 `$.q must be
// string or null`，不是投影的「params.q 必须是 …」）；入参不是 JSON 对象时被根层
// type 拦下。〔T9 当时钉的是「投影留空 → 不按属性设防（{"q":5} 放行）」，自 T9b 起
// 不再成立——它钉的现状被原文校验取代。〕
func TestMCPSchemaValidateSurface(t *testing.T) {
	vt := mid.Validate(richTool(t, richFaces(t), "mcp__rich__nullable"))
	for _, args := range []string{`{"q":null}`, `{"q":"x"}`, `{"other":true}`, `{"q":"x","other":1}`} {
		if got := callText(t, []contract.Tool{vt}, "mcp__rich__nullable", args); !jsonEq([]byte(got), []byte(args)) {
			t.Errorf("入参 %s 应放行并原样到 server：实得 %s", args, got)
		}
	}
	if _, err := vt.Invoke(context.Background(), json.RawMessage(`{"q":5}`)); err == nil ||
		!strings.Contains(err.Error(), "$.q must be string or null") || strings.Contains(err.Error(), "params.") {
		t.Errorf("q 为数字应被原文的 type 数组拦下，实得 err=%v", err)
	}
	for _, args := range []string{`"not-an-object"`, `[]`} {
		if _, err := vt.Invoke(context.Background(), json.RawMessage(args)); err == nil || !strings.Contains(err.Error(), "$ must be object") {
			t.Errorf("非对象入参 %s 应被根层 type 拦下，实得 err=%v", args, err)
		}
	}
	// 投影不可表示的形状不再「放行到 server 由它拒」：rich 声明了根层
	// additionalProperties: false 且 mode 必填——缺必填、带多余键都在校验层被拦。
	rt := mid.Validate(richTool(t, richFaces(t), "mcp__rich__rich"))
	for _, c := range []struct{ args, want string }{
		{`{"n":5}`, "$.mode is required"},
		{`{"mode":"fast","undeclared":1}`, "$.undeclared is not allowed"},
	} {
		if _, err := rt.Invoke(context.Background(), json.RawMessage(c.args)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("入参 %s 应按原文拦下（缺 %q），实得 err=%v", c.args, c.want, err)
		}
	}
}

// TestMCPSchemaStdioTransport 真实 stdio 传输（测试二进制自身当 server）：
// 原文经真实拨号到达——不是只有同进程才成立。顺带钉依赖面的三个事实（见
// richEdgeCases）。
func TestMCPSchemaStdioTransport(t *testing.T) {
	spec := helperSpec(t)
	spec.Name, spec.Trusted = "richstdio", true // Trusted 零值 fail-closed（不信任的 server 不出工具）
	spec.Env = append(spec.Env, "EINOX_MCP_HELPER_RICH=1")
	ts := newTestFaces(t, context.Background(), nil, spec).Tools()

	for _, c := range richSchemaCases {
		p := richTool(t, ts, "mcp__richstdio__"+c.name).Info().Params
		if p == nil {
			t.Errorf("stdio %s：Params 不应为 nil", c.name)
			continue
		}
		assertSchemaValue(t, parseObject(t, p.Raw, "stdio "+c.name+" 的原文"), "object", "stdio "+c.name+" 原文根层 type", "type")
	}
	m := modelSchema(t, ts, "mcp__richstdio__rich")
	assertSchemaValue(t, m, []any{"string", "null"}, "stdio 模型可见面 可空参数", "properties", "when", "type")
	assertSchemaValue(t, m, false, "stdio 模型可见面 根层 additionalProperties", "additionalProperties")
	assertSchemaValue(t, m, "#/$defs/meta", "stdio 模型可见面 $ref", "properties", "meta", "$ref")

	m = modelSchema(t, ts, "mcp__richstdio__free")
	assertSchemaValue(t, m, true, "布尔属性 schema", "properties", "free")
	m = modelSchema(t, ts, "mcp__richstdio__root-anyof")
	assertSchemaValue(t, m, "string", "根层 anyOf 的属性照旧在", "properties", "a", "type")
	assertSchemaAbsent(t, m, "根层 anyOf（mcp-go 解码面丢的）", "anyOf")
	m = modelSchema(t, ts, "mcp__richstdio__choice")
	assertSchemaValue(t, m, "string", "非标准 nullable 所在的属性照旧在", "properties", "choice", "type")
	assertSchemaAbsent(t, m, "非标准 nullable（jsonschema 字段集外，ParamsOf 被丢）", "properties", "choice", "nullable")
}
