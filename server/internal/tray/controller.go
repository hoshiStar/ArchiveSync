package tray

import (
	"sync"
	"time"

	"archivesync/server/internal/agent"
)

// Controller 是托盘的大脑：把 agent 轮次回调（agent.Syncer.SetStatusListener）
// 与手动暂停（pause.json）合并成四态，落到状态机 m 与 status.json。
//
// 线程模型：OnAgentStatus 由同步循环调用，菜单动作由 systray 回调调用，
// 定时器在独立 goroutine——全部经 Machine / PauseStore 内部互斥收敛，
// 状态翻转与快照落盘都是小操作，可以放心在回调里同步执行。
type Controller struct {
	m        *Machine
	pause    *PauseStore
	stateDir string

	// lastSuccess 记住最近一轮成功时间：status.json 是证据文件，
	// 错误轮次回写快照时不能把「上次成功时间」抹掉。
	lastMu      sync.Mutex
	lastSuccess time.Time

	// Now 返回「当前时间」，测试可注入固定时钟；nil 用 time.Now。
	Now func() time.Time
	// WakeNow 请求 agent 立刻跑一轮（恢复备份后 60 秒内补传）；nil 忽略。
	WakeNow func()
	// GameRunning 报告 pause_when_running 命中的游戏进程是否在运行；
	// 「暂停到游戏退出」需要它。nil 视为未运行。
	GameRunning func() bool
	// OnHandoffPrompt 在接力待处置刚出现且游戏未在运行时触发一次
	//（P0-4.2 第 3 条：游戏运行中不弹模态，只在托盘提示；退出后恢复可点）。
	// GUI 在这里打开接力卡片；nil 忽略。
	OnHandoffPrompt func()
	// LogFile 是 agent 日志路径（托盘菜单「打开日志」用）。
	LogFile string

	hook func(State, string)

	// handoff 记录最近一次回调的接力待处置状态与是否已触发过自动弹出；
	// 同步循环与 GUI 都可能读，单独加锁。
	handoffMu   sync.Mutex
	handoffSeen bool
}

// Options 是 NewController 的参数包（字段含义见 Controller 注释）。
type Options struct {
	StateDir    string
	LogFile     string
	Now         func() time.Time
	WakeNow     func()
	GameRunning func() bool
}

// NewController 创建控制器。已持久化的暂停（pause.json）立即生效——
// 托盘重启后暂停仍有效（任务卡 P0-1.1 第 5 条）。
func NewController(o Options) *Controller {
	now := o.Now
	if now == nil {
		now = time.Now
	}
	c := &Controller{
		m:           NewMachine(),
		pause:       nil, // 下面赋值，LoadPause 失败时降级为空 store
		stateDir:    o.StateDir,
		Now:         now,
		WakeNow:     o.WakeNow,
		GameRunning: o.GameRunning,
		LogFile:     o.LogFile,
	}
	ps, err := LoadPause(o.StateDir)
	if err != nil {
		// pause.json 损坏不应拖垮托盘：按「未暂停」处理，让用户能手动恢复。
		ps = &PauseStore{path: pausePathOf(o.StateDir)}
	}
	c.pause = ps
	c.Recompute()
	return c
}

// Machine 暴露状态机（同包测试与 GUI 展示用）。
func (c *Controller) Machine() *Machine { return c.m }

// HandoffPending 报告最近一次 agent 回调是否带有待处置接力
// （GUI 据此选带橙色点的图标；P0-4.2 第 1 条）。
func (c *Controller) HandoffPending() bool {
	c.handoffMu.Lock()
	defer c.handoffMu.Unlock()
	return c.handoffSeen
}

// SetStateHook 注册状态变化回调（GUI 在这里换图标）。
func (c *Controller) SetStateHook(fn func(State, string)) { c.hook = fn }

// PauseCheck 给 agent.Syncer.SetPauseCheck 用：每轮开始时判断全局暂停。
func (c *Controller) PauseCheck() (bool, string) {
	return c.pause.Active(c.now())
}

