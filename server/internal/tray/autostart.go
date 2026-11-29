package tray

// 开机自启注册（任务卡 P0-1.4）。
//
// 分层：本文件是平台无关部分——接口、状态回显、与 tray.autostart 的双向同步、
// plist 渲染；具体写哪里由各平台文件决定：
//   - autostart_windows.go：HKCU\Software\Microsoft\Windows\CurrentVersion\Run
//   - autostart_darwin.go：~/Library/LaunchAgents/net.archivesync.tray.plist（RunAtLoad）
//   - autostart_other.go：stub，一律返回 ErrAutostartUnsupported
//
// 注入点：注册路径（LaunchAgents 目录 / Run 键位置）与「当前用户 home」都在
// AutostartOptions 里，生产由 NewAutostartRegistrar 取系统默认值，测试指向 .work
// 下的临时目录——测试与手工验证都不真实写系统位置。

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// AutostartLabel 是 macOS LaunchAgent 的 Label，也是 plist 文件名（不含扩展名）。
const AutostartLabel = "net.archivesync.tray"

// AutostartRunValueName 是 Windows Run 键下的值名。
const AutostartRunValueName = "ArchiveSync Tray"

// AutostartRunKeyPath 是 Windows 当前用户的开机自启 Run 键（HKCU 下）。
const AutostartRunKeyPath = `Software\Microsoft\Windows\CurrentVersion\Run`

// ErrAutostartUnsupported 表示当前平台没有开机自启实现。
var ErrAutostartUnsupported = errors.New("当前平台不支持开机自启注册")

// errValueNotFound 表示 Run 键里的值不存在（探测「未注册」用）。
var errValueNotFound = errors.New("自启项不存在")

// AutostartRegistrar 是开机自启的平台无关接口。
type AutostartRegistrar interface {
	// Registered 只读探测：系统里是否已有本程序的自启项。
	Registered() (bool, error)
	// Register 注册自启项，幂等：内容已一致时不写系统。
	Register() error
	// Unregister 注销自启项，幂等：本就没有时也返回 nil。
	Unregister() error
}

// AutostartOptions 是各平台注册器的注入点。
type AutostartOptions struct {
	// ExePath 是托盘可执行文件路径；相对路径转绝对，空则用 os.Executable()。
	ExePath string
	// Args 是自启时附带的启动参数（如 -config <绝对路径>），原样跟随可执行文件。
	Args []string
	// HomeDir 是「当前用户 home」；空则取 os.UserHomeDir()。
	HomeDir string
	// LaunchAgentsDir 覆盖 macOS 的 ~/Library/LaunchAgents（测试注入）。
	LaunchAgentsDir string
	// RunKeyPath / RunValueName 覆盖 Windows 的 Run 键位置与值名（测试注入）。
	RunKeyPath   string
	RunValueName string
}

// AutostartStatus 是设置页回显的注册状态：已注册 / 未注册 / 失败原因。
type AutostartStatus struct {
	// Enabled 是配置里的 tray.autostart（用户想要的自启状态）。
	Enabled bool `json:"enabled"`
	// Registered 是系统里当前是否真的有自启项（实时探测）。
	Registered bool `json:"registered"`
	// Supported 为 false 表示当前平台没有实现（状态不可用）。
	Supported bool `json:"supported"`
	// Error 是最近一次注册/注销的失败原因；成功后清空。
	Error string `json:"error,omitempty"`
}

// Autostart 把平台注册器与 tray.autostart 对齐，并记住最近一次失败原因供设置页回显。
// 所有方法都不返回 error：自启失败只影响自启，托盘照常运行（卡内实现要点第 3 条）。
type Autostart struct {
	reg  AutostartRegistrar
	logf func(format string, args ...any)

	mu      sync.Mutex
	lastErr error
}

// NewAutostart 创建同步器；reg 为 nil 表示当前环境不做 OS 级注册。
// logf 用来记失败日志（nil 丢弃）。
func NewAutostart(reg AutostartRegistrar, logf func(format string, args ...any)) *Autostart {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Autostart{reg: reg, logf: logf}
}

// Sync 让系统注册与 tray.autostart 对齐（勾选变化即生效）：
//
//   - enabled=true：幂等注册（残留的旧路径也会被修正）；
//   - enabled=false：先探测，系统里有残留才注销——托盘启动时的静默清理走这里；
//
// 任何失败只记日志并留在状态里，不返回 error。
func (a *Autostart) Sync(enabled bool) AutostartStatus {
	if a == nil || a.reg == nil {
		return AutostartStatus{Enabled: enabled}
	}
	var opErr error
	switch {
	case enabled:
		if err := a.reg.Register(); err != nil {
			opErr = fmt.Errorf("注册开机自启失败: %w", err)
		}
	default:
		stale, err := a.reg.Registered()
		if err != nil {
			// 探测都失败就不盲删：记原因，等下次能探测时再清理。
			opErr = fmt.Errorf("检查开机自启残留失败: %w", err)
		} else if stale {
			if err := a.reg.Unregister(); err != nil {
				opErr = fmt.Errorf("清理开机自启残留失败: %w", err)
			} else {
				a.logf("已清理系统里残留的开机自启注册（配置已关闭自启）")
			}
		}
	}
	// 失败原因留在状态里供设置页回显；日志说明「只影响自启」。
	a.setErr(opErr)
	if opErr != nil {
		a.logf("%v（只影响开机自启，不影响托盘与备份）", opErr)
	}
	return a.Status(enabled)
}

