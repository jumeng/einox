package contract

import "time"

// 事件族（名称常量）：事件流是会话记录与前端渲染的真源——text_delta /
// thinking_delta / tool_call / tool_result / approval_request /
// approval_decision / approval_timeout / ask_user_request / ask_decision /
// ask_timeout / ask_ignored / plan_request / plan_decision / plan_timeout /
// todo_update / steer_queued / steer_updated / steer_removed / steer_injected /
// steer_reordered / notify_queued / notify_injected / user_message /
// participant_update / usage / session_end / error / interrupted /
// harness_note / subagent / model_change / transport_retry。
// 传输无关：应用层订阅 Session 事件后映射到自己的管线（SSE 编码归应用）。
const (
	EvTextDelta          = "text_delta"
	EvThinkingDelta      = "thinking_delta"
	EvToolCall           = "tool_call"
	EvToolResult         = "tool_result"
	EvApprovalRequest    = "approval_request"
	EvApprovalDecision   = "approval_decision"
	EvApprovalTimeout    = "approval_timeout"
	EvAskRequest         = "ask_user_request"
	EvAskDecision        = "ask_decision"
	EvAskTimeout         = "ask_timeout"
	EvAskIgnored         = "ask_ignored"
	EvPlanRequest        = "plan_request"
	EvPlanDecision       = "plan_decision"
	EvPlanTimeout        = "plan_timeout"
	EvTodoUpdate         = "todo_update"
	EvSteerQueued        = "steer_queued"
	EvSteerUpdated       = "steer_updated"
	EvSteerRemoved       = "steer_removed"
	EvSteerInjected      = "steer_injected"
	EvSteerReordered     = "steer_reordered"
	EvNotifyQueued       = "notify_queued"
	EvNotifyInjected     = "notify_injected"
	EvUserMessage        = "user_message"
	EvParticipantUpdate  = "participant_update"
	EvUsage              = "usage"
	EvSessionEnd         = "session_end"
	EvError              = "error"
	EvInterrupted        = "interrupted"
	EvHarnessNote        = "harness_note"
	EvSubAgent           = "subagent"
	EvModelChange        = "model_change"
	EvInstructionChange  = "instruction_change"
	EvImageOffload       = "image_offload"
	EvTransportRetry     = "transport_retry"
	EvGoalChange         = "goal_change"
	EvSubagentSpawned    = "subagent_spawned"
	EvSubagentStopped    = "subagent_stopped"
	EvTurnBackup         = "turn_backup"
	EvTurnBackupReverted = "turn_backup_reverted"
)

// Event 已发事件（回放/订阅的统一载体；Data 为下方载荷类型之一或 map）。
type Event struct {
	ID    int    `json:"id"`
	Event string `json:"event"`
	Data  any    `json:"data"`
	Ts    int64  `json:"ts,omitempty"` // 记录时刻墙钟毫秒（UI-B1：历史回放的时长计算源；旧数据零值=前端降级不显示）
}

// ModelChange 会话内模型切换注记（UI-B5：居中分隔条数据源——界面注记即数据，
// 回放/live 一致）。语义（2026-09-03 定调）：选择器切换只记录不落事件；下一次
// 模型调用时本次与上次实际调用不同才落（effort 变更不发）。ZCode 对位 =
// timeline part（model_change）。
type ModelChange struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// InstructionChange 有效系统提示词变更（N1：回放重建「模型实际看到什么」的
// 真源——Text = 变更后完整 Instruction；首调也记录〔基线〕，此后仅变更落）。
// position-0 重建口径：普通模型 = 最后一条本事件 Text；InHistorySystem 能力
// 模型 = 首条 Text 为锚、历史内追加的最新 system 消息生效。
type InstructionChange struct {
	Text string `json:"text"`
}

// ImageOffloadItem 一次图片省略决策的单个图片 occurrence（ID = 引用铸造的
// occurrence 标识〔llm.MintAttRef 的 #o= 片段〕；Path = 仓库路径——恢复通道：
// 模型可再读产生全新 occurrence，预算内即保留）。
type ImageOffloadItem struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

