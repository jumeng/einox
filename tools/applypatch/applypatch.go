// Package applypatch 提供 apply_patch 工具：codex `*** Begin Patch` 格式的
// 解析与应用（多文件 增/改/删/改名，事务性——任一失败全部不落盘）。
// 格式与匹配算法移植自 openai/codex codex-rs/apply-patch crate
// （parser.rs / file_update.rs / seek_sequence.rs，Apache-2.0；streaming 与
// CLI 部分不移植）。行尾策略取 NormalizeToLf 模式（统一 LF + 保留尾换行；
// PreserveLineEndings 混合行尾保留留后续）。
package applypatch

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/internal/strutil"
	"github.com/jumeng/einox/tools"
)

// Config 构造配置。Root = 工作区根（空 = 拒绝构造，P0 纪律）。ProtectDirs =
// 写保护区顶层子目录名——补丁任一目标（含 Move to 改名目标）命中即整单
// 拒绝（判定在 Apply 前，事务性自然成立）；nil/空 = 不设区零变化。
type Config struct {
	Root        string
	ProtectDirs []string
	// Mounts 顶层挂载区名（WorkspaceMounts 装配缝——宿主自建越区挂载放行,
	// findings/2026-11-01-workspace-mounts-design.md;nil=零变化)。
	Mounts []string
}

// ---- 补丁模型（parser 产物） ----

// Chunk 单个改动块（一个 @@ 区段）。OldLines/NewLines 含上下文行；
// ContextPairs 记录两侧同为上下文的行号对（PreserveLineEndings 模式用，
// 本模式仅调试展示）。
type Chunk struct {
	ChangeContext string // @@ 头文本（定位锚，单行 seek）
	OldLines      []string
	NewLines      []string
	IsEOF         bool // *** End of File 标记：优先在文件尾匹配
}

// Kind 文件操作类型。
type Kind int

// 文件操作三态。
const (
	KindAdd Kind = iota
	KindUpdate
	KindDelete
)

// FileOp 单文件操作。
type FileOp struct {
	Kind     Kind
	Path     string
	MoveTo   string   // Update 可选改名
	Chunks   []Chunk  // Update
	Contents []string // Add（+ 行内容）
}

// ---- 解析（规范：prompt_with_apply_patch_instructions.md 文法） ----

const (
	beginPatch = "*** Begin Patch"
	endPatch   = "*** End Patch"
	addFile    = "*** Add File: "
	deleteFile = "*** Delete File: "
	updateFile = "*** Update File: "
	moveTo     = "*** Move to: "
	endOfFile  = "*** End of File"
	hunkHeader = "@@"
)

// Parse 解析补丁文本 → 文件操作序列。
func Parse(raw string) ([]FileOp, error) {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != beginPatch {
		return nil, fmt.Errorf("补丁必须以 %s 开头", beginPatch)
	}
	var ops []FileOp
	i := 1
	for ; i < len(lines); i++ {
		line := lines[i]
		switch {
		case strings.TrimSpace(line) == endPatch:
			return ops, nil
		case strings.HasPrefix(line, addFile):
			path := strings.TrimSpace(line[len(addFile):])
			if path == "" {
				return nil, fmt.Errorf("Add File 缺路径（第 %d 行）", i+1)
			}
			op, ni, err := parseAdd(lines, i, path)
			if err != nil {
				return nil, err
			}
			ops = append(ops, op)
			i = ni
		case strings.HasPrefix(line, deleteFile):
			path := strings.TrimSpace(line[len(deleteFile):])
			if path == "" {
				return nil, fmt.Errorf("Delete File 缺路径（第 %d 行）", i+1)
			}
			ops = append(ops, FileOp{Kind: KindDelete, Path: path})
		case strings.HasPrefix(line, updateFile):
			path := strings.TrimSpace(line[len(updateFile):])
			if path == "" {
				return nil, fmt.Errorf("Update File 缺路径（第 %d 行）", i+1)
			}
			op, ni, err := parseUpdate(lines, i, path)
			if err != nil {
				return nil, err
			}
			ops = append(ops, op)
			i = ni
		case strings.TrimSpace(line) == "":
			continue // 段间空行容错
		default:
			return nil, fmt.Errorf("无法识别的补丁行（第 %d 行）：%s", i+1, strutil.Truncate(line, 60))
		}
	}
	return nil, fmt.Errorf("补丁缺少 %s 结尾", endPatch)
}

