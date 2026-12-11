# 04 · 装配

> 全部能力经 `engine.Options` 注入与启停：**四项必填，其余全部可选，nil 即不装配、零行为变化**。应用对基座只装配、不修改——组装根就是构造 `Options` 交给 `NewManager`，构造期定型、运行期不可变。

## 装配面（engine.Options）

| 字段 | 必填 | 说明 |
|---|---|---|
| `Providers` | ✅ | 模型解析（`func() []llm.ProviderSpec`；空清单 = 未配置模型错误面） |
| `Instruction` | ✅ | 系统提示词（`func(SessionBrief) string`——入参含 mode/model/effort/owner/sid，每轮实时注入） |
| `CheckPoints` | ✅ | 检查点存储构造（operator+sid 定位；接口仅 Get/Set） |
| `WorkspaceRoot` | ✅ | 会话工作区根（owner+sid 定位；`WorkspaceKeep` 声明的持久子区保留、其余任务收尾清理） |
| `WorkspaceKeep` | | 任务收尾清理保留的工作区子目录（顶层目录名；空 = 全清。仓挂载类工具族归应用层〔`Tools` 内自装配，v0.3.x 历史实现可取〕，其挂载区经此栏声明持久） |
| `WorkspaceProtect` | | 工作区写保护区（顶层目录名；注入 fsutil/applypatch 写面——delete_file 与补丁目标〔含 Move to〕命中即拒、读面不受影响，非法条目构造期即拒。命令面不在此栏——写的硬约束归 `Sandbox`） |
| `Tools` | | 业务工具面（`func(SessionBrief) []contract.Tool`——入参含会话身份，多租户按 owner 裁剪工具面；nil = 无业务工具。闭包每轮求值、跨会话并发，应快速返回。工具的参数声明可带 JSON Schema 原文 `Schema.Raw`——带原文即富关键字直达模型、入参按原文校验，见下「业务工具」） |
| `ProcessTools` | | 进程级通用件——应用**选择加入**的基座件（时钟/网页抓取等） |
| `SessionToolsOff` | | 排除的会话域工具族（todo/ask/plan/fs/cmd/patch；nil = 全挂零变化，未知名构造期即拒——fail-fast。裁 fs 族 = 放弃 reduction 外置换指针取回——超长工具结果只剩截断头尾） |
| `ToolWrap` | | 工具包装缝（hitl 审批外层，主面与子代理面同挂——调用审计/结果脱敏/动态准入。只能收紧不能放宽：透传保留审批语义；拒绝以 `{"ok":false}` 信封回喂模型） |
| `Hooks` | | 订阅式工具钩子（ToolWrap 之外最外层，主面与子代理面同挂——审计观察/策略拦截零样板订阅。`Pre` 返回 error = 拒绝信封回喂〔只能收紧不能放宽〕；`Post` 收工具原始返回与耗时——审批拒绝的调用也过钩子；Pre panic fail-closed 转拒绝、Post panic 记日志；nil/双空回调 = 零变化。**一次工具调用 Pre 只跑一次**：挂起续流的重放（审批 / 提问 / 计划，任何挂起）不重跑 Pre——Post 仍是两次〔挂起时以 Err=Suspend 观测一次、续流后以终局结果观测一次〕。载荷 `ToolHookCall` 带调用 id `CallID`〔这次调用的 tool call id，与 `tool_call` / `tool_result` 事件的 `call_id` 是同一个键——续流重放、重启后的 checkpoint 重放都是同一个 id；空 = 取不到；唯一性不由钩子面保证，跨消息 / 跨面可能撞名，做键要连 `Sess`〕与上下文回喂口 `AddContext(text)`〔Pre / Post 的回调里都能调，只在回调期间有效、回调返回后再调是 no-op；空 / 全空白忽略；回喂的文本在本轮下一次模型调用前作为一条 user 消息注入〔这批工具结果之后〕、经轮内消息序列入会话历史——史序 = 模型所见；多条以 `\n\n` 连成一条，按调用序排、同一调用 Pre 在前〕。回喂只开给主面——子代理面的调用、拓扑装配的 `AddContext` 为 nil；文本原样，前缀 / 包裹 / 上限 / 落盘归应用；不新增事件、不进会话事件流。边界：挂起前回喂的随执行体丢弃〔Pre 的上下文在审批挂起场景会丢；续流后由终局那次 Post 回喂的照常注入〕；回喂的 user 消息会成为清窗兜底 / 超窗重装配的裁剪点〔与 steering 注入同律〕） |
| `NewModel` | | 模型构造口（缺省 `llm.NewChatModel`；测试注入 `llmtest` 假模型） |
| `ImageResolve` | | 图片引用解析（nil = 图片不可用，含图请求即错误面） |
| `SkillsDir` | | skill 物化目录（`func(SessionBrief) string`——按租户物化不同 skill 包；nil/空 = 不挂 skill middleware） |
| `AgentsMD` | | AGENTS.md 注入清单（`func(SessionBrief) []string` 绝对路径按序注入；nil/空 = 不挂零变化。发现逻辑归应用——ZCode 双层形态即用户级文件先、工作区级文件后进清单；注入纪律归 eino agentsmd 中间件：transient 不入历史、@import 递归、挂 summarization 之后不被压缩） |
| `AgentsMDMaxBytes` | | 注入字节预算（0 = 缺省 32KiB；超限余下文件跳过——防提示词面失控） |
| `ContextBudget` | | 常驻上下文预算告警线（token；0 = 缺省关，`EINO_CONTEXT_BUDGET` 可覆盖——nil 纪律零配置零变化。推荐值 **8192**：Instruction + 常驻工具面〔业务+进程件+会话域件+spawn，名+描述+参数 schema〕合计超线发一张 harness_note〔Kind: budget，含分类账本〕+ 日志、不阻断；会话内只发一次。toolsearch 名单内不计——只有常驻面计费。参数 schema 按模型可见面计——带原文的〔`Schema.Raw`，目前只有 MCP 新面的工具〕用原文、其余用投影 JSON） |
| `Approval` | | 审批配置（写工具名单/动作名/ArgsForce——业务内容；`ArgsForceBy` 为按说话人维度变体〔speakerID 取 ctx Operator=当轮说话人〕——只能收紧，按人豁免不做；`ArgsGrantSource` 为带入参的外部授权咨询〔装配走 `Options.ArgsGrantSource`，引擎绑成会话级闭包注入〕。续流重放只按人的决议、带原文的工具入参不合法不出卡——见下「审批名单」） |
| `ApprovalRouter` | | 审批路由缝（T6 多参与者，nil = 不路由——全员可见谁先点谁决议）：挂起卡生成时裁决「问谁」，`target_id/name` 随卡 + 入会话域 pending target；判据归应用 |
| `DecisionGuard` | | 决议校验缝（T6，nil = 不校验——应用自带认证时零变化）：卡有目标且决议带人时校验一致性，mismatch fail-closed 拒（防越权点批） |
| `ArgsGrantSource` | | 带入参的外部授权咨询（`func(sess SessionBrief, tool string, args json.RawMessage) bool`；nil = 零变化 fail-closed）——只给工具名的旧缝 `WriteGrantSource`（`func(sess SessionBrief, tool string) bool`，v0.6.0 D11；同样 nil = 不咨询）的参数级变体。`args` = 这次调用的入参原文〔模型给的实参逐字，与 `ToolHookCall.Args`、审批观察点 `PermissionRequestEvent.Args` 是同一份；是副本——回调改它影响不到续流与事件〕；规则长什么样、怎么比归应用（各工具入参形状不同，基座不替应用挑字段）。咨询位置同旧缝：会话域授权之后、挂起之前，manual / plan / edit 回落三个分支；`ArgsForce` / `ArgsForceBy` 不被豁免；两个缝都设时任一放行即放行〔先问本缝，放行即短路〕。只在首次调用时咨询——挂起过的调用续流重放只按人的决议、不重算判定，一次调用一次咨询。配套查询面：挂起后 `Session.PendingItemArgs()`（见下「审批名单」） |
| `SubAgents` | | spawn 子代理装配（nil = 不装配 spawn） |
| `Topology` | | 确定性多 agent 拓扑（nil = 单 agent react 主线） |
| `ToolSearchPolicy` | | 动态工具装载（nil = 全量常驻零变化） |
| `Sandbox` | | run_command 沙箱策略（nil = 不沙箱） |
| `SandboxProvider` | | 沙箱后端（nil = OSProvider 平台内建；容器形态注入 `&sandbox.DockerProvider{Image: …}`） |
| `Egress` | | 网络出口校验器（nil = 不预检零变化） |
| `SummarizerFallbackModels` | | 摘要模型 Failover 降级链（空 = 不配降级） |
| `FallbackModels` | | 主对话模型 Failover 降级链（复合键清单；空 = 零变化。重试耗尽按序换备模型、每档各享完整重连预算；切换发 model_change 事件；致命类（401/403）不降级直接停机；子代理/拓扑子面不挂） |
| `Recall` | | 跨会话检索工具 `recall`（记忆拉通道，opt-in——模型可读本 owner 历史会话摘要，新能力面装配即知情决策；false = 不装配零变化） |
| `TurnEpilogue` | | 轮收尾交接钩子（记忆写通道；自然收束每轮触发、载荷与 session_end 同源。应用把摘要追加进 owner 域记忆 markdown、经 `AgentsMD` 清单注入即成读写环——文件格式/脱敏/追加式并发约定见 findings 记忆设计文档，仓外笔记不随仓分发） |
| `TurnBackup` | | 逐轮变更自动备份（`*TurnBackupConfig`，nil = 零变化——ctx 无写上报器、零事件零写盘）：写工具（`apply_patch` / `edit_file` / `delete_file`）经 ctx 上报每笔成功写的前后映像 → 逐笔落进会话域待定稿区 `sessions/<sid>/turn-backups/pending/`（崩溃 / 挂起 / 中断不丢）→ 轮收束定稿（`turn_backup` 事件，备份 id = 事件 ID；审批续流不拆轮）→ `TurnBackups` / `TurnFileChanges` / `RewindPreview` / `ApplyRewind`（文件级撤销）。策略字段：`MaxTurns`（0 = 20）、`MaxFileBytes`（0 = 1 MiB，超限不存内容）、`ShellDiff`（`run_command` 前后工作区 stat 差分——只取路径，回退时列 `bash_ignored`；默认关）、`MaxScanFiles`（0 = 20000）。判定词表对位上游：`external_modified` / `file_read_failed` / `unsupported_checkpoint` / `checkpoint_unreadable`，一个 unsafe 即整体不应用；应用多一道空闲闸；应用时重算计划、补偿日志先行、失败逆序恢复；成功记 `turn_backup_reverted`。语义全貌见 `engine/turnbackup.go` |
| `LifecycleHooks` | | 生命周期钩子（`*LifecycleHooksConfig`，nil = 零变化）：四个触点——`OnSessionStart`〔本会话对象的首个 Run 报 startup / resume、每次压缩后报 compact；返回的上下文原样作为 user 消息入史〔不 Record 事件〕，与可见范围内最近一份逐字相同时不重复追加〕、`OnUserPromptSubmit`〔模型调用前，仅人类输入轮；`Prevent` = 本轮不发起模型请求、以 `Reason` 为回复直接收束，`AdditionalContext` 追加在本轮用户消息之后〕、`OnPermissionRequest`〔审批卡发出前的观察点，只看不可改；载荷 `PermissionRequestEvent{Sess, Req, Args}`——`Req` 是完整聚合卡，`Args` 是与 `Req.Items` 同序同长的逐项入参原文〔第 i 项 = 发起 `Items[i]` 这次审批的工具调用带入的入参；空 = 该调用没带入参；是副本〕，合并卡 N 项一次观察、逐项取用〕、`OnTurnEnd`〔**每个执行体收尾都触发**，`Reason` = natural / interrupted / stopped / error——与 `TurnEpilogue` 的分工：后者只在自然收束触发、是记忆写通道的既有契约；仅 natural 收束可续行〔`Continue` + 非空 `Context`，一个人类轮上限 `MaxStopContinuations`=3〕——续行是系统注入的非人类轮，不经 `OnUserPromptSubmit`、不获 direct-human 权威，且先于 goal 自动续行〕。ctx = 运行取消面（回调期间用户停止即取消、返回值作废）；钩子 panic 由引擎兜底（`OnUserPromptSubmit` panic 按 fail-closed 阻断，其余无效果）。子代理面〔spawn / 拓扑〕不产生生命周期事件；挂起、会话删除、挂起超时不触发 `OnTurnEnd` |
| `FinalGate` | | 收束质量门（`func(SessionBrief) *GateConfig`——按模式/任务形态开门；nil/返回 nil = 零变化。Checkers 为确定性判据（**归应用**——build/test 命令或自包对抗审查），失败回灌重跑（MaxRetries 负数=缺省 2、0=零回灌首验即报错——codex Guardian 普通/cyber 两档对位）、耗尽诚实报错；纯问答会话也会过门，闭包应按形态开门） |
| `Channels` | | 消息渠道装配（nil/空 = 不装配零变化；条目 = `{ID, Model, Sink}`，ID 进程内唯一、Sink 非 nil 构造期校验）。编排面 `Manager.Channels()` 懒建总可用：入站 `Handle` 分流、常驻事件订阅出站、`Approve`/`Answer` 决议续流、`Cancel`/`Push`。渠道协议归适配器——三层结构与接入蓝图见下「渠道接入」 |

