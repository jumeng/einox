package einoext

// MCP 多 server 装配面回归（设计件 findings/2026-12-07-mcp-faces-design.md）。
// 替身分层：同进程传输（client.NewInProcessClient——零网络零子进程）经 dial
// 注入；真实子进程用「测试二进制自身再执行」（EINOX_MCP_HELPER=1 环境闸）
// 跑最小 stdio server，验证 Close 回收、Dir/Env 生效、stderr 排空、掉线裁定；
// streamable HTTP 与 SSE 走 httptest + mcp-go server（真传输、回环地址）。
// legacy nil-face 守卫的 golden 同文件。

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cloudwego/eino/components/tool"
	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/tools"
)

// TestMain stdio 替身子进程入口：EINOX_MCP_HELPER=1 时本测试二进制充当最小
// MCP stdio server（echo/pwd/pid/env/chatty 五工具；另设 EINOX_MCP_HELPER_RICH=1
// 时追加富 schema 工具——不设时清单不变，TestMCPFacesStdioChildLifecycle
// 断言 ToolCount == 5），否则正常跑测试。
func TestMain(m *testing.M) {
	if os.Getenv("EINOX_MCP_HELPER") == "1" {
		os.Exit(runStdioHelper())
	}
	os.Exit(m.Run())
}

func runStdioHelper() int {
	srv := server.NewMCPServer("helper", "1.0")
	text := func(s string) func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(s), nil
		}
	}
	srv.AddTool(mcp.NewTool("echo", mcp.WithDescription("回显"), mcp.WithString("text", mcp.Required())),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(req.GetString("text", "")), nil
		})
	wd, _ := os.Getwd()
	srv.AddTool(mcp.NewTool("pwd", mcp.WithDescription("工作目录")), text(wd))
	srv.AddTool(mcp.NewTool("pid", mcp.WithDescription("进程号")), text(fmt.Sprint(os.Getpid())))
	srv.AddTool(mcp.NewTool("env", mcp.WithDescription("环境变量")), text(os.Getenv("EINOX_MCP_HELPER_TOKEN")))
	// chatty 往 stderr 写 200KiB：父进程不排空则写满 64KiB 管道缓冲即永久阻塞
	srv.AddTool(mcp.NewTool("chatty", mcp.WithDescription("刷 stderr")), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		_, _ = io.WriteString(os.Stderr, strings.Repeat("x", 200<<10))
		return mcp.NewToolResultText("ok"), nil
	})
	if os.Getenv("EINOX_MCP_HELPER_RICH") == "1" {
		addRichSchemaTools(srv) // 富 schema 替身（mcpschema_test.go）
	}
	if err := server.ServeStdio(srv); err != nil {
		return 3
	}
	return 0
}

// dialCounter 测试拨号器：按 server 名分派（登记了的走替身，其余落真实
// dialMCP），并计每 server 拨号次数——Reload 差量的判据。
type dialCounter struct {
	mu          sync.Mutex
	mk          map[string]func(context.Context) (*client.Client, error)
	n           map[string]int
	wait        time.Duration // 每次替身拨号的人为耗时（并发判据）
	inflight    int32
	maxInflight int32
}

func newDialCounter() *dialCounter {
	return &dialCounter{
		mk: map[string]func(context.Context) (*client.Client, error){},
		n:  map[string]int{},
	}
}

func (d *dialCounter) dial(ctx context.Context, spec MCPSpec) (*client.Client, error) {
	d.mu.Lock()
	d.n[spec.Name]++
	mk := d.mk[spec.Name]
	d.mu.Unlock()
	if mk == nil {
		return dialMCP(ctx, spec)
	}
	cur := atomic.AddInt32(&d.inflight, 1)
	for seen := atomic.LoadInt32(&d.maxInflight); cur > seen; seen = atomic.LoadInt32(&d.maxInflight) {
		if atomic.CompareAndSwapInt32(&d.maxInflight, seen, cur) {
			break
		}
	}
	if d.wait > 0 {
		time.Sleep(d.wait)
	}
	atomic.AddInt32(&d.inflight, -1)
	return mk(ctx)
}

func (d *dialCounter) count(name string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.n[name]
}

func (d *dialCounter) stub(name string, srv *server.MCPServer) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.mk[name] = func(context.Context) (*client.Client, error) { return client.NewInProcessClient(srv) }
}

// echoServer 同进程 MCP server：工具 echo（回显 text 参数入 text 块）。
func echoServer(name string, opts ...server.ServerOption) *server.MCPServer {
	srv := server.NewMCPServer(name, "1.0", opts...)
	srv.AddTool(mcp.NewTool("echo", mcp.WithDescription("回显文本"), mcp.WithString("text", mcp.Required())),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(req.GetString("text", "")), nil
		})
	return srv
}

// inProcSpec 同进程替身的 spec（Cmd 仅满足合法性，不经真实拨号）。
func inProcSpec(name string) MCPSpec {
	return MCPSpec{Name: name, Cmd: "inproc", Trusted: true}
}

