package api_test

// 本文件从 HTTP 层验证任务 #3 的端点契约：
// 配对 → 换令牌 → 带令牌访问受保护端点 → 撤销设备 → 旧令牌立刻 401。
// 用真实 SQLite + 真实 auth/device 服务，只有 HTTP 传输走 httptest，
// 因为要断言的正是「真实链路跑通」。

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"archivesync/server/internal/api"
	"archivesync/server/internal/auth"
	"archivesync/server/internal/device"
	"archivesync/server/internal/metadata"
)

// testServer 组装一套真实依赖的 API。
type testServer struct {
	handler http.Handler
	db      *metadata.DB
	srv     *httptest.Server
}

// newTestServer 起一个真实的 HTTP 测试服务，测试结束自动关闭。
func newTestServer(t *testing.T) *testServer {
	t.Helper()

	db, err := metadata.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("打开元数据库失败: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if err := db.EnsureUser(context.Background(), metadata.DefaultUserID, "测试用户"); err != nil {
		t.Fatalf("建用户失败: %v", err)
	}

	authSvc := auth.NewService(db, metadata.DefaultUserID, auth.Options{})
	devSvc := device.NewService(db)
	h := api.NewWithServices(db, t.TempDir(), "test", authSvc, devSvc).Handler()

	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	return &testServer{handler: h, db: db, srv: ts}
}

// doJSON 发一个 JSON 请求，返回状态码与解析后的响应体。
func (ts *testServer) doJSON(t *testing.T, method, path string, body any, bearer string) (int, map[string]any, string) {
	t.Helper()

	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化请求体失败: %v", err)
		}
		reader = bytes.NewReader(raw)
	}

	req, err := http.NewRequest(method, ts.srv.URL+path, reader)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}

	resp, err := ts.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("发请求失败: %v", err)
	}
	defer resp.Body.Close()

	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		t.Fatalf("读响应体失败: %v", err)
	}
	raw := buf.String()

	var parsed map[string]any
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			t.Fatalf("响应体不是合法 JSON（状态码 %d）: %q", resp.StatusCode, raw)
		}
	}
	return resp.StatusCode, parsed, raw
}

// pairDevice 走完配对流程，返回令牌明文与设备 ID。
func (ts *testServer) pairDevice(t *testing.T, name, platform string) (token, deviceID string) {
	t.Helper()
	return ts.pairDeviceWithFingerprint(t, name, platform, "")
}

// pairDeviceWithFingerprint 带上稳定指纹配对（B3），返回令牌与设备 ID。
func (ts *testServer) pairDeviceWithFingerprint(t *testing.T, name, platform, fingerprint string) (token, deviceID string) {
	t.Helper()

	code, body, _ := ts.doJSON(t, http.MethodPost, "/api/v1/pairing/request", nil, "")
	if code != http.StatusOK {
		t.Fatalf("签发配对码状态码 = %d，期望 200", code)
	}
	plainCode, _ := body["code"].(string)
	if plainCode == "" {
		t.Fatalf("配对码响应里没有 code 字段: %v", body)
	}

	reqBody := map[string]string{
		"code":        plainCode,
		"device_name": name,
		"platform":    platform,
	}
	if fingerprint != "" {
		reqBody["device_fingerprint"] = fingerprint
	}

	code, body, _ = ts.doJSON(t, http.MethodPost, "/api/v1/pairing/verify", reqBody, "")
	if code != http.StatusOK {
		t.Fatalf("核销配对码状态码 = %d，期望 200，响应 %v", code, body)
	}
	tok, _ := body["token"].(string)
	if tok == "" {
		t.Fatalf("核销响应里没有 token: %v", body)
	}
	dev, ok := body["device"].(map[string]any)
	if !ok {
		t.Fatalf("核销响应里没有 device 对象: %v", body)
	}
	id, _ := dev["id"].(string)
	if id == "" {
		t.Fatalf("device 对象里没有 id: %v", dev)
	}
	return tok, id
}

