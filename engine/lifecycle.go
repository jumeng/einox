package engine

// 生命周期钩子（LifecycleHooks，设计件 findings/2026-12-07-lifecycle-hooks-
// design.md）：会话启动 / 用户输入 / 审批请求 / 执行体收尾四个触点的装配缝，
// 承载 ZCode hooks 七事件中的四个非工具事件（SessionStart /
// UserPromptSubmit / PermissionRequest / Stop——机制在此，执行器与策略归
// 应用）。PreToolUse / PostToolUse 复用 Options.Hooks（toolhooks.go）。
//
// 纪律：
//   - nil = 零行为变化（四回调各自可 nil；全 nil 的空结构同零变化）；
//   - 只能收紧不能放宽：OnUserPromptSubmit 可阻断、OnTurnEnd 可续行，
//     OnPermissionRequest 只观察（不可否决、不可改卡、不可应答）；
//   - 钩子 panic / 错误由引擎兜底不拖垮——拦不拦只经回调返回值表达，panic
//     的缺省取 fail-closed（OnUserPromptSubmit panic = 阻断，与 PreToolUse
//     钩子 panic 转拒绝同纪律；其余触点 panic = 无效果）；
//   - 生命周期只挂在轮执行体（Run / Resume）上：spawn / 拓扑子代理在 adk
//     内运行，不产生生命周期事件。

import (
	"context"
	"encoding/json"
	"log"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/session"
)

// SessionStart 来源（SessionStartEvent.Source）。
const (
	SessionStartStartup = "startup" // 本会话对象的首个 Run，此前无历史
	SessionStartResume  = "resume"  // 本会话对象的首个 Run，已有历史（进程重启后重开 / Reattach / 分叉体）
	SessionStartCompact = "compact" // 每次压缩之后
)

// TurnEnd 收束原因（TurnEndEvent.Reason）。
const (
	TurnEndNatural     = "natural"     // 自然收束（含被 UserPromptSubmit 阻断的轮）
	TurnEndInterrupted = "interrupted" // FlushQueue 打断（立即处理排队消息）
	TurnEndStopped     = "stopped"     // 其余取消：停止按钮 / 断连 / 停机 Drain / 渠道 Cancel
	TurnEndError       = "error"       // 模型错误 / 轮次耗尽 / 超窗恢复失败 / 质量门耗尽 / 装配失败
)

// MaxStopContinuations 一个人类轮内 Stop 钩子可续行的次数上限（上游
// MAX_STOP_HOOK_CONTINUATIONS 同值——续行轮自己收束时钩子再要求续行，累计
// 达上限即停）。
const MaxStopContinuations = 3

// promptBlockedDefault Prevent 未给理由时的缺省文案（上游同款）。
const promptBlockedDefault = "Prompt blocked by UserPromptSubmit hook."

// hookContinuationKind Stop 续行轮的排队条目 Kind（与 "notify" / "goal"
// 同通道：系统注入非人类输入——notify_queued / notify_injected 载荷可辨）。
const hookContinuationKind = "hook"

// hookCtxExtra 历史消息 Extra 的钩子上下文标记（值为事件名；平铺 string——
// gob 安全，与 speakerExtraID 同纪律）。带标记的消息同时带 sysExtraSource
// （系统注入非人类输入——C5 评审权威分类把它当归 fact，不当人类指令）。
const hookCtxExtra = "einox.hook.ctx"

const (
	hookEventSessionStart     = "SessionStart"
	hookEventUserPromptSubmit = "UserPromptSubmit"
)

