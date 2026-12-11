# 03 · 能力清单

> 与代码同步的全量清单：引擎面 / 事件流 / 工具族 / harness / 提示词 / 沙箱 / 模型面 / eino 地基面 / 其他。每项能力的启停见 [04-assembly.md](04-assembly.md)——除四项必填外全部可选，nil 即不装配、零行为变化。

## 引擎与会话域（engine / session / hitl / checkpoint）

| 能力 | 说明 |
|---|---|
| 循环引擎 | `engine.Manager`（`NewManager(reg, opt)` 返回 `(m, err)`——装配错误启动期即拒）驱动 ReAct 主循环；`MaxIterations` 默认 100 失控护栏（`EINO_MAX_ITERATIONS` 可覆盖） |
| 会话域 | `session.Registry` + `Store` 接口：会话归属/快照（模型与档位粘住会话）、消息历史、事件流落盘、续聊（Reattach 装载）；`Sweeper` TTL 无活动清理 |
| 运行中输入（steering） | running 时再输入三路径：引导插入（每次模型调用前的 hook 把排队消息追加进输入）、排队落回轮（轮次结束后到达的输入并入下一轮；排队编辑/移除带所有权围栏〔C6〕——T6 署名条目仅本人或 Owner 可变，匿名控制面零变化；系统通知只读）、显式停止（取消运行上下文，循环在步间退出；已落事件不回滚，checkpoint 保留可续；停止即向历史注入打断注记——模型续聊时知晓“工具可能部分执行/后台进程可能仍在跑”，不假设中断前操作都已成功） |
| HITL 审批 | `hitl.WrapTools` 按模式包装工具面：manual 逐写审批 / plan 计划卡（批准 = 任务期写授权）/ auto 直过；`ApprovalConfig` 定名单与 ArgsForce（参数级强制审批——**任何模式/任务期授权不豁免**）；无决议 fail-closed 一律拒绝。外部授权咨询 `WriteGrantSource` / `ArgsGrantSource`（会话域授权之后、挂起之前；nil = 不咨询）——挂起过的调用续流重放**只按人的决议**、不重算判定；参数声明带原文 schema 的工具入参不合法在审批前回喂、不出卡（装配见 [04-assembly.md](04-assembly.md)「审批名单」） |
| 跨会话记忆交接（写/拉） | `TurnEpilogue` 轮收尾钩子（自然收束触发，载荷与 session_end 同源——摘要+文件变更；应用落 owner 域记忆文件经 AgentsMD 注入即成读写环）+ `recall` 检索工具（见工具族表）；推通道 = AgentsMD 注入缝。三通道设计见 findings/2026-08-29-memory-three-channel-design.md（仓外设计笔记，不随仓分发） |
| 收束质量门（FinalGate） | 三层约束（事前审批/事中 ErrFeed）的收束空位：自然收束后按 `Options.FinalGate`（SessionBrief 闭包——按模式/形态开门）强制验证，失败经 harness_note 门卡 + 反馈消息入史回灌重跑（有界——MaxRetries 负数=缺省 2、0=零回灌首验即报错，codex Guardian 普通/cyber 两档对位），耗尽 error 收束不静默放行；checker panic fail-closed；挂起/中断/错误轮不触发。**判据归应用**（`GateChecker`——build/test 命令或自包对抗审查），基座只持门循环机制 |
| 持久完成目标（goal 域） | `Options.Goal`（nil = 不挂零变化）：每会话一个跨轮次持久目标——get_goal/create_goal/update_goal 三工具（主面专属，不进 spawn 白名单源）；目标态随会话记录持久化（fork/Side/Reattach 继承）+ `goal_change` 事件落流（全快照载荷，回放真源）。权威门控：create/edit/pause/resume 需**当轮 direct-human**（直接输入/用户排队/运行中补充三源置位；系统注入〔notify/goal〕不计——Kind 白名单）；complete/blocked 另接受 **goal 轮**（`GoalConfig.AutoContinue` 开启后引擎注入的非 human 自续轮——第二权威源）；**模型不能解除暂停**（resume 命中当前暂停目标硬拒——人类通道 = `Session.ResumeGoal` 等公开变异方法，应用接 /goal 类命令）；CAS revision 比对。**GoalDriver 自动续行已落**（`AutoContinue`，设计件 findings/2026-09-22-goal-driver-design.md）：自然收束时目标仍 active 即注入 goal 轮自续（`[goal 轮 N/M]` 心跳文案，Kind=goal 排队注入，与用户并发 Run 同锁序列化）；`rounds_started` 轮预算（预约计数不动 Revision）耗尽原子转 blocked（round-limit）；暂停/完成/受阻收束后自然停（无栅栏——dsh 竞态坑面在 einox 单驱动点结构下不成立）；`rounds_started` 随快照持久化、fork 继承共享起点 |
| auto 档模型评审门（auto review） | `Options.AutoReview`（nil = 不挂零变化——**实验态**，装配即知情决策）：auto 档工具调用执行前由 reviewer 模型分级——low/medium+allow 放行、medium+deny **挂起审批卡问人**（人补授权；走既有合并决议/路由/超时通道）、high **无条件硬拒**（人类明确要求也拒，不发卡）、评审任何失败 fail-closed 挂起问人。reviewer 路由 = NewModel/Model 覆写 ?? 当前会话路由 + 温度 0（dsh 实证形态）；评审输入五段（固定策略 + 环境/项目约束/角色标注历史/待决动作）；输出封闭 JSON 协议（六合法组合，重复成员/尾随文本拒收）；权威五角色（human-instruction > direct-parent-instruction > constraint > checkpoint > fact）判授权。**只能收紧不能放宽**：manual/plan 人审与 ArgsForce 红线不受影响；**不缓存不豁免**（逐调用评审）；机制面（todo/ask/plan/goal）与 ArgsSkip/ArgsForce 既有豁免照旧；主面专用（子代理/拓扑子面不挂）。成本画像：每次被评审工具调用一次评审模型调用 |
| 挂起-续流通道 | `contract.Suspend` 哨兵 + 引擎 Interrupt×Resume：审批卡、结构化提问、计划卡共用同一机制。`Resume` 入口整备：单锁原子查清挂起域 + 翻 running + 挂 runDone——重复/并发第二个 Resume 即拒（明确 error 事件而非脏重放：checkpoint 不随 Resume 消费，迟到放行 = 加载旧检查点重执行）；续流执行期状态可见为 running（FlushQueue/Drain 可寻址）。审批挂起期间会话登记挂起项的工具名与入参原文（`PendingItemTools()` / `PendingItemArgs()`——item_id → 工具名 / 入参原文；随会话记录落盘〔`pending_args`〕、重启续接后带回，换卡 / 超时 / 续流一并清空；入参原文只在挂起期间在盘上、不进事件载荷） |
| 检查点 | `engine.CheckPointStore`（Get/Set 两方法），中断/取消恢复与审批挂起续流的事实载体；三卡 State 经 `schema.Register` gob 注册（hitl/askuser/plan 属主包 init），属主包各持 round-trip 兼容回归测试（字段重命名红——gob 按字段名编码，静默破坏存量检查点） |
| 常驻上下文预算（ContextBudget） | `Options.ContextBudget`（0 = 缺省关；`EINO_CONTEXT_BUDGET` 可覆盖）：Instruction + 常驻工具面（业务面+进程件+**会话域件**+spawn/recall：名+描述+参数 schema JSON）合计的超限告警线——超限发一张 `harness_note`（Kind: budget，含分类账本与瘦身指引）+ 服务端日志，不阻断运行（大工具面配 toolsearch 就是合法超标）；会话内只发一次（判定扫事件流既有同 Kind note，跨重启天然不重发）。toolsearch 名单内工具不计（只有常驻面计费）；参数 schema 按模型可见面计（带原文 `Schema.Raw` 的用原文） |
| 会话分叉（Fork / ForkAt） | `Registry.Fork(owner, sid)`：全量快照分叉——record JSON 往返深隔离（零共享指针）、事件 ID 接续、spill 外置域整目录复制、血缘 `harness_note`（Kind: fork，Detail 含源 sid）；挂起域/任务授权/排队消息不带（分叉体无执行体残留，与 Reattach 降级同裁决）。V1 限定源非 running（spill 复制与源外置写并发无锁覆盖）；内存优先、不在内存则磁盘重建（历史会话分叉主场景）；归属不符/未知 sid/源 running 返回 nil。`Registry.ForkAt(owner, sid, anchor)` 锚定分叉（ZCode「从已完成消息岔出」对位）：anchor = 某条 `session_end` 事件 ID（载荷 HistLen>0 才可锚——旧存量零值事件不可锚），事件截至锚（含）、历史截至锚 HistLen、fileChanges/summary 取锚事件载荷重建、事件 seq 接锚 ID；anchor=0 即全量（Fork 同义）。自然收束与错误轮终均可锚（从失败点重试是合法场景）；side 会话不可分叉，其余纪律同 Fork |
| 辅助对话（Side） | `Registry.Side(owner, sid)`：继承主会话当前历史快照的轻量派生会话（ZCode side chat 对位）——快照语义（创建后各自演化，父后续轮不流入）、Model/Effort/Mode/lastUsedModel 继承、事件流置空 + 血缘 note（Kind: side）；Summary/FileChanges/挂起域/排队消息不带。**允许父 running**（核心场景：主任务执行中问快速问题——历史快照持锁安全，spill/工作区父感知共享不复制）；工作区与外置域经 `engine.wsSID` 解析到父域（side 轮末**跳过清理**——父持有清理权；主轮末即清对 side 的可见性影响是共享临时域的固有代价）；`Registry.SidesOf(owner, sid)` UI 寻址（内存+盘面扫）；父删除**级联删 side**（ZCode 语义：主任务删除即辅助对话永久关闭）；side of side 拒绝。`SessionBrief.ParentSID` 透出父身份——应用可据此调 Instruction/工具面 |
| 消息渠道（channel） | `Options.Channels` + `Manager.Channels()`（`engine/channel.go`）：渠道编排机制核——入站 `Handle` 分流（空闲起轮/运行中 Steer 排队/挂起接决议续流）、常驻事件订阅出站（`ChannelSink.Deliver`，覆盖挂起期与后台通知——补齐 live 回调绑定 Run 生命周期只覆盖执行期的缺口；水位 + 间隙/静默双路补投）、`Approve`/`Answer` 决议回写（合并卡空 itemID = 全批/全拒逐项登记）、`Cancel` 停轮、`Push` 主动通知、排队控制面 `EditQueue`/`RemoveQueue`（C6 inbox 控制件——sid 寻址 + 所有权围栏）、`(channel, chat)→sid` 绑定表（UserTree 落盘，重启经 Reattach 找回，删除自愈）。渠道协议与渲染归适配器（三层结构见下节） |
| 后台任务个体控制（C6） | `Manager.CancelSpawn(sid, spawnID)`：取消单个后台派生（会话域寻址即父权威——dsh interruptByParent 同构；取消走既有失败收尾通知，其余任务无扰；全停 `CancelSpawns` 照旧）+ `Manager.LiveSpawns(sid)` 在途清单（dsh catalog 的活态发现面——durable 编目无对象：einox 子代理无持久身份，显式不做记档见 findings 设计件 §4） |
| 优雅停机（Drain） | `Registry.Drain(deadline)`：取消全部 running 态会话并有界等执行体收尾（走中断链：终态事件+检查点+中断注记全落），到点未收尾的 SID 如实返回（调用方记日志不阻塞停机）；挂起态无执行体不在列（跨重启 RearmPendingTimer 续表）。应用停机序 = HTTP Shutdown → Channels().Close → Drain → store Close（先停渠道事件投递面，再收执行体；终态落盘依赖 store 存活） |

