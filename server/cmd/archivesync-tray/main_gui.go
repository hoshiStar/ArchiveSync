//go:build windows || darwin

// Command archivesync-tray 是 ArchiveSync 的托盘壳（任务卡 P0-1.1）。
//
// 构建说明（Windows 构建参数按任务卡要求写在此处）：
//
//	Windows（无控制台窗口；systray 在 Windows 上是纯 Go，无 cgo）：
//	  GOOS=windows go build -ldflags "-H windowsgui" -o archivesync-tray.exe ./cmd/archivesync-tray
//	macOS（允许 cgo，菜单栏生命周期由 systray 处理）：
//	  go build -o archivesync-tray ./cmd/archivesync-tray
//	其他平台：main_stub.go 占位，GOOS=linux go build ./... 必须通过。
//
// 职责边界：托盘只做「状态可见 + 菜单动作 + 暂停持久化 + 单实例」，
// 同步逻辑全部委托 internal/agent 的 Syncer（同进程跑 Run 循环，
// 由轮次回调驱动四态状态机，见 internal/tray/controller.go）。
// 本地 Web 设置页（首次向导，P0-1.3）由 internal/tray/web 提供，
// 监听 127.0.0.1 随机端口，菜单「打开设置」带一次性 token 打开默认浏览器。
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/getlantern/systray"

	"archivesync/server/internal/agent"
	"archivesync/server/internal/tray"
	"archivesync/server/internal/tray/web"
)

// tickerInterval 是游戏进程/暂停到期的巡检周期。任务卡验收「恢复后 60 秒内
// 补传」要求解除暂停后很快触发一轮；30 秒巡检 + WakeNow 立即补传满足它。
const tickerInterval = 30 * time.Second

