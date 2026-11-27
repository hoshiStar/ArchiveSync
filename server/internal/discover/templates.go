package discover

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// 目标映射方式，取值与 internal/agent 的 Target.Mode 保持同名，
// 向导（P0-1.3）会把候选直接转成 Target，字段值不能分叉。
const (
	ModeSingleFile = "single_file"
	ModeMirrorDir  = "mirror_dir"
)

// 模板路径的扫描根种类。base 决定候选路径挂在哪个有界根下。
const (
	BaseAppData       = "appdata"        // Windows %APPDATA%；macOS ~/Library/Application Support
	BaseLocalAppData  = "localappdata"   // Windows %LOCALAPPDATA%
	BaseLocalLow      = "locallow"       // Windows %USERPROFILE%\AppData\LocalLow
	BaseDocuments     = "documents"      // Windows/MacOS 用户的 Documents 目录
	BaseSavedGames    = "saved_games"    // Windows %USERPROFILE%\Saved Games
	BaseSteamCompat   = "steam_compat"   // <库>/steamapps/compatdata/<appid>/pfx/drive_c/users/steamuser/...（Proton）
	BaseSteamUserdata = "steam_userdata" // <Steam>/userdata/<account>/<appid>/remote
)

//go:embed templates.json
var embeddedTemplatesJSON []byte

// PathSpec 是模板 paths[] 里的一条候选位置声明。
//
// rel 恒用 / 分隔，落到具体平台路径时按平台形状转换；
// os 为空表示 Windows/macOS 都适用。
type PathSpec struct {
	Base  string `json:"base"`
	Rel   string `json:"rel,omitempty"`
	AppID int    `json:"appid,omitempty"`
	OS    string `json:"os,omitempty"`
}

// appliesTo 判断这条声明在给定平台上是否适用。
func (ps PathSpec) appliesTo(p Platform) bool {
	return ps.OS == "" || ps.OS == string(p)
}

// Template 是模板库里的一条游戏存档模板。
// kind/conflict_policy/retention 的取值由设计文档 v1.4 冻结：
// 存档类一律 save + handoff + tiered。
type Template struct {
	ID               string     `json:"id"`
	Name             string     `json:"name"`
	Kind             string     `json:"kind"`
	Paths            []PathSpec `json:"paths"`
	Mode             string     `json:"mode"`
	ConflictPolicy   string     `json:"conflict_policy"`
	IgnoreGlobs      []string   `json:"ignore_globs"`
	PauseWhenRunning []string   `json:"pause_when_running"`
	Retention        string     `json:"retention"`
}

type templateFile struct {
	Version   int        `json:"version"`
	Templates []Template `json:"templates"`
}

// LoadTemplates 解析内嵌的 templates.json 并做全量校验。
// 模板库是编译期资产，任何字段漂移都在加载时拒绝，而不是在向导里产生坏 target。
func LoadTemplates() ([]Template, error) {
	var file templateFile
	if err := json.Unmarshal(embeddedTemplatesJSON, &file); err != nil {
		return nil, fmt.Errorf("内嵌模板库解析失败: %w", err)
	}
	if err := validateTemplates(file.Templates); err != nil {
		return nil, err
	}
	return file.Templates, nil
}

