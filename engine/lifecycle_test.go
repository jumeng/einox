package engine

// 生命周期钩子回归（设计件 findings/2026-12-07-lifecycle-hooks-design.md）：
// nil 零变化、SessionStart（startup / resume / compact + 去重）、
// UserPromptSubmit（附加上下文 / 阻断零模型调用 / 系统轮不触发）、
// PermissionRequest（只观察）、TurnEnd 四因与载荷、Stop 续行链（上限 3 /
// 人类输入清零 / 先于 goal 续行 / 非人类轮权威）、子代理不触发、panic 兜底，
// 以及 A11 三件在 Stop 续行轮上的镜像重证。

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/hitl"
	"github.com/jumeng/einox/internal/tstore"
	"github.com/jumeng/einox/llm"
	"github.com/jumeng/einox/session"
	"github.com/jumeng/einox/tools"
	"github.com/jumeng/einox/tools/askuser"
)

// lcLog 并发安全的字符串记录器（钩子在执行体 goroutine 内写、测试 goroutine
// 读——裸切片在 -race 门下必红）。
type lcLog struct {
	mu sync.Mutex
	v  []string
}

func (l *lcLog) add(s string) {
	l.mu.Lock()
	l.v = append(l.v, s)
	l.mu.Unlock()
}

func (l *lcLog) join() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.v, ",")
}

func (l *lcLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.v)
}

// lcPrefs 测试会话的模型偏好：effort 显式取 high。标题面固定用 low，且
// Reattach 会把空 effort 归一成 low——不显式区分则重开的会话主模型会被
// 工厂分派到标题桩。
var lcPrefs = contract.UserPrefs{Model: "p/m", Effort: "high"}

// lcFactory 标题面（effort=low）走独立桩——不污染被测模型的输入记录，也
// 不消费其剧本。
func lcFactory(main model.BaseModel[*schema.Message], titleCalls *atomic.Int32) llm.ModelFactory {
	return func(_ context.Context, _ llm.ProviderSpec, _ llm.ModelSpec, effort string) (model.BaseModel[*schema.Message], error) {
		if effort == "low" {
			if titleCalls != nil {
				titleCalls.Add(1)
			}
			return &scriptedModel{}, nil
		}
		return main, nil
	}
}

// newLifecycleManager 装配生命周期钩子的测试引擎（主模型 f；mut 改写钩子等）。
func newLifecycleManager(t *testing.T, f model.BaseModel[*schema.Message], mut func(*Options)) *Manager {
	t.Helper()
	return newTestManager(t, func(o *Options) {
		o.NewModel = lcFactory(f, nil)
		if mut != nil {
			mut(o)
		}
	})
}

// lcRun 同步起一轮人类输入轮（回 running 态对齐 BeginRun 语义；join 标题）。
func lcRun(t *testing.T, m *Manager, s *session.Session, text string) {
	t.Helper()
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, text, nil, func(session.Event) {})
	waitTitleFlight(t, s)
}

// waitEnded 等会话离开 running / 挂起态——弱锚：终态在收尾钩子与 EndRun
// 之前就可观测，**不能**当作「执行体已退出」（读钩子记录 / 清理 TempDir 须
// 用 waitRunDone）。
func waitEnded(t *testing.T, s *session.Session) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if st := s.StateOf(); st != session.StateRunning && st != session.StatePendingApproval {
			waitTitleFlight(t, s)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("会话 5s 未收口（state=%s）", s.StateOf())
}

// waitInputsStable 等模型输入记录达 want 且 200ms 无增量（续行链静默锚）。
func waitInputsStable(t *testing.T, f *goalCallModel, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(f.inputsOf()) >= want {
			time.Sleep(200 * time.Millisecond)
			if len(f.inputsOf()) == want {
				return
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("模型输入未静默于 %d 次（当前 %d）", want, len(f.inputsOf()))
}

// countContent 消息序列里内容恰为 want 的条数。
func countContent(msgs []*schema.Message, want string) int {
	n := 0
	for _, m := range msgs {
		if m != nil && m.Content == want {
			n++
		}
	}
	return n
}

// lastUserOf 末条 user 消息内容（无 = 空串）。
func lastUserOf(msgs []*schema.Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == schema.User {
			return msgs[i].Content
		}
	}
	return ""
}

// TestLifecycleNilZeroChange 钩子未配 / 全 nil 回调：模型输入逐条同形、历史
// 等长、事件序列相同（四个触点零调用零副作用）。
func TestLifecycleNilZeroChange(t *testing.T) {
	shape := func(msgs []*schema.Message) string {
		roles := make([]string, len(msgs))
		for i, m := range msgs {
			roles[i] = string(m.Role)
		}
		return strings.Join(roles, " ")
	}
	run := func(hooks *LifecycleHooksConfig) (shapes []string, histLen int, events string) {
		f := &goalCallModel{}
		m := newLifecycleManager(t, f, func(o *Options) { o.LifecycleHooks = hooks })
		s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
		var names []string
		for _, text := range []string{"第一问", "第二问"} {
			s.SetState(session.StateRunning)
			m.Run(context.Background(), s, text, nil, func(ev session.Event) { names = append(names, ev.Event) })
			waitTitleFlight(t, s)
		}
		for _, in := range f.inputsOf() {
			shapes = append(shapes, shape(in))
		}
		return shapes, s.HistoryLen(), strings.Join(names, ",")
	}
	wantShapes, wantLen, wantEvents := run(nil)
	gotShapes, gotLen, gotEvents := run(&LifecycleHooksConfig{})
	if fmt.Sprint(wantShapes) != fmt.Sprint(gotShapes) || wantLen != gotLen || wantEvents != gotEvents {
		t.Fatalf("全 nil 回调应零变化：\n want %v len=%d %s\n got  %v len=%d %s",
			wantShapes, wantLen, wantEvents, gotShapes, gotLen, gotEvents)
	}
	if len(wantShapes) == 0 || wantLen == 0 {
		t.Fatalf("夹具自检失败：基线应有两轮模型输入与非空历史：%v %d", wantShapes, wantLen)
	}
}

// TestLifecycleSessionStartStartup 首个 Run 触发一次 startup：上下文落在本轮
// 用户消息之前（带事件标记）、入史但不发事件；次轮不重触发且仍随历史可见。
func TestLifecycleSessionStartStartup(t *testing.T) {
	f := &goalCallModel{}
	sources := &lcLog{}
	m := newLifecycleManager(t, f, func(o *Options) {
		o.LifecycleHooks = &LifecycleHooksConfig{
			OnSessionStart: func(_ context.Context, ev SessionStartEvent) SessionStartResult {
				sources.add(ev.Source)
				if ev.Sess.SID == "" {
					t.Error("SessionStart 事件应带会话概要")
				}
				return SessionStartResult{Context: "CTX-START"}
			},
		}
	})
	s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
	var names []string
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "第一问", nil, func(ev session.Event) { names = append(names, ev.Event) })
	waitTitleFlight(t, s)

	ins := f.inputsOf()
	if len(ins) != 1 {
		t.Fatalf("首轮应恰一次模型调用：%d", len(ins))
	}
	in := ins[0]
	n := len(in)
	if n < 2 || in[n-2].Content != "CTX-START" || in[n-1].Content != "第一问" {
		t.Fatalf("上下文应紧邻本轮用户消息之前：末两条 = %q / %q", in[n-2].Content, in[n-1].Content)
	}
	if in[n-2].Extra[hookCtxExtra] != hookEventSessionStart {
		t.Fatalf("上下文消息应带事件标记：%v", in[n-2].Extra)
	}
	if sources.join() != SessionStartStartup {
		t.Fatalf("来源应恰一次 startup：%q", sources.join())
	}
	if countContent(s.CloneHistory(), "CTX-START") != 1 {
		t.Fatalf("上下文应入史一条：%d", countContent(s.CloneHistory(), "CTX-START"))
	}
	if countEventText(s.SnapshotEvents(), "CTX-START") != 0 {
		t.Fatalf("上下文只进模型投影面，不应发事件：%v", names)
	}

	lcRun(t, m, s, "第二问")
	if sources.join() != SessionStartStartup {
		t.Fatalf("次轮不应重触发 SessionStart：%q", sources.join())
	}
	if got := countContent(lastInput(f), "CTX-START"); got != 1 {
		t.Fatalf("次轮输入应随历史重放恰见一份上下文：%d", got)
	}
}