// Status 实时探测系统注册状态，并附上最近一次失败原因。
func (a *Autostart) Status(enabled bool) AutostartStatus {
	if a == nil || a.reg == nil {
		return AutostartStatus{Enabled: enabled}
	}
	st := AutostartStatus{Enabled: enabled, Supported: true}
	registered, err := a.reg.Registered()
	st.Registered = err == nil && registered
	// 失败原因优先取最近一次注册/注销的；没有则回显探测失败本身。
	if last := a.err(); last != nil {
		st.Error = last.Error()
	} else if err != nil {
		st.Error = "无法读取系统自启状态: " + err.Error()
	}
	return st
}

func (a *Autostart) setErr(err error) {
	a.mu.Lock()
	a.lastErr = err
	a.mu.Unlock()
}

func (a *Autostart) err() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.lastErr
}

// NewAutostartRegistrar 按平台创建注册器（生产入口）。
func NewAutostartRegistrar(opts AutostartOptions) AutostartRegistrar {
	return newAutostartRegistrar(opts)
}

// AutostartArgs 把托盘启动时的 -config 参数变成自启项里附带的参数：
// 注册表 Run 值 / LaunchAgent 都不在用户的工作目录下拉起进程（launchd 工作目录是 /），
// 所以相对路径必须转成绝对路径；默认值 config.json 也一样。
// cfgPath 为空表示当时没用 -config，不附带参数。
func AutostartArgs(cfgPath string) []string {
	if strings.TrimSpace(cfgPath) == "" {
		return nil
	}
	if !filepath.IsAbs(cfgPath) {
		if abs, err := filepath.Abs(cfgPath); err == nil {
			cfgPath = abs
		}
	}
	return []string{"-config", filepath.Clean(cfgPath)}
}

// resolveExePath 把 ExePath 规整成绝对路径；空则取当前进程可执行文件。
func resolveExePath(exe string) (string, error) {
	if strings.TrimSpace(exe) == "" {
		p, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("取托盘可执行文件路径失败: %w", err)
		}
		exe = p
	}
	if !filepath.IsAbs(exe) {
		abs, err := filepath.Abs(exe)
		if err != nil {
			return "", fmt.Errorf("托盘路径不是绝对路径: %w", err)
		}
		exe = abs
	}
	return filepath.Clean(exe), nil
}

// quoteCommand 把可执行文件与参数拼成一条命令行（Windows Run 值用）：
// 可执行文件总是加引号；参数只在含空白时加引号，与 Explorer/CommandLineToArgvW 的解析一致。
func quoteCommand(exe string, args []string) string {
	parts := []string{quoteArg(exe, true)}
	for _, p := range args {
		parts = append(parts, quoteArg(p, false))
	}
	return strings.Join(parts, " ")
}

// quoteArg 给单个命令行参数加引号：force 为 true 时不看内容恒定加引号
// （用于 -config 的路径参数：路径含空格时未加引号会被拆参，路径不以
// 有无空格为前提）。
func quoteArg(p string, force bool) string {
	if !force && !strings.ContainsAny(p, " \t\"") {
		return p
	}
	return `"` + strings.ReplaceAll(p, `"`, `\"`) + `"`
}

// renderLaunchAgentPlist 生成 launchd 的 LaunchAgent plist：RunAtLoad 登录即拉起托盘。
func renderLaunchAgentPlist(label, exe string, args []string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>`)
	b.WriteString(xmlEscape(label))
	b.WriteString(`</string>
  <key>ProgramArguments</key>
  <array>
`)
	for _, p := range append([]string{exe}, args...) {
		b.WriteString("    <string>")
		b.WriteString(xmlEscape(p))
		b.WriteString("</string>\n")
	}
	b.WriteString(`  </array>
  <key>RunAtLoad</key>
  <true/>
</dict>
</plist>
`)
	return b.String()
}

// xmlEscape 转义 XML 文本节点里的特殊字符。
func xmlEscape(s string) string {
	var buf bytes.Buffer
	_ = xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

// writeFileAtomic 原子写文件：同目录临时文件 → rename，读者不会看到半截内容。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // rename 成功后这步是空操作
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, perm); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