func main() {
	cfgPath := flag.String("config", "config.json", "配置文件路径")
	flag.Parse()

	// startupCfg 是启动时读到的配置（损坏/缺失时为 nil）：下面开机自启对齐要知道
	// 用户是否勾了自启；读不到就不动系统项（不能凭空删掉用户勾过的注册）。
	startupCfg, stateDir, cfgErr := loadSetup(*cfgPath)
	if cfgErr != nil {
		// 配置损坏/缺失时托盘仍要启动（设计文档 §12：给出修复入口）；
		// 状态目录退回当前目录，保证 pause.json/status.json/tray.log 仍可落。
		if stateDir == "" {
			stateDir = fallbackStateDir()
		}
	}

	logFile := filepath.Join(stateDir, "tray.log")
	logger := newLogger(logFile)

	// 单实例锁（Windows 命名互斥体 / 其他平台 flock）：二次启动 1 秒内静默退出，
	// 不产生双份上传。聚焦回调保持托盘状态可见（设置页由菜单入口负责）。
	onFocus := func() {
		logger.Printf("二次启动触发聚焦：如需配置，请从托盘菜单「打开设置」进入")
	}
	lock, ok, err := tray.AcquireInstance(stateDir, onFocus)
	if err != nil {
		logger.Printf("单实例锁获取失败: %v", err)
		fmt.Fprintln(os.Stderr, "单实例锁获取失败:", err)
		os.Exit(1)
	}
	if !ok {
		// 已有实例在跑：立即退出。
		return
	}
	defer lock.Release()
	watchFocusSignal(onFocus)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c := tray.NewController(tray.Options{
		StateDir: stateDir,
		LogFile:  logFile,
	})

	// ---- 开机自启注册（P0-1.4）----
	// 系统项（Windows HKCU Run 键 / macOS LaunchAgent）与 tray.autostart 双向同步：
	// 启动时按配置对齐一次（勾选→幂等注册；关闭但有残留→静默清理），
	// 之后向导提交时由 web.Options.Autostart 同步。自启参数里带 -config 绝对路径，
	// 因为系统项不在用户工作目录拉起进程。任何失败只记日志，托盘照常启动。
	autostart := tray.NewAutostart(
		tray.NewAutostartRegistrar(tray.AutostartOptions{Args: tray.AutostartArgs(*cfgPath)}),
		logger.Printf,
	)
	if startupCfg != nil {
		autostart.Sync(startupCfg.Tray.Autostart)
	}

	// ---- 同步循环（可重载）----
	// 向导写盘成功（web.OnConfigSaved）后先停旧循环再起新循环，
	// 这是「GUI 与 config.json 双向同步」落到托盘状态的闭环。
	var syncMu sync.Mutex
	var syncCancel context.CancelFunc
	var syncWake func()
	var syncCfg *agent.Config
	var syncerCur *agent.Syncer

	syncAvailable := func() bool {
		syncMu.Lock()
		defer syncMu.Unlock()
		return syncWake != nil
	}
	reportUnavailable := func(msg string) {
		// 配置/令牌不可用：状态机直接落「有问题」，快照同样落盘可查；
		// 修复入口是托盘菜单「打开设置」（设置页不依赖配置即可启动）。
		c.Machine().Set(tray.StateError, msg)
		logger.Print(msg)
		_ = tray.WriteSnapshot(stateDir, tray.Snapshot{State: tray.StateError, Detail: msg})
	}
	startSync := func() {
		syncMu.Lock()
		defer syncMu.Unlock()
		if syncCancel != nil {
			syncCancel()
			syncCancel = nil
			syncWake = nil
			syncCfg = nil
		}
		cfg, err := agent.LoadConfig(*cfgPath)
		if err != nil {
			syncMu.Unlock()
			reportUnavailable("配置不可用：" + err.Error() + "（可从托盘菜单「打开设置」重新配置）")
			syncMu.Lock()
			return
		}
		syncer, err := newSyncer(cfg, *cfgPath, stateDir, logger)
		if err != nil {
			syncMu.Unlock()
			reportUnavailable("同步初始化失败：" + err.Error())
			syncMu.Lock()
			return
		}
		syncer.SetStatusListener(c.OnAgentStatus)
		syncer.SetPauseCheck(c.PauseCheck)
		sctx, sCancel := context.WithCancel(ctx)
		syncCancel = sCancel
		syncWake = syncer.WakeNow
		syncCfg = cfg
		syncerCur = syncer
		go func() {
			if err := syncer.Run(sctx); err != nil {
				logger.Printf("同步循环退出: %v", err)
			}
		}()
	}
	wake := func() {
		syncMu.Lock()
		w := syncWake
		syncMu.Unlock()
		if w != nil {
			w()
		}
	}
	gameRunning := func() bool {
		syncMu.Lock()
		cfg := syncCfg
		syncMu.Unlock()
		return cfg != nil && anyGameRunning(cfg)
	}
	c.WakeNow = wake
	c.GameRunning = gameRunning

	// ---- 接力提示与三种处置（P0-4.2）----
	// 卡片列表与处置动作接当前同步循环；同步循环随配置重载重建，
	// 用闭包在调用时取当前实例。
	listConflicts := func() []agent.ConflictInfo {
		syncMu.Lock()
		s := syncerCur
		syncMu.Unlock()
		if s == nil {
			return nil
		}
		return s.ListConflicts()
	}
	resolveByPath := func(ctx context.Context, targetID, rel, keep string) error {
		syncMu.Lock()
		s := syncerCur
		syncMu.Unlock()
		if s == nil {
			return fmt.Errorf("同步循环未就绪，处置暂不可用")
		}
		_, err := s.ResolvePendingByPath(ctx, targetID, rel, keep)
		return err
	}
	handoff := tray.NewHandoffPrompter(tray.HandoffOptions{
		StateDir: stateDir,
		List:     listConflicts,
		Resolve:  resolveByPath,
	})

	startSync()

	// ---- 本地 Web 设置页（127.0.0.1 随机端口 + 一次性 token）----
	// 不依赖配置有效性：配置损坏时它就是修复入口。
	ws := web.New(web.Options{
		ConfigPath:    *cfgPath,
		Platform:      runtime.GOOS,
		HandoffCards:  handoff.Cards,
		HandoffChoose: handoff.Choose,
		HandoffIgnore: func(targetID, rel string) {
			// 落盘失败只记日志：静默丢失最多多提醒一次，不阻断页面操作。
			if err := handoff.Ignore(targetID, rel); err != nil {
				logger.Printf("忽略接力写盘失败: %v", err)
			}
		},
		Autostart: autostart,
		OnConfigSaved: func(cfg *agent.Config) {
			logger.Printf("设置页写入新配置（%d 个目标），重载同步循环", len(cfg.Targets))
			startSync()
		},
	})
	if err := ws.Start(); err != nil {
		logger.Printf("本地设置页启动失败（菜单「打开设置」将不可用）: %v", err)
	} else {
		defer ws.Close()
	}
	openHandoff := func() {
		if err := openPath(ws.HandoffURL()); err != nil {
			logger.Printf("打开接力处置页失败: %v", err)
		}
	}
	// 接力刚出现且游戏未在运行时自动打开处置页（游戏运行中不弹模态，
	// 只靠托盘橙色点提示；门控在 Controller.OnAgentStatus 里完成）。
	c.OnHandoffPrompt = openHandoff

	// iconFor 选状态图标：接力待处置时叠加橙色点（P0-4.2 第 1 条），
	// 否则用纯状态色。
	iconFor := func(s tray.State) []byte {
		if c.HandoffPending() {
			if runtime.GOOS == "windows" {
				return tray.IconICOBadged(s)
			}
			return tray.IconPNGBadged(s)
		}
		return iconData(s)
	}

	// 巡检：暂停到期自动解除并补传；「暂停到游戏退出」靠游戏进程反馈解除。
	go func() {
		t := time.NewTicker(tickerInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.GameRunningTick()
			}
		}
	}()

	onReady := func() {
		menus := map[tray.MenuAction]*systray.MenuItem{}
		for _, it := range tray.MenuItems() {
			if it.Action == tray.MenuQuit {
				systray.AddSeparator()
			}
			mi := systray.AddMenuItem(it.Title, it.Tooltip)
			menus[it.Action] = mi
		}
		if !syncAvailable() {
			// 配置不可用：同步类动作全部置灰，只留 打开设置 / 打开日志 / 退出。
			menus[tray.MenuBackupNow].Disable()
			menus[tray.MenuPauseOneHour].Disable()
			menus[tray.MenuPauseUntilGameExit].Disable()
			menus[tray.MenuResume].Disable()
		} else {
			menus[tray.MenuResume].Disable() // 初始未暂停
		}

		onClick := func(mi *systray.MenuItem, fn func()) {
			// getlantern/systray v1.2.2 的回调是 chan struct{}，每个菜单项
			// 单独起 goroutine 消费，点击处理不会互相阻塞。
			go func() {
				for range mi.ClickedCh {
					fn()
				}
			}()
		}
		onClick(menus[tray.MenuBackupNow], wake)
		onClick(menus[tray.MenuPauseOneHour], func() {
			if err := c.PauseOneHour(); err != nil {
				logger.Printf("暂停 1 小时失败: %v", err)
			}
		})
		onClick(menus[tray.MenuPauseUntilGameExit], func() {
			if err := c.PauseUntilGameExit(); err != nil {
				logger.Printf("暂停到游戏退出失败: %v", err)
			}
		})
		onClick(menus[tray.MenuResume], func() {
			if err := c.Resume(); err != nil {
				logger.Printf("恢复备份失败: %v", err)
			}
		})
		onClick(menus[tray.MenuOpenSettings], func() {
			// 设置页入口：每次点击生成新的一次性 token，只进一次页面。
			if err := openPath(ws.SettingsURL()); err != nil {
				logger.Printf("打开设置页失败: %v", err)
			}
		})
		onClick(menus[tray.MenuOpenHistory], func() {
			// 历史浏览页不在 P0-1.3 验收清单（卡面只含设置页与向导），
			// 保持占位并在日志留痕，待后续卡补页面。
			logger.Printf("查看历史：历史浏览页待后续任务卡实现")
		})
		onClick(menus[tray.MenuViewHandoff], openHandoff)
		onClick(menus[tray.MenuOpenLog], func() {
			if err := openPath(logFile); err != nil {
				logger.Printf("打开日志失败: %v", err)
			}
		})
		onClick(menus[tray.MenuQuit], func() { systray.Quit() })

		c.SetStateHook(func(s tray.State, detail string) {
			systray.SetIcon(iconFor(s))
			systray.SetTooltip(tipFor(s, detail))
			if !syncAvailable() {
				return
			}
			if s == tray.StatePaused {
				menus[tray.MenuPauseOneHour].Disable()
				menus[tray.MenuPauseUntilGameExit].Disable()
				menus[tray.MenuResume].Enable()
			} else {
				menus[tray.MenuPauseOneHour].Enable()
				menus[tray.MenuPauseUntilGameExit].Enable()
				menus[tray.MenuResume].Disable()
			}
		})

		// 初始图标/提示：NewController 已把持久化暂停算进状态机。
		st, detail := c.Machine().Current()
		systray.SetIcon(iconFor(st))
		systray.SetTooltip(tipFor(st, detail))
	}

	systray.Run(onReady, func() {
		cancel()
		_ = lock.Release()
	})
}

