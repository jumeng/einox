package engine

// 工具钩子上下文回喂（ToolHookCall.AddContext；设计件
// findings/2026-12-10-tool-hook-context-design.md）：钩子回喂的文本 → 随运行
// ctx 的缓冲 → 本轮下一次模型调用前由主面链末中间件合成一条 user 消息追加到
// state → 泵按调用 id 把同一条消息插进轮内序列（入史真源）。
//
// 对位上游：工具 Hook 的 additionalContext 不进 tool result，作为这批 tool
// result 之后的 tool_hook_context 附件、随历史持久化且位置不变
// （docs/hooks-runtime-contract.md:205-211）。措辞、包裹、上限、落盘归应用。
//
// 三条纪律（各有来历，别顺手改）：
//   - 注入时不要 AppendHistory：轮内消息要到挂起或轮末才从 runAccum.msgs 入史，
//     立即入史的上下文会抢到它们前面；续流场景排成
//     assistant(tool_calls) → user → tool，下一次 sanitizeHistory 把整次调用剥掉。
//   - 缓冲不挂在 assemble 上：一次运行里装配可以不止一次（runIter / resumeIter
//     每次都装配；超窗重装配、门回灌各再来一次）。
//   - 泵侧插入按调用 id 对账、不按步计数：泵是消费侧，可能落后于图。

import (
	"context"
	"sort"
	"strings"
	"sync"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"
)

// hookEventToolHook hookCtxExtra 的值。区别于生命周期事件名——消费方
// lastHookContext 只拿它跟 SessionStart 比，不受影响。
const hookEventToolHook = "ToolHook"

// toolHookContextsKey ctx 携带键。
type toolHookContextsKey struct{}

// toolHookContexts 一次运行执行体（Run / Resume 各一个）内的工具钩子上下文
// 缓冲。entries = 已回喂、待下一次模型调用取走；records = 已注入（模型已
// 见）、待泵插进轮内序列。工具回调在工具节点的 goroutine、中间件在模型节点
// 的 goroutine、泵在自己的 goroutine——一律锁内读写。
type toolHookContexts struct {
	mu      sync.Mutex
	entries []toolHookContextEntry
	records []toolHookContextRecord
}

type toolHookContextEntry struct {
	callID string // 回喂所属的调用（空 = 没有调用 id 可取）
	text   string
}

type toolHookContextRecord struct {
	msg     *schema.Message
	members []string // 消息里各段所属的调用 id（已按注入序去重）
	placed  bool
}

// withToolHookContexts 缓冲随运行 ctx 携带（beginTurn——Run / Resume 共用）。
func withToolHookContexts(ctx context.Context) context.Context {
	return context.WithValue(ctx, toolHookContextsKey{}, &toolHookContexts{})
}

// toolHookContextsFrom 取缓冲（没开 = nil；调用方按 nil = 不生效处理）。
func toolHookContextsFrom(ctx context.Context) *toolHookContexts {
	if ctx == nil {
		return nil
	}
	b, _ := ctx.Value(toolHookContextsKey{}).(*toolHookContexts)
	return b
}

// add 收一段回喂（不去重、不截断——上游不去重；空 / 全空白在回喂口处已滤）。
func (b *toolHookContexts) add(callID, text string) {
	b.mu.Lock()
	b.entries = append(b.entries, toolHookContextEntry{callID: callID, text: text})
	b.mu.Unlock()
}

// take 取走缓冲并合成一条消息（无回喂 = nil），同时登记待入史记录。
// modelView = 调用时刻的模型输入视图：末条带 tool_calls 的 assistant 消息定
// 调用序；取不到位置的（那条 assistant 被压缩 / 清窗清掉，或调用 id 为空）
// 按回喂序排最后。稳定排序保住同一调用内 Pre 在前、Post 在后。
func (b *toolHookContexts) take(modelView []*schema.Message) *schema.Message {
	order := lastToolCallOrder(modelView)
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.entries) == 0 {
		return nil
	}
	sort.SliceStable(b.entries, func(i, j int) bool {
		x, okx := order[b.entries[i].callID]
		y, oky := order[b.entries[j].callID]
		if okx != oky {
			return okx // 取不到位置的排最后
		}
		return x < y
	})
	texts := make([]string, 0, len(b.entries))
	var members []string
	seen := map[string]bool{}
	for _, e := range b.entries {
		texts = append(texts, e.text)
		if e.callID != "" && !seen[e.callID] {
			seen[e.callID] = true
			members = append(members, e.callID)
		}
	}
	msg := hookContextMessage(hookEventToolHook, strings.Join(texts, "\n\n"))
	b.records = append(b.records, toolHookContextRecord{msg: msg, members: members})
	b.entries = nil
	return msg
}

// placeInto 泵侧插入（每个事件处理前查一次）：已注入的上下文消息在它所属
// 的那批工具消息到齐后插进轮内序列，此后随 flushAcc / settleTurn 入史，位置
// 天然正确。每条记录至多插一次——门回灌 / 超窗重装配换新 acc、同一缓冲，不
// 重复；取消 / 出错收束时泵丢弃 acc，模型没见过的也不入史。
func (b *toolHookContexts) placeInto(acc *runAccum) {
	if b == nil || acc == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.records {
		rec := &b.records[i]
		if rec.placed {
			continue
		}
		pos, ok := acc.toolBatchSlot(rec.members)
		if !ok {
			continue
		}
		acc.msgs = append(acc.msgs, nil)
		copy(acc.msgs[pos+1:], acc.msgs[pos:])
		acc.msgs[pos] = rec.msg
		rec.placed = true
	}
}