// LifecycleHooksConfig 生命周期钩子装配（Options.LifecycleHooks；nil = 零变化）。
type LifecycleHooksConfig struct {
	// OnSessionStart 会话启动上下文：本会话对象的首个 Run（Source =
	// startup / resume）与每次压缩之后（Source = compact）触发；不可阻断。
	// 返回的 Context 原样作为一条 user 消息入会话历史（不 Record 事件），
	// 此后每轮重放可见；与可见范围内最近一份逐字相同时不重复追加。
	OnSessionStart func(ctx context.Context, ev SessionStartEvent) SessionStartResult
	// OnUserPromptSubmit 模型调用前触发，仅人类输入轮（系统注入轮——
	// goal / notify / 钩子续行——不触发）。Prevent = 本轮不发起模型请求，
	// 以 Reason 为本轮回复直接收束；AdditionalContext 追加在本轮用户
	// 消息之后入史。
	OnUserPromptSubmit func(ctx context.Context, ev UserPromptSubmitEvent) UserPromptSubmitResult
	// OnPermissionRequest 审批卡发出前的观察点（只看：不可否决、不可改卡）。
	OnPermissionRequest func(ev PermissionRequestEvent)
	// OnTurnEnd 每个执行体收尾都触发（Reason 见常量；挂起 / 会话删除 /
	// 挂起超时不触发）。仅 Reason == natural 时 Continue 生效：Context 非
	// 空且本人类轮续行未达 MaxStopContinuations → 注入续行轮。
	OnTurnEnd func(ctx context.Context, ev TurnEndEvent) TurnEndResult
}

// SessionStartEvent / SessionStartResult 会话启动触点载荷。
type SessionStartEvent struct {
	Sess   SessionBrief
	Source string // startup | resume | compact
}

// SessionStartResult 要注入的上下文（空 = 不注入；引擎不加框不改写）。
type SessionStartResult struct{ Context string }

// UserPromptSubmitEvent 用户输入触点载荷（Prompt = 本轮输入全文）。
type UserPromptSubmitEvent struct {
	Sess   SessionBrief
	Prompt string
}

// UserPromptSubmitResult 阻断判定 + 附加上下文。
type UserPromptSubmitResult struct {
	Prevent           bool
	Reason            string // Prevent 的理由（空 = 缺省文案）；作为本轮回复呈现
	AdditionalContext string // 非空 = 追加在本轮用户消息之后
}

// PermissionRequestEvent 审批请求观察载荷（Req = 完整聚合卡；Args = 逐项入参
// 原文，只走观察点、不进事件载荷）。
type PermissionRequestEvent struct {
	Sess SessionBrief
	Req  contract.ApprovalReq
	// Args 与 Req.Items **同序同长**：第 i 项是发起 Items[i] 这次审批的工具
	// 调用带入的入参原文（模型给的实参逐字；与 Pre 钩子 ToolHookCall.Args
	// 是同一份——都取自工具节点给本次调用的实参）。
	// 为什么挂在观察点而不放进 ApprovalItem：Req 是事件载荷（入会话事件流、
	// 转发前端），事件面只出 plan[].summary 摘要，原文不该上事件流；需要原文
	// 的是钩子——上游 PermissionRequest 钩子的 stdin 必带 toolInput
	// （hook-flow.ts:74 `toolInput: input`；hooks-runtime-contract.md:141），
	// 这里就是它的数据源。放进 ApprovalItem 等于让原文入事件流并重录金样。
	// 空 = 该调用没带入参（空串）；Items 为空时 Args 也为空。
	// 是副本：回调改它影响不到续流（续流用的是 hitl 保存态里的那一份）与
	// 事件；观察点仍只观察（不可否决、不可改卡、不可应答）。
	Args []json.RawMessage
}

// TurnEndEvent 执行体收尾载荷。
type TurnEndEvent struct {
	Sess SessionBrief
	// Reason 收束原因：natural | interrupted | stopped | error。
	Reason string
	// Response 本次执行体收束的 assistant 文本（Stop hook 的 response；
	// 阻断轮 = 阻断理由）。
	Response string
	// ToolCalls 本次执行体内的工具结果条数（挂起续流的轮只计末段）。
	ToolCalls int
	// Error error 收束的末次错误卡文案（其余原因为空）。
	Error string
	// PromptBlocked 本轮被 UserPromptSubmit 阻断（未发起模型请求——上游
	// 该路径不跑 Stop hook，应用据此跳过）。
	PromptBlocked bool
	// Continuations 本次收束之前本人类轮已被续行的次数（> 0 = 上游
	// stop_hook_active）。
	Continuations int
}

