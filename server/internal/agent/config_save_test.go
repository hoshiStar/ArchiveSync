package agent

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// saveHelperRead 读文件并断言存在。
func saveHelperRead(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", path, err)
	}
	return raw
}

func saveHelperConfig(t *testing.T) (*Config, string) {
	t.Helper()
	c := &Config{}
	c.Server.BaseURL = "https://sync.example.com"
	c.Server.Token = "tok"
	tg := Target{ID: "t1", LocalPath: "/save/er", RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/EldenRing"}
	c.Targets = []Target{tg}
	return c, "t1"
}

// TestSaveConfigAtomicWrite 覆盖任务卡 P0-1.3 第 5 条：
// config.json.tmp → fsync → rename；写前备份 .bak；权限 0600。
func TestSaveConfigAtomicWrite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("权限断言只在 POSIX 文件系统上有意义")
	}
	t.Run("新建写入", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		c, _ := saveHelperConfig(t)
		if err := SaveConfig(path, c); err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}
		got, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("LoadConfig: %v", err)
		}
		if got.Server.BaseURL != c.Server.BaseURL || len(got.Targets) != 1 {
			t.Fatalf("往返内容不一致: %+v", got)
		}
		if _, err := os.Stat(path + ".tmp"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("成功写入后不应残留 .tmp: %v", err)
		}
		if _, err := os.Stat(path + ".bak"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("首次写入不应产生 .bak: %v", err)
		}
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("config.json 权限 = %o，要 0600", st.Mode().Perm())
		}
	})

	t.Run("覆盖旧配置产生bak", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		old := []byte(`{"server":{"base_url":"https://old.example.com","token":"tok-old"},"targets":[{"id":"old","local_path":"/save/old","remote_folder_id":"f-old","remote_logical_path":"/GameSaves/Old"}]}`)
		if err := os.WriteFile(path, old, 0o600); err != nil {
			t.Fatal(err)
		}
		c, _ := saveHelperConfig(t)
		if err := SaveConfig(path, c); err != nil {
			t.Fatalf("SaveConfig: %v", err)
		}
		if bak := saveHelperRead(t, path+".bak"); string(bak) != string(old) {
			t.Fatalf(".bak 应保留旧配置原文，got %s", bak)
		}
		if raw := saveHelperRead(t, path); strings.Contains(string(raw), "old.example.com") {
			t.Fatalf("正式配置应是新内容，got %s", raw)
		}
	})

	t.Run("写中断后旧配置仍可用", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		old := []byte(`{"server":{"base_url":"https://old.example.com","token":"tok-old"},"targets":[{"id":"old","local_path":"/save/old","remote_folder_id":"f-old","remote_logical_path":"/GameSaves/Old"}]}`)
		if err := os.WriteFile(path, old, 0o600); err != nil {
			t.Fatal(err)
		}
		c, _ := saveHelperConfig(t)
		hooks := saveHooks{beforeRename: func() error { return errors.New("模拟 kill") }}
		if err := saveConfig(path, c, hooks); err == nil {
			t.Fatal("注入 rename 前失败后应返回错误")
		}
		// 旧配置原文未动，仍可加载。
		if raw := saveHelperRead(t, path); string(raw) != string(old) {
			t.Fatalf("中断后 config.json 被改动，got %s", raw)
		}
		if got, err := LoadConfig(path); err != nil || got.Server.BaseURL != "https://old.example.com" {
			t.Fatalf("中断后旧配置不可用: cfg=%+v err=%v", got, err)
		}
		// .tmp 可以残留（模拟 kill 无法清理），但绝不能被当成正式配置读出来。
		if got, err := LoadConfig(path); err == nil && got.Server.BaseURL == "https://sync.example.com" {
			t.Fatal(".tmp 内容泄漏成了正式配置")
		}
		// 下一次成功写入应把 .tmp 清掉（rename 消费它）。
		if err := SaveConfig(path, c); err != nil {
			t.Fatalf("重试 SaveConfig: %v", err)
		}
		if _, err := os.Stat(path + ".tmp"); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("成功写入后 .tmp 仍残留: %v", err)
		}
		if got, err := LoadConfig(path); err != nil || got.Server.BaseURL != "https://sync.example.com" {
			t.Fatalf("重试后新配置不可用: err=%v", err)
		}
	})

	t.Run("tmp文件不参与加载", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "config.json")
		old := []byte(`{"server":{"base_url":"https://old.example.com","token":"tok-old"},"targets":[{"id":"old","local_path":"/save/old","remote_folder_id":"f-old","remote_logical_path":"/GameSaves/Old"}]}`)
		if err := os.WriteFile(path, old, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path+".tmp", []byte("垃圾"), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := LoadConfig(path)
		if err != nil || got.Server.BaseURL != "https://old.example.com" {
			t.Fatalf("加载应只认 config.json: err=%v", err)
		}
	})
}

