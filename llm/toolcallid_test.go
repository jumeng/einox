package llm

// 调用 id 规范化单测：空 id 补生成 / 同一条消息内重复 id 给后者换新 / 正常
// id 原样透传（指针同一）/ 流式「首见即定」与分片一致 / 作用域按调用隔离 /
// 错误透传 / 生成 id 不与已见 id 相撞。设计件
// findings/2026-12-10-tool-call-id-design.md C 节。

import (
	"context"
	"errors"
	"io"
	"reflect"
	"regexp"
	"testing"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/schema"
)

// tcidStub 回放预设输出的假模型：Generate 回单条消息；Stream 逐帧回放
// （frames 里的 nil 元素 = 发一个空帧），err 非 nil 时在流末尾报错。
type tcidStub struct {
	msg    *schema.Message
	frames []*schema.Message
	err    error
}

func (s *tcidStub) Generate(context.Context, []*schema.Message, ...model.Option) (*schema.Message, error) {
	return s.msg, nil
}

func (s *tcidStub) Stream(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	sr, sw := schema.Pipe[*schema.Message](len(s.frames) + 1)
	go func() {
		defer sw.Close()
		for _, f := range s.frames {
			sw.Send(f, nil)
		}
		if s.err != nil {
			sw.Send(nil, s.err)
		}
	}()
	return sr, nil
}

var genIDPat = regexp.MustCompile(`^tc[0-9a-f]{16}$`)

// frag 流式分片形态的调用（Index 锚；id / name / args 按给定的填）。
func frag(i int, id, name, args string) schema.ToolCall {
	return schema.ToolCall{Index: &i, ID: id, Type: "function", Function: schema.FunctionCall{Name: name, Arguments: args}}
}

// call 完整调用形态（Index 空）。
func call(id, name, args string) schema.ToolCall {
	return schema.ToolCall{ID: id, Type: "function", Function: schema.FunctionCall{Name: name, Arguments: args}}
}

func frame(tcs ...schema.ToolCall) *schema.Message {
	return &schema.Message{Role: schema.Assistant, ToolCalls: tcs}
}

func idsOf(m *schema.Message) []string {
	var out []string
	for _, tc := range m.ToolCalls {
		out = append(out, tc.ID)
	}
	return out
}

// streamOf 经包装收尽一条流：返回各帧（nil 帧保留为 nil）与首个非 EOF 错误。
func streamOf(t *testing.T, m model.BaseModel[*schema.Message]) ([]*schema.Message, error) {
	t.Helper()
	sr, err := m.Stream(context.Background(), nil)
	if err != nil {
		return nil, err
	}
	defer sr.Close()
	var out []*schema.Message
	for {
		f, err := sr.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return out, err
		}
		out = append(out, f)
	}
}

func assertIDs(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("调用 id 应为 %v，实得 %v", want, got)
	}
}