// countEventText 事件流里 text 字段含 want 的条数（user_message 的回执面）。
func countEventText(evs []session.Event, want string) int {
	n := 0
	for _, ev := range evs {
		if um, ok := session.EventAs[contract.UserMsg](ev); ok && strings.Contains(um.Text, want) {
			n++
		}
	}
	return n
}

// TestLifecycleSessionStartResumeAndDedup 进程重启（同 store 新 Registry 重建
// 会话对象）→ 首个 Run 报 resume；上下文与历史里最近一份逐字相同 → 不重复
// 追加；不同 → 追加。
func TestLifecycleSessionStartResumeAndDedup(t *testing.T) {
	st := tstore.New(t.TempDir())
	f := &goalCallModel{}
	sources := &lcLog{}
	ctxText := "SAME"
	build := func() *Manager {
		return newTestManagerOn(t, st, func(o *Options) {
			o.NewModel = lcFactory(f, nil)
			o.LifecycleHooks = &LifecycleHooksConfig{
				OnSessionStart: func(_ context.Context, ev SessionStartEvent) SessionStartResult {
					sources.add(ev.Source)
					return SessionStartResult{Context: ctxText}
				},
			}
		})
	}
	m1 := build()
	s1 := m1.Registry().Create("张三", "任务", "manual", lcPrefs)
	lcRun(t, m1, s1, "第一问")
	sid := s1.SID

	m2 := build()
	s2 := m2.Registry().Reattach("张三", sid)
	if s2 == nil {
		t.Fatal("重开应能从盘面重建会话")
	}
	lcRun(t, m2, s2, "第二问") // 输出不变：去重
	if sources.join() != "startup,resume" {
		t.Fatalf("重开后应报 resume：%q", sources.join())
	}
	if got := countContent(s2.CloneHistory(), "SAME"); got != 1 {
		t.Fatalf("逐字相同的上下文不应重复累积：%d", got)
	}

	ctxText = "OTHER"
	m3 := build()
	s3 := m3.Registry().Reattach("张三", sid)
	if s3 == nil {
		t.Fatal("再次重开应能重建会话")
	}
	lcRun(t, m3, s3, "第三问")
	hist := s3.CloneHistory()
	if countContent(hist, "SAME") != 1 || countContent(hist, "OTHER") != 1 {
		t.Fatalf("不同的上下文应追加：SAME=%d OTHER=%d", countContent(hist, "SAME"), countContent(hist, "OTHER"))
	}
	if lastInput(f)[len(lastInput(f))-2].Content != "OTHER" {
		t.Fatalf("新上下文应落在本轮用户消息之前：%q", lastInput(f)[len(lastInput(f))-2].Content)
	}
}

// TestLifecycleSessionStartCompact 压缩之后触发 compact：上下文进压缩后的
// 模型输入（本次调用即可见）并入史；T8 水位在入史之前取定——下一轮重放仍
// 可见、不再触发。摘要成功与清窗兜底两条压缩路径都覆盖。
func TestLifecycleSessionStartCompact(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fail     bool
		againSrc string
	}{
		{name: "摘要成功", fail: false, againSrc: "resume,compact"},
		{name: "清窗兜底", fail: true, againSrc: "resume,compact,compact"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &goalCallModel{}
			var summary model.BaseModel[*schema.Message] = &recGenModel{reply: "摘要文本"}
			if tc.fail {
				summary = &genFailModel{inner: &scriptedModel{}}
			}
			n := 0
			sources := &lcLog{}
			m, _ := newReductionManager(t, 20000, nil, func(_ context.Context, _ llm.ProviderSpec, _ llm.ModelSpec, effort string) (model.BaseModel[*schema.Message], error) {
				if effort == "low" {
					return &scriptedModel{}, nil
				}
				n++
				if n == 2 { // 构造序：主模型(1) → 摘要模型(2)
					return summary, nil
				}
				return f, nil
			}, func(o *Options) {
				o.LifecycleHooks = &LifecycleHooksConfig{
					OnSessionStart: func(_ context.Context, ev SessionStartEvent) SessionStartResult {
						sources.add(ev.Source)
						if ev.Source != SessionStartCompact {
							return SessionStartResult{} // 只测压缩路径：Run 入口的 resume 不注入
						}
						return SessionStartResult{Context: "CTX-COMPACT"}
					},
				}
			})
			s := m.Registry().Create("张三", "压缩", "plan", lcPrefs)
			s.AppendHistory(sumHist(6, 15000)...)
			s.SetState(session.StateRunning)
			m.Run(context.Background(), s, "最新指示", nil, func(session.Event) {})
			waitTitleFlight(t, s)

			if got := sources.join(); got != "resume,compact" {
				t.Fatalf("预置历史的首轮应报 resume、压缩后报 compact：%q", got)
			}
			in := lastInput(f)
			if lastUserOf(in) != "CTX-COMPACT" || lastInput(f)[len(in)-1].Content != "CTX-COMPACT" {
				t.Fatalf("压缩后的模型调用末条应是钩子上下文：%q", lastInput(f)[len(in)-1].Content)
			}
			if !tc.fail {
				var all strings.Builder
				for _, msg := range in {
					all.WriteString(msgTextOf(msg))
				}
				if !strings.Contains(all.String(), "摘要文本") {
					t.Fatalf("压缩后输入应含摘要")
				}
			}
			if got := countContent(s.CloneHistory(), "CTX-COMPACT"); got != 1 {
				t.Fatalf("压缩后上下文应入史一条：%d", got)
			}
			if countContent(in, "CTX-COMPACT") != 1 {
				t.Fatalf("压缩后的模型调用应恰见一份钩子上下文：%d", countContent(in, "CTX-COMPACT"))
			}

			// 下一轮：摘要固化（T8）→ 不再压缩、不再触发；上下文在水位之后仍可见
			s.SetState(session.StateRunning)
			m.Run(context.Background(), s, "继续", nil, func(session.Event) {})
			waitTitleFlight(t, s)
			if got := sources.join(); got != tc.againSrc {
				t.Fatalf("次轮来源序列 = %q, want %q", got, tc.againSrc)
			}
			// 模型恒只見一份；历史里摘要固化路径 1 条、清窗兜底再压缩一次 2 条
			wantHist := 1
			if tc.fail {
				wantHist = 2
			}
			if got := countContent(s.CloneHistory(), "CTX-COMPACT"); got != wantHist {
				t.Fatalf("次轮后历史条数 = %d, want %d", got, wantHist)
			}
			if got := countContent(lastInput(f), "CTX-COMPACT"); got != 1 {
				t.Fatalf("次轮模型输入应恰见一份钩子上下文：%d", got)
			}
		})
	}
}

