package tailscale

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// 本文件覆盖生产路径（不注入假的 runner / client），全部在本机回环与
// 测试进程自身上完成，不打真网络、不依赖本机 Tailscale。

// fakeCLIEnv 让测试二进制扮演 tailscale CLI：TestFakeCLIHelper 读到它后
// 按值往 stdout/stderr 写内容并以对应退出码结束（Go 惯用的 helper process 模式）。
const fakeCLIEnv = "ARCHIVESYNC_TS_FAKE_CLI"

// TestFakeCLIHelper 不是真正的测试：只在被 execRunner 当作子进程拉起时干活。
func TestFakeCLIHelper(t *testing.T) {
	mode := os.Getenv(fakeCLIEnv)
	if mode == "" {
		t.Skip("仅作为 execRunner 的假 CLI 子进程运行")
	}
	switch mode {
	case "ok":
		_, _ = os.Stderr.WriteString("some noise on stderr")
		_, _ = os.Stdout.WriteString(`{"BackendState":"Running","Self":{"DNSName":"x.ts.net."}}`)
	case "fail":
		_, _ = os.Stderr.WriteString("tailscale daemon is not running")
		os.Exit(1)
	case "hang":
		time.Sleep(10 * time.Second)
	}
	os.Exit(0)
}

// helperPath 返回当前测试二进制路径，用来当作假 CLI。
func helperPath(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Skip("无法获取测试二进制路径:", err)
	}
	return exe
}

// execRunner：只收集 stdout；非零退出把 stderr 拼进 ExecError；卡住时受 ctx 超时约束。
func TestExecRunner(t *testing.T) {
	exe := helperPath(t)
	t.Setenv(fakeCLIEnv, "") // 父进程里必须清掉，否则子测试会把自身当 CLI
	cases := []struct {
		name    string
		mode    string
		timeout time.Duration
		wantOut string
		wantErr bool
		wantSE  string // ExecError.Stderr 期望子串
		wantDL  bool   // errors.Is(err, context.DeadlineExceeded)
	}{
		{"正常输出只取 stdout", "ok", 10 * time.Second, `{"BackendState":"Running","Self":{"DNSName":"x.ts.net."}}`, false, "", false},
		{"非零退出带 stderr", "fail", 10 * time.Second, "", true, "tailscale daemon is not running", false},
		{"卡住则超时", "hang", 300 * time.Millisecond, "", true, "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
			defer cancel()
			// 用环境变量而不是参数控制子进程行为：runner 的参数位置固定是 status --json，
			// 子进程通过 -test.run 选定 helper。
			t.Setenv(fakeCLIEnv, tc.mode)
			out, err := execRunner(ctx, exe, "-test.run=^TestFakeCLIHelper$")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("期望报错，实际 nil（out=%q）", out)
				}
				var ee *ExecError
				if tc.wantSE != "" {
					if !errors.As(err, &ee) || !strings.Contains(ee.Stderr, tc.wantSE) {
						t.Fatalf("期望 ExecError.Stderr 含 %q，实际 %v", tc.wantSE, err)
					}
					if !strings.Contains(ee.Error(), tc.wantSE) {
						t.Errorf("Error() 应带 stderr 文本: %q", ee.Error())
					}
				}
				if tc.wantDL && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("超时应可 errors.Is DeadlineExceeded，实际 %v", err)
				}
			} else {
				if err != nil {
					t.Fatalf("意外错误: %v", err)
				}
				if strings.TrimSpace(string(out)) != tc.wantOut {
					t.Fatalf("out = %q, want %q", out, tc.wantOut)
				}
			}
		})
	}
}

// execRunner 真实超时：整条链路在 Timeout 附近返回，不死等。
func TestExecRunnerTimeoutBounded(t *testing.T) {
	exe := helperPath(t)
	t.Setenv(fakeCLIEnv, "hang")
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := execRunner(ctx, exe, "-test.run=^TestFakeCLIHelper$")
	if err == nil {
		t.Fatal("期望超时报错")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("超时后应立即返回，实际 %v", d)
	}
}

