package engine

// 子会话记录面回归（D12——设计件 findings/2026-12-08-subagent-sessions-
// design.md）。覆盖：同步 / 后台两档端到端（子会话事件序列、冷读、父子关联）、
// 采流闸成体系（ChildSessions 开 + EmitEvents 关零落穿；两开关同开互不
// 影响；usage 不因记录面上卷）、并行同步派发不串、终态词表（completed /
// failed / cancelled / lost）、可见性（列表排除、级联删除）、开关关零变化。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/hitl"
	"github.com/jumeng/einox/internal/tstore"
	"github.com/jumeng/einox/llm"
	"github.com/jumeng/einox/session"
	"github.com/jumeng/einox/tools"
)

// echoSubModel 回声子模型：从任务载荷取 task——首调发工具调用（入参带
// task），续调回「回声:<task>」。路由串了即子会话里的任务与文本 / 入参对不上。
type echoSubModel struct {
	usage bool // 流式块带 usage（子面用量上卷的判别数据）
}

func lastTaskOf(in []*schema.Message) (string, bool) {
	task, hasTool := "", false
	for _, msg := range in {
		if msg.Role == schema.Tool {
			hasTool = true
		}
		if msg.Role == schema.User {
			var p struct {
				Task string `json:"task"`
			}
			if json.Unmarshal([]byte(msg.Content), &p) == nil && p.Task != "" {
				task = p.Task
			} else {
				task = msg.Content
			}
		}
	}
	return task, hasTool
}

func (e *echoSubModel) Generate(_ context.Context, in []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	task, hasTool := lastTaskOf(in)
	if hasTool {
		return schema.AssistantMessage("回声:"+task, nil), nil
	}
	args, _ := json.Marshal(map[string]string{"q": task})
	return schema.AssistantMessage("", []schema.ToolCall{{ID: "call-" + task, Type: "function",
		Function: schema.FunctionCall{Name: "read_tool", Arguments: string(args)}}}), nil
}

func (e *echoSubModel) Stream(ctx context.Context, in []*schema.Message, o ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := e.Generate(ctx, in, o...)
	if err != nil {
		return nil, err
	}
	if e.usage {
		msg.ResponseMeta = &schema.ResponseMeta{Usage: &schema.TokenUsage{PromptTokens: 7, CompletionTokens: 3}}
	}
	sr, sw := schema.Pipe[*schema.Message](1)
	sw.Send(msg, nil)
	sw.Close()
	return sr, nil
}

// holdSubModel 阻塞到 release 或 ctx 取消（取消 = 流带 ctx.Err 收口——真模型
// 的取消形态）；后台子代理的生命周期由测试握住。
type holdSubModel struct {
	release chan struct{}
	mu      sync.Mutex
	started int
}

func (h *holdSubModel) Generate(_ context.Context, _ []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	return schema.AssistantMessage("不该到达", nil), nil
}

func (h *holdSubModel) Stream(ctx context.Context, _ []*schema.Message, _ ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	h.mu.Lock()
	h.started++
	h.mu.Unlock()
	sr, sw := schema.Pipe[*schema.Message](2)
	go func() {
		defer sw.Close()
		select {
		case <-h.release:
			sw.Send(schema.AssistantMessage("结论", nil), nil)
		case <-ctx.Done():
			sw.Send(nil, ctx.Err())
		}
	}()
	return sr, nil
}

func (h *holdSubModel) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.started
}

func childTestReadTool() contract.Tool {
	rt, _ := tools.InferTool("read_tool", "读桩", func(context.Context, struct{}) (map[string]any, error) {
		return map[string]any{"ok": true, "note": "全文结果-不应被截断"}, nil
	})
	return rt
}

func namesOf(evs []session.Event) []string {
	out := make([]string, 0, len(evs))
	for _, ev := range evs {
		out = append(out, ev.Event)
	}
	return out
}

func eventsNamed(s *session.Session, name string) []session.Event {
	var out []session.Event
	for _, ev := range s.SnapshotEvents() {
		if ev.Event == name {
			out = append(out, ev)
		}
	}
	return out
}

func firstOf[T any](t *testing.T, s *session.Session, name string) T {
	t.Helper()
	evs := eventsNamed(s, name)
	if len(evs) == 0 {
		t.Fatalf("会话 %s 缺事件 %s：%v", s.SID, name, namesOf(s.SnapshotEvents()))
	}
	d, ok := session.EventAs[T](evs[0])
	if !ok {
		t.Fatalf("事件 %s 载荷解析失败", name)
	}
	return d
}

func eventOf(t *testing.T, s *session.Session, name string) session.Event {
	t.Helper()
	for _, ev := range s.SnapshotEvents() {
		if ev.Event == name {
			return ev
		}
	}
	t.Fatalf("会话 %s 缺事件 %s：%v", s.SID, name, namesOf(s.SnapshotEvents()))
	return session.Event{}
}