// TestLifecycleUserPromptSubmitContext 人类输入轮触发、附加上下文落在本轮
// 用户消息之后；系统注入轮（后台通知）不触发。
func TestLifecycleUserPromptSubmitContext(t *testing.T) {
	f := &goalCallModel{}
	prompts := &lcLog{}
	m := newLifecycleManager(t, f, func(o *Options) {
		o.LifecycleHooks = &LifecycleHooksConfig{
			OnUserPromptSubmit: func(_ context.Context, ev UserPromptSubmitEvent) UserPromptSubmitResult {
				prompts.add(ev.Prompt)
				return UserPromptSubmitResult{AdditionalContext: "CTX-PROMPT"}
			},
		}
	})
	s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
	lcRun(t, m, s, "第一问")
	in := lastInput(f)
	n := len(in)
	if n < 2 || in[n-2].Content != "第一问" || in[n-1].Content != "CTX-PROMPT" {
		t.Fatalf("附加上下文应紧跟本轮用户消息：末两条 = %q / %q", in[n-2].Content, in[n-1].Content)
	}
	if in[n-1].Extra[hookCtxExtra] != hookEventUserPromptSubmit {
		t.Fatalf("附加上下文应带事件标记：%v", in[n-1].Extra)
	}
	if countContent(s.CloneHistory(), "CTX-PROMPT") != 1 {
		t.Fatalf("附加上下文应随本轮用户消息入史：%d", countContent(s.CloneHistory(), "CTX-PROMPT"))
	}

	// 系统注入轮：后台通知自续（Kind=notify）——不经 UserPromptSubmit
	if began, _ := s.ContinueOrNotifyKind("后台任务已完成", true, "notify"); !began {
		t.Fatal("自续轮应起跑")
	}
	go m.Run(context.Background(), s, "", nil, noopEmit)
	waitRunDone(t, s)
	if prompts.join() != "第一问" {
		t.Fatalf("系统注入轮不应触发 UserPromptSubmit：%q", prompts.join())
	}
	if last := lastUserOf(lastInput(f)); last != "后台任务已完成" {
		t.Fatalf("通知轮末条 user 应是通知本体（无附加上下文）：%q", last)
	}
}

// TestLifecycleUserPromptSubmitPrevent 阻断：本轮零模型调用（含标题生成）、
// 理由走 text_delta、历史 = 用户消息 + 系统注记、状态 ended；空理由取缺省
// 文案；回调 panic 按 fail-closed 阻断。放行后的下一轮标题照常生成（首轮
// 标记未被阻断轮消费）。
func TestLifecycleUserPromptSubmitPrevent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		res    UserPromptSubmitResult
		panic_ bool
		want   string
	}{
		{name: "带理由", res: UserPromptSubmitResult{Prevent: true, Reason: "这个问题不许问"}, want: "这个问题不许问"},
		{name: "空理由", res: UserPromptSubmitResult{Prevent: true}, want: promptBlockedDefault},
		{name: "panic", panic_: true, want: "UserPromptSubmit 钩子 panic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &goalCallModel{}
			var titleCalls atomic.Int32
			m := newTestManager(t, func(o *Options) {
				o.NewModel = lcFactory(f, &titleCalls)
				o.LifecycleHooks = &LifecycleHooksConfig{
					OnUserPromptSubmit: func(context.Context, UserPromptSubmitEvent) UserPromptSubmitResult {
						if tc.panic_ {
							panic("钩子坏了")
						}
						return tc.res
					},
				}
			})
			s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
			s.SetState(session.StateRunning)
			var texts []string
			var names []string
			m.Run(context.Background(), s, "敏感问题", nil, func(ev session.Event) {
				names = append(names, ev.Event)
				if ev.Event == contract.EvTextDelta {
					if d, ok := session.EventAs[contract.Delta](ev); ok {
						texts = append(texts, d.Delta)
					}
				}
			})
			if len(f.inputsOf()) != 0 {
				t.Fatalf("阻断轮不得发起模型请求：%d 次", len(f.inputsOf()))
			}
			if titleCalls.Load() != 0 {
				t.Fatalf("阻断轮不得生成标题（那是一次模型调用）：%d", titleCalls.Load())
			}
			if got := strings.Join(texts, ""); got != tc.want && !strings.Contains(got, tc.want) {
				t.Fatalf("阻断理由应作为本轮回复发出：got %q want %q", got, tc.want)
			}
			if st := s.StateOf(); st != session.StateEnded {
				t.Fatalf("阻断轮应自然收束：state=%s", st)
			}
			hist := s.CloneHistory()
			if len(hist) != 2 || hist[0].Content != "敏感问题" {
				t.Fatalf("历史应 = 用户消息 + 系统注记：%+v", hist)
			}
			if hist[1].Role != schema.User || !strings.Contains(hist[1].Content, "已被 UserPromptSubmit 钩子阻断") ||
				!strings.Contains(hist[1].Content, tc.want) {
				t.Fatalf("注记应为 user 角色且含理由：%s", hist[1].Content)
			}
			if !contains(names, contract.EvSessionEnd) {
				t.Fatalf("阻断轮应发 session_end：%v", names)
			}
		})
	}
}

// TestLifecycleUserPromptSubmitBlockedTitleDefers 阻断轮之后的首个放行轮
// 仍生成标题（阻断轮用 user 注记而非 assistant 消息——首轮标记未被消费）。
func TestLifecycleUserPromptSubmitBlockedTitleDefers(t *testing.T) {
	f := &goalCallModel{}
	var titleCalls atomic.Int32
	block := true
	m := newTestManager(t, func(o *Options) {
		o.NewModel = lcFactory(f, &titleCalls)
		o.LifecycleHooks = &LifecycleHooksConfig{
			OnUserPromptSubmit: func(context.Context, UserPromptSubmitEvent) UserPromptSubmitResult {
				return UserPromptSubmitResult{Prevent: block}
			},
		}
	})
	s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
	lcRun(t, m, s, "被拦下")
	if titleCalls.Load() != 0 {
		t.Fatalf("阻断轮不应生成标题：%d", titleCalls.Load())
	}
	block = false
	lcRun(t, m, s, "正常问题")
	if titleCalls.Load() != 1 {
		t.Fatalf("放行后的首个模型轮应生成标题：%d", titleCalls.Load())
	}
}