// TestPairingFlowEndToEnd 是本任务 QA checklist 第 3 条的主用例：
// request → verify → 带令牌访问受保护端点，全部拿到预期状态码。
func TestPairingFlowEndToEnd(t *testing.T) {
	ts := newTestServer(t)

	code, body, _ := ts.doJSON(t, http.MethodPost, "/api/v1/pairing/request", nil, "")
	if code != http.StatusOK {
		t.Fatalf("签发配对码状态码 = %d，期望 200", code)
	}
	plainCode, _ := body["code"].(string)
	if len(plainCode) != auth.PairingCodeDigits {
		t.Fatalf("配对码 %q 长度 = %d，期望 %d", plainCode, len(plainCode), auth.PairingCodeDigits)
	}
	if _, ok := body["expires_at"]; !ok {
		t.Errorf("响应缺少 expires_at 字段: %v", body)
	}

	code, body, _ = ts.doJSON(t, http.MethodPost, "/api/v1/pairing/verify", map[string]string{
		"code":        plainCode,
		"device_name": "iPad Air 2",
		"platform":    "iPadOS 15.8.2",
	}, "")
	if code != http.StatusOK {
		t.Fatalf("核销状态码 = %d，期望 200，响应 %v", code, body)
	}
	token, _ := body["token"].(string)
	if token == "" {
		t.Fatalf("核销响应没有 token: %v", body)
	}
	if typ, _ := body["token_type"].(string); typ != "Bearer" {
		t.Errorf("token_type = %q，期望 Bearer", typ)
	}

	// 带令牌访问受保护端点：必须是 200，且能列出刚配对的设备。
	code, body, _ = ts.doJSON(t, http.MethodGet, "/api/v1/devices", nil, token)
	if code != http.StatusOK {
		t.Fatalf("带令牌访问 /api/v1/devices 状态码 = %d，期望 200，响应 %v", code, body)
	}
	devices, ok := body["devices"].([]any)
	if !ok {
		t.Fatalf("响应里没有 devices 数组: %v", body)
	}
	if len(devices) != 1 {
		t.Fatalf("设备数 = %d，期望 1", len(devices))
	}
	first, _ := devices[0].(map[string]any)
	if name, _ := first["display_name"].(string); name != "iPad Air 2" {
		t.Errorf("设备名 = %q，期望 iPad Air 2", name)
	}
	if revoked, _ := first["revoked"].(bool); revoked {
		t.Error("刚配对的设备被标记为已撤销")
	}
}

// TestDeviceListRevokedVisibility 验证默认列表隐藏已撤销设备；
// ?include_revoked=true 才归档列出（B1）。撤销会连带吊销令牌，所以用 A 令牌撤 B 设备。
func TestDeviceListRevokedVisibility(t *testing.T) {
	ts := newTestServer(t)
	tokenA, idA := ts.pairDevice(t, "iPhone 14", "iOS")
	_, idB := ts.pairDevice(t, "旧笔记本", "windows")

	if code, _, _ := ts.doJSON(t, http.MethodDelete, "/api/v1/devices/"+idB, nil, tokenA); code != http.StatusOK {
		t.Fatalf("撤销设备 B 状态码 = %d，期望 200", code)
	}

	code, body, _ := ts.doJSON(t, http.MethodGet, "/api/v1/devices", nil, tokenA)
	if code != http.StatusOK {
		t.Fatalf("默认列表状态码 = %d，期望 200", code)
	}
	if devices, _ := body["devices"].([]any); len(devices) != 1 {
		t.Errorf("默认列表应只保留未撤销设备，实际 %d 台", len(devices))
	}

	code, body, _ = ts.doJSON(t, http.MethodGet, "/api/v1/devices?include_revoked=true", nil, tokenA)
	if code != http.StatusOK {
		t.Fatalf("归档列表状态码 = %d，期望 200", code)
	}
	devices, _ := body["devices"].([]any)
	if len(devices) != 2 {
		t.Fatalf("归档列表设备数 = %d，期望 2", len(devices))
	}
	for _, dev := range devices {
		first, _ := dev.(map[string]any)
		if id, _ := first["id"].(string); id == idB {
			if revoked, _ := first["revoked"].(bool); !revoked {
				t.Error("归档列表里的设备 B 没标记为已撤销")
			}
		} else if id != idA {
			t.Errorf("归档列表出现未知设备 id = %q", id)
		}
	}
}

