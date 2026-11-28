package tray

// P0-4.2 托盘接力提示与三种处置的测试。
//
// 覆盖任务卡验收清单的可自动化项：
//  1. 接力卡片信息与 conflicts 输出一致（设备、时间、大小）；
//  2. 卡片文案走术语表，不出现 handoff、版本 ID；
//  3. 三个按钮对应 resolve 的 keep local/remote/both；
//  4. 执行中显示进度（busy），失败保留卡片并给出错误，成功后卡片消失；
//  5. 忽略后 24 小时不再自动弹出，手动入口仍能看到；
//  6. 游戏运行中不自动弹（ShouldAutoPrompt=false），退出后恢复；
//  7. 托盘状态机：接力待处置 → 有问题（叠橙色点），处置完成回「正常」。

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"archivesync/server/internal/agent"
)

// ---------------------------------------------------------------------------
// 卡片文案：信息与 conflicts 输出一致。
// ---------------------------------------------------------------------------

func TestBuildHandoffCard(t *testing.T) {
	// 42.1 MB 的字节数（44,140,545 / 1048576 ≈ 42.1）。
	size421MB := int64(44140545)
	remoteAt := "2026-11-27T20:14:00+08:00"
	localSynced := time.Date(2026, 11, 27, 19, 30, 0, 0, time.Local)

	tests := []struct {
		name    string
		info    agent.ConflictInfo
		wantMsg string
	}{
		{
			name: "任务卡原文样例：设备/时间/大小齐全",
			info: agent.ConflictInfo{
				TargetID:        "er",
				Rel:             "ER0000.sl2",
				RemoteDevice:    "PC-B",
				RemoteCreatedAt: remoteAt,
				RemoteSize:      size421MB,
				LocalSyncedAt:   localSynced,
			},
			wantMsg: "云端有 PC-B 在 20:14 保存的新档（42.1 MB），本机是 19:30 的版本",
		},
		{
			name: "本机从未备份过该文件",
			info: agent.ConflictInfo{
				Rel:             "saves/a.save",
				RemoteDevice:    "PC-B",
				RemoteCreatedAt: remoteAt,
				RemoteSize:      size421MB,
			},
			wantMsg: "云端有 PC-B 在 20:14 保存的新档（42.1 MB），本机没有已备份的版本",
		},
		{
			name: "远端时间不可解析时省略时间从句",
			info: agent.ConflictInfo{
				Rel:             "a.save",
				RemoteDevice:    "PC-C",
				RemoteCreatedAt: "不是时间",
				RemoteSize:      2048,
				LocalSyncedAt:   localSynced,
			},
			wantMsg: "云端有 PC-C 保存的新档（2.0 KB），本机是 19:30 的版本",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			card := BuildHandoffCard(tt.info)
			if card.Message != tt.wantMsg {
				t.Fatalf("Message = %q, want %q", card.Message, tt.wantMsg)
			}
			// 卡片信息与 conflicts 输出一致：设备、时间、大小同源。
			if card.Device != tt.info.RemoteDevice {
				t.Errorf("Device = %q, want %q", card.Device, tt.info.RemoteDevice)
			}
			if card.SizeText != FormatSize(tt.info.RemoteSize) {
				t.Errorf("SizeText = %q, want %q", card.SizeText, FormatSize(tt.info.RemoteSize))
			}
			if card.FileName != filepath.Base(tt.info.Rel) {
				t.Errorf("FileName = %q, want %q", card.FileName, filepath.Base(tt.info.Rel))
			}
			if card.Rel != tt.info.Rel || card.TargetID != tt.info.TargetID {
				t.Errorf("Rel/TargetID = %q/%q, want %q/%q", card.Rel, card.TargetID, tt.info.Rel, tt.info.TargetID)
			}
		})
	}
}

