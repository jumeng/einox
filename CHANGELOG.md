# Changelog

einox 版本日志。v0.5.0 起发布时实时维护；更早四版于 2026-09-07 回溯补档——v0.2.0/v0.4.0 为 tag 注文原文搬运（零转述失真），v0.1.1/v0.3.0 为区间提交提炼（无版本说明原文，细节以 git log 区间为准）。

## v0.11.0（2026-12-08）

自 v0.10.0（2026-12-07）以来 5 个提交（含 CHANGELOG 两笔）、28 文件 +4.8k/−145。版本主线：**子会话记录缝（`SubAgentsConfig.ChildSessions`——einox-work D12 基座缝）与逐轮变更备份缝（`Options.TurnBackup`——einox-work D2 基座缝）**。两缝各自 additive、nil 即零行为变化；既有 API 零破坏（`applypatch.applyOps` 为包内函数，公开的 `Apply`/`ApplyMounts`/`ApplyDry` 签名不变）——消费者零改动升级。

### 新增：子会话记录缝（engine/subsession.go + session——`SubAgentsConfig.ChildSessions *SubagentSessionsConfig`）

- **每次 spawn 派发记成子会话**（同步 / 后台两档；执行核不变——仍是内联 adk 子代理）：经 `Registry.CreateChild(owner, parentSID, title, model)` 专用构造路径建 kind=subagent 的会话（`ParentSID`=父、**不继承历史**、与 side 同享父工作区、不触发 `Create` 的清道夫）；子代理对话以标准契约事件记入——`user_message`（任务载荷）/`text_delta`（消息粒度）/`tool_call`（`args_digest` 承载**完整入参**——语义复用）/`tool_result`（`preview` 承载**全文**）/`error`/`session_end`，与正常会话同形，子会话面板走既有 `SessionPane` 通路。
- **父流两个生命周期事件**（`contract.EvSubagentSpawned`/`EvSubagentStopped`，只受 `ChildSessions` 门控）：spawned 载荷 `child_session_id`/`agent_id`（spawn 短键 `sp<N>`）/`execution_id`（**进程域前缀 + 短键**——短键重启归零会撞号，执行标识重启前后必不同，是停止凭据的身份依据）/`agent_type`/`title`/`prompt`/`background`/`parent_tool_call_id`（两档都带：eino 工具节点把调用 id 放进 ctx，`compose.GetToolCallID` 可取）；stopped 载荷 `status` 用归一词表 completed|failed|cancelled（对位上游 completed|failed|stopped|killed）+ `error`/`partial` 摘要。**lost 不落流**：`RecoverInterrupted` 跳过 kind=subagent 的记录，`Manager.SubagentRuns(sid)` 按「已派发、无 stopped、本进程不在册」合成。
- **采流闸成体系**：子代理内部事件要到达父泵，须 agent_tool 转发——转发闸（`ToolsConfig.EmitInternalEvents`）随 `EmitEvents ‖ ChildSessions` 开启；泵的消费闸分档——`EmitEvents` 一律消费（既有不变），**仅 `ChildSessions` 时只消费路由得到的 spawn 子代理事件**（每次派发一个唯一子代理名，经 ctx 信号带到子代理构造处；拓扑子代理的输出是父运行共享状态的一部分，记录面不改变其既有路径——差分实测后收窄）。闸内两路各受各的门控：向父流转发 `EvSubAgent` 与 usage 上卷只看 `EmitEvents`（原条件 `spawnID != ""` 在记录面单开时会上卷、污染父流量口径——改挂转发路）。
- **单写者不变量**：后台档由派生泵 goroutine 采流、`finishSpawnBG` 同 goroutine 定稿；同步档由父泵采流（工具调用并行执行、父泵是流的唯一消费者），**工具 goroutine 只写结论不定稿**——定稿推迟到父流 `tool_result` 入流之后（否则 `session_end` 会写到子会话正文之前），执行体收尾兜底。
- **可见性与生命周期**：子会话不进 `List`/`Search`/`ListAll`/`SidesOf`/recall 检索面（`ListPersistedRecent` 自新往旧取够 n 个非子会话）；随父删除级联（内存与盘面两路）；TTL **随父不随己**（父过期随删、孤儿按己回收）；`SessionListItem`/`SessionBrief` 暴露 `kind`（side 带 `kind=side` 与 `parent_sid`，普通会话零字节增量）。
- 装配文档 `docs/04-assembly.md` Options 表与「自由裁剪」表补行；`docs/03-capabilities.md` 事件族表登记两个新事件。

### 新增：逐轮变更备份缝（engine/turnbackup.go + engine/rewind.go——`Options.TurnBackup *TurnBackupConfig`）

- **采集面**：写工具经 ctx 上报（`contract.WriteReporter{Write, Shell}`，零 eino；`beginTurn` 注入——审批续流后工具以新 ctx 重放，续流体同样在上报）。`apply_patch`（落盘段全部成功后逐文件上报，复用事务回滚留底；改名=删旧+建新两条；失败/回滚/`dry_run` 不进备份）、`edit_file`、`delete_file` 接入；**二进制闸**（含 NUL/非法 UTF-8 不存内容——JSON 字符串化会把非法字节换成 U+FFFD，静默损坏备份）与单文件上限在上报器统一判。
- **「轮」跨执行体**：待定稿区挂会话域（`sessions/<sid>/turn-backups/pending/`，一笔一文件即时落盘——崩溃/挂起/中断不丢已发生的写）；挂起体不 settle，收束体把此前全部待定稿写并入**同一份**备份（审批续流不拆轮）；定稿点=一切终态翻转点（`settleTurn` 在 `session_end` 之前、`interruptUnlessStopped`、挂起超时、忽略提问、`finishOf` 兜底）；新人类轮起点清崩溃遗留；bg spawn 上下文不注入（不产备份）。
- **定稿与查询**：`turn_backup` 事件（载荷 `files`/`additions`/`deletions`/`items[{path, additions, deletions, write_count, tool_names}]`；**备份 id = 事件 ID**）→ 清单落 `turn-backups/<id>/manifest.json`（逐路径首写前/末写后全文 + sha256 + hunk）。`Manager.TurnBackups(sid)`/`TurnFileChanges(sid, ids...)`（Review 的 hunk 数据源）。
- **行级 diff**：新包 `internal/linediff`（Myers O(ND)+公共前后缀剥离，`MaxEdits=1000` 超限降级为多重集计数；统一 diff hunk 对位上游 structuredPatch `{oldStart, oldLines, newStart, newLines, lines[]}`）。
- **预览/应用（文件级撤销）**：判定词表对位上游——`external_modified`（当前 sha256 对备份 after，文件缺失记 `missing`）/`file_read_failed`（含路径解析变化、目录真实路径变化、越界）/`unsupported_checkpoint`（前后内容未存）/`checkpoint_unreadable`（清单不可读逐条判，不拖垮整次预览）；`checkpoint_missing` 保留不产生；`canApply` 全有或全无。**应用比上游多一道空闲闸**（`StateEnded|StateError` 之外拒），应用时**重算计划**（不信任缓存的预览）、补偿日志先于第一次写落下、失败按日志逆序恢复（当前态已与日志一致的目标跳过——写失败的那个目标没被动过）、崩溃残留日志由下次进入备份面收拾；成功记 `turn_backup_reverted{ids}` 并标清单 `reverted`。
- **shell 改动（扩展，默认关）**：`ShellDiff`——`run_command` 前后工作区 stat 差分只取路径 → 进摘要、回退时列 `bash_ignored`（上游该判定实际不可达）；挂载项目显式解析真身再扫（`WalkDir` 不进符号链接——整域快照「跳过符号链接」的先例不能照搬）；`MaxScanFiles`（缺省 20000）与 2 秒预算超界即放弃本次探测。与工具写交叉（不论先后）=`unsupported_checkpoint`（fail-closed）。
- **保留策略**：`MaxTurns`（缺省 20）每次定稿后裁剪最旧；定稿/预览/应用/裁剪同一把会话域锁（在途应用不被裁剪打断）。