// TestFingerprintReuseOverHTTP 验证 B3：同指纹重新配对复用同一设备行，
// 旧令牌随复用吊销，新令牌可用，活跃列表不新增条目。
func TestFingerprintReuseOverHTTP(t *testing.T) {
	ts := newTestServer(t)
	const fp = "fp-http-reuse"

	tokenA, idA := ts.pairDeviceWithFingerprint(t, "iPhone 14", "iOS", fp)
	tokenB, idB := ts.pairDeviceWithFingerprint(t, "iPhone 14", "iOS", fp)

	if idA != idB {
		t.Fatalf("同指纹设备 ID = %q / %q，期望相同", idA, idB)
	}

	// 复用后旧令牌立即 401。
	if code, _, _ := ts.doJSON(t, http.MethodGet, "/api/v1/devices", nil, tokenA); code != http.StatusUnauthorized {
		t.Errorf("复用后旧令牌状态码 = %d，期望 401", code)
	}
	// 新令牌正常访问。
	code, body, _ := ts.doJSON(t, http.MethodGet, "/api/v1/devices", nil, tokenB)
	if code != http.StatusOK {
		t.Fatalf("复用后新令牌状态码 = %d，期望 200，响应 %v", code, body)
	}
	if devices, _ := body["devices"].([]any); len(devices) != 1 {
		t.Errorf("复用后活跃设备数 = %d，期望 1", len(devices))
	}
}

// TestProtectedEndpointsRequireToken 验证除两个 pairing 端点外，
// 未认证访问一律 401 —— 这是 QC 第 5 条「认证中间件真的生效」的证据。
func TestProtectedEndpointsRequireToken(t *testing.T) {
	ts := newTestServer(t)

	cases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/devices"},
		{http.MethodDelete, "/api/v1/devices/dev_whatever"},
	}
	for _, c := range cases {
		code, body, raw := ts.doJSON(t, c.method, c.path, nil, "")
		if code != http.StatusUnauthorized {
			t.Errorf("%s %s 无令牌状态码 = %d，期望 401", c.method, c.path, code)
		}
		// 错误体必须是 JSON 且带稳定错误码，客户端才能分支。
		if code, _ := body["error"].(string); code != "unauthorized" {
			t.Errorf("%s %s 错误码 = %q，期望 unauthorized（原始响应 %q）", c.method, c.path, code, raw)
		}
	}

	// 畸形 Authorization 头也必须拒。
	for _, h := range []string{"", "Bearer", "Bearer ", "Basic abc", "Token abc", "bearer"} {
		req, err := http.NewRequest(http.MethodGet, ts.srv.URL+"/api/v1/devices", nil)
		if err != nil {
			t.Fatalf("构造请求失败: %v", err)
		}
		if h != "" {
			req.Header.Set("Authorization", h)
		}
		resp, err := ts.srv.Client().Do(req)
		if err != nil {
			t.Fatalf("发请求失败: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("Authorization: %q 状态码 = %d，期望 401", h, resp.StatusCode)
		}
	}

	// 伪造的令牌同样 401。
	if code, _, _ := ts.doJSON(t, http.MethodGet, "/api/v1/devices", nil, "伪造的令牌"); code != http.StatusUnauthorized {
		t.Errorf("伪造令牌状态码 = %d，期望 401", code)
	}
}

