package tray

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"archivesync/server/internal/agent"
)

func TestMachine_Transitions(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(*Machine) // 从 NewMachine() 之后依次执行
		wantState  State
		wantDetail string
	}{
		{
			name:      "初始为 idle",
			setup:     func(*Machine) {},
			wantState: StateIdle,
		},
		{
			name: "idle → syncing",
			setup: func(m *Machine) {
				m.Set(StateSyncing, "demo")
			},
			wantState:  StateSyncing,
			wantDetail: "demo",
		},
		{
			name: "syncing → error",
			setup: func(m *Machine) {
				m.Set(StateSyncing, "demo")
				m.Set(StateError, "上传失败")
			},
			wantState:  StateError,
			wantDetail: "上传失败",
		},
		{
			name: "error → syncing → idle",
			setup: func(m *Machine) {
				m.Set(StateError, "x")
				m.Set(StateSyncing, "demo")
				m.Set(StateIdle, "")
			},
			wantState: StateIdle,
		},
		{
			name: "进入 paused",
			setup: func(m *Machine) {
				m.Set(StatePaused, "已暂停至 15:00")
			},
			wantState:  StatePaused,
			wantDetail: "已暂停至 15:00",
		},
		{
			name: "paused 期间拒绝其他态（互斥）",
			setup: func(m *Machine) {
				m.Set(StatePaused, "已暂停")
				if m.Set(StateSyncing, "demo") {
					t.Error("paused 期间 Set(syncing) 不应生效")
				}
				if m.Set(StateError, "x") {
					t.Error("paused 期间 Set(error) 不应生效")
				}
				if m.Set(StateIdle, "") {
					t.Error("paused 期间 Set(idle) 不应生效")
				}
			},
			wantState:  StatePaused,
			wantDetail: "已暂停",
		},
		{
			name: "Resume 退出 paused 回 idle",
			setup: func(m *Machine) {
				m.Set(StatePaused, "已暂停")
				m.Resume()
			},
			wantState: StateIdle,
		},
		{
			name: "未暂停时 Resume 无副作用",
			setup: func(m *Machine) {
				m.Set(StateSyncing, "demo")
				m.Resume()
			},
			wantState:  StateSyncing,
			wantDetail: "demo",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := NewMachine()
			tt.setup(m)
			got, detail := m.Current()
			if got != tt.wantState {
				t.Fatalf("state = %q, want %q", got, tt.wantState)
			}
			if detail != tt.wantDetail {
				t.Fatalf("detail = %q, want %q", detail, tt.wantDetail)
			}
		})
	}
}

func TestMachine_ConcurrentSetHoldsOneState(t *testing.T) {
	m := NewMachine()
	states := []State{StateIdle, StateSyncing, StateError}
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			m.Set(states[i%len(states)], "并发")
		}(i)
	}
	wg.Wait()
	got, _ := m.Current()
	switch got {
	case StateIdle, StateSyncing, StateError:
	default:
		t.Fatalf("并发后出现非法状态 %q", got)
	}
}

func TestPauseStore_PersistAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()

	tests := []struct {
		name      string
		setup     func(*PauseStore) error
		wantOnce  bool // 本次进程内是否生效
		wantLater bool // 重新 LoadPause（模拟重启）后是否仍生效
	}{
		{
			name: "暂停 1 小时：重启后仍生效",
			setup: func(p *PauseStore) error {
				return p.PauseUntil(now.Add(time.Hour))
			},
			wantOnce:  true,
			wantLater: true,
		},
		{
			name: "过期 until：重启后视为未暂停",
			setup: func(p *PauseStore) error {
				return p.PauseUntil(now.Add(-time.Minute))
			},
			wantOnce:  false,
			wantLater: false,
		},
		{
			name: "暂停到游戏退出：重启后仍生效",
			setup: func(p *PauseStore) error {
				return p.PauseUntilGameExit()
			},
			wantOnce:  true,
			wantLater: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := LoadPause(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := tt.setup(p); err != nil {
				t.Fatal(err)
			}
			active, reason := p.Active(now)
			if active != tt.wantOnce {
				t.Fatalf("Active = %v (%s), want %v", active, reason, tt.wantOnce)
			}
			if tt.wantOnce && reason == "" {
				t.Fatal("生效时应返回暂停原因")
			}

			p2, err := LoadPause(dir) // 模拟托盘重启
			if err != nil {
				t.Fatal(err)
			}
			active2, _ := p2.Active(now.Add(time.Second))
			if active2 != tt.wantLater {
				t.Fatalf("重启后 Active = %v, want %v", active2, tt.wantLater)
			}
		})
	}
}

