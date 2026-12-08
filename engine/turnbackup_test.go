package engine

// 逐轮变更自动备份回归（D2——设计件 findings/2026-12-08-turn-backup-design.md）。
// 覆盖：三写工具上报与跨审批挂起 / 续流的单份备份、定稿点（自然 / 停止 /
// 挂起超时）、落点不被 wipe、六判定与全有或全无、失败补偿、崩溃残留收拾、
// 保留裁剪、shell 差分（纯命令 / 与工具交叉 / 超界）、路径篡改拒、清单不可
// 读、二进制与超限、开关关零事件零写盘。

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/hitl"
	"github.com/jumeng/einox/internal/tstore"
	"github.com/jumeng/einox/session"
	"github.com/jumeng/einox/tools"
)

// ── 夹具 ──

func tbPatchArgs(t *testing.T, patch string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"patch": patch})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func tbArgs(t *testing.T, m map[string]any) string {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// toolCalls / textMsg 剧本消息构造。
func toolCalls(calls ...schema.ToolCall) *schema.Message {
	return &schema.Message{Role: schema.Assistant, ToolCalls: calls}
}

func textMsg(text string) *schema.Message {
	return &schema.Message{Role: schema.Assistant, Content: text}
}

// tbMountProject 给会话工作区挂一个「项目」（挂载区 project → 真实目录），
// 返回真实目录。
func tbMountProject(t *testing.T, m *Manager, s *session.Session) string {
	t.Helper()
	ws := m.workspaceOf(s)
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(t.TempDir(), "realproj")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, filepath.Join(ws, "project")); err != nil {
		t.Fatal(err)
	}
	return real
}

func tbWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func tbReadFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读文件 %s：%v", path, err)
	}
	return string(b)
}

func tbEventIdx(s *session.Session, name string) int {
	for i, ev := range s.SnapshotEvents() {
		if ev.Event == name {
			return i
		}
	}
	return -1
}

func tbBackups(s *session.Session) []session.Event {
	var out []session.Event
	for _, ev := range s.SnapshotEvents() {
		if ev.Event == contract.EvTurnBackup {
			out = append(out, ev)
		}
	}
	return out
}

func tbItems(t *testing.T, ev session.Event) map[string]contract.TurnBackupItem {
	t.Helper()
	tb, ok := session.EventAs[contract.TurnBackup](ev)
	if !ok {
		t.Fatal("turn_backup 载荷解析失败")
	}
	out := map[string]contract.TurnBackupItem{}
	for _, it := range tb.Items {
		out[it.Path] = it
	}
	return out
}

func tbWriteTool() contract.Tool {
	wt, _ := tools.InferTool("write_tool", "写桩", func(context.Context, struct{}) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	})
	return wt
}

// tbPatch 构造「新增单文件」补丁。
func tbPatch(path, line string) string {
	return "*** Begin Patch\n*** Add File: " + path + "\n+" + line + "\n*** End Patch"
}

// newBackupManager 项目会话（挂载区在 Keep 内）+ 逐轮备份（tb nil = 关）；
// extra = 追加装配。返回引擎、store、会话、项目真实目录。
func newBackupManager(t *testing.T, fm *scriptedModel, tb *TurnBackupConfig, extra ...func(*Options)) (*Manager, *tstore.Store, *session.Session, string) {
	t.Helper()
	muts := append([]func(*Options){
		func(o *Options) {
			o.NewModel = factoryOf(fm)
			o.WorkspaceMounts = []string{"project"}
			o.WorkspaceKeep = []string{"project"} // 挂载点随轮保留（真实装配：project 在 Keep 内）
			o.TurnBackup = tb
		},
	}, extra...)
	m := newTestManagerOn(t, tstore.New(t.TempDir()), func(o *Options) {
		for _, f := range muts {
			f(o)
		}
	})
	s := m.Registry().Create("张三", "备份", "manual", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	return m, m.Registry().Store().(*tstore.Store), s, tbMountProject(t, m, s)
}

func tbDir(st *tstore.Store, sid string) string {
	return filepath.Join(st.UserTreeDir("张三"), "sessions", sid, "turn-backups")
}

// addFileTurn 单轮「新建一个文件再收口」的父模型剧本。
func addFileTurn(t *testing.T, path string) func(int, func(*schema.Message)) {
	return func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(toolCalls(tcOf("c1", "apply_patch", tbPatchArgs(t, tbPatch(path, "x")))))
			return
		}
		send(textMsg("完成"))
	}
}

// ── 用例 ──

