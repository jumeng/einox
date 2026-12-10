package engine

// spawn 子代理（Phase H2，多 agent 最小面；方案 = 2026-08-26 H2 spawn 定案）：
// 执行体 = adk agent_tool 包装子 ChatModelAgent（eino 原生循环，零自研）——
// 默认输入即 request 单串 = 独立上下文；子事件不进父 runSession/checkpoint；
// 子面零审批直执（auto 档）——子审批中断经 CompositeInterrupt 穿透父审批链
// 仅作异常路径防御（中断根因链提取），正常形态不发生。
// spawn 壳参数 {task, tools?, expect?} 经 WithAgentInputSchema 定义，整段 JSON
// 成为子代理 user 消息（子提示词解析）。红线③：数据域写不经子代理——白名单
// 装配层硬筛（写工具不进白名单即物理不可达）；hitl 包装子面同样生效
// （ArgsForce 拓扑无关）。失败显式回传：interrupt 错误原样穿透，其余转
// errFeed JSON 回喂父模型（不杀父运行）。应用不注入 SubAgents = 不装配
// spawn（产品当前形态零变化）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/internal/strutil"
	"github.com/jumeng/einox/llm"
	"github.com/jumeng/einox/mid"
	"github.com/jumeng/einox/session"
)

// SubAgentsConfig 子代理装配（engine.Options.SubAgents；nil = 不装配 spawn）。
type SubAgentsConfig struct {
	Tools         []string // 工具白名单（全量面按名筛；内容归业务——数据域写工具不列入）
	DenyTools     []string // 硬拒名单（H9-6 纪律升机制：与白名单交集非空或含全量面未同名 → 装配期 configError；不配 = 行为不变）
	Instruction   string   // 子提示词（空 = 引擎缺省模板）
	Model         string   // 模型覆写复合键（空 = 随父会话快照）
	MaxConcurrent int      // 并发 spawn 上限（0 = 不限）
	// EmitEvents 全量转发档（H8-2 事件折叠三档之一，默认关）：开 = 子代理
	// 内部事件经泵翻译为 EvSubAgent 转发父流（只读流——子过程不进父上下文，
	// 折叠卡展开态消费；并行多 spawn 同名事件交错，per-invocation 归组为
	// 升级位）。关 = 静默/折叠一行（spawn 的 EvToolCall/EvToolResult 即卡面）。
	EmitEvents bool
	// ChildSessions 子会话记录面（D12；nil = 关，今日行为逐字节不变）：开 =
	// 每次 spawn 派发经 Registry 建一个子会话（kind=subagent，只读记录面），
	// 子代理对话以标准契约事件记入、父流记 subagent_spawned / subagent_stopped。
	// 与 EmitEvents 是两件可独立组合的事——同步档采流须把子代理内部事件放进
	// 父事件流（两道闸随之开启），闸内两路各受各的门控：向父流转发 EvSubAgent
	// 只看 EmitEvents，写子会话只看 ChildSessions。机制见 subsession.go。
	ChildSessions *SubagentSessionsConfig
	// Output 结构化回传（T8，nil = 自由文本结论零变化）：子代理面注入
	// spawn_submit 工具，合法提交即收束，canonical JSON 回父。
	Output *SpawnOutput
}

// spawnToolName 父模型见的工具名（= 子 agent Name）。
const spawnToolName = "spawn"

// spawnDesc spawn 工具描述（装配面与 estimateContext 的常驻面估算共用一处
// 字面量——B1 口径补齐）。
const spawnDesc = "派发子代理独立执行子任务（独立上下文，适合勘察/检索/读仓等并行工作），回传结论"

// spawnSchemaTokens spawn 入参 schema 的 JSON 形估算（一次缓存——估算走静态
// 面：构造 spawn 工具本体需建模板 agent，estimateContext 不重复构造）。
var spawnSchemaTokens = sync.OnceValue(func() int {
	b, err := json.Marshal(spawnParam)
	if err != nil {
		return 0
	}
	return estTokens(string(b))
})

// spawnSchemaChars 同形字符数（批 B/D5——breakdown chars 口径）。
var spawnSchemaChars = sync.OnceValue(func() int {
	b, err := json.Marshal(spawnParam)
	if err != nil {
		return 0
	}
	return estChars(string(b))
})