### 修复

- **`briefOf` 不再重建已清的会话工作区**（既有缺陷，einox-work 打开逐轮备份后其桥测试在 `-count` 加压下 17/40 撞目录清理才暴露）：`settleTurn` 先 `wipeWorkspace`、后 `turnEnd`（D10 `OnTurnEnd` 载荷经 `briefOf` 取概要），而 `briefOf` 经 `workspaceOf`（惰性建目录）取工作区相对路径——每次自然收束都把刚清掉的工作区目录重建回来（空壳 `workspaces/<sid>/`），晚到的建目录写还会与调用方的目录清理相撞。现 `WorkspaceRel` 直赋（恒 `.`），不经 `workspaceOf`；需要目录的调用方（工具面/快照/备份）自行创建。回归 `TestBriefOfDoesNotRecreateWipedWorkspace`（旧码红/新码绿）。
- `linediff.Multiset` 增删计数符号（设计期原型后的单元测试抓出）；清单加载按请求 id 过滤时「找到即摘除」使过滤提前失效（多备份场景才暴露）——两处都在落地前修正，无已发布行为受影响。

### 边界与登记差异

- **子会话**：行/目录状态 `running` 恒 running（waiting/blocked 无产生面）；思考流不进子会话、助手文本按消息粒度；`subagent_message`/resume/`outputFile`/时长与 token 合计不做；stopControl 仅后台档（同步档的停止=停父轮）；`subagentType` 恒 `spawn`；子会话 model-io 不按子会话落（共享父 recorder）；工作流车道 actor 会话不进 subagents 目录。**观察项**：全量转发档 `EmitEvents` + `Topology` 会截掉拓扑子代理消息（含转回 supervisor 的一对调用）——既有行为、无测试覆盖、einox-work 未用拓扑，本版不改。
- **逐轮备份**：覆盖面比上游宽（`apply_patch`/`delete_file` 产生备份、bash 改动经 stat 差分进摘要）；目录整删/符号链接删除/二进制/超限文件不可回退；改名按「删旧+建新」两路径；无 Reapply；后台续跑的命令改动与 `background=true` 立即返回的任务不追踪；挂起超时/忽略提问的轮同样定稿；同路径多笔写按净差异存；`Fork` 不随行清单（工作区不随行，分叉体事件流里的 `turn_backup` 指向空清单）。**非项目会话的工作区一轮一清**——轮末文件已不在，逐轮回退对项目会话与 Keep 子区有意义。

### 验证

- 子会话缝：`engine/subsession_test.go` 14 件 + `session/subagent_test.go` 5 件——同步/后台端到端与冷读、**并行同步派发不串**（回声子模型，`-count=60 -race`）、仅记录面零落穿（golden）、两开关同开、usage 不因记录面上卷、拓扑差分（开关开/关的父历史与事件序逐项一致）、取消/父轮取消/失败/重启 lost、父删时后台在跑、级联删除、列表与检索排除、TTL 随父、开关关零变化（`SessionListItem` 普通会话 JSON 无 `kind` 键）。
- 逐轮备份缝：`engine/turnbackup_test.go` 15 件——跨审批挂起/续流单份备份、三工具、停止/超时定稿、wipe 后 missing、六判定、失败补偿、残留日志收拾、保留裁剪、shell 差分四序与超界、路径篡改、清单不可读、二进制/超限、开关关零变化；`internal/linediff` 5 件。
- 全量门 `go build ./... && go vet ./... && go test -race -count=1 ./...` 七跑全绿（两缝各两跑 + 终版三跑，26 包）；linux/windows 交叉编译过；gofmt 干净。

## v0.10.0（2026-12-07）

自 v0.9.1（2026-12-07）以来 3 个提交（含 CHANGELOG 一笔）、15 文件 +4069/−23。版本主线：**MCP 多 server 装配面（`einoext.NewMCPFaces`——einox-work D14 基座缝）与生命周期钩子缝（`engine.Options.LifecycleHooks`——einox-work D10 基座缝）**。纯 additive、nil/零值即零行为变化：legacy `NewExtTools*` 路径（单 server、`mcp_<tool>` 命名、包级缓存）行为与命名零变化（仅补 nil-face 守卫）；`Options.LifecycleHooks` 为 nil 时引擎行为与 v0.9.1 一致；`contract`/`workflow` 零改动。机制与内容分离：连接/缓存/状态机/生命周期触点/续行决策在基座，配置落盘、信任判定、执行器、审批口径、UI 投影全在应用（设计件 `findings/2026-12-07-mcp-faces-design.md`、`findings/2026-12-07-lifecycle-hooks-design.md`，仓规不入分发）。

### 新增：MCP 多 server 装配面（einoext/mcpfaces.go）

- **`NewMCPFaces(ctx, specs []MCPSpec, cfg ExtConfig) (*MCPFaces, error)`**：实例化、不走包级全局缓存。构造即完成首轮连接（同步：各 server 并发拨号、各自超时，等全部落定或 ctx 到期）；error 只留构造级失败（空名/重名——Status 以名为键，重名无法表达，整批拒绝零副作用），逐 server 的连接失败进 Status、单个失败不拖累其余。`cfg` 为与 `NewExtToolsWith` 同一的配置入口，本面不触发任何本地执行（`OperatorSandbox`/`OperatorProvider` 不参与）。
- **`(*MCPFaces)` 四法**：`Tools()`（模型可见工具快照，按 specs 顺序拼接各 connected server；跨 server 撞名后写覆盖、位置随首现——对位上游 `ToolRegistryImpl.register` 的 Map 语义；Close 后恒空）/`Status()`（键=`MCPSpec.Name`）/`Reload(ctx, specs)`（差量重装，对位上游 `connectConfiguredServers`：配置未变的保留连接、变了的断开重连、不在新批里的断开移除；Close 之后返回 `ErrMCPFacesClosed`）/`Close()`（关闭全部连接并回收 stdio 子进程，并发、幂等）。
- **`MCPSpec` 扩展九字段**：`Name`（Status 键、工具名组分；MCPFaces 必填）/`Args`（MCPFaces 里 `Cmd` 只当可执行文件——原样，含空格的路径可用，带参走 `Args`；legacy 仍按空白切分 `Cmd`）/`Env`（追加在 `os.Environ()` 之后、同键覆盖）/`Dir`/`Headers`/`Transport`（`MCPTransportStdio|SSE|HTTP`；空=推断：`Cmd`≠""→stdio，否则→sse）/`TimeoutMs`（连接握手/工具列举/工具调用统一超时，≤0=30s）/`Disabled`/`Trusted`。原 `URL`/`Cmd` 两字段用法不变。**`Trusted` 零值 fail-closed**：不受信任约束的来源（如用户级配置）由装配方显式置 true，信任判定每次 `Reload` 重判（不缓存）。
- **工具面自建 `contract.Tool`**（`mcpFaceTool`，不经 eino-ext `GetTools`——其丢弃 `_meta`、无改名口、`isError` 返回 Go error）：工具名 `mcp__<server>__<tool>`（对位上游双下划线；sanitize=非 `[a-zA-Z0-9_-]` 换 `_`、连续 `_` 折叠）；成功输出=上游 `McpToolOutput` 形状（模型与 UI 同一份投影，image/audio 块换占位文本块），工具报错（`isError`）/超时/传输失败=基座失败信封（`ok:false`），不返回 Go error；工具结果上限 50_000 字节（上游 `maxModelBytes`）；`_meta.ui.visibility` 不含 `model` 的工具不进契约；`_meta.timeoutMs` 覆盖单工具超时（钳制 1s~30min）。
- **状态与失败类别**：状态六值 `MCPStatusConnecting|Connected|Disabled|Disconnected|Failed|Untrusted`；失败类别七值 `MCPFailureConfigInvalid|ProcessStartFailed|NetworkUnreachable|ConnectionTimeout|ProtocolNegotiationFailed|ToolListFailed|UnexpectedDisconnect`（基座可判定的子集，字面量对位上游 `MCP_SERVER_FAILURE_KINDS`；其余归应用映射）。`tools/list_changed` 通知后后台重拉工具表；stdio 子进程 stderr 尾部留存 2 KiB 作连接失败诊断；库内 logger 一律静音（HTTP 监听重连每秒一条 slog，不外溢到应用 stderr——失败统一经 Status 面可见）。

