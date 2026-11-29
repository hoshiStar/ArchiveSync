//go:build !windows

package agent

import (
	"os/exec"
)

// systemMatchedProcesses 是非 Windows 的进程枚举：spawn `ps -A -o stat=,comm=`
// 解析整表。与 Windows 的 Toolhelp32 原生快照（probe_windows.go）同签名，
// 由 MatchedProcesses 无条件调用——平台分派走 build tag，不走 runtime.GOOS
// 分支（那是发现⑥的教训：runtime 分支引用 build-tag 符号，交叉编译 undefined）。
// stat= 列携带进程状态：僵尸（Z）与正在退出（E）的进程已不在运行，必须跳过
// ——否则残留僵尸会让暂停与守卫永远命中（验收发现③，2026-11-29 实机联调：
// UE 态残留进程连续触发 game_running）。探测失败返回 nil：宁可同步/回滚，
// 也不要因为检测失败而永久卡住。
func systemMatchedProcesses(names []string) []string {
	cmd := exec.Command("ps", "-A", "-o", "stat=,comm=")
	hideConsoleWindow(cmd)
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	return matchUnixProcessOutput(string(out), names)
}
