//go:build windows

package tray

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows 单实例锁：命名互斥体（Local\ 前缀 = 每用户会话一份）。
// 二次启动：CreateMutex 返回 ERROR_ALREADY_EXISTS 即退出（不产生第二实例，
// 不产生双份上传），并 SetEvent 通知已有实例聚焦。
// 焦事件同样用命名内核对象，无需窗口消息，不用找主窗口句柄。

const (
	mutexName   = `Local\ArchiveSyncTray.Mutex`
	eventName   = `Local\ArchiveSyncTray.Focus`
	pidFileName = "tray.pid" // 仅诊断用；单实例语义由命名互斥体保证
)

const (
	waitObjectSucceeded = 0
	waitAbandoned       = 0x00000080
)

// InstanceLock 是一次成功的单实例占用；进程退出前调用 Release。
type InstanceLock struct {
	mutex windows.Handle
	event windows.Handle
}

// AcquireInstance 尝试占用单实例锁（语义与非 Windows 版一致）。
//   - ok=true：拿到锁；event 已创建，等待侧收到 SetEvent 时调用 onFocus。
//   - ok=false：已有实例在跑，已 SetEvent 通知它聚焦。
func AcquireInstance(stateDir string, onFocus func()) (*InstanceLock, bool, error) {
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, false, fmt.Errorf("创建状态目录失败: %w", err)
	}
	// pid 文件只是给用户/诊断看的，失败不影响单实例语义。
	_ = writePIDFile(stateDir)

	mutex, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(mutexName))
	if err != nil {
		// ERROR_ALREADY_EXISTS 也以 err 返回：这就是「已有实例」。
		if isAlreadyExists(err) {
			notifyExistingFocus()
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("创建单实例互斥体失败: %w", err)
	}
	// 与 CreateMutexW 返回非零句柄但 err=ERROR_ALREADY_EXISTS 的历史行为兼容。
	if winErr, ok := err.(windows.Errno); ok && winErr == windows.ERROR_ALREADY_EXISTS {
		windows.CloseHandle(mutex)
		notifyExistingFocus()
		return nil, false, nil
	}

	event, err := windows.CreateEvent(nil, 0, 0, windows.StringToUTF16Ptr(eventName))
	if err != nil {
		windows.ReleaseMutex(mutex)
		windows.CloseHandle(mutex)
		return nil, false, fmt.Errorf("创建聚焦事件失败: %w", err)
	}
	go func() {
		// 等待二次启动的 SetEvent；句柄随进程退出自动回收。
		for {
			s, err := windows.WaitForSingleObject(event, syscall.INFINITE)
			if err != nil {
				return
			}
			if s != waitObjectSucceeded && s != waitAbandoned {
				return
			}
			if onFocus != nil {
				onFocus()
			}
		}
	}()
	return &InstanceLock{mutex: mutex, event: event}, true, nil
}

// Release 释放互斥体与事件句柄。进程退出时内核也会回收，重复调用安全。
func (l *InstanceLock) Release() error {
	if l == nil || l.mutex == 0 {
		return nil
	}
	err := windows.ReleaseMutex(l.mutex)
	windows.CloseHandle(l.event)
	windows.CloseHandle(l.mutex)
	l.mutex, l.event = 0, 0
	if err != nil {
		return fmt.Errorf("释放单实例互斥体失败: %w", err)
	}
	return nil
}

// FocusExisting 在 Windows 上：SetEvent 唤醒已有实例的聚焦等待。
func FocusExisting(stateDir string) error {
	// 命名事件由已有实例持有；打开失败即没有实例在跑。
	event, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, windows.StringToUTF16Ptr(eventName))
	if err != nil {
		return fmt.Errorf("没有正在运行的托盘实例（打开聚焦事件失败）: %w", err)
	}
	defer windows.CloseHandle(event)
	if err := windows.SetEvent(event); err != nil {
		return fmt.Errorf("通知已有实例聚焦失败: %w", err)
	}
	return nil
}

// notifyExistingFocus 是 AcquireInstance 内部的尽力而为通知。
func notifyExistingFocus() {
	_ = FocusExisting("")
}

// isAlreadyExists 判断错误是否为 ERROR_ALREADY_EXISTS。
func isAlreadyExists(err error) bool {
	if winErr, ok := err.(windows.Errno); ok {
		return winErr == windows.ERROR_ALREADY_EXISTS
	}
	return false
}

// writePIDFile 写诊断用 pid 文件（内容不影响单实例判定）。
func writePIDFile(stateDir string) error {
	return os.WriteFile(filepath.Join(stateDir, pidFileName),
		[]byte(fmt.Sprintf("%d\n", os.Getpid())), 0o600)
}

// ensureUnused 让 syscall 包在无直接引用时仍被编译（WaitForSingleObject 的
// INFINITE 常量来自 syscall）；无其他作用。
var _ = unsafe.Pointer(nil)