### 渠道三层（channels/）

消息渠道按「llm 供应商内置目录 + 自定义」同款模式分三层——**通道编排机制归基座，渠道协议实现与消息形态归装配**：

| 层 | 载体 | 职责 |
|---|---|---|
| ① 机制核 | `engine/channel.go` | 渠道无关的编排泵（绑定/分流/常驻订阅/决议回写/停/推）——引擎只见「文本轮次进、事件流出」 |
| ② 官方通用件 | `channels/feishu`（飞书长连接 + 卡片渲染）、`channels/voice`（流型语音供应商口，**占位零实现**——转写/合成接口待首个实现定稿） | 开箱即用；不 import 则 SDK 依赖不进构建 |
| ③ 业务自定义渠道 | 业务仓 | 实现 `engine.ChannelSink`（出站渲染）+ 持有协议收发调 `Handle/Approve/Answer` 即成——小众渠道的家不在基座 |

**渠道形态谱系**（同一端口，差异全在适配器）：**消息型**（飞书/SMS 等——离散文本轮次，全特性）；**流型**（实时语音——适配器做媒体处理与转写分段，`text_delta` 增量喂流式合成、打断→`Cancel`、口头决议→`Answer`）；**主动型**（`Push` 推系统通知 + 后台完成注入自续的引擎既有语义，触发源归应用）。多 agent 共用渠道 = 应用层多 Manager/多 Gateway 组合，基座不建路由器。

