package tray

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Pause 是 pause.json 的内容：until（定时暂停）或 until_game_exit（暂停到游戏退出），
// 两者互斥使用，哪个字段有值按哪个生效（任务卡 P0-1.1 第 5 条）。
type Pause struct {
	// Until 定时暂停的截止时间（RFC3339，带时区）。
	Until time.Time `json:"until,omitempty"`
	// UntilGameExit 为 true 表示「暂停到游戏退出」。
	UntilGameExit bool `json:"until_game_exit,omitempty"`
}

// PauseStore 把手动暂停持久化到 state_dir/pause.json，托盘重启后仍生效。
type PauseStore struct {
	path string

	// Now 返回「当前时间」，测试可注入固定时钟；nil 用 time.Now。
	// LoadPause 的过期清理也走这里：否则固定时钟单测里，写盘后
	// 重新加载会被真实墙钟误判为已过期（暂停丢失）。
	now func() time.Time

	mu             sync.Mutex
	p              Pause
	sawGameRunning bool // until_game_exit：这轮暂停里见过游戏在跑，才等它的退出
}

const pauseFileName = "pause.json"

// pausePathOf 返回状态目录下的 pause.json 路径（降级路径用）。
func pausePathOf(stateDir string) string {
	return filepath.Join(stateDir, pauseFileName)
}

// LoadPause 读取暂停状态；文件不存在是正常路径（从未暂停过）。
// 已过期的 until 在加载时顺带清掉，避免残留一个永远过期的文件。
func LoadPause(stateDir string) (*PauseStore, error) {
	return LoadPauseWithClock(stateDir, nil)
}

// LoadPauseWithClock 同 LoadPause，但过期判断用注入的时钟（托盘主程序与单测用）。
func LoadPauseWithClock(stateDir string, now func() time.Time) (*PauseStore, error) {
	s := &PauseStore{path: filepath.Join(stateDir, pauseFileName), now: now}
	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取暂停状态失败: %w", err)
	}
	if len(raw) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(raw, &s.p); err != nil {
		return nil, fmt.Errorf("解析暂停状态失败: %w", err)
	}
	if !s.p.Until.IsZero() && !s.p.Until.After(s.currentTime()) {
		// until 已过期：清掉，等同未暂停。
		s.p = Pause{}
		if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("清理过期暂停状态失败: %w", err)
		}
	}
	return s, nil
}

// PauseUntil 设置定时暂停并立即落盘。
func (s *PauseStore) PauseUntil(t time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.p = Pause{Until: t}
	s.sawGameRunning = false
	return s.save()
}

// PauseUntilGameExit 设置「暂停到游戏退出」并立即落盘。
func (s *PauseStore) PauseUntilGameExit() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.p = Pause{UntilGameExit: true}
	s.sawGameRunning = false
	return s.save()
}

// Resume 解除暂停并删除 pause.json。
func (s *PauseStore) Resume() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.p = Pause{}
	s.sawGameRunning = false
	if err := os.Remove(s.path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删除暂停状态失败: %w", err)
	}
	return nil
}

// Active 返回当前是否暂停生效，以及给用户看的原因。
func (s *PauseStore) Active(now time.Time) (bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.p.Until.IsZero() {
		if now.Before(s.p.Until) {
			return true, fmt.Sprintf("已暂停至 %s（本地时间）", s.p.Until.Local().Format("15:04"))
		}
		return false, ""
	}
	if s.p.UntilGameExit {
		return true, "已暂停，游戏退出后自动恢复"
	}
	return false, ""
}

// NotifyGameRunning 向暂停状态反馈游戏进程是否在运行。
// 「暂停到游戏退出」需要先见过游戏在跑、再见到它退出，才解除——
// 托盘刚启动时游戏本来就没在跑，不能算「已退出」。
func (s *PauseStore) NotifyGameRunning(running bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.p.UntilGameExit {
		return
	}
	if running {
		s.sawGameRunning = true
		return
	}
	if s.sawGameRunning {
		s.p = Pause{}
		s.sawGameRunning = false
		_ = os.Remove(s.path)
	}
}

// Current 返回当前暂停配置的副本。
func (s *PauseStore) Current() Pause {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.p
}

// currentTime 返回当前时间（可注入时钟，未注入用墙钟）。
func (s *PauseStore) currentTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// save 落盘：写临时文件再 rename，与 state.json 的原子写同款，断电不留半截 JSON。
// 调用方必须已持有 s.mu。
func (s *PauseStore) save() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return fmt.Errorf("创建状态目录失败: %w", err)
	}
	raw, err := json.MarshalIndent(s.p, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化暂停状态失败: %w", err)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("写暂停临时文件失败: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("落暂停文件失败: %w", err)
	}
	return nil
}