// loadSetup 读配置并解析状态目录；任一步失败都允许托盘降级启动。
func loadSetup(path string) (*agent.Config, string, error) {
	cfg, err := agent.LoadConfig(path)
	if err != nil {
		return nil, "", err
	}
	dir, err := cfg.StateDirPath(path)
	if err != nil {
		return cfg, "", err
	}
	return cfg, dir, nil
}

// newSyncer 组装 agent 同步器；令牌缺失/状态损坏时返回错误（托盘降级为错误态）。
func newSyncer(cfg *agent.Config, cfgPath, stateDir string, logger *log.Logger) (*agent.Syncer, error) {
	token, err := cfg.Token(cfgPath)
	if err != nil {
		return nil, err
	}
	state, err := agent.LoadState(stateDir)
	if err != nil {
		return nil, err
	}
	client := agent.NewClient(cfg.Server.BaseURL, token)
	return agent.NewSyncer(cfg, client, state, logger), nil
}

// newLogger 同时写 tray.log 与 stderr；文件打不开时退回 stderr（不阻断启动）。
func newLogger(path string) *log.Logger {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return log.New(os.Stderr, "", log.LstdFlags)
	}
	return log.New(io.MultiWriter(f, os.Stderr), "", log.LstdFlags)
}

// fallbackStateDir 在配置读不出来时兜底：托盘自身仍要有地方落日志与锁文件。
func fallbackStateDir() string {
	wd, err := os.Getwd()
	if err != nil {
		return "."
	}
	return wd
}