// subEventsOn 全量转发档开启判定（装配态；pump 内事件过滤用）。
func (m *Manager) subEventsOn() bool {
	return m.Opt.SubAgents != nil && m.Opt.SubAgents.EmitEvents
}

// emitSubAgent 子代理内部消息 → EvSubAgent 只读流（H8-2）：text 增量 /
// 完整 tool_call / 工具结果摘要；思考流不转发（不倾倒原则——展开态是折叠
// 日志非逐字动画）。agent = 子代理名（spawn/拓扑子）；calls = 本泵 callID →
// 工具名配对表（tool_result 只带 callID，工具名经此回填——契约语义）。流式
// 变体本分支独占排空（主流不见内事件）；流式 text 累积整段单发（不逐 chunk
// 倾倒事件流）。spawnID = per-invocation 实例键（W-1：后台派生泵必带；
// 同步父泵转发事件无调用标识，传零值——前端回退「归最近」启发式）。
// last 非 nil 时记录末段 assistant 文本（覆盖式——后台泵取结论用，多轮
// 工具循环只留最后一段；**本函数是流的唯一消费者**，关档路径改用
// recordLastText 自行排空——流不可双读）。
// child 非 nil（ChildSessions 开且本次派发已建子会话）= 写子会话：text 消息
// 粒度整段、tool_call 完整入参、tool_result 全文——复用既有契约载荷的字段名
// 承载全量文本（ArgsDigest / Preview 在子会话里不是摘要，语义复用）。child
// 与向父流转发互不影响：后者只看 EmitEvents（usage 上卷同门——父流用量口径
// 不因记录面而变）。
func (m *Manager) emitSubAgent(s *session.Session, fn emitFn, agent string, calls map[string]string, v *adk.TypedMessageVariant[*schema.Message], spawnID string, last *string, child *session.Session) {
	forward := m.subEventsOn()
	switch v.Role {
	case schema.Tool:
		content, callID := drainToolVariant(v)
		ok, digest, _ := mid.ToolResultDigest(content) // 失败信封/非零 exit → 红（与主流 ToolResult 同判定）
		tool := calls[callID]
		if child != nil {
			var cr struct {
				Counts string `json:"counts"`
				Verb   string `json:"verb"`
			}
			_ = json.Unmarshal([]byte(content), &cr) // B4 信封提取（主流 handleOutput 同款）
			child.Record(contract.EvToolResult, contract.ToolResult{CallID: callID, OK: ok, Digest: digest, Preview: content, Counts: cr.Counts, Verb: cr.Verb})
			m.reg.Persist(child) // 工具边界落盘（主流同律：崩溃不丢已完工具轮）
		}
		if forward {
			m.emit(s, fn, contract.EvSubAgent, contract.SubAgentEvent{
				SpawnID: spawnID, Agent: agent, Kind: "tool_result", Tool: tool,
				Text: strutil.Truncate(content, 200), OK: ok,
			})
		}
	case schema.Assistant:
		emitText := func(t string) {
			if t == "" {
				return
			}
			if last != nil {
				*last = t // 末段覆盖（结论=最后一段非空 assistant 文本）
			}
			if child != nil {
				child.Record(contract.EvTextDelta, contract.Delta{Delta: t})
			}
			if forward {
				m.emit(s, fn, contract.EvSubAgent, contract.SubAgentEvent{SpawnID: spawnID, Agent: agent, Kind: "text", Text: t})
			}
		}
		emitCall := func(tc schema.ToolCall) {
			if tc.ID == "" {
				return // 流式碎片（Index 无 ID）
			}
			calls[tc.ID] = tc.Function.Name // 配对表：后续 tool_result 回填工具名
			if child != nil {
				child.Record(contract.EvToolCall, contract.ToolCall{CallID: tc.ID, Tool: tc.Function.Name, ArgsDigest: tc.Function.Arguments})
			}
			if forward {
				m.emit(s, fn, contract.EvSubAgent, contract.SubAgentEvent{
					SpawnID: spawnID, Agent: agent, Kind: "tool_call", Tool: tc.Function.Name,
					Args: mid.ArgsDigest(tc.Function.Arguments),
				})
			}
		}
		if v.IsStreaming && v.MessageStream != nil {
			var text strings.Builder
			for {
				chunk, err := v.MessageStream.Recv()
				if err != nil {
					var wr *adk.WillRetryError
					if errors.As(err, &wr) {
						// 网络容错 ②：重试在途——半截段弃发（重试尝试整段重发，
						// 防子代理卡文本重复；重试通知归父主流，子面不重复发）
						text.Reset()
					}
					break
				}
				if chunk == nil {
					continue
				}
				if chunk.ResponseMeta != nil && forward && spawnID != "" { // B2：子面用量上卷——只随父流转发（EmitEvents）；限后台派生（有 SpawnID 归组）；同步转发无调用标识，无标记 usage 会污染主面口径，不上卷
					m.emitUsage(s, fn, chunk.ResponseMeta.Usage, ctxEstimates{}, spawnID)
				}
				text.WriteString(chunk.Content)
				for _, tc := range chunk.ToolCalls {
					emitCall(tc)
				}
			}
			emitText(text.String())
			return
		}
		if v.Message == nil {
			return
		}
		if v.Message.ResponseMeta != nil && forward && spawnID != "" { // B2：非流式分支，同限后台派生（只随父流转发）
			m.emitUsage(s, fn, v.Message.ResponseMeta.Usage, ctxEstimates{}, spawnID)
		}
		emitText(v.Message.Content)
		for _, tc := range v.Message.ToolCalls {
			emitCall(tc)
		}
	}
}

