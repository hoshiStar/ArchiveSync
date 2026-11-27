//go:build darwin

package main

import (
	"os"
	"os/signal"
	"syscall"
)

// watchFocusSignal 把跨进程聚焦信号接到回调。
// 非 Windows 平台的单实例锁（internal/tray/singleinstance.go）在二次启动时
// 向 pid 文件里的进程发 SIGUSR1；托盘主程序在这里收信号、执行聚焦动作。
func watchFocusSignal(fn func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGUSR1)
	go func() {
		for range ch {
			fn()
		}
	}()
}