// parseAdd 解析 Add File 段（全为 + 行）。
func parseAdd(lines []string, i int, path string) (FileOp, int, error) {
	op := FileOp{Kind: KindAdd, Path: path}
	j := i + 1
	for ; j < len(lines); j++ {
		line := lines[j]
		if strings.HasPrefix(line, "+") {
			op.Contents = append(op.Contents, line[1:])
			continue
		}
		break // 首个非 + 行：段结束（可能是下一文件头或 End Patch）
	}
	if len(op.Contents) == 0 {
		return op, j - 1, fmt.Errorf("Add File %s 无内容（至少一个 + 行；空文件也要 + 空行）", path)
	}
	return op, j - 1, nil
}

// parseUpdate 解析 Update File 段（可选 Move to + @@ 块序列）。
func parseUpdate(lines []string, i int, path string) (FileOp, int, error) {
	op := FileOp{Kind: KindUpdate, Path: path}
	j := i + 1
	if j < len(lines) && strings.HasPrefix(lines[j], moveTo) {
		op.MoveTo = strings.TrimSpace(lines[j][len(moveTo):])
		if op.MoveTo == "" {
			return op, j, fmt.Errorf("Move to 缺路径")
		}
		j++
	}
	var cur *Chunk
	flush := func() {
		if cur != nil {
			op.Chunks = append(op.Chunks, *cur)
			cur = nil
		}
	}
	for ; j < len(lines); j++ {
		line := lines[j]
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == endPatch || strings.HasPrefix(line, addFile) ||
			strings.HasPrefix(line, deleteFile) || strings.HasPrefix(line, updateFile):
			flush()
			return op, j - 1, nil
		case trimmed == endOfFile:
			if cur != nil {
				cur.IsEOF = true
				flush()
			}
		case line == hunkHeader || strings.HasPrefix(line, hunkHeader+" "):
			// @@ 可堆叠：每个 @@ 都是一个定位锚块（块体为空，仅推进行游标）
			flush()
			ctx := ""
			if strings.HasPrefix(line, hunkHeader+" ") {
				ctx = line[len(hunkHeader)+1:]
			}
			cur = &Chunk{ChangeContext: ctx}
		case strings.HasPrefix(line, " "):
			if cur == nil {
				return op, j, fmt.Errorf("%s 的上下文行出现在 @@ 之前（第 %d 行）", path, j+1)
			}
			cur.OldLines = append(cur.OldLines, line[1:])
			cur.NewLines = append(cur.NewLines, line[1:])
		case strings.HasPrefix(line, "-"):
			if cur == nil {
				return op, j, fmt.Errorf("%s 的删除行出现在 @@ 之前（第 %d 行）", path, j+1)
			}
			cur.OldLines = append(cur.OldLines, line[1:])
		case strings.HasPrefix(line, "+"):
			if cur == nil {
				return op, j, fmt.Errorf("%s 的新增行出现在 @@ 之前（第 %d 行）", path, j+1)
			}
			cur.NewLines = append(cur.NewLines, line[1:])
		case trimmed == "":
			if cur != nil { // 块内空行 = 上下文空行（容错：省略前导空格）
				cur.OldLines = append(cur.OldLines, "")
				cur.NewLines = append(cur.NewLines, "")
			}
		default:
			return op, j, fmt.Errorf("%s 块内无法识别的行（第 %d 行，须以 空格/-/+ 开头）：%s", path, j+1, strutil.Truncate(line, 60))
		}
	}
	flush()
	return op, j - 1, nil
}

// ---- 匹配（seek_sequence.rs 四档模糊） ----

