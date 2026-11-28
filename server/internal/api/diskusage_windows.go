//go:build windows

// P1-2.5：服务端余量端点（契约 §4.6）磁盘余量统计的 Windows 实现。
//
// 平台文件隔离仿 ioerr_windows.go 先例：Windows 用 GetDiskFreeSpaceEx，
// 非 Windows 走 statfs（diskusage_unix.go），api 包本体不出现平台条件编译。
// 编译验证：GOOS=windows go build（本仓库无 Windows 实机，运行项留待实机收口）。

package api

import (
	"fmt"

	"golang.org/x/sys/windows"
)

// diskUsage 返回 dir 所在卷的总容量与剩余可用字节（契约 §4.6.1 disk 字段口径）。
//
// 剩余量取 lpFreeBytesAvailableToCaller（调用方可用量）：该值在配额启用时已扣除
// 配额限制，等于「这个服务进程还能写多少」，比卷上物理空闲量更贴近位置页的「剩余」。
func diskUsage(dir string) (totalBytes, freeBytes int64, err error) {
	path, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return 0, 0, fmt.Errorf("api: 解析数据目录路径失败: %w", err)
	}
	var avail, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(path, &avail, &total, &free); err != nil {
		return 0, 0, fmt.Errorf("api: 读取数据目录所在卷余量失败: %w", err)
	}
	return int64(total), int64(avail), nil
}