// TurnEndResult 续行决策（Continue 须带 Context；仅 natural 收束生效）。
type TurnEndResult struct {
	Continue bool
	Context  string
}

// safeHook 回调调用 + panic 兜底（收敛为日志，不向调用方传错误；ok =
// 回调正常返回——panic 时结果保持零值，由调用点按触点语义处置）。
func safeHook(what string, fn func()) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("engine: %s 钩子 panic（已兜底，不拖垮引擎）：%v", what, r)
			ok = false
		}
	}()
	fn()
	return true
}

// hookContextMessage 钩子上下文的消息形态（user 角色 + 事件标记 + 系统注入
// 标记）。
func hookContextMessage(event, text string) *schema.Message {
	msg := schema.UserMessage(text)
	// sysExtraSource 的值只须非空（消费方只判键在场）——同用 "hook" 标明来源
	msg.Extra = map[string]any{hookCtxExtra: event, sysExtraSource: hookContinuationKind}
	return msg
}

// lastHookContext 可见范围内最近一条该事件的钩子上下文（无 = 空串）。
func lastHookContext(msgs []*schema.Message, event string) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i] == nil {
			continue
		}
		if v, ok := msgs[i].Extra[hookCtxExtra].(string); ok && v == event {
			return msgs[i].Content
		}
	}
	return ""
}

// sessionStartAtRun Run 入口的 SessionStart（本会话对象一次）。visible =
// 本轮模型输入的历史段（T8 整形后——水位以下已被摘要吞掉，不算可见）；
// 有新上下文时入史并追加在返回切片末尾（= 本轮用户消息之前），其余原样
// 返回。nil 钩子 / 已触发 / 无结果 / 运行已取消 = 原样返回。触发标记在
// 回调返回后置：回调 panic 也算已触发（坏钩子不至于每轮重跑）；运行在
// 回调期间被取消则不置——上下文没到过模型，下一轮重触发。
func (m *Manager) sessionStartAtRun(ctx context.Context, s *session.Session, visible []*schema.Message) []*schema.Message {
	h := m.Opt.LifecycleHooks
	if h == nil || h.OnSessionStart == nil || s.HookSessionStartFired() {
		return visible
	}
	source := SessionStartResume
	if s.HistoryLen() == 0 {
		source = SessionStartStartup
	}
	var res SessionStartResult
	fired := safeHook("OnSessionStart", func() {
		res = h.OnSessionStart(ctx, SessionStartEvent{Sess: m.briefOf(s), Source: source})
	})
	if !fired {
		s.MarkHookSessionStartFired()
		return visible
	}
	if ctx.Err() != nil {
		return visible
	}
	s.MarkHookSessionStartFired()
	if res.Context == "" || lastHookContext(visible, hookEventSessionStart) == res.Context {
		return visible // 无结果 / 与最近一份逐字相同：不重复累积
	}
	msg := hookContextMessage(hookEventSessionStart, res.Context)
	s.AppendHistory(msg)
	return append(visible, msg)
}

// sessionStartAfterCompact 压缩后的 SessionStart（每次压缩都触发）。state =
// 压缩后的模型输入视图：有新上下文时 copy-on-write 追加在末尾（本轮后续
// 模型调用可见），并追加进会话历史（跨 Run 保真——调用点在 T8 水位取定
// 之后，下一 Run 重放为「信封 + 钩子上下文 + 本轮消息」）。
func (m *Manager) sessionStartAfterCompact(ctx context.Context, s *session.Session,
	state *adk.TypedChatModelAgentState[*schema.Message]) *adk.TypedChatModelAgentState[*schema.Message] {
	h := m.Opt.LifecycleHooks
	if h == nil || h.OnSessionStart == nil {
		return state
	}
	var res SessionStartResult
	if !safeHook("OnSessionStart", func() {
		res = h.OnSessionStart(ctx, SessionStartEvent{Sess: m.briefOf(s), Source: SessionStartCompact})
	}) || res.Context == "" || ctx.Err() != nil {
		return state
	}
	if lastHookContext(state.Messages, hookEventSessionStart) == res.Context {
		return state
	}
	msg := hookContextMessage(hookEventSessionStart, res.Context)
	s.AppendHistory(msg)
	next := *state
	next.Messages = append(append([]*schema.Message(nil), state.Messages...), msg)
	return &next
}

