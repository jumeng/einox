package workflow

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// TestVerticalSliceA3 是 A3③ 定案的垂直切片硬门禁(不过不算 M1 完成):
//
//	建 run → 两步并发 → 暂停 → 恢复 → journal 重放
//
// 形态:恢复用同根新铸引擎=进程重启模拟;已完成节点不重执行(缓存命中);
// journal 重放一致性(重放态==终局事实)。设计件「测试判据」节的直接实现。
func TestVerticalSliceA3(t *testing.T) {
	jr, err := NewFileJournal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e1, fx1, _ := newEngineOn(t, jr)

	enteredB, enteredC := make(chan struct{}, 1), make(chan struct{}, 1)
	release := make(chan struct{})
	// 阻塞取证但 ctx 感知(Executor 契约:ctx 取消须尽快返回)。
	gate := func(entered chan struct{}, out string) func(context.Context, NodeRequest, Escalator) NodeOutcome {
		return func(ctx context.Context, req NodeRequest, _ Escalator) NodeOutcome {
			entered <- struct{}{}
			select {
			case <-release:
				return NodeOutcome{Output: json.RawMessage(out)}
			case <-ctx.Done():
				return NodeOutcome{Output: json.RawMessage(`"aborted"`)}
			}
		}
	}
	fx1.behaviors["b"] = gate(enteredB, `"b-结论"`)
	fx1.behaviors["c"] = gate(enteredC, `"c-结论"`)

	// ① 建 run:A 先行,B/C 依赖 A 后并发,D 汇聚。
	spec := Spec{
		Name: "垂直切片", ScriptText: "phases:\n  - name: p1\n    steps: [a, b, c, d]\n",
		Cwd:  "/ws/vertical", MaxConcurrency: 4,
		Graph: Graph{Phases: []Phase{{
			Name: "p1",
			Steps: []Step{
				{SiteID: "a", Agent: "wa", Instructions: "先做 a"},
				{SiteID: "b", Agent: "wb", Instructions: "并发 b", Depends: []string{"a"}},
				{SiteID: "c", Agent: "wc", Instructions: "并发 c", Depends: []string{"a"}},
				{SiteID: "d", Agent: "wd", Instructions: "汇聚 d", Depends: []string{"b", "c"}},
			},
		}}},
	}
	id, err := e1.Submit(spec)
	if err != nil {
		t.Fatalf("建 run:%v", err)
	}

	// ② 两步并发:B/C 各自阻塞取证(两者同时在飞=真并发,依赖闸已过)。
	<-enteredB
	<-enteredC
	fx1.mu.Lock()
	peak := fx1.peak
	fx1.mu.Unlock()
	if peak < 2 {
		t.Fatalf("并发峰值=%d,<2——垂直切片失败", peak)
	}

	// ③ 暂停:cancel(user);在飞中止,run 结算 stopped/user。
	if !e1.Cancel(id, "user") {
		t.Fatal("cancel 失败")
	}
	s := waitSettled(t, e1, id)
	if s.Status != StatusStopped || s.StopReason != StopUser {
		t.Fatalf("暂停后终态=%s+%s", s.Status, s.StopReason)
	}

	// ④ 恢复:同根新引擎(进程重启);journal 重放重建节点态。
	e2, fx2, _ := newEngineOn(t, jr)
	if err := e2.Resume(id); err != nil {
		t.Fatalf("恢复:%v", err)
	}
	s2 := waitSettled(t, e2, id)
	if s2.Status != StatusCompleted {
		t.Fatalf("恢复后终态=%s+%v", s2.Status, s2.Error)
	}
	// 缓存命中:a 已完结不重执行;b/c/d 各恰一次。
	if n := fx2.count("a"); n != 0 {
		t.Fatalf("a 重执行 %d 次——缓存命中破坏", n)
	}
	for _, site := range []string{"b", "c", "d"} {
		if n := fx2.count(site); n != 1 {
			t.Fatalf("%s 执行 %d 次(想 1)", site, n)
		}
	}

	// ⑤ journal 重放一致性:全事件 sequence 严格递增;首 run-started 带
	// phaseNames、恢复后第二条 run-started 带 resumed;末条 run-settled=
	// completed;重放节点态(actors 行)与快照一致。
	evs, err := e2.ListEvents(id, EventPage{})
	if err != nil {
		t.Fatal(err)
	}
	starts, settles := 0, 0
	for i, ev := range evs {
		if i > 0 && ev.Sequence <= evs[i-1].Sequence {
			t.Fatalf("sequence 非严格递增:%d→%d", evs[i-1].Sequence, ev.Sequence)
		}
		switch ev.Type {
		case EvRunStarted:
			starts++
		case EvRunSettled:
			settles++
		}
	}
	if starts != 2 || settles != 2 {
		t.Fatalf("run-started×%d / run-settled×%d(想 2/2)", starts, settles)
	}
	if v, ok := evs[0].Payload["phaseNames"]; !ok || fmt.Sprint(v) != "[p1]" {
		t.Fatalf("首 run-started phaseNames=%v", evs[0].Payload)
	}
	last := evs[len(evs)-1]
	if last.Payload["status"] != string(StatusCompleted) {
		t.Fatalf("末 run-settled=%v", last.Payload)
	}
	rows, err := jr.ReadActors(id)
	if err != nil {
		t.Fatal(err)
	}
	nodes, _, err := ReplayNodes(rows)
	if err != nil {
		t.Fatal(err)
	}
	for _, site := range []string{"a", "b", "c", "d"} {
		row, ok := nodes[site]
		if !ok || row.Status != "completed" {
			t.Fatalf("重放 %s 终态=%v", site, row)
		}
	}
	rec, ok := jr.ReadRun(id)
	if !ok || rec.Status != StatusCompleted || rec.NodesUsed != 4 {
		t.Fatalf("run.json 终局=%+v", rec)
	}
	// 死实例快照(非活投影):liveInThisProcess=false,状态一致。
	s3, ok := e1.GetTask(id)
	if !ok || s3.LiveInThisProcess || s3.Status != StatusStopped || s3.StopReason != StopUser {
		t.Fatalf("旧实例内存态快照=%+v", s3)
	}
}