## 最小装配

```go
import (
    "context"
    "path/filepath"

    "github.com/jumeng/einox/contract"
    "github.com/jumeng/einox/engine"
    "github.com/jumeng/einox/llm"
    "github.com/jumeng/einox/session"
)

reg := session.NewRegistry(store) // store 实现 session.Store（落盘归应用）

m, err := engine.NewManager(reg, engine.Options{
    Providers:    func() []llm.ProviderSpec { return llm.ResolveMerged(cfg) },
    Instruction:  func(sess engine.SessionBrief) string { return myInstruction(sess) },
    Tools:        func(sess engine.SessionBrief) []contract.Tool { return myBusinessTools(sess) },
    CheckPoints:  func(operator, sid string) engine.CheckPointStore { return myStore(operator, sid) },
    WorkspaceRoot: func(owner, sid string) string { return filepath.Join(dataDir, owner, "workspaces", sid) },
})
if err != nil {
    // 装配错误启动期即拒（如 SessionToolsOff 未知名）——不拖到首会话
}

// 运行面：事件经回调扇出（SSE/WebSocket/CLI 传输归应用；事件同时落会话记录）
m.Run(ctx, sess, userMsg, attachments, func(ev session.Event) { /* 编码转发 */ })
m.Resume(ctx, sess, fn)     // 审批/提问/计划决议后续流
m.FlushQueue(sess)          // 排队消息落回轮
```

