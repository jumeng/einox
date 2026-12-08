package engine

// 逐轮变更自动备份（D2——设计件 findings/2026-12-08-turn-backup-design.md）：
// 写工具经 ctx 上报每笔成功写的前后映像 → 逐笔落进会话域待定稿区（崩溃 /
// 挂起 / 中断都不丢已发生的写）→ 轮收束时定稿成一份备份（turn_backup 事件，
// 备份 id = 事件 ID）→ 查询 / 预览 / 应用（文件级撤销）。
//
// 「轮」不是一个执行体：审批挂起的执行体不 settle（续流是新执行体），待定稿
// 区因此挂在会话域——谁最终收束谁把此前全部待定稿写并入同一份备份。定稿点
// = 会话从「有执行体 / 挂起」翻终态的全部位置（settleTurn / 中断收尾 / 挂起
// 超时 / 忽略提问；finishOf 兜底）。
//
// 落盘布局（会话记录树下、工作区之外——不受任务收尾 wipe 影响，随会话删除 /
// 过期整清）：sessions/<sid>/turn-backups/
//
//	pending/<序号>-<随机>.json   待定稿区：一笔上报一个文件
//	<备份 id>/manifest.json     定稿清单：逐路径净差异 + 前后全文 + hunk
//	.journal-<随机>/            撤销应用的补偿日志（成功即删）
//
// 备份域按会话（非 wsSID）：side 辅助对话与父共享工作区但各有各的执行体与
// 轮，待定稿区不得混在一处。

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/internal/linediff"
	"github.com/jumeng/einox/internal/shortid"
	"github.com/jumeng/einox/session"
)

// TurnBackupConfig 逐轮变更自动备份（Options.TurnBackup；nil = 关——ctx 无
// 上报器、零事件零写盘，今日行为逐字节不变）。机制归基座，策略归应用。
type TurnBackupConfig struct {
	// MaxTurns 保留轮数（0 = 20）：每次定稿后裁剪，最旧的先删。
	MaxTurns int
	// MaxFileBytes 单文件内容上限（字节；0 = 1 MiB）：超限不存内容，预览时
	// unsupported_checkpoint。
	MaxFileBytes int
	// ShellDiff run_command 前后工作区 stat 差分（扩展——上游的 bash_ignored
	// 实际不可达）：只取路径不存内容，进摘要、回退时列 bash_ignored。
	ShellDiff bool
	// MaxScanFiles stat 差分单次扫描文件数上限（0 = 20000）：超界或超时
	// （2 秒）即放弃本次探测并记日志。
	MaxScanFiles int
}

const (
	tbDirName             = "turn-backups"
	tbPendingDir          = "pending"
	tbDefaultMaxTurns     = 20
	tbDefaultMaxFileBytes = 1 << 20
	tbDefaultMaxScanFiles = 20000
	tbScanBudget          = 2 * time.Second
	tbDiffContext         = 3
	tbShellTool           = "run_command"
)

func (c *TurnBackupConfig) maxTurns() int {
	if c.MaxTurns > 0 {
		return c.MaxTurns
	}
	return tbDefaultMaxTurns
}

func (c *TurnBackupConfig) maxFileBytes() int {
	if c.MaxFileBytes > 0 {
		return c.MaxFileBytes
	}
	return tbDefaultMaxFileBytes
}

func (c *TurnBackupConfig) maxScanFiles() int {
	if c.MaxScanFiles > 0 {
		return c.MaxScanFiles
	}
	return tbDefaultMaxScanFiles
}

// turnBackup 会话域的备份面（上报落盘 / 定稿 / 查询）。
type turnBackup struct {
	m     *Manager
	sid   string
	owner string
	// mu 定稿 / 预览 / 应用 / 裁剪的互斥：会话域备份面的读改写串行化——在途
	// 应用不被保留裁剪打断，并发定稿不互抢待定稿区。叶子锁（持锁段内只触
	// 文件系统与会话 Record/Persist）。
	mu  sync.Mutex
	seq atomic.Int64
}

// turnBackupOf 会话域备份面（懒建；开关关 = nil）。
func (m *Manager) turnBackupOf(s *session.Session) *turnBackup {
	if m.Opt.TurnBackup == nil {
		return nil
	}
	m.tbMu.Lock()
	defer m.tbMu.Unlock()
	if m.tbs == nil {
		m.tbs = map[string]*turnBackup{}
	}
	t, ok := m.tbs[s.SID]
	if !ok {
		t = &turnBackup{m: m, sid: s.SID, owner: s.Owner}
		m.tbs[s.SID] = t
	}
	return t
}

