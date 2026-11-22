package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"
)

// spec3 两相位三步:s1/s2 并发(p1),s3 汇聚(p2,依赖 s1+s2)。
func spec3(name string, i1, i2, i3 string) Spec {
	return Spec{Name: name, ScriptText: "yaml: " + name, Graph: Graph{Phases: []Phase{
		{Name: "p1", Steps: []Step{
			{SiteID: "s1", Agent: "w1", Instructions: i1},
			{SiteID: "s2", Agent: "w2", Instructions: i2},
		}},
		{Name: "p2", Steps: []Step{
			{SiteID: "s3", Agent: "w1", Instructions: i3, Depends: []string{"s1", "s2"}},
		}},
	}}}
}

// eventsOfTypes 快照事件类型集(断言用)。
func eventTypesOf(t *testing.T, e *Engine, runID string) map[string]int {
	t.Helper()
	evs, err := e.ListEvents(runID, EventPage{Limit: 1000})
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int{}
	for _, ev := range evs {
		out[ev.Type]++
	}
	return out
}

// TestAmendCacheImport 缓存导入:未改前缀步零重执行(cached 事件);改动步
// 重跑;依赖未导入的下游不导入(输入不可复现);lineage(superseded_by/
// resumed_from/inheritedTokens/activeDuration 累计)。
func TestAmendCacheImport(t *testing.T) {
	e, fx, _ := newTestEngine(t)
	prevID, err := e.Submit(spec3("v1", "i1", "i2", "i3"))
	if err != nil {
		t.Fatal(err)
	}
	s1 := waitSettled(t, e, prevID)
	if s1.Status != StatusCompleted || s1.Usage.SpentTokens != 9 { // 3 步 ×(1+2)
		t.Fatalf("前驱终态=%s tokens=%d", s1.Status, s1.Usage.SpentTokens)
	}

	// 修订:仅改 s2 指令;s1 前缀命中;s3 依赖 s2(未导入)→不导入。
	res, err := e.Amend(AmendRequest{RunID: prevID, Script: ptrSpec(spec3("v2", "i1", "i2改", "i3"))})
	if err != nil {
		t.Fatal(err)
	}
	if res.SupersededRunID != prevID {
		t.Fatalf("supersededRunId=%s", res.SupersededRunID)
	}
	s2 := waitSettled(t, e, res.RunID)
	if s2.Status != StatusCompleted {
		t.Fatalf("后继终态=%s(%v)", s2.Status, s2.Error)
	}
	if n := fx.count("s1"); n != 1 {
		t.Fatalf("s1 执行 %d 次(想 1=前缀缓存命中零重执行)", n)
	}
	if n := fx.count("s2"); n != 2 {
		t.Fatalf("s2 执行 %d 次(想 2=改动重跑)", n)
	}
	if n := fx.count("s3"); n != 2 {
		t.Fatalf("s3 执行 %d 次(想 2=依赖未导入不导入)", n)
	}
	// lineage:前驱标 superseded_by;后继 resumed_from+inheritedTokens(9 前世
	// +6 新执行);NodesUsed 只计新执行;activeDuration 各世累计。
	prevRec, _ := e.jr.ReadRun(prevID)
	if prevRec.SupersededBy != res.RunID || prevRec.Status != StatusCompleted {
		t.Fatalf("前驱记录 superseded_by=%q status=%s", prevRec.SupersededBy, prevRec.Status)
	}
	nextRec, _ := e.jr.ReadRun(res.RunID)
	if nextRec.ResumedFrom != prevID {
		t.Fatalf("后继 resumed_from=%q", nextRec.ResumedFrom)
	}
	if s2.Usage.SpentTokens != 15 {
		t.Fatalf("后继 spentTokens=%d(想 15=9 继承+6 新)", s2.Usage.SpentTokens)
	}
	if s2.Usage.NodesUsed != 2 {
		t.Fatalf("后继 nodesUsed=%d(想 2=只计新执行)", s2.Usage.NodesUsed)
	}
	if nextRec.ActiveDurationMs < prevRec.ActiveDurationMs {
		t.Fatalf("activeDuration 未累计:%d < %d", nextRec.ActiveDurationMs, prevRec.ActiveDurationMs)
	}
	// 事件面:后继 run-started 带 resumedFrom+imported;s1 结算带 cached:true。
	typs := eventTypesOf(t, e, res.RunID)
	if typs[EvNodeSettled] != 3 {
		t.Fatalf("后继 node-settled=%d(想 3)", typs[EvNodeSettled])
	}
	evs, _ := e.ListEvents(res.RunID, EventPage{Limit: 100})
	cached, resumed := 0, false
	for _, ev := range evs {
		if ev.Type == EvNodeSettled && ev.Payload["cached"] == true {
			cached++
		}
		if ev.Type == EvRunStarted && ev.Payload["resumedFrom"] == prevID {
			resumed = true
		}
	}
	if cached != 1 {
		t.Fatalf("cached 结算=%d(想 1=s1)", cached)
	}
	if !resumed {
		t.Fatal("run-started 应带 resumedFrom")
	}
}