// waitBgGone 等后台派生 goroutine 整体退出。注册表摘除在它的全部收尾写之后
// （子会话定稿落盘、父盘补盘、通知注入都在 finishSpawnBG 内，摘除在 defer 链
// 里靠后）——「stopped 事件可观测」不等于「写完了」，测试收尾须 join 到这里，
// 否则收尾写与 TempDir 清理竞争（directory not empty）。
func waitBgGone(t *testing.T, m *Manager, sid, id string) {
	t.Helper()
	waitFor(t, "后台派生 goroutine 退出", func() bool {
		m.bgMu.Lock()
		r := m.bg[sid]
		m.bgMu.Unlock()
		if r == nil {
			return true
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		_, live := r.entries[id]
		return !live
	})
}

// assertChildBody 子会话正文断言：任务载荷 / 工具调用完整入参 / 工具结果全文
// / 回声文本。
func assertChildBody(t *testing.T, c *session.Session, task string) {
	t.Helper()
	um, _ := session.EventAs[contract.UserMsg](eventOf(t, c, contract.EvUserMessage))
	if !strings.Contains(um.Text, task) {
		t.Fatalf("子会话任务载荷应含 %q，实得 %q", task, um.Text)
	}
	tc, _ := session.EventAs[contract.ToolCall](eventOf(t, c, contract.EvToolCall))
	if tc.Tool != "read_tool" || tc.ArgsDigest != `{"q":"`+task+`"}` {
		t.Fatalf("子会话 tool_call 应带完整入参，实得 %+v", tc)
	}
	tr, _ := session.EventAs[contract.ToolResult](eventOf(t, c, contract.EvToolResult))
	if tr.CallID != tc.CallID || !tr.OK || !strings.Contains(tr.Preview, "全文结果-不应被截断") {
		t.Fatalf("子会话 tool_result 应为全文且与 tool_call 配对，实得 %+v（call %s）", tr, tc.CallID)
	}
	td, _ := session.EventAs[contract.Delta](eventOf(t, c, contract.EvTextDelta))
	if td.Delta != "回声:"+task {
		t.Fatalf("子会话文本应为回声 %q，实得 %q（并行派发串了？）", "回声:"+task, td.Delta)
	}
}

var childBodySeq = []string{"user_message", "tool_call", "tool_result", "text_delta", "session_end"}

func assertSeq(t *testing.T, what string, got []string, want []string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("%s 事件序应 %v，实得 %v", what, want, got)
	}
}

// assertNoLeak 零落穿：父流零 subagent 过程事件（后台 done / failed 终态是
// 既有「必发」功能面，不在门控内）、父历史零子消息 / 零子工具结果。
func assertNoLeak(t *testing.T, s *session.Session) {
	t.Helper()
	for _, ev := range eventsNamed(s, contract.EvSubAgent) {
		if d, ok := session.EventAs[contract.SubAgentEvent](ev); ok && d.Kind != "done" && d.Kind != "failed" {
			t.Fatalf("EmitEvents 关：父流不得有 subagent 过程事件，实得 %+v", d)
		}
	}
	for _, msg := range s.CloneHistory() {
		if msg.Role == schema.Assistant && strings.Contains(msg.Content, "回声") {
			t.Fatal("子产出不得成为父 assistant 消息")
		}
		if msg.Role == schema.Tool && strings.Contains(msg.Content, "全文结果") {
			t.Fatal("子工具结果不得落穿进父历史")
		}
	}
}

// childSubagents 子会话记录面开启的子代理装配。
func childSubagents(emit bool) func(*Options) {
	return func(o *Options) {
		o.SubAgents = &SubAgentsConfig{Tools: []string{"read_tool"}, EmitEvents: emit, ChildSessions: &SubagentSessionsConfig{}}
	}
}

// newChildManager 父模型 fm、子模型 sub（构造序：父(1) → 子代理(2)）。
func newChildManager(t *testing.T, fm *scriptedModel, sub model.BaseModel[*schema.Message], mut ...func(*Options)) (*Manager, *tstore.Store) {
	t.Helper()
	n := 0
	return newReductionManager(t, 0, []contract.Tool{childTestReadTool()}, func(context.Context, llm.ProviderSpec, llm.ModelSpec, string) (model.BaseModel[*schema.Message], error) {
		n++
		if n == 2 {
			return sub, nil
		}
		return fm, nil
	}, mut...)
}

