package tools

// 模型可见面与 Schema.Raw（T9 MCP 富 schema 透传，设计件
// findings/2026-12-11-mcp-raw-schema-design.md §三）：Raw 不进序列化形状；
// ParamsOf 原文优先、解不出回落投影；无原文 = 既有路径。

import (
	"context"
	"encoding/json"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/cloudwego/eino/components/tool/utils"
	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
)

// modelSchema 模型可见面的 JSON 视图（ParamsOneOf → JSON Schema → map）；
// ParamsOneOf 为 nil = nil（协议适配器据此不给模型发参数 schema）。
func modelSchema(t *testing.T, po *schema.ParamsOneOf) map[string]any {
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
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("模型可见 schema 不是 JSON 对象：%v（%s）", err, b)
	}
	return m
}

// projectionJSON 投影字段的 JSON 视图（Raw 不在其中——json:"-"）。
func projectionJSON(t *testing.T, sc *contract.Schema) map[string]any {
	t.Helper()
	b, err := json.Marshal(sc)
	if err != nil {
		t.Fatalf("Schema 序列化失败：%v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("Schema 的 JSON 不是对象：%v（%s）", err, b)
	}
	return m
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

// TestSchemaRawNotSerialized Raw 不进 Schema / ToolInfo 的 JSON——序列化形状
// 零变化（评审载荷、桥面等把 ToolInfo / Schema 转 JSON 的地方看不到原文）。
func TestSchemaRawNotSerialized(t *testing.T) {
	sc := &contract.Schema{Type: "object", Raw: json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}}}`)}
	if b, err := json.Marshal(sc); err != nil || string(b) != `{"type":"object"}` {
		t.Errorf("Raw 不应进 Schema 的 JSON：实得 %s（err=%v）", b, err)
	}
	// ToolInfo.Desc 没有 omitempty
	if b, err := json.Marshal(&contract.ToolInfo{Name: "x", Params: sc}); err != nil ||
		string(b) != `{"name":"x","desc":"","params":{"type":"object"}}` {
		t.Errorf("Raw 不应进 ToolInfo 的 JSON：实得 %s（err=%v）", b, err)
	}
}

// TestParamsOfPrefersRaw 模型可见面 = 原文：原文里有、投影里没有的关键字
// （type 数组 / oneOf / additionalProperties / $defs）都到模型；投影里有的属性
// 不被混入——原文是模型可见面的全部，两份内容不合并。
func TestParamsOfPrefersRaw(t *testing.T) {
	sc := &contract.Schema{
		Type:       "object",
		Properties: map[string]*contract.Schema{"a": {Type: "string"}},
		Raw:        json.RawMessage(`{"type":"object","properties":{"when":{"type":["string","null"]},"pick":{"oneOf":[{"type":"string"},{"type":"integer"}]}},"additionalProperties":false,"$defs":{"d":{"type":"string"}}}`),
	}
	m := modelSchema(t, ParamsOf(sc))
	assertSchemaValue(t, m, []any{"string", "null"}, "原文的 type 数组", "properties", "when", "type")
	assertSchemaValue(t, m, "integer", "原文的 oneOf", "properties", "pick", "oneOf[1]", "type")
	assertSchemaValue(t, m, false, "原文的 additionalProperties", "additionalProperties")
	assertSchemaValue(t, m, "string", "原文的 $defs", "$defs", "d", "type")
	assertSchemaAbsent(t, m, "投影里有的属性 a 不该混入", "properties", "a")
}

// TestParamsOfRawFallback 原文解不出 → 回落投影，不返回 nil（降级方向：退回
// 投影，不是退回「模型看到无参数」）。两种解不出：不是 JSON；JSON 合法但
// jsonschema.Schema 表示不了（draft-07 数组形 items）。
func TestParamsOfRawFallback(t *testing.T) {
	proj := &contract.Schema{Type: "object", Properties: map[string]*contract.Schema{"a": {Type: "string", Enum: []string{"x"}}}}
	want := projectionJSON(t, proj)
	for name, raw := range map[string]string{
		"不是 JSON": `not json`,
		"JSON 合法但 jsonschema 表示不了（数组形 items）": `{"type":"object","properties":{"xs":{"type":"array","items":[{"type":"string"},{"type":"integer"}]}}}`,
	} {
		sc := *proj
		sc.Raw = json.RawMessage(raw)
		po := ParamsOf(&sc)
		if po == nil {
			t.Errorf("%s：不应返回 nil", name)
			continue
		}
		if got := modelSchema(t, po); !reflect.DeepEqual(got, want) {
			t.Errorf("%s：应回落投影，期望 %v，实得 %v", name, want, got)
		}
	}
}

// TestParamsOfWithoutRaw 无原文 = 既有路径（全部内置工具、legacy 路径）：模型
// 可见面与投影的 JSON 语义相等；SchemaOf / InferTool 不填 Raw——只有 MCP 新面
// 登记原文。
func TestParamsOfWithoutRaw(t *testing.T) {
	sc := &contract.Schema{Type: "object", Properties: map[string]*contract.Schema{"a": {Type: "string", Enum: []string{"x"}}}, Required: []string{"a"}}
	if got, want := modelSchema(t, ParamsOf(sc)), projectionJSON(t, sc); !reflect.DeepEqual(got, want) {
		t.Errorf("无原文时模型可见面应 = 投影：期望 %v，实得 %v", want, got)
	}

	type in struct {
		Q string `json:"q"`
	}
	tl, err := InferTool[in, map[string]any]("rawless", "内置工具", func(context.Context, in) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	po, err := utils.GoStruct2ParamsOneOf[in]()
	if err != nil {
		t.Fatal(err)
	}
	for _, sc := range []*contract.Schema{SchemaOf(po), tl.Info().Params} {
		if sc == nil || len(sc.Raw) != 0 {
			t.Errorf("SchemaOf / InferTool 不应登记原文：%+v", sc)
		}
	}
}
