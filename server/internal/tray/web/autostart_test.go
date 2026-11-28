package web

import (
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"archivesync/server/internal/agent"
	"archivesync/server/internal/discover"
	"archivesync/server/internal/tray"
)

// fakeAutostartReg 是 tray.AutostartRegistrar 的测试替身。regWrites>0 表示系统里有自启项。
type fakeAutostartReg struct {
	regErr      error
	regWrites   int
	unregWrites int
}

func (f *fakeAutostartReg) Registered() (bool, error) {
	return f.regWrites > 0, nil
}
func (f *fakeAutostartReg) Register() error {
	if f.regErr != nil {
		return f.regErr
	}
	f.regWrites++
	return nil
}
func (f *fakeAutostartReg) Unregister() error {
	f.unregWrites++
	f.regWrites = 0
	return nil
}

// TestSubmitSyncsAutostart 覆盖卡内「Submit() 接线：勾选变化即生效」：
// 勾选 → 注册；已注册时取消 → 注销；未注册时取消 → 不动系统；未注入注册器 → 只写配置，不 panic。
func TestSubmitSyncsAutostart(t *testing.T) {
	cases := []struct {
		name        string
		autostart   bool
		withReg     bool
		preReg      int // 预先存在的系统自启项（模拟残留）
		wantReg     int
		wantUnreg   int
		wantCfgAuto bool
	}{
		{"勾选→注册", true, true, 0, 1, 0, true},
		{"已注册时取消勾选→注销", false, true, 1, 0, 1, false},
		{"未注册时取消勾选→不动系统", false, true, 0, 0, 0, false},
		{"无注册器→仅写配置", true, false, 0, 0, 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := makeSaveDir(t, "game")
			cfgPath := filepath.Join(t.TempDir(), "config.json")
			reg := &fakeAutostartReg{regWrites: tc.preReg}
			var auto *tray.Autostart
			if tc.withReg {
				auto = tray.NewAutostart(reg, nil)
			}
			cfg, _, err := Submit(t.Context(), cfgPath, &fakeFolders{}, SubmitRequest{
				BaseURL:    "https://sync.example.com",
				Token:      "t",
				Candidates: []discover.Candidate{cand("Game", dir)},
				Autostart:  tc.autostart,
				Registrar:  auto,
			})
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}
			if cfg.Tray.Autostart != tc.wantCfgAuto {
				t.Fatalf("config tray.autostart = %v，要 %v", cfg.Tray.Autostart, tc.wantCfgAuto)
			}
			if reg.regWrites != tc.wantReg || reg.unregWrites != tc.wantUnreg {
				t.Fatalf("注册/注销次数 = %d/%d，要 %d/%d", reg.regWrites, reg.unregWrites, tc.wantReg, tc.wantUnreg)
			}
		})
	}
}

// TestSubmitAutostartFailureKeepsConfig 注册失败不影响配置落盘与向导成功
// （写系统项失败只影响自启）。
func TestSubmitAutostartFailureKeepsConfig(t *testing.T) {
	dir := makeSaveDir(t, "game")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	auto := tray.NewAutostart(&fakeAutostartReg{regErr: errors.New("只读目录")}, nil)
	if _, _, err := Submit(t.Context(), cfgPath, &fakeFolders{}, SubmitRequest{
		BaseURL:    "https://sync.example.com",
		Token:      "t",
		Candidates: []discover.Candidate{cand("Game", dir)},
		Autostart:  true,
		Registrar:  auto,
	}); err != nil {
		t.Fatalf("自启注册失败不应让 Submit 失败: %v", err)
	}
	got, err := agent.LoadConfig(cfgPath)
	if err != nil || !got.Tray.Autostart {
		t.Fatalf("配置应已落盘且 autostart=true，got %+v, %v", got, err)
	}
	if st := auto.Status(true); st.Error == "" {
		t.Fatal("失败原因应留在状态里供设置页回显")
	}
}