// TestChildSessionsSyncEndToEnd 同步档：EmitEvents 关 + ChildSessions 开——零
// 落穿；子会话事件序列与冷读；parentToolCallId；列表 / 搜索排除；级联删除。
func TestChildSessionsSyncEndToEnd(t *testing.T) {
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("c1", "spawn", `{"task":"勘察仓库","tools":"read_file"}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
	m, st := newChildManager(t, fm, &echoSubModel{}, childSubagents(false))
	s := m.Registry().Create("张三", "同步派子", "plan", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "帮我勘察", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("父应正常收束，终态 %s", s.StateOf())
	}
	assertNoLeak(t, s)

	sp := firstOf[contract.SubagentSpawned](t, s, contract.EvSubagentSpawned)
	stp := firstOf[contract.SubagentStopped](t, s, contract.EvSubagentStopped)
	if sp.ParentToolCallID != "c1" || sp.AgentType != "spawn" || sp.Background || sp.ExecutionID == "" ||
		!strings.HasPrefix(sp.AgentID, "sp") || sp.Title != "勘察仓库" || !strings.Contains(sp.Prompt, "勘察仓库") {
		t.Fatalf("spawned 载荷不符：%+v", sp)
	}
	if stp.Status != subStatusCompleted || stp.ChildSessionID != sp.ChildSessionID ||
		stp.ExecutionID != sp.ExecutionID || stp.AgentID != sp.AgentID || stp.Error != "" {
		t.Fatalf("stopped 载荷不符：%+v", stp)
	}
	// 父流序：stopped 在 tool_result 之后（父泵消费完转发事件才定稿）
	names := namesOf(s.SnapshotEvents())
	idx := func(n string) int {
		for i, x := range names {
			if x == n {
				return i
			}
		}
		return -1
	}
	if !(idx(contract.EvToolResult) < idx(contract.EvSubagentStopped) && idx(contract.EvSubagentStopped) < idx(contract.EvSessionEnd)) {
		t.Fatalf("父流序不符：%v", names)
	}
	if n := len(m.Registry().Search("张三", "帮我勘察")); n != 1 {
		t.Fatalf("Search 应只含父会话，实得 %d", n)
	}

	// 子会话
	c, ok := m.Registry().Get(sp.ChildSessionID)
	if !ok {
		t.Fatal("子会话应在册")
	}
	assertSeq(t, "子会话", namesOf(c.SnapshotEvents()), childBodySeq)
	assertChildBody(t, c, "勘察仓库")
	if c.StateOf() != session.StateEnded || c.KindOf() != session.KindSubagent || c.ParentOf() != s.SID {
		t.Fatalf("子会话终态/种类/父不符：state=%s kind=%s parent=%s", c.StateOf(), c.KindOf(), c.ParentOf())
	}
	if len(c.CloneHistory()) != 0 {
		t.Fatal("子会话不继承历史、不留模型历史")
	}
	// 可见性：列表 / 搜索 / admin 全量 / SidesOf 排除
	for _, it := range m.Registry().List("张三") {
		if it.SID == c.SID {
			t.Fatal("子会话不进 List")
		}
	}
	if len(m.Registry().Search("张三", "勘察仓库")) != 0 || len(m.Registry().ListAll()) != 1 {
		t.Fatalf("Search（子会话的任务文本）/ ListAll 应只含父会话，实得 %d / %d",
			len(m.Registry().Search("张三", "勘察仓库")), len(m.Registry().ListAll()))
	}
	if sides := m.Registry().SidesOf("张三", s.SID); len(sides) != 0 {
		t.Fatalf("子会话不得被当成辅助对话：%v", sides)
	}
	// 查询面
	runs := m.SubagentRuns(s.SID)
	if len(runs) != 1 || runs[0].Status != subStatusCompleted || runs[0].ParentToolCallID != "c1" ||
		runs[0].EndedAt.IsZero() || runs[0].StartedAt.IsZero() || runs[0].ChildSessionID != c.SID ||
		runs[0].ExecutionID != sp.ExecutionID || runs[0].Title != "勘察仓库" || runs[0].Background {
		t.Fatalf("SubagentRuns 不符：%+v", runs)
	}
	// 冷读（模拟重启：新注册表扫盘 + Reattach）
	reg2 := session.NewRegistry(st)
	if fixed := reg2.RecoverInterrupted(); fixed != 0 {
		t.Fatalf("已收束的父 / 子会话不应被 RecoverInterrupted 改写，实得 %d", fixed)
	}
	c2 := reg2.Reattach("张三", sp.ChildSessionID)
	if c2 == nil {
		t.Fatal("冷读子会话应可 Reattach")
	}
	reg2.LoadHistory(c2)
	assertSeq(t, "冷读子会话", namesOf(c2.SnapshotEvents()), childBodySeq)
	assertChildBody(t, c2, "勘察仓库")
	if c2.KindOf() != session.KindSubagent || c2.StateOf() != session.StateEnded {
		t.Fatalf("冷读子会话种类 / 终态不符：%s / %s", c2.KindOf(), c2.StateOf())
	}
	if ns := reg2.Side("张三", sp.ChildSessionID); ns != nil {
		t.Fatal("子会话不得作为 Side 源")
	}
	// 级联删除（内存父 + 内存子）
	m.DropSpawnReg(s.SID)
	m.Registry().Delete("张三", s.SID)
	if _, ok := m.Registry().Get(sp.ChildSessionID); ok {
		t.Fatal("父删除应级联摘除内存子会话")
	}
	if _, err := os.Stat(filepath.Join(st.UserTreeDir("张三"), "sessions", sp.ChildSessionID)); err == nil {
		t.Fatal("父删除应级联删子会话目录")
	}
}

// TestChildSessionsBgEndToEnd 后台档：即回 + 子会话 + 生命周期事件（Background
// / 父工具调用 id）；零落穿；子面用量不因记录面上卷（usage 只随 EmitEvents
// 转发——父流量口径不因记录面而变）；冷读。
func TestChildSessionsBgEndToEnd(t *testing.T) {
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("c1", "spawn", `{"task":"后台勘察","tools":"read_tool","background":true}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "已派"})
	}}
	m, st := newChildManager(t, fm, &echoSubModel{usage: true}, childSubagents(false))
	s := m.Registry().Create("张三", "后台派子", "plan", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "派后台", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	sp0 := firstOf[contract.SubagentSpawned](t, s, contract.EvSubagentSpawned)
	waitFor(t, "后台子会话定稿", func() bool { return len(eventsNamed(s, contract.EvSubagentStopped)) == 1 })
	waitBgGone(t, m, s.SID, sp0.AgentID)
	if s.QueueLen() != 1 {
		t.Fatalf("后台完成通知应入队（直接驱动 Run 的会话无执行体通道——通知滞留待下一轮），队列 %d", s.QueueLen())
	}
	assertNoLeak(t, s)
	for _, ev := range eventsNamed(s, contract.EvUsage) {
		if u, ok := session.EventAs[contract.UsageOut](ev); ok && u.SpawnID != "" {
			t.Fatalf("EmitEvents 关：子面用量不得因记录面上卷父流，实得 %+v", u)
		}
	}
	sp := firstOf[contract.SubagentSpawned](t, s, contract.EvSubagentSpawned)
	stp := firstOf[contract.SubagentStopped](t, s, contract.EvSubagentStopped)
	if !sp.Background || sp.ParentToolCallID != "c1" || stp.Status != subStatusCompleted || !strings.HasPrefix(sp.AgentID, "sp1") {
		t.Fatalf("后台生命周期事件不符：%+v / %+v", sp, stp)
	}
	c, ok := m.Registry().Get(sp.ChildSessionID)
	if !ok {
		t.Fatal("子会话应在册")
	}
	assertSeq(t, "后台子会话", namesOf(c.SnapshotEvents()), childBodySeq)
	assertChildBody(t, c, "后台勘察")
	if runs := m.SubagentRuns(s.SID); len(runs) != 1 || !runs[0].Background || runs[0].Status != subStatusCompleted {
		t.Fatalf("SubagentRuns 不符：%+v", runs)
	}
	// 盘面：父 session.json 已含 stopped（记入即补盘，不等下一轮）
	data, err := os.ReadFile(filepath.Join(st.UserTreeDir("张三"), "sessions", s.SID, "session.json"))
	if err != nil || !strings.Contains(string(data), `"event": "subagent_stopped"`) {
		t.Fatalf("父盘面应已含 subagent_stopped：%v", err)
	}
	// 冷读
	c2 := session.NewRegistry(st).Reattach("张三", sp.ChildSessionID)
	if c2 == nil {
		t.Fatal("冷读子会话应可 Reattach")
	}
	assertSeq(t, "冷读后台子会话", namesOf(c2.SnapshotEvents()), childBodySeq)
}