// ImageOffload 图片预算省略决策（C3：durable「选择集」——vision 驱逐发生时
// 落流。已提交的省略跨请求粘滞：同 occurrence 后续请求恒占位（前缀稳定），
// 不因换模型/预算变大自动回看；恢复走重读新 occurrence。回放重建口径：
// Items 命中的 occurrence 在其后请求中均为占位文本）。
type ImageOffload struct {
	Items []ImageOffloadItem `json:"items"`
}

// SteerReorder 排队消息重排回执（UI-B3：拖拽排序——IDs = 重排后的完整顺序，
// 前端按此重建排队条目顺序；回放/live 一致）。
type SteerReorder struct {
	IDs []string `json:"ids"`
}

// HarnessNote harness 通知卡（H8-3：summarization 压缩 / reduction 外置——
// 统一可折叠系统卡形态，非 error 非普通消息；呈现归应用）。
type HarnessNote struct {
	Kind   string `json:"kind"`             // offload（外置）| compaction（摘要压缩）
	Title  string `json:"title"`            // 单行标题（常显）
	Detail string `json:"detail,omitempty"` // 可展开内容（路径清单/全文指引）
}

// SubAgentEvent 子代理过程事件（H8-2 全量转发档：spawn 子代理的内部事件
// 经泵翻译转发——只读流数据面，子过程不进父主流；折叠卡展开态消费）。
// SpawnID = per-invocation 实例键（W-1）：后台派生事件必带（会话域单调
// "sp1/sp2/…"，注册表分配——勿用回合内自增，跨回合后台任务会撞键）；
// 同步调用事件不带（零值 = 前端回退「归最近」启发式，回放兼容）。
// Kind 扩展 done | failed 两态（后台派生终态）：Text = 结论全文 / 失败
// errFeed 信封；killed/cancelled 位预留（v1.1 kill/wait 引入时扩第三态）。
// 终态细分走 StopReason 载荷字段（不拆 Kind 词表——软契约纯增量，dsh
// stopReason 形态对齐）；failed 附 Partial 半成品。
type SubAgentEvent struct {
	SpawnID string `json:"spawn_id,omitempty"` // 实例键（后台派生；会话域唯一）
	Agent   string `json:"agent"`              // 子代理名（spawn）
	Kind    string `json:"kind"`               // text | tool_call | tool_result | done | failed
	Text    string `json:"text,omitempty"`     // text 正文 / tool_result 摘要 / done = 结论全文（超长 spill 外置）
	Tool    string `json:"tool,omitempty"`     // 子代理调用的工具名
	Args    string `json:"args,omitempty"`     // tool_call 参数摘要
	OK      bool   `json:"ok,omitempty"`       // tool_result 成败
	// 终态细分（非终态零值）：
	StopReason string `json:"stop_reason,omitempty"` // completed | aborted | error | max_tokens
	Partial    string `json:"partial,omitempty"`     // failed 附带：终止前最后一段 assistant 输出（父模型可判补做/放弃）
}

// Delta 文本/思考增量。
type Delta struct {
	Delta string `json:"delta"`
}

// SubagentSpawned / SubagentStopped 子代理运行的生命周期事件（D12 子会话记录
// 面：记进**父**会话流——子代理子会话目录的权威回放源；只受
// SubAgents.ChildSessions 门控，与 EvSubAgent 全量转发档无关）。字段名对位
// 上游同名事件；status 用归一后的词表（上游原词 completed|failed|stopped|
// killed——completed→completed、error/max_tokens→failed、取消→cancelled）。
// lost 不落流：进程重启时仍在跑的运行没有终态事实，查询面按「已派发、无
// stopped、本进程不在册」合成。AgentID = 会话域 spawn 短键（sp<N>，重启归零
// 会撞号）；ExecutionID = 进程域前缀 + 短键——重启前后必不同，是 stopControl
// 等寻址的身份依据。ParentToolCallID = 父工具调用 id（spawn 的 tool_call 事件
// call_id——行配对键；空 = 未经工具节点调用）。
type SubagentSpawned struct {
	ChildSessionID   string `json:"child_session_id"`
	AgentID          string `json:"agent_id"`
	ExecutionID      string `json:"execution_id"`
	AgentType        string `json:"agent_type"` // spawn
	Title            string `json:"title"`      // 任务首行
	Prompt           string `json:"prompt,omitempty"`
	Background       bool   `json:"background,omitempty"`
	ParentToolCallID string `json:"parent_tool_call_id,omitempty"`
}