// TestLifecyclePermissionRequestObserve 审批卡发出前触发（路由裁决后、发卡
// 前——只看不可改）、载荷是完整聚合卡；回调 panic 不影响发卡。
func TestLifecyclePermissionRequestObserve(t *testing.T) {
	run := func(panicHook bool) (order []string, got contract.ApprovalReq, st string) {
		wt, err := tools.InferTool("write_tool", "写桩", func(context.Context, struct{}) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		f := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
			if n == 1 {
				send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{tcOf("c1", "write_tool", `{}`)}})
				return
			}
			send(&schema.Message{Role: schema.Assistant, Content: "完成"})
		}}
		m := newTestManager(t, func(o *Options) {
			o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
			o.NewModel = lcFactory(f, nil)
			o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
			o.LifecycleHooks = &LifecycleHooksConfig{
				OnPermissionRequest: func(ev PermissionRequestEvent) {
					order = append(order, "hook")
					if panicHook {
						panic("观察钩子坏了")
					}
					got = ev.Req
				},
			}
		})
		s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
		s.SetState(session.StateRunning)
		m.Run(context.Background(), s, "写一个", nil, func(ev session.Event) {
			if ev.Event == contract.EvApprovalRequest {
				order = append(order, "approval_request")
			}
		})
		t.Cleanup(func() { stopApprovalTimer(s.SID) })
		return order, got, s.StateOf()
	}
	order, got, st := run(false)
	if strings.Join(order, ",") != "hook,approval_request" {
		t.Fatalf("观察点应在发卡之前：%v", order)
	}
	if got.ApprovalID == "" || len(got.Items) != 1 || got.Items[0].Tool != "write_tool" || got.Tool != "write_tool" {
		t.Fatalf("载荷应是完整聚合卡：%+v", got)
	}
	if st != session.StatePendingApproval {
		t.Fatalf("观察钩子不得改变挂起：state=%s", st)
	}
	order, _, st = run(true)
	if strings.Join(order, ",") != "hook,approval_request" || st != session.StatePendingApproval {
		t.Fatalf("观察钩子 panic 不应影响发卡与挂起：order=%v state=%s", order, st)
	}
}