// TestAmendDivergenceMonotone 分歧单调:车道首个失配后,后续同哈希步也不再
// 导入(前缀语义——跳过中间步导入后续=执行序断裂)。
func TestAmendDivergenceMonotone(t *testing.T) {
	e, fx, _ := newTestEngine(t)
	base := Spec{Name: "m", ScriptText: "yaml: m", Graph: Graph{Phases: []Phase{
		{Name: "p1", Steps: []Step{
			{SiteID: "a", Agent: "w1", Instructions: "A"},
			{SiteID: "b", Agent: "w1", Instructions: "B"},
			{SiteID: "c", Agent: "w1", Instructions: "C", Depends: []string{"b"}},
		}},
	}}}
	prevID, err := e.Submit(base)
	if err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e, prevID)

	rev := base
	rev.Graph.Phases[0].Steps[1].Instructions = "B改" // 中间步失配;c 指令未变
	res, err := e.Amend(AmendRequest{RunID: prevID, Script: ptrSpec(rev)})
	if err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e, res.RunID)
	if n := fx.count("a"); n != 1 {
		t.Fatalf("a 执行 %d(想 1=前缀命中)", n)
	}
	if n := fx.count("b"); n != 2 {
		t.Fatalf("b 执行 %d(想 2)", n)
	}
	if n := fx.count("c"); n != 2 {
		t.Fatalf("c 执行 %d(想 2=分歧单调,不因指令未变而导入)", n)
	}
}

// TestAmendModelChange 车道模型变→persona 不匹配→全重跑(对位上游 persona
// canonicalJson 匹配)。
func TestAmendModelChange(t *testing.T) {
	e, fx, _ := newTestEngine(t)
	prevID, err := e.Submit(spec3("mv", "i1", "i2", "i3"))
	if err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e, prevID)
	m := "provider/m2"
	res, err := e.Amend(AmendRequest{RunID: prevID, SubagentModel: &m})
	if err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e, res.RunID)
	for _, s := range []string{"s1", "s2", "s3"} {
		if n := fx.count(s); n != 2 {
			t.Fatalf("%s 执行 %d(想 2=模型变全重跑)", s, n)
		}
	}
	rec, _ := e.jr.ReadRun(res.RunID)
	if rec.SubagentModel != m {
		t.Fatalf("后继 subagentModel=%q", rec.SubagentModel)
	}
	// 解除:指向空串=解除继承。
	empty := ""
	res2, err := e.Amend(AmendRequest{RunID: res.RunID, SubagentModel: &empty})
	if err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e, res2.RunID)
	rec2, _ := e.jr.ReadRun(res2.RunID)
	if rec2.SubagentModel != "" {
		t.Fatalf("解除后 subagentModel=%q", rec2.SubagentModel)
	}
}

