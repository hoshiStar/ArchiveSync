//go:build windows

package agent

import (
	"os/exec"
	"testing"
	"time"
)

// TestNativeMatchedProcesses 锁定 Toolhelp32 探针的两个端点：目标进程在跑时
// 命中（自启一个 cmd 再枚举），不存在时返回空；并断言耗时在秒级以内——
// 修复前 spawn tasklist 单次 24–34s，pause 检查与恢复守卫被拖到分钟级。
func TestNativeMatchedProcesses(t *testing.T) {
	if MatchedProcesses([]string{"definitely-not-a-process-xyz"}) != nil {
		t.Fatal("不存在的进程不应命中")
	}

	cmd := exec.Command("cmd", "/c", "ping", "-n", "15", "127.0.0.1")
	if err := cmd.Start(); err != nil {
		t.Skipf("无法拉起 cmd 探针进程: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	// 等子进程真正出现在进程表里（快照是瞬时枚举，刚 Start 可能还没登记）。
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := MatchedProcesses([]string{"cmd.exe"})
		if len(got) == 1 && got[0] == "cmd.exe" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("自启的 cmd.exe 未被枚举到，got %v", got)
		}
		time.Sleep(100 * time.Millisecond)
	}

	start := time.Now()
	_ = MatchedProcesses([]string{"cmd.exe", "notepad.exe", "definitely-not-a-process-xyz"})
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("原生快照耗时 %v，应毫秒级", took)
	}
}