// TestTurnBackupAcrossApproval 挂起前写一次、续流后再写一次 → 同一轮恰一份
// 备份且两段写都在（挂起期待定稿区有、无事件）；定稿先于 session_end；清单
// 落在会话记录树、待定稿区清空；hunk；预览 → 应用 → reverted → 二次拒。
func TestTurnBackupAcrossApproval(t *testing.T) {
	patch1 := "*** Begin Patch\n*** Add File: project/a.txt\n+line1\n+line2\n*** Update File: project/existing.txt\n@@\n-old line\n+new line\n*** End Patch"
	patch2 := "*** Begin Patch\n*** Update File: project/a.txt\n@@\n line1\n-line2\n+line2-changed\n+line3\n*** Update File: project/existing.txt\n@@\n new line\n+added later\n*** End Patch"
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		switch n {
		case 1:
			send(toolCalls(tcOf("c1", "apply_patch", tbPatchArgs(t, patch1)), tcOf("c2", "write_tool", `{}`)))
		case 2:
			send(toolCalls(tcOf("c3", "apply_patch", tbPatchArgs(t, patch2))))
		default:
			send(textMsg("完成"))
		}
	}}
	m, st, s, real := newBackupManager(t, fm, &TurnBackupConfig{}, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tbWriteTool()} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
	})
	tbWriteFile(t, filepath.Join(real, "existing.txt"), "old line\n")

	var card *contract.ApprovalReq
	m.Run(context.Background(), s, "改两个文件", nil, func(ev session.Event) {
		if ev.Event == contract.EvApprovalRequest {
			req, _ := session.EventAs[contract.ApprovalReq](ev)
			card = &req
		}
	})
	t.Cleanup(func() { stopApprovalTimer(s.SID) })
	if card == nil {
		t.Fatalf("写工具应挂起发审批卡：%v", namesOf(s.SnapshotEvents()))
	}
	if got := tbReadFile(t, filepath.Join(real, "a.txt")); got != "line1\nline2\n" {
		t.Fatalf("挂起前 apply_patch 已写：%q", got)
	}
	if pend, _ := os.ReadDir(filepath.Join(tbDir(st, s.SID), "pending")); len(pend) == 0 {
		t.Fatal("挂起期待定稿区应有已发生的写")
	}
	if len(tbBackups(s)) != 0 {
		t.Fatal("挂起体不 settle——不得有 turn_backup")
	}
	d := contract.ApprovalDecision{Approve: true}
	s.SetDecisionFor(card.Items[0].ItemID, d)
	s.RecordDecision(card.ApprovalID, d)
	m.Resume(context.Background(), s, func(session.Event) {})
	waitTitleFlight(t, s)

	evs := tbBackups(s)
	if len(evs) != 1 {
		t.Fatalf("跨挂起的轮应恰一份 turn_backup，实得 %d：%v", len(evs), namesOf(s.SnapshotEvents()))
	}
	if i, j := tbEventIdx(s, contract.EvTurnBackup), tbEventIdx(s, contract.EvSessionEnd); i < 0 || j < 0 || i > j {
		t.Fatalf("turn_backup 应先于 session_end：%d vs %d", i, j)
	}
	id := evs[0].ID
	byPath := tbItems(t, evs[0])
	if len(byPath) != 2 {
		t.Fatalf("应两条路径：%+v", byPath)
	}
	if a := byPath["project/a.txt"]; a.WriteCount != 2 || a.Additions != 3 || a.Deletions != 0 || len(a.ToolNames) != 1 || a.ToolNames[0] != "apply_patch" {
		t.Fatalf("a.txt 应两次写、净 +3：%+v", a)
	}
	if e := byPath["project/existing.txt"]; e.WriteCount != 2 || e.Additions != 2 || e.Deletions != 1 {
		t.Fatalf("existing.txt 应两次写、净 +2 -1：%+v", e)
	}
	if _, err := os.Stat(filepath.Join(tbDir(st, s.SID), strconv.Itoa(id), "manifest.json")); err != nil {
		t.Fatalf("清单应落盘：%v", err)
	}
	if pend, _ := os.ReadDir(filepath.Join(tbDir(st, s.SID), "pending")); len(pend) != 0 {
		t.Fatalf("定稿后待定稿区应清空，实得 %d", len(pend))
	}
	fcs, err := m.TurnFileChanges(s.SID, id)
	if err != nil || len(fcs) != 1 || len(fcs[0].Patches) != 2 {
		t.Fatalf("TurnFileChanges：%v %+v", err, fcs)
	}
	for _, p := range fcs[0].Patches {
		if p.Path == "project/existing.txt" && (len(p.Hunks) != 1 || strings.Join(p.Hunks[0].Lines, "|") != "-old line|+new line|+added later") {
			t.Fatalf("existing.txt 的 hunk 不符：%+v", p.Hunks)
		}
	}
	pv, err := m.RewindPreview(s.SID, id)
	if err != nil || !pv.CanApply || len(pv.SafeFiles) != 2 || len(pv.UnsafeFiles) != 0 {
		t.Fatalf("预览应全安全：%v %+v", err, pv)
	}
	for _, f := range pv.SafeFiles {
		want := "restore"
		if f.Path == "project/a.txt" {
			want = "delete"
		}
		if f.Action != want {
			t.Fatalf("%s 动作应 %s，实得 %s", f.Path, want, f.Action)
		}
	}
	res, err := m.ApplyRewind(s.SID, id)
	if err != nil || !res.Applied || res.Response != "Rewound 2 file(s) from summary checkpoints." {
		t.Fatalf("应用应成功：%v %+v", err, res)
	}
	if _, err := os.Stat(filepath.Join(real, "a.txt")); !os.IsNotExist(err) {
		t.Fatalf("本轮新建的 a.txt 应被删除：%v", err)
	}
	if got := tbReadFile(t, filepath.Join(real, "existing.txt")); got != "old line\n" {
		t.Fatalf("existing.txt 应回到写前：%q", got)
	}
	if rb, _ := session.EventAs[contract.TurnBackupReverted](eventOf(t, s, contract.EvTurnBackupReverted)); len(rb.IDs) != 1 || rb.IDs[0] != id {
		t.Fatalf("应记 turn_backup_reverted 并明列备份 id：%+v", rb)
	}
	infos := m.TurnBackups(s.SID)
	if len(infos) != 1 || !infos[0].Reverted || infos[0].ID != id || infos[0].Files != 2 {
		t.Fatalf("清单应标 reverted：%+v", infos)
	}
	res2, _ := m.ApplyRewind(s.SID, id)
	if res2.Applied || len(res2.Preview.UnsafeFiles) != 2 || res2.Response != rewindRefused {
		t.Fatalf("二次撤销应拒：%+v", res2)
	}
	if _, err := os.Stat(filepath.Join(real, "existing.txt")); err != nil {
		t.Fatal("被拒的撤销不得动文件")
	}
}

