package agent

// P0-2.3 Agent 目标类型与保留配置的接线测试：
//
//  1. EnsureFolder 首次 PUT /folders 带 version_retention 与 conflict_policy
//     （存档默认 handoff、文档默认 keep_both）；
//  2. state.json 记录上次下发的策略，策略没变不打 PUT，变了只更新 folder 行
//     （0 次上传，文件记录原样保留）；
//  3. 上传提交响应带 retention_capped=true 时不重试、不报错，只写一条可读日志。
//
// 服务端行为用 httptest 桩实现，只覆盖本卡用到的端点。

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

// captureServer 记录请求（方法、路径、JSON 体），complete 端点的
// retention_capped 可配置。
type captureServer struct {
	mu        sync.Mutex
	requests  []capturedRequest
	completes int
	capped    bool
	srv       *httptest.Server
}

type capturedRequest struct {
	Method string
	Path   string
	Body   map[string]any
}

func newCaptureServer(t *testing.T, capped bool) *captureServer {
	t.Helper()
	cs := &captureServer{capped: capped}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/folders/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.Error(w, `{"error":"method_not_allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		cs.record(r.Method, r.URL.Path, body)
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/folders/")
		writeJSONRaw(w, fmt.Sprintf(`{"folder":{"id":%q,"logical_path":%q,"name":%q,"sync_mode":"sync","version_retention":%q,"conflict_policy":%q},"created":true}`,
			id, body["logical_path"], body["name"], body["version_retention"], body["conflict_policy"]))
	})
	mux.HandleFunc("/api/v1/uploads", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"method_not_allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		cs.record(r.Method, r.URL.Path, body)
		writeJSONRaw(w, `{"upload_id":"up1","object_id":"obj_1","chunk_size":8388608,"byte_offset":0,"total_size":0}`)
	})
	mux.HandleFunc("/api/v1/uploads/up1", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut {
			http.Error(w, `{"error":"method_not_allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		cs.record(r.Method, r.URL.Path, nil)
		writeJSONRaw(w, `{}`)
	})
	mux.HandleFunc("/api/v1/uploads/up1/complete", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"method_not_allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		cs.record(r.Method, r.URL.Path, nil)
		cs.mu.Lock()
		cs.completes++
		capped := cs.capped
		cs.mu.Unlock()
		writeJSONRaw(w, fmt.Sprintf(`{"object":{"id":"obj_1","folder_id":"f1","logical_path":"/GameSaves/ER/ER0000.sl2","name":"ER0000.sl2","current_version_id":"ver_2","size":6,"content_hash":"abc"},"version":{"id":"ver_2","size":6,"content_hash":"abc","created_at":"2026-11-28T00:00:00Z","is_current":true},"retention_capped":%t}`, capped))
	})
	cs.srv = httptest.NewServer(mux)
	t.Cleanup(cs.srv.Close)
	return cs
}

func (cs *captureServer) record(method, path string, body map[string]any) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	cs.requests = append(cs.requests, capturedRequest{Method: method, Path: path, Body: body})
}

func (cs *captureServer) count(method, prefix string) int {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	n := 0
	for _, r := range cs.requests {
		if r.Method == method && strings.HasPrefix(r.Path, prefix) {
			n++
		}
	}
	return n
}

func (cs *captureServer) lastPut() capturedRequest {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	for i := len(cs.requests) - 1; i >= 0; i-- {
		if cs.requests[i].Method == http.MethodPut && strings.HasPrefix(cs.requests[i].Path, "/api/v1/folders/") {
			return cs.requests[i]
		}
	}
	return capturedRequest{}
}

func writeJSONRaw(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
}