提示词拼装的惯用形态：业务职责段（你写）+ `prompts.Coding()`（工作区工具面在场时）+ `prompts.Orchestration()`（spawn 装配时）+ 会话配置段（mode 语义——manual/plan/auto）。

测试注入：`NewModel: llmtest.New(逐轮剧本…).Factory()`（假模型——`*llmtest.Model` 经 `Factory()` 包成 `llm.ModelFactory` 才能注入）即可零真实端点跑通引擎与工具循环，剧本逐轮可注错。

## 自由裁剪

裁剪 = 不注入对应 Options 字段，没有第二套开关：

| 想要 | 做法 |
|---|---|
| 不要子代理 | `SubAgents` 留 nil（提示词不拼 `Orchestration()` 段） |
| 不要沙箱 | `Sandbox` 留 nil（默认即关，opt-in） |
| 不要出口治理 | `Egress` 留 nil |
| 沙箱开 workspace-write | 见下“沙箱装配”——`WritableRoots` + 缓存重定向 `Env` 是保命件 |
| 大工具面瘦身 | `ToolSearchPolicy{DynamicTools: [...]}`——高频件与 ask_user/todo_write/submit_plan 留常驻 |
| 极简装配（纯业务问答） | `SessionToolsOff: []string{engine.FamilyFS, engine.FamilyCmd, engine.FamilyPatch}`——物理移除文件/命令/补丁面；此时 Instruction 勿拼 `prompts.Coding()` 段，且超长工具结果只剩截断头尾（外置换指针经 read_file 取回，fs 族已裁） |
| 常驻面预算告警 | `ContextBudget: 8192`（0 = 关；`EINO_CONTEXT_BUDGET` 可覆盖）——超线一张 harness_note + 日志不阻断，账本口径与瘦身手段见 [03-capabilities.md](03-capabilities.md) |
| 模型不支持函数调用 | `ModelSpec.NoToolCalls: true`——工具面非空即 assemble 期 CONFIG 拒（fail fast，不等首轮端点报错）；不标记零变化 |
| 优雅停机收尾 | `reg.Drain(15 * time.Second)`——取消全部 running 会话并等收尾（终态+检查点+中断注记全落）；应用停机序 = HTTP Shutdown → Drain → store Close |
| 确定性场景多 agent | `Topology{Kind, SubAgents}`（supervisor/deep；默认单 agent） |
| 子代理限权 | `SubAgentsConfig{Tools: 白名单, DenyTools: 硬拒名单}`——交集或含全量面未同名 = 装配期报错（白名单写漏即暴露，fail-fast） |
| 子代理结构化回传 | `SubAgentsConfig{Output: &SpawnOutput{Schema}}`（nil = 自由文本零变化；根形必须 object，**NewManager 构造期拒收**）——子面注入 `spawn_submit`：校验失败信封回喂自纠、合法提交即收束（零空跑模型轮），canonical JSON 回父；未提交/自纠耗尽 = error 终态（带 partial 半成品）不静默降级 |
| 逐轮变更备份 | `TurnBackup: &TurnBackupConfig{}`（nil = 关）——轮末出变更摘要卡的数据面 + 文件级撤销；回退对项目会话（挂载区在 `WorkspaceKeep` 内）与 Keep 子区有意义——非项目会话的工作区一轮一清，轮末文件已不在，预览如实报 `external_modified(missing)` |
| 子代理运行记录面 | `SubAgentsConfig{ChildSessions: &SubagentSessionsConfig{}}`（nil = 关零变化）——每次 spawn 派发（同步 / 后台）经 `Registry.CreateChild` 建一个子会话（kind=subagent、ParentSID=父、不继承历史；只读观察面，永不经 Run 驱动）：子代理对话以标准契约事件记入（`user_message` / `text_delta`〔消息粒度〕/ `tool_call`〔`args_digest` 承载完整入参〕/ `tool_result`〔`preview` 承载全文〕/ `error` / `session_end`），父流记 `subagent_spawned` / `subagent_stopped`（`status` = completed / failed / cancelled；lost 不落流——`Manager.SubagentRuns(sid)` 按「已派发、无 stopped、本进程不在册」合成）。`execution_id` = 进程域前缀 + spawn 短键（重启前后必不同——停止类寻址的身份依据），`parent_tool_call_id` 两档都带。子会话不进 `List` / `Search` / `ListAll` / `SidesOf` / recall，随父删除与 TTL；`RecoverInterrupted` 跳过它。与 `EmitEvents` 可独立组合：向父流转发 `EvSubAgent` 只看 `EmitEvents`，写子会话只看 `ChildSessions`；仅开记录面时消费闸只接 spawn 子代理事件（拓扑子代理的输出路径不变）。语义全貌见 `engine/subsession.go` |
| 工具输出契约 | 工具实现 `contract.OutputContract`（可选接口 `OutputSchema()+Render()`，未实现零变化）——装配期探测最内层包装：成功路径 schema 校验（required 在场，含嵌套 object/数组元递归）、Render 产出模型可见投影（大 JSON 工具只回喂渲染视图） |
| 默认界面（web/TUI） | `ui.New(m, ui.Config{Authorize})` → http.Handler（回放+交互+live；应用不 import 不进构建）；`ui.TUI(m, sid)` 终端回放浏览器（进程内零协议层，SSH/loong64）。装配先例同 channels/。**Authorize nil = 含控制端点全开放——生产暴露必配鉴权缝** |
| 消息分流（渠道/ui 共用） | `m.Dispatch(s, actor, text, atts, mode)`——空闲起轮（actor 无条件设当轮说话人，nil 清陈旧归属）/运行中转排队署名/首见名册登记；`ChannelGateway.Handle` 与 ui run 端点同源编排（返回 queued = 转排队） |
| 基座件按需 | `ProcessTools` 只放你要的（时钟/网页抓取各自独立构造） |