// OnAgentStatus 处理 agent 轮次回调：翻译成四态、写 status.json。
// 接力待处置的出现/消失在这里检测：图标橙点即时刷新；出现且游戏未运行
// 时触发一次自动弹出钩子（OnHandoffPrompt）。
func (c *Controller) OnAgentStatus(st agent.Status) {
	c.handoffMu.Lock()
	prevHandoff := c.handoffSeen
	c.handoffSeen = st.HandoffPending
	c.handoffMu.Unlock()

	if !st.LastSuccessAt.IsZero() {
		c.lastMu.Lock()
		c.lastSuccess = st.LastSuccessAt
		c.lastMu.Unlock()
	}
	manualPaused, manualReason := c.pause.Active(c.now())
	state, detail := MapStatus(st, manualPaused, manualReason)
	notified := c.apply(state, detail)

	// 接力状态变了但托盘四态没变（如同步中期间出现接力）：重发一次
	// hook，让橙色点立刻出现/消失，不等下一次状态翻转。
	if st.HandoffPending != prevHandoff && !notified {
		c.notify(state, detail)
	}
	if st.HandoffPending && !prevHandoff && !c.gameRunningNow() {
		c.onHandoffPrompt()
	}

	snap := Snapshot{
		State:         state,
		Detail:        detail,
		CurrentTarget: st.CurrentTarget,
		LastError:     st.LastError,
	}
	c.lastMu.Lock()
	last := c.lastSuccess
	c.lastMu.Unlock()
	if !last.IsZero() {
		snap.LastSuccessAt = last.Format(time.RFC3339)
	}
	if snap.UpdatedAt == "" {
		snap.UpdatedAt = c.now().Format(time.RFC3339)
	}
	// 快照失败不影响托盘运行：它只是证据文件。
	_ = WriteSnapshot(c.stateDir, snap)
}

// PauseOneHour 手动暂停 1 小时并落盘 pause.json。
func (c *Controller) PauseOneHour() error {
	return c.pauseUntil(c.now().Add(time.Hour))
}

// PauseUntilGameExit 暂停到游戏退出并落盘 pause.json。
func (c *Controller) PauseUntilGameExit() error {
	return c.pauseUntilGameExit()
}

// Resume 解除手动暂停，立即触发一轮补传。
func (c *Controller) Resume() error {
	if err := c.pause.Resume(); err != nil {
		return err
	}
	wasPaused := false
	if st, _ := c.m.Current(); st == StatePaused {
		wasPaused = true
	}
	c.m.Resume()
	if wasPaused {
		c.wake()
		c.notify(c.m.Current())
	}
	return nil
}

// Recompute 重算暂停→状态：定时暂停到期自动解除并补传。
// 定时器与菜单动作之后都应调它一次。
func (c *Controller) Recompute() (State, string) {
	active, reason := c.pause.Active(c.now())
	if !active {
		// Active 只判读不清理；到期的 until / 已解除的 until_game_exit 在这里落盘清掉。
		if cur := c.pause.Current(); cur.UntilGameExit || !cur.Until.IsZero() {
			_ = c.pause.Resume()
		}
		if st, _ := c.m.Current(); st == StatePaused {
			c.m.Resume()
			c.wake()
			c.notify(c.m.Current())
		}
		return c.m.Current()
	}
	c.apply(StatePaused, reason)
	return c.m.Current()
}

// GameRunningTick 定时反馈游戏进程状态；「暂停到游戏退出」在此解除。
func (c *Controller) GameRunningTick() {
	running := false
	if c.GameRunning != nil {
		running = c.GameRunning()
	}
	c.pause.NotifyGameRunning(running)
	c.Recompute()
}

// pauseUntil / pauseUntilGameExit 是菜单动作的内部入口：落盘后重算状态。
func (c *Controller) pauseUntil(t time.Time) error {
	if err := c.pause.PauseUntil(t); err != nil {
		return err
	}
	c.Recompute()
	return nil
}

func (c *Controller) pauseUntilGameExit() error {
	if err := c.pause.PauseUntilGameExit(); err != nil {
		return err
	}
	c.Recompute()
	return nil
}

// apply 在状态机上翻转，并在状态变化时通知 hook。
// 返回本次是否通知了 hook（接力过渡的重发判断用）。
func (c *Controller) apply(s State, detail string) bool {
	prev, _ := c.m.Current()
	if c.m.Set(s, detail) && prev != s {
		c.notify(s, detail)
		return true
	}
	return false
}

// notify 调用状态变化 hook（无注册则忽略）。
func (c *Controller) notify(s State, detail string) {
	if c.hook != nil {
		c.hook(s, detail)
	}
}

func (c *Controller) wake() {
	if c.WakeNow != nil {
		c.WakeNow()
	}
}

// gameRunningNow 报告 pause_when_running 命中的游戏是否在运行
// （GameRunning 未注入时视为未运行）。
func (c *Controller) gameRunningNow() bool {
	return c.GameRunning != nil && c.GameRunning()
}

// onHandoffPrompt 触发接力自动弹出钩子（游戏运行中的门控已在调用前完成）。
func (c *Controller) onHandoffPrompt() {
	if c.OnHandoffPrompt != nil {
		c.OnHandoffPrompt()
	}
}

func (c *Controller) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}
