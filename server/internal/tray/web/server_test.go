package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"archivesync/server/internal/agent"
	"archivesync/server/internal/discover"
)

// newTestWebServer 起一个本地设置页；cfgPath 指向临时目录里的 config.json。
func newTestWebServer(t *testing.T, cfgPath string, scan func() ([]discover.Candidate, error), saved *[]*agent.Config, mu *sync.Mutex) *Server {
	t.Helper()
	srv := New(Options{
		ConfigPath: cfgPath,
		Scan:       scan,
		Platform:   "darwin",
	})
	if saved != nil {
		srv.opts.OnConfigSaved = func(cfg *agent.Config) {
			if mu != nil {
				mu.Lock()
				defer mu.Unlock()
			}
			*saved = append(*saved, cfg)
		}
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv
}

// login 用 SettingsURL 的入口 token 兑换会话，返回带 cookie 的客户端。
func login(t *testing.T, srv *Server) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	resp, err := client.Get(srv.SettingsURL())
	if err != nil {
		t.Fatalf("入口兑换失败: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("入口兑换应 200，got %d: %s", resp.StatusCode, body)
	}
	return client
}

func postJSON(t *testing.T, client *http.Client, url string, body any) (int, map[string]any) {
	t.Helper()
	raw, _ := json.Marshal(body)
	resp, err := client.Post(url, "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return resp.StatusCode, out
}

func getJSON(t *testing.T, client *http.Client, url string) (int, map[string]any) {
	t.Helper()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(data, &out)
	return resp.StatusCode, out
}

// newFullUpstream 一个替身同时扮演：healthz 探活、配对换令牌、folder PUT。
// folderCalls 收集每次 PUT 的 URL 路径。
func newFullUpstream(t *testing.T, goodCode string, folderCalls *[]string, mu *sync.Mutex) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","version":"0.1.0"}`))
	})
	mux.HandleFunc("POST /api/v1/pairing/verify", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Code   string `json:"code"`
			Device string `json:"device_name"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &req)
		if req.Code != goodCode {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_pairing_code","message":"配对码无效或已被使用"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"plain-token-1","device":{"id":"dev-1","display_name":"测试机"}}`))
	})
	mux.HandleFunc("/api/v1/folders/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		*folderCalls = append(*folderCalls, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/folders/")
		fmt.Fprintf(w, `{"folder":{"id":%q,"logical_path":"/GameSaves/Game","name":"Game","sync_mode":"sync"},"created":true}`, id)
	})
	return httptest.NewServer(mux)
}

// TestEntryTokenOneTime 覆盖卡内第 1 条：URL 带一次性 token，仅本机可访问。
func TestEntryTokenOneTime(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	srv := newTestWebServer(t, cfgPath, func() ([]discover.Candidate, error) { return nil, nil }, nil, nil)

	url := srv.SettingsURL()
	resp1, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("带 token 首次访问应 200，got %d", resp1.StatusCode)
	}

	// 同一个 URL 第二次访问：token 已被兑换，必须拒绝。
	resp2, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusForbidden {
		t.Fatalf("token 第二次使用应 403，got %d", resp2.StatusCode)
	}

	// 无 token 直接访问：拒绝。
	resp3, err := http.Get(srv.baseURLForTest())
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusForbidden {
		t.Fatalf("无 token 访问应 403，got %d", resp3.StatusCode)
	}

	// 重新生成入口（托盘再次点「打开设置」）：新 token 可用。
	resp4, err := http.Get(srv.SettingsURL())
	if err != nil {
		t.Fatal(err)
	}
	resp4.Body.Close()
	if resp4.StatusCode != http.StatusOK {
		t.Fatalf("新 token 应 200，got %d", resp4.StatusCode)
	}
}

// TestRefreshWithConsumedTokenKeepsSession 覆盖浏览器刷新场景：首次 ?token=
// 兑换出会话后，浏览器刷新仍会带着已被消费的入口 token 重发原 URL。此时只要
// 会话 cookie 仍有效就应放行（「之后靠 cookie 继续访问」），而不是 403。
func TestRefreshWithConsumedTokenKeepsSession(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	srv := newTestWebServer(t, cfgPath, func() ([]discover.Candidate, error) { return nil, nil }, nil, nil)

	// 先捕获入口 URL（SettingsURL 每次调用都会作废上一个 token，不能经 login 辅助）。
	entry := srv.SettingsURL()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Jar: jar}
	resp1, err := client.Get(entry)
	if err != nil {
		t.Fatal(err)
	}
	resp1.Body.Close()
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("首次带 token 访问应 200，got %d", resp1.StatusCode)
	}

	// 浏览器刷新：同一 URL（含已消费的 token）+ 有效会话 cookie → 应 200。
	resp2, err := client.Get(entry)
	if err != nil {
		t.Fatal(err)
	}
	defer resp2.Body.Close()
	if resp2.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp2.Body)
		t.Fatalf("刷新（旧 token + 有效会话）应 200，got %d: %s", resp2.StatusCode, body)
	}

	// 对照：无会话的第三方拿旧 token 刷新，仍必须拒绝。
	resp3, err := http.Get(entry)
	if err != nil {
		t.Fatal(err)
	}
	resp3.Body.Close()
	if resp3.StatusCode != http.StatusForbidden {
		t.Fatalf("旧 token 无会话应 403，got %d", resp3.StatusCode)
	}
}

