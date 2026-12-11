package einoext

// MCP 多 server 装配面（设计件 findings/2026-12-07-mcp-faces-design.md，本地
// 留存不入分发）：实例化、不走包级全局缓存——每 spec 独立连接（并发、各自超
// 时；单个失败只进 Status 不拖累其余）；工具名对齐上游 mcp__<server>__<tool>；
// 状态六值 + 失败类别；Reload 差量（同配置保留连接/变化重连/移除断开）；
// Close 回收 stdio 子进程。legacy NewExtTools* 路径（单 server、mcp_<tool> 命
// 名、包级缓存）零变化，见 extwire.go。信任判定、配置落盘、审批口径全在应用
// （内容）——本面只认 spec 上的裁定结果（Trusted 零值 fail-closed）。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	mcp "github.com/mark3labs/mcp-go/mcp"

	"github.com/jumeng/einox/contract"
	"github.com/jumeng/einox/internal/strutil"
	"github.com/jumeng/einox/tools"
)

// MCP 传输形态（MCPSpec.Transport 取值；MCPStatus.Transport 同值）。
const (
	MCPTransportStdio = "stdio"
	MCPTransportSSE   = "sse"
	MCPTransportHTTP  = "http" // streamable HTTP
)

// MCP server 状态六值（对位上游 McpServerStatusKind）。
const (
	MCPStatusConnecting   = "connecting"
	MCPStatusConnected    = "connected"
	MCPStatusDisabled     = "disabled"
	MCPStatusDisconnected = "disconnected"
	MCPStatusFailed       = "failed"
	MCPStatusUntrusted    = "untrusted"
)

// MCP 失败类别（基座可判定的子集，字面量对位上游 MCP_SERVER_FAILURE_KINDS；
// 其余 12 值——官方源/OAuth/UI 兜底与 connection_failed 兜底——归应用映射）。
const (
	MCPFailureConfigInvalid             = "config_invalid"
	MCPFailureProcessStartFailed        = "process_start_failed"
	MCPFailureNetworkUnreachable        = "network_unreachable"
	MCPFailureConnectionTimeout         = "connection_timeout"
	MCPFailureProtocolNegotiationFailed = "protocol_negotiation_failed"
	MCPFailureToolListFailed            = "tool_list_failed"
	MCPFailureUnexpectedDisconnect      = "unexpected_disconnect"
)

const (
	// mcpDefaultTimeout 单 server 缺省超时（连接握手/工具列举/工具调用共用；
	// 上游 DEFAULT_MCP_TIMEOUT_MS = MCP_TOOL_TIMEOUT_MS = 30_000）。
	mcpDefaultTimeout = 30 * time.Second
	// mcpMetaTimeoutMin/Max 单工具 _meta.timeoutMs 的钳制界（上游
	// MCP_TOOL_META_TIMEOUT_MIN_MS / MCP_TOOL_META_TIMEOUT_MAX_MS 同值）：低于
	// 下限视为未声明，高于上限钳到上限。
	mcpMetaTimeoutMin = time.Second
	mcpMetaTimeoutMax = 30 * time.Minute
	// mcpMaxModelBytes 工具结果上限（上游普通 MCP 工具 resultBudget 的
	// maxModelBytes；其 maxInlineBytes 100_000 在 truncate 策略下不独立生效，
	// 有效上限 = min(50_000, 100_000)，故只落这一个阈值）。
	mcpMaxModelBytes = 50_000
	// mcpStderrTailBytes stdio 子进程 stderr 尾部留存（连接失败诊断）。
	mcpStderrTailBytes = 2048
	// mcpStderrDrainWait 失败路径等 stderr 排空 goroutine 落尽的上界（正常即刻；
	// 重负载下 goroutine 可能被调度饿上数百毫秒，界太紧会白丢诊断）。
	mcpStderrDrainWait = 2 * time.Second
	// mcpErrTextRunes 状态与信封里错误文案的 rune 上限（mcp-go 错误可裹整段
	// 响应体）。
	mcpErrTextRunes = 500
)

// mcpQuietLogger 传输库内日志静音（HTTP 监听重连每秒打一条 slog.Default()，
// 不外溢到应用 stderr——失败统一经 Status 面可见）。
var mcpQuietLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

// ErrMCPFacesClosed Close 之后调用 Reload。
var ErrMCPFacesClosed = errors.New("mcp faces 已关闭")

// MCPStatus 单 server 状态快照（json tag 对上游 wire 名；UpdatedAt 的字符串
// 形态由装配方按需成形）。
type MCPStatus struct {
	Status      string    `json:"status"`
	Transport   string    `json:"transport"`
	ToolCount   int       `json:"toolCount"`
	UpdatedAt   time.Time `json:"updatedAt"`
	Err         string    `json:"error,omitempty"`       // failed/disconnected 时的失败摘要
	FailureKind string    `json:"failureKind,omitempty"` // MCPFailure* 之一
}

