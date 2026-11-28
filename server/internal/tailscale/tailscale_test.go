package tailscale

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- 测试辅助 -----------------------------------------------------------

// fakeLookPath 返回一个只认给定文件的 LookPath；其他一律「未找到」。
func fakeLookPath(found map[string]string) func(string) (string, error) {
	return func(file string) (string, error) {
		if p, ok := found[file]; ok {
			return p, nil
		}
		return "", notFoundError(file)
	}
}

type notFoundError string

func (e notFoundError) Error() string { return "exec: " + string(e) + ": not found" }

// fakeStat 只认 existing 里的路径存在（普通文件）。
func fakeStat(existing map[string]bool) func(string) (os.FileInfo, error) {
	return func(name string) (os.FileInfo, error) {
		if existing[name] {
			return fakeFileInfo{}, nil
		}
		return nil, os.ErrNotExist
	}
}

type fakeFileInfo struct{}

func (fakeFileInfo) Name() string       { return "Tailscale" }
func (fakeFileInfo) Size() int64        { return 1 }
func (fakeFileInfo) Mode() os.FileMode  { return 0o755 }
func (fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (fakeFileInfo) IsDir() bool        { return false }
func (fakeFileInfo) Sys() any           { return nil }

type fakeDirInfo struct{ fakeFileInfo }

func (fakeDirInfo) IsDir() bool       { return true }
func (fakeDirInfo) Mode() os.FileMode { return os.ModeDir | 0o755 }

// fixtureRunner 返回一个把 fixture 内容当 stdout 的 runner，并记录收到的参数。
func fixtureRunner(t *testing.T, name string, gotArgs *[]string) Runner {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("读取 fixture %s 失败: %v", name, err)
	}
	return func(_ context.Context, _ string, args ...string) ([]byte, error) {
		*gotArgs = append([]string(nil), args...)
		return raw, nil
	}
}

// installedWindows / installedDarwin 是「CLI 已安装」的常用注入组合。
func installedWindows() Options {
	return Options{
		Platform: PlatformWindows,
		LookPath: fakeLookPath(map[string]string{"tailscale.exe": `C:\Program Files\Tailscale\tailscale.exe`}),
	}
}

func installedDarwin() Options {
	return Options{
		Platform: PlatformDarwin,
		LookPath: fakeLookPath(nil),
		Stat:     fakeStat(map[string]bool{macOSAppBundleCLI: true}),
	}
}

// okHealthz 是 ArchiveSync 服务端 /healthz 的成功响应。
func okHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok","version":"dev","database":"ok"}`))
}

// probeSrv 是一个带 TLS 的 fake 服务端，证书由 httptest 签发（SAN 含 example.com）。
// 返回 server 与一个把任意 host 都拨到它的客户端。
type probeSrv struct {
	*httptest.Server
	trusted *http.Client // 信任 httptest 证书
}

func newProbeSrv(t *testing.T, h http.Handler) *probeSrv {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	return &probeSrv{Server: srv, trusted: redirectClient(srv.Client(), srv.Listener.Addr().String())}
}

// redirectClient 把客户端的所有 TCP 连接改拨到 target（保留 TLS 配置与信任根），
// 这样探活可以对 fake server 发包而不打真网络、不依赖 DNS。
func redirectClient(base *http.Client, target string) *http.Client {
	c := *base
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if base.Transport != nil {
		if bt, ok := base.Transport.(*http.Transport); ok {
			tr = bt.Clone()
		}
	}
	tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "tcp", target)
	}
	c.Transport = tr
	c.Timeout = 3 * time.Second
	return &c
}

// closedAddr 返回一个已关闭的监听地址（连接会被拒）。
func closedAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// runningFixtureDNS 是 status_running.json 里 Self.DNSName 去尾点的值。
// fixture 用 example.com：httptest 的自签证书 SAN 覆盖 example.com，
// 信任它的客户端能通过校验，不信任的客户端则报证书错误——两条路径都靠它。
const runningFixtureDNS = "game-pc.example.com"

// ---- CLI 定位 -----------------------------------------------------------

