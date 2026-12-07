package session

// 生命周期钩子的会话态（D10，engine.Options.LifecycleHooks 的承载位）。
// 两项都是进程内轮次事实，不落盘——跨进程重启零值回退（turnFirst /
// notifySpent 同款降级：重开 / Reattach 得到新对象即重新计）。

// HookSessionStartFired 本会话对象是否已触发过 SessionStart（startup /
// resume 两个一次性来源；compact 每次压缩都触发，不走本标记）。
func (s *Session) HookSessionStartFired() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hookStarted
}

// MarkHookSessionStartFired 置位（引擎在触发回调之前置——回调 panic 也算
// 已触发，对位上游「先置位后运行」：坏钩子不至于每轮重跑）。
func (s *Session) MarkHookSessionStartFired() {
	s.mu.Lock()
	s.hookStarted = true
	s.mu.Unlock()
}

// HookContinuations 本人类轮已被 Stop 钩子续行的次数（上限由引擎持：
// engine.MaxStopContinuations）。
func (s *Session) HookContinuations() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hookCont
}

// SpendHookContinuation 续行一次（引擎在起续行轮之前记）。
func (s *Session) SpendHookContinuation() {
	s.mu.Lock()
	s.hookCont++
	s.mu.Unlock()
}

// ResetHookContinuations 人类输入到达本轮输入时清零（与 RestoreNotifyBudget
// 同点——系统注入的续行轮自身不恢复）。
func (s *Session) ResetHookContinuations() {
	s.mu.Lock()
	s.hookCont = 0
	s.mu.Unlock()
}
