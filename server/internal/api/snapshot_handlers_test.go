package api_test

// 本文件从 HTTP 层验证第二副本快照的两个端点（P1-3.2，契约 §4.7）：
//
//	POST /api/v1/server/snapshots   手动触发（202 受理异步执行 / 409 进行中 / 400 未配置）
//	GET  /api/v1/server/snapshots   最近一次运行摘要（200 / 400 未配置 / 从未执行 last_run=null）
//
// 契约字段逐字断言（assertJSONKeys：多一个字段都算违约）；异步触发状态流转用
// 注入的同步执行器（fakeSnapSvc.run + started/release 两个 channel）避免真引擎
// 的时序不确定；「GET 与 runs 记录一致」用真实引擎 + 真实运行记录对账。

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"archivesync/server/internal/api"
	"archivesync/server/internal/auth"
	"archivesync/server/internal/device"
	"archivesync/server/internal/metadata"
	"archivesync/server/internal/snapshot"
	"archivesync/server/internal/storage"
)

// 契约 §4.7 的字段集合（逐字冻结；代码加字段必须先改契约）。
var (
	snapshotsStatusTopKeys = map[string]bool{"dest_dir": true, "in_progress": true, "last_run": true}
	snapshotsRunKeys       = map[string]bool{
		"status": true, "trigger": true, "started_at": true, "finished_at": true,
		"duration_ms": true, "copied_files": true, "verified_files": true, "failed_files": true,
		"object_count": true, "version_count": true, "total_bytes": true, "error": true,
	}
	snapshotsAcceptedKeys = map[string]bool{"accepted": true}
)

// snapAPIServer 是带快照服务装配的测试服务端：真实 SQLite + 真实存储 + 可选真实引擎。
type snapAPIServer struct {
	handler http.Handler
	db      *metadata.DB
	store   *storage.LocalStore
	srv     *httptest.Server
	dataDir string
	destDir string
}

// newSnapAPIServer 起一个装配了快照服务的服务端（与生产 NewWithLifecycle + WithSnapshots
// 同一条装配链）。build 在 db/store/destDir 就绪后构造服务：真实引擎用例在这里
// 拿 db 与 store 构造引擎；传 nil 表示不装配快照服务（路由不注册的形态）。
func newSnapAPIServer(t *testing.T, build func(s *snapAPIServer) api.SnapshotService) *snapAPIServer {
	t.Helper()

	dataDir := t.TempDir()
	destDir := filepath.Join(t.TempDir(), "backup")

	db, err := metadata.Open(context.Background(), dataDir)
	if err != nil {
		t.Fatalf("打开元数据库失败: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.EnsureUser(context.Background(), metadata.DefaultUserID, "测试用户"); err != nil {
		t.Fatalf("建用户失败: %v", err)
	}
	store, err := storage.NewLocal(dataDir)
	if err != nil {
		t.Fatalf("初始化对象存储失败: %v", err)
	}

	ts := &snapAPIServer{db: db, store: store, dataDir: dataDir, destDir: destDir}
	var svc api.SnapshotService
	if build != nil {
		svc = build(ts)
	}

	authSvc := auth.NewService(db, metadata.DefaultUserID, auth.Options{})
	devSvc := device.NewService(db)
	ts.handler = api.NewWithLifecycle(db, dataDir, "test", authSvc, devSvc, db, nil, nil, nil).
		WithSnapshots(svc).Handler()
	ts.srv = httptest.NewServer(ts.handler)
	t.Cleanup(ts.srv.Close)

	return ts
}

// engine 给服务端装上真实快照引擎（destDir 落在独立临时目录）。
func (s *snapAPIServer) engine(t *testing.T) *snapshot.Engine {
	t.Helper()
	eng, err := snapshot.NewEngine(s.db.DB, s.store, snapshot.Options{
		UserID: metadata.DefaultUserID, ServerVersion: "test", DestDir: s.destDir,
	})
	if err != nil {
		t.Fatalf("构造快照引擎失败: %v", err)
	}
	return eng
}

// doJSON 发一个 JSON 请求（与 auth_test 的 testServer.doJSON 同款；body 为 nil 表示空请求体）。
func (s *snapAPIServer) doJSON(t *testing.T, method, path string, body any, bearer string) (int, map[string]any, string) {
	t.Helper()

	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		rawBody, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化请求体失败: %v", err)
		}
		reader = bytes.NewReader(rawBody)
	}
	req, err := http.NewRequest(method, s.srv.URL+path, reader)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := s.srv.Client().Do(req)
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

