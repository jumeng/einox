package engine

// briefOf 不得重建已清的工作区:settleTurn 先 wipeWorkspace 再 turnEnd(D10
// OnTurnEnd 载荷经 briefOf 取概要)——briefOf 若经 workspaceOf(惰性建目录),
// 每次自然收束都会留一个空的 workspaces/<sid>/,晚到的建目录写还会与调用方
// 的目录清理相撞(einox-work 桥测试在 TurnBackup 开启时 17/40 撞 TempDir
// 清理)。回归:OnTurnEnd 触发之后工作区目录必须不存在。

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/internal/tstore"
	"github.com/jumeng/einox/session"
)

func TestBriefOfDoesNotRecreateWipedWorkspace(t *testing.T) {
	fired := make(chan struct{}, 4)
	m := newTestManagerOn(t, tstore.New(t.TempDir()), func(o *Options) {
		o.NewModel = factoryOf(&scriptedModel{onStream: func(n int, send func(*schema.Message)) {
			send(textMsg("完成"))
		}})
		o.TurnBackup = &TurnBackupConfig{}
		o.LifecycleHooks = &LifecycleHooksConfig{OnTurnEnd: func(context.Context, TurnEndEvent) TurnEndResult {
			fired <- struct{}{}
			return TurnEndResult{}
		}}
	})
	s := m.Registry().Create("张三", "清后不重建", "manual", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	// 先让工作区被真实创建过(工具面/快照都经 workspaceOf 建目录);其后只取裸
	// 路径判存——再调 workspaceOf 就又是自己把目录建回来了。
	if err := os.MkdirAll(m.workspaceOf(s), 0o755); err != nil {
		t.Fatal(err)
	}
	wsDir := m.Opt.WorkspaceRoot(s.Owner, s.SID)
	m.Run(context.Background(), s, "跑一轮", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	select {
	case <-fired:
	case <-time.After(3 * time.Second):
		t.Fatal("OnTurnEnd 未触发")
	}
	if _, err := os.Stat(wsDir); err == nil {
		_ = os.RemoveAll(wsDir)
		t.Fatal("自然收束后工作区目录不得被 briefOf 重建(workspaces/<sid>/ 幽灵目录)")
	}
}