// NewProbeClient：Transport 加固形状（HTTP/1.1、tcp4、关 keepalive、带总超时）。
func TestNewProbeClientShape(t *testing.T) {
	c := NewProbeClient()
	if c == nil || c.Timeout <= 0 {
		t.Fatalf("客户端应有总超时: %+v", c)
	}
	tr, ok := c.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport 应为 *http.Transport: %T", c.Transport)
	}
	if tr.TLSNextProto == nil {
		t.Errorf("TLSNextProto 应为非 nil 空 map（强制 HTTP/1.1）")
	}
	if len(tr.TLSNextProto) != 0 {
		t.Errorf("TLSNextProto 应为空 map，实际 %v", tr.TLSNextProto)
	}
	if !tr.DisableKeepAlives {
		t.Errorf("应关闭长连接复用")
	}
	if tr.TLSHandshakeTimeout <= 0 || tr.ExpectContinueTimeout <= 0 {
		t.Errorf("握手 / Expect-Continue 超时应为正: %+v", tr)
	}
	if tr.DialContext == nil {
		t.Fatal("DialContext 不应为 nil")
	}
	// 拨一个本地回环监听，验证 DialContext 可用且走 tcp4。
	l, err := listenLoopback()
	if err != nil {
		t.Skip("无法监听回环:", err)
	}
	defer l.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	conn, err := tr.DialContext(ctx, "tcp", l.Addr().String())
	if err != nil {
		t.Fatalf("DialContext 失败: %v", err)
	}
	_ = conn.Close()
	// 不跳过证书校验：TLSClientConfig 不能 InsecureSkipVerify。
	if tr.TLSClientConfig != nil && tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("探活客户端不得 InsecureSkipVerify")
	}
}

// isCertError 对真实 x509 错误与带 certificate 字样的包装错误都识别；普通网络错误不误判。
func TestIsCertError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"普通网络错误", errors.New("dial tcp4 1.2.3.4:443: i/o timeout"), false},
		{"x509 字样", errors.New(`Get "https://x.ts.net/healthz": tls: failed to verify certificate: x509: certificate signed by unknown authority`), true},
		{"certificate 字样", errors.New("remote error: tls: bad certificate"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isCertError(tc.err); got != tc.want {
				t.Fatalf("isCertError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// 真实证书错误（自签 + 名称不匹配）也能被识别：用 httptest TLS 服务端触发一次。
func TestProbeRealCertErrorIsClassified(t *testing.T) {
	srv := newProbeSrv(t, http.HandlerFunc(okHealthz))
	untrusted := &http.Client{Timeout: 3 * time.Second} // 系统根，不信任 httptest 证书
	// 用 redirectClient 保证拨到 fake server，域名用证书不覆盖的名字。
	got := Probe(context.Background(), redirectClient(untrusted, srv.Listener.Addr().String()), "not-in-san.example.org", 8443, 3*time.Second)
	if got.OK || got.Err == nil {
		t.Fatalf("期望证书错误，实际 %+v", got)
	}
	if !isCertError(got.Err) {
		t.Fatalf("isCertError 未识别真实证书错误: %v", got.Err)
	}
}

// Detect 不注入 Runner 时走真实 execRunner。LookPath 指向测试二进制后，它会把
// status --json 当成未知参数、跑完整套测试（含一个 10 秒的 hang 用例），直到 Detect
// 的 Timeout 杀掉它——这正好覆盖「真实 CLI 卡住」：应在 Timeout 内返回确定结果、
// 原因含「超时」、错误可 errors.Is DeadlineExceeded、不探活。
func TestDetectWithRealRunner(t *testing.T) {
	exe := helperPath(t)
	t.Setenv(fakeCLIEnv, "")
	srv := newProbeSrv(t, http.HandlerFunc(okHealthz))
	opts := Options{
		Platform: PlatformWindows,
		LookPath: func(string) (string, error) { return exe, nil },
		Client:   redirectClient(srv.Client(), srv.Listener.Addr().String()),
		Timeout:  500 * time.Millisecond,
	}
	start := time.Now()
	got := Detect(context.Background(), opts)
	if got.CLIPath != exe {
		t.Fatalf("CLIPath = %q, want %q", got.CLIPath, exe)
	}
	if got.Status != StatusNodeOffline || got.Failure != FailureUnknown {
		t.Fatalf("CLI 卡住应得到 NodeOffline/unknown: %+v", got)
	}
	if !strings.Contains(got.Reason, "超时") || !errors.Is(got.Err, context.DeadlineExceeded) {
		t.Fatalf("应报超时且 Err 可 Is DeadlineExceeded: %+v", got)
	}
	if got.Probe != nil {
		t.Fatalf("非 Ready 不应探活: %+v", got.Probe)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("超时后应立即返回，实际 %v", d)
	}
}

// listenLoopback 在 127.0.0.1 随机端口监听（tcp4）。
func listenLoopback() (net.Listener, error) {
	return net.Listen("tcp4", "127.0.0.1:0")
}