type SubagentStopped struct {
	ChildSessionID string `json:"child_session_id"`
	AgentID        string `json:"agent_id"`
	ExecutionID    string `json:"execution_id"`
	Status         string `json:"status"` // completed | failed | cancelled
	Error          string `json:"error,omitempty"`
	Partial        string `json:"partial,omitempty"` // failed/cancelled 附带：终止前最后一段输出摘要
}

// ToolCall 工具调用卡片。
type ToolCall struct {
	CallID     string `json:"call_id"`
	Tool       string `json:"tool"`
	ArgsDigest string `json:"args_digest"`
	Behavior   string `json:"behavior,omitempty"` // 行为面标记（ToolInfo.Behavior 快照——过程流分组数据源；空=未标记）
}

// ToolResult 工具结果收口（Digest = 语义摘要；Preview = 原始内容头，展开用）。
type ToolResult struct {
	CallID  string `json:"call_id"`
	OK      bool   `json:"ok"`
	Digest  string `json:"digest"`
	Preview string `json:"preview,omitempty"`
	Counts  string `json:"counts,omitempty"` // B4 文件变更信封 "+A -D"（写类工具结果自带；编辑卡/汇总行数据源）
	Verb    string `json:"verb,omitempty"`   // B4 信封扩展键 create|edit（新建/修改写动词——工具名判别不可分时工具方自带）
}

// PlanItem 审批卡计划清单行。
type PlanItem struct {
	Action  string `json:"action"`
	Summary string `json:"summary"`
	Count   int    `json:"count"`
}

// ApprovalItem 合并决议卡单项（H4-2：一轮并行写调用聚合为一卡 N 项，
// 逐项审阅、一次提交携带全部决议）。
type ApprovalItem struct {
	ItemID   string     `json:"item_id"` // 项标识（工具挂起时生成、随保存态回放）
	Tool     string     `json:"tool"`
	Action   string     `json:"action,omitempty"`
	Plan     []PlanItem `json:"plan"`
	PlanMode bool       `json:"plan_mode,omitempty"`
	Note     string     `json:"note,omitempty"`
	Diff     string     `json:"diff,omitempty"`
	// T6 多参与者：谁的动作（同轮同 actor——顶层镜像之外的逐项署名，
	// 合并卡逐项可独立归因）。空 = 单用户零变化。
	RequesterID   string `json:"requester_id,omitempty"`
	RequesterName string `json:"requester_name,omitempty"`
	// CallID 发起本项审批的那次工具调用的 tool call id——与 tool_call /
	// tool_result 事件的 call_id、工具钩子载荷（ToolHooks）的 CallID 是同一个
	// 键：同一次调用在审批、钩子、事件三处靠它对得上。PermissionRequest
	// 钩子 tool_use_id 的数据源（对位上游：PermissionRequest 的 stdin 带
	// toolCallId / tool_use_id = 模型返回的 tool call id）。合并卡逐项各带
	// 各的。空 = 取不到（卡不在中断上下文上，或模型给了空调用 id）；旧事件
	// 没有这个键，反序列化即为空。
	CallID string `json:"call_id,omitempty"`
}

