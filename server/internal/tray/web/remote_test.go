package web

// P1-1.2 远程向导接入与二维码的测试。
//
// 覆盖任务卡 §4 P1-1.2 验收清单的可自动化项：
//  1. 检测四态在 /api/remote/status 正确返回（未安装 / 未登录 / 节点离线 / 就绪，
//     外加 DNS 未生效与就绪但探活失败两个细分），端口沿用当前 base_url；
//  2. apply：校验就绪且探活通过 → 旧 base_url 存 previous_base_url → 覆写 base_url
//     → 原子写盘 → OnConfigSaved 回调；非就绪一律拒绝且配置不动；
//  3. revert：一键切回局域网地址，previous_base_url 清空落盘省略；
//  4. 二维码：内容与页面展示地址逐字符一致（注入生成器捕获内容断言），
//     默认实现输出 PNG。
//
// Tailscale 检测结果全部经 tailscale 包的注入点构造（fixture + fake client），
// 不打真网络、不依赖本机 Tailscale。

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"archivesync/server/internal/agent"
	"archivesync/server/internal/tailscale"
)

// ---- 测试辅助 ------------------------------------------------------------

// writeRemoteTestConfig 写一份最小可用 config.json，返回路径。
func writeRemoteTestConfig(t *testing.T, baseURL, previous string) string {
	t.Helper()
	dir := t.TempDir()
	raw, err := json.Marshal(filepath.Join(t.TempDir(), "Saves"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := fmt.Sprintf(`{
  "server": {"base_url": %q, "token": "t", "previous_base_url": %q},
  "targets": [{
    "id": "tgt-1",
    "local_path": %s,
    "remote_folder_id": "f1",
    "remote_logical_path": "/GameSaves/A",
    "mode": "mirror_dir"
  }]
}`, baseURL, previous, raw)
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// remoteProbeOKClient 返回一个把任意 host 拨到本地 TLS 桩、且信任其证书的
// 探活客户端（探活 200 且 status=ok → 通过）。
func remoteProbeOKClient(t *testing.T) *http.Client {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","version":"dev","database":"ok"}`))
	}))
	t.Cleanup(srv.Close)
	return redirectRemoteClient(t, srv.Client(), srv.Listener.Addr().String())
}

// remoteProbeUntrustedClient 不信任桩证书（TLS 校验失败 → 证书错误）。
func remoteProbeUntrustedClient(t *testing.T) *http.Client {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	return redirectRemoteClient(t, &http.Client{Timeout: 3 * time.Second}, srv.Listener.Addr().String())
}