// TestChildSessionsUsageRollupOnlyWithEmitEvents usage 上卷只随 EmitEvents
// 转发（对照上例）：两开关同开时后台子面用量带 spawn_id 进父流。
func TestChildSessionsUsageRollupOnlyWithEmitEvents(t *testing.T) {
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("c1", "spawn", `{"task":"用量","background":true}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "已派"})
	}}
	m, _ := newChildManager(t, fm, &echoSubModel{usage: true}, childSubagents(true))
	s := m.Registry().Create("张三", "用量", "plan", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "派后台", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	waitFor(t, "后台子会话定稿", func() bool { return len(eventsNamed(s, contract.EvSubagentStopped)) == 1 })
	rolled := 0
	for _, ev := range eventsNamed(s, contract.EvUsage) {
		if u, ok := session.EventAs[contract.UsageOut](ev); ok && u.SpawnID != "" {
			rolled++
		}
	}
	if rolled == 0 {
		t.Fatal("EmitEvents 开：后台子面用量应上卷父流（既有语义不因记录面而变）")
	}
}

// TestChildSessionsParallelNoCrosstalk 一轮双 spawn（工具节点并发执行）：按
// 子代理名路由——两份子会话的任务 / 入参 / 回声各自对应。
func TestChildSessionsParallelNoCrosstalk(t *testing.T) {
	sub := &echoSubModel{}
	fm := &scriptedModel{}
	twoSpawnRound(fm, "甲区", "乙区")
	m, _ := newChildManager(t, fm, sub, childSubagents(false))
	s := m.Registry().Create("张三", "双派", "plan", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "并行勘察", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	assertNoLeak(t, s)

	spawned, stopped := eventsNamed(s, contract.EvSubagentSpawned), eventsNamed(s, contract.EvSubagentStopped)
	if len(spawned) != 2 || len(stopped) != 2 {
		t.Fatalf("应两个 spawned / stopped，实得 %d / %d：%v", len(spawned), len(stopped), namesOf(s.SnapshotEvents()))
	}
	ids := map[string]bool{}
	for _, ev := range spawned {
		sp, _ := session.EventAs[contract.SubagentSpawned](ev)
		task := map[string]string{"c1": "甲区", "c2": "乙区"}[sp.ParentToolCallID]
		if task == "" {
			t.Fatalf("parentToolCallId 应为 c1 / c2，实得 %q", sp.ParentToolCallID)
		}
		ids[sp.ParentToolCallID] = true
		c, ok := m.Registry().Get(sp.ChildSessionID)
		if !ok {
			t.Fatalf("子会话 %s 不在册", sp.ChildSessionID)
		}
		assertSeq(t, "子会话 "+sp.ParentToolCallID, namesOf(c.SnapshotEvents()), childBodySeq)
		assertChildBody(t, c, task)
	}
	if len(ids) != 2 || len(m.SubagentRuns(s.SID)) != 2 {
		t.Fatalf("两个派发应各带各的父调用 id、两条运行记录：%v", ids)
	}
}

// TestChildSessionsBothSwitchesOn 两开关同开：向父流转发 EvSubAgent 与写
// 子会话并存且互不影响（同步档转发的 spawn_id 仍为空——转发路径不动）。
func TestChildSessionsBothSwitchesOn(t *testing.T) {
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("c1", "spawn", `{"task":"两开关"}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
	m, _ := newChildManager(t, fm, &echoSubModel{}, childSubagents(true))
	s := m.Registry().Create("张三", "两开关", "plan", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "派子", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	kinds := map[string]bool{}
	for _, ev := range eventsNamed(s, contract.EvSubAgent) {
		d, _ := session.EventAs[contract.SubAgentEvent](ev)
		kinds[d.Kind] = true
		if d.SpawnID != "" {
			t.Fatalf("同步档转发的 spawn_id 应为空（转发路径不动），实得 %q", d.SpawnID)
		}
	}
	if !kinds["text"] || !kinds["tool_call"] || !kinds["tool_result"] {
		t.Fatalf("EmitEvents 开：父流应有全部过程事件，实得 %v", kinds)
	}
	sp := firstOf[contract.SubagentSpawned](t, s, contract.EvSubagentSpawned)
	c, _ := m.Registry().Get(sp.ChildSessionID)
	assertSeq(t, "两开关同开的子会话", namesOf(c.SnapshotEvents()), childBodySeq)
	assertChildBody(t, c, "两开关")
	for _, msg := range s.CloneHistory() {
		if (msg.Role == schema.Assistant && strings.Contains(msg.Content, "回声")) ||
			(msg.Role == schema.Tool && strings.Contains(msg.Content, "全文结果")) {
			t.Fatal("两开关同开：子事件仍不得进父历史")
		}
	}
}

// TestChildSessionsBgCancel CancelSpawn → cancelled（ABORTED 错误事件 +
// session_end 收尾）；已结束再取消 = false；运行记录同步。
func TestChildSessionsBgCancel(t *testing.T) {
	hold := &holdSubModel{release: make(chan struct{})}
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("c1", "spawn", `{"task":"长勘察","background":true}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "已派"})
	}}
	m, _ := newChildManager(t, fm, hold, childSubagents(false))
	s := m.Registry().Create("张三", "取消", "plan", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "派后台", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	waitFor(t, "后台起跑", func() bool { return hold.count() > 0 })
	sp := firstOf[contract.SubagentSpawned](t, s, contract.EvSubagentSpawned)
	if runs := m.SubagentRuns(s.SID); len(runs) != 1 || runs[0].Status != subStatusRunning || !runs[0].EndedAt.IsZero() {
		t.Fatalf("在跑应为 running：%+v", runs)
	}
	if !m.CancelSpawn(s.SID, sp.AgentID) {
		t.Fatal("CancelSpawn 应命中")
	}
	waitFor(t, "取消定稿", func() bool { return len(eventsNamed(s, contract.EvSubagentStopped)) == 1 })
	stp := firstOf[contract.SubagentStopped](t, s, contract.EvSubagentStopped)
	if stp.Status != subStatusCancelled || stp.Error == "" {
		t.Fatalf("取消应 cancelled 且带原因，实得 %+v", stp)
	}
	c, _ := m.Registry().Get(sp.ChildSessionID)
	assertSeq(t, "取消的子会话", namesOf(c.SnapshotEvents()), []string{"user_message", "error", "session_end"})
	if c.StateOf() != session.StateError {
		t.Fatalf("取消子会话应 error 态，实得 %s", c.StateOf())
	}
	if eo, _ := session.EventAs[contract.ErrorOut](eventOf(t, c, contract.EvError)); eo.Code != contract.ErrCodeAborted {
		t.Fatalf("取消错误码应 ABORTED，实得 %+v", eo)
	}
	if m.CancelSpawn(s.SID, sp.AgentID) {
		t.Fatal("已结束再取消应 false")
	}
	if runs := m.SubagentRuns(s.SID); len(runs) != 1 || runs[0].Status != subStatusCancelled || runs[0].Error == "" {
		t.Fatalf("SubagentRuns 应 cancelled：%+v", runs)
	}
	// 撞号防线的数据前提：执行标识带进程前缀、与短键可区分
	if stp.ExecutionID == stp.AgentID || stp.ExecutionID != sp.ExecutionID {
		t.Fatalf("executionId 应为进程域前缀 + 短键：%s / %s", stp.ExecutionID, stp.AgentID)
	}
	waitBgGone(t, m, s.SID, sp.AgentID)
}

// TestChildSessionsSyncFailure 子代理运行失败 → 子会话 error + session_end、
// stopped(failed) 带错误文案；父运行不炸。
func TestChildSessionsSyncFailure(t *testing.T) {
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("c1", "spawn", `{"task":"会失败的任务"}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "收到失败"})
	}}
	m, _ := newChildManager(t, fm, &failOnceModel{}, childSubagents(false))
	s := m.Registry().Create("张三", "子失败", "plan", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "派子", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("子失败不得杀父运行，终态 %s", s.StateOf())
	}
	stp := firstOf[contract.SubagentStopped](t, s, contract.EvSubagentStopped)
	if stp.Status != subStatusFailed || !strings.Contains(stp.Error, "子代理执行失败") {
		t.Fatalf("失败应 failed 且带错误文案，实得 %+v", stp)
	}
	sp := firstOf[contract.SubagentSpawned](t, s, contract.EvSubagentSpawned)
	c, _ := m.Registry().Get(sp.ChildSessionID)
	assertSeq(t, "失败的子会话", namesOf(c.SnapshotEvents()), []string{"user_message", "error", "session_end"})
	if eo, _ := session.EventAs[contract.ErrorOut](eventOf(t, c, contract.EvError)); eo.Code != contract.ErrCodeServer {
		t.Fatalf("失败错误码应 SERVER，实得 %+v", eo)
	}
}