// TestRevokedDeviceTokenRejectedImmediately 是本卡最关键的一条端到端断言：
// 用 A 设备的令牌去撤销 A 自己，随后同一个令牌必须立刻 401。
func TestRevokedDeviceTokenRejectedImmediately(t *testing.T) {
	ts := newTestServer(t)
	token, deviceID := ts.pairDevice(t, "要丢失的 iPhone", "iOS")

	// 撤销前可用。
	if code, _, _ := ts.doJSON(t, http.MethodGet, "/api/v1/devices", nil, token); code != http.StatusOK {
		t.Fatalf("撤销前访问状态码 = %d，期望 200", code)
	}

	code, body, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/devices/"+deviceID, nil, token)
	if code != http.StatusOK {
		t.Fatalf("撤销状态码 = %d，期望 200，响应 %v", code, raw)
	}
	if revoked, _ := body["revoked"].(bool); !revoked {
		t.Errorf("撤销响应 revoked 字段 = %v，期望 true", body["revoked"])
	}

	// 撤销后同一个令牌必须立刻失效——不是等 TTL 到期。
	if code, _, _ := ts.doJSON(t, http.MethodGet, "/api/v1/devices", nil, token); code != http.StatusUnauthorized {
		t.Fatalf("撤销后旧令牌访问状态码 = %d，期望 401", code)
	}
}

// TestRevokeIsIdempotentOverHTTP 验证重复撤销返回 200 + already_revoked，
// 客户端重试不会被当成错误。
func TestRevokeIsIdempotentOverHTTP(t *testing.T) {
	ts := newTestServer(t)
	tokenA, devA := ts.pairDevice(t, "常驻 iPad", "iPadOS")
	tokenB, _ := ts.pairDevice(t, "临时 iPhone", "iOS")

	// 用 B 的令牌撤销 A 的设备（同一用户，允许）。
	if code, _, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/devices/"+devA, nil, tokenB); code != http.StatusOK {
		t.Fatalf("第一次撤销状态码 = %d，期望 200，响应 %v", code, raw)
	}
	// 第二次撤销：A 已失效，用 B 的令牌再撤一次应当 200 + already_revoked。
	code, body, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/devices/"+devA, nil, tokenB)
	if code != http.StatusOK {
		t.Fatalf("重复撤销状态码 = %d，期望 200（幂等），响应 %v", code, raw)
	}
	if already, _ := body["already_revoked"].(bool); !already {
		t.Errorf("重复撤销响应 already_revoked = %v，期望 true，响应 %v", body["already_revoked"], raw)
	}

	// A 的令牌已失效，B 的仍然可用。
	if code, _, _ := ts.doJSON(t, http.MethodGet, "/api/v1/devices", nil, tokenA); code != http.StatusUnauthorized {
		t.Errorf("被撤销设备 A 的令牌状态码 = %d，期望 401", code)
	}
	if code, _, _ := ts.doJSON(t, http.MethodGet, "/api/v1/devices", nil, tokenB); code != http.StatusOK {
		t.Errorf("未撤销设备 B 的令牌状态码 = %d，期望 200", code)
	}
}

// TestRevokeUnknownDeviceReturns404 验证撤销不存在的设备返回 404，
// 且响应里没有内部错误原文。
func TestRevokeUnknownDeviceReturns404(t *testing.T) {
	ts := newTestServer(t)
	token, _ := ts.pairDevice(t, "iPad Air 2", "iOS")

	code, body, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/devices/dev_does_not_exist", nil, token)
	if code != http.StatusNotFound {
		t.Fatalf("撤销不存在设备状态码 = %d，期望 404，响应 %v", code, raw)
	}
	if c, _ := body["error"].(string); c != "not_found" {
		t.Errorf("错误码 = %q，期望 not_found", c)
	}
	assertNoInternals(t, raw)
}

// TestPairingReuseRejected 验证同一个配对码第二次核销失败，且 HTTP 层返回 401。
func TestPairingReuseRejected(t *testing.T) {
	ts := newTestServer(t)

	_, body, _ := ts.doJSON(t, http.MethodPost, "/api/v1/pairing/request", nil, "")
	plainCode, _ := body["code"].(string)

	if code, _, raw := ts.doJSON(t, http.MethodPost, "/api/v1/pairing/verify", map[string]string{
		"code": plainCode, "device_name": "第一台", "platform": "iOS",
	}, ""); code != http.StatusOK {
		t.Fatalf("第一次核销状态码 = %d，期望 200，响应 %v", code, raw)
	}

	code, body, raw := ts.doJSON(t, http.MethodPost, "/api/v1/pairing/verify", map[string]string{
		"code": plainCode, "device_name": "第二台", "platform": "iOS",
	}, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("重用配对码状态码 = %d，期望 401，响应 %v", code, raw)
	}
	if c, _ := body["error"].(string); c != "invalid_pairing_code" {
		t.Errorf("重用配对码错误码 = %q，期望 invalid_pairing_code", c)
	}
	assertNoInternals(t, raw)
}