// redirectRemoteClient 把客户端的所有 TCP 连接改拨到 target（保留 TLS 配置），
// 与 tailscale 包测试同款手法，不打真网络。
func redirectRemoteClient(t *testing.T, base *http.Client, target string) *http.Client {
	t.Helper()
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

// remoteDetectorFromFixture 用 tailscale 包的注入点构造检测器：
// fixture 为空 → CLI 未找到（NotInstalled）；否则返回该 fixture 的 status --json。
// client 为 nil 时用不信任任何地址的客户端（探活必失败）。
func remoteDetectorFromFixture(t *testing.T, fixture string, client *http.Client, ports *[]int) func(context.Context, int) *tailscale.Result {
	t.Helper()
	var raw []byte
	if fixture != "" {
		var err error
		raw, err = os.ReadFile(filepath.Join("..", "..", "tailscale", "testdata", fixture))
		if err != nil {
			t.Fatalf("读取 fixture %s 失败: %v", fixture, err)
		}
	}
	return func(ctx context.Context, port int) *tailscale.Result {
		if ports != nil {
			*ports = append(*ports, port)
		}
		opts := tailscale.Options{
			Platform: tailscale.PlatformWindows,
			Port:     port,
		}
		if fixture == "" {
			opts.LookPath = func(string) (string, error) { return "", os.ErrNotExist }
		} else {
			opts.LookPath = func(string) (string, error) {
				return `C:\Program Files\Tailscale\tailscale.exe`, nil
			}
			opts.Runner = func(context.Context, string, ...string) ([]byte, error) { return raw, nil }
		}
		if client != nil {
			opts.Client = client
		}
		return tailscale.Detect(ctx, opts)
	}
}

// newRemoteTestServer 起一个注入了检测器 / 二维码生成器的设置页。
func newRemoteTestServer(t *testing.T, cfgPath string, detect func(context.Context, int) *tailscale.Result, saved *[]*agent.Config, qrContent *string) *Server {
	t.Helper()
	srv := New(Options{
		ConfigPath:  cfgPath,
		Platform:    "darwin",
		RemoteDetect: detect,
	})
	if saved != nil {
		srv.opts.OnConfigSaved = func(cfg *agent.Config) {
			*saved = append(*saved, cfg)
		}
	}
	if qrContent != nil {
		srv.opts.QRGenerator = func(content string) ([]byte, error) {
			*qrContent = content
			return []byte("\x89PNG\r\n\x1a\nFAKE"), nil
		}
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

// getRawBody GET 并返回原始字节（二维码 PNG 断言用）。
func getRawBody(t *testing.T, client *http.Client, url string) (int, []byte) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

// ---- /api/remote/status：四态 + 细分 ------------------------------------

// 检测四态（外加 DNS 未生效、就绪但探活失败）在 status 里正确返回；
// 端口沿用当前 base_url（9443 区分默认 8443，防默认值侥幸通过）。
func TestRemoteStatusStates(t *testing.T) {
	cases := []struct {
		name           string
		fixture        string
		client         func(t *testing.T) *http.Client
		wantStatus     string
		wantReady      bool
		wantRemoteBase string // 非空时断言返回的 remote_base_url
		wantReasonHas  string // 非空时断言 reason 含该词
	}{
		{"未安装", "", nil, "not_installed", false, "", "未安装"},
		{"未登录", "status_needslogin.json", nil, "not_logged_in", false, "", "未登录"},
		{"节点离线", "status_stopped.json", nil, "node_offline", false, "", "离线"},
		{"DNS 未生效", "status_running_no_dns.json", nil, "dns_pending", false, "", "MagicDNS"},
		{"就绪且探活通过", "status_running.json", remoteProbeOKClient, "ready", true, "https://game-pc.example.com:9443", ""},
		{"就绪但证书不信任", "status_running.json", remoteProbeUntrustedClient, "ready", false, "", "证书"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfgPath := writeRemoteTestConfig(t, "https://192.168.1.10:9443", "")
			var client *http.Client
			if tc.client != nil {
				client = tc.client(t)
			}
			var ports []int
			srv := newRemoteTestServer(t, cfgPath, remoteDetectorFromFixture(t, tc.fixture, client, &ports), nil, nil)
			c := login(t, srv)
			code, out := getJSON(t, c, srv.baseURLForTest()+"/api/remote/status")
			if code != http.StatusOK || out["ok"] != true {
				t.Fatalf("status 应 200 ok，实际 %d %v", code, out)
			}
			if got, _ := out["status"].(string); got != tc.wantStatus {
				t.Errorf("status = %q，期望 %q", got, tc.wantStatus)
			}
			if got, _ := out["ready"].(bool); got != tc.wantReady {
				t.Errorf("ready = %v，期望 %v", got, tc.wantReady)
			}
			if tc.wantRemoteBase != "" {
				if got, _ := out["remote_base_url"].(string); got != tc.wantRemoteBase {
					t.Errorf("remote_base_url = %q，期望 %q", got, tc.wantRemoteBase)
				}
			}
			if tc.wantReasonHas != "" {
				if got, _ := out["reason"].(string); !strings.Contains(got, tc.wantReasonHas) {
					t.Errorf("reason = %q，应包含 %q", got, tc.wantReasonHas)
				}
				if got, _ := out["hint"].(string); got == "" {
					t.Errorf("失败态应给 hint（下一步动作）")
				}
			}
			// 端口沿用当前 base_url（9443）。
			if len(ports) == 0 || ports[0] != 9443 {
				t.Errorf("检测端口应沿用 base_url 的 9443，实际 %v", ports)
			}
			// 现状回显：局域网地址、未切远程。
			if got, _ := out["base_url"].(string); got != "https://192.168.1.10:9443" {
				t.Errorf("base_url = %q", got)
			}
			if got, _ := out["remote_active"].(bool); got {
				t.Errorf("remote_active 应为 false")
			}
		})
	}
}

// 配置损坏时 status 仍可用（远程页是修复入口的一部分，不能 500）。
func TestRemoteStatusBrokenConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"server":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := newRemoteTestServer(t, path, remoteDetectorFromFixture(t, "status_stopped.json", nil, nil), nil, nil)
	c := login(t, srv)
	code, out := getJSON(t, c, srv.baseURLForTest()+"/api/remote/status")
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("配置损坏时 status 应仍 200 ok，实际 %d %v", code, out)
	}
	if got, _ := out["config_ok"].(bool); got {
		t.Errorf("config_ok 应为 false")
	}
	if got, _ := out["status"].(string); got != "node_offline" {
		t.Errorf("status = %q，检测应照常进行", got)
	}
}