// 验收清单第 2 条（CLI 不存在）：Windows / macOS 都未命中 → 空串。
func TestLocateCLI(t *testing.T) {
	const bundle = "/fake/Tailscale.app/Contents/MacOS/Tailscale"
	cases := []struct {
		name string
		opts PlatformOptions
		want string
	}{
		{
			name: "Windows PATH 命中",
			opts: PlatformOptions{Platform: PlatformWindows, LookPath: fakeLookPath(map[string]string{"tailscale.exe": `C:\Program Files\Tailscale\tailscale.exe`})},
			want: `C:\Program Files\Tailscale\tailscale.exe`,
		},
		{
			name: "Windows PATH 未命中",
			opts: PlatformOptions{Platform: PlatformWindows, LookPath: fakeLookPath(nil)},
			want: "",
		},
		{
			name: "macOS 应用包命中优先于 PATH",
			opts: PlatformOptions{Platform: PlatformDarwin, AppBundleCLI: bundle,
				Stat: fakeStat(map[string]bool{bundle: true}), LookPath: fakeLookPath(map[string]string{"tailscale": "/opt/homebrew/bin/tailscale"})},
			want: bundle,
		},
		{
			name: "macOS 应用包不存在时退回 PATH",
			opts: PlatformOptions{Platform: PlatformDarwin, AppBundleCLI: bundle,
				Stat: fakeStat(nil), LookPath: fakeLookPath(map[string]string{"tailscale": "/opt/homebrew/bin/tailscale"})},
			want: "/opt/homebrew/bin/tailscale",
		},
		{
			name: "macOS 两者都未命中",
			opts: PlatformOptions{Platform: PlatformDarwin, AppBundleCLI: bundle, Stat: fakeStat(nil), LookPath: fakeLookPath(nil)},
			want: "",
		},
		{
			name: "应用包路径是目录不算命中",
			opts: PlatformOptions{Platform: PlatformDarwin, AppBundleCLI: bundle,
				Stat: func(string) (os.FileInfo, error) { return fakeDirInfo{}, nil }, LookPath: fakeLookPath(nil)},
			want: "",
		},
		{
			name: "Linux 只查 PATH，不查应用包",
			opts: PlatformOptions{Platform: PlatformLinux, LookPath: fakeLookPath(map[string]string{"tailscale": "/usr/bin/tailscale"}), Stat: fakeStat(map[string]bool{macOSAppBundleCLI: true})},
			want: "/usr/bin/tailscale",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := LocateCLI(tc.opts); got != tc.want {
				t.Fatalf("LocateCLI() = %q, want %q", got, tc.want)
			}
		})
	}
}

// ---- status --json 解析 -------------------------------------------------

// 验收清单第 1 条：五种状态 fixture 全部正确映射到结果枚举。
func TestParseStatusFixtures(t *testing.T) {
	cases := []struct {
		fixture   string
		wantState Status
		wantDNS   string
		wantBack  string
	}{
		{"status_running.json", StatusReady, runningFixtureDNS, "Running"},
		{"status_needslogin.json", StatusNotLoggedIn, "", "NeedsLogin"},
		{"status_stopped.json", StatusNodeOffline, "game-pc.tail4567.ts.net", "Stopped"},
		{"status_running_no_dns.json", StatusDNSPending, "", "Running"},
		{"status_needs_machine_auth.json", StatusNotLoggedIn, "game-pc.tail4567.ts.net", "NeedsMachineAuth"},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			raw, err := os.ReadFile(filepath.Join("testdata", tc.fixture))
			if err != nil {
				t.Fatal(err)
			}
			got, err := ParseStatus(raw)
			if err != nil {
				t.Fatalf("ParseStatus() error = %v", err)
			}
			if got.BackendState != tc.wantBack {
				t.Errorf("BackendState = %q, want %q", got.BackendState, tc.wantBack)
			}
			if got.MagicDNS != tc.wantDNS {
				t.Errorf("MagicDNS = %q, want %q", got.MagicDNS, tc.wantDNS)
			}
			if st := mapBackendState(got.BackendState, got.MagicDNS); st != tc.wantState {
				t.Errorf("mapBackendState() = %q, want %q", st, tc.wantState)
			}
		})
	}
}