### 事件流（contract.Event）

事件流是 **einox 自建的契约面**（eino 的流式原语经引擎消化，不外露）：`contract.Event{ID, Event, Data, Ts}`，传输无关（SSE/WebSocket/CLI 编码归应用）；`Run`/`Resume` 的回调实时扇出，同时落会话记录——**回放与 live 同源**（切回/回放时，审批卡/提问卡/计划卡的终态以事件流重建）。落盘节奏：`Record` 实时入会话 Events（内存），persist 在状态迁移点（用户消息入史/挂起/轮末收束/中断）+ **工具边界节流**（每个 tool_result 后补一次 persist——轮内崩溃不丢已完工具轮，频率有界 = 工具调用数）。31 种事件按域分组：

| 域 | 事件 |
|---|---|
| 生成流 | `text_delta` / `thinking_delta` / `usage`（含整形后出站口径估算与“整形节省”注记；`spawn_id` 非空 = 后台子代理面用量上卷〔估算四项为零〕；est_tools 口径 = 名+描述+参数 schema JSON、含会话域件，存量值较早期版本偏大属纠偏；带原文 schema 的工具按原文计） |
| 工具 | `tool_call`（参数摘要 + 行为标记）/ `tool_result`（Digest+Preview、文件变更信封 `+A -D`） |
| 挂起交互 | `approval_request/decision/timeout`（**合并决议卡**：一轮并行写聚合一卡 N 项、逐项决议；T6：request 载荷 `requester_id/name`〔谁的动作——当轮说话人，回退 Owner〕 + `target_id/name`〔路由「问谁」——Options.ApprovalRouter 裁决，空 = 不路由〕、decision 载荷 `decider_id/name`〔谁决议的——DecisionGuard 启用时校验目标一致性，mismatch fail-closed 拒绝〕；request 载荷逐项带 `call_id`〔发起该项审批的工具调用 id——与 `tool_call` / `tool_result` 的 `call_id`、工具钩子载荷的 `CallID` 是同一个键，同一次调用在审批、钩子、事件三处靠它对得上；顶层 `call_id` = 首项镜像（旧回放 / 旧前端按 N=1 单卡渲染），合并卡逐项看 `items[*].call_id`。回放兼容：`omitempty`，旧事件没有这个键、反序列化即为空；空 = 取不到〕）/ `ask_user_request/decision/timeout/ignored` / `plan_request/decision/timeout` |
| steering 与通知 | `steer_queued/updated/removed/reordered/injected` / `notify_queued/notify_injected`（后台子代理完成回传）/ `user_message`（T6 多参与者：载荷 `speaker_id/speaker_name`——谁说的，空 = 单用户） |
| 过程 | `todo_update` / `harness_note`（系统通知卡，**Kind 取值封闭集**：`offload` 外置 / `compaction` 摘要压缩 / `gate` 质量门回灌 / `failover` 降级链装配失败留痕 / `budget` 常驻面超预算告警 / `fork` 会话分叉血缘 / `side` 辅助对话血缘 / `channel_push` 渠道主动推送 / `snapshot` 工作区快照（C4——应用撤销通道，Title 带 tag 与文件数）/ `restore` 工作区恢复（快照 tag 回滚——idle 态守卫）——新 Kind 属前端可观察的软契约增长，增改须同步本表）/ `subagent`（子代理过程流，SpawnID 归组，done/failed 终态〔载荷 `stop_reason`：completed/aborted/error/max_tokens 细分 + failed 附 `partial` 半成品——dsh stopReason 形态对齐〕） / `subagent_spawned` / `subagent_stopped`（D12 子会话记录面的父流生命周期事件——`SubAgents.ChildSessions` 开启时每次 spawn 派发各记一对，是子会话目录的权威回放源：spawned 载荷 `child_session_id`/`agent_id`〔spawn 短键〕/`execution_id`〔进程域前缀 + 短键，重启前后必不同〕/`agent_type`/`title`/`background`/`parent_tool_call_id`；stopped 载荷 `status` 取值封闭集 completed|failed|cancelled + failed/cancelled 附 `error`/`partial`——lost 不落流，由 `Manager.SubagentRuns` 按「已派发、无 stopped、本进程不在册」合成） / `turn_backup` / `turn_backup_reverted`（D2 逐轮变更自动备份——`Options.TurnBackup` 开启时每个收束的执行体至多一条 `turn_backup`〔载荷 `files`/`additions`/`deletions`/`items[{path, additions, deletions, write_count, tool_names}]`，备份 id = 本事件 ID；先于 `session_end` / `error` / `*_timeout` 落流〕；撤销成功记 `turn_backup_reverted{ids[]}`——明列被回退的全部备份）/ `participant_update`（T6 参与者名册变更，Kind 封闭集 joined|updated|left——回放重建 roster 的真源）/ `model_change` / `instruction_change`（N1 有效系统提示词变更——回放重建「模型实际看到什么」的真源；首调即落基线、此后仅变更落，载荷 `text` 为变更后完整 Instruction）/ `image_offload`（C3 图片预算省略决策——durable 选择集：载荷 `items` 各含 `id`〔occurrence 标识〕+ `path`；已提交的省略跨请求粘滞〔换模型/预算变大不回看〕，恢复 = 模型重读路径产生新 occurrence）/ `transport_retry`（重连在途——前端回卷当前段半截显示）/ `goal_change`（C4 持久完成目标变更——载荷 `operation` 取值封闭集 create|edit|pause|resume|complete|block|clear + `goal` 全快照〔`id`/`revision`〔CAS 依据〕/`objective`/`phase`〔active|paused|blocked|complete〕/`blocked_code`/`blocked_msg`/`max_goal_rounds`/`rounds_started`〔goal 轮预算消耗——引擎簿记不动 revision〕〕；clear 为墓碑形态 `cleared_id`/`cleared_rev`） |
| 收束 | `session_end`（摘要 + 文件变更清单 + HistLen 轮末历史长度——ForkAt 锚定数据）/ `error`（Code：CONFIG / SERVER / TRANSPORT / ABORTED / AUTH / RATE_LIMIT / OVERFLOW——超窗：manager 裁剪重装配有界重试一次后才如实报错）/ `interrupted`（打断收尾，非故障形态） |

