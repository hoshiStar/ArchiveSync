package discover

import (
	"os"
	"testing"
)

func mkdirAll(path string, perm os.FileMode) error {
	return os.MkdirAll(path, perm)
}

func writeFileBytes(path string, data []byte, perm os.FileMode) error {
	return os.WriteFile(path, data, perm)
}

func symlink(target, link string) error {
	return os.Symlink(target, link)
}

// symlinkForTest 创建符号链接；Windows 非提权且未开开发者模式的会话无符号
// 链接权限，此时跳过用例（链接环保护逻辑由 macOS/Linux 环境覆盖），
// 其余错误仍按失败处理。
func symlinkForTest(t *testing.T, target, link string) {
	t.Helper()
	err := os.Symlink(target, link)
	if err == nil {
		return
	}
	if isSymlinkPrivilegeError(err) {
		t.Skipf("当前会话无符号链接权限，跳过链接环用例: %v", err)
	}
	t.Fatalf("创建符号链接失败: %v", err)
}

func readFileForTest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读文件 %s 失败: %v", path, err)
	}
	return string(data)
}
