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
	"time"

	"github.com/getlantern/systray"

	"archivesync/server/internal/agent"
	"archivesync/server/internal/tray"
)

// tickerInterval 是游戏进程/暂停到期的巡检周期。任务卡验收「恢复后 60 秒内
// 补传」要求解除暂停后很快触发一轮；30 秒巡检 + WakeNow 立即补传满足它。
const tickerInterval = 30 * time.Second

func main() {
	cfgPath := flag.String("config", "config.json", "配置文件路径")
	flag.Parse()

	cfg, stateDir, cfgErr := loadSetup(*cfgPath)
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
	// 不产生双份上传。聚焦回调目前只刷新托盘（设置页在 P0-1.3）。
	onFocus := func() {
		logger.Printf("二次启动触发聚焦：设置页在 P0-1.3（首次向导）实现，本轮仅保持托盘状态可见")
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

	var syncer *agent.Syncer
	var runErr error
	if cfgErr == nil {
		syncer, runErr = newSyncer(cfg, *cfgPath, stateDir, logger)
	}
	degrade := cfgErr
	if degrade == nil && syncer == nil {
		degrade = runErr
	}

	var wake func()
	var gameRunning func() bool
	if syncer != nil {
		wake = syncer.WakeNow
		gameRunning = func() bool { return anyGameRunning(cfg) }
	}
	c := tray.NewController(tray.Options{
		StateDir:    stateDir,
		LogFile:     logFile,
		WakeNow:     wake,
		GameRunning: gameRunning,
	})

	if syncer != nil {
		syncer.SetStatusListener(c.OnAgentStatus)
		syncer.SetPauseCheck(c.PauseCheck)
		go func() {
			if err := syncer.Run(ctx); err != nil {
				logger.Printf("同步循环退出: %v", err)
			}
		}()
	} else {
		// 配置/令牌不可用：状态机直接落「有问题」，快照同样落盘可查。
		msg := "配置不可用：" + degrade.Error()
		c.Machine().Set(tray.StateError, msg)
		logger.Print(msg)
		_ = tray.WriteSnapshot(stateDir, tray.Snapshot{State: tray.StateError, Detail: msg})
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
		if syncer == nil {
			// 配置不可用：同步类动作全部置灰，只留 打开日志 / 退出。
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
		onClick(menus[tray.MenuBackupNow], func() { syncer.WakeNow() })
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
			logger.Printf("打开设置：本地 Web 设置页在 P0-1.3（首次向导与配置双向同步）实现")
		})
		onClick(menus[tray.MenuOpenHistory], func() {
			logger.Printf("查看历史：历史浏览页在 P0-1.3（首次向导与配置双向同步）实现")
		})
		onClick(menus[tray.MenuOpenLog], func() {
			if err := openPath(logFile); err != nil {
				logger.Printf("打开日志失败: %v", err)
			}
		})
		onClick(menus[tray.MenuQuit], func() { systray.Quit() })

		c.SetStateHook(func(s tray.State, detail string) {
			systray.SetIcon(iconData(s))
			systray.SetTooltip(tipFor(s, detail))
			if syncer == nil {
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
		systray.SetIcon(iconData(st))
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
		return exec.Command("pgrep", "-x", name).Run() == nil
	case "windows":
		image := strings.TrimSuffix(strings.ToLower(name), ".exe")
		out, err := exec.Command("tasklist", "/FI", "IMAGENAME eq "+image+".exe", "/NH", "/FO", "CSV").Output()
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
