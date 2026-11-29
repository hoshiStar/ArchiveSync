package tray

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// fakeRegistrar 是内存版注册器：记录调用次数，可注入失败。
type fakeRegistrar struct {
	registered  bool
	regErr      error
	unregErr    error
	probeErr    error
	regWrites   int
	unregWrites int
	probeCalls  int
}

func (f *fakeRegistrar) Registered() (bool, error) {
	f.probeCalls++
	if f.probeErr != nil {
		return false, f.probeErr
	}
	return f.registered, nil
}

func (f *fakeRegistrar) Register() error {
	if f.regErr != nil {
		return f.regErr
	}
	f.registered = true
	f.regWrites++
	return nil
}

func (f *fakeRegistrar) Unregister() error {
	if f.unregErr != nil {
		return f.unregErr
	}
	f.registered = false
	f.unregWrites++
	return nil
}

// TestAutostartSync 覆盖卡内「注册/注销与 tray.autostart 双向同步」：
// 勾选变化即生效；关闭且有残留才清理；失败只记入状态、不上抛。
func TestAutostartSync(t *testing.T) {
	cases := []struct {
		name          string
		reg           *fakeRegistrar
		enabled       bool
		wantReg       int
		wantUnreg     int
		wantProbes    int
		wantEnabled   bool
		wantRegisterd bool
		wantErr       string // 失败原因应包含的片段；空表示不应有
		wantLogs      int
	}{
		{"勾选且未注册→注册", &fakeRegistrar{}, true, 1, 0, 1, true, true, "", 0},
		{"勾选且已注册→幂等再注册", &fakeRegistrar{registered: true}, true, 1, 0, 1, true, true, "", 0},
		{"取消勾选且有残留→清理", &fakeRegistrar{registered: true}, false, 0, 1, 2, false, false, "", 1},
		{"取消勾选且无残留→不动系统", &fakeRegistrar{}, false, 0, 0, 2, false, false, "", 0},
		{"注册失败→状态带原因", &fakeRegistrar{regErr: errors.New("只读目录")}, true, 0, 0, 1, true, false, "只读目录", 1},
		{"注销失败→状态带原因", &fakeRegistrar{registered: true, unregErr: errors.New("拒绝访问")}, false, 0, 0, 2, false, true, "拒绝访问", 1},
		{"探测失败→状态带原因且不盲删", &fakeRegistrar{probeErr: errors.New("stat 失败")}, false, 0, 0, 2, false, false, "stat 失败", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs []string
			a := NewAutostart(tc.reg, func(format string, args ...any) {
				logs = append(logs, fmt.Sprintf(format, args...))
			})
			got := a.Sync(tc.enabled)
			if !got.Supported || got.Enabled != tc.wantEnabled || got.Registered != tc.wantRegisterd {
				t.Fatalf("Status = %+v，要 enabled=%v registered=%v supported=true", got, tc.wantEnabled, tc.wantRegisterd)
			}
			if tc.wantErr == "" && got.Error != "" {
				t.Fatalf("不应有失败原因，got %q", got.Error)
			}
			if tc.wantErr != "" && !strings.Contains(got.Error, tc.wantErr) {
				t.Fatalf("失败原因 %q 应包含 %q", got.Error, tc.wantErr)
			}
			if tc.reg.regWrites != tc.wantReg || tc.reg.unregWrites != tc.wantUnreg {
				t.Fatalf("写入次数 reg=%d unreg=%d，要 reg=%d unreg=%d",
					tc.reg.regWrites, tc.reg.unregWrites, tc.wantReg, tc.wantUnreg)
			}
			if tc.reg.probeCalls != tc.wantProbes {
				t.Fatalf("探测次数 = %d，要 %d", tc.reg.probeCalls, tc.wantProbes)
			}
			if len(logs) != tc.wantLogs {
				t.Fatalf("日志条数 = %d（%v），要 %d", len(logs), logs, tc.wantLogs)
			}
			for _, l := range logs {
				if tc.wantErr != "" && !strings.Contains(l, "不影响") {
					t.Fatalf("失败日志应说明不影响托盘运行: %q", l)
				}
			}
		})
	}
}

// TestAutostartSyncFailureThenRecovery 失败原因在状态里保留，直到下一次成功才清除
// （设置页据此回显「注册失败原因」）。
func TestAutostartSyncFailureThenRecovery(t *testing.T) {
	reg := &fakeRegistrar{regErr: errors.New("权限不足")}
	a := NewAutostart(reg, nil)
	if st := a.Sync(true); st.Error == "" {
		t.Fatal("注册失败后状态应带失败原因")
	}
	if st := a.Status(true); st.Error == "" {
		t.Fatal("Status 应回显最近一次失败原因")
	}
	reg.regErr = nil
	if st := a.Sync(true); st.Error != "" || !st.Registered {
		t.Fatalf("恢复后状态应干净且已注册，got %+v", st)
	}
}

// TestAutostartNilLogger / 无注册器：Sync 不 panic，状态标「不支持」。
func TestAutostartNilRegistrar(t *testing.T) {
	a := NewAutostart(nil, nil)
	st := a.Sync(true)
	if st.Supported || st.Error != "" {
		t.Fatalf("无注册器应标记不支持且无错误，got %+v", st)
	}
	var nilA *Autostart
	if st := nilA.Sync(false); st.Supported {
		t.Fatal("nil *Autostart 的 Sync 不应 panic")
	}
}

