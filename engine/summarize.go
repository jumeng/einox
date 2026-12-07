package engine

// summarization 接线（Phase H3-1；方案 = 2026-08-26 H3 摘要定案）：
// 中间件本体 = adk middlewares/summarization（原生白拿——触发/重试/摘要/finalize），
// einox 自研仅三件补差：
//   ①防超窗修剪（GenModelInput 覆写——摘要请求输入裁进 80% 窗口预算，
//     自尾向前保留、起点回退 user 边界不切 tool 配对；codex trim 同语义）
//   ②清窗兜底（包装层：摘要降级链耗尽不外抛——state 改自最后 user 起的
//     尾段新窗，运行继续；codex token-budget compact 语义）
//   ③transcript 落域（触发即写 sessions/<wsSID>/spill/transcript-<sid>.txt
//     ——成功路径 Callback 写压缩前全文、清窗兜底写原文；存储域走 wsSID 共享
//     寻址、文件名带自身 SID（共享外置域防覆盖）；溯源路径经 Finalize 包装
//     注入摘要信封，模型经 read_file spill/ 路由可取回，零新增机制）
// 触发 70% 窗口、挂 reduction 之后（计数看 clear 后状态——语义压缩只兜机械
// 压缩兜不住的文本膨胀）；TokenCounter 用 shapedTokenCounter（整形后出站
// 口径，与 reduction 同源）。存储保真：state.Messages 替换为新切片，session
// 历史原文不动（summarization.go :335-358 实核）；einox 全量重放 → 阈上会话
// 每 Run 重摘要一次（跨 Run 前缀稳定，KV-cache 高命中摊薄——已接受成本，
// 优化位=会话域摘要缓存+覆盖水位，本 Phase 不做）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path"
	"strings"
	"time"

	"github.com/cloudwego/eino/adk"
	"github.com/cloudwego/eino/adk/middlewares/summarization"
	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/llm"
	"github.com/jumeng/einox/session"
)

const (
	summarizeTriggerPct = 70 // 触发阈值：70% 窗口（reduction 30% 恒先行动）
	summarizeInputPct   = 80 // 摘要请求输入预算：防超窗
)

// transcriptNoteOf 摘要信封溯源段（Finalize 包装注入——adk 的 TranscriptFilePath
// 与 Finalize 互斥，Finalize 设置时该字段被架空，路径只能经包装进信封）。
// 路径按会话命名（transcriptPath——共享外置域防覆盖）。
func transcriptNoteOf(s *session.Session) string {
	return "\n\n完整对话记录已存档：" + transcriptPath(s) + "（需要被压缩内容的原文细节时，用 read_file 读取该路径）"
}

// summarizeInstruction 摘要指令（结构化段落版——2026-09-22 对比裁决吸收
// zcode compact 9 段模板骨架；与 zcode 的差异是有意保留：zcode 另有
// All user messages 全量罗列段，einox 走水位哲学（任务锚+todo 状态），
// 段落化只为提高摘要保真度与可再摘要性，不改变保留面）。
const summarizeInstruction = `请把以上完整对话历史压缩为一份结构化摘要，作为后续对话的上下文。按以下段落组织（有内容才保留该段，无内容省略）：

## 任务目标与意图
用户的核心诉求、约束与验收标准。

## 关键结论与决策
已确认的技术事实与已做决策，每条附一句理由或依据；能带文件路径:行号的带上。

## 涉及文件与代码
改动过或讨论过的关键文件/符号及变更要点；错误与修复的对应关系（什么错、根因、怎么修的）。

## issue/需求/文档全景
涉及的 issue/需求/设计文档，保留编号与标题。

## todo 清单状态
未完成项逐一保留，标明进行中/待办。

## 未决事项
等待中的问题、未验证的假设、已知风险。

## 当前进度与下一步
进行到哪一步、正在做什么、建议的下一步。

丢失以上任何一类都会导致任务断链。若输入开头已是此前对话的摘要，请把新内容并入形成单一连贯摘要（保留既有摘要中的关键信息与发言者署名，不逐条罗列旧内容）。直接输出摘要正文，不要解释你在做什么。`

