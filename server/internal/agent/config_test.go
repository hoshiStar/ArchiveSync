package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadConfigDefaults(t *testing.T) {
	// Windows 的临时目录形如 C:\Users\...，直接拼进 JSON 字符串会让 \U 变成
	// 非法转义（macOS/Linux 的 /tmp/... 碰不到这个问题）。用 json.Marshal 转义。
	rawPath, err := json.Marshal(filepath.Join(t.TempDir(), "ER0000.sl2"))
	if err != nil {
		t.Fatal(err)
	}
	p := writeConfig(t, `{
  "server": {"base_url": "http://127.0.0.1:8080/", "token": "tok"},
  "targets": [
    {"id": "er", "local_path": `+string(rawPath)+`,
     "remote_folder_id": "31ef3d10-8c82-55bb-9e79-0a4726c265ac",
     "remote_logical_path": "/GameSaves/EldenRing/ER0000.sl2", "mode": "single_file"}
  ]
}`)
	cfg, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.PollInterval().Seconds(); got != 1 {
		t.Fatalf("默认轮询应为 1s，实际 %v", got)
	}
	if got := cfg.Debounce().Seconds(); got != 3 {
		t.Fatalf("默认静默期应为 3s，实际 %v", got)
	}
	target := cfg.Targets[0]
	if target.Policy() != PolicyLWW {
		t.Fatalf("空 conflict_policy 应默认 lww，实际 %s", target.Policy())
	}
	if !filepath.IsAbs(target.LocalPath) {
		t.Fatalf("local_path 应转成绝对路径，实际 %s", target.LocalPath)
	}
	if tok, err := cfg.Token(p); err != nil || tok != "tok" {
		t.Fatalf("令牌应取配置里的值，实际 %q %v", tok, err)
	}
}

func TestLoadConfigRejectsBadInput(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"缺 base_url", `{"server":{},"targets":[{"id":"a","local_path":"/tmp/a","remote_folder_id":"f","remote_logical_path":"/A"}]}`, "base_url"},
		{"缺目标", `{"server":{"base_url":"http://x"},"targets":[]}`, "targets"},
		{"缺 folder", `{"server":{"base_url":"http://x"},"targets":[{"id":"a","local_path":"/tmp/a","remote_logical_path":"/A"}]}`, "remote_folder_id"},
		{"坏 mode", `{"server":{"base_url":"http://x"},"targets":[{"id":"a","local_path":"/tmp/a","remote_folder_id":"f","remote_logical_path":"/A","mode":"whatever"}]}`, "mode"},
		{"坏策略", `{"server":{"base_url":"http://x"},"targets":[{"id":"a","local_path":"/tmp/a","remote_folder_id":"f","remote_logical_path":"/A","conflict_policy":"mine"}]}`, "conflict_policy"},
		{"坏 kind", `{"server":{"base_url":"http://x"},"targets":[{"id":"a","local_path":"/tmp/a","remote_folder_id":"f","remote_logical_path":"/A","kind":"movie"}]}`, "kind"},
		{"坏 retention", `{"server":{"base_url":"http://x"},"targets":[{"id":"a","local_path":"/tmp/a","remote_folder_id":"f","remote_logical_path":"/A","retention":"forever"}]}`, "retention"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := LoadConfig(writeConfig(t, c.body))
			if err == nil {
				t.Fatalf("应当报错（%s）", c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("错误信息应提到 %q，实际 %v", c.want, err)
			}
		})
	}
}

func TestLoadConfigAcceptsBOM(t *testing.T) {
	// Windows 记事本与 PowerShell 5.1 的 Set-Content -Encoding UTF8 会写 BOM。
	// 不剥离的话用户照文档写了个 JSON 却启动不了，报错还是一句看不懂的 \ufeff。
	body := "\ufeff" + `{
  "server": {"base_url": "http://127.0.0.1:8080/", "token": "tok"},
  "targets": [
    {"id": "er", "local_path": "/tmp/ER0000.sl2",
     "remote_folder_id": "f", "remote_logical_path": "/GameSaves/EldenRing/ER0000.sl2"}
  ]
}`
	cfg, err := LoadConfig(writeConfig(t, body))
	if err != nil {
		t.Fatalf("带 BOM 的配置应能解析，实际 %v", err)
	}
	if len(cfg.Targets) != 1 || cfg.Targets[0].ID != "er" {
		t.Fatalf("目标解析错误: %+v", cfg.Targets)
	}
}