// 验收清单第 3 条：DNSName 尾点、大小写、多尾缀解析正确；字段缺失降级。
func TestMagicDNSNameNormalization(t *testing.T) {
	cases := []struct {
		name string
		self *selfJSON
		want string
	}{
		{"尾点去掉", &selfJSON{DNSName: "machine.tail4567.ts.net."}, "machine.tail4567.ts.net"},
		{"无尾点不变", &selfJSON{DNSName: "machine.tail4567.ts.net"}, "machine.tail4567.ts.net"},
		{"多尾点全去", &selfJSON{DNSName: "machine.tail4567.ts.net..."}, "machine.tail4567.ts.net"},
		{"大小写归一", &selfJSON{DNSName: "Game-PC.Tail4567.TS.Net."}, "game-pc.tail4567.ts.net"},
		{"首尾空白去掉", &selfJSON{DNSName: "  machine.tail4567.ts.net. \n"}, "machine.tail4567.ts.net"},
		{"只有尾点视为空", &selfJSON{DNSName: "."}, ""},
		{"Self 缺失", nil, ""},
		{"DNSName 缺失", &selfJSON{}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := magicDNSName(tc.self); got != tc.want {
				t.Fatalf("magicDNSName() = %q, want %q", got, tc.want)
			}
		})
	}
}

// mapBackendState 的边界：未知状态 / 空状态按离线降级；Running 无 DNS → DNSPending。
func TestMapBackendState(t *testing.T) {
	cases := []struct {
		back string
		dns  string
		want Status
	}{
		{"Running", "x.ts.net", StatusReady},
		{"Running", "", StatusDNSPending},
		{" NeedsLogin ", "", StatusNotLoggedIn},
		{"NeedsMachineAuth", "x.ts.net", StatusNotLoggedIn},
		{"Stopped", "x.ts.net", StatusNodeOffline},
		{"Starting", "", StatusNodeOffline},
		{"NoState", "", StatusNodeOffline},
		{"", "", StatusNodeOffline},
		{"SomeFutureState", "x.ts.net", StatusNodeOffline},
	}
	for _, tc := range cases {
		t.Run(tc.back+"/"+string(tc.want), func(t *testing.T) {
			if got := mapBackendState(tc.back, tc.dns); got != tc.want {
				t.Fatalf("mapBackendState(%q,%q) = %q, want %q", tc.back, tc.dns, got, tc.want)
			}
		})
	}
}