// seekSequence 在 lines 中自 start 起找 pattern 首个匹配位置；-1 = 未找到。
// 四档从严到宽：精确 → 忽略行尾空白 → 忽略两侧空白 → Unicode 标点归一化。
// eof=true 时优先尝试文件尾（收尾块意图锚定末尾）。
func seekSequence(lines, pattern []string, start int, eof bool) int {
	if len(pattern) == 0 {
		return start
	}
	if len(pattern) > len(lines) {
		return -1
	}
	searchStart := start
	if eof {
		eofStart := len(lines) - len(pattern)
		if eofStart > searchStart {
			searchStart = eofStart
		}
	}
	last := len(lines) - len(pattern)
	// ① 精确
	for i := searchStart; i <= last; i++ {
		if equalExact(lines[i:i+len(pattern)], pattern) {
			return i
		}
	}
	// ② 行尾空白
	for i := searchStart; i <= last; i++ {
		if equalTrimRight(lines[i:i+len(pattern)], pattern) {
			return i
		}
	}
	// ③ 两侧空白
	for i := searchStart; i <= last; i++ {
		if equalTrimSpace(lines[i:i+len(pattern)], pattern) {
			return i
		}
	}
	// ④ Unicode 标点归一化（弯引号/长划线/特殊空格 → ASCII）
	for i := searchStart; i <= last; i++ {
		if equalNormalized(lines[i:i+len(pattern)], pattern) {
			return i
		}
	}
	return -1
}

func equalExact(a, b []string) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func equalTrimRight(a, b []string) bool {
	for i := range a {
		if strings.TrimRight(a[i], " \t\r") != strings.TrimRight(b[i], " \t\r") {
			return false
		}
	}
	return true
}

func equalTrimSpace(a, b []string) bool {
	for i := range a {
		if strings.TrimSpace(a[i]) != strings.TrimSpace(b[i]) {
			return false
		}
	}
	return true
}

func equalNormalized(a, b []string) bool {
	for i := range a {
		if normalizePunct(a[i]) != normalizePunct(b[i]) {
			return false
		}
	}
	return true
}

// normalizePunct 常见 Unicode 标点/空格 → ASCII 等价（git apply 式容错）。
func normalizePunct(s string) string {
	s = strings.TrimSpace(s)
	r := strings.Map(func(ch rune) rune {
		switch ch {
		case '‐', '‑', '‒', '–', '—', '―', '−':
			return '-'
		case '‘', '’', '‚', '‛':
			return '\''
		case '“', '”', '„', '‟':
			return '"'
		case ' ', ' ', ' ', ' ', ' ', ' ',
			' ', ' ', ' ', ' ', ' ', ' ', '　':
			return ' '
		}
		return ch
	}, s)
	return r
}

// ---- 应用（file_update.rs：替换计算 + 逆序套用） ----

// replacement (起始行, 旧长度, 新行段)。
type replacement struct {
	start int
	old   int
	new   []string
}

// computeReplacements 计算一组块的替换表（顺序游标 + EOF 空行重试）。
func computeReplacements(original []string, path string, chunks []Chunk) ([]replacement, error) {
	var reps []replacement
	lineIndex := 0
	for _, ch := range chunks {
		if ch.ChangeContext != "" {
			idx := seekSequence(original, []string{ch.ChangeContext}, lineIndex, false)
			if idx < 0 {
				return nil, fmt.Errorf("找不到定位锚 %q（%s）%s", strutil.Truncate(ch.ChangeContext, 60), path,
					nearestLineHint(original, ch.ChangeContext))
			}
			lineIndex = idx + 1
		}
		if len(ch.OldLines) == 0 {
			// 纯新增块：追加文件尾（legacy 语义——中插须带上下文）
			reps = append(reps, replacement{len(original), 0, ch.NewLines})
			continue
		}
		pattern := ch.OldLines
		newSlice := ch.NewLines
		found := seekSequence(original, pattern, lineIndex, ch.IsEOF)
		if found < 0 && len(pattern) > 0 && pattern[len(pattern)-1] == "" {
			// 尾部空行 = 文件尾换行哨兵：去掉后重试（改动触及 EOF 的定位）
			pattern = pattern[:len(pattern)-1]
			if len(newSlice) > 0 && newSlice[len(newSlice)-1] == "" {
				newSlice = newSlice[:len(newSlice)-1]
			}
			found = seekSequence(original, pattern, lineIndex, ch.IsEOF)
		}
		if found < 0 {
			return nil, fmt.Errorf("在 %s 中找不到待改内容：\n%s%s", path,
				strutil.Truncate(strings.Join(ch.OldLines, "\n"), 200), nearestHint(original, ch.OldLines))
		}
		reps = append(reps, replacement{found, len(pattern), newSlice})
		lineIndex = found + len(pattern)
	}
	sort.SliceStable(reps, func(a, b int) bool { return reps[a].start < reps[b].start })
	return reps, nil
}