func newTestFaces(t *testing.T, ctx context.Context, d mcpDialer, specs ...MCPSpec) *MCPFaces {
	t.Helper()
	f := &MCPFaces{dial: d, servers: map[string]*mcpServer{}}
	if err := f.Reload(ctx, specs); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func toolNames(ts []contract.Tool) []string {
	out := make([]string, 0, len(ts))
	for _, tl := range ts {
		out = append(out, tl.Info().Name)
	}
	return out
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("5s 未满足：%s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// invokeJSON 调用面内工具，断言不返回 Go error 且输出是合法 JSON。
func invokeJSON(t *testing.T, ts []contract.Tool, name, args string) (json.RawMessage, map[string]any) {
	t.Helper()
	for _, tl := range ts {
		if tl.Info().Name != name {
			continue
		}
		out, err := tl.Invoke(context.Background(), json.RawMessage(args))
		if err != nil {
			t.Fatalf("Invoke %s 返回 Go error（应信封回喂）：%v", name, err)
		}
		var m map[string]any
		if err := json.Unmarshal(out, &m); err != nil {
			t.Fatalf("Invoke %s 输出不是合法 JSON：%v\n%.200s", name, err, out)
		}
		return out, m
	}
	t.Fatalf("工具 %s 不在面内", name)
	return nil, nil
}

// soleText 断言输出恰一个 text 块并取其文本。
func soleText(t *testing.T, m map[string]any) string {
	t.Helper()
	content, _ := m["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("应恰一个内容块，实得 %.200v", m["content"])
	}
	b, _ := content[0].(map[string]any)
	if b["type"] != "text" {
		t.Fatalf("应为 text 块：%v", b)
	}
	s, _ := b["text"].(string)
	return s
}

func callText(t *testing.T, ts []contract.Tool, name, args string) string {
	t.Helper()
	_, m := invokeJSON(t, ts, name, args)
	return soleText(t, m)
}

func alive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil || proc == nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

// TestMCPSanitizeName 上游 sanitizeMcpName 逐例对照（[a-zA-Z0-9_-] 之外换 _、
// 连续 _ 折叠、空串 → unknown、首尾下划线不剥）。
func TestMCPSanitizeName(t *testing.T) {
	cases := map[string]string{
		"fs":           "fs",
		"my-server_1":  "my-server_1",
		"a.b":          "a_b",
		"a b":          "a_b",
		"a._b":         "a_b", // 原有下划线与替换出的下划线一并折叠
		"tool__name":   "tool_name",
		`a//b\c`:       "a_b_c",
		"x-\ty":        "x-_y",
		"_lead_":       "_lead_",
		"___":          "_",
		"$$$":          "_",
		"":             "unknown",
		"你好":           "_",
		"读 file.md 文件": "_file_md_", // 正则无 u 标志:CJK 同样被替换
	}
	for in, want := range cases {
		if got := sanitizeMCPName(in); got != want {
			t.Errorf("sanitize(%q) = %q，应 %q", in, got, want)
		}
	}
}

// TestMCPFacesMultiServerConcurrent 多 server 并发连接 + 工具名 mcp__<server>__
// <tool> + 跨 server 撞名后写覆盖、位置随首现 + 状态与 ToolCount。
func TestMCPFacesMultiServerConcurrent(t *testing.T) {
	d := newDialCounter()
	d.wait = 300 * time.Millisecond
	d.stub("fs", echoServer("fs"))
	textServer := func(body string) *server.MCPServer {
		s := server.NewMCPServer("x", "1.0")
		s.AddTool(mcp.NewTool("x", mcp.WithDescription("撞名工具")), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(body), nil
		})
		return s
	}
	d.stub("a_b", textServer("first"))
	d.stub("a.b", textServer("second"))

	f := newTestFaces(t, context.Background(), d.dial, inProcSpec("fs"), inProcSpec("a_b"), inProcSpec("a.b"))

	if got := atomic.LoadInt32(&d.maxInflight); got < 2 {
		t.Errorf("三个 server 应并发连接，同时在飞峰值 = %d", got)
	}
	want := []string{"mcp__fs__echo", "mcp__a_b__x"}
	if got := toolNames(f.Tools()); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("工具面 = %v，应 %v（a_b 与 a.b 的 x 撞名：后写覆盖、位置随首现）", got, want)
	}
	if got := callText(t, f.Tools(), "mcp__a_b__x", `{}`); got != "second" {
		t.Fatalf("撞名工具应路由到后写的 a.b，实得 %q", got)
	}
	st := f.Status()
	for _, name := range []string{"fs", "a_b", "a.b"} {
		if st[name].Status != MCPStatusConnected || st[name].ToolCount != 1 || st[name].Transport != MCPTransportStdio {
			t.Errorf("server %q 状态 = %+v", name, st[name])
		}
	}
}

// TestMCPFacesFailureIsolated 单 server 失败不拖累其余：不存在的可执行文件
// （真实拨号）→ failed/process_start_failed；同批其余 connected。
func TestMCPFacesFailureIsolated(t *testing.T) {
	d := newDialCounter()
	d.stub("good", echoServer("good"))
	bad := MCPSpec{Name: "bad", Cmd: "/nonexistent/einox-mcp-probe-xyz", Trusted: true}
	f := newTestFaces(t, context.Background(), d.dial, bad, inProcSpec("good"))

	st := f.Status()
	if st["bad"].Status != MCPStatusFailed || st["bad"].FailureKind != MCPFailureProcessStartFailed || st["bad"].Err == "" {
		t.Errorf("bad 应 failed/process_start_failed，实得 %+v", st["bad"])
	}
	if st["good"].Status != MCPStatusConnected {
		t.Errorf("good 不应被拖累：%+v", st["good"])
	}
	if names := toolNames(f.Tools()); len(names) != 1 || names[0] != "mcp__good__echo" {
		t.Fatalf("工具面 = %v", names)
	}
}

// TestMCPFacesGateStates 不连接的几态（config_invalid / disabled / untrusted）
// ——一次拨号都不发起（零值 fail-closed：Trusted 缺省即 untrusted）。
func TestMCPFacesGateStates(t *testing.T) {
	d := newDialCounter()
	specs := []MCPSpec{
		{Name: "none", Trusted: true},                                 // 无 url 无 cmd
		{Name: "both", URL: "http://x", Cmd: "y", Trusted: true},      // 并设
		{Name: "weird", URL: "http://x", Transport: "carrier-pigeon"}, // 未知传输
		{Name: "stdio-nocmd", Transport: MCPTransportStdio, URL: "http://x", Trusted: true},
		{Name: "remote-nourl", Transport: MCPTransportHTTP, Cmd: "y", Trusted: true},
		{Name: "off", Cmd: "y", Trusted: true, Disabled: true},
		{Name: "unreviewed", Cmd: "y"}, // Trusted 零值
		{Name: "unreviewed-off", Cmd: "y", Disabled: true},
	}
	f := newTestFaces(t, context.Background(), d.dial, specs...)

	want := map[string]string{
		"none": MCPStatusFailed, "both": MCPStatusFailed, "weird": MCPStatusFailed,
		"stdio-nocmd": MCPStatusFailed, "remote-nourl": MCPStatusFailed,
		"off": MCPStatusDisabled, "unreviewed": MCPStatusUntrusted, "unreviewed-off": MCPStatusDisabled,
	}
	st := f.Status()
	for name, w := range want {
		if st[name].Status != w {
			t.Errorf("server %q 状态 = %q，应 %q（%+v）", name, st[name].Status, w, st[name])
		}
	}
	for _, name := range []string{"none", "both", "weird", "stdio-nocmd", "remote-nourl"} {
		if st[name].FailureKind != MCPFailureConfigInvalid {
			t.Errorf("server %q 应 config_invalid：%+v", name, st[name])
		}
	}
	if len(d.n) != 0 {
		t.Fatalf("这几态均不应发起拨号，实得 %v", d.n)
	}
	if ts := f.Tools(); len(ts) != 0 {
		t.Fatalf("工具面应空：%v", toolNames(ts))
	}
	if st["off"].Transport != MCPTransportStdio || st["weird"].Transport != "carrier-pigeon" {
		t.Errorf("Transport 应如实回显：%+v / %+v", st["off"], st["weird"])
	}
}

// helperSpec 真实 stdio 替身子进程的 spec（本测试二进制 + 环境闸）。
func helperSpec(t *testing.T) MCPSpec {
	t.Helper()
	self, err := filepath.Abs(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	return MCPSpec{
		Name: "helper", Cmd: self,
		Env:  []string{"EINOX_MCP_HELPER=1", "EINOX_MCP_HELPER_TOKEN=tok-42"},
		Dir:  t.TempDir(),
		Args: []string{},
	}
}

// TestMCPFacesStdioChildLifecycle 真实 stdio 子进程：连接、Dir/Env 生效、
// stderr 排空（chatty 往 stderr 写 200KiB 不卡死）、Close 后子进程退出。
func TestMCPFacesStdioChildLifecycle(t *testing.T) {
	spec := helperSpec(t)
	spec.Trusted = true
	f := newTestFaces(t, context.Background(), nil, spec)
	if st := f.Status()["helper"]; st.Status != MCPStatusConnected || st.ToolCount != 5 {
		t.Fatalf("应连接并列举到 5 个工具：%+v", st)
	}
	ts := f.Tools()

	if got := callText(t, ts, "mcp__helper__pwd", `{}`); got != filepath.Clean(spec.Dir) && got != symlinkResolved(spec.Dir) {
		t.Fatalf("子进程 cwd 应为 Dir=%s，实得 %s", spec.Dir, got)
	}
	if got := callText(t, ts, "mcp__helper__env", `{}`); got != "tok-42" {
		t.Fatalf("Env 未生效：%q", got)
	}
	if got := callText(t, ts, "mcp__helper__echo", `{"text":"你好"}`); got != "你好" {
		t.Fatalf("参数未原样透传：%q", got)
	}

	chatty := make(chan string, 1)
	go func() { chatty <- callText(t, ts, "mcp__helper__chatty", `{}`) }()
	select {
	case got := <-chatty:
		if got != "ok" {
			t.Fatalf("chatty 应返回 ok：%q", got)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("chatty 8s 未返回——子进程 stderr 未排空即写满管道卡死")
	}

	var pid int
	fmt.Sscan(callText(t, ts, "mcp__helper__pid", `{}`), &pid)
	if !alive(pid) {
		t.Fatalf("子进程 %d 连接期间应存活", pid)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	waitFor(t, "Close 后 stdio 子进程退出", func() bool { return !alive(pid) })
	if st := f.Status()["helper"]; st.Status != MCPStatusDisconnected {
		t.Errorf("Close 后应 disconnected：%+v", st)
	}
	if ts := f.Tools(); len(ts) != 0 {
		t.Errorf("Close 后工具面应空：%v", toolNames(ts))
	}
	if err := f.Close(); err != nil {
		t.Errorf("Close 应幂等：%v", err)
	}
}

func symlinkResolved(p string) string {
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		return ""
	}
	return r
}

// TestMCPFacesLostAfterConnected 连接成功后掉线（子进程被外部杀死）：下一次
// 调用得失败信封（非 Go error），状态转 disconnected/unexpected_disconnect，
// 工具面随之清空。
func TestMCPFacesLostAfterConnected(t *testing.T) {
	spec := helperSpec(t)
	spec.Trusted = true
	f := newTestFaces(t, context.Background(), nil, spec)
	ts := f.Tools()
	var pid int
	fmt.Sscan(callText(t, ts, "mcp__helper__pid", `{}`), &pid)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	// 子进程已死，但 Close 之前它是僵尸——kill(pid,0) 仍成功，不能拿它判退出；
	// 下一次调用读到管道 EOF 即报连接丢失
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, m := invokeJSON(t, ts, "mcp__helper__echo", `{"text":"x"}`)
		if m["ok"] == false {
			if !strings.Contains(fmt.Sprint(m["error"]), "connection lost") {
				t.Fatalf("掉线后应报连接丢失：%v", m)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("子进程已死，调用仍成功：%v", m)
		}
		time.Sleep(20 * time.Millisecond)
	}
	st := f.Status()["helper"]
	if st.Status != MCPStatusDisconnected || st.FailureKind != MCPFailureUnexpectedDisconnect {
		t.Errorf("掉线后应 disconnected/unexpected_disconnect：%+v", st)
	}
	if ts := f.Tools(); len(ts) != 0 {
		t.Errorf("掉线后工具面应空：%v", toolNames(ts))
	}
	if err := f.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	waitFor(t, "Close 收尸后子进程彻底退出", func() bool { return !alive(pid) })
}

// TestMCPFacesReloadDiff 差量：同配置保留连接（不重拨）/ spec 变更重连 / 移除
// 断开并出表 / failed 重试 / 信任翻转 / 重名整批拒绝零副作用 / Close 后拒。
func TestMCPFacesReloadDiff(t *testing.T) {
	ctx := context.Background()
	d := newDialCounter()
	d.stub("a", echoServer("a"))
	d.stub("b", echoServer("b"))
	f := newTestFaces(t, ctx, d.dial, inProcSpec("a"), inProcSpec("b"))
	before := f.Tools()

	if err := f.Reload(ctx, []MCPSpec{inProcSpec("a"), inProcSpec("b")}); err != nil {
		t.Fatalf("同配置 Reload: %v", err)
	}
	if d.count("a") != 1 || d.count("b") != 1 {
		t.Fatalf("同配置不应重拨：a=%d b=%d", d.count("a"), d.count("b"))
	}
	if after := f.Tools(); len(after) != len(before) || after[0] != before[0] {
		t.Error("同配置 Reload 应保留原工具对象（连接未动）")
	}

	changed := inProcSpec("a")
	changed.TimeoutMs = 1000
	if err := f.Reload(ctx, []MCPSpec{changed, inProcSpec("b")}); err != nil {
		t.Fatalf("变更 Reload: %v", err)
	}
	if d.count("a") != 2 || d.count("b") != 1 {
		t.Fatalf("仅变更的 a 应重拨：a=%d b=%d", d.count("a"), d.count("b"))
	}

	if err := f.Reload(ctx, []MCPSpec{inProcSpec("b")}); err != nil {
		t.Fatalf("移除 Reload: %v", err)
	}
	if _, ok := f.Status()["a"]; ok {
		t.Error("移出的 server 不应再出现在 Status")
	}
	if names := toolNames(f.Tools()); len(names) != 1 || names[0] != "mcp__b__echo" {
		t.Errorf("工具面 = %v", names)
	}

	if err := f.Reload(ctx, []MCPSpec{inProcSpec("b"), inProcSpec("b")}); err == nil {
		t.Fatal("重名应整批拒绝")
	}
	if d.count("b") != 1 || f.Status()["b"].Status != MCPStatusConnected {
		t.Errorf("重名拒绝应零副作用：b 拨号 %d 次，状态 %+v", d.count("b"), f.Status()["b"])
	}

	// failed 态重试：不存在的可执行文件每轮 Reload 重拨一次
	bad := MCPSpec{Name: "bad", Cmd: "/nonexistent/einox-mcp-probe-xyz", Trusted: true}
	for i := 1; i <= 2; i++ {
		if err := f.Reload(ctx, []MCPSpec{inProcSpec("b"), bad}); err != nil {
			t.Fatalf("含 failed 的 Reload 不应报错: %v", err)
		}
		if d.count("bad") != i || d.count("b") != 1 {
			t.Fatalf("failed 应每次 Reload 重试、connected 不重拨：bad=%d b=%d", d.count("bad"), d.count("b"))
		}
	}

	// 信任翻转走同一差量：unreviewed 由 untrusted 转 trusted 后才连接
	d.stub("proj", echoServer("proj"))
	unreviewed := MCPSpec{Name: "proj", Cmd: "inproc"}
	if err := f.Reload(ctx, []MCPSpec{inProcSpec("b"), unreviewed}); err != nil {
		t.Fatal(err)
	}
	if d.count("proj") != 0 || f.Status()["proj"].Status != MCPStatusUntrusted {
		t.Fatalf("untrusted 不应拨号：n=%d %+v", d.count("proj"), f.Status()["proj"])
	}
	unreviewed.Trusted = true
	if err := f.Reload(ctx, []MCPSpec{inProcSpec("b"), unreviewed}); err != nil {
		t.Fatal(err)
	}
	if d.count("proj") != 1 || f.Status()["proj"].Status != MCPStatusConnected {
		t.Fatalf("信任后应连接：n=%d %+v", d.count("proj"), f.Status()["proj"])
	}

	// Close 不动 failed 原态：让 bad 回到表里（再试一次仍失败）
	if err := f.Reload(ctx, []MCPSpec{inProcSpec("b"), unreviewed, bad}); err != nil {
		t.Fatal(err)
	}
	if f.Status()["bad"].Status != MCPStatusFailed {
		t.Fatalf("bad 应仍 failed：%+v", f.Status()["bad"])
	}

	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for _, name := range []string{"b", "proj"} {
		if st := f.Status()[name]; st.Status != MCPStatusDisconnected || st.ToolCount != 0 {
			t.Errorf("Close 后 %q 应 disconnected 且 ToolCount 归零：%+v", name, st)
		}
	}
	if st := f.Status()["bad"]; st.Status != MCPStatusFailed {
		t.Errorf("Close 不改 failed 原态：%+v", st)
	}
	if err := f.Reload(ctx, []MCPSpec{inProcSpec("b")}); err != ErrMCPFacesClosed {
		t.Errorf("Close 后 Reload 应 ErrMCPFacesClosed，实得 %v", err)
	}
}

// TestMCPFacesConnectingVisible 连接在途时 Status 即可见 connecting（装配方
// 可在 goroutine 里 Reload，轮次路径读快照不阻塞）。
func TestMCPFacesConnectingVisible(t *testing.T) {
	release := make(chan struct{})
	d := newDialCounter()
	srv := echoServer("slow")
	d.mu.Lock()
	d.mk["slow"] = func(ctx context.Context) (*client.Client, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return client.NewInProcessClient(srv)
	}
	d.mu.Unlock()

	f := &MCPFaces{dial: d.dial, servers: map[string]*mcpServer{}}
	t.Cleanup(func() { _ = f.Close() })
	done := make(chan error, 1)
	go func() { done <- f.Reload(context.Background(), []MCPSpec{inProcSpec("slow")}) }()
	waitFor(t, "connecting 可见", func() bool { return f.Status()["slow"].Status == MCPStatusConnecting })
	if ts := f.Tools(); len(ts) != 0 {
		t.Fatalf("在途时工具面应空：%v", toolNames(ts))
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if st := f.Status()["slow"]; st.Status != MCPStatusConnected {
		t.Fatalf("放行后应 connected：%+v", st)
	}
}

// TestMCPFacesConnectTimeout 连接超时：拨号阻塞到超时 → failed/connection_
// timeout（spec 超时生效，Reload 如期返回）。
func TestMCPFacesConnectTimeout(t *testing.T) {
	d := newDialCounter()
	d.mu.Lock()
	d.mk["hang"] = func(ctx context.Context) (*client.Client, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	d.mu.Unlock()
	spec := inProcSpec("hang")
	spec.TimeoutMs = 200
	start := time.Now()
	f := newTestFaces(t, context.Background(), d.dial, spec)
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("超时应按时返回，实耗 %v", el)
	}
	st := f.Status()["hang"]
	if st.Status != MCPStatusFailed || st.FailureKind != MCPFailureConnectionTimeout {
		t.Fatalf("应 failed/connection_timeout：%+v", st)
	}
}

// TestMCPFacesToolCallShapes 工具调用的输出形状：成功 = McpToolOutput；isError
// = 失败信封；图片/音频占位；structuredContent 有信息量才带；visibility 过滤；
// 参数透传与 schema 投影。
func TestMCPFacesToolCallShapes(t *testing.T) {
	srv := server.NewMCPServer("shapes", "1.0")
	add := func(tool mcp.Tool, fn func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error)) {
		srv.AddTool(tool, fn)
	}
	plain := func(name string) mcp.Tool { return mcp.NewTool(name, mcp.WithDescription("工具 "+name)) }
	block := func(ctx context.Context, wait time.Duration) (*mcp.CallToolResult, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
			return mcp.NewToolResultText("late"), nil
		}
	}
	add(plain("args"), func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		raw := any(req.Params.RawArguments)
		if len(req.Params.RawArguments) == 0 {
			raw = req.Params.Arguments // 同进程传输不做 JSON 往返：参数即装配方给的 RawMessage
		}
		b, _ := json.Marshal(raw)
		return mcp.NewToolResultText(string(b)), nil
	})
	add(plain("structured"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content:           []mcp.Content{mcp.TextContent{Type: "text", Text: "概要"}},
			StructuredContent: map[string]any{"rows": []any{1, 2}},
		}, nil
	})
	add(plain("structured-empty"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content:           []mcp.Content{mcp.TextContent{Type: "text", Text: "x"}},
			StructuredContent: map[string]any{},
		}, nil
	})
	add(plain("multi"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{
			mcp.TextContent{Type: "text", Text: "第一段"},
			mcp.TextContent{Type: "text", Text: ""},
			mcp.ImageContent{Type: "image", Data: "AAAA", MIMEType: "image/png"},
			mcp.AudioContent{Type: "audio", Data: "AAAA", MIMEType: "audio/wav"},
		}}, nil
	})
	add(plain("boom"), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{
			Content:           []mcp.Content{mcp.TextContent{Type: "text", Text: "磁盘已满"}},
			StructuredContent: map[string]any{"code": 42},
			IsError:           true,
		}, nil
	})
	add(plain("slow"), func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return block(ctx, 3*time.Second)
	})
	metaTool := plain("meta-slow")
	metaTool.Meta = mcp.NewMetaFromMap(map[string]any{"timeoutMs": 1000}) // 下限 1000ms(低于即视为未声明)
	add(metaTool, func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return block(ctx, 3*time.Second)
	})
	droppedTool := plain("meta-dropped")
	droppedTool.Meta = mcp.NewMetaFromMap(map[string]any{"timeoutMs": 500})
	add(droppedTool, func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return block(ctx, 300*time.Millisecond)
	})
	uiOnly := plain("ui-only")
	uiOnly.Meta = mcp.NewMetaFromMap(map[string]any{"ui": map[string]any{"visibility": []any{"app"}}})
	add(uiOnly, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ui"), nil
	})
	visBoth := plain("vis-both")
	visBoth.Meta = mcp.NewMetaFromMap(map[string]any{"ui": map[string]any{"visibility": []any{"widget"}}})
	add(visBoth, func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("ok"), nil
	})

	d := newDialCounter()
	d.stub("shapes", srv)
	spec := inProcSpec("shapes")
	spec.TimeoutMs = 5000
	f := newTestFaces(t, context.Background(), d.dial, spec)
	ts := f.Tools()

	// visibility 不含 model 的不进模型面，仍计入 ToolCount；非法值回退缺省
	names := toolNames(ts)
	if contains(names, "mcp__shapes__ui-only") || !contains(names, "mcp__shapes__vis-both") {
		t.Errorf("工具面 = %v", names)
	}
	if st := f.Status()["shapes"]; st.ToolCount != len(names)+1 {
		t.Errorf("ToolCount 应含 UI-only：%d vs 模型可见 %d", st.ToolCount, len(names))
	}

	// 参数原样透传（RawMessage 直达；空参补 {}）
	if got := callText(t, ts, "mcp__shapes__args", `  {"text":"hi","n":1234567890123456789,"nested":{"a":[1,null]}}  `); got != `{"text":"hi","n":1234567890123456789,"nested":{"a":[1,null]}}` {
		t.Fatalf("参数未原样透传：%s", got)
	}
	if got := callText(t, ts, "mcp__shapes__args", ``); got != "{}" {
		t.Fatalf("空参应补 {}：%s", got)
	}

	// structuredContent：有信息量才带、原样；成功文档是 McpToolOutput 形状
	raw, m := invokeJSON(t, ts, "mcp__shapes__structured", `{}`)
	if sc, ok := m["structuredContent"].(map[string]any); !ok || len(sc) != 1 {
		t.Fatalf("应带 structuredContent：%s", raw)
	}
	if _, has := m["isError"]; has {
		t.Errorf("成功文档不应带 isError：%s", raw)
	}
	if _, has := m["ok"]; has {
		t.Errorf("成功文档不应有 ok 键：%s", raw)
	}
	if _, m = invokeJSON(t, ts, "mcp__shapes__structured-empty", `{}`); m["structuredContent"] != nil {
		t.Errorf("空对象 structuredContent 不应带：%v", m)
	}

	// 多块：块原样保序（空文本块也带），图片/音频换占位
	_, m = invokeJSON(t, ts, "mcp__shapes__multi", `{}`)
	content, _ := m["content"].([]any)
	if len(content) != 4 {
		t.Fatalf("应 4 个块：%.200v", m["content"])
	}
	wantText := []string{"第一段", "", "[MCP image content omitted: image/png]", "[MCP audio content omitted: audio/wav]"}
	for i, w := range wantText {
		if b, _ := content[i].(map[string]any); b["type"] != "text" || b["text"] != w {
			t.Errorf("块 %d = %v，应 text %q", i, b, w)
		}
	}

	// isError → 失败信封（上游 formatMcpToolResult 成形：文本空行拼接 + 结构化块）
	raw, m = invokeJSON(t, ts, "mcp__shapes__boom", `{}`)
	if m["ok"] != false || m["error"] != "MCP tool returned an error:\n磁盘已满\n\nStructured content:\n{\"code\":42}" {
		t.Fatalf("isError 信封不符：%s", raw)
	}

	// 超时：_meta.timeoutMs 覆盖出信封（不返回 Go error）；低于下限视为未声明
	raw, m = invokeJSON(t, ts, "mcp__shapes__meta-slow", `{}`)
	if m["ok"] != false || !strings.Contains(fmt.Sprint(m["error"]), "timed out after 1s") {
		t.Fatalf("_meta.timeoutMs 覆盖应生效：%s", raw)
	}
	if got := callText(t, ts, "mcp__shapes__meta-dropped", `{}`); got != "late" {
		t.Fatalf("低于下限的 timeoutMs 应视为未声明（5s 内跑完）：%q", got)
	}

	// 会话取消：上抛 ctx 错误，不伪装成工具失败
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var slow contract.Tool
	for _, tl := range ts {
		if tl.Info().Name == "mcp__shapes__slow" {
			slow = tl
		}
	}
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	if out, err := slow.Invoke(ctx, json.RawMessage(`{}`)); err == nil || out != nil {
		t.Fatalf("会话取消应上抛 ctx 错误：out=%s err=%v", out, err)
	}

	// 参数 schema：最小子集投影（未声明 type 补 object）
	for _, tl := range ts {
		if tl.Info().Name == "mcp__shapes__vis-both" && (tl.Info().Params == nil || tl.Info().Params.Type != "object") {
			t.Fatalf("参数 schema 应投影为 object：%+v", tl.Info().Params)
		}
	}
}