// TestTurnBackupEditDelete edit_file 新建 → 读 → 再改、delete_file 删既有文件；
// 撤销后删掉的恢复、新建的删除。
func TestTurnBackupEditDelete(t *testing.T) {
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		switch n {
		case 1:
			send(toolCalls(tcOf("c1", "edit_file", tbArgs(t, map[string]any{"file_path": "project/c.txt", "old_string": "", "new_string": "c1\n"}))))
		case 2:
			send(toolCalls(tcOf("c2", "read_file", tbArgs(t, map[string]any{"path": "project/c.txt"}))))
		case 3:
			send(toolCalls(
				tcOf("c3", "edit_file", tbArgs(t, map[string]any{"file_path": "project/c.txt", "old_string": "c1", "new_string": "c1\n+ c2"})),
				tcOf("c4", "delete_file", tbArgs(t, map[string]any{"path": "project/d.txt"})),
			))
		default:
			send(textMsg("完成"))
		}
	}}
	m, _, s, real := newBackupManager(t, fm, &TurnBackupConfig{})
	tbWriteFile(t, filepath.Join(real, "d.txt"), "to be deleted\n")
	m.Run(context.Background(), s, "建改删", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	evs := tbBackups(s)
	if len(evs) != 1 {
		t.Fatalf("应一份 turn_backup：%v", namesOf(s.SnapshotEvents()))
	}
	byPath := tbItems(t, evs[0])
	if c := byPath["project/c.txt"]; c.WriteCount != 2 || c.Additions != 2 || len(c.ToolNames) != 1 || c.ToolNames[0] != "edit_file" {
		t.Fatalf("c.txt 不符：%+v", c)
	}
	if d := byPath["project/d.txt"]; d.WriteCount != 1 || d.Deletions != 1 || d.ToolNames[0] != "delete_file" {
		t.Fatalf("d.txt 不符：%+v", d)
	}
	if _, err := os.Stat(filepath.Join(real, "d.txt")); !os.IsNotExist(err) {
		t.Fatal("d.txt 应已删除")
	}
	res, err := m.ApplyRewind(s.SID, evs[0].ID)
	if err != nil || !res.Applied {
		t.Fatalf("撤销应成功：%v %+v", err, res)
	}
	if tbReadFile(t, filepath.Join(real, "d.txt")) != "to be deleted\n" {
		t.Fatal("删除的文件应恢复")
	}
	if _, err := os.Stat(filepath.Join(real, "c.txt")); !os.IsNotExist(err) {
		t.Fatal("本轮新建的 c.txt 应被删除")
	}
}

// TestTurnBackupExternalModifiedAndIdle 外部改动 → external_modified、一个
// unsafe 整体不应用且文件不动；外部删除 → currentHash=missing；运行中拒应用。
func TestTurnBackupExternalModifiedAndIdle(t *testing.T) {
	patch := "*** Begin Patch\n*** Add File: project/a.txt\n+one\n*** Add File: project/b.txt\n+two\n*** End Patch"
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(toolCalls(tcOf("c1", "apply_patch", tbPatchArgs(t, patch))))
			return
		}
		send(textMsg("完成"))
	}}
	m, _, s, real := newBackupManager(t, fm, &TurnBackupConfig{})
	m.Run(context.Background(), s, "写两个", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	id := tbBackups(s)[0].ID
	s.SetState(session.StateRunning)
	if _, err := m.ApplyRewind(s.SID, id); err == nil || !strings.Contains(err.Error(), "运行中") {
		t.Fatalf("运行中应拒应用：%v", err)
	}
	s.SetState(session.StateEnded)
	tbWriteFile(t, filepath.Join(real, "b.txt"), "tampered\n")
	pv, _ := m.RewindPreview(s.SID, id)
	if u := pv.UnsafeFiles; pv.CanApply || len(u) != 1 || u[0].Reason != RewindExternalModified || u[0].Path != "project/b.txt" ||
		u[0].CurrentHash == "" || u[0].ExpectedHash == "" || u[0].CurrentHash == u[0].ExpectedHash {
		t.Fatalf("应 external_modified：%+v", pv)
	}
	res, err := m.ApplyRewind(s.SID, id)
	if err != nil || res.Applied || tbReadFile(t, filepath.Join(real, "a.txt")) != "one\n" {
		t.Fatalf("一个 unsafe 即整体不应用：%v %+v", err, res)
	}
	tbWriteFile(t, filepath.Join(real, "b.txt"), "two\n") // b 复原
	os.Remove(filepath.Join(real, "a.txt"))
	pv, _ = m.RewindPreview(s.SID, id)
	if u := pv.UnsafeFiles; len(u) != 1 || u[0].CurrentHash != rewindHashMissing {
		t.Fatalf("文件缺失应记 missing：%+v", u)
	}
}

