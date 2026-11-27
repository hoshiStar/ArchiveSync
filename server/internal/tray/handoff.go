package tray

// P0-4.2 的接力卡片与提示器。
//
// 分层（与包注释一致）：本文件不做任何上传/下载，处置动作通过 Resolve
// 回调委托 internal/agent 的 Syncer.ResolvePendingByPath；提示器只负责——
//   - 把 agent.ConflictInfo 翻译成用户可见的卡片文案（术语表口径，
//     不出现 handoff、版本 ID）；
//   - 三个处置按钮（对应 resolve 的 keep local/remote/both）的执行与
//     进度/失败状态；
//   - 「忽略后 24 小时不再自动弹出，托盘保留手动入口」的持久化
//     （state_dir/handoff-prompt.json，与 pause.json 同款原子写）。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"archivesync/server/internal/agent"
)

// handoffIgnoreWindow 是「忽略」的静默窗口：忽略后 24 小时内不再自动弹出，
// 手动入口（托盘菜单「查看接力」）始终可见。
const handoffIgnoreWindow = 24 * time.Hour

// handoffPromptFileName 是忽略记录的落盘文件名。
const handoffPromptFileName = "handoff-prompt.json"

// HandoffCard 是接力卡片的用户可见内容。设备/时间/大小与 conflicts 输出
// 同源（同一份 state.json 的 pending），文案统一走术语表。
type HandoffCard struct {
	TargetID string // 内部字段，不进文案
	Rel      string // 内部字段，不进文案（处置回传用）
	FileName string // 文件名（rel 最后一段），卡面主标题
	Device   string // 云端设备（与 conflicts 输出的「远端设备」同源）
	// RemoteClock 是云端保存时间（HH:mm，本机时区）；远端时间不可解析时为空。
	RemoteClock string
	// LocalClock 是本机版本时间（HH:mm）；本机从未备份过该文件时为空。
	LocalClock string
	SizeText   string // 人类可读大小（如 42.1 MB）
	Message    string // 完整一句话
}

// HandoffButton 是卡面上的一个处置按钮：keep 对应 resolve 的取值，
// Label 是用户可见文案。
type HandoffButton struct {
	Keep  string
	Label string
}

// HandoffButtons 返回三个处置按钮（顺序即显示顺序）：
// 使用云端的 / 保留本机的 / 两份都保留，另有「忽略」由页面单独提供。
func HandoffButtons() []HandoffButton {
	return []HandoffButton{
		{Keep: agent.KeepRemote, Label: "使用云端的"},
		{Keep: agent.KeepLocal, Label: "保留本机的"},
		{Keep: agent.KeepBoth, Label: "两份都保留"},
	}
}

// handoffKeeps 校验处置取值（与 agent 的 keepOptions 口径一致）。
var handoffKeeps = map[string]bool{
	agent.KeepLocal: true, agent.KeepRemote: true, agent.KeepBoth: true,
}

// FormatSize 把字节数转成用户可读大小（1024 进制，一位小数）。
func FormatSize(b int64) string {
	switch {
	case b < 1024:
		return fmt.Sprintf("%d B", b)
	case b < 1024*1024:
		return fmt.Sprintf("%.1f KB", float64(b)/1024)
	case b < 1024*1024*1024:
		return fmt.Sprintf("%.1f MB", float64(b)/(1024*1024))
	default:
		return fmt.Sprintf("%.1f GB", float64(b)/(1024*1024*1024))
	}
}

// BuildHandoffCard 把 conflicts 的一条翻译成卡片。
func BuildHandoffCard(info agent.ConflictInfo) HandoffCard {
	card := HandoffCard{
		TargetID: info.TargetID,
		Rel:      info.Rel,
		FileName: filepath.Base(info.Rel),
		Device:   info.RemoteDevice,
		SizeText: FormatSize(info.RemoteSize),
	}
	if t, err := time.Parse(time.RFC3339, info.RemoteCreatedAt); err == nil {
		card.RemoteClock = t.Local().Format("15:04")
	}
	if !info.LocalSyncedAt.IsZero() {
		card.LocalClock = info.LocalSyncedAt.Local().Format("15:04")
	}
	card.Message = buildHandoffMessage(card)
	return card
}