// ApprovalReq 审批请求（事件载荷，前端审批卡数据源）。Items = 合并决议卡
// 的逐项清单（并行写调用聚合）；顶层旧字段 = 首项镜像——旧事件无 Items 时
// 前端按 N=1 单卡渲染（回放兼容），新事件两处都填。
type ApprovalReq struct {
	ApprovalID string         `json:"approval_id"`
	Tool       string         `json:"tool"`
	Action     string         `json:"action,omitempty"` // 动作名（直白话；缺省回退 tool）
	Plan       []PlanItem     `json:"plan"`
	TimeoutAt  time.Time      `json:"timeout_at"`
	PlanMode   bool           `json:"plan_mode,omitempty"` // plan 档计划卡语义（批准授权本轮全部写）
	Note       string         `json:"note,omitempty"`      // 卡面提示（如「批准后本轮后续写操作一并执行」）
	Diff       string         `json:"diff,omitempty"`      // 审批卡逐行 diff 载荷（apply_patch 补丁原文 / repo_commit git diff；超长截断）
	Items      []ApprovalItem `json:"items,omitempty"`     // 合并决议卡逐项（空 = 旧单卡形态）

	// T6 多参与者：谁的动作触发的审批（当轮说话人，回退 Owner ID——
	//「问谁」路由与审计「这条指令谁下的」的数据前提）
	RequesterID   string `json:"requester_id,omitempty"`
	RequesterName string `json:"requester_name,omitempty"`
	// T6 路由目标（Options.ApprovalRouter 裁决「问谁」；空 = 不路由——
	// 全员可见谁先点谁决议）：前端定向提示 + DecisionGuard 校验依据
	TargetID   string `json:"target_id,omitempty"`
	TargetName string `json:"target_name,omitempty"`
	// CallID 首项调用 id 的镜像（同顶层旧字段规则：旧回放 / 旧前端按 N=1
	// 单卡渲染）；合并卡逐项看 Items[*].CallID。语义见 ApprovalItem.CallID。
	CallID string `json:"call_id,omitempty"`
}

// ItemDecisionOut 合并决议卡单项决议回执（切回/回放重建逐项终态的真源）。
type ItemDecisionOut struct {
	ItemID  string `json:"item_id"`
	Approve bool   `json:"approve"`
	Reason  string `json:"reason,omitempty"`
	// T6 多参与者：谁决议的（空 = 单用户零变化——回放可答「谁批的」）
	DeciderID   string `json:"decider_id,omitempty"`
	DeciderName string `json:"decider_name,omitempty"`
}

// DecisionOut 审批决议回执（事件流是切回/回放重建审批卡终态的真源）。
// 顶层 Approve/Reason = N=1 镜像或全项一致语义；N>1 分歧态以 Items 为准。
type DecisionOut struct {
	ApprovalID string            `json:"approval_id"`
	Approve    bool              `json:"approve"`
	Reason     string            `json:"reason,omitempty"`
	Items      []ItemDecisionOut `json:"items,omitempty"` // 合并决议逐项回执（空 = 旧单卡决议）

	// T6：顶层镜像（首项决议者；N=1 主形态直读）
	DeciderID   string `json:"decider_id,omitempty"`
	DeciderName string `json:"decider_name,omitempty"`
}

// AskOption 提问候选项（value 缺省 = label）。
type AskOption struct {
	Label string `json:"label"`
	Value string `json:"value"`
}

// AskReq 提问请求（事件载荷，前端提问卡数据源）。
type AskReq struct {
	AskID         string      `json:"ask_id"`
	Question      string      `json:"question"`
	Options       []AskOption `json:"options"`
	AllowMulti    bool        `json:"allow_multi,omitempty"`
	AllowFreeText bool        `json:"allow_free_text,omitempty"`
	TimeoutAt     time.Time   `json:"timeout_at"`
}

// PlanReq 计划请求（事件载荷，前端计划卡数据源）。Mode 分叉决议语义：
// plan 批准 = 授权任务期全部写（taskGrant）；manual 批准 = 仅确认方向不授权。
type PlanReq struct {
	PlanID    string     `json:"plan_id"`
	Task      string     `json:"task"`
	Summary   string     `json:"summary"`
	Steps     []PlanStep `json:"steps"`
	Risks     string     `json:"risks,omitempty"`
	Path      string     `json:"path"` // 用户域相对路径 plans/<sid>/<seq>.md
	Seq       int        `json:"seq"`
	Mode      string     `json:"mode,omitempty"`
	TimeoutAt time.Time  `json:"timeout_at"`
}

// PlanDecisionOut 计划决议回执（事件流是切回/回放重建计划卡终态的真源）。
type PlanDecisionOut struct {
	PlanID      string `json:"plan_id"`
	Approve     bool   `json:"approve"`
	Reason      string `json:"reason,omitempty"`
	DeciderID   string `json:"decider_id,omitempty"` // T6：谁决议的（空 = 零变化）
	DeciderName string `json:"decider_name,omitempty"`
}