// ---- POST /api/remote/apply ---------------------------------------------

// apply：就绪且探活通过 → 切换成功；base_url / previous_base_url 正确、
// 目标与令牌不动（换地址不换身份，agent 首轮不重传的前提）、OnConfigSaved 触发。
func TestRemoteApplySwitch(t *testing.T) {
	cfgPath := writeRemoteTestConfig(t, "https://192.168.1.10:9443", "")
	var saved []*agent.Config
	srv := newRemoteTestServer(t, cfgPath, remoteDetectorFromFixture(t, "status_running.json", remoteProbeOKClient(t), nil), &saved, nil)
	c := login(t, srv)
	code, out := postJSON(t, c, srv.baseURLForTest()+"/api/remote/apply", map[string]any{})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("apply 应成功，实际 %d %v", code, out)
	}
	if got, _ := out["base_url"].(string); got != "https://game-pc.example.com:9443" {
		t.Errorf("apply 响应 base_url = %q", got)
	}
	// 落盘后的 config.json：base_url 换到魔术域名，旧地址进 previous_base_url。
	cfg, err := agent.LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("apply 后配置应可加载: %v", err)
	}
	if cfg.Server.BaseURL != "https://game-pc.example.com:9443" {
		t.Errorf("config base_url = %q", cfg.Server.BaseURL)
	}
	if cfg.Server.PreviousBaseURL != "https://192.168.1.10:9443" {
		t.Errorf("config previous_base_url = %q", cfg.Server.PreviousBaseURL)
	}
	if cfg.Server.Token != "t" || len(cfg.Targets) != 1 || cfg.Targets[0].ID != "tgt-1" {
		t.Errorf("目标与令牌不应被 apply 改动: %+v", cfg)
	}
	// OnConfigSaved 恰好一次（托盘据此重载同步循环）。
	if len(saved) != 1 {
		t.Fatalf("OnConfigSaved 应 1 次，实际 %d", len(saved))
	}
	if saved[0].Server.BaseURL != "https://game-pc.example.com:9443" {
		t.Errorf("回调收到的新配置 base_url = %q", saved[0].Server.BaseURL)
	}
}