// token 走一遍配对流程拿会话令牌。
func (s *snapAPIServer) token(t *testing.T) string {
	t.Helper()
	code, body, raw := s.doJSON(t, http.MethodPost, "/api/v1/pairing/request", nil, "")
	if code != http.StatusOK {
		t.Fatalf("配对请求返回 %d，期望 200，体 %s", code, raw)
	}
	plainCode, _ := body["code"].(string)

	code, body, raw = s.doJSON(t, http.MethodPost, "/api/v1/pairing/verify", map[string]any{
		"code": plainCode, "device_name": "iPhone SE", "platform": "iOS 15.8.2",
	}, "")
	if code != http.StatusOK {
		t.Fatalf("配对校验返回 %d，期望 200，体 %s", code, raw)
	}
	tok, _ := body["token"].(string)
	if tok == "" {
		t.Fatalf("配对响应没有 token: %s", raw)
	}
	return tok
}

// seedVersion 直接写一版元数据 + 主存储内容（不走 HTTP 上传链路，快照测试只关心
// manifest/runs 与文件，上传端点语义归 uploads_test.go）。
func (s *snapAPIServer) seedVersion(t *testing.T, objectID, logicalPath, content string) {
	t.Helper()
	ctx := context.Background()
	obj, ver, _, err := s.db.UpsertObject(ctx, metadata.DefaultUserID, metadata.ObjectInput{
		ID: objectID, LogicalPath: logicalPath, Name: filepath.Base(logicalPath),
		Size: int64(len(content)), ContentHash: sha256Hex([]byte(content)),
	})
	if err != nil {
		t.Fatalf("登记对象元数据失败: %v", err)
	}
	blob, err := s.store.Put(ctx, obj.ID, ver.ID, strings.NewReader(content), 0)
	if err != nil {
		t.Fatalf("写入主存储内容失败: %v", err)
	}
	if blob.ContentHash != sha256Hex([]byte(content)) {
		t.Fatalf("主存储哈希不一致: %s != %s", blob.ContentHash, sha256Hex([]byte(content)))
	}
}

// waitFor 轮询直到 cond 成立或超时（手动触发是后台 goroutine，避免 sleep 竞态）。
func waitForSnapshots(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待条件超时（%s）", timeout)
}

// fakeSnapSvc 是确定性 SnapshotService 替身：run 是注入的同步执行器，由 Trigger
// 在后台 goroutine 调用；started / release 让测试精确圈出「执行中」窗口。
type fakeSnapSvc struct {
	configured bool
	destDir    string
	run        func(ctx context.Context) error

	mu        sync.Mutex
	running   bool
	lastRun   *api.SnapshotRunView
	statusErr error
	started   chan struct{}
	release   chan struct{}
}

func newFakeSnapSvc(configured bool) *fakeSnapSvc {
	return &fakeSnapSvc{
		configured: configured,
		destDir:    "/Volumes/Backup/ArchiveSync",
		started:    make(chan struct{}),
		release:    make(chan struct{}),
	}
}

func (f *fakeSnapSvc) Trigger(ctx context.Context) error {
	if !f.configured {
		return api.ErrSnapshotNotConfigured
	}
	f.mu.Lock()
	if f.running {
		f.mu.Unlock()
		return api.ErrSnapshotInProgress
	}
	f.running = true
	f.mu.Unlock()
	go func() {
		close(f.started)
		if f.run != nil {
			_ = f.run(context.Background())
		}
		f.mu.Lock()
		f.running = false
		f.lastRun = &api.SnapshotRunView{
			Status: "success", Trigger: "manual",
			StartedAt: "2026-11-29T10:00:00Z", FinishedAt: "2026-11-29T10:00:01Z",
			DurationMS: 1000, CopiedFiles: 1, VerifiedFiles: 1, FailedFiles: 0,
			ObjectCount: 1, VersionCount: 1, TotalBytes: 5, Error: "",
		}
		f.mu.Unlock()
	}()
	return nil
}

