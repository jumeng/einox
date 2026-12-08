package engine

// 子会话记录面（D12——设计件 findings/2026-12-08-subagent-sessions-design.md）：
// SubAgents.ChildSessions 开启时每次 spawn 派发经 Registry 建一个子会话
// （kind=subagent、ParentSID=父、不继承历史、与 side 同享父工作区），子代理
// 的对话以标准契约事件记进子会话事件流（任务 / 文本 / 工具调用〔完整入参〕/
// 工具结果〔全文〕/ 收束）；父流记 subagent_spawned / subagent_stopped 两个
// 生命周期事件（子会话目录的权威回放源）。执行核不变——仍是内联 adk 子代理
// （agent_tool / 后台派生泵），本文件只管「记到哪、何时定稿」。
//
// 单写者不变量（子会话事件序不乱）：一个子会话在同一时刻只有一个写入方——
//   - 后台档：派生泵 goroutine 采流，finishSpawnBG 在同一 goroutine 定稿；
//   - 同步档：子代理内部事件经 agent_tool 转发进父事件流，由父泵采流（工具
//     调用在生产侧并行执行，父泵是流的唯一消费者）；工具 goroutine 只写
//     「结论」（outcome），定稿推迟到父泵消费完本次调用全部转发事件之后——
//     即父流 tool_result（spawn 调用）入流的那一点；父执行体收尾兜底。
//     工具 goroutine 自己定稿会把 session_end 写到子会话正文之前。

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/eino/adk"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/internal/shortid"
	"github.com/jumeng/einox/internal/strutil"
	"github.com/jumeng/einox/session"
)

// SubagentSessionsConfig 子会话记录面开关（Options.SubAgents.ChildSessions；
// nil = 关，今日行为逐字节不变）。当前无旋钮——保留结构体供后续扩展位。
type SubagentSessionsConfig struct{}

// 子代理运行终态词表（父流 subagent_stopped.status）。lost 不落流——目录查询
// 按「已派发、无 stopped、本进程不在册」合成。
const (
	subStatusRunning   = "running"
	subStatusCompleted = "completed"
	subStatusFailed    = "failed"
	subStatusCancelled = "cancelled"
	subStatusLost      = "lost"
)

// subAgentType 子代理类型标签（上游 agentType / subagentType 对位——本仓
// 只有一种内置子代理）。
const subAgentType = "spawn"

// execNonce 进程域随机前缀：执行标识 = 前缀 + spawn 短键。sp<N> 是会话域内存
// 计数器（重启归零会撞号），带前缀后重启前后必不同。
var execNonce = sync.OnceValue(func() string { return shortid.Hex("", 6) })

// childOutcome 子代理运行的结论（终态 + 失败文案 + 半成品）。
type childOutcome struct {
	status  string // completed | failed | cancelled
	errText string
	partial string
}

// childRun 一次派发的记录面句柄。
type childRun struct {
	parent *session.Session
	child  *session.Session
	id     string // spawn 短键 sp<N>（会话域计数器——后台/同步同一池）
	exec   string // 执行标识（进程域前缀 + 短键）
	name   string // 子代理名 = 采流点路由键（父泵按 ev.AgentName 寻址）
	callID string // 父工具调用 id（空 = 未经工具节点调用）
	bg     bool

	mu      sync.Mutex
	outcome *childOutcome // 同步档：工具 goroutine 写、父泵读
	settled bool
}

type childCtxKey struct{}

func withChildRun(ctx context.Context, run *childRun) context.Context {
	return context.WithValue(ctx, childCtxKey{}, run)
}

func childRunOf(ctx context.Context) *childRun {
	run, _ := ctx.Value(childCtxKey{}).(*childRun)
	return run
}

func (m *Manager) childSessionsOn() bool {
	return m.Opt.SubAgents != nil && m.Opt.SubAgents.ChildSessions != nil
}

