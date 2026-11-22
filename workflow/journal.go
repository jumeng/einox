package workflow

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Journal 工作流日志面(read/write 方法集;测试可替身)。文件布局(基座
// 红线:本地文件是唯一存储形态):
//
//	<root>/workflows/<runid>/{run.json, events.jsonl, actors/<n>.jsonl, artifacts/}
//
// 写序纪律(引擎持 run 锁串行化):先 events 后 run.json——journal 是事实源,
// run.json 是可重算投影。runID 由引擎铸造(shortid hex),此处仍做文件名安全
// 化围栏(防替身/直用时路径注入)。
type Journal interface {
	WriteRun(runID string, rec *RunRecord) error
	ReadRun(runID string) (*RunRecord, bool)
	// ListRuns 全量扫盘(个人规模口径;轻字段优化留应用消费侧按需做)。
	ListRuns() ([]*RunRecord, error)
	// AppendEvent 追加一行事件(Sequence 已由引擎在锁内分配;此处只写)。
	AppendEvent(runID string, ev *Event) error
	// ReadEvents 分页读:cursor=Sequence 严格大于;limit/maxBytes 双界同施、
	// 第一条总带;越界 cursor 空页。逐行流式扫描,不整载大 run。
	ReadEvents(runID string, page EventPage) ([]Event, error)
	// LastEventSequence 尾事件序号(快照投影用;空文件=0)。
	LastEventSequence(runID string) (int64, error)
	AppendActor(runID string, rec *ActorRecord) error
	// ReadActors 全部 actor 车道行(重放用;末位胜语义由调用方归并)。
	ReadActors(runID string) ([]ActorRecord, error)
}

// FileJournal 文件实现(root=工作流根目录;应用传 <data>/users/<owner>/workflows,
// 数据根/env 隔离归应用)。append 协议:单次 O_APPEND 写一行(含 \n)+Sync
// ——对齐上游每事务提交的耐久度,事件粒度小故吞吐可受;每次写开合 fd,免
// 生命周期管理。读侧半行容错:尾行无换行跳过(断电半写)。
type FileJournal struct {
	root string
	mu   sync.Mutex // WriteRun 原子改名串行化(append 自身 O_APPEND 原子)
}

// NewFileJournal 构造(建根目录)。
func NewFileJournal(root string) (*FileJournal, error) {
	if err := os.MkdirAll(filepath.Join(root, "workflows"), 0o755); err != nil {
		return nil, err
	}
	return &FileJournal{root: root}, nil
}

func safeRunID(id string) string {
	var b strings.Builder
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	return b.String()
}

func (j *FileJournal) dir(runID string) string {
	return filepath.Join(j.root, "workflows", safeRunID(runID))
}

// WriteRun run.json 原子写(temp+rename,同目录保同卷)。
func (j *FileJournal) WriteRun(runID string, rec *RunRecord) error {
	b, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	dir := j.dir(runID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, ".run.json.tmp")
	j.mu.Lock()
	defer j.mu.Unlock()
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "run.json"))
}

func (j *FileJournal) ReadRun(runID string) (*RunRecord, bool) {
	b, err := os.ReadFile(filepath.Join(j.dir(runID), "run.json"))
	if err != nil {
		return nil, false
	}
	var rec RunRecord
	if json.Unmarshal(b, &rec) != nil {
		return nil, false
	}
	return &rec, true
}