**沙箱装配**（OS 后端 = re-exec 哨兵协议——应用 main 需挂 `sandbox.RunHelper` 钩子，装配期经沙箱 Provider 探测，内核不可用启动告警；`SandboxProvider` 注入容器等后端时无哨兵依赖；部署前提与平台限制见 [05-sandbox.md](05-sandbox.md)）：

```go
Sandbox: &sandbox.Policy{
    Mode:          sandbox.ModeWorkspaceWrite, // readonly / workspace-write / danger-full-access
    Network:       true,   // 断网档下依赖安装必死且模型无法自纠——内网形态须配 on
    EnvMode:       sandbox.EnvMinimal,         // 环境白名单——凭据面默认不进围栏（缺省 inherit 全继承）
    WritableRoots: []string{cacheDir},          // 围栏内 HOME 不可写——缓存必须落在可写根
    Env: []string{                              // 缓存重定向（不重定向 go build 硬失败无回退）
        "GOCACHE=" + cacheDir + "/go-build",
        "GOMODCACHE=" + cacheDir + "/go-mod",
        "npm_config_cache=" + cacheDir + "/npm",
    },
}
```

容器形态：`SandboxProvider: &sandbox.DockerProvider{Image: "golang:1.26"}`——策略翻译进容器参数（三档挂载映射/断网/可写根/ro 子挂载回盖）。