// TestPairingCodeExpiredOverHTTP 验证过期配对码返回 401 与专门的错误码，
// 让客户端能提示「请重新生成配对码」而不是笼统的「验证失败」。
func TestPairingCodeExpiredOverHTTP(t *testing.T) {
	// 这里单独起一套依赖，用极短 TTL 让码立即过期。
	db, err := metadata.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("打开元数据库失败: %v", err)
	}
	defer db.Close()
	if err := db.EnsureUser(context.Background(), metadata.DefaultUserID, "测试用户"); err != nil {
		t.Fatalf("建用户失败: %v", err)
	}

	// 时钟固定在很早的时刻签发，之后服务用真实时间校验，码必然已过期。
	authSvc := auth.NewService(db, metadata.DefaultUserID, auth.Options{
		PairingTTL: time.Nanosecond,
		Now:        func() time.Time { return time.Now().Add(-time.Hour) },
	})
	h := api.NewWithServices(db, t.TempDir(), "test", authSvc, device.NewService(db)).Handler()
	srv := httptest.NewServer(h)
	defer srv.Close()

	// 直接经服务签发一个已过期的码。
	_, plainCode, err := authSvc.RequestPairing(context.Background())
	if err != nil {
		t.Fatalf("签发配对码失败: %v", err)
	}

	raw, err := json.Marshal(map[string]string{
		"code": plainCode, "device_name": "iPad Air 2", "platform": "iOS",
	})
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	resp, err := srv.Client().Post(srv.URL+"/api/v1/pairing/verify", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("发请求失败: %v", err)
	}
	defer resp.Body.Close()

	var buf bytes.Buffer
	if _, err := buf.ReadFrom(resp.Body); err != nil {
		t.Fatalf("读响应失败: %v", err)
	}
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("过期码状态码 = %d，期望 401，响应 %s", resp.StatusCode, buf.String())
	}

	var body map[string]any
	if err := json.Unmarshal(buf.Bytes(), &body); err != nil {
		t.Fatalf("响应不是合法 JSON: %q", buf.String())
	}
	if c, _ := body["error"].(string); c != "pairing_code_expired" {
		t.Errorf("过期码错误码 = %q，期望 pairing_code_expired", c)
	}
	assertNoInternals(t, buf.String())
}

// TestPairingVerifyRejectsBadInput 验证请求体/配对码格式不合法的分支都是 400，
// 而不是 500 —— 客户端传错东西不该看起来像服务端崩了。
func TestPairingVerifyRejectsBadInput(t *testing.T) {
	ts := newTestServer(t)

	cases := []struct {
		name string
		body any
	}{
		{"配对码位数不对", map[string]string{"code": "1234567", "device_name": "iPad", "platform": "iOS"}},
		{"配对码含字母", map[string]string{"code": "1234567a", "device_name": "iPad", "platform": "iOS"}},
		{"设备名为空", map[string]string{"code": "12345678", "device_name": "", "platform": "iOS"}},
		{"平台为空", map[string]string{"code": "12345678", "device_name": "iPad", "platform": ""}},
		{"字段名拼错", map[string]string{"code": "12345678", "device": "iPad", "platform": "iOS"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, _, raw := ts.doJSON(t, http.MethodPost, "/api/v1/pairing/verify", c.body, "")
			if code != http.StatusBadRequest {
				t.Fatalf("状态码 = %d，期望 400，响应 %v", code, raw)
			}
			assertNoInternals(t, raw)
		})
	}

	// 配对码格式对但库里没有：401，不能泄漏「不存在」与「已用过」的区别。
	code, _, raw := ts.doJSON(t, http.MethodPost, "/api/v1/pairing/verify", map[string]string{
		"code": "00000000", "device_name": "iPad", "platform": "iOS",
	}, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("不存在的配对码状态码 = %d，期望 401，响应 %v", code, raw)
	}
	assertNoInternals(t, raw)
}