// buildHandoffMessage 组装卡片一句话。时间不可解析时省略对应从句，
// 本机从未备份过时如实说明——文案必须是真话，不能猜。
func buildHandoffMessage(card HandoffCard) string {
	head := fmt.Sprintf("云端有 %s", card.Device)
	if card.RemoteClock != "" {
		head += fmt.Sprintf(" 在 %s 保存的新档", card.RemoteClock)
	} else {
		head += " 保存的新档"
	}
	head += fmt.Sprintf("（%s）", card.SizeText)
	if card.LocalClock != "" {
		return head + fmt.Sprintf("，本机是 %s 的版本", card.LocalClock)
	}
	return head + "，本机没有已备份的版本"
}

// HandoffCardView 是卡片在提示器里的运行时状态（进度/失败/是否已忽略）。
type HandoffCardView struct {
	HandoffCard
	// Executing 表示处置正在执行（页面据此显示进度，按钮置灰）。
	Executing bool
	// Error 是最近一次处置失败的原文（成功后清空；卡片保留可重试）。
	Error string
	// AutoSuppressed 表示用户已忽略（24 小时内不再自动弹出）；
	// 手动入口（查看接力）仍会列出，只是标注。
	AutoSuppressed bool
}

// HandoffOptions 是 NewHandoffPrompter 的参数。
type HandoffOptions struct {
	// StateDir 是状态目录（忽略记录落 handoff-prompt.json）。
	StateDir string
	// List 返回当前待处置接力（接 agent.Syncer.ListConflicts）；nil 视为没有。
	List func() []agent.ConflictInfo
	// Resolve 执行一次处置（接 agent.Syncer.ResolvePendingByPath）；nil 时按钮报错。
	Resolve func(ctx context.Context, targetID, rel, keep string) error
	// Now 返回当前时间，测试注入固定时钟；nil 用 time.Now。
	Now func() time.Time
}

// HandoffPrompter 管理接力卡片的展示与处置：24 小时忽略持久化、
// 执行中/失败状态、自动弹出门控（游戏运行中不弹模态，只在托盘提示）。
type HandoffPrompter struct {
	mu      sync.Mutex
	path    string
	list    func() []agent.ConflictInfo
	resolve func(ctx context.Context, targetID, rel, keep string) error
	now     func() time.Time
	ignored map[string]map[string]time.Time // targetID → rel → 忽略到何时
	busy    map[string]bool
	errs    map[string]string
}

// NewHandoffPrompter 创建提示器并加载已持久化的忽略记录；
// 文件损坏按「没有忽略记录」处理，不拖垮托盘（与 pause.json 同款降级）。
func NewHandoffPrompter(o HandoffOptions) *HandoffPrompter {
	p := &HandoffPrompter{
		path:    filepath.Join(o.StateDir, handoffPromptFileName),
		list:    o.List,
		resolve: o.Resolve,
		now:     o.Now,
		ignored: map[string]map[string]time.Time{},
		busy:    map[string]bool{},
		errs:    map[string]string{},
	}
	if raw, err := os.ReadFile(p.path); err == nil && len(raw) > 0 {
		var st struct {
			Ignored map[string]map[string]time.Time `json:"ignored"`
		}
		if json.Unmarshal(raw, &st) == nil && st.Ignored != nil {
			p.ignored = st.Ignored
		}
	}
	p.pruneExpiredLocked()
	return p
}

// Cards 返回当前全部待处置卡片（含已忽略的，手动入口用），
// 按 ListConflicts 的稳定顺序输出。
func (p *HandoffPrompter) Cards() []HandoffCardView {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cardsLocked()
}

// AutoPromptCards 返回允许自动弹出的卡片（去掉 24 小时内被忽略的）。
func (p *HandoffPrompter) AutoPromptCards() []HandoffCardView {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []HandoffCardView
	for _, c := range p.cardsLocked() {
		if !c.AutoSuppressed {
			out = append(out, c)
		}
	}
	return out
}

