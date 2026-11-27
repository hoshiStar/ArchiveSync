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
