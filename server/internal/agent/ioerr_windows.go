//go:build windows

package agent

// P1-2.2：恢复指令失败回执的错误分类（disk_full / file_locked）的 Windows
// 实现。指令执行器在下载 / 替换失败时用它挑推荐集里的错误码（契约 4.5.8），
// 其余一律 download_failed / unknown。

import (
	"errors"
	"syscall"
)

// Win32 错误码（与 golang.org/x/sys/windows 常量一致的稳定值）：
// 112 = ERROR_DISK_FULL，32 = ERROR_SHARING_VIOLATION。
const (
	winErrDiskFull         = syscall.Errno(112)
	winErrSharingViolation = syscall.Errno(32)
)

// isDiskFull 报告 err 链里是否是磁盘空间不足（ERROR_DISK_FULL）。
func isDiskFull(err error) bool {
	return errors.Is(err, winErrDiskFull)
}

// isFileLocked 报告 err 链里是否是文件被占用（ERROR_SHARING_VIOLATION，
// 目标文件被其他进程独占打开时替换会失败）。
func isFileLocked(err error) bool {
	return errors.Is(err, winErrSharingViolation)
}
