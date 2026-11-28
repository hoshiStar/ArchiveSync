//go:build windows

package discover

import (
	"errors"
	"syscall"
)

// isSymlinkPrivilegeError 报告是否「无权限创建符号链接」——Windows 非提权
// 会话且未开开发者模式时的默认情况（os.Symlink 需要 SeCreateSymbolicLinkPrivilege）。
func isSymlinkPrivilegeError(err error) bool {
	return errors.Is(err, syscall.ERROR_PRIVILEGE_NOT_HELD)
}