### 新增：生命周期钩子缝（engine/lifecycle.go——`Options.LifecycleHooks *LifecycleHooksConfig`）

- **四触点**：`OnSessionStart`（本会话对象的首个 Run 报 startup/resume、每次压缩后报 compact——摘要成功与清窗兜底都触发；不可阻断；返回 `Context` **原样**作为一条 user 消息入会话历史，不 Record 事件，与可见范围内最近一份逐字相同则不重复追加）/`OnUserPromptSubmit`（模型调用前；仅人类输入轮触发，系统注入轮——goal/notify/钩子续行——不触发；`Prevent`=本轮**不发起模型请求**、以 `Reason` 作为本轮回复直接收束；`AdditionalContext` 追加在本轮用户消息之后入史）/`OnPermissionRequest`（审批卡发出前的纯观察点：不可否决、不可改卡、不可应答——ask/plan 挂起不触发）/`OnTurnEnd`（**每个执行体收尾都触发**，`Reason` 四因 natural|interrupted|stopped|error——挂起、会话删除、挂起超时不触发；仅 natural 时 `Continue` 生效：`Context` 非空且本人类轮续行未达 `MaxStopContinuations`=3 即注入续行轮）。
- **续行决策**：续行轮排队 `Kind="hook"`（与 notify/goal 同通道，`notify_queued`/`notify_injected` 载荷可辨），**先于 goal 自动续行**；续行轮=系统注入非人类轮（不获 direct-human 权威）；人类输入到达本轮输入时清零续行计数；达上限后不再注入、会话正常收束。
- **阻断轮**：`OnUserPromptSubmit` 阻断的轮连标题生成都不做（标题是一次模型调用——「零模型请求」的承诺）；阻断理由走 `text_delta`，历史=用户消息+user 角色系统注记（不消费首轮标记）。
- **取消与兜底**：四回调里三个执行型触点收 `ctx`（运行取消面：回调期间用户停止即取消、返回值作废；`OnPermissionRequest` 纯观察不收）；panic 兜底——`OnUserPromptSubmit` panic 按 fail-closed 阻断，其余记日志无效果，不向调用方传错误。
- **`session` 新增只读辅助**：`HookSessionStartFired`/`MarkHookSessionStartFired`（引擎在触发回调**之前**置位——回调 panic 也算已触发，坏钩子不至于每轮重跑）、`HookContinuations`/`SpendHookContinuation`/`ResetHookContinuations`。两项都是进程内轮次事实、不落盘——跨进程重启零值回退（`turnFirst`/`notifySpent` 同款降级：重开/Reattach 得到新对象即重新计，SessionStart 报 resume）。
- **不扩 `TurnEpilogue` 的触发集**：它只在自然收束触发，是既有消费者的契约；Stop 语义另起 `OnTurnEnd`。装配文档 `docs/04-assembly.md` 的 Options 表补 `LifecycleHooks` 一行。

### 修复

- **legacy `NewExtTools*` 的 nil-face 守卫**（extwire.go）：拨号失败的 nil face 入包级缓存后，`MCPCacheStatus`/`MCPSection` 对它 nil 解引用；**另坐实未配置 MCP 时 `NewExtTools` 本身必 panic**（既有潜在缺陷，全仓零调用故未暴露）。现 nil face 一律按「无 MCP」处理，缓存空面防反复重拨的语义不变。
- **A11 既有测试的收尾竞态**：`TestExecutorIdentityFlushQueueDuringSuccessor` 在 `-count` 加压下偶现 TempDir 清理撞在途落盘——断言未动，夹具补「放行 + 等执行体真收口」。

### 边界与登记差异

- **MCP**：新面不挂资源/prompts 工具（legacy 单 server 面的 `list_mcp_resources` 等三件原样）；不做 server instructions 聚合进系统提示（上游同律）；`connection_failed` 兜底与官方源/OAuth/UI 兜底等失败类别不在基座（基座流程不可达）；`contract.Schema` 为最小子集投影，MCP 工具的富 schema（anyOf/oneOf/$ref…）会被裁——补透传字段属新缝，只提案未自行开。
- **生命周期**：`OnSessionStart` 的 source 只有 startup/resume/compact（基座无 fork/clear 标记）；上下文入史形态=历史里的普通 user 消息+`Extra` 标记（recall 等历史投影会看到）；`OnTurnEnd` 在 settleTurn 尾部、终态可观测**之后**同步执行（会话先显示 ended，续行是新一轮而非同轮继续——窗口安全由 v0.9.1 的按身份收尾保证，这是 A11 为本缝前置的原因）；四因都触发（上游 Stop 仅自然收束）；`ToolCalls`/`Response` 只计本次执行体（挂起多次续流的轮只计末段）；运行中 steering 输入不触发 `OnUserPromptSubmit`；配置错误轮照常触发 `OnSessionStart`；工具边界的 Pre/Post 订阅钩子（`Options.Hooks`）包在审批面之外——审批续流重入工具节点时会再触发一次（上游只在弹卡前跑一次），基座缝的既有形态。

### 验证

- MCP 面：`einoext/mcpfaces_test.go` 18 件——多 server 并发连接、单 server 失败不拖累其余、命名 sanitize 逐例对照上游、`Status` 六值、`Close` 回收 stdio 子进程、`Reload` 差量（保留/重连/断开）、legacy 路径 golden（工具名与集合不变）、nil-face 守卫、`_meta.timeoutMs`/visibility/结果预算。
- 生命周期缝：`engine/lifecycle_test.go` 21 件（15 个子例）——每触点正反例、nil 零变化、续行上限、**A11 三件在 Stop 续行轮上的镜像**。
- 全量门 `go build ./... && go vet ./... && go test -race -count=1 ./...` 三跑全绿；linux/windows 交叉编译过；gofmt 干净。

## v0.9.1（2026-12-07）

自 v0.9.0（2026-11-30）以来 1 个提交、7 文件 +336/−10。版本主线：**引擎执行体收尾按身份（A11——einox-work D8 段七翻出、批 C 段零落地）**。修复版，零 API 破坏：新增 `session.RunHandle`/`RegisterRun`/`EndRun`，`RunFinished` 保留原行为并标 `Deprecated`；`contract`/`workflow` 零改动——消费者零改动升级。

### 修复：执行体收尾按身份（session/session.go + engine/manager.go beginTurn）