func TestPathsResolveAgainstConfigDirNotCwd(t *testing.T) {
	// 同一份配置被双击 exe、计划任务、服务、或手动 cd 到别处运行时，cwd 各不相同。
	// 相对路径若按 cwd 解析，每次落到的 state.json 不同，agent 就认不出
	// 「这个存档我同步过」，会把同一份存档当新对象重传。这里固定断言：
	// 相对路径一律相对配置文件所在目录。
	cfgPath := writeConfig(t, `{
  "server": {"base_url": "http://127.0.0.1:8080/", "token": "tok"},
  "state_dir": ".state",
  "targets": [
    {"id": "er", "local_path": "saves/ER0000.sl2",
     "remote_folder_id": "f", "remote_logical_path": "/A", "mode": "single_file"}
  ]
}`)
	cfgDir := filepath.Dir(cfgPath)

	// 故意换一个不相关的工作目录，模拟「从别处启动」。
	origWd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWd) })

	cfg, err := LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	wantLocal := filepath.Join(cfgDir, "saves", "ER0000.sl2")
	if got := cfg.Targets[0].LocalPath; got != wantLocal {
		t.Fatalf("local_path 应按配置目录解析\n  期望 %s\n  实际 %s", wantLocal, got)
	}

	stateDir, err := cfg.StateDirPath(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	wantState := filepath.Join(cfgDir, ".state")
	if stateDir != wantState {
		t.Fatalf("state_dir 应按配置目录解析\n  期望 %s\n  实际 %s", wantState, stateDir)
	}

	// 没写 state_dir 时也应落在配置文件同目录，且不受 cwd 影响。
	noStatePath := writeConfig(t, `{
  "server": {"base_url": "http://x", "token": "t"},
  "targets": [{"id":"a","local_path":"a.sav","remote_folder_id":"f","remote_logical_path":"/A"}]
}`)
	cfg2, err := LoadConfig(noStatePath)
	if err != nil {
		t.Fatal(err)
	}
	stateDir2, err := cfg2.StateDirPath(noStatePath)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Dir(noStatePath); stateDir2 != want {
		t.Fatalf("缺省 state_dir 应为配置目录\n  期望 %s\n  实际 %s", want, stateDir2)
	}
}

func TestStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	rec := s.Target("er")
	rec.Files["ER0000.sl2"] = FileRecord{ObjectID: "obj_1", VersionID: "ver_1", Hash: "abc", Size: 3}
	s.PutTarget("er", *rec)
	if err := s.Save(); err != nil {
		t.Fatal(err)
	}

	again, err := LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := again.Target("er").Files["ER0000.sl2"]
	if f.ObjectID != "obj_1" || f.Hash != "abc" || f.Size != 3 {
		t.Fatalf("状态应原样读回，实际 %+v", f)
	}
}

