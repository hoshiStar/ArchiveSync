//go:build !windows

package discover

// 非 Windows 创建符号链接无需特权，权限错误不存在。
func isSymlinkPrivilegeError(err error) bool {
	return false
}