// TestAutostartArgs 自启参数里 -config 必须是绝对路径：launchd / Run 键都不在用户工作目录拉起进程。
func TestAutostartArgs(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	// 「绝对路径→原样」的样例按平台给：Windows 下 POSIX 绝对路径不是
	// filepath.IsAbs（无盘符），会被 Abs/Clean 规范成盘符路径。
	absSample := "/Users/a/Library/Application Support/ArchiveSync/config.json"
	if runtime.GOOS == "windows" {
		absSample = `C:\Users\a\AppData\Roaming\ArchiveSync\config.json`
	}
	cases := []struct {
		name string
		in   string
		want []string
	}{
		{"未指定 -config→不附带参数", "", nil},
		{"空白→不附带参数", "   ", nil},
		{"相对路径→转绝对", filepath.Join("sub", "..", "config.json"), []string{"-config", filepath.Join(wd, "config.json")}},
		{"绝对路径→原样", absSample, []string{"-config", absSample}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := AutostartArgs(tc.in)
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Fatalf("AutostartArgs(%q) = %q，要 %q", tc.in, got, tc.want)
			}
			for _, a := range got {
				if a != "-config" && !filepath.IsAbs(a) {
					t.Fatalf("参数里的配置路径必须是绝对路径，got %q", a)
				}
			}
		})
	}
}

// TestRenderLaunchAgentPlist 覆盖 macOS 自启 plist 的内容：Label / 可执行文件 /
// 启动参数 / RunAtLoad，以及 XML 转义。
func TestRenderLaunchAgentPlist(t *testing.T) {
	cases := []struct {
		name    string
		exe     string
		args    []string
		wantHas []string
		wantNot string
	}{
		{"仅可执行文件", "/Applications/ArchiveSync/archivesync-tray", nil,
			[]string{
				"<key>Label</key>\n  <string>net.archivesync.tray</string>",
				"<string>/Applications/ArchiveSync/archivesync-tray</string>",
				"<key>RunAtLoad</key>\n  <true/>",
				"<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\"",
			}, ""},
		{"带启动参数并转义", "/Users/a b/Library/App Support/AS/tray", []string{"-config", "/Users/a b/x&y.json"},
			[]string{
				"<string>/Users/a b/Library/App Support/AS/tray</string>\n    <string>-config</string>\n    <string>/Users/a b/x&amp;y.json</string>",
			}, "x&y.json</string>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := renderLaunchAgentPlist(AutostartLabel, tc.exe, tc.args)
			for _, s := range tc.wantHas {
				if !strings.Contains(got, s) {
					t.Fatalf("plist 缺少 %q:\n%s", s, got)
				}
			}
			if tc.wantNot != "" && strings.Contains(got, tc.wantNot) {
				t.Fatalf("plist 不应包含 %q:\n%s", tc.wantNot, got)
			}
			if !strings.HasSuffix(got, "</plist>\n") {
				t.Fatalf("plist 应以 </plist> 结尾:\n%s", got)
			}
		})
	}
}

// TestAutostartCommandQuoting 覆盖 Windows Run 值：可执行文件与参数逐个加引号
// （路径含空格时 Explorer 才能正确解析）。
func TestAutostartCommandQuoting(t *testing.T) {
	cases := []struct {
		name string
		exe  string
		args []string
		want string
	}{
		{"无参数", `C:\AS\tray.exe`, nil, `"C:\AS\tray.exe"`},
		{"带参数", `C:\Program Files\ArchiveSync\tray.exe`, []string{"-config", `C:\Users\a b\config.json`},
			`"C:\Program Files\ArchiveSync\tray.exe" -config "C:\Users\a b\config.json"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := quoteCommand(tc.exe, tc.args); got != tc.want {
				t.Fatalf("quoteCommand = %q，要 %q", got, tc.want)
			}
		})
	}
}

// TestWriteFileAtomic 覆盖原子写：目标文件整体替换、不留下临时文件。
func TestWriteFileAtomic(t *testing.T) {
	dir := workTempDir(t)
	path := filepath.Join(dir, "a.plist")
	if err := writeFileAtomic(path, []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(path, []byte("v2"), 0o644); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != "v2" {
		t.Fatalf("内容 = %q, %v，要 v2", raw, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("应只剩目标文件，got %v", entries)
	}
	// 目录不可写时返回错误而不是 panic。
	if runtime.GOOS == "windows" {
		// Windows 目录只读由 ACL 决定，os.Chmod(0o555) 不阻止属主写入，
		// 该子场景在 Windows 上无法以 chmod 构造，跳过（其余断言已跑）。
		return
	}
	ro := workTempDir(t)
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
	if err := writeFileAtomic(filepath.Join(ro, "x.plist"), []byte("v"), 0o644); err == nil {
		t.Fatal("只读目录应报错")
	}
}

// workTempDir 在仓库 .work 下建测试临时目录（沙箱约束：不写 /tmp 与系统位置），
// 测试结束自动删除。找不到 .work（其他机器/CI）时退回 t.TempDir()。
func workTempDir(t *testing.T) string {
	t.Helper()
	root := workRoot(t)
	if root == "" {
		return t.TempDir()
	}
	base := filepath.Join(root, ".work", "autostart-test")
	if err := os.MkdirAll(base, 0o755); err != nil {
		t.Fatalf("建测试目录失败: %v", err)
	}
	dir, err := os.MkdirTemp(base, "case-")
	if err != nil {
		t.Fatalf("建测试临时目录失败: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// workRoot 从当前目录向上找含 .work 的仓库根；找不到返回空串。
func workRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		if st, err := os.Stat(filepath.Join(dir, ".work")); err == nil && st.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}
