package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"archivesync/server/internal/agent"
)

// captureStdout 截获 cmdRollback 打到 stdout 的内容（成功输出与撤销命令都在这里）。
func captureStdout(fn func() error) (string, error) {
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		return "", err
	}
	os.Stdout = w
	fnErr := fn()
	w.Close()
	os.Stdout = old
	data, _ := io.ReadAll(r)
	return string(data), fnErr
}

func writeRollbackConfig(t *testing.T, dir, baseURL string, pause []string) string {
	t.Helper()
	cfg := map[string]any{
		"server": map[string]any{"base_url": baseURL, "token": "tok"},
		"targets": []map[string]any{{
			"id":                  "demo",
			"local_path":          filepath.Join(dir, "slot1.sav"),
			"remote_folder_id":    "f-1",
			"remote_logical_path": "/GameSaves/Demo/slot1",
			"mode":                "single_file",
			"pause_when_running":  pause,
		}},
	}
	raw, _ := json.Marshal(cfg)
	p := filepath.Join(dir, "config.json")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatalf("写配置失败: %v", err)
	}
	return p
}

// TestRollbackEndToEnd 走完整成功路径：假服务端 → 指针回滚 → 下载 → 哈希校验 →
// 状态落盘 → 打印撤销命令。撤销命令里的 previous_version_id 来自 P0-3.1 契约。
func TestRollbackEndToEnd(t *testing.T) {
	content := []byte("rollback-content-v1\n")
	sum := sha256.Sum256(content)
	wantHash := "sha256:" + hex.EncodeToString(sum[:])

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/objects", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"objects": []map[string]any{
			{"id": "obj_1", "folder_id": "f-1", "logical_path": "/GameSaves/Demo/slot1"},
		}})
	})
	mux.HandleFunc("GET /api/v1/objects/obj_1/versions", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object_id": "obj_1", "current_version_id": "ver_bad", "retained_limit": 5,
			"versions": []map[string]any{
				{"id": "ver_bad", "size": 10, "content_hash": "sha256:bad", "device_id": "dev_x",
					"created_at": "2026-11-28T11:01:00Z", "is_current": true, "checkpoint_kind": "recent"},
				{"id": "ver_t", "size": len(content), "content_hash": wantHash, "device_id": "dev_x",
					"created_at": "2026-11-27T09:00:00Z", "is_current": false, "checkpoint_kind": "manual"},
			},
		})
	})
	mux.HandleFunc("POST /api/v1/objects/obj_1/rollback", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"object":              map[string]any{"id": "obj_1", "current_version_id": "ver_t", "size": len(content), "content_hash": wantHash},
			"restored_from":       "ver_t",
			"previous_version_id": "ver_bad",
		})
	})
	mux.HandleFunc("GET /api/v1/objects/obj_1/content", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(content)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	local := filepath.Join(dir, "slot1.sav")
	if err := os.WriteFile(local, []byte("corrupted!!"), 0o644); err != nil {
		t.Fatalf("写本地坏档失败: %v", err)
	}
	cfgPath := writeRollbackConfig(t, dir, srv.URL, nil)

	out, err := captureStdout(func() error {
		return cmdRollback([]string{"-config", cfgPath, "-target", "demo", "-version", "ver_t"})
	})
	if err != nil {
		t.Fatalf("cmdRollback: %v", err)
	}

	// 本地文件被替换成历史内容。
	got, err := os.ReadFile(local)
	if err != nil {
		t.Fatalf("读本地文件: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("本地内容未恢复：got %q, want %q", got, content)
	}

	// 撤销命令可复制执行：包含 config/target/path 与恢复前版本 ver_bad。
	undo := undoCommand(cfgPath, "demo", "slot1.sav", "ver_bad")
	if !strings.Contains(out, undo) {
		t.Errorf("输出缺撤销命令 %q：\n%s", undo, out)
	}

	// 状态落盘：下一轮不回弹（version_id 指回滚目标，hash 一致）。
	st, err := agent.LoadState(dir)
	if err != nil {
		t.Fatalf("读状态: %v", err)
	}
	rec := st.Target("demo")
	f := rec.Files["slot1.sav"]
	if f.VersionID != "ver_t" || f.Hash == "" {
		t.Errorf("state.json 未记录回滚结果: %+v", f)
	}
}

// TestRollbackGuardRefusesWhileGameRunning：pause_when_running 命中时默认拒绝，
// 退出路径返回错误（main 转成退出码 1），本地文件不动。
// 进程检测用注入点模拟（沙箱/CI 里 ps 不可用；真机行为由 verify-windows.ps1 验收）。
func TestRollbackGuardRefusesWhileGameRunning(t *testing.T) {
	agent.SetProcessProbe(func(names []string) []string { return names })
	t.Cleanup(func() { agent.SetProcessProbe(nil) })

	dir := t.TempDir()
	local := filepath.Join(dir, "slot1.sav")
	if err := os.WriteFile(local, []byte("original"), 0o644); err != nil {
		t.Fatalf("写本地文件: %v", err)
	}
	// base_url 指向不存在的端口：守卫必须在任何网络动作之前拦下。
	cfgPath := writeRollbackConfig(t, dir, "http://127.0.0.1:1", []string{"sleep"})

	out, err := captureStdout(func() error {
		return cmdRollback([]string{"-config", cfgPath, "-target", "demo", "-version", "ver_t"})
	})
	if err == nil {
		t.Fatal("游戏进程在跑时应拒绝回滚，实际 err=nil")
	}
	msg := err.Error()
	if strings.Contains(msg, "\n") {
		t.Errorf("拒绝原因应单行：%q", msg)
	}
	if !strings.Contains(msg, "本地文件未改动") || !strings.Contains(msg, "sleep") {
		t.Errorf("拒绝原因应点名进程并说明本地未改动：%q", msg)
	}
	if got, _ := os.ReadFile(local); string(got) != "original" {
		t.Errorf("本地文件被改动：%q", got)
	}
	if strings.Contains(out, "撤销本次恢复") {
		t.Errorf("拒绝时不应出现撤销命令：%q", out)
	}
	if _, statErr := os.Stat(filepath.Join(dir, "state.json")); !os.IsNotExist(statErr) {
		t.Errorf("拒绝时不应产生状态写盘: %v", statErr)
	}
}