// nearestHint 未命中时的最近似窗口提示（C6：相似度提示——滑窗平均相似度
// 最高者报行位与首行内容，模型据此自纠 old 内容；低于 0.3 视为无有意义近似
// 不提示）。行级模糊（edit-matchers 思路对位），量级 = 行数×块行数。
func nearestHint(original, pattern []string) string {
	if len(original) == 0 || len(pattern) == 0 {
		return ""
	}
	bestLine, bestSim := 0, 0.0
	for i := 0; i+len(pattern) <= len(original); i++ {
		sum := 0.0
		for j, l := range pattern {
			sum += strutil.Similarity(original[i+j], l)
		}
		if avg := sum / float64(len(pattern)); avg > bestSim {
			bestSim, bestLine = avg, i
		}
	}
	if bestSim < 0.3 {
		return ""
	}
	return fmt.Sprintf("\n最相似内容在第 %d 行附近（相似度 %d%%）：%s", bestLine+1, int(bestSim*100),
		strutil.Truncate(original[bestLine], 80))
}

// nearestLineHint 单行目标（@@ 锚）的最近似行提示。
func nearestLineHint(original []string, target string) string {
	bestLine, bestSim := 0, 0.0
	for i, l := range original {
		if s := strutil.Similarity(l, target); s > bestSim {
			bestSim, bestLine = s, i
		}
	}
	if bestSim < 0.3 {
		return ""
	}
	return fmt.Sprintf("——最相似行在第 %d 行（相似度 %d%%）：%s", bestLine+1, int(bestSim*100),
		strutil.Truncate(original[bestLine], 80))
}

// applyReplacements 逆序套用（后段先行，避免行号位移），返回成品内容。
// 行尾保留（text_file.rs 移植）：未改动行保留原行尾，插入行用首选行尾
// （原文首个行尾形态，无行尾默认 LF），末行无行尾时补齐（更新补尾换行
// 的历史语义）。
func applyReplacements(lines []string, reps []replacement, prefCRLF bool) string {
	type srcLine struct {
		text string
		crlf bool
	}
	src := make([]srcLine, len(lines))
	for i, l := range lines {
		src[i] = srcLine{text: l, crlf: prefCRLF}
	}
	nl := "\n"
	if prefCRLF {
		nl = "\r\n"
	}
	for i := len(reps) - 1; i >= 0; i-- {
		r := reps[i]
		if r.start > len(src) {
			continue // 防御（纯追加块 start=len 越界场景）
		}
		end := r.start + r.old
		if end > len(src) {
			end = len(src)
		}
		seg := make([]srcLine, 0, r.start+len(r.new)+len(src)-end)
		seg = append(seg, src[:r.start]...)
		for _, t := range r.new {
			seg = append(seg, srcLine{text: t, crlf: prefCRLF})
		}
		seg = append(seg, src[end:]...)
		src = seg
	}
	var b strings.Builder
	for _, l := range src {
		b.WriteString(l.text)
		if l.crlf {
			b.WriteString("\r\n")
		} else {
			b.WriteString(nl)
		}
	}
	return b.String()
}

// ---- 文件面（事务性：先全算后全写） ----

// FileResult 单文件结果。
type FileResult struct {
	Path    string `json:"path"`
	Action  string `json:"action"` // added | updated | deleted | renamed
	Added   int    `json:"added"`
	Removed int    `json:"removed"`
}