// TestGuardBlocksNonLoopback 非本机来源（伪造 RemoteAddr）一律拒绝。
func TestGuardBlocksNonLoopback(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	srv := New(Options{ConfigPath: cfgPath})
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	req := httptest.NewRequest(http.MethodGet, srv.baseURLForTest()+"/api/state", nil)
	req.RemoteAddr = "203.0.113.9:4444" // TEST-NET-3：非本机
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("非本机访问应 403，got %d", rec.Code)
	}
}

// TestConnectWrongCodeNoDiskWrite 覆盖验收「配对码错误 → 明确文案，配置不落盘」。
func TestConnectWrongCodeNoDiskWrite(t *testing.T) {
	var mu sync.Mutex
	up := newFullUpstream(t, "12345678", &[]string{}, &mu)
	defer up.Close()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	srv := newTestWebServer(t, cfgPath, func() ([]discover.Candidate, error) {
		return []discover.Candidate{cand("Game", makeSaveDir(t, "game"))}, nil
	}, nil, nil)
	client := login(t, srv)

	// 错误配对码：明确文案 + 不落盘。
	code, out := postJSON(t, client, srv.baseURLForTest()+"/api/connect", map[string]string{
		"base_url": up.URL, "code": "00000000",
	})
	if code != http.StatusOK || out["ok"] != false {
		t.Fatalf("错误码应返回 ok=false，got %d %v", code, out)
	}
	if msg, _ := out["message"].(string); !strings.Contains(msg, "配对码") {
		t.Fatalf("message 应含「配对码」，got %q", msg)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatal("配对码错误不应写配置")
	}

	// 正确配对码：第 1 步通过，但仍不落盘（第 3 步提交才写）。
	code, out = postJSON(t, client, srv.baseURLForTest()+"/api/connect", map[string]string{
		"base_url": up.URL, "code": "12345678",
	})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("正确码应 ok=true，got %d %v", code, out)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatal("第 1 步成功不应立即写配置")
	}
}

// TestWizardSubmitEndToEnd 三步走通：connect → scan → submit，
// 配置落盘、folder PUT 幂等复用、OnConfigSaved 回调、GUI 读回状态。
func TestWizardSubmitEndToEnd(t *testing.T) {
	var mu sync.Mutex
	var folderCalls []string
	up := newFullUpstream(t, "12345678", &folderCalls, &mu)
	defer up.Close()

	dir := makeSaveDir(t, "game")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	var saved []*agent.Config
	var savedMu sync.Mutex
	scanCalled := false
	srv := newTestWebServer(t, cfgPath, func() ([]discover.Candidate, error) {
		scanCalled = true
		return []discover.Candidate{cand("Game", dir)}, nil
	}, &saved, &savedMu)
	client := login(t, srv)
	base := srv.baseURLForTest()

	// 第 1 步：连接与配对。
	code, out := postJSON(t, client, base+"/api/connect", map[string]string{
		"base_url": up.URL, "code": "12345678",
	})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("connect 失败: %d %v", code, out)
	}

	// 第 2 步：扫描候选。
	code, out = postJSON(t, client, base+"/api/scan", map[string]any{})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("scan 失败: %d %v", code, out)
	}
	if !scanCalled {
		t.Fatal("scan 回调未被调用")
	}
	cands, _ := out["candidates"].([]any)
	if len(cands) != 1 {
		t.Fatalf("候选数 = %d，要 1", len(cands))
	}

	// 第 3 步提交。
	code, out = postJSON(t, client, base+"/api/submit", map[string]any{
		"candidates":  []any{cands[0]},
		"manual_dirs": []string{},
		"pause_names": []string{"extra.exe"},
		"autostart":   true,
	})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("submit 失败: %d %v", code, out)
	}

	// 配置落盘且内容正确。
	got, err := agent.LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got.Server.BaseURL != up.URL || got.Server.Token != "plain-token-1" {
		t.Fatalf("服务端信息不符: %+v", got.Server)
	}
	if len(got.Targets) != 1 || got.Targets[0].RemoteLogicalPath != "/GameSaves/Game" {
		t.Fatalf("targets 不符: %+v", got.Targets)
	}
	if !got.Tray.Autostart {
		t.Fatal("autostart 未写入")
	}
	mu.Lock()
	if len(folderCalls) != 1 || !strings.HasPrefix(folderCalls[0], "/api/v1/folders/") {
		t.Fatalf("folder PUT 未发生或参数错误: %v", folderCalls)
	}
	mu.Unlock()

	// OnConfigSaved 回调触发（托盘据此重载同步循环）。
	savedMu.Lock()
	n := len(saved)
	savedMu.Unlock()
	if n != 1 {
		t.Fatalf("OnConfigSaved 触发 %d 次，要 1", n)
	}

	// GUI 读回（config → GUI 方向）。
	code, out = getJSON(t, client, base+"/api/state")
	if code != http.StatusOK || out["config_ok"] != true {
		t.Fatalf("state 应 config_ok=true，got %d %v", code, out)
	}
	targets, _ := out["targets"].([]any)
	if len(targets) != 1 {
		t.Fatalf("state targets = %d，要 1", len(targets))
	}
}

