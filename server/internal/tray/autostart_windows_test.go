//go:build windows

package tray

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// fileRunStore 是注册表 Run 键的文件替身：每个值一个文件，落在测试临时目录，
// 不碰真实 HKCU（沙箱约束：测试不写系统位置）。
type fileRunStore struct {
	dir    string
	writes int
}

func (s *fileRunStore) Get(name string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(s.dir, name+".value"))
	if errors.Is(err, os.ErrNotExist) {
		return "", errValueNotFound
	}
	return string(raw), err
}

func (s *fileRunStore) Set(name, value string) error {
	s.writes++
	return os.WriteFile(filepath.Join(s.dir, name+".value"), []byte(value), 0o644)
}

func (s *fileRunStore) Delete(name string) error {
	s.writes++
	err := os.Remove(filepath.Join(s.dir, name+".value"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func newTestRunKey(t *testing.T) (*runKey, *fileRunStore) {
	t.Helper()
	store := &fileRunStore{dir: workTempDir(t)}
	reg := newAutostartRegistrar(AutostartOptions{
		ExePath: `C:\Program Files\ArchiveSync\archivesync-tray.exe`,
		Args:    []string{"-config", `C:\Users\tester\AppData\Roaming\ArchiveSync\config.json`},
	}).(*runKey)
	reg.store = store
	return reg, store
}

// TestRunKeyRegister 覆盖 Windows Run 键注册：值内容、幂等、注销。
func TestRunKeyRegister(t *testing.T) {
	reg, store := newTestRunKey(t)
	const want = `"C:\Program Files\ArchiveSync\archivesync-tray.exe" -config "C:\Users\tester\AppData\Roaming\ArchiveSync\config.json"`

	if ok, err := reg.Registered(); err != nil || ok {
		t.Fatalf("注册前 Registered = %v, %v", ok, err)
	}
	if err := reg.Register(); err != nil {
		t.Fatalf("Register: %v", err)
	}
	if got, _ := store.Get(AutostartRunValueName); got != want {
		t.Fatalf("Run 值 = %q，要 %q", got, want)
	}
	if ok, _ := reg.Registered(); !ok {
		t.Fatal("注册后 Registered 应为 true")
	}

	// 幂等：值相同不重写。
	if err := reg.Register(); err != nil {
		t.Fatalf("二次 Register: %v", err)
	}
	if store.writes != 1 {
		t.Fatalf("重复注册不应重写，写入次数 = %d", store.writes)
	}

	// 可执行文件换了位置 → 重写为新值。
	reg.exe = `D:\ArchiveSync\tray.exe`
	if err := reg.Register(); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.Get(AutostartRunValueName); !strings.HasPrefix(got, `"D:\ArchiveSync\tray.exe"`) {
		t.Fatalf("路径变化后应重写，got %q", got)
	}
}

// TestRunKeyUnregister 注销幂等：有则删，无则成功。
func TestRunKeyUnregister(t *testing.T) {
	reg, store := newTestRunKey(t)
	if err := reg.Unregister(); err != nil {
		t.Fatalf("未注册时 Unregister 应幂等成功，got %v", err)
	}
	if err := reg.Register(); err != nil {
		t.Fatal(err)
	}
	if err := reg.Unregister(); err != nil {
		t.Fatalf("Unregister: %v", err)
	}
	if ok, _ := reg.Registered(); ok {
		t.Fatal("注销后 Registered 应为 false")
	}
	if _, err := store.Get(AutostartRunValueName); !errors.Is(err, errValueNotFound) {
		t.Fatalf("注销后值应不存在，got %v", err)
	}
}

// TestRunKeyDefaultLocation 默认键位置与值名固定为卡内要求的 Run 键。
func TestRunKeyDefaultLocation(t *testing.T) {
	reg := newAutostartRegistrar(AutostartOptions{ExePath: `C:\tray.exe`}).(*runKey)
	if reg.keyPath != `Software\Microsoft\Windows\CurrentVersion\Run` || reg.name != AutostartRunValueName {
		t.Fatalf("默认位置不符: %q / %q", reg.keyPath, reg.name)
	}
}