// Apply 应用补丁到 root 工作区（事务性：解析与计算全部成功才落盘）。
// 返回逐文件摘要。
func Apply(root string, ops []FileOp) ([]FileResult, error) {
	return applyOps(root, ops, false, nil, nil)
}

// ApplyMounts 带挂载区放行的应用（WorkspaceMounts 装配缝;nil=与 Apply 同义）。
func ApplyMounts(root string, ops []FileOp, mounts []string) ([]FileResult, error) {
	return applyOps(root, ops, false, mounts, nil)
}

// ApplyDry 预检形态（C6）：解析/定位/冲突计算全跑、落盘段跳过——dry-run
// 参数的消费面（补丁可应用性预验，模型自纠回路省一轮写审批）。
func ApplyDry(root string, ops []FileOp) ([]FileResult, error) {
	return applyOps(root, ops, true, nil, nil)
}

func applyDry(root string, ops []FileOp, mounts []string) ([]FileResult, error) {
	return applyOps(root, ops, true, mounts, nil)
}

// rep = 写上报口（D2 逐轮备份；nil = 不上报）——落盘段全部成功后逐文件上报
// 前后映像（事务回滚的内部留底即数据源；失败 / 回滚的写不进备份）。
func applyOps(root string, ops []FileOp, dry bool, mounts []string, rep contract.WriteReporter) ([]FileResult, error) {
	var writes []stagedWrite
	var deletes []FileOp
	var results []FileResult

	for _, op := range ops {
		full, err := safeJoinM(root, op.Path, mounts)
		if err != nil {
			return nil, err
		}
		switch op.Kind {
		case KindAdd:
			if _, err := os.Lstat(full); err == nil {
				return nil, fmt.Errorf("文件已存在（Add File 拒绝覆盖）：%s", op.Path)
			}
			writes = append(writes, stagedWrite{op, strings.Join(op.Contents, "\n") + "\n"})
			results = append(results, FileResult{Path: op.Path, Action: "added", Added: len(op.Contents)})
		case KindDelete:
			st, err := os.Lstat(full)
			if err != nil {
				return nil, fmt.Errorf("文件不存在（Delete File）：%s", op.Path)
			}
			if st.IsDir() { // 非空目录在预检期拒绝（安全审查 2026-09-06：此前拖到落盘末段
				// 才失败，前序写入已落盘——「整体回退」承诺不成立）
				des, err := os.ReadDir(full)
				if err != nil {
					return nil, fmt.Errorf("检查目录失败（%s）：%w", op.Path, err)
				}
				if len(des) > 0 {
					return nil, fmt.Errorf("是非空目录（Delete File 仅支持文件或空目录，目录整删用 delete_file）：%s", op.Path)
				}
			}
			deletes = append(deletes, op)
			results = append(results, FileResult{Path: op.Path, Action: "deleted"})
		case KindUpdate:
			b, err := os.ReadFile(full)
			if err != nil {
				return nil, fmt.Errorf("文件不存在（Update File）：%s", op.Path)
			}
			original := splitLines(string(b))
			reps, err := computeReplacements(original, op.Path, op.Chunks)
			if err != nil {
				return nil, err
			}
			content := applyReplacements(original, reps, preferredCRLF(string(b)))
			path := op.Path
			action := "updated"
			if op.MoveTo != "" {
				moveFull, err := safeJoinM(root, op.MoveTo, mounts)
				if err != nil {
					return nil, err
				}
				if _, err := os.Lstat(moveFull); err == nil {
					return nil, fmt.Errorf("目标已存在（Move to 拒绝覆盖）：%s", op.MoveTo)
				}
				path = op.MoveTo
				action = "renamed"
				deletes = append(deletes, FileOp{Kind: KindDelete, Path: op.Path})
			}
			writes = append(writes, stagedWrite{FileOp{Kind: KindUpdate, Path: path}, content})
			added, removed := diffCount(original, splitLines(content))
			results = append(results, FileResult{Path: path, Action: action, Added: added, Removed: removed})
		}
	}
	// dry-run 短路（C6）：解析/定位/冲突计算已完成，预建目录起即落盘副作用
	//——预检形态到此为止
	if dry {
		return results, nil
	}
	// 预检建目录（全部写入的父目录先行创建——中途 ENOTDIR 类失败发生在任何
	// 文件落盘之前；新建目录留档，失败时回滚回收）
	var createdDirs []string
	for _, w := range writes {
		full, err := safeJoinM(root, w.op.Path, mounts)
		if err != nil {
			return nil, err
		}
		dir := filepath.Dir(full)
		if _, err := os.Lstat(dir); err == nil {
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("建目录失败（%s）：%w", w.op.Path, err)
		}
		createdDirs = append(createdDirs, dir)
	}
	// 落盘阶段（先写后删：改名场景写新删旧）。逐项留底、失败即回滚——
	// 「任一失败全部不落盘」的事务承诺兑现到落盘段（安全审查 2026-09-06：
	// 此前中途失败无回滚，错误文案却称整体回退）。
	var appliedWrites []fileBackup
	var appliedDeletes []fileBackup
	abort := func(format string, a ...any) ([]FileResult, error) {
		if rerr := rollbackApply(appliedWrites, appliedDeletes, createdDirs); rerr != nil {
			return nil, fmt.Errorf(format+"（回滚失败：%v）", append(a, rerr)...)
		}
		return nil, fmt.Errorf(format, a...)
	}
	for _, w := range writes {
		full, err := safeJoinM(root, w.op.Path, mounts)
		if err != nil {
			return nil, err
		}
		bk, err := backupOf(full)
		if err != nil {
			return nil, fmt.Errorf("写入失败（%s）：%w", w.op.Path, err)
		}
		appliedWrites = append(appliedWrites, bk) // 先留底后写：半截文件也在回滚面内
		if err := os.WriteFile(full, []byte(w.content), 0o644); err != nil {
			return abort("写入失败（%s）：%w", w.op.Path, err)
		}
	}
	for _, d := range deletes {
		full, err := safeJoinM(root, d.Path, mounts)
		if err != nil {
			return nil, err
		}
		bk, err := backupOf(full)
		if err != nil {
			return nil, fmt.Errorf("删除失败（%s）：%w", d.Path, err)
		}
		appliedDeletes = append(appliedDeletes, bk) // 先留底后删
		if err := os.Remove(full); err != nil {
			return abort("删除失败（%s）：%w", d.Path, err)
		}
	}
	reportApplied(rep, writes, appliedWrites, deletes, appliedDeletes, results)
	return results, nil
}

