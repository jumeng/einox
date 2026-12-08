package session

// 子代理子会话回归（D12——findings/2026-12-08-subagent-sessions-design.md
// §5–§7）：专用构造路径、列表 / 搜索 / 辅助对话清单排除、启动恢复跳过、
// TTL 随父不随己、级联删除（内存与盘面两路）、检索面排除。

import (
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/internal/tstore"
)

func sessionPath(st *tstore.Store, owner, sid string) string {
	return filepath.Join(st.UserTreeDir(owner), "sessions", sid, "session.json")
}

// backdateOnDisk 把盘面记录的 updated_at 改成 8 天前（已过期；mkDiskSession
// 同款相对时间——写死日历日期会随时间漂移）。
func backdateOnDisk(t *testing.T, st *tstore.Store, owner, sid string) {
	t.Helper()
	data, ok := st.ReadUserTreeFile(owner, path.Join("sessions", sid, "session.json"))
	if !ok {
		t.Fatalf("盘面记录不存在：%s", sid)
	}
	var rec map[string]any
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatal(err)
	}
	rec["updated_at"] = time.Now().Add(-8 * 24 * time.Hour).UTC().Format(time.RFC3339)
	out, _ := json.Marshal(rec)
	if err := st.WriteUserTreeFile(owner, path.Join("sessions", sid, "session.json"), out); err != nil {
		t.Fatal(err)
	}
}

func mkChild(t *testing.T, reg *Registry, owner, parentSID string) *Session {
	t.Helper()
	c := reg.CreateChild(owner, parentSID, "勘察仓库", contract.UserPrefs{Model: "p/m", Mode: contract.ModeAuto})
	c.SetState(StateRunning)
	c.Record(contract.EvUserMessage, contract.UserMsg{Text: `{"task":"勘察仓库"}`})
	reg.Persist(c)
	// 父流的生命周期事件（引擎 beginChild 所记）——父过期时子会话随删的清单源
	if p, ok := reg.Get(parentSID); ok {
		p.Record(contract.EvSubagentSpawned, contract.SubagentSpawned{ChildSessionID: c.SID, AgentID: "sp1"})
		reg.Persist(p)
	}
	return c
}

// TestCreateChildKindAndExclusion 构造路径（kind / 父 / 不继承历史 / 不触发
// 清道夫）与列表 / 搜索 / SidesOf 排除——内存与盘面两路。
func TestCreateChildKindAndExclusion(t *testing.T) {
	st := tstore.New(t.TempDir())
	reg := NewRegistry(st)
	parent := reg.Create("张三", "父任务", "plan", contract.UserPrefs{Model: "p/m"})
	reg.Persist(parent)

	c := mkChild(t, reg, "张三", parent.SID)
	if c.KindOf() != KindSubagent || c.ParentOf() != parent.SID || c.TitleOf() != "勘察仓库" {
		t.Fatalf("子会话种类 / 父 / 标题不符：%s / %s / %q", c.KindOf(), c.ParentOf(), c.TitleOf())
	}
	if len(c.CloneHistory()) != 0 {
		t.Fatal("子会话不继承历史")
	}
	if reg.CreateChild("张三", parent.SID, "x", contract.UserPrefs{Model: "p/m"}).SID == c.SID {
		t.Fatal("子会话 sid 应唯一")
	}
	// 内存路：List / Search / ListAll / SidesOf
	if items := reg.List("张三"); len(items) != 1 || items[0].SID != parent.SID {
		t.Fatalf("List 应只含父：%+v", items)
	}
	if items := reg.Search("张三", "勘察仓库"); len(items) != 0 {
		t.Fatalf("Search 不应命中子会话的任务文本：%+v", items)
	}
	if items := reg.ListAll(); len(items) != 1 || items[0].Kind != "" {
		t.Fatalf("ListAll 应只含父且普通会话不带 kind：%+v", items)
	}
	if sides := reg.SidesOf("张三", parent.SID); len(sides) != 0 {
		t.Fatalf("子会话不得被当成辅助对话：%v", sides)
	}
	// 盘面：kind 落盘、父记录无 kind（零字节增量）
	raw, _ := os.ReadFile(sessionPath(st, "张三", c.SID))
	var probe struct {
		Kind      string `json:"kind"`
		ParentSID string `json:"parent_sid"`
	}
	if json.Unmarshal(raw, &probe) != nil || probe.Kind != "subagent" || probe.ParentSID != parent.SID {
		t.Fatalf("盘面应带 kind=subagent 与 parent_sid：%s", raw)
	}
	if praw, _ := os.ReadFile(sessionPath(st, "张三", parent.SID)); string(praw) == "" || containsKey(praw, "kind") {
		t.Fatalf("普通会话盘面不得带 kind 键：%s", praw)
	}
	// 冷注册表（只读盘面）：同样排除
	cold := NewRegistry(st)
	if items := cold.List("张三"); len(items) != 1 || items[0].SID != parent.SID {
		t.Fatalf("盘面 List 应只含父：%+v", items)
	}
	if items := cold.Search("张三", "勘察仓库"); len(items) != 0 {
		t.Fatalf("盘面 Search 不应命中子会话：%+v", items)
	}
	if items := cold.ListAll(); len(items) != 1 {
		t.Fatalf("盘面 ListAll 应只含父：%+v", items)
	}
	if sides := cold.SidesOf("张三", parent.SID); len(sides) != 0 {
		t.Fatalf("盘面 SidesOf 不得把子会话当辅助对话：%v", sides)
	}
	// Reattach 还原种类；子会话不可作 Side / Fork 源
	c2 := cold.Reattach("张三", c.SID)
	if c2 == nil || c2.KindOf() != KindSubagent || c2.ParentOf() != parent.SID {
		t.Fatalf("Reattach 应还原子会话种类：%+v", c2)
	}
	if cold.Side("张三", c.SID) != nil || cold.Fork("张三", c.SID) != nil {
		t.Fatal("子会话不可作为 Side / Fork 源")
	}
	// 检索面：recall 的轻读排除
	recent := ListPersistedRecent(st, "张三", 1)
	if len(recent) != 1 || recent[0] != parent.SID {
		t.Fatalf("ListPersistedRecent 应跳过子会话取到父：%v", recent)
	}
	if _, ok := ReadPersisted(st, "张三", c.SID); ok {
		t.Fatal("ReadPersisted 对子会话应返回缺页")
	}
}

