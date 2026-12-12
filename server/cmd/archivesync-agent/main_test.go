package main

import (
	"strings"
	"testing"
)

func TestGuardRollback(t *testing.T) {
	cases := []struct {
		name      string
		matched   []string
		force     bool
		wantBlock bool
		wantWarn  string
	}{
		{
			name:      "无进程命中不拦截",
			matched:   nil,
			force:     false,
			wantBlock: false,
		},
		{
			name:      "命中默认拒绝且说明本地未改动",
			matched:   []string{"eldenring.exe"},
			force:     false,
			wantBlock: true,
		},
		{
			name:      "force 继续并显式提示",
			matched:   []string{"eldenring.exe", "eldenring"},
			force:     true,
			wantBlock: false,
			wantWarn:  "--force",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			warn, err := guardRollback(c.matched, c.force)
			if c.wantBlock && err == nil {
				t.Fatalf("应拒绝回滚，实际 err=nil")
			}
			if !c.wantBlock && err != nil {
				t.Fatalf("不应拒绝回滚，实际 err=%v", err)
			}
			if c.wantBlock {
				msg := err.Error()
				if strings.Contains(msg, "\n") {
					t.Errorf("拒绝原因必须单行：%q", msg)
				}
				if !strings.Contains(msg, "本地文件未改动") {
					t.Errorf("拒绝原因应说明本地文件未改动：%q", msg)
				}
				for _, n := range c.matched {
					if !strings.Contains(msg, n) {
						t.Errorf("拒绝原因应包含命中的进程名 %q：%q", n, msg)
					}
				}
			}
			if c.wantWarn != "" && !strings.Contains(warn, c.wantWarn) {
				t.Errorf("force 提示应包含 %q：%q", c.wantWarn, warn)
			}
		})
	}
}

func TestUndoCommand(t *testing.T) {
	cmd := undoCommand("/home/u/config.json", "eldenring", "slot1.sav", "ver_prev0123456789012345")
	for _, want := range []string{
		"rollback",
		"-config /home/u/config.json",
		"-target eldenring",
		"-path slot1.sav",
		"-version ver_prev0123456789012345",
	} {
		if !strings.Contains(cmd, want) {
			t.Errorf("撤销命令缺 %q：%q", want, cmd)
		}
	}
	if strings.Contains(cmd, "\n") {
		t.Errorf("撤销命令应为单行：%q", cmd)
	}
}

// P2-S4：targets delete 不带 --yes 必须报错且零动作（不建连接、不读配置）。
func TestTargetsDeleteRequiresYes(t *testing.T) {
	cases := [][]string{
		{"-target", "er"},                 // 缺 --yes
		{"-target", "er", "-yes=false"},   // 显式 false
		{"--yes=false", "-target", "er"}, // 双横线 false
	}
	for _, args := range cases {
		err := cmdTargetsDelete(args)
		if err == nil {
			t.Errorf("args=%v 缺 --yes 应报错", args)
			continue
		}
		if !strings.Contains(err.Error(), "--yes") {
			t.Errorf("错误应提示 --yes：%q", err)
		}
	}
	// 完全没有 -target 同样报错（缺 target 校验在 --yes 之前，保证零动作）。
	if err := cmdTargetsDelete(nil); err == nil {
		t.Error("缺 -target 应报错")
	}
}

// P2-S4：targets 子命令分发与 usage 必须覆盖七个动作。
func TestTargetsSubcommandsDispatched(t *testing.T) {
	for _, name := range []string{"list", "pause", "resume", "release", "restore", "delete", "remove"} {
		// 未知/缺参数会报错，但不应是「未知子命令」——说明已分发到具体命令。
		err := cmdTargets([]string{name})
		if err == nil {
			continue
		}
		if strings.Contains(err.Error(), "未知") {
			t.Errorf("子命令 %q 未被分发：%v", name, err)
		}
	}
	if err := cmdTargets(nil); err == nil || !strings.Contains(err.Error(), "需要子命令") {
		t.Errorf("无子命令应报错：%v", err)
	}
	if err := cmdTargets([]string{"bogus"}); err == nil || !strings.Contains(err.Error(), "未知") {
		t.Errorf("未知子命令应报错：%v", err)
	}
}