// iconData 按平台选图标格式：Windows 通知区要 ICO，macOS 菜单栏要 PNG。
func iconData(s tray.State) []byte {
	if runtime.GOOS == "windows" {
		return tray.IconICO(s)
	}
	return tray.IconPNG(s)
}

func tipFor(s tray.State, detail string) string {
	tip := "ArchiveSync — " + tray.TitleFor(s)
	if detail != "" {
		tip += "：" + detail
	}
	return tip
}

// anyGameRunning 汇总所有目标的 pause_when_running 进程名，任一在跑即命中。
func anyGameRunning(cfg *agent.Config) bool {
	seen := map[string]bool{}
	var names []string
	for _, t := range cfg.Targets {
		for _, n := range t.PauseWhenRunning {
			n = strings.TrimSpace(n)
			if n == "" {
				continue
			}
			key := strings.ToLower(n)
			if !seen[key] {
				seen[key] = true
				names = append(names, n)
			}
		}
	}
	for _, n := range names {
		if processRunning(n) {
			return true
		}
	}
	return false
}

// processRunning 是最小进程名探测：darwin 用 pgrep，Windows 用 tasklist。
// 探测失败按「未运行」处理——后果只是少跳过一轮，不会误暂停。
func processRunning(name string) bool {
	switch runtime.GOOS {
	case "darwin":
		cmd := exec.Command("pgrep", "-x", name)
		hideConsoleWindow(cmd)
		return cmd.Run() == nil
	case "windows":
		image := strings.TrimSuffix(strings.ToLower(name), ".exe")
		cmd := exec.Command("tasklist", "/FI", "IMAGENAME eq "+image+".exe", "/NH", "/FO", "CSV")
		hideConsoleWindow(cmd)
		out, err := cmd.Output()
		if err != nil {
			return false
		}
		return strings.Contains(strings.ToLower(string(out)), `"`+image)
	default:
		return false
	}
}

// openPath 用系统默认方式打开文件/URL。
func openPath(p string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", p).Start()
	case "darwin":
		return exec.Command("open", p).Start()
	default:
		return exec.Command("xdg-open", p).Start()
	}
}
