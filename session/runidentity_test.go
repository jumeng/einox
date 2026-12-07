package session

// 执行体收尾按身份回归（EndRun 三态——前驱收尾不得清后继登记）。背景：收
// 尾晚于状态可观测（settleTurn 的 finish 先行），窗口期内新起轮（goal/notify
// 自续、FlushQueue、用户续发）挂上的新通道与新取消口，曾被前驱收尾无条件摘
// 走（RunFinished + SetCancel(nil)）。引擎面端到端回归见
// engine/runidentity_test.go；RunFinished 仅为兼容保留，此处不测。

import (
	"testing"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/internal/tstore"
)

// newRunSession 空闲会话（初态 ended，可被 BeginRun 抢占）。
func newRunSession(t *testing.T) *Session {
	t.Helper()
	return NewRegistry(tstore.New(t.TempDir())).Create("张三", "任务", "manual", contract.UserPrefs{})
}

// cancelProbe 记录触发与否的取消口（s.cancel 是函数值不可比较，以触发判归属）。
func cancelProbe() (cancel func(), fired *bool) {
	f := false
	return func() { f = true }, &f
}

// TestEndRunOwnChannelClearsRegistration ①通道仍属本轮：摘 runDone + cancel，
// 并关闭本轮通道（等待者以 close 为同步点）。
func TestEndRunOwnChannelClearsRegistration(t *testing.T) {
	s := newRunSession(t)
	if !s.BeginRun("manual") {
		t.Fatal("空闲会话 BeginRun 应抢占成功")
	}
	h := s.RegisterRun(func() {})
	done := s.RunDone()
	s.EndRun(h)
	if s.runDone != nil || s.cancel != nil {
		t.Fatalf("通道仍属本轮：收尾应摘全登记，实得 runDone=%v cancel=%v", s.runDone, s.cancel)
	}
	select {
	case <-done:
	default:
		t.Fatal("通道仍属本轮：收尾应关闭本轮通道")
	}
}

// TestEndRunSparesSuccessorRegistration ②通道已易主：前驱自然收束（状态先
// 可观测）→ 续行抢占挂新通道 → 后继执行体登记 → 前驱收尾才到。后继的通道
// 与取消口原样保留（CancelRun/Stop/Drain 照常可达），前驱只关自己的通道。
func TestEndRunSparesSuccessorRegistration(t *testing.T) {
	s := newRunSession(t)
	if !s.BeginRun("manual") {
		t.Fatal("空闲会话 BeginRun 应抢占成功")
	}
	h1 := s.RegisterRun(func() {})
	s.SetState(StateEnded) // finish 先行：状态对客户端可观测
	if began, _ := s.ContinueOrNotifyKind("[goal 轮 1/5] 续行", true, "goal"); !began {
		t.Fatal("ended + wake 应抢占成功并挂新通道")
	}
	cancel2, fired2 := cancelProbe()
	h2 := s.RegisterRun(cancel2)
	s.EndRun(h1) // 前驱收尾晚于后继起跑

	if s.runDone != h2.done {
		t.Fatal("通道已易主：前驱收尾不得摘后继的通道")
	}
	s.CancelRun()
	if !*fired2 {
		t.Fatal("通道已易主：前驱收尾不得清后继的取消口（CancelRun 须可达）")
	}
	select {
	case <-h1.done:
	default:
		t.Fatal("前驱应关闭自己的通道（等待者以 close 为同步点）")
	}
	select {
	case <-h2.done:
		t.Fatal("后继在飞：其通道不得被前驱关闭")
	default:
	}
}

// TestEndRunZeroHandleClearsCancelOnly ③零值句柄（未抢占直接驱动 Run，起跑
// 时无通道）：无后继时只摘取消口、不关通道；通道已易主时后继登记同样不动。
func TestEndRunZeroHandleClearsCancelOnly(t *testing.T) {
	// 其一：无后继——只摘取消口（无通道可关，亦不 panic）
	s := newRunSession(t)
	h := s.RegisterRun(func() {})
	if h.done != nil {
		t.Fatal("未抢占直接起跑应取到零值句柄")
	}
	s.EndRun(h)
	if s.runDone != nil || s.cancel != nil {
		t.Fatalf("零值句柄收尾应只摘取消口，实得 runDone=%v cancel=%v", s.runDone, s.cancel)
	}

	// 其二：通道已易主（engine 回归夹具 runGoal 形态——前驱无通道起跑，收
	// 束后续行抢占挂新通道）
	s = newRunSession(t)
	h0 := s.RegisterRun(func() {})
	s.SetState(StateEnded)
	if began, _ := s.ContinueOrNotifyKind("[goal 轮 1/5] 续行", true, "goal"); !began {
		t.Fatal("ended + wake 应抢占成功并挂新通道")
	}
	cancel2, fired2 := cancelProbe()
	s.RegisterRun(cancel2)
	s.EndRun(h0) // 前驱收尾晚于后继起跑
	if s.runDone == nil {
		t.Fatal("零值句柄遇通道易主：不得摘后继的通道")
	}
	s.CancelRun()
	if !*fired2 {
		t.Fatal("零值句柄遇通道易主：不得清后继的取消口")
	}
}