func TestFormatSize(t *testing.T) {
	tests := []struct {
		in   int64
		want string
	}{
		{999, "999 B"},
		{1024, "1.0 KB"},
		{2048, "2.0 KB"},
		{1 << 20, "1.0 MB"},
		{42 << 20, "42.0 MB"},
		{int64(3.5 * 1024 * 1024 * 1024), "3.5 GB"},
	}
	for _, tt := range tests {
		if got := FormatSize(tt.in); got != tt.want {
			t.Errorf("FormatSize(%d) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// 卡片文案禁词：handoff、版本 ID、内部枚举一律不出现。
func TestHandoffCard_Glossary(t *testing.T) {
	banned := []string{"handoff", "ver_", "object_id", "queuedUpload", "pending", "resolve"}
	info := agent.ConflictInfo{
		Rel:             "ER0000.sl2",
		RemoteDevice:    "PC-B",
		RemoteCreatedAt: "2026-11-27T20:14:00+08:00",
		RemoteSize:      44140545,
		RemoteVersionID: "ver_secret12345",
		LocalSyncedAt:   time.Date(2026, 11, 27, 19, 30, 0, 0, time.Local),
	}
	card := BuildHandoffCard(info)
	for _, b := range banned {
		if bytes.Contains([]byte(card.Message), []byte(b)) {
			t.Errorf("卡片文案 %q 含禁用词 %q", card.Message, b)
		}
	}
	// 版本 ID 的值也不能泄漏进文案。
	if bytes.Contains([]byte(card.Message), []byte(info.RemoteVersionID)) {
		t.Errorf("卡片文案泄漏版本 ID: %q", card.Message)
	}
}

// 三个按钮对应 resolve 的 keep 取值，按钮文案走术语表。
func TestHandoffButtons(t *testing.T) {
	btns := HandoffButtons()
	if len(btns) != 3 {
		t.Fatalf("按钮数量 = %d, want 3", len(btns))
	}
	keeps := map[string]bool{}
	banned := []string{"handoff", "ver_", "object_id", "pending", "resolve"}
	for _, b := range btns {
		keeps[b.Keep] = true
		for _, w := range banned {
			if bytes.Contains([]byte(b.Label), []byte(w)) {
				t.Errorf("按钮 %q 含禁用词 %q", b.Label, w)
			}
		}
	}
	if !keeps[agent.KeepRemote] || !keeps[agent.KeepLocal] || !keeps[agent.KeepBoth] {
		t.Fatalf("按钮的 keep 取值不全: %v", keeps)
	}
}

// ---------------------------------------------------------------------------
// 提示器：卡片列表、自动弹出门控、24 小时忽略、处置执行。
// ---------------------------------------------------------------------------

func handoffInfo(target, rel string, size int64) agent.ConflictInfo {
	return agent.ConflictInfo{
		TargetID:        target,
		Rel:             rel,
		RemoteDevice:    "PC-B",
		RemoteCreatedAt: "2026-11-27T20:14:00+08:00",
		RemoteSize:      size,
	}
}

// fixedClock 给提示器一个可推进的时钟。
type fixedClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fixedClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fixedClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestPrompter(dir string, list func() []agent.ConflictInfo, resolve func(context.Context, string, string, string) error, clk *fixedClock) *HandoffPrompter {
	return NewHandoffPrompter(HandoffOptions{
		StateDir: dir,
		List:     list,
		Resolve:  resolve,
		Now:      clk.Now,
	})
}

func TestHandoffPrompter_CardsAndAutoPrompt(t *testing.T) {
	clk := &fixedClock{t: baseTime}
	dir := t.TempDir()
	p := newTestPrompter(dir, func() []agent.ConflictInfo { return nil }, nil, clk)

	if got := p.ShouldAutoPrompt(false); got {
		t.Fatal("没有待处置接力时不应自动弹出")
	}
	if got := p.ShouldAutoPrompt(true); got {
		t.Fatal("没有待处置接力时不应自动弹出（游戏运行中）")
	}

	p = newTestPrompter(dir, func() []agent.ConflictInfo {
		return []agent.ConflictInfo{handoffInfo("er", "ER0000.sl2", 44140545)}
	}, nil, clk)

	cards := p.Cards()
	if len(cards) != 1 || cards[0].TargetID != "er" || cards[0].Rel != "ER0000.sl2" {
		t.Fatalf("Cards = %+v", cards)
	}
	if got := p.ShouldAutoPrompt(false); !got {
		t.Fatal("有待处置接力且游戏未运行 → 应自动弹出")
	}
	if got := p.ShouldAutoPrompt(true); got {
		t.Fatal("游戏运行中 → 不弹模态，只在托盘提示")
	}
}

func TestHandoffPrompter_Ignore24h(t *testing.T) {
	clk := &fixedClock{t: baseTime}
	dir := t.TempDir()
	list := func() []agent.ConflictInfo {
		return []agent.ConflictInfo{handoffInfo("er", "ER0000.sl2", 42<<20)}
	}
	p := newTestPrompter(dir, list, nil, clk)

	if err := p.Ignore("er", "ER0000.sl2"); err != nil {
		t.Fatalf("Ignore: %v", err)
	}
	// 忽略后：不再自动弹出，但手动入口（Cards）仍可见并标注已忽略。
	if got := p.ShouldAutoPrompt(false); got {
		t.Fatal("忽略后 24 小时内不应再自动弹出")
	}
	cards := p.Cards()
	if len(cards) != 1 || !cards[0].AutoSuppressed {
		t.Fatalf("手动入口应仍能看到卡片并标注已忽略: %+v", cards)
	}
	if got := p.AutoPromptCards(); len(got) != 0 {
		t.Fatalf("AutoPromptCards = %+v, want 空", got)
	}

	// 重启托盘（重新加载）后忽略仍生效。
	p2 := newTestPrompter(dir, list, nil, clk)
	if got := p2.ShouldAutoPrompt(false); got {
		t.Fatal("重启后 24 小时内不应再自动弹出")
	}

	// 超过 24 小时：恢复自动弹出。
	clk.Advance(25 * time.Hour)
	if got := p2.ShouldAutoPrompt(false); !got {
		t.Fatal("超过 24 小时后应恢复自动弹出")
	}

	// 再重启（过期条目被清理）后仍恢复。
	_ = newTestPrompter(dir, list, nil, clk)
	p3 := newTestPrompter(dir, list, nil, clk)
	if got := p3.ShouldAutoPrompt(false); !got {
		t.Fatal("过期忽略被清理后应恢复自动弹出")
	}
}

func TestHandoffPrompter_Choose(t *testing.T) {
	clk := &fixedClock{t: baseTime}
	dir := t.TempDir()

	var calls []string
	var mu sync.Mutex
	list := func() []agent.ConflictInfo {
		mu.Lock()
		defer mu.Unlock()
		if len(calls) == 0 {
			return []agent.ConflictInfo{handoffInfo("er", "ER0000.sl2", 42<<20)}
		}
		return nil // 处置成功后 pending 已清，卡片消失。
	}
	resolve := func(_ context.Context, targetID, rel, keep string) error {
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, targetID+"/"+rel+"/"+keep)
		return nil
	}
	p := newTestPrompter(dir, list, resolve, clk)

	if err := p.Choose(context.Background(), "er", "ER0000.sl2", agent.KeepBoth); err != nil {
		t.Fatalf("Choose(both): %v", err)
	}
	mu.Lock()
	want := []string{"er/ER0000.sl2/" + agent.KeepBoth}
	if len(calls) != 1 || calls[0] != want[0] {
		mu.Unlock()
		t.Fatalf("resolve 调用 = %v, want %v", calls, want)
	}
	mu.Unlock()
	if got := p.Cards(); len(got) != 0 {
		t.Fatalf("处置成功后卡片应消失: %+v", got)
	}

	// keep 取值非法时直接拒绝，不落 resolve。
	if err := p.Choose(context.Background(), "er", "ER0000.sl2", "overwrite"); err == nil {
		t.Fatal("非法 keep 应报错")
	}
}

func TestHandoffPrompter_ChooseFailureKeepsCard(t *testing.T) {
	clk := &fixedClock{t: baseTime}
	dir := t.TempDir()
	list := func() []agent.ConflictInfo {
		return []agent.ConflictInfo{handoffInfo("er", "ER0000.sl2", 42<<20)}
	}
	resolve := func(context.Context, string, string, string) error {
		return errors.New("下载云端版本失败（本地文件未动）")
	}
	p := newTestPrompter(dir, list, resolve, clk)

	if err := p.Choose(context.Background(), "er", "ER0000.sl2", agent.KeepRemote); err == nil {
		t.Fatal("处置失败应返回错误")
	}
	cards := p.Cards()
	if len(cards) != 1 {
		t.Fatalf("处置失败后卡片应保留: %+v", cards)
	}
	if cards[0].Error == "" {
		t.Fatal("卡片应带失败原因")
	}
	if cards[0].Executing {
		t.Fatal("失败后不应再处于执行中")
	}
	// 失败不影响忽略状态：手动入口仍可重试。
	if got := p.AutoPromptCards(); len(got) != 1 {
		t.Fatalf("失败后仍应可自动提示: %+v", got)
	}
}

func TestHandoffPrompter_ChooseBusy(t *testing.T) {
	clk := &fixedClock{t: baseTime}
	dir := t.TempDir()
	release := make(chan struct{})
	list := func() []agent.ConflictInfo {
		return []agent.ConflictInfo{handoffInfo("er", "ER0000.sl2", 42<<20)}
	}
	resolve := func(context.Context, string, string, string) error {
		<-release
		return nil
	}
	p := newTestPrompter(dir, list, resolve, clk)

	errCh := make(chan error, 1)
	go func() {
		errCh <- p.Choose(context.Background(), "er", "ER0000.sl2", agent.KeepRemote)
	}()
	// 等第一笔进入执行中。
	deadline := time.Now().Add(2 * time.Second)
	for {
		cards := p.Cards()
		if len(cards) == 1 && cards[0].Executing {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("第一笔处置未进入执行中状态")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := p.Choose(context.Background(), "er", "ER0000.sl2", agent.KeepLocal); err == nil {
		t.Fatal("同一接力处置中再次点击应报错")
	}
	close(release)
	if err := <-errCh; err != nil {
		t.Fatalf("第一笔处置失败: %v", err)
	}
}

// ---------------------------------------------------------------------------
// 状态机与托盘图标：接力待处置 → 有问题（叠橙色点），完成回「正常」。
// ---------------------------------------------------------------------------

func TestMapStatus_HandoffPending(t *testing.T) {
	tests := []struct {
		name         string
		st           agent.Status
		manualPaused bool
		want         State
		wantTip      string
	}{
		{
			name:    "接力待处置 → 有问题，说明指向接力",
			st:      agent.Status{HandoffPending: true, PendingConflicts: 1},
			want:    StateError,
			wantTip: "接力",
		},
		{
			// 接力优先于同步中：轮次开始回调每秒都会置 CurrentTarget，若 syncing
			// 优先，接力待处置在稳态下每秒只存在几毫秒，四态机永远显示「同步中」，
			// 用户看不到需要处置的接力（2026-11-28 实机验证发现）。
			name:    "接力优先于同步中（接力需要用户处置，不能被轮次开始回调顶掉）",
			st:      agent.Status{HandoffPending: true, CurrentTarget: "er"},
			want:    StateError,
			wantTip: "接力",
		},
		{
			name:    "接力优先于普通错误",
			st:      agent.Status{HandoffPending: true, LastError: "上传失败"},
			want:    StateError,
			wantTip: "接力",
		},
		{
			name:         "手动暂停优先于接力",
			st:           agent.Status{HandoffPending: true},
			manualPaused: true,
			want:         StatePaused,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, detail := MapStatus(tt.st, tt.manualPaused, "已暂停至 15:00（本地时间）")
			if got != tt.want {
				t.Fatalf("state = %q (%s), want %q", got, detail, tt.want)
			}
			if tt.wantTip != "" && !bytes.Contains([]byte(detail), []byte(tt.wantTip)) {
				t.Fatalf("detail = %q, 应包含 %q", detail, tt.wantTip)
			}
			if tt.manualPaused && detail != "已暂停至 15:00（本地时间）" {
				t.Fatalf("手动暂停时 detail = %q", detail)
			}
		})
	}
}

func TestController_HandoffTransitions(t *testing.T) {
	dir := t.TempDir()
	var prompts int
	c := NewController(Options{
		StateDir:    dir,
		Now:         func() time.Time { return baseTime },
		GameRunning: func() bool { return false },
	})
	c.OnHandoffPrompt = func() { prompts++ }

	// 接力出现：钩子触发、状态有问题、HandoffPending 置位。
	c.OnAgentStatus(agent.Status{HandoffPending: true, PendingConflicts: 1})
	if st, _ := c.Machine().Current(); st != StateError {
		t.Fatalf("接力待处置时 state = %q, want error", st)
	}
	if !c.HandoffPending() {
		t.Fatal("HandoffPending 应为 true")
	}
	if prompts != 1 {
		t.Fatalf("自动弹出钩子触发次数 = %d, want 1", prompts)
	}

	// 同状态重复回调：不重复触发。
	c.OnAgentStatus(agent.Status{HandoffPending: true, PendingConflicts: 1})
	if prompts != 1 {
		t.Fatalf("重复状态不应再次触发自动弹出, got %d", prompts)
	}

	// 游戏运行中出现的接力：不自动弹出，托盘提示照常。
	c.OnAgentStatus(agent.Status{})
	c.GameRunning = func() bool { return true }
	c.OnAgentStatus(agent.Status{HandoffPending: true})
	if st, _ := c.Machine().Current(); st != StateError {
		t.Fatalf("游戏运行中接力仍应转有问题: %q", st)
	}
	if prompts != 1 {
		t.Fatalf("游戏运行中不应自动弹出, got %d", prompts)
	}

	// 处置完成：状态回「正常」，HandoffPending 复位。
	c.GameRunning = func() bool { return false }
	c.OnAgentStatus(agent.Status{LastSuccessAt: baseTime})
	if st, _ := c.Machine().Current(); st != StateIdle {
		t.Fatalf("处置完成后 state = %q, want idle", st)
	}
	if c.HandoffPending() {
		t.Fatal("处置完成后 HandoffPending 应为 false")
	}
	if prompts != 1 {
		t.Fatalf("完成不应触发自动弹出, got %d", prompts)
	}
}
