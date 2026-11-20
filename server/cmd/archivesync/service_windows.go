//go:build windows

// 本文件让 archivesync.exe 能被 Windows 服务控制管理器（SCM）直接托管。
//
// 为什么必须有这个文件：sc.exe 只能托管「真正实现了 Windows 服务协议」的程序。
// 普通控制台程序被 sc create 注册后，一启动就报
//
//	错误 1053: 服务没有及时响应启动或控制请求
//
// 原因是它从不调用 StartServiceCtrlDispatcher 与 SCM 握手，SCM 等 30 秒后判定启动失败。
// 社区里 Caddy 在 Windows 上用 sc.exe 装服务踩的也正是这个坑
// （caddy 官方只给 sc.exe / WinSW 两种做法，且 sc.exe 那条把 caddy.exe run 当 binPath）。
//
// 所以这里用 golang.org/x/sys/windows/svc 实现 ServiceMain：
//   - 启动时向 SCM 报 StartPending → Running，并声明接受 Stop / Shutdown
//   - 收到 Stop/Shutdown 时取消 ctx，让 serve() 走既有的优雅关闭路径
//   - Interrogate 照 SCM 要求回当前状态
package main

import (
	"context"
	"log"

	"golang.org/x/sys/windows/svc"
)

// serviceHandler 把服务控制命令翻译成 serve(ctx) 的取消信号。
type serviceHandler struct {
	// name 只用于日志，便于同一二进制装成多个服务名时区分。
	name string
}

// isWindowsService 判断当前进程是不是被 SCM 拉起来的。
//
// 判断依据是父进程是否为 services.exe 且处于 session 0（x/sys 的实现与 .NET 一致）。
// 用它而不是自定义命令行开关，好处是同一份 binPath 既能被 SCM 启动、
// 也能在命令行里手工跑起来调试，不需要两套参数。
func isWindowsService() (bool, error) {
	return svc.IsWindowsService()
}

// runAsService 进入 SCM 事件循环，直到服务被停止。
//
// 返回 error 表示没能在 SCM 里注册成功（例如进程不是由 SCM 启动的），
// 此时调用方应回退到前台模式，而不是直接退出——否则手工双击运行会莫名其妙失败。
func runAsService() error {
	return svc.Run(serviceName, serviceHandler{name: serviceName})
}

// Execute 由 x/sys/windows/svc 在 ServiceMain 线程里调用。
//
// 返回值是 (svcSpecificEC, exitCode)。这里给的 exitCode 会显示在服务管理器的
// 「恢复」选项卡和 sc query 的 WIN32_EXIT_CODE 里，运维靠它判断是不是启动就失败。
func (h serviceHandler) Execute(_ []string, r <-chan svc.ChangeRequest, s chan<- svc.Status) (bool, uint32) {
	// 只声明接受 Stop 与 Shutdown：我们不支持暂停/继续，
	// 声明了却不实现会让「暂停」按钮变成假功能。
	const accepted = svc.AcceptStop | svc.AcceptShutdown

	s <- svc.Status{State: svc.StartPending}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// serve 自己会加载配置、开库、监听端口。它返回得很快说明启动就失败了，
	// 这时把错误写进日志（服务模式的日志靠 -log-file，见 README 第 7 节）。
	errCh := make(chan error, 1)
	go func() {
		errCh <- serve(ctx)
	}()

	// 到这里只是「已经开始尝试」，真正的就绪信号是 serve 里 net.Listen 成功。
	// SCM 只要求 30 秒内报 Running，本地监听远快于这个时限。
	s <- svc.Status{State: svc.Running, Accepts: accepted}

	for {
		select {
		case err := <-errCh:
			if err != nil {
				log.Printf("服务退出（失败）: %v", err)
				return false, 1
			}
			log.Printf("服务退出（正常）")
			return false, 0

		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				// SCM 会周期性问状态，必须原样回当前状态，否则服务管理器界面会显示过期信息。
				s <- c.CurrentStatus

			case svc.Stop, svc.Shutdown:
				log.Printf("收到服务停止请求，开始优雅关闭")
				s <- svc.Status{State: svc.StopPending}
				// 先取消再等 serve 收尾：serve 内部有 10 秒的优雅关闭预算，
				// 小于 SCM 默认的 30 秒停止超时，不会出现「停止卡住」。
				cancel()
				if err := <-errCh; err != nil {
					log.Printf("关闭过程中出错: %v", err)
					return false, 1
				}
				return false, 0
			}
		}
	}
}
