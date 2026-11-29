package api_test

// 遥测端点测试（P2-A1，契约 §4.8）。
//
// 覆盖：批量上报 202、事件名白名单 400、批量上限 400、未认证 401、
// summary 聚合（次数/成败/p50/p95/最近时间）与 days 窗口参数。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"archivesync/server/internal/api"
	"archivesync/server/internal/auth"
	"archivesync/server/internal/device"
	"archivesync/server/internal/metadata"
)

func newTelemetryTestServer(t *testing.T) *testServer {
	t.Helper()

	db, err := metadata.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("打开元数据库失败: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if err := db.EnsureUser(context.Background(), metadata.DefaultUserID, "遥测测试用户"); err != nil {
		t.Fatalf("建用户失败: %v", err)
	}

	authSvc := auth.NewService(db, metadata.DefaultUserID, auth.Options{})
	devSvc := device.NewService(db)
	h := api.NewWithMetadata(db, t.TempDir(), "test", authSvc, devSvc, db).
		WithTelemetry(api.NewTelemetryService(db)).Handler()

	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	return &testServer{handler: h, db: db, srv: ts}
}

func TestTelemetryEventsBatchAccepted(t *testing.T) {
	ts := newTelemetryTestServer(t)
	token, _ := ts.pairDevice(t, "遥测手机", "iOS")

	body := map[string]any{"events": []map[string]any{
		{"name": "backup_result", "platform": "windows", "app_version": "dev",
			"fields": map[string]any{"ok": true, "duration_ms": 120}},
		{"name": "backup_result", "platform": "windows", "app_version": "dev",
			"fields": map[string]any{"ok": false, "duration_ms": 900, "error_code": "disk_full"}},
		{"name": "restore_result", "platform": "windows", "app_version": "dev",
			"fields": map[string]any{"ok": true, "duration_ms": 230}},
	}}
	code, resp, _ := ts.doJSON(t, http.MethodPost, "/api/v1/telemetry/events", body, token)
	if code != http.StatusAccepted {
		t.Fatalf("状态码 = %d，期望 202；body=%v", code, resp)
	}
	if got := resp["accepted"].(float64); got != 3 {
		t.Fatalf("accepted = %v，期望 3", resp["accepted"])
	}

	// summary：backup_result 两行聚合（count=2、success=1、failure=1、p50=120、p95=900）。
	code, sresp, _ := ts.doJSON(t, http.MethodGet, "/api/v1/telemetry/summary?days=30", nil, token)
	if code != http.StatusOK {
		t.Fatalf("summary 状态码 = %d，期望 200", code)
	}
	rows := sresp["summary"].([]any)
	if len(rows) != 2 {
		t.Fatalf("summary 行数 = %d，期望 2（backup_result/restore_result）", len(rows))
	}
	var br map[string]any
	for _, r := range rows {
		m := r.(map[string]any)
		if m["name"] == "backup_result" {
			br = m
		}
	}
	if br == nil {
		t.Fatalf("summary 缺 backup_result 行: %v", sresp)
	}
	if br["count"].(float64) != 2 || br["success"].(float64) != 1 || br["failure"].(float64) != 1 {
		t.Fatalf("backup_result 聚合 = %v，期望 count=2 success=1 failure=1", br)
	}
	if br["p50_ms"].(float64) != 120 || br["p95_ms"].(float64) != 900 {
		t.Fatalf("backup_result 分位 = %v，期望 p50=120 p95=900", br)
	}
	if br["last_seen_at"].(string) == "" {
		t.Fatalf("backup_result 缺 last_seen_at")
	}
}

func TestTelemetryEventsValidation(t *testing.T) {
	ts := newTelemetryTestServer(t)
	token, _ := ts.pairDevice(t, "遥测手机", "iOS")

	// 越名整批拒绝。
	bad := map[string]any{"events": []map[string]any{
		{"name": "not_in_whitelist"}, {"name": "app_launch"},
	}}
	if code, _, _ := ts.doJSON(t, http.MethodPost, "/api/v1/telemetry/events", bad, token); code != http.StatusBadRequest {
		t.Fatalf("越名事件状态码 = %d，期望 400", code)
	}

	// 空批拒绝。
	if code, _, _ := ts.doJSON(t, http.MethodPost, "/api/v1/telemetry/events",
		map[string]any{"events": []map[string]any{}}, token); code != http.StatusBadRequest {
		t.Fatalf("空批状态码 = %d，期望 400", code)
	}

	// 超 100 条拒绝。
	events := []map[string]any{}
	for i := 0; i < 101; i++ {
		events = append(events, map[string]any{"name": "app_launch"})
	}
	if code, _, _ := ts.doJSON(t, http.MethodPost, "/api/v1/telemetry/events",
		map[string]any{"events": events}, token); code != http.StatusBadRequest {
		t.Fatalf("超限批状态码 = %d，期望 400", code)
	}

	// 未认证 401。
	if code, _, _ := ts.doJSON(t, http.MethodPost, "/api/v1/telemetry/events",
		map[string]any{"events": []map[string]any{{"name": "app_launch"}}}, "假token"); code != http.StatusUnauthorized {
		t.Fatalf("未认证状态码 = %d，期望 401", code)
	}

	// summary days 参数越界 400。
	if code, _, _ := ts.doJSON(t, http.MethodGet, "/api/v1/telemetry/summary?days=400", nil, token); code != http.StatusBadRequest {
		t.Fatalf("days=400 状态码 = %d，期望 400", code)
	}

	// 一条都没进库（越名整批拒绝的语义）。
	var count int
	if err := ts.db.QueryRow(`SELECT count(*) FROM telemetry_events`).Scan(&count); err != nil {
		t.Fatalf("count 查询失败: %v", err)
	}
	if count != 0 {
		t.Fatalf("telemetry_events 行数 = %d，期望 0（越名整批拒绝）", count)
	}
}

// TestTelemetrySummaryDaysWindow 覆盖 days 窗口：老事件不进聚合。
func TestTelemetrySummaryDaysWindow(t *testing.T) {
	db, err := metadata.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.EnsureUser(context.Background(), metadata.DefaultUserID, "窗口用户"); err != nil {
		t.Fatal(err)
	}
	// 旧事件（40 天前）+ 新事件（1 天前）。
	old := time.Now().AddDate(0, 0, -40)
	if _, err := db.AppendTelemetryEvents(context.Background(), metadata.DefaultUserID, "dev_x",
		[]metadata.TelemetryEventIn{{Name: "app_launch"}}, old); err != nil {
		t.Fatal(err)
	}
	fresh := time.Now().AddDate(0, 0, -1)
	if _, err := db.AppendTelemetryEvents(context.Background(), metadata.DefaultUserID, "dev_x",
		[]metadata.TelemetryEventIn{{Name: "app_launch"}}, fresh); err != nil {
		t.Fatal(err)
	}
	rows, err := db.TelemetrySummary(context.Background(), metadata.DefaultUserID, time.Now().AddDate(0, 0, -30))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Count != 1 {
		t.Fatalf("30 天窗口聚合 = %+v，期望只含新事件 1 条", rows)
	}
}
