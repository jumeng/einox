package mid

// 原文 schema 入参校验的回归（设计件 findings/2026-12-11-tool-input-schema-validation-design.md）。
//
// 对账（TestRawSchemaOracleVectors）：向量由上游实现产出——上游 core/src/tool/json-schema.ts 的
// validateJsonSchemaValue（镜像 fec97590）在 einox-work 仓的 tools/oracle/tool-input-schema-oracle.mjs
// 里跑出 testdata/oracle-tool-input-schema.json，这里逐例回放。Go 侧（rawschema.go）是它的移植，
// 移植里搬了几处 JS 语义（对象键序 / Object.is / UTF-16 长度 / 数字写法），手写期望钉不住
// 它们——所以拿上游实现当尺子：valid 与 errors（含顺序、文案）全等。本条改红先看是不是改坏了
// 移植，别改向量。

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/jumeng/einox/contract"
)

type oracleVector struct {
	Name   string   `json:"name"`
	Schema string   `json:"schema"`
	Value  string   `json:"value"`
	Valid  bool     `json:"valid"`
	Errors []string `json:"errors"`
}

// oracleCaseCount 向量文件的例数（tools/oracle/tool-input-schema-oracle.mjs 的用例表）。钉死：
// 文件被截短、用例被删，这里先红（用例表只增不减）。
const oracleCaseCount = 127

// TestRawSchemaOracleVectors 上游实现当黄金向量：逐例全等。
func TestRawSchemaOracleVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/oracle-tool-input-schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []oracleVector
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors) != oracleCaseCount {
		t.Fatalf("向量文件应有 %d 例，实得 %d 例", oracleCaseCount, len(vectors))
	}
	seen := map[string]bool{}
	for _, v := range vectors {
		if seen[v.Name] {
			t.Errorf("用例名重复：%s（子测试按名字计，重名会互相顶掉）", v.Name)
			continue
		}
		seen[v.Name] = true
		t.Run(v.Name, func(t *testing.T) {
			errs := validateRawArgs(json.RawMessage(v.Value), json.RawMessage(v.Schema))
			if got := len(errs) == 0; got != v.Valid {
				t.Errorf("valid 期望 %v，实得 %v", v.Valid, got)
			}
			for i := 0; i < len(errs) || i < len(v.Errors); i++ {
				var got, want string
				if i < len(errs) {
					got = errs[i]
				}
				if i < len(v.Errors) {
					want = v.Errors[i]
				}
				if got != want {
					t.Errorf("errors 第 %d 条期望 %q，实得 %q\n期望全部：%q\n实得全部：%q", i+1, want, got, v.Errors, errs)
					break
				}
			}
		})
	}
}

// rawEchoSchema 带 required 的原文（mock MCP server 的 echo 工具经 mcp-go 解码面之后的形状）。
const rawEchoSchema = `{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`

// rawTool 参数声明带原文的工具桩：投影是可表示的那一份（MCP 面登记时两份并存），hits 记
// 内层触达次数。
func rawTool(raw string) (contract.Tool, *int) {
	hits := new(int)
	return &vstub{info: &contract.ToolInfo{Name: "echo", Params: &contract.Schema{
		Type: "object", Properties: map[string]*contract.Schema{"text": {Type: "string"}},
		Raw: json.RawMessage(raw)}},
		fn: func(context.Context, json.RawMessage) (json.RawMessage, error) {
			*hits++
			return json.RawMessage(`{"ok":true}`), nil
		}}, hits
}