- **机理**：`settleTurn` 的 `finish` 让会话终态先对客户端可观测，执行体收尾却在 run goroutine 的 `defer endTurn` 里、晚于它，且**无条件**摘「当前」`runDone` 通道（`RunFinished`）并清「当前」取消口（`SetCancel(nil)`）。窗口期内起新轮——goal 自动续行（同一次 settleTurn 内 `finish` 之后经 `ContinueOrNotifyKind(wake)` 挂新通道并 `go m.Run`，**确定性命中**）、notify 自续、`FlushQueue`、用户续发、审批续流——挂上的新通道与新取消口被前驱收尾摘走。
- **三表现**（v0.9.0 三件回归全红，非 `-race` 亦红）：①续行轮在飞时 `RunDone()==nil`——`Registry.Drain` 等不到在飞续行轮即报告全部收尾（优雅停机漏等）；②续行轮在飞时 `CancelRun()` 成 no-op——停止按钮/会话删除 `Stop()`/`Registry.Drain`/`FlushQueue` 对后继轮不可达（同源第二处=取消口）；③续行轮在飞时 `FlushQueue` 误判执行体已退出而返回 false（插队消息滞留）。
- **修法**：执行体收尾按身份。新增不透明句柄 `session.RunHandle`——`RegisterRun(cancel) RunHandle`（执行体起跑时单锁原子登记本轮取消口 + 取回本轮通道身份；通道仍由抢占方 `BeginRun`/`BeginResume`/`ContinueOrNotifyKind` 起跑前挂好）+ `EndRun(run)`（会话上登记的仍是本轮通道才摘 `runDone` 与 `cancel`；通道已易主则不动后继的登记；无论是否易主都关闭本轮自己的通道——等待者以 close 为同步点，每轮通道只由其执行体关一次）。引擎 `beginTurn` 改 `RegisterRun`/`EndRun`。
- **为何不选调序**（让前驱收尾先于后继起跑）：状态先可观测是既有契约，且用户续发/`FlushQueue`/`Resume` 续流各有独立窗口，调序只能堵 goal 一条；按身份收尾是根因修法。
- **`RunFinished()` 标 `Deprecated`**：原行为保留（补丁版不破 API，既有直呼方不受影响）；注释写明竞态与「勿与 `EndRun` 并用——同一通道重关即 panic」。
- **连带**：notify 滞留尾巴兜底 goroutine（`NotifyOwner`）等的是其捕获那一刻的通道——此前通道被换下且旧码永不关闭旧通道即永久泄漏；现每轮通道总被其执行体关闭，goroutine 如期释放。
- **登记差异（不修）**：`FlushQueue` 在「捕获旧通道→通道易主」窄窗内仍可能返回 false（旧通道被前驱关闭后 `BeginRun` 见 running 即拒）——重试即愈。

### 验证

- 回归三件 `engine/runidentity_test.go`（`TestExecutorIdentityRunDoneNotStolen`/`TestExecutorIdentityCancelRunReachesSuccessor`/`TestExecutorIdentityFlushQueueDuringSuccessor`）：v0.9.0 全红 → 修复后 `-count=5` 全绿。夹具以 `TurnEpilogue` 给「前驱收尾晚于后继起跑」定序（`TurnEpilogue` 在 settleTurn 尾部同步调用、早于 run goroutine 的 `defer endTurn`；让它等到续行轮已进工具才放行），把调度巧合变成确定性时序。
- `session/runidentity_test.go`：`EndRun` 三态（通道仍属本轮→摘 `runDone`+`cancel` 并关闭通道；通道已易主→后继登记原样保留、前驱只关自己的通道；零值句柄→只摘取消口、不关通道）`-race -count=3` 全绿。
- 全量门 `go build ./... && go vet ./... && go test -race -count=1 ./engine/ ./session/ ./channels/... ./ui/ ./workflow/` 三跑全绿；`go test ./...`（CI 第一门）一遍全绿；gofmt 干净。

## v0.9.0（2026-11-30）

自 v0.8.0（2026-11-22）以来 9 个提交（含 CHANGELOG 维护两笔）、13 文件 +3422/−9。版本主线：**耐久工作流执行引擎（D8/A3③ 切线——einox-work D8 Workflow 的基座地基）**。纯 additive：新增独立顶层 `workflow` 包，`contract`/`engine` 零改动、零既有 API 改动——应用不 import 即不进构建；包内依赖仅 `internal/shortid`、`internal/strutil`，零 eino 类型。机制与执行面分离：基座只做 Run/Node/Journal/Event 状态机+并发调度+journal 断点重放，步骤执行器由应用经 `Executor` 回调注入——基座不解释脚本文本（`ScriptText` 逐字节存 run.json，仅为可见面与 resume 哈希前提）、不感知模型/工具实现；定义格式解析/模型面工具/v4 投影/门控/saved-workflows 全在应用（设计件 findings/2026-11-22-workflow-engine-design.md，本地留存不入分发）。

### 新增：工作流引擎（workflow/——独立顶层包）

- **契约类型（workflow.go）**：提交规格 `Spec`（`Graph.Phases[].Steps[]` 执行图；`ScriptText`/`Args`/`MaxConcurrency`[0=默认]/`SubagentModel`/`Cwd`/`ParentSession`/`ToolCallID`）与 `Step`（`SiteID` run 内稳定键、`Agent` 车道键、`Kind` 五值 `ask|world-read|world-run|report|artifact`、`Tools`、`Instructions`、`Depends` 前置站点——空=就绪）；界限 `MaxPhases=32`/`MaxPhaseNameLength=128`/`MaxSiteIDLength=128`；空 `Kind` 缺省 `ask`（校验期就地写回入参图，幂等——Submit/Amend/Resume 三路与快照同源）。状态词表直接用上游逻辑词表（上游物理旧五值映射是 DB 遗产，不采）：生命周期 `LifecycleStatus` = `pending|running|completed|errored|stopped`（`Terminal()`），停止原因 `StopReason` = `user|model|provider|interrupted|superseded`（`Resumable()`=stopped 且未被 superseded；errored 不可恢复只能修订）。
- **事件模型**：`Event{Sequence, RunID, Type, Payload, Time}`——`Sequence` run 内单调严格递增，与 append 同临界区分配；类型集十常量 `EvRunStarted`/`EvPhaseStarted`/`EvNodeQueued`/`EvNodeDispatched`/`EvNodeSettled`/`EvEscalationRaised`/`EvEscalationResolved`/`EvRunCapsChanged`/`EvPhaseCompleted`/`EvRunSettled`；载荷界常量 `MaxEventStringLength=2048`/`MaxInstructionsHead=240`/`MaxEventArrayItems=32`（指令头与升级提问超界截断；结果正文只进 actor 节点行，不进事件）。
- **注入面**：`Executor.Execute(ctx, NodeRequest, Escalator) NodeOutcome`（执行至终态返回；ctx 取消=中止应尽快返回，阻塞中的提问经 Escalator 自动解除）；`NodeError.Kind` 决定 run 终态映射——`provider`→`stopped/provider` 可 resume，`model`→`errored`；`Escalator.Ask` 节点级问题升级回调；`Journal` 接口（read/write 八法，测试可替身）。
- **引擎（engine.go）**：`Config{Journal, Executor, DefaultConcurrency}` → `NewEngine`（nil Journal/Executor=装配错误；构造期孤儿收敛）。公开面十法：`Submit`（校验=相位/名/站点界+依赖存在+拓扑排序环拒）/`Cancel`（initiator=user|model|superseded；未知或已终局返回 false）/`Amend`/`RetuneConcurrency`/`Resume`/`ResolveQuestion`/`GetTask`（活 run 内存投影、死 run 盘上重放投影）/`WaitForTask`/`ListEvents`（cursor=sequence 严格大于，limit/maxBytes 双界同施、第一条总带，越界空页）/`ListRuns`（cwd 字面等值+statuses 过滤+time_updated 降序，limit 钳制 [1,50]，多取一条判 `Truncated`）。拒绝词=导出哨兵错误 `ErrNotFound`/`ErrNotResumable`/`ErrAlreadyRunning`/`ErrSuperseded`/`ErrNotLive`/`ErrUnchanged`。
- **调度与并发**：就绪=依赖全 completed+车道空闲；**actor 车道串行**（同 `Agent` 每车道单飞）+信号量并发闸（inflight<caps）；默认并发 `DefaultConcurrency()`=`max(4, min(16, GOMAXPROCS−2))`——起点语义非上限；失败即终局（在飞中止、不再派发）。
- **Journal（journal.go）——基座首例 JSONL append**：`FileJournal` 文件实现，布局 `<root>/workflows/<runid>/{run.json, events.jsonl, actors/<n>.jsonl}`，对位上游 SQLite `dwf_*` 四表。append 协议：单 writer（引擎持 run 锁串行化）+单次 `O_APPEND` 写一行（含 `\n`）+`Sync`；读侧按 `'\n'` 界定、尾行无界定符=断电半写跳过；`run.json` 原子写（temp+rename）。写序纪律：先 events.jsonl 后 run.json——journal 是事实源，run.json 是可重算投影，崩溃夹缝由 Resume 重放校正。车道文件追加行末位胜（免原地 UPDATE）；`ReplayNodes` 重放为节点终态+actor 出生表。
- **问题升级注册表（escalation.go）**：**注册表语义、非 CAS**（对位上游 workflow-escalation-registry——勿套会话级 `SetAskDecisionIf`）：qid 全局唯一 `dwfq-<runId 片段>-<seq>`，单次消费+退场记忆（≤256 插入序淘汰最老）；拒绝三态 `ErrUnknownQuestion`/`ErrAlreadyResolved`/`ErrRunNotInFlight`；节点取消/run 终局自动撤回；纯内存与进程同命（resume 后 actor 重新提问得新 qid）；快照 `PendingQuestions` 从内存投影、不从 journal 重放。
- **内容哈希（hash.go）**：`InputHash(v)`=`fnv1a(canonicalJSON(v))`（对象键按 code point 排序、数字保形；刻意不用 crypto——仅作 resume 幂等与 amend 缓存导入的防御性一致性校验）。

