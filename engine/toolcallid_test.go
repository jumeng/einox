package engine

// 模型出口的调用 id 规范化回归（端到端）：空 id 补生成、同一条 assistant 消息
// 内的重复 id 换新——钉掉两个既有现象（空 id 的工具结果不入史 / 并行同 id
// 时续流后待批调用不执行）。正常 id 一个字节不动。设计真源
// findings/2026-12-10-tool-call-id-design.md。

import (
	"context"
	"reflect"
	"strings"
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

// assistantCallIDs 历史里 assistant 段上 tool_calls 的调用 id（保序）。
func assistantCallIDs(msgs []*schema.Message) []string {
	var out []string
	for _, m := range msgs {
		if m.Role != schema.Assistant {
			continue
		}
		for _, tc := range m.ToolCalls {
			out = append(out, tc.ID)
		}
	}
	return out
}

// toolResultIDs 历史里 tool 消息的调用 id（保序）。
func toolResultIDs(msgs []*schema.Message) []string {
	var out []string
	for _, m := range msgs {
		if m.Role == schema.Tool {
			out = append(out, m.ToolCallID)
		}
	}
	return out
}

// toolCallEvents 会话事件流里的「调用 → 结果」配对（EvToolCall / EvToolResult
// 各自的 call_id，保序）。
func toolCallEvents(s *session.Session) (calls, results []string) {
	for _, ev := range s.SnapshotEvents() {
		switch ev.Event {
		case contract.EvToolCall:
			if c, ok := session.EventAs[contract.ToolCall](ev); ok {
				calls = append(calls, c.CallID)
			}
		case contract.EvToolResult:
			if r, ok := session.EventAs[contract.ToolResult](ev); ok {
				results = append(results, r.CallID)
			}
		}
	}
	return calls, results
}

// fragOf 流式分片形态的调用（Index 锚；id / name / args 按给定的填）。
func fragOf(i int, id, name, args string) schema.ToolCall {
	return schema.ToolCall{Index: &i, ID: id, Type: "function", Function: schema.FunctionCall{Name: name, Arguments: args}}
}

// assertPaired 一条端到端的收口断言：历史里 assistant 的调用 id 与其后的工具
// 结果逐个配对，事件面的调用 / 结果也是同一串 id，模型第二调的入参里带着
// 这串工具结果（模型看得到工具做了什么）。
func assertPaired(t *testing.T, s *session.Session, fm *scriptedModel, want []string) {
	t.Helper()
	hist := s.CloneHistory()
	if got := assistantCallIDs(hist); !reflect.DeepEqual(got, want) {
		t.Fatalf("历史里的调用 id 应为 %v，实得 %v", want, got)
	}
	if got := toolResultIDs(hist); !reflect.DeepEqual(got, want) {
		t.Fatalf("工具结果应各配各的调用入史，期望 %v，实得 %v", want, got)
	}
	evCalls, evResults := toolCallEvents(s)
	if !reflect.DeepEqual(evCalls, want) || !reflect.DeepEqual(evResults, want) {
		t.Fatalf("事件的调用 / 结果应同为一串 id %v，实得 call=%v result=%v", want, evCalls, evResults)
	}
	ins := fm.inputsOf()
	if len(ins) != 2 {
		t.Fatalf("夹具自检：模型应恰调两次，实得 %d", len(ins))
	}
	if got := toolResultIDs(ins[1]); !reflect.DeepEqual(got, want) {
		t.Fatalf("模型第二调的入参应带这串工具结果，期望 %v，实得 %v", want, got)
	}
	if got := assistantCallIDs(ins[1]); !reflect.DeepEqual(got, want) {
		t.Fatalf("模型第二调入参里的调用 id 应为 %v，实得 %v", want, got)
	}
}

// isGenerated 补生成的调用 id 形态（tc + 16 位 hex）。
func isGenerated(id string) bool {
	if len(id) != 18 || !strings.HasPrefix(id, "tc") {
		return false
	}
	for _, c := range id[2:] {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

// TestToolCallIDEmptyIDEntersHistory 现象①：模型给空调用 id → 工具执行、结果
// 入史（此前 runAccum.addToolResult 对空 id 直接丢——历史里只剩没有结果的
// tool_call，回传前被 sanitizeHistory 剥掉，模型看不到工具结果）。
func TestToolCallIDEmptyIDEntersHistory(t *testing.T) {
	var calls int32
	rt := gateWriteTool(t, "read_tool", &calls)
	fm := hooksTurnModel(tcOf("", "read_tool", `{}`))
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{rt} }
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "读", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "读一个", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("应正常收口，终态 %s", s.StateOf())
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("工具应执行一次，实得 %d", calls)
	}
	ids := assistantCallIDs(s.CloneHistory())
	if len(ids) != 1 || !isGenerated(ids[0]) {
		t.Fatalf("空 id 应被补成 tc + 16 位 hex，实得 %v", ids)
	}
	assertPaired(t, s, fm, ids)
}

// TestToolCallIDEmptyIDSuspendResume 空 id + 审批挂起 → 批准续流：补生成的调用
// id 随工具节点的输入落 checkpoint，重放读回的是同一个——审批项带的就是它，
// 执行一次，工具结果带着它入史。
func TestToolCallIDEmptyIDSuspendResume(t *testing.T) {
	var writes int32
	wt := gateWriteTool(t, "write_tool", &writes)
	fm := hooksTurnModel(tcOf("", "write_tool", `{}`))
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "写", "manual", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	card := runUntilApproval(t, m, s, "写一个")
	if len(card.Items) != 1 || !isGenerated(card.Items[0].CallID) || card.CallID != card.Items[0].CallID {
		t.Fatalf("审批项应带补生成的调用 id（顶层 = 首项），实得 %+v", card)
	}
	for _, it := range card.Items {
		s.SetDecisionFor(it.ItemID, contract.ApprovalDecision{Approve: true})
	}
	m.Resume(context.Background(), s, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("续流后应正常收口，终态 %s", s.StateOf())
	}
	if atomic.LoadInt32(&writes) != 1 {
		t.Fatalf("批准后应执行一次，实得 %d", writes)
	}
	assertPaired(t, s, fm, []string{card.CallID})
}

// TestToolCallIDParallelSameIDBothExecute 现象②：并行两个调用同 id（读 + 写，
// 只有写挂起审批）→ 续流后两个都执行、历史里两条工具结果各配各的调用（此前
// 工具节点按调用 id 登记已执行表，恢复时两个同 id 调用都被判「已执行」，待批
// 的那个不执行）。
func TestToolCallIDParallelSameIDBothExecute(t *testing.T) {
	var reads, writes int32
	rt := gateWriteTool(t, "read_tool", &reads)
	wt := gateWriteTool(t, "write_tool", &writes)
	fm := hooksTurnModel(
		tcOf("same", "read_tool", `{}`),
		tcOf("same", "write_tool", `{}`),
	)
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{rt, wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "读写", "manual", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	card := runUntilApproval(t, m, s, "读一个写一个")
	if len(card.Items) != 1 {
		t.Fatalf("夹具自检：只有写挂起，应一卡一项，实得 %d 项", len(card.Items))
	}
	for _, it := range card.Items {
		s.SetDecisionFor(it.ItemID, contract.ApprovalDecision{Approve: true})
	}
	m.Resume(context.Background(), s, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("续流后应正常收口，终态 %s", s.StateOf())
	}
	if atomic.LoadInt32(&reads) != 1 || atomic.LoadInt32(&writes) != 1 {
		t.Fatalf("同 id 的两个调用续流后都应执行，实得 read=%d write=%d", reads, writes)
	}
	// 先到的读保留原 id，后到的写换新（审批项带的就是换新的那个）
	want := []string{"same", card.Items[0].CallID}
	if !isGenerated(want[1]) {
		t.Fatalf("后到的重复调用应换新 id，实得 %q", want[1])
	}
	assertPaired(t, s, fm, want)
}

// TestToolCallIDStreamFirstFrameNoID 流式形态一：首片无 id、次片只有入参 →
// 首见即定（当场补生成）、续片跟它；参数分片拼装完整，执行并入史。
func TestToolCallIDStreamFirstFrameNoID(t *testing.T) {
	var reads int32
	rt := gateWriteTool(t, "read_tool", &reads)
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{fragOf(0, "", "read_tool", `{"filters":{"prior`)}})
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{fragOf(0, "", "", `ity":"P0"}}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{rt} }
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "查", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "查 P0", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded || atomic.LoadInt32(&reads) != 1 {
		t.Fatalf("应执行一次并正常收口，实得 state=%s reads=%d", s.StateOf(), reads)
	}
	ids := assistantCallIDs(s.CloneHistory())
	if len(ids) != 1 || !isGenerated(ids[0]) {
		t.Fatalf("首片无 id 应当场补生成，实得 %v", ids)
	}
	if args := lastToolArgs(t, s); args != `{"filters":{"priority":"P0"}}` {
		t.Fatalf("参数分片应拼装完整，实得 %q", args)
	}
	assertPaired(t, s, fm, ids)
}

// TestToolCallIDStreamLateID 流式形态二：id 迟到（次片才带）——以首见定的为
// 准，迟到的真实 id 被改写掉：不触发 eino 拼接报错，历史里是补生成的那个。
func TestToolCallIDStreamLateID(t *testing.T) {
	var reads int32
	rt := gateWriteTool(t, "read_tool", &reads)
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{fragOf(0, "", "read_tool", `{"a":`)}})
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{fragOf(0, "late-real", "", `1}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{rt} }
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "读", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "读一个", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded || atomic.LoadInt32(&reads) != 1 {
		t.Fatalf("应执行一次并正常收口，实得 state=%s reads=%d", s.StateOf(), reads)
	}
	ids := assistantCallIDs(s.CloneHistory())
	if len(ids) != 1 || ids[0] == "late-real" || ids[0] == "" {
		t.Fatalf("迟到的 id 应以首见定的为准，实得 %v", ids)
	}
	assertPaired(t, s, fm, ids)
}

// TestToolCallIDStreamTwoIndexesSameID 流式形态三：同一帧里两个 Index 同 id
// （读 + 写，写挂起审批）→ 前者保留、后者换新；续流后两个都执行。
func TestToolCallIDStreamTwoIndexesSameID(t *testing.T) {
	var reads, writes int32
	rt := gateWriteTool(t, "read_tool", &reads)
	wt := gateWriteTool(t, "write_tool", &writes)
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				fragOf(0, "same", "read_tool", `{}`), fragOf(1, "same", "write_tool", `{}`),
			}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{rt, wt} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "读写", "manual", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	card := runUntilApproval(t, m, s, "读一个写一个")
	if len(card.Items) != 1 || !isGenerated(card.Items[0].CallID) {
		t.Fatalf("夹具自检：只有写挂起一卡一项、带换新后的 id，实得 %+v", card)
	}
	for _, it := range card.Items {
		s.SetDecisionFor(it.ItemID, contract.ApprovalDecision{Approve: true})
	}
	m.Resume(context.Background(), s, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("续流后应正常收口，终态 %s", s.StateOf())
	}
	if atomic.LoadInt32(&reads) != 1 || atomic.LoadInt32(&writes) != 1 {
		t.Fatalf("同 id 的两个调用续流后都应执行，实得 read=%d write=%d", reads, writes)
	}
	assertPaired(t, s, fm, []string{"same", card.Items[0].CallID})
}