**出口治理**：`egress.New([]string{"10.0.0.0/8", ...})`——私网默认阻断（RFC1918 等）+ CIDR 白名单即工作面，`web_fetch` 前置与 `run_command` 命令串预检共用同一校验器。白名单缺失是否拒绝启动由应用装配层决定（防“开了开关忘了白名单”）——基座只在 CIDR 非法时返回 error。

**极简编码装配**（profile 推荐——被验证过的装配姿态，Pi Terminal-Bench 2.0 同款模型极简 harness 打平的背书；与上行「极简装配（纯业务问答）」语义相反：**裁交互三件保执行三件**，勿混用）：

```go
// 编码形态的极简 profile：todo/ask/plan 是交互卡（单用户 CLI 形态常冗余），
// fs/cmd/patch 是执行面（read/write/edit/bash 的 einox 对位）——保执行裁交互。
SessionToolsOff: []string{engine.FamilyTodo, engine.FamilyAsk, engine.FamilyPlan},
```

- 大业务面配 `ToolSearchPolicy`（常驻只留高频件）——与 toolsearch 行「ask_user/todo_write/submit_plan 留常驻」的取舍：那是全量装配下的建议，本 profile 已裁三件不适用，非矛盾；
- Instruction 用短形态（业务职责一段即可）——验证纪律靠 `FinalGate` 判据而非提示词堆叠，**极简不等于无门**；
- `AgentsMDMaxBytes` 收紧（如 8192 字节）；
- 描述纪律（对位观察）：工具描述 3–6 行讲清「何时用/语义边界」即可，**不写 few-shot 示例**（前沿模型训练时见过同形 schema）；审计方法 = 逐 `InferTool` 描述过 `estTokens`，>100 token 复核指引密度；`ContextBudget` 上线后超线账本自动可见。

