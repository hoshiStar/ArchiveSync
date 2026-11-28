//go:build !windows

package agent

import "os/exec"

// hideConsoleWindow 非 Windows 平台没有控制台窗口分配问题，保持 no-op，
// 让调用点无需按平台分支。
func hideConsoleWindow(c *exec.Cmd) { _ = c }