// stagedWrite 预检通过、待落盘的单文件写入。
type stagedWrite struct {
	op      FileOp
	content string
}

// reportApplied 成功落盘后逐文件上报（改名 = 删旧路径 + 建新路径两条）。
// 空目录删除（isDir）不上报——回退模型严格逐文件。
func reportApplied(rep contract.WriteReporter, writes []stagedWrite, appliedWrites []fileBackup, deletes []FileOp, appliedDeletes []fileBackup, results []FileResult) {
	if rep == nil {
		return
	}
	counts := map[string][2]int{}
	for _, r := range results {
		counts[r.Path] = [2]int{r.Added, r.Removed}
	}
	for i, w := range writes {
		bk := appliedWrites[i]
		if bk.isDir {
			continue
		}
		c := counts[w.op.Path]
		rep.Write(contract.WriteReport{Path: w.op.Path, Abs: bk.path, Tool: "apply_patch",
			ExistedBefore: bk.existed, Before: string(bk.content), After: w.content, Added: c[0], Removed: c[1]})
	}
	for i, d := range deletes {
		bk := appliedDeletes[i]
		if bk.isDir {
			continue
		}
		rep.Write(contract.WriteReport{Path: d.Path, Abs: bk.path, Tool: "apply_patch",
			ExistedBefore: true, Before: string(bk.content), Deleted: true})
	}
}

// fileBackup 单文件落盘/删除前留底（existed=false 为新建——回滚即删；
// isDir=true 仅空目录合法——回滚 = 重建空目录）。
type fileBackup struct {
	path    string
	existed bool
	isDir   bool
	content []byte
	mode    os.FileMode
}

