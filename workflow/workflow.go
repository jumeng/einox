// Package workflow 耐久工作流执行引擎(D8/A3③ 终局切线):Run/Node/Journal/
// Event 状态机+并发调度+journal 断点重放+run 级事件+问题升级注册表。
//
// 分界:本包只做机制——步骤执行器由应用注入(Executor 回调),基座不解释
// 脚本文本(script_text 逐字节存 run.json 仅为可见面与 resume 哈希前提)、
// 不感知模型/工具实现;产品壳(定义格式解析/模型面工具/投影/门控)留应用。
// 对位上游 ZCode dynamic-workflow 引擎(设计件
// findings/2026-11-22-workflow-engine-design.md;方法面/词表/表结构速览见
// einox-work 执行提示词 docs/prompts/2026-11-22-d8-workflow-prompt.md §二A):
//
//   - journal 文件形态对位上游 SQLite dwf_* 四表:run.json↔dwf_run、
//     events.jsonl↔dwf_event、actors/<n>.jsonl↔dwf_actor+dwf_node(追加行
//     末位胜,免原地 UPDATE)、artifacts/↔artifact store(M3)。文件是本基座
//     唯一支持的存储形态(session/session.go:44-45 红线同源)。
//   - 状态/停止词表直接用上游逻辑词表(engine/types.ts:508-516);上游物理
//     旧五值映射是 DB 遗产,本件存储即逻辑词表(简化,登记差异)。
//   - goal-loop 不重复建(A3③):单步单线 workflow=GoalDriver 特例,不走本包。
//
// 写序纪律:先 events.jsonl 后 run.json——journal 是事实源,run.json 是可重算
// 投影;崩溃夹缝由 Resume 重放校正。
package workflow

import (
	"encoding/json"
	"time"
)

// LifecycleStatus run 生命周期(上游逻辑词表;物理旧五值 cancelled/failed
// 映射是上游 DB 遗产,本件存储直接逻辑词表)。
type LifecycleStatus string

const (
	StatusPending   LifecycleStatus = "pending"
	StatusRunning   LifecycleStatus = "running"
	StatusCompleted LifecycleStatus = "completed"
	StatusErrored   LifecycleStatus = "errored"
	StatusStopped   LifecycleStatus = "stopped"
)

// Terminal 终态判定(completed/errored/stopped;pending/running 为活态)。
func (s LifecycleStatus) Terminal() bool {
	return s == StatusCompleted || s == StatusErrored || s == StatusStopped
}

// StopReason run 停止原因(上游 RunStopReason:provider=确定性模型侧错误、
// interrupted=持有进程亡故、superseded=被 amend 后继取代)。
type StopReason string

const (
	StopUser        StopReason = "user"
	StopModel       StopReason = "model"
	StopProvider    StopReason = "provider"
	StopInterrupted StopReason = "interrupted"
	StopSuperseded  StopReason = "superseded"
)

// Resumable resume 门(对齐上游词表):仅 stopped 且未被 superseded 可恢复;
// errored(脚本之错)不可,只能修订(amend)。
func (s StopReason) Resumable() bool { return s != StopSuperseded }

// 图规格界限(对齐上游 WORKFLOW_RUNS_LIMITS 的 run 级界)。
const (
	MaxPhases          = 32
	MaxPhaseNameLength = 128
	MaxSiteIDLength    = 128
)

// Spec 提交规格——应用把任意来源(YAML/模型产出)解析成它再提交;引擎不回头
// 解析脚本文本。对位上游 DynamicWorkflowRunSubmitRequest 的本仓子集。
type Spec struct {
	Name           string         `json:"name,omitempty"`
	ScriptText     string         `json:"scriptText"` // 逐字节原文;resume 哈希前提
	Args           map[string]any `json:"args,omitempty"`
	Graph          Graph          `json:"graph"`
	MaxConcurrency int            `json:"maxConcurrency,omitempty"` // 0=默认;<0 非法
	SubagentModel  string         `json:"subagentModel,omitempty"`  // 空=继承会话模型
	Cwd            string         `json:"cwd,omitempty"`
	ParentSession  string         `json:"parentSessionId,omitempty"`
	ToolCallID     string         `json:"toolCallId,omitempty"`
}

// Graph 执行图:相位内步序+跨步依赖(resume 自足存 run.json)。
type Graph struct {
	Phases []Phase `json:"phases"`
}

// Phase 相位(对齐上游 phase() 标记语义:≤32、名 ≤128;Alongside=可并行标记,
// 引擎 M1 不强制——并发由依赖空集+信号量自然涌现,字段透传保留语义面)。
type Phase struct {
	Name      string `json:"name"`
	Alongside []string `json:"alongside,omitempty"`
	Steps     []Step `json:"steps"`
}