// TestToolCallIDNormalIDUntouched 正常 id 一个字节不动：历史、事件、模型第二
// 调的入参里都是模型给的原 id。
func TestToolCallIDNormalIDUntouched(t *testing.T) {
	var reads int32
	rt := gateWriteTool(t, "read_tool", &reads)
	fm := hooksTurnModel(tcOf("c1", "read_tool", `{"x":1}`))
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{rt} }
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "读", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "读一个", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("应正常收口，终态 %s", s.StateOf())
	}
	if args := lastToolArgs(t, s); args != `{"x":1}` {
		t.Fatalf("入参应原样，实得 %q", args)
	}
	assertPaired(t, s, fm, []string{"c1"})
}

// lastToolArgs 历史里最后一个工具调用的入参原文。
func lastToolArgs(t *testing.T, s *session.Session) string {
	t.Helper()
	var args string
	for _, m := range s.CloneHistory() {
		for _, tc := range m.ToolCalls {
			args = tc.Function.Arguments
		}
	}
	return args
}

// TestToolCallIDRecordedAsUsed 记录面：包装挂 Recording 之内——模型 I/O 记录里
// 的调用 id 是规范化后的，与引擎实际用的、入史的一致（不是供应商原样的空
// id）；下一调的请求记录里也是成对的。
func TestToolCallIDRecordedAsUsed(t *testing.T) {
	var reads int32
	rt := gateWriteTool(t, "read_tool", &reads)
	var mu sync.Mutex
	var recs []llm.ModelCallRecord
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{rt} }
		o.NewModel = factoryOf(hooksTurnModel(tcOf("", "read_tool", `{}`)))
		o.ModelRecorder = func(SessionBrief) llm.ModelRecorder {
			return engRecFunc(func(c llm.ModelCallRecord) {
				mu.Lock()
				recs = append(recs, c)
				mu.Unlock()
			})
		}
	})
	s := m.Registry().Create("张三", "读", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "读一个", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	ids := assistantCallIDs(s.CloneHistory())
	if len(ids) != 1 || !isGenerated(ids[0]) {
		t.Fatalf("夹具自检：空调用 id 应被补生成，实得 %v", ids)
	}

	mu.Lock()
	defer mu.Unlock()
	var withCalls, withResult int
	for _, r := range recs {
		if r.Face != llm.FaceMain || r.Status != llm.RecordCompleted {
			continue
		}
		if r.Response != nil {
			for _, tc := range r.Response.ToolCalls {
				withCalls++
				if tc.ID != ids[0] {
					t.Fatalf("记录里的调用 id 应 = 引擎实际用的 %q，实得 %q", ids[0], tc.ID)
				}
			}
		}
		if r.Request != nil && len(toolResultIDs(r.Request.Messages)) > 0 {
			withResult++
			if got := toolResultIDs(r.Request.Messages); !reflect.DeepEqual(got, ids) {
				t.Fatalf("记录的请求里工具结果应带规范化后的 id，实得 %v", got)
			}
		}
	}
	if withCalls != 1 || withResult != 1 {
		t.Fatalf("应各有一条带工具调用的响应记录、一条带工具结果的请求记录，实得 %d / %d", withCalls, withResult)
	}
}

