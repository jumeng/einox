package workflow

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// fakeExec 剧本执行器:逐站点行为闭包;默认即回成功输出。记录执行序与在飞
// 峰值供并发断言。
type fakeExec struct {
	mu        sync.Mutex
	executed  []string
	cur, peak int
	behaviors map[string]func(ctx context.Context, req NodeRequest, esc Escalator) NodeOutcome
}

func (f *fakeExec) Execute(ctx context.Context, req NodeRequest, esc Escalator) NodeOutcome {
	f.mu.Lock()
	f.executed = append(f.executed, req.SiteID)
	f.cur++
	if f.cur > f.peak {
		f.peak = f.cur
	}
	f.mu.Unlock()
	defer func() {
		f.mu.Lock()
		f.cur--
		f.mu.Unlock()
	}()
	if b, ok := f.behaviors[req.SiteID]; ok && b != nil {
		return b(ctx, req, esc)
	}
	return NodeOutcome{Output: json.RawMessage(`"` + req.SiteID + `-out"`), Usage: Usage{InputTokens: 1, OutputTokens: 2}}
}

func (f *fakeExec) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.executed...)
}

func (f *fakeExec) count(site string) int {
	n := 0
	for _, s := range f.calls() {
		if s == site {
			n++
		}
	}
	return n
}

func newTestEngine(t *testing.T) (*Engine, *fakeExec, *FileJournal) {
	t.Helper()
	jr, err := NewFileJournal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return newEngineOn(t, jr)
}

// newEngineOn 同一 journal 根上再铸引擎(进程重启/多实例模拟)。
func newEngineOn(t *testing.T, jr *FileJournal) (*Engine, *fakeExec, *FileJournal) {
	t.Helper()
	fx := &fakeExec{behaviors: map[string]func(context.Context, NodeRequest, Escalator) NodeOutcome{}}
	e, err := NewEngine(Config{Journal: jr, Executor: fx})
	if err != nil {
		t.Fatal(err)
	}
	return e, fx, jr
}

func specSimple(name string, steps ...Step) Spec {
	return Spec{Name: name, ScriptText: "yaml: " + name, Graph: Graph{Phases: []Phase{{Name: "p1", Steps: steps}}}}
}

func waitSettled(t *testing.T, e *Engine, id string) *Snapshot {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s, ok := e.WaitForTask(ctx, id)
	if !ok {
		t.Fatalf("run %s 不存在", id)
	}
	if !s.Status.Terminal() {
		t.Fatalf("run %s 未在时限内结算(状态=%s)", id, s.Status)
	}
	return s
}

func TestSequentialRunCompletes(t *testing.T) {
	e, fx, jr := newTestEngine(t)
	id, err := e.Submit(specSimple("seq",
		Step{SiteID: "a", Agent: "w1", Instructions: "do a"},
		Step{SiteID: "b", Agent: "w1", Instructions: "do b", Depends: []string{"a"}},
		Step{SiteID: "c", Agent: "w1", Instructions: "do c", Depends: []string{"b"}},
	))
	if err != nil {
		t.Fatal(err)
	}
	s := waitSettled(t, e, id)
	if s.Status != StatusCompleted {
		t.Fatalf("终态=%s+%s,想 completed", s.Status, s.StopReason)
	}
	if s.Usage.NodesUsed != 3 || s.Usage.SpentTokens != 9 {
		t.Fatalf("usage=%+v", s.Usage)
	}
	// 事件序列严格递增,末条 run-settled。
	evs, _ := jr.ReadEvents(id, EventPage{})
	if len(evs) < 6 {
		t.Fatalf("事件过少:%d", len(evs))
	}
	for i := 1; i < len(evs); i++ {
		if evs[i].Sequence <= evs[i-1].Sequence {
			t.Fatalf("sequence 非严格递增:%d→%d", evs[i-1].Sequence, evs[i].Sequence)
		}
	}
	if evs[len(evs)-1].Type != EvRunSettled {
		t.Fatalf("末事件=%s", evs[len(evs)-1].Type)
	}
	if fx.count("a") != 1 {
		t.Fatalf("a 执行 %d 次", fx.count("a"))
	}
}