// Step 单步。SiteID=run 内稳定键(应用分配);Agent=actor 车道键(同车道串行,
// 对位上游 pumpActor 每 actor 单飞);Kind 对位 dwf_node.kind 五值。
type Step struct {
	SiteID       string   `json:"siteId"`
	Agent        string   `json:"agent"`
	Kind         string   `json:"kind"` // ask|world-read|world-run|report|artifact
	Tools        []string `json:"tools,omitempty"`
	Instructions string   `json:"instructions"`
	Depends      []string `json:"depends,omitempty"` // 前置 SiteID;空=就绪
}

// 节点 kind 词表(对位 dwf_node.kind CHECK 约束)。
const (
	KindAsk       = "ask"
	KindWorldRead = "world-read"
	KindWorldRun  = "world-run"
	KindReport    = "report"
	KindArtifact  = "artifact"
)

// 事件类型集(对位上游引擎事件;escalation 两类 journal 记历史、活事实在内存
// 注册表——「现在还欠谁答案」不从 journal 重放,同上游)。
const (
	EvRunStarted        = "run-started"        // {name,maxConcurrency,defaultConcurrency,phaseNames,resumed?}
	EvPhaseStarted      = "phase-started"      // {phase}
	EvNodeQueued        = "node-queued"        // {siteId,ordinal,actor,instructionsHead}
	EvNodeDispatched    = "node-dispatched"    // {siteId,ordinal,actor}
	EvNodeSettled       = "node-settled"       // {siteId,ordinal,status,cached?,usage?}
	EvEscalationRaised  = "escalation-raised"  // {qid,actor,actorName?,question,context?}
	EvEscalationResolved = "escalation-resolved" // {qid}
	EvRunCapsChanged    = "run-caps-changed"   // {maxConcurrency,previous}(M2 retune)
	EvPhaseCompleted    = "phase-completed"    // {phase}
	EvRunSettled        = "run-settled"        // {status,stopReason?,error?,nodesUsed,spentTokens}
)

// 事件载荷界(对位上游 DYNAMIC_WORKFLOW_RUN_EVENT_PAYLOAD_LIMITS):超界截断;
// 结果正文只进 actor 节点行,不进事件。
const (
	MaxEventStringLength    = 2048
	MaxInstructionsHead     = 240
	MaxEventArrayItems      = 32
)

// Event journal 事件(events.jsonl 一行一 JSON;Sequence run 内单调严格递增,
// 与 append 同临界区分配)。
type Event struct {
	Sequence int64          `json:"sequence"`
	RunID    string         `json:"runId"`
	Type     string         `json:"type"`
	Payload  map[string]any `json:"payload,omitempty"`
	Time     time.Time      `json:"time"`
}

// RunError run/节点失败(对位上游 failure_json/ProviderStopDetails 的收敛面)。
type RunError struct {
	Kind    string `json:"kind"`             // model|provider|interrupted
	Code    string `json:"code,omitempty"`   // provider 细因(auth/quota/…;M1 透传)
	Message string `json:"message"`
}

// NodeError executor 报告的节点失败:Kind 决定 run 终态映射——provider→
// stopped/provider(可 resume,quota 自续挂点);model(脚本之错)→errored。
type NodeError RunError

// Usage 节点级用量(对位 dwf_node.stats_json 子集)。
type Usage struct {
	InputTokens  int64 `json:"inputTokens"`
	OutputTokens int64 `json:"outputTokens"`
}

// RunUsage run 级汇总(对位 v4 投影 usage{spentTokens,nodesUsed})。
type RunUsage struct {
	SpentTokens int64 `json:"spentTokens"`
	NodesUsed   int   `json:"nodesUsed"`
}

// RunRecord run.json 行(对位 dwf_run 列族+图规格;追加 ActiveDuration 供
// 上游 activeDurationMs 对位——lineage 各世活动时长之和,M1 单世)。
type RunRecord struct {
	ID                 string          `json:"id"`
	ParentSession      string          `json:"parent_session_id,omitempty"`
	Cwd                string          `json:"cwd,omitempty"`
	Name               string          `json:"name,omitempty"`
	ScriptText         string          `json:"script_text"`
	ScriptHash         string          `json:"script_hash"`
	SubagentModel      string          `json:"subagent_model,omitempty"`
	Args               map[string]any  `json:"args,omitempty"`
	ToolCallID         string          `json:"tool_call_id,omitempty"`
	ResumedFrom        string          `json:"resumed_from,omitempty"`   // M2 amend lineage
	SupersededBy       string          `json:"superseded_by,omitempty"` // M2
	CapsMaxConcurrency int             `json:"caps_max_concurrency"`
	SpentTokens        int64           `json:"spent_tokens"`
	NodesUsed          int             `json:"nodes_used"`
	Status             LifecycleStatus `json:"status"`
	StopReason         StopReason      `json:"stop_reason,omitempty"`
	Failure            *RunError       `json:"failure,omitempty"`
	Graph              Graph           `json:"graph"`
	TimeCreated        time.Time       `json:"time_created"`
	TimeUpdated        time.Time       `json:"time_updated"`
	ActiveDurationMs   int64           `json:"active_duration_ms"`
}

