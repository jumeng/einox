// Package hitl 是审批包装器（挂起-续流 HITL 机制；自产品 internal/agent
// interrupt.go 迁入，对齐官方 approval_wrapper 形态 + fail-closed 语义）。
//
// 模式 × 工具级矩阵（组装期包装组合，引擎层无分支）：
//
//	读工具         任何模式裸传（读无副作用）
//	写工具 manual   每次调用单独中断 → 审批卡（逐次确认）
//	写工具 plan     未授权时首个写调用中断（批准授本轮）；submit_plan 计划获
//	               批后任务期全免（taskGrant——批准计划 = 一口气执行）
//	写工具 auto     裸传直落（用户显式让渡；硬红线仍在工具实现内代码级拒绝）
//	写工具 guarded  GuardedRisk 风险集命中挂起（逐次），其余直落（第五档）
//	写工具 edit     EditPass 名单直落（编辑免审），其余回落 manual 逐审（第四档）
//	ArgsForce 命中  无视模式与授权状态一律中断（判断权在人的写值，如 status=
//	               完成——人批准一代执行，任何模式/授权不豁免）
//
// fail-closed：中断恢复后无决议（审批通道异常/数据丢失）→ 一律拒绝执行，
// 绝不放行。名单与文案（写工具集/动作名/参数豁免）由应用注入——基座只持
// 机制，内容归业务。
package hitl

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/cloudwego/eino/schema"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/internal/shortid"
	"github.com/jumeng/einox/mid"
)

// ApprovalConfig 审批配置（应用注入）。
type ApprovalConfig struct {
	// WriteTools 写工具名集（读工具不包装）。
	WriteTools map[string]bool
	// WritePrefix 写工具名前缀集（如 mcp_ 拉取工具语义未知，fail-closed
	// 一律按写审批）。
	WritePrefix []string
	// ArgsSkip 参数级只读豁免（同工具名下部分调用只读，如 run_command 的
	// 白名单只读命令）。
	ArgsSkip map[string]func(args string) bool
	// ArgsForce 参数级强制审批（同 ArgsSkip 对称的反向机制）：命中则无视
	// 模式与授权状态一律挂起——「判断权在人」的写值（如 status=完成），
	// auto 档/任务期授权均不豁免，人批准后本次代执行。
	ArgsForce map[string]func(args string) bool
	// ArgsForceBy 按人参数级强制（T6，可选）：ArgsForce 的说话人维度变体
	// ——speakerID 来自 ctx Operator（= 当轮说话人）。命中优先于 ArgsForce
	//；只能收紧（多一类人也要审批）不能放宽——按人豁免不做（收紧纪律，
	// 同 ToolWrap/Hooks）。典型：家长控制/按坐席白名单外收紧。
	ArgsForceBy map[string]func(speakerID string, args string) bool
	// ForceNotes 强制审批卡说明文案（按工具名；命中 ArgsForce 时覆盖缺省
	// Note——说明本确认不可被模式授权语义替代）。
	ForceNotes map[string]string
	// Actions 工具动作名（审批卡直白话；缺省回退工具名）。
	Actions map[string]string
	// GuardedRisk guarded 档参数级风险判定（可选，第五档；nil = guarded
	// 退化为 auto 语义零新增行为）。键为工具名，值为参数级判定——命中即在
	// guarded 档挂起审批（「自主模式，有风险时询问」）；名单与判定内容由
	// 应用装配注入，基座只持机制（同 ArgsForce 纪律）。
	GuardedRisk map[string]func(args string) bool
	// EditPass edit 档直落名单（可选，第四档；nil 或未命中 = edit 回落
	// manual 逐审零新增行为）。键为工具名——命中即 edit 档免审直落（上游
	// 「编辑免审、其余逐审」语义：判定是工具级静态属性，无参数维度，故为
	// map 而非 func）。文件编辑类工具集由应用风险规则表编译注入，基座只持
	// 机制；ArgsForce 优先级不变（判断权在人的写值 edit 档不豁免）。
	EditPass map[string]bool
	// WriteGrantSource 外部持久授权咨询（可选，D11 项目级审批规则；nil =
	// 零变化，fail-closed）。在会话域授权（writeGrants/turnGrant/
	// taskGrant）之后、回落挂起之前咨询——返回 true 放行本次（manual/
	// plan/edit 回落分支），false 照常挂起。规则存储/前缀匹配/UI 归应用
	// （approval-rules.json 形态基座不可见）；engine 装配期把 Options 的
	// SessionBrief 形态绑成会话级闭包注入此字段。ArgsForce 不被本缝豁免
	// （强制判定先于 needsApproval，既有不变量）。本缝只给工具名、拿不到
	// 入参——规则只能按工具名放行；规则要按入参匹配用 ArgsGrantSource
	// （应用自 einox-work T8 起改用；本缝保留，签名与行为不动）。
	WriteGrantSource func(tool string) bool
	// ArgsGrantSource 带入参的外部授权咨询（可选；nil = 零变化，fail-closed）
	// ——WriteGrantSource 的参数级变体（命名沿用 ArgsSkip / ArgsForce 的
	// 「Args* = 参数级」惯例）。args = 这次调用的入参原文，与 ArgsSkip /
	// ArgsForce / GuardedRisk 拿的是同一份 string(args)。
	// 为什么要有这一缝：上游的权限规则是 {toolName, ruleContent}——空内容
	// = 整工具放行，否则拿入参里按固定键序取到的第一个字符串去比
	// （core/src/permission/service.ts matchesRule / ruleSubjects）；按工具名
	// 咨询的缝落不了这种规则。对位的是「入参拿得到」这个能力面；规则长什么
	// 样、怎么比（键序、三态匹配、各工具取什么当内容）归应用——各工具入参
	// 形状不同，基座不替应用挑字段。
	// 咨询位置、三个分支（manual / plan / edit 回落）、「ArgsForce 不被
	// 豁免」与 WriteGrantSource 同；两个缝都设时任一放行即放行（先问本缝，
	// 放行即短路——不必再问旧缝）。
	// 只在首次调用时咨询：本包装发起的挂起，续流重放只按人的决议、不重算判定
	// （见 approvalTool.Invoke），挂起过的调用重放时不再咨询——一次调用一次咨询。
	ArgsGrantSource func(tool, args string) bool
}

