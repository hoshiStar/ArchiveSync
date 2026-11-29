package agent

// P0-4.1 Agent 冲突分级与 handoff 的测试。
//
// 覆盖任务卡验收清单的可自动化项：
//  1. 两套 state + 同一服务端模拟：A 先写，B 基线过期收到 409 ——
//     handoff 策略且远端设备 ≠ 本机（服务端下发的 device_id 比对）→
//     不重试、远端 current 不变、state.json 出现 pending；
//  2. 同设备（device_id 相等）→ 按现逻辑 lww 重试一次，0 pending；
//  3. resolve --keep local|remote|both 三种处置的哈希 / 版本指针 /
//     .local-backup 文件正确，pending 清除；
//  4. 同一 pending 24 小时内只提示一次；
//  5. changelog 拉取游标推进并落盘；
//  6. .local-backup-<时间> 文件不进同步扫描。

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
// 桩服务端：一套对象/版本状态，两个 agent（两套 state）轮流打它。
// ---------------------------------------------------------------------------

type handoffServer struct {
	mu  sync.Mutex
	srv *httptest.Server

	// 服务端当前状态。
	objectID       string
	currentVer     string
	currentDev     string
	currentHash    string
	currentSize    int64
	currentContent string
	versions       []Version // 全部历史（含被顶掉的），供 versions/content 断言

	// 本次「正在打服务端」的 agent 设备：complete 成功时版本行记它。
	uploadDevice string

	// 会话：uploadID → 开会话时的 base_version_id / content_hash / size。
	sessions map[string]map[string]any

	completes    int
	objectGets   int
	versionLists int
	downloads    int
	changelogReq []string // 记录每次 changelog 请求的 since 参数
}

func newHandoffServer(t *testing.T) *handoffServer {
	t.Helper()
	hs := &handoffServer{sessions: map[string]map[string]any{}}
	mux := http.NewServeMux()

	mux.HandleFunc("/api/v1/uploads", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, `{"error":"method_not_allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		id := fmt.Sprintf("up%d", len(hs.sessions)+1)
		hs.mu.Lock()
		hs.sessions[id] = body
		hs.mu.Unlock()
		writeJSONRaw(w, fmt.Sprintf(`{"upload_id":%q,"object_id":"obj_1","chunk_size":8388608,"byte_offset":0,"total_size":0,"created":true}`, id))
	})

	mux.HandleFunc("/api/v1/uploads/", func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/v1/uploads/"), "/")
		uploadID := parts[0]
		if len(parts) == 1 && r.Method == http.MethodPut {
			writeJSONRaw(w, fmt.Sprintf(`{"upload_id":%q,"byte_offset":1048576,"total_size":1048576,"chunk_size":8388608}`, uploadID))
			return
		}
		if len(parts) == 2 && parts[1] == "complete" && r.Method == http.MethodPost {
			hs.mu.Lock()
			defer hs.mu.Unlock()
			hs.completes++
			sess := hs.sessions[uploadID]
			base, _ := sess["base_version_id"].(string)
			if base != hs.currentVer {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"error":"base_version_conflict","message":"基线版本已被其它设备的新版本覆盖"}`))
				return
			}
			hash, _ := sess["content_hash"].(string)
			size, _ := sess["size"].(float64)
			verID := fmt.Sprintf("ver_new%d", hs.completes)
			hs.currentVer = verID
			hs.currentDev = hs.uploadDevice
			hs.currentHash = hash
			hs.currentSize = int64(size)
			hs.versions = append(hs.versions, Version{ID: verID, Size: int64(size), ContentHash: hash, DeviceID: hs.uploadDevice, CreatedAt: "2026-11-28T09:00:00Z", IsCurrent: true})
			for i := range hs.versions {
				hs.versions[i].IsCurrent = hs.versions[i].ID == verID
			}
			writeJSONRaw(w, fmt.Sprintf(`{"object":{"id":"obj_1","folder_id":"f1","logical_path":"/GameSaves/ER/ER0000.sl2","name":"ER0000.sl2","current_version_id":%q,"size":%d,"content_hash":%q},"version":{"id":%q,"size":%d,"content_hash":%q,"device_id":%q,"created_at":"2026-11-28T09:00:00Z","is_current":true},"created":true}`,
				verID, int64(size), hash, verID, int64(size), hash, hs.uploadDevice))
			return
		}
		http.Error(w, `{"error":"not_found"}`, http.StatusNotFound)
	})

	mux.HandleFunc("/api/v1/objects/obj_1", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, `{"error":"method_not_allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		hs.mu.Lock()
		defer hs.mu.Unlock()
		hs.objectGets++
		writeJSONRaw(w, fmt.Sprintf(`{"object":{"id":"obj_1","folder_id":"f1","logical_path":"/GameSaves/ER/ER0000.sl2","name":"ER0000.sl2","current_version_id":%q,"current_version_device_id":%q,"size":%d,"content_hash":%q,"tombstoned":false}}`,
			hs.currentVer, hs.currentDev, hs.currentSize, hs.currentHash))
	})

	mux.HandleFunc("/api/v1/objects/obj_1/versions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, `{"error":"method_not_allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		hs.mu.Lock()
		defer hs.mu.Unlock()
		hs.versionLists++
		var rows []string
		for _, v := range hs.versions {
			rows = append(rows, fmt.Sprintf(`{"id":%q,"size":%d,"content_hash":%q,"device_id":%q,"created_at":%q,"is_current":%t}`,
				v.ID, v.Size, v.ContentHash, v.DeviceID, v.CreatedAt, v.IsCurrent))
		}
		writeJSONRaw(w, fmt.Sprintf(`{"object_id":"obj_1","current_version_id":%q,"retained_limit":5,"versions":[%s]}`,
			hs.currentVer, strings.Join(rows, ",")))
	})

	mux.HandleFunc("/api/v1/objects/obj_1/content", func(w http.ResponseWriter, r *http.Request) {
		hs.mu.Lock()
		content := hs.contentBytes()
		hs.downloads++
		hs.mu.Unlock()
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(content)
	})

	mux.HandleFunc("/api/v1/changelog", func(w http.ResponseWriter, r *http.Request) {
		hs.mu.Lock()
		hs.changelogReq = append(hs.changelogReq, r.URL.Query().Get("since"))
		hs.mu.Unlock()
		writeJSONRaw(w, `{"changes":[],"since":0,"latest_seq":7,"limit":100}`)
	})

	hs.srv = httptest.NewServer(mux)
	t.Cleanup(hs.srv.Close)
	return hs
}

