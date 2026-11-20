package api_test

// 本文件从 HTTP 层验证任务 #13 的配对端点限流契约：
//   - verify 每 IP 每 60 秒 10 次、request 每 IP 每 60 秒 5 次，超限 429 + too_many_requests
//   - 正常配对闭环（1 次 request + 1 次 verify）在默认阈值下完全不受影响
//   - 方法不对的请求拿 405，不占用配额
//   - 不同来源 IP 各自独立计数
//
// 全部用默认阈值（不调用 WithPairingRateLimit），因为要验的正是「生产默认值」。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"archivesync/server/internal/api"
	"archivesync/server/internal/auth"
	"archivesync/server/internal/device"
	"archivesync/server/internal/metadata"
)

// rateLimitServer 起一套真实依赖，但直接拿 handler 发请求。
//
// 用 handler 而不是 httptest.Server，是因为要自定义 RemoteAddr（模拟不同来源 IP）；
// 走真实 TCP 时来源永远是 127.0.0.1，测不出「按 IP 分别计数」。
type rateLimitServer struct {
	handler http.Handler
}

// newRateLimitServer 用默认限流阈值构造 API。
func newRateLimitServer(t *testing.T) *rateLimitServer {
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
	return &rateLimitServer{handler: api.NewWithServices(db, t.TempDir(), "test", authSvc, devSvc).Handler()}
}

// post 从指定来源 IP 发一个 POST 请求，返回状态码、解析体与原始响应。
func (rs *rateLimitServer) post(t *testing.T, ip, path string, body any) (int, map[string]any, http.Header, string) {
	t.Helper()

	var reader io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化请求体失败: %v", err)
		}
		reader = bytes.NewReader(buf)
	}
	req := httptest.NewRequest(http.MethodPost, path, reader)
	req.RemoteAddr = ip + ":54321"
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	rec := httptest.NewRecorder()
	rs.handler.ServeHTTP(rec, req)

	resp := rec.Result()
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读响应体失败: %v", err)
	}
	var parsed map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return resp.StatusCode, parsed, resp.Header, string(raw)
}

// TestPairingVerifyRateLimited 验证默认阈值下第 11 次 verify 被 429 挡住，
// 且响应带 too_many_requests 与可用的 Retry-After。
func TestPairingVerifyRateLimited(t *testing.T) {
	rs := newRateLimitServer(t)
	ip := "203.0.113.7"

	// 前 10 次放行。配对码是随便填的 8 位数字，所以每次都是 401 invalid_pairing_code
	// ——这里断言的是「没被限流」，不是「校验成功」。
	for i := 1; i <= 10; i++ {
		code, _, _, raw := rs.post(t, ip, "/api/v1/pairing/verify", map[string]string{
			"code": "12345678", "device_name": "iPad", "platform": "iOS",
		})
		if code == http.StatusTooManyRequests {
			t.Fatalf("第 %d 次 verify 就被限流了（阈值应为 10），响应 %s", i, raw)
		}
	}

	code, body, header, raw := rs.post(t, ip, "/api/v1/pairing/verify", map[string]string{
		"code": "12345678", "device_name": "iPad", "platform": "iOS",
	})
	if code != http.StatusTooManyRequests {
		t.Fatalf("第 11 次 verify 状态码 = %d，期望 429，响应 %s", code, raw)
	}
	if c, _ := body["error"].(string); c != "too_many_requests" {
		t.Errorf("超限错误码 = %q，期望 too_many_requests", c)
	}
	if msg, _ := body["message"].(string); msg == "" {
		t.Error("超限响应缺少 message 字段")
	}
	retry := header.Get("Retry-After")
	if retry == "" {
		t.Fatal("429 响应缺少 Retry-After 头，客户端无法知道该等多久")
	}
	if n, err := strconv.Atoi(retry); err != nil || n < 1 || n > 60 {
		t.Errorf("Retry-After = %q，期望 1..60 之间的整数秒", retry)
	}
	assertNoInternals(t, raw)
}