// mcpDialer 建传输（生产 = dialMCP；测试替身注入）。
type mcpDialer func(ctx context.Context, spec MCPSpec) (*client.Client, error)

// MCPFaces 多 server 装配面实例。并发安全：Tools/Status 读与 Reload/Close 并
// 发（装配方可在 goroutine 里 Reload，轮次路径上读快照）。
type MCPFaces struct {
	dial     mcpDialer
	reloadMu sync.Mutex // Reload/Close 串行
	mu       sync.Mutex // 下三字段
	servers  map[string]*mcpServer
	order    []string // specs 顺序（Tools 输出稳定）
	closed   bool
}

// mcpServer 单 server 的连接与面。spec 构造后不变；其余字段归 mu（初态在
// 入表前定型，经 MCPFaces.mu 发布）。
type mcpServer struct {
	mu       sync.Mutex
	spec     MCPSpec
	status   MCPStatus
	cli      *client.Client
	cancel   context.CancelFunc // Start 的寿命 ctx 撤销口（随 cli 同生同灭）
	tools    []*mcpFaceTool     // 模型可见工具（已命名）；跨 server 撞名在 Tools() 读时裁
	relistMu sync.Mutex         // list_changed 后台重拉串行（防通知风暴并发重拉）
}

// mcpStderrTail stdio 子进程 stderr 的有界尾部：排空防管道写满卡死子进程
// （mcp-go 建管道从不读），留末段供连接失败诊断。done 在排空 goroutine 退出
// （Close 关管道）时关闭。
type mcpStderrTail struct {
	done chan struct{}
	mu   sync.Mutex
	buf  []byte
}

func (t *mcpStderrTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > mcpStderrTailBytes {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-mcpStderrTailBytes:]...)
	}
	t.mu.Unlock()
	return len(p), nil
}

func (t *mcpStderrTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

// NewMCPFaces 构造并完成首轮连接（同步：等全部 server 落定或 ctx 到期——各
// server 并发、各自超时）。error 只留构造级失败（空名/重名：Status 以名为键，
// 重名无法表达，整批拒绝零副作用）；逐 server 的连接失败进 Status，单个失败
// 不拖累其余。cfg 为与 NewExtToolsWith 同一的配置入口——本面不触发任何本地
// 执行，OperatorSandbox/OperatorProvider 不参与（零值即可）。
func NewMCPFaces(ctx context.Context, specs []MCPSpec, _ ExtConfig) (*MCPFaces, error) {
	if err := validateMCPSpecs(specs); err != nil {
		return nil, err
	}
	f := &MCPFaces{servers: map[string]*mcpServer{}}
	if err := f.Reload(ctx, specs); err != nil {
		return nil, err
	}
	return f, nil
}

// validateMCPSpecs spec 集合级校验（空名/重名）。
func validateMCPSpecs(specs []MCPSpec) error {
	seen := make(map[string]bool, len(specs))
	for i := range specs {
		name := specs[i].Name
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("mcp spec[%d]：Name 不能为空", i)
		}
		if seen[name] {
			return fmt.Errorf("mcp spec 重名：%q", name)
		}
		seen[name] = true
	}
	return nil
}

// transport 传输形态（空 = 推断：Cmd≠"" → stdio；否则 → sse，与 legacy 的
// URL=SSE 端点语义一致）。
func (s MCPSpec) transport() string {
	if s.Transport != "" {
		return s.Transport
	}
	if s.Cmd != "" {
		return MCPTransportStdio
	}
	return MCPTransportSSE
}

// timeout 单 server 超时（<=0 = 缺省 30s）。
func (s MCPSpec) timeout() time.Duration {
	if s.TimeoutMs > 0 {
		return time.Duration(s.TimeoutMs) * time.Millisecond
	}
	return mcpDefaultTimeout
}

// invalid spec 合法性（空 = 合法）。
func (s MCPSpec) invalid() string {
	hasURL, hasCmd := s.URL != "", s.Cmd != ""
	switch {
	case hasURL && hasCmd:
		return "url 与 cmd 只能二选一"
	case !hasURL && !hasCmd:
		return "url 与 cmd 须提供其一"
	}
	switch tr := s.transport(); tr {
	case MCPTransportStdio:
		if !hasCmd {
			return "stdio 传输须提供 cmd"
		}
	case MCPTransportSSE, MCPTransportHTTP:
		if !hasURL {
			return tr + " 传输须提供 url"
		}
	default:
		return "未知的传输形态：" + tr
	}
	return ""
}

// clone 切片/映射字段的深拷贝（nil 保持 nil——差量的深等判定不受存档影响）。
func (s MCPSpec) clone() MCPSpec {
	s.Args, s.Env, s.Headers = slices.Clone(s.Args), slices.Clone(s.Env), maps.Clone(s.Headers)
	return s
}