// SteerEvent 排队消息事件载荷（steer_queued/updated/removed/injected）。
// Kind 标记条目来源：空 = 用户输入；notify = 系统通知（后台子代理完成回传，
// notify_queued/notify_injected 专用——排队区渲染为只读系统通知）。
type SteerEvent struct {
	ID          string       `json:"id"`
	Text        string       `json:"text,omitempty"`
	Attachments []Attachment `json:"attachments,omitempty"`
	Kind        string       `json:"kind,omitempty"`
	// T6 多参与者：谁排的队/谁的补充（空 = 单用户零变化）
	SpeakerID   string `json:"speaker_id,omitempty"`
	SpeakerName string `json:"speaker_name,omitempty"`
}

// InterruptOut 打断行载荷（interrupted 事件——立即处理排队的取消收尾，
// 非故障形态；区别于 error ABORTED 的停止）。
type InterruptOut struct {
	Message string `json:"message"`
}

// UserMsg 用户消息记录（回放补全；附件结构化载荷）。
type UserMsg struct {
	Text        string       `json:"text"`
	Attachments []Attachment `json:"attachments,omitempty"`
	// T6 多参与者：谁说的（Name = 快照；空 = 单用户零变化）
	SpeakerID   string `json:"speaker_id,omitempty"`
	SpeakerName string `json:"speaker_name,omitempty"`
}

// ParticipantEvent 参与者名册变更（participant_update；回放重建 roster 的
// 真源——不依赖 session.json 快照）。Kind 封闭集：joined | updated | left。
type ParticipantEvent struct {
	Participant Participant `json:"participant"`
	Kind        string      `json:"kind"` // joined | updated | left
}

// FileChange session_end 文件变更清单条目（会话累计，path 排序）。
type FileChange struct {
	Path   string `json:"path"`
	Action string `json:"action"` // created | edited | deleted
	Count  int    `json:"count"`
}

// SessionEnd 收尾。
type SessionEnd struct {
	Summary string       `json:"summary"`
	Files   []FileChange `json:"files,omitempty"` // 有改动才带（纯问答省缺）
	// HistLen 轮末历史长度（分叉锚定数据：ForkAt 截断重建依据；零值 = 不可
	// 锚——旧存量事件兼容）。记录时点先于本轮历史追加，值 = 追加前长度 +
	// 本轮待追加消息数（预测值即轮后精确值）。
	HistLen int `json:"hist_len,omitempty"`
}

// TransportRetry 传输重连通知（网络容错 ②：模型调用重试在途——事件层已实时
// 转发失败尝试的半截增量，eino 重试协议要求客户端自行 reset）。前端收此事件
// 回卷当前段半截显示 + 重连提示卡；历史不受影响（引擎侧已丢弃半截段）。
type TransportRetry struct {
	Attempt int `json:"attempt"` // 第几次重试（1 起）
	Max     int `json:"max"`     // 重试上限（llm.MaxRetries）
}

// goal 相位封闭集（Goal.Phase 取值）。
const (
	GoalActive   = "active"
	GoalPaused   = "paused"
	GoalBlocked  = "blocked"
	GoalComplete = "complete"
)

// Goal 持久完成目标快照（C4——每会话一个跨轮次目标；dsh GoalSnapshot 对位）。
// goal_change 事件载荷与 session 快照共用此形态：Revision 为 CAS 依据
// （每次持久变异 +1）；MaxGoalRounds 是目标轮预算上限（自动续行装配面消费，
// 持久承载先行）。BlockedCode/BlockedMsg 仅 Phase=blocked 时在场。
type Goal struct {
	ID            string `json:"id"`                       // 会话域唯一（随机 hex——无进程态计数依赖，跨重启天然不撞）
	Revision      int    `json:"revision"`                 // 正整数；CAS 比对依据
	Objective     string `json:"objective"`                // 非空完成目标
	Phase         string `json:"phase"`                    // active | paused | blocked | complete
	BlockedCode   string `json:"blocked_code,omitempty"`   // blocked 时在场（lower-kebab 分类）
	BlockedMsg    string `json:"blocked_msg,omitempty"`    // blocked 时在场（非空人读解释）
	MaxGoalRounds int    `json:"max_goal_rounds"`          // 正整数轮上限（缺省 256）
	RoundsStarted int    `json:"rounds_started,omitempty"` // goal 轮 admitted 计数（驱动器簿记——推进不动 Revision、不落 goal_change；fork 继承共享起点）
}