### 新增：修订/热调并发/恢复扩展/失败域（M2）

- **`Amend(AmendRequest) AmendResult`——省略三态**：`Script` nil=沿用前驱图与脚本只改设置；`MaxConcurrency` nil=沿用前驱 caps（非 nil 须 ≥1）；`SubagentModel` nil=沿用、指向空串=解除。预检拒绝零副作用（`ErrNotFound`/`ErrSuperseded`——死世代成员应修订活后继）。主路径：铸新 id→前驱在飞则 `Cancel(superseded)` 并 await 结算→前驱落 `superseded_by`（终态不动）→缓存导入→起新 run（`run-started{resumedFrom, imported}`）。**就地 retune 特例**：只带 MaxConcurrency 且前驱在飞→直接 RetuneConcurrency，同 runId 不铸新。
- **缓存导入**（对位上游 imported-cache，图形态简化）：按 agent 车道取前驱「已完成前缀」（journal 车道文件序，遇首个 failed 行断），沿新图拓扑序逐车道游标匹配——输入内容哈希一致（指令+新 args+依赖结果）且车道模型一致（模型变=车道全重跑）且依赖全已导入→导入（节点直置 completed，journal 节点行+`node-settled{cached:true}`）；任一不满足→该车道分歧，此后不再导入（分歧单调）。siteID 不参与匹配（内容寻址，步骤可改名）。
- **lineage**：后继 `resumed_from`=前驱；`SpentTokens` 继承前代（对位 inheritedTokens）；`ActiveDurationMs` 各世累计；`NodesUsed` 只计新执行。
- **`RetuneConcurrency(runID, n)`——三同步片单临界区**：换 caps+`run-caps-changed{maxConcurrency, previous}` 事件+写 run.json；抬高后临界区内 pump 立即放量；只收紧不动在飞（信号量语义自然收敛）。不铸后继、不 supersede、在飞提问不丢。
- **`Resume` 扩展**：已完成节点缓存命中不重执行（输入哈希不匹配=图与历史分歧，拒重放）；running 残行重派发；**failed 残行=复现 rejection**（不重派发，run 以原错误类映射终局，不重发 node-settled）；`superseded_by` 非空一律 `ErrNotResumable`；恢复发 `run-started{resumed:true}`。
- **失败域**：孤儿收敛升级为构造期（`NewEngine` 扫 journal，非终态 run.json→`stopped/interrupted` 落盘，对位上游 reconcileOrphanRuns「构造即收敛」；Resume 内惰性收敛保留为防御）；provider 细因 `RunError.Code` 透传（auth/quota/…由应用 executor 填）。

### 修复

- **两枚负载敏感测试 flake 根因收口**（均测试侧时序，产品代码零改动；v0.8.0 即在，隔离 `-race` 各 2/30 红）：`engine.TestGoalAutoContinueChain` 静默窗基线改取在 complete 所在轮收束之后（同轮工具回喂后仍有一次模型调用，原基线会把它误计成新 goal 轮）；`ui` E2E 夹具 `newE2EServer` 增收尾 join——run 收束后仍有写入落在状态可观测之后（终态落盘、`wipeWorkspace`、首轮标题异步写），以 `TurnEpilogue`（尾段之后同步调用）为锚等每个 `session_end` 的尾段落定，再 join `TitleFlight`。修复后隔离 100/20 跑零红，全仓 `-race` 四跑（两份顺序+两份并发）全绿。

### 边界与登记差异

- **不在基座**：脚本文本解释、模型/工具实现、定义格式解析（应用一期 YAML）、模型面工具、v4 投影、门控、saved-workflows——全在应用。
- **未建（登记）**：artifacts 字节面/workspace 读面（布局预留 `artifacts/`）；自适应并发控制器与进程级治理器共享桶（一期静态信号量）；**quota 自续**——上游机制依赖服务端 resetAt，个人产品直连多 provider 无统一重置时刻源，恢复路径=`stopped/provider` 可 resume；`Phase.Alongside` 可并行标记字段透传、引擎不强制（并发由依赖空集+信号量自然涌现）。
- **对位上游的差异**：`missing_boundaries` 拒绝词不适用（图形态相位必填）；匿名 actor 不适用（`Step.Agent` 必填）；上游 replayProgressForSession（冷回放合成 settle）属应用读面；单步单线 workflow=GoalDriver 特例，不走本包（goal-loop 不重复建）；同进程多引擎共享 journal 不支持。

### 验证

- `workflow` 包 25 测试 `-race -count=3` 全绿——垂直切片 `TestVerticalSliceA3`：建 run→两步并发→暂停→恢复（缓存命中不重执行）→journal 重放一致性；amend 缓存命中/分歧单调/模型变全重跑/lineage 累计/前驱在飞 await/就地 retune/retune 三同步片+与在飞竞态/构造期孤儿收敛；空 Kind 缺省贯穿重放。
- 全仓 `go build ./... && go vet ./... && go test -race ./...` 亲跑四轮全绿（两份顺序+两份并发对跑）；gofmt 干净（24751a3 对齐本批四文件）。
- CI `-race` 门补入 `./workflow/`（6081710——并发调度重包此前不在门内）。

## v0.8.0（2026-11-22）

自 v0.7.0 以来 2 个提交。版本主线：**模型调用记录缝（批 B——einox-work D16 留存/D6 轨迹/D7 网络记录/D5 缓存明细的基座地基）**。纯 additive：`Options.ModelRecorder` 可选装配缝 + `llm` 记录包装器 + `UsageOut` 增补字段，nil/缺省 = 零行为变化、零既有 API 改动（设计件 findings/2026-11-22-model-io-recorder-design.md）。

### 新增：模型记录缝（llm/recording.go + engine/recorder.go）

- **`Options.ModelRecorder func(SessionBrief) llm.ModelRecorder`**（每会话一实例，SID 记忆化；nil=零开销直通）：六面统一挂 `llm.NewRecordingModel` 记录包装——主/子代理/拓扑/摘要经 newShapedModel 链尾（SystemShape 之外=整形后真实出站面），genTitle/auto review 两处 `Opt.NewModel` 直调逃逸汇点补挂；子代理/拓扑共享父会话 recorder（face 区分，对齐上游「子调用落父 model-io」）。
- **`llm.ModelCallRecord/ModelRecorder/NewRecordingModel`**：每次 attempt 两次投递（started 轻载荷+终态全量=上游 model-io 一行语义）；流式 Pipe 透传泵聚合（text/reasoning/toolCall Index 分片归并/usage 含缓存双字段/finishReason/首内容时点；EOF 归一防误分类——Classify 把 EOF 归可重试，直传会被记 failed）；attempt 归属=出站面指纹推断（同指纹连续失败=同请求续号）；stalled=ErrIdleTimeout 哨兵；WillRetry=Classify+MaxRetries 同源推断；投递 panic 兜底（铁律：记录失败绝不影响模型路径）。
- **face 常量**：`FaceMain/FaceSubagent/FaceTopology/FaceSummary/FaceTitle/FaceReview`（应用映射上游 querySource：main_turn/subagent/compact/session_title/sidecar）。

