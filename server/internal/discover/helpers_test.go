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

func readFileForTest(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("读文件 %s 失败: %v", path, err)
	}
	return string(data)
}