// TestLifecyclePermissionRequestNotForAsk ask_user 提问挂起不触发审批观察点
// （非审批矩阵面）。
func TestLifecyclePermissionRequestNotForAsk(t *testing.T) {
	hits := &lcLog{}
	at, err := askuser.NewTools(askuser.Config{Resolver: &sessAskResolver{}})
	if err != nil {
		t.Fatal(err)
	}
	f := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{tcOf("q1", "ask_user",
				`{"question":"用哪个版本？","options":[{"label":"v2.8"}],"allow_multi":false,"allow_free_text":true}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "收到"})
	}}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return at }
		o.NewModel = factoryOf(f)
		o.LifecycleHooks = &LifecycleHooksConfig{
			OnPermissionRequest: func(PermissionRequestEvent) { hits.add("hit") },
		}
	})
	s := m.Registry().Create("张三", "问一下", "auto", lcPrefs)
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "写周报", nil, func(session.Event) {})
	t.Cleanup(func() { stopApprovalTimer(s.SID); waitTitleFlight(t, s) })
	if s.StateOf() != session.StatePendingApproval {
		t.Fatalf("夹具自检失败：应挂起提问，实得 %s", s.StateOf())
	}
	if hits.count() != 0 {
		t.Fatalf("ask 挂起不应触发审批观察点：%d", hits.count())
	}
}

// turnEndRecorder TurnEnd 事件的并发安全记录器。
type turnEndRecorder struct {
	mu   sync.Mutex
	evs  []TurnEndEvent
	res  func(ev TurnEndEvent) TurnEndResult
	pane bool
}

func (r *turnEndRecorder) hook(_ context.Context, ev TurnEndEvent) TurnEndResult {
	r.mu.Lock()
	r.evs = append(r.evs, ev)
	r.mu.Unlock()
	if r.res != nil {
		return r.res(ev)
	}
	return TurnEndResult{}
}

func (r *turnEndRecorder) reasons() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, ev := range r.evs {
		out = append(out, ev.Reason)
	}
	return strings.Join(out, ",")
}

func (r *turnEndRecorder) last() TurnEndEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.evs) == 0 {
		return TurnEndEvent{}
	}
	return r.evs[len(r.evs)-1]
}

// TestLifecycleTurnEndNaturalPayload 自然收束：恰一次、载荷带末条 assistant
// 文本与本次执行体的工具结果条数；error / PromptBlocked 为空。
func TestLifecycleTurnEndNaturalPayload(t *testing.T) {
	rt, err := tools.InferTool("read_tool", "读桩", func(context.Context, struct{}) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	f := &goalCallModel{calls: []schema.ToolCall{gcOf("read_tool", `{"a":"1"}`), gcOf("read_tool", `{"a":"2"}`)}}
	rec := &turnEndRecorder{}
	m := newLifecycleManager(t, f, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{rt} }
		o.LifecycleHooks = &LifecycleHooksConfig{OnTurnEnd: rec.hook}
	})
	s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
	lcRun(t, m, s, "查一下")
	if got := rec.reasons(); got != "natural" {
		t.Fatalf("自然收束应恰触发一次 natural：%q", got)
	}
	ev := rec.last()
	if ev.Response != "收束" || ev.ToolCalls != 2 || ev.Error != "" || ev.PromptBlocked || ev.Continuations != 0 {
		t.Fatalf("载荷不符：%+v", ev)
	}
	if ev.Sess.SID != s.SID || ev.Sess.Mode != "manual" {
		t.Fatalf("事件应带会话概要：%+v", ev.Sess)
	}
}

// TestLifecycleTurnEndError 模型致命错误 → error 收束，Error 带末次错误卡
// 文案；装配失败（模型不在清单）同样 error。
func TestLifecycleTurnEndError(t *testing.T) {
	rec := &turnEndRecorder{}
	f := &errStreamModel{onTurn: func(int, func(*schema.Message)) error { return errors.New("上游致命错误XYZ") }}
	m := newTestManager(t, func(o *Options) {
		o.NewModel = func(context.Context, llm.ProviderSpec, llm.ModelSpec, string) (model.BaseModel[*schema.Message], error) {
			return f, nil
		}
		o.LifecycleHooks = &LifecycleHooksConfig{OnTurnEnd: rec.hook}
	})
	s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "问个会炸的", nil, func(session.Event) {})
	if got := rec.reasons(); got != "error" {
		t.Fatalf("模型错误应 error 收束：%q", got)
	}
	if ev := rec.last(); ev.Error == "" {
		t.Fatalf("error 收束应带错误文案：%+v", ev)
	}

	// 装配失败：模型不在清单
	s.SetRunModel("p/missing", "")
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "配置坏了", nil, func(session.Event) {})
	if got := rec.reasons(); got != "error,error" {
		t.Fatalf("装配失败也应触发一次 error：%q", got)
	}
	if ev := rec.last(); !strings.Contains(ev.Error, "不在可用清单") {
		t.Fatalf("装配失败的事件应带配置错误文案：%+v", ev)
	}
}

// stopAwareModel 末条 user 消息恰为 Stop 上下文时发指定工具调用（续行轮
// 驻留面），其余走内嵌 goalCallModel。
type stopAwareModel struct {
	goalCallModel
	stopContext string
	call        schema.ToolCall
}

func (g *stopAwareModel) Generate(ctx context.Context, input []*schema.Message, o ...model.Option) (*schema.Message, error) {
	if lastUserOf(input) == g.stopContext && len(input) > 0 && input[len(input)-1].Role == schema.User {
		return schema.AssistantMessage("", []schema.ToolCall{g.call}), nil
	}
	return g.goalCallModel.Generate(ctx, input, o...)
}

// Stream 须一并覆盖：内嵌类型的 Stream 调的是内嵌类型自己的 Generate。
func (g *stopAwareModel) Stream(ctx context.Context, in []*schema.Message, o ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := g.Generate(ctx, in, o...)
	if err != nil {
		return nil, err
	}
	sr, sw := schema.Pipe[*schema.Message](1)
	sw.Send(msg, nil)
	sw.Close()
	return sr, nil
}

// holdRelease 登记收尾：放行驻留桩并等执行体收口。须在引擎装配之后登记
// ——Cleanup 后登记先执行，才能先于 TempDir 清理（在途落盘与 RemoveAll
// 竞态是 -count 加压下「directory not empty」的来源）。
func holdRelease(t *testing.T, s *session.Session, release chan struct{}) {
	t.Helper()
	t.Cleanup(func() {
		close(release)
		waitRunDone(t, s)
	})
}

// blockerTool 调用即经 once 关闭 entered（工具随每轮装配重建，once 归调用方
// 持有——跨实例幂等）、随后驻留到 release 或 ctx 取消的阻塞桩。
func blockerTool(t *testing.T, entered, release chan struct{}, once *sync.Once, ignoreCtx bool) contract.Tool {
	t.Helper()
	bt, err := tools.InferTool("blocker", "阻塞桩", func(ctx context.Context, _ struct{}) (map[string]any, error) {
		once.Do(func() { close(entered) })
		if ignoreCtx {
			<-release
			return map[string]any{"ok": true}, nil
		}
		select {
		case <-ctx.Done():
			return tools.Fail("cancelled"), nil
		case <-release:
			return map[string]any{"ok": true}, nil
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	return bt
}

// TestLifecycleTurnEndStoppedAndInterrupted 用户停止（ctx 取消）→ stopped；
// FlushQueue 打断 → interrupted，随后接管轮 natural；会话删除 → 不触发。
func TestLifecycleTurnEndStoppedAndInterrupted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action string // cancel | flush | delete
		want   string
	}{
		{name: "停止按钮", action: "cancel", want: "stopped"},
		{name: "FlushQueue 打断", action: "flush", want: "interrupted,natural"},
		{name: "会话删除", action: "delete", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entered, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			f := &goalCallModel{calls: []schema.ToolCall{gcOf("blocker", `{}`)}}
			rec := &turnEndRecorder{}
			m := newLifecycleManager(t, f, func(o *Options) {
				o.Tools = func(SessionBrief) []contract.Tool {
					return []contract.Tool{blockerTool(t, entered, release, &once, false)}
				}
				o.LifecycleHooks = &LifecycleHooksConfig{OnTurnEnd: rec.hook}
			})
			s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
			holdRelease(t, s, release) // 放行 + 等收口：先于 TempDir 清理执行
			if !s.BeginRun("manual") {
				t.Fatal("抢占失败")
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				m.Run(context.Background(), s, "开干", nil, func(session.Event) {})
			}()
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("5s 未进入阻塞桩")
			}
			switch tc.action {
			case "cancel":
				s.CancelRun()
			case "flush":
				if !s.Steer("插队消息", nil, "") {
					t.Fatal("运行中入队应成功")
				}
				if !m.FlushQueue(s) {
					t.Fatal("FlushQueue 应成功")
				}
			case "delete":
				s.Stop()
			}
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("执行体 5s 未收尾")
			}
			deadline := time.Now().Add(5 * time.Second)
			for rec.reasons() != tc.want && time.Now().Before(deadline) {
				time.Sleep(10 * time.Millisecond)
			}
			if got := rec.reasons(); got != tc.want {
				t.Fatalf("收束原因 = %q, want %q", got, tc.want)
			}
			if tc.action != "delete" {
				waitTitleFlight(t, s)
			}
		})
	}
}

// TestLifecycleTurnEndSuspendedOnce 审批挂起的轮只在最终收束触发一次（挂起
// 时不触发——轮未完）；挂起超时的终态翻转不是执行体收尾，不触发。
func TestLifecycleTurnEndSuspendedOnce(t *testing.T) {
	wt, err := tools.InferTool("write_tool", "写桩", func(context.Context, struct{}) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// 两个人类轮的首调都发写调用（n=1、2——各自挂起）；续流后的调用纯文本
	f := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n <= 2 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{tcOf("c1", "write_tool", `{}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
	rec := &turnEndRecorder{}
	m := newTestManager(t, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{wt} }
		o.NewModel = factoryOf(f)
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
		o.LifecycleHooks = &LifecycleHooksConfig{OnTurnEnd: rec.hook}
	})
	s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
	// 挂起超时：终态翻 ended，但不是执行体收尾（须在挂起之前设短——计时器
	// 在挂起时按当时值起表）
	old := approvalTimeout
	approvalTimeout = 60 * time.Millisecond
	t.Cleanup(func() { approvalTimeout = old })
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "写一个", nil, func(session.Event) {})
	if s.StateOf() != session.StatePendingApproval || rec.reasons() != "" {
		t.Fatalf("挂起时不应触发收尾触点：state=%s reasons=%q", s.StateOf(), rec.reasons())
	}
	deadline := time.Now().Add(3 * time.Second)
	for s.StateOf() == session.StatePendingApproval && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if s.StateOf() != session.StateEnded || rec.reasons() != "" {
		t.Fatalf("超时翻转不应触发收尾触点：state=%s reasons=%q", s.StateOf(), rec.reasons())
	}
	approvalTimeout = old // 恢复长超时：下一轮要稳定停在挂起态等决议

	// 新一轮：挂起 → 批准续流 → 最终收束恰一次
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "再写一个", nil, func(session.Event) {})
	if s.StateOf() != session.StatePendingApproval {
		t.Fatalf("应再次挂起：%s", s.StateOf())
	}
	s.SetDecision(contract.ApprovalDecision{Approve: true})
	m.Resume(context.Background(), s, func(session.Event) {})
	waitTitleFlight(t, s)
	if got := rec.reasons(); got != "natural" {
		t.Fatalf("挂起续流的轮应只在最终收束触发一次：%q", got)
	}
}

// waitCount 等 lcLog 记录数达 want（收尾触点在终态可观测之后才调用——状态
// 锚不够，须直接等钩子记录）。
func waitCount(t *testing.T, l *lcLog, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if l.count() >= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("钩子记录未达 %d 条（当前 %d）", want, l.count())
}

// hookKindEvents 事件流里指定事件名、Kind=hook 的条数（续行回执的可回放面）。
func hookKindEvents(evs []session.Event, name string) int {
	n := 0
	for _, ev := range evs {
		if ev.Event != name {
			continue
		}
		if se, ok := session.EventAs[contract.SteerEvent](ev); ok && se.Kind == hookContinuationKind {
			n++
		}
	}
	return n
}