// initialStatus 连接前的初态（优先序：config_invalid > disabled > untrusted >
// connecting）。
func (e *mcpServer) initialStatus() MCPStatus {
	st := MCPStatus{Transport: e.spec.transport(), UpdatedAt: time.Now()}
	switch why := e.spec.invalid(); {
	case why != "":
		st.Status, st.FailureKind, st.Err = MCPStatusFailed, MCPFailureConfigInvalid, why
	case e.spec.Disabled:
		st.Status = MCPStatusDisabled
	case !e.spec.Trusted:
		st.Status = MCPStatusUntrusted
	default:
		st.Status = MCPStatusConnecting
	}
	return st
}

// setStatus 状态迁移（单锁内改写并刷新时间）。
func (e *mcpServer) setStatus(mutate func(*MCPStatus)) {
	e.mu.Lock()
	mutate(&e.status)
	e.status.UpdatedAt = time.Now()
	e.mu.Unlock()
}

// retryableLocked 现态值得重试连接（failed/disconnected：上游无自动重连，但
// 每次会话启动重试——重试频率 = 装配方调 Reload 的频率）。调用方持 mu。
func (e *mcpServer) retryableLocked() bool {
	return e.status.Status == MCPStatusFailed || e.status.Status == MCPStatusDisconnected
}

// ordered 按 specs 顺序取条目快照。
func (f *MCPFaces) ordered() []*mcpServer {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]*mcpServer, 0, len(f.order))
	for _, n := range f.order {
		if e := f.servers[n]; e != nil {
			out = append(out, e)
		}
	}
	return out
}

// Reload 差量重装（对位上游 connectConfiguredServers）：不在新批里的断开并移
// 出 Status；同名且 spec 深等——现态 connected 保留连接不重拨、disabled/
// untrusted 保留、failed/disconnected 重试；spec 变了（含 Disabled/Trusted 翻
// 转）关旧连接重连。逐 server 并发；等待不受 ctx 截断（各尝试自带超时，保证
// 不遗留半开连接）。error = 集合级失败（空名/重名/已 Close），零副作用。
func (f *MCPFaces) Reload(ctx context.Context, specs []MCPSpec) error {
	if err := validateMCPSpecs(specs); err != nil {
		return err
	}
	f.reloadMu.Lock()
	defer f.reloadMu.Unlock()

	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return ErrMCPFacesClosed
	}
	var stale, fresh []*mcpServer
	keep := make(map[string]bool, len(specs))
	order := make([]string, 0, len(specs))
	for i := range specs {
		sp := specs[i]
		keep[sp.Name] = true
		order = append(order, sp.Name)
		if cur := f.servers[sp.Name]; cur != nil {
			cur.mu.Lock()
			same := reflect.DeepEqual(cur.spec, sp) && !cur.retryableLocked()
			cur.mu.Unlock()
			if same {
				continue // 同配置且无需重试：保留现态与连接
			}
			stale = append(stale, cur)
		}
		e := &mcpServer{spec: sp.clone()} // 存档取深拷贝：调用方复用改写 specs 不影响已存条目
		e.status = e.initialStatus()      // 入表前定型：初态先可见，连接在锁外并发
		f.servers[sp.Name] = e
		fresh = append(fresh, e)
	}
	for name, cur := range f.servers {
		if !keep[name] {
			stale = append(stale, cur)
			delete(f.servers, name)
		}
	}
	f.order = order
	f.mu.Unlock()

	// 旧连接不挡新连接（stdio Close 最坏约 8s）：与并发连接同时收；关闭失败
	// 只是旧进程收尾异常，不改变本次重装结果
	if len(stale) > 0 {
		go func() { _ = closeMCPServers(stale) }()
	}
	dial := f.dial
	if dial == nil {
		dial = dialMCP
	}
	var wg sync.WaitGroup
	for _, e := range fresh {
		e.mu.Lock()
		connecting := e.status.Status == MCPStatusConnecting
		e.mu.Unlock()
		if !connecting {
			continue
		}
		wg.Add(1)
		go func(e *mcpServer) {
			defer wg.Done()
			e.connect(ctx, dial)
		}(e)
	}
	wg.Wait()
	return nil
}

// Tools 模型可见工具快照：按 specs 顺序拼接各 connected server；跨 server 撞名
// 后写覆盖、位置随首现（对位上游 ToolRegistryImpl.register 的 Map 语义）。
// Close 后恒空。
func (f *MCPFaces) Tools() []contract.Tool {
	var out []contract.Tool
	idx := make(map[string]int)
	for _, e := range f.ordered() {
		e.mu.Lock()
		ts, st := e.tools, e.status.Status
		e.mu.Unlock()
		if st != MCPStatusConnected {
			continue
		}
		for _, t := range ts {
			if j, dup := idx[t.name]; dup {
				out[j] = t
			} else {
				idx[t.name] = len(out)
				out = append(out, t)
			}
		}
	}
	return out
}