// newSummarizationMiddleware 摘要中间件 + 清窗兜底包装（window>0 才装配）。
func (m *Manager) newSummarizationMiddleware(ctx context.Context, s *session.Session, window int) (adk.ChatModelAgentMiddleware, error) {
	ms := s.ModelSnapshot() // 持锁快照（PUT settings 随时写并发）
	cm, _, err := m.newShapedModel(ctx, s, ms.Model, ms.Effort, "摘要模型", llm.FaceSummary)
	if err != nil {
		return nil, err
	}

	// H9-3 PreserveSkills 预算按窗口钳制：min(25000, window×10%)——adk 默认
	// 25k 是窗口无关常数，与 70% 相对触发线零关联（预算与触发线无 post-check
	// 联动，实锚），小窗（≤40k）下「摘要后视图仍 > 触发线」逐调用重摘要；
	// 大窗 min 恒取 25k 行为不变。10% 系数为自定（上游均绝对值：adk 25k /
	// codex 20k）——小窗防重触发的相对化特化。
	budget := min(25000, window/10)
	finalizer, err := summarization.NewFinalizer().PreserveSkills(&summarization.PreserveSkillsConfig{SkillsTokenBudget: &budget}).Build()
	if err != nil {
		return nil, err
	}
	// 溯源路径注入包装：transcript 取回指引追加进摘要信封末尾（copy-on-write
	// 不动 finalizer 产物原消息——PreserveSkills 与溯源段两全）。
	// compacted 本次模型调用内是否发生压缩（Callback 摘要成功 / 清窗兜底置位；
	// D10 外包装 compactHookWrap 在 BeforeModelRewriteState 返回前消费后复位）。
	var compacted bool
	finalizeWithTrace := func(ctx context.Context, orig []*schema.Message, summary *schema.Message) ([]*schema.Message, error) {
		out, err := finalizer(ctx, orig, summary)
		if err != nil {
			return nil, err
		}
		if n := len(out); n > 0 && out[n-1] != nil {
			last := *out[n-1]
			last.Content += transcriptNoteOf(s)
			out[n-1] = &last
		}
		if gerr := convergenceGate(orig, out); gerr != nil {
			return nil, gerr // 病态摘要拒绝落地：走降级链（终点 = 清窗兜底）
		}
		return out, nil
	}
	one := 1
	failover, err := m.summarizerFailover(ctx, s, window)
	if err != nil {
		return nil, err
	}
	inner, err := summarization.New(ctx, &summarization.Config{
		Model:           cm,
		Trigger:         &summarization.TriggerCondition{ContextTokens: window * summarizeTriggerPct / 100},
		TokenCounter:    summarTokenCounter,
		UserInstruction: summarizeInstruction,
		Finalize:        finalizeWithTrace,
		Retry:           &summarization.RetryConfig{MaxRetries: &one},
		Failover:        failover,
		GenModelInput:   trimModelInput(window),
		// H8-3 压缩通知卡（dsh CompactionSummaryNode 形态：压缩前后口径 +
		// 全文指针；live 流经 session 订阅扇出，回放随事件流）。transcript
		// 在此落域（before = 压缩前全文——触发即写：未触发的常规调用零写，
		// 摘要成功后 state 已是压缩视图不会被覆写）。
		Callback: func(ctx context.Context, before, after adk.TypedChatModelAgentState[*schema.Message]) error {
			bTok, _ := shapedTokenCounter(ctx, before.Messages, nil)
			aTok, _ := shapedTokenCounter(ctx, after.Messages, nil)
			writeTranscript(m.reg.Store(), s, before.Messages)
			s.Record(contract.EvHarnessNote, contract.HarnessNote{
				Kind:   "compaction",
				Title:  fmt.Sprintf("已压缩历史 %d → %d token（保留任务水位）", bTok, aTok),
				Detail: "被压缩内容以摘要形态注入后续上下文；全文 " + transcriptPath(s) + "（read_file 可溯源）；摘要已固化（下次运行直接续用，免重摘要）",
			})
			m.persistCompactCache(s, before.Messages, after.Messages) // T8 方案甲
			compacted = true                                          // D10：本次调用内发生压缩（水位已在此取定——钩子上下文入史在其后）
			return nil
		},
	})
	if err != nil {
		return nil, err
	}
	fallback := &clearWindowFallback{
		TypedBaseChatModelAgentMiddleware: &adk.TypedBaseChatModelAgentMiddleware[*schema.Message]{},
		inner:                             inner, st: m.reg.Store(), sess: s,
		mark: func() { compacted = true }, // 清窗兜底同属压缩：D10 compact 源照常触发
	}
	if h := m.Opt.LifecycleHooks; h == nil || h.OnSessionStart == nil {
		return fallback, nil // 零变化：无 SessionStart 钩子不包层
	}
	return &compactHookWrap{
		TypedBaseChatModelAgentMiddleware: &adk.TypedBaseChatModelAgentMiddleware[*schema.Message]{},
		inner:                             fallback, m: m, s: s, compacted: &compacted,
	}, nil
}