func containsKey(b []byte, key string) bool {
	var m map[string]any
	return json.Unmarshal(b, &m) == nil && func() bool { _, has := m[key]; return has }()
}

// TestRecoverInterruptedSkipsChildren 启动孤儿清理跳过子会话：盘面保持
// running、不追加 error 事件（lost 靠「无终态 + 不在册」合成）；普通会话照旧
// 翻 error（对照）。
func TestRecoverInterruptedSkipsChildren(t *testing.T) {
	st := tstore.New(t.TempDir())
	reg := NewRegistry(st)
	parent := reg.Create("张三", "父", "plan", contract.UserPrefs{Model: "p/m"})
	plain := reg.Create("张三", "普通", "plan", contract.UserPrefs{Model: "p/m"})
	plain.SetState(StateRunning)
	reg.Persist(parent)
	reg.Persist(plain)
	c := mkChild(t, reg, "张三", parent.SID)

	if fixed := reg.RecoverInterrupted(); fixed != 1 {
		t.Fatalf("应只翻普通会话（1），实得 %d", fixed)
	}
	raw, _ := os.ReadFile(sessionPath(st, "张三", c.SID))
	var rec struct {
		State  string `json:"state"`
		Events []struct {
			Event string `json:"event"`
		} `json:"events"`
	}
	if json.Unmarshal(raw, &rec) != nil || rec.State != "running" || len(rec.Events) != 1 {
		t.Fatalf("子记录应原样（running、仅 user_message）：%s", raw)
	}
}