// backupOf 文件/空目录留底（读原内容与权限；不存在 = 新建面）。
func backupOf(full string) (fileBackup, error) {
	st, err := os.Lstat(full)
	if err != nil {
		return fileBackup{path: full}, nil // 不存在 = 将新建
	}
	if st.IsDir() {
		return fileBackup{path: full, existed: true, isDir: true, mode: st.Mode().Perm()}, nil
	}
	b, err := os.ReadFile(full)
	if err != nil {
		return fileBackup{}, err
	}
	return fileBackup{path: full, existed: true, content: b, mode: st.Mode().Perm()}, nil
}

// rollbackApply 落盘失败回滚（尽力而为——按删除逆序、写入逆序恢复原状，
// 预检新建的空目录回收；回滚失败如实并入调用方错误文案，不静默）。
func rollbackApply(writes, deletes []fileBackup, createdDirs []string) error {
	var errs []string
	restore := func(b fileBackup) {
		switch {
		case !b.existed: // 未曾存在却被删（防御）——无需恢复
		case b.isDir:
			if err := os.MkdirAll(b.path, b.mode); err != nil {
				errs = append(errs, b.path+": "+err.Error())
			}
		default:
			if err := os.WriteFile(b.path, b.content, b.mode); err != nil {
				errs = append(errs, b.path+": "+err.Error())
			}
		}
	}
	for i := len(deletes) - 1; i >= 0; i-- {
		restore(deletes[i])
	}
	for i := len(writes) - 1; i >= 0; i-- {
		w := writes[i]
		if !w.existed {
			if err := os.Remove(w.path); err != nil && !os.IsNotExist(err) {
				errs = append(errs, w.path+": "+err.Error())
			}
			continue
		}
		restore(w)
	}
	for i := len(createdDirs) - 1; i >= 0; i-- {
		_ = os.Remove(createdDirs[i]) // 仅回收空目录（非空自败——不删数据）
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "；"))
	}
	return nil
}

// splitLines 按行拆（丢尾换行哨兵；CRLF 归一 LF）。
func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// preferredCRLF 首个行尾是否 CRLF（无行尾默认 LF——插入行与补齐行尾用）。
func preferredCRLF(s string) bool {
	if i := strings.IndexByte(s, '\n'); i > 0 && s[i-1] == '\r' {
		return true
	}
	return false
}

// diffCount 粗粒度增删行统计（审批卡展示用）。
func diffCount(old, new []string) (added, removed int) {
	oldSet := map[string]int{}
	for _, l := range old {
		oldSet[l]++
	}
	newSet := map[string]int{}
	for _, l := range new {
		newSet[l]++
	}
	for l, n := range newSet {
		if o := oldSet[l]; n > o {
			added += n - o
		}
	}
	for l, n := range oldSet {
		if nw := newSet[l]; n > nw {
			removed += n - nw
		}
	}
	return added, removed
}

// safeJoin 工作区内路径（相对路径 only；穿越拒绝）。圈禁判定与 fsutil/office/
// extwire 同源（tools.ResolveUnder 单点——审查 P1-5：曾子串拒绝 `..` 误伤
// a..b.txt，同一文件 fsutil 可读而补丁拒改）；绝对路径显式拒保留（补丁语义：
// 路径须相对工作区——静默改写进根内更迷惑）。
func safeJoin(root, p string) (string, error) {
	return safeJoinM(root, p, nil)
}

func safeJoinM(root, p string, mounts []string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" || filepath.IsAbs(p) || strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("路径必须为工作区内相对路径：%s", p)
	}
	return tools.ResolveUnderMounts(root, p, mounts)
}

// ---- 工具面 ----

type patchIn struct {
	Patch  string `json:"patch"`
	DryRun bool   `json:"dry_run"` // true = 预检（解析/定位/冲突全跑，不落盘）
}

