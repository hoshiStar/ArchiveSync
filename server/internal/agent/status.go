package agent

import (
	"sync"
	"time"
)

// Status 是 agent 轮次状态的对外快照（任务卡 P0-1.1）。
//
// 托盘（internal/tray）据此驱动四态状态机 idle/syncing/paused/error；
// CLI 与日志的输出不受影响。字段口径：
//   - LastSuccessAt：最近一次成功完成一轮同步的时间（零值 = 从未成功）；
//   - CurrentTarget：正在同步的目标 ID（空 = 当前没有目标在跑）；
//   - LastError：最近一次轮次失败的摘要，成功一轮后清空；
//   - Paused/PauseReason：全局暂停生效中及其原因（托盘手动暂停经
//     SetPauseCheck 注入；游戏运行中按目标跳过只写日志，不算全局暂停）。
type Status struct {
	LastSuccessAt time.Time `json:"last_success_at"`
	CurrentTarget string    `json:"current_target,omitempty"`
	LastError     string    `json:"last_error,omitempty"`
	Paused        bool      `json:"paused"`
	PauseReason   string    `json:"pause_reason,omitempty"`
	// HandoffPending / PendingConflicts：有待处置接力及其数量（P0-4.1）。
	// 托盘据此转「接力」态并显示处置入口（P0-4.2）；CLI 不受影响。
	HandoffPending   bool `json:"handoff_pending,omitempty"`
	PendingConflicts int  `json:"pending_conflicts,omitempty"`
}

// StatusListener 在状态变化时被调用。它由同步循环直接调用，必须轻量
// （不得阻塞、不得再回调 Syncer），托盘侧只做内存状态翻转与一次小文件落盘。
type StatusListener func(Status)

// statusHub 集中管理 Status 快照与监听器，带互斥。
type statusHub struct {
	mu       sync.Mutex
	st       Status
	listener StatusListener
}

// snapshot 返回当前快照。
func (h *statusHub) snapshot() Status {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.st
}

// update 在锁内修改快照；发生变化时在锁外调用监听器，避免监听器
// 反向调用 Syncer 造成死锁。
func (h *statusHub) update(fn func(*Status)) {
	h.mu.Lock()
	before := h.st
	fn(&h.st)
	after := h.st
	listener := h.listener
	h.mu.Unlock()
	if listener != nil && before != after {
		listener(after)
	}
}

// setListener 注册监听器（nil = 取消）。
func (h *statusHub) setListener(fn StatusListener) {
	h.mu.Lock()
	h.listener = fn
	h.mu.Unlock()
}