// 非就绪（未登录）apply 被拒，配置不动、不触发回调。
func TestRemoteApplyNotReady(t *testing.T) {
	cfgPath := writeRemoteTestConfig(t, "https://192.168.1.10:9443", "")
	var saved []*agent.Config
	srv := newRemoteTestServer(t, cfgPath, remoteDetectorFromFixture(t, "status_needslogin.json", nil, nil), &saved, nil)
	c := login(t, srv)
	code, out := postJSON(t, c, srv.baseURLForTest()+"/api/remote/apply", map[string]any{})
	if out["ok"] == true {
		t.Fatalf("未登录时 apply 应拒绝，实际 %d %v", code, out)
	}
	if msg, _ := out["message"].(string); !strings.Contains(msg, "未登录") {
		t.Errorf("拒绝文案应带失败原因，实际 %q", msg)
	}
	cfg, err := agent.LoadConfig(cfgPath)
	if err != nil || cfg.Server.BaseURL != "https://192.168.1.10:9443" || cfg.Server.PreviousBaseURL != "" {
		t.Fatalf("配置不应被改动: %v %+v", err, cfg)
	}
	if len(saved) != 0 {
		t.Errorf("不应触发 OnConfigSaved，实际 %d 次", len(saved))
	}
}

// 就绪但探活不通过（证书错误）同样拒绝：不静默降级。
func TestRemoteApplyProbeFail(t *testing.T) {
	cfgPath := writeRemoteTestConfig(t, "https://192.168.1.10:9443", "")
	var saved []*agent.Config
	srv := newRemoteTestServer(t, cfgPath, remoteDetectorFromFixture(t, "status_running.json", remoteProbeUntrustedClient(t), nil), &saved, nil)
	c := login(t, srv)
	code, out := postJSON(t, c, srv.baseURLForTest()+"/api/remote/apply", map[string]any{})
	if out["ok"] == true {
		t.Fatalf("探活失败时 apply 应拒绝，实际 %d %v", code, out)
	}
	if msg, _ := out["message"].(string); !strings.Contains(msg, "证书") {
		t.Errorf("拒绝文案应指向证书问题，实际 %q", msg)
	}
	if len(saved) != 0 {
		t.Errorf("不应触发 OnConfigSaved")
	}
}

// 重复 apply 幂等：previous_base_url 保留最早的局域网地址，不被远程地址覆盖。
func TestRemoteApplyIdempotent(t *testing.T) {
	cfgPath := writeRemoteTestConfig(t, "https://192.168.1.10:9443", "")
	srv := newRemoteTestServer(t, cfgPath, remoteDetectorFromFixture(t, "status_running.json", remoteProbeOKClient(t), nil), nil, nil)
	c := login(t, srv)
	for i := 0; i < 2; i++ {
		code, out := postJSON(t, c, srv.baseURLForTest()+"/api/remote/apply", map[string]any{})
		if code != http.StatusOK || out["ok"] != true {
			t.Fatalf("第 %d 次 apply 应成功，实际 %d %v", i+1, code, out)
		}
	}
	cfg, err := agent.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.PreviousBaseURL != "https://192.168.1.10:9443" {
		t.Errorf("重复 apply 后 previous_base_url = %q，应保留最早的局域网地址", cfg.Server.PreviousBaseURL)
	}
}

// 配置损坏时 apply 给出人话拒绝（向导首页才是修复入口）。
func TestRemoteApplyBrokenConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`not json`), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := newRemoteTestServer(t, path, remoteDetectorFromFixture(t, "status_running.json", remoteProbeOKClient(t), nil), nil, nil)
	c := login(t, srv)
	code, out := postJSON(t, c, srv.baseURLForTest()+"/api/remote/apply", map[string]any{})
	if out["ok"] == true {
		t.Fatalf("配置损坏时 apply 应拒绝，实际 %d %v", code, out)
	}
}

// ---- POST /api/remote/revert --------------------------------------------

