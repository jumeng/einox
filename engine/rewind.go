package engine

// 文件级撤销（D2——逐轮备份的预览 / 应用）。判定词表对位上游六字符串
// （checkpoint_missing 只定义不产生；bash_ignored 以 ignored 列表达）；比
// 上游多一道空闲闸（应用必须 StateEnded | StateError——与整域快照恢复同
// 先例）。预览与应用共用同一份计划构建逻辑，应用时重算重判（不信任之前
// 缓存的预览）；一个 unsafe 即整体不应用（fail-closed）；补偿日志先于第一
// 次写落下，失败按日志逆序恢复——应用中途崩溃的残留由下次进入备份面时
// 按日志收拾。

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/internal/shortid"
	"github.com/jumeng/einox/session"
	"github.com/jumeng/einox/tools"
)

// 判定词表（RewindUnsafeFile.Reason）。
const (
	RewindCheckpointUnreadable = "checkpoint_unreadable"  // 备份清单读不出 / 解析失败
	RewindExternalModified     = "external_modified"      // 当前文件 sha256 ≠ 备份 after 的 sha256（文件不存在记 "missing"）
	RewindFileReadFailed       = "file_read_failed"       // 当前文件读不了 / 路径不可达
	RewindUnsupported          = "unsupported_checkpoint" // 前后内容未存（二进制 / 超限 / 命令改动）
)

const (
	rewindActionRestore = "restore"
	rewindActionDelete  = "delete"
	rewindHashMissing   = "missing"
	rewindRefused       = "File rewind was not applied because at least one file is unsafe."
)

// RewindFile 可回退 / 被忽略的单路径。
type RewindFile struct {
	Path           string   `json:"path"`
	Action         string   `json:"action,omitempty"` // restore | delete（ignored 项无）
	OperationCount int      `json:"operation_count"`
	ToolNames      []string `json:"tool_names"`
}

// RewindUnsafeFile 不可回退的单路径（一个即整体不应用）。
type RewindUnsafeFile struct {
	Path           string   `json:"path"`
	Reason         string   `json:"reason"`
	Message        string   `json:"message,omitempty"`
	CurrentHash    string   `json:"current_hash,omitempty"`
	ExpectedHash   string   `json:"expected_hash,omitempty"`
	OperationCount int      `json:"operation_count"`
	ToolNames      []string `json:"tool_names"`
}

// RewindPreview 撤销预览。
type RewindPreview struct {
	CanApply     bool               `json:"can_apply"`
	IgnoredFiles []RewindFile       `json:"ignored_files"`
	SafeFiles    []RewindFile       `json:"safe_files"`
	UnsafeFiles  []RewindUnsafeFile `json:"unsafe_files"`
}

// RewindResult 撤销应用结果（Applied=false 时 Response 说明原因）。
type RewindResult struct {
	Applied  bool          `json:"applied"`
	Response string        `json:"response"`
	Preview  RewindPreview `json:"preview"`
}

type rewindOp struct {
	entry  backupEntry
	action string
}

// RewindPreview 撤销预览（ids = 同一轮的备份；跨备份同路径取「最早的前映像
// 对最晚的后映像」）。只读不动盘。
func (m *Manager) RewindPreview(sid string, ids ...int) (RewindPreview, error) {
	if m.Opt.TurnBackup == nil {
		return RewindPreview{}, errors.New("逐轮备份未开启")
	}
	s, ok := m.reg.Get(sid)
	if !ok {
		return RewindPreview{}, fmt.Errorf("会话不在内存：%s", sid)
	}
	t := m.turnBackupOf(s)
	t.mu.Lock()
	defer t.mu.Unlock()
	mfs, unreadable, err := t.loadManifests(ids)
	if err != nil {
		return RewindPreview{}, err
	}
	plan, _ := m.rewindPlan(s, mergeEntries(mfs), unreadable)
	return plan, nil
}

