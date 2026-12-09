package llm

// 模型出口的调用 id 规范化（设计件 findings/2026-12-10-tool-call-id-design.md
// C 节）。NewToolCallIDModel 挂 newShapedModel 链、Recording 之内，
// Generate/Stream 双实现：模型给的空调用 id 补生成、同一条 assistant 消息内
// 的重复调用 id 给后者换新。只改 id——工具名、入参、顺序、分片结构原样；
// 正常 id 一个字节不动（没改动的消息 / 帧原指针透传）。
//
// 修的两个既有现象：
//   - 空 id 的工具结果不入史——runAccum.addToolResult 对空 id 直接丢（防的是
//     把空 tool_call_id 回传给供应商即 400），连带这个 tool_call 在回传前被
//     sanitizeHistory 剥掉，模型看不到工具做过什么；
//   - 并行调用同 id 时续流后待批的那个不执行——eino 工具节点按调用 id 登记
//     已执行表，恢复时同 id 的另一个调用被判「已执行」。
//
// 为什么挂在这一层：泵看到事件时 eino 已按原 id 执行完、挂起了；adk 的
// AfterModelRewriteState 在事件发送之后，泵看到的仍是改写前的 id。事件发送
// 者 Copy(2) 之后各消费者共享同一帧指针——在这里改写，泵 / 记录器 / eino
// 拼接三方看到的才是同一批帧。
//
// 与上游的有意差异（应用侧登记 FEATURE-MAP、CHANGELOG 要带）：上游对空串
// 调用 id 不补生成；同一条响应内同 id 的调用按 id 去重、丢弃后者（其前提是
// 「同 id = 同一个调用被重复投递」）。这里改为：空 → 补生成；同一条消息内
// 重复 → 给后者换新 id、两个都执行——拼接后的 assistant 消息里不同的 Index
// 就是不同的调用，丢掉后者等于少执行模型要的调用。

import (
	"context"
	"sync"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/internal/shortid"
)

// toolCallIDPrefix 补生成的调用 id 前缀（internal/shortid 前缀分配表在册）。
const toolCallIDPrefix = "tc"

// newToolCallID 补生成一个调用 id：tc + 16 位 hex（纯字母数字）。
func newToolCallID() string { return shortid.Hex(toolCallIDPrefix, 8) }

// NewToolCallIDModel 调用 id 规范化包装（挂 newShapedModel 链、Recording
// 之内——模型 I/O 记录里的 id 与引擎实际用的 id 一致）。
func NewToolCallIDModel(inner model.BaseModel[*schema.Message]) model.BaseModel[*schema.Message] {
	return &toolCallIDModel{inner: inner}
}

type toolCallIDModel struct {
	inner model.BaseModel[*schema.Message]
}

func (m *toolCallIDModel) Generate(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.Message, error) {
	out, err := m.inner.Generate(ctx, input, opts...)
	if err != nil || out == nil || len(out.ToolCalls) == 0 {
		return out, err
	}
	return newCallIDScope().message(out), err
}

func (m *toolCallIDModel) Stream(ctx context.Context, input []*schema.Message, opts ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	sr, err := m.inner.Stream(ctx, input, opts...)
	if err != nil {
		return sr, err
	}
	// 作用域 = 本次调用：一份状态管一条 assistant 消息。重试是一次全新的
	// Stream 调用（adk 的重试层在事件发送者之外），失败尝试的半截状态随调用
	// 丢弃。惰性包装不另起协程，错误与 EOF 原样透传。
	st := newCallIDScope()
	return schema.StreamReaderWithConvert(sr, func(src *schema.Message) (*schema.Message, error) {
		return st.message(src), nil
	}), nil
}

// callIDScope 一次模型调用的规范化状态。
type callIDScope struct {
	// convert 在哪个 goroutine 里跑由 eino 的消费者决定（StreamReaderWithConvert
	// 是惰性包装）——不赌它单线程。
	mu    sync.Mutex
	gen   func() string
	seen  map[string]bool // 这条消息里已占用的调用 id（原有的 + 生成的）
	slots map[int]string  // 分片槽：Index → 定下的调用 id
}

func newCallIDScope() *callIDScope {
	return &callIDScope{gen: newToolCallID, seen: map[string]bool{}, slots: map[int]string{}}
}

// message 一帧（或非流式的整条消息）：有调用 id 要改写时返回浅拷贝，否则
// 原指针透传。不就地改帧——帧在下游是按指针共享的，上游的对象不归这里动。
func (s *callIDScope) message(src *schema.Message) *schema.Message {
	if src == nil || len(src.ToolCalls) == 0 {
		return src
	}
	s.mu.Lock()
	calls, changed := s.normalize(src.ToolCalls)
	s.mu.Unlock()
	if !changed {
		return src
	}
	cp := *src
	cp.ToolCalls = calls
	return &cp
}

// normalize 一组工具调用（非流式 = 整条消息；流式 = 一帧）的调用 id。「首见
// 即定」：某个 Index 的第一个分片定下 id（非空且没用过就保留，否则生成），
// 这个 Index 的后续分片一律改写成它——eino 拼接时同一个 Index 出现两个不同
// 的非空 id 直接报错，而流式里 id 只在起始帧出现。Index 为空的调用逐条独立
// 判。返回改写后的切片与是否改写过（未改写时切片无意义）。
func (s *callIDScope) normalize(tcs []schema.ToolCall) ([]schema.ToolCall, bool) {
	out := make([]schema.ToolCall, len(tcs))
	changed := false
	for i, tc := range tcs {
		out[i] = tc
		if id := s.decide(tc); id != tc.ID {
			out[i].ID = id
			changed = true
		}
	}
	return out, changed
}

// decide 一个调用（或分片）该用的调用 id，并把定下的 id 记入占用表。
func (s *callIDScope) decide(tc schema.ToolCall) string {
	if tc.Index != nil {
		if id, ok := s.slots[*tc.Index]; ok {
			return id // 这个槽已定过：本帧的 id 不看（迟到的真实 id 也跟它）
		}
	}
	id := tc.ID
	if id == "" || s.seen[id] {
		id = s.fresh()
	}
	s.seen[id] = true
	if tc.Index != nil {
		s.slots[*tc.Index] = id
	}
	return id
}

func (s *callIDScope) fresh() string {
	for {
		if id := s.gen(); !s.seen[id] {
			return id
		}
	}
}
