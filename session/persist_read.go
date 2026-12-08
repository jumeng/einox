package session

// 持久会话只读检索面（recall 拉通道的数据底座，2026-08-29 三通道记忆设计
// §1.1）：复用既有落盘真源 users/<op>/sessions/<sid>/
// session.json，零第二存储、零同步。只暴露轻字段 + 续聊历史投影——不含
// Events 原始流（脱敏隔层：检索/深读到的是摘要与消息文本，非事件载荷）。
//
// fs 前提与 Sweeper 相同（UserTreeDir 为用户域绝对路径，仓内既有 os 直接
// 操作先例）；ListPersistedRecent 按 session.json 修改时间排序，绕开「必须
// 全量解析才能拿到 UpdatedAt」的成本（V2 轻字段前置流式解析的升级位见设计
// 文档 §5）。

import (
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/cloudwego/eino/schema"
)

// ListPersistedRecent 最近的 n 个持久会话 sid（按 session.json 修改时间降序；
// 无记录文件或不可读的目录跳过）。n ≤0 返回空。子会话不列（D12：子代理
// 过程不是「历史会话」，进检索面既污染结果也挤占扫描额度）——自新往旧取够
// n 个非子会话为止。
func ListPersistedRecent(st Store, owner string, n int) []string {
	if n <= 0 {
		return nil
	}
	dir := filepath.Join(st.UserTreeDir(owner), "sessions")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	type ent struct {
		sid string
		mod time.Time
	}
	found := make([]ent, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if fi, err := os.Stat(filepath.Join(dir, e.Name(), "session.json")); err == nil {
			found = append(found, ent{sid: e.Name(), mod: fi.ModTime()})
		}
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].mod.After(found[j].mod) })
	out := make([]string, 0, min(n, len(found)))
	for _, e := range found {
		if len(out) >= n {
			break
		}
		if isChildRecord(st, owner, e.sid) {
			continue
		}
		out = append(out, e.sid)
	}
	return out
}

// isChildRecord 盘面记录是否子会话（检索面排除用——只看顶层 kind 键）。
func isChildRecord(st Store, owner, sid string) bool {
	rec, ok := readSessionRecord(st, owner, sid)
	return ok && rec.Kind == KindSubagent
}

// PersistedDigest 持久会话检索视图（轻字段 + 续聊历史——多模态在落盘时已
// 拍平为文本）。
type PersistedDigest struct {
	SID       string
	Title     string
	Task      string
	Summary   string
	State     string
	UpdatedAt time.Time
	Messages  []*schema.Message
}

// ReadPersisted 读单个持久会话的检索视图（不存在/损坏 = ok=false 不报错——
// 检索面容忍缺页，调用方跳过即可）。
func ReadPersisted(st Store, owner, sid string) (PersistedDigest, bool) {
	rec, ok := readSessionRecord(st, owner, sid)
	if !ok || rec.Kind == KindSubagent {
		return PersistedDigest{}, false // 缺页容忍同款：子会话不进检索面（深读同拒）
	}
	return PersistedDigest{
		SID: rec.SID, Title: rec.Title, Task: rec.Task, Summary: rec.Summary,
		State: rec.State, UpdatedAt: rec.UpdatedAt, Messages: rec.Messages,
	}, true
}
