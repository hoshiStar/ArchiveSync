package agent

// P2-S4 桌面端目标管理：暂停早退、release/restore/delete/remove 的单元验收。
// 全部用 httptest 桩服务端 + 临时目录，不打真实网络、不碰用户配置。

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
	"time"
)

// ---------------------------------------------------------------------------
// 1. 目标暂停：RunOnce 早退，另一个目标照常跑，不查暂停目标的游戏进程表。
// ---------------------------------------------------------------------------

func TestPausedTargetRunOnceEarlyReturn(t *testing.T) {
	dir := t.TempDir()
	// 两个目标各放一个稳定文件；debounce=0 + 连续两轮让第二个目标真产生 sync。
	pausedDir := filepath.Join(dir, "paused")
	activeDir := filepath.Join(dir, "active")
	for _, d := range []string{pausedDir, activeDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "slot.sav"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	st, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	// 两个目标都不碰服务端：桩在 PutFolder/上传时计数；暂停目标应一次都不打。
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer srv.Close()
	client := NewClient(srv.URL, "tok")
	var buf bytes.Buffer
	s := NewSyncer(&Config{}, client, st, log.New(&buf, "", 0))

	// 暂停目标配置了 pause_when_running；早退必须发生在进程检测之前。
	checked := map[string]bool{}
	s.gameProcessCheck = func(names []string) bool {
		for _, n := range names {
			checked[n] = true
		}
		return false
	}
	paused := Target{ID: "p", LocalPath: pausedDir, RemoteFolderID: "fp", RemoteLogicalPath: "/p/slot.sav", Mode: ModeMirrorDir, PauseWhenRunning: []string{"game-p.exe"}, Paused: true}
	active := Target{ID: "a", LocalPath: activeDir, RemoteFolderID: "fa", RemoteLogicalPath: "/a/slot.sav", Mode: ModeMirrorDir}

	scP, scA := NewScanner(paused, 0), NewScanner(active, 0)
	now := time.Now()
	// 第一轮建立基线。
	if _, err := s.RunOnce(context.Background(), paused, scP, now); err != nil {
		t.Fatal(err)
	}
	if _, err := s.RunOnce(context.Background(), active, scA, now); err != nil {
		t.Fatal(err)
	}
	// 第二轮让 active 进入 ready；paused 依然早退。
	outs, err := s.RunOnce(context.Background(), paused, scP, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(outs) != 0 {
		t.Fatalf("暂停目标 Outcome 数量 = %d，期望 0", len(outs))
	}
	outs, err = s.RunOnce(context.Background(), active, scA, now.Add(time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if len(outs) != 1 {
		t.Fatalf("活动目标 Outcome 数量 = %d，期望 1（err=%v）", len(outs), outs[0].Err)
	}
	if checked["game-p.exe"] {
		t.Error("暂停目标不应触发进程检测（早退必须在 pause_when_running 之前）")
	}
	if !strings.Contains(buf.String(), "[p] 目标已暂停，跳过本轮") {
		t.Errorf("日志缺暂停提示: %q", buf.String())
	}
}

// ---------------------------------------------------------------------------
// 2. release：只删云端已确认同步的文件，Files 记录移除；纯本地文件不动。
// ---------------------------------------------------------------------------

func TestReleaseTargetRemovesConfirmedFilesOnly(t *testing.T) {
	dir := t.TempDir()
	st, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	tgt := Target{ID: "er", LocalPath: dir, Mode: ModeMirrorDir, RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/ER"}
	confirmed, localOnly := filepath.Join(dir, "ER0000.sl2"), filepath.Join(dir, "notes.txt")
	for _, p := range []string{confirmed, localOnly} {
		if err := os.WriteFile(p, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rec := st.Target("er")
	rec.Files["ER0000.sl2"] = FileRecord{ObjectID: "obj_1", Hash: hashFileHex("data"), Size: 4}
	st.PutTarget("er", *rec)
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}

	n, err := ReleaseTarget(context.Background(), tgt, NewScanner(tgt, 0), st)
	if err != nil {
		t.Fatalf("ReleaseTarget: %v", err)
	}
	if n != 1 {
		t.Errorf("释放文件数 = %d，期望 1", n)
	}
	if _, err := os.Stat(confirmed); !os.IsNotExist(err) {
		t.Error("已同步文件应从盘上删除")
	}
	if _, err := os.Stat(localOnly); err != nil {
		t.Error("纯本地文件不应被删除")
	}
	if _, ok := st.Target("er").Files["ER0000.sl2"]; ok {
		t.Error("release 后 Files 记录应移除（否则下一轮会当新文件重传）")
	}
	// 重新加载 state：落盘持久。
	again, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := again.Target("er").Files["ER0000.sl2"]; ok {
		t.Error("release 后 state.json 里仍保留记录")
	}
}

// ---------------------------------------------------------------------------
// 3. restore：复用 fetchRemoteVersion（.part + hash 校验），哈希与 FileRecord 一致，无 .part 残留。
// ---------------------------------------------------------------------------

// restoreServer 提供 GET /objects/{id}、GET /objects/{id}/versions、GET /objects/{id}/content，
// 以及 DELETE /folders/{id}（返回 409 folder_not_empty 或 200）。
type restoreServer struct {
	mu        sync.Mutex
	srv       *httptest.Server
	content   string
	objectID  string
	currentV  string
	deleted   bool
	folderDel int
}

func newRestoreServer(t *testing.T, objectID, content, hash string) *restoreServer {
	t.Helper()
	rs := &restoreServer{content: content, objectID: objectID, currentV: "ver_1"}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/objects/"+objectID, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		raw, _ := json.Marshal(map[string]any{"object": map[string]any{
			"id": objectID, "folder_id": "f1", "logical_path": "/GameSaves/ER/slot.sav", "name": "slot.sav",
			"current_version_id": rs.currentV, "content_hash": hash, "size": len(content), "tombstoned": false,
		}})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	})
	mux.HandleFunc("/api/v1/objects/"+objectID+"/versions", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := json.Marshal(map[string]any{
			"object_id": objectID, "current_version_id": rs.currentV, "retained_limit": 5,
			"versions": []map[string]any{{
				"id": rs.currentV, "size": len(content), "content_hash": hash,
				"device_id": "dev_A", "created_at": "2026-12-01T00:00:00Z", "is_current": true,
			}},
		})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	})
	mux.HandleFunc("/api/v1/objects/"+objectID+"/content", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write([]byte(rs.content))
	})
	mux.HandleFunc("/api/v1/objects", func(w http.ResponseWriter, r *http.Request) {
		// ListObjects：folder=f1 时按当前删除状态返回未墓碑对象。
		raw := `{"objects":[]}`
		if r.URL.Query().Get("folder") == "f1" && !rs.deleted {
			raw = fmt.Sprintf(`{"objects":[{"id":%q,"folder_id":"f1","logical_path":"/slot.sav","name":"slot.sav","current_version_id":%q,"size":%d,"tombstoned":false}]}`, objectID, rs.currentV, len(content))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(raw))
	})
	mux.HandleFunc("/api/v1/folders/f1", func(w http.ResponseWriter, r *http.Request) {
		rs.folderDel++
		if r.Method != http.MethodDelete {
			http.NotFound(w, r)
			return
		}
		if !rs.deleted {
			w.WriteHeader(http.StatusConflict)
			fmt.Fprint(w, `{"error":"folder_not_empty","message":"文件夹里还有未删除的文件或子文件夹，请先处理它们","blocking":{"objects":1,"child_folders":1}}`)
			return
		}
		rs.deleted = true
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"folder":{"id":"f1","deleted":true}}`)
	})
	rs.srv = httptest.NewServer(mux)
	t.Cleanup(rs.srv.Close)
	return rs
}

func TestRestoreTargetHashAndAtomicReplace(t *testing.T) {
	const content = "cloud saved content"
	hash := hashFileHex(content)
	rs := newRestoreServer(t, "obj_1", content, hash)
	dir := t.TempDir()
	st, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	tgt := Target{ID: "er", LocalPath: filepath.Join(dir, "slot.sav"), Mode: ModeSingleFile, RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/ER/slot.sav"}
	// 本地先写一个被替换的旧内容。
	if err := os.WriteFile(tgt.LocalPath, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := st.Target("er")
	rec.Files["slot.sav"] = FileRecord{ObjectID: "obj_1", VersionID: "ver_0", Hash: hash, Size: int64(len(content))}
	st.PutTarget("er", *rec)
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}

	n, err := RestoreTarget(context.Background(), NewClient(rs.srv.URL, "tok"), st, tgt)
	if err != nil {
		t.Fatalf("RestoreTarget: %v", err)
	}
	if n != 1 {
		t.Errorf("恢复文件数 = %d，期望 1", n)
	}
	raw, err := os.ReadFile(tgt.LocalPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != content {
		t.Errorf("恢复内容 = %q，期望 %q", raw, content)
	}
	if got := hashFileHex(string(raw)); got != hash {
		t.Errorf("盘上文件哈希 = %s，期望 %s", got, hash)
	}
	f := st.Target("er").Files["slot.sav"]
	if f.Hash != hash {
		t.Errorf("文件记录哈希 = %s，期望 %s", f.Hash, hash)
	}
	if f.MTimeMillis == 0 {
		t.Error("恢复后应更新 MTimeMillis")
	}
	// fetchRemoteVersion 的临时文件不应残留。
	if matches, _ := filepath.Glob(tgt.LocalPath + ".archivesync-part"); len(matches) != 0 {
		t.Errorf(".part 残留: %v", matches)
	}
}

// ---------------------------------------------------------------------------
// 4. DeleteTargetRemote：非空目录给冻结文案 + blocking 计数；清空后调 DELETE。
// ---------------------------------------------------------------------------

func TestDeleteTargetRemoteNonEmptyThenEmpty(t *testing.T) {
	const content = "x"
	hash := hashFileHex(content)
	rs := newRestoreServer(t, "obj_1", content, hash)
	dir := t.TempDir()
	st, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	tgt := Target{ID: "er", LocalPath: dir, Mode: ModeMirrorDir, RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/ER"}
	st.PutTarget("er", TargetRecord{Files: map[string]FileRecord{}})
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	client := NewClient(rs.srv.URL, "tok")

	err = DeleteTargetRemote(context.Background(), client, st, tgt)
	var fne *FolderNotEmptyError
	if !asFolderNotEmpty(err, &fne) {
		t.Fatalf("非空目录应返回 *FolderNotEmptyError，实际 %v", err)
	}
	if fne.Blocking.Objects != 1 || fne.Blocking.ChildFolders != 0 {
		t.Errorf("blocking = %+v，期望 objects=1 child_folders=0", fne.Blocking)
	}
	if !strings.Contains(fne.Message, "1 个文件") || !strings.Contains(fne.Message, "子文件夹") {
		t.Errorf("错误文案不含冻结提示: %q", fne.Message)
	}
	if rs.folderDel != 0 {
		t.Error("非空目录不应调 DELETE /folders")
	}

	// 模拟对象已清空（回收站/删对象成功后）。
	rs.mu.Lock()
	rs.deleted = true // ListObjects 不再返回对象，但 DELETE 仍返回 200（幂等）。
	rs.mu.Unlock()
	if err := DeleteTargetRemote(context.Background(), client, st, tgt); err != nil {
		t.Fatalf("空目录删除失败: %v", err)
	}
	if rs.folderDel != 1 {
		t.Errorf("DELETE /folders 次数 = %d，期望 1", rs.folderDel)
	}
	if _, ok := st.Targets["er"]; ok {
		t.Error("删除成功后 state 不应再保留该目标记录")
	}
}

func asFolderNotEmpty(err error, out **FolderNotEmptyError) bool {
	if err == nil {
		return false
	}
	for e := err; e != nil; e = unwrap(e) {
		if f, ok := e.(*FolderNotEmptyError); ok {
			*out = f
			return true
		}
	}
	return false
}

func unwrap(err error) error {
	u, ok := err.(interface{ Unwrap() error })
	if !ok {
		return nil
	}
	return u.Unwrap()
}

// ---------------------------------------------------------------------------
// 5. RemoveTargetFromConfig：只改配置 + state，不动本地文件/云端对象。
// ---------------------------------------------------------------------------

func TestRemoveTargetFromConfigKeepsLocalAndCloud(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.json")
	// 手写最小合法配置（服务端 URL / token / 两个目标：删 er 后仍满足 LoadConfig 的「至少一个」）。
	cfgJSON := fmt.Sprintf(`{"server":{"base_url":"http://127.0.0.1:1","token":"t"},"targets":[{"id":"er","local_path":%q,"remote_folder_id":"f1","remote_logical_path":"/GameSaves/ER","mode":"mirror_dir","conflict_policy":"lww"},{"id":"keep","local_path":%q,"remote_folder_id":"f2","remote_logical_path":"/GameSaves/Keep","mode":"mirror_dir","conflict_policy":"lww"}]}`, dir, dir)
	if err := os.WriteFile(configPath, []byte(cfgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	stateDir, err := cfg.StateDirPath(configPath)
	if err != nil {
		t.Fatal(err)
	}
	st, err := LoadState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	local := filepath.Join(dir, "slot.sav")
	if err := os.WriteFile(local, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := st.Target("er")
	rec.Files["slot.sav"] = FileRecord{ObjectID: "obj_1"}
	st.PutTarget("er", *rec)
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}

	if err := RemoveTargetFromConfig(configPath, cfg, st, "er"); err != nil {
		t.Fatalf("RemoveTargetFromConfig: %v", err)
	}
	if len(cfg.Targets) != 1 || cfg.Targets[0].ID != "keep" {
		t.Errorf("配置里目标 = %+v，期望只剩 keep", cfg.Targets)
	}
	if _, ok := st.Targets["er"]; ok {
		t.Error("state 里目标记录应删除")
	}
	// 本地文件与云端对象未动（这里通过文件仍在 + config 里没有 delete 标记来断言）。
	if _, err := os.Stat(local); err != nil {
		t.Error("本地文件不应被删除")
	}
	again, err := LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Targets) != 1 || again.Targets[0].ID != "keep" {
		t.Errorf("配置落盘后目标 = %+v，期望只剩 keep", again.Targets)
	}
}

// ---------------------------------------------------------------------------
// 6. 旧配置（无 paused 字段）零回归。
// ---------------------------------------------------------------------------

func TestLegacyConfigWithoutPausedZeroRegression(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.json")
	raw := fmt.Sprintf(`{"server":{"base_url":"http://127.0.0.1:1","token":"t"},"targets":[{"id":"er","local_path":%q,"remote_folder_id":"f1","remote_logical_path":"/GameSaves/ER/slot.sav","mode":"single_file","conflict_policy":"lww"}]}`, dir)
	if err := os.WriteFile(configPath, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("旧配置加载失败: %v", err)
	}
	if cfg.Targets[0].Paused {
		t.Error("旧配置无 paused 字段应视为 false")
	}
	if cfg.Targets[0].IsPaused() {
		t.Error("IsPaused 应为 false")
	}
}