// TestLifecycleStopContinuationChainAndLimit Stop 续行：原轮 + 3 次续行后停
// （第 4 次收束时计数已达上限）；续行轮输入以钩子上下文为输入、带续行回执
// 事件、不触发 UserPromptSubmit；人类输入开新轮即清零，再来一链。
func TestLifecycleStopContinuationChainAndLimit(t *testing.T) {
	f := &goalCallModel{}
	conts, prompts := &lcLog{}, &lcLog{}
	m := newLifecycleManager(t, f, func(o *Options) {
		o.LifecycleHooks = &LifecycleHooksConfig{
			OnUserPromptSubmit: func(_ context.Context, ev UserPromptSubmitEvent) UserPromptSubmitResult {
				prompts.add(ev.Prompt)
				return UserPromptSubmitResult{}
			},
			OnTurnEnd: func(_ context.Context, ev TurnEndEvent) TurnEndResult {
				conts.add(strconv.Itoa(ev.Continuations))
				return TurnEndResult{Continue: true, Context: "CTX-STOP"}
			},
		}
	})
	s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
	lcRun(t, m, s, "开干")
	waitInputsStable(t, f, 4)
	waitCount(t, conts, 4)
	waitRunDone(t, s)
	ins := f.inputsOf()
	if len(ins) != 4 {
		t.Fatalf("应为 原轮 + 3 次续行 = 4 次模型调用：%d", len(ins))
	}
	if got := conts.join(); got != "0,1,2,3" {
		t.Fatalf("续行计数序列 = %q, want 0,1,2,3", got)
	}
	for i := 1; i < 4; i++ {
		in := ins[i]
		if in[len(in)-1].Content != "CTX-STOP" {
			t.Fatalf("第 %d 个续行轮的输入末条应是钩子上下文：%q", i, in[len(in)-1].Content)
		}
	}
	if got := prompts.join(); got != "开干" {
		t.Fatalf("续行轮是系统注入，不应触发 UserPromptSubmit：%q", got)
	}
	evs := s.SnapshotEvents()
	if hookKindEvents(evs, contract.EvNotifyQueued) != 3 || hookKindEvents(evs, contract.EvNotifyInjected) != 3 {
		t.Fatalf("续行回执应可回放（各 3 条）：queued=%d injected=%d",
			hookKindEvents(evs, contract.EvNotifyQueued), hookKindEvents(evs, contract.EvNotifyInjected))
	}
	if s.StateOf() != session.StateEnded {
		t.Fatalf("链停后应 ended：%s", s.StateOf())
	}

	lcRun(t, m, s, "再来一链") // 人类输入：计数清零
	waitInputsStable(t, f, 8)
	waitCount(t, conts, 8)
	waitRunDone(t, s)
	if got := conts.join(); got != "0,1,2,3,0,1,2,3" {
		t.Fatalf("人类输入应清零续行计数：%q", got)
	}
	if got := prompts.join(); got != "开干,再来一链" {
		t.Fatalf("UserPromptSubmit 序列 = %q", got)
	}
}

// TestLifecycleStopContinuationGates 续行只在「自然收束 + 未被阻断 + 带上下文」
// 时生效：无上下文不续；error / stopped 收束忽略 Continue；阻断轮不续。
func TestLifecycleStopContinuationGates(t *testing.T) {
	t.Run("无上下文", func(t *testing.T) {
		f := &goalCallModel{}
		rec := &turnEndRecorder{res: func(TurnEndEvent) TurnEndResult { return TurnEndResult{Continue: true} }}
		m := newLifecycleManager(t, f, func(o *Options) {
			o.LifecycleHooks = &LifecycleHooksConfig{OnTurnEnd: rec.hook}
		})
		s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
		lcRun(t, m, s, "开干")
		time.Sleep(300 * time.Millisecond)
		if len(f.inputsOf()) != 1 || rec.reasons() != "natural" {
			t.Fatalf("无上下文的 Continue 不应续行：inputs=%d reasons=%q", len(f.inputsOf()), rec.reasons())
		}
	})

	t.Run("error 收束", func(t *testing.T) {
		f := &errStreamModel{onTurn: func(int, func(*schema.Message)) error { return errors.New("致命") }}
		rec := &turnEndRecorder{res: func(TurnEndEvent) TurnEndResult { return TurnEndResult{Continue: true, Context: "CTX-STOP"} }}
		m := newTestManager(t, func(o *Options) {
			o.NewModel = func(context.Context, llm.ProviderSpec, llm.ModelSpec, string) (model.BaseModel[*schema.Message], error) {
				return f, nil
			}
			o.LifecycleHooks = &LifecycleHooksConfig{OnTurnEnd: rec.hook}
		})
		s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
		s.SetState(session.StateRunning)
		m.Run(context.Background(), s, "开干", nil, func(session.Event) {})
		time.Sleep(300 * time.Millisecond)
		if rec.reasons() != "error" || s.QueueLen() != 0 || s.StateOf() != session.StateError {
			t.Fatalf("error 收束的 Continue 应被忽略（不入队不起轮）：reasons=%q queue=%d state=%s", rec.reasons(), s.QueueLen(), s.StateOf())
		}
	})

	t.Run("stopped 收束", func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		f := &goalCallModel{calls: []schema.ToolCall{gcOf("blocker", `{}`)}}
		rec := &turnEndRecorder{res: func(TurnEndEvent) TurnEndResult { return TurnEndResult{Continue: true, Context: "CTX-STOP"} }}
		m := newLifecycleManager(t, f, func(o *Options) {
			o.Tools = func(SessionBrief) []contract.Tool {
				return []contract.Tool{blockerTool(t, entered, release, &once, false)}
			}
			o.LifecycleHooks = &LifecycleHooksConfig{OnTurnEnd: rec.hook}
		})
		s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
		holdRelease(t, s, release) // 放行 + 等收口：先于 TempDir 清理执行
		if !s.BeginRun("manual") {
			t.Fatal("抢占失败")
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.Run(context.Background(), s, "开干", nil, func(session.Event) {})
		}()
		<-entered
		s.CancelRun()
		<-done
		if rec.reasons() != "stopped" || s.QueueLen() != 0 {
			t.Fatalf("stopped 收束的 Continue 应被忽略：reasons=%q queue=%d", rec.reasons(), s.QueueLen())
		}
	})

	t.Run("阻断轮", func(t *testing.T) {
		f := &goalCallModel{}
		rec := &turnEndRecorder{res: func(TurnEndEvent) TurnEndResult { return TurnEndResult{Continue: true, Context: "CTX-STOP"} }}
		m := newLifecycleManager(t, f, func(o *Options) {
			o.LifecycleHooks = &LifecycleHooksConfig{
				OnUserPromptSubmit: func(context.Context, UserPromptSubmitEvent) UserPromptSubmitResult {
					return UserPromptSubmitResult{Prevent: true, Reason: "拦下"}
				},
				OnTurnEnd: rec.hook,
			}
		})
		s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
		s.SetState(session.StateRunning)
		m.Run(context.Background(), s, "开干", nil, func(session.Event) {})
		time.Sleep(300 * time.Millisecond)
		if rec.reasons() != "natural" || !rec.last().PromptBlocked || len(f.inputsOf()) != 0 || s.QueueLen() != 0 {
			t.Fatalf("阻断轮应触发一次带 PromptBlocked 的 natural 且不续行：reasons=%q blocked=%v inputs=%d queue=%d",
				rec.reasons(), rec.last().PromptBlocked, len(f.inputsOf()), s.QueueLen())
		}
		if rec.last().Response != "拦下" {
			t.Fatalf("阻断轮的 Response 应为阻断理由：%q", rec.last().Response)
		}
	})
}

