package linediff

import (
	"strings"
	"testing"
)

func lines(s string) []string { return strings.Split(s, "\n") }

func TestUnifiedInsert(t *testing.T) {
	a := lines("l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\nl9\nl10\nl11")
	b := lines("l1\nl2\nl3\nlX\nl4\nl5\nl6\nl7\nl8\nl9\nl10\nlY\nl11")
	add, del, hunks, ok := Unified(a, b, 3)
	if !ok || add != 2 || del != 0 || len(hunks) != 2 {
		t.Fatalf("插入：add=%d del=%d hunks=%d ok=%v", add, del, len(hunks), ok)
	}
	// 间隔 7 行（> 2×上下文）分两块；行号 1 基
	if h := hunks[0]; h.OldStart != 1 || h.OldLines != 6 || h.NewStart != 1 || h.NewLines != 7 ||
		strings.Join(h.Lines, "|") != " l1| l2| l3|+lX| l4| l5| l6" {
		t.Fatalf("首块不符：%+v", h)
	}
	if h := hunks[1]; h.OldStart != 8 || h.OldLines != 4 || h.NewStart != 9 || h.NewLines != 5 ||
		strings.Join(h.Lines, "|") != " l8| l9| l10|+lY| l11" {
		t.Fatalf("次块不符：%+v", h)
	}
	// 间隔 ≤ 2×上下文 并进同一块
	b2 := lines("l1\nl2\nl3\nlX\nl4\nl5\nl6\nl7\nl8\nl9\nlY\nl10\nl11")
	if _, _, hs, _ := Unified(a, b2, 3); len(hs) != 1 {
		t.Fatalf("间隔 6 行应并进一块，实得 %d", len(hs))
	}
}

func TestUnifiedDeleteAndReplace(t *testing.T) {
	a := lines("a\nb\nc\nd\ne")
	// 全删：一块，newStart = 0（插入点之前没有行）
	add, del, hs, ok := Unified(a, nil, 3)
	if !ok || add != 0 || del != 5 || len(hs) != 1 || hs[0].NewStart != 0 || hs[0].NewLines != 0 || hs[0].OldStart != 1 {
		t.Fatalf("全删不符：%d %d %+v", add, del, hs)
	}
	// 中间替换
	b := lines("a\nb\nX\ne")
	add, del, hs, ok = Unified(a, b, 3)
	if !ok || add != 1 || del != 2 || len(hs) != 1 || strings.Join(hs[0].Lines, "|") != " a| b|-c|-d|+X| e" {
		t.Fatalf("替换不符：%d %d %+v", add, del, hs)
	}
	// 新建（空前映像）：oldStart = 0
	if add, del, hs, ok = Unified(nil, a, 3); !ok || add != 5 || del != 0 || hs[0].OldStart != 0 || hs[0].OldLines != 0 {
		t.Fatalf("新建不符：%d %d %+v", add, del, hs)
	}
	// 首行插入：块内带后置上下文（有旧行）——oldStart/newStart 均 1 基
	b3 := lines("Z\na\nb\nc\nd\ne")
	if _, _, hs, _ = Unified(a, b3, 3); hs[0].OldStart != 1 || hs[0].OldLines != 3 || hs[0].NewStart != 1 || hs[0].Lines[0] != "+Z" {
		t.Fatalf("首行插入不符：%+v", hs[0])
	}
}

func TestDiffIdenticalAndPrefixSuffix(t *testing.T) {
	a := lines("p\np2\nx\ny\nz\nq\nq2")
	if add, del, hs, ok := Unified(a, a, 3); !ok || add != 0 || del != 0 || len(hs) != 0 {
		t.Fatalf("相同应零差异：%d %d %d %v", add, del, len(hs), ok)
	}
	if ops, ok := Diff(a, a); !ok || len(ops) != len(a) {
		t.Fatalf("相同应全保留：%d %v", len(ops), ok)
	}
	// 公共前后缀剥离后中段最小编辑
	b := lines("p\np2\nX\ny\nz2\nq\nq2")
	ops, ok := Diff(a, b)
	if !ok {
		t.Fatal("应可行")
	}
	var kinds []byte
	for _, op := range ops {
		kinds = append(kinds, op.Kind)
	}
	if string(kinds) != "  -+ -+  " { // -x +X｜y 保留｜-z +z2
		t.Fatalf("编辑脚本不符：%q", kinds)
	}
	// 回放校验：按脚本重建 b
	var rebuilt []string
	for _, op := range ops {
		switch op.Kind {
		case ' ':
			rebuilt = append(rebuilt, a[op.A])
		case '+':
			rebuilt = append(rebuilt, b[op.B])
		}
	}
	if strings.Join(rebuilt, "|") != strings.Join(b, "|") {
		t.Fatalf("回放不符：%v", rebuilt)
	}
}

func TestDiffFallsBackOverCap(t *testing.T) {
	big1 := make([]string, 3000)
	big2 := make([]string, 3000)
	for i := range big1 {
		big1[i] = strings.Repeat("a", i%7) + "|" + strings.Repeat("x", i%5) + string(rune('A'+i%26)) + strings.Repeat("y", i%3)
		big2[i] = strings.Repeat("b", i%7) + "|" + strings.Repeat("z", i%5) + string(rune('a'+i%26)) + strings.Repeat("w", i%3)
	}
	if _, ok := Diff(big1, big2); ok {
		t.Fatal("编辑距离超限应降级（ok=false）")
	}
	// 超限但大文件 + 小改动：前后缀剥离后 D 很小，可行
	big3 := append([]string(nil), big1...)
	big3[1500] = "changed"
	if _, ok := Diff(big1, big3); !ok {
		t.Fatal("大文件小改动应可行")
	}
}

func TestMultiset(t *testing.T) {
	add, del := Multiset(lines("a\nb\nc"), lines("b\nc\nd\nd"))
	if add != 2 || del != 1 {
		t.Fatalf("多重集计数：%d %d", add, del)
	}
	if add, del := Multiset(nil, nil); add != 0 || del != 0 {
		t.Fatalf("空对空：%d %d", add, del)
	}
}