// 验收清单第 2 条（输出非法 JSON / 空输出）：ParseStatus 返回错误。
func TestParseStatusInvalid(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"空输出", ""},
		{"纯空白", "  \n"},
		{"非 JSON 文本", "tailscale: error: not running"},
		{"截断的 JSON", `{"BackendState":"Running","Self":{"DNSName":"x.`},
		{"数组不是对象", `[1,2,3]`},
		{"类型不对", `{"BackendState":12}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseStatus([]byte(tc.in)); err == nil {
				t.Fatalf("ParseStatus(%q) 期望报错，实际 nil", tc.in)
			}
		})
	}
}

// 顶层是对象但字段全缺：不报错，BackendState 为空（由 mapBackendState 降级为离线）。
func TestParseStatusMissingFieldsDegrade(t *testing.T) {
	got, err := ParseStatus([]byte(`{"Version":"1.86.0"}`))
	if err != nil {
		t.Fatalf("缺字段不应报错: %v", err)
	}
	if got.BackendState != "" || got.MagicDNS != "" {
		t.Fatalf("缺字段应得到空值，实际 %+v", got)
	}
}

// ---- Detect 端到端（注入 runner / LookPath / client） --------------------

// 验收清单第 1 条（Detect 层）：五种 fixture → 五态枚举 + 四类失败原因映射。
func TestDetectFixtures(t *testing.T) {
	srv := newProbeSrv(t, http.HandlerFunc(okHealthz))
	cases := []struct {
		name       string
		fixture    string
		wantStatus Status
		wantFail   FailureKind
		wantDNS    string
		wantReason string // Reason 子串
	}{
		{"Running+DNS → Ready 并探活通过", "status_running.json", StatusReady, FailureNone, runningFixtureDNS, ""},
		{"NeedsLogin → NotLoggedIn（未登录）", "status_needslogin.json", StatusNotLoggedIn, FailureLogin, "", "未登录"},
		{"Stopped → NodeOffline（节点离线）", "status_stopped.json", StatusNodeOffline, FailureOffline, "", "离线"},
		{"Running 无 DNS → DNSPending（DNS 未生效）", "status_running_no_dns.json", StatusDNSPending, FailureDNS, "", "MagicDNS"},
		{"NeedsMachineAuth → NotLoggedIn", "status_needs_machine_auth.json", StatusNotLoggedIn, FailureLogin, "", "未登录"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var args []string
			opts := installedWindows()
			opts.Runner = fixtureRunner(t, tc.fixture, &args)
			opts.Client = srv.trusted

			got := Detect(context.Background(), opts)
			if got.Status != tc.wantStatus {
				t.Fatalf("Status = %q, want %q（result=%+v）", got.Status, tc.wantStatus, got)
			}
			if got.Failure != tc.wantFail {
				t.Errorf("Failure = %q, want %q", got.Failure, tc.wantFail)
			}
			if got.MagicDNS != tc.wantDNS {
				t.Errorf("MagicDNS = %q, want %q", got.MagicDNS, tc.wantDNS)
			}
			if tc.wantReason != "" && !strings.Contains(got.Reason, tc.wantReason) {
				t.Errorf("Reason = %q, 应包含 %q", got.Reason, tc.wantReason)
			}
			if tc.wantStatus != StatusReady && (got.Reason == "" || got.Hint == "") {
				t.Errorf("非 Ready 态应给 Reason 与 Hint，实际 %q / %q", got.Reason, got.Hint)
			}
			if len(args) != 2 || args[0] != "status" || args[1] != "--json" {
				t.Fatalf("runner 收到参数 %v, want [status --json]（本包只允许这一条只读命令）", args)
			}
			if got.CLIPath == "" {
				t.Errorf("已安装场景 CLIPath 不应为空")
			}
		})
	}
}

// 验收清单第 2 条：CLI 不存在 → NotInstalled，不执行命令。
func TestDetectNotInstalled(t *testing.T) {
	called := false
	opts := Options{
		Platform: PlatformWindows,
		LookPath: fakeLookPath(nil),
		Runner: func(context.Context, string, ...string) ([]byte, error) {
			called = true
			return nil, errors.New("should not run")
		},
	}
	got := Detect(context.Background(), opts)
	if got.Status != StatusNotInstalled || got.Failure != FailureInstall {
		t.Fatalf("got %+v, want NotInstalled", got)
	}
	if called {
		t.Fatal("未安装时不应执行任何命令")
	}
	if got.CLIPath != "" || got.Reason == "" || got.Hint == "" {
		t.Fatalf("NotInstalled 字段不完整: %+v", got)
	}
	if got.OK() || got.RemoteBaseURL() != "" {
		t.Fatal("NotInstalled 不应 OK，也不应给出远程地址")
	}
}

// 验收清单第 2 条：超时 → 确定结果，不死等。
func TestDetectTimeout(t *testing.T) {
	start := time.Now()
	opts := installedWindows()
	opts.Timeout = 100 * time.Millisecond
	opts.Runner = func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		<-ctx.Done() // 模拟 CLI 卡住，直到超时
		return nil, ctx.Err()
	}
	got := Detect(context.Background(), opts)
	elapsed := time.Since(start)
	if got.Status != StatusNodeOffline || got.Failure != FailureUnknown {
		t.Fatalf("got %+v, want NodeOffline/unknown", got)
	}
	if !strings.Contains(got.Reason, "超时") || got.Hint == "" {
		t.Errorf("超时原因应含「超时」且带 Hint，实际 %q / %q", got.Reason, got.Hint)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("超时后应立即返回，实际耗时 %v", elapsed)
	}
}

// 验收清单第 2 条：runner 报错（守护进程未起）→ 确定结果。
func TestDetectRunnerError(t *testing.T) {
	opts := installedWindows()
	opts.Runner = func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("exit status 1: Tailscale daemon is not running")
	}
	got := Detect(context.Background(), opts)
	if got.Status != StatusNodeOffline || got.Failure != FailureUnknown || got.Err == nil {
		t.Fatalf("got %+v, want NodeOffline/unknown 且带 Err", got)
	}
	if got.Reason == "" || got.Hint == "" {
		t.Fatalf("应给 Reason/Hint: %+v", got)
	}
}

// 验收清单第 2 条：输出非法 JSON → 确定结果 + 通用提示，不 panic。
func TestDetectInvalidJSON(t *testing.T) {
	cases := []string{"", "not json at all", `{"BackendState":12}`, "[]"}
	for _, in := range cases {
		t.Run("in="+in, func(t *testing.T) {
			opts := installedWindows()
			opts.Runner = func(context.Context, string, ...string) ([]byte, error) { return []byte(in), nil }
			got := Detect(context.Background(), opts)
			if got.Status != StatusNodeOffline || got.Failure != FailureOffline {
				t.Fatalf("got %+v, want NodeOffline/offline", got)
			}
			if !strings.Contains(got.Reason, "无法识别") || got.Err == nil {
				t.Fatalf("应报无法识别并带 Err: %+v", got)
			}
		})
	}
}

// 缺 BackendState（字段缺失降级）：不报错，按离线处理，并提示无法识别。
func TestDetectMissingBackendState(t *testing.T) {
	opts := installedWindows()
	opts.Runner = func(_ context.Context, _ string, _ ...string) ([]byte, error) {
		return []byte(`{"Version":"1.86.0"}`), nil
	}
	got := Detect(context.Background(), opts)
	if got.Status != StatusNodeOffline || got.Failure != FailureOffline {
		t.Fatalf("got %+v", got)
	}
	if got.Reason == "" || got.Hint == "" {
		t.Fatalf("缺字段降级也应给 Reason/Hint: %+v", got)
	}
}

// 验收清单第 2 条（CLI 不存在，Detect 层）：macOS 应用包与 PATH 都未命中 → NotInstalled；
// Options.Stat / AppBundleCLI 必须透传到 LocateCLI（否则 macOS 测试会去 stat 真实 /Applications）。
func TestDetectNotInstalledDarwin(t *testing.T) {
	const bundle = "/fake/Tailscale.app/Contents/MacOS/Tailscale"
	opts := Options{
		Platform:     PlatformDarwin,
		AppBundleCLI: bundle,
		Stat:         fakeStat(nil),
		LookPath:     fakeLookPath(nil),
		Runner: func(context.Context, string, ...string) ([]byte, error) {
			t.Fatal("未安装时不应执行任何命令")
			return nil, nil
		},
	}
	got := Detect(context.Background(), opts)
	if got.Status != StatusNotInstalled || got.Failure != FailureInstall || got.CLIPath != "" {
		t.Fatalf("got %+v, want NotInstalled", got)
	}
	if got.RemoteBaseURL() != "" {
		t.Fatal("NotInstalled 不应给出远程地址")
	}
}

// 未安装时不应探活。
func TestDetectNotInstalledNoProbe(t *testing.T) {
	opts := installedWindows()
	opts.LookPath = fakeLookPath(nil)
	opts.Client = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("未安装时不应探活")
		return nil, nil
	})}
	if got := Detect(context.Background(), opts); got.Probe != nil {
		t.Fatalf("未安装时不应探活: %+v", got.Probe)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// ---- 探活 ----------------------------------------------------------------

// 验收清单第 4 条：探活注入 fake server（table-driven）。
func TestProbeTable(t *testing.T) {
	okSrv := newProbeSrv(t, http.HandlerFunc(okHealthz))
	badBody := newProbeSrv(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"nope"}`))
	}))
	http500 := newProbeSrv(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	untrusted := &http.Client{Timeout: 3 * time.Second} // 不信任 httptest 证书

	cases := []struct {
		name     string
		dns      string
		port     int
		client   *http.Client
		wantOK   bool
		wantCert bool
		wantCode int
	}{
		{"200 且 status=ok → OK", "x.example.com", 8443, okSrv.trusted, true, false, 200},
		{"证书不被信任 → 证书错误", "x.example.com", 8443, redirectClient(untrusted, okSrv.Listener.Addr().String()), false, true, 0},
		{"连接被拒 → 不可达", "x.example.com", 8443, redirectClient(&http.Client{}, closedAddr(t)), false, false, 0},
		{"healthz 响应不是 ArchiveSync → 不 OK", "x.example.com", 8443, badBody.trusted, false, false, 200},
		{"HTTP 500 → 不 OK", "x.example.com", 8443, http500.trusted, false, false, 500},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Probe(context.Background(), tc.client, tc.dns, tc.port, 3*time.Second)
			if got.OK != tc.wantOK {
				t.Fatalf("OK = %v, want %v (res=%+v)", got.OK, tc.wantOK, got)
			}
			if got.URL != "https://x.example.com:8443/healthz" {
				t.Errorf("URL = %q", got.URL)
			}
			if tc.wantCert && !isCertError(got.Err) {
				t.Fatalf("期望证书错误，实际 Err=%v", got.Err)
			}
			if !tc.wantCert && tc.wantCode == 0 && got.Err == nil {
				t.Errorf("不可达场景应带 Err: %+v", got)
			}
			if tc.wantCode != 0 && got.HTTPCode != tc.wantCode {
				t.Errorf("HTTPCode = %d, want %d", got.HTTPCode, tc.wantCode)
			}
		})
	}
}

