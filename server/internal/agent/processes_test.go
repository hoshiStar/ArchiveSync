package agent

// 进程匹配纯函数测试（验收发现③，2026-11-29 实机联调）：
// macOS `ps -A -o stat=,comm=` 会列出已死但未被收割的进程（僵尸 Z / 正在退出 E），
// 守卫与暂停若不过滤它们，残留僵尸会让 game_running 永远命中、上传永久暂停
//（实测：UE 态的 ./fakegame 连续吃了 3 条恢复指令的失败回执，kill -9 无法清除）。
// ps 实跑路径无法在单测里稳定构造僵尸，这里直接锁纯函数的过滤口径。

import "testing"

func TestMatchProcessTextDedupAndEmptyName(t *testing.T) {
	got := matchProcessText("game.exe\nother\n", []string{"game.exe", "", "game.exe"})
	if len(got) != 1 || got[0] != "game.exe" {
		t.Fatalf("matchProcessText = %v，期望去重后 [game.exe]", got)
	}
}

func TestMatchUnixProcessOutputSkipsZombieAndExiting(t *testing.T) {
	// 行形状来自 macOS 实测：stat 列（可组合，如 UE/Z+）+ comm 列。
	text := "UE     ./fakegame\n" +
		"Z+     fakegame\n" +
		"S      ./fakegame\n" +
		"R+     Game.exe\n" +
		"S      EldenRing.exe\n"
	got := matchUnixProcessOutput(text, []string{"fakegame", "Game.exe", "eldenring.exe"})
	if len(got) != 3 {
		t.Fatalf("命中 = %v，期望 3 项（UE/Z 行跳过，S/R 行命中，大小写不敏感）", got)
	}
	for _, want := range []string{"fakegame", "Game.exe", "eldenring.exe"} {
		found := false
		for _, g := range got {
			if g == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("缺少命中 %q：got=%v", want, got)
		}
	}
}

func TestMatchUnixProcessOutputEmptyAndGarbage(t *testing.T) {
	if got := matchUnixProcessOutput("", []string{"game.exe"}); len(got) != 0 {
		t.Fatalf("空输出应无命中: %v", got)
	}
	if got := matchUnixProcessOutput("S  /Applications/Game.app/Contents/MacOS/Game", []string{"game"}); len(got) != 1 {
		t.Fatalf("路径内的进程名应命中: %v", got)
	}
}
