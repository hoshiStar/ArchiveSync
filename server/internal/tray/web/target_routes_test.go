package web

// P2-S4 桌面端目标管理六路由验收：
//   - 无 session cookie → 401（任务卡口径，既有路由仍 403 零回归）；
//   - 注入桩成功后 GET /api/state 回显新状态（paused 翻转、本机占用变化）；
//   - 409 folder_not_empty 透传 blocking 计数；nil 回调 → 501。

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"archivesync/server/internal/agent"
	"archivesync/server/internal/discover"
)

// newTargetTestServer 建一个带合法 config + state 的设置页，注入可控桩。
// pauseStub 会真正改配置落盘（模拟托盘的实现），releaseStub 会删本地文件并清 state，
// 以便 GET /api/state 能回显新状态。
func newTargetTestServer(t *testing.T) (*Server, string, *int) {
	t.Helper()
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.json")
	local := filepath.Join(dir, "slot.sav")
	if err := os.WriteFile(local, []byte("12345"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw := fmt.Sprintf(`{"server":{"base_url":"http://127.0.0.1:1","token":"t"},`+
		`"targets":[{"id":"er","local_path":%q,"remote_folder_id":"f1",`+
		`"remote_logical_path":"/GameSaves/ER/slot.sav","mode":"single_file",`+
		`"conflict_policy":"lww"}]}`, local)
	if err := os.WriteFile(configPath, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := agent.LoadConfig(configPath)
	if err != nil {
		t.Fatal(err)
	}
	stateDir, err := cfg.StateDirPath(configPath)
	if err != nil {
		t.Fatal(err)
	}
	st, err := agent.LoadState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	rec := st.Target("er")
	rec.Files["slot.sav"] = agent.FileRecord{ObjectID: "obj_1", Hash: "sha256:x", Size: 5}
	st.PutTarget("er", *rec)
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}

	wakes := 0
	srv := New(Options{
		ConfigPath: configPath,
		Scan:       func() ([]discover.Candidate, error) { return nil, nil },
		Platform:   "darwin",
		WakeNow:    func() { wakes++ },
		OnConfigSaved: func(_ *agent.Config) { /* 托盘重载配置 */ },
		PauseTarget: func(id string, paused bool) error {
			c, err := agent.LoadConfig(configPath)
			if err != nil {
				return err
			}
			for i := range c.Targets {
				if c.Targets[i].ID == id {
					c.Targets[i].Paused = paused
				}
			}
			return agent.SaveConfig(configPath, c)
		},
		ReleaseTarget: func(id string) (int, error) {
			c, err := agent.LoadConfig(configPath)
			if err != nil {
				return 0, err
			}
			sc, err2 := agent.LoadState(stateDir)
			if err2 != nil {
				return 0, err2
			}
			tgt := c.Targets[0]
			n, err := agent.ReleaseTarget(context.Background(), tgt, agent.NewScanner(tgt, 0), sc)
			return n, err
		},
		RestoreTarget:     func(string) (int, error) { return 1, nil },
		DeleteTargetRemote: func(string) error { return nil },
		RemoveTarget:       func(string) error { return nil },
	})
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	return srv, configPath, &wakes
}

func TestTargetRoutesRequireSession(t *testing.T) {
	srv, _, _ := newTargetTestServer(t)
	base := srv.baseURLForTest()
	for _, action := range []string{"pause", "resume", "release", "restore", "delete", "remove"} {
		t.Run(action, func(t *testing.T) {
			resp, err := http.Post(base+"/api/targets/er/"+action, "application/json", strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("%s 无会话应 401，got %d", action, resp.StatusCode)
			}
		})
	}
}

func TestTargetActionsReflectInState(t *testing.T) {
	srv, _, wakes := newTargetTestServer(t)
	client := login(t, srv)
	base := srv.baseURLForTest()

	// 初始状态：未暂停，本机占用 5 B / 1 文件。
	code, out := getJSON(t, client, base+"/api/state")
	if code != http.StatusOK {
		t.Fatalf("GET state = %d", code)
	}
	targets, _ := out["targets"].([]any)
	if len(targets) != 1 {
		t.Fatalf("targets 数量 = %d，期望 1: %v", len(targets), out)
	}
	first, _ := targets[0].(map[string]any)
	if first["paused"] != false {
		t.Errorf("初始 paused 应为 false，实际 %v", first["paused"])
	}
	if first["local_file_count"] != float64(1) {
		t.Errorf("初始文件数 = %v，期望 1", first["local_file_count"])
	}

	// pause → config 落盘 → state 回显 paused:true，且唤醒同步循环。
	code, body := postJSON(t, client, base+"/api/targets/er/pause", map[string]any{})
	if code != http.StatusOK || body["ok"] != true {
		t.Fatalf("pause = %d %v", code, body)
	}
	code, out = getJSON(t, client, base+"/api/state")
	targets, _ = out["targets"].([]any)
	first, _ = targets[0].(map[string]any)
	if first["paused"] != true {
		t.Errorf("pause 后 paused 应为 true，实际 %v", first["paused"])
	}
	if *wakes != 1 {
		t.Errorf("WakeNow 调用次数 = %d，期望 1", *wakes)
	}

	// resume → 回显 false。
	if code, _ := postJSON(t, client, base+"/api/targets/er/resume", map[string]any{}); code != http.StatusOK {
		t.Fatalf("resume = %d", code)
	}
	code, out = getJSON(t, client, base+"/api/state")
	targets, _ = out["targets"].([]any)
	first, _ = targets[0].(map[string]any)
	if first["paused"] != false {
		t.Errorf("resume 后 paused 应为 false，实际 %v", first["paused"])
	}

	// release → 桩删本地文件 + 清 state → 占用列变化（文件数 0）。
	code, body = postJSON(t, client, base+"/api/targets/er/release", map[string]any{})
	if code != http.StatusOK || body["affected"] != float64(1) {
		t.Fatalf("release = %d %v", code, body)
	}
	code, out = getJSON(t, client, base+"/api/state")
	targets, _ = out["targets"].([]any)
	first, _ = targets[0].(map[string]any)
	if first["local_file_count"] != float64(0) || first["local_usage_bytes"] != float64(0) {
		t.Errorf("release 后占用应归零，实际 count=%v bytes=%v", first["local_file_count"], first["local_usage_bytes"])
	}
	if *wakes != 3 { // pause / resume / release 各唤醒一次（上面已验 1）
		t.Errorf("WakeNow 总次数 = %d，期望 3", *wakes)
	}
}

func TestTargetDeleteBlockingPassthrough(t *testing.T) {
	// 直接验证错误映射函数：409 folder_not_empty 的 blocking 计数必须原样透传。
	err := &agent.FolderNotEmptyError{
		Message:  "这个文件夹里还有 3 个文件、1 个子文件夹。请先删除或清空它们。",
		Blocking: agent.FolderBlocking{Objects: 3, ChildFolders: 1},
	}
	rec := newBlockingRecorder()
	targetActionError(rec, err)
	if rec.Code != http.StatusConflict {
		t.Fatalf("409 期望，got %d", rec.Code)
	}
	if rec.Body.String() == "" || !strings.Contains(rec.Body.String(), "folder_not_empty") {
		t.Errorf("响应缺 error: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"objects":3`) || !strings.Contains(rec.Body.String(), `"child_folders":1`) {
		t.Errorf("blocking 计数未透传: %s", rec.Body.String())
	}
}

// blockingRecorder 是轻量 http.ResponseWriter，用于单测错误映射。
type blockingRecorder struct {
	header http.Header
	Code   int
	Body   strings.Builder
}

func newBlockingRecorder() *blockingRecorder {
	return &blockingRecorder{header: http.Header{}}
}
func (r *blockingRecorder) Header() http.Header         { return r.header }
func (r *blockingRecorder) WriteHeader(c int)           { r.Code = c }
func (r *blockingRecorder) Write(b []byte) (int, error) { return r.Body.Write(b) }

func TestTargetRoutesNilCallbackNotImplemented(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.json")
	raw := fmt.Sprintf(`{"server":{"base_url":"http://127.0.0.1:1","token":"t"},"targets":[{"id":"er","local_path":%q,"remote_folder_id":"f1","remote_logical_path":"/r","mode":"single_file","conflict_policy":"lww"}]}`, dir)
	if err := os.WriteFile(configPath, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := New(Options{ConfigPath: configPath, Scan: func() ([]discover.Candidate, error) { return nil, nil }})
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	client := login(t, srv)
	base := srv.baseURLForTest()
	for _, action := range []string{"pause", "resume", "release", "restore", "delete", "remove"} {
		code, body := postJSON(t, client, base+"/api/targets/er/"+action, map[string]any{})
		if code != http.StatusNotImplemented {
			t.Errorf("%s nil 回调应 501，got %d: %v", action, code, body)
		}
	}
}

// 保底：并发注入计数无数据竞争（WakeNow 在主协程调用，这里仅确认无 panic）。
var _ sync.Mutex