// ActorRecord actor 车道文件一行(actors/<n>.jsonl):type=actor 出生行(对位
// dwf_actor)或 type=node 节点行(对位 dwf_node;追加末位胜,免原地 UPDATE)。
type ActorRecord struct {
	Type       string          `json:"type"` // actor|node
	SiteID     string          `json:"siteId"`
	Ordinal    int             `json:"ordinal"`
	Name       string          `json:"name,omitempty"`        // actor 名(agent 车道键)
	Persona    string          `json:"persona,omitempty"`
	Model      string          `json:"resolvedModel,omitempty"`
	SessionID  string          `json:"sessionId,omitempty"`   // actor 会话(应用侧选型①落点)
	NodeKind   string          `json:"nodeKind,omitempty"`
	ActorSite  string          `json:"actorSite,omitempty"`   // node 行归属 actor
	ActorOrd   int             `json:"actorOrdinal,omitempty"`
	Status     string          `json:"status,omitempty"`      // node 行:running|completed|failed
	InputHash  string          `json:"input_hash,omitempty"`  // dispatch 时输入内容哈希(幂等校验)
	InputJSON  json.RawMessage `json:"input_json,omitempty"`
	Result     json.RawMessage `json:"result_json,omitempty"`
	Error      *NodeError      `json:"error,omitempty"`
	Usage      *Usage          `json:"usage,omitempty"`
	Time       time.Time       `json:"time"`
}

// NodeView/PhaseProgress/PendingQuestion/Snapshot——GetTask 投影面(对位上游
// DynamicWorkflowRunSnapshot 子集;PendingQuestions 从内存注册表投影)。

type PhaseProgress struct {
	Name  string `json:"name"`
	State string `json:"state"` // pending|running|completed
}

type NodeView struct {
	SiteID    string `json:"siteId"`
	Ordinal   int    `json:"ordinal"`
	Phase     string `json:"phase"`
	Agent     string `json:"agent"`
	Kind      string `json:"kind"`
	Status    string `json:"status"` // queued|dispatched|completed|failed
}

type PendingQuestion struct {
	QID       string    `json:"qid"`
	Actor     string    `json:"actor"`
	ActorName string    `json:"actorName,omitempty"`
	Question  string    `json:"question"`
	Context   string    `json:"context,omitempty"`
	AskedAt   time.Time `json:"askedAt"`
}

type Snapshot struct {
	RunID             string            `json:"runId"`
	Status            LifecycleStatus   `json:"status"`
	StopReason        StopReason        `json:"stopReason,omitempty"`
	Name              string            `json:"name,omitempty"`
	Phases            []PhaseProgress   `json:"phases"`
	Nodes             []NodeView        `json:"nodes"`
	Usage             RunUsage          `json:"usage"`
	PendingQuestions  []PendingQuestion `json:"pendingQuestions,omitempty"`
	ResumedFrom       string            `json:"resumedFrom,omitempty"`
	SupersededBy      string            `json:"supersededBy,omitempty"`
	ActiveDurationMs  int64             `json:"activeDurationMs"`
	LastEventSequence int64             `json:"lastEventSequence"`
	LiveInThisProcess bool              `json:"liveInThisProcess"`
	Error             *RunError         `json:"error,omitempty"`
}

// ListQuery listRuns 过滤面(对位上游 DynamicWorkflowRunListQuery:cwd 字面
// 等值、limit钳制[1,50]、statuses 过滤)。
type ListQuery struct {
	Cwd      string
	Limit    int
	Statuses []LifecycleStatus
}

// ListResult listRuns 结果(runs 按 TimeUpdated 降序;truncated=多取一条判据)。
type ListResult struct {
	Runs      []*RunRecord
	Truncated bool
}

// EventPage listEvents 分页(cursor=sequence 严格大于;双界同施、第一条总带;
// 越界 cursor 空页——对位上游 DynamicWorkflowRunEventPage)。
type EventPage struct {
	AfterSequence int64
	Limit         int
	MaxBytes      int64
}

// AmendRequest 修订请求(M2 段三;对位上游 amend 省略字段三态):Script nil=
// 沿用前驱图与脚本只改设置;MaxConcurrency nil=沿用前驱 caps(非 nil 须 ≥1);
// SubagentModel nil=沿用、指向空串=解除。Script==nil 且仅 MaxConcurrency 且
// 前驱在飞→就地 retune 不铸新 run(上游同款特例)。
type AmendRequest struct {
	RunID          string `json:"runId"`
	Script         *Spec  `json:"script,omitempty"`
	MaxConcurrency *int   `json:"maxConcurrency,omitempty"`
	SubagentModel  *string `json:"subagentModel,omitempty"`
}

// AmendResult 修订回执(SupersededRunID 空=就地 retune;否则=被停/被标的前驱,
// lineage 呈现用)。
type AmendResult struct {
	RunID           string `json:"runId"`
	SupersededRunID string `json:"supersededRunId,omitempty"`
}