// 写回聚合围栏记号（H4-2b 提示词约定案：原始字符串不能含反引号，经拼接注入）。
const (
	wsOpen  = "```write-suggestions"
	wsClose = "```"
)

// subInstruction 缺省子提示词（任务载荷解析/工具纪律/结论形态 + 写回聚合
// 产出约定——H4-2b 提示词约定案：子面无数据域写权限，涉及数据变更以写建议
// 清单回传、父用自有写工具代执行走父审批）。
const subInstruction = `你是被父代理派发的子代理，独立执行一个子任务。
请求载荷是 JSON：{"task": 任务描述, "tools": 本次任务声明可用的工具（逗号分隔，可选）, "expect": 预期产物（可选）}。
纪律：
- 只使用任务声明的工具（未声明则不调工具，直接尽力作答）
- 任务所述之外的写操作一律不做
- 你没有业务数据域的写权限（创建/修改需求、文档、配置等）：任务涉及此类
  变更时不要尝试直接写——在结论末尾以 ` + wsOpen + ` 围栏给出写建议清单，
  由父代理代为执行：
  ` + wsOpen + `
  [{"tool": "父代理可用工具名", "args": {该工具完整入参 JSON}}, ...]
  ` + wsClose + `
  tool 名严格按父代理的工具命名；无数据变更建议则不带此块
- 完成后输出面向发起方的结论：结果摘要 + 关键产物路径/指针（如有）；简洁，不复述过程`

// spawnParam spawn 工具入参 schema（tools 逗号分隔——LLM 友好且 schema 面最简；
// background = 后台派生开关 W-2：true 即回 agentId、父回合继续、完成通知回传）。
var spawnParam = schema.NewParamsOneOfByParams(map[string]*schema.ParameterInfo{
	"task":       {Desc: "子任务简报（目标/约束/上下文），子代理独立执行", Required: true, Type: schema.String},
	"tools":      {Desc: "本次任务声明可用的工具名，逗号分隔（可选；装配白名单外的名字不可用）", Type: schema.String},
	"expect":     {Desc: "预期产物（可选，如：路径/清单/结论形态）", Type: schema.String},
	"background": {Desc: "后台派生（可选，默认 false 同步等待）：true = 立即返回 agentId、父任务继续，子代理完成后以通知注入结论——适合长任务且父还有并行工作；等待期间勿轮询勿 sleep", Type: schema.Boolean},
})