// Status 各 server 状态快照（键 = MCPSpec.Name）。
func (f *MCPFaces) Status() map[string]MCPStatus {
	out := make(map[string]MCPStatus)
	for _, e := range f.ordered() {
		e.mu.Lock()
		out[e.spec.Name] = e.status
		e.mu.Unlock()
	}
	return out
}

// Close 关闭全部连接并回收 stdio 子进程（并发；幂等）。曾连接/在连的 server
// 置 disconnected，disabled/untrusted/failed/config_invalid 原态不动。此后
// Reload 返回 ErrMCPFacesClosed、Tools 恒空。
func (f *MCPFaces) Close() error {
	f.reloadMu.Lock()
	defer f.reloadMu.Unlock()
	f.mu.Lock()
	f.closed = true
	f.mu.Unlock()
	return closeMCPServers(f.ordered())
}

// closeMCPServers 并发关闭一批条目的连接（每 client 恰关一次；掉线条目的
// client 已由 markLost 异步关并置 nil，此处自然跳过）。
func closeMCPServers(srvs []*mcpServer) error {
	errs := make([]error, len(srvs))
	var wg sync.WaitGroup
	for i, e := range srvs {
		e.mu.Lock()
		cli, cancel := e.cli, e.cancel
		e.cli, e.tools, e.cancel = nil, nil, nil
		if e.status.Status == MCPStatusConnected || e.status.Status == MCPStatusConnecting {
			e.status = MCPStatus{Status: MCPStatusDisconnected, Transport: e.status.Transport, UpdatedAt: time.Now()}
		}
		e.mu.Unlock()
		if cli == nil {
			continue
		}
		wg.Add(1)
		go func(i int, cli *client.Client, cancel context.CancelFunc) {
			defer wg.Done()
			errs[i] = cli.Close()
			if cancel != nil {
				cancel()
			}
		}(i, cli, cancel)
	}
	wg.Wait()
	return errors.Join(errs...)
}

// connect 单 server 连接尝试：建传输 → Start → 握手 → 列举工具。任一步失败
// 即关客户端（stdio 形态下客户端挂着子进程，不关即进程永久滞留）并落 failed。
func (e *mcpServer) connect(ctx context.Context, dial mcpDialer) {
	dialCtx, cancel := context.WithTimeout(ctx, e.spec.timeout())
	defer cancel()
	kind := MCPFailureNetworkUnreachable // 握手阶段（建传输/Start/initialize）失败的预置类别，按形态归因
	if e.spec.transport() == MCPTransportStdio {
		kind = MCPFailureProcessStartFailed
	}
	cli, err := dial(dialCtx, e.spec)
	var tail *mcpStderrTail
	// Start 的寿命 ctx：传输长连接（http 持续监听等）须活到 Close——dialCtx 在
	// 本函数返回即撤，传给它会让监听 goroutine 一连接完就退出
	lifeCtx, lifeCancel := context.WithCancel(context.Background())
	if err == nil {
		tail = drainStderr(cli)
		cli.OnNotification(func(n mcp.JSONRPCNotification) { e.onNotification(n) })
		cli.OnConnectionLost(func(err error) { e.markLost(err) })
		err = cli.Start(lifeCtx)
	}
	if err == nil {
		var req mcp.InitializeRequest
		req.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
		req.Params.ClientInfo = mcp.Implementation{Name: "einox", Version: "0.1"}
		_, err = cli.Initialize(dialCtx, req)
	}
	var listed []mcp.Tool
	if err == nil {
		kind = MCPFailureToolListFailed // 握手已过：此后失败归工具列举
		var res *mcp.ListToolsResult
		if res, err = cli.ListTools(dialCtx, mcp.ListToolsRequest{}); err == nil && res != nil {
			listed = res.Tools
		}
	}
	if err != nil {
		lifeCancel()
		msg := strutil.Truncate(err.Error(), mcpErrTextRunes)
		if tail != nil && errors.Is(err, transport.ErrTransportClosed) {
			// 子进程已自行退出：管道先于 Close 到 EOF——先等排空落尽再关（Close
			// 关读端会丢弃尚在管道里的数据）
			waitMcpDrained(tail.done)
		}
		if cli != nil { // 拨号即败时无客户端可关
			_ = cli.Close()
		}
		if tail != nil {
			waitMcpDrained(tail.done) // Close 关管道后排空 goroutine 落尽
			if s := tail.String(); s != "" {
				msg += "\nstderr: " + strutil.Truncate(s, mcpErrTextRunes)
			}
		}
		failure := mcpFailureKind(kind, err, dialCtx.Err() != nil)
		e.setStatus(func(st *MCPStatus) {
			st.Status, st.FailureKind, st.Err = MCPStatusFailed, failure, msg
		})
		return
	}
	e.mu.Lock()
	e.cli, e.cancel = cli, lifeCancel
	e.tools = newMCPFaceTools(e, cli, listed)
	e.status.Status = MCPStatusConnected
	e.status.ToolCount = len(listed)
	e.status.UpdatedAt = time.Now()
	e.mu.Unlock()
}