// TestValidateRawBranch 带原文的工具按原文校验（取代投影子集）：缺 required 拦、非对象入参按
// 根层 type 拦、没有 additionalProperties:false 时多余键合法；至多回喂 20 条；坏 JSON / 超出
// 嵌套上限的入参照旧报「参数不是合法 JSON」；原文解不出回落投影；ErrFeed 转信封；审批前预检
// （RawSchemaCheck）与这里是同一份校验、坏 JSON 不归它拦。
func TestValidateRawBranch(t *testing.T) {
	ctx := context.Background()
	tool, hits := rawTool(rawEchoSchema)
	v := Validate(tool)

	// 缺 required：按原文拦下、不触达工具（投影路径不校验 required——取代它的理由就在这）
	if _, err := v.Invoke(ctx, json.RawMessage(`{}`)); err == nil || !strings.Contains(err.Error(), "$.text is required") || *hits != 0 {
		t.Fatalf("缺 required 应按原文拦下：err=%v hits=%d", err, *hits)
	}
	// 文案是上游行文，不是投影的「params.x 必须是 …（实际 …）」
	if _, err := v.Invoke(ctx, json.RawMessage(`{"text":5}`)); err == nil ||
		!strings.Contains(err.Error(), "$.text must be string") || strings.Contains(err.Error(), "params.") {
		t.Fatalf("类型错应按上游行文报出：err=%v", err)
	}
	if _, err := v.Invoke(ctx, json.RawMessage(`{"text":"a","extra":1}`)); err != nil || *hits != 1 {
		t.Fatalf("原文没有 additionalProperties:false 时多余键应合法：err=%v hits=%d", err, *hits)
	}
	for _, args := range []string{`"not-an-object"`, `[]`, `5`, `null`} {
		if _, err := v.Invoke(ctx, json.RawMessage(args)); err == nil || !strings.Contains(err.Error(), "$ must be object") {
			t.Errorf("非对象入参 %s 应按原文的根层 type 拦下：err=%v", args, err)
		}
	}
	// 坏 JSON：与投影路径同一条文案
	if _, err := v.Invoke(ctx, json.RawMessage(`{bad`)); err == nil || !strings.Contains(err.Error(), "参数不是合法 JSON") {
		t.Fatalf("坏 JSON 入参应报「参数不是合法 JSON」：err=%v", err)
	}
	// 超深入参：保序解码与 json.Unmarshal 同一个嵌套上限——报「参数不是合法 JSON」，
	// 不让递归打穿栈；上限之内的嵌套照常校验
	deep, deepHits := rawTool(`{"type":"array"}`)
	if _, err := Validate(deep).Invoke(ctx, json.RawMessage(strings.Repeat("[", 10001)+strings.Repeat("]", 10001))); err == nil ||
		!strings.Contains(err.Error(), "参数不是合法 JSON") {
		t.Fatalf("超出嵌套上限的入参应报「参数不是合法 JSON」：err=%v", err)
	}
	if _, err := Validate(deep).Invoke(ctx, json.RawMessage(strings.Repeat("[", 9999)+strings.Repeat("]", 9999))); err != nil || *deepHits != 1 {
		t.Fatalf("嵌套上限之内的入参应照常校验放行：err=%v hits=%d", err, *deepHits)
	}
	// 至多 20 条（对位上游 createInputValidationError 的 errors.slice(0, 20)）：截的是前 20 条
	many, _ := rawTool(`{"type":"object","additionalProperties":false}`)
	keys := make([]string, 0, 25)
	for i := 1; i <= 25; i++ {
		keys = append(keys, fmt.Sprintf(`"k%d":1`, i))
	}
	_, err := Validate(many).Invoke(ctx, json.RawMessage(`{`+strings.Join(keys, `,`)+`}`))
	if err == nil {
		t.Fatal("25 个多余键应被拦下")
	}
	if n := strings.Count(err.Error(), " is not allowed"); n != 20 ||
		!strings.Contains(err.Error(), "$.k20 is not allowed") || strings.Contains(err.Error(), "$.k21") {
		t.Fatalf("回喂应截到前 20 条：实得 %d 条（err=%v）", n, err)
	}

	// 原文解不出 / 没有键 → 回落投影子集：投影行文、入参面不校验 required（2026-08-29 裁决不动）
	for _, raw := range []string{`{bad`, `[]`, `null`, `{}`} {
		bad, badHits := rawTool(raw)
		bv := Validate(bad)
		if _, err := bv.Invoke(ctx, json.RawMessage(`{}`)); err != nil || *badHits != 1 {
			t.Errorf("原文 %s：应回落投影子集（不校验 required）：err=%v hits=%d", raw, err, *badHits)
		}
		if _, err := bv.Invoke(ctx, json.RawMessage(`{"text":5}`)); err == nil ||
			!strings.Contains(err.Error(), "params.text 必须是 string") {
			t.Errorf("原文 %s：类型错应走投影行文报出：err=%v", raw, err)
		}
	}

	// ErrFeed 信封（装配序 Guard(ErrFeed(Validate(t))) 的中间层）
	out, err := ErrFeed(Validate(tool)).Invoke(ctx, json.RawMessage(`{}`))
	if err != nil || !strings.Contains(string(out), `"ok":false`) || !strings.Contains(string(out), "$.text is required") {
		t.Fatalf("校验失败应转信封回喂：out=%s err=%v", out, err)
	}

	// 审批前预检（hitl 的审批包装用）：与内层是同一份校验、同一份文案
	check := RawSchemaCheck(tool.Info().Params, json.RawMessage(`{}`))
	if check == nil {
		t.Fatal("RawSchemaCheck 缺 required 应报错")
	}
	if _, inner := v.Invoke(ctx, json.RawMessage(`{}`)); inner == nil || inner.Error() != check.Error() {
		t.Fatalf("预检与内层应是同一份文案：预检 %v，内层 %v", check, inner)
	}
	if err := RawSchemaCheck(tool.Info().Params, json.RawMessage(`{"text":"a"}`)); err != nil {
		t.Fatalf("RawSchemaCheck 合法入参应放行：%v", err)
	}
	// 坏 JSON 不归预检拦：照旧走审批，批准后由内层报「参数不是合法 JSON」（见上）
	if err := RawSchemaCheck(tool.Info().Params, json.RawMessage(`{bad`)); err != nil {
		t.Fatalf("坏 JSON 入参不该被预检拦下（归内层报）：err=%v", err)
	}
	// 无原文 / 无参数声明：恒放行
	noRaw := []*contract.Schema{nil, {Type: "object", Properties: map[string]*contract.Schema{"text": {Type: "string"}}}}
	for _, sc := range noRaw {
		if err := RawSchemaCheck(sc, json.RawMessage(`{"text":5}`)); err != nil {
			t.Errorf("无原文的参数声明 RawSchemaCheck 应恒放行（sc=%+v）：%v", sc, err)
		}
	}
}