// TestMCPFacesBudget 结果预算：超 50_000 字节 → 单文本块 = 头部 + 截断后缀，
// 合法 JSON、总长不超、rune 安全；未超限原样。
func TestMCPFacesBudget(t *testing.T) {
	srv := server.NewMCPServer("big", "1.0")
	add := func(name, text string) {
		srv.AddTool(mcp.NewTool(name, mcp.WithDescription("大结果")), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(text), nil
		})
	}
	add("ascii", strings.Repeat("a", 60_000))
	add("cjk", strings.Repeat("中", 20_000)) // 60_000 字节
	add("quotey", strings.Repeat(`" "\\" `, 9_000))
	add("small", strings.Repeat("b", 40_000))
	d := newDialCounter()
	d.stub("big", srv)
	f := newTestFaces(t, context.Background(), d.dial, inProcSpec("big"))

	if got := callText(t, f.Tools(), "mcp__big__small", `{}`); got != strings.Repeat("b", 40_000) {
		t.Fatalf("未超限应原样：len=%d", len(got))
	}
	for _, name := range []string{"ascii", "cjk", "quotey"} {
		raw, m := invokeJSON(t, f.Tools(), "mcp__big__"+name, `{}`)
		text := soleText(t, m)
		if len(raw) > mcpMaxModelBytes {
			t.Errorf("%s：总长 %d 超上限", name, len(raw))
		}
		if !strings.Contains(text, "[Tool output truncated by resultBudget: originalBytes=") ||
			!strings.HasSuffix(text, fmt.Sprintf("maxModelBytes=%d, strategy=truncate]", mcpMaxModelBytes)) {
			t.Errorf("%s：缺截断后缀：%q", name, tail(text, 140))
		}
		if !utf8Valid(text) {
			t.Errorf("%s：截断切坏了 UTF-8", name)
		}
		if head, _, ok := strings.Cut(text, "\n\n[Tool output truncated"); ok && len(head) < 1000 {
			t.Errorf("%s：头部保留过少（%d 字节）", name, len(head))
		}
	}
	if got := callText(t, f.Tools(), "mcp__big__cjk", `{}`); !strings.HasPrefix(got, "中中中") || strings.Contains(got[:9000], "\uFFFD") {
		t.Errorf("cjk 头部应完整保留：%q", got[:9])
	}
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func utf8Valid(s string) bool {
	for _, r := range s {
		if r == '\uFFFD' {
			return false
		}
	}
	return true
}