## 扩展业务能力

### 1. 业务工具：实现 contract.Tool

```go
type createOrder struct{ dep MyDeps }

func (t *createOrder) Info() *contract.ToolInfo {
    return &contract.ToolInfo{
        Name: "create_order",
        Desc: "创建订单（批量）……",
        Params: &contract.Schema{Type: "object", Properties: map[string]*contract.Schema{
            "title": {Type: "string"},
        }, Required: []string{"title"}},
        Behavior: contract.BehaviorWrite, // 展示语义（探索/更改/终端分组）
    }
}

func (t *createOrder) Invoke(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
    // 业务性失败：{"ok":false,"error":…} 回喂模型自纠（Go error 会终止整轮）
    // 需要挂起交互（审批同构）：return nil, &contract.Suspend{…}
}
```

要点：工具实现**不落审批语义**——写面审批由基座组装期 `hitl.WrapTools` 统一包装；批量优先、确定性部分（校验/ID 生成/抽取）在工具内部完成不经 LLM。Suspend 的自定义 `Info/State` 类型须先经 `einoext.RegisterSuspendState[T]()` 注册（checkpoint gob 序列化义务——业务不 import eino 即可满足，未注册首个挂起即报错）。

**参数 schema 的两个面**：`contract.Schema` 上的字段是投影，给按字段子集消费的面（没带原文的工具的入参校验、auto 档评审载荷）；可选的 `Raw`（`json.RawMessage`，`json:"-"`——不进 JSON，`Schema` / `ToolInfo` 的 JSON 形状不变）是 JSON Schema 原文，非空时给两个面：①**模型可见面**——`tools.ParamsOf` 优先取原文，`oneOf` / `anyOf` / `$ref` / `$defs` / `format` / `pattern` / `default` / `const` / type 数组 / 非字符串 enum 等富关键字直达模型（原文解不出回落投影、不返回 nil）；②**入参校验**——`mid.Validate` 按原文校验、取代投影子集（原文里的 `required` / type 数组 / `additionalProperties` 都是真的；文案对位上游，如 `$.x must be string`，至多 20 条），写工具的入参不合法在审批之前就回喂、不出卡（见「审批名单」）。目前只有 `einoext.NewMCPFaces` 的工具由基座登记原文（并做根层归一：根层 `type` 缺省补 `object`）——原文是 MCP 客户端解码后的那一份，不是 server 线上原文；业务工具经 `tools.SchemaOf` / `InferTool` 来的 `Raw` 恒空，模型可见面与校验面都是投影（入参面不校验 `required` 的既有裁决不变）。

### 2. 审批名单（业务内容）