// TestChildSessionsParentStopSync 父轮取消压同步档 → cancelled；定稿在父泵 /
// 执行体收尾（工具 goroutine 不抢写）——session_end 是子会话末条。
func TestChildSessionsParentStopSync(t *testing.T) {
	hold := &holdSubModel{release: make(chan struct{})}
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("c1", "spawn", `{"task":"慢勘察"}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
	m, st := newChildManager(t, fm, hold, childSubagents(false))
	s := m.Registry().Create("张三", "同步停", "plan", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	go m.Run(context.Background(), s, "派子", nil, func(session.Event) {})
	waitFor(t, "子代理起跑", func() bool { return hold.count() > 0 })
	s.CancelRun()
	waitFor(t, "父轮收束", func() bool { return s.StateOf() != session.StateRunning && s.RunDone() == nil })
	waitTitleFlight(t, s)
	time.Sleep(100 * time.Millisecond) // 留窗：若工具 goroutine 晚到写，会在此后落——再查序
	stp := firstOf[contract.SubagentStopped](t, s, contract.EvSubagentStopped)
	if stp.Status != subStatusCancelled {
		t.Fatalf("父轮取消应使同步档 cancelled，实得 %s", stp.Status)
	}
	sp := firstOf[contract.SubagentSpawned](t, s, contract.EvSubagentSpawned)
	c, _ := m.Registry().Get(sp.ChildSessionID)
	assertSeq(t, "被取消的子会话", namesOf(c.SnapshotEvents()), []string{"user_message", "error", "session_end"})
	if c.StateOf() != session.StateError {
		t.Fatalf("子会话应 error 态，实得 %s", c.StateOf())
	}
	data, _ := os.ReadFile(filepath.Join(st.UserTreeDir("张三"), "sessions", s.SID, "session.json"))
	if !strings.Contains(string(data), `"event": "subagent_stopped"`) {
		t.Fatal("父盘面应已含 subagent_stopped")
	}
}

// TestChildSessionsParentStopDoesNotKillBg 后台档的 ctx 脱离父轮：父轮取消
// 不影响它，照常 completed。
func TestChildSessionsParentStopDoesNotKillBg(t *testing.T) {
	hold := &holdSubModel{release: make(chan struct{})}
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("c1", "spawn", `{"task":"独立长跑","background":true}`)}})
			return
		}
		time.Sleep(300 * time.Millisecond)
		send(&schema.Message{Role: schema.Assistant, Content: "已派"})
	}}
	m, _ := newChildManager(t, fm, hold, childSubagents(false))
	s := m.Registry().Create("张三", "父停子活", "plan", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	go m.Run(context.Background(), s, "派后台", nil, func(session.Event) {})
	waitFor(t, "后台起跑", func() bool { return hold.count() > 0 })
	s.CancelRun() // 只杀父轮（同步档语义）；后台档不受影响
	waitFor(t, "父轮收束", func() bool { return s.StateOf() != session.StateRunning })
	close(hold.release)
	waitFor(t, "后台子会话定稿", func() bool { return len(eventsNamed(s, contract.EvSubagentStopped)) == 1 })
	stp := firstOf[contract.SubagentStopped](t, s, contract.EvSubagentStopped)
	if stp.Status != subStatusCompleted {
		t.Fatalf("父轮取消不得波及后台档，应 completed，实得 %s", stp.Status)
	}
	waitBgGone(t, m, s.SID, stp.AgentID)
}

// TestChildSessionsLostAfterRestart 在跑的后台子代理 → 进程重启（新注册表
// 扫盘 + 新引擎）→ lost：盘面保持 running、不被追加 error 事件；原进程视角
// 仍 running（在册）。
func TestChildSessionsLostAfterRestart(t *testing.T) {
	hold := &holdSubModel{release: make(chan struct{})}
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("c1", "spawn", `{"task":"长勘察","background":true}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "已派"})
	}}
	m, st := newChildManager(t, fm, hold, childSubagents(false))
	s := m.Registry().Create("张三", "丢失", "plan", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "派后台", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	waitFor(t, "后台起跑", func() bool { return hold.count() > 0 })
	sp := firstOf[contract.SubagentSpawned](t, s, contract.EvSubagentSpawned)
	if runs := m.SubagentRuns(s.SID); len(runs) != 1 || runs[0].Status != subStatusRunning {
		t.Fatalf("在跑应为 running：%+v", runs)
	}

	// 模拟重启：新注册表扫盘 + 新引擎（旧进程的在册表不在）
	m2 := newTestManagerOn(t, st, childSubagents(false))
	reg2 := m2.Registry()
	reg2.RecoverInterrupted()
	raw, _ := os.ReadFile(filepath.Join(st.UserTreeDir("张三"), "sessions", sp.ChildSessionID, "session.json"))
	var rec struct {
		State  string `json:"state"`
		Kind   string `json:"kind"`
		Events []struct {
			Event string `json:"event"`
		} `json:"events"`
	}
	if json.Unmarshal(raw, &rec) != nil || rec.State != "running" || rec.Kind != "subagent" {
		t.Fatalf("子记录应保持 running / kind=subagent，实得 %s / %s", rec.State, rec.Kind)
	}
	for _, ev := range rec.Events {
		if ev.Event == "error" {
			t.Fatal("子记录不应被追加 error 事件（lost 靠「无终态 + 不在册」合成）")
		}
	}
	reg2.Reattach("张三", s.SID)
	runs := m2.SubagentRuns(s.SID)
	if len(runs) != 1 || runs[0].Status != subStatusLost || !runs[0].EndedAt.IsZero() {
		t.Fatalf("重启后在跑的子代理应为 lost：%+v", runs)
	}
	c2 := reg2.Reattach("张三", sp.ChildSessionID)
	if c2 == nil || c2.StateOf() != session.StateEnded || c2.KindOf() != session.KindSubagent {
		t.Fatalf("冷开子会话：Reattach 归一态应 ended、种类应 subagent，实得 %+v", c2)
	}
	if runs := m.SubagentRuns(s.SID); len(runs) != 1 || runs[0].Status != subStatusRunning {
		t.Fatalf("原进程在册应仍 running：%+v", runs)
	}
	close(hold.release) // 收尾：放行旧进程的后台 goroutine，等它整体退出（TempDir 清理前 join）
	waitFor(t, "旧进程后台定稿", func() bool { return len(eventsNamed(s, contract.EvSubagentStopped)) == 1 })
	waitBgGone(t, m, s.SID, sp.AgentID)
	waitBgQuiescent(t, s) // 父空闲时后台完成会自续一轮（NotifyOwner）——续行轮也要 join
}