// TestStateAndSubmitReportAutostartStatus 覆盖卡内「设置页复选框增加当前注册状态回显」的接口侧：
// /api/state 返回 autostart_status（已注册 / 未注册 / 失败原因）；注册失败时提交仍 ok。
func TestStateAndSubmitReportAutostartStatus(t *testing.T) {
	var mu sync.Mutex
	var folderCalls []string
	up := newFullUpstream(t, "12345678", &folderCalls, &mu)
	defer up.Close()

	dir := makeSaveDir(t, "game")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	reg := &fakeAutostartReg{regErr: errors.New("LaunchAgents 目录只读")}
	srv := New(Options{
		ConfigPath: cfgPath,
		Platform:   "darwin",
		Scan:       func() ([]discover.Candidate, error) { return []discover.Candidate{cand("Game", dir)}, nil },
		Autostart:  tray.NewAutostart(reg, nil),
	})
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	client := login(t, srv)
	base := srv.baseURLForTest()

	// 初始：配置不存在 → 损坏态，不带自启状态（页面走修复入口）。
	_, out := getJSON(t, client, base+"/api/state")
	if out["config_ok"] != false {
		t.Fatalf("初始应为配置缺失态，got %v", out)
	}

	// 走完向导：注册失败，但提交成功、配置落盘。
	code, out := postJSON(t, client, base+"/api/connect", map[string]string{"base_url": up.URL, "code": "12345678"})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("connect 失败: %d %v", code, out)
	}
	code, out = postJSON(t, client, base+"/api/submit", map[string]any{
		"candidates":  []any{map[string]any{"name": "Game", "kind": "save", "local_path": dir, "mode": agent.ModeMirrorDir, "template_id": "tpl"}},
		"manual_dirs": []string{},
		"autostart":   true,
	})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("注册失败时提交仍应成功: %d %v", code, out)
	}
	submitSt, _ := out["autostart_status"].(map[string]any)
	if submitSt == nil || submitSt["error"] == "" || submitSt["registered"] != false {
		t.Fatalf("提交响应应回显失败原因，got %v", out["autostart_status"])
	}

	// /api/state 回显同一失败原因。
	_, out = getJSON(t, client, base+"/api/state")
	if out["config_ok"] != true || out["autostart"] != true {
		t.Fatalf("state 不符: %v", out)
	}
	st, _ := out["autostart_status"].(map[string]any)
	if st == nil || st["enabled"] != true || st["registered"] != false || !strings.Contains(strings.ToLower(str(st["error"])), "只读") {
		t.Fatalf("autostart_status 应为 enabled/未注册/含失败原因，got %v", out["autostart_status"])
	}

	// 注册恢复正常后取消勾选：状态回到未注册且无失败原因。
	reg.regErr = nil
	reg.regWrites = 1
	code, out = postJSON(t, client, base+"/api/submit", map[string]any{
		"candidates":  []any{map[string]any{"name": "Game", "kind": "save", "local_path": dir, "mode": agent.ModeMirrorDir, "template_id": "tpl"}},
		"manual_dirs": []string{},
		"autostart":   false,
	})
	if code != http.StatusOK || out["ok"] != true {
		t.Fatalf("取消勾选提交失败: %d %v", code, out)
	}
	if st, _ := out["autostart_status"].(map[string]any); st == nil || st["registered"] != false || st["error"] != nil {
		t.Fatalf("注销后状态应为未注册且无错误，got %v", out["autostart_status"])
	}
}

// TestPageShowsAutostartStatus 设置页要有状态回显节点与对应渲染逻辑（页面是单文件 JS，
// 这里断言关键片段存在，实机截图另附）。
func TestPageShowsAutostartStatus(t *testing.T) {
	for _, s := range []string{`id="autostartState"`, `d.autostart_status`, `renderAutostart(`, `已注册`, `未注册`} {
		if !strings.Contains(pageHTML, s) {
			t.Fatalf("设置页缺少自启状态回显片段 %q", s)
		}
	}
}

// TestStateWithoutAutostartRegistrar Options.Autostart 为 nil 时
// /api/state 不带 autostart_status 且不 panic。
func TestStateWithoutAutostartRegistrar(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	cfg := &agent.Config{}
	cfg.Server.BaseURL = "https://x"
	cfg.Targets = []agent.Target{{ID: "t1", LocalPath: ".", RemoteFolderID: "f1", RemoteLogicalPath: "/GameSaves/Game", Mode: agent.ModeMirrorDir}}
	if err := agent.SaveConfig(cfgPath, cfg); err != nil {
		t.Fatal(err)
	}
	srv := New(Options{ConfigPath: cfgPath, Platform: "linux"})
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	_, out := getJSON(t, login(t, srv), srv.baseURLForTest()+"/api/state")
	if out["config_ok"] != true {
		t.Fatalf("state 不符: %v", out)
	}
	if _, has := out["autostart_status"]; has {
		t.Fatalf("未注入注册器时不应带 autostart_status，got %v", out["autostart_status"])
	}
}

func str(v any) string {
	s, _ := v.(string)
	return s
}
