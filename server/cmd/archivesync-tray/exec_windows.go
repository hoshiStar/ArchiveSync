//go:build windows

package main

import (
	"os/exec"
	"syscall"
)

// hideConsoleWindow 让托盘 spawn 的控制台命令（tasklist / pgrep）不弹控制台窗口。
// 托盘以 -H windowsgui 构建后自身无控制台，exec.Command 直接拉起 tasklist
// 这类控制台程序时 Windows 会为每次调用分配一个可见控制台窗口，
// 表现为 cmd 窗口随 tickerInterval 轮询反复弹出。
func hideConsoleWindow(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}
