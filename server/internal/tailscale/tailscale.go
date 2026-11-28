// Package tailscale 只读检测本机 Tailscale 状态，供远程向导（P1-1.2）
// 消费：装没装、登录没登录、节点在不在线、MagicDNS 名是什么、
// 经 MagicDNS 能否打到服务端 /healthz。
//
// 硬性边界（P1 任务卡 §4 P1-1.1）：
//   - 全程只读：只执行 `tailscale status --json`，不登录、不改 Tailscale 状态、不写 config；
//   - 命令 3 秒超时，超时返回确定结果而不是死等；
//   - `status --json` 字段随版本演进，缺字段按降级处理；
//   - runner / LookPath / HTTP client 全部可注入，测试不打真网络。
package tailscale

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"time"
)

// DefaultTimeout 是执行 `tailscale status --json` 的默认超时。
const DefaultTimeout = 3 * time.Second

// DefaultPort 是 ArchiveSync 服务端的默认 HTTPS 端口（P1-1.2 可按 config 覆盖）。
const DefaultPort = 8443

// Status 是检测结果枚举，与路线图 P1-1 四类失败原因的对应关系：
//
//	NotInstalled  未安装（前置条件，不属于四类之一）
//	NotLoggedIn   未登录
//	NodeOffline   节点离线
//	DNSPending    DNS 未生效（MagicDNS 名尚未就绪）
//	Ready         就绪；防火墙拦截 / 证书不匹配在探活（Probe）阶段报出
type Status string

const (
	// StatusNotInstalled：PATH 与 macOS 应用包内都没找到 CLI。
	StatusNotInstalled Status = "not_installed"
	// StatusNotLoggedIn：BackendState 为 NeedsLogin（或 Running 但 Self 缺失）。
	StatusNotLoggedIn Status = "not_logged_in"
	// StatusNodeOffline：BackendState 为 Stopped / NoState / Starting 等，节点未接入 tailnet。
	StatusNodeOffline Status = "node_offline"
	// StatusDNSPending：BackendState=Running 但 Self.DNSName 为空。
	StatusDNSPending Status = "dns_pending"
	// StatusReady：Running 且拿到 MagicDNS 名。
	StatusReady Status = "ready"
)

// FailureKind 是失败大类，供向导按四类失败原因选文案与下一步动作。
type FailureKind string

const (
	// FailureNone：没有失败（Ready 且探活通过）。
	FailureNone FailureKind = ""
	// FailureInstall：未安装 CLI。
	FailureInstall FailureKind = "not_installed"
	// FailureLogin：未登录。
	FailureLogin FailureKind = "not_logged_in"
	// FailureOffline：节点离线。
	FailureOffline FailureKind = "node_offline"
	// FailureDNS：DNS 未生效。
	FailureDNS FailureKind = "dns_pending"
	// FailureFirewall：节点就绪但经 MagicDNS 探活不通（防火墙拦截 / 服务未监听 / DNS 解析不到）。
	FailureFirewall FailureKind = "firewall"
	// FailureCert：TLS 握手失败（证书未覆盖 MagicDNS 名或自建 CA 未信任）。
	FailureCert FailureKind = "cert"
	// FailureUnknown：命令超时 / 输出非法等无法归入以上类别的失败。
	FailureUnknown FailureKind = "unknown"
)

// Result 是一次检测的完整结果。Reason / Hint 是面向用户的人话，
// 不出现内部字段名；Err 是底层错误，只进日志。
type Result struct {
	port int
	// Status 是五态枚举。
	Status Status
	// MagicDNS 是去尾点后的 Self.DNSName（如 machine.tail4567.ts.net）；非 Ready 时为空。
	MagicDNS string
	// BackendState 是 `tailscale status --json` 原始 BackendState，便于日志排障；可能为空。
	BackendState string
	// CLIPath 是实际使用的 CLI 路径；NotInstalled 时为空。
	CLIPath string
	// Failure 是失败大类；Ready 且探活通过时为 FailureNone。
	Failure FailureKind
	// Reason 是失败原因的人话（中文）；成功时为空。
	Reason string
	// Hint 是给用户的下一步动作（中文）；成功时为空。
	Hint  string
	Probe *ProbeResult
	Err   error
}