### 新增：契约增补（contract/event.go）

- **`UsageOut` 六新字段**：`CacheReadTokens/CacheWriteTokens`（端点 `PromptTokenDetails` 透传，eino v0.9.21+ 数据源）+ `EstInstructionChars/EstToolsChars/EstMessagesChars`（分类三段字符数——上游 breakdown 条目 chars 口径，token 估算不可逆故同点并算）。

### 新增：再出口补齐（llm/types.go）

- 角色常量 `System/User/Assistant/Tool`（应用投影面按角色分类消息需要判别）。

## v0.7.0（2026-11-22）

自 v0.6.0（2026-11-02）以来 2 个提交。版本主线：**eino 地基升 v0.9.23 + llm 契约类型再出口——三层架构红线（eino → einox → einox-work，严禁跨层调用）落地：应用侧 eino 契约消费唯一入口收敛到 `llm` 包**。纯 drop-in 升级 + additive 别名面，零行为变化、零既有 API 改动。

### 新增：契约再出口（llm/types.go）

- 应用（einox-work）消费的模型/消息/流式契约以类型别名再出口，与 eino 原类型同型零运行时成本：`Message`/`AgenticMessage`/`ToolCall`/`FunctionCall`/`RoleType`/`Assistant`（常量）/`AssistantMessage`/`StreamReader`/`StreamWriter`/`Pipe`（泛型函数薄包装）/`BaseModel`（泛型别名，密封联合 `*Message | *AgenticMessage`）/`ChatModel`（=`model.BaseChatModel` 特化）/`Option`——应用摘除 eino 直依赖的唯一适配面，后续 eino 升版只需保证此面稳定。

### 依赖

- **eino v0.9.19 → v0.9.23**：v0.9.21 model usage 暴露缓存写入 token（einox-work 批 B/D5 缓存命中明细的数据源）/ v0.9.22 媒体消息 provider 文件引用 / v0.9.23 流式 tool call 拼接保留 `Extra` + nil map panic 修复 / v0.9.20 adk 取消工具流 checkpoint 保留。官方无破坏性变更标注，drop-in 零源码改动，全量门禁 `go build ./... && go test ./... -race`（24 包）亲跑验证。
- **eino-ext**：claude v0.1.25 → v0.1.26；tool 族十模块快照 2026-09-16 → 2026-11-19（openai v0.1.13 已最新不动）。

## v0.6.0（2026-11-02）

自 v0.5.1（2026-09-07）以来 17 个提交、89 文件 +8599/−471。版本主线：**HITL 审批面四缝扩展 + dsh/zcode 两系能力吸收收口 + eino 地基升 v0.9.19**。无破坏性变更、无 Go API 签名变化——全部为 Options/ApprovalConfig 可选装配缝与 additive 契约字段（nil/缺省 = 零行为变化）；einox-examples 自 v0.5.1 直升本版构建+vet 零改动验收在案。

### 新增：HITL/审批域（应用 einox-work P14–P17 消费；设计件均在 findings/）

- **会话域写授权——「本会话内始终允许」决议档**（1198fa3，findings/2026-09-23-session-write-grant-design.md）：`ApprovalDecision.Always` + session 写授权集（GrantWrite/WriteGranted，随会话记录持久）+ 挂起项工具映射（授权边界 = 只能授权「刚问过的」工具，fail-closed）。
- **guarded 第五档**（73f0331，findings/2026-10-31-hitl-guarded-mode-design.md）：`contract.ModeGuarded` + `ApprovalConfig.GuardedRisk`（参数级风险判定，命中挂起其余直落；ZCode「自主模式，有风险时询问」对位）。
- **WorkspaceMounts 挂载区写放行**（9357fc7，findings/2026-11-01-workspace-mounts-design.md）：ResolveUnder 对宿主自建越区挂载区放行（区内越区/穿越仍拒），applypatch/fsutil 透传——工作区产图与项目会话写轮缺口闭合。
- **批 A′ 三缝**（10d74e2，findings/2026-11-01-hitl-batch-a-prime-design.md）：①edit 第四档（`ModeEdit`+`EditPass` 名单直落、其余回落 manual 逐审；上游 checkEditMode 提取）②D15 提问到点自动续行（`Options.AskAutoResolve`——CAS 登记 SetAskDecisionIf/记 ask_decision(Decider=auto)/Resume；闭包到点求值=实时生效；`DefaultAskResolve`=Options[0]/空文本）③D11 外部持久授权咨询（`Options.WriteGrantSource(SessionBrief, tool)`，会话域授权之后挂起之前，fail-closed；ArgsForce 不被豁免）。

### 新增：引擎/工具面（dsh T14–T21 增量与 zcode 能力吸收）

- **goal 域最小核**（e35ddb8，C4）：持久完成目标 + goal_change 事件 + direct-human 门控 + 模型工具面（get/create/update_goal）+ GoalDriver 自动续行装配位。
- **auto 档模型评审门**（04c3cfe，C5）：`Options.AutoReview`——reviewer 模型分级裁决（low/medium+allow 放行、deny 挂起、high 硬拒、失败 fail-closed）。
- **子代理 inbox 控制面**（d115fb0，C6/T19）：队列所有权围栏 + 渠道排队控制四件套（Approve/Answer/ EditQueue/RemoveQueue）+ 后台任务个体控制（Tasks/TaskOutput/StopTask 查询缝随 a5a95de 落 runcommand）。
- **模型切换历史注入 + 系统提示生命周期**（5e210a5，C1/N1）：model_change 事件 + 上轮/本轮模型差异注记（只进模型投影面）；LastInstruction/AnchorInstruction 锚定语义。
- **图片预算省略决策事件化**（4a2c741，C3）：occurrence 粘性选择集，vision 驱逐决策可审计。
- **MCP resources/instructions 面**（1fd2a36，N2/T21）：资源三共享工具 + server instructions 指令段（空 provider 零成本）。
- **read→spill→read 防环**（1c27522，C2/T15）：read_file 进 TruncExcludeTools。
- **zcode 能力吸收四批**（2382900）：基座边界审查 + 编程工具链主干 + GoalDriver + 沙箱姿态 + 快照/超时转后台。

### 依赖与修复

- **eino v0.9.13 → v0.9.19**（f9f959b）：checkpoint 修复三连（嵌套流 backport/边界流转换器/嵌套载荷去重——adk 挂起恢复与子代理嵌套即目标路径）+ summarization 出错路径 nil ctx 修复 + agentsmd 单文件上限；eino-ext tool 族九模块快照随批同步。纯 drop-in 零源码改动，全量门禁+交叉编译亲跑验证。
- **DeepSeek 预置目录对齐 V4.1 世代**（1a4dd42）：v4-flash 收敛/输出上限 384K/v4-pro 多模态标记；旧名服务端仍路由零兼容动作。
- **两枚 -race 高压 flake 根因修复**：首轮标题在途注册窗口（f2ff084，MarkTitleFlight 前移建立 happens-before，注入延迟 3/3 红→绿实证）；后台通知自续链测试 join 收口（b463b3d，waitBgQuiescent 自然收口，五测试 150 连跑零失败）。

## v0.5.1（2026-09-07）

自 v0.5.0（2026-09-06）以来 13 个提交、22 文件 +1461/−11（含 CHANGELOG 维护两笔）。版本主线：**装配知识层（einox-assemble）+ 挂起轮首轮标题修复**。无破坏性变更、无 Go API 变化——消费者零改动升级。