// mcpFailureKind 失败归类（优先序对位上游 failConnection：协议协商 > 超时 >
// 阶段预置类别）。
func mcpFailureKind(stage string, err error, timedOut bool) string {
	var pe mcp.UnsupportedProtocolVersionError
	switch {
	case errors.As(err, &pe):
		return MCPFailureProtocolNegotiationFailed
	case timedOut:
		return MCPFailureConnectionTimeout
	}
	return stage
}

// dialMCP 按 spec 建传输（stdio 构造即起子进程、寿命归 Close；sse/http 至
// Start 才连）。库内 logger 一律静音。
func dialMCP(ctx context.Context, spec MCPSpec) (*client.Client, error) {
	switch spec.transport() {
	case MCPTransportStdio:
		opts := []transport.StdioOption{transport.WithCommandLogger(mcpQuietLogger)}
		if dir := spec.Dir; dir != "" {
			dir := dir
			opts = append(opts, transport.WithCommandFunc(
				func(ctx context.Context, command string, env []string, args []string) (*exec.Cmd, error) {
					cmd := exec.CommandContext(ctx, command, args...)
					cmd.Env = append(os.Environ(), env...) // mcp-go 缺省同语义：追加、同键覆盖
					cmd.Dir = dir
					return cmd, nil
				}))
		}
		return client.NewStdioMCPClientWithOptions(spec.Cmd, spec.Env, spec.Args, opts...)
	case MCPTransportHTTP:
		opts := []transport.StreamableHTTPCOption{
			transport.WithHTTPLogger(mcpQuietLogger),
			// 接 tools/list_changed：起独立 GET 长连接；server 不支持（405）
			// 即静默停听
			transport.WithContinuousListening(),
		}
		if len(spec.Headers) > 0 {
			opts = append(opts, transport.WithHTTPHeaders(spec.Headers))
		}
		return client.NewStreamableHttpClient(spec.URL, opts...)
	default: // sse：URL = SSE 流端点本身（不拼后缀）
		opts := []transport.ClientOption{transport.WithSSELogger(mcpQuietLogger)}
		if len(spec.Headers) > 0 {
			opts = append(opts, client.WithHeaders(spec.Headers))
		}
		return client.NewSSEMCPClient(spec.URL, opts...)
	}
}

// drainStderr 排空 stdio 子进程 stderr（mcp-go 建管道从不读：写满 64KB 缓冲
// 即卡死子进程）。非 stdio 传输返回 nil。
func drainStderr(cli *client.Client) *mcpStderrTail {
	r, ok := client.GetStderr(cli)
	if !ok || r == nil {
		return nil
	}
	t := &mcpStderrTail{done: make(chan struct{})}
	go func() {
		defer close(t.done)
		_, _ = io.Copy(t, r) // 止于 Close 关管道
	}()
	return t
}

// waitMcpDrained 等 stderr 排空 goroutine 退出（有界）。
func waitMcpDrained(done <-chan struct{}) {
	select {
	case <-done:
	case <-time.After(mcpStderrDrainWait):
	}
}

// markLost 连接成功后掉线（sse OnConnectionLost / 调用报传输已关）：
// connected → disconnected + unexpected_disconnect，并异步关客户端。仅
// connected 态迁移——握手期的回调不抢在 failed 裁定之前。
func (e *mcpServer) markLost(err error) {
	e.mu.Lock()
	if e.status.Status != MCPStatusConnected {
		e.mu.Unlock()
		return
	}
	e.status.Status, e.status.FailureKind = MCPStatusDisconnected, MCPFailureUnexpectedDisconnect
	if err != nil {
		e.status.Err = strutil.Truncate(err.Error(), mcpErrTextRunes)
	}
	e.status.UpdatedAt = time.Now()
	cli, cancel := e.cli, e.cancel
	e.cli, e.cancel = nil, nil
	e.mu.Unlock()
	if cli != nil {
		go func() { // 释放传输资源；不在回调 goroutine 上同步关
			_ = cli.Close()
			if cancel != nil {
				cancel()
			}
		}()
	}
}

// onNotification 只认 tools/list_changed：后台重拉（本 handler 跑在传输读循环
// 上，不阻塞）。
func (e *mcpServer) onNotification(n mcp.JSONRPCNotification) {
	if n.Method != mcp.MethodNotificationToolsListChanged {
		return
	}
	go e.relist()
}

// relist 重拉工具清单并原子换新工具面与 ToolCount。失败不动状态——真掉线由
// OnConnectionLost / 下一次调用裁定。
func (e *mcpServer) relist() {
	e.relistMu.Lock()
	defer e.relistMu.Unlock()
	e.mu.Lock()
	cli := e.cli
	e.mu.Unlock()
	if cli == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), e.spec.timeout())
	defer cancel()
	res, err := cli.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		return
	}
	var listed []mcp.Tool
	if res != nil {
		listed = res.Tools
	}
	e.mu.Lock()
	if e.cli == cli && e.status.Status == MCPStatusConnected {
		e.tools = newMCPFaceTools(e, cli, listed)
		e.status.ToolCount = len(listed)
		e.status.UpdatedAt = time.Now()
	}
	e.mu.Unlock()
}

