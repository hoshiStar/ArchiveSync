package web

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newPairingUpstream 造一个最小 ArchiveSync 服务端替身：
// /healthz 探活 + /api/v1/pairing/verify 换令牌。
func newPairingUpstream(t *testing.T, goodCode string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok","version":"0.1.0"}`))
	})
	mux.HandleFunc("POST /api/v1/pairing/verify", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Code        string `json:"code"`
			Device      string `json:"device_name"`
			Platform    string `json:"platform"`
			Fingerprint string `json:"device_fingerprint"`
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_request","message":"请求体不合法"}`))
			return
		}
		t.Logf("verify 请求: code=%s device=%s platform=%s fp=%q", req.Code, req.Device, req.Platform, req.Fingerprint)
		if req.Code != goodCode {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_pairing_code","message":"配对码无效或已被使用"}`))
			return
		}
		if req.Device == "" || req.Platform == "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_request","message":"设备名称与平台不能为空"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"token":"plain-token-1","token_type":"Bearer","device":{"id":"dev-1","display_name":"测试机","platform":"darwin"}}`))
	})
	return httptest.NewServer(mux)
}

// TestPrecheckTable 覆盖卡内第 2 条：healthz 预检 + 配对，失败给具体原因。
func TestPrecheckTable(t *testing.T) {
	up := newPairingUpstream(t, "12345678")
	defer up.Close()

	// 造一个「已关闭的端口」当不可达目标。
	dead, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := dead.Addr().String()
	_ = dead.Close()

	// 造一个「证书不被信任」的目标：客户端不信任 httptest 的自签证书。
	tlsUp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))
	defer tlsUp.Close()
	untrustedClient := &http.Client{Timeout: 5 * time.Second} // 不带 tlsUp 的信任配置

	cases := []struct {
		name       string
		baseURL    string
		code       string
		client     *http.Client
		wantKind   PrecheckErrorKind
		wantMsgSub string
		wantToken  string
		wantDevice string
	}{
		{
			name:       "配对成功",
			baseURL:    up.URL,
			code:       "12345678",
			wantToken:  "plain-token-1",
			wantDevice: "dev-1",
		},
		{
			name:       "配对码错误",
			baseURL:    up.URL,
			code:       "00000000",
			wantKind:   PrecheckAuth,
			wantMsgSub: "配对码无效",
		},
		{
			name:       "服务不可达",
			baseURL:    "http://" + addr,
			code:       "12345678",
			wantKind:   PrecheckUnreachable,
			wantMsgSub: "不可达",
		},
		{
			name:       "证书未信任",
			baseURL:    tlsUp.URL,
			code:       "12345678",
			client:     untrustedClient,
			wantKind:   PrecheckCert,
			wantMsgSub: "证书",
		},
		{
			name:       "healthz 不是 ArchiveSync",
			baseURL:    plainServerURL(t, `{"status":"nope"}`),
			code:       "12345678",
			wantKind:   PrecheckUnreachable,
			wantMsgSub: "ArchiveSync",
		},
		{
			name:       "healthz 返回 500",
			baseURL:    plainServerURLStatus(t, http.StatusInternalServerError),
			code:       "12345678",
			wantKind:   PrecheckUnreachable,
			wantMsgSub: "不可达",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := tc.client
			if client == nil {
				client = up.Client()
			}
			res, err := Precheck(t.Context(), client, tc.baseURL, tc.code, "测试机", "darwin", "")
			if tc.wantKind == "" {
				if err != nil {
					t.Fatalf("期望成功，got err=%v", err)
				}
				if res.Token != tc.wantToken || res.DeviceID != tc.wantDevice {
					t.Fatalf("结果不符: %+v", res)
				}
				if res.BaseURL == "" {
					t.Fatal("BaseURL 应回传")
				}
				return
			}
			var pe *PrecheckError
			if !errors.As(err, &pe) {
				t.Fatalf("期望 PrecheckError，got %T: %v", err, err)
			}
			if pe.Kind != tc.wantKind {
				t.Fatalf("kind = %q want %q（msg=%s）", pe.Kind, tc.wantKind, pe.Message)
			}
			if !strings.Contains(pe.Message, tc.wantMsgSub) {
				t.Fatalf("message %q 应包含 %q", pe.Message, tc.wantMsgSub)
			}
		})
	}
}

// TestNormalizeBaseURL 用户粘贴地址的规范化。
func TestNormalizeBaseURL(t *testing.T) {
	cases := []struct {
		in    string
		want  string
		wperr bool
	}{
		{" https://sync.example.com/ ", "https://sync.example.com", false},
		{"sync.example.com:8443", "https://sync.example.com:8443", false},
		{"http://127.0.0.1:8080", "http://127.0.0.1:8080", false},
		{"", "", true},
		{"ftp://x", "", true},
		{"https://", "", true},
	}
	for _, tc := range cases {
		got, err := NormalizeBaseURL(tc.in)
		if tc.wperr {
			if err == nil {
				t.Fatalf("%q 应报错，got %q", tc.in, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Fatalf("NormalizeBaseURL(%q) = %q, %v；want %q", tc.in, got, err, tc.want)
		}
	}
}

// plainServerURL 返回一个 healthz 恒定输出 body 的替身地址。
func plainServerURL(t *testing.T, body string) string {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(up.Close)
	return up.URL
}

func plainServerURLStatus(t *testing.T, status int) string {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}))
	t.Cleanup(up.Close)
	return up.URL
}

// TestPrecheckSendsDeviceFields 配对请求要带设备名与平台。
func TestPrecheckSendsDeviceFields(t *testing.T) {
	up := newPairingUpstream(t, "87654321")
	defer up.Close()
	res, err := Precheck(context.Background(), up.Client(), up.URL, "87654321", "我的电脑", "windows", "fp-1")
	if err != nil {
		t.Fatalf("Precheck: %v", err)
	}
	if res.Token == "" {
		t.Fatal("token 为空")
	}
}