// TestMethodNotAllowed 验证端点对方法有约束并返回 Allow 头。
func TestMethodNotAllowed(t *testing.T) {
	ts := newTestServer(t)
	token, _ := ts.pairDevice(t, "iPad Air 2", "iOS")

	cases := []struct {
		method    string
		path      string
		bearer    string
		wantAllow string
	}{
		{http.MethodGet, "/api/v1/pairing/request", "", "POST"},
		{http.MethodGet, "/api/v1/pairing/verify", "", "POST"},
		{http.MethodPost, "/api/v1/devices", token, "GET"},
		{http.MethodGet, "/api/v1/devices/dev_x", token, "DELETE"},
	}
	for _, c := range cases {
		req, err := http.NewRequest(c.method, ts.srv.URL+c.path, nil)
		if err != nil {
			t.Fatalf("构造请求失败: %v", err)
		}
		if c.bearer != "" {
			req.Header.Set("Authorization", "Bearer "+c.bearer)
		}
		resp, err := ts.srv.Client().Do(req)
		if err != nil {
			t.Fatalf("发请求失败: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s %s 状态码 = %d，期望 405", c.method, c.path, resp.StatusCode)
		}
		if got := resp.Header.Get("Allow"); !strings.Contains(got, c.wantAllow) {
			t.Errorf("%s %s Allow 头 = %q，期望含 %q", c.method, c.path, got, c.wantAllow)
		}
	}
}

// TestErrorsDoNotLeakInternals 反向断言：所有错误响应都不含
// SQL 片段、文件路径、Go 错误前缀、堆栈特征。
func TestErrorsDoNotLeakInternals(t *testing.T) {
	ts := newTestServer(t)

	responses := []string{}
	collect := func(code int, body map[string]any, raw string) {
		if code >= 400 {
			responses = append(responses, raw)
		}
	}

	// 未认证、伪造令牌、不存在的设备、非法请求体各来一发。
	c, b, r := ts.doJSON(t, http.MethodGet, "/api/v1/devices", nil, "")
	collect(c, b, r)
	c, b, r = ts.doJSON(t, http.MethodGet, "/api/v1/devices", nil, "假token")
	collect(c, b, r)
	c, b, r = ts.doJSON(t, http.MethodPost, "/api/v1/pairing/verify", map[string]string{"code": "abc"}, "")
	collect(c, b, r)

	token, _ := ts.pairDevice(t, "iPad Air 2", "iOS")
	c, b, r = ts.doJSON(t, http.MethodDelete, "/api/v1/devices/dev_nope", nil, token)
	collect(c, b, r)

	if len(responses) < 4 {
		t.Fatalf("只收到 %d 条错误响应，用例没跑全", len(responses))
	}

	forbidden := []string{
		"sql:", "SQL", "sqlite", "SELECT", "INSERT", "UPDATE devices",
		"archivesync/server", ".go:", "goroutine", "panic",
		"credentials", "secret_hash", "devices.revoked_at",
		"C:\\", "/home/", "metadata:",
	}
	for _, raw := range responses {
		for _, f := range forbidden {
			if strings.Contains(raw, f) {
				t.Errorf("错误响应泄漏内部信息 %q: %s", f, raw)
			}
		}
	}
}

// assertNoInternals 检查单条响应文本不含内部实现细节。
func assertNoInternals(t *testing.T, raw string) {
	t.Helper()
	for _, f := range []string{"sql:", "sqlite", "archivesync/server", ".go:", "goroutine", "metadata:", "auth:"} {
		if strings.Contains(raw, f) {
			t.Errorf("响应泄漏内部信息 %q: %s", f, raw)
		}
	}
}