// TestSaveConfigNewFieldsRoundTrip 覆盖本卡新增字段的持久化：
// kind / retention / tray.autostart（GUI 与 config.json 双向同步的载体）。
func TestSaveConfigNewFieldsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	c, _ := saveHelperConfig(t)
	c.Targets[0].Kind = KindSave
	c.Targets[0].Retention = RetentionTiered
	c.Targets[0].ConflictPolicy = PolicyHandoff
	c.Tray.Autostart = true
	if err := SaveConfig(path, c); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	got, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	tg := got.Targets[0]
	if tg.Kind != KindSave || tg.Retention != RetentionTiered || tg.ConflictPolicy != PolicyHandoff {
		t.Fatalf("新字段未往返: kind=%q retention=%q policy=%q", tg.Kind, tg.Retention, tg.ConflictPolicy)
	}
	if !got.Tray.Autostart {
		t.Fatal("tray.autostart 未往返")
	}
}

// TestLoadConfigKindRetention 覆盖新增枚举的白名单校验与推导。
func TestLoadConfigKindRetention(t *testing.T) {
	write := func(t *testing.T, target string) string {
		t.Helper()
		path := filepath.Join(t.TempDir(), "config.json")
		raw := `{"server":{"base_url":"https://x"},"targets":[` + target + `]}`
		if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	cases := []struct {
		name    string
		target  string
		wantErr string
		check   func(t *testing.T, c *Config)
	}{
		{
			name:   "save/tiered/handoff 合法",
			target: `{"id":"a","local_path":"/x","remote_folder_id":"f","remote_logical_path":"/GameSaves/x","kind":"save","retention":"tiered","conflict_policy":"handoff"}`,
			check: func(t *testing.T, c *Config) {
				if c.Targets[0].TargetKind() != KindSave || c.Targets[0].TargetRetention() != RetentionTiered {
					t.Fatalf("推导错误: %+v", c.Targets[0])
				}
			},
		},
		{
			name:   "空 kind 按 mirror_dir 推导为 doc",
			target: `{"id":"a","local_path":"/x","remote_folder_id":"f","remote_logical_path":"/Docs/x"}`,
			check: func(t *testing.T, c *Config) {
				if c.Targets[0].TargetKind() != KindDoc || c.Targets[0].TargetRetention() != RetentionCount {
					t.Fatalf("默认推导错误: %+v", c.Targets[0])
				}
			},
		},
		{
			name:    "非法 kind",
			target:  `{"id":"a","local_path":"/x","remote_folder_id":"f","remote_logical_path":"/x","kind":"video"}`,
			wantErr: "kind",
		},
		{
			name:    "非法 retention",
			target:  `{"id":"a","local_path":"/x","remote_folder_id":"f","remote_logical_path":"/x","retention":"forever"}`,
			wantErr: "retention",
		},
		{
			name:   "handoff 是合法冲突策略",
			target: `{"id":"a","local_path":"/x","remote_folder_id":"f","remote_logical_path":"/x","conflict_policy":"handoff"}`,
		},
		{
			name:    "非法冲突策略",
			target:  `{"id":"a","local_path":"/x","remote_folder_id":"f","remote_logical_path":"/x","conflict_policy":"overwrite"}`,
			wantErr: "conflict_policy",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := write(t, tc.target)
			c, err := LoadConfig(path)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("期望报错含 %q，got err=%v", tc.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}
			if tc.check != nil {
				tc.check(t, c)
			}
		})
	}
}