// summarTokenCounter 形变后出站口径计数（与 reduction 同一计数器）。
func summarTokenCounter(_ context.Context, in *summarization.TokenCounterInput) (int, error) {
	n, err := shapedTokenCounter(context.Background(), in.Messages, in.Tools)
	return int(n), err
}

// convergenceGate 收敛不变量（dsh compaction region.ts:383-388 形态）：摘要
// 落地前校验「压缩产物 token < 被压缩原文 token」——越压越大的病态摘要拒绝
// 落地。finalize 报错不进摘要 Retry/Failover（那两级只包生成），自然落进
// clearWindowFallback 清窗兜底：transcript 落域 + 通知卡 + 尾段新窗续跑，
// 最坏路径可观测可恢复。口径与触发/预算同源（shapedTokenCounter——同一
// 计数器，不引入第二口径）。
func convergenceGate(orig, out []*schema.Message) error {
	o, _ := shapedTokenCounter(context.Background(), orig, nil)
	n, _ := shapedTokenCounter(context.Background(), out, nil)
	if o > 0 && n >= o {
		return fmt.Errorf("摘要不收敛（产物 %d ≥ 原文 %d token），拒绝落地走清窗兜底", n, o)
	}
	return nil
}

// summarizerFailover H9-10 摘要降级链（adk Failover 白拿位）：主摘要失败
// 按序换链上模型（逐个 NewModel + vision/shape 同链包装）；GetFailoverModel
// 按 Attempt 取链、输入经 trimModelInput 与主摘要同规则（adk 约束回参 input
// 非空）；ShouldFailover 排除 ctx 取消/中断类（默认 err!=nil 过频——取消中
// 的会话也进降级循环空转，adk failover_chatmodel.needFailover 同款排除面）；
// MaxRetries=链长（adk 默认 3，链尽后空转）。链尽走既有 clearWindowFallback
// 清窗兜底不外抛；空清单 = 不配降级零变化。
func (m *Manager) summarizerFailover(ctx context.Context, s *session.Session, window int) (*summarization.FailoverConfig, error) {
	if len(m.Opt.SummarizerFallbackModels) == 0 {
		return nil, nil
	}
	chain, err := m.modelChain(ctx, s, m.Opt.SummarizerFallbackModels, "摘要", llm.FaceSummary)
	if err != nil {
		return nil, err
	}
	maxR := len(chain)
	mkInput := trimModelInput(window)
	return &summarization.FailoverConfig{
		MaxRetries: &maxR,
		ShouldFailover: func(ctx context.Context, _ *schema.Message, err error) bool {
			if err == nil || ctx.Err() != nil {
				return false // 成功/ctx 取消：不切
			}
			var sig *adk.InterruptSignal
			return !errors.As(err, &sig) // 中断穿透不降级
		},
		GetFailoverModel: func(ctx context.Context, fctx *summarization.FailoverContext) (model.BaseModel[*schema.Message], []*schema.Message, error) {
			if fctx.Attempt > len(chain) {
				return nil, nil, fmt.Errorf("摘要降级链尽（%d 级）", len(chain))
			}
			in, err := mkInput(ctx, fctx.SystemInstruction, fctx.UserInstruction, fctx.OriginalMessages)
			if err != nil {
				return nil, nil, err
			}
			return chain[fctx.Attempt-1], in, nil
		},
	}, nil
}