// TestSweeperChildFollowsParent TTL 随父不随己：父记录仍在——子会话即便
// 自身久未更新也不清；父过期——随父整删；父记录已不在的孤儿——按己 TTL 回收。
func TestSweeperChildFollowsParent(t *testing.T) {
	st := tstore.New(t.TempDir())
	reg := NewRegistry(st)
	// ① 活父 + 陈旧子：不清
	parent := reg.Create("张三", "活父", "plan", contract.UserPrefs{Model: "p/m"})
	reg.Persist(parent)
	c := mkChild(t, reg, "张三", parent.SID)
	c.SetState(StateEnded)
	reg.Persist(c)
	backdateOnDisk(t, st, "张三", c.SID)
	if n := NewSweeper(st, reg).RunOnce(time.Now()); n != 0 {
		t.Fatalf("父仍在时不得清子会话，实得 %d", n)
	}
	if _, ok := reg.Get(c.SID); !ok {
		t.Fatal("子会话应仍在内存")
	}
	if _, err := os.Stat(sessionPath(st, "张三", c.SID)); err != nil {
		t.Fatal("子会话盘面应仍在")
	}
	// ② 父过期：随父整删（含内存摘除）
	backdateOnDisk(t, st, "张三", parent.SID)
	if n := NewSweeper(st, reg).RunOnce(time.Now()); n != 2 {
		t.Fatalf("父过期应连同子会话清 2 个，实得 %d", n)
	}
	if _, ok := reg.Get(c.SID); ok {
		t.Fatal("子会话应随父摘除内存")
	}
	if _, err := os.Stat(filepath.Join(st.UserTreeDir("张三"), "sessions", c.SID)); err == nil {
		t.Fatal("子会话目录应随父整删")
	}
	// ③ 孤儿子（父记录不在）：按己 TTL 回收
	p2 := reg.Create("张三", "将删的父", "plan", contract.UserPrefs{Model: "p/m"})
	reg.Persist(p2)
	c2 := mkChild(t, reg, "张三", p2.SID)
	c2.SetState(StateEnded)
	reg.Persist(c2)
	if err := st.RemoveUserTree("张三", path.Join("sessions", p2.SID)); err != nil {
		t.Fatal(err)
	}
	backdateOnDisk(t, st, "张三", c2.SID)
	if n := NewSweeper(st, reg).RunOnce(time.Now()); n != 1 {
		t.Fatalf("孤儿子会话过期应回收，实得 %d", n)
	}
	// ④ 孤儿子未过期：保留
	p3 := reg.Create("张三", "父三", "plan", contract.UserPrefs{Model: "p/m"})
	reg.Persist(p3)
	c3 := mkChild(t, reg, "张三", p3.SID)
	_ = st.RemoveUserTree("张三", path.Join("sessions", p3.SID))
	if n := NewSweeper(st, reg).RunOnce(time.Now()); n != 0 {
		t.Fatalf("未过期的孤儿子会话不应清，实得 %d", n)
	}
	if _, ok := reg.Get(c3.SID); !ok {
		t.Fatal("未过期的孤儿子会话应仍在")
	}
}

// TestDeleteCascadesChildrenOnDisk 冷父（不在内存）删除：盘面扫描级联清子。
func TestDeleteCascadesChildrenOnDisk(t *testing.T) {
	st := tstore.New(t.TempDir())
	reg := NewRegistry(st)
	parent := reg.Create("张三", "冷父", "plan", contract.UserPrefs{Model: "p/m"})
	side := reg.Side("张三", parent.SID)
	reg.Persist(parent)
	c := mkChild(t, reg, "张三", parent.SID)

	cold := NewRegistry(st) // 模拟重启后：父与子都不在内存
	cold.Delete("张三", parent.SID)
	for _, sid := range []string{parent.SID, c.SID, side.SID} {
		if _, err := os.Stat(filepath.Join(st.UserTreeDir("张三"), "sessions", sid)); err == nil {
			t.Fatalf("级联删除应清 %s", sid)
		}
	}
	// 对照：别的父的子会话不受影响
	other := reg.Create("李四", "另一个父", "plan", contract.UserPrefs{Model: "p/m"})
	reg.Persist(other)
	oc := mkChild(t, reg, "李四", other.SID)
	NewRegistry(st).Delete("张三", "不存在的父")
	if _, err := os.Stat(filepath.Join(st.UserTreeDir("李四"), "sessions", oc.SID)); err != nil {
		t.Fatal("他人子会话不应被误删")
	}
}

// TestSideListedWithKind side 的列表项带 kind=side 与 parent_sid（存量记录
// 无 kind 键，按 parent_sid 判别）；子会话的 kind 不外露到列表。
func TestSideListedWithKind(t *testing.T) {
	st := tstore.New(t.TempDir())
	reg := NewRegistry(st)
	parent := reg.Create("张三", "父", "plan", contract.UserPrefs{Model: "p/m"})
	side := reg.Side("张三", parent.SID)
	reg.Persist(parent)
	reg.Persist(side)
	check := func(items []SessionListItem) {
		t.Helper()
		bySID := map[string]SessionListItem{}
		for _, it := range items {
			bySID[it.SID] = it
		}
		if s := bySID[side.SID]; s.Kind != KindSide || s.ParentSID != parent.SID {
			t.Fatalf("side 列表项应带 kind=side 与 parent_sid：%+v", s)
		}
		if p := bySID[parent.SID]; p.Kind != "" || p.ParentSID != "" {
			t.Fatalf("普通会话不带 kind / parent_sid：%+v", p)
		}
	}
	check(reg.List("张三"))
	check(NewRegistry(st).List("张三")) // 盘面路（存量 side 记录无 kind）
}
