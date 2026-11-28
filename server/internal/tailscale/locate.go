package tailscale

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
)

// Platform 是目标平台形状；空值取编译目标 GOOS（同 internal/discover）。
type Platform string

const (
	PlatformWindows Platform = "windows"
	PlatformDarwin  Platform = "darwin"
	PlatformLinux   Platform = "linux"
)

func (p Platform) normalized() Platform {
	switch p {
	case PlatformWindows, PlatformDarwin, PlatformLinux:
		return p
	}
	return Platform(runtime.GOOS)
}

// macOSAppBundleCLI 是 macOS 图形版 Tailscale 的 CLI 固定位置；
// 该路径不在 PATH 里，必须显式查（任务卡 §4 P1-1.1 实现要点 1）。
const macOSAppBundleCLI = "/Applications/Tailscale.app/Contents/MacOS/Tailscale"

// windowsCLIName 是 Windows 版 CLI 的可执行文件名。
const windowsCLIName = "tailscale.exe"

// cliName 是非 Windows 平台 CLI 的可执行文件名。
const cliName = "tailscale"

// PlatformOptions 控制 CLI 定位；全部可注入，测试不依赖本机环境。
type PlatformOptions struct {
	// Platform 决定查找顺序；空值取编译目标 GOOS。
	Platform Platform
	// LookPath 为 nil 时用 exec.LookPath。
	LookPath func(file string) (string, error)
	// Stat 为 nil 时用 os.Stat（检查 macOS 应用包内 CLI 是否存在）。
	Stat func(name string) (os.FileInfo, error)
	// AppBundleCLI 覆盖 macOS 应用包内 CLI 路径；空值用 macOSAppBundleCLI。
	// 测试用它指向 fixture，避免依赖 /Applications。
	AppBundleCLI string
}

// LocateCLI 按平台顺序查找 Tailscale CLI，返回绝对路径；未命中返回空串。
//
// Windows：只在 PATH 上找 tailscale.exe。
// macOS：先查 /Applications/Tailscale.app/Contents/MacOS/Tailscale，再查 PATH 上的 tailscale。
// Linux 及其他：只在 PATH 上找 tailscale（发行版包 / 官方脚本装法）。
func LocateCLI(opts PlatformOptions) string {
	platform := opts.Platform.normalized()
	look := opts.LookPath
	if look == nil {
		look = exec.LookPath
	}
	stat := opts.Stat
	if stat == nil {
		stat = os.Stat
	}
	appBundle := opts.AppBundleCLI
	if appBundle == "" {
		appBundle = macOSAppBundleCLI
	}

	if platform == PlatformDarwin {
		// 应用包内的 CLI 优先：GUI 版安装后一定存在，且版本与 GUI 一致；
		// 只要求是普通文件（可执行位由 macOS 包本身保证），避免额外调用权限接口。
		if st, err := stat(appBundle); err == nil && st.Mode().IsRegular() {
			return appBundle
		}
	}
	name := cliName
	if platform == PlatformWindows {
		name = windowsCLIName
	}
	if path, err := look(name); err == nil && path != "" {
		return path
	}
	return ""
}

// execRunner 是生产用 runner：真实执行命令，只收集 stdout。
// stderr 不进入返回值（status --json 只写 stdout；出错时把 stderr 拼进错误便于日志）。
func execRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	// 被超时杀掉时 exec 只给 "signal: killed"，不带 context 错误；
	// 显式包一层，调用方与测试都能用 errors.Is(err, context.DeadlineExceeded) 判定。
	if ctx.Err() != nil {
		return out, fmt.Errorf("%w: %v", ctx.Err(), err)
	}
	if err != nil {
		if msg := trimSpace(stderr.String()); msg != "" {
			return out, &ExecError{Err: err, Stderr: msg}
		}
		return out, err
	}
	return out, nil
}