// trimModelInput 防超窗修剪：输入裁进预算（80% 窗口），超预算时自尾向前
// 保留、起点回退 user 消息边界（不切 assistant(tool_calls)↔tool 配对）。
func trimModelInput(window int) summarization.GenModelInputFunc {
	budget := window * summarizeInputPct / 100
	return func(_ context.Context, sys, user *schema.Message, orig []*schema.Message) ([]*schema.Message, error) {
		var msgs []*schema.Message // 去 system（摘要有自己的 sys 指令）
		for _, m := range orig {
			if m.Role != schema.System {
				msgs = append(msgs, m)
			}
		}
		if n, _ := shapedTokenCounter(context.Background(), msgs, nil); n > int64(budget) {
			msgs = trimToBudget(msgs, budget)
		}
		out := make([]*schema.Message, 0, len(msgs)+2)
		out = append(out, sys)
		out = append(out, msgs...)
		out = append(out, user)
		return out, nil
	}
}

// trimToBudget 自尾向前累计至预算，起点回退到 user 边界（至少保留末条）。
// 口径与触发/预算同源（msgTokenEst 同一计数器——含 tool_call 名与参数；
// 曾漏计致修剪后输入仍超预算线，审查 P1-4）。
func trimToBudget(msgs []*schema.Message, budget int) []*schema.Message {
	n, start := 0, len(msgs)
	for i := len(msgs) - 1; i >= 0; i-- {
		c := msgTokenEst(msgs[i])
		if n+c > budget && i < len(msgs)-1 {
			break
		}
		n += c
		start = i
	}
	for start < len(msgs)-1 && msgs[start].Role != schema.User {
		start++
	}
	if start >= len(msgs) {
		start = len(msgs) - 1
	}
	return msgs[start:]
}

// clearWindowFallback 摘要降级链耗尽的清窗兜底：不外抛错误，state 改自最后
// 一条 user 起的尾段新窗（user 开轮结构合法），运行继续。兜底先落 transcript
// 原文（state 尚未被改写）+ 发清窗通知卡（最破坏性的压缩不得对用户不可见
// ——dsh/codex 清窗路径均有 marker）。
type clearWindowFallback struct {
	*adk.TypedBaseChatModelAgentMiddleware[*schema.Message]
	inner adk.ChatModelAgentMiddleware
	st    session.Store
	sess  *session.Session // 清窗通知卡 Record 面
	mark  func()           // 清窗发生时的回调（D10 压缩标志；nil = 无）
}

func (c *clearWindowFallback) BeforeModelRewriteState(
	ctx context.Context, state *adk.TypedChatModelAgentState[*schema.Message], mc *adk.TypedModelContext[*schema.Message],
) (context.Context, *adk.TypedChatModelAgentState[*schema.Message], error) {
	nctx, nstate, err := c.inner.BeforeModelRewriteState(ctx, state, mc)
	if err == nil {
		return nctx, nstate, nil
	}
	writeTranscript(c.st, c.sess, state.Messages)
	if c.mark != nil {
		c.mark()
	}
	c.sess.Record(contract.EvHarnessNote, contract.HarnessNote{
		Kind:   "compaction",
		Title:  "摘要失败，已清窗续跑（保留最近上下文）",
		Detail: fmt.Sprintf("压缩降级链耗尽：%v。上下文改用最近消息续跑；全文 %s（read_file 可溯源）", err, transcriptPath(c.sess)),
	})
	after := *state
	tail := tailFromLastUser(state.Messages)
	// 任务锚（H9-9）：尾段之后注入 user 消息（保 user 开轮结构）；显式新
	// 切片不动原数组（保真）。锚为单轮注入不落 session 真源——合成消息不
	// 进 events，模型当轮消化后经回复/todo_write 延续。
	out := make([]*schema.Message, len(tail), len(tail)+1)
	copy(out, tail)
	out = append(out, taskAnchor(c.sess, lastTodoState(state.Messages)))
	after.Messages = out
	return ctx, &after, nil
}