// mcpFaceTool 单个远端工具的契约面（工具名 mcp__<server>__<tool>；调用直达其
// 所属连接——Reload 换下后旧工具对象随旧连接失效，调用得失败信封）。
type mcpFaceTool struct {
	cli     *client.Client
	srv     *mcpServer
	name    string
	raw     string
	desc    string
	params  *contract.Schema
	timeout time.Duration
}

var _ contract.Tool = (*mcpFaceTool)(nil)

func (t *mcpFaceTool) Info() *contract.ToolInfo {
	return &contract.ToolInfo{Name: t.name, Desc: t.desc, Params: t.params}
}

// Invoke 调用远端工具。成功 = 上游 McpToolOutput 形状；工具报错（isError）、
// 超时、传输失败 = JSON 失败信封（不返回 Go error——工具业务失败一律信封回
// 喂）；会话取消（父 ctx 到期）原样上抛。
func (t *mcpFaceTool) Invoke(ctx context.Context, args json.RawMessage) (json.RawMessage, error) {
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage(`{}`)
	}
	callCtx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	res, err := t.cli.CallTool(callCtx, mcp.CallToolRequest{
		Params: mcp.CallToolParams{Name: t.raw, Arguments: json.RawMessage(args)},
	})
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err() // 会话取消：上抛，不伪装成工具失败（run_command 同款）
		case errors.Is(err, transport.ErrTransportClosed), errors.Is(err, transport.ErrSessionTerminated):
			t.srv.markLost(err)
			return mcpFailEnvelope("MCP server connection lost: " + err.Error()), nil
		case callCtx.Err() != nil:
			return mcpFailEnvelope(fmt.Sprintf("MCP tool call timed out after %s", t.timeout)), nil
		}
		return mcpFailEnvelope("MCP tool call failed: " + err.Error()), nil
	}
	if res.IsError {
		return mcpFailEnvelope("MCP tool returned an error:\n" + mcpModelText(res)), nil
	}
	out := &mcpCallOutput{Content: mcpBlocks(res), StructuredContent: mcpStructuredJSON(res)}
	if res.Meta != nil && (res.Meta.ProgressToken != nil || len(res.Meta.AdditionalFields) > 0) {
		if b, merr := json.Marshal(res.Meta); merr == nil {
			out.Meta = b
		}
	}
	b, merr := json.Marshal(out)
	if merr != nil {
		return mcpFailEnvelope("MCP tool result serialization failed: " + merr.Error()), nil
	}
	if len(b) > mcpMaxModelBytes {
		return mcpTruncatedDoc(res, len(b)), nil
	}
	return b, nil
}

// newMCPFaceTools 工具清单 → 契约工具（仅模型可见者；全部清单计入 ToolCount）。
func newMCPFaceTools(e *mcpServer, cli *client.Client, listed []mcp.Tool) []*mcpFaceTool {
	prefix := "mcp__" + sanitizeMCPName(e.spec.Name) + "__"
	def := e.spec.timeout()
	out := make([]*mcpFaceTool, 0, len(listed))
	for i := range listed {
		t := &listed[i]
		if !mcpToolModelVisible(t) {
			continue // 仅 UI 回调（插件宿主面）：不进模型面
		}
		out = append(out, &mcpFaceTool{
			cli: cli, srv: e, raw: t.Name, name: prefix + sanitizeMCPName(t.Name),
			desc: t.Description, params: mcpToolParams(t), timeout: mcpToolTimeout(t, def),
		})
	}
	return out
}