// TestMCPFacesListChanged tools/list_changed → 后台重拉，工具面与 ToolCount 换新。
func TestMCPFacesListChanged(t *testing.T) {
	srv := echoServer("live", server.WithToolCapabilities(true))
	d := newDialCounter()
	d.stub("live", srv)
	f := newTestFaces(t, context.Background(), d.dial, inProcSpec("live"))
	if st := f.Status()["live"]; st.Status != MCPStatusConnected || st.ToolCount != 1 {
		t.Fatalf("初始应 1 个工具：%+v", st)
	}

	srv.AddTool(mcp.NewTool("late", mcp.WithDescription("后加的工具")), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("late"), nil
	})
	waitFor(t, "list_changed 后重拉到 2 个工具", func() bool { return f.Status()["live"].ToolCount == 2 })
	if !contains(toolNames(f.Tools()), "mcp__live__late") {
		t.Fatalf("工具面应含后加的工具：%v", toolNames(f.Tools()))
	}

	srv.SetTools()
	waitFor(t, "list_changed 后重拉回 0 个工具", func() bool { return f.Status()["live"].ToolCount == 0 })
	if ts := f.Tools(); len(ts) != 0 {
		t.Fatalf("清单清空后工具面应空：%v", toolNames(ts))
	}
}

// TestMCPFacesHTTPTransports 真传输回环：streamable HTTP（请求头送达、工具
// 调用、list_changed 经持续监听可达）、SSE、不可达归类。
func TestMCPFacesHTTPTransports(t *testing.T) {
	ctx := context.Background()
	srv := server.NewMCPServer("remote", "1.0", server.WithToolCapabilities(true))
	srv.AddTool(mcp.NewTool("echo", mcp.WithDescription("回显文本"), mcp.WithString("text", mcp.Required())),
		func(_ context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText(req.GetString("text", "")), nil
		})
	var sawToken atomic.Value
	streamable := server.NewStreamableHTTPServer(srv)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if v := r.Header.Get("X-Einox-Token"); v != "" {
			sawToken.Store(v)
		}
		streamable.ServeHTTP(w, r)
	}))
	t.Cleanup(ts.Close)
	spec := MCPSpec{Name: "remote", URL: ts.URL, Transport: MCPTransportHTTP,
		Headers: map[string]string{"X-Einox-Token": "abc-123"}, Trusted: true}
	f := newTestFaces(t, ctx, nil, spec)

	st := f.Status()["remote"]
	if st.Status != MCPStatusConnected || st.Transport != MCPTransportHTTP {
		t.Fatalf("HTTP 应连接：%+v", st)
	}
	waitFor(t, "请求头送达服务端", func() bool { return sawToken.Load() == "abc-123" })
	if got := callText(t, f.Tools(), "mcp__remote__echo", `{"text":"over http"}`); got != "over http" {
		t.Fatalf("HTTP 工具调用：%q", got)
	}
	srv.AddTool(mcp.NewTool("late", mcp.WithDescription("后加的工具")), func(context.Context, mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return mcp.NewToolResultText("late"), nil
	})
	waitFor(t, "HTTP 持续监听收到 list_changed 后重拉到 2 个工具", func() bool { return f.Status()["remote"].ToolCount == 2 })

	sseSrv := httptest.NewServer(server.NewSSEServer(echoServer("ssebox"), server.WithSSEEndpoint("/sse"), server.WithMessageEndpoint("/message")))
	t.Cleanup(sseSrv.Close)
	sseSpec := MCPSpec{Name: "ssebox", URL: sseSrv.URL + "/sse", Transport: MCPTransportSSE, Trusted: true}
	if err := f.Reload(ctx, []MCPSpec{sseSpec}); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if st := f.Status()["ssebox"]; st.Status != MCPStatusConnected || st.Transport != MCPTransportSSE || st.ToolCount != 1 {
		t.Fatalf("SSE 状态：%+v", st)
	}
	if got := callText(t, f.Tools(), "mcp__ssebox__echo", `{"text":"over sse"}`); got != "over sse" {
		t.Fatalf("SSE 工具调用：%q", got)
	}

	// 远程不可达：已关闭的回环端口 → failed/network_unreachable
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	if err := f.Reload(ctx, []MCPSpec{{Name: "dead", URL: deadURL, Transport: MCPTransportHTTP, Trusted: true}}); err != nil {
		t.Fatalf("Reload: %v", err)
	}
	if st := f.Status()["dead"]; st.Status != MCPStatusFailed || st.FailureKind != MCPFailureNetworkUnreachable || st.Err == "" {
		t.Errorf("不可达应 failed/network_unreachable：%+v", st)
	}
}