// TestPairingRequestRateLimited 验证默认阈值下第 6 次 request 被 429 挡住。
func TestPairingRequestRateLimited(t *testing.T) {
	rs := newRateLimitServer(t)
	ip := "203.0.113.8"

	for i := 1; i <= 5; i++ {
		code, _, _, raw := rs.post(t, ip, "/api/v1/pairing/request", nil)
		if code != http.StatusOK {
			t.Fatalf("第 %d 次 request 状态码 = %d，期望 200，响应 %s", i, code, raw)
		}
	}

	code, body, header, raw := rs.post(t, ip, "/api/v1/pairing/request", nil)
	if code != http.StatusTooManyRequests {
		t.Fatalf("第 6 次 request 状态码 = %d，期望 429，响应 %s", code, raw)
	}
	if c, _ := body["error"].(string); c != "too_many_requests" {
		t.Errorf("超限错误码 = %q，期望 too_many_requests", c)
	}
	if header.Get("Retry-After") == "" {
		t.Error("429 响应缺少 Retry-After 头")
	}
}

// TestNormalPairingUnaffectedByRateLimit 是「限流不误伤正常配对」的回归测试。
//
// 正常配对只花 1 次 request + 1 次 verify，离 5 / 10 的阈值还很远；
// 这条用例用默认阈值完整走一遍配对并拿到令牌，证明限流没有把正常路径挡掉。
func TestNormalPairingUnaffectedByRateLimit(t *testing.T) {
	rs := newRateLimitServer(t)
	ip := "203.0.113.9"

	code, body, _, raw := rs.post(t, ip, "/api/v1/pairing/request", nil)
	if code != http.StatusOK {
		t.Fatalf("正常配对的第一步 request 状态码 = %d，期望 200，响应 %s", code, raw)
	}
	plainCode, _ := body["code"].(string)
	if plainCode == "" {
		t.Fatalf("配对响应没有 code 字段: %s", raw)
	}

	code, body, _, raw = rs.post(t, ip, "/api/v1/pairing/verify", map[string]string{
		"code": plainCode, "device_name": "iPhone SE", "platform": "iOS 15.8.2",
	})
	if code != http.StatusOK {
		t.Fatalf("正常配对的 verify 状态码 = %d，期望 200（限流不应误伤正常配对），响应 %s", code, raw)
	}
	if tok, _ := body["token"].(string); tok == "" {
		t.Fatalf("配对响应没有 token 字段: %s", raw)
	}
}

// TestRateLimitIsPerIP 验证限流按来源 IP 分别计数：
// 一个 IP 打满配额，另一个 IP 仍能正常配对。
func TestRateLimitIsPerIP(t *testing.T) {
	rs := newRateLimitServer(t)
	badIP := "198.51.100.10"
	goodIP := "198.51.100.11"

	for i := 0; i <= 5; i++ {
		rs.post(t, badIP, "/api/v1/pairing/request", nil)
	}
	if code, _, _, _ := rs.post(t, badIP, "/api/v1/pairing/request", nil); code != http.StatusTooManyRequests {
		t.Fatalf("已打满的 IP 状态码 = %d，期望 429", code)
	}

	if code, _, _, raw := rs.post(t, goodIP, "/api/v1/pairing/request", nil); code != http.StatusOK {
		t.Fatalf("另一个 IP 状态码 = %d，期望 200（限流必须按 IP 独立计数），响应 %s", code, raw)
	}
}

// TestRateLimitedRequestStillChecksMethod 验证方法检查发生在限流之前：
// 配额打满后，GET 仍应拿到 405 与 Allow 头，而不是 429。
//
// 顺序反了会让客户端看到一个「等一分钟再试」的假信号，
// 而它真正的问题是方法用错了，等多久都不会成功。
func TestRateLimitedRequestStillChecksMethod(t *testing.T) {
	rs := newRateLimitServer(t)
	ip := "198.51.100.12"

	for i := 0; i <= 5; i++ {
		rs.post(t, ip, "/api/v1/pairing/request", nil)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/v1/pairing/request", nil)
	req.RemoteAddr = ip + ":54321"
	rec := httptest.NewRecorder()
	rs.handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET 状态码 = %d，期望 405（方法检查应排在限流之前）", rec.Code)
	}
	if allow := rec.Header().Get("Allow"); allow != http.MethodPost {
		t.Errorf("Allow = %q，期望 POST", allow)
	}
}