// TestSubmitSecondRunReusesFolderID 幂等：重复向导提交复用同 ID，
// 服务端不会出现第二个目录。
func TestSubmitSecondRunReusesFolderID(t *testing.T) {
	var mu sync.Mutex
	var folderCalls []string
	up := newFullUpstream(t, "12345678", &folderCalls, &mu)
	defer up.Close()

	dir := makeSaveDir(t, "game")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	srv := newTestWebServer(t, cfgPath, func() ([]discover.Candidate, error) {
		return []discover.Candidate{cand("Game", dir)}, nil
	}, nil, nil)
	client := login(t, srv)
	base := srv.baseURLForTest()

	for i := 0; i < 2; i++ {
		if _, out := postJSON(t, client, base+"/api/connect", map[string]string{
			"base_url": up.URL, "code": "12345678",
		}); out["ok"] != true {
			t.Fatalf("第 %d 次 connect 失败: %v", i+1, out)
		}
		code, out := postJSON(t, client, base+"/api/submit", map[string]any{
			"candidates": []any{cand("Game", dir)},
		})
		if code != http.StatusOK || out["ok"] != true {
			t.Fatalf("第 %d 次 submit 失败: %d %v", i+1, code, out)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(folderCalls) != 2 {
		t.Fatalf("应恰有 2 次 PUT，got %d: %v", len(folderCalls), folderCalls)
	}
	if folderCalls[0] != folderCalls[1] {
		t.Fatalf("同一路径两次 PUT 的 ID 应相同: %q vs %q", folderCalls[0], folderCalls[1])
	}
	got, err := agent.LoadConfig(cfgPath)
	if err != nil || len(got.Targets) != 1 {
		t.Fatalf("配置应只有 1 个目标: err=%v n=%d", err, len(got.Targets))
	}
}

// TestStateBrokenConfig 覆盖「配置损坏时给出修复入口」的数据面。
func TestStateBrokenConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte("{坏掉的配置"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := newTestWebServer(t, cfgPath, nil, nil, nil)
	client := login(t, srv)
	code, out := getJSON(t, client, srv.baseURLForTest()+"/api/state")
	if code != http.StatusOK {
		t.Fatalf("state 应 200，got %d", code)
	}
	if out["config_ok"] != false {
		t.Fatalf("损坏配置应 config_ok=false，got %v", out)
	}
	if msg, _ := out["config_error"].(string); msg == "" {
		t.Fatal("config_error 不应为空")
	}
}

// TestScanFailureIsGraceful 扫描失败不炸页面。
func TestScanFailureIsGraceful(t *testing.T) {
	srv := newTestWebServer(t, filepath.Join(t.TempDir(), "config.json"),
		func() ([]discover.Candidate, error) { return nil, fmt.Errorf("扫描超时") }, nil, nil)
	client := login(t, srv)
	code, out := postJSON(t, client, srv.baseURLForTest()+"/api/scan", map[string]any{})
	if code != http.StatusOK || out["ok"] != false {
		t.Fatalf("扫描失败应 ok=false，got %d %v", code, out)
	}
	if msg, _ := out["message"].(string); msg == "" {
		t.Fatal("应给出失败原因")
	}
}

// TestSubmitRequiresConnect 未完成第 1 步不允许提交。
func TestSubmitRequiresConnect(t *testing.T) {
	dir := makeSaveDir(t, "game")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	srv := newTestWebServer(t, cfgPath, nil, nil, nil)
	client := login(t, srv)
	code, out := postJSON(t, client, srv.baseURLForTest()+"/api/submit", map[string]any{
		"candidates": []any{cand("Game", dir)},
	})
	if code != http.StatusOK || out["ok"] != false {
		t.Fatalf("未连接提交应 ok=false，got %d %v", code, out)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatal("未连接提交不应写配置")
	}
}
