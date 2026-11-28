//go:build !windows

package agent

// P1-2.2：恢复指令失败回执的错误分类（disk_full / file_locked）的非 Windows
// 实现。指令执行器在下载 / 替换失败时用它挑推荐集里的错误码（契约 4.5.8），
// 其余一律 download_failed / unknown。

import (
	"errors"
	"syscall"
)

// isDiskFull 报告 err 链里是否是磁盘空间不足（ENOSPC）。
func isDiskFull(err error) bool {
	return errors.Is(err, syscall.ENOSPC)
}

// isFileLocked 报告 err 链里是否是文件被占用（EBUSY，如替换目标被独占）。
func isFileLocked(err error) bool {
	return errors.Is(err, syscall.EBUSY)
}
