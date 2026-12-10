package engine

// 引擎级带入参的外部授权咨询（Options.ArgsGrantSource）回归——设计件
// findings/2026-12-11-args-grant-source-design.md：
// ① 缝拿到（会话概要, 工具名, 入参原文），装配期绑定随会话；命中免审、不
// 命中挂起；回调拿到的是副本——改它影响不到续流执行的入参；
// ② 子代理面（auto 档）缝零调用（既有现象钉住：子面写工具直落，不咨询
// 任何授权缝）。挂起项入参登记面见 pendingargs_test.go。

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/hitl"
	"github.com/jumeng/einox/llm"
	"github.com/jumeng/einox/session"
)

// grantRawA 模型给的入参原文：带空格、键序特定——解析后重新序列化就变了，
// 用来区分「原文」与「重建的 JSON」。
const grantRawA = `{ "path" : "a.md" , "n" : 1 }`

// rawWriteTool 记录入参原文的写工具桩（进审批名单用）：记下每次 Invoke 收到
// 的入参原文——「缝里拿到的是原文」「回调改的是副本」都要看工具实收的值。
type rawWriteTool struct {
	name string
	mu   sync.Mutex
	seen []string
}

func (w *rawWriteTool) Info() *contract.ToolInfo {
	return &contract.ToolInfo{Name: w.name, Desc: "写桩", Behavior: contract.BehaviorWrite}
}

func (w *rawWriteTool) Invoke(_ context.Context, args json.RawMessage) (json.RawMessage, error) {
	w.mu.Lock()
	w.seen = append(w.seen, string(args))
	w.mu.Unlock()
	return json.RawMessage(`{"ok":true}`), nil
}

func (w *rawWriteTool) argsSeen() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.seen...)
}