// TestChildSessionsOffZeroChange 开关关：零子会话、零生命周期事件、路由表
// 恒空；SessionListItem 普通会话不带 kind 键（wire 零增量）、side 带
// kind:"side"。
func TestChildSessionsOffZeroChange(t *testing.T) {
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("c1", "spawn", `{"task":"关"}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
	m, _ := newChildManager(t, fm, &echoSubModel{}, func(o *Options) {
		o.SubAgents = &SubAgentsConfig{Tools: []string{"read_tool"}}
	})
	s := m.Registry().Create("张三", "关", "plan", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "派子", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	for _, n := range []string{contract.EvSubagentSpawned, contract.EvSubagentStopped, contract.EvSubAgent} {
		if evs := eventsNamed(s, n); len(evs) != 0 {
			t.Fatalf("开关关：父流不得有 %s，实得 %d", n, len(evs))
		}
	}
	if len(m.Registry().ListAll()) != 1 || m.SubagentRuns(s.SID) != nil {
		t.Fatalf("开关关：应只有父会话，实得 %+v", m.SubagentRuns(s.SID))
	}
	m.childMu.Lock()
	children := len(m.children)
	m.childMu.Unlock()
	if children != 0 {
		t.Fatalf("开关关：路由表应恒空，实得 %d", children)
	}
	// SessionListItem：普通会话零 kind 键
	items := m.Registry().List("张三")
	if len(items) != 1 {
		t.Fatalf("应一条，实得 %d", len(items))
	}
	b, _ := json.Marshal(items[0])
	if strings.Contains(string(b), `"kind"`) || strings.Contains(string(b), `"parent_sid"`) {
		t.Fatalf("普通会话的列表项不得带 kind / parent_sid 键：%s", b)
	}
	// side 带 kind:"side"（应用据此隐藏 / 标注）
	ns := m.Registry().Side("张三", s.SID)
	if ns == nil {
		t.Fatal("Side 应成功")
	}
	found := false
	for _, it := range m.Registry().List("张三") {
		if it.SID == ns.SID {
			found = it.Kind == session.KindSide && it.ParentSID == s.SID
		}
	}
	if !found {
		t.Fatal("side 的列表项应带 kind=side 与 parent_sid")
	}
	if b, _ := json.Marshal(session.SessionListItem{SID: "s1", Owner: "o", State: "ended", StartedAt: "t", UpdatedAt: "t"}); strings.Contains(string(b), "kind") {
		t.Fatalf("kind 键须 omitempty：%s", b)
	}
}

// TestChildTitleAndOutcomeMaps 纯函数面：标题 = 任务首行；终态映射词表
// （同步档信封 stop_reason、后台档 failure 类型）。
func TestChildTitleAndOutcomeMaps(t *testing.T) {
	for in, want := range map[string]string{
		`{"task":"首行\n次行"}`:  "首行",
		`{"task":"  带空白  "}`: "带空白",
		`{"task":"no-eol"}`:  "no-eol",
		`not-json`:           "not-json",
	} {
		if got := childTitle(in); got != want {
			t.Fatalf("childTitle(%s) = %q，期望 %q", in, got, want)
		}
	}
	// 同步档
	ok := syncChildOutcome("结论", nil)
	failed := syncChildOutcome(`{"ok":false,"error":"子代理执行失败：x","stop_reason":"error","partial":"终止前最后一段输出：\n半成品"}`, nil)
	aborted := syncChildOutcome(`{"ok":false,"error":"停","stop_reason":"aborted"}`, nil)
	canceled := syncChildOutcome("", context.Canceled)
	goErr := syncChildOutcome("", errors.New("额度取消"))
	if ok.status != subStatusCompleted || failed.status != subStatusFailed || failed.partial != "半成品" ||
		failed.errText != "子代理执行失败：x" || aborted.status != subStatusCancelled ||
		canceled.status != subStatusCancelled || goErr.status != subStatusFailed {
		t.Fatalf("同步档结论映射不符：%+v %+v %+v %+v %+v", ok, failed, aborted, canceled, goErr)
	}
	// 后台档
	if bgChildOutcome(nil, "") != (childOutcome{status: subStatusCompleted}) ||
		bgChildOutcome(fmt.Errorf("已停止：%w", context.Canceled), "p").status != subStatusCancelled ||
		bgChildOutcome(adk.ErrExceedMaxIterations, "").status != subStatusFailed {
		t.Fatal("后台档结论映射不符")
	}
}

// runTopologyChild 拓扑会话跑通（可选叠 spawn 子会话记录面）。构造序：主(1) →
// spawn 子模型(2，SubAgents 在场时) → 拓扑子(其余)。
func runTopologyChild(t *testing.T, withSpawnTool bool) (*Manager, *session.Session) {
	t.Helper()
	wt, _ := tools.InferTool("write_tool", "写桩", func(context.Context, struct{}) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	})
	sub := &topologySubModel{reply: "子结论：勘察完成"}
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("m1", "transfer_to_agent", `{"agent_name":"researcher"}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "主收口"})
	}}
	n := 0
	m, _ := newReductionManager(t, 0, []contract.Tool{wt}, func(context.Context, llm.ProviderSpec, llm.ModelSpec, string) (model.BaseModel[*schema.Message], error) {
		n++
		if withSpawnTool && n == 2 {
			return fm, nil // spawn 的子模型（本例不派发——占位）
		}
		if n == 2 || (withSpawnTool && n == 3) {
			return sub, nil
		}
		return fm, nil
	}, func(o *Options) {
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.Topology = &TopologyConfig{Kind: TopologySupervisor, SubAgents: []SubAgentSpec{{
			Name: "researcher", Description: "勘察专家", Tools: []string{"write_tool"}}}}
		if withSpawnTool {
			o.SubAgents = &SubAgentsConfig{Tools: []string{"write_tool"}, ChildSessions: &SubagentSessionsConfig{}}
		}
	})
	s := m.Registry().Create("张三", "拓扑", "manual", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "派拓扑", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	return m, s
}