`Approval: hitl.ApprovalConfig{…}` 定三件事：哪些工具算**写**（进审批矩阵）、各工具审批动作名、**ArgsForce 名单**（如“置完成”“commit”——任何模式/任务期授权不豁免，人工逐次批准）。三档会话模式（manual 逐写审批 / plan 计划卡 / auto 直过）由引擎按模式包装，名单不变。

**外部授权咨询**（会话域授权之后、挂起之前）：`ApprovalConfig.ArgsGrantSource func(tool, args string) bool`（带入参——装配走 `Options.ArgsGrantSource`）与只给工具名的旧缝 `WriteGrantSource`；nil = 不咨询，fail-closed；返回 true 放行本次。两个缝取并集（先问新缝、放行即短路）。规则存储 / 匹配 / UI 归应用。只读白名单命令在 `ArgsSkip` 就直落，到不了授权面；子代理面（spawn auto / bg、拓扑子 auto）同样绑了缝，但 auto / bg 档首分支直落、缝零调用。

**挂起项入参可查**：发卡时引擎把「挂起项 item_id → 入参原文」登记到会话——`Session.PendingItemArgs() map[string]string`（键与 `PendingItemTools()` 相同；是副本），给「本项目始终允许」这类按入参建规则的决议端点用。随会话记录落盘（`pending_args`，重启续接后带回；入参原文只在挂起期间在盘上——与 checkpoint 里挂起保存态的是同一份原文），换卡 / 超时 / 续流三处清挂起点一并清空；升级前落盘的挂起记录读出空映射、不报错；Fork 不带。入参原文不进事件载荷——事件面照旧只出 `plan[].summary` 摘要。

**续流重放只按人的决议**：审批包装发起的挂起，Resume 重放同一次调用时不重算判定（`ArgsForceBy → ArgsForce → ArgsSkip → needsApproval` 只在首次调用求值）——挂起期间变松的授权（会话域写授权、授权缝放行、换档到 auto / guarded、`ArgsSkip` 放行、强制判定被撤、plan 轮与任务期授权）不会让被拒的调用执行：批准即执行，拒绝或无决议回喂拒绝信封。只能收紧的面（`ToolWrap` / `Hooks` / auto 档评审）在审批包装之外，重放时照旧重算。

**入参按原文 schema 在审批前校验**：参数声明带原文（`Schema.Raw`，见「业务工具」）的工具，审批包装在首次调用判定之前预检入参——不合法（漏必填 / 类型错 / 声明了 `additionalProperties:false` 还带多余键……）直接回喂 `参数校验未过：…`，不进判定、不挂起、不到工具，模型自纠。评审包装与 `Hooks` 在审批包装之外：这类调用在 auto 档（评审开着）仍会先过一次评审模型、Pre 钩子照样触发。坏 JSON 入参不归预检拦（照旧走审批，批准后报「参数不是合法 JSON」）。无原文的工具不预检。

### 3. 提示词与 skill

- `Instruction` 回调拼装你的业务职责段 + 基座通用段（`prompts.Coding()` / `Orchestration()`）+ 模式语义段；
- `SkillsDir` 指向你的 skill 物化目录即启用 skill middleware（SKILL.md 按 agentskills.io 标准自动发现；物化/分发归应用）。

### 4. 外部生态

`einoext.NewExtTools(dir, einoext.MCPSpec{URL: …, Cmd: …})` 接入 eino-ext 官方组件与 MCP 远端件（`mcp_*` 前缀；写面语义未知 fail-closed——建议按写审批）。

### 5. 子代理白名单

`SubAgents.Tools` 只列读面与工作区探索/验证件；数据域写、挂载/采集类业务件进 `DenyTools`——子代理只读探查，数据变更以建议清单回传、父用自有写工具代执行走既有审批。并发上限 `MaxConcurrent` 照看 LLM 端点压力（超限信号量排队不失败）。

### 6. 渠道接入（消息渠道三层）

三层结构（对标 llm 供应商「内置目录 + 自定义」，详见 [03](03-capabilities.md) 渠道三层）：**① 机制核** `engine/channel.go`（`Manager.Channels()` 编排泵——渠道无关）；**② 官方通用件** `channels/feishu`（飞书）、`channels/voice`（语音占位）；**③ 业务自定义渠道**（长在业务仓）。

名词对照：渠道件以国内品牌 feishu 命名；Lark 为同一产品的海外品牌，`larksuite` 是其 GitHub org 与依赖溯源主体名（SDK import path 由此而来）。当前实现走国内域，接海外域属端点配置扩展，不产生第二个渠道件。