// TestTurnBackupCompensation 失败注入：第二目标写失败 → 逆序恢复，文件回到
// 应用前；日志删、无 reverted；权限恢复后可撤。
func TestTurnBackupCompensation(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root 不受目录权限约束")
	}
	patch := "*** Begin Patch\n*** Update File: project/d1/f1.txt\n@@\n-v1\n+v1-changed\n*** Update File: project/d2/f2.txt\n@@\n-v2\n+v2-changed\n*** End Patch"
	m, st, s, real := newBackupManager(t, &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(toolCalls(tcOf("c1", "apply_patch", tbPatchArgs(t, patch))))
			return
		}
		send(textMsg("完成"))
	}}, &TurnBackupConfig{})
	tbWriteFile(t, filepath.Join(real, "d1", "f1.txt"), "v1\n")
	tbWriteFile(t, filepath.Join(real, "d2", "f2.txt"), "v2\n")
	m.Run(context.Background(), s, "改两个目录", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	id := tbBackups(s)[0].ID
	if err := os.Chmod(filepath.Join(real, "d2"), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(real, "d2"), 0o755) })
	res, err := m.ApplyRewind(s.SID, id)
	if err != nil || res.Applied || !strings.Contains(res.Response, "已按补偿日志恢复原状") {
		_ = os.Chmod(filepath.Join(real, "d2"), 0o755)
		t.Fatalf("失败应补偿并如实返回：%v %+v", err, res)
	}
	if got := tbReadFile(t, filepath.Join(real, "d1", "f1.txt")); got != "v1-changed\n" {
		t.Fatalf("补偿后 f1 应回到应用前：%q", got)
	}
	des, _ := os.ReadDir(tbDir(st, s.SID))
	for _, d := range des {
		if strings.HasPrefix(d.Name(), journalPrefix) {
			t.Fatalf("补偿成功后日志应删，实得 %v", des)
		}
	}
	if tbEventIdx(s, contract.EvTurnBackupReverted) >= 0 {
		t.Fatal("失败不应记 reverted")
	}
	_ = os.Chmod(filepath.Join(real, "d2"), 0o755)
	res, err = m.ApplyRewind(s.SID, id)
	if err != nil || !res.Applied {
		t.Fatalf("权限恢复后应可撤：%v %+v", err, res)
	}
	if tbReadFile(t, filepath.Join(real, "d1", "f1.txt")) != "v1\n" || tbReadFile(t, filepath.Join(real, "d2", "f2.txt")) != "v2\n" {
		t.Fatal("撤销后两文件应回到写前")
	}
}