// ShouldAutoPrompt 报告此刻是否应自动弹出接力卡片：
// 有未忽略的待处置接力，且游戏未在运行（运行中只保留托盘橙点提示，
// 不弹模态；退出后恢复可点）。
func (p *HandoffPrompter) ShouldAutoPrompt(gameRunning bool) bool {
	if gameRunning {
		return false
	}
	return len(p.AutoPromptCards()) > 0
}

// Ignore 忽略一条接力：24 小时内不再自动弹出，手动入口保留。
func (p *HandoffPrompter) Ignore(targetID, rel string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ignored[targetID] == nil {
		p.ignored[targetID] = map[string]time.Time{}
	}
	p.ignored[targetID][rel] = p.currentTime().Add(handoffIgnoreWindow)
	delete(p.errs, handoffKey(targetID, rel))
	p.pruneExpiredLocked()
	return p.saveLocked()
}

// Choose 执行一次处置（三个按钮共用入口）。
//
// 同一条接力处置中时拒绝重复点击；失败保留卡片并记录原文，可重试；
// 成功后 agent 侧清 pending，卡片在下次 Cards() 自然消失，托盘状态
// 经 agent 的状态回调回「正常」。
func (p *HandoffPrompter) Choose(ctx context.Context, targetID, rel, keep string) error {
	if !handoffKeeps[keep] {
		return fmt.Errorf("处置选项必须是 %s、%s 或 %s 之一", agent.KeepLocal, agent.KeepRemote, agent.KeepBoth)
	}
	if p.resolve == nil {
		return errors.New("同步循环未就绪，处置暂不可用")
	}
	key := handoffKey(targetID, rel)
	p.mu.Lock()
	if p.busy[key] {
		p.mu.Unlock()
		return errors.New("该接力正在处置中，请稍候")
	}
	p.busy[key] = true
	p.mu.Unlock()

	err := p.resolve(ctx, targetID, rel, keep)

	p.mu.Lock()
	delete(p.busy, key)
	if err != nil {
		p.errs[key] = err.Error()
	} else {
		delete(p.errs, key)
	}
	p.mu.Unlock()
	return err
}

// cardsLocked 组装卡片视图。调用方必须已持有 p.mu。
func (p *HandoffPrompter) cardsLocked() []HandoffCardView {
	if p.list == nil {
		return nil
	}
	var out []HandoffCardView
	for _, info := range p.list() {
		v := HandoffCardView{HandoffCard: BuildHandoffCard(info)}
		key := handoffKey(info.TargetID, info.Rel)
		v.Executing = p.busy[key]
		v.Error = p.errs[key]
		if until, ok := p.ignored[info.TargetID][info.Rel]; ok && until.After(p.currentTime()) {
			v.AutoSuppressed = true
		}
		out = append(out, v)
	}
	return out
}

// pruneExpiredLocked 清理过期的忽略记录。调用方必须已持有 p.mu。
func (p *HandoffPrompter) pruneExpiredLocked() {
	now := p.currentTime()
	for t, m := range p.ignored {
		for rel, until := range m {
			if !until.After(now) {
				delete(m, rel)
			}
		}
		if len(m) == 0 {
			delete(p.ignored, t)
		}
	}
}

// saveLocked 原子落盘忽略记录（临时文件 + rename）。调用方必须已持有 p.mu。
func (p *HandoffPrompter) saveLocked() error {
	if p.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p.path), 0o755); err != nil {
		return fmt.Errorf("创建状态目录失败: %w", err)
	}
	st := struct {
		Ignored map[string]map[string]time.Time `json:"ignored"`
	}{Ignored: p.ignored}
	raw, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化忽略记录失败: %w", err)
	}
	tmp := p.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return fmt.Errorf("写忽略记录临时文件失败: %w", err)
	}
	if err := os.Rename(tmp, p.path); err != nil {
		return fmt.Errorf("落忽略记录失败: %w", err)
	}
	return nil
}

func (p *HandoffPrompter) currentTime() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

// handoffKey 是运行时状态映射的键。
func handoffKey(targetID, rel string) string {
	return targetID + "\x1f" + rel
}
