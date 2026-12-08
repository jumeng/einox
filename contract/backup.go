package contract

import "context"

// 逐轮变更自动备份的采集面（D2——写工具经 ctx 上报前后映像；零 eino）。
// 机制：每笔成功的写操作上报 {path, existedBefore, before, after, toolName}
// → 引擎逐笔落盘进会话域待定稿区 → 轮收束时定稿成一份备份（turn_backup
// 事件）→ 查询 / 预览 / 应用（文件级撤销）。开关 = engine.Options.TurnBackup
// （nil = 关：ctx 无上报器，工具侧行为逐字节不变）。
//
// 为什么走 ctx：工具面每轮重组装、实例不留状态，ctx 是「本轮执行体」的唯一
// 伴随物；审批续流后工具以新 ctx 重放（ResumeStateOf 的既有消费即证明），
// 同一注入点（Run/Resume 共用的 beginTurn）保证续流体同样在上报。

// WriteReport 单笔成功写操作的前后映像。
type WriteReport struct {
	Path          string // 工作区相对路径（工具入参原样——摘要与展示键）
	Abs           string // 解析后的绝对路径（词法路径：会话工作区内或挂载点下——恢复寻址键）
	Tool          string // apply_patch | edit_file | delete_file | run_command（shell 差分）
	ExistedBefore bool
	Before        string // 写前全文（ExistedBefore 且 BeforeOmitted 为空时有效）
	After         string // 写后全文（Deleted 为假且 AfterOmitted 为空时有效）
	Deleted       bool   // 末态为删除
	// BeforeOmitted / AfterOmitted 内容省略原因（空 = 已存）：binary（含 NUL
	// 或非法 UTF-8——JSON 字符串化会把非法字节换成 U+FFFD，静默损坏备份）|
	// too_large（超单文件上限）| dir（目录整删——回退模型严格逐文件，不备份）。
	// 省略内容的路径预览时 unsupported_checkpoint。
	BeforeOmitted string
	AfterOmitted  string
	// Added / Removed 工具自报的增删行数（内容省略时摘要计数的兜底；有内容
	// 时以行 diff 净差异为准）。
	Added, Removed int
	// Shell shell 差分路径（run_command 前后 stat 差分只取路径、不存内容——
	// 进摘要，回退时列 bash_ignored）。
	Shell bool
}

// ShellScope 命令执行作用域：Begin 即取工作区 stat 快照，End 在命令结束后
// 做差分并把期间被改动 / 新增 / 删除的路径并入待定稿区。
type ShellScope interface{ End() }

// WriteReporter 写工具上报口（engine 经 beginTurn 注入；工具侧经
// WriteReporterOf 取用——nil = 未开逐轮备份，零变化）。
type WriteReporter interface {
	Write(r WriteReport)
	Shell() ShellScope // nil = 不探测 shell 改动
}

type writeReporterCtxKey struct{}

// WithWriteReporter 注入写上报器。
func WithWriteReporter(ctx context.Context, rep WriteReporter) context.Context {
	return context.WithValue(ctx, writeReporterCtxKey{}, rep)
}

// WriteReporterOf 读取写上报器（nil = 无上报上下文）。
func WriteReporterOf(ctx context.Context) WriteReporter {
	rep, _ := ctx.Value(writeReporterCtxKey{}).(WriteReporter)
	return rep
}

// ---- 事件载荷（父会话流）----

// TurnBackup 轮收束定稿的逐轮变更摘要（turn_backup 事件；零文件不记，开关关
// 零事件）。ID = 本事件的 ID，同时是备份目录名——查询 / 预览 / 应用以它
// 寻址（载荷不带 id——事件 ID 由 Record 分配，并发记录下预知会错位）。
// 一次执行体收束至多一条；审批续流不拆轮（挂起前的写由收束体并入同一
// 份）；goal / 钩子 / 后台通知续行各成一轮，聚合归应用。
type TurnBackup struct {
	Files     int              `json:"files"`
	Additions int              `json:"additions"`
	Deletions int              `json:"deletions"`
	Items     []TurnBackupItem `json:"items"`
}

// TurnBackupItem 单路径净差异（同路径多次写 = 首写前映像对末写后映像）。
type TurnBackupItem struct {
	Path       string   `json:"path"`
	Additions  int      `json:"additions"`
	Deletions  int      `json:"deletions"`
	WriteCount int      `json:"write_count"`
	ToolNames  []string `json:"tool_names,omitempty"`
}

// TurnBackupReverted 撤销回执（turn_backup_reverted 事件——明列被回退的全部
// 备份 id；投影层据此把对应轮头置 reverted）。
type TurnBackupReverted struct {
	IDs []int `json:"ids"`
}

// Hunk 行级差异块（统一 diff 形态；行带前缀 ' ' 上下文 / '-' 删除 / '+' 新增；
// 行号 1 基，零行数一侧的起点 = 插入点之前那一行的行号）。
type Hunk struct {
	OldStart int      `json:"oldStart"`
	OldLines int      `json:"oldLines"`
	NewStart int      `json:"newStart"`
	NewLines int      `json:"newLines"`
	Lines    []string `json:"lines"`
}
