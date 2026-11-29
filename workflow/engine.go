package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"sync"
	"time"

	"github.com/jumeng/einox/internal/shortid"
	"github.com/jumeng/einox/internal/strutil"
)

// Executor 步骤执行器——应用注入回调(A3③:基座做机制,执行面归应用)。
// Execute 须执行至终态返回;ctx 取消=中止(引擎 cancel/失败连锁),应尽快
// 返回(阻塞中的问题升级经 Escalator 自动解除)。Err.Kind 映射:provider→
// run stopped/provider(可 resume);model(=脚本/任务之错)→run errored。
type Executor interface {
	Execute(ctx context.Context, req NodeRequest, esc Escalator) NodeOutcome
}

// NodeRequest 单节点执行请求(Inputs=Depends 各站点的已完成结果正文)。
type NodeRequest struct {
	RunID        string
	SiteID       string
	Ordinal      int
	Phase        string
	Agent        string
	Kind         string
	Tools        []string
	Instructions string
	Args         map[string]any
	Inputs       map[string]json.RawMessage
}

// NodeOutcome 节点终态(Output 进 journal 节点行,事件只带摘要)。
type NodeOutcome struct {
	Output json.RawMessage
	Usage  Usage
	Err    *NodeError
}

// 引擎级错误(对位上游 resume/resolve/amend/retune 拒绝词)。
var (
	ErrNotFound       = errors.New("workflow: run 不存在")
	ErrNotResumable   = errors.New("workflow: run 不可恢复(errored 只能修订;superseded 活的是后继)")
	ErrAlreadyRunning = errors.New("workflow: run 已在飞(本进程)")
	// ErrSuperseded amend 预检拒:前驱已被后继取代(死世代成员,修订活后继)。
	ErrSuperseded = errors.New("workflow: 前驱已被后继取代")
	// ErrNotLive retune 拒:run 不在本进程在飞。
	ErrNotLive = errors.New("workflow: run 不在本进程在飞")
	// ErrUnchanged retune/amend 拒:并发上界与现值相等(零副作用)。
	ErrUnchanged = errors.New("workflow: 并发上界未变")
)

// DefaultConcurrency 默认并发起点(对位上游 resolveWorkflowDefaultConcurrency:
// max(4, min(16, availableParallelism−2))——语义是起点不是上限,小机器反馈)。
func DefaultConcurrency() int {
	p := runtime.GOMAXPROCS(0) - 2
	if p > 16 {
		p = 16
	}
	if p < 4 {
		p = 4
	}
	return p
}

// Config 引擎装配面(应用 assembly 构造;nil Executor/Journal=装配错误)。
type Config struct {
	Journal            Journal
	Executor           Executor
	DefaultConcurrency func() int // 空=DefaultConcurrency()
}

// Engine 耐久工作流引擎(进程内单例;跨 run 共享问题升级注册表——qid 全局
// 唯一的由来,同上游 per-service 一张)。公开面=M1 子集:Submit/Cancel/
// GetTask/WaitForTask/ListEvents/ListRuns/Resume/ResolveQuestion(M2 增
// amend/retune;M3 增 artifacts/workspace 读面)。
type Engine struct {
	mu   sync.Mutex
	runs map[string]*run
	jr   Journal
	exec Executor
	defC func() int
	esc  *registry
}

// NewEngine 构造(含孤儿收敛:本实例零在飞⇒盘上非终态 run.json 皆死进程
// 遗物,落盘 stopped/interrupted——对位上游 reconcileOrphanRuns「构造即
// 收敛」;同进程多引擎共享 journal 不支持)。
func NewEngine(cfg Config) (*Engine, error) {
	if cfg.Journal == nil || cfg.Executor == nil {
		return nil, fmt.Errorf("workflow: Journal 与 Executor 必填")
	}
	defC := cfg.DefaultConcurrency
	if defC == nil {
		defC = DefaultConcurrency
	}
	e := &Engine{
		runs: map[string]*run{}, jr: cfg.Journal, exec: cfg.Executor,
		defC: defC, esc: newRegistry(),
	}
	if err := e.reconcileOrphans(); err != nil {
		return nil, err
	}
	return e, nil
}

// reconcileOrphans 构造期孤儿收敛(M2 段三;Resume 内惰性收敛保留为防御)。
func (e *Engine) reconcileOrphans() error {
	runs, err := e.jr.ListRuns()
	if err != nil {
		return fmt.Errorf("workflow: 孤儿收敛扫盘失败: %w", err)
	}
	for _, rec := range runs {
		if rec.Status.Terminal() {
			continue
		}
		rec.Status = StatusStopped
		rec.StopReason = StopInterrupted
		rec.TimeUpdated = time.Now().UTC()
		if err := e.jr.WriteRun(rec.ID, rec); err != nil {
			return fmt.Errorf("workflow: 孤儿收敛落盘失败(%s): %w", rec.ID, err)
		}
	}
	return nil
}

// 节点内存态。
const (
	nodeQueued     = "queued"
	nodeDispatched = "dispatched"
	nodeCompleted  = "completed"
	nodeFailed     = "failed"
)

type nodeState struct {
	step      Step
	phase     string
	status    string
	output    json.RawMessage
	usage     Usage
	err       *NodeError
	inputHash string // dispatch 时推导(指令+args+依赖结果);resume 幂等校验
}

// settlePlan 终局计划(finish 单写者执行:事件→run.json→撤回挂起→close)。
type settlePlan struct {
	status  LifecycleStatus
	reason  StopReason
	failure *RunError
}