func validateTemplates(ts []Template) error {
	seen := map[string]bool{}
	for i := range ts {
		t := &ts[i]
		if t.ID == "" {
			return fmt.Errorf("第 %d 个模板缺少 id", i+1)
		}
		if seen[t.ID] {
			return fmt.Errorf("模板 id 重复: %s", t.ID)
		}
		seen[t.ID] = true
		if t.Name == "" {
			return fmt.Errorf("模板 %s 缺少 name", t.ID)
		}
		if t.Kind != "save" {
			return fmt.Errorf("模板 %s kind 必须是 save，实际 %q", t.ID, t.Kind)
		}
		switch t.Mode {
		case ModeSingleFile, ModeMirrorDir:
		default:
			return fmt.Errorf("模板 %s mode 必须是 %s 或 %s，实际 %q", t.ID, ModeSingleFile, ModeMirrorDir, t.Mode)
		}
		if t.ConflictPolicy != "handoff" {
			return fmt.Errorf("模板 %s conflict_policy 必须是 handoff，实际 %q", t.ID, t.ConflictPolicy)
		}
		if t.Retention != "tiered" {
			return fmt.Errorf("模板 %s retention 必须是 tiered，实际 %q", t.ID, t.Retention)
		}
		if len(t.Paths) == 0 {
			return fmt.Errorf("模板 %s 没有任何 paths", t.ID)
		}
		if len(t.PauseWhenRunning) == 0 {
			return fmt.Errorf("模板 %s 缺少 pause_when_running", t.ID)
		}
		for j, ps := range t.Paths {
			switch ps.Base {
			case BaseAppData, BaseLocalAppData, BaseLocalLow, BaseDocuments, BaseSavedGames:
			case BaseSteamCompat, BaseSteamUserdata:
				if ps.AppID <= 0 {
					return fmt.Errorf("模板 %s 第 %d 条 path 的 base=%s 需要 appid", t.ID, j+1, ps.Base)
				}
			default:
				return fmt.Errorf("模板 %s 第 %d 条 path 的 base=%q 未知", t.ID, j+1, ps.Base)
			}
			switch ps.OS {
			case "", "windows", "darwin":
			default:
				return fmt.Errorf("模板 %s 第 %d 条 path 的 os=%q 非法", t.ID, j+1, ps.OS)
			}
		}
	}
	return nil
}

// resolveTemplatePaths 把模板声明的 paths[] 展开成具体候选路径。
//
// 纯字符串运算，不碰文件系统——所以 Windows 路径形状可以用字符串
// fixture 直接断言。steam_userdata 例外：账号列表要从 userdata 目录
// 枚举（listAccounts）；传 nil 表示跳过 Steam 云端展开。
// 根为空（未安装 Steam、缺环境变量）不产生候选路径。
func resolveTemplatePaths(t *Template, roots *Roots, platform Platform, listAccounts func(string) []string) []string {
	var out []string
	appendIfSet := func(p string) {
		if p != "" {
			out = append(out, p)
		}
	}
	for _, ps := range t.Paths {
		if !ps.appliesTo(platform) {
			continue
		}
		switch ps.Base {
		case BaseAppData:
			appendIfSet(joinRoot(platform, roots.AppData, ps.Rel))
		case BaseLocalAppData:
			appendIfSet(joinRoot(platform, roots.LocalAppData, ps.Rel))
		case BaseLocalLow:
			appendIfSet(joinRoot(platform, roots.LocalLow, ps.Rel))
		case BaseDocuments:
			appendIfSet(joinRoot(platform, roots.Documents, ps.Rel))
		case BaseSavedGames:
			appendIfSet(joinRoot(platform, roots.SavedGames, ps.Rel))
		case BaseSteamCompat:
			rel := "steamapps/compatdata/" + strconv.Itoa(ps.AppID) + "/pfx/drive_c/users/steamuser"
			if ps.Rel != "" {
				rel += "/" + ps.Rel
			}
			for _, lib := range roots.SteamLibraries {
				appendIfSet(joinRoot(platform, lib.Root, rel))
			}
		case BaseSteamUserdata:
			rel := strconv.Itoa(ps.AppID) + "/remote"
			for _, lib := range roots.SteamLibraries {
				if lib.Userdata == "" || listAccounts == nil {
					continue
				}
				for _, acct := range listAccounts(lib.Userdata) {
					appendIfSet(joinRoot(platform, lib.Userdata, acct+"/"+rel))
				}
			}
		}
	}
	return out
}

// joinRoot 按平台形状拼接根目录与相对路径（rel 恒用 / 分隔）。
// 根为空说明该扫描根不存在，返回空串让调用方跳过。
func joinRoot(platform Platform, root, rel string) string {
	if root == "" || rel == "" {
		return ""
	}
	root = trimTrailingSeparators(root)
	if platform == PlatformWindows {
		return root + "\\" + replaceSlash(rel)
	}
	return root + "/" + rel
}

func trimTrailingSeparators(p string) string {
	return strings.TrimRight(p, "/\\")
}

func replaceSlash(rel string) string {
	return strings.ReplaceAll(rel, "/", "\\")
}
