//go:build !windows

package tray

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestAcquireInstance_SecondAcquireRejected(t *testing.T) {
	dir := t.TempDir()
	lock, ok, err := AcquireInstance(dir, func() {})
	if err != nil {
		t.Fatalf("第一次获取: %v", err)
	}
	if !ok {
		t.Fatal("空目录应能拿到锁")
	}
	defer lock.Release()

	_, ok2, err := AcquireInstance(dir, func() {})
	if err != nil {
		t.Fatalf("第二次获取: %v", err)
	}
	if ok2 {
		t.Fatal("二次启动不应拿到锁（单实例）")
	}
}

func TestAcquireInstance_PIDFileWritten(t *testing.T) {
	dir := t.TempDir()
	lock, ok, err := AcquireInstance(dir, func() {})
	if err != nil || !ok {
		t.Fatalf("获取锁: ok=%v err=%v", ok, err)
	}
	defer lock.Release()
	raw, err := os.ReadFile(filepath.Join(dir, pidFileName))
	if err != nil {
		t.Fatalf("读 pid 文件: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("pid 文件内容 %q 不是数字", raw)
	}
	if pid != os.Getpid() {
		t.Fatalf("pid = %d, want %d", pid, os.Getpid())
	}
}

func TestFocusExisting_SendsSignalToRunningInstance(t *testing.T) {
	dir := t.TempDir()
	focused := make(chan struct{}, 1)
	lock, ok, err := AcquireInstance(dir, func() { focused <- struct{}{} })
	if err != nil || !ok {
		t.Fatalf("获取锁: ok=%v err=%v", ok, err)
	}
	defer lock.Release()

	if err := FocusExisting(dir); err != nil {
		t.Fatalf("FocusExisting: %v", err)
	}
	select {
	case <-focused:
	case <-time.After(2 * time.Second):
		t.Fatal("已有实例未收到聚焦信号")
	}
}

func TestFocusExisting_MissingPIDFile(t *testing.T) {
	err := FocusExisting(t.TempDir())
	if err == nil {
		t.Fatal("没有 pid 文件时应报错")
	}
	if !errors.Is(err, os.ErrNotExist) && !strings.Contains(err.Error(), "没有") {
		t.Fatalf("err = %v", err)
	}
}

func TestFocusExisting_StalePID(t *testing.T) {
	dir := t.TempDir()
	// 写一个几乎不可能存在的 pid（依赖权限失败的 4194303 之内取大值没有意义，
	// 直接用 kill(0) 可探测：0 号进程在任何正常系统上都不是我们的托盘）。
	if err := os.WriteFile(filepath.Join(dir, pidFileName), []byte("99999999"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := FocusExisting(dir); err == nil {
		t.Fatal("陈旧 pid 应报错")
	} else if !strings.Contains(err.Error(), "没有") && !strings.Contains(err.Error(), "正在运行") {
		t.Fatalf("err = %v", err)
	}
}