// mergeEntries 多份备份的条目按路径合并：最早备份给前映像，最晚备份给后
// 映像（一次撤销覆盖该轮全部备份）。
func mergeEntries(mfs []loadedManifest) []backupEntry {
	var order []string
	byPath := map[string]*backupEntry{}
	for _, mf := range mfs {
		for _, it := range mf.Items {
			key := it.Abs
			if key == "" {
				key = it.Path
			}
			e, ok := byPath[key]
			if !ok {
				cp := it
				byPath[key] = &cp
				order = append(order, key)
				continue
			}
			e.WriteCount += it.WriteCount
			e.ToolNames = appendUnique(e.ToolNames, it.ToolNames...)
			e.Additions += it.Additions
			e.Deletions += it.Deletions
			if it.Ignored {
				// 命令改动晚于工具写：末态内容不可知——不归 ignored（预览 unsupported）
				if !e.Ignored && e.AfterOmitted == "" {
					e.AfterOmitted = "shell"
				}
				continue
			}
			e.After, e.AfterOmitted, e.AfterSHA, e.Deleted = it.After, it.AfterOmitted, it.AfterSHA, it.Deleted
			e.Ignored = false
		}
	}
	out := make([]backupEntry, 0, len(order))
	for _, k := range order {
		out = append(out, *byPath[k])
	}
	return out
}

func appendUnique(dst []string, names ...string) []string {
	for _, n := range names {
		if !slices.Contains(dst, n) {
			dst = append(dst, n)
		}
	}
	return dst
}

// rewindPlan 计划构建（预览与应用共用）。路径校验含在内：解析结果须与备份
// 记录一致、父目录真实路径未变、不逃出会话工作区 / 挂载项目。unreadable =
// 清单读不出的备份 id——逐条判 checkpoint_unreadable（整份备份的路径无从
// 得知，条目以备份 id 代路径）。
func (m *Manager) rewindPlan(s *session.Session, entries []backupEntry, unreadable []int) (RewindPreview, []rewindOp) {
	var p RewindPreview
	var ops []rewindOp
	root := m.workspaceOf(s)
	for _, id := range unreadable {
		p.UnsafeFiles = append(p.UnsafeFiles, RewindUnsafeFile{Path: fmt.Sprintf("backup:%d", id),
			Reason: RewindCheckpointUnreadable, Message: "备份清单不可读（文件损坏或被改动）"})
	}
	for _, e := range entries {
		if e.Ignored {
			p.IgnoredFiles = append(p.IgnoredFiles, RewindFile{Path: e.Path, OperationCount: e.WriteCount, ToolNames: e.ToolNames})
			continue
		}
		if u := judgeEntry(&e, root, m.Opt.WorkspaceMounts); u != nil {
			p.UnsafeFiles = append(p.UnsafeFiles, *u)
			continue
		}
		action := rewindActionRestore
		if !e.ExistedBefore {
			action = rewindActionDelete
		}
		p.SafeFiles = append(p.SafeFiles, RewindFile{Path: e.Path, Action: action, OperationCount: e.WriteCount, ToolNames: e.ToolNames})
		ops = append(ops, rewindOp{entry: e, action: action})
	}
	p.CanApply = len(p.SafeFiles) > 0 && len(p.UnsafeFiles) == 0
	return p, ops
}

// judgeEntry 单路径判定（nil = 安全）。fail-closed：拿不准即 unsafe。
func judgeEntry(e *backupEntry, root string, mounts []string) *RewindUnsafeFile {
	u := &RewindUnsafeFile{Path: e.Path, OperationCount: e.WriteCount, ToolNames: e.ToolNames, ExpectedHash: e.AfterSHA}
	switch {
	case e.ExistedBefore && e.BeforeOmitted != "":
		u.Reason = RewindUnsupported // 前映像未存——无从恢复
		return u
	case !e.Deleted && e.AfterOmitted != "":
		u.Reason = RewindUnsupported // 后映像未存——无从核对当前态
		return u
	}
	// 路径校验（恢复前再核——备份到应用之间挂载 / 目录可能已变）
	abs, err := tools.ResolveUnderMounts(root, e.Path, mounts)
	if err != nil || filepath.Clean(abs) != filepath.Clean(e.Abs) {
		u.Reason, u.Message = RewindFileReadFailed, "路径解析已变化（不在会话工作区 / 挂载项目内）"
		return u
	}
	if rd := realDirOf(e.Abs); rd == "" || rd != e.RealDir || !dirAllowed(rd, root, mounts) {
		u.Reason, u.Message = RewindFileReadFailed, "文件所在目录已变化或不在会话工作区 / 挂载项目内"
		return u
	}
	// 当前态核对：sha256 对备份 after
	cur, rerr := os.ReadFile(e.Abs)
	if rerr != nil {
		if !os.IsNotExist(rerr) {
			u.Reason, u.Message = RewindFileReadFailed, "当前文件读取失败"
			return u
		}
		if e.Deleted {
			return nil // 本就是删除态
		}
		u.Reason, u.CurrentHash = RewindExternalModified, rewindHashMissing
		return u
	}
	u.CurrentHash = sha256Hex(cur)
	if e.Deleted || u.CurrentHash != e.AfterSHA { // 备份说已删、当前却存在 = 同属外部改动
		u.Reason = RewindExternalModified
		return u
	}
	return nil
}

