package agent

import (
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
	p := writeConfig(t, `{
  "server": {"base_url": "http://127.0.0.1:8080/", "token": "tok"},
  "targets": [
    {"id": "er", "local_path": "`+t.TempDir()+`/ER0000.sl2",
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

func TestNormalizeHash(t *testing.T) {
	if got := normalizeHash("SHA256:ABC123"); got != "abc123" {
		t.Fatalf("应剥前缀并转小写，实际 %s", got)
	}
}