// NewTools 构造 apply_patch（写面：进审批名单，整补丁一批）。
func NewTools(cfg Config) ([]contract.Tool, error) {
	if cfg.Root == "" {
		return nil, fmt.Errorf("applypatch 需要工作区根（拒绝全盘默认）")
	}
	if err := tools.CheckTopDirs("ProtectDirs", cfg.ProtectDirs); err != nil {
		return nil, err
	}
	if err := tools.CheckTopDirs("Mounts", cfg.Mounts); err != nil {
		return nil, err
	}
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, err
	}
	t, err := tools.InferTool("apply_patch",
		"以 codex apply_patch 格式批量修改工作区文件（一次调用多文件 增/改/删/改名，事务性——任一失败全部不生效）。dry_run=true 仅预检（解析/定位/冲突计算，不落盘）。格式：*** Begin Patch 开头、*** End Patch 结尾；*** Add File: <相对路径> + 全部 + 行；*** Delete File: <路径>；*** Update File: <路径>（可跟 *** Move to: <新路径>）+ @@ 可选定位锚 + 上下文行(前缀空格)/删除行(-)/新增行(+)。改动处上下各带 3 行上下文；不够唯一定位时用 @@ 锚（可堆叠）。文件不存在/已存在/找不到上下文会整体失败并说明原因。",
		func(ctx context.Context, in patchIn) (map[string]any, error) {
			ops, err := Parse(in.Patch)
			if err != nil {
				return map[string]any{"ok": false, "error": "补丁解析失败：" + err.Error()}, nil
			}
			if p, dir := protectedTarget(ops, cfg.ProtectDirs); dir != "" {
				return map[string]any{"ok": false, "error": "补丁未应用（整体回退）：" + p + " 位于写保护区 " + dir + " 内，禁止增改删——请在保护区外工作"}, nil
			}
			var rep contract.WriteReporter
			if !in.DryRun {
				rep = contract.WriteReporterOf(ctx) // D2：预检不落盘不上报
			}
			applier := func(r string, ops []FileOp) ([]FileResult, error) {
				return applyOps(r, ops, in.DryRun, cfg.Mounts, rep)
			}
			results, err := applier(root, ops)
			if err != nil {
				verb := "补丁未应用（整体回退）"
				if in.DryRun {
					verb = "补丁预检未通过（dry-run，未落盘）"
				}
				return map[string]any{"ok": false, "error": verb + "：" + err.Error()}, nil
			}
			add, del := 0, 0
			allAdded := len(results) > 0 // 全部为 Add File 才算「新建」——混入改/删/改名即「修改」（UI 审查 B-5 写动词）
			for _, r := range results {
				add += r.Added
				del += r.Removed
				if r.Action != "added" {
					allAdded = false
				}
			}
			verb := "edit"
			if allAdded {
				verb = "create"
			}
			out := map[string]any{"ok": true, "files": results, "count": len(results),
				"counts": fmt.Sprintf("+%d -%d", add, del), "verb": verb}
			if in.DryRun {
				out["dry_run"] = true
				out["note"] = "预检通过（未落盘）——去掉 dry_run 参数执行同一补丁"
			}
			return out, nil
		})
	if err != nil {
		return nil, err
	}
	t = tools.DiffToolOf(t, applyCardDiff) // 审批卡 diff 载荷（hitl 组卡时探测 ApprovalDiff）
	return []contract.Tool{tools.WithBehavior(t, contract.BehaviorWrite)}, nil
}

// protectedTarget 首个落入写保护区的补丁目标（Add/Delete/Update 路径与
// Move to 改名目标逐一查；matched = "" 表示无命中）。
func protectedTarget(ops []FileOp, dirs []string) (path, matched string) {
	for _, op := range ops {
		for _, p := range []string{op.Path, op.MoveTo} {
			if p == "" {
				continue
			}
			for _, d := range dirs {
				if tools.PathBlocked(p, []string{d}) {
					return p, d
				}
			}
		}
	}
	return "", ""
}

// applyCardDiff 审批卡 diff 载荷：透传补丁原文（补丁本身即逐行 diff）。
func applyCardDiff(args string) string {
	var in struct {
		Patch string `json:"patch"`
	}
	if json.Unmarshal([]byte(args), &in) != nil {
		return ""
	}
	return truncateRunes(in.Patch, 12000) // 卡面防爆；超长走工具结果看全文
}

// truncateRunes 按 rune 截断（超长附截断标记）。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…（截断）"
}
