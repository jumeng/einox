// Package linediff 是行级 diff 的最小实现（逐轮变更备份的净差异与 hunk 数据
// 源——仓内自带、零依赖；对位 npm diff 的 structuredPatch 形态：上下文 3 行）。
// 算法 = Myers O(ND)（先剥公共前后缀把 N+M 压到变更区间），编辑距离超过
// MaxEdits 即放弃（ok=false——调用方降级为无 hunk 的粗略计数；上游用 5 秒
// 超时兜底，这里以确定性上界替代）。
package linediff

import "slices"

// Op 一条编辑操作。A / B 为 0 基行号（各自一侧；另一侧为 -1）。
type Op struct {
	Kind byte // ' ' 保留 | '-' 删除（A 行）| '+' 新增（B 行）
	A, B int
}

// MaxEdits 编辑距离上限（两份完全不同的大文件 D = N+M 会把 Myers 的回溯
// 快照撑到 O(D²)——超限即降级）。
const MaxEdits = 1000

// Diff 行级最小编辑脚本（保序）。
func Diff(a, b []string) ([]Op, bool) {
	na, nb := len(a), len(b)
	if na == 0 && nb == 0 {
		return nil, true
	}
	prefix := 0
	for prefix < na && prefix < nb && a[prefix] == b[prefix] {
		prefix++
	}
	suffix := 0
	for suffix < na-prefix && suffix < nb-prefix && a[na-1-suffix] == b[nb-1-suffix] {
		suffix++
	}
	ia, ib := intern(a[prefix:na-suffix], b[prefix:nb-suffix])
	mid, ok := myers(ia, ib)
	if !ok {
		return nil, false
	}
	out := make([]Op, 0, prefix+suffix+len(mid))
	for i := 0; i < prefix; i++ {
		out = append(out, Op{Kind: ' ', A: i, B: i})
	}
	for _, op := range mid {
		if op.A >= 0 {
			op.A += prefix
		}
		if op.B >= 0 {
			op.B += prefix
		}
		out = append(out, op)
	}
	for i := 0; i < suffix; i++ {
		out = append(out, Op{Kind: ' ', A: na - suffix + i, B: nb - suffix + i})
	}
	return out, true
}

// intern 两侧行串 intern 为整数（共用一张表——相同行同号，比较 O(1)）。
func intern(a, b []string) ([]int, []int) {
	idx := map[string]int{}
	ids := func(lines []string) []int {
		out := make([]int, len(lines))
		for i, l := range lines {
			id, ok := idx[l]
			if !ok {
				id = len(idx)
				idx[l] = id
			}
			out[i] = id
		}
		return out
	}
	ia := ids(a)
	return ia, ids(b)
}

// myers 核心循环（经典形态：逐轮 V 数组快照留作回溯）。
func myers(a, b []int) ([]Op, bool) {
	n, m := len(a), len(b)
	maxD := min(n+m, MaxEdits)
	off := maxD
	v := make([]int32, 2*maxD+2)
	trace := make([][]int32, 0, maxD+1)
	found := false
	d := 0
loop:
	for ; d <= maxD; d++ {
		trace = append(trace, slices.Clone(v))
		for k := -d; k <= d; k += 2 {
			var x int32
			if k == -d || (k != d && v[k-1+off] < v[k+1+off]) {
				x = v[k+1+off]
			} else {
				x = v[k-1+off] + 1
			}
			y := x - int32(k)
			for int(x) < n && int(y) < m && a[x] == b[y] {
				x++
				y++
			}
			v[k+off] = x
			if int(x) >= n && int(y) >= m {
				found = true
				break loop
			}
		}
	}
	if !found {
		return nil, false
	}
	ops := make([]Op, 0, n+m)
	x, y := n, m
	for d := len(trace) - 1; d >= 0; d-- {
		vv := trace[d]
		k := x - y
		var prevK int
		if k == -d || (k != d && vv[k-1+off] < vv[k+1+off]) {
			prevK = k + 1
		} else {
			prevK = k - 1
		}
		px := int(vv[prevK+off])
		py := px - prevK
		for x > px && y > py {
			x--
			y--
			ops = append(ops, Op{Kind: ' ', A: x, B: y})
		}
		if d > 0 {
			if x == px {
				y--
				ops = append(ops, Op{Kind: '+', A: -1, B: y})
			} else {
				x--
				ops = append(ops, Op{Kind: '-', A: x, B: -1})
			}
		}
	}
	slices.Reverse(ops)
	return ops, true
}