func TestToolCallIDModelGenerate(t *testing.T) {
	msgOf := func(tcs ...schema.ToolCall) *schema.Message {
		return &schema.Message{
			Role: schema.Assistant, Content: "先查一下", ReasoningContent: "想想", ToolCalls: tcs,
			ResponseMeta: &schema.ResponseMeta{FinishReason: "tool_calls", Usage: &schema.TokenUsage{PromptTokens: 3, CompletionTokens: 5}},
		}
	}
	t.Run("空 id 补生成", func(t *testing.T) {
		in := msgOf(call("", "read_file", `{"p":"a"}`), call("c2", "list_dir", `{}`))
		out, err := NewToolCallIDModel(&tcidStub{msg: in}).Generate(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		got := idsOf(out)
		if len(got) != 2 || !genIDPat.MatchString(got[0]) || got[1] != "c2" {
			t.Fatalf("空 id 应补成 tc+16 位 hex、正常 id 不动，实得 %v", got)
		}
		// 除 id 之外逐字段相等；上游的消息对象不被改写
		want := msgOf(call(got[0], "read_file", `{"p":"a"}`), call("c2", "list_dir", `{}`))
		if !reflect.DeepEqual(out, want) {
			t.Fatalf("除调用 id 外应逐字段相等：\n实得 %+v\n期望 %+v", out, want)
		}
		if idsOf(in)[0] != "" {
			t.Fatalf("上游消息不应被就地改写，实得 %v", idsOf(in))
		}
	})
	t.Run("重复 id 后者换新", func(t *testing.T) {
		out, err := NewToolCallIDModel(&tcidStub{msg: msgOf(call("c1", "a", `{}`), call("c1", "b", `{}`))}).Generate(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		got := idsOf(out)
		if len(got) != 2 || got[0] != "c1" || !genIDPat.MatchString(got[1]) {
			t.Fatalf("前者保留、后者换新，实得 %v", got)
		}
	})
	t.Run("空与重复混在一起互异", func(t *testing.T) {
		out, err := NewToolCallIDModel(&tcidStub{msg: msgOf(call("", "a", `{}`), call("", "b", `{}`), call("x", "c", `{}`), call("x", "d", `{}`), call("x", "e", `{}`))}).
			Generate(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		got := idsOf(out)
		assertIDs(t, got[2:3], "x")
		uniq := map[string]bool{}
		for _, id := range got {
			if id == "" || uniq[id] {
				t.Fatalf("应全部非空且互异，实得 %v", got)
			}
			uniq[id] = true
		}
	})
	t.Run("正常 id 原样透传(指针同一)", func(t *testing.T) {
		in := msgOf(call("c1", "a", `{}`), call("c2", "b", `{}`))
		out, err := NewToolCallIDModel(&tcidStub{msg: in}).Generate(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if out != in {
			t.Fatal("没有需要改写的调用 id 时应原指针透传")
		}
	})
	t.Run("无 tool call 原样透传(指针同一)", func(t *testing.T) {
		in := msgOf()
		out, err := NewToolCallIDModel(&tcidStub{msg: in}).Generate(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		if out != in {
			t.Fatal("无工具调用的消息应原指针透传")
		}
	})
}

func TestToolCallIDModelStream(t *testing.T) {
	t.Run("首片带 id: 首片原指针、续片跟它", func(t *testing.T) {
		f1, f2 := frame(frag(0, "c1", "read_file", `{"p":`)), frame(frag(0, "", "", `a"}`))
		got, err := streamOf(t, NewToolCallIDModel(&tcidStub{frames: []*schema.Message{f1, f2}}))
		if err != nil || len(got) != 2 {
			t.Fatalf("夹具自检：应收到两帧（err=%v），实得 %d", err, len(got))
		}
		if got[0] != f1 {
			t.Fatal("首片带着可用的 id，应原指针透传")
		}
		assertIDs(t, idsOf(got[1]), "c1")
	})
	t.Run("首片空、后续片带 id: 以首见定的为准", func(t *testing.T) {
		got, err := streamOf(t, NewToolCallIDModel(&tcidStub{frames: []*schema.Message{
			frame(frag(0, "", "read_file", `{"p":`)), frame(frag(0, "late-real", "", `a"}`)),
		}}))
		if err != nil || len(got) != 2 {
			t.Fatalf("夹具自检：应收到两帧（err=%v），实得 %d", err, len(got))
		}
		first := idsOf(got[0])[0]
		if !genIDPat.MatchString(first) || first == "late-real" {
			t.Fatalf("首片无 id 应当场补生成，实得 %q", first)
		}
		assertIDs(t, idsOf(got[1]), first) // 迟到的真实 id 被改写掉
	})
	t.Run("永远空: 同一个生成的 id", func(t *testing.T) {
		got, _ := streamOf(t, NewToolCallIDModel(&tcidStub{frames: []*schema.Message{
			frame(frag(0, "", "read_file", `{"p":`)), frame(frag(0, "", "", `a"}`)),
		}}))
		first := idsOf(got[0])[0]
		if !genIDPat.MatchString(first) {
			t.Fatalf("应补生成，实得 %q", first)
		}
		assertIDs(t, idsOf(got[1]), first)
	})
	t.Run("两个 Index 同 id: 前者保留后者换新", func(t *testing.T) {
		got, _ := streamOf(t, NewToolCallIDModel(&tcidStub{frames: []*schema.Message{
			frame(frag(0, "dup", "read_file", `{}`), frag(1, "dup", "write_file", `{}`)),
		}}))
		ids := idsOf(got[0])
		if len(ids) != 2 || ids[0] != "dup" || !genIDPat.MatchString(ids[1]) {
			t.Fatalf("同一条消息内的重复 id：前者保留、后者换新，实得 %v", ids)
		}
	})
	t.Run("同 id 迟到: 改写成该槽首见时定下的 id", func(t *testing.T) {
		got, _ := streamOf(t, NewToolCallIDModel(&tcidStub{frames: []*schema.Message{
			frame(frag(0, "x", "a", `{}`)), frame(frag(1, "", "b", `{"k":`)), frame(frag(1, "x", "", `1}`)),
		}}))
		assertIDs(t, idsOf(got[0]), "x")
		second := idsOf(got[1])[0]
		if !genIDPat.MatchString(second) {
			t.Fatalf("槽 1 首见无 id 应补生成，实得 %q", second)
		}
		assertIDs(t, idsOf(got[2]), second) // 迟到的 x 不跟——它已是槽 0 的 id
	})
	t.Run("与文本分片混排: 文本帧原指针透传", func(t *testing.T) {
		text1 := &schema.Message{Role: schema.Assistant, Content: "先查"}
		text2 := &schema.Message{Role: schema.Assistant, Content: "再写"}
		tool := frame(frag(0, "c1", "read_file", `{}`))
		got, _ := streamOf(t, NewToolCallIDModel(&tcidStub{frames: []*schema.Message{text1, tool, text2}}))
		if len(got) != 3 || got[0] != text1 || got[1] != tool || got[2] != text2 {
			t.Fatalf("正常 id 的工具帧与文本帧都应原指针透传，实得 %d 帧", len(got))
		}
	})
	t.Run("无 tool call 原样透传", func(t *testing.T) {
		text := &schema.Message{Role: schema.Assistant, Content: "答复", ResponseMeta: &schema.ResponseMeta{FinishReason: "stop"}}
		got, _ := streamOf(t, NewToolCallIDModel(&tcidStub{frames: []*schema.Message{text}}))
		if len(got) != 1 || got[0] != text {
			t.Fatal("无工具调用的帧应原指针透传")
		}
	})
	t.Run("Index 为空的调用逐条独立判", func(t *testing.T) {
		got, _ := streamOf(t, NewToolCallIDModel(&tcidStub{frames: []*schema.Message{
			frame(call("", "a", `{}`)), frame(call("", "b", `{}`)),
		}}))
		a, b := idsOf(got[0])[0], idsOf(got[1])[0]
		if !genIDPat.MatchString(a) || !genIDPat.MatchString(b) || a == b {
			t.Fatalf("两个空调用 id 应各补各的，实得 %q / %q", a, b)
		}
	})
	t.Run("空帧透传", func(t *testing.T) {
		got, err := streamOf(t, NewToolCallIDModel(&tcidStub{frames: []*schema.Message{nil, frame(call("c1", "a", `{}`))}}))
		if err != nil || len(got) != 2 || got[0] != nil {
			t.Fatalf("空帧应原样透传（err=%v），实得 %d 帧", err, len(got))
		}
	})
}

// TestToolCallIDScopePerCall 作用域按调用隔离：同一个包装连续两次调用，各管
// 各的一条 assistant 消息——第二次的 c1 不算第一次的重复（跨消息不处理）。
func TestToolCallIDScopePerCall(t *testing.T) {
	w := NewToolCallIDModel(&tcidStub{frames: []*schema.Message{frame(call("c1", "a", `{}`))}})
	for i := 0; i < 2; i++ {
		got, err := streamOf(t, w)
		if err != nil || len(got) != 1 {
			t.Fatalf("第 %d 次调用应收到一帧（err=%v）", i+1, err)
		}
		assertIDs(t, idsOf(got[0]), "c1")
	}
}

// TestToolCallIDModelStreamErrorPassthrough 错误原样透传（包装不吞不换）。
func TestToolCallIDModelStreamErrorPassthrough(t *testing.T) {
	boom := errors.New("boom")
	got, err := streamOf(t, NewToolCallIDModel(&tcidStub{frames: []*schema.Message{frame(call("", "a", `{}`))}, err: boom}))
	if !errors.Is(err, boom) || len(got) != 1 {
		t.Fatalf("错误应原样透传，实得 err=%v / %d 帧", err, len(got))
	}
}

// TestToolCallIDScopeNoCollision 生成 id 不与已见 id 相撞：撞上就重生成。
func TestToolCallIDScopeNoCollision(t *testing.T) {
	seqGen := func(seq ...string) func() string {
		return func() string {
			id := seq[0]
			seq = seq[1:]
			return id
		}
	}
	newScope := func(gen func() string) *callIDScope {
		return &callIDScope{gen: gen, seen: map[string]bool{}, slots: map[int]string{}}
	}
	t.Run("生成结果撞上已占用的 id: 重生成", func(t *testing.T) {
		got, _ := newScope(seqGen("c1", "c1", "fresh")).normalize([]schema.ToolCall{call("c1", "a", `{}`), call("", "b", `{}`)})
		assertIDs(t, []string{got[0].ID, got[1].ID}, "c1", "fresh")
	})
	t.Run("生成结果恰好等于随后才到的模型 id: 那个模型 id 让位", func(t *testing.T) {
		// 唯一性不依赖到达顺序：先到的生成结果占用在先，后到的同值模型 id 按「重复」换新。
		got, _ := newScope(seqGen("x", "x2")).normalize([]schema.ToolCall{call("", "a", `{}`), call("x", "b", `{}`)})
		assertIDs(t, []string{got[0].ID, got[1].ID}, "x", "x2")
	})
}