// TestAmendLiveSupersede 前驱在飞:停前驱 await 结算(阻塞执行器随 ctx 返回)
// →stopped/superseded+superseded_by;后继导入已完成前缀,余步重跑。
func TestAmendLiveSupersede(t *testing.T) {
	e, fx, _ := newTestEngine(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	fx.behaviors["s2"] = func(ctx context.Context, req NodeRequest, _ Escalator) NodeOutcome {
		entered <- struct{}{}
		select {
		case <-release:
			return NodeOutcome{Output: json.RawMessage(`"s2"`)}
		case <-ctx.Done():
			return NodeOutcome{Output: json.RawMessage(`"aborted"`)}
		}
	}
	prevID, err := e.Submit(spec3("live", "i1", "i2", "i3"))
	if err != nil {
		t.Fatal(err)
	}
	<-entered // s1 完结、s2 在飞(s3 依赖未就绪)
	// s1 完结行落盘后再 amend(导入确定性——避免与 s1 结算行竞态)。
	for i := 0; i < 200; i++ {
		s, _ := e.GetTask(prevID)
		done := false
		for _, n := range s.Nodes {
			if n.SiteID == "s1" && n.Status == "completed" {
				done = true
			}
		}
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	fx.behaviors["s2"] = nil // 后继重跑 s2 即回
	res := make(chan AmendResult, 1)
	go func() {
		r, err := e.Amend(AmendRequest{RunID: prevID}) // 原样修订=重试面
		if err != nil {
			t.Errorf("amend: %v", err)
		}
		res <- r
	}()
	// await 结算由 amend 内部完成(阻塞至前驱 close doneCh)。
	deadline := time.After(5 * time.Second)
	var ar AmendResult
	select {
	case ar = <-res:
	case <-deadline:
		t.Fatal("amend 未在前驱结算后返回(await 失败)")
	}
	close(release)
	ps, _ := e.GetTask(prevID)
	if ps.Status != StatusStopped || ps.StopReason != StopSuperseded || ps.SupersededBy != ar.RunID {
		t.Fatalf("前驱终态=%s/%s→%q", ps.Status, ps.StopReason, ps.SupersededBy)
	}
	s := waitSettled(t, e, ar.RunID)
	if s.Status != StatusCompleted {
		t.Fatalf("后继终态=%s(%v)", s.Status, s.Error)
	}
	if n := fx.count("s1"); n != 1 {
		t.Fatalf("s1 执行 %d(想 1=前缀导入)", n)
	}
}

// TestAmendRetuneInPlace 就地 retune 特例:只带 maxConcurrency 且前驱在飞
// →同 runId 不铸新;前驱已终态→铸新(全图命中,立即完结)。
func TestAmendRetuneInPlace(t *testing.T) {
	e, fx, _ := newTestEngine(t)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	fx.behaviors["s2"] = func(ctx context.Context, req NodeRequest, _ Escalator) NodeOutcome {
		entered <- struct{}{}
		<-release
		return NodeOutcome{Output: json.RawMessage(`"s2"`)}
	}
	id, err := e.Submit(spec3("rt", "i1", "i2", "i3"))
	if err != nil {
		t.Fatal(err)
	}
	<-entered

	caps := 5
	res, err := e.Amend(AmendRequest{RunID: id, MaxConcurrency: &caps})
	if err != nil {
		t.Fatal(err)
	}
	if res.RunID != id || res.SupersededRunID != "" {
		t.Fatalf("就地 retune 应回同 runId:%+v", res)
	}
	rec, _ := e.jr.ReadRun(id)
	if rec.CapsMaxConcurrency != 5 || rec.Status == StatusCompleted {
		t.Fatalf("caps=%d status=%s", rec.CapsMaxConcurrency, rec.Status)
	}
	if typs := eventTypesOf(t, e, id); typs[EvRunCapsChanged] != 1 {
		t.Fatalf("run-caps-changed=%d", typs[EvRunCapsChanged])
	}
	close(release)
	waitSettled(t, e, id)

	// 前驱已终态+只带 caps→铸新(同图全命中,零执行即完结)。
	caps2 := 7
	res2, err := e.Amend(AmendRequest{RunID: id, MaxConcurrency: &caps2})
	if err != nil {
		t.Fatal(err)
	}
	if res2.RunID == id || res2.SupersededRunID != id {
		t.Fatalf("终态修订应铸新:%+v", res2)
	}
	s := waitSettled(t, e, res2.RunID)
	if s.Status != StatusCompleted || s.Usage.NodesUsed != 0 {
		t.Fatalf("全命中后继=%s nodes=%d(想 completed/0)", s.Status, s.Usage.NodesUsed)
	}
}

// TestAmendRejects 拒绝词:前驱不存在→NotFound;死世代(已 superseded)→
// Superseded;环图→validateSpec 拒。
func TestAmendRejects(t *testing.T) {
	e, _, _ := newTestEngine(t)
	if _, err := e.Amend(AmendRequest{RunID: "wf-nope"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf(" NotFound 拒,得 %v", err)
	}
	id, err := e.Submit(specSimple("rj", Step{SiteID: "a", Agent: "w1"}))
	if err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e, id)
	r1, err := e.Amend(AmendRequest{RunID: id})
	if err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e, r1.RunID)
	if _, err := e.Amend(AmendRequest{RunID: id}); !errors.Is(err, ErrSuperseded) {
		t.Fatalf("superseded 拒,得 %v", err)
	}
	bad := specSimple("环")
	bad.Graph.Phases[0].Steps = []Step{
		{SiteID: "a", Agent: "w1", Depends: []string{"b"}},
		{SiteID: "b", Agent: "w1", Depends: []string{"a"}},
	}
	if _, err := e.Amend(AmendRequest{RunID: r1.RunID, Script: ptrSpec(bad)}); err == nil {
		t.Fatal("环图应拒")
	}
}

// TestRetuneConcurrency 三同步片+抬高放量+拒绝词(not_live/unchanged/非法)
// +与在飞节点竞态(-race 下并发安全)。
func TestRetuneConcurrency(t *testing.T) {
	e, fx, _ := newTestEngine(t)
	enteredA, enteredB := make(chan struct{}, 1), make(chan struct{}, 1)
	release := make(chan struct{})
	gate := func(ch chan struct{}) func(context.Context, NodeRequest, Escalator) NodeOutcome {
		return func(ctx context.Context, req NodeRequest, _ Escalator) NodeOutcome {
			ch <- struct{}{}
			select {
			case <-release:
				return NodeOutcome{Output: json.RawMessage(`"` + req.SiteID + `"`)}
			case <-ctx.Done():
				return NodeOutcome{Output: json.RawMessage(`"aborted"`)}
			}
		}
	}
	fx.behaviors["a"] = gate(enteredA)
	fx.behaviors["b"] = gate(enteredB)
	spec := Spec{Name: "rt", ScriptText: "yaml: rt", MaxConcurrency: 1, Graph: Graph{Phases: []Phase{
		{Name: "p1", Steps: []Step{
			{SiteID: "a", Agent: "wa", Instructions: "A"},
			{SiteID: "b", Agent: "wb", Instructions: "B"},
		}},
	}}}
	id, err := e.Submit(spec)
	if err != nil {
		t.Fatal(err)
	}
	<-enteredA
	select { // caps=1:b 未获准
	case <-enteredB:
		t.Fatal("caps=1 不应双飞")
	default:
	}
	if err := e.RetuneConcurrency(id, 1); !errors.Is(err, ErrUnchanged) {
		t.Fatalf("unchanged 拒,得 %v", err)
	}
	if err := e.RetuneConcurrency(id, 0); err == nil {
		t.Fatal("非法值应拒")
	}
	// 抬高→临界区内 pump 放量(b 入场);三同步片:caps+事件+run.json。
	if err := e.RetuneConcurrency(id, 2); err != nil {
		t.Fatal(err)
	}
	select {
	case <-enteredB:
	case <-time.After(3 * time.Second):
		t.Fatal("抬高后未放量")
	}
	rec, _ := e.jr.ReadRun(id)
	if rec.CapsMaxConcurrency != 2 {
		t.Fatalf("run.json caps=%d", rec.CapsMaxConcurrency)
	}
	evs, _ := e.ListEvents(id, EventPage{Limit: 100})
	found := false
	for _, ev := range evs {
		if ev.Type == EvRunCapsChanged && ev.Payload["previous"] == float64(1) && ev.Payload["maxConcurrency"] == float64(2) {
			found = true
		}
	}
	if !found {
		t.Fatal("run-caps-changed 事件载荷不符")
	}
	// 竞态面:结算前并发 retune(-race 钉并发安全;值任取)。
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 50; i++ {
			_ = e.RetuneConcurrency(id, 1+(i%3))
		}
	}()
	close(release)
	waitSettled(t, e, id)
	<-done
	if err := e.RetuneConcurrency(id, 3); !errors.Is(err, ErrNotLive) {
		t.Fatalf("终态 retune 应 not_live,得 %v", err)
	}
	if err := e.RetuneConcurrency("wf-nope", 2); !errors.Is(err, ErrNotLive) {
		t.Fatalf("未知 run 应 not_live,得 %v", err)
	}
}