// TestChildSessionsWithTopologyNoLeak 拓扑 + 记录面：supervisor 子代理的输出
// 本就是父运行共享状态的一部分（轮内消息进父历史、下一轮模型可见）。记录面
// 的消费闸只接「路由得到的 spawn 子代理事件」——拓扑子代理的事件照旧走主流，
// 父历史与事件序同开关关时逐项一致；拓扑子代理不建子会话、不记生命周期事件。
// （对照：全量转发档 EmitEvents 开会拦截一切命名代理事件——既有行为，不在
// 本缝改动。）
func TestChildSessionsWithTopologyNoLeak(t *testing.T) {
	_, off := runTopologyChild(t, false)
	mOn, on := runTopologyChild(t, true)
	if on.StateOf() != session.StateEnded || off.StateOf() != session.StateEnded {
		t.Fatalf("拓扑会话应正常收束：%s / %s", off.StateOf(), on.StateOf())
	}
	oh, nh := off.CloneHistory(), on.CloneHistory()
	if len(oh) != 9 || len(nh) != len(oh) {
		t.Fatalf("父历史条数应一致（转回 supervisor 的那对调用也在内）：%d vs %d", len(oh), len(nh))
	}
	for i := range oh {
		a, b := oh[i], nh[i]
		if a.Role != b.Role || a.Content != b.Content || len(a.ToolCalls) != len(b.ToolCalls) {
			t.Fatalf("父历史第 %d 条应一致（记录面不得改变拓扑子代理事件的既有路径）：\n关=%+v\n开=%+v", i, a, b)
		}
	}
	assertSeq(t, "开关开的事件序", namesOf(on.SnapshotEvents()), namesOf(off.SnapshotEvents()))
	if runs := mOn.SubagentRuns(on.SID); len(runs) != 0 {
		t.Fatalf("拓扑子代理不建子会话：%+v", runs)
	}
	for _, n := range []string{contract.EvSubagentSpawned, contract.EvSubagentStopped, contract.EvSubAgent} {
		if evs := eventsNamed(on, n); len(evs) != 0 {
			t.Fatalf("拓扑子代理不记 %s，实得 %d", n, len(evs))
		}
	}
	if len(mOn.Registry().List("张三")) != 1 {
		t.Fatalf("拓扑会话之外不得多出会话：%+v", mOn.Registry().List("张三"))
	}
}