**事件词表冻结（2026-09-06，T6 多参与者批次一裁决）**：上表事件名（Kind）与既有载荷字段名此后**只增不改名不删除**（软契约增长纪律收紧为冻结——dsh 开放词表「多人会话语义改不动」的反面教训，见选型评估报告）；新增事件/字段须同步本表并附回放兼容说明（omitempty、旧数据零值回退）。多参与者身份字段集（speaker/requester/decider/participant）属冻结首批成员。

## 工具族（tools/）

工具按装配方分三类：**会话域件**（引擎随会话装配，root 自动圈进会话工作区：todo / 提问 / 计划 / 文件面 / 命令 / 补丁）、**工作区件**（`office`——需工作区根，由应用在 `Tools` 内构造）、**进程级件**（无会话态，应用经 `ProcessTools` 选择加入：时钟 / 网页抓取）。会话域件可经 `SessionToolsOff` 按族裁剪（todo/ask/plan/fs/cmd/patch；极简装配物理移除执行/写面，`recall` 由 `Options.Recall` 选择装配——见下行；裁 fs 族即放弃 reduction 外置换指针取回——超长工具结果只剩截断头尾，见 [04-assembly.md](04-assembly.md) 裁剪表）。仓挂载类定制工具族（worktree 挂载/git 面）归应用层——应用在 `Tools` 内自装配，工作区持久/写保护经 `WorkspaceKeep`/`WorkspaceProtect` 声明（见 [04-assembly.md](04-assembly.md)）。