// Hunk 统一 diff 的一个差异块（行带前缀 ' ' / '-' / '+'；行号 1 基，零行数
// 一侧的起点 = 插入点之前那一行的行号——git 同款）。
type Hunk struct {
	OldStart, OldLines int
	NewStart, NewLines int
	Lines              []string
}

// Unified 由编辑脚本生成 hunk（每组变更带 ctx 行上下文；间隔不足以隔开两组
// 上下文的变更并进同一块）与净增删行数。
func Unified(a, b []string, ctx int) (additions, deletions int, hunks []Hunk, ok bool) {
	ops, ok := Diff(a, b)
	if !ok || len(ops) == 0 {
		return 0, 0, nil, ok
	}
	for _, op := range ops {
		switch op.Kind {
		case '+':
			additions++
		case '-':
			deletions++
		}
	}
	// 变更段 → 合并近邻
	var spans [][2]int
	for i := 0; i < len(ops); {
		if ops[i].Kind == ' ' {
			i++
			continue
		}
		j := i
		for j < len(ops) && ops[j].Kind != ' ' {
			j++
		}
		if n := len(spans); n > 0 && i-spans[n-1][1] <= 2*ctx {
			spans[n-1][1] = j
		} else {
			spans = append(spans, [2]int{i, j})
		}
		i = j
	}
	oldLine, newLine, pos := 0, 0, 0
	for _, sp := range spans {
		hs := sp[0]
		for c := 0; c < ctx && hs > pos && ops[hs-1].Kind == ' '; hs-- {
			c++
		}
		for ; pos < hs; pos++ {
			if ops[pos].Kind != '+' {
				oldLine++
			}
			if ops[pos].Kind != '-' {
				newLine++
			}
		}
		he := sp[1]
		for c := 0; c < ctx && he < len(ops) && ops[he].Kind == ' '; he++ {
			c++
		}
		h := Hunk{OldStart: oldLine + 1, NewStart: newLine + 1}
		for i := hs; i < he; i++ {
			switch ops[i].Kind {
			case '+':
				h.NewLines++
			case '-':
				h.OldLines++
			default:
				h.OldLines++
				h.NewLines++
			}
		}
		if h.OldLines == 0 {
			h.OldStart = oldLine
		}
		if h.NewLines == 0 {
			h.NewStart = newLine
		}
		for ; pos < he; pos++ {
			op := ops[pos]
			switch op.Kind {
			case '+':
				h.Lines = append(h.Lines, "+"+b[op.B])
				newLine++
			case '-':
				h.Lines = append(h.Lines, "-"+a[op.A])
				oldLine++
			default:
				h.Lines = append(h.Lines, " "+a[op.A])
				oldLine++
				newLine++
			}
		}
		hunks = append(hunks, h)
	}
	return additions, deletions, hunks, true
}

// Multiset 粗略增删行数（行多重集差——无 hunk；行 diff 超限时的降级计数，
// 与 applypatch 的 diffCount 同口径）。
func Multiset(oldLines, newLines []string) (additions, deletions int) {
	cnt := map[string]int{}
	for _, l := range oldLines {
		cnt[l]++
	}
	for _, l := range newLines {
		cnt[l]--
	}
	for _, d := range cnt {
		if d > 0 {
			deletions += d // 旧侧多出的行
		} else {
			additions -= d // 新侧多出的行
		}
	}
	return additions, deletions
}
