package metadata

// 遥测 store 测试（P2-A1）：白名单整批拒绝、summary 窗口、清理幂等。
// 聚合口径在 api 层测试也覆盖一层；这里锁 store 语义。

import (
	"context"
	"strings"
	"testing"
	"time"
)

func telemetryTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.EnsureUser(context.Background(), DefaultUserID, "遥测用户"); err != nil {
		t.Fatalf("建用户失败: %v", err)
	}
	return db
}

func TestAppendTelemetryEventsWhitelist(t *testing.T) {
	db := telemetryTestDB(t)
	ctx := context.Background()

	n, err := db.AppendTelemetryEvents(ctx, DefaultUserID, "dev_x", []TelemetryEventIn{
		{Name: "app_launch", Fields: map[string]any{"paired": true}},
	}, time.Now())
	if err != nil || n != 1 {
		t.Fatalf("白名单事件入库 = (%d, %v)，期望 (1, nil)", n, err)
	}

	var raw string
	if err := db.QueryRow(`SELECT fields_json FROM telemetry_events WHERE name='app_launch'`).Scan(&raw); err != nil {
		t.Fatalf("读事件失败: %v", err)
	}
	if !strings.Contains(raw, `"paired"`) {
		t.Fatalf("fields_json = %q，缺 paired", raw)
	}
}

func TestAppendTelemetryEventsRejectsUnknownName(t *testing.T) {
	db := telemetryTestDB(t)
	ctx := context.Background()

	n, err := db.AppendTelemetryEvents(ctx, DefaultUserID, "dev_x", []TelemetryEventIn{
		{Name: "app_launch"},
		{Name: "totally_fake_event"},
	}, time.Now())
	if n != 0 || err == nil {
		t.Fatalf("越名应整批拒绝 = (%d, %v)，期望 (0, err)", n, err)
	}
	var rejected *TelemetryAppendError
	if !asTelemetryAppendReject(err, &rejected) || rejected.Index != 1 {
		t.Fatalf("错误应标明第 2 条被拒: %v", err)
	}
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM telemetry_events`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("越名整批拒绝后行数 = %d，期望 0", count)
	}
}

func asTelemetryAppendReject(err error, target **TelemetryAppendError) bool {
	if e, ok := err.(*TelemetryAppendError); ok {
		*target = e
		return true
	}
	return false
}

func TestDeleteTelemetryBeforeIdempotent(t *testing.T) {
	db := telemetryTestDB(t)
	ctx := context.Background()

	old := time.Now().AddDate(0, 0, -200)
	fresh := time.Now()
	if _, err := db.AppendTelemetryEvents(ctx, DefaultUserID, "dev_x",
		[]TelemetryEventIn{{Name: "app_launch"}}, old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.AppendTelemetryEvents(ctx, DefaultUserID, "dev_x",
		[]TelemetryEventIn{{Name: "app_launch"}}, fresh); err != nil {
		t.Fatal(err)
	}

	cutoff := time.Now().AddDate(0, 0, -90)
	n, err := db.DeleteTelemetryBefore(ctx, cutoff)
	if err != nil || n != 1 {
		t.Fatalf("清理 = (%d, %v)，期望 (1, nil)", n, err)
	}
	if n2, err := db.DeleteTelemetryBefore(ctx, cutoff); err != nil || n2 != 0 {
		t.Fatalf("幂等第二遍 = (%d, %v)，期望 (0, nil)", n2, err)
	}
	if rows, err := db.telemetryRowsCount(ctx); err != nil || rows != 1 {
		t.Fatalf("剩余行数 = (%d, %v)，期望 (1, nil)", rows, err)
	}
}