// GoalChange goal_change 事件载荷（C4——全快照形态：变更后完整 Goal 直接随
// 事件携带，回放渲染无需 fold 前序状态；dsh「goal/change 唯一持久源」同款）。
// clear 为墓碑形态（Goal 省缺 + Cleared 携 ref）。
type GoalChange struct {
	Operation  string `json:"operation"`             // create|edit|pause|resume|complete|block|clear
	Goal       *Goal  `json:"goal,omitempty"`        // 变更后全快照（clear 省缺）
	ClearedID  string `json:"cleared_id,omitempty"`  // clear 墓碑：被清目标 id
	ClearedRev int    `json:"cleared_rev,omitempty"` // clear 墓碑：清后递增 revision
}

// 错误码封闭词表（ErrorOut.Code 的唯一常量源——llm.Classify 归约、engine/
// session 发卡、前端按 code 分支渲染全部经此引用；此前权威只在注释、字面量
// 散落 llm/engine 各写一份，typo 即静默漂移且无编译期对账，审查 P2-10）。
const (
	ErrCodeConfig    = "CONFIG"     // 装配/配置类（未配模型、键不在清单、构造失败）
	ErrCodeServer    = "SERVER"     // 服务端/未知类（含轮次预算耗尽——可发消息接续）
	ErrCodeTransport = "TRANSPORT"  // 网络传输类（可重试）
	ErrCodeAborted   = "ABORTED"    // 取消/中断（非故障）
	ErrCodeAuth      = "AUTH"       // 认证失败（网络容错 ③ 分类器）
	ErrCodeRateLimit = "RATE_LIMIT" // 限速重试耗尽（网络容错 ③ 分类器）
	ErrCodeOverflow  = "OVERFLOW"   // 上下文超窗（manager 裁剪重装配有界重试一次后才如实报错）
)

// ErrorOut 错误卡片（Code 取上方封闭词表常量；AUTH/RATE_LIMIT 为网络容错 ③
// 分类器新增〔认证失败 / 限速重试耗尽〕；OVERFLOW = 上下文超窗〔manager 裁剪
// 重装配有界重试一次后才如实报错〕）。
type ErrorOut struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// UsageOut usage 事件载荷（上下文按钮数据源）。分类三项为启发式估算——
// est_messages 已是整形后出站口径（H8-1：reasoning 剥离/空壳剔除后的真实
// 发送面）；est_saved = 原始口径差额（「整形节省」注记）。usage 真值注意
// DeepSeek prompt_tokens 含缓存命中（= hit+miss，双口径展示归应用）。
// SpawnID 非空 = 子代理面用量上卷（B2：子面无估算口径、四项为零；消费侧
// 按 SpawnID 归组聚合，空 = 主面）。
// cache_read/write（批 B/D5）：端点 PromptTokenDetails 透传（eino v0.9.21+
// 暴露；基座 v0.7.0 升级注记在案）——cache_read=命中、cache_write=写入；
// 命中率 = cache_read/prompt（DeepSeek 双口径同式成立：prompt=hit+miss）。
// chars 三项（批 B/D5）：与 est_* 同源三段的字符数——上游 breakdown 条目为
// chars 口径（token 估算不可逆），投影七源圆环用。
type UsageOut struct {
	PromptTokens     int    `json:"prompt_tokens"`
	CompletionTokens int    `json:"completion_tokens"`
	TotalTokens      int    `json:"total_tokens"`
	SpawnID          string `json:"spawn_id,omitempty"` // 子代理来源（空 = 主面）
	EstInstruction   int    `json:"est_instruction"`
	EstTools         int    `json:"est_tools"`
	EstMessages      int    `json:"est_messages"`
	EstSaved         int    `json:"est_saved,omitempty"` // 整形节省（原始-整形；0/负值省略）
	// 批 B（D5）：缓存双字段+分类三段 chars（0=端点未报/无段，omitempty 省略）。
	CacheReadTokens     int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens    int `json:"cache_write_tokens,omitempty"`
	EstInstructionChars int `json:"est_instruction_chars,omitempty"`
	EstToolsChars       int `json:"est_tools_chars,omitempty"`
	EstMessagesChars    int `json:"est_messages_chars,omitempty"`
}