// compactCacheState 摘要固化档元数据（T8 方案甲——dsh surface replace 的
// 轻量对位：压一次、后续 Run 天然续用压缩视图，消除每 Run 重摘要的调用与
// 延迟）。旧档 summary-N.md 全保留（审计可回溯每次压缩）；派生会话
// （ForkAt/Side）不拷贝——派生域自起炉灶（设计定案）。
type compactCacheState struct {
	N         int   `json:"n"`
	Watermark int   `json:"watermark"` // 压缩时点会话历史长度——恰为信封覆盖前缀（acc 轮末才入史）
	BeforeTok int64 `json:"before_tok"`
	AfterTok  int64 `json:"after_tok"`
	UpdatedAt int64 `json:"updated_at"`
}

func compactCacheBase(s *session.Session) string {
	return path.Join("sessions", wsSIDOf(s), "compact", s.SID)
}

// persistCompactCache 压缩固化：信封取 after 末条非空消息（DefaultFinalize
// 产物与溯源注记同体——与 adk 中间件产出同源，重注入零解析歧义）；水位取
// 回调时点 HistoryLen（轮中压缩的半截段会在下次 Run 与信封并存——过阈会话
// 的压缩通常发生在首轮模型调用前、此时水位精确，属可接受冗余）。
func (m *Manager) persistCompactCache(s *session.Session, before, after []*schema.Message) {
	env := ""
	for i := len(after) - 1; i >= 0; i-- {
		if after[i] != nil && after[i].Content != "" {
			env = after[i].Content
			break
		}
	}
	if env == "" {
		return
	}
	var st compactCacheState
	if raw, ok := m.reg.Store().ReadUserTreeFile(s.Owner, compactCacheBase(s)+"-state.json"); ok {
		_ = json.Unmarshal(raw, &st)
	}
	st.N++
	st.Watermark = s.HistoryLen()
	st.BeforeTok, _ = shapedTokenCounter(context.Background(), before, nil)
	st.AfterTok, _ = shapedTokenCounter(context.Background(), after, nil)
	st.UpdatedAt = time.Now().Unix()
	sb, _ := json.Marshal(st)
	if err := m.reg.Store().WriteUserTreeFile(s.Owner, compactCacheBase(s)+"-state.json", sb); err != nil {
		log.Printf("summarize: 摘要缓存元数据落盘失败（%s）：%v", s.SID, err)
		return
	}
	if err := m.reg.Store().WriteUserTreeFile(s.Owner,
		fmt.Sprintf("%s-summary-%d.md", compactCacheBase(s), st.N), []byte(env)); err != nil {
		log.Printf("summarize: 摘要缓存落盘失败（%s）：%v", s.SID, err)
	}
}

// loadCompactCache 缓存装载（失败/失锚 fail-open：水位越界 = 落盘异常，退回
// 全量重放现状行为——崩溃安全等价 dsh 孤儿检测的降级面）。
func (m *Manager) loadCompactCache(s *session.Session) (string, int, bool) {
	raw, ok := m.reg.Store().ReadUserTreeFile(s.Owner, compactCacheBase(s)+"-state.json")
	if !ok {
		return "", 0, false
	}
	var st compactCacheState
	if json.Unmarshal(raw, &st) != nil || st.Watermark < 0 {
		return "", 0, false
	}
	env, ok := m.reg.Store().ReadUserTreeFile(s.Owner,
		fmt.Sprintf("%s-summary-%d.md", compactCacheBase(s), st.N))
	if !ok || len(env) == 0 {
		return "", 0, false
	}
	return string(env), st.Watermark, true
}

// transcriptPath 会话全文外置的虚拟前缀路径（通知卡承诺与 read_file 寻址
// 同源）。文件名带自身 SID：辅助对话与父会话共用外置域（wsSIDOf 共享寻址），
// 固定名会互相覆盖（reduction spill 靠 callID 命名无此问题）。旧格式
// spill/transcript.txt 不迁移——非 side 会话旧指针仍指向自身目录可读。
func transcriptPath(s *session.Session) string {
	return "spill/transcript-" + s.SID + ".txt"
}

