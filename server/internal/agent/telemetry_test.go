package agent

// 遥测上报器测试（P2-A1）：默认关 = 零网络行为；开启 = backup_result 按
// 真实执行的轮次上报。上报是异步尽力而为，测试用同步通道收事件断言。

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func telemetryTestSyncer(t *testing.T, enabled bool, hits *atomic.Int32, bodies chan<- map[string]any) *Syncer {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/folders/", func(w http.ResponseWriter, r *http.Request) {
		writeJSONRaw(w, `{"folder":{"id":"f1","logical_path":"/GameSaves/demo","name":"demo","sync_mode":"sync"},"created":true}`)
	})
	mux.HandleFunc("/api/v1/telemetry/events", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if bodies != nil {
			bodies <- body
		}
		hits.Add(1)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"accepted":1}`))
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	dir := t.TempDir()
	st, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	st.DeviceID = "dev_tele"
	rec := st.Target("t1")
	rec.FolderReady = true

	cfg := &Config{}
	cfg.Telemetry.Enabled = enabled
	var buf bytes.Buffer
	s := NewSyncer(cfg, NewClient(ts.URL, "tok"), st, log.New(&buf, "", 0))
	// 注入进程探针为「无游戏」，让轮次真实执行到底。
	s.gameProcessCheck = func(names []string) bool { return false }
	return s
}



// TestTelemetryDisabledByDefault 覆盖默认关：配置不开启时 tick 不产生任何上报。
func TestTelemetryDisabledByDefault(t *testing.T) {
	var hits atomic.Int32
	s := telemetryTestSyncer(t, false, &hits, nil)
	scanners := map[string]*Scanner{}
	target := Target{ID: "t1", RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/demo", Mode: ModeMirrorDir}
	s.cfg.Targets = []Target{target}
	scanners[target.ID] = NewScanner(target, 0)
	s.tick(context.Background(), scanners, time.Now())
	time.Sleep(100 * time.Millisecond) // 异步上报若有会落地
	if hits.Load() != 0 {
		t.Fatalf("默认关时上报次数 = %d，期望 0", hits.Load())
	}
}

// TestTelemetryEnabledPostsBackupResult 覆盖开启后的 backup_result 上报。
func TestTelemetryEnabledPostsBackupResult(t *testing.T) {
	var hits atomic.Int32
	bodies := make(chan map[string]any, 8)
	s := telemetryTestSyncer(t, true, &hits, bodies)
	scanners := map[string]*Scanner{}
	dir := t.TempDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	target := Target{ID: "t1", LocalPath: dir, RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/demo", Mode: ModeMirrorDir}
	s.cfg.Targets = []Target{target}
	scanners[target.ID] = NewScanner(target, 0)
	s.tick(context.Background(), scanners, time.Now())

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && hits.Load() == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if hits.Load() == 0 {
		t.Fatalf("开启后未收到上报")
	}
	select {
	case body := <-bodies:
		events := body["events"].([]any)
		if len(events) != 1 {
			t.Fatalf("事件数 = %d，期望 1", len(events))
		}
		ev := events[0].(map[string]any)
		if ev["name"] != "backup_result" {
			t.Fatalf("事件名 = %v，期望 backup_result", ev["name"])
		}
		fields := ev["fields"].(map[string]any)
		if ok, okExists := fields["ok"].(bool); !okExists || !ok {
			t.Fatalf("fields 缺 ok=true: %v", fields)
		}
	default:
		t.Fatalf("收到计数 %d 但通道为空", hits.Load())
	}
}