// TestLifecycleStopContinuationNonHumanAuthority 续行轮是系统注入非人类轮：
// 轮内 create_goal（需 direct-human）照拒——C4 fail-closed 不因钩子放宽。
func TestLifecycleStopContinuationNonHumanAuthority(t *testing.T) {
	f := &stopAwareModel{stopContext: "CTX-STOP", call: gcOf("create_goal", `{"objective":"续行里建目标"}`)}
	var conts atomic.Int32
	m := newLifecycleManager(t, f, func(o *Options) {
		o.Goal = &GoalConfig{}
		o.LifecycleHooks = &LifecycleHooksConfig{
			OnTurnEnd: func(_ context.Context, ev TurnEndEvent) TurnEndResult {
				if ev.Reason != TurnEndNatural || conts.Add(1) != 1 {
					return TurnEndResult{}
				}
				return TurnEndResult{Continue: true, Context: "CTX-STOP"}
			},
		}
	})
	s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
	lcRun(t, m, s, "开干")
	// 记录面只记走内嵌模型的调用：人类轮 1 次 + 续行轮工具回喂后的收束调用
	// 1 次（续行轮首调由 stopAwareModel 自己应答、不记录）
	waitInputsStable(t, &f.goalCallModel, 2)
	waitRunDone(t, s)
	if res := lastToolResult(&f.goalCallModel); !strings.Contains(res, "需用户直接指令") {
		t.Fatalf("续行轮内 create_goal 应因无 direct-human 被拒：%s", res)
	}
	if g := s.GoalOf(); g != nil {
		t.Fatalf("续行轮不得建目标：%+v", g)
	}
}

// chainModel 续行与 goal 续行的定序夹具：首调 create_goal；末条 user 是 goal
// 轮注入时 update_goal complete；其余纯文本。
type chainModel struct {
	goalCallModel
	s *session.Session
}

func (c *chainModel) Generate(_ context.Context, input []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	c.mu.Lock()
	c.inputs = append(c.inputs, append([]*schema.Message(nil), input...))
	n := len(c.inputs)
	c.mu.Unlock()
	if n == 1 {
		return schema.AssistantMessage("", []schema.ToolCall{gcOf("create_goal", `{"objective":"链测目标","max_goal_rounds":5}`)}), nil
	}
	if last := input[len(input)-1]; last.Role == schema.User && strings.Contains(last.Content, "[goal 轮 ") {
		g := c.s.GoalOf()
		return schema.AssistantMessage("", []schema.ToolCall{gcOf("update_goal",
			fmt.Sprintf(`{"goal_id":%q,"revision":%d,"action":"complete"}`, g.ID, g.Revision))}), nil
	}
	return schema.AssistantMessage("收束", nil), nil
}

// Stream 须一并覆盖：内嵌类型的 Stream 调的是内嵌类型自己的 Generate。
func (c *chainModel) Stream(ctx context.Context, in []*schema.Message, o ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := c.Generate(ctx, in, o...)
	if err != nil {
		return nil, err
	}
	sr, sw := schema.Pipe[*schema.Message](1)
	sw.Send(msg, nil)
	sw.Close()
	return sr, nil
}

// TestLifecycleStopContinuationBeforeGoalDrive Stop 续行先于 goal 自动续行：
// 活跃目标下人类轮收束 → 3 个续行轮（期间不起 goal 轮）→ 上限后才是 goal 轮
// → 轮内 complete 链停。
func TestLifecycleStopContinuationBeforeGoalDrive(t *testing.T) {
	f := &chainModel{}
	m := newLifecycleManager(t, f, func(o *Options) {
		o.Goal = &GoalConfig{AutoContinue: true}
		o.LifecycleHooks = &LifecycleHooksConfig{
			OnTurnEnd: func(_ context.Context, ev TurnEndEvent) TurnEndResult {
				return TurnEndResult{Continue: true, Context: "CTX-STOP"}
			},
		}
	})
	s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
	f.s = s
	lcRun(t, m, s, "建个目标")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if g := s.GoalOf(); g != nil && g.Phase == contract.GoalComplete && s.StateOf() == session.StateEnded {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	waitRunDone(t, s) // 终态先于执行体退出可观测：等真收口再读记录、再清理
	var labels []string
	for _, in := range f.inputsOf() {
		label := "human"
		for _, msg := range in {
			if msg.Role == schema.User && strings.Contains(msg.Content, "[goal 轮 ") {
				label = "goal"
			}
		}
		if last := in[len(in)-1]; label == "human" && last.Role == schema.User && last.Content == "CTX-STOP" {
			label = "cont"
		}
		labels = append(labels, label)
	}
	if got := strings.Join(labels, ","); got != "human,human,cont,cont,cont,goal,goal" {
		t.Fatalf("定序不符：human,human,cont×3,goal,goal 为期望，实得 %q", got)
	}
	if g := s.GoalOf(); g == nil || g.Phase != contract.GoalComplete {
		t.Fatalf("goal 轮内应 complete：%+v", s.GoalOf())
	}
}

// TestLifecycleHookPanicGuards OnSessionStart panic：不注入、会话照常、只
// 触发一次（坏钩子不每轮重跑）；OnTurnEnd panic：轮照常收束、不续行。
func TestLifecycleHookPanicGuards(t *testing.T) {
	starts := &lcLog{}
	f := &goalCallModel{}
	ends := &lcLog{}
	m := newLifecycleManager(t, f, func(o *Options) {
		o.LifecycleHooks = &LifecycleHooksConfig{
			OnSessionStart: func(context.Context, SessionStartEvent) SessionStartResult {
				starts.add("x")
				panic("启动钩子坏了")
			},
			OnTurnEnd: func(_ context.Context, ev TurnEndEvent) TurnEndResult {
				ends.add(ev.Reason)
				panic("收尾钩子坏了")
			},
		}
	})
	s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
	lcRun(t, m, s, "第一问")
	lcRun(t, m, s, "第二问")
	if starts.count() != 1 || ends.join() != "natural,natural" {
		t.Fatalf("panic 的 SessionStart 算已触发（次轮不重跑）、TurnEnd 每轮一次：starts=%d ends=%q", starts.count(), ends.join())
	}
	if len(f.inputsOf()) != 2 || s.StateOf() != session.StateEnded || s.QueueLen() != 0 {
		t.Fatalf("panic 不应影响轮的收束：inputs=%d state=%s queue=%d", len(f.inputsOf()), s.StateOf(), s.QueueLen())
	}
	for i, in := range f.inputsOf() {
		// 每轮输入 = system + 各轮 [用户消息, assistant]——无任何注入消息
		if len(in) != 2*(i+1) {
			t.Fatalf("panic 的 OnSessionStart 不应注入任何消息：第 %d 轮 %d 条", i, len(in))
		}
		for _, msg := range in {
			if msg.Role == schema.User && msg.Content != "第一问" && msg.Content != "第二问" {
				t.Fatalf("出现非用户输入的 user 消息：%q", msg.Content)
			}
		}
	}
}

// TestLifecycleSessionStartCancelledDropped 运行在 OnSessionStart 回调期间被
// 取消（停止按钮）：上下文丢弃、未置触发标记——下一轮重新触发（报 resume）。
func TestLifecycleSessionStartCancelledDropped(t *testing.T) {
	sources := &lcLog{}
	entered := make(chan struct{})
	var armed atomic.Bool
	armed.Store(true)
	f := &goalCallModel{}
	m := newLifecycleManager(t, f, func(o *Options) {
		o.LifecycleHooks = &LifecycleHooksConfig{
			OnSessionStart: func(ctx context.Context, ev SessionStartEvent) SessionStartResult {
				sources.add(ev.Source)
				if armed.CompareAndSwap(true, false) {
					close(entered)
					<-ctx.Done() // 驻留到运行被取消
				}
				return SessionStartResult{Context: "CTX-START"}
			},
		}
	})
	s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
	if !s.BeginRun("manual") {
		t.Fatal("抢占失败")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(context.Background(), s, "第一问", nil, func(session.Event) {})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("5s 未进入 SessionStart 回调")
	}
	s.CancelRun() // 取消面可达：回调在 beginTurn 之后触发
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("取消后执行体 5s 未收尾")
	}
	if countContent(s.CloneHistory(), "CTX-START") != 0 {
		t.Fatal("运行在回调期间被取消：上下文应丢弃")
	}
	waitEnded(t, s)

	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "第二问", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if got := sources.join(); got != "startup,resume" {
		t.Fatalf("被取消的那轮不消费一次性触发，下一轮应重新触发：%q", got)
	}
	if countContent(lastInput(f), "CTX-START") != 1 {
		t.Fatalf("第二轮应注入上下文：%d", countContent(lastInput(f), "CTX-START"))
	}
}

