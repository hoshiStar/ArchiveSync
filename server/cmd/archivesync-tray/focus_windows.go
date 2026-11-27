//go:build windows

package main

// watchFocusSignal 在 Windows 上无需额外接线：单实例锁
// （internal/tray/singleinstance_windows.go）已经用命名事件
// 等待二次启动的聚焦通知并在收到时回调 onFocus。
func watchFocusSignal(func()) {}
