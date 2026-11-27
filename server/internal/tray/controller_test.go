package tray

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"archivesync/server/internal/agent"
)

// newTestController 建一个带可注入时钟与唤醒计数的控制器。
func newTestController(t *testing.T, dir string) (*Controller, *int) {
	t.Helper()
	wake := 0
	c := NewController(Options{
		StateDir:   dir,
		LogFile:    filepath.Join(dir, "agent.log"),
		Now:        func() time.Time { return baseTime },
		WakeNow:    func() { wake++ },
	})
	return c, &wake
}

var baseTime = time.Date(2026, 11, 27, 12, 0, 0, 0, time.Local)

func TestController_AgentStatusDrivesState(t *testing.T) {
	dir := t.TempDir()
	c, wake := newTestController(t, dir)

	// 同步中。
	c.OnAgentStatus(agent.Status{CurrentTarget: "elden-ring"})
	st, detail := c.m.Current()
	if st != StateSyncing || detail != "elden-ring" {
		t.Fatalf("state = %q/%q, want syncing/elden-ring", st, detail)
	}
	// 一轮成功 → 回正常。
	c.OnAgentStatus(agent.Status{LastSuccessAt: baseTime})
	st, _ = c.m.Current()
	if st != StateIdle {
		t.Fatalf("成功后 state = %q, want idle", st)
	}
	// 失败 → 有问题。
	c.OnAgentStatus(agent.Status{LastError: "服务端不可达"})
	st, detail = c.m.Current()
	if st != StateError || detail != "服务端不可达" {
		t.Fatalf("state = %q/%q, want error", st, detail)
	}
	if *wake != 0 {
		t.Fatalf("唤醒次数 = %d, want 0", *wake)
	}
	// 快照已落盘。
	snap, err := ReadSnapshot(dir)
	if err != nil {
		t.Fatalf("ReadSnapshot: %v", err)
	}
	if snap.State != StateError {
		t.Fatalf("快照 state = %q, want error", snap.State)
	}
	if snap.LastSuccessAt != baseTime.Format(time.RFC3339) {
		t.Fatalf("快照 last_success_at = %q", snap.LastSuccessAt)
	}
}

func TestController_ManualPauseBeatsAgentStatus(t *testing.T) {
	dir := t.TempDir()
	c, _ := newTestController(t, dir)

	if err := c.PauseOneHour(); err != nil {
		t.Fatalf("PauseOneHour: %v", err)
	}
	st, _ := c.m.Current()
	if st != StatePaused {
		t.Fatalf("state = %q, want paused", st)
	}
	// 暂停期间 agent 回报同步中：状态机必须顶住（互斥）。
	c.OnAgentStatus(agent.Status{CurrentTarget: "elden-ring"})
	st, _ = c.m.Current()
	if st != StatePaused {
		t.Fatalf("暂停期间 state = %q, want paused", st)
	}
	// pause.json 已落盘，重启（重新加载）后仍生效。
	// 重新加载必须沿用本测试的固定时钟：LoadPause 走真实墙钟的话，
	// 「今天 13:00 到期」的暂停在午后跑测试会被当成已过期。
	reloaded, err := LoadPauseWithClock(dir, func() time.Time { return baseTime })
	if err != nil {
		t.Fatalf("LoadPause: %v", err)
	}
	if active, _ := reloaded.Active(baseTime); !active {
		t.Fatal("重启后暂停应仍生效")
	}
}

func TestController_PauseExpiryWakesAndClears(t *testing.T) {
	dir := t.TempDir()
	now := baseTime
	c := NewController(Options{
		StateDir: dir,
		Now:      func() time.Time { return now },
		WakeNow:  func() {},
	})
	if err := c.PauseOneHour(); err != nil {
		t.Fatal(err)
	}
	// 到期前：仍暂停。
	now = baseTime.Add(59 * time.Minute)
	st, _ := c.Recompute()
	if st != StatePaused {
		t.Fatalf("到期前 state = %q, want paused", st)
	}
	// 到期后：暂停解除，触发补传（恢复后 60 秒内补传）。
	now = baseTime.Add(61 * time.Minute)
	st, _ = c.Recompute()
	if st == StatePaused {
		t.Fatal("到期后不应再暂停")
	}
	if _, err := os.Stat(filepath.Join(dir, pauseFileName)); !os.IsNotExist(err) {
		t.Fatal("到期后 pause.json 应被清理")
	}
}

func TestController_ResumeWakesImmediately(t *testing.T) {
	dir := t.TempDir()
	c, wake := newTestController(t, dir)
	if err := c.PauseUntilGameExit(); err != nil {
		t.Fatal(err)
	}
	if err := c.Resume(); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	st, _ := c.m.Current()
	if st != StateIdle {
		t.Fatalf("Resume 后 state = %q, want idle", st)
	}
	if *wake != 1 {
		t.Fatalf("唤醒次数 = %d, want 1（恢复后立即补传）", *wake)
	}
	if _, err := os.Stat(filepath.Join(dir, pauseFileName)); !os.IsNotExist(err) {
		t.Fatal("Resume 后 pause.json 应被删除")
	}
}

func TestController_UntilGameExitResumesOnGameQuit(t *testing.T) {
	dir := t.TempDir()
	gameRunning := false
	c := NewController(Options{
		StateDir: dir,
		Now:      func() time.Time { return baseTime },
		WakeNow:  func() {},
		GameRunning: func() bool { return gameRunning },
	})
	if err := c.PauseUntilGameExit(); err != nil {
		t.Fatal(err)
	}
	// 托盘刚启动、游戏没在跑：不解除。
	c.GameRunningTick()
	if st, _ := c.m.Current(); st != StatePaused {
		t.Fatal("未见游戏运行不应解除暂停")
	}
	// 游戏启动。
	gameRunning = true
	c.GameRunningTick()
	if st, _ := c.m.Current(); st != StatePaused {
		t.Fatal("游戏运行中应保持暂停")
	}
	// 游戏退出 → 解除。
	gameRunning = false
	c.GameRunningTick()
	if st, _ := c.m.Current(); st == StatePaused {
		t.Fatal("游戏退出后应解除暂停")
	}
}

func TestController_GameRunningTickIgnoresWithoutPause(t *testing.T) {
	c := NewController(Options{
		StateDir:    t.TempDir(),
		Now:         func() time.Time { return baseTime },
		WakeNow:     func() {},
		GameRunning: func() bool { return true },
	})
	// 未暂停时游戏在跑：不改状态、不落 pause.json。
	c.GameRunningTick()
	if st, _ := c.m.Current(); st != StateIdle {
		t.Fatalf("state = %q, want idle", st)
	}
}

func TestController_StateHookNotifiedOnChange(t *testing.T) {
	var changes []State
	c := NewController(Options{
		StateDir: t.TempDir(),
		Now:      func() time.Time { return baseTime },
		WakeNow:  func() {},
	})
	c.SetStateHook(func(s State, detail string) { changes = append(changes, s) })
	c.OnAgentStatus(agent.Status{CurrentTarget: "t1"})   // idle→syncing
	c.OnAgentStatus(agent.Status{LastSuccessAt: baseTime}) // syncing→idle
	c.OnAgentStatus(agent.Status{LastSuccessAt: baseTime}) // 无变化，不通知
	if len(changes) != 2 {
		t.Fatalf("state 变化通知 = %v, want [syncing idle]", changes)
	}
}