func (f *fakeSnapSvc) Status(ctx context.Context) (api.SnapshotStatus, error) {
	if f.statusErr != nil {
		return api.SnapshotStatus{}, f.statusErr
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return api.SnapshotStatus{DestDir: f.destDir, InProgress: f.running, LastRun: f.lastRun}, nil
}

// TestSnapshotsUnauthorized 未带令牌 / 伪造令牌：两个方法一律 401 unauthorized
// （与既有受保护端点同一口径）。
func TestSnapshotsUnauthorized(t *testing.T) {
	ts := newSnapAPIServer(t, func(s *snapAPIServer) api.SnapshotService { return newFakeSnapSvc(true) })
	cases := []struct {
		name   string
		method string
		bearer string
	}{
		{"GET_无令牌", http.MethodGet, ""},
		{"POST_无令牌", http.MethodPost, ""},
		{"GET_伪造令牌", http.MethodGet, "tok_forged"},
		{"POST_伪造令牌", http.MethodPost, "tok_forged"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body, raw := ts.doJSON(t, tc.method, "/api/v1/server/snapshots", nil, tc.bearer)
			if code != http.StatusUnauthorized {
				t.Fatalf("状态码 = %d，期望 401（%s）", code, raw)
			}
			if body["error"] != "unauthorized" {
				t.Fatalf("error = %v，期望 unauthorized", body["error"])
			}
		})
	}
}

// TestSnapshotsMethodNotAllowed 两个端点共用路径：非 GET/POST → 405 + Allow: GET, POST。
func TestSnapshotsMethodNotAllowed(t *testing.T) {
	ts := newSnapAPIServer(t, func(s *snapAPIServer) api.SnapshotService { return newFakeSnapSvc(true) })
	tok := ts.token(t)
	for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete} {
		code, body, raw := ts.doJSON(t, method, "/api/v1/server/snapshots", nil, tok)
		if code != http.StatusMethodNotAllowed {
			t.Fatalf("%s 状态码 = %d，期望 405（%s）", method, code, raw)
		}
		if body["error"] != "method_not_allowed" {
			t.Fatalf("%s error = %v，期望 method_not_allowed", method, body["error"])
		}
	}
	req, err := http.NewRequest(http.MethodPut, ts.srv.URL+"/api/v1/server/snapshots", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := ts.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if allow := resp.Header.Get("Allow"); allow != "GET, POST" {
		t.Fatalf("Allow 头 = %q，期望 \"GET, POST\"", allow)
	}
}

// TestSnapshotsNotConfigured 快照未配置（引擎为 nil）：POST / GET 都 400
// snapshot_not_configured——客户端据此区分「功能未开启」与旧版本服务端（404）。
func TestSnapshotsNotConfigured(t *testing.T) {
	ts := newSnapAPIServer(t, func(s *snapAPIServer) api.SnapshotService {
		return api.NewSnapshotService(context.Background(), nil)
	})
	tok := ts.token(t)
	for _, method := range []string{http.MethodPost, http.MethodGet} {
		code, body, raw := ts.doJSON(t, method, "/api/v1/server/snapshots", nil, tok)
		if code != http.StatusBadRequest {
			t.Fatalf("%s 状态码 = %d，期望 400（%s）", method, code, raw)
		}
		if body["error"] != "snapshot_not_configured" {
			t.Fatalf("%s error = %v，期望 snapshot_not_configured", method, body["error"])
		}
	}
}

