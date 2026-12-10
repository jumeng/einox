// Package engine 内文件：订阅式工具钩子（ToolHooks）。与 ToolWrap 的分工——
// ToolWrap 管包装改写（有状态包装、结果改写），本缝管零样板订阅：审计观察
// 与策略拦截不必再写包装类型。
package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"time"

	"github.com/cloudwego/eino/compose"

	"github.com/jumeng/einox/contract"
)

// ToolHooks 订阅式工具钩子（审计/准入零样板订阅口）。挂 wrapFace 最外层
// （包装序 hitl → ToolWrap → Hooks → einoext）：Pre 先于审批决策触发（一次
// 调用只触发一次——挂起续流的重放不重跑，见 hookedTool.Invoke）、Post
// 收工具原始返回（reduction 外真值）与耗时——审批拒绝的调用也过钩子（Pre
// 触发 ≠ 实际执行，Post 以拒绝信封为结果——审计完整）。主面与子代理面同挂
// （wrapFace 共用）——子代理面（spawn/拓扑）的调用记在**父会话名下**
// （Sess = 父身份，会话粒度审计；子面调用与主面调用在钩子层不可区分）；
// spawn 派发本体不经钩子（同 ToolWrap 纪律）。
// 失败语义（只能收紧不能放宽——与 ToolWrap 同纪律）：
//   - Pre 返回 error：拒绝执行，{"ok":false,"error":"pre-hook: …"} 信封回喂
//     模型自纠（Go error 不上抛——轮不终止）；Post 以拒绝信封为结果补发；
//   - Pre panic：recover 转拒绝（fail-closed——钩子崩了不放行）；
//   - Post panic：recover 记日志（观察不破坏运行）。
//
// 上下文回喂（ToolHookCall.AddContext）：Pre / Post 的回调里都能把一段文本
// 交给引擎，本轮下一次模型调用前作为一条 user 消息注入（这批工具结果之后）
// ——只开给主面，机制见 toolhookctx.go。
//
// 双回调全 nil 的空结构 = 原样放行零变化。
type ToolHooks struct {
	Pre  func(c ToolHookCall) error
	Post func(c ToolHookCall, r ToolHookResult)
}

// ToolHookCall 单次工具调用钩子载荷（Args = Invoke 实参原文）。
type ToolHookCall struct {
	Sess SessionBrief // 含 ParentSID——side 面可区分
	Name string
	Args json.RawMessage
	// CallID 本次调用的 tool call id——与 EvToolCall / EvToolResult 的
	// call_id 是同一个键，同一次调用在钩子与事件上靠它对得上。对位上游：四个
	// 工具事件 stdin 的 toolCallId / tool_use_id（值 = 模型返回的 tool call id
	// 原样透传）。
	// 来源 = eino 工具节点：挂起续流的重放、重启后的 checkpoint 重放都是同
	// 一次调用、同一个 id（见 hookedTool.Invoke）。
	// 唯一性不由钩子面保证——跨消息、跨面（主面与子代理面同挂，Sess 都是父
	// 身份）可能撞名，拿它做键要连 Sess。
	// 空 = 没有调用 id 可取：不经工具节点（手工直接 Invoke、测试夹具），或
	// 模型本身给了空调用 id。
	CallID string
	// AddContext 把一段附加上下文交给引擎：Pre / Post 的回调里都能调，多次
	// 调用按次序收；空 / 全空白忽略。本轮下一次模型调用前作为一条 user 消息
	// 注入（这批工具结果之后），经轮内消息序列入会话历史——史序 = 模型所见。
	// 对位上游：工具 Hook 的 additionalContext 不进 tool result，作为这批 tool
	// result 之后的 tool_hook_context 附件、随历史持久化且位置不变
	// （hooks-runtime-contract.md:205-211）。文本原样——前缀、包裹、上限、
	// 落盘归应用。
	// nil = 不回喂：子代理面的调用、拓扑装配、不经引擎运行的手工 Invoke。
	// 回调返回之后再调 = no-op（晚到的回喂不污染后续模型调用）。
	AddContext func(text string)
}

// ToolHookResult 工具结果观察载荷（Result 信封语义同 contract.Tool：
// ok:false = 业务失败；Err 非 nil = 框架级失败）。Result 为工具原始返回
// （reduction 截断/外置之前的真值——审计口径）。
type ToolHookResult struct {
	Result json.RawMessage
	Err    error
	Dur    time.Duration
}

// hookFace 钩子包装（nil Hooks 或双 nil 回调 = 原样返回零变化；包装随每次
// assemble 重建——与 ToolWrap 同生命周期契约）。mainFace = 主面：工具钩子
// 上下文的回喂口只开给主面（子代理面不回喂——上游子代理内不跑钩子）——
// wrapFace 显式传参，不借它的 review 位（那是 auto 评审门的判定）。缓冲从
// ctx 取（随运行 ctx 携带，不挂在装配上）：主面但 ctx 里没有缓冲（拓扑装配）
// 同样不开。
func (m *Manager) hookFace(ctx context.Context, ts []contract.Tool, sess SessionBrief, mainFace bool) []contract.Tool {
	h := m.Opt.Hooks
	if !m.toolHooksOn() {
		return ts
	}
	var buf *toolHookContexts
	if mainFace {
		buf = toolHookContextsFrom(ctx)
	}
	out := make([]contract.Tool, len(ts))
	for i, t := range ts {
		out[i] = &hookedTool{Tool: t, hooks: h, sess: sess, name: t.Info().Name, ctxBuf: buf}
	}
	return out
}

// toolHooksOn 工具钩子面是否在场（hookFace 的放行判定；工具钩子上下文回喂
// 的装配判定同源——两处不漂移）。
func (m *Manager) toolHooksOn() bool {
	h := m.Opt.Hooks
	return h != nil && (h.Pre != nil || h.Post != nil)
}