func TestPauseStore_GameExitClearsPause(t *testing.T) {
	dir := t.TempDir()
	p, err := LoadPause(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.PauseUntilGameExit(); err != nil {
		t.Fatal(err)
	}
	p.NotifyGameRunning(true) // 游戏在跑
	if active, _ := p.Active(time.Now()); !active {
		t.Fatal("游戏运行中暂停应继续生效")
	}
	p.NotifyGameRunning(false) // 游戏退出 → 解除
	if active, _ := p.Active(time.Now()); active {
		t.Fatal("游戏退出后应自动恢复")
	}
	p2, err := LoadPause(dir)
	if err != nil {
		t.Fatal(err)
	}
	if active, _ := p2.Active(time.Now()); active {
		t.Fatal("解除后 pause.json 不应残留生效状态")
	}
}

func TestPauseStore_ResumeRemovesFile(t *testing.T) {
	dir := t.TempDir()
	p, err := LoadPause(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.PauseUntil(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := p.Resume(); err != nil {
		t.Fatal(err)
	}
	if active, _ := p.Active(time.Now()); active {
		t.Fatal("Resume 后不应再暂停")
	}
	if _, err := os.Stat(filepath.Join(dir, "pause.json")); !os.IsNotExist(err) {
		t.Fatalf("Resume 后 pause.json 应被删除，stat err = %v", err)
	}
}

func TestMapStatus(t *testing.T) {
	base := agent.Status{}
	tests := []struct {
		name         string
		agentStatus  agent.Status
		manualPause  bool
		manualReason string
		want         State
	}{
		{name: "干净状态 → idle", agentStatus: base, want: StateIdle},
		{
			name:        "有目标在跑 → syncing",
			agentStatus: agent.Status{CurrentTarget: "demo"},
			want:        StateSyncing,
		},
		{
			name:        "最近有错误 → error",
			agentStatus: agent.Status{LastError: "上传失败"},
			want:        StateError,
		},
		{
			name:        "agent 侧暂停 → paused",
			agentStatus: agent.Status{Paused: true, PauseReason: "已暂停至 15:00"},
			want:        StatePaused,
		},
		{
			name:         "手动暂停优先于 syncing",
			agentStatus:  agent.Status{CurrentTarget: "demo"},
			manualPause:  true,
			manualReason: "已暂停，游戏退出后恢复",
			want:         StatePaused,
		},
		{
			name:        "错误优先于 idle，但低于暂停",
			agentStatus: agent.Status{LastError: "x", CurrentTarget: "demo"},
			want:        StateSyncing,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, detail := MapStatus(tt.agentStatus, tt.manualPause, tt.manualReason)
			if got != tt.want {
				t.Fatalf("state = %q (%s), want %q", got, detail, tt.want)
			}
			if tt.manualPause && detail != tt.manualReason {
				t.Fatalf("手动暂停时 detail = %q, want %q", detail, tt.manualReason)
			}
		})
	}
}

func TestWriteSnapshot_RoundTripAndAtomic(t *testing.T) {
	dir := t.TempDir()
	snap := Snapshot{
		State:         StateSyncing,
		Detail:        "demo",
		LastSuccessAt: time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC).Format(time.RFC3339),
		CurrentTarget: "demo",
		UpdatedAt:     time.Date(2026, 11, 27, 15, 1, 0, 0, time.UTC).Format(time.RFC3339),
	}
	if err := WriteSnapshot(dir, snap); err != nil {
		t.Fatal(err)
	}
	got, err := ReadSnapshot(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != StateSyncing || got.Detail != "demo" {
		t.Fatalf("回读不符: %+v", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("临时文件残留: %s", e.Name())
		}
	}
}