type run struct {
	id           string
	frag         string // qid 片段(runID 去 wf 前缀)
	rec          RunRecord
	mu           sync.Mutex
	nodes        map[string]*nodeState
	order        []string // 拓扑序 siteID
	phases       []Phase
	phaseStarted map[string]bool

	actorSeq  int
	actorOrd  map[string]int // agent 车道 → 出生序
	actorBusy map[string]bool

	caps     int
	inflight int
	lastSeq  int64

	ctx    context.Context
	cancel context.CancelFunc

	settled       bool
	pendingSettle *settlePlan
	doneCh        chan struct{}

	activeStart time.Time
	activeAcc   time.Duration
	usage       RunUsage
}

// Submit 校验并启动一个 run(返回 runID)。写序:事件先行,run.json 随后。
func (e *Engine) Submit(spec Spec) (string, error) {
	order, flat, err := validateSpec(spec)
	if err != nil {
		return "", err
	}
	caps := spec.MaxConcurrency
	if caps == 0 {
		caps = e.defC()
	}
	if caps < 0 {
		return "", fmt.Errorf("workflow: maxConcurrency 非法(%d)", caps)
	}
	r := newRun(shortid.Hex("wf", 4), spec, caps, flat, order, RunUsage{}, 0, "")
	return e.launch(r, nil)
}

// newRun run 构造(Submit/Amend 共用;usage/activeAcc/resumedFrom 为 lineage
// 继承注入点——amend 传前代 spentTokens、各世活动时长之和与前驱 id)。
func newRun(id string, spec Spec, caps int, flat []Step, order []string, usage RunUsage, activeAcc time.Duration, resumedFrom string) *run {
	now := time.Now().UTC()
	rec := RunRecord{
		ID: id, ParentSession: spec.ParentSession, Cwd: spec.Cwd, Name: spec.Name,
		ScriptText: spec.ScriptText, ScriptHash: InputHash(spec.ScriptText),
		SubagentModel: spec.SubagentModel, ResumedFrom: resumedFrom,
		Args: spec.Args, ToolCallID: spec.ToolCallID,
		CapsMaxConcurrency: caps, SpentTokens: usage.SpentTokens, Status: StatusRunning,
		Graph: spec.Graph, TimeCreated: now, TimeUpdated: now,
		ActiveDurationMs: activeAcc.Milliseconds(),
	}
	r := &run{
		id: id, frag: id[2:], rec: rec, order: order,
		nodes: map[string]*nodeState{}, phases: spec.Graph.Phases,
		phaseStarted: map[string]bool{}, actorOrd: map[string]int{},
		actorBusy: map[string]bool{}, caps: caps, doneCh: make(chan struct{}),
		activeStart: now, activeAcc: activeAcc, usage: usage,
	}
	for _, st := range flat {
		r.nodes[st.SiteID] = &nodeState{step: st, phase: phaseOf(spec.Graph, st.SiteID), status: nodeQueued}
	}
	r.ctx, r.cancel = context.WithCancel(context.Background())
	return r
}