// TestArgsGrantSourceEngine ① 引擎级缝：每次写调用都带着（会话概要, 工具名,
// 入参原文）被咨询——规则放行的调用免审执行，不放行的挂起；装配期绑定的是
// 当前会话（同一 Manager 的另一个会话拿到的是它自己的概要）；回调里改写入参
// 只改到自己的副本，续流执行用的仍是原文。
//
// 咨询次数 = 写调用次数 + 挂起过的调用数：续流重放时 Invoke 重入，授权判定
// 原位再求值一次（与旧缝 WriteGrantSource 同位同律，实测旧缝也是两次）——
// 应用闭包不要假设「一次调用一次咨询」，也别在里面做有副作用的计数。
func TestArgsGrantSourceEngine(t *testing.T) {
	const rawB = `{"path":"b.md"}`
	wt := &rawWriteTool{name: "write_tool"}
	var mu sync.Mutex
	var seen []string // 缝每次被咨询拿到的「会话 SID|工具名|入参原文」
	var fm atomic.Pointer[scriptedModel]
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.ArgsGrantSource = func(b SessionBrief, tool string, args json.RawMessage) bool {
			raw := string(args)
			mu.Lock()
			seen = append(seen, b.SID+"|"+tool+"|"+raw)
			mu.Unlock()
			for i := range args {
				args[i] = 'X' // 回调改写——只该改到自己的副本
			}
			return raw == grantRawA // 「规则」：只放行 a.md 这次调用
		}
		o.NewModel = func(context.Context, llm.ProviderSpec, llm.ModelSpec, string) (model.BaseModel[*schema.Message], error) {
			return fm.Load(), nil
		}
	})
	seenNow := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), seen...)
	}

	// 剧本：第 1 次调用带 a.md（规则放行）→ 第 2 次带 b.md（不放行 → 挂起）→ 续流后收口。
	fm.Store(&scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		switch n {
		case 1:
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{tcOf("c1", "write_tool", grantRawA)}})
		case 2:
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{tcOf("c2", "write_tool", rawB)}})
		default:
			send(&schema.Message{Role: schema.Assistant, Content: "完成"})
		}
	}})
	s := m.Registry().Create("张三", "入参授权", "manual", contract.UserPrefs{Model: "p/m"})
	pendingArgsRun(t, m, s, "写", 1)
	if got := seenNow(); !slices.Equal(got, []string{s.SID + "|write_tool|" + grantRawA, s.SID + "|write_tool|" + rawB}) {
		t.Fatalf("引擎级缝应按调用序拿到（会话概要, 工具名, 入参原文），实得 %q", got)
	}
	if got := wt.argsSeen(); !slices.Equal(got, []string{grantRawA}) {
		t.Fatalf("规则放行的调用应免审执行、不放行的挂起（工具实收 %q）", got)
	}

	if err := m.Channels().Approve(s.SID, "", nil, contract.ApprovalDecision{Approve: true}); err != nil {
		t.Fatalf("批准应成功：%v", err)
	}
	waitTurnSettled(t, m, s, "批准续流应收口")
	if got := wt.argsSeen(); !slices.Equal(got, []string{grantRawA, rawB}) {
		t.Fatalf("续流执行应用原文（回调改写不得污染入参），工具实收 %q", got)
	}
	// 续流重放对挂起过的那次调用再咨询一次（见函数头注）。
	if got := seenNow(); !slices.Equal(got, []string{
		s.SID + "|write_tool|" + grantRawA, s.SID + "|write_tool|" + rawB, s.SID + "|write_tool|" + rawB}) {
		t.Fatalf("续流重放应把挂起过的那次调用再咨询一次，实得 %q", got)
	}

	// 同一 Manager 的另一个会话：绑定跟着会话走。
	fm.Store(hooksTurnModel(tcOf("c1", "write_tool", grantRawA)))
	s2 := m.Registry().Create("李四", "另一个会话", "manual", contract.UserPrefs{Model: "p/m"})
	s2.SetState(session.StateRunning)
	m.Run(context.Background(), s2, "写", nil, func(session.Event) {})
	waitTurnSettled(t, m, s2, "第二个会话应免审收口")
	if got := seenNow(); len(got) != 4 || got[3] != s2.SID+"|write_tool|"+grantRawA {
		t.Fatalf("另一个会话的咨询应带它自己的会话概要（追加在第 4 条），实得 %q", got)
	}
}

// TestArgsGrantSourceSubagentFaceNotConsulted ② 子代理面：spawn 子面跑 auto 档，
// 写工具直落执行，缝零调用（既有现象——子代理零审批直执；只有参数级强制
// 审批会在子面挂起，那条路也不经授权缝）。
func TestArgsGrantSourceSubagentFaceNotConsulted(t *testing.T) {
	var writes int32
	wt := argsWriteTool(t, "write_tool", &writes)
	parent := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("p-spawn", "spawn", `{"task":"替我写","tools":"write_tool","expect":"写完"}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
	sub := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{tcOf("sub-w1", "write_tool", `{"path":"child.txt"}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "子完成"})
	}}
	n := 0 // 构造序：主模型 → spawn 子代理
	var consulted atomic.Int32
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.ArgsGrantSource = func(SessionBrief, string, json.RawMessage) bool { consulted.Add(1); return true }
		o.SubAgents = &SubAgentsConfig{Tools: []string{"write_tool"}}
		o.NewModel = func(context.Context, llm.ProviderSpec, llm.ModelSpec, string) (model.BaseModel[*schema.Message], error) {
			n++
			if n == 2 {
				return sub, nil
			}
			return parent, nil
		}
	})
	s := m.Registry().Create("张三", "派子写", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "替我写", nil, func(session.Event) {})
	waitTurnSettled(t, m, s, "子代理完成后应收口")
	if got := atomic.LoadInt32(&writes); got != 1 {
		t.Fatalf("夹具自检：子面的写调用应直落执行一次，实得 %d 次", got)
	}
	if got := consulted.Load(); got != 0 {
		t.Fatalf("子代理面不应咨询授权缝，实得 %d 次", got)
	}
}
