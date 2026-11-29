package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// TestSyncFileSessionEndMarking 覆盖 P2-A5：游戏退出后的补传轮（sessionEnd=true）
// 的上传会话请求体带 checkpoint_kind=session_end；普通轮次（false）不带该字段。
// 只打到 client 层请求体——会话→版本行的落库口径由 metadata 包测试锁定。
func TestSyncFileSessionEndMarking(t *testing.T) {
	var mu sync.Mutex
	var createBodies []map[string]any
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/objects", func(w http.ResponseWriter, r *http.Request) {
		writeJSONRaw(w, `{"objects":[]}`)
	})
	mux.HandleFunc("/api/v1/uploads", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"method_not_allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		createBodies = append(createBodies, body)
		mu.Unlock()
		writeJSONRaw(w, fmt.Sprintf(`{"upload_id":"up%d","object_id":"obj_s1","chunk_size":8388608,"byte_offset":0,"total_size":0,"created":true}`, len(createBodies)))
	})
	mux.HandleFunc("/api/v1/uploads/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/uploads/"), "/")
		id := parts[0]
		if len(parts) == 1 && r.Method == http.MethodPut {
			writeJSONRaw(w, fmt.Sprintf(`{"upload_id":%q,"byte_offset":64,"total_size":64,"chunk_size":8388608}`, id))
			return
		}
		if len(parts) == 2 && parts[1] == "complete" && r.Method == http.MethodPost {
			writeJSONRaw(w, `{"object":{"id":"obj_s1","folder_id":"f1","logical_path":"/GameSaves/demo/slot.sav","name":"slot.sav","current_version_id":"ver_se1","size":64,"content_hash":"abc"},"version":{"id":"ver_se1","size":64,"content_hash":"abc","device_id":"dev_t","created_at":"2026-11-29T15:00:00Z","is_current":true},"created":true}`)
			return
		}
		http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
	})
	ts := httptest.NewServer(mux)
	defer ts.Close()

	dir := t.TempDir()
	st, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	s := NewSyncer(&Config{}, NewClient(ts.URL, "tok"), st, log.New(&buf, "", 0))

	target := Target{ID: "t1", RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/demo/slot.sav", Mode: ModeMirrorDir}
	path := filepath.Join(dir, "slot.sav")
	if err := os.WriteFile(path, []byte("slot: session end content v1"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 普通轮：请求体不带 checkpoint_kind。
	out := s.SyncFile(context.Background(), target, "slot.sav", path, false)
	if out.Err != nil || out.Action != "uploaded" {
		t.Fatalf("普通轮 outcome = %+v，期望 uploaded", out)
	}
	mu.Lock()
	last := createBodies[len(createBodies)-1]
	mu.Unlock()
	if _, ok := last["checkpoint_kind"]; ok {
		t.Fatalf("普通轮不应携带 checkpoint_kind，got %v", last["checkpoint_kind"])
	}

	// 补传轮（sessionEnd=true）：请求体带 checkpoint_kind=session_end。
	if err := os.WriteFile(path, []byte("slot: session end content v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	out = s.SyncFile(context.Background(), target, "slot.sav", path, true)
	if out.Err != nil || out.Action != "uploaded" {
		t.Fatalf("补传轮 outcome = %+v，期望 uploaded", out)
	}
	mu.Lock()
	last = createBodies[len(createBodies)-1]
	mu.Unlock()
	if got, _ := last["checkpoint_kind"].(string); got != checkpointKindSessionEnd {
		t.Fatalf("补传轮 checkpoint_kind = %q，期望 session_end", got)
	}
}

// TestCheckGameExitsMarksSessionEnd 覆盖 P2-A5 的标记接线：上一轮游戏在跑、
// 本轮退出 → checkGameExits 命中并把目标放进 sessionEndDue；游戏仍在跑不标记。
func TestCheckGameExitsMarksSessionEnd(t *testing.T) {
	dir := t.TempDir()
	st, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	s := NewSyncer(&Config{}, NewClient("http://127.0.0.1:1", "tok"), st, log.New(&buf, "", 0))
	s.gameRunning["t1"] = []string{"fakegame.exe"}
	s.gameProcessCheck = func(names []string) bool { return false } // 游戏已退出
	if !s.checkGameExits() {
		t.Fatalf("游戏退出应命中 checkGameExits")
	}
	if !s.sessionEndDue["t1"] {
		t.Fatalf("退出后的目标应进入 sessionEndDue")
	}
	s.gameRunning["t2"] = []string{"fakegame2.exe"}
	s.gameProcessCheck = func(names []string) bool { return true } // 游戏仍在跑
	if s.checkGameExits() {
		t.Fatalf("游戏未退出不应命中")
	}
	if s.sessionEndDue["t2"] {
		t.Fatalf("游戏仍在跑不应进入 sessionEndDue")
	}
}