func (t *turnBackup) dir() string {
	return filepath.Join(t.m.reg.Store().UserTreeDir(t.owner), "sessions", t.sid, tbDirName)
}

// ---- 上报（工具侧经 ctx 调用）----

// Write 一笔成功写落进待定稿区（内容闸在此统一判：含 NUL 或非法 UTF-8 不存
// 内容——JSON 字符串化会把非法字节换成 U+FFFD，静默损坏备份；超单文件上限
// 同样不存）。落盘失败只记日志——备份是增强面，不拖垮工具调用。
func (t *turnBackup) Write(r contract.WriteReport) {
	if r.Abs == "" && r.Path == "" {
		return
	}
	limit := t.m.Opt.TurnBackup.maxFileBytes()
	r.Before, r.BeforeOmitted = gateContent(r.Before, r.BeforeOmitted, limit)
	r.After, r.AfterOmitted = gateContent(r.After, r.AfterOmitted, limit)
	data, err := json.Marshal(r)
	if err != nil {
		log.Printf("engine: 会话 %s 写上报序列化失败（该笔不进备份）：%v", t.sid, err)
		return
	}
	name := fmt.Sprintf("%012d-%s.json", t.seq.Add(1), shortid.Hex("", 4))
	if err := writeAtomic(filepath.Join(t.dir(), tbPendingDir, name), data); err != nil {
		log.Printf("engine: 会话 %s 写上报落盘失败（该笔不进备份）：%v", t.sid, err)
	}
}

// gateContent 内容闸：调用方已标省略原因的原样；否则二进制 / 超限即省略。
func gateContent(content, omitted string, limit int) (string, string) {
	if omitted != "" {
		return "", omitted
	}
	if content == "" {
		return "", ""
	}
	if !utf8.ValidString(content) || strings.IndexByte(content, 0) >= 0 {
		return "", "binary"
	}
	if len(content) > limit {
		return "", "too_large"
	}
	return content, ""
}

// Shell 命令执行作用域（ShellDiff 开且本次扫描完整才非 nil）。
func (t *turnBackup) Shell() contract.ShellScope {
	if !t.m.Opt.TurnBackup.ShellDiff {
		return nil
	}
	sc := &shellScan{t: t}
	sc.before, sc.ok = t.scanWorkspace()
	if !sc.ok {
		log.Printf("engine: 会话 %s shell 差分放弃本次探测（扫描超界/超时或工作区不可达）", t.sid)
	}
	return sc
}

type fileSig struct {
	Size  int64
	Mtime int64
	Mode  fs.FileMode
}

// shellScan 一次命令的作用域：构造即取快照，End 做差分。
type shellScan struct {
	t      *turnBackup
	before map[string]fileSig
	ok     bool
	once   sync.Once
}

func (sc *shellScan) End() {
	sc.once.Do(func() {
		if !sc.ok {
			return
		}
		after, ok := sc.t.scanWorkspace()
		if !ok {
			return
		}
		s, ok := sc.t.m.reg.Get(sc.t.sid)
		if !ok {
			return
		}
		ws := sc.t.m.workspaceOf(s)
		for p, a := range after {
			b, seen := sc.before[p]
			if seen && a == b {
				continue
			}
			sc.t.Write(contract.WriteReport{Path: p, Abs: filepath.Join(ws, filepath.FromSlash(p)), Tool: tbShellTool,
				Shell: true, ExistedBefore: seen, BeforeOmitted: "shell", AfterOmitted: "shell"})
		}
		for p := range sc.before {
			if _, ok := after[p]; !ok {
				sc.t.Write(contract.WriteReport{Path: p, Abs: filepath.Join(ws, filepath.FromSlash(p)), Tool: tbShellTool,
					Shell: true, ExistedBefore: true, Deleted: true, BeforeOmitted: "shell", AfterOmitted: "shell"})
			}
		}
	})
}

