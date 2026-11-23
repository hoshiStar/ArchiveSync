//go:build !windows

// 非 Windows 平台的占位实现：让同一份 main.go 能在 macOS / Linux 上编译运行，
// 便于本地联调与回归。Windows 上的真实服务协议见 service_windows.go。
package main

import "errors"

// isWindowsService 在非 Windows 平台上永远不是服务模式，一律按前台程序跑。
func isWindowsService() (bool, error) { return false, nil }

// runAsService 在非 Windows 平台上不可用；正常流程不会走到这里。
func runAsService() error {
	return errors.New("Windows 服务模式仅在 Windows 上可用，其他平台请前台运行")
}