// TestConstructionOrphanConverge 构造期孤儿收敛:非终态 run.json 在
// NewEngine 即收敛 stopped/interrupted(对位 reconcileOrphanRuns)。
func TestConstructionOrphanConverge(t *testing.T) {
	jr, err := NewFileJournal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rec := RunRecord{
		ID: "wf-orphan0002", Status: StatusRunning, ScriptText: "yaml: o",
		ScriptHash: InputHash("yaml: o"), CapsMaxConcurrency: 2,
		TimeCreated: time.Now().UTC(), TimeUpdated: time.Now().UTC(),
		Graph: Graph{Phases: []Phase{{Name: "p1", Steps: []Step{{SiteID: "a", Agent: "w1"}}}}},
	}
	if err := jr.WriteRun(rec.ID, &rec); err != nil {
		t.Fatal(err)
	}
	if _, err := NewEngine(Config{Journal: jr, Executor: &fakeExec{behaviors: map[string]func(context.Context, NodeRequest, Escalator) NodeOutcome{}}}); err != nil {
		t.Fatal(err)
	}
	got, ok := jr.ReadRun(rec.ID)
	if !ok || got.Status != StatusStopped || got.StopReason != StopInterrupted {
		t.Fatalf("构造期未收敛: %+v", got)
	}
}

// ptrSpec 便捷取址。
func ptrSpec(s Spec) *Spec { return &s }