// sanitizeMCPName 上游 sanitizeMcpName 逐字对齐（adapters/src/mcp/
// descriptor.ts）：[a-zA-Z0-9_-] 之外一律换 _、连续 _ 折叠为一个、空串 →
// unknown（首尾下划线不剥）。
func sanitizeMCPName(name string) string {
	var b strings.Builder
	b.Grow(len(name))
	prevUS := false
	for _, r := range name {
		us := r == '_' || r >= 0x80 || !isMCPNameByte(byte(r))
		if us {
			if !prevUS {
				b.WriteByte('_')
			}
			prevUS = true
			continue
		}
		prevUS = false
		b.WriteByte(byte(r))
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

func isMCPNameByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-'
}

// mcpToolModelVisible 上游 readMcpToolVisibility：_meta.ui.visibility 仅认
// "model"/"app"；缺省/非法/空 → 两者皆是。不含 "model" 的工具只供 UI 回调。
func mcpToolModelVisible(t *mcp.Tool) bool {
	if t.Meta == nil {
		return true
	}
	ui, _ := t.Meta.AdditionalFields["ui"].(map[string]any)
	vis, _ := ui["visibility"].([]any)
	model, valid := false, 0
	for _, v := range vis {
		s, ok := v.(string)
		if !ok || (s != "model" && s != "app") {
			continue
		}
		valid++
		model = model || s == "model"
	}
	return valid == 0 || model
}

// mcpToolTimeout 单工具超时：_meta.timeoutMs 覆盖（低于 1s 视为未声明，高于
// 30min 钳到上限），否则取 server 超时。
func mcpToolTimeout(t *mcp.Tool, def time.Duration) time.Duration {
	if t.Meta == nil {
		return def
	}
	ms, ok := metaNumber(t.Meta.AdditionalFields["timeoutMs"])
	if !ok || ms < float64(mcpMetaTimeoutMin/time.Millisecond) {
		return def
	}
	if ms >= float64(mcpMetaTimeoutMax/time.Millisecond) {
		return mcpMetaTimeoutMax
	}
	return time.Duration(ms) * time.Millisecond
}

// metaNumber _meta 数值字段取数（JSON 解码得 float64；同进程/手工构造的 Meta
// 可能是整型）。
func metaNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// mcpToolParams 远端 inputSchema → contract.Schema，两份内容：
//   - 投影字段（tools.SchemaOf 同款最小子集 JSON 往返）：给按字段子集消费的
//     面（auto 档评审载荷）用。嵌套里有投影表示不了的形状（type 数组 / 非字符串
//     enum / 布尔属性 schema / draft-07 数组形 items）时整体留空、只留恒真的
//     根层 type——出错后目标里是解到一半的字段（数字枚举被解成
//     ["","",""]），拿去用会误伤（整个 Params 变 nil 的话模型看到的是
//     「无参数」）。
//   - Raw（原文）：模型可见面与入参校验面都用它——tools.ParamsOf 优先取；
//     mid.Validate 按原文校验（T9b 起，对位上游 validateJsonSchemaValue：校验的
//     就是模型看到的那一份 schema，required / type 数组 /
//     additionalProperties 都是真的，所以投影留空不再等于不设防）。与投影同一
//     份输入，经根层归一。不是线上原文——客户端侧 t.RawInputSchema 恒空
//     （mcp-go 没有 Tool.UnmarshalJSON，同进程传输也走 JSON 往返），拿到的是
//     mcp-go 解码后再序列化的那一份：根层只留 type / $defs / properties /
//     required / additionalProperties，数字走 float64。
//
// 原文与投影都拿不到 → nil（投影失败即 nil 的既有行为；schema 是描述面，
// 工具仍可用）。〔订正注（T9b，2026-12-11）：本头注原写「投影给校验面用；
// 留空 = 不按属性设防」——自 T9b 起校验面改读原文。〕
func mcpToolParams(t *mcp.Tool) *contract.Schema {
	b := t.RawInputSchema
	if len(b) == 0 {
		var err error
		if b, err = json.Marshal(t.InputSchema); err != nil {
			return nil
		}
	}
	var sc contract.Schema
	projErr := json.Unmarshal(b, &sc)
	switch {
	case projErr != nil:
		sc = contract.Schema{Type: "object"}
	case sc.Type == "":
		sc.Type = "object" // 未声明 type 补 object（上游 normalizeInputSchema）
	}
	sc.Raw = normalizedRawSchema(b)
	if sc.Raw == nil && projErr != nil {
		return nil
	}
	return &sc
}

// normalizedRawSchema 模型可见面的原文：根层 type 缺省（或不是非空字符串）时
// 补 "object"，其余键原样——对位上游 normalizeInputSchema 的 type 分支
// （adapters/src/mcp/descriptor.ts:54-68）。上游另两处归一（整体恒对象、
// properties 恒对象）是 mcp-go ToolArgumentsSchema 再序列化的既有保证，不写
// 到不了的分支；根层 type 声明成别的字符串时不动——与投影一致（上游是强制
// 改写成 object）。整体不是 JSON 对象 = nil。
// 按 json.RawMessage 逐键持有、值原样拼回：经 map[string]any 会让
// encoding/json 把数字解成 float64 再写回（大整数精度丢、1e2 之类改形）。
func normalizedRawSchema(b []byte) json.RawMessage {
	var obj map[string]json.RawMessage
	if json.Unmarshal(b, &obj) != nil || obj == nil { // JSON null 解进 map 是 nil 且不报错
		return nil
	}
	var typ string
	if json.Unmarshal(obj["type"], &typ) != nil || typ == "" {
		obj["type"] = json.RawMessage(`"object"`)
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return nil
	}
	return out
}

// mcpCallOutput 上游 McpToolOutput 形状（模型与 UI 同一份投影——设计件 §6）。
type mcpCallOutput struct {
	Content           []json.RawMessage `json:"content"`
	StructuredContent json.RawMessage   `json:"structuredContent,omitempty"`
	Meta              json.RawMessage   `json:"_meta,omitempty"`
}

// mcpBlocks 内容块 → 输出块：text/resource/未知块按 mcp-go 序列化原样；image/
// audio 换占位文本块（工具结果是文本面，二进制既进不了模型也不该进事件流）。
func mcpBlocks(res *mcp.CallToolResult) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(res.Content))
	for _, c := range res.Content {
		switch v := c.(type) {
		case mcp.ImageContent:
			out = append(out, mcpTextBlock("[MCP image content omitted: "+v.MIMEType+"]"))
		case mcp.AudioContent:
			out = append(out, mcpTextBlock("[MCP audio content omitted: "+v.MIMEType+"]"))
		default:
			if b, err := json.Marshal(c); err == nil {
				out = append(out, b)
			}
		}
	}
	return out
}