// scanWorkspace 工作区 stat 快照（键 = 工作区相对路径）。工作区根走 WalkDir
// （不进符号链接）；挂载项目是根下的符号链接——显式解析真身再扫，键仍以
// 挂载名为首段（整域快照「跳过符号链接」的先例不能照搬：项目会话的改动
// 全在挂载里）。跳过 .git。文件数或耗时超界 = 不完整（false）。
func (t *turnBackup) scanWorkspace() (map[string]fileSig, bool) {
	s, ok := t.m.reg.Get(t.sid)
	if !ok {
		return nil, false
	}
	ws := t.m.workspaceOf(s)
	out := map[string]fileSig{}
	limit, deadline := t.m.Opt.TurnBackup.maxScanFiles(), time.Now().Add(tbScanBudget)
	complete := true
	walk := func(base, prefix string) error {
		return filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil // 单项不可达不拖垮整扫
			}
			if d.IsDir() {
				if d.Name() == ".git" && p != base {
					return filepath.SkipDir
				}
				return nil
			}
			if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
				return nil
			}
			info, ierr := d.Info()
			if ierr != nil {
				return nil
			}
			rel, rerr := filepath.Rel(base, p)
			if rerr != nil {
				return nil
			}
			if prefix != "" {
				rel = prefix + "/" + rel
			}
			out[filepath.ToSlash(rel)] = fileSig{Size: info.Size(), Mtime: info.ModTime().UnixNano(), Mode: info.Mode()}
			if len(out) > limit || time.Now().After(deadline) {
				complete = false
				return fs.SkipAll
			}
			return nil
		})
	}
	if err := walk(ws, ""); err != nil || !complete {
		return nil, false
	}
	for _, mnt := range t.m.Opt.WorkspaceMounts {
		real, err := filepath.EvalSymlinks(filepath.Join(ws, mnt))
		if err != nil {
			continue // 未挂载
		}
		if err := walk(real, mnt); err != nil || !complete {
			return nil, false
		}
	}
	return out, true
}

// ---- 定稿 ----

// backupEntry 定稿后的单路径记录（清单条目）。
type backupEntry struct {
	Path          string `json:"path"`
	Abs           string `json:"abs"`
	RealDir       string `json:"real_dir"`
	ExistedBefore bool   `json:"existed_before"`
	Deleted       bool   `json:"deleted,omitempty"`
	Before        string `json:"before,omitempty"`
	After         string `json:"after,omitempty"`
	// BeforeOmitted / AfterOmitted 省略原因：binary | too_large | shell。
	BeforeOmitted string `json:"before_omitted,omitempty"`
	AfterOmitted  string `json:"after_omitted,omitempty"`
	BeforeSHA     string `json:"before_sha,omitempty"`
	AfterSHA      string `json:"after_sha,omitempty"`
	// Ignored shell 差分路径（无内容——回退时列 bash_ignored）。
	Ignored bool `json:"ignored,omitempty"`
	// toolWrites 聚合期计数（不落盘）：至今收到的工具上报笔数——0 = 纯命令路径。
	toolWrites int
	Additions  int             `json:"additions"`
	Deletions  int             `json:"deletions"`
	WriteCount int             `json:"write_count"`
	ToolNames  []string        `json:"tool_names,omitempty"`
	Hunks      []contract.Hunk `json:"hunks,omitempty"`
}

type backupManifest struct {
	Reverted  bool          `json:"reverted,omitempty"`
	Files     int           `json:"files"`
	Additions int           `json:"additions"`
	Deletions int           `json:"deletions"`
	Items     []backupEntry `json:"items"`
}

// finalizeTurnBackup 轮收束定稿（开关关 = 零调用）。调用点 = 会话翻终态的
// 全部位置（settleTurn 在 session_end 之前）。
func (m *Manager) finalizeTurnBackup(s *session.Session) {
	if m.Opt.TurnBackup == nil {
		return
	}
	m.turnBackupOf(s).finalize(s)
}

// discardStaleTurnBackup 新人类轮起点：清掉无主待定稿（上一轮未经定稿就
// 终结——只可能是进程崩溃；活着的轮在全部终态点定稿）。续流体不清（审批
// 挂起跨重启仍是同一轮）。
func (m *Manager) discardStaleTurnBackup(s *session.Session) {
	if m.Opt.TurnBackup == nil {
		return
	}
	m.turnBackupOf(s).discardPending()
}

func (t *turnBackup) pendingDir() string { return filepath.Join(t.dir(), tbPendingDir) }

func (t *turnBackup) pendingFiles() ([]string, error) {
	des, err := os.ReadDir(t.pendingDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]string, 0, len(des))
	for _, d := range des {
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".json") {
			out = append(out, filepath.Join(t.pendingDir(), d.Name()))
		}
	}
	sort.Strings(out) // 序号零填充——文件名序即上报序
	return out, nil
}