// filterSubTools 子面工具筛（spawn/拓扑共用）：白名单 ∩ 全量面；DenyTools
// 装配期硬校验（H9-6）——白名单是可达性闸，DenyTools 是红线第二道闸（应用
// 显式声明数据域写/repo 写，基座无业务域信息不猜 IsWrite）；名单含全量面
// 不存在的名字或与白名单交集非空 = configError（dsh tools.restrict 未知名
// loud validation 同语义，防拼写错静默失效）。
func filterSubTools(ts []contract.Tool, allow, deny []string) ([]contract.Tool, error) {
	if len(deny) > 0 {
		known := map[string]bool{}
		for _, t := range ts {
			if info := t.Info(); info != nil {
				known[info.Name] = true
			}
		}
		denySet := make(map[string]bool, len(deny))
		for _, n := range deny {
			if !known[n] {
				return nil, &configError{"DenyTools 含全量面不存在的工具名（拼写错？）：" + n}
			}
			denySet[n] = true
		}
		for _, n := range allow {
			if denySet[n] {
				return nil, &configError{"子面白名单与 DenyTools 交集：" + n + "——意图冲突，请修正装配"}
			}
		}
	}
	names := make(map[string]bool, len(allow))
	for _, n := range allow {
		names[n] = true
	}
	var out []contract.Tool
	for _, t := range ts {
		if info := t.Info(); info != nil && names[info.Name] {
			out = append(out, t)
		}
	}
	return out, nil
}