// inputTap 透传并记录入参的模型包装（子代理面覆盖用：看子模型第二调的入参）。
type inputTap struct {
	model.BaseModel[*schema.Message]
	mu     sync.Mutex
	inputs [][]*schema.Message
}

func (p *inputTap) Generate(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	p.record(in)
	return p.BaseModel.Generate(ctx, in, opts...)
}

func (p *inputTap) Stream(ctx context.Context, in []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	p.record(in)
	return p.BaseModel.Stream(ctx, in, opts...)
}

func (p *inputTap) record(in []*schema.Message) {
	p.mu.Lock()
	p.inputs = append(p.inputs, append([]*schema.Message(nil), in...))
	p.mu.Unlock()
}

func (p *inputTap) inputsOf() [][]*schema.Message {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([][]*schema.Message(nil), p.inputs...)
}

// TestToolCallIDSubagentFace 子代理面：子模型给空调用 id → 同样被规范化
// （漏斗五面同挂）——子面里的调用带补生成的 id，子模型第二调的入参里
// tool_call 与 tool 结果成对。
func TestToolCallIDSubagentFace(t *testing.T) {
	sub := &inputTap{BaseModel: &subCallOnceModel{id: "", call: "read_tool"}}
	tr := &callIDTrace{}
	m, s, reads := spawnSubFixture(t, sub, func(o *Options) { o.Hooks = tr.hooks() })
	m.Run(context.Background(), s, "帮我勘察", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if s.StateOf() != session.StateEnded || atomic.LoadInt32(reads) != 1 {
		t.Fatalf("子面的 read_tool 应执行一次并正常收口，实得 state=%s reads=%d", s.StateOf(), reads)
	}
	ins := sub.inputsOf()
	if len(ins) != 2 {
		t.Fatalf("夹具自检：子模型应恰调两次，实得 %d", len(ins))
	}
	ids := assistantCallIDs(ins[1])
	if len(ids) != 1 || !isGenerated(ids[0]) {
		t.Fatalf("子面的空调用 id 应被补生成，实得 %v", ids)
	}
	if got := toolResultIDs(ins[1]); !reflect.DeepEqual(got, ids) {
		t.Fatalf("子模型第二调入参里工具结果应带着同一个调用 id，实得 %v（调用 %v）", got, ids)
	}
	assertTrace(t, tr, "read_tool", []string{"pre:read_tool#" + ids[0], "post:read_tool#" + ids[0]})
}

// TestToolCallIDEmptyIDAskIgnored 空 id + 提问挂起 → 用户忽略：IgnoreAsk 给
// 悬空调用补的搁置回执与调用配对（同一个补生成的 id）——此前回执的
// ToolCallID 也是空，配不上，下一轮回传即带着空 id 的 tool 消息。
func TestToolCallIDEmptyIDAskIgnored(t *testing.T) {
	probe := &askProbeTool{}
	fm := hooksTurnModel(tcOf("", "ask_probe", `{}`))
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{probe} }
		o.NewModel = factoryOf(fm)
	})
	s := m.Registry().Create("张三", "问", "auto", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "问一下", nil, func(session.Event) {})
	t.Cleanup(func() { stopApprovalTimer(s.SID) })
	if s.StateOf() != session.StatePendingApproval {
		t.Fatalf("夹具自检：首轮应挂起提问，实得 %s", s.StateOf())
	}
	if got := toolResultIDs(s.CloneHistory()); len(got) != 0 {
		t.Fatalf("夹具自检：挂起期不应有工具结果，实得 %v", got)
	}
	m.IgnoreAsk(s)
	if s.StateOf() != session.StateEnded {
		t.Fatalf("忽略后应收束，实得 %s", s.StateOf())
	}
	ids := assistantCallIDs(s.CloneHistory())
	if len(ids) != 1 || !isGenerated(ids[0]) {
		t.Fatalf("空调用 id 应被补生成，实得 %v", ids)
	}
	if got := toolResultIDs(s.CloneHistory()); !reflect.DeepEqual(got, ids) {
		t.Fatalf("搁置回执应与调用配对入史，期望 %v，实得 %v", ids, got)
	}
}
