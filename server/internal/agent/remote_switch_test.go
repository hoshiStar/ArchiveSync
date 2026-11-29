package agent

// P1-1.2：远程向导切换 base_url（局域网 → 魔术域名地址）后，agent 首轮
// 不重传文件的验证。
//
// 机制：对象身份由 target ID + 本地内容哈希决定（state.json 缓存），base_url
// 只决定打哪个服务端。向导 apply 只改 server.base_url / previous_base_url，
// targets 原样保留，state 目录不变 —— 新循环认得「这个存档我同步过」，
// 直接 skipped，0 次上传。
//
// 服务端用两个 captureServer 桩（局域网一个、远程一个），第二轮只断言
// 远程桩 0 次上传。

import (
	"bytes"
	"context"
	"log"
	"os"
	"path/filepath"
	"testing"
)

func TestSwitchBaseURLNoReupload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ER0000.sl2")
	if err := os.WriteFile(path, []byte("save!!"), 0o644); err != nil {
		t.Fatal(err)
	}

	lanSrv := newCaptureServer(t, false)
	remoteSrv := newCaptureServer(t, false)

	// state 与 target 在两轮之间完全共享（对应向导 apply 只改 base_url）。
	stateDir := t.TempDir()
	st, err := LoadState(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	target := Target{
		ID:                "er",
		RemoteFolderID:    "f1",
		RemoteLogicalPath: "/GameSaves/ER/ER0000.sl2",
		Mode:              ModeSingleFile,
	}

	// 第 1 轮：局域网地址，正常上传一次。
	var buf bytes.Buffer
	lan := NewSyncer(&Config{}, NewClient(lanSrv.srv.URL, "tok"), st, log.New(&buf, "", 0))
	out := lan.SyncFile(context.Background(), target, "ER0000.sl2", path, false)
	if out.Err != nil || out.Action != "uploaded" {
		t.Fatalf("第 1 轮应 uploaded，实际 %+v", out)
	}
	if lanSrv.completes != 1 {
		t.Fatalf("局域网桩 complete 应 1 次，实际 %d", lanSrv.completes)
	}

	// 第 2 轮：换到「远程」服务端（另一个 base_url），同一份 state。
	// 对应 OnConfigSaved 重载后的新同步循环。
	remote := NewSyncer(&Config{}, NewClient(remoteSrv.srv.URL, "tok"), st, log.New(&buf, "", 0))
	out2 := remote.SyncFile(context.Background(), target, "ER0000.sl2", path, false)
	if out2.Err != nil {
		t.Fatalf("第 2 轮不应报错: %v", out2.Err)
	}
	if out2.Action != "skipped" {
		t.Fatalf("换 base_url 后首轮应 skipped（不重传），实际 %q", out2.Action)
	}
	if remoteSrv.completes != 0 {
		t.Fatalf("远程桩不应有任何上传，实际 %d 次", remoteSrv.completes)
	}
}