// contentBytes 返回当前版本的内容字节（测试里内容与哈希一一对应）。
func (hs *handoffServer) contentBytes() []byte {
	return []byte(hs.currentContent)
}

// setState 直接布置服务端当前版本（模拟某台设备刚传完）。
func (hs *handoffServer) setState(verID, device, content, createdAt string) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	hs.currentVer = verID
	hs.currentDev = device
	hs.currentContent = content
	hs.currentHash = hashFileHex(content)
	hs.currentSize = int64(len(content))
	hs.versions = append(hs.versions, Version{ID: verID, Size: hs.currentSize, ContentHash: hs.currentHash, DeviceID: device, CreatedAt: createdAt, IsCurrent: true})
}

// requests 记录 complete 调用次数（并发安全快照）。
func (hs *handoffServer) completeCount() int {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	return hs.completes
}

// handoffSyncer 把 Syncer 接到桩服务上，state 落在独立目录（两套 state 模拟两台机器）。
func handoffSyncer(t *testing.T, hs *handoffServer, st *State, buf *bytes.Buffer) *Syncer {
	t.Helper()
	client := NewClient(hs.srv.URL, "tok")
	if st == nil {
		var err error
		st, err = LoadState(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
	}
	return NewSyncer(&Config{}, client, st, log.New(buf, "", 0))
}

// handoffStateDir 建一套带文件记录的 B 机状态：B 上次上传过 ver_B（内容 hashOfB）。
func handoffStateDir(t *testing.T, ownDevice string) (string, *State) {
	t.Helper()
	dir := t.TempDir()
	st, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	st.DeviceID = ownDevice
	rec := st.Target("er")
	rec.Files["ER0000.sl2"] = FileRecord{
		ObjectID:  "obj_1",
		VersionID: "ver_B1",
		Hash:      hashFileHex(contentB),
		Size:      int64(len(contentB)),
	}
	st.PutTarget("er", *rec)
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}
	return dir, st
}