// dirAllowed 真实目录须在真实工作区根或某挂载真身之下。
func dirAllowed(realDir, root string, mounts []string) bool {
	if rr, err := filepath.EvalSymlinks(root); err == nil && underReal(rr, realDir) {
		return true
	}
	for _, mnt := range mounts {
		if rm, err := filepath.EvalSymlinks(filepath.Join(root, mnt)); err == nil && underReal(rm, realDir) {
			return true
		}
	}
	return false
}

func underReal(root, dir string) bool {
	rel, err := filepath.Rel(root, dir)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ApplyRewind 应用撤销（破坏性写——三道闸：会话空闲、计划重算全安全、路径
// 校验）。成功记 turn_backup_reverted 并把清单标 reverted；失败逆序补偿、
// 如实返回未应用。ids 须同属一轮（应用侧按轮聚合后传入）。
func (m *Manager) ApplyRewind(sid string, ids ...int) (RewindResult, error) {
	if m.Opt.TurnBackup == nil {
		return RewindResult{}, errors.New("逐轮备份未开启")
	}
	s, ok := m.reg.Get(sid)
	if !ok {
		return RewindResult{}, fmt.Errorf("会话不在内存：%s", sid)
	}
	switch s.StateOf() {
	case session.StateEnded, session.StateError:
	default:
		return RewindResult{}, fmt.Errorf("会话运行中（%s）拒绝回退文件——请在空闲时回退", s.StateOf())
	}
	t := m.turnBackupOf(s)
	t.mu.Lock()
	defer t.mu.Unlock()
	t.recoverJournal()
	mfs, unreadable, err := t.loadManifests(ids)
	if err != nil {
		return RewindResult{}, err
	}
	plan, ops := m.rewindPlan(s, mergeEntries(mfs), unreadable)
	if !plan.CanApply {
		return RewindResult{Applied: false, Response: rewindRefused, Preview: plan}, nil
	}
	if err := t.applyOps(ops); err != nil {
		return RewindResult{Applied: false, Response: err.Error(), Preview: plan}, nil
	}
	ids2 := make([]int, 0, len(mfs))
	for i := range mfs {
		mfs[i].Reverted = true
		if data, merr := json.Marshal(mfs[i].backupManifest); merr == nil {
			_ = writeAtomic(filepath.Join(t.dir(), strconv.Itoa(mfs[i].id), "manifest.json"), data)
		}
		ids2 = append(ids2, mfs[i].id)
	}
	sort.Ints(ids2)
	s.Record(contract.EvTurnBackupReverted, contract.TurnBackupReverted{IDs: ids2})
	m.reg.Persist(s)
	return RewindResult{Applied: true,
		Response: fmt.Sprintf("Rewound %d file(s) from summary checkpoints.", len(ops)), Preview: plan}, nil
}

const (
	journalPrefix  = ".journal-"
	journalTargets = "targets.json"
)

// applyOps 逐操作应用：先落补偿日志（目标路径清单 + 每个目标当前态的内容或
// 「不存在」标记），再按序删 / 原子写回；任一步失败按日志逆序恢复。
func (t *turnBackup) applyOps(ops []rewindOp) error {
	journal := filepath.Join(t.dir(), journalPrefix+shortid.Hex("", 6))
	targets := make([]string, len(ops))
	for i, op := range ops {
		targets[i] = op.entry.Abs
		cur, err := os.ReadFile(op.entry.Abs)
		var name string
		switch {
		case err == nil:
			name = fmt.Sprintf("%04d.bin", i)
		case os.IsNotExist(err):
			name = fmt.Sprintf("%04d.absent", i)
		default:
			return fmt.Errorf("File rewind was not applied: 读取当前文件失败（%s）：%v", op.entry.Path, err)
		}
		if err := writeAtomic(filepath.Join(journal, name), cur); err != nil {
			_ = os.RemoveAll(journal)
			return fmt.Errorf("File rewind was not applied: 补偿日志落盘失败：%v", err)
		}
	}
	if data, err := json.Marshal(targets); err == nil {
		err = writeAtomic(filepath.Join(journal, journalTargets), data)
		if err != nil {
			_ = os.RemoveAll(journal)
			return fmt.Errorf("File rewind was not applied: 补偿日志落盘失败：%v", err)
		}
	}
	if err := t.applyAll(ops); err != nil {
		if rerr := rollbackJournal(journal, targets); rerr != nil {
			return fmt.Errorf("File rewind failed: %v（补偿未完成：%v——补偿日志保留在 %s）", err, rerr, journal)
		}
		_ = os.RemoveAll(journal)
		return fmt.Errorf("File rewind failed: %v（已按补偿日志恢复原状）", err)
	}
	_ = os.RemoveAll(journal)
	return nil
}

func (t *turnBackup) applyAll(ops []rewindOp) error {
	for _, op := range ops {
		if op.action == rewindActionDelete {
			if err := os.Remove(op.entry.Abs); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("删除失败（%s）：%w", op.entry.Path, err)
			}
			continue
		}
		if err := writeAtomic(op.entry.Abs, []byte(op.entry.Before)); err != nil {
			return fmt.Errorf("写回失败（%s）：%w", op.entry.Path, err)
		}
	}
	return nil
}