// TestMCPFacesStdioStderrTail stdio 子进程报错后不应答握手：失败裁定的 Err 带
// 上 stderr 尾部线索（server 起不来时唯一的线索）。READY 文件定序——子进程先
// 写 stderr、再落 READY，测试见到 READY 才杀它触发失败，裁定之时数据必已在
// 管道里（不赌子进程的调度：重负载下 fork 出的 sh 500ms 内可能一条命令都没跑）。
func TestMCPFacesStdioStderrTail(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "noisy.sh")
	ready, pidFile := filepath.Join(dir, "ready"), filepath.Join(dir, "pid")
	body := "#!/bin/sh\necho 'config broken: missing token' >&2\necho $$ > " + pidFile +
		"\ntouch " + ready + "\nexec sleep 30\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	f := &MCPFaces{servers: map[string]*mcpServer{}}
	t.Cleanup(func() { _ = f.Close() })
	reloaded := make(chan error, 1)
	go func() {
		reloaded <- f.Reload(context.Background(), []MCPSpec{{Name: "noisy", Cmd: script, Trusted: true}})
	}()

	deadline := time.Now().Add(30 * time.Second) // 须在缺省握手超时之内
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("子进程 30s 未落 READY")
		}
		time.Sleep(10 * time.Millisecond)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	var pid int
	fmt.Sscan(strings.TrimSpace(string(raw)), &pid)
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if err := <-reloaded; err != nil {
		t.Fatalf("Reload: %v", err)
	}
	st := f.Status()["noisy"]
	if st.Status != MCPStatusFailed || st.FailureKind != MCPFailureProcessStartFailed ||
		!strings.Contains(st.Err, "config broken: missing token") {
		t.Fatalf("应 failed/process_start_failed 且带 stderr 线索：%+v", st)
	}
	if ts := f.Tools(); len(ts) != 0 {
		t.Errorf("握手失败不应留工具：%v", toolNames(ts))
	}
	if err := f.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// ---- legacy 路径 golden ----

