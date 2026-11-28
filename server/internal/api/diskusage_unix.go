//go:build !windows

// P1-2.5：服务端余量端点（契约 §4.6）磁盘余量统计的非 Windows 实现。
//
// 平台文件隔离仿 ioerr_unix.go / ioerr_windows.go 先例：api 包本体不出现任何
// 平台条件编译，本文件与 diskusage_windows.go 各自提供同签名的 diskUsage。
// 编译验证：darwin / linux（GOOS=linux go build）。

package api

import (
	"fmt"

	"golang.org/x/sys/unix"
)

// diskUsage 返回 dir 所在文件系统的总容量与剩余可用字节（契约 §4.6.1 disk 字段口径）。
//
// 剩余量取 Bavail（非特权用户可用块数）而不是 Bfree：Bfree 把 root 保留块也算进去，
// 数字偏乐观；位置页的「剩余」应该按「当前服务进程还能写多少」说。
// 块数按 st.Bsize 换算（darwin 与 linux 的 Statfs_t 上 Bavail 均为块计数）。
func diskUsage(dir string) (totalBytes, freeBytes int64, err error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, 0, fmt.Errorf("api: 读取数据目录所在文件系统余量失败: %w", err)
	}
	total := int64(st.Blocks) * int64(st.Bsize)
	free := int64(st.Bavail) * int64(st.Bsize)
	return total, free, nil
}