// TestTurnBackupJournalRecovery 应用中途崩溃的残留补偿日志：下次进入备份面
// 先按日志恢复。
func TestTurnBackupJournalRecovery(t *testing.T) {
	m, st, s, real := newBackupManager(t, &scriptedModel{onStream: addFileTurn(t, "project/y.txt")}, &TurnBackupConfig{})
	m.Run(context.Background(), s, "写 y", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	id := tbBackups(s)[0].ID
	x := filepath.Join(real, "x.txt")
	tbWriteFile(t, x, "half-applied\n")
	journal := filepath.Join(tbDir(st, s.SID), journalPrefix+"deadbeef")
	if err := writeAtomic(filepath.Join(journal, "0000.bin"), []byte("original\n")); err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal([]string{x})
	if err := writeAtomic(filepath.Join(journal, journalTargets), data); err != nil {
		t.Fatal(err)
	}
	res, err := m.ApplyRewind(s.SID, id)
	if err != nil || !res.Applied {
		t.Fatalf("撤销应成功：%v %+v", err, res)
	}
	if tbReadFile(t, x) != "original\n" {
		t.Fatal("残留补偿日志应先把 X 恢复")
	}
	if _, err := os.Stat(journal); err == nil {
		t.Fatal("恢复后日志应删")
	}
}

// TestTurnBackupStopFinalizes 用户停止的轮同样定稿（drive 对停止返回空
// endState——定稿点在 interruptUnlessStopped，先于 error 事件）。
func TestTurnBackupStopFinalizes(t *testing.T) {
	slow, _ := tools.InferTool("slow_tool", "慢桩", func(ctx context.Context, _ struct{}) (map[string]any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	m, _, s, _ := newBackupManager(t, &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(toolCalls(tcOf("c1", "apply_patch", tbPatchArgs(t, tbPatch("project/s.txt", "s"))), tcOf("c2", "slow_tool", `{}`)))
			return
		}
		send(textMsg("完成"))
	}}, &TurnBackupConfig{}, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{slow} }
	})
	go m.Run(context.Background(), s, "写后慢", nil, func(session.Event) {})
	waitFor(t, "apply_patch 已写（慢工具在跑）", func() bool { return len(eventsNamed(s, contract.EvToolResult)) > 0 })
	s.CancelRun()
	waitFor(t, "父轮收束", func() bool { return s.StateOf() != session.StateRunning })
	waitTitleFlight(t, s)
	evs := tbBackups(s)
	if len(evs) != 1 {
		t.Fatalf("被停止的轮应有一份 turn_backup：%v", namesOf(s.SnapshotEvents()))
	}
	if i, j := tbEventIdx(s, contract.EvTurnBackup), tbEventIdx(s, contract.EvError); i < 0 || j < 0 || i > j {
		t.Fatalf("turn_backup 应先于 error 事件：%d vs %d", i, j)
	}
	if p := tbItems(t, evs[0])["project/s.txt"]; p.WriteCount != 1 {
		t.Fatalf("s.txt 应在备份里：%+v", p)
	}
}

// TestTurnBackupApprovalTimeoutFinalizes 挂起到点即轮终：挂起前已发生的写
// 由此次定稿（先于超时事件）。
func TestTurnBackupApprovalTimeoutFinalizes(t *testing.T) {
	old := approvalTimeout
	approvalTimeout = 100 * time.Millisecond
	t.Cleanup(func() { approvalTimeout = old })
	m, _, s, _ := newBackupManager(t, &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		send(toolCalls(tcOf("c1", "apply_patch", tbPatchArgs(t, tbPatch("project/t.txt", "t"))), tcOf("c2", "write_tool", `{}`)))
	}}, &TurnBackupConfig{}, func(o *Options) {
		o.Tools = func(SessionBrief) []contract.Tool { return []contract.Tool{tbWriteTool()} }
		o.Approval = hitl.ApprovalConfig{WriteTools: map[string]bool{"write_tool": true}}
	})
	m.Run(context.Background(), s, "写后挂起", nil, func(session.Event) {})
	t.Cleanup(func() { stopApprovalTimer(s.SID) })
	waitFor(t, "挂起超时翻终态", func() bool { return s.StateOf() == session.StateEnded })
	evs := tbBackups(s)
	if len(evs) != 1 {
		t.Fatalf("超时轮应有一份 turn_backup：%v", namesOf(s.SnapshotEvents()))
	}
	if i, j := tbEventIdx(s, contract.EvTurnBackup), tbEventIdx(s, contract.EvApprovalTimeout); i < 0 || j < 0 || i > j {
		t.Fatalf("turn_backup 应先于 approval_timeout：%d vs %d", i, j)
	}
}

// TestTurnBackupWipedWorkspace 非项目会话：轮末工作区被清——备份仍在、预览
// 如实报 external_modified(missing)（逐轮回退对项目会话 / Keep 子区有意义）。
func TestTurnBackupWipedWorkspace(t *testing.T) {
	m := newTestManagerOn(t, tstore.New(t.TempDir()), func(o *Options) {
		o.NewModel = factoryOf(&scriptedModel{onStream: addFileTurn(t, "scratch.txt")})
		o.TurnBackup = &TurnBackupConfig{}
	})
	s := m.Registry().Create("张三", "非项目", "manual", contract.UserPrefs{Model: "p/m"})
	s.SetState(session.StateRunning)
	m.Run(context.Background(), s, "写临时文件", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	evs := tbBackups(s)
	if len(evs) != 1 {
		t.Fatalf("应一份 turn_backup：%v", namesOf(s.SnapshotEvents()))
	}
	if _, err := os.Stat(filepath.Join(m.workspaceOf(s), "scratch.txt")); err == nil {
		t.Fatal("轮末工作区应已清")
	}
	pv, err := m.RewindPreview(s.SID, evs[0].ID)
	if err != nil || pv.CanApply || len(pv.UnsafeFiles) != 1 || pv.UnsafeFiles[0].CurrentHash != rewindHashMissing {
		t.Fatalf("被清的文件应如实报 missing：%v %+v", err, pv)
	}
}

// TestTurnBackupRetention 保留裁剪：超 MaxTurns 删最旧；被裁的备份查询报错。
func TestTurnBackupRetention(t *testing.T) {
	fm := &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n%2 == 1 {
			send(toolCalls(tcOf("c"+strconv.Itoa(n), "apply_patch", tbPatchArgs(t, tbPatch("project/f"+strconv.Itoa((n+1)/2)+".txt", "f")))))
			return
		}
		send(textMsg("完成"))
	}}
	m, st, s, _ := newBackupManager(t, fm, &TurnBackupConfig{MaxTurns: 2})
	for k := 1; k <= 3; k++ {
		m.Run(context.Background(), s, "第"+strconv.Itoa(k)+"轮", nil, func(session.Event) {})
		waitTitleFlight(t, s)
	}
	evs := tbBackups(s)
	if len(evs) != 3 {
		t.Fatalf("事件流应三份 turn_backup（事件不裁）：%d", len(evs))
	}
	infos := m.TurnBackups(s.SID)
	if len(infos) != 2 || infos[0].ID != evs[1].ID || infos[1].ID != evs[2].ID {
		t.Fatalf("盘面应只留最新两份：%+v", infos)
	}
	if _, err := os.Stat(filepath.Join(tbDir(st, s.SID), strconv.Itoa(evs[0].ID))); err == nil {
		t.Fatal("最旧的备份目录应已裁")
	}
	if _, err := m.TurnFileChanges(s.SID, evs[0].ID); err == nil {
		t.Fatal("被裁的备份查询应报错")
	}
	if _, err := m.RewindPreview(s.SID, evs[0].ID); err == nil {
		t.Fatal("被裁的备份预览应报错")
	}
}