### 修复

- **经挂起 + Resume 收尾的首轮不生成会话标题**（U-1，装配知识层实测发现）：挂起时 `flushAcc` 已把半轮 assistant 消息入史，轮收尾以「历史已有 assistant」判非首轮——被挂起切断的首轮误判，标题恒回退 Task。修法：`session` 增内存态 `turnFirst` 标记（`Run` 入口锚定 `!hasAssistant`、跨挂起保留、Resume 收尾消费；不落盘——跨进程恢复的挂起轮零值回退，与标题输入 `turnUserMsg` 同降级），`settleTurn` 改读标记。红→绿护栏 `TestSuspendedFirstTurnGeneratesTitle`。
- **消费面注意**：依赖「挂起轮无标题槽位」的 llmtest 剧本需补标题槽（`genTitle` 走 Generate 同耗剧本）；`TurnEpilogue` 先于异步标题执行的既有时序不变（记忆环首条仍是 Task 回退）。

### 新增

- **`assemble/` 装配知识层（einox-assemble skill，纯文档资产零代码）**：业务 agent 开发的选型与装配知识真源——`SKILL.md`（六步流程：场景定位/逐域确认/清单落盘/生成内核/对账验收/增量模式）+ `manifest-spec.md`（`einox.agent.yaml` 能力装配清单格式，九域三态）+ `rules.md`（必选/依赖/互斥律 + 档位语义 + 选型域序）+ `recipes/`×4（minimal/coding/support/data-analysis 预设组合）+ `patterns/`（骨架 + 九域装配套路样板，骨架经 `/tmp` 实测 `go build` 通过）。知识层随 module 分发（`go list -m -f '{{.Dir}}'` 定位，与 require 版本严格同版）；复制到 `~/.agents/skills/einox-assemble` 即成引导式 skill。经零上下文子代理全流程实测（产物 = einox-examples memory 示例），八处实测缺口已回改。
- README 快速开始增「AI 装配」节（零克隆分发通道与业务仓 AGENTS.md 自发现指引）。

## v0.5.0（2026-09-06）

自 v0.4.0（2026-09-03）以来 12 个提交、144 文件 +10991/−3284。版本主线：**多参与者会话模型 + 装配式默认界面（web/TUI）+ 会话派生族**三块新能力面，配套全仓五轮审查修复（含竞态与安全面）。事件词表自此冻结（只增不改名不删除）。

### ⚠️ 破坏性变更与迁移

- **`ChannelGateway.Approve`** 签名变更：`(sid, itemID string, d ApprovalDecision) bool` → `(sid, itemID string, decider *contract.Participant, d ApprovalDecision) error`。新增 decider 入参（决议者身份，进回执）；返回值 bool → error（`ErrNoPendingDecision` = 幂等迟到静默，其余拒绝告警可见）。
- **`ChannelGateway.Answer`** 签名变更：新增 `decider *contract.Participant` 入参。
- **`llm.NormalizeEffort` → `contract.NormalizeEffort`**：函数迁移至契约面（消除 session→llm 依赖边），llm 侧无兼容垫片，调用点需改 import。
- **`tools.ModelArgError` → `contract.ModelArgError`**：同上（einoext 桥与工具构造器共用，错误面归契约），tools 侧无垫片。
- **构造期 fail-fast 前移**：`Topology.Kind` 未知名、`SubAgentsConfig.Output.Schema` 根非 object 现于 `NewManager` 构造期即拒（原为首次 assemble 时）——持有非法静态配置的应用启动即红，不再延迟到首轮运行。

### 新增

**多参与者会话模型**（一个会话多个人用，分得清谁是谁）

- `contract.Participant` 与会话名册：`UpsertParticipant` 首见 joined / 在册 updated，落 `participant_update` 事件（回放重建 roster 真源）；名册随 Fork/ForkAt/Side/Reattach 继承。
- 说话人身份链全链路：UserMsg/QueuedMsg/SteerEvent 带 speaker、审批卡带 Requester、决议带 Decider、模型历史 `Extra[einox.speaker]` 投影 + 「名字：」前缀渲染、transcript 署名；`Operator` 升级为当轮说话人（空回退 Owner，单用户零变化）。
- 审批路由与决议守卫（装配缝，nil 不挂零变化）：`Options.ApprovalRouter` 按会话概要裁决「问谁」（target 随卡 + pending 跨重启续接）；`Options.DecisionGuard` 决议者与目标不一致 fail-closed 拒绝。
- `hitl.ArgsForceBy` 按人参数级强制审批（取当轮说话人；只能收紧，按人豁免有意不做）。
- feishu 群聊第二个及以后发送者不再被静默丢弃（open_id 全链透传）。

**装配式默认界面 `ui/` 新包**（应用不 import 不进构建；鉴权缝 `Config.Authorize`，nil = 零变化）

- Web 回放 + 交互面：REST+SSE（列表/详情/增量事件、live 无洞无缝 + 断线 since 续传、SSE 慢消费补投）；composer 带身份发送、审批交互卡（批准/拒绝带 decider）、参与者名册端点。
- Go TUI（`ui.Serve`）：进程内零协议层，单二进制/SSH/loong64；会话列表 + 事件时间轴 + 检查器 + 过滤 + live 跟尾。

**会话派生族**

- `ForkAt` 锚定分叉：按 HistLen 锚截历史与事件流，负锚/零值锚 fail-closed；anchor=0 即 Fork 同义。
- `Side` 辅助对话：继承父历史快照（父运行中可用——执行中问快速问题的核心场景）、工作区/spill/transcript 共享父域、父删除级联。

**引擎机制**

- `Options.Hooks` 订阅式工具钩子：Pre 可否决（信封回喂自纠、panic fail-closed）+ Post 观察；主面与子代理面同挂，审批拒绝的调用也过钩子（审计看终局）。
- 溢出恢复：`llm.Classify` 增 OVERFLOW 类（不可重试、排除 failover）；超窗有界恢复一次（清窗兜底同源重装配，出站口径降才重试）。
- 摘要收敛不变量：压缩产物 ≥ 被压缩段即拒落地，走清窗兜底（防「越压越大」病态摘要）。
- 子代理终态细分：`SubAgentEvent` 增 `StopReason`（completed|aborted|error|max_tokens）与 `Partial`（失败带半成品）；同步/后台同语义。
- spawn 结构化回传：`SubAgentsConfig.Output{Schema}`；子面注入 `spawn_submit`（校验失败自纠有界、已提交后模型调用合成截断自然终结零空跑）。
- `OutputContract` 输出契约：工具声明 `OutputSchema+Render`，装配期探测，校验失败信封回喂自纠。
- 摘要缓存：阈上会话二次 Run 零摘要请求（固化 + 水位 + 失锚 fail-open 重放；ForkAt/Side 不拷贝）。
- 便利面：`session.EventAs[T]` 泛型取值器、`contract.ErrCode*` 错误码常量、`engine.ErrDecisionRejected` sentinel、`DecisionOut.Items` 逐项回执（分歧态回放真源）。

### 修复

**正确性/竞态**

- channel.go 常驻订阅泵数据竞态（`-race` 实红级——Unbind 后泵仍投递、锁外读）；`s.Model` 裸读违反 ModelSnapshot 纪律 ×3；NotifyOwner 滞留尾巴绕后台通知预算守卫；turnActor 跨轮残留致审计/审批归因失真；Run 早失败丢本轮消息入史；运行中注入消息不进会话历史；bg spawn 预算边缘丢已提交结论；TUI 摘要对活会话全空白；TUI 检查器切片越界 panic；ui 控制面 goroutine 被请求 ctx 掐死；SSE 慢消费丢事件（补投 + 节拍追赶）；前端 TDZ 与 EventSource 泄漏。

**安全**