func TestTargetKindRetentionDefaults(t *testing.T) {
	// P0-2.3：旧 config.json 没有 kind/retention 字段，加载后按映射方式推导，
	// 行为与没有这两个字段时完全一致（默认推导，不改写盘逻辑）。
	cases := []struct {
		name         string
		mode         string
		kind         string
		retention    string
		conflict     string
		wantKind     string
		wantRetentn  string
		wantFolderCP string // 首次 PUT /folders 应带的 conflict_policy
	}{
		{"旧配置单文件目标→save/tiered", ModeSingleFile, "", "", "", KindSave, RetentionTiered, PolicyHandoff},
		{"旧配置目录目标→doc/count", ModeMirrorDir, "", "", "", KindDoc, RetentionCount, PolicyKeepBoth},
		{"mode 空按目录→doc/count", "", "", "", "", KindDoc, RetentionCount, PolicyKeepBoth},
		{"显式 kind=save 空推导 tiered", ModeMirrorDir, KindSave, "", "", KindSave, RetentionTiered, PolicyHandoff},
		{"显式 kind=doc 空推导 count", ModeSingleFile, KindDoc, "", "", KindDoc, RetentionCount, PolicyKeepBoth},
		{"显式 retention 覆盖推导", ModeSingleFile, "", RetentionCount, "", KindSave, RetentionCount, PolicyHandoff},
		{"显式 lww 保持不下发默认", ModeMirrorDir, "", "", PolicyLWW, KindDoc, RetentionCount, PolicyLWW},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tg := Target{Mode: c.mode, Kind: c.kind, Retention: c.retention, ConflictPolicy: c.conflict}
			if got := tg.TargetKind(); got != c.wantKind {
				t.Errorf("TargetKind() = %s，期望 %s", got, c.wantKind)
			}
			if got := tg.TargetRetention(); got != c.wantRetentn {
				t.Errorf("TargetRetention() = %s，期望 %s", got, c.wantRetentn)
			}
			if got := tg.FolderConflictPolicy(); got != c.wantFolderCP {
				t.Errorf("FolderConflictPolicy() = %s，期望 %s", got, c.wantFolderCP)
			}
		})
	}
}

func TestNormalizeHash(t *testing.T) {
	if got := normalizeHash("SHA256:ABC123"); got != "abc123" {
		t.Fatalf("应剥前缀并转小写，实际 %s", got)
	}
}

// TestPreviousBaseURLBackwardCompat（P1-1.2）：server.previous_base_url 新字段
// 对旧配置的行为——旧 config 无该字段时加载为空、行为不变；写盘后原值保留。
func TestPreviousBaseURLBackwardCompat(t *testing.T) {
	// 旧配置（P1-1.2 之前）没有 previous_base_url 字段：照常加载，值为空。
	// local_path 用真实临时路径（json.Marshal 转义，避免 Windows 路径反斜杠问题）。
	rawPath, err := json.Marshal(filepath.Join(t.TempDir(), "ER0000.sl2"))
	if err != nil {
		t.Fatal(err)
	}
	old := writeConfig(t, `{
  "server": {
    "base_url": "https://192.168.1.10:8443",
    "token": "t"
  },
  "targets": [{
    "id": "tgt-1",
    "local_path": `+string(rawPath)+`,
    "remote_folder_id": "f1",
    "remote_logical_path": "/GameSaves/A",
    "mode": "mirror_dir"
  }]
}`)
	cfg, err := LoadConfig(old)
	if err != nil {
		t.Fatalf("旧配置应照常加载: %v", err)
	}
	if cfg.Server.PreviousBaseURL != "" {
		t.Fatalf("旧配置 previous_base_url 应为空，实际 %q", cfg.Server.PreviousBaseURL)
	}
	if cfg.Server.BaseURL != "https://192.168.1.10:8443" {
		t.Fatalf("base_url 应保持不变，实际 %q", cfg.Server.BaseURL)
	}

	// 写入 previous_base_url 后原值随 SaveConfig/LoadConfig 往返保留。
	cfg.Server.PreviousBaseURL = "https://192.168.1.10:8443"
	cfg.Server.BaseURL = "https://game-pc.example.com:8443"
	if err := SaveConfig(old, cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	reloaded, err := LoadConfig(old)
	if err != nil {
		t.Fatalf("重载: %v", err)
	}
	if reloaded.Server.BaseURL != "https://game-pc.example.com:8443" ||
		reloaded.Server.PreviousBaseURL != "https://192.168.1.10:8443" {
		t.Fatalf("往返后 base_url/previous_base_url 应保留，实际 %q / %q",
			reloaded.Server.BaseURL, reloaded.Server.PreviousBaseURL)
	}

	// 清空后（切回局域网地址）落盘不再输出该字段（omitempty），旧客户端可读。
	reloaded.Server.PreviousBaseURL = ""
	if err := SaveConfig(old, reloaded); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	raw, _ := os.ReadFile(old)
	if strings.Contains(string(raw), "previous_base_url") {
		t.Fatalf("空值不应输出 previous_base_url 字段: %s", raw)
	}
}