// TestTurnBackupShellDiff 命令改动只取路径进摘要（ignored）；与工具交叉
// （无论先后）= unsupported（fail-closed：后映像或首写前映像未捕获）；扫描
// 超界放弃本次探测、界内可见。
func TestTurnBackupShellDiff(t *testing.T) {
	fm := &scriptedModel{}
	m, _, s, real := newBackupManager(t, fm, &TurnBackupConfig{ShellDiff: true})
	tbWriteFile(t, filepath.Join(real, "a.txt"), "a\n")
	lastID := func() int { evs := tbBackups(s); return evs[len(evs)-1].ID }

	// 剧本计数按轮内局部计（scriptedModel 的调用序跨轮累加）：每轮前几步逐个
	// 发工具调用，其后收口文本。
	turn := func(steps ...func(send func(*schema.Message))) func(int, func(*schema.Message)) {
		k := 0
		return func(_ int, send func(*schema.Message)) {
			if k < len(steps) {
				steps[k](send)
			} else {
				send(textMsg("完成"))
			}
			k++
		}
	}
	call := func(id, name, args string) func(send func(*schema.Message)) {
		return func(send func(*schema.Message)) { send(toolCalls(tcOf(id, name, args))) }
	}

	// ① 纯命令：新增 + 改动 → ignored、不可应用
	fm.onStream = turn(call("c1", "run_command", tbArgs(t, map[string]any{"command": "printf 'hi\\n' > project/b.txt && printf 'x' >> project/a.txt"})))
	m.Run(context.Background(), s, "跑命令", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	evs := tbBackups(s)
	if len(evs) != 1 {
		t.Fatalf("命令改动应进摘要：%v", namesOf(s.SnapshotEvents()))
	}
	byPath := tbItems(t, evs[0])
	if a := byPath["project/a.txt"]; a.ToolNames[0] != tbShellTool {
		t.Fatalf("命令改动的既有文件应进摘要：%+v", byPath)
	}
	if b := byPath["project/b.txt"]; b.ToolNames[0] != tbShellTool {
		t.Fatalf("命令新增的文件应进摘要：%+v", byPath)
	}
	pv, _ := m.RewindPreview(s.SID, lastID())
	if pv.CanApply || len(pv.IgnoredFiles) != 2 || len(pv.UnsafeFiles) != 0 {
		t.Fatalf("纯命令改动应全部列为 ignored 且不可应用：%+v", pv)
	}

	// ② 工具写后命令改：unsupported
	fm.onStream = turn(
		call("c1", "apply_patch", tbPatchArgs(t, tbPatch("project/m.txt", "m"))),
		call("c2", "run_command", tbArgs(t, map[string]any{"command": "printf 'by-shell' >> project/m.txt"})),
	)
	m.Run(context.Background(), s, "写后被命令改", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	pv, _ = m.RewindPreview(s.SID, lastID())
	if u := pv.UnsafeFiles; pv.CanApply || len(u) != 1 || u[0].Reason != RewindUnsupported || u[0].Path != "project/m.txt" || len(pv.IgnoredFiles) != 0 {
		t.Fatalf("工具写后命令改应 unsupported（fail-closed）：%+v", pv)
	}

	// ③ 命令先改、工具后写：本轮对该路径的首写出自命令——首写前映像未捕获，
	// 无从回退到轮前状态 → unsupported（fail-closed；末态以工具为准不改变这一点）
	tbWriteFile(t, filepath.Join(real, "n.txt"), "base\n")
	fm.onStream = turn(
		call("c1", "run_command", tbArgs(t, map[string]any{"command": "printf 'shell' > project/n.txt"})),
		call("c2", "apply_patch", tbPatchArgs(t, "*** Begin Patch\n*** Update File: project/n.txt\n@@\n-shell\n+by-tool\n*** End Patch")),
	)
	m.Run(context.Background(), s, "命令改后被工具写", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	id := lastID()
	if n := tbItems(t, tbBackups(s)[len(tbBackups(s))-1])["project/n.txt"]; n.ToolNames[0] != tbShellTool || n.ToolNames[1] != "apply_patch" {
		t.Fatalf("n.txt 应累计两工具：%+v", n)
	}
	pv, _ = m.RewindPreview(s.SID, id)
	if u := pv.UnsafeFiles; pv.CanApply || len(u) != 1 || u[0].Reason != RewindUnsupported || u[0].Path != "project/n.txt" || len(pv.IgnoredFiles) != 0 {
		t.Fatalf("命令先改工具后写应 unsupported（首写前映像未捕获）：%+v", pv)
	}

	// ④ 扫描超界：放弃本次探测（不出 ignored）
	m.Opt.TurnBackup.MaxScanFiles = 1 // 项目内已有多个文件——必超界
	fm.onStream = turn(call("c1", "run_command", tbArgs(t, map[string]any{"command": "printf 'z' > project/z.txt"})))
	before := len(tbBackups(s))
	m.Run(context.Background(), s, "超界", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if got := len(tbBackups(s)) - before; got != 0 {
		t.Fatalf("探测超界不应产生备份（命令改动不进摘要）：%d", got)
	}
	if _, err := os.Stat(filepath.Join(real, "z.txt")); err != nil {
		t.Fatal("对照：命令本身应已执行（z.txt 存在）")
	}
	// ⑤ 界放宽后同一条命令的改动可见
	m.Opt.TurnBackup.MaxScanFiles = 0 // 缺省 20000
	os.Remove(filepath.Join(real, "z.txt"))
	fm.onStream = turn(call("c1", "run_command", tbArgs(t, map[string]any{"command": "printf 'z' > project/z.txt"})))
	m.Run(context.Background(), s, "界内", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	if evs := tbBackups(s); len(evs)-before != 1 {
		t.Fatalf("界内命令改动应进摘要：%d", len(evs)-before)
	}
}

// TestTurnBackupPathTamperRejected 路径校验：清单被改成越界路径 / 目录真实
// 路径变化 → file_read_failed，整体不应用。
func TestTurnBackupPathTamperRejected(t *testing.T) {
	m, st, s, real := newBackupManager(t, &scriptedModel{onStream: addFileTurn(t, "project/p.txt")}, &TurnBackupConfig{})
	m.Run(context.Background(), s, "写 p", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	id := tbBackups(s)[0].ID
	mf := filepath.Join(tbDir(st, s.SID), strconv.Itoa(id), "manifest.json")
	var manifest backupManifest
	if data, err := os.ReadFile(mf); err != nil || json.Unmarshal(data, &manifest) != nil {
		t.Fatalf("读清单：%v", err)
	}
	manifest.Items[0].Path = "../../etc/evil"
	if data, err := json.Marshal(manifest); err != nil || writeAtomic(mf, data) != nil {
		t.Fatalf("写回清单：%v", err)
	}
	pv, err := m.RewindPreview(s.SID, id)
	if err != nil || pv.CanApply || len(pv.UnsafeFiles) != 1 || pv.UnsafeFiles[0].Reason != RewindFileReadFailed {
		t.Fatalf("越界路径应 file_read_failed：%v %+v", err, pv)
	}
	res, _ := m.ApplyRewind(s.SID, id)
	if res.Applied || tbReadFile(t, filepath.Join(real, "p.txt")) != "x\n" {
		t.Fatal("越界清单不得应用、文件不动")
	}
	manifest.Items[0].Path = "project/p.txt"
	manifest.Items[0].RealDir = filepath.Join(t.TempDir())
	if data, err := json.Marshal(manifest); err != nil || writeAtomic(mf, data) != nil {
		t.Fatalf("写回清单：%v", err)
	}
	pv, _ = m.RewindPreview(s.SID, id)
	if pv.CanApply || pv.UnsafeFiles[0].Reason != RewindFileReadFailed {
		t.Fatalf("目录真实路径变化应拒：%+v", pv)
	}
}

// TestTurnBackupUnreadableManifest 清单不可读 → 预览逐条 checkpoint_unreadable
// （不拖垮整次预览）、整体不可应用；明细查询报错；清单列表不收。
func TestTurnBackupUnreadableManifest(t *testing.T) {
	m, st, s, _ := newBackupManager(t, &scriptedModel{onStream: addFileTurn(t, "project/u.txt")}, &TurnBackupConfig{})
	m.Run(context.Background(), s, "写 u", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	id := tbBackups(s)[0].ID
	if err := os.WriteFile(filepath.Join(tbDir(st, s.SID), strconv.Itoa(id), "manifest.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	pv, err := m.RewindPreview(s.SID, id)
	if err != nil || pv.CanApply || len(pv.UnsafeFiles) != 1 || pv.UnsafeFiles[0].Reason != RewindCheckpointUnreadable {
		t.Fatalf("清单不可读应 checkpoint_unreadable：%v %+v", err, pv)
	}
	if res, err := m.ApplyRewind(s.SID, id); err != nil || res.Applied {
		t.Fatalf("清单不可读不得应用：%v %+v", err, res)
	}
	if _, err := m.TurnFileChanges(s.SID, id); err == nil {
		t.Fatal("明细查询应报错")
	}
	if len(m.TurnBackups(s.SID)) != 0 {
		t.Fatal("清单不可读的备份不进清单列表")
	}
}

// TestTurnBackupBinaryAndOversized 二进制（含 NUL）与超单文件上限的内容不
// 存——预览 unsupported_checkpoint；省略的内容不落盘。
func TestTurnBackupBinaryAndOversized(t *testing.T) {
	m, st, s, _ := newBackupManager(t, &scriptedModel{onStream: func(n int, send func(*schema.Message)) {
		if n == 1 {
			send(toolCalls(
				tcOf("c1", "edit_file", tbArgs(t, map[string]any{"file_path": "project/bin.txt", "old_string": "", "new_string": "a\x00b"})),
				tcOf("c2", "edit_file", tbArgs(t, map[string]any{"file_path": "project/big.txt", "old_string": "", "new_string": strings.Repeat("x", 40)})),
			))
			return
		}
		send(textMsg("完成"))
	}}, &TurnBackupConfig{MaxFileBytes: 16})
	m.Run(context.Background(), s, "建二进制与大文件", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	evs := tbBackups(s)
	if len(evs) != 1 {
		t.Fatalf("应一份 turn_backup：%v", namesOf(s.SnapshotEvents()))
	}
	pv, err := m.RewindPreview(s.SID, evs[0].ID)
	if err != nil || pv.CanApply || len(pv.UnsafeFiles) != 2 {
		t.Fatalf("二进制 / 超限应 unsupported：%v %+v", err, pv)
	}
	for _, u := range pv.UnsafeFiles {
		if u.Reason != RewindUnsupported {
			t.Fatalf("%s 应 unsupported_checkpoint，实得 %s", u.Path, u.Reason)
		}
	}
	raw, _ := os.ReadFile(filepath.Join(tbDir(st, s.SID), strconv.Itoa(evs[0].ID), "manifest.json"))
	if strings.Contains(string(raw), "xxxxxxxx") || strings.Contains(string(raw), `a\u0000b`) {
		t.Fatalf("省略的内容不得落盘：%s", raw)
	}
}

// TestTurnBackupStalePendingDiscarded 崩溃遗留的待定稿不并入下一人类轮。
func TestTurnBackupStalePendingDiscarded(t *testing.T) {
	m, st, s, _ := newBackupManager(t, &scriptedModel{onStream: addFileTurn(t, "project/fresh.txt")}, &TurnBackupConfig{})
	stale := contract.WriteReport{Path: "project/stale.txt", Abs: filepath.Join(m.workspaceOf(s), "project", "stale.txt"),
		Tool: "apply_patch", ExistedBefore: true, Before: "old\n", After: "new\n"}
	data, _ := json.Marshal(stale)
	if err := writeAtomic(filepath.Join(tbDir(st, s.SID), "pending", "000000000000-stale.json"), data); err != nil {
		t.Fatal(err)
	}
	m.Run(context.Background(), s, "新一轮", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	evs := tbBackups(s)
	if len(evs) != 1 {
		t.Fatalf("应一份 turn_backup：%v", namesOf(s.SnapshotEvents()))
	}
	if _, has := tbItems(t, evs[0])["project/stale.txt"]; has {
		t.Fatal("崩溃遗留的待定稿不得并入新一轮")
	}
	if _, has := tbItems(t, evs[0])["project/fresh.txt"]; !has {
		t.Fatal("本轮的写应在备份里")
	}
}

// TestTurnBackupOffZeroChange 开关关：零事件、零写盘（会话目录下无
// turn-backups）、查询为空、预览报错。
func TestTurnBackupOffZeroChange(t *testing.T) {
	m, st, s, _ := newBackupManager(t, &scriptedModel{onStream: addFileTurn(t, "project/off.txt")}, nil)
	m.Run(context.Background(), s, "关着写", nil, func(session.Event) {})
	waitTitleFlight(t, s)
	for _, n := range []string{contract.EvTurnBackup, contract.EvTurnBackupReverted} {
		if evs := eventsNamed(s, n); len(evs) != 0 {
			t.Fatalf("开关关：不得有 %s，实得 %d", n, len(evs))
		}
	}
	if _, err := os.Stat(tbDir(st, s.SID)); !os.IsNotExist(err) {
		t.Fatalf("开关关：不得有 turn-backups 目录：%v", err)
	}
	if out := m.TurnBackups(s.SID); out != nil {
		t.Fatalf("开关关：查询应空：%+v", out)
	}
	if _, err := m.RewindPreview(s.SID, 1); err == nil {
		t.Fatal("开关关：预览应报错")
	}
}