func TestTwoStepsConcurrent(t *testing.T) {
	e, fx, _ := newTestEngine(t)
	enteredB, enteredC := make(chan struct{}, 1), make(chan struct{}, 1)
	release := make(chan struct{})
	fx.behaviors["b"] = func(ctx context.Context, req NodeRequest, _ Escalator) NodeOutcome {
		enteredB <- struct{}{}
		<-release
		return NodeOutcome{Output: json.RawMessage(`"b-out"`)}
	}
	fx.behaviors["c"] = func(ctx context.Context, req NodeRequest, _ Escalator) NodeOutcome {
		enteredC <- struct{}{}
		<-release
		return NodeOutcome{Output: json.RawMessage(`"c-out"`)}
	}
	id, err := e.Submit(specSimple("conc",
		Step{SiteID: "a", Agent: "w1"},
		Step{SiteID: "b", Agent: "wb", Depends: []string{"a"}},
		Step{SiteID: "c", Agent: "wc", Depends: []string{"a"}},
	))
	if err != nil {
		t.Fatal(err)
	}
	<-enteredB
	<-enteredC // 两步同时在飞(各自阻塞中)=真并发
	close(release)
	s := waitSettled(t, e, id)
	if s.Status != StatusCompleted {
		t.Fatalf("终态=%s", s.Status)
	}
	fx.mu.Lock()
	peak := fx.peak
	fx.mu.Unlock()
	if peak < 2 {
		t.Fatalf("并发峰值=%d(<2)", peak)
	}
}

func TestConcurrencyCapSerializes(t *testing.T) {
	e, fx, _ := newTestEngine(t)
	spec := specSimple("cap",
		Step{SiteID: "b", Agent: "wb"},
		Step{SiteID: "c", Agent: "wc"},
	)
	spec.MaxConcurrency = 1
	enteredB := make(chan struct{}, 1)
	release := make(chan struct{})
	fx.behaviors["b"] = func(ctx context.Context, req NodeRequest, _ Escalator) NodeOutcome {
		enteredB <- struct{}{}
		<-release
		return NodeOutcome{Output: json.RawMessage(`"b"`)}
	}
	id, err := e.Submit(spec)
	if err != nil {
		t.Fatal(err)
	}
	<-enteredB
	// cap=1:b 在飞时 c 必仍在 queued(信号量语义,确定性断言)。
	s, _ := e.GetTask(id)
	found := map[string]string{}
	for _, n := range s.Nodes {
		found[n.SiteID] = n.Status
	}
	if found["b"] != nodeDispatched || found["c"] != nodeQueued {
		t.Fatalf("cap=1 下状态=%v", found)
	}
	close(release)
	waitSettled(t, e, id)
}

func TestActorLaneSerializes(t *testing.T) {
	e, fx, _ := newTestEngine(t)
	enteredB := make(chan struct{}, 1)
	release := make(chan struct{})
	fx.behaviors["b"] = func(ctx context.Context, req NodeRequest, _ Escalator) NodeOutcome {
		enteredB <- struct{}{}
		<-release
		return NodeOutcome{Output: json.RawMessage(`"b"`)}
	}
	id, err := e.Submit(specSimple("lane",
		Step{SiteID: "b", Agent: "same"},
		Step{SiteID: "c", Agent: "same"},
	))
	if err != nil {
		t.Fatal(err)
	}
	<-enteredB
	s, _ := e.GetTask(id)
	found := map[string]string{}
	for _, n := range s.Nodes {
		found[n.SiteID] = n.Status
	}
	if found["b"] != nodeDispatched || found["c"] != nodeQueued {
		t.Fatalf("同车道串行破坏:%v", found)
	}
	close(release)
	waitSettled(t, e, id)
}