// mcpStructuredJSON structuredContent 原始字节（仅有信息量时：数组非空/对象非
// 空/其它原值；null、{}、[] 不带——上游 hasInformativeStructuredContent）。
func mcpStructuredJSON(res *mcp.CallToolResult) json.RawMessage {
	raw := res.RawStructuredContent
	if len(raw) == 0 {
		if res.StructuredContent == nil {
			return nil
		}
		b, err := json.Marshal(res.StructuredContent)
		if err != nil {
			return nil
		}
		raw = b
	}
	switch t := bytes.TrimSpace(raw); {
	case len(t) == 0 || bytes.Equal(t, []byte("null")) || bytes.Equal(t, []byte("[]")) || bytes.Equal(t, []byte("{}")):
		return nil
	default:
		return raw
	}
}

// mcpModelText 上游 formatMcpToolResult 的模型可见文本成形（文本块空行拼接 +
// Structured content 块；图片/音频占位）——isError 文案与超限截断的头部长度
// 以它为准。
func mcpModelText(res *mcp.CallToolResult) string {
	var parts []string
	for _, c := range res.Content {
		switch v := c.(type) {
		case mcp.TextContent:
			if v.Text != "" {
				parts = append(parts, v.Text)
			}
		case mcp.ImageContent:
			parts = append(parts, "[MCP image content omitted: "+v.MIMEType+"]")
		case mcp.AudioContent:
			parts = append(parts, "[MCP audio content omitted: "+v.MIMEType+"]")
		default:
			b, err := json.Marshal(c)
			if err != nil {
				continue
			}
			if r, ok := c.(mcp.EmbeddedResource); ok {
				if rb, rerr := json.Marshal(r.Resource); rerr == nil {
					b = rb
				}
				parts = append(parts, "MCP resource content:\n"+string(b))
				continue
			}
			parts = append(parts, string(b))
		}
	}
	if sc := mcpStructuredJSON(res); len(sc) > 0 {
		parts = append(parts, "Structured content:\n"+string(sc))
	}
	if len(parts) == 0 {
		b, _ := json.Marshal(res)
		return string(b)
	}
	return strings.Join(parts, "\n\n")
}

func mcpTextBlock(text string) json.RawMessage {
	b, _ := json.Marshal(struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}{"text", text})
	return b
}

func mcpBudgetSuffix(original int) string {
	return fmt.Sprintf("\n\n[Tool output truncated by resultBudget: originalBytes=%d, maxModelBytes=%d, strategy=truncate]",
		original, mcpMaxModelBytes)
}

// cutUTF8 取前 n 字节（落在 rune 边界上；n 不超过串长时原样）。
func cutUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// mcpFailEnvelope 失败信封（文案同受结果上限约束）。
func mcpFailEnvelope(msg string) json.RawMessage {
	if len(msg) > mcpMaxModelBytes {
		suffix := mcpBudgetSuffix(len(msg))
		msg = cutUTF8(msg, mcpMaxModelBytes-len(suffix)-64) + suffix
	}
	b, _ := json.Marshal(tools.Fail(msg))
	return b
}

// mcpTruncatedDoc 成功文档超限：改为单个文本块 = 上游成形文本的头部 + 截断
// 后缀（JSON 转义会膨胀，按实测收缩到上限内；总长 ≤ mcpMaxModelBytes）。
func mcpTruncatedDoc(res *mcp.CallToolResult, original int) json.RawMessage {
	suffix := mcpBudgetSuffix(original)
	text := mcpModelText(res)
	limit := mcpMaxModelBytes - len(suffix) - 128 // 文档骨架与转义余量
	for limit > 0 {
		b, _ := json.Marshal(&mcpCallOutput{Content: []json.RawMessage{mcpTextBlock(cutUTF8(text, limit) + suffix)}})
		if len(b) <= mcpMaxModelBytes {
			return b
		}
		limit -= len(b) - mcpMaxModelBytes + 16
	}
	b, _ := json.Marshal(&mcpCallOutput{Content: []json.RawMessage{mcpTextBlock(suffix)}})
	return b
}