// launch 注册+起跑(Submit/Amend 共用;imports=amend 缓存导入,拓扑序物化
// journal 节点行+cached 事件)。写序:run-started→run.json→导入物化→pump。
func (e *Engine) launch(r *run, imports map[string]*importEntry) (string, error) {
	e.mu.Lock()
	e.runs[r.id] = r
	e.mu.Unlock()

	phaseNames := make([]string, 0, len(r.phases))
	for _, p := range r.phases {
		phaseNames = append(phaseNames, p.Name)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	started := map[string]any{
		"name": r.rec.Name, "maxConcurrency": r.caps,
		"defaultConcurrency": e.defC(), "phaseNames": phaseNames,
	}
	if r.rec.ResumedFrom != "" {
		started["resumedFrom"] = r.rec.ResumedFrom
		started["imported"] = len(imports)
	}
	if jerr := e.emit(r, EvRunStarted, started); jerr != nil {
		return "", e.abandon(r, jerr)
	}
	if jerr := e.jr.WriteRun(r.id, &r.rec); jerr != nil {
		return "", e.abandon(r, jerr)
	}
	bornLane := map[string]bool{}
	for _, site := range r.order {
		im := imports[site]
		if im == nil {
			continue
		}
		n := r.nodes[site]
		if !bornLane[im.agent] { // 车道出生行(导入车道不派发,出生行在此补)
			bornLane[im.agent] = true
			_ = e.jr.AppendActor(r.id, &ActorRecord{
				Type: "actor", SiteID: im.agent, Ordinal: im.ord, Name: im.agent,
				Model: r.rec.SubagentModel, Time: time.Now().UTC(),
			})
		}
		if !r.phaseStarted[n.phase] {
			r.phaseStarted[n.phase] = true
			_ = e.emit(r, EvPhaseStarted, map[string]any{"phase": n.phase})
		}
		_ = e.jr.AppendActor(r.id, &ActorRecord{
			Type: "node", SiteID: site, Ordinal: 0, NodeKind: n.step.Kind,
			ActorSite: im.agent, ActorOrd: im.ord, Status: "completed",
			InputHash: im.hash, Result: im.result, Usage: &im.usage,
			Time: time.Now().UTC(),
		})
		_ = e.emit(r, EvNodeSettled, map[string]any{
			"siteId": site, "ordinal": 0, "status": "completed", "cached": true,
			"usage": map[string]any{"inputTokens": im.usage.InputTokens, "outputTokens": im.usage.OutputTokens},
		})
	}
	e.pump(r)
	return r.id, nil
}

// abandon 提交期落盘失败:摘活+置 errored(零 journal 依赖的内存终态)。
func (e *Engine) abandon(r *run, cause error) error {
	e.mu.Lock()
	delete(e.runs, r.id)
	e.mu.Unlock()
	r.cancel()
	return fmt.Errorf("workflow: 提交落盘失败:%w", cause)
}

// validateSpec 图校验:相位/名/站点界+依赖存在+拓扑序(环拒);返回拓扑序与
// 展平步清单。空 Kind 就地缺省为 ask 并写回入参图(Steps 切片与调用方共享底层
// 数组,调用方同名变量同步归一,幂等):RunRecord.Graph/快照与 Resume·Amend 重放
// 须与首次派发同源——只缺省 range 副本会让重放路径执行器收到空串。
func validateSpec(spec Spec) (order []string, flat []Step, err error) {
	if len(spec.Graph.Phases) == 0 {
		return nil, nil, fmt.Errorf("workflow: 图为空(至少一个相位)")
	}
	if len(spec.Graph.Phases) > MaxPhases {
		return nil, nil, fmt.Errorf("workflow: 相位数 %d 超界(%d)", len(spec.Graph.Phases), MaxPhases)
	}
	seenPhase := map[string]bool{}
	seenSite := map[string]bool{}
	for pi, p := range spec.Graph.Phases {
		if p.Name == "" || len(p.Name) > MaxPhaseNameLength || seenPhase[p.Name] {
			return nil, nil, fmt.Errorf("workflow: 相位名非法或重复(%q)", p.Name)
		}
		seenPhase[p.Name] = true
		for si, st := range p.Steps {
			if st.SiteID == "" || len(st.SiteID) > MaxSiteIDLength || seenSite[st.SiteID] {
				return nil, nil, fmt.Errorf("workflow: 站点 id 非法或重复(%q)", st.SiteID)
			}
			seenSite[st.SiteID] = true
			if st.Kind == "" {
				st.Kind = KindAsk
				spec.Graph.Phases[pi].Steps[si].Kind = KindAsk
			}
			flat = append(flat, st)
		}
	}
	order, err = topoSort(flat)
	if err != nil {
		return nil, nil, err
	}
	return order, flat, nil
}

// emit 追加事件(须持 r.mu;sequence 锁内分配——与 append 同临界区)。
func (e *Engine) emit(r *run, typ string, payload map[string]any) error {
	r.lastSeq++
	return e.jr.AppendEvent(r.id, &Event{
		Sequence: r.lastSeq, RunID: r.id, Type: typ, Payload: payload, Time: time.Now().UTC(),
	})
}

// pump 调度一轮(须持 r.mu):就绪=queued+依赖全完+车道空闲;并发闸=信号量
// 语义(inflight<caps);失败已定不再派发;无可派发且零在飞→终局。
func (e *Engine) pump(r *run) {
	if r.settled || r.pendingSettle != nil {
		return
	}
	for _, site := range r.order {
		if r.inflight >= r.caps {
			break
		}
		n := r.nodes[site]
		if n.status != nodeQueued || r.actorBusy[n.step.Agent] || !e.depsDone(r, n) {
			continue
		}
		e.admit(r, n)
	}
	if r.inflight == 0 {
		e.finish(r, settlePlan{status: StatusCompleted})
	}
}

func (e *Engine) depsDone(r *run, n *nodeState) bool {
	for _, d := range n.step.Depends {
		if r.nodes[d] == nil || r.nodes[d].status != nodeCompleted {
			return false
		}
	}
	return true
}

// admit 派发一节点(须持 r.mu):actor 出生→节点 running 行→queued/dispatched
// 事件→起执行 goroutine。输入哈希=canonical(指令+args+依赖结果)。
func (e *Engine) admit(r *run, n *nodeState) {
	ord, born := r.actorOrd[n.step.Agent]
	if !born {
		r.actorSeq++
		ord = r.actorSeq
		r.actorOrd[n.step.Agent] = ord
		_ = e.jr.AppendActor(r.id, &ActorRecord{
			Type: "actor", SiteID: n.step.Agent, Ordinal: ord, Name: n.step.Agent,
			Model: r.rec.SubagentModel, Time: time.Now().UTC(), // 会话面由应用侧选型①补(M1 留空)
		})
	}
	inputs := map[string]json.RawMessage{}
	for _, d := range n.step.Depends {
		inputs[d] = r.nodes[d].output
	}
	hash := InputHash(map[string]any{
		"instructions": n.step.Instructions, "args": r.rec.Args, "inputs": inputs,
	})
	inputJSON, _ := json.Marshal(map[string]any{
		"instructions": n.step.Instructions, "inputs": inputs,
	})
	n.status = nodeDispatched
	n.inputHash = hash
	_ = e.jr.AppendActor(r.id, &ActorRecord{
		Type: "node", SiteID: n.step.SiteID, Ordinal: 0, NodeKind: n.step.Kind,
		ActorSite: n.step.Agent, ActorOrd: ord, Status: "running",
		InputHash: hash, InputJSON: inputJSON, Time: time.Now().UTC(),
	})
	if !r.phaseStarted[n.phase] {
		r.phaseStarted[n.phase] = true
		_ = e.emit(r, EvPhaseStarted, map[string]any{"phase": n.phase})
	}
	_ = e.emit(r, EvNodeQueued, map[string]any{
		"siteId": n.step.SiteID, "ordinal": 0, "actor": n.step.Agent,
		"instructionsHead": strutil.Truncate(n.step.Instructions, MaxInstructionsHead),
	})
	_ = e.emit(r, EvNodeDispatched, map[string]any{
		"siteId": n.step.SiteID, "ordinal": 0, "actor": n.step.Agent,
	})
	r.inflight++
	r.actorBusy[n.step.Agent] = true
	go e.execOne(r, n, ord)
}

// execOne 节点执行体:锁外跑 Executor(阻塞面全在其中);终态迁移在锁内。
func (e *Engine) execOne(r *run, n *nodeState, actorOrd int) {
	r.mu.Lock()
	req := NodeRequest{
		RunID: r.id, SiteID: n.step.SiteID, Ordinal: 0,
		Phase: n.phase, Agent: n.step.Agent, Kind: n.step.Kind,
		Tools: n.step.Tools, Instructions: n.step.Instructions, Args: r.rec.Args,
		Inputs: map[string]json.RawMessage{},
	}
	for _, d := range n.step.Depends {
		req.Inputs[d] = r.nodes[d].output
	}
	r.mu.Unlock()

	esc := &nodeEsc{e: e, r: r, agent: n.step.Agent}
	out := e.exec.Execute(r.ctx, req, esc)

	r.mu.Lock()
	defer r.mu.Unlock()
	r.inflight--
	r.actorBusy[n.step.Agent] = false
	if r.settled {
		return
	}
	if r.ctx.Err() != nil {
		// 中止(cancel/失败连锁):节点回 queued 不 settle(上游 aborted ask 不发
		// settle;journal running 行残置→resume 重派发)。
		n.status = nodeQueued
		if r.inflight == 0 && r.pendingSettle != nil {
			e.finish(r, *r.pendingSettle)
		}
		return
	}
	if out.Err != nil {
		n.status = nodeFailed
		n.err = out.Err
		r.usage.NodesUsed++
		_ = e.jr.AppendActor(r.id, &ActorRecord{
			Type: "node", SiteID: n.step.SiteID, Ordinal: 0, ActorSite: n.step.Agent,
			ActorOrd: actorOrd, Status: "failed", InputHash: n.inputHash,
			Error: out.Err, Time: time.Now().UTC(),
		})
		_ = e.emit(r, EvNodeSettled, map[string]any{
			"siteId": n.step.SiteID, "ordinal": 0, "status": "failed",
		})
		// 终态映射(设计件):provider→stopped/provider(可 resume,quota 自续挂
		// 点);model→errored(脚本之错,只能修订)。
		plan := settlePlan{status: StatusErrored, reason: StopModel, failure: (*RunError)(out.Err)}
		if out.Err.Kind == "provider" {
			plan = settlePlan{status: StatusStopped, reason: StopProvider, failure: (*RunError)(out.Err)}
		}
		r.pendingSettle = &plan
		r.cancel() // 中止其余在飞(失败即终局;drainer 收尾)
		if r.inflight == 0 {
			e.finish(r, plan)
		}
		return
	}
	n.status = nodeCompleted
	n.output = out.Output
	n.usage = out.Usage
	r.usage.NodesUsed++
	r.usage.SpentTokens += out.Usage.InputTokens + out.Usage.OutputTokens
	_ = e.jr.AppendActor(r.id, &ActorRecord{
		Type: "node", SiteID: n.step.SiteID, Ordinal: 0, ActorSite: n.step.Agent,
		ActorOrd: actorOrd, Status: "completed", InputHash: n.inputHash,
		Result: out.Output, Usage: &out.Usage, Time: time.Now().UTC(),
	})
	_ = e.emit(r, EvNodeSettled, map[string]any{
		"siteId": n.step.SiteID, "ordinal": 0, "status": "completed",
		"usage": map[string]any{"inputTokens": out.Usage.InputTokens, "outputTokens": out.Usage.OutputTokens},
	})
	e.pump(r)
	// 竞态收口:本节点成功结算时,另一节点的失败计划可能已挂起(cancel 已发、
	// 其余在飞已归零)——pump 不再派发,终局由此触发。
	if !r.settled && r.inflight == 0 && r.pendingSettle != nil {
		e.finish(r, *r.pendingSettle)
	}
}

// finish 终局单写者(须持 r.mu 且 inflight==0):事件→run.json→撤回挂起→
// close(通知最后,对齐上游「事件先行、通知最后」)。
func (e *Engine) finish(r *run, plan settlePlan) {
	if r.settled {
		return
	}
	r.settled = true
	r.activeAcc += time.Since(r.activeStart)
	r.rec.Status = plan.status
	r.rec.StopReason = plan.reason
	r.rec.Failure = plan.failure
	r.rec.SpentTokens = r.usage.SpentTokens
	r.rec.NodesUsed = r.usage.NodesUsed
	r.rec.TimeUpdated = time.Now().UTC()
	r.rec.ActiveDurationMs = r.activeAcc.Milliseconds()
	payload := map[string]any{
		"status": string(plan.status), "nodesUsed": r.usage.NodesUsed,
		"spentTokens": r.usage.SpentTokens,
	}
	if plan.reason != "" {
		payload["stopReason"] = string(plan.reason)
	}
	if plan.failure != nil {
		payload["error"] = map[string]any{"kind": plan.failure.Kind, "message": plan.failure.Message}
	}
	for _, p := range r.phases { // 相位先于 run 终局(事件序=终局兜底)
		if r.phaseStarted[p.Name] {
			_ = e.emit(r, EvPhaseCompleted, map[string]any{"phase": p.Name})
		}
	}
	_ = e.emit(r, EvRunSettled, payload)
	_ = e.jr.WriteRun(r.id, &r.rec)
	e.esc.withdrawRun(r.id)
	close(r.doneCh)
}

// Cancel 取消在飞 run(initiator=user|model|superseded;amend 用后者)。
// 未知/已终局 run 返回 false(对位上游 cancel 语义)。
func (e *Engine) Cancel(runID, initiator string) bool {
	e.mu.Lock()
	r := e.runs[runID]
	e.mu.Unlock()
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.settled {
		return false
	}
	reason := StopReason(initiator)
	if reason != StopUser && reason != StopModel && reason != StopSuperseded {
		reason = StopUser
	}
	r.pendingSettle = &settlePlan{status: StatusStopped, reason: reason}
	r.cancel()
	if r.inflight == 0 {
		e.finish(r, *r.pendingSettle)
	}
	return true
}

// RetuneConcurrency 就地改在飞 run 并发上界(三同步片=单临界区:换 caps+
// run-caps-changed 事件+写 run.json;抬高后临界区内 pump 放量;只收紧不动
// 在飞=信号量语义自然收敛)。拒绝:not_live/unchanged/<1 非法。
func (e *Engine) RetuneConcurrency(runID string, maxConcurrency int) error {
	if maxConcurrency < 1 {
		return fmt.Errorf("workflow: maxConcurrency 非法(%d)", maxConcurrency)
	}
	e.mu.Lock()
	r := e.runs[runID]
	e.mu.Unlock()
	if r == nil {
		return ErrNotLive
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.settled {
		return ErrNotLive
	}
	if r.caps == maxConcurrency {
		return ErrUnchanged
	}
	prev := r.caps
	r.caps = maxConcurrency
	r.rec.CapsMaxConcurrency = maxConcurrency
	if jerr := e.emit(r, EvRunCapsChanged, map[string]any{
		"maxConcurrency": maxConcurrency, "previous": prev,
	}); jerr != nil {
		return fmt.Errorf("workflow: retune 事件落盘失败: %w", jerr)
	}
	if jerr := e.jr.WriteRun(r.id, &r.rec); jerr != nil {
		return fmt.Errorf("workflow: retune 落盘失败: %w", jerr)
	}
	if maxConcurrency > prev {
		e.pump(r) // 抬高立即放量(临界区内——caps 已换,新派发即按新界)
	}
	return nil
}

// importEntry 缓存导入条目(planImport 产出;launch 物化)。
type importEntry struct {
	agent  string
	ord    int // 新 run 车道出生序(导入序分配)
	result json.RawMessage
	usage  Usage
	hash   string
}

// Amend 修订:预检→(特例:只改 caps 且前驱在飞→就地 retune)→铸新 id→停
// 前驱 await 结算→前驱标 superseded_by→缓存导入→startNewRun(M2 段三;
// 设计件「M2 段三设计增补」为语义真源)。预检拒绝零副作用。
func (e *Engine) Amend(req AmendRequest) (AmendResult, error) {
	prev, ok := e.jr.ReadRun(req.RunID)
	if !ok {
		return AmendResult{}, ErrNotFound
	}
	if prev.SupersededBy != "" {
		return AmendResult{}, ErrSuperseded
	}
	// 规格归一:Script nil=沿用前驱图与脚本;字段空=继承(省略三态)。
	spec := Spec{Name: prev.Name, ScriptText: prev.ScriptText, Args: prev.Args, Graph: prev.Graph}
	if req.Script != nil {
		spec = *req.Script
		if spec.ScriptText == "" {
			spec.ScriptText = prev.ScriptText
		}
		if spec.Name == "" {
			spec.Name = prev.Name
		}
		if spec.Args == nil {
			spec.Args = prev.Args
		}
	}
	caps := prev.CapsMaxConcurrency
	if req.MaxConcurrency != nil {
		caps = *req.MaxConcurrency
	}
	if caps < 1 {
		return AmendResult{}, fmt.Errorf("workflow: maxConcurrency 非法(%d)", caps)
	}
	model := prev.SubagentModel
	if req.SubagentModel != nil {
		model = *req.SubagentModel
	}

	// 就地 retune 特例:不换脚本/模型,只调 caps,且前驱在飞(上游「只带
	// max_concurrency 对在飞 run 不铸新 run」)。
	if req.Script == nil && req.SubagentModel == nil && req.MaxConcurrency != nil {
		e.mu.Lock()
		live := e.runs[req.RunID]
		e.mu.Unlock()
		if live != nil {
			live.mu.Lock()
			settled := live.settled
			live.mu.Unlock()
			if !settled {
				if err := e.RetuneConcurrency(req.RunID, caps); err != nil {
					return AmendResult{}, err
				}
				return AmendResult{RunID: req.RunID}, nil
			}
		}
		// 前驱已终态:走铸新(设置修订,全图缓存命中后立即完结)。
	}

	order, flat, err := validateSpec(spec)
	if err != nil {
		return AmendResult{}, err
	}
	spec.MaxConcurrency, spec.SubagentModel = caps, model
	newID := shortid.Hex("wf", 4)

	// 停前驱(在飞)+await 结算(finish close doneCh;坏执行器不归返也只
	// 阻塞本调用,run 终局不受影响)→前驱标 superseded_by(活 run 内存 rec
	// 与盘面一致落——GetTask 活 run 走内存投影;纯盘 run 直改盘面副本)。
	e.mu.Lock()
	live := e.runs[req.RunID]
	e.mu.Unlock()
	if live != nil {
		live.mu.Lock()
		settled := live.settled
		live.mu.Unlock()
		if !settled {
			e.Cancel(req.RunID, string(StopSuperseded))
			<-live.doneCh
		}
		live.mu.Lock()
		if live.rec.SupersededBy != "" { // 并发 amend 防御复核
			live.mu.Unlock()
			return AmendResult{}, ErrSuperseded
		}
		live.rec.SupersededBy = newID
		marked := live.rec
		live.mu.Unlock()
		if err := e.jr.WriteRun(req.RunID, &marked); err != nil {
			return AmendResult{}, fmt.Errorf("workflow: 前驱 superseded_by 落盘失败: %w", err)
		}
	} else {
		fresh, ok := e.jr.ReadRun(req.RunID)
		if !ok {
			return AmendResult{}, ErrNotFound
		}
		if fresh.SupersededBy != "" {
			return AmendResult{}, ErrSuperseded
		}
		fresh.SupersededBy = newID
		if err := e.jr.WriteRun(req.RunID, fresh); err != nil {
			return AmendResult{}, fmt.Errorf("workflow: 前驱 superseded_by 落盘失败: %w", err)
		}
	}

	// 缓存导入规划+run 构造(lineage 继承:spentTokens/各世活动时长)。
	imports := e.planImport(spec, order, flat, prev, model)
	usage := RunUsage{SpentTokens: prev.SpentTokens}
	activeAcc := time.Duration(prev.ActiveDurationMs) * time.Millisecond
	r := newRun(newID, spec, caps, flat, order, usage, activeAcc, prev.ID)
	for _, site := range order {
		im := imports[site]
		if im == nil {
			continue
		}
		n := r.nodes[site]
		n.status = nodeCompleted
		n.output = im.result
		n.usage = im.usage
		n.inputHash = im.hash
		r.actorOrd[im.agent] = im.ord
		if im.ord > r.actorSeq {
			r.actorSeq = im.ord
		}
	}
	if _, err := e.launch(r, imports); err != nil {
		return AmendResult{}, err
	}
	return AmendResult{RunID: newID, SupersededRunID: req.RunID}, nil
}

// planImport 缓存导入规划(对位上游 imported-cache,图形态简化):按 agent
// 车道取前驱「已完成前缀」(journal 行序,遇首个非完结行断),沿新图拓扑序
// 游标匹配——输入内容哈希一致+车道模型一致(对位 persona 匹配)+依赖全已
// 导入→导入;任一不满足→车道分歧,此后不再导入(分歧单调)。siteID 不参与
// 匹配(内容寻址,步骤可改名)。
func (e *Engine) planImport(spec Spec, order []string, flat []Step, prev *RunRecord, model string) map[string]*importEntry {
	rows, err := e.jr.ReadActors(prev.ID)
	if err != nil {
		return nil
	}
	nodes, actors, _ := ReplayNodes(rows)
	_ = nodes
	// 车道已完成前缀(结算序;dispatch running 行是临时态跳过,failed 终态
	// 断前缀——「已完结 ask 前缀」语义,running 行不构成历史断点)。
	prefix := map[string][]*ActorRecord{}
	broken := map[string]bool{}
	for i := range rows {
		rw := &rows[i]
		if rw.Type != "node" {
			continue
		}
		switch rw.Status {
		case "completed":
			if !broken[rw.ActorSite] {
				prefix[rw.ActorSite] = append(prefix[rw.ActorSite], rw)
			}
		case "failed":
			broken[rw.ActorSite] = true
		}
	}
	stepBy := map[string]Step{}
	for _, st := range flat {
		stepBy[st.SiteID] = st
	}
	imports := map[string]*importEntry{}
	cursor, diverged, laneOrd := map[string]int{}, map[string]bool{}, map[string]int{}
	seq := 0
	for _, site := range order {
		st := stepBy[site]
		g := st.Agent
		if diverged[g] {
			continue
		}
		hist := prefix[g]
		c := cursor[g]
		inputs := map[string]json.RawMessage{}
		depsImported := true
		for _, d := range st.Depends { // 依赖须全已导入(下游输入方可复现)
			if im, done := imports[d]; done {
				inputs[d] = im.result
			} else {
				depsImported = false
				break
			}
		}
		if !depsImported || c >= len(hist) {
			diverged[g] = true
			continue
		}
		h := hist[c]
		hash := InputHash(map[string]any{
			"instructions": st.Instructions, "args": spec.Args, "inputs": inputs,
		})
		actor := actors[g]
		if h.InputHash == "" || h.InputHash != hash || actor == nil || actor.Model != model {
			diverged[g] = true
			continue
		}
		if _, seen := laneOrd[g]; !seen {
			seq++
			laneOrd[g] = seq
		}
		u := Usage{}
		if h.Usage != nil {
			u = *h.Usage
		}
		imports[site] = &importEntry{
			agent: g, ord: laneOrd[g], result: h.Result, usage: u, hash: hash,
		}
		cursor[g] = c + 1
	}
	return imports
}

// Resume 断点恢复:重放 journal 重建节点态(已完成=缓存命中不重执行,输入
// 内容哈希防御性校验;running 残行=重派发;failed 残行=**复现 rejection**
// [M2:节点直置 failed 不派发,run 以原错误类映射终态——M1 重跑简化废止,
// 对位上游])→翻 running→续调度。孤儿(盘上非终态=死进程遗物)先收敛
// stopped/interrupted 再走恢复(构造期收敛为主,此处防御;superseded 拒——
// 活的是后继)。
func (e *Engine) Resume(runID string) error {
	e.mu.Lock()
	lr, live := e.runs[runID]
	e.mu.Unlock()
	if live { // 活 run(内存态在飞)不可重复恢复;已结算=死事实走盘
		lr.mu.Lock()
		settled := lr.settled
		lr.mu.Unlock()
		if !settled {
			return ErrAlreadyRunning
		}
	}
	rec, ok := e.jr.ReadRun(runID)
	if !ok {
		return ErrNotFound
	}
	if !rec.Status.Terminal() { // 孤儿收敛:无事件写入,run.json 直接校正
		rec.Status = StatusStopped
		rec.StopReason = StopInterrupted
		rec.TimeUpdated = time.Now().UTC()
		if err := e.jr.WriteRun(runID, rec); err != nil {
			return err
		}
	}
	if rec.Status != StatusStopped || !rec.StopReason.Resumable() || rec.SupersededBy != "" {
		return ErrNotResumable
	}
	rows, err := e.jr.ReadActors(runID)
	if err != nil {
		return err
	}
	nodes, _, err := ReplayNodes(rows)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	lastSeq, _ := e.jr.LastEventSequence(runID)
	r := &run{
		id: rec.ID, frag: rec.ID[2:], rec: *rec,
		nodes: map[string]*nodeState{}, phases: rec.Graph.Phases,
		phaseStarted: map[string]bool{}, actorOrd: map[string]int{},
		actorBusy: map[string]bool{}, caps: rec.CapsMaxConcurrency,
		doneCh: make(chan struct{}), activeStart: now, lastSeq: lastSeq,
		activeAcc: time.Duration(rec.ActiveDurationMs) * time.Millisecond,
		usage:     RunUsage{SpentTokens: rec.SpentTokens, NodesUsed: rec.NodesUsed},
	}
	flat := flatten(rec.Graph)
	order, _, verr := validateSpec(Spec{Graph: rec.Graph})
	if verr != nil {
		return fmt.Errorf("workflow: 存档图非法:%w", verr)
	}
	r.order = order
	var reproErr *NodeError // 首个 failed 残行(复现 rejection)
	for _, st := range flat {
		n := &nodeState{step: st, phase: phaseOf(rec.Graph, st.SiteID), status: nodeQueued}
		if row, done := nodes[st.SiteID]; done {
			switch row.Status {
			case "completed":
				// 缓存命中:恢复输出+哈希校验(不一致=图与历史分歧,拒重放)。
				inputs := map[string]json.RawMessage{}
				for _, d := range st.Depends {
					dr, okd := nodes[d]
					if !okd || dr.Status != "completed" {
						return fmt.Errorf("workflow: 站点 %s 已完结但依赖 %s 无完结行(journal 分歧)", st.SiteID, d)
					}
					inputs[d] = dr.Result
				}
				if want := InputHash(map[string]any{
					"instructions": st.Instructions, "args": rec.Args, "inputs": inputs,
				}); row.InputHash != "" && want != row.InputHash {
					return fmt.Errorf("workflow: 站点 %s 输入哈希不匹配(存档 %s vs 图 %s)——图与历史分歧,拒绝重放", st.SiteID, row.InputHash, want)
				}
				n.status = nodeCompleted
				n.output = row.Result
				if row.Usage != nil {
					n.usage = *row.Usage
				}
			case "failed":
				// 复现 rejection(M2):不重派发,节点直置 failed;run 以原错误
				// 类映射终态(journal 已有历史行,不重发 node-settled)。
				n.status = nodeFailed
				n.err = row.Error
				if reproErr == nil {
					reproErr = row.Error
				}
			}
		}
		r.nodes[st.SiteID] = n
	}
	// actor 出生序恢复(车道文件名连续性)。
	for _, row := range rows {
		if row.Type == "actor" {
			r.actorOrd[row.SiteID] = row.Ordinal
			if row.Ordinal > r.actorSeq {
				r.actorSeq = row.Ordinal
			}
		}
	}
	r.ctx, r.cancel = context.WithCancel(context.Background())

	e.mu.Lock()
	e.runs[runID] = r
	e.mu.Unlock()

	unregister := func() {
		e.mu.Lock()
		delete(e.runs, runID)
		e.mu.Unlock()
		r.cancel()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := e.emit(r, EvRunStarted, map[string]any{
		"name": rec.Name, "maxConcurrency": r.caps, "defaultConcurrency": e.defC(),
		"resumed": true,
	}); err != nil {
		unregister()
		return err
	}
	r.rec.Status = StatusRunning
	r.rec.StopReason = ""
	r.rec.Failure = nil
	r.rec.TimeUpdated = time.Now().UTC()
	if err := e.jr.WriteRun(runID, &r.rec); err != nil {
		unregister()
		return err
	}
	if reproErr != nil { // failed 复现:原错误类映射终局(execOne 同映射;
		// NodesUsed 首败已计,不重复)
		plan := settlePlan{status: StatusErrored, reason: StopModel, failure: (*RunError)(reproErr)}
		if reproErr.Kind == "provider" {
			plan = settlePlan{status: StatusStopped, reason: StopProvider, failure: (*RunError)(reproErr)}
		}
		r.pendingSettle = &plan
		e.finish(r, plan)
		return nil
	}
	e.pump(r)
	return nil
}

// ResolveQuestion 作答一个挂起提问(答案原样成为该次升级的返回;run 状态不动)。
func (e *Engine) ResolveQuestion(qid, answer string) error {
	a, err := e.esc.resolveAsk(qid, answer)
	if err != nil {
		return err
	}
	e.mu.Lock()
	r := e.runs[a.runID]
	e.mu.Unlock()
	if r != nil {
		r.mu.Lock()
		_ = e.emit(r, EvEscalationResolved, map[string]any{"qid": qid})
		r.mu.Unlock()
	}
	return nil
}

// GetTask 即时快照(不等待;活 run 内存投影,死 run 盘上重放投影)。
func (e *Engine) GetTask(runID string) (*Snapshot, bool) {
	e.mu.Lock()
	r := e.runs[runID]
	e.mu.Unlock()
	if r != nil {
		r.mu.Lock()
		defer r.mu.Unlock()
		return e.snapshotLocked(r, true), true
	}
	rec, ok := e.jr.ReadRun(runID)
	if !ok {
		return nil, false
	}
	rows, err := e.jr.ReadActors(runID)
	if err != nil {
		rows = nil
	}
	nodes, _, _ := ReplayNodes(rows)
	lastSeq, _ := e.jr.LastEventSequence(runID)
	snap := snapshotFromRecord(rec, nodes, lastSeq)
	return snap, true
}

// WaitForTask 等待活 run 终局(死 run 立即返回当前快照)。
func (e *Engine) WaitForTask(ctx context.Context, runID string) (*Snapshot, bool) {
	e.mu.Lock()
	r := e.runs[runID]
	e.mu.Unlock()
	if r == nil {
		return e.GetTask(runID)
	}
	select {
	case <-r.doneCh:
	case <-ctx.Done():
	}
	return e.GetTask(runID)
}

// ListEvents 分页读事件(cursor=sequence 严格大于;双界同施第一条总带)。
func (e *Engine) ListEvents(runID string, page EventPage) ([]Event, error) {
	return e.jr.ReadEvents(runID, page)
}

// ListRuns 目录查询(cwd 字面等值+statuses 过滤+TimeUpdated 降序;limit
// 钳制 [1,50],多取一条判 truncated——对位上游 DynamicWorkflowRunListQuery)。
func (e *Engine) ListRuns(q ListQuery) (*ListResult, error) {
	all, err := e.jr.ListRuns()
	if err != nil {
		return nil, err
	}
	var filt []*RunRecord
	for _, rec := range all {
		if q.Cwd != "" && rec.Cwd != q.Cwd {
			continue
		}
		if len(q.Statuses) > 0 && !statusIn(q.Statuses, rec.Status) {
			continue
		}
		filt = append(filt, rec)
	}
	sort.Slice(filt, func(i, j int) bool {
		if !filt[i].TimeUpdated.Equal(filt[j].TimeUpdated) {
			return filt[i].TimeUpdated.After(filt[j].TimeUpdated)
		}
		return filt[i].ID < filt[j].ID
	})
	limit := q.Limit
	if limit < 1 {
		limit = 1
	}
	if limit > 50 {
		limit = 50
	}
	res := &ListResult{}
	if len(filt) > limit {
		res.Runs = filt[:limit]
		res.Truncated = true
	} else {
		res.Runs = filt
	}
	return res, nil
}

func statusIn(list []LifecycleStatus, s LifecycleStatus) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// snapshotLocked 活 run 快照(须持 r.mu)。pendingQuestions 从内存注册表
// 投影(非 journal 重放——上游铁律)。
func (e *Engine) snapshotLocked(r *run, live bool) *Snapshot {
	snap := &Snapshot{
		RunID: r.id, Status: r.rec.Status, StopReason: r.rec.StopReason,
		Name: r.rec.Name, Usage: r.usage,
		PendingQuestions: e.esc.pendingOf(r.id),
		ResumedFrom:      r.rec.ResumedFrom, SupersededBy: r.rec.SupersededBy,
		LastEventSequence: r.lastSeq, LiveInThisProcess: live && !r.settled,
		Error: r.rec.Failure,
	}
	if r.settled {
		snap.Status = r.rec.Status
	} else {
		snap.Status = StatusRunning
	}
	snap.ActiveDurationMs = (r.activeAcc + time.Since(r.activeStart)).Milliseconds()
	for _, p := range r.phases {
		state := "pending"
		anyNode, allDone := false, true
		for _, st := range p.Steps {
			n := r.nodes[st.SiteID]
			if n == nil {
				continue
			}
			anyNode = true
			if n.status != nodeCompleted {
				allDone = false
			}
			snap.Nodes = append(snap.Nodes, NodeView{
				SiteID: st.SiteID, Phase: p.Name, Agent: st.Agent, Kind: st.Kind,
				Status: n.status,
			})
		}
		switch {
		case !anyNode:
			state = "completed" // 空相位视为过
		case allDone:
			state = "completed"
		case r.phaseStarted[p.Name] || anyDispatched(r, p):
			state = "running"
		}
		snap.Phases = append(snap.Phases, PhaseProgress{Name: p.Name, State: state})
	}
	return snap
}

func anyDispatched(r *run, p Phase) bool {
	for _, st := range p.Steps {
		if n := r.nodes[st.SiteID]; n != nil && n.status == nodeDispatched {
			return true
		}
	}
	return false
}

func snapshotFromRecord(rec *RunRecord, nodes map[string]*ActorRecord, lastSeq int64) *Snapshot {
	snap := &Snapshot{
		RunID: rec.ID, Status: rec.Status, StopReason: rec.StopReason, Name: rec.Name,
		Usage:       RunUsage{SpentTokens: rec.SpentTokens, NodesUsed: rec.NodesUsed},
		ResumedFrom: rec.ResumedFrom, SupersededBy: rec.SupersededBy,
		ActiveDurationMs: rec.ActiveDurationMs, LastEventSequence: lastSeq,
		LiveInThisProcess: false, Error: rec.Failure,
	}
	for _, p := range rec.Graph.Phases {
		state := "pending"
		anyNode, allDone := false, true
		for _, st := range p.Steps {
			anyNode = true
			status := nodeQueued
			if row, ok := nodes[st.SiteID]; ok {
				switch row.Status {
				case "completed":
					status = nodeCompleted
				case "failed":
					status = nodeFailed
				case "running":
					status = nodeDispatched
				}
			}
			if status != nodeCompleted {
				allDone = false
			}
			snap.Nodes = append(snap.Nodes, NodeView{
				SiteID: st.SiteID, Phase: p.Name, Agent: st.Agent, Kind: st.Kind, Status: status,
			})
		}
		if !anyNode || allDone {
			state = "completed"
		} else if rec.Status == StatusRunning {
			state = "running"
		}
		snap.Phases = append(snap.Phases, PhaseProgress{Name: p.Name, State: state})
	}
	return snap
}

func flatten(g Graph) []Step {
	var out []Step
	for _, p := range g.Phases {
		out = append(out, p.Steps...)
	}
	return out
}

func phaseOf(g Graph, siteID string) string {
	for _, p := range g.Phases {
		for _, st := range p.Steps {
			if st.SiteID == siteID {
				return p.Name
			}
		}
	}
	return ""
}

// nodeEsc 节点级问题升级面:park→事件→阻塞至作答/撤回/取消。
type nodeEsc struct {
	e     *Engine
	r     *run
	agent string
}

func (x *nodeEsc) Ask(ctx context.Context, question, contextJSON string) (string, error) {
	a := x.e.esc.park(x.r.id, x.r.frag, x.agent, x.agent,
		strutil.Truncate(question, MaxEventStringLength), strutil.Truncate(contextJSON, MaxEventStringLength))
	x.r.mu.Lock()
	err := x.e.emit(x.r, EvEscalationRaised, map[string]any{
		"qid": a.qid, "actor": x.agent, "question": a.question, "context": a.context,
	})
	x.r.mu.Unlock()
	if err != nil {
		x.e.esc.withdraw(a.qid)
		return "", fmt.Errorf("workflow: 升级事件落盘失败:%w", err)
	}
	select {
	case ans, ok := <-a.ch:
		if !ok {
			return "", ErrRunNotInFlight // withdrawn(节点取消/run 终局)
		}
		return ans, nil
	case <-ctx.Done():
		x.e.esc.withdraw(a.qid)
		return "", ctx.Err()
	}
}