// lastToolCallMsgAt 末条带 tool_calls 的 assistant 消息的下标（无 = -1）。
func lastToolCallMsgAt(msgs []*schema.Message) int {
	for i := len(msgs) - 1; i >= 0; i-- {
		if m := msgs[i]; m != nil && m.Role == schema.Assistant && len(m.ToolCalls) > 0 {
			return i
		}
	}
	return -1
}

// lastToolCallOrder 末条带 tool_calls 的 assistant 消息里各调用的序（无 = nil）。
func lastToolCallOrder(msgs []*schema.Message) map[string]int {
	i := lastToolCallMsgAt(msgs)
	if i < 0 {
		return nil
	}
	order := make(map[string]int, len(msgs[i].ToolCalls))
	for k, tc := range msgs[i].ToolCalls {
		order[tc.ID] = k
	}
	return order
}

// toolBatchSlot 泵侧插入位（members = 一条上下文消息里各段所属的调用 id）。
// 就绪 = **轮内序列的当前批 ∪ members** 的工具消息都到齐；插入位 = 其中最后
// 一个之后。并集的两半各挡一种错位（都是泵落后于图的形态——注入发生在图侧，
// 这里才对账）：
//   - 当前批（末条带 tool_calls 的 assistant 消息之后的全部调用）：上下文
//     消息若落在同批两条工具结果之间，下一次回传时后面的工具结果被
//     sanitizeHistory 当孤儿剥掉（它以 user 消息为界）；「一批里只有部分调用
//     回喂 + 泵滞后」时只等 members 恰好会排进批中间。
//   - members：图已经跑到第 k+1 步、泵才消费到第 k 步时，当前批还是第 k 步
//     （已完整）——只等当前批会把第 k+1 步的记录误判成就绪、插到第 k 步后面。
//
// 没有当前批（续流后的新 acc：已完成调用的工具消息在历史里，不在本 acc）
// 只等 members。只认当前批 assistant 之后的工具消息——调用 id 跨消息可能
// 撞名。没有调用 id 可对账的排尾。
func (a *runAccum) toolBatchSlot(members []string) (int, bool) {
	need, from := members, 0
	if i := lastToolCallMsgAt(a.msgs); i >= 0 {
		need = make([]string, 0, len(a.msgs[i].ToolCalls)+len(members))
		for _, tc := range a.msgs[i].ToolCalls {
			need = append(need, tc.ID)
		}
		need = append(need, members...)
		from = i + 1
	}
	if len(need) == 0 {
		return len(a.msgs), true
	}
	want := make(map[string]bool, len(need))
	for _, id := range need {
		want[id] = true
	}
	last := -1
	for i := from; i < len(a.msgs); i++ {
		if m := a.msgs[i]; m != nil && m.Role == schema.Tool && want[m.ToolCallID] {
			delete(want, m.ToolCallID)
			last = i
		}
	}
	if len(want) > 0 {
		return 0, false
	}
	return last + 1, true
}

// toolHookContextMiddleware 主面 handler 链末位的注入点（每次模型调用前触发
// 一次；eino 的重试 / 降级在模型端点内侧，不会重入）。
type toolHookContextMiddleware struct {
	adk.TypedBaseChatModelAgentMiddleware[*schema.Message]
}

// BeforeModelRewriteState 取走缓冲 → 合成一条 user 消息 → copy-on-write 追加到
// state.Messages 尾部（= 这批工具结果之后）。
func (m *toolHookContextMiddleware) BeforeModelRewriteState(
	ctx context.Context, state *adk.TypedChatModelAgentState[*schema.Message], mc *adk.ModelContext,
) (context.Context, *adk.TypedChatModelAgentState[*schema.Message], error) {
	b := toolHookContextsFrom(ctx)
	if b == nil || ctx.Err() != nil {
		return ctx, state, nil // 没开 / 运行已取消：没有后续模型调用就不注入、不入史
	}
	msg := b.take(state.Messages)
	if msg == nil {
		return ctx, state, nil
	}
	next := *state
	next.Messages = append(append([]*schema.Message(nil), state.Messages...), msg)
	return ctx, &next, nil
}

// hookContextFeed 一次钩子回调期间的回喂口（ToolHookCall.AddContext 的实现）。
// 回调返回即 close——之后调用 no-op：钩子自己起的 goroutine 晚到不污染后续
// 模型调用。open 的读写加锁：晚到的调用来自别的 goroutine。
type hookContextFeed struct {
	mu     sync.Mutex
	open   bool
	buf    *toolHookContexts
	callID string
}

// add 回喂一段文本；空 / 全空白忽略。
func (f *hookContextFeed) add(text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.open || strings.TrimSpace(text) == "" {
		return
	}
	f.buf.add(f.callID, text)
}

// close 回喂口失效（nil = 本来就没开）。
func (f *hookContextFeed) close() {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.open = false
	f.mu.Unlock()
}