func (t *turnBackup) discardPending() {
	t.mu.Lock()
	defer t.mu.Unlock()
	files, _ := t.pendingFiles()
	for _, f := range files {
		_ = os.Remove(f)
	}
}

func (t *turnBackup) finalize(s *session.Session) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if s.Stopped() { // 会话已删：记录树随删，待定稿一并弃
		files, _ := t.pendingFiles()
		for _, f := range files {
			_ = os.Remove(f)
		}
		m := t.m
		m.tbMu.Lock()
		delete(m.tbs, t.sid)
		m.tbMu.Unlock()
		return
	}
	t.recoverJournal()
	files, err := t.pendingFiles()
	if err != nil || len(files) == 0 {
		return
	}
	var reports []contract.WriteReport
	for _, f := range files {
		data, rerr := os.ReadFile(f)
		if rerr != nil {
			continue
		}
		var r contract.WriteReport
		if json.Unmarshal(data, &r) == nil {
			reports = append(reports, r)
		}
	}
	manifest := aggregateReports(reports)
	if len(manifest.Items) == 0 {
		t.removeFiles(files)
		return
	}
	ev := s.Record(contract.EvTurnBackup, contract.TurnBackup{
		Files: manifest.Files, Additions: manifest.Additions, Deletions: manifest.Deletions, Items: manifest.itemViews(),
	})
	if ev.ID == 0 {
		t.removeFiles(files)
		return
	}
	data, merr := json.Marshal(manifest)
	if merr == nil {
		merr = writeAtomic(filepath.Join(t.dir(), strconv.Itoa(ev.ID), "manifest.json"), data)
	}
	if merr != nil {
		// 事件已入流而清单未落：保留待定稿（数据不丢），日志留痕——预览时
		// 报「备份不存在」
		log.Printf("engine: 会话 %s 备份 %d 清单落盘失败：%v", t.sid, ev.ID, merr)
		return
	}
	t.removeFiles(files)
	t.prune()
}

func (t *turnBackup) removeFiles(files []string) {
	for _, f := range files {
		_ = os.Remove(f)
	}
}

// prune 保留裁剪：最旧的先删；顺带回收无清单的半截目录（定稿中断残留）。
func (t *turnBackup) prune() {
	des, err := os.ReadDir(t.dir())
	if err != nil {
		return
	}
	var ids []int
	for _, d := range des {
		if !d.IsDir() {
			continue
		}
		id, perr := strconv.Atoi(d.Name())
		if perr != nil {
			continue // pending / journal
		}
		if _, serr := os.Stat(filepath.Join(t.dir(), d.Name(), "manifest.json")); serr != nil {
			_ = os.RemoveAll(filepath.Join(t.dir(), d.Name())) // 无清单 = 定稿中断的半截目录
			continue
		}
		ids = append(ids, id)
	}
	sort.Ints(ids)
	for _, id := range ids[:max(0, len(ids)-t.m.Opt.TurnBackup.maxTurns())] {
		_ = os.RemoveAll(filepath.Join(t.dir(), strconv.Itoa(id)))
	}
}

func (m *backupManifest) itemViews() []contract.TurnBackupItem {
	out := make([]contract.TurnBackupItem, 0, len(m.Items))
	for _, it := range m.Items {
		out = append(out, contract.TurnBackupItem{Path: it.Path, Additions: it.Additions, Deletions: it.Deletions,
			WriteCount: it.WriteCount, ToolNames: it.ToolNames})
	}
	return out
}

