//go:build darwin

package tray

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newTestLaunchAgent 用注入的 home / LaunchAgents 目录建注册器，
// 全程不碰真实 ~/Library/LaunchAgents（沙箱约束）。
func newTestLaunchAgent(t *testing.T, dir string) AutostartRegistrar {
	t.Helper()
	return newAutostartRegistrar(AutostartOptions{
		ExePath:         "/Applications/ArchiveSync/archivesync-tray",
		Args:            []string{"-config", "/Users/tester/Library/Application Support/ArchiveSync/config.json"},
		LaunchAgentsDir: dir,
	})
}

// TestLaunchAgentRegister 覆盖 macOS 注册：文件名、内容、幂等、残留修复。
func TestLaunchAgentRegister(t *testing.T) {
	const exe = "/Applications/ArchiveSync/archivesync-tray"
	cases := []struct {
		name          string
		stale         bool // 预先放一份指向旧路径的 plist
		preRegistered bool
	}{
		{name: "首次注册写入 plist"},
		{name: "重复注册幂等不重写"},
		{name: "残留旧路径被修正为当前路径", stale: true, preRegistered: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := workTempDir(t)
			reg := newTestLaunchAgent(t, dir)
			p := filepath.Join(dir, AutostartLabel+".plist")
			if tc.stale {
				if err := os.WriteFile(p, []byte(renderLaunchAgentPlist(AutostartLabel, "/old/tray", nil)), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			// 首次 Register 之前记下残留文件的 mtime；残留旧路径应在首次 Register 时被重写。
			var staleMtime time.Time
			if tc.stale {
				if st, err := os.Stat(p); err != nil {
					t.Fatal(err)
				} else {
					staleMtime = st.ModTime()
				}
			}

			if ok, err := reg.Registered(); err != nil || ok != tc.preRegistered {
				t.Fatalf("注册前 Registered = %v, %v，要 %v", ok, err, tc.preRegistered)
			}
			if err := reg.Register(); err != nil {
				t.Fatalf("Register: %v", err)
			}
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("plist 未写入 %s: %v", p, err)
			}
			if !strings.Contains(string(raw), "<string>"+exe+"</string>") || !strings.Contains(string(raw), "<key>RunAtLoad</key>") {
				t.Fatalf("plist 内容不符:\n%s", raw)
			}
			if !strings.Contains(string(raw), "-config</string>\n    <string>/Users/tester/Library/Application Support/ArchiveSync/config.json") {
				t.Fatalf("plist 缺少 -config 绝对路径参数:\n%s", raw)
			}
			if tc.stale {
				if after, _ := os.Stat(p); after.ModTime().Equal(staleMtime) {
					t.Fatal("残留旧路径应在首次 Register 时被重写")
				}
				if raw, _ := os.ReadFile(p); strings.Contains(string(raw), "/old/tray") {
					t.Fatalf("残留旧路径不应留在 plist 里:\n%s", raw)
				}
			}
			st, _ := os.Stat(p)
			if st.Mode().Perm() != 0o644 {
				t.Fatalf("plist 权限 = %v，要 0644", st.Mode().Perm())
			}
			if ok, _ := reg.Registered(); !ok {
				t.Fatal("注册后 Registered 应为 true")
			}

			// 幂等：再 Register 一次，内容相同则不改 mtime。
			before := st.ModTime()
			time.Sleep(10 * time.Millisecond)
			if err := reg.Register(); err != nil {
				t.Fatalf("二次 Register: %v", err)
			}
			st2, _ := os.Stat(p)
			if !st2.ModTime().Equal(before) {
				t.Fatal("重复注册不应重写文件")
			}
		})
	}
}

// TestLaunchAgentUnregister 注销幂等：有则删，无则成功。
func TestLaunchAgentUnregister(t *testing.T) {
	dir := workTempDir(t)
	reg := newTestLaunchAgent(t, dir)
	p := filepath.Join(dir, AutostartLabel+".plist")
	if err := os.WriteFile(p, []byte("stale"), 0o644); err != nil {
		t.Fatal(err)
	}
	if ok, _ := reg.Registered(); !ok {
		t.Fatal("残留文件应报告已注册")
	}
	if err := reg.Unregister(); err != nil {
		t.Fatalf("Unregister: %v", err)
	}
	if fileExists(p) {
		t.Fatal("注销后 plist 应被移除")
	}
	if ok, _ := reg.Registered(); ok {
		t.Fatal("注销后 Registered 应为 false")
	}
	if err := reg.Unregister(); err != nil {
		t.Fatalf("未注册时 Unregister 应幂等成功，got %v", err)
	}
}

// TestLaunchAgentRegisterFailure 只读目录：注册失败带原因，状态回显失败且 Registered=false；
// 配置与托盘运行不受影响（由 Sync 不返回 error 保证）。
func TestLaunchAgentRegisterFailure(t *testing.T) {
	dir := workTempDir(t)
	ro := filepath.Join(dir, "Library", "LaunchAgents")
	if err := os.MkdirAll(ro, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
	reg := newAutostartRegistrar(AutostartOptions{ExePath: "/x/tray", LaunchAgentsDir: ro})

	err := reg.Register()
	if err == nil || !strings.Contains(err.Error(), "写入自启配置失败") {
		t.Fatalf("只读目录应返回写入失败，got %v", err)
	}
	if !errors.Is(err, os.ErrPermission) {
		t.Fatalf("错误应可 errors.Is 到权限错误，got %v", err)
	}
	st := NewAutostart(reg, nil).Sync(true)
	if st.Registered || !st.Enabled || st.Error == "" {
		t.Fatalf("失败后状态应 Enabled=true、Registered=false、Error 非空，got %+v", st)
	}
}

// TestLaunchAgentDefaultPath 默认路径由注入的 home 推出：~/Library/LaunchAgents/<label>.plist。
func TestLaunchAgentDefaultPath(t *testing.T) {
	home := workTempDir(t)
	reg := newAutostartRegistrar(AutostartOptions{HomeDir: home, ExePath: "/x/tray"})
	if err := reg.Register(); err != nil {
		t.Fatal(err)
	}
	if !fileExists(filepath.Join(home, "Library", "LaunchAgents", AutostartLabel+".plist")) {
		t.Fatal("应写到注入 home 下的 Library/LaunchAgents")
	}
}

// TestLaunchAgentPlistIsValid 用系统 plutil 校验生成的 plist 可被 launchd 解析。
func TestLaunchAgentPlistIsValid(t *testing.T) {
	plutil, err := exec.LookPath("plutil")
	if err != nil {
		t.Skip("本机没有 plutil")
	}
	p := filepath.Join(workTempDir(t), "x.plist")
	if err := os.WriteFile(p, []byte(renderLaunchAgentPlist(AutostartLabel, "/Applications/ArchiveSync/archivesync-tray", []string{"-config", "/Users/a b/c.json"})), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(plutil, "-lint", p).CombinedOutput()
	if err != nil {
		t.Fatalf("plutil -lint 失败: %v\n%s", err, out)
	}
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