// TestLifecycleSubagentNoLifecycleEvents 子代理在 adk 内运行：父轮含 spawn，
// OnTurnEnd / OnUserPromptSubmit / OnSessionStart 各恰一次（子代理的工具调用
// 与收束不产生生命周期事件）。
func TestLifecycleSubagentNoLifecycleEvents(t *testing.T) {
	rt, err := tools.InferTool("read_tool", "读桩", func(context.Context, struct{}) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	parent := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(&schema.Message{Role: schema.Assistant, ToolCalls: []schema.ToolCall{
				tcOf("c1", "spawn", `{"task":"勘察仓库并统计文件","tools":"read_tool","expect":"文件数"}`)}})
			return
		}
		send(&schema.Message{Role: schema.Assistant, Content: "完成"})
	}}
	sub := &recGenModel{reply: "子代理结论"}
	n := 0
	ends, prompts, starts := &lcLog{}, &lcLog{}, &lcLog{}
	m, _ := newReductionManager(t, 0, []contract.Tool{rt}, func(_ context.Context, _ llm.ProviderSpec, _ llm.ModelSpec, effort string) (model.BaseModel[*schema.Message], error) {
		if effort == "low" {
			return &scriptedModel{}, nil
		}
		n++
		if n == 2 { // 构造序：主模型(1) → spawn 子代理(2)
			return sub, nil
		}
		return parent, nil
	}, func(o *Options) {
		o.SubAgents = &SubAgentsConfig{Tools: []string{"read_tool"}}
		o.LifecycleHooks = &LifecycleHooksConfig{
			OnSessionStart: func(context.Context, SessionStartEvent) SessionStartResult {
				starts.add("x")
				return SessionStartResult{}
			},
			OnUserPromptSubmit: func(context.Context, UserPromptSubmitEvent) UserPromptSubmitResult {
				prompts.add("x")
				return UserPromptSubmitResult{}
			},
			OnTurnEnd: func(_ context.Context, ev TurnEndEvent) TurnEndResult {
				ends.add(ev.Reason)
				return TurnEndResult{}
			},
		}
	})
	s := m.Registry().Create("张三", "派子", "plan", lcPrefs)
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "帮我勘察", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if len(sub.inputsOf()) != 1 {
		t.Fatalf("夹具自检失败：子代理应恰一次模型调用：%d", len(sub.inputsOf()))
	}
	if starts.count() != 1 || prompts.count() != 1 || ends.join() != "natural" {
		t.Fatalf("子代理不得产生生命周期事件：starts=%d prompts=%d ends=%q", starts.count(), prompts.count(), ends.join())
	}
}

// TestLifecycleContinuationExecutorIdentity A11 三件在 Stop 续行轮上的镜像：
// 续行轮在飞时执行体身份不被前驱收尾摘走（goalDrive 同一 wake 形态——批 C
// 段零修复是续行决策的地基）。
func TestLifecycleContinuationExecutorIdentity(t *testing.T) {
	fixture := func(t *testing.T, ignoreCtx bool) (*Manager, *session.Session) {
		t.Helper()
		entered, release := make(chan struct{}), make(chan struct{})
		var once sync.Once
		f := &stopAwareModel{stopContext: "CTX-STOP", call: gcOf("blocker", `{}`)}
		var conts atomic.Int32
		m := newLifecycleManager(t, f, func(o *Options) {
			o.Tools = func(SessionBrief) []contract.Tool {
				return []contract.Tool{blockerTool(t, entered, release, &once, ignoreCtx)}
			}
			o.LifecycleHooks = &LifecycleHooksConfig{
				OnTurnEnd: func(_ context.Context, ev TurnEndEvent) TurnEndResult {
					if ev.Reason != TurnEndNatural || conts.Add(1) != 1 {
						return TurnEndResult{}
					}
					return TurnEndResult{Continue: true, Context: "CTX-STOP"}
				},
			}
		})
		s := m.Registry().Create("张三", "任务", "manual", lcPrefs)
		holdRelease(t, s, release) // 放行 + 等收口：先于 TempDir 清理执行
		// lcRun 同步返回时前驱 endTurn 已执行完毕、续行轮在飞（或即将进工具）
		lcRun(t, m, s, "开干")
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("续行轮 5s 未进入工具")
		}
		return m, s
	}

	t.Run("续行轮在飞 RunDone 不被摘走", func(t *testing.T) {
		m, s := fixture(t, true)
		done := s.RunDone()
		if done == nil {
			t.Fatal("续行轮在飞但 RunDone()==nil（通道被前驱摘走）")
		}
		select {
		case <-done:
			t.Fatal("续行轮在飞但通道已关闭（被前驱提前关闭）")
		default:
		}
		if left := m.Registry().Drain(1500 * time.Millisecond); len(left) == 0 {
			t.Error("Drain 报告全部收尾，但续行轮仍在飞（blocker 无视取消）")
		}
	})

	t.Run("续行轮在飞 CancelRun 可达", func(t *testing.T) {
		_, s := fixture(t, false)
		s.CancelRun()
		deadline := time.Now().Add(3 * time.Second)
		for s.StateOf() == session.StateRunning && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if st := s.StateOf(); st == session.StateRunning {
			t.Fatalf("CancelRun 后 3s 续行轮仍在飞（取消口被前驱清掉）")
		}
	})

	t.Run("续行轮在飞 FlushQueue 成功", func(t *testing.T) {
		m, s := fixture(t, false)
		if !s.Steer("插队消息", nil, "") {
			t.Fatalf("Steer 被拒（态=%s）", s.StateOf())
		}
		if !m.FlushQueue(s) {
			t.Fatal("续行轮在飞时 FlushQueue 失败")
		}
		deadline := time.Now().Add(5 * time.Second)
		for s.QueueLen() != 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if n := s.QueueLen(); n != 0 {
			t.Fatalf("插队消息未被消费：QueueLen=%d", n)
		}
		waitRunDone(t, s)
	})
}