// aggregateReports 待定稿上报 → 逐路径净差异（同路径多次写 = 首写前映像对
// 末写后映像；累计 toolNames / writeCount）。净零路径不进摘要（本轮新建又
// 删、内容改回原样）。行 diff 超限降级为多重集计数（无 hunk）；内容省略
// 的以工具自报计数兜底。
func aggregateReports(reports []contract.WriteReport) backupManifest {
	var order []string
	byPath := map[string]*backupEntry{}
	appendTool := func(e *backupEntry, name string) {
		for _, n := range e.ToolNames {
			if n == name {
				return
			}
		}
		e.ToolNames = append(e.ToolNames, name)
	}
	for _, r := range reports {
		key := r.Abs
		if key == "" {
			key = r.Path
		}
		e, ok := byPath[key]
		if !ok {
			e = &backupEntry{Path: r.Path, Abs: r.Abs, RealDir: realDirOf(r.Abs),
				ExistedBefore: r.ExistedBefore, Before: r.Before, BeforeOmitted: r.BeforeOmitted}
			byPath[key] = e
			order = append(order, key)
		}
		e.WriteCount++
		appendTool(e, r.Tool)
		if r.Shell {
			if e.toolWrites == 0 {
				e.Ignored = true // 纯命令路径：只取路径，回退时列 bash_ignored
				if r.Deleted {
					e.Deleted = true
				}
				continue
			}
			// 工具写过后又被命令改：末态内容不可知——记为省略，预览判
			// unsupported（fail-closed：一个 unsafe 即整体不应用，对位上游逐
			// 操作核对在此情形的 external_modified）。不归 ignored。
			if !e.Deleted && e.AfterOmitted == "" {
				e.AfterOmitted = "shell"
			}
			continue
		}
		e.toolWrites++
		e.Ignored = false // 命令改过之后工具又写：末态以工具为准
		e.Deleted = r.Deleted
		e.After, e.AfterOmitted = r.After, r.AfterOmitted
		e.Additions, e.Deletions = r.Added, r.Removed // 工具自报计数（内容省略时的兜底）
	}
	items := make([]backupEntry, 0, len(order))
	for _, key := range order {
		e := *byPath[key]
		switch {
		case !e.ExistedBefore && e.Deleted, e.ExistedBefore && !e.Deleted && e.BeforeOmitted == "" && e.AfterOmitted == "" && e.Before == e.After:
			continue // 净零
		}
		fillDiff(&e)
		items = append(items, e)
	}
	m := backupManifest{Items: items}
	for _, it := range items {
		m.Files++
		m.Additions += it.Additions
		m.Deletions += it.Deletions
	}
	return m
}

// fillDiff 行级净差异（有内容才算；省略的保留工具自报计数、无 hunk）。
func fillDiff(e *backupEntry) {
	e.BeforeSHA = shaOf(e.Before)
	e.AfterSHA = shaOf(e.After)
	if e.Ignored || e.BeforeOmitted != "" || e.AfterOmitted != "" {
		return
	}
	add, del, hunks, ok := linediff.Unified(tbLines(e.Before), tbLines(e.After), tbDiffContext)
	if !ok {
		add, del = linediff.Multiset(tbLines(e.Before), tbLines(e.After))
		hunks = nil
	}
	e.Additions, e.Deletions, e.Hunks = add, del, toHunks(hunks)
}

// toHunks 行 diff 块 → 契约形态。
func toHunks(hs []linediff.Hunk) []contract.Hunk {
	out := make([]contract.Hunk, 0, len(hs))
	for _, h := range hs {
		out = append(out, contract.Hunk{OldStart: h.OldStart, OldLines: h.OldLines, NewStart: h.NewStart, NewLines: h.NewLines, Lines: h.Lines})
	}
	return out
}

// shaOf 内容摘要（空内容也算——「文件被清空」是合法后态，核对时当前空文件
// 的摘要必须对得上）。
func shaOf(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func tbLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	if n := len(lines); n > 0 && lines[n-1] == "" {
		lines = lines[:n-1]
	}
	return lines
}

// sha256Hex 字节摘要十六进制。
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func realDirOf(abs string) string {
	if abs == "" {
		return ""
	}
	real, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return ""
	}
	return real
}

// ---- 查询面 ----

// TurnBackupInfo 备份清单条目（轻字段）。
type TurnBackupInfo struct {
	ID        int                       `json:"id"`
	Files     int                       `json:"files"`
	Additions int                       `json:"additions"`
	Deletions int                       `json:"deletions"`
	Items     []contract.TurnBackupItem `json:"items"`
	Reverted  bool                      `json:"reverted,omitempty"`
}

// FilePatch 单路径的补丁审阅块。
type FilePatch struct {
	Path  string          `json:"path"`
	Hunks []contract.Hunk `json:"hunks"`
}

// TurnFileChange 单份备份的变更明细（摘要卡 + Review 的数据源）。
type TurnFileChange struct {
	ID        int                       `json:"id"`
	Files     int                       `json:"files"`
	Additions int                       `json:"additions"`
	Deletions int                       `json:"deletions"`
	Items     []contract.TurnBackupItem `json:"items"`
	Patches   []FilePatch               `json:"patches"`
	Reverted  bool                      `json:"reverted,omitempty"`
}

