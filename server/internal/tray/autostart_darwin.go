//go:build darwin

package tray

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// launchAgent 把开机自启写成当前用户的 LaunchAgent plist（RunAtLoad）：
// ~/Library/LaunchAgents/net.archivesync.tray.plist。只写文件，不调用 launchctl——
// 写入后下次登录由 launchd 自动加载；真实加载验证属实机项。
type launchAgent struct {
	dir  string
	exe  string
	args []string
}

func newAutostartRegistrar(opts AutostartOptions) AutostartRegistrar {
	exe, err := resolveExePath(opts.ExePath)
	if err != nil {
		return failedRegistrar{err}
	}
	dir := opts.LaunchAgentsDir
	if dir == "" {
		home := opts.HomeDir
		if home == "" {
			h, err := os.UserHomeDir()
			if err != nil {
				return failedRegistrar{fmt.Errorf("取当前用户 home 失败: %w", err)}
			}
			home = h
		}
		dir = filepath.Join(home, "Library", "LaunchAgents")
	}
	return &launchAgent{dir: dir, exe: exe, args: opts.Args}
}

func (l *launchAgent) path() string {
	return filepath.Join(l.dir, AutostartLabel+".plist")
}

func (l *launchAgent) Registered() (bool, error) {
	_, err := os.Stat(l.path())
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (l *launchAgent) Register() error {
	want := renderLaunchAgentPlist(AutostartLabel, l.exe, l.args)
	if cur, err := os.ReadFile(l.path()); err == nil && string(cur) == want {
		return nil // 幂等：内容一致不重写，不改 mtime
	}
	if err := os.MkdirAll(l.dir, 0o755); err != nil {
		return fmt.Errorf("创建 LaunchAgents 目录失败: %w", err)
	}
	if err := writeFileAtomic(l.path(), []byte(want), 0o644); err != nil {
		return fmt.Errorf("写入自启配置失败: %w", err)
	}
	return nil
}

func (l *launchAgent) Unregister() error {
	if err := os.Remove(l.path()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("移除自启配置失败: %w", err)
	}
	return nil
}

// failedRegistrar 把构造期的错误（如取不到 home）延迟成每次调用都返回同一个原因，
// 让设置页能回显而不是直接没有注册器。
type failedRegistrar struct{ err error }

func (f failedRegistrar) Registered() (bool, error) { return false, f.err }
func (f failedRegistrar) Register() error           { return f.err }
func (f failedRegistrar) Unregister() error         { return f.err }