// subInternalOn 转发闸的开启条件（子代理内部事件是否进父事件流）：全量转发档
// EmitEvents，或子会话记录面 ChildSessions（同步档靠父泵采流——只开消费闸
// 不开转发闸，事件根本到不了父泵）。消费闸的开启条件见 pump（仅 ChildSessions
// 时只消费路由得到的 spawn 子代理事件）。
func (m *Manager) subInternalOn() bool {
	return m.subEventsOn() || m.childSessionsOn()
}

// beginChild 派发起点：建子会话 → 先落库（任务载荷 + running 态）→ 登记 →
// 再向父流记 subagent_spawned（对位上游「子会话先落库再发布 spawned」）。
// id 空 = 同步档（此处分配短键）；后台档由调用方先行分配并注册取消口。
// 返回 run nil = 开关关。ctx 回带句柄信号（子代理构造处据此取路由名）。
func (m *Manager) beginChild(ctx context.Context, parent *session.Session, id, args string, bg bool, callID string) (context.Context, *childRun) {
	if !m.childSessionsOn() {
		return ctx, nil
	}
	if id == "" {
		id = m.spawnReg(parent, m.Opt.SubAgents.MaxConcurrent).alloc()
	}
	title := childTitle(args)
	ms := parent.ModelSnapshot()
	child := m.reg.CreateChild(parent.Owner, parent.SID, title,
		contract.UserPrefs{Model: ms.Model, Effort: ms.Effort, Mode: contract.ModeAuto})
	child.SetState(session.StateRunning)
	run := &childRun{
		parent: parent, child: child, id: id, exec: execNonce() + ":" + id,
		name: spawnToolName + "@" + child.SID, callID: callID, bg: bg,
	}
	child.Record(contract.EvUserMessage, contract.UserMsg{Text: args})
	m.reg.Persist(child)

	m.childMu.Lock()
	if m.children == nil {
		m.children = map[string]map[string]*childRun{}
	}
	if m.children[parent.SID] == nil {
		m.children[parent.SID] = map[string]*childRun{}
	}
	m.children[parent.SID][run.name] = run
	m.childMu.Unlock()

	if parent.Stopped() { // 建立期间父会话被删（级联扫描先于本次登记）：收回，不起记录
		m.dropChild(run)
		m.reg.Delete(parent.Owner, child.SID)
		return ctx, nil
	}
	parent.Record(contract.EvSubagentSpawned, contract.SubagentSpawned{
		ChildSessionID: child.SID, AgentID: id, ExecutionID: run.exec, AgentType: subAgentType,
		Title: title, Prompt: args, Background: bg, ParentToolCallID: callID,
	})
	m.reg.Persist(parent) // bg 终态同律：生命周期事件记入即补盘（不等下一次轮次边界）
	return withChildRun(ctx, run), run
}

// endChild 写结论（首个终态为准，幂等）。后台档立即定稿；同步档等父泵消费
// 完转发事件后定稿（pump 的 tool_result 分支 / 执行体收尾兜底）。
func (m *Manager) endChild(run *childRun, o childOutcome) {
	if run == nil {
		return
	}
	run.mu.Lock()
	if run.outcome != nil {
		run.mu.Unlock()
		return
	}
	run.outcome = &o
	bg := run.bg
	run.mu.Unlock()
	if bg {
		m.settleChild(run)
	}
}

// settleChild 定稿（幂等）：子会话收束事件 + 终态落盘 → 父流 subagent_stopped
// → 摘登记。子会话先于父流（观察者见 stopped 时子记录已终态在盘）。已删除
// 的会话 Record/Persist 即 no-op——只剩摘登记。
func (m *Manager) settleChild(run *childRun) {
	run.mu.Lock()
	if run.settled || run.outcome == nil {
		run.mu.Unlock()
		return
	}
	run.settled = true
	o := *run.outcome
	run.mu.Unlock()

	c := run.child
	if o.status != subStatusCompleted {
		code := contract.ErrCodeServer
		if o.status == subStatusCancelled {
			code = contract.ErrCodeAborted
		}
		c.Record(contract.EvError, contract.ErrorOut{Code: code, Message: o.errText})
	}
	c.Record(contract.EvSessionEnd, contract.SessionEnd{Summary: c.SummaryOf()})
	if o.status == subStatusCompleted {
		c.SetState(session.StateEnded)
	} else {
		c.SetState(session.StateError)
	}
	m.reg.Persist(c)
	run.parent.Record(contract.EvSubagentStopped, contract.SubagentStopped{
		ChildSessionID: c.SID, AgentID: run.id, ExecutionID: run.exec, Status: o.status,
		Error: strutil.Truncate(o.errText, 200), Partial: strutil.Truncate(o.partial, 200),
	})
	m.reg.Persist(run.parent)
	m.dropChild(run)
}

