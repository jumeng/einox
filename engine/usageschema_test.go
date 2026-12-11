package engine

// 上下文估算的 schema 口径（T9 MCP 富 schema 透传，设计件
// findings/2026-12-11-mcp-raw-schema-design.md §三）：按模型可见面计——
// Schema.Raw 非空用原文，否则投影 JSON（既有口径）。

import (
	"encoding/json"
	"testing"

	"github.com/jumeng/einox/contract"
)

// TestEstimateSchemaUsesRaw 估算 = 模型所见：原文经 ParamsOf 直达模型，按投影
// 计会低估（上游同律：core/src/runtime/methods/context-usage.ts:310 用
// inputSchema）。
func TestEstimateSchemaUsesRaw(t *testing.T) {
	proj := &contract.Schema{Type: "object", Properties: map[string]*contract.Schema{"a": {Type: "string"}}}
	pj, err := json.Marshal(proj)
	if err != nil {
		t.Fatal(err)
	}
	// 无原文：按投影 JSON 计（既有口径）
	if schemaTokens(proj) != estTokens(string(pj)) || schemaChars(proj) != estChars(string(pj)) {
		t.Errorf("无原文：估算应按投影 JSON 计，实得 tokens=%d（期望 %d）chars=%d（期望 %d）",
			schemaTokens(proj), estTokens(string(pj)), schemaChars(proj), estChars(string(pj)))
	}

	// 有原文：按原文计
	raw := json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"}},"$defs":{"d":{"type":"object","properties":{"x":{"type":"string"},"y":{"type":"string"}}}},"additionalProperties":false}`)
	if len(raw) <= len(pj) {
		t.Fatalf("夹具自检：原文应比投影长")
	}
	withRaw := *proj
	withRaw.Raw = raw
	if schemaTokens(&withRaw) != estTokens(string(raw)) || schemaChars(&withRaw) != estChars(string(raw)) {
		t.Errorf("有原文：估算应按原文计，实得 tokens=%d（期望 %d）chars=%d（期望 %d）",
			schemaTokens(&withRaw), estTokens(string(raw)), schemaChars(&withRaw), estChars(string(raw)))
	}
	if schemaTokens(&withRaw) <= schemaTokens(proj) || schemaChars(&withRaw) <= schemaChars(proj) {
		t.Errorf("原文比投影长得多，估算不应持平：tokens %d→%d chars %d→%d",
			schemaTokens(proj), schemaTokens(&withRaw), schemaChars(proj), schemaChars(&withRaw))
	}

	// nil = 0
	if schemaTokens(nil) != 0 || schemaChars(nil) != 0 {
		t.Errorf("nil schema 应估 0")
	}
}