// newSpawnTool 构造 spawn 工具（eino tool.BaseTool——与 einoext.Adapt 产物同列
// 直接入 ToolsNode）。ts = 全量工具面（白名单筛选源）；providers = 模型解析。
// W-2 后：外层 bgSpawnTool 按 background 参数分叉——false/缺省走同步链路
// （throttledSpawn[会话域信号量] → spawnFailFeed → agent_tool，H2 语义零变化）；
// true 走 spawnbg.go 后台派生（bg 档子代理懒构造，与同步面共享 subTs 白名单）。
func (m *Manager) newSpawnTool(ctx context.Context, s *session.Session, cfg *SubAgentsConfig, ts []contract.Tool) (tool.BaseTool, error) {
	// 白名单硬筛 + DenyTools 装配期硬校验（子面 = 全量面 ∩ 名单 − 拒绝面）
	subTs, err := filterSubTools(ts, cfg.Tools, cfg.DenyTools)
	if err != nil {
		return nil, err
	}
	// 子模型：覆写键 ?? 父快照；与父同链包装（vision/shape）+ reduction 同挂
	ms := s.ModelSnapshot() // 持锁快照（PUT settings 随时写并发）
	key := cfg.Model
	if key == "" {
		key = ms.Model
	}
	subCM, subSpec, err := m.newShapedModel(ctx, s, key, ms.Effort, "子代理模型", llm.FaceSubagent)
	if err != nil {
		return nil, err
	}

	// T8 结构化回传装配：收束模型包装 + 提示词追加（submit 工具在 buildSub
	// 注面——ctx 信号机制见 spawnsubmit.go）。Schema 根形校验在 NewManager
	// 构造期（fail-fast 与 SessionToolsOff 同位）。captureModel 常挂：同步
	// 档失败信封的 partial 数据源（无信号时零开销直通）。
	subCM = &captureModel{BaseModel: subCM}
	if cfg.Output != nil {
		subCM = &concludeModel{BaseModel: subCM}
	}
	instruction := subInstruction
	if cfg.Instruction != "" {
		instruction = cfg.Instruction
	}
	if cfg.Output != nil {
		instruction += spawnOutputInstruction
	}
	// buildSub 子代理构造闭包（同步 "auto" / 后台 "bg" 两档——bg 档 ArgsForce
	// 拒绝回喂不挂起，hitl fail-closed；白名单/提示词/模型/reduction 全共享）
	window := windowOf(subSpec)
	buildSub := func(bctx context.Context, mode string) (*adk.ChatModelAgent, error) {
		name := spawnToolName
		if run := childRunOf(bctx); run != nil {
			name = run.name // 子会话记录面：每次派发唯一的名 = 父泵采流点的路由键（只影响内部事件的 AgentName，父面工具名不变）
		}
		conf := &adk.ChatModelAgentConfig{
			Name:             name,
			Description:      spawnDesc,
			Instruction:      instruction,
			Model:            subCM,
			MaxIterations:    maxIterations,
			ModelRetryConfig: m.modelRetryConfig(), // 网络容错 ②：与主链同策略
		}
		// T8：结构化回传时 submit 工具随面注入（白名单外专用件，读面零审批）
		face := subTs
		if cfg.Output != nil {
			face = append(append([]contract.Tool(nil), subTs...), &spawnSubmitTool{schema: cfg.Output.Schema})
		}
		if len(face) > 0 {
			// 子代理零审批直执（2026-08-26 裁决，codex 对齐：delegates require
			// approval policy never）：auto/bg 档直落——子代理在父的工具调用内
			// （或后台 goroutine 中）同步运行，中途等审批 = 子任务卡死等人（并行
			// 场景更糟），委派的无人值守价值归零。ArgsForce 参数级强制审批仍先生效
			//（hitl 判定先于 mode 分支，红线「任何拓扑不豁免」）：同步路径中断走
			// 父审批链（CompositeInterrupt 防御）；后台路径 bg 档直接拒绝回喂
			//（fail-closed——挂起无人决议宁可失败）。装配纪律：数据域写与 repo
			// 写工具不进子面白名单。ToolWrap 与主面同序同挂（wrapFace）；auto
			// review 不挂子面（C5——评审历史语境是会话自身，主面专用）。
			subFace, err := m.wrapFace(bctx, face, s, mode, false, false)
			if err != nil {
				return nil, err
			}
			conf.ToolsConfig = adk.ToolsConfig{ToolsNodeConfig: compose.ToolsNodeConfig{
				Tools:               subFace,
				UnknownToolsHandler: newUnknownToolHandler(contractToolNames(face), nil), // 幻觉兜底与主面同策略
			}}
		}
		if mw, err := m.newReductionMiddleware(s, window, false); err != nil {
			return nil, err
		} else {
			conf.Handlers = append(conf.Handlers, mw)
		}
		return adk.NewChatModelAgent(bctx, conf)
	}

	// 模板 agent 仅供 Info 形态（名称/描述/入参 schema）——同步执行体每调用
	// 新建（perCallAgentTool）：eino adk 的 agent 实例态无锁，单实例并发 Run
	// 有数据竞态（chatmodel.go 闭包写实例态，-race 实测，§8.11）；与「assemble
	// 每轮重建」同形态。后台路径本就每调用新建（runSpawnBG → buildSub）。
	tpl, err := buildSub(ctx, "auto")
	if err != nil {
		return nil, err
	}
	info, err := adk.NewAgentTool(ctx, tpl, adk.WithAgentInputSchema(spawnParam)).Info(ctx)
	if err != nil {
		return nil, err
	}
	exec := &perCallAgentTool{buildSub: buildSub, info: info}
	var inner tool.InvokableTool = &spawnFailFeed{inner: exec}
	if cfg.MaxConcurrent > 0 {
		// 会话域信号量（W-2 修正：原 per-Run chan 跨轮后台任务会无界累积）——
		// 同步/后台同一池，同步保留额由 bgGate 保证（见 spawnbg.go）；
		// throttledSpawn.InvokableRun 自包 spawnFailFeed，此处传裸执行体。
		reg := m.spawnReg(s, cfg.MaxConcurrent)
		inner = &throttledSpawn{inner: exec, sem: reg.sem}
	}
	bg := &bgSpawnTool{m: m, s: s, cfg: cfg, inner: inner, buildSub: buildSub}
	if cfg.ChildSessions != nil {
		return &childSessionTool{b: bg}, nil // 同步档子会话记录包装（D12；后台档在 start 内建记录）
	}
	return bg, nil
}

// childSessionTool 同步档子会话记录包装（D12；仅 ChildSessions 开启时套在
// bgSpawnTool 外——Info 透传，父模型见的工具名不变）：同步派发起点建子会话、
// ctx 带句柄信号（子代理构造处取路由名）、返回时写结论。定稿不在本处——
// 父泵可能仍在消费本次派发的转发事件（subsession.go 单写者不变量）。
type childSessionTool struct{ b *bgSpawnTool }

func (c *childSessionTool) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return c.b.Info(ctx)
}