// 探活只发 GET /healthz；请求方法 / 路径由 fake server 断言。
func TestProbeRequestShape(t *testing.T) {
	var mu sync.Mutex
	var gotPath, gotMethod, gotHost string
	srv := newProbeSrv(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPath, gotMethod, gotHost = r.URL.Path, r.Method, r.Host
		mu.Unlock()
		okHealthz(w, r)
	}))
	got := Probe(context.Background(), srv.trusted, "machine.example.com", 10443, 2*time.Second)
	if !got.OK {
		t.Fatalf("want OK, got %+v", got)
	}
	if gotPath != "/healthz" || gotMethod != http.MethodGet || gotHost != "machine.example.com:10443" {
		t.Fatalf("请求形状不对: %s %s Host=%s", gotMethod, gotPath, gotHost)
	}
}

// 探活超时：fake server 不响应，Probe 在 HTTPTimeout 内返回带 Err 的结果。
func TestProbeTimeout(t *testing.T) {
	release := make(chan struct{})
	srv := newProbeSrv(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
	}))
	defer close(release)
	start := time.Now()
	got := Probe(context.Background(), srv.trusted, "x.example.com", 8443, 200*time.Millisecond)
	if got.OK || got.Err == nil {
		t.Fatalf("want 带.Err 的失败结果, got %+v", got)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("超时后应及时返回，实际 %v", time.Since(start))
	}
}

