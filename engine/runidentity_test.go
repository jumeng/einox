package engine

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/llm"
	"github.com/jumeng/einox/session"
	"github.com/jumeng/einox/tools"
)

// goalAwareModel 末条 user 消息为 goal 轮注入（「[goal 轮 」前缀）时发 blocker
// 工具调用，其余走内嵌 goalCallModel（calls 耗尽即纯文本收束）。按「末条」判
// 而非「任一条」：历史里总有前序 goal 轮消息，任一条判会让 FlushQueue 起的
// 接管轮也打 blocker。
type goalAwareModel struct{ goalCallModel }

func (g *goalAwareModel) Generate(ctx context.Context, input []*schema.Message, o ...model.Option) (*schema.Message, error) {
	if n := len(input); n > 0 {
		if last := input[n-1]; last.Role == schema.User && strings.Contains(last.Content, "[goal 轮 ") {
			return schema.AssistantMessage("", []schema.ToolCall{gcOf("blocker", `{}`)}), nil
		}
	}
	return g.goalCallModel.Generate(ctx, input, o...)
}

// Stream 须一并覆盖：内嵌类型的 Stream 调的是内嵌类型自己的 Generate。
func (g *goalAwareModel) Stream(ctx context.Context, in []*schema.Message, o ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	msg, err := g.Generate(ctx, in, o...)
	if err != nil {
		return nil, err
	}
	sr, sw := schema.Pipe[*schema.Message](1)
	sw.Send(msg, nil)
	sw.Close()
	return sr, nil
}

// executorIdentityFixture 执行体身份回归夹具：轮 1 create_goal→自然收束→
// goalDrive 起续行轮，续行轮进 blocker 驻留。TurnEpilogue 定序——前驱执行体
// 的收尾（defer endTurn）晚于 settleTurn 尾部的 TurnEpilogue，夹具让它等到续
// 行轮已进工具（其 beginTurn 已登记自己的 cancel/通道）之后才放行，「前驱收
// 尾晚于后继起跑」由调度巧合变成确定性时序。ignoreCtx=true 的 blocker 无视取
// 消（续行轮稳定在飞，供 RunDone/Drain 判据）；false 的响应 ctx 取消（供
// CancelRun/FlushQueue 判据）。runGoal 同步返回时前驱 endTurn 已执行完毕。
func executorIdentityFixture(t *testing.T, ignoreCtx bool) (*Manager, *session.Session) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	f := &goalAwareModel{goalCallModel{calls: []schema.ToolCall{
		gcOf("create_goal", `{"objective":"完成重构","max_goal_rounds":5}`),
	}}}
	m := newTestManager(t, func(o *Options) {
		o.NewModel = func(context.Context, llm.ProviderSpec, llm.ModelSpec, string) (model.BaseModel[*schema.Message], error) {
			return f, nil
		}
		o.Goal = &GoalConfig{AutoContinue: true}
		o.TurnEpilogue = func(TurnEndSummary) {
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Log("TurnEpilogue：续行轮 5s 未进工具")
			}
		}
		o.Tools = func(SessionBrief) []contract.Tool {
			bt, err := tools.InferTool("blocker", "阻塞桩", func(ctx context.Context, _ struct{}) (map[string]any, error) {
				once.Do(func() { close(entered) })
				if ignoreCtx {
					<-release // 无视 ctx：续行轮稳定在飞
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
				t.Fatalf("InferTool: %v", err)
			}
			return []contract.Tool{bt}
		}
	})
	s := m.Registry().Create("张三", "任务", "manual", contract.UserPrefs{Model: "p/m"})
	// 驻留桩的放行与收口等待须先于 TempDir 清理执行（Cleanup 后登记先执行）：
	// 续行轮 / FlushQueue 接管轮在后台 goroutine 里跑，直接清理会与在途落盘
	// 竞态（-count 加压下偶现「directory not empty」）。
	t.Cleanup(func() {
		close(release)
		waitRunDone(t, s)
	})
	return m, s
}

// waitRunDone 等会话上没有在飞执行体（RunDone 归 nil——自续链在通道易主
// 窗口内通道恒非 nil，归 nil 即真静默）并 join 标题在途写。
func waitRunDone(t *testing.T, s *session.Session) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if s.RunDone() == nil {
			waitTitleFlight(t, s)
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("执行体 5s 未收口（state=%s）", s.StateOf())
}

// TestExecutorIdentityRunDoneNotStolen 续行轮在飞：RunDone 须仍是它自己的通道
// （非 nil 且未关闭），Drain 不得报告全部收尾。回归：前驱收尾曾无条件摘走
// 「当前」通道。
func TestExecutorIdentityRunDoneNotStolen(t *testing.T) {
	m, s := executorIdentityFixture(t, true)
	runGoal(t, m, s, "建个目标")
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
}

// TestExecutorIdentityCancelRunReachesSuccessor 续行轮在飞时 CancelRun 须能取消
// 它（停止按钮/会话删除 Stop/Drain 同口）。同源缺陷：前驱 endTurn 曾无条件
// SetCancel(nil)，清掉后继刚登记的取消口。
func TestExecutorIdentityCancelRunReachesSuccessor(t *testing.T) {
	m, s := executorIdentityFixture(t, false)
	runGoal(t, m, s, "建个目标")
	s.CancelRun()
	deadline := time.Now().Add(3 * time.Second)
	for s.StateOf() == session.StateRunning && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if st := s.StateOf(); st == session.StateRunning {
		t.Fatalf("CancelRun 后 3s 续行轮仍在飞（取消口被前驱清掉）")
	}
}

// TestExecutorIdentityFlushQueueDuringSuccessor 续行轮在飞时 FlushQueue 须成功：
// 打断续行轮、等其收尾、以插队消息重启一轮并消费掉队列（einox-work
// bridge/queue.go 在用）。
func TestExecutorIdentityFlushQueueDuringSuccessor(t *testing.T) {
	m, s := executorIdentityFixture(t, false)
	runGoal(t, m, s, "建个目标")
	if !s.Steer("插队消息", nil, "") {
		t.Fatalf("Steer 被拒（态=%s）", s.StateOf())
	}
	if !m.FlushQueue(s) {
		t.Fatal("goal 续行轮在飞时 FlushQueue 失败")
	}
	deadline := time.Now().Add(5 * time.Second)
	for s.QueueLen() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := s.QueueLen(); n != 0 {
		t.Fatalf("插队消息未被消费：QueueLen=%d", n)
	}
	// 接管轮仍在飞：收口由夹具的 Cleanup 等待（断言只锚队列消费时点）
}