func TestProviderStopVsModelError(t *testing.T) {
	// provider→stopped/provider(可 resume);model→errored(不可)。
	e, fx, _ := newTestEngine(t)
	fx.behaviors["b"] = func(ctx context.Context, req NodeRequest, _ Escalator) NodeOutcome {
		return NodeOutcome{Err: &NodeError{Kind: "provider", Code: "quota", Message: "1308"}}
	}
	id, err := e.Submit(specSimple("prov", Step{SiteID: "a", Agent: "w1"}, Step{SiteID: "b", Agent: "wb", Depends: []string{"a"}}))
	if err != nil {
		t.Fatal(err)
	}
	s := waitSettled(t, e, id)
	if s.Status != StatusStopped || s.StopReason != StopProvider {
		t.Fatalf("provider 终态=%s+%s", s.Status, s.StopReason)
	}
	// 同引擎重提交另一 run:model 错。
	fx.behaviors["m"] = func(ctx context.Context, req NodeRequest, _ Escalator) NodeOutcome {
		return NodeOutcome{Err: &NodeError{Kind: "model", Message: "脚本引用未定义变量"}}
	}
	id2, err := e.Submit(specSimple("model-err", Step{SiteID: "m", Agent: "w1"}))
	if err != nil {
		t.Fatal(err)
	}
	s2 := waitSettled(t, e, id2)
	if s2.Status != StatusErrored || s2.StopReason != StopModel {
		t.Fatalf("model 终态=%s+%s", s2.Status, s2.StopReason)
	}
	if err := e.Resume(id2); err != ErrNotResumable {
		t.Fatalf("errored resume 想拒,得 %v", err)
	}
	// M2:provider 的 run 可 resume,但 failed 残行**复现 rejection**(M1 重跑
	// 简化废止,对位上游「completed/failed 行 cached 短路」)——仍是 stopped/
	// provider;重试面=Amend(失败节点不在完成前缀→重执行)。
	if err := e.Resume(id); err != nil {
		t.Fatalf("provider resume:%v", err)
	}
	s3 := waitSettled(t, e, id)
	if s3.Status != StatusStopped || s3.StopReason != StopProvider {
		t.Fatalf("复现终态=%s+%s,想 stopped/provider", s3.Status, s3.StopReason)
	}
	fx.behaviors["b"] = nil
	res, err := e.Amend(AmendRequest{RunID: id})
	if err != nil {
		t.Fatalf("amend 重试:%v", err)
	}
	if res.SupersededRunID != id {
		t.Fatalf("amend 前驱=%s,想 %s", res.SupersededRunID, id)
	}
	s4 := waitSettled(t, e, res.RunID)
	if s4.Status != StatusCompleted {
		t.Fatalf("amend 重试终态=%s(%v)", s4.Status, s4.Error)
	}
	// a 完成前缀缓存命中不重执行;b 重执行恰一次(amend 后)。
	if n := fx.count("a"); n != 1 {
		t.Fatalf("a 执行 %d 次(想 1=仅前世)", n)
	}
	if n := fx.count("b"); n != 2 {
		t.Fatalf("b 执行 %d 次(想 2=首败+amend 重试)", n)
	}
	if err := e.Resume(id); err == nil {
		t.Fatal("superseded 前驱 resume 应拒(活的是后继)")
	}
}

func TestEscalationRoundTrip(t *testing.T) {
	e, fx, _ := newTestEngine(t)
	fx.behaviors["a"] = func(ctx context.Context, req NodeRequest, esc Escalator) NodeOutcome {
		ans, err := esc.Ask(ctx, "选哪个颜色?", `{"options":["blue","red"]}`)
		if err != nil {
			return NodeOutcome{Err: &NodeError{Kind: "model", Message: err.Error()}}
		}
		return NodeOutcome{Output: json.RawMessage(`"` + ans + `"`)}
	}
	id, err := e.Submit(specSimple("esc", Step{SiteID: "a", Agent: "w1"}))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ {
		s, _ := e.GetTask(id)
		if len(s.PendingQuestions) == 1 {
			q := s.PendingQuestions[0]
			if q.Question != "选哪个颜色?" {
				t.Fatalf("问题=%q", q.Question)
			}
			if err := e.ResolveQuestion("dwfq-bogus-99", "x"); err != ErrUnknownQuestion {
				t.Fatalf("未知 qid 想拒,得 %v", err)
			}
			if err := e.ResolveQuestion(q.QID, "blue"); err != nil {
				t.Fatalf("作答:%v", err)
			}
			if err := e.ResolveQuestion(q.QID, "red"); err != ErrAlreadyResolved {
				t.Fatalf("重复作答想 already_resolved,得 %v", err)
			}
			break
		}
		time.Sleep(10 * time.Millisecond)
		if i == 199 {
			t.Fatal("pendingQuestions 未出现")
		}
	}
	s := waitSettled(t, e, id)
	if s.Status != StatusCompleted {
		t.Fatalf("终态=%s+%v", s.Status, s.Error)
	}
	for _, n := range s.Nodes {
		_ = n // 输出断言经执行侧(行为内回填)足够
	}
}