// revert：一键切回局域网地址；previous_base_url 清空且落盘省略（omitempty）。
func TestRemoteRevert(t *testing.T) {
	cfgPath := writeRemoteTestConfig(t, "https://game-pc.example.com:9443", "https://192.168.1.10:9443")
	var saved []*agent.Config
	srv := newRemoteTestServer(t, cfgPath, remoteDetectorFromFixture(t, "status_running.json", nil, nil), &saved, nil)
	c := login(t, srv)
	code, out := postJSON(t, c, srv.baseURLForTest()+"/api/remote/revert", map[string]any{})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("revert 应成功，实际 %d %v", code, out)
	}
	if got, _ := out["base_url"].(string); got != "https://192.168.1.10:9443" {
		t.Errorf("revert 响应 base_url = %q", got)
	}
	cfg, err := agent.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.BaseURL != "https://192.168.1.10:9443" || cfg.Server.PreviousBaseURL != "" {
		t.Fatalf("revert 后 base_url/previous_base_url 不对: %q / %q", cfg.Server.BaseURL, cfg.Server.PreviousBaseURL)
	}
	raw, _ := os.ReadFile(cfgPath)
	if strings.Contains(string(raw), "previous_base_url") {
		t.Errorf("切回后落盘不应再出现 previous_base_url 字段: %s", raw)
	}
	if len(saved) != 1 {
		t.Errorf("OnConfigSaved 应 1 次（重载同步循环），实际 %d", len(saved))
	}
}

// 从未切换过远程地址时 revert 给人话拒绝。
func TestRemoteRevertNoPrevious(t *testing.T) {
	cfgPath := writeRemoteTestConfig(t, "https://192.168.1.10:9443", "")
	var saved []*agent.Config
	srv := newRemoteTestServer(t, cfgPath, remoteDetectorFromFixture(t, "status_stopped.json", nil, nil), &saved, nil)
	c := login(t, srv)
	code, out := postJSON(t, c, srv.baseURLForTest()+"/api/remote/revert", map[string]any{})
	if out["ok"] == true {
		t.Fatalf("无 previous 时 revert 应拒绝，实际 %d %v", code, out)
	}
	if len(saved) != 0 {
		t.Errorf("不应触发 OnConfigSaved")
	}
}

// ---- 二维码 -------------------------------------------------------------

// 二维码内容与页面展示地址逐字符一致：已切远程时编码当前 base_url，
// 未切但就绪时编码检测结果给出的远程地址。
func TestRemoteQRContentMatchesShownURL(t *testing.T) {
	// 场景 1：apply 之后 —— 二维码 = 当前 base_url = status 展示的 remote_base_url。
	cfgPath := writeRemoteTestConfig(t, "https://192.168.1.10:9443", "")
	var qrContent string
	srv := newRemoteTestServer(t, cfgPath, remoteDetectorFromFixture(t, "status_running.json", remoteProbeOKClient(t), nil), nil, &qrContent)
	c := login(t, srv)
	if _, out := postJSON(t, c, srv.baseURLForTest()+"/api/remote/apply", map[string]any{}); out["ok"] != true {
		t.Fatalf("apply 失败: %v", out)
	}
	code, body := getRawBody(t, c, srv.baseURLForTest()+"/api/remote/qr")
	if code != http.StatusOK {
		t.Fatalf("QR 应 200，实际 %d %s", code, body)
	}
	if !bytes.HasPrefix(body, []byte("\x89PNG")) {
		t.Errorf("QR 响应应是 PNG，实际前缀 %x", body[:4])
	}
	if qrContent != "https://game-pc.example.com:9443" {
		t.Errorf("二维码内容 = %q，应与展示地址逐字符一致", qrContent)
	}
	// status 展示的 base_url 与二维码内容一致。
	_, out := getJSON(t, c, srv.baseURLForTest()+"/api/remote/status")
	if got, _ := out["base_url"].(string); got != qrContent {
		t.Errorf("status base_url = %q，二维码内容 = %q，应逐字符一致", got, qrContent)
	}

	// 场景 2：未 apply 但就绪 —— 二维码 = 检测给出的远程地址。
	cfgPath2 := writeRemoteTestConfig(t, "https://192.168.1.10:9443", "")
	var qrContent2 string
	srv2 := newRemoteTestServer(t, cfgPath2, remoteDetectorFromFixture(t, "status_running.json", remoteProbeOKClient(t), nil), nil, &qrContent2)
	c2 := login(t, srv2)
	code2, body2 := getRawBody(t, c2, srv2.baseURLForTest()+"/api/remote/qr")
	if code2 != http.StatusOK {
		t.Fatalf("就绪未 apply 时 QR 应 200，实际 %d %s", code2, body2)
	}
	if qrContent2 != "https://game-pc.example.com:9443" {
		t.Errorf("二维码内容 = %q", qrContent2)
	}
	_, out2 := getJSON(t, c2, srv2.baseURLForTest()+"/api/remote/status")
	if got, _ := out2["remote_base_url"].(string); got != qrContent2 {
		t.Errorf("status remote_base_url = %q，二维码内容 = %q，应逐字符一致", got, qrContent2)
	}
}