| 包 | 工具 | 说明 |
|---|---|---|
| `tools/applypatch` | `apply_patch` | `*** Begin Patch` 格式补丁改文件：多文件增/改/删/改名、四档模糊匹配、多块锚点、事务性（任一失败全部不落盘）、`dry_run` 预检参数（解析/定位/冲突计算不落盘）、未命中时最近似内容相似度提示（行位+相似度+首行内容——模型自纠回路）；`ProtectDirs` 写保护区——任一目标（含 Move to 改名目标）命中即整单拒绝 |
| `tools/fsutil` | `read_file` / `list_dir` / `search_files` / `delete_file` / `edit_file` | 工作区文件面：行号区间读（超宽行截断可放宽；二进制嗅探拒读；同参重读 unchanged 短路）、目录清单、glob+正则内容搜（rg 语义：output_mode=content/files/count、context_lines 上下文行、max_results 可调、并行扫描、内置忽略集 + .gitignore 简版 + 隐藏目录跳过）、精确替换（8 档匹配降级链：精确→空白→引号/标点归一→行号前缀剥离→转义归一→首尾锚定；多命中报全部行号消歧；read→edit 防盲改门——读过/视野完整/mtime+size 指纹未变三关，跨轮经 `ReadState` 锚保持）；路径圈进工作区根，穿越显式拒绝；`ProtectDirs` 写保护区——delete_file/edit_file 命中即拒（读面不受影响） |
| `tools/runcommand` | `run_command` / `task_output` / `task_stop` | 工作区内 shell：超时自动转后台（默认 120s 到点收编任务表不杀进程，返回 task_id——zcode auto_on_timeout 对位；上限 10min）、cwd 相对路径圈禁、env K=V 注入（键黑名单 fail-closed）、输出头尾截断或 tail_lines 尾行取样、后台任务制；`IsSafeReadCommand` 白名单供审批豁免（管道分段判定——两段均白名单即豁免；env 赋值前缀剥离 `VAR=x cmd`）；应用侧任务查询缝 `Tasks`/`TaskOutput`/`StopTask`（快照带 root 归属与冻结时长——设计件 findings/2026-09-22-runcommand-taskquery-seam-design.md） |
| `tools/todo` | `todo_write` | 任务清单全量覆盖写（模型不易漂移），事件化实时扇出 + 回放可见 |
| `tools/askuser` | `ask_user` | 结构化提问（单选/多选/自由输入），挂起-续流通道，超时 fail-closed |
| `tools/plan` | `submit_plan` | 计划卡：plan 档批准 = 授权任务期全部写；manual 档仅确认方向；auto 档落档即走 |
| `tools/webfetch` | `web_fetch` | URL → 正文 markdown 提取（剔框架噪声；域限制/大小上限/超时）；可注入 egress 出口校验 |
| `tools/currenttime` | `get_current_time` | 时钟/周界语义（周期与 deadline 计算的确定性底线） |
| `engine`（记忆拉通道） | `recall` | 跨会话检索本 owner 历史会话（`Options.Recall` opt-in）：三模式——关键词检索（投影：标题/任务/摘要/用户消息/助手文本/工具名，thinking 与工具结果不入）/ sid 精确深读（逐轮 digest，4000 字头截 + offset 续读）/ 最近列表。授权五律：owner 域隔离、恒排除当前会话、有界（≤20 条/扫最近 50 会话）、摘要级不回原始事件流、结果当数据不当指令 |
| `tools/office` | `write_docx` / `read_docx` / `write_xlsx` / `read_xlsx` / `read_pptx` | 零依赖 OOXML 读写（标准库 zip+xml）：docx blocks（标题/段落/列表项/表格）、xlsx 生成与读取；路径圈进工作区 |
| `tools/egress` | （校验器，非工具） | 出口治理 `Validator`：私网默认阻断（RFC1918 等）+ CIDR 白名单 + 命令串 URL 预检 + DNS pinning |

另有 `einoext` 桥：eino-ext 官方组件全量接入（含 `mcp_*` 远端件，`MCPSpec{URL, Cmd}` 配置）。

**渐进披露守则**（业务工具面设计指引，零代码）：能力优先做成自足短描述的工具；说明文档按需读取（`web_fetch` / `read_file` 指向 README，不把文档常驻进描述）；大工具面走 `tool_search` 检索后可见——「按需读、用时付 token」。基座侧机制载体已备：`SkillsDir` 中间件（skill 物化、按需装载）即渐进披露的基建；与 `AgentsMDMaxBytes`（注入面预算）、`ContextBudget`（常驻面账本）构成常驻面治理三件套。

## harness（运行时脚手架）

