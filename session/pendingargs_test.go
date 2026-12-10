package session

// 挂起项入参映射（pendingArgs）生命周期白盒回归——设计件
// findings/2026-12-11-args-grant-source-design.md。与 pendingTools 同生命周期：
// 登记 / 快照是副本 / 三处清挂起点一并清空 / 随记录落盘并在重启续接后带回 /
// 只在挂起期间在盘上 / 升级前的记录（有 pending_tools、无 pending_args）读出
// 空、不报错。端到端（泵登记、续流、超时、事件面）在 engine 包。

import (
	"encoding/json"
	"path"
	"reflect"
	"testing"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/internal/tstore"
)

var pendingArgsFixture = map[string]string{"i1": `{"path":"a.md"}`, "i2": `{"path":"b.md"}`}

// newPendingSession 处于「审批挂起」态的会话（两项挂起项，工具名与入参都已
// 登记），返回注册表与会话。
func newPendingSession(t *testing.T) (*Registry, *Session) {
	t.Helper()
	reg := NewRegistry(tstore.New(t.TempDir()))
	s := reg.Create("张三", "任务", "manual", contract.UserPrefs{})
	s.SetPendingApproval("app1")
	s.SetPendingItems([]string{"i1", "i2"})
	s.SetPendingItemTools(map[string]string{"i1": "write_a", "i2": "write_b"})
	s.SetPendingItemArgs(pendingArgsFixture)
	return reg, s
}

// readSessionDoc 盘上 session.json 的顶层键值（落盘形态的断言面）。
func readSessionDoc(t *testing.T, reg *Registry, s *Session) map[string]json.RawMessage {
	t.Helper()
	data, ok := reg.Store().ReadUserTreeFile(s.Owner, path.Join("sessions", s.SID, "session.json"))
	if !ok {
		t.Fatal("夹具自检：session.json 应在盘上")
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("session.json 应是合法 JSON：%v", err)
	}
	return doc
}

// TestPendingItemArgsSnapshotIsCopy 登记 → 快照同值；快照是副本（调用方改它
// 影响不到会话域）。
func TestPendingItemArgsSnapshotIsCopy(t *testing.T) {
	_, s := newPendingSession(t)
	got := s.PendingItemArgs()
	if !reflect.DeepEqual(got, pendingArgsFixture) {
		t.Fatalf("快照应与登记一致：实得 %v", got)
	}
	got["i1"] = "改坏了"
	delete(got, "i2")
	if got := s.PendingItemArgs(); !reflect.DeepEqual(got, pendingArgsFixture) {
		t.Fatalf("快照应是副本（改快照影响不到会话域），实得 %v", got)
	}
}

// TestPendingItemArgsClearedWithPending 三处清挂起点都清入参映射（与工具
// 映射同步）：SetPendingApproval 空清挂起 / ClearPendingIf 超时清挂起 /
// BeginResume 续流抢占。漏一处 = 陈旧入参——下一张卡决议时可能拿到上一张
// 卡的入参，且挂起结束后入参原文仍留在盘上。
func TestPendingItemArgsClearedWithPending(t *testing.T) {
	for _, tc := range []struct {
		name  string
		clear func(*Session) bool
	}{
		{"SetPendingApproval 空清挂起", func(s *Session) bool { s.SetPendingApproval(""); return true }},
		{"ClearPendingIf 超时清挂起", func(s *Session) bool { _, ok := s.ClearPendingIf("app1"); return ok }},
		{"BeginResume 续流抢占", func(s *Session) bool { return s.BeginResume() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, s := newPendingSession(t)
			if got := len(s.PendingItemArgs()); got != 2 {
				t.Fatalf("夹具自检：应有两项入参，实得 %d 项", got)
			}
			if !tc.clear(s) {
				t.Fatal("夹具自检：清挂起应成功")
			}
			if got := s.PendingItemArgs(); len(got) != 0 {
				t.Fatalf("清挂起后入参映射应清空，实得 %v", got)
			}
			if got := s.PendingItemTools(); len(got) != 0 {
				t.Fatalf("清挂起后工具映射应同步清空，实得 %v", got)
			}
		})
	}
}

// TestPendingItemArgsPersistAcrossReattach 随会话记录落盘、重启续接后带回
// （与工具映射同在）。
func TestPendingItemArgsPersistAcrossReattach(t *testing.T) {
	reg, s := newPendingSession(t)
	reg.Persist(s)
	s2 := NewRegistry(reg.Store()).Reattach("张三", s.SID)
	if s2 == nil {
		t.Fatal("Reattach 应续接挂起中的会话")
	}
	if st := s2.StateOf(); st != StatePendingApproval {
		t.Fatalf("夹具自检：续接后应仍在挂起态，实得 %s", st)
	}
	if got := s2.PendingItemArgs(); !reflect.DeepEqual(got, pendingArgsFixture) {
		t.Fatalf("重启续接后挂起项入参应带回，实得 %v", got)
	}
	if got := s2.PendingItemTools(); !reflect.DeepEqual(got, s.PendingItemTools()) {
		t.Fatalf("夹具自检：工具映射应一并带回，实得 %v", got)
	}
}

// TestPendingItemArgsLegacyRecord 升级前的记录（挂起项工具映射在、没有
// pending_args 键）读出入参映射为空、不报错——工具映射照旧带回。
func TestPendingItemArgsLegacyRecord(t *testing.T) {
	reg, s := newPendingSession(t)
	reg.Persist(s)
	doc := readSessionDoc(t, reg, s)
	if _, has := doc["pending_args"]; !has {
		t.Fatal("夹具自检：挂起期记录应带 pending_args 键")
	}
	delete(doc, "pending_args") // 改写成升级前的记录形态
	data, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	if err := reg.Store().WriteUserTreeFile(s.Owner, path.Join("sessions", s.SID, "session.json"), data); err != nil {
		t.Fatal(err)
	}
	s2 := NewRegistry(reg.Store()).Reattach("张三", s.SID)
	if s2 == nil {
		t.Fatal("Reattach 应续接挂起中的会话")
	}
	if got := len(s2.PendingItemTools()); got != 2 {
		t.Fatalf("旧记录的工具映射应照旧带回，实得 %v", s2.PendingItemTools())
	}
	if got := s2.PendingItemArgs(); len(got) != 0 {
		t.Fatalf("旧记录没有入参映射，应读出空、不报错，实得 %v", got)
	}
}

// TestPendingItemArgsOnDiskOnlyWhilePending 入参原文只在挂起期间在盘上：挂起
// 期的记录带 pending_args；续流收束后再落盘就不带了。
func TestPendingItemArgsOnDiskOnlyWhilePending(t *testing.T) {
	reg, s := newPendingSession(t)
	reg.Persist(s)
	if _, has := readSessionDoc(t, reg, s)["pending_args"]; !has {
		t.Fatal("挂起期的会话记录应带 pending_args（重启续接后决议仍要拿得到入参）")
	}
	if !s.BeginResume() {
		t.Fatal("夹具自检：续流抢占应成功")
	}
	reg.Persist(s)
	if _, has := readSessionDoc(t, reg, s)["pending_args"]; has {
		t.Fatal("挂起结束后入参原文不应再留在盘上")
	}
}