// newTestSyncer 把 Syncer 接到桩服务上，日志进 buf。
func newTestSyncer(t *testing.T, cs *captureServer, st *State, buf *bytes.Buffer) *Syncer {
	t.Helper()
	client := NewClient(cs.srv.URL, "tok")
	if st == nil {
		var err error
		st, err = LoadState(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
	}
	return NewSyncer(&Config{}, client, st, log.New(buf, "", 0))
}

func TestEnsureFolderSendsPolicyFields(t *testing.T) {
	cases := []struct {
		name          string
		target        Target
		wantPath      string
		wantRetention string
		wantConflict  string
	}{
		{
			name:     "存档目标默认 tiered/handoff",
			target:   Target{ID: "er", RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/ER", Mode: ModeSingleFile},
			wantPath: "/api/v1/folders/f1", wantRetention: RetentionTiered, wantConflict: PolicyHandoff,
		},
		{
			name:     "文档目标默认 count/keep_both",
			target:   Target{ID: "docs", RemoteFolderID: "f2", RemoteLogicalPath: "/Docs/notes", Mode: ModeMirrorDir, Kind: KindDoc},
			wantPath: "/api/v1/folders/f2", wantRetention: RetentionCount, wantConflict: PolicyKeepBoth,
		},
		{
			name:     "显式配置覆盖推导",
			target:   Target{ID: "er2", RemoteFolderID: "f3", RemoteLogicalPath: "/GameSaves/ER2", Mode: ModeMirrorDir, Retention: RetentionCount, ConflictPolicy: PolicyLWW},
			wantPath: "/api/v1/folders/f3", wantRetention: RetentionCount, wantConflict: PolicyLWW,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cs := newCaptureServer(t, false)
			var buf bytes.Buffer
			s := newTestSyncer(t, cs, nil, &buf)

			if err := s.EnsureFolder(context.Background(), c.target); err != nil {
				t.Fatalf("EnsureFolder 失败: %v", err)
			}
			if got := cs.count(http.MethodPut, "/api/v1/folders/"); got != 1 {
				t.Fatalf("PUT /folders 应恰好 1 次，实际 %d", got)
			}
			put := cs.lastPut()
			if put.Path != c.wantPath {
				t.Errorf("PUT 路径 = %s，期望 %s", put.Path, c.wantPath)
			}
			if got := put.Body["version_retention"]; got != c.wantRetention {
				t.Errorf("version_retention = %v，期望 %s", got, c.wantRetention)
			}
			if got := put.Body["conflict_policy"]; got != c.wantConflict {
				t.Errorf("conflict_policy = %v，期望 %s", got, c.wantConflict)
			}
			if got := put.Body["sync_mode"]; got != "sync" {
				t.Errorf("sync_mode = %v，期望 sync", got)
			}

			// state.json 记录上次下发的策略，且真的落了盘。
			st, err := LoadState(filepath.Dir(s.state.path))
			if err != nil {
				t.Fatal(err)
			}
			rec := st.Target(c.target.ID)
			if !rec.FolderReady {
				t.Error("FolderReady 应为 true")
			}
			if rec.AppliedRetention != c.wantRetention {
				t.Errorf("state.applied_retention = %q，期望 %q", rec.AppliedRetention, c.wantRetention)
			}
			if rec.AppliedConflictPolicy != c.wantConflict {
				t.Errorf("state.applied_conflict_policy = %q，期望 %q", rec.AppliedConflictPolicy, c.wantConflict)
			}
		})
	}
}

func TestEnsureFolderSkipsPUTWhenPolicyUnchanged(t *testing.T) {
	cs := newCaptureServer(t, false)
	var buf bytes.Buffer
	st, err := LoadState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rec := st.Target("er")
	rec.FolderReady = true
	rec.AppliedRetention = RetentionTiered
	rec.AppliedConflictPolicy = PolicyHandoff
	st.PutTarget("er", *rec)

	s := newTestSyncer(t, cs, st, &buf)
	target := Target{ID: "er", RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/ER", Mode: ModeSingleFile}
	if err := s.EnsureFolder(context.Background(), target); err != nil {
		t.Fatalf("EnsureFolder 失败: %v", err)
	}
	if got := cs.count(http.MethodPut, "/api/v1/folders/"); got != 0 {
		t.Fatalf("策略未变不应打 PUT，实际 %d 次", got)
	}
}

func TestEnsureFolderUpdatesFolderOnKindChange(t *testing.T) {
	// 改 kind（save→doc）后下一轮只更新 folder 行：1 次 PUT、0 次上传，
	// 文件记录与版本指针原样保留。
	cs := newCaptureServer(t, false)
	var buf bytes.Buffer
	st, err := LoadState(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rec := st.Target("er")
	rec.FolderReady = true
	rec.AppliedRetention = RetentionTiered
	rec.AppliedConflictPolicy = PolicyHandoff
	rec.Files["ER0000.sl2"] = FileRecord{ObjectID: "obj_9", VersionID: "ver_9", Hash: "deadbeef", Size: 6}
	st.PutTarget("er", *rec)

	s := newTestSyncer(t, cs, st, &buf)
	target := Target{ID: "er", RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/ER", Mode: ModeMirrorDir, Kind: KindDoc}
	if err := s.EnsureFolder(context.Background(), target); err != nil {
		t.Fatalf("EnsureFolder 失败: %v", err)
	}
	if got := cs.count(http.MethodPut, "/api/v1/folders/"); got != 1 {
		t.Fatalf("策略变化应恰好 1 次 PUT，实际 %d", got)
	}
	if got := cs.count(http.MethodPost, "/api/v1/uploads"); got != 0 {
		t.Fatalf("策略变化不应触发上传，实际 %d 次", got)
	}
	put := cs.lastPut()
	if got := put.Body["version_retention"]; got != RetentionCount {
		t.Errorf("更新后的 version_retention = %v，期望 %s", got, RetentionCount)
	}
	if got := put.Body["conflict_policy"]; got != PolicyKeepBoth {
		t.Errorf("更新后的 conflict_policy = %v，期望 %s", got, PolicyKeepBoth)
	}
	after := s.state.Target("er")
	f, ok := after.Files["ER0000.sl2"]
	if !ok || f.ObjectID != "obj_9" || f.VersionID != "ver_9" {
		t.Errorf("文件记录应原样保留，实际 %+v（存在 %t）", f, ok)
	}
	if after.AppliedRetention != RetentionCount || after.AppliedConflictPolicy != PolicyKeepBoth {
		t.Errorf("state 策略应更新为新值，实际 %s/%s", after.AppliedRetention, after.AppliedConflictPolicy)
	}
}

func TestSyncFileRetentionCapped(t *testing.T) {
	// 收到 retention_capped=true：不重试、不报错，只写一条可读日志。
	dir := t.TempDir()
	path := filepath.Join(dir, "ER0000.sl2")
	if err := os.WriteFile(path, []byte("save!!"), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name       string
		capped     bool
		wantPhrase int // 可读日志出现的次数
	}{
		{"触上限只记一次日志", true, 1},
		{"未触上限不写该日志", false, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cs := newCaptureServer(t, c.capped)
			var buf bytes.Buffer
			s := newTestSyncer(t, cs, nil, &buf)
			target := Target{ID: "er", RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/ER/ER0000.sl2", Mode: ModeSingleFile}

			out := s.SyncFile(context.Background(), target, "ER0000.sl2", path, false)
			if out.Err != nil {
				t.Fatalf("retention_capped 不应报错，实际 %v", out.Err)
			}
			if out.Action != "uploaded" {
				t.Fatalf("Action = %s，期望 uploaded", out.Action)
			}
			if got := cs.completes; got != 1 {
				t.Fatalf("complete 应恰好 1 次（不进重试队列），实际 %d", got)
			}
			const phrase = "历史已到 2 GB 上限，已固定版本仍保留"
			if got := strings.Count(buf.String(), phrase); got != c.wantPhrase {
				t.Errorf("可读日志应出现 %d 次，实际 %d（日志全文 %q）", c.wantPhrase, got, buf.String())
			}
			if got := cs.count(http.MethodPost, "/api/v1/uploads"); got != 2 {
				// 1 次开会话 + 1 次 complete；若进了重试队列会更多。
				t.Errorf("uploads 相关 POST 应为 2 次，实际 %d", got)
			}
		})
	}
}

func TestStateAppliedPolicyRoundTrip(t *testing.T) {
	// state.json 里的 applied_* 字段写盘后再读回不丢（老 state.json 无该字段 → 空值 → 视为未下发）。
	dir := t.TempDir()
	st, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	rec := st.Target("er")
	rec.FolderReady = true
	rec.AppliedRetention = RetentionTiered
	rec.AppliedConflictPolicy = PolicyHandoff
	st.PutTarget("er", *rec)
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	again, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := again.Target("er")
	if got.AppliedRetention != RetentionTiered || got.AppliedConflictPolicy != PolicyHandoff {
		t.Fatalf("策略记录应原样读回，实际 %s/%s", got.AppliedRetention, got.AppliedConflictPolicy)
	}
}
