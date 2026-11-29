//go:build !windows

package agent

// 非 Windows 平台的编译占位：MatchedProcesses 的 runtime.GOOS 分支在非
// Windows 上不会进入 nativeMatchedProcesses（Windows 原生 Toolhelp32 实现
// 见 probe_windows.go）。发现③的僵尸/退出中过滤在 darwin/Unix 路径由
// matchUnixProcessOutput 承担（ps -o stat=,comm=）。
func nativeMatchedProcesses(names []string) []string {
	return nil
}