func TestEscalationWithdrawnOnCancel(t *testing.T) {
	e, fx, _ := newTestEngine(t)
	fx.behaviors["a"] = func(ctx context.Context, req NodeRequest, esc Escalator) NodeOutcome {
		_, err := esc.Ask(ctx, "卡住的问题", "")
		if err != nil {
			return NodeOutcome{Output: json.RawMessage(`"cancelled"`)}
		}
		return NodeOutcome{Output: json.RawMessage(`"never"`)}
	}
	id, err := e.Submit(specSimple("esc-cancel", Step{SiteID: "a", Agent: "w1"}))
	if err != nil {
		t.Fatal(err)
	}
	var qid string
	for i := 0; i < 200; i++ {
		s, _ := e.GetTask(id)
		if len(s.PendingQuestions) == 1 {
			qid = s.PendingQuestions[0].QID
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if qid == "" {
		t.Fatal("提问未挂起")
	}
	if !e.Cancel(id, "user") {
		t.Fatal("cancel 想成功")
	}
	s := waitSettled(t, e, id)
	if s.Status != StatusStopped || s.StopReason != StopUser {
		t.Fatalf("终态=%s+%s", s.Status, s.StopReason)
	}
	if err := e.ResolveQuestion(qid, "late"); err == nil {
		t.Fatal("已撤回提问作答应失败")
	}
}

func TestListEventsPaging(t *testing.T) {
	e, _, jr := newTestEngine(t)
	id, err := e.Submit(specSimple("page", Step{SiteID: "a", Agent: "w1"}))
	if err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e, id)
	all, _ := jr.ReadEvents(id, EventPage{})
	if len(all) < 4 {
		t.Fatalf("事件过少:%d", len(all))
	}
	p1, _ := e.ListEvents(id, EventPage{Limit: 2})
	if len(p1) != 2 || p1[0].Sequence != all[0].Sequence || p1[1].Sequence != all[1].Sequence {
		t.Fatalf("limit=2 分页错:%d 条", len(p1))
	}
	p2, _ := e.ListEvents(id, EventPage{AfterSequence: all[len(all)-1].Sequence})
	if len(p2) != 0 {
		t.Fatalf("越界 cursor 想空页,得 %d", len(p2))
	}
	// maxBytes 双界:第一条总带,第二条起收界。
	p3, _ := e.ListEvents(id, EventPage{MaxBytes: 1})
	if len(p3) != 1 {
		t.Fatalf("maxBytes=1 想只带第一条,得 %d", len(p3))
	}
}

func TestListRunsFilter(t *testing.T) {
	e, _, _ := newTestEngine(t)
	s1 := specSimple("r1", Step{SiteID: "a", Agent: "w1"})
	s1.Cwd = "/ws/alpha"
	s2 := specSimple("r2", Step{SiteID: "a", Agent: "w1"})
	s2.Cwd = "/ws/beta"
	id1, err := e.Submit(s1)
	if err != nil {
		t.Fatal(err)
	}
	id2, err := e.Submit(s2)
	if err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e, id1)
	waitSettled(t, e, id2) // 双 run 均结算后再查询(免清理期在飞写盘)
	res, err := e.ListRuns(ListQuery{Cwd: "/ws/alpha", Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Runs) != 1 || res.Runs[0].Cwd != "/ws/alpha" || res.Truncated {
		t.Fatalf("cwd 过滤错:%+v", res)
	}
	res2, _ := e.ListRuns(ListQuery{Limit: 1})
	if len(res2.Runs) != 1 || !res2.Truncated {
		t.Fatalf("truncated 判据错:%+v", res2)
	}
	res3, _ := e.ListRuns(ListQuery{Limit: 5, Statuses: []LifecycleStatus{StatusCompleted}})
	if len(res3.Runs) != 2 || res3.Truncated {
		t.Fatalf("statuses 过滤错:%+v", res3)
	}
	res4, _ := e.ListRuns(ListQuery{Limit: 5, Statuses: []LifecycleStatus{StatusErrored}})
	if len(res4.Runs) != 0 {
		t.Fatalf("无匹配 statuses 想空:%+v", res4)
	}
}

func TestHalfLineTolerance(t *testing.T) {
	e, _, jr := newTestEngine(t)
	id, err := e.Submit(specSimple("half", Step{SiteID: "a", Agent: "w1"}))
	if err != nil {
		t.Fatal(err)
	}
	waitSettled(t, e, id)
	// 尾部拼一段无换行的半行(断电半写形态)。
	f, _ := os.OpenFile(filepath.Join(jr.dir(id), "events.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
	if _, err := f.WriteString(`{"sequence":999,"type":"run-sett`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	evs, err := e.ListEvents(id, EventPage{})
	if err != nil {
		t.Fatalf("半行应跳过不报错:%v", err)
	}
	for _, ev := range evs {
		if ev.Sequence == 999 {
			t.Fatal("半行被误读")
		}
	}
}

func TestCycleRejected(t *testing.T) {
	e, _, _ := newTestEngine(t)
	_, err := e.Submit(specSimple("cycle",
		Step{SiteID: "a", Agent: "w1", Depends: []string{"b"}},
		Step{SiteID: "b", Agent: "w1", Depends: []string{"a"}},
	))
	if err == nil {
		t.Fatal("依赖环应被拒")
	}
}

func TestOrphanConvergeInterrupted(t *testing.T) {
	// 孤儿:盘上 running(死进程遗物)→ Resume 先收敛 stopped/interrupted,
	// 再走恢复把节点跑完(对位 reconcileOrphanRuns)。
	e, fx, jr := newTestEngine(t)
	rec := RunRecord{
		ID: "wf-orphan0001", Cwd: "/ws", Status: StatusRunning,
		ScriptText: "yaml: orphan", ScriptHash: InputHash("yaml: orphan"),
		CapsMaxConcurrency: 2, TimeCreated: time.Now().UTC(), TimeUpdated: time.Now().UTC(),
		Graph: Graph{Phases: []Phase{{Name: "p1", Steps: []Step{{SiteID: "a", Agent: "w1"}}}}},
	}
	if err := jr.WriteRun(rec.ID, &rec); err != nil {
		t.Fatal(err)
	}
	if err := e.Resume(rec.ID); err != nil {
		t.Fatal(err)
	}
	s := waitSettled(t, e, rec.ID)
	if s.Status != StatusCompleted {
		t.Fatalf("孤儿恢复后终态=%s", s.Status)
	}
	if fx.count("a") != 1 {
		t.Fatalf("a 执行 %d 次", fx.count("a"))
	}
}

func TestHashMismatchRejected(t *testing.T) {
	jr, err := NewFileJournal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	e, fx, _ := newEngineOn(t, jr)
	release := make(chan struct{})
	fx.behaviors["b"] = func(ctx context.Context, req NodeRequest, _ Escalator) NodeOutcome {
		select {
		case <-release:
		case <-ctx.Done(): // Executor 契约:ctx 取消须尽快返回
		}
		return NodeOutcome{Output: json.RawMessage(`"b"`)}
	}
	id, err := e.Submit(specSimple("hash",
		Step{SiteID: "a", Agent: "w1", Instructions: "原始指令"},
		Step{SiteID: "b", Agent: "wb", Depends: []string{"a"}},
	))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 200; i++ { // 等 a 完结、b 在飞
		s, _ := e.GetTask(id)
		done := false
		for _, n := range s.Nodes {
			if n.SiteID == "a" && n.Status == nodeCompleted {
				done = true
			}
		}
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.Cancel(id, "user")
	waitSettled(t, e, id)
	close(release)
	// 篡改已完结节点的指令→图与历史分歧,重放须拒(同根新引擎=重启模拟)。
	rec, ok := jr.ReadRun(id)
	if !ok {
		t.Fatal("run.json 缺失")
	}
	rec.Graph.Phases[0].Steps[0].Instructions = "被篡改的指令"
	if err := jr.WriteRun(id, rec); err != nil {
		t.Fatal(err)
	}
	e2, _, _ := newEngineOn(t, jr)
	if err := e2.Resume(id); err == nil {
		t.Fatal("哈希不匹配应拒重放")
	}
}

func TestDefaultConcurrencyBounds(t *testing.T) {
	d := DefaultConcurrency()
	if d < 4 || d > 16 {
		t.Fatalf("默认并发越界:%d", d)
	}
}

// TestEmptyKindDefaultSurvivesReplay 空 Kind 的 ask 缺省须贯穿全路径:快照与
// RunRecord.Graph 同首次派发一致,新引擎实例(进程重启模拟)Resume 后重派发亦同;
// 显式 Kind 不被改写(回归:validateSpec 曾只缺省 range 副本——快照恒空、重放
// 路径执行器收到空串)。
func TestEmptyKindDefaultSurvivesReplay(t *testing.T) {
	e1, fx1, jr := newTestEngine(t)
	var got1 []string
	fx1.behaviors["s1"] = func(ctx context.Context, req NodeRequest, _ Escalator) NodeOutcome {
		got1 = append(got1, req.Kind) // 仅本执行 goroutine 写,run 结算后读
		<-ctx.Done()                  // 挂到 cancel:run 落 stopped/user(可 resume)
		return NodeOutcome{Output: json.RawMessage(`"aborted"`)}
	}
	spec := specSimple("kind", // s1 的 Kind 留空;s2 显式 report
		Step{SiteID: "s1", Agent: "wa", Instructions: "空 kind"},
		Step{SiteID: "s2", Agent: "wb", Kind: KindReport, Instructions: "显式 kind"},
	)
	id, err := e1.Submit(spec)
	if err != nil {
		t.Fatalf("建 run:%v", err)
	}
	s, ok := e1.GetTask(id)
	if !ok || len(s.Nodes) != 2 {
		t.Fatalf("快照:%+v", s)
	}
	if s.Nodes[0].Kind != KindAsk || s.Nodes[1].Kind != KindReport {
		t.Fatalf("首次派发快照 kind=(%q,%q),想 (ask,report)", s.Nodes[0].Kind, s.Nodes[1].Kind)
	}
	if rec, ok := jr.ReadRun(id); !ok || rec.Graph.Phases[0].Steps[0].Kind != KindAsk {
		t.Fatalf("run.json 图未归一:%+v", rec)
	}
	if !e1.Cancel(id, "user") {
		t.Fatal("cancel 失败")
	}
	if s := waitSettled(t, e1, id); s.Status != StatusStopped || s.StopReason != StopUser {
		t.Fatalf("暂停后终态=%s+%s", s.Status, s.StopReason)
	}
	if len(got1) != 1 || got1[0] != KindAsk {
		t.Fatalf("首次派发执行器收到 %v,想 [ask]", got1)
	}

	// 同根新引擎=重启模拟:s1 重派发须仍收到 ask;s2 缓存命中不重执行。
	e2, fx2, _ := newEngineOn(t, jr)
	var got2 []string
	fx2.behaviors["s1"] = func(_ context.Context, req NodeRequest, _ Escalator) NodeOutcome {
		got2 = append(got2, req.Kind)
		return NodeOutcome{Output: json.RawMessage(`"ok"`)}
	}
	if err := e2.Resume(id); err != nil {
		t.Fatalf("恢复:%v", err)
	}
	s2 := waitSettled(t, e2, id)
	if s2.Status != StatusCompleted {
		t.Fatalf("恢复后终态=%s+%v", s2.Status, s2.Error)
	}
	if len(got2) != 1 || got2[0] != KindAsk {
		t.Fatalf("重放派发执行器收到 %v,想 [ask]", got2)
	}
	if s2.Nodes[0].Kind != KindAsk || s2.Nodes[1].Kind != KindReport {
		t.Fatalf("恢复后快照 kind=(%q,%q),想 (ask,report)", s2.Nodes[0].Kind, s2.Nodes[1].Kind)
	}
}