### 7. 会话派生（分叉 / 辅助对话）

- **全量分叉** `Registry.Fork(owner, sid)`：复制当前完整态生成新会话（血缘 note + spill 整目录复制）；**锚定分叉** `Registry.ForkAt(owner, sid, anchor)`：anchor = 某条 `session_end` 事件 ID，从该轮边界岔出（事件/历史/账目截至锚；anchor=0 即全量）。UI 取锚点 = 轮末事件（自然收束与错误轮终均可）。
- **辅助对话** `Registry.Side(owner, sid)`：继承主会话历史快照的轻量会话（父 running 时可开——「主任务执行中问快速问题」）；工作区/外置域共享父域（side 轮末不清、父删除级联关闭）；`Registry.SidesOf(owner, sid)` 列 side（UI 寻址）；`SessionBrief.ParentSID` 供 Instruction/工具面按 side 形态裁剪。生命周期细则见 [03](03-capabilities.md) Side 行。

**飞书开箱装配**（`channels/feishu`，长连接模式——免公网回调与签名验证）：

```go
bot := feishu.New(feishu.Config{AppID: appID, AppSecret: secret, Model: "deepseek/deepseek-chat"})

m, err := engine.NewManager(reg, engine.Options{
    // …四项必填照常…
    Channels: []engine.ChannelConfig{{ID: bot.ID(), Model: "deepseek/deepseek-chat", Sink: bot}},
})
if err := bot.Start(m); err != nil { /* 凭证/构造错误启动期即拒 */ }
defer bot.Close() // 停机序：HTTP Shutdown → bot.Close → Channels().Close → Drain → store Close
```

用户在飞书里 @机器人（或单聊）即成会话（chat_id ↔ 会话绑定，重启找回）；审批/提问卡带交互按钮，决议回写续流；文本增量聚合节流更新卡片。

**自定义渠道指南**（③ 层——实现两个面即成）：

| 面 | 实现 |
|---|---|
| 出站 | `engine.ChannelSink`：`Deliver(b ChannelBrief, ev session.Event)`——事件 → 渠道消息渲染发送（单会话串行投递；慢消费自行节流，基座侧水位+间隙/静默双路补投兜底） |
| 入站 | 持有协议收发循环，用户到达时调 `gw.Handle(engine.InboundMsg{Channel, Chat, Owner, Text, …})`（空闲起轮/运行中排队自动分流）；挂起答复调 `gw.Approve(sid, itemID, decision)` / `gw.Answer(sid, decision)`；打断/停止调 `gw.Cancel(channel, chat)`；主动通知 `gw.Push(channel, chat, text)` |

**实时语音渠道蓝图**（流型——媒体处理全在适配器，引擎只见文本轮次）：音频流 → 转写分段 → `Handle`（每段一轮）；`text_delta` 增量 → 流式合成 → 音频出站；用户开口打断 → `Cancel`；提问挂起 → 问题经合成念出 → 口头回答转写 → `Answer`；挂断 → 会话终态。转写/合成供应商口已占位（`channels/voice` 的 `Transcriber`/`Synthesizer`——零实现，格式与分段策略待首个实现定稿）。

## 业务侧边界守卫

“业务 0 import eino”是架构验收线，守卫放业务仓（检查的是 eino 这个固定名字，与业务仓自己叫什么无关）。任一业务仓在仓根放一个测试文件即可：

```go
func TestNoEinoImports(t *testing.T) {
	// root 指向业务仓根（按测试文件所在目录调整相对层级）
	cmd := exec.Command("go", "list", "-test", "-f",
		"{{.ImportPath}}\t{{range .Imports}}{{.}} {{end}}", "./...")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("go list 失败: %v", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		pkg, imports, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		for _, imp := range strings.Fields(imports) {
			if strings.HasPrefix(imp, "[") {
				continue // go list -test 的测试变体引用（[pkg.test]），非真实 import
			}
			if imp == "github.com/cloudwego/eino" || strings.HasPrefix(imp, "github.com/cloudwego/eino/") {
				t.Errorf("业务禁直接依赖 eino：%s → %s（只应 import 基座契约面）", pkg, imp)
			}
		}
	}
}
```

配套的 `-test` 注意点：`go list -test` 会输出 `[pkg.test]` 形式的测试变体引用，属输出格式而非真实 import，跳过以 `[` 开头的项即可。基座侧的反向边界（einox 不依赖任何业务模块）由 einox 仓自己的依赖白名单守卫承担，业务仓无需关心。