// settleChildByCall 父流 tool_result 入流后定稿同步档子会话（调用方持
// 「该 tool_result 已 Record」的前提——本函数在其后、同一次 Persist 之前）。
func (m *Manager) settleChildByCall(parent *session.Session, callID string) {
	run := m.childByCall(parent.SID, callID)
	if run != nil {
		m.settleChild(run)
	}
}

// flushChildren 父执行体收尾兜底：同步档子会话此刻不再有采流方（泵已返回、
// 工具 goroutine 已随工具节点收齐），未定稿的一律定稿——无结论按取消收尾。
func (m *Manager) flushChildren(parent *session.Session) {
	if !m.childSessionsOn() {
		return
	}
	var runs []*childRun
	m.childMu.Lock()
	for _, r := range m.children[parent.SID] {
		if !r.bg {
			runs = append(runs, r)
		}
	}
	m.childMu.Unlock()
	for _, r := range runs {
		m.endChild(r, childOutcome{status: subStatusCancelled, errText: "父轮已收束，子代理未完成"})
		m.settleChild(r)
	}
}

// abandonChild 后台档退出路径的兜底（静默收线不经 finishSpawnBG 的分支）：
// 未定稿按取消收尾；已定稿 no-op。
func (m *Manager) abandonChild(run *childRun) {
	if run == nil {
		return
	}
	m.endChild(run, childOutcome{status: subStatusCancelled, errText: "后台子代理已中止"})
	m.settleChild(run)
}

func (m *Manager) childByAgent(parentSID, agent string) *childRun {
	m.childMu.Lock()
	defer m.childMu.Unlock()
	return m.children[parentSID][agent]
}

func (m *Manager) childByCall(parentSID, callID string) *childRun {
	if callID == "" {
		return nil
	}
	m.childMu.Lock()
	defer m.childMu.Unlock()
	for _, r := range m.children[parentSID] {
		if r.callID == callID {
			return r
		}
	}
	return nil
}

func (m *Manager) dropChild(run *childRun) {
	m.childMu.Lock()
	if runs := m.children[run.parent.SID]; runs != nil {
		delete(runs, run.name)
		if len(runs) == 0 {
			delete(m.children, run.parent.SID)
		}
	}
	m.childMu.Unlock()
}

// dropChildren 会话删除时整域回收（DropSpawnReg 同点）。
func (m *Manager) dropChildren(sid string) {
	m.childMu.Lock()
	delete(m.children, sid)
	m.childMu.Unlock()
}

// SubagentRun 子代理运行记录（轻字段——全部取自父流两个生命周期事件 + 活态
// 登记，列目录不读任何子会话事件）。
type SubagentRun struct {
	ChildSessionID   string
	AgentID          string // spawn 短键 sp<N>
	ExecutionID      string // 进程域执行标识（stopControl 寻址依据）
	Title            string
	Status           string // running | completed | failed | cancelled | lost
	StartedAt        time.Time
	EndedAt          time.Time // 零值 = 未收束
	Background       bool
	ParentToolCallID string
	Error            string // failed / cancelled 的错误文案
	Partial          string // 半成品摘要
}