// TestVerticalSliceActiveDuration 活动时长口径:暂停段计入,停驻间隙不计
// (activeDurationMs=lineage 各世活动时长之和;M1 单 run 两世)。
func TestVerticalSliceActiveDuration(t *testing.T) {
	jr, err := NewFileJournal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e1, fx1, _ := newEngineOn(t, jr)
	release := make(chan struct{})
	fx1.behaviors["b"] = func(ctx context.Context, req NodeRequest, _ Escalator) NodeOutcome {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return NodeOutcome{Output: json.RawMessage(`"b"`)}
	}
	id, err := e1.Submit(specSimple("dur",
		Step{SiteID: "a", Agent: "wa"},
		Step{SiteID: "b", Agent: "wb", Depends: []string{"a"}},
	))
	if err != nil {
		t.Fatal(err)
	}
	e1.Cancel(id, "user")
	waitSettled(t, e1, id)
	time.Sleep(120 * time.Millisecond) // 停驻间隙(不应计入)
	e2, fx2, _ := newEngineOn(t, jr)
	fx2.behaviors["b"] = func(ctx context.Context, req NodeRequest, _ Escalator) NodeOutcome {
		time.Sleep(80 * time.Millisecond) // 第二世活动段(应计入)
		return NodeOutcome{Output: json.RawMessage(`"b"`)}
	}
	if err := e2.Resume(id); err != nil {
		t.Fatal(err)
	}
	s := waitSettled(t, e2, id)
	if s.Status != StatusCompleted {
		t.Fatalf("终态=%s", s.Status)
	}
	if s.ActiveDurationMs < 80 {
		t.Fatalf("活动时长=%dms(<80——第二世未计入)", s.ActiveDurationMs)
	}
}