| 能力 | 说明 |
|---|---|
| 出站上下文经济（reduction） | 工具结果超 8192 字符截断 + 外置换指针（会话域 `spill/`，`read_file` 虚拟路径取回、跨轮不失效）；历史超 30% 窗口清除旧轮（保尾 2 个工具轮；清出不足 5% 窗口不动——缓存代价闸）；窗口未知时只截断不清除；TokenCounter 按整形后口径计数 |
| 长会话摘要（summarize） | adk summarization 中间件：上下文达 70% 窗口触发摘要、保 skill 指令；摘要指令为结构化段落版（任务目标/关键结论/文件与代码/issue 全景/todo 状态/未决/进度与下一步——zcode compact 模板骨架 + einox 水位哲学）；摘要模型 Failover 降级链（`SummarizerFallbackModels`），链尽走清窗兜底不外抛 |
| 子代理编排（subagent / spawnbg） | `spawn` 原语：同步调用（回合级 fork-join）与后台派生（即回 agentId、完成通知注入父输入）；子面工具白名单 + DenyTools 硬校验、并发信号量 |
| 确定性拓扑（topology） | supervisor / deep 官方 prebuilt 接线（确定性场景选配，默认单 agent react） |
| 动态工具装载（toolsearch） | `ToolSearchPolicy`：名单外常驻、名单内经 `tool_search` 检索后可见——大工具面的上下文瘦身 |
| vision 包装 | `ImageResolve` 注入图片引用解析，工具结果图片在**模型调用边界**升级为携图 user part（tool 角色不收图；模型不支持时明确报错） |
| 工具中间件链（mid） | `Validate`（入参 schema 子集校验——type/enum/数值边界/items/嵌套递归，违规带字段路径转信封回喂；不校验 required——反射 schema 把全部非指针字段标 required，与零值可接受的工具语义普遍不符。**参数声明带原文**〔`Schema.Raw`——目前只有 MCP 新面的工具带〕时改按原文校验、取代投影子集：`required` / type 数组 / `additionalProperties` 都是真的，文案对位上游〔`$.x must be string`〕、至多 20 条；审批包装在首次调用判定之前用同一份校验预检，入参不合法不出审批卡）、`ErrFeed`（可恢复错误转结果回喂模型自纠——Go error 会终止整轮且模型不可见）、`Guard`（防死循环提醒 + 单工具执行硬上限）、`digest`（审批卡/事件流参数摘要，不倾倒原始 JSON） |
| 幻觉工具兜底 | 模型调用不存在的工具名 → `{"ok":false}` 信封回喂自纠（不终止整轮）：toolsearch 名单内工具 miss 附“先 tool_search 检索”指引；名单外报可用名单 + 归一化拼写建议（唯一命中才提示、绝不代执行）。主面/拓扑子面/spawn 子面三处同挂 |
| 工具 panic 隔离 | einoext 桥单点 recover：包装链任一层 panic 收敛为错误信封回喂（进程不崩、模型可换参自纠；Guard 死循环计数照常防 panic-重试循环） |
| 订阅式工具钩子（Hooks） | `Options.Hooks`（nil = 零变化）：挂 ToolWrap 之外的最外层（包装序 hitl → ToolWrap → Hooks → einoext——审计看终局：Pre 先于审批决策触发、Post 收审批拒绝信封与工具原始返回〔reduction 外真值〕+ 耗时）。Pre 返回 error = 拒绝执行、`{"ok":false,"error":"pre-hook: …"}` 信封回喂（只能收紧不能放宽——与 ToolWrap 同纪律）；Pre panic fail-closed 转拒绝、Post panic 记日志不破坏运行；主面与子代理面同挂（wrapFace 共用），spawn 派发本体不经钩子。一次工具调用 Pre 只跑一次——挂起续流的重放不重跑（Post 仍两次：挂起时以 Err=Suspend 观测一次、续流后以终局结果观测一次）；载荷带调用 id `CallID`（与 `tool_call` / `tool_result` 的 `call_id` 同键）与上下文回喂口 `AddContext`（回喂的文本在本轮下一次模型调用前作为一条 user 消息注入、入会话历史；只开给主面、不新增事件——形态与边界见 [04-assembly.md](04-assembly.md) `Hooks` 行） |
| skill 机制 | `SkillsDir` 指向物化目录即挂 skill middleware（agentskills.io 标准发现）；物化归应用 |
| AGENTS.md 注入 | `AgentsMD` 清单按序注入（eino agentsmd 中间件白拿）：transient 不入历史/检查点、@import 递归（深度 5）、字节预算超限即止（跳过留服务端日志，codex tracing::warn 同级——非用户弹窗）、挂 summarization 之后不被压缩。发现逻辑归应用清单（ZCode 双层形态 = 用户级文件先、工作区级文件后收窄覆盖） |

## 提示词（prompts/）

| 出口 | 内容 | 注入时机 |
|---|---|---|
| `prompts.Coding()` | 编码工作模式：编辑纪律（apply_patch 优先/不动不明来源/破坏性命令先问）、验证纪律（改完必须验证、失败读输出定位再改）、apply_patch 格式规范、侦察纪律（先侦察后改/顺依赖定位/测试先行/file:line 引用）、完成判据（验证背书/影响面清点/如实报告）、最小重跑范围（目标包优先/后台收割） | 工作区工具面在场时由应用拼进 Instruction（`SessionToolsOff` 裁掉 fs/cmd/patch 族时勿拼） |
| `prompts.Orchestration()` | 子代理编排：何时派发（可并行独立子任务）/如何派发（简报自足）/后台派生纪律（禁止轮询·sleep·查进度·重复在途工作）/结论聚合 | spawn 装配时注入；不装配子代理可忽略 |
| `prompts.Hitl()` | 审批协作档位语义（manual/plan/auto 措辞 + 拒绝后再试纪律 + fail-closed 是设计行为） | ask/plan 族在场时注入（`{Mode}` 由应用替换） |
| `prompts.Subagents()` | 子代理参考模板 ×3（侦察〔只读强约束〕/实现〔先侦察再动手〕/审查〔逐条核对+严重级别〕） | spawn `Instruction` / Topology `SubAgentSpec` 引用；{task} 由派发方填充 |
| `prompts.Environment(Facts)` | 环境段模板（工作区根/挂载区/写保护区/日期/仓状态/档位；空素材行省略） | 应用采集素材拼装，放 Instruction 末尾（环境事实每轮变化最大，利于前缀缓存——排序纪律只在 assemble 知识层约定） |

## 沙箱（sandbox/）

`run_command` 与 `python_execute` 内层执行面的沙箱（`sandbox.BuildCommand` 单点——argv 直执行形态经 POSIX 单引号 quote 过 Provider cmdLine 通道），后端经 `sandbox.Provider` 注入；`Policy.Backend` 姿态（缺省 auto：不可用裸跑+告警；`require`：不可用 fail-closed 拒跑，2026-09-22 D1 接线）。策略模型、部署前提与平台限制见 [05-sandbox.md](05-sandbox.md)：

| 平台 | 机制 | 构建标签 |
|---|---|---|
| Linux x86_64/arm64 | Landlock（文件访问围栏）+ seccomp 经典 BPF（default allow + deny 清单：ptrace / process_vm_rw / io_uring 恒禁；断网档追加禁 connect 等网络 syscall，AF_UNIX 同禁——防 docker.sock 类逃逸）+ rlimit | `linux && (amd64 \|\| arm64)` |
| Linux 其他架构 | stub（探测即不可用告警） | 其余 linux |
| Windows | restricted token（drop 权限 SID + 受限进程令牌） | `windows` |
| macOS | Seatbelt（sandbox-exec 配置档） | `darwin` |

