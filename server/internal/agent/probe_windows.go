//go:build windows

package agent

import (
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// systemMatchedProcesses 用 Toolhelp32 快照枚举进程并做子串匹配，取代
// spawn tasklist 的实现：实测本机 tasklist 单次 24–34s（Defender/WMI 钩子），
// 每轮 tick 的 pause_when_running 检查与每条恢复指令的游戏守卫都被拖慢到
// 分钟级（2026-11-29 实机验收）。原生快照零子进程、毫秒级返回。
// 匹配语义与原 tasklist 整表子串一致：进程可执行名（小写）包含目标名（小写）。
// 与 probe_unix.go 的 ps 实现同签名，平台分派靠 build tag（发现⑥）。
func systemMatchedProcesses(names []string) []string {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		// 快照失败按「检测不到」处理，与旧实现失败返回 nil 的口径一致。
		return nil
	}
	defer windows.CloseHandle(snapshot)

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))

	var matched []string
	seen := map[string]bool{}
	err = windows.Process32First(snapshot, &entry)
	for err == nil {
		procName := strings.ToLower(windows.UTF16ToString(entry.ExeFile[:]))
		for _, n := range names {
			if n == "" || seen[n] {
				continue
			}
			if strings.Contains(procName, strings.ToLower(n)) {
				seen[n] = true
				matched = append(matched, n)
				break
			}
		}
		err = windows.Process32Next(snapshot, &entry)
	}
	return matched
}