// TestSnapshotsStatusNeverRan 从未执行过：200 空态——last_run 为 null，
// dest_dir / in_progress 照常返回；顶层键集合与契约逐字一致。
func TestSnapshotsStatusNeverRan(t *testing.T) {
	ts := newSnapAPIServer(t, func(s *snapAPIServer) api.SnapshotService { return newFakeSnapSvc(true) })
	tok := ts.token(t)
	code, body, raw := ts.doJSON(t, http.MethodGet, "/api/v1/server/snapshots", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（%s）", code, raw)
	}
	assertJSONKeys(t, raw, snapshotsStatusTopKeys, "snapshots 状态顶层")
	if body["last_run"] != nil {
		t.Fatalf("从未执行 last_run 应为 null，得到 %v", body["last_run"])
	}
	if body["dest_dir"] != "/Volumes/Backup/ArchiveSync" {
		t.Fatalf("dest_dir = %v", body["dest_dir"])
	}
	if body["in_progress"] != false {
		t.Fatalf("in_progress = %v，期望 false", body["in_progress"])
	}
}

// TestSnapshotsTriggerAndStatusMatchesRunRecord 真实引擎端到端：
// POST → 202 受理（键集合逐字）→ 轮询 GET 出现 last_run → 字段与 runs/<ts>.json
// 逐项一致（验收清单「GET 状态与 runs 记录一致」）。
func TestSnapshotsTriggerAndStatusMatchesRunRecord(t *testing.T) {
	ts := newSnapAPIServer(t, func(s *snapAPIServer) api.SnapshotService {
		return api.NewSnapshotService(context.Background(), s.engine(t))
	})
	tok := ts.token(t)
	ts.seedVersion(t, "obj_a", "/Saves/save01.dat", "snapshot-content-v1")

	code, body, raw := ts.doJSON(t, http.MethodPost, "/api/v1/server/snapshots", nil, tok)
	if code != http.StatusAccepted {
		t.Fatalf("POST 状态码 = %d，期望 202（%s）", code, raw)
	}
	assertJSONKeys(t, raw, snapshotsAcceptedKeys, "snapshots 触发受理")
	if body["accepted"] != true {
		t.Fatalf("accepted = %v，期望 true", body["accepted"])
	}

	var lastRun map[string]any
	waitForSnapshots(t, 10*time.Second, func() bool {
		c, b, r := ts.doJSON(t, http.MethodGet, "/api/v1/server/snapshots", nil, tok)
		if c != http.StatusOK {
			t.Fatalf("GET 状态码 = %d，期望 200（%s）", c, r)
		}
		assertJSONKeys(t, r, snapshotsStatusTopKeys, "snapshots 状态顶层")
		lr, ok := b["last_run"].(map[string]any)
		if !ok {
			return false
		}
		lrRaw, _ := json.Marshal(lr)
		assertJSONKeys(t, string(lrRaw), snapshotsRunKeys, "last_run")
		lastRun = lr
		return true
	})

	if lastRun["status"] != "success" {
		t.Errorf("status = %v，期望 success", lastRun["status"])
	}
	if lastRun["trigger"] != "manual" {
		t.Errorf("trigger = %v，期望 manual", lastRun["trigger"])
	}
	if lastRun["copied_files"] != float64(1) || lastRun["verified_files"] != float64(1) {
		t.Errorf("复制/校验数 = %v / %v，期望 1 / 1", lastRun["copied_files"], lastRun["verified_files"])
	}
	if lastRun["failed_files"] != float64(0) {
		t.Errorf("failed_files = %v，期望 0", lastRun["failed_files"])
	}
	if lastRun["object_count"] != float64(1) || lastRun["version_count"] != float64(1) {
		t.Errorf("覆盖数 = %v 对象 / %v 版本，期望 1 / 1", lastRun["object_count"], lastRun["version_count"])
	}
	if lastRun["total_bytes"] != float64(len("snapshot-content-v1")) {
		t.Errorf("total_bytes = %v，期望 %d", lastRun["total_bytes"], len("snapshot-content-v1"))
	}
	if lastRun["error"] != "" {
		t.Errorf("error = %v，期望空串", lastRun["error"])
	}

	// 与 runs/<ts>.json 逐项对账（验收清单：GET 状态与 runs 记录一致）。
	entries, err := snapshot.ReadRunRecords(ts.destDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("runs 记录数 = %d，期望 1", len(entries))
	}
	rec := entries[0].RunRecord
	if rec.Status != "success" || rec.Trigger != "manual" || rec.CopiedFiles != 1 ||
		rec.VerifiedFiles != 1 || rec.ObjectCount != 1 || rec.VersionCount != 1 ||
		rec.TotalBytes != int64(len("snapshot-content-v1")) {
		t.Fatalf("runs 记录与 GET 响应不一致: %+v", rec)
	}
	if lastRun["started_at"] != rec.StartedAt || lastRun["finished_at"] != rec.FinishedAt {
		t.Errorf("起止时间与 runs 记录不一致: %v/%v vs %s/%s",
			lastRun["started_at"], lastRun["finished_at"], rec.StartedAt, rec.FinishedAt)
	}

	// 执行结束后 in_progress 应回落。
	_, b, _ := ts.doJSON(t, http.MethodGet, "/api/v1/server/snapshots", nil, tok)
	if b["in_progress"] != false {
		t.Errorf("结束后 in_progress = %v，期望 false", b["in_progress"])
	}
}