// TestChildSessionsParentDeleteWhileBgRunning 父会话在后台子代理在跑时被
// 删除：子会话随级联删除，后台 goroutine 收线不 panic、不复活目录、路由表
// 回收。
func TestChildSessionsParentDeleteWhileBgRunning(t *testing.T) {
	hold := &holdSubModel{release: make(chan struct{})}
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("c1", "spawn", `{"task":"长跑","background":true}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "已派"})
	}}
	m, st := newChildManager(t, fm, hold, childSubagents(false))
	s := m.Registry().Create("张三", "父删", "plan", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "派后台", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	waitFor(t, "后台起跑", func() bool { return hold.count() > 0 })
	sp := firstOf[contract.SubagentSpawned](t, s, contract.EvSubagentSpawned)
	m.CancelSpawns(s.SID) // 应用删除端点的次序：先停后台派生，再删会话
	m.DropSpawnReg(s.SID)
	m.Registry().Delete("张三", s.SID)
	if _, ok := m.Registry().Get(sp.ChildSessionID); ok {
		t.Fatal("父删除应级联摘除子会话")
	}
	close(hold.release)
	waitBgGone(t, m, s.SID, sp.AgentID)
	if _, err := os.Stat(filepath.Join(st.UserTreeDir("张三"), "sessions", sp.ChildSessionID)); err == nil {
		t.Fatal("子会话目录不得被后台收线复活")
	}
	time.Sleep(100 * time.Millisecond) // 留窗：后台 goroutine 的收尾写（若有）会在此后落
	if _, err := os.Stat(filepath.Join(st.UserTreeDir("张三"), "sessions", s.SID)); err == nil {
		t.Fatal("父会话目录不得被后台收线复活")
	}
	m.childMu.Lock()
	left := len(m.children[s.SID])
	m.childMu.Unlock()
	if left != 0 {
		t.Fatalf("路由表应已回收，实得 %d", left)
	}
}