// 无可用远程地址（未就绪且未切换）时 QR 拒绝，不给空图。
func TestRemoteQRNotAvailable(t *testing.T) {
	cfgPath := writeRemoteTestConfig(t, "https://192.168.1.10:9443", "")
	var qrContent string
	srv := newRemoteTestServer(t, cfgPath, remoteDetectorFromFixture(t, "status_needslogin.json", nil, nil), nil, &qrContent)
	c := login(t, srv)
	code, body := getRawBody(t, c, srv.baseURLForTest()+"/api/remote/qr")
	if code == http.StatusOK {
		t.Fatalf("未就绪且未切换时 QR 应拒绝，实际 200 %s", body)
	}
	if qrContent != "" {
		t.Errorf("不应生成二维码，实际编码了 %q", qrContent)
	}
}

// 默认二维码生成器（skip2/go-qrcode）输出真 PNG。
func TestRemoteQRDefaultGenerator(t *testing.T) {
	cfgPath := writeRemoteTestConfig(t, "https://game-pc.example.com:9443", "https://192.168.1.10:9443")
	srv := newRemoteTestServer(t, cfgPath, remoteDetectorFromFixture(t, "status_stopped.json", nil, nil), nil, nil)
	c := login(t, srv)
	code, body := getRawBody(t, c, srv.baseURLForTest()+"/api/remote/qr")
	if code != http.StatusOK {
		t.Fatalf("QR 应 200，实际 %d %s", code, body)
	}
	if !bytes.HasPrefix(body, []byte("\x89PNG\r\n\x1a\n")) {
		t.Fatalf("默认生成器应输出真 PNG（IHDR 魔数），实际前缀 %x", body[:8])
	}
	if ct := http.DetectContentType(body); ct != "image/png" {
		t.Errorf("Content-Type 探测 = %q，期望 image/png", ct)
	}
}

// ---- /remote 页面 --------------------------------------------------------

// /remote 返回内嵌 HTML（含四态文案关键词与远程地址输入提示），沿用单文件风格。
func TestRemotePageHTML(t *testing.T) {
	cfgPath := writeRemoteTestConfig(t, "https://192.168.1.10:9443", "")
	srv := newRemoteTestServer(t, cfgPath, remoteDetectorFromFixture(t, "status_stopped.json", nil, nil), nil, nil)
	c := login(t, srv)
	resp, err := c.Get(srv.baseURLForTest() + "/remote")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("Content-Type = %q", ct)
	}
	body, _ := io.ReadAll(resp.Body)
	text := string(body)
	for _, kw := range []string{"远程访问", "Tailscale", "切回局域网地址", "二维码", "配对码"} {
		if !strings.Contains(text, kw) {
			t.Errorf("页面应包含关键词 %q", kw)
		}
	}
	// 用户可见文案不出现卡内明令的内部名（base_url 等配置字段在 JSON 接口里沿用，
	// 不进页面文案；JS 取值不算用户可见文案）。
	for _, banned := range []string{"device_command", "payload", "restore_request"} {
		if strings.Contains(text, banned) {
			t.Errorf("页面不应出现内部名 %q", banned)
		}
	}
}