// rollbackJournal 按补偿日志逆序恢复。当前态已与日志一致的目标跳过——
// 写失败的那个目标本身没被动过（原子写：要么没写要么写全），强行「恢复」
// 只会在同一个不可写处再失败一次、把本可完成的补偿拖成未完成。
func rollbackJournal(journal string, targets []string) error {
	var errs []string
	for i := len(targets) - 1; i >= 0; i-- {
		abs, name := targets[i], fmt.Sprintf("%04d", i)
		if _, err := os.Stat(filepath.Join(journal, name+".absent")); err == nil {
			if _, serr := os.Lstat(abs); os.IsNotExist(serr) {
				continue
			}
			if err := os.Remove(abs); err != nil && !os.IsNotExist(err) {
				errs = append(errs, abs+": "+err.Error())
			}
			continue
		}
		saved, err := os.ReadFile(filepath.Join(journal, name+".bin"))
		if err != nil {
			errs = append(errs, abs+": "+err.Error())
			continue
		}
		if cur, rerr := os.ReadFile(abs); rerr == nil && string(cur) == string(saved) {
			continue
		}
		if err := writeAtomic(abs, saved); err != nil {
			errs = append(errs, abs+": "+err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "；"))
	}
	return nil
}

// recoverJournal 残留补偿日志收拾（应用中途崩溃）：按日志逆序恢复后删日志。
func (t *turnBackup) recoverJournal() {
	des, err := os.ReadDir(t.dir())
	if err != nil {
		return
	}
	for _, d := range des {
		if !d.IsDir() || !strings.HasPrefix(d.Name(), journalPrefix) {
			continue
		}
		dir := filepath.Join(t.dir(), d.Name())
		data, rerr := os.ReadFile(filepath.Join(dir, journalTargets))
		var targets []string
		if rerr != nil || json.Unmarshal(data, &targets) != nil || len(targets) == 0 {
			_ = os.RemoveAll(dir) // 尚未开始写（只有日志头）或日志损坏
			continue
		}
		if rollbackJournal(dir, targets) == nil {
			_ = os.RemoveAll(dir) // 恢复失败则日志保留（下次进入备份面再试）
		}
	}
}