// ActionNameOf 工具动作名（缺省回退工具名）。
func (c ApprovalConfig) ActionNameOf(tool string) string {
	if zh, ok := c.Actions[tool]; ok {
		return zh
	}
	return tool
}

// IsWrite 写工具判定：名单命中或前缀命中。
func (c ApprovalConfig) IsWrite(name string) bool {
	if c.WriteTools[name] {
		return true
	}
	for _, p := range c.WritePrefix {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// DecisionSource 会话域决议源（approve 端点写入 → Resume 消费；plan 档
// 本轮/任务期写授权跟随会话；manual 档会话域写授权——Always 决议档）。
type DecisionSource interface {
	TakeDecision() *contract.ApprovalDecision
	// TakeDecisionFor 合并决议多槽取用（H4-2：按挂起时生成的 item_id 领
	// 各自项的决议；并行写调用重放时各工具各取各的，无决议到达 = fail-closed）。
	TakeDecisionFor(itemID string) *contract.ApprovalDecision
	TurnGranted() bool
	GrantTurn()
	TaskGranted() bool
	GrantTask()
	// WriteGranted 会话域写授权命中（「本会话内始终允许」决议档——Always
	// 批准登记；needsApproval consult，manual/plan 档免逐次审批）。
	WriteGranted(tool string) bool
}

// approvalState 中断保存态（恢复时带回：原始调用参数 + 项标识 + 是否强制
// 审批卡——批准语义分叉依据：强制卡批准只代执行本次，不授本轮写）。
type approvalState struct {
	Args   string
	ItemID string // 合并决议卡项标识（空 = 旧单卡挂起态——legacy 单决议路径）
	Forced bool   // 挂起时命中 ArgsForce/ArgsForceBy（Resume 时裁决批准是否授轮权）
}

// newItemID 合并决议卡项标识（i 前缀——shortid 单点，前缀分配表见其包注释）。
func newItemID() string { return shortid.Hex("i", 3) }

// gob 序列化注册（checkpoint 持久化中断载荷——未注册跨进程恢复会失败）。
// ApprovalConfig 仅为占位注册（该类型不进中断载荷——中断只存 approvalState；
// 函数字段 gob 也不支持编码）。
func init() {
	schema.Register[ApprovalConfig]()
	schema.Register[approvalState]()
	schema.Register[contract.ApprovalCard]()
}

// approvalTool 写工具审批包装（委托 Info，覆写 Invoke）。
type approvalTool struct {
	t      contract.Tool
	src    DecisionSource
	mode   string
	opName string
	cfg    ApprovalConfig
	diff   func(args string) string // 卡 diff 载荷（原始工具实现 DiffProvider 时取入；nil = 无）
	params *contract.Schema         // 参数声明（带原文时审批前预检入参；nil = 不预检）
}

// needsApproval 模式 × 授权判定（plan 档：本轮授权或任务期授权任一在即免审；
// manual 档：会话域写授权（Always 决议档）命中即免审；bg 档：后台子代理面——
// 写工具 auto 语义直落，ArgsForce 不走本判定；guarded 档：仅 GuardedRisk
// 风险集命中挂起，其余直落（nil 判定表 = 退化 auto）；edit 档：EditPass
// 名单直落，其余回落 manual 逐审；WriteGrantSource / ArgsGrantSource 外部
// 授权咨询在会话域授权之后、挂起之前（manual/plan/edit 回落分支；auto/
// guarded/bg 无判定面）。
func (a *approvalTool) needsApproval(args string) bool {
	switch a.mode {
	case "auto", "bg":
		return false
	case "guarded":
		if f := a.cfg.GuardedRisk[a.opName]; f != nil {
			return f(args)
		}
		return false
	case "plan":
		return !a.src.TurnGranted() && !a.src.TaskGranted() &&
			!a.src.WriteGranted(a.opName) && !a.externalGrant(args)
	case "edit":
		if a.cfg.EditPass[a.opName] {
			return false // 编辑免审（EditPass 名单直落）
		}
		return !a.src.WriteGranted(a.opName) && !a.externalGrant(args) // 其余回落 manual 逐审
	default: // manual
		return !a.src.WriteGranted(a.opName) && !a.externalGrant(args)
	}
}

// externalGrant 外部持久授权咨询（D11 项目级审批规则）：两个缝都 nil = 无此
// 缝（fail-closed 短路 false = 照常挂起）。调用点在会话域授权未命中之后——
// 已有会话授权时不咨询（无信息泄露面，也省一次回调）。
// 两个缝取并集：先问带入参的 ArgsGrantSource，放行即短路；未放行再问只给
// 工具名的 WriteGrantSource——应用从旧缝切到新缝的过渡期两个都设时，任何
// 一个放行都放行。
func (a *approvalTool) externalGrant(args string) bool {
	if g := a.cfg.ArgsGrantSource; g != nil && g(a.opName, args) {
		return true
	}
	return a.cfg.WriteGrantSource != nil && a.cfg.WriteGrantSource(a.opName)
}

func (a *approvalTool) Info() *contract.ToolInfo { return a.t.Info() }

// Invoke 首次调用：判定（ArgsForceBy → ArgsForce → ArgsSkip → needsApproval）
// → 免审直落 / 挂起等审批；续流重放：只按人的决议。
func (a *approvalTool) Invoke(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	// 续流重放（本包装发起的挂起）：只按人的决议执行，不重算判定。重放是同一
	// 次调用的 checkpoint 重入——判定若在这里重算，挂起期间授权只要变松（另一
	// 会话登记了项目规则、换了档位、强制判定被撤……），重放就被判成免审直接
	// 执行：人在卡上点了拒绝，被拒的调用照样执行，被绕过的决议还残留在会话里
	// （让该会话后续挂起卡的超时兜底失效）。人的决议是对「这一次调用」的终局
	// 回答，不被任何授权状态改写。对位上游：权限确认是 await 式，人应答之后
	// 放行 / 拒绝的是同一次调用、不重新过规则（core/src/tool/executor/
	// permission-flow.ts:373-413；「把已确认的调用当新操作重判」是其明文要避免
	// 的根因）。
	// 判据是「保存态的类型是 approvalState」，不是「ResumeStateOf 命中」：命中
	// 还可能是他源恢复态（写面里的工具内层自己挂起），那类调用要照旧过判定
	// ——见下方判定之后的恢复流分支。
	if st, ok := contract.ResumeStateOf(ctx); ok {
		if saved, ok := st.(approvalState); ok {
			return a.resume(ctx, args, saved)
		}
	}
	// 入参不合法不出卡（对位上游：schema 校验在权限确认之前——call-runner.ts:238 校验、
	// :406 才等人确认）。参数声明带原文的工具（einoext MCP 新面）入参过不了原文 schema
	// 时不进判定、不挂起，直接交给内层链：Guard 照常计同参次数、ErrFeed 转信封、
	// validateTool 以同一份校验回喂——模型看得见、可自纠，人不必为一次注定失败的调用
	// 点批准。这里不自己写信封：自己写会绕过 Guard（模型反复发同一份不合法入参时拿不到
	// repeat_note）。没有原文的工具预检恒放行，既有判定序不变。
	// 位置：恢复态判定之后（挂起过的调用不走这里——入参在挂起前就验过，重放只按人的
	// 决议，T7b 的不变量）、首次调用判定之前（ArgsSkip / 免审直落的调用同样要过预检）。
	if mid.RawSchemaCheck(a.params, args) != nil {
		return a.t.Invoke(ctx, args)
	}
	forced := false
	if func() bool { // 参数级强制（T6 按人变体优先）：豁免路径全数让位
		if f := a.cfg.ArgsForceBy[a.opName]; f != nil && f(contract.OperatorOf(ctx), string(args)) {
			return true
		}
		if f := a.cfg.ArgsForce[a.opName]; f != nil && f(string(args)) {
			return true
		}
		return false
	}() {
		forced = true
		if a.mode == "bg" {
			// 后台子代理 fail-closed（W-2）：挂起等人在后台无人决议——一律拒绝
			// 回喂子代理改道（宁可子代理失败，绝不静默放行写操作）。
			return json.RawMessage(`{"ok":false,"error":"该操作需人工审批，后台子代理内禁用（fail-closed）——请在结论中说明，由父会话用户确认后执行"}`), nil
		}
	} else if skip := a.cfg.ArgsSkip[a.opName]; skip != nil && skip(string(args)) {
		return a.t.Invoke(ctx, args) // 参数级只读豁免（view 类）
	} else if !a.needsApproval(string(args)) {
		return a.t.Invoke(ctx, args)
	}

	// 走到这里的恢复态只会是「他源」——写面里的工具内层自己挂起（ask_user /
	// submit_plan 这一类），不是本包装发起的（那种已在入口按决议处理）。这类
	// 调用照旧先过判定：判定说直落就直落（内层拿得到恢复态），判定说要审才到
	// 这里，按 "" 槽决议、无决议 fail-closed。别删这个分支，也别把入口判定的
	// 判据放宽成「ResumeStateOf 命中」：前者让 manual 档下它从 fail-closed 变成
	// 重新挂起一张新卡，后者让 auto 档下它被截成 fail-closed 拒绝。
	if st, ok := contract.ResumeStateOf(ctx); ok {
		saved, _ := st.(approvalState) // 入口已截走本包装的保存态，这里恒为零值
		return a.resume(ctx, args, saved)
	}

	// 新写调用 → 挂起等审批（适配层转引擎中断 → 存 checkpoint → 事件面卡片）
	itemID := newItemID() // 合并决议卡项标识：随卡与保存态双带（Resume 按项领决议）
	digest := mid.ArgsDigest(string(args))
	action := a.cfg.ActionNameOf(a.opName)
	card := contract.ApprovalCard{Tool: a.opName, Action: action, Args: string(args), ItemID: itemID,
		Plan: []contract.PlanItem{{Action: action, Summary: digest, Count: 1}}}
	if a.diff != nil {
		card.Diff = a.diff(string(args))
	}
	if a.mode == "plan" {
		card.PlanMode = true
		card.Note = "计划模式：批准 = 授权本轮写操作。建议先用 submit_plan 提交计划文档——计划获批后整个任务期免逐项确认"
	}
	if forced {
		// 强制审批文案优先（本确认不可被模式授权语义替代）；ForceNotes 未配置
		// 该工具时用兑底文案——强制卡零说明会让用户不知情（plan 档的「批准 =
		// 授权本轮写」告知对强制卡也不适用——批准语义已收窄为本次代执行）。
		if note := a.cfg.ForceNotes[a.opName]; note != "" {
			card.Note = note
		} else {
			card.Note = "参数级强制审批：本次批准仅代执行本调用，不授予任何后续免审。"
		}
	}
	return nil, &contract.Suspend{Info: card, State: approvalState{Args: string(args), ItemID: itemID, Forced: forced}}
}

// resume 审批续流：按项领决议——批准则执行（用挂起时保存的入参），拒绝或无
// 决议回喂拒绝信封（无决议 fail-closed，绝不放行）。强制与否看保存态的
// Forced（挂起时的判定）：重放不重算 ArgsForce / ArgsForceBy，「批准强制卡不授
// 本轮」按挂起时的事实裁决。
func (a *approvalTool) resume(ctx context.Context, args json.RawMessage, saved approvalState) (json.RawMessage, error) {
	var decision *contract.ApprovalDecision
	if saved.ItemID != "" {
		decision = a.src.TakeDecisionFor(saved.ItemID) // 合并决议多槽：按项领决议
	} else {
		decision = a.src.TakeDecision() // 旧单卡挂起态（升级前 checkpoint 重放）
	}
	if decision == nil {
		// fail-closed：恢复但无决议 → 拒绝（绝不放行）。以工具结果形态回喂
		// 模型（Go error 会终止整个 run——拒绝应让模型可见并可调整）。
		return json.RawMessage(`{"ok":false,"error":"审批通道不可用（无决议到达），本次操作默认拒绝（fail-closed）——请向用户确认后再试"}`), nil
	}
	if !decision.Approve {
		reason := decision.Reason
		if reason == "" {
			reason = "用户未提供原因"
		}
		// 信封走 marshal（安全审查 2026-09-06：reason 是用户自由文本，含引号/
		// 换行时 Sprintf 手拼即非法 JSON——ToolResultDigest 解不出 ok 键会把
		// 拒绝误判为成功；与 tools.Fail 同源形态）
		env, _ := json.Marshal(map[string]any{
			"ok":    false,
			"error": "disapproved: " + reason + "——用户拒绝本次操作，请调整方案或向用户确认"})
		return json.RawMessage(env), nil
	}
	// 批准：plan 档授权本轮后续写。强制审批卡例外（安全审查 2026-09-06）——
	// ArgsForce 契约「人批准后本次代执行」「本确认不可被模式授权语义替代」：
	// 批准一张强制卡不得顺带授予本轮全部写免审（放权面意外扩大）。
	if a.mode == "plan" && !saved.Forced {
		a.src.GrantTurn()
	}
	runArgs := string(args)
	if saved.Args != "" {
		runArgs = saved.Args
	}
	return a.t.Invoke(ctx, json.RawMessage(runArgs))
}

// WrapTools 组装期包装：全量工具内层套 validate（入参 schema 子集校验）+
// errFeed（业务错误/校验失败回喂模型）+ guard（防死循环/硬上限）；写工具按
// 模式再套审批 wrapper，读工具裸传。挂起哨兵（*contract.Suspend）经 errFeed
// 直通（ask_user 同构——包装链不吞挂起信号，故无需裸传名单）。写工具的参数声明
// 登记到审批 wrapper：带原文时审批前先预检入参（见 approvalTool.Invoke）。
func WrapTools(ts []contract.Tool, src DecisionSource, mode string, cfg ApprovalConfig) []contract.Tool {
	out := make([]contract.Tool, 0, len(ts))
	for _, t := range ts {
		fed := mid.Guard(mid.ErrFeed(mid.Validate(t)))
		name := t.Info().Name
		if !cfg.IsWrite(name) {
			out = append(out, fed)
			continue
		}
		at := &approvalTool{t: fed, src: src, mode: mode, opName: name, cfg: cfg, params: paramsOf(t)}
		// diff 载荷探测在未包装的原始工具 t 上做——fed/Guard 包装会隐藏可选接口
		if dp, ok := t.(contract.DiffProvider); ok {
			at.diff = dp.ApprovalDiff
		}
		out = append(out, at)
	}
	return out
}

// paramsOf 工具的参数声明（Info 为 nil 的工具 = 无声明，不预检）。
func paramsOf(t contract.Tool) *contract.Schema {
	if info := t.Info(); info != nil {
		return info.Params
	}
	return nil
}