// promptSubmitOutcome UserPromptSubmit 触点的处置结果。
type promptSubmitOutcome struct {
	msgs    []*schema.Message // 定稿后的本轮用户消息（附加上下文已追加）
	blocked bool
	reason  string // blocked 时的理由（已填缺省文案）
}

// userPromptSubmit 模型调用前的 UserPromptSubmit（仅人类输入轮；nil 钩子 /
// 系统轮 = 原样放行）。回调 panic = 阻断（fail-closed）；运行在回调期间
// 被取消则忽略返回值——用户停止压过钩子，交既有取消收束路径。
func (m *Manager) userPromptSubmit(ctx context.Context, s *session.Session, humanInput bool,
	userMsgs []*schema.Message) promptSubmitOutcome {
	out := promptSubmitOutcome{msgs: userMsgs}
	h := m.Opt.LifecycleHooks
	if h == nil || h.OnUserPromptSubmit == nil || !humanInput {
		return out
	}
	ev := UserPromptSubmitEvent{Sess: m.briefOf(s), Prompt: s.TurnUserMsgOf()}
	var res UserPromptSubmitResult
	if !safeHook("OnUserPromptSubmit", func() { res = h.OnUserPromptSubmit(ctx, ev) }) {
		res = UserPromptSubmitResult{Prevent: true, Reason: "UserPromptSubmit 钩子 panic（已按 fail-closed 阻断本轮）"}
	}
	if ctx.Err() != nil {
		return out
	}
	if res.AdditionalContext != "" {
		out.msgs = append(append([]*schema.Message(nil), userMsgs...), hookContextMessage(hookEventUserPromptSubmit, res.AdditionalContext))
	}
	if res.Prevent {
		out.blocked = true
		out.reason = res.Reason
		if out.reason == "" {
			out.reason = promptBlockedDefault
		}
	}
	return out
}

// promptBlockedNote 阻断轮的历史注记（user 角色系统注记——appendInterruptMarker
// 同款形态：模型下轮知晓那条消息未被执行；不用 assistant 消息是为了不消费
// 「首轮」标记，标题仍留给首个真模型轮）。
func promptBlockedNote(reason string) string {
	return "（系统注记）上一条用户消息已被 UserPromptSubmit 钩子阻断，本轮未执行：" + reason +
		"。不要回应或执行那条消息；按用户此后的指示继续。"
}

// permissionRequest 审批卡发出前的观察点（nil 钩子 = 零调用）。
func (m *Manager) permissionRequest(s *session.Session, req contract.ApprovalReq, args []json.RawMessage) {
	h := m.Opt.LifecycleHooks
	if h == nil || h.OnPermissionRequest == nil {
		return
	}
	ev := PermissionRequestEvent{Sess: m.briefOf(s), Req: req, Args: args}
	safeHook("OnPermissionRequest", func() { h.OnPermissionRequest(ev) })
}