// ProbeResult 是 Ready 时对 https://<MagicDNS>:<port>/healthz 的一次探活结果。
type ProbeResult struct {
	// OK 为 true 表示 HTTP 200 且响应 status=ok。
	OK       bool
	URL      string
	HTTPCode int
	// Err 为传输层 / TLS 错误；收到 HTTP 响应时为 nil，看 HTTPCode。
	Err error
}

// OK 表示可以进入「切换到远程地址」：Ready 且探活通过。
func (r *Result) OK() bool { return r.Status == StatusReady && r.Probe != nil && r.Probe.OK }

// RemoteBaseURL 返回服务端远程地址（https://<MagicDNS>:<port>）；非 Ready 时为空。
func (r *Result) RemoteBaseURL() string {
	if r.Status != StatusReady || r.MagicDNS == "" {
		return ""
	}
	return "https://" + hostPort(r.MagicDNS, r.port)
}

// hostPort 拼接 host:port；MagicDNS 名是域名，不需要 IPv6 方括号。
func hostPort(host string, port int) string {
	return fmt.Sprintf("%s:%d", host, port)
}

// Runner 执行命令并返回 stdout；与 internal/discover 的注入风格一致，
// 测试用假 runner 替代真实 CLI，不打真网络也不依赖本机 Tailscale。
type Runner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Options 控制一次检测。零值可用（全部取默认）。
type Options struct {
	// Platform 决定 CLI 查找顺序；空值取编译目标 GOOS。
	Platform Platform
	// Port 是服务端 HTTPS 端口；0 取 DefaultPort。
	Port int
	// Timeout 是执行 CLI 的超时；<=0 取 DefaultTimeout。
	Timeout time.Duration
	// Runner 为 nil 时用真实 exec.CommandContext。
	Runner Runner
	// LookPath 为 nil 时用 exec.LookPath。
	LookPath func(file string) (string, error)
	// Stat 为 nil 时用 os.Stat（macOS 应用包内 CLI 是否存在）。
	Stat func(name string) (os.FileInfo, error)
	// AppBundleCLI 覆盖 macOS 应用包内 CLI 路径；空值用 macOSAppBundleCLI。
	AppBundleCLI string
	// Client 是探活用的 HTTP 客户端；nil 时用 NewProbeClient()。
	Client *http.Client
	// HTTPTimeout 是探活超时；<=0 取 Timeout 或 DefaultTimeout。
	HTTPTimeout time.Duration
}

