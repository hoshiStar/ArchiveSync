// Package tray 是托盘壳（任务卡 P0-1.1）：四态状态机、暂停持久化、单实例锁，
// 以及 Windows/macOS 的图形入口（build tags 隔离，其他平台用 stub）。
//
// 分层：本包不直接碰文件上传，同步动作全部委托 internal/agent 的 Syncer；
// 托盘只负责「把 agent 的轮次状态翻译成用户可见的四态」和菜单动作。
package tray

import "sync"

// State 是托盘的四态。用户可见文案见任务卡术语表：正常 / 同步中 / 已暂停 / 有问题。
type State string

const (
	StateIdle    State = "idle"    // 正常
	StateSyncing State = "syncing" // 同步中
	StatePaused  State = "paused"  // 已暂停
	StateError   State = "error"   // 有问题
)

// Machine 是带互斥的四态状态机。
//
// 互斥规则：任意时刻只有一个状态；手动暂停（paused）优先级最高，
// agent 回报的其他状态在 paused 期间一律被拒绝，只有 Resume() 能退出暂停——
// 否则轮询回调会在用户手动暂停的 1 小时里把图标又翻回「同步中」。
type Machine struct {
	mu     sync.Mutex
	state  State
	detail string
}

// NewMachine 创建状态机，初始 idle。
func NewMachine() *Machine { return &Machine{state: StateIdle} }

// Current 返回当前状态与说明。
func (m *Machine) Current() (State, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state, m.detail
}

// Set 尝试切换状态，返回是否生效。paused 期间除 paused 外的请求一律拒绝。
func (m *Machine) Set(s State, detail string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state == StatePaused && s != StatePaused {
		return false
	}
	m.state, m.detail = s, detail
	return true
}

// Resume 退出手动暂停，回到 idle（未暂停时无副作用）。
func (m *Machine) Resume() (State, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.state == StatePaused {
		m.state, m.detail = StateIdle, ""
	}
	return m.state, m.detail
}