// toolHookContextOn 工具钩子上下文回喂是否生效：钩子面在场，且非拓扑装配。
// 拓扑是未用面，本缝不挂、不回喂——buildTopology 复用主配置的 handler
// （supervisor 直接 NewChatModelAgent(agConf)、deep 经 Handlers 字段），要
// 开给拓扑主 agent 只差放开这里并补拓扑面的测试（设计件 §五）。
func (m *Manager) toolHookContextOn() bool {
	return m.toolHooksOn() && m.Opt.Topology == nil
}

// hookedTool 钩子包装实例（Info 透传——名字是审批名单/子代理白名单的寻址键）。
type hookedTool struct {
	contract.Tool
	hooks  *ToolHooks
	sess   SessionBrief
	name   string
	ctxBuf *toolHookContexts // 回喂的落点；nil = 不回喂（子代理面 / 拓扑装配 / 手工 Invoke）
}

func (h *hookedTool) Invoke(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	// 调用 id 就地取自 ctx：工具节点调工具前已把它写进去（eino
	// compose.GetToolCallID），适配层一路原样传到最内层；续流时注回恢复态的
	// ctx 是原 ctx 的派生（einoext/adapt.go），值链不断——挂起前与重放拿到
	// 同一个 id。Pre 拒绝时补发的 Post 用的是同一个 c，也带得到。
	c := ToolHookCall{Sess: h.sess, Name: h.name, Args: args, CallID: compose.GetToolCallID(ctx)}
	// 恢复流（本次调用是挂起后的重放）不跑 Pre——不变量：一次工具调用、Pre 只
	// 跑一次。基座的挂起续流靠引擎重放工具节点：审批、提问等任何
	// contract.Suspend 都转中断，Resume 时本调用带着恢复态从头再过一遍包装链
	// （恢复态经 ctx 注回，见 contract.ResumeStateOf）。重放前 Pre 已在挂起之前
	// 跑过，不跳即同一调用重复触发——用户 PreToolUse 对同一调用看到两次，按
	// 调用计数的钩子（配额/审计）重复记账。对位上游 call-runner：PreToolUse →
	// 审批（同一调用内等答复）→ handler，Pre 不重跑。
	// 不判挂起种类：恢复态的具体类型归发起方（hitl 的 approvalState 等），
	// engine 不该认识；不变量属于钩子面本身，对任何会挂起的工具成立。
	// 不新增放宽分支：挂起前那次 Pre 的拒绝照常拦下调用（走不到挂起）。代价
	// 是挂起期间变严的策略不在重放时重算（与上游「Pre 以调用时刻为准」同律）
	// ——要「重放时刻重算」的门禁走 ToolWrap，那是它的时间语义（见
	// TestToolWrapDenyAtReplayTime）。另：判定的是「重放」不是「Pre 跑过」，
	// 挂起时未装 Hooks、续流时才装的存量调用 Pre 一次都不跑。
	if _, resumed := contract.ResumeStateOf(ctx); !resumed && h.hooks.Pre != nil {
		// 回喂口只在本次回调期间有效。Pre 拒绝时补发的那次 Post 另起一个口
		// （载荷还是同一个 c）——Pre 与 Post 的上下文都收得上，对位上游「Pre
		// 拒绝路径也带 Pre context」。
		feed := h.armContext(&c)
		err := safePreHook(h.hooks.Pre, c)
		feed.close()
		if err != nil {
			res := denyEnvelope(err)
			h.firePost(c, ToolHookResult{Result: res})
			return res, nil
		}
	}
	start := time.Now()
	res, err := h.Tool.Invoke(ctx, args)
	h.firePost(c, ToolHookResult{Result: res, Err: err, Dur: time.Since(start)})
	return res, err
}

// firePost Post 触发（panic 记日志不破坏运行）。
func (h *hookedTool) firePost(c ToolHookCall, r ToolHookResult) {
	if h.hooks.Post == nil {
		return
	}
	feed := h.armContext(&c)
	defer feed.close() // 回调返回（含 panic 被 recover）之后回喂口失效
	defer func() {
		if rec := recover(); rec != nil {
			log.Printf("engine: PostToolCall 钩子 panic（已忽略）：%v", rec)
		}
	}()
	h.hooks.Post(c, r)
}

// armContext 给本次钩子触发的载荷装上回喂口（不回喂的面 = nil 口）；口由
// 触发点在回调返回后 close。
func (h *hookedTool) armContext(c *ToolHookCall) *hookContextFeed {
	c.AddContext = nil
	if h.ctxBuf == nil {
		return nil
	}
	f := &hookContextFeed{open: true, buf: h.ctxBuf, callID: c.CallID}
	c.AddContext = f.add
	return f
}

// safePreHook Pre 触发（panic 收敛为拒绝——fail-closed）。
func safePreHook(pre func(ToolHookCall) error, c ToolHookCall) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("钩子 panic：%v", rec)
		}
	}()
	return pre(c)
}

// denyEnvelope 拒绝信封（回喂模型自纠——与 hitl 拒绝信封同形态）。经
// json.Marshal 构造：钩子错误文案是应用任意字符串，Sprintf 直拼遇引号/
// 换行即产非法 JSON。
func denyEnvelope(err error) json.RawMessage {
	type env struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	b, mErr := json.Marshal(env{OK: false, Error: "pre-hook: " + err.Error() + "——订阅钩子策略拦截，请调整方案或向用户确认"})
	if mErr != nil {
		return json.RawMessage(`{"ok":false,"error":"pre-hook: 拒绝信封构造失败"}`)
	}
	return b
}