// Detect 跑一遍完整检测：定位 CLI → status --json → 解析 → Ready 时探活一次。
// 永远返回非 nil Result，不因失败而返回 nil。
func Detect(ctx context.Context, opts Options) *Result {
	platform := opts.Platform.normalized()
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	port := opts.Port
	if port <= 0 {
		port = DefaultPort
	}
	look := opts.LookPath
	if look == nil {
		look = exec.LookPath
	}
	run := opts.Runner
	if run == nil {
		run = execRunner
	}
	if ctx == nil {
		ctx = context.Background()
	}

	res := &Result{port: port}
	res.CLIPath = LocateCLI(PlatformOptions{
		Platform:     platform,
		LookPath:     look,
		Stat:         opts.Stat,
		AppBundleCLI: opts.AppBundleCLI,
	})
	if res.CLIPath == "" {
		res.Status = StatusNotInstalled
		res.Failure = FailureInstall
		res.Reason = "未安装 Tailscale"
		res.Hint = "请先安装 Tailscale 并加入 tailnet，再回到这里检测"
		return res
	}

	cmdCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := run(cmdCtx, res.CLIPath, "status", "--json")
	if err != nil {
		res.Err = err
		res.Status = StatusNodeOffline
		res.Failure = FailureUnknown
		if errors.Is(err, context.DeadlineExceeded) || cmdCtx.Err() != nil {
			res.Reason = fmt.Sprintf("Tailscale 状态查询超时（%v 内未返回）", timeout)
			res.Hint = "Tailscale 守护进程可能没有响应，请重启 Tailscale 后重试"
			return res
		}
		res.Reason = "无法获取 Tailscale 状态"
		res.Hint = "请确认 Tailscale 已启动后重试"
		return res
	}

	parsed, perr := ParseStatus(out)
	res.BackendState = parsed.BackendState
	res.Err = perr
	switch mapBackendState(parsed.BackendState, parsed.MagicDNS) {
	case StatusNotLoggedIn:
		res.Status = StatusNotLoggedIn
		res.Failure = FailureLogin
		res.Reason = "Tailscale 未登录"
		res.Hint = "请先在 Tailscale 中登录，再回到这里检测"
	case StatusNodeOffline:
		res.Status = StatusNodeOffline
		res.Failure = FailureOffline
		if perr != nil {
			// 输出不是合法 JSON / 结构不对：无法判断具体状态，按降级给通用原因。
			res.Reason = "无法识别 Tailscale 状态输出"
			res.Hint = "请确认 Tailscale 版本不低于 1.34（支持 status --json），或重启 Tailscale 后重试"
			return res
		}
		res.Reason = "Tailscale 节点离线"
		if parsed.BackendState != "" {
			res.Reason = fmt.Sprintf("Tailscale 节点离线（状态：%s）", parsed.BackendState)
		}
		res.Hint = "请打开 Tailscale 并连接（Connect），连上后回到这里检测"
	case StatusDNSPending:
		res.Status = StatusDNSPending
		res.Failure = FailureDNS
		res.Reason = "Tailscale 已运行，但 MagicDNS 名尚未生效"
		res.Hint = "请在 Tailscale 管理后台开启 MagicDNS，开启后等待 10–30 秒再检测"
	default: // StatusReady
		res.Status = StatusReady
		res.MagicDNS = parsed.MagicDNS // 只有 Ready 才对外给出 MagicDNS 名
		probe := Probe(ctx, opts.Client, res.MagicDNS, port, httpTimeout(opts, timeout))
		res.Probe = &probe
		res.applyProbe()
	}
	return res
}

func httpTimeout(opts Options, fallback time.Duration) time.Duration {
	if opts.HTTPTimeout > 0 {
		return opts.HTTPTimeout
	}
	return fallback
}

// applyProbe 根据探活结果填 Failure / Reason / Hint。
// 四类失败原因里的「防火墙拦截」与「证书」都在这里区分。
func (r *Result) applyProbe() {
	p := r.Probe
	if p == nil {
		return
	}
	switch {
	case p.OK:
		r.Failure = FailureNone
		r.Reason = ""
		r.Hint = ""
	case p.Err != nil && isCertError(p.Err):
		r.Failure = FailureCert
		r.Reason = "证书错误：服务端证书未覆盖 MagicDNS 名，或自建 CA 未被本机信任"
		r.Hint = "请确认服务端证书 SAN 包含该 MagicDNS 名，并已在本机信任证书；详见远程访问文档的证书章节"
	case p.Err != nil:
		r.Failure = FailureFirewall
		r.Reason = "已就绪但连不上服务端：可能是防火墙拦截、服务端未监听，或 MagicDNS 解析尚未生效"
		r.Hint = "请确认服务端已启动并监听该端口、本机能解析 MagicDNS 名；不要把端口直接映射到公网"
	default:
		r.Failure = FailureFirewall
		r.Reason = fmt.Sprintf("服务端经 MagicDNS 可达，但 /healthz 返回 HTTP %d 或响应异常", p.HTTPCode)
		r.Hint = "请确认该地址指向的是 ArchiveSync 服务端"
	}
}
