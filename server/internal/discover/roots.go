package discover

import (
	"os"
	"path/filepath"
	"runtime"
	"sort"
)

// Platform 是目标平台形状；空值取编译目标 GOOS。
type Platform string

const (
	PlatformWindows Platform = "windows"
	PlatformDarwin  Platform = "darwin"
)

// normalized 把空平台归一化为当前编译目标。
func (p Platform) normalized() Platform {
	if p == "" {
		return Platform(runtime.GOOS)
	}
	return p
}

// SteamLibrary 是一个 Steam 库根。
// Userdata 只在主库（Steam 安装目录）上非空：Steam 云端存档
// 挂在 <Steam>/userdata/<account>/<appid>/remote，不随多库分布。
type SteamLibrary struct {
	Root     string
	Userdata string
}

// Roots 是扫描根集合（有界）。字段为空表示该根在本机不存在，
// 扫描时直接跳过；扫描器只在这些根下按模板展开探测，不遍历整盘。
type Roots struct {
	AppData        string         // Windows %APPDATA%；macOS ~/Library/Application Support
	LocalAppData   string         // Windows %LOCALAPPDATA%
	LocalLow       string         // Windows %USERPROFILE%\AppData\LocalLow
	Documents      string         // Windows %USERPROFILE%\Documents；macOS ~/Documents
	SavedGames     string         // Windows %USERPROFILE%\Saved Games
	SteamLibraries []SteamLibrary // 来自 libraryfolders.vdf；解析失败/未安装时为空
}

// EnvFunc 按名取环境变量；DefaultRoots 里为 nil 时用 os.Getenv。
type EnvFunc func(string) string

// Logger 只依赖 Printf（*log.Logger 满足）；nil 表示不记日志。
type Logger interface {
	Printf(format string, args ...any)
}

// DefaultRoots 按平台计算本机的扫描根。
//
// Steam 根取常见安装位置（不读注册表，避免平台耦合）：
// Windows 上依次试 %ProgramFiles(x86)%\\Steam、%ProgramFiles%\\Steam、
// %LOCALAPPDATA%\\Steam；macOS 上是 ~/Library/Application Support/Steam。
// 有 steamapps/libraryfolders.vdf 才解析出多库；vdf 缺失视为未安装 Steam；
// vdf 损坏记日志（logger 非 nil 时）并同样按未安装处理。
func DefaultRoots(platform Platform, home string, env EnvFunc, logger Logger) Roots {
	if env == nil {
		env = os.Getenv
	}
	p := platform.normalized()
	var r Roots
	var steamRoots []string
	switch p {
	case PlatformWindows:
		r.AppData = env("APPDATA")
		r.LocalAppData = env("LOCALAPPDATA")
		userProfile := env("USERPROFILE")
		if userProfile == "" {
			userProfile = home
		}
		r.LocalLow = joinRoot(p, userProfile, "AppData/LocalLow")
		r.Documents = joinRoot(p, userProfile, "Documents")
		r.SavedGames = joinRoot(p, userProfile, "Saved Games")
		steamRoots = []string{
			joinRoot(p, env("ProgramFiles(x86)"), "Steam"),
			joinRoot(p, env("ProgramFiles"), "Steam"),
			joinRoot(p, r.LocalAppData, "Steam"),
		}
	case PlatformDarwin:
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		if home != "" {
			r.AppData = filepath.Join(home, "Library", "Application Support")
			r.Documents = filepath.Join(home, "Documents")
			steamRoots = []string{filepath.Join(home, "Library", "Application Support", "Steam")}
		}
	}
	for _, root := range steamRoots {
		if root == "" {
			continue
		}
		vdfPath := joinRoot(p, root, "steamapps/libraryfolders.vdf")
		if _, err := os.Stat(vdfPath); err != nil {
			continue // 没有 vdf = 未安装 Steam，静默跳过
		}
		libs, err := LoadSteamLibraries(p, root)
		if err != nil {
			if logger != nil {
				logger.Printf("[discover] Steam 库解析失败，按未安装 Steam 处理（%s）: %v", vdfPath, err)
			}
			continue
		}
		r.SteamLibraries = append(r.SteamLibraries, libs...)
	}
	return r
}

// listAccounts 枚举 Steam userdata 下的账号目录。
// 符号链接与非目录一律跳过：账号目录里的链接环在这里就被挡住，
// 不会进入后续探测。
func listAccounts(userdata string) []string {
	entries, err := os.ReadDir(userdata)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.Type()&os.ModeSymlink != 0 {
			continue
		}
		if !e.IsDir() {
			continue
		}
		out = append(out, e.Name())
	}
	sort.Strings(out)
	return out
}