- ui `?owner=` 查询参数路径穿越（改「在册身份查表」+ `session.ValidOwner` 围栏 + tstore 隔离名三层）；`ResolveUnder` symlink 逃逸（EvalSymlinks 双侧锚定）；`IsSafeReadCommand` 写型命令漏网（find -delete/-exec、git branch 等收窄纯列表形态 + 11 反例）；`PathBlocked` 大小写折叠；runcommand 进程组整组终结 + NUL/64KB 输入加固；office zip 条目 64MB 解压上限；egress 补 224/4、240/4、64:ff9b::/96。

**渠道/工具**

- feishu SDK 无超时（单 flushLoop 黑洞即全站卡片冻结）、cardHub 退出协议（滞留泵 panic + Close 永久阻塞）、chats 轮末淘汰、建卡序列串行化；hitl 拒绝信封手拼 JSON（reason 含引号即非法 JSON）；Guard ⚠ 前缀击穿 Digest 判红；ArgsForce plan 档批准误 GrantTurn 整轮放权；applypatch 落盘段事务化（预检 + 留底回滚 + 拒覆盖）。

### 内部改进（无 API 影响）

- manager.go（1745→899 行）拆 pump/usage/history/title 四件、session.go（2230→820 行）拆 registry/queued/fork/sweeper 四件——纯搬家，符号逐一核对。
- 重复实现单点化：token 估算 msgTokenEst、模型构造链 newShapedModel、工作区圈禁 tools.ResolveUnder、失败信封 tools.Fail、session 读取 readSessionRecord、internal/{strutil,shortid,calendar}。
- TUI/JS 事件词表对齐 32 事件 + 对账测试（词表漂移机器守卫）；golden 快照测试基建四场景；测试补强批（steering 注入全锚/名册继承矩阵/PathBlocked 17 例等）。
- boundary 守卫增内部依赖方向断言三规则；CI 交叉编译矩阵扩六目标 + test job 增 `-race` 门（engine/session/channels/ui）。

### 依赖

- 新增 `golang.org/x/term v0.45.0`（TUI 终端原始模式，MIT）。
- `golang.org/x/sys` 0.35.0 → 0.47.0。

### 验证

22 包 `-count=1` 全绿；`-race`（engine/session/channels/ui）绿；交叉编译 linux/{amd64,arm64}、windows/amd64、darwin/{amd64,arm64}、linux/loong64 全过；gofmt/vet 干净。五轮独立审查收口（详见提交信息）。

## v0.4.0（2026-09-03）

> tag 注文原文搬运。自 v0.3.0 以来 10 个提交、51 文件 +2851/−1089。

**破坏性变更：**

- repo 挂载族下沉应用层：repo 工具族与工作区持久/写保护机制移出基座默认面、转装配面能力件——应用自备挂载族（勘察件/写保护/只读按需装配），基座只留契约与注入缝
- 会话 Session.Scope 字段整删：准遗留展示字段（创建写死、此后无机制消费），记录/列表/详情/分叉链不再携带 scope；存量 JSON 旧字段回放自然忽略，零迁移

**新增：**

- 消息渠道能力面三层：engine 渠道编排泵（入站 Handle 分流/出站事件订阅补投/决议回写续流/Cancel/Push/(channel,chat)→sid 绑定表落盘重启找回）+ 官方件 channels/feishu（长连接+出站卡片流式+审批提问卡按钮）+ channels/voice 流型语音占位 + Options.Channels 装配缝（nil 零变化+构造期校验）
- 应用预置注入面与挑选权：ResolveFileCatalog/ResolveCatalog 应用自备完整目录（呈现与运行时同源、目录外条目不被补全）、MergeProviders 泛化合并原语、llm.RewriteSpec 规格改写工厂缝（厂家私有适配归应用层，基座只按改写后规格构造客户端）
- 模型切换标志调用边界语义：选择器切换只写快照不发事件；NoteModelCall 每次模型调用前比对「本次将用 vs 上次实际调用」不同才落 model_change；last_used_model 随会话记录持久化跨重启不断
- webfetch TLS 姿态注入口：Config.Insecure/RootCAs——缺省严格校验；企业自签内网装根为正解、显式跳过为逃生口

**调整：**

- 内置目录裁撤 deepseek-anthropic 兼容端点条目（只留官方 openai 协议端点；存量引用转未命中原样透传，零迁移）

**修复：**

- 质量审查轮批次：feishu 出站断线（cards.cli 漏接+sendStandalone nil 防御）、三竞态闭合（sanitizeHistory 深拷贝×persist 锁外 marshal、审批超时 ClearPendingIf 单锁原子清挂起、guardTool 有状态加锁）、吞错日志化四处（tag 注文截于此，余见 v0.3.0..v0.4.0 区间提交）

## v0.3.0（2026-08-31）

> 区间提炼（无版本说明原文）。自 v0.2.0 以来 8 个提交、29 文件 +1403/−133。主线：**模型面双供应商 + 引擎机制批 + 选型文档定稿**。

- 智谱（BigModel）供应商落地：BuiltinProviders 增 zhipu 条目（glm-5.3 纯文本 / glm-5.3-flash 多模态）、`dialect=glm` 思考方言（线格式与 deepseek 同形共用）、Classify 业务码细化（智谱 429 族欠费/套餐类致命码不空转重试）
- 思考等级四档化（关档回归）：NormalizeEffort 增 off 一等档——旧值 on/max→max、off 恢复关档本义、未知→默认 low（**旧值归一行为变化**，消费面详见区间提交 9f15879）；anthropic 关档不发思考块 / deepseek·glm 方言关档 disabled / 通用 effort 方言 off→none
- 优化方案评审修订版落地（fa2e6ea，18 个测试）：Resume 入口整备（BeginResume 单锁原子查清挂起域，重复/并发第二 Resume 明确 error）、审批超时器 recover、hitl/askuser/plan 三包 gob round-trip 兼容回归、ModelSpec.NoToolCalls 能力门控（assemble 期 CONFIG 拒）、Registry.Drain 优雅停机、Options.ContextBudget 常驻面预算告警、后台子代理 usage 上卷、Registry.Fork 全量快照分叉、tool_result 后节流 persist
- store 逻辑键拼接统一 path.Join（UserTree 读写跨平台键形态一致，Windows 反斜杠修复）
- docs/01 五路线叙事四连精化（总表/复合形态分析法/README 定位句）

## v0.2.0（2026-08-29）

> tag 注文原文搬运。自 v0.1.1 以来 17 个提交、60 文件 +4791/−377。

**变更（不兼容）：**

- engine.NewManager 返回值改为 (*Manager, error)，必填项缺失在构造期报错
- Options.Tools / SkillsDir 闭包签名改为 func(SessionBrief)，支持按会话身份裁剪
- 移除 EINO_RUN_DOCKER 环境变量，容器沙箱改由 Options.SandboxProvider 注入
- 会话域工具族构造失败由静默跳过改为报错
- 文档篇目改号（能力 02→03、装配 03→04），旧链接失效

**新增：**

- 模型故障转移（FallbackModels）：主模型重试耗尽后按序切换备用模型
- FinalGate 收束质量门：轮次结束按应用判据验证，不合格自动重跑
- 跨会话记忆：recall 检索历史会话，TurnEpilogue 轮收尾回调
- 容器沙箱后端（sandbox.DockerProvider）
- AGENTS.md 注入（AgentsMD）

## v0.1.1（2026-08-29）

> 区间提炼（无版本说明原文）。初版建档：Initial commit 后 6 个提交、128 文件 +24240——einox 通用 agent 基座初始公开面。

- 循环引擎（Manager/ReAct）、会话域（Registry/Store/快照）、HITL 审批（挂起-续流）、四平台沙箱、通用工具族（fsutil/runcommand/applypatch/todo/askuser/plan）、契约面 contract（零 eino）初始形态
- AGENTS.md 仓库工作说明定稿；boundary_test 边界守卫（contract 零 eino + 外部依赖白名单——清单外 import 即测试失败）；装配指南与装配缝设计文档（五缝逐缝论证）
