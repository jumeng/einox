package workflow

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// 问题升级注册表(对位上游 workflow-escalation-registry.ts)——**注册表语义,
// 非 CAS**:qid 全局唯一(跨 run)+「单次消费+退场记忆」。resolve 一步完成
// 查 parked→retire→settle(同步解阻塞,任何再入都看到已不含本 qid 的表);
// 已退场 qid 进 retired 记忆(上限 256,插入序淘汰最老),据退场原因区分
// already_resolved(resolve 产生)与 run_not_in_flight(withdraw 产生);
// withdraw=节点被取消/失败时撤回(不作答)。纯内存、与进程同命——进程亡故
// 即清,resume 后 actor 重新提问得新 qid(同上游)。
const retiredHistoryLimit = 256

// 拒绝三态(对位上游 DynamicWorkflowResolveQuestionResult reason)。
var (
	ErrUnknownQuestion = errors.New("workflow: 未知提问(qid 不在注册表——拼写错误或死进程陈旧 id)")
	ErrAlreadyResolved = errors.New("workflow: 提问已作答(actor 已继续)")
	ErrRunNotInFlight  = errors.New("workflow: 提问已不在飞(ask 已被取消)")
)

type parkedAsk struct {
	qid       string
	runID     string
	actor     string
	actorName string
	question  string
	context   string
	askedAt   time.Time
	ch        chan string // 缓冲 1;resolve 投递答案;withdraw 关闭(读到零值)
}

type registry struct {
	mu      sync.Mutex
	parked  map[string]*parkedAsk
	retired map[string]string // qid → "resolved" | "withdrawn"
	order   []string          // retired 插入序(淘汰最老)
	seq     int               // qid 序(进程内)
}

func newRegistry() *registry { return &registry{parked: map[string]*parkedAsk{}} }

// park 挂起一个提问(先铸 qid 再挂——qid 冲突防错配,同上游 isTaken 前置)。
func (r *registry) park(runID, runFrag, actor, actorName, question, contextJSON string) *parkedAsk {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	a := &parkedAsk{
		qid:       fmt.Sprintf("dwfq-%s-%d", runFrag, r.seq),
		runID:     runID, actor: actor, actorName: actorName,
		question: question, context: contextJSON, askedAt: time.Now().UTC(),
		ch: make(chan string, 1),
	}
	r.parked[a.qid] = a
	return a
}

// resolve 作答:查 parked→retire→投递。投递在退场之后(同步解阻塞语义)。
func (r *registry) resolve(qid, answer string) error {
	_, err := r.resolveAsk(qid, answer)
	return err
}

// resolveAsk resolve 的带元信息版(引擎补发 escalation-resolved 事件用)。
func (r *registry) resolveAsk(qid, answer string) (*parkedAsk, error) {
	r.mu.Lock()
	a, ok := r.parked[qid]
	if !ok {
		defer r.mu.Unlock()
		if reason, seen := r.retired[qid]; seen {
			if reason == "resolved" {
				return nil, ErrAlreadyResolved
			}
			return nil, ErrRunNotInFlight
		}
		return nil, ErrUnknownQuestion
	}
	delete(r.parked, qid)
	r.retire(qid, "resolved")
	r.mu.Unlock()
	a.ch <- answer
	return a, nil
}

// withdraw 撤回(节点取消/失败;不作答)。返回是否在挂起中被撤。
func (r *registry) withdraw(qid string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.parked[qid]; !ok {
		return false
	}
	delete(r.parked, qid)
	r.retire(qid, "withdrawn")
	return true
}

// withdrawRun run 终止时撤回其全部挂起提问(阻塞中的 Ask 解除并报错)。
func (r *registry) withdrawRun(runID string) {
	r.mu.Lock()
	var victim []*parkedAsk
	for _, a := range r.parked {
		if a.runID == runID {
			victim = append(victim, a)
		}
	}
	for _, a := range victim {
		delete(r.parked, a.qid)
		r.retire(a.qid, "withdrawn")
	}
	r.mu.Unlock()
	for _, a := range victim {
		close(a.ch)
	}
}

// pendingOf 快照投影(从内存注册表投影,非 journal 重放——同上游铁律)。
func (r *registry) pendingOf(runID string) []PendingQuestion {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []PendingQuestion
	for _, a := range r.parked {
		if a.runID != runID {
			continue
		}
		out = append(out, PendingQuestion{
			QID: a.qid, Actor: a.actor, ActorName: a.actorName,
			Question: a.question, Context: a.context, AskedAt: a.askedAt,
		})
	}
	return out
}

func (r *registry) retire(qid, reason string) {
	if _, seen := r.retired[qid]; seen {
		return
	}
	if r.retired == nil {
		r.retired = map[string]string{}
	}
	r.retired[qid] = reason
	r.order = append(r.order, qid)
	if len(r.order) > retiredHistoryLimit {
		oldest := r.order[0]
		r.order = r.order[1:]
		delete(r.retired, oldest)
	}
}

// Escalator 每 goroutine 的问题升级面(注入 Executor.Ask 回调):park→事件→
// 阻塞至 resolve/撤回/ctx 取消。
type Escalator interface {
	Ask(ctx context.Context, question, contextJSON string) (string, error)
}
