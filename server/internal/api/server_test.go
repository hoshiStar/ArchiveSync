package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// fakeDB 是 DBProbe 的测试替身，用于覆盖「数据库正常」与「数据库不可用」两条分支，
// 避免单测依赖真实 SQLite 文件。
type fakeDB struct {
	pingErr error
	path    string
}

func (f fakeDB) PingContext(ctx context.Context) error { return f.pingErr }
func (f fakeDB) Path() string                          { return f.path }

// TestHealthzReturns200WithJSON 验证 QA 要求的核心断言：
// 真实发一次 GET /healthz，断言状态码 200、Content-Type 是 JSON、响应体能解析且字段符合预期。
func TestHealthzReturns200WithJSON(t *testing.T) {
	srv := New(fakeDB{path: "/tmp/archivesync.db"}, "/tmp/data", "1.2.3")

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 %d", rec.Code, http.StatusOK)
	}

	ct := rec.Header().Get("Content-Type")
	if !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q，期望以 application/json 开头", ct)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q，期望 no-store（健康检查不能被缓存）", got)
	}

	var body HealthStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v（原文 %q）", err, rec.Body.String())
	}
	if body.Status != "ok" {
		t.Errorf("status = %q，期望 ok", body.Status)
	}
	if body.Version != "1.2.3" {
		t.Errorf("version = %q，期望 1.2.3", body.Version)
	}
	if body.DataDir != "/tmp/data" {
		t.Errorf("data_dir = %q，期望 /tmp/data", body.DataDir)
	}
	if body.Database != "ok" {
		t.Errorf("database = %q，期望 ok", body.Database)
	}
	// time 必须是可解析的 RFC3339，防止后续改动把格式换成不可机器读的形式。
	if _, err := time.Parse(time.RFC3339, body.Time); err != nil {
		t.Errorf("time 字段 %q 不是 RFC3339: %v", body.Time, err)
	}
}

// TestHealthzDegradesWhenDBUnavailable 验证数据库 ping 失败时返回 503 且 status 变成 degraded。
// 这条分支是「服务还活着但存不了数据」的唯一外部可观测信号，必须准确。
func TestHealthzDegradesWhenDBUnavailable(t *testing.T) {
	srv := New(fakeDB{pingErr: errors.New("disk I/O error")}, "/tmp/data", "1.2.3")

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("状态码 = %d，期望 %d", rec.Code, http.StatusServiceUnavailable)
	}

	var body HealthStatus
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("响应体不是合法 JSON: %v", err)
	}
	if body.Status != "degraded" {
		t.Errorf("status = %q，期望 degraded", body.Status)
	}
	if body.Database != "unavailable" {
		t.Errorf("database = %q，期望 unavailable", body.Database)
	}
	// 内部错误原文不能出现在响应里，避免泄漏路径等实现细节。
	if strings.Contains(rec.Body.String(), "disk I/O error") {
		t.Errorf("响应体泄漏了内部错误原文: %q", rec.Body.String())
	}
}

// TestHealthzRejectsNonGET 验证只接受 GET/HEAD：POST 返回 405 且带 Allow 头。
func TestHealthzRejectsNonGET(t *testing.T) {
	srv := New(fakeDB{}, "/tmp/data", "1.2.3")

	req := httptest.NewRequest(http.MethodPost, "/healthz", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("状态码 = %d，期望 %d", rec.Code, http.StatusMethodNotAllowed)
	}
	if got := rec.Header().Get("Allow"); !strings.Contains(got, "GET") {
		t.Errorf("Allow = %q，期望包含 GET", got)
	}
}

// TestHealthzAcceptsHead 验证 HEAD 也放行（监控探针常用 HEAD）。
func TestHealthzAcceptsHead(t *testing.T) {
	srv := New(fakeDB{}, "/tmp/data", "1.2.3")

	req := httptest.NewRequest(http.MethodHead, "/healthz", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 %d", rec.Code, http.StatusOK)
	}
}

// TestHealthzToleratesNilDB 验证 db 为 nil 时不 panic。
// 骨架阶段允许先不给库跑起来，但 handler 必须稳。
func TestHealthzToleratesNilDB(t *testing.T) {
	srv := New(nil, "/tmp/data", "1.2.3")

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 %d", rec.Code, http.StatusOK)
	}
}