// TestLegacyPrefixedToolNaming legacy 远端工具改名 mcp_<tool> 零变化。
func TestLegacyPrefixedToolNaming(t *testing.T) {
	ct, err := tools.InferTool("remote_probe", "探针", func(context.Context, struct{}) (map[string]any, error) {
		return map[string]any{"ok": true}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	pt := &mcpPrefixedTool{InvokableTool: Adapt([]contract.Tool{ct})[0].(tool.InvokableTool)}
	info, err := pt.Info(context.Background())
	if err != nil || info == nil || info.Name != "mcp_remote_probe" {
		t.Fatalf("legacy 命名应为 mcp_<tool>：%+v %v", info, err)
	}
}

// withLegacyCache 换上空的 legacy 包级缓存并在测试后还原。
func withLegacyCache(t *testing.T) {
	t.Helper()
	mcpCacheMu.Lock()
	oldKey, oldFaces := mcpCacheKey, mcpFaces
	mcpCacheKey, mcpFaces = "", map[string]*mcpFace{}
	mcpCacheMu.Unlock()
	t.Cleanup(func() {
		mcpCacheMu.Lock()
		mcpCacheKey, mcpFaces = oldKey, oldFaces
		mcpCacheMu.Unlock()
	})
}

// TestLegacyNewExtToolsWithoutMCP 未配置 MCP 时 NewExtTools 不 panic（回归：
// 曾对 nil face 取字段必崩）且返回全家桶、无 mcp_ 工具。
func TestLegacyNewExtToolsWithoutMCP(t *testing.T) {
	t.Setenv("EINO_MCP_URL", "")
	t.Setenv("EINO_MCP_CMD", "")
	withLegacyCache(t)
	out := NewExtTools(t.TempDir(), MCPSpec{})
	if len(out) == 0 {
		t.Fatal("全家桶不应为空")
	}
	for _, tl := range out {
		if strings.HasPrefix(tl.Info().Name, "mcp_") {
			t.Errorf("未配置 MCP 不应有远端工具：%s", tl.Info().Name)
		}
	}
	if key, names := MCPCacheStatus(); key != "" || len(names) != 0 {
		t.Errorf("未配置时缓存态应空：key=%q names=%v", key, names)
	}
}

// TestLegacyDialFailureNilFaceGuard 拨号失败：nil face 入缓存后
// NewExtToolsWith/MCPCacheStatus/MCPSection 均不 panic（回归：三处解引用）。
func TestLegacyDialFailureNilFaceGuard(t *testing.T) {
	withLegacyCache(t)
	bad := MCPSpec{Cmd: "/nonexistent/einox-mcp-probe-xyz"}
	if f := mcpFaceOf(context.Background(), bad); f != nil {
		t.Fatalf("拨号失败应得 nil face，实得 %+v", f)
	}
	out := NewExtToolsWith(t.TempDir(), bad, ExtConfig{})
	if len(out) == 0 {
		t.Error("拨号失败不应拖累全家桶")
	}
	for _, tl := range out {
		if strings.HasPrefix(tl.Info().Name, "mcp_") || strings.HasPrefix(tl.Info().Name, "list_mcp_") {
			t.Errorf("拨号失败不应有 MCP 工具：%s", tl.Info().Name)
		}
	}
	if key, names := MCPCacheStatus(); key == "" || len(names) != 0 {
		t.Errorf("缓存键应保留、无工具名：key=%q names=%v", key, names)
	}
	if s := MCPSection(); s != "" {
		t.Errorf("拨号失败应无指令段：%q", s)
	}
}