const (
	contentA = "A save"
	// contentB 是 B 机上次同步过的版本（prev.Hash 对应它）；
	// contentB2 是 B 机随后新写入的存档 —— 与 prev.Hash 不同，否则 SyncFile
	// 的本地幂等跳过会挡住上传，根本到不了 409。
	contentB  = "B save"
	contentB2 = "B save new"
	verA1     = "ver_A1"
	timeA     = "2026-11-27T20:14:00Z"
)

func hashFileHex(s string) string {
	h, _, err := hashFileBytes([]byte(s))
	if err != nil {
		panic(err)
	}
	return h
}

func hashFileBytes(b []byte) (string, int64, error) {
	f, err := os.CreateTemp("", "handoff-hash")
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(b); err != nil {
		f.Close()
		return "", 0, err
	}
	f.Close()
	return hashFile(f.Name())
}

// handoffLocalFile 写出 B 机的本地存档文件。
func handoffLocalFile(t *testing.T, dir string) string {
	t.Helper()
	path := filepath.Join(dir, "ER0000.sl2")
	if err := os.WriteFile(path, []byte(contentB2), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// ---------------------------------------------------------------------------
// 1+2+5. 409 分级：远端设备 ≠ 本机 → pending；＝ 本机 → lww 重试。
// ---------------------------------------------------------------------------

func TestSyncFileConflictGradingByDeviceID(t *testing.T) {
	// 桩服务端：A 机 20:14 写入 ver_A1，current_version_device_id = dev_A。
	newCase := func(t *testing.T, policy, serverDevice, ownDevice, stateDevice string) (*handoffServer, *Syncer, string) {
		hs := newHandoffServer(t)
		hs.uploadDevice = ownDevice
		hs.setState(verA1, serverDevice, contentA, timeA)
		dir, st := handoffStateDir(t, stateDevice)
		if stateDevice == "" {
			// 本机 device 未知：靠「本机上次上传的版本在服务端记录的 device_id」兜底，
			// 桩服务端版本表里 ver_B1 由 dev_B 上传。
			hs.versions = append(hs.versions, Version{ID: "ver_B1", Size: int64(len(contentB)), ContentHash: hashFileHex(contentB), DeviceID: "dev_B", CreatedAt: "2026-11-27T19:30:00Z"})
		}
		var buf bytes.Buffer
		s := handoffSyncer(t, hs, st, &buf)
		path := handoffLocalFile(t, dir)
		return hs, s, path
	}

	cases := []struct {
		name         string
		policy       string
		serverDevice string // 服务端当前版本的 device_id
		stateDevice  string // B 机 state.json 记录的本机 device_id（""=未知，走兜底）
		ownDevice    string // 本次上传时服务端会给 B 打的设备标记
		wantAction   string
		wantRetries  int // complete 总次数
		wantPending  bool
	}{
		{
			name: "handoff+跨设备: 不重试, 写 pending", policy: PolicyHandoff,
			serverDevice: "dev_A", stateDevice: "dev_B", ownDevice: "dev_B",
			wantAction: "handoff", wantRetries: 1, wantPending: true,
		},
		{
			name: "handoff+同设备: lww 重试一次", policy: PolicyHandoff,
			serverDevice: "dev_B", stateDevice: "dev_B", ownDevice: "dev_B",
			wantAction: "uploaded", wantRetries: 2, wantPending: false,
		},
		{
			name: "handoff+本机未知兜底: 版本表认出异设备, 写 pending", policy: PolicyHandoff,
			serverDevice: "dev_A", stateDevice: "", ownDevice: "dev_B",
			wantAction: "handoff", wantRetries: 1, wantPending: true,
		},
		{
			name: "lww策略+跨设备: 旧行为直接覆盖", policy: PolicyLWW,
			serverDevice: "dev_A", stateDevice: "dev_B", ownDevice: "dev_B",
			wantAction: "uploaded", wantRetries: 2, wantPending: false,
		},
		{
			name: "keep_both策略+跨设备: 旧行为不覆盖", policy: PolicyKeepBoth,
			serverDevice: "dev_A", stateDevice: "dev_B", ownDevice: "dev_B",
			wantAction: "failed", wantRetries: 1, wantPending: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hs, s, path := newCase(t, c.policy, c.serverDevice, c.ownDevice, c.stateDevice)
			target := Target{ID: "er", RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/ER/ER0000.sl2", Mode: ModeSingleFile, ConflictPolicy: c.policy}

			out := s.SyncFile(context.Background(), target, "ER0000.sl2", path, false)

			if out.Action != c.wantAction {
				t.Errorf("Action = %s，期望 %s（err=%v）", out.Action, c.wantAction, out.Err)
			}
			if got := hs.completeCount(); got != c.wantRetries {
				t.Errorf("complete 次数 = %d，期望 %d", got, c.wantRetries)
			}
			// 远端 current 不被静默顶掉：跨设备 pending 时必须仍是 ver_A1。
			if c.wantPending {
				hs.mu.Lock()
				cur := hs.currentVer
				hs.mu.Unlock()
				if cur != verA1 {
					t.Errorf("远端 current 被改动：=%s，期望仍是 %s", cur, verA1)
				}
			}

			rec := s.state.Target("er")
			p, ok := rec.Pending["ER0000.sl2"]
			if ok != c.wantPending {
				t.Fatalf("pending 存在 = %t，期望 %t", ok, c.wantPending)
			}
			if !c.wantPending {
				return
			}
			if p.RemoteVersionID != verA1 || p.RemoteDevice != "dev_A" {
				t.Errorf("pending = %+v，期望远端 %s/dev_A", p, verA1)
			}
			if p.DetectedAt <= 0 {
				t.Errorf("pending.detected_at 未记录: %+v", p)
			}
			if p.ObjectID != "obj_1" {
				t.Errorf("pending.object_id = %q，期望 obj_1", p.ObjectID)
			}
			// pending 必须真的落了盘：进程重启（重新 LoadState）后状态不丢。
			dir := filepath.Dir(s.state.path)
			again, err := LoadState(dir)
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := again.Target("er").Pending["ER0000.sl2"]; !ok {
				t.Error("重启（重新加载 state.json）后 pending 丢失")
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 3. resolve 三种处置。
// ---------------------------------------------------------------------------

// resolveFixture 建一个带 pending 的环境：服务端 current = ver_A1（A 机内容），
// 本地文件是 B 机的旧档，state 里有 pending 记录。
func resolveFixture(t *testing.T) (*handoffServer, *Syncer, string, string) {
	t.Helper()
	hs := newHandoffServer(t)
	hs.uploadDevice = "dev_B"
	hs.setState(verA1, "dev_A", contentA, timeA)
	dir, st := handoffStateDir(t, "dev_B")
	path := handoffLocalFile(t, dir)

	rec := st.Target("er")
	rec.Pending = map[string]PendingConflict{
		"ER0000.sl2": {
			ObjectID:        "obj_1",
			RemoteVersionID: verA1,
			RemoteDevice:    "dev_A",
			RemoteSize:      int64(len(contentA)),
			RemoteCreatedAt: timeA,
			DetectedAt:      NowMillis(time.Now().Add(-time.Hour)),
		},
	}
	st.PutTarget("er", *rec)
	if err := st.Save(); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	s := handoffSyncer(t, hs, st, &buf)
	return hs, s, dir, path
}

func TestResolveKeepRemote(t *testing.T) {
	hs, s, _, path := resolveFixture(t)
	target := Target{ID: "er", LocalPath: path, RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/ER/ER0000.sl2", Mode: ModeSingleFile}

	out, err := s.ResolvePending(context.Background(), target, "ER0000.sl2", KeepRemote)
	if err != nil {
		t.Fatalf("resolve remote 失败: %v", err)
	}
	if out.Action != "resolved" {
		t.Errorf("Action = %s，期望 resolved", out.Action)
	}
	// 本地文件被替换成云端内容，且哈希校验通过。
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != contentA {
		t.Errorf("本地文件内容 = %q，期望云端内容 %q", raw, contentA)
	}
	if hs.downloads != 1 {
		t.Errorf("下载次数 = %d，期望 1", hs.downloads)
	}
	rec := s.state.Target("er")
	f := rec.Files["ER0000.sl2"]
	if f.VersionID != verA1 || f.ObjectID != "obj_1" {
		t.Errorf("文件记录 = %+v，期望指向远端版本 %s", f, verA1)
	}
	if f.Hash != hashFileHex(contentA) {
		t.Errorf("文件记录哈希 = %q，与远端内容不一致", f.Hash)
	}
	if _, ok := rec.Pending["ER0000.sl2"]; ok {
		t.Error("resolve 后 pending 应清除")
	}
}

func TestResolveKeepLocal(t *testing.T) {
	hs, s, _, path := resolveFixture(t)
	target := Target{ID: "er", LocalPath: path, RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/ER/ER0000.sl2", Mode: ModeSingleFile}

	out, err := s.ResolvePending(context.Background(), target, "ER0000.sl2", KeepLocal)
	if err != nil {
		t.Fatalf("resolve local 失败: %v", err)
	}
	if out.Action != "resolved" {
		t.Errorf("Action = %s，期望 resolved", out.Action)
	}
	// 以远端 current 为 base 重传：旧版（A 的）进历史，新的 current 是 B 的版本。
	if got := hs.completeCount(); got != 1 {
		t.Errorf("complete 次数 = %d，期望 1", got)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != contentB2 {
		t.Errorf("本地文件应保持不动，实际 %q", raw)
	}
	rec := s.state.Target("er")
	f := rec.Files["ER0000.sl2"]
	if f.ObjectID != "obj_1" || f.VersionID == verA1 || f.Hash != hashFileHex(contentB2) {
		t.Errorf("文件记录 = %+v，期望以远端为基线重传后的新版本", f)
	}
	if _, ok := rec.Pending["ER0000.sl2"]; ok {
		t.Error("resolve 后 pending 应清除")
	}
	hs.mu.Lock()
	cur := hs.currentVer
	hs.mu.Unlock()
	if cur == verA1 {
		t.Error("服务端 current 应指向重传的新版本")
	}
}

func TestResolveKeepBoth(t *testing.T) {
	hs, s, dir, path := resolveFixture(t)
	target := Target{ID: "er", LocalPath: path, RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/ER/ER0000.sl2", Mode: ModeSingleFile}

	out, err := s.ResolvePending(context.Background(), target, "ER0000.sl2", KeepBoth)
	if err != nil {
		t.Fatalf("resolve both 失败: %v", err)
	}
	if out.Action != "resolved" {
		t.Errorf("Action = %s，期望 resolved", out.Action)
	}
	// 原名文件仍是本地旧内容，可读。
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != contentB2 {
		t.Errorf("原名文件应保持本地内容，实际 %q", raw)
	}
	// <原名>.local-backup-<yyyyMMdd-HHmmss> 存在且内容是本地旧档。
	matches, _ := filepath.Glob(filepath.Join(dir, "ER0000.sl2.local-backup-*"))
	if len(matches) != 1 {
		t.Fatalf("应恰好生成 1 个 .local-backup 文件，实际 %v", matches)
	}
	backupRaw, err := os.ReadFile(matches[0])
	if err != nil {
		t.Fatal(err)
	}
	if string(backupRaw) != contentB2 {
		t.Errorf("备份文件内容 = %q，期望本地旧档 %q", backupRaw, contentB2)
	}
	stamp := filepath.Base(matches[0])[len("ER0000.sl2.local-backup-"):]
	if len(stamp) != len("20261128-153045") {
		t.Errorf("备份时间戳格式不对: %q", stamp)
	}
	// 文件名只用原名 + 固定标记 + 数字与连字符，不含路径非法字符；
	// 整条路径长度在 Windows MAX_PATH 限制内（验收清单第 4 条）。
	if len([]rune(matches[0])) >= 260 {
		t.Errorf("备份路径长度 = %d，应 < 260", len(matches[0]))
	}
	// 新档按 local 上传（以远端为基线 1 次 complete），pending 清除。
	if got := hs.completeCount(); got != 1 {
		t.Errorf("complete 次数 = %d，期望 1", got)
	}
	rec := s.state.Target("er")
	f := rec.Files["ER0000.sl2"]
	if f.VersionID == verA1 || f.Hash != hashFileHex(contentB2) {
		t.Errorf("文件记录 = %+v，期望重传后的新版本", f)
	}
	if _, ok := rec.Pending["ER0000.sl2"]; ok {
		t.Error("resolve 后 pending 应清除")
	}
}

func TestResolveRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name    string
		hasPend bool
		keep    string
		wantErr bool
	}{
		{"无 pending 直接报错", false, KeepRemote, true},
		{"keep 取值非法", true, "overwrite", true},
		{"keep 留空", true, "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hs := newHandoffServer(t)
			hs.setState(verA1, "dev_A", contentA, timeA)
			dir, st := handoffStateDir(t, "dev_B")
			path := handoffLocalFile(t, dir)
			if c.hasPend {
				rec := st.Target("er")
				rec.Pending = map[string]PendingConflict{
					"ER0000.sl2": {ObjectID: "obj_1", RemoteVersionID: verA1, RemoteDevice: "dev_A", DetectedAt: 1},
				}
				st.PutTarget("er", *rec)
			}
			var buf bytes.Buffer
			s := handoffSyncer(t, hs, st, &buf)
			target := Target{ID: "er", LocalPath: path, RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/ER/ER0000.sl2", Mode: ModeSingleFile}

			_, err := s.ResolvePending(context.Background(), target, "ER0000.sl2", c.keep)
			if (err != nil) != c.wantErr {
				t.Fatalf("err = %v，期望报错 %t", err, c.wantErr)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 4. conflicts 列表（纯状态读，不打网络）。
// ---------------------------------------------------------------------------

func TestListConflicts(t *testing.T) {
	_, st := handoffStateDir(t, "dev_B")
	rec := st.Target("er")
	rec.Pending = map[string]PendingConflict{
		"ER0000.sl2": {
			ObjectID:        "obj_1",
			RemoteVersionID: verA1,
			RemoteDevice:    "dev_A",
			RemoteSize:      42 << 20,
			RemoteCreatedAt: timeA,
			DetectedAt:      NowMillis(time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)),
		},
	}
	st.PutTarget("er", *rec)
	// 第二个目标没有 pending，不应出现在列表里。
	st.PutTarget("docs", TargetRecord{Files: map[string]FileRecord{}})
	// 本机版本时间（P0-4.2 卡片文案「本机是 19:30 的版本」的数据源）。
	rec = st.Target("er")
	rec.Files["ER0000.sl2"] = FileRecord{
		ObjectID:  "obj_1",
		VersionID: verA1,
		SyncedAt:  NowMillis(time.Date(2026, 11, 27, 19, 30, 0, 0, time.UTC)),
	}
	st.PutTarget("er", *rec)

	s := handoffSyncer(t, newHandoffServer(t), st, &bytes.Buffer{})
	got := s.ListConflicts()
	if len(got) != 1 {
		t.Fatalf("conflicts 数量 = %d，期望 1", len(got))
	}
	c := got[0]
	if c.TargetID != "er" || c.Rel != "ER0000.sl2" || c.RemoteDevice != "dev_A" || c.RemoteVersionID != verA1 {
		t.Errorf("conflict = %+v", c)
	}
	if c.RemoteSize != 42<<20 {
		t.Errorf("远端大小 = %d，期望 %d", c.RemoteSize, 42<<20)
	}
	if c.DetectedAt.IsZero() {
		t.Error("DetectedAt 未解析")
	}
	if c.LocalSyncedAt.IsZero() || c.LocalSyncedAt.UTC().Hour() != 19 || c.LocalSyncedAt.UTC().Minute() != 30 {
		t.Errorf("LocalSyncedAt = %v, 期望 2026-11-27 19:30", c.LocalSyncedAt)
	}
}

// ---------------------------------------------------------------------------
// 5. 提示去重：同一 pending 24 小时内只提示一次。
// ---------------------------------------------------------------------------

func TestHandoffNotifyDedup(t *testing.T) {
	hs := newHandoffServer(t)
	hs.setState(verA1, "dev_A", contentA, timeA)
	var buf bytes.Buffer
	s := handoffSyncer(t, hs, nil, &buf)
	base := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return base }
	rec := s.state.Target("er")
	rec.Pending = map[string]PendingConflict{
		"ER0000.sl2": {ObjectID: "obj_1", RemoteVersionID: verA1, RemoteDevice: "dev_A", DetectedAt: NowMillis(base)},
	}
	s.state.PutTarget("er", *rec)

	cases := []struct {
		name     string
		offset   time.Duration
		wantLogs int // 相对调用前新增的提示条数
	}{
		{"首次提示", 0, 1},
		{"24 小时内不重复", 2 * time.Hour, 0},
		{"23 小时 59 分仍不重复", 23*time.Hour + 59*time.Minute, 0},
		{"超过 24 小时再提示", 25 * time.Hour, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			before := strings.Count(buf.String(), "接力")
			s.now = func() time.Time { return base.Add(c.offset) }
			s.notifyHandoff("er", "ER0000.sl2")
			if got := strings.Count(buf.String(), "接力") - before; got != c.wantLogs {
				t.Errorf("提示新增 %d 条，期望 %d（日志 %q）", got, c.wantLogs, buf.String())
			}
		})
	}
	// LastNotifiedAt 已随最后一次提示落盘。
	dir := filepath.Dir(s.state.path)
	again, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if again.Target("er").Pending["ER0000.sl2"].LastNotifiedAt == 0 {
		t.Error("last_notified_at 未落盘")
	}
}

// TestSyncFileRedetectKeepsNotifyDedup 走完整重检测路径：pending 已存在且提示过，
// 本轮 once 再次撞到同一远端版本时不得重复提示——修复前冲突处理每轮用全新
// PendingConflict 覆盖 pending，LastNotifiedAt 归零导致 24 小时去重失效。
func TestSyncFileRedetectKeepsNotifyDedup(t *testing.T) {
	hs := newHandoffServer(t)
	hs.uploadDevice = "dev_B"
	hs.setState(verA1, "dev_A", contentA, timeA)
	dir, st := handoffStateDir(t, "dev_B")
	base := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
	prev := base.Add(-2 * time.Hour)
	rec := st.Target("er")
	rec.Pending = map[string]PendingConflict{
		"ER0000.sl2": {
			ObjectID: "obj_1", RemoteVersionID: verA1, RemoteDevice: "dev_A",
			DetectedAt: NowMillis(prev), LastNotifiedAt: NowMillis(prev),
		},
	}
	st.PutTarget("er", *rec)
	var buf bytes.Buffer
	s := handoffSyncer(t, hs, st, &buf)
	s.now = func() time.Time { return base }
	path := handoffLocalFile(t, dir)
	target := Target{ID: "er", RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/ER/ER0000.sl2", Mode: ModeSingleFile, ConflictPolicy: PolicyHandoff}

	out := s.SyncFile(context.Background(), target, "ER0000.sl2", path, false)
	if out.Action != "handoff" {
		t.Fatalf("Action = %s，期望 handoff", out.Action)
	}
	if got := strings.Count(buf.String(), "接力："); got != 0 {
		t.Errorf("同一接力 24h 内不应重复提示，实际提示 %d 次（日志 %q）", got, buf.String())
	}
	if got := st.Target("er").Pending["ER0000.sl2"].LastNotifiedAt; got != NowMillis(prev) {
		t.Errorf("LastNotifiedAt 被抹掉: got %d, want %d", got, NowMillis(prev))
	}
}

// ---------------------------------------------------------------------------
// 6. changelog 拉取与游标。
// ---------------------------------------------------------------------------

func TestPullChangelogAdvancesCursor(t *testing.T) {
	hs := newHandoffServer(t)
	var buf bytes.Buffer
	s := handoffSyncer(t, hs, nil, &buf)

	s.PullChangelog(context.Background())
	hs.mu.Lock()
	reqs := append([]string{}, hs.changelogReq...)
	hs.mu.Unlock()
	if len(reqs) != 1 || reqs[0] != "0" {
		t.Errorf("首次拉取应带 since=0，实际 %v", reqs)
	}
	if s.state.ChangelogSeq != 7 {
		t.Fatalf("游标应推进到 7，实际 %d", s.state.ChangelogSeq)
	}
	dir := filepath.Dir(s.state.path)
	again, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	if again.ChangelogSeq != 7 {
		t.Errorf("游标未落盘: %d", again.ChangelogSeq)
	}

	s.PullChangelog(context.Background())
	hs.mu.Lock()
	reqs = append([]string{}, hs.changelogReq...)
	hs.mu.Unlock()
	if len(reqs) != 2 || reqs[1] != "7" {
		t.Errorf("第二次拉取应带 since=7，实际 %v", reqs)
	}
}

func TestMaybePullChangelogPrefetch(t *testing.T) {
	cases := []struct {
		name       string
		lastPull   time.Duration // 距上次拉取的时间；<0 表示从未拉过
		gameActive bool
		wantPull   bool
	}{
		{"游戏未运行, 首次预取", -1, false, true},
		{"刚拉过 1 分钟, 不重复", 1 * time.Minute, false, false},
		{"距上次 6 分钟, 预取", 6 * time.Minute, false, true},
		{"游戏运行中, 不预取", -1, true, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hs := newHandoffServer(t)
			var buf bytes.Buffer
			s := handoffSyncer(t, hs, nil, &buf)
			now := time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)
			if c.lastPull >= 0 {
				s.lastPullAt = now.Add(-c.lastPull)
			} else {
				s.lastPullAt = time.Time{}
			}
			s.maybePullChangelog(context.Background(), now, c.gameActive)
			hs.mu.Lock()
			n := len(hs.changelogReq)
			hs.mu.Unlock()
			if (n > 0) != c.wantPull {
				t.Errorf("changelog 拉取次数 = %d，期望拉取 %t", n, c.wantPull)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 7. 游戏退出唤醒。
// ---------------------------------------------------------------------------

func TestCheckGameExitsWakesWithinInterval(t *testing.T) {
	cases := []struct {
		name       string
		marked     bool // 目标上一轮被标记为「游戏运行中」
		processRun bool // 本轮进程检测结果
		wantWake   bool
	}{
		{"游戏退出, 立即唤醒", true, false, true},
		{"游戏仍在运行, 不唤醒", true, true, false},
		{"上一轮就没在运行, 不唤醒", false, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			hs := newHandoffServer(t)
			var buf bytes.Buffer
			s := handoffSyncer(t, hs, nil, &buf)
			if c.marked {
				s.gameRunning["er"] = []string{"Game.exe"}
			}
			ran := false
			s.gameProcessCheck = func(names []string) bool {
				ran = true
				return c.processRun
			}
			got := s.checkGameExits()
			if got != c.wantWake {
				t.Errorf("唤醒 = %t，期望 %t", got, c.wantWake)
			}
			if c.marked != ran {
				t.Errorf("进程检测调用 = %t，期望 %t", ran, c.marked)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// 8. .local-backup 文件不进扫描。
// ---------------------------------------------------------------------------

func TestIgnoredLocalBackupFiles(t *testing.T) {
	tgt := Target{ID: "er", Mode: ModeMirrorDir}
	cases := []struct {
		name    string
		file    string
		ignored bool
	}{
		{"keep=both 生成的备份文件", "ER0000.sl2.local-backup-20261128-153045", true},
		{"普通存档不受影响", "ER0000.sl2", false},
		{"临时文件照旧忽略", "ER0000.sl2.tmp", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := ignored(tgt, c.file); got != c.ignored {
				t.Errorf("ignored(%q) = %t，期望 %t", c.file, got, c.ignored)
			}
		})
	}
}

// 同设备连续 10 次写盘：0 次 pending、每轮都正常上传（验收清单第 3 条）。
// 服务端桩在 complete 成功时推进 current，所以下一轮的基线永远命中，不产生 409。
func TestSameDeviceTenWritesNoPending(t *testing.T) {
	hs := newHandoffServer(t)
	hs.uploadDevice = "dev_B"
	dir, st := handoffStateDir(t, "dev_B")
	// 首轮：桩服务端已布置 ver_A1（由 dev_B 传过）→ 基线冲突但同设备 → lww 重试。
	hs.setState(verA1, "dev_B", contentA, timeA)

	var buf bytes.Buffer
	s := handoffSyncer(t, hs, st, &buf)
	target := Target{ID: "er", RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/ER/ER0000.sl2", Mode: ModeSingleFile, ConflictPolicy: PolicyHandoff}
	path := handoffLocalFile(t, dir)

	for i := 0; i < 10; i++ {
		content := fmt.Sprintf("B save %d", i)
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		out := s.SyncFile(context.Background(), target, "ER0000.sl2", path, false)
		if out.Action != "uploaded" {
			t.Fatalf("第 %d 轮 Action = %s（err=%v），期望 uploaded", i+1, out.Action, out.Err)
		}
	}
	if got := s.state.Target("er").Pending["ER0000.sl2"]; got != (PendingConflict{}) {
		t.Errorf("同设备写盘不应产生 pending: %+v", got)
	}
	if n := len(s.state.Targets["er"].Pending); n != 0 {
		t.Errorf("pending 数量 = %d，期望 0", n)
	}
	hs.mu.Lock()
	versions := len(hs.versions)
	hs.mu.Unlock()
	// 桩里预置 1 个 + 首轮冲突后 lww 重试 1 个 + 后续 9 轮各 1 个 = 11。
	if versions < 10 {
		t.Errorf("服务端版本数 = %d，期望 ≥10", versions)
	}
}