// turnEnd 执行体收尾触点（每个执行体收尾都调用——收束后、终态可观测之后；
// 会话已删除 / nil 钩子 = 零调用）。返回 true = 已就续行作出安排（起了
// 续行轮或上下文已入队），调用方据此跳过 goalDrive（Stop 钩子先于 goal
// 续行，两者不同时起轮）。
func (m *Manager) turnEnd(ctx context.Context, s *session.Session, acc *runAccum, reason string) bool {
	h := m.Opt.LifecycleHooks
	if h == nil || h.OnTurnEnd == nil || s.Stopped() {
		return false
	}
	ev := TurnEndEvent{Sess: m.briefOf(s), Reason: reason, Continuations: s.HookContinuations()}
	if acc != nil {
		ev.Response, ev.ToolCalls, ev.PromptBlocked = turnResponseOf(acc), turnToolCallsOf(acc), acc.blocked
	}
	if reason == TurnEndError {
		ev.Error = lastErrorOf(s)
	}
	var res TurnEndResult
	if !safeHook("OnTurnEnd", func() { res = h.OnTurnEnd(ctx, ev) }) || ctx.Err() != nil {
		return false // panic 不续行；回调期间被取消（用户停止）不续行
	}
	if reason != TurnEndNatural || ev.PromptBlocked || !res.Continue || res.Context == "" ||
		ev.Continuations >= MaxStopContinuations {
		return false
	}
	s.SpendHookContinuation()
	began, q := s.ContinueOrNotifyKind(res.Context, true, hookContinuationKind)
	s.Record(contract.EvNotifyQueued, contract.SteerEvent{ID: q.ID, Text: q.Text, Kind: hookContinuationKind})
	if began {
		s.SetTurnActor(nil)                                  // 系统续行轮：清陈旧说话人（goalDrive 同律）
		go m.Run(context.Background(), s, "", nil, noopEmit) // 续行上下文经队列注入（输入路径唯一）
	}
	return true
}

// turnEndReason settleTurn 的终态 → 收束原因（挂起与静默收线在 settleTurn
// 入口已早退，此处只会是 ended / error；interrupted / stopped 在
// interruptUnlessStopped 就地触发）。
func turnEndReason(endState string) string {
	if endState == session.StateEnded {
		return TurnEndNatural
	}
	return TurnEndError
}

// turnResponseOf 本次执行体收束的 assistant 文本（末条带文本的 assistant
// 消息；无 = 整段聚合——阻断轮只有聚合文本）。
func turnResponseOf(acc *runAccum) string {
	for i := len(acc.msgs) - 1; i >= 0; i-- {
		if acc.msgs[i].Role == schema.Assistant && acc.msgs[i].Content != "" {
			return acc.msgs[i].Content
		}
	}
	return acc.text
}

// turnToolCallsOf 本次执行体内的工具结果条数。
func turnToolCallsOf(acc *runAccum) int {
	n := 0
	for _, msg := range acc.msgs {
		if msg.Role == schema.Tool {
			n++
		}
	}
	return n
}

// lastErrorOf 事件流里最近一条错误卡的文案（无 = 空）。
func lastErrorOf(s *session.Session) string {
	evs := s.SnapshotEvents()
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Event != contract.EvError {
			continue
		}
		if eo, ok := session.EventAs[contract.ErrorOut](evs[i]); ok {
			return eo.Message
		}
		return ""
	}
	return ""
}

// compactHookWrap 压缩后 SessionStart 的注入包装：内层（摘要中间件 + 清窗
// 兜底）发生压缩时置位 *compacted，本层在 BeforeModelRewriteState 返回前
// 消费标志并注入上下文。
type compactHookWrap struct {
	*adk.TypedBaseChatModelAgentMiddleware[*schema.Message]
	inner     adk.ChatModelAgentMiddleware
	m         *Manager
	s         *session.Session
	compacted *bool
}

func (w *compactHookWrap) BeforeModelRewriteState(
	ctx context.Context, state *adk.TypedChatModelAgentState[*schema.Message], mc *adk.TypedModelContext[*schema.Message],
) (context.Context, *adk.TypedChatModelAgentState[*schema.Message], error) {
	nctx, nstate, err := w.inner.BeforeModelRewriteState(ctx, state, mc)
	if err != nil || !*w.compacted {
		return nctx, nstate, err
	}
	*w.compacted = false
	return nctx, w.m.sessionStartAfterCompact(ctx, w.s, nstate), nil
}