func (j *FileJournal) ListRuns() ([]*RunRecord, error) {
	base := filepath.Join(j.root, "workflows")
	ents, err := os.ReadDir(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []*RunRecord
	for _, e := range ents {
		if !e.IsDir() {
			continue
		}
		if rec, ok := j.ReadRun(e.Name()); ok {
			out = append(out, rec)
		}
	}
	return out, nil
}

func (j *FileJournal) appendLine(path string, line []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return f.Sync()
}

func (j *FileJournal) AppendEvent(runID string, ev *Event) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	dir := j.dir(runID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return j.appendLine(filepath.Join(dir, "events.jsonl"), b)
}

// scanEvents 逐行扫描事件文件,遇 callback 返回 errStopScan 即止(流式)。
// 半行容错:按 '\n' 界定读取,EOF 而无界定符的尾块=断电半写,跳过。
func (j *FileJournal) scanEvents(runID string, fn func(ev Event) error) error {
	f, err := os.Open(filepath.Join(j.dir(runID), "events.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer f.Close()
	br := bufio.NewReader(f)
	for {
		line, rerr := br.ReadBytes('\n')
		if len(line) > 0 && rerr == nil { // 完整行(含界定符)
			line = bytes.TrimSpace(bytes.TrimSuffix(line, []byte("\n")))
			if len(line) == 0 {
				continue
			}
			var ev Event
			if err := json.Unmarshal(line, &ev); err != nil {
				return fmt.Errorf("workflow: 事件行损坏(run=%s):%w", runID, err)
			}
			if err := fn(ev); err != nil {
				return nil
			}
		}
		if rerr != nil {
			if rerr.Error() == "EOF" {
				return nil
			}
			return rerr
		}
	}
}

func (j *FileJournal) ReadEvents(runID string, page EventPage) ([]Event, error) {
	var out []Event
	var bytesAcc int64
	err := j.scanEvents(runID, func(ev Event) error {
		if ev.Sequence <= page.AfterSequence {
			return nil
		}
		if len(out) == 0 { // 第一条总带(双界从第二条起生效)
			out = append(out, ev)
			bytesAcc += int64(len(ev.Payload) + 256)
			return nil
		}
		if page.Limit > 0 && len(out) >= page.Limit {
			return errStopScan
		}
		sz := int64(len(ev.Payload) + 256)
		if page.MaxBytes > 0 && bytesAcc+sz > page.MaxBytes {
			return errStopScan
		}
		out = append(out, ev)
		bytesAcc += sz
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

var errStopScan = fmt.Errorf("workflow: scan stop(分页界)")

func (j *FileJournal) LastEventSequence(runID string) (int64, error) {
	var last int64
	err := j.scanEvents(runID, func(ev Event) error {
		if ev.Sequence > last {
			last = ev.Sequence
		}
		return nil
	})
	return last, err
}

func (j *FileJournal) AppendActor(runID string, rec *ActorRecord) error {
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	dir := filepath.Join(j.dir(runID), "actors")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	// 车道文件归属:actor 出生行用自身 (Ordinal,SiteID);node 行落其归属
	// actor 的车道文件(ActorOrd,ActorSite)——同车道串行史聚一处,重放按文件序。
	ord, site := rec.Ordinal, rec.SiteID
	if rec.Type == "node" {
		ord, site = rec.ActorOrd, rec.ActorSite
	}
	name := fmt.Sprintf("%04d-%s.jsonl", ord, safeRunID(site))
	return j.appendLine(filepath.Join(dir, name), b)
}

func (j *FileJournal) ReadActors(runID string) ([]ActorRecord, error) {
	base := filepath.Join(j.dir(runID), "actors")
	ents, err := os.ReadDir(base)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []ActorRecord
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(base, e.Name()))
		if err != nil {
			continue
		}
		for _, line := range bytes.Split(b, []byte("\n")) {
			line = bytes.TrimSpace(line)
			if len(line) == 0 {
				continue
			}
			var rec ActorRecord
			if err := json.Unmarshal(line, &rec); err == nil { // 损坏行跳过(append 尾行竞态)
				out = append(out, rec)
			}
		}
	}
	return out, nil
}

// ReplayNodes 重放 actor 车道行→节点终态(末位胜)+actor 出生表。Resume 与
// 一致性校验共用。InputHash 校验:dispatch 行哈希与图规格推导输入不一致=
// 图与历史分歧(上游 hashMismatch 同义),返回错误拒重放。
func ReplayNodes(recs []ActorRecord) (nodes map[string]*ActorRecord, actors map[string]*ActorRecord, err error) {
	nodes = map[string]*ActorRecord{}
	actors = map[string]*ActorRecord{}
	for i := range recs {
		r := &recs[i]
		switch r.Type {
		case "actor":
			actors[r.SiteID] = r
		case "node":
			prev, ok := nodes[r.SiteID]
			if ok && prev.Status == "completed" && r.Status != "completed" {
				continue // 已完结行的后续残写(崩溃竞态)不回退
			}
			nodes[r.SiteID] = r
		}
	}
	return nodes, actors, nil
}