// 验收清单第 4 条（Detect 层）：Ready + 探活通过 → OK；证书错误 → Failure=cert 且 Reason 带「证书」；
// 连不上 → firewall（四类失败原因的「防火墙拦截」）。
func TestDetectReadyProbeOutcomes(t *testing.T) {
	okSrv := newProbeSrv(t, http.HandlerFunc(okHealthz))
	untrusted := &http.Client{Timeout: 3 * time.Second}
	cases := []struct {
		name       string
		client     *http.Client
		wantOK     bool
		wantFail   FailureKind
		wantReason string
	}{
		{"探活通过 → Ready/OK", okSrv.trusted, true, FailureNone, ""},
		{"证书错误 → cert，Reason 带「证书」", redirectClient(untrusted, okSrv.Listener.Addr().String()), false, FailureCert, "证书"},
		{"连接被拒 → firewall", redirectClient(&http.Client{}, closedAddr(t)), false, FailureFirewall, "防火墙"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var args []string
			opts := installedWindows()
			opts.Runner = fixtureRunner(t, "status_running.json", &args)
			opts.Client = tc.client
			got := Detect(context.Background(), opts)
			if got.Status != StatusReady {
				t.Fatalf("Status = %q, want ready: %+v", got.Status, got)
			}
			if got.OK() != tc.wantOK {
				t.Errorf("OK() = %v, want %v", got.OK(), tc.wantOK)
			}
			if got.Failure != tc.wantFail {
				t.Errorf("Failure = %q, want %q", got.Failure, tc.wantFail)
			}
			if tc.wantReason != "" && !strings.Contains(got.Reason, tc.wantReason) {
				t.Errorf("Reason = %q, 应包含 %q", got.Reason, tc.wantReason)
			}
			if tc.wantFail != FailureNone && got.Hint == "" {
				t.Errorf("失败态应给 Hint: %+v", got)
			}
		})
	}
}