func (c *childSessionTool) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	ctx2, run := ctx, (*childRun)(nil)
	if !isBgArgs(args) {
		ctx2, run = c.b.m.beginChild(ctx, c.b.s, "", args, false, compose.GetToolCallID(ctx))
	}
	out, err := c.b.InvokableRun(ctx2, args, opts...)
	c.b.m.endChild(run, syncChildOutcome(out, err))
	return out, err
}

// perCallAgentTool 同步 spawn 执行体：每调用新建子 agent 再包 agent_tool
// （实例不跨调用共享——竞态根因即共享单例的并发 Run）。Info 形态取自装配
// 期模板一次；模型组件（subCM）仍 assemble 级共享——eino 模型件按可复用
// 设计，测试假模型亦并发安全。
type perCallAgentTool struct {
	buildSub func(ctx context.Context, mode string) (*adk.ChatModelAgent, error)
	info     *schema.ToolInfo
}

func (p *perCallAgentTool) Info(context.Context) (*schema.ToolInfo, error) { return p.info, nil }

func (p *perCallAgentTool) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	sub, err := p.buildSub(ctx, "auto")
	if err != nil {
		return "", err
	}
	at := adk.NewAgentTool(ctx, sub, adk.WithAgentInputSchema(spawnParam))
	it, ok := at.(tool.InvokableTool) // agent_tool 恒为 invokable（直跑 + 中断桥接走此面）
	if !ok {
		return "", fmt.Errorf("agent_tool 未实现 InvokableTool（eino 形态变更，需适配）")
	}
	return it.InvokableRun(ctx, args, opts...)
}

// spawnFailFeed 失败语义包装：interrupt 错误原样穿透（审批/提问续流链路），
// 其余转 errFeed JSON 回喂父模型——显式回传不静默、不杀父运行。
type spawnFailFeed struct{ inner tool.InvokableTool }

func (f *spawnFailFeed) Info(ctx context.Context) (*schema.ToolInfo, error) { return f.inner.Info(ctx) }

func (f *spawnFailFeed) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	out, err := f.inner.InvokableRun(ctx, args, opts...)
	if err == nil {
		return out, nil
	}
	var sig *adk.InterruptSignal
	if errors.As(err, &sig) {
		return "", err // 中断原样穿透（审批/提问续流链路）
	}
	// 终态细分随信封（stop_reason）；partial = captureModel 捕获的末段
	// assistant 文本（设计 §2.3-①——同步档与 bg 档 finishSpawnBG 同语义，
	// 父模型拿到半成品可判补做/放弃）。
	env := map[string]any{
		"ok": false, "error": "子代理执行失败：" + err.Error(),
		"stop_reason": spawnStopReason(err),
	}
	if s := concludeSignalOf(ctx); s != nil && s.partialOf() != "" {
		env["partial"] = spawnPartialPrefix + s.partialOf()
	}
	b, _ := json.Marshal(env)
	return string(b), nil
}

// throttledSpawn 并发限流包装（信号量 per-Run；超限阻塞排队）。
type throttledSpawn struct {
	inner tool.InvokableTool
	sem   chan struct{}
}

func (t *throttledSpawn) Info(ctx context.Context) (*schema.ToolInfo, error) {
	return t.inner.Info(ctx)
}

func (t *throttledSpawn) InvokableRun(ctx context.Context, args string, opts ...tool.Option) (string, error) {
	f := &spawnFailFeed{inner: t.inner}
	select {
	case t.sem <- struct{}{}:
		defer func() { <-t.sem }()
		return f.InvokableRun(ctx, args, opts...)
	case <-ctx.Done():
		return "", fmt.Errorf("spawn 等待并发额度被取消：%w", ctx.Err())
	}
}

// spawn 失败/未提交信封的共用文案（父模型消费的隐式契约——同步档/bg 档/
// Output 档三处信封构造共用同一词，曾三处逐字散落，改一处忘两处即双档信封
// 形态分叉，审查 P2-6）。
const (
	spawnPartialPrefix = "终止前最后一段输出：\n"
	spawnErrNoSubmit   = "子代理未提交结构化结论即结束（须以 spawn_submit 提交）"
)

// windowOf 模型上下文窗口（0/未知 = reduction 只截断不清除）。
func windowOf(spec llm.ModelSpec) int {
	if spec.Limit != nil {
		return spec.Limit.Context
	}
	return 0
}