// TurnBackups 会话的全部在册备份（盘面清单为准——分叉体事件流里的
// turn_backup 事件不随行清单，此处为空即「不可回退」）。按备份 id 升序。
// 开关关 / 无备份 = 空。
func (m *Manager) TurnBackups(sid string) []TurnBackupInfo {
	if m.Opt.TurnBackup == nil {
		return nil
	}
	s, ok := m.reg.Get(sid)
	if !ok {
		return nil
	}
	t := m.turnBackupOf(s)
	t.mu.Lock()
	defer t.mu.Unlock()
	mfs, _, err := t.loadManifests(nil)
	if err != nil {
		return nil
	}
	var out []TurnBackupInfo
	for _, mf := range mfs {
		out = append(out, TurnBackupInfo{ID: mf.id, Files: mf.Files, Additions: mf.Additions,
			Deletions: mf.Deletions, Items: mf.itemViews(), Reverted: mf.Reverted})
	}
	return out
}

// TurnFileChanges 指定备份的变更明细（ids 空 = 全部）。备份不存在 = 报错。
func (m *Manager) TurnFileChanges(sid string, ids ...int) ([]TurnFileChange, error) {
	if m.Opt.TurnBackup == nil {
		return nil, errors.New("逐轮备份未开启")
	}
	s, ok := m.reg.Get(sid)
	if !ok {
		return nil, fmt.Errorf("会话不在内存：%s", sid)
	}
	t := m.turnBackupOf(s)
	t.mu.Lock()
	defer t.mu.Unlock()
	mfs, unreadable, err := t.loadManifests(ids)
	if err != nil {
		return nil, err
	}
	if len(unreadable) > 0 {
		return nil, fmt.Errorf("备份清单不可读：%v", unreadable)
	}
	out := make([]TurnFileChange, 0, len(mfs))
	for _, mf := range mfs {
		fc := TurnFileChange{ID: mf.id, Files: mf.Files, Additions: mf.Additions, Deletions: mf.Deletions,
			Items: mf.itemViews(), Reverted: mf.Reverted}
		for _, it := range mf.Items {
			if len(it.Hunks) > 0 {
				fc.Patches = append(fc.Patches, FilePatch{Path: it.Path, Hunks: it.Hunks})
			}
		}
		out = append(out, fc)
	}
	return out, nil
}

type loadedManifest struct {
	backupManifest
	id int
}

// loadManifests 读盘面清单（ids 空 = 全部；指定 id 缺失即报错）。清单读不出
// / 解析失败的 id 记入 unreadable（预览面逐条判 checkpoint_unreadable，不让
// 一份坏清单拖垮整次预览）。
func (t *turnBackup) loadManifests(ids []int) (out []loadedManifest, unreadable []int, err error) {
	des, err := os.ReadDir(t.dir())
	if err != nil {
		if os.IsNotExist(err) {
			if len(ids) > 0 {
				return nil, nil, fmt.Errorf("备份不存在：%v", ids)
			}
			return nil, nil, nil
		}
		return nil, nil, err
	}
	want := map[int]bool{}
	for _, id := range ids {
		want[id] = true
	}
	for _, d := range des {
		id, perr := strconv.Atoi(d.Name())
		if perr != nil || !d.IsDir() {
			continue
		}
		if len(ids) > 0 && !want[id] {
			continue // 过滤看请求集合是否非空，不看剩余集合——命中即摘除，剩余集合会变空
		}
		delete(want, id)
		data, rerr := os.ReadFile(filepath.Join(t.dir(), d.Name(), "manifest.json"))
		if rerr != nil {
			unreadable = append(unreadable, id)
			continue
		}
		var mf backupManifest
		if uerr := json.Unmarshal(data, &mf); uerr != nil {
			unreadable = append(unreadable, id)
			continue
		}
		out = append(out, loadedManifest{backupManifest: mf, id: id})
	}
	if len(want) > 0 {
		missing := make([]int, 0, len(want))
		for id := range want {
			missing = append(missing, id)
		}
		sort.Ints(missing)
		return nil, nil, fmt.Errorf("备份不存在：%v", missing)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	sort.Ints(unreadable)
	return out, unreadable, nil
}

// writeAtomic 原子写（tmp + rename；父目录惰性建）。
func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".einox-tb-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o644); err != nil {
		os.Remove(name)
		return err
	}
	return os.Rename(name, path)
}