// writeTranscript 全文落会话持久域（触发即写；read_file 经 transcriptPath 读回）。
// 存储域走 wsSIDOf 共享寻址（side → 父目录），文件名带自身 SID 防覆盖。
func writeTranscript(st session.Store, s *session.Session, msgs []*schema.Message) {
	var b strings.Builder
	for _, m := range msgs {
		who := "" // T6 说话人署名（user 消息带 Extra 时）——存档可分谁说的
		if m.Role == schema.User {
			if n, _ := m.Extra[speakerExtraName].(string); n != "" {
				who = "（" + n + "）"
			}
		}
		fmt.Fprintf(&b, "## %s%s\n", m.Role, who)
		if m.ReasoningContent != "" {
			b.WriteString(m.ReasoningContent + "\n")
		}
		for _, tc := range m.ToolCalls {
			fmt.Fprintf(&b, "[tool_call %s %s]\n", tc.Function.Name, tc.Function.Arguments)
		}
		b.WriteString(msgTextOf(m) + "\n\n")
	}
	// 落盘失败记日志：通知卡已向模型承诺「transcript 可 read_file 溯源」——
	// 静默吞错会让指路落空且无从排障。
	rel := path.Join("sessions", wsSIDOf(s), "spill", "transcript-"+s.SID+".txt")
	if err := st.WriteUserTreeFile(s.Owner, rel, []byte(b.String())); err != nil {
		log.Printf("summarize: transcript 落盘失败（%s/%s）：%v", s.Owner, s.SID, err)
	}
}

// tailFromLastUser 自最后一条 user 起的尾段（无 user 退化保末两条）。
func tailFromLastUser(msgs []*schema.Message) []*schema.Message {
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role == schema.User {
			return msgs[i:]
		}
	}
	if len(msgs) > 2 {
		return msgs[len(msgs)-2:]
	}
	return msgs
}

// todoWriteTool 任务清单工具名（einox/tools/todo 注册名；引擎按名配对，
// 不引工具包——与 spawn 载荷解析同风格）。
const todoWriteTool = "todo_write"

// todoState todo_write 结果清单条目（todo 包 run 返回契约的子集）。
type todoState struct {
	Content string `json:"content"`
	Status  string `json:"status"` // pending | in_progress | completed
}

// lastTodoState 被清历史中最近一次 todo_write 的清单状态（结果 JSON 带
// todos 全量——全量覆盖写语义）。结果可能已被 reduction 外置成指针文本：
// 解析失败即降级返回 nil（锚退化为指引+transcript 路径，不解析 spill）。
func lastTodoState(msgs []*schema.Message) []todoState {
	calls := map[string]bool{}
	for _, m := range msgs {
		if m.Role == schema.Assistant {
			for _, tc := range m.ToolCalls {
				if tc.Function.Name == todoWriteTool {
					calls[tc.ID] = true
				}
			}
		}
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if m := msgs[i]; m.Role == schema.Tool && calls[m.ToolCallID] {
			var tr struct {
				OK    bool        `json:"ok"`
				Todos []todoState `json:"todos"`
			}
			if json.Unmarshal([]byte(m.Content), &tr) == nil && tr.OK {
				return tr.Todos
			}
			return nil
		}
	}
	return nil
}

// taskAnchor 清窗兜底任务锚（H9-9）：todo 状态 + 会话标题 + 溯源指引。
// 压缩保任务状态是主流共识（Claude Code 摘要 Pending Tasks 章节/plan file
// 重注入、codex notes 跨窗持久）；成功路径摘要指令已要求保 todo，fallback
// 路径此前裸奔——此锚补差。
func taskAnchor(s *session.Session, todos []todoState) *schema.Message {
	var b strings.Builder
	b.WriteString("[任务状态锚] 此前对话已因压缩失败清窗，以上为清窗保留的最近消息。")
	if len(todos) > 0 {
		b.WriteString("当前任务清单状态：\n")
		for _, it := range todos {
			fmt.Fprintf(&b, "- [%s] %s\n", it.Status, it.Content)
		}
	}
	if title := s.TitleOf(); title != "" {
		fmt.Fprintf(&b, "会话主题：%s\n", title)
	}
	b.WriteString("完整对话记录已存档 " + transcriptPath(s) + "（需要原文细节时用 read_file 读取）。请基于以上锚点继续任务，不要从头重做。")
	return schema.UserMessage(b.String())
}