// SubagentRuns 父会话的全部子代理运行记录（按派发序）。lost 合成规则：已
// 派发、父流无 stopped、本进程不在册（= 跑它的进程已不在）。父会话不在
// 内存（未 Reattach）= 空表。
func (m *Manager) SubagentRuns(sid string) []SubagentRun {
	s, ok := m.reg.Get(sid)
	if !ok {
		return nil
	}
	live := map[string]bool{}
	m.childMu.Lock()
	for _, r := range m.children[sid] {
		live[r.child.SID] = true
	}
	m.childMu.Unlock()
	var out []SubagentRun
	idx := map[string]int{}
	for _, ev := range s.SnapshotEvents() {
		switch ev.Event {
		case contract.EvSubagentSpawned:
			d, ok := session.EventAs[contract.SubagentSpawned](ev)
			if !ok {
				continue
			}
			out = append(out, SubagentRun{
				ChildSessionID: d.ChildSessionID, AgentID: d.AgentID, ExecutionID: d.ExecutionID,
				Title: d.Title, Status: subStatusRunning, StartedAt: time.UnixMilli(ev.Ts),
				Background: d.Background, ParentToolCallID: d.ParentToolCallID,
			})
			idx[d.ChildSessionID] = len(out) - 1
		case contract.EvSubagentStopped:
			d, ok := session.EventAs[contract.SubagentStopped](ev)
			if !ok {
				continue
			}
			i, ok := idx[d.ChildSessionID]
			if !ok {
				continue
			}
			out[i].Status, out[i].EndedAt = d.Status, time.UnixMilli(ev.Ts)
			out[i].Error, out[i].Partial = d.Error, d.Partial
		}
	}
	for i := range out {
		if out[i].Status == subStatusRunning && !live[out[i].ChildSessionID] {
			out[i].Status = subStatusLost
		}
	}
	return out
}

// syncChildOutcome 同步档结论判定：Go error（中断/取消穿透或额度取消）按
// 取消/失败；失败信封按 stop_reason（aborted = 取消）；其余 = 完成。
func syncChildOutcome(out string, err error) childOutcome {
	if err != nil {
		var sig *adk.InterruptSignal
		switch {
		case errors.Is(err, context.Canceled):
			return childOutcome{status: subStatusCancelled, errText: "子代理已停止（父轮取消）"}
		case errors.As(err, &sig):
			return childOutcome{status: subStatusCancelled, errText: "子代理被中断"}
		}
		return childOutcome{status: subStatusFailed, errText: err.Error()}
	}
	if !isFailureEnvelope(json.RawMessage(out)) {
		return childOutcome{status: subStatusCompleted}
	}
	var env struct {
		Error      string `json:"error"`
		StopReason string `json:"stop_reason"`
		Partial    string `json:"partial"`
	}
	_ = json.Unmarshal([]byte(out), &env)
	o := childOutcome{status: subStatusFailed, errText: env.Error, partial: strings.TrimPrefix(env.Partial, spawnPartialPrefix)}
	if env.StopReason == "aborted" {
		o.status = subStatusCancelled
	}
	return o
}

// childTitle 子会话标题 = 任务首行（载荷解析失败回退整段截断）。
func childTitle(args string) string {
	var in struct {
		Task string `json:"task"`
	}
	task := ""
	if json.Unmarshal([]byte(args), &in) == nil {
		task = strings.TrimSpace(in.Task)
	}
	if task == "" {
		task = strings.TrimSpace(args)
	}
	if i := strings.IndexByte(task, '\n'); i >= 0 {
		task = task[:i]
	}
	return strutil.Truncate(strings.TrimSpace(task), 80)
}

// childOf 子会话（run nil = 开关关）。
func (r *childRun) childOf() *session.Session {
	if r == nil {
		return nil
	}
	return r.child
}

// bgChildOutcome 后台档结论判定（finishSpawnBG 的 failure 映射：nil = 完成；
// context.Canceled 包装 = 取消〔CancelSpawn / 等额度被取消〕；其余 = 失败）。
func bgChildOutcome(failure error, partial string) childOutcome {
	switch {
	case failure == nil:
		return childOutcome{status: subStatusCompleted}
	case errors.Is(failure, context.Canceled):
		return childOutcome{status: subStatusCancelled, errText: failure.Error(), partial: partial}
	}
	return childOutcome{status: subStatusFailed, errText: failure.Error(), partial: partial}
}