策略 `sandbox.Policy`（`Options.Sandbox` 为 nil = 不沙箱）：`Mode`（`read-only` / `workspace-write` / `danger-full-access`——字符串即枚举值，构造期 `Validate()` 校验）+ `Network` 开关 + `WritableRoots`（围栏内可写根，如持久缓存目录）+ `Env` 注入（缓存重定向——围栏内 HOME 不可写，不重定向 go build 硬失败）+ `EnvMode` 环境档（缺省 inherit 全继承；`minimal` 白名单——凭据面默认不进围栏，业务所需环境经 `Env` 显式注入）。

缺省后端 `OSProvider` 平台内建——OS 级走 re-exec 哨兵协议，应用 `main` 需挂 `sandbox.RunHelper` 钩子，装配期探测、不可用启动告警；容器等自定义后端经注入位替换，无哨兵依赖。`DockerProvider` 是一次性容器过渡形态（策略翻译进容器参数，`ProtectedReadOnly` 经嵌套 ro bind 可治；daemon 不可达 = 容器隔离失效，按姿态降级裸跑 + 启动告警，详见 [05-sandbox.md](05-sandbox.md)），终局为每会话长驻容器，接口形状不变。

### 隔离边界随部署形态选择

内核沙箱只是防线之一，**边界选在哪一层是部署决策**——沙箱、出口治理、HITL 审批 + 工作区圈限各层独立生效，组合成纵深：

| 部署形态 | 边界选择 |
|---|---|
| 服务器形态（B/S、多用户） | 服务整体容器化 = 第一层粗粒度边界；应用面靠审批矩阵 + 会话工作区圈限；OS 沙箱选配开启 = 第二层纵深（防容器内横向移动与运维配置失误） |
| 终端形态（应用以 CLI 跑在用户本机、单用户） | 无容器边界，命令直接落在宿主 OS——Landlock/seccomp / Seatbelt / restricted token 就是主执行边界（终端编码 agent 的通行形态） |
| 学习 / 研究 | 容器即边界，内层沙箱可省：接受容器内不设防（agent 可达容器内一切），以容器边界护住宿主。注意默认容器**共享内核、是粗粒度边界而非强安全边界**——保持非特权运行、裁剪能力集；需要强隔离再上 gVisor / 微 VM |

与沙箱正交的**用户态出口治理**：`egress.New(allowCIDRs)` 覆盖 web_fetch 前置与 run_command 命令串 URL 预检（内网段白名单即工作面）。

**单进程会话域**（架构边界声明）：会话态在进程内存（`session.Registry`）、Store 契约为文件树形——多副本部署需按 owner 粘性路由到创建会话的进程；库形态单二进制部署下此边界自然成立。

## 模型面（llm/）

**接入与适配（铁律）**：baseurl + key + 协议组件只买到方言交集面（messages+tools → 文本+tool_calls+usage，同步/流式）——「接入」零适配成立，且仅此成立。交集之外的一切差异都是「适配」的义务：**多供应商 + 产品级功能 ⇒ 必须适配，没有第三条路**（零适配、多供应商、产品级三者最多取二——零适配+多供应商=交集面 demo；零适配+产品级=锁死单家用原生 API）。差异只经三口收编，各归其位：

| 差异性质 | 收编口 | 例 |
|---|---|---|
| 转形——能力各家都有，编码不同 | `Dialect` 思考方言 / vision 路由 / `Classify` 错误归约 / `NewHistoryShapeModel` 出站整形 | BudgetTokens ↔ reasoning_effort ↔ 私有 thinking 块；anthropic type 字符串 ↔ DeepSeek 错误码表 ↔ 智谱业务码 |
| 能力对账——这家有那家没有，适配不能无中生有 | `ModelSpec` 元数据 + 组装期 fail fast / 降档 | `NoToolCalls`、`Input` 视觉位、effort 方言 max→high / off→none（词表对齐宁降不发 400）、GLM 关档线格式照发由端点表态 |
| 越界面——方言词汇表里没有该能力 | 退出统一面，厂商专属代码归应用 | Files API、Batch 异步、服务端会话状态（`responses` 占位） |

纪律：厂家私有知识绝不写进通用分支，只走上述三口；"OpenAI-compatible" 是营销承诺不是合同，兼容偏差以实测为准（thinking 回传行为即实探测订正的先例）。