// 探活失败不影响 Status=Ready（节点确实就绪），但 OK() 为 false、RemoteBaseURL 仍可用。
func TestDetectProbeFailKeepsReadyStatus(t *testing.T) {
	var args []string
	opts := installedWindows()
	opts.Runner = fixtureRunner(t, "status_running.json", &args)
	opts.Client = redirectClient(&http.Client{}, closedAddr(t))
	got := Detect(context.Background(), opts)
	if got.Status != StatusReady || got.OK() {
		t.Fatalf("got %+v", got)
	}
	if got.RemoteBaseURL() != "https://"+runningFixtureDNS+":8443" {
		t.Fatalf("RemoteBaseURL() = %q", got.RemoteBaseURL())
	}
	if got.Probe == nil || got.Probe.URL != got.RemoteBaseURL()+"/healthz" {
		t.Fatalf("Probe.URL 应为 RemoteBaseURL+/healthz: %+v", got.Probe)
	}
}

// 端口可配置：Port=10443 时探活 URL 带该端口。
func TestDetectCustomPort(t *testing.T) {
	var args []string
	srv := newProbeSrv(t, http.HandlerFunc(okHealthz))
	opts := installedWindows()
	opts.Port = 10443
	opts.Runner = fixtureRunner(t, "status_running.json", &args)
	opts.Client = srv.trusted
	got := Detect(context.Background(), opts)
	if !got.OK() {
		t.Fatalf("want OK, got %+v", got)
	}
	if got.RemoteBaseURL() != "https://"+runningFixtureDNS+":10443" {
		t.Fatalf("RemoteBaseURL() = %q", got.RemoteBaseURL())
	}
}

// macOS：应用包内 CLI 命中时优先使用，且仍只执行 status --json。
func TestDetectDarwinAppBundlePreferred(t *testing.T) {
	var args []string
	srv := newProbeSrv(t, http.HandlerFunc(okHealthz))
	opts := installedDarwin()
	opts.Runner = fixtureRunner(t, "status_running.json", &args)
	opts.Client = srv.trusted
	got := Detect(context.Background(), opts)
	if got.CLIPath != macOSAppBundleCLI {
		t.Fatalf("CLIPath = %q, want 应用包路径", got.CLIPath)
	}
	if len(args) != 2 || args[0] != "status" || args[1] != "--json" {
		t.Fatalf("args = %v", args)
	}
	if !got.OK() {
		t.Fatalf("want OK, got %+v", got)
	}
}

// 非 Ready 态不探活：client 若被调用则失败。
func TestDetectNoProbeUnlessReady(t *testing.T) {
	cases := []string{"status_needslogin.json", "status_stopped.json", "status_running_no_dns.json"}
	for _, fx := range cases {
		t.Run(fx, func(t *testing.T) {
			var args []string
			opts := installedWindows()
			opts.Runner = fixtureRunner(t, fx, &args)
			opts.Client = redirectClient(&http.Client{}, closedAddr(t)) // 任何探活都会被拒并留下 Probe
			got := Detect(context.Background(), opts)
			if got.Probe != nil {
				t.Fatalf("非 Ready 态不应探活: %+v", got.Probe)
			}
		})
	}
}

// ---- 只读性与序列化 --------------------------------------------------------

// 源码不得出现改状态命令：只读是硬性边界。只扫非测试源文件。
func TestPackageIsReadOnly(t *testing.T) {
	banned := []string{`"up"`, `"down"`, `"logout"`, `"login"`, `"switch"`, `--accept-routes`, `os.WriteFile`, `os.Create(`, `os.Rename`, `config.Save`}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src := stripComments(string(raw))
		for _, b := range banned {
			if strings.Contains(src, b) {
				t.Errorf("%s 出现 %s（本包必须只读）", f, b)
			}
		}
	}
}

// stripComments 去掉 // 与 /* */ 注释：文档里会提到「不登录」，不能被当成代码。
func stripComments(src string) string {
	var b strings.Builder
	for _, line := range strings.Split(src, "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

// Result 可 JSON 序列化（向导 API 需要把结果透传给页面）；未导出 port 不应泄漏成空字段。
func TestResultJSONRoundTrip(t *testing.T) {
	r := Result{Status: StatusReady, MagicDNS: "m.ts.net", BackendState: "Running", CLIPath: "/x", Failure: FailureCert, Reason: "证书错误", Hint: "h",
		Probe: &ProbeResult{URL: "https://m.ts.net:8443/healthz"}}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"port"`) {
		t.Fatalf("未导出字段不应出现在 JSON: %s", raw)
	}
	var back Result
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.Status != StatusReady || back.Failure != FailureCert || back.Probe == nil || back.Probe.URL == "" {
		t.Fatalf("round trip 丢失: %+v", back)
	}
}