// TestSnapshotsTriggerInProgress409 异步状态流转（注入的同步执行器 + channel 圈窗口）：
// 202 受理立即返回 → 执行中 GET in_progress=true → 重复 POST 409 snapshot_in_progress
// → 释放后 GET in_progress=false 且 last_run 出现。
func TestSnapshotsTriggerInProgress409(t *testing.T) {
	fake := newFakeSnapSvc(true)
	fake.run = func(ctx context.Context) error {
		<-fake.release // 注入的同步执行器：阻塞到测试放行
		return nil
	}
	ts := newSnapAPIServer(t, func(s *snapAPIServer) api.SnapshotService { return fake })
	tok := ts.token(t)

	code, _, raw := ts.doJSON(t, http.MethodPost, "/api/v1/server/snapshots", nil, tok)
	if code != http.StatusAccepted {
		t.Fatalf("首次 POST 状态码 = %d，期望 202（%s）", code, raw)
	}
	<-fake.started // 确定性等待：后台执行器已进入「执行中」

	_, b, _ := ts.doJSON(t, http.MethodGet, "/api/v1/server/snapshots", nil, tok)
	if b["in_progress"] != true {
		t.Fatalf("执行中 in_progress = %v，期望 true", b["in_progress"])
	}

	code, body, raw := ts.doJSON(t, http.MethodPost, "/api/v1/server/snapshots", nil, tok)
	if code != http.StatusConflict {
		t.Fatalf("重复 POST 状态码 = %d，期望 409（%s）", code, raw)
	}
	if body["error"] != "snapshot_in_progress" {
		t.Fatalf("error = %v，期望 snapshot_in_progress", body["error"])
	}

	close(fake.release)
	waitForSnapshots(t, 5*time.Second, func() bool {
		_, b, _ := ts.doJSON(t, http.MethodGet, "/api/v1/server/snapshots", nil, tok)
		return b["in_progress"] == false
	})
	_, b, _ = ts.doJSON(t, http.MethodGet, "/api/v1/server/snapshots", nil, tok)
	if b["last_run"] == nil {
		t.Fatal("释放后 last_run 应出现")
	}
	if lr := b["last_run"].(map[string]any); lr["trigger"] != "manual" {
		t.Fatalf("last_run.trigger = %v，期望 manual", lr["trigger"])
	}
}

// TestSnapshotsStatusReadFailure 运行记录不可读 → 500 internal_error（固定文案，
// 不把错误原文吐给客户端）。
func TestSnapshotsStatusReadFailure(t *testing.T) {
	fake := newFakeSnapSvc(true)
	fake.statusErr = context.DeadlineExceeded
	ts := newSnapAPIServer(t, func(s *snapAPIServer) api.SnapshotService { return fake })
	tok := ts.token(t)
	code, body, raw := ts.doJSON(t, http.MethodGet, "/api/v1/server/snapshots", nil, tok)
	if code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d，期望 500（%s）", code, raw)
	}
	if body["error"] != "internal_error" {
		t.Fatalf("error = %v，期望 internal_error", body["error"])
	}
}