| 能力                | 说明                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                                 |
| ----------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| 模型工厂              | `llm.NewChatModel(ctx, provider, model, effort)`：kind=anthropic → Anthropic Messages 组件，kind=openai → Chat Completions 组件                                                                                                                                                                                                                                                                          |
| 厂家预设              | `BuiltinProviders` 内置 DeepSeek 官方推荐 openai 端点（api.deepseek.com + deepseek 方言）与智谱 GLM 端点（openai 协议 Chat Completion：GLM-5.3 纯文本 + GLM-5.3-Flash 多模态）；DeepSeek /anthropic 端点不预置——自定义 Kind=anthropic 可接（思考走协议原生预算档零方言）；`Resolve` 原样 / `ResolveMerged` by-ID 参数补全（用户显式值优先，密钥/启用权不受内置影响）；**应用预置注入面与应用挑选权（2026-09-02）**：`ResolveFileCatalog`/`ResolveCatalog(st, catalog)` 应用自备完整目录（= 挑选的基座标准供应商子集 + 应用私有全集，呈现与运行时同源；目录外条目即使存量配置也不被补全——排除语义），便捷档 `ResolveFileMergedWith`/`ResolveMergedWith(st, extra)` = 全量内置 + extra；**规格改写工厂缝**：`llm.RewriteSpec(rewrite)` 构造经应用规则改写 ModelSpec 再行构造的模型工厂——厂家特有协议与参数适配（出站模型名变体/限额/采样等）归应用层在此完成，基座只有能力套件、零厂家知识 |
| 网络容错              | ① 流式空闲哨兵（两 chunk 间静默默认 120s，非整请求超时——长思考流不误杀）+ Generate 总超时 300s；② 有界重连（默认 3 次，引擎在模型调用边界内重启，半截段不入史）；③ 错误分类（`Classify` 单一权威：429/5xx/网络类可重试，401/403/402/400/422 致命立即停机，未知保守不重试；openai 协议错误体业务码细化——智谱 429 族欠费/套餐类码致命不空转重试）；④ 主模型 Failover 降级链（`FallbackModels` 复合键清单——重试耗尽按序换备模型、每档各享完整重连预算，切换发 model_change 事件，致命类不降级）。env：`EINO_LLM_IDLE_TIMEOUT` / `EINO_LLM_GENERATE_TIMEOUT` / `EINO_LLM_RETRIES` |
| 采样参数              | `ModelSpec.Temperature/TopP`（nil = 不发字段走端点默认——推理端点常拒绝显式 temperature；随会话模型快照粘住，会话内不变即前缀缓存友好）                                                                                                                                                                                                                                                                                                        |
| 能力门控（NoToolCalls） | `ModelSpec.NoToolCalls` 明示模型不支持函数调用（人工维护元数据；能力是模型属性故在 ModelSpec——同 provider 各模型可不同）：置位且工具面非空（含会话域件/spawn）→ assemble 期 CONFIG 错误，不等首轮运行期报端点方言各异的错                                                                                                                                                                                                                                                   |
| thinking 双协议映射    | effort 四档（off/low/high/max，关档 2026-08-31 回归——能力归机制，模型能否真关由端点定）：anthropic 协议 = 关档不发思考块、其余档预算分档（BudgetTokens），openai 协议 = 思考方言（`dialect=deepseek` / `dialect=glm` 关档 thinking disabled、开档发扩展字段+档位直传 / `dialect=effort` 通用 reasoning_effort〔off→none、max→high 对齐 OpenAI 词表〕/ 空方言零思考字段）                                                                                                                                                                                                                     |
| 出站整形              | `NewHistoryShapeModel`：在途带 tool_calls 的 assistant 思维链保留、已结算轮剥离（DeepSeek 等端点的协议要求；anthropic 协议同规则、另剥 thinking Extra 双键）；会话存储保真不动。**在途界 = 最近一条开轮 user 之后**——工具结果之后插入的 user 消息（钩子上下文 / 运行中补充 / 系统通知 / 打断标记）不结住本轮，其后的工具循环 reasoning 照带                                                                                                                                                                 |
| 调用 id 规范化        | `NewToolCallIDModel`：模型出口的调用 id 规范化——空调用 id 补生成（`tc` + 16 位 hex）、同一条 assistant 消息内的重复调用 id 给后者换新（两个都执行）；只改 id，工具名 / 入参 / 顺序 / 分片结构原样，正常 id 原样透传；流式「某 Index 的首个分片定 id、后续分片跟它」；作用域 = 一次模型调用（重试按尝试隔离）。引擎在模型构造链上默认挂（`HistoryShape` 之后、模型 I/O 记录之内——降级链 / 主 / 子代理 / 摘要 / 拓扑子五面同挂），应用不必自己装配                                                                                                               |
| `NormalizeEffort` | 档位归一唯一权威（四档原样；旧值 on/max→max、off 恢复关档本义，未知→默认 low）。2026-09-06 迁 `contract`（会话域契约语义——`session→llm` 单函数依赖边消除；错误码常量 `contract.ErrCode*` 同批收口为封闭词表单一真源） |

## eino 地基面

业务代码不直接依赖 eino，下列能力全部经 einox 的装配面透出。开发业务 agent 时需要知道底层有什么、从哪层来、经哪个面用：

| 能力 | 来源 | 经 einox 的消费面 |
|---|---|---|
| 消息 schema 与模型接口 | eino 核心 | 引擎内部；业务只见 `contract` 的事件与结果 |
| 模型协议组件（Anthropic Messages / OpenAI Chat Completions） | eino-ext `model/claude` `model/openai` | `llm.NewChatModel` 按 `ProviderSpec.Kind` 选型 |
| adk agent 内核（ReAct 循环、Interrupt×Resume、checkpoint 接口、中间件位、summarization） | eino adk | 引擎装配——挂起-续流（审批/提问/计划卡）、检查点、长会话摘要以其为底座 |
| 模型重试协议 `ModelRetryConfig` | eino adk | 网络容错第②层的挂点（`llm.Classify` 作分类回调，白拿既有重试循环） |
| 编排原语与预置拓扑（compose / supervisor / deep） | eino compose+adk | `Topology`（TopologyConfig）确定性场景选配 |
| 官方工具生态：搜索（bing / google / duckduckgo / searxng）、浏览器、命令行、HTTP 请求、顺序思考、维基、MCP 远端件 | eino-ext `components/tool/*` | `einoext.NewExtTools(root, MCPSpec)` 桥接为 `contract.Tool` |

## 其他

| 能力 | 说明 |
|---|---|
| `llmtest` | 测试假模型：注入 `Options.NewModel` 即可零真实端点跑引擎/工具循环测试，支持注错（`Turn.Err`） |
| `workspace` | 会话工作区布局（用户域 `workspaces/<sid>`；`Wipe(root, keep…)` 持久子区经声明豁免、其余任务收尾清理） |
| `contract` | 最小契约面：`Tool` / `ToolInfo` / `Schema` / 事件 / `Suspend` / 行为标记（BehaviorRead/Write/Exec）——业务只见此包 |
