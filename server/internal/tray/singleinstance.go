//go:build !windows

package tray

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// 非 Windows 平台的单实例锁：state_dir/tray.pid + flock 独占。
// flock 在持有进程退出（包括崩溃）时由内核释放，不会留下死锁；
// pid 文件用于二次启动时找到并聚焦已有实例。

// pidFileName 是单实例锁与 pid 记录文件名。
const pidFileName = "tray.pid"

// InstanceLock 是一次成功的单实例占用；进程退出前调用 Release。
type InstanceLock struct {
	f    *os.File
	path string
}

// focusRegistry 记录本进程内已注册的聚焦回调（按状态目录）。
// 真实跨进程场景由 FocusExisting 发 SIGUSR1 完成；同进程（单测、
// 或同一进程重复调用）直接回调。
var focusRegistry = struct {
	mu sync.Mutex
	m  map[string]func()
}{m: map[string]func(){}}

// AcquireInstance 尝试占用单实例锁。
//   - ok=true：拿到锁，返回 InstanceLock；onFocus 已注册，收到聚焦信号时调用。
//   - ok=false：已有实例在跑（flock 被占），已尽力通知它聚焦；返回的 lock 为 nil。
func AcquireInstance(stateDir string, onFocus func()) (*InstanceLock, bool, error) {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, false, fmt.Errorf("创建状态目录失败: %w", err)
	}
	path := filepath.Join(stateDir, pidFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("打开 pid 文件失败: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		// 锁被占：已有实例。聚焦失败只影响体验，不影响「不产生第二实例」。
		_ = FocusExisting(stateDir)
		return nil, false, nil
	}
	if err := f.Truncate(0); err != nil {
		f.Close()
		return nil, false, fmt.Errorf("清空 pid 文件失败: %w", err)
	}
	if _, err := f.Seek(0, 0); err != nil {
		f.Close()
		return nil, false, fmt.Errorf("定位 pid 文件失败: %w", err)
	}
	if _, err := fmt.Fprintf(f, "%d\n", os.Getpid()); err != nil {
		f.Close()
		return nil, false, fmt.Errorf("写 pid 文件失败: %w", err)
	}

	abs, _ := filepath.Abs(stateDir)
	focusRegistry.mu.Lock()
	focusRegistry.m[abs] = onFocus
	focusRegistry.mu.Unlock()
	return &InstanceLock{f: f, path: path}, true, nil
}

// Release 释放锁并删除 pid 文件。重复调用安全。
func (l *InstanceLock) Release() error {
	if l == nil || l.f == nil {
		return nil
	}
	err := syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	closeErr := l.f.Close()
	l.f = nil
	_ = os.Remove(l.path)
	if err != nil {
		return fmt.Errorf("释放单实例锁失败: %w", err)
	}
	return closeErr
}

// FocusExisting 通知已有实例聚焦（同进程直接回调，跨进程发 SIGUSR1）。
func FocusExisting(stateDir string) error {
	raw, err := os.ReadFile(filepath.Join(stateDir, pidFileName))
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("没有正在运行的托盘实例（%s 不存在）: %w", pidFileName, err)
		}
		return fmt.Errorf("读取 pid 文件失败: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		return fmt.Errorf("pid 文件内容无效，没有正在运行的托盘实例")
	}
	if pid == os.Getpid() {
		abs, _ := filepath.Abs(stateDir)
		focusRegistry.mu.Lock()
		fn := focusRegistry.m[abs]
		focusRegistry.mu.Unlock()
		if fn != nil {
			fn()
			return nil
		}
		return errors.New("没有正在运行的托盘实例可聚焦")
	}
	// 跨进程：先确认进程还在（陈旧 pid 文件），再发聚焦信号。
	if err := syscall.Kill(pid, 0); err != nil {
		return fmt.Errorf("没有正在运行的托盘实例（pid %d 已退出，pid 文件是陈旧的）: %w", pid, err)
	}
	if err := syscall.Kill(pid, focusSignal); err != nil {
		return fmt.Errorf("通知已有实例失败: %w", err)
	}
	return nil
}

// focusSignal 用于跨进程聚焦的信号；托盘主程序需注册对应 handler。
const focusSignal = syscall.SIGUSR1
