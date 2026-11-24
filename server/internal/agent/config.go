package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 冲突策略取值，与服端契约里 folders 的 conflict_policy 保持同名，
// 但 agent v1 只在本地判断（服务端字段尚未开放，策略行为完全由客户端决定）。
const (
	// PolicyLWW 最后写入生效：冲突时取服务端最新版本作新基线重传一次，
	// 被覆盖的版本留在服务端历史里（受保留窗口约束），随时可回滚。
	PolicyLWW = "lww"
	// PolicyKeepBoth 保留双方：冲突时不覆盖服务端，只在本地记录冲突并跳过，
	// 由用户决定后续处置（适合文档，不适合存档）。
	PolicyKeepBoth = "keep_both"
)

// Mode 是目标的映射方式。
const (
	// ModeSingleFile 一个绝对路径 = 一个对象（固定命名的存档）。
	ModeSingleFile = "single_file"
	// ModeMirrorDir 目录子树整体映射（多个槽位文件）。
	ModeMirrorDir = "mirror_dir"
)

// Target 是一个同步目标：本地路径 → 服务端目录。
type Target struct {
	ID string `json:"id"`
	// LocalPath 是绝对路径或带 ~ 的路径；文件目标指向文件本身，目录目标指向目录。
	LocalPath string `json:"local_path"`
	// RemoteFolderID 是服务端 folder 的 UUID；首次运行会按 RemoteLogicalPath 创建。
	RemoteFolderID string `json:"remote_folder_id"`
	// RemoteLogicalPath 形如 /GameSaves/EldenRing（目录）或 /GameSaves/EldenRing/ER0000.sl2（单文件）。
	RemoteLogicalPath string `json:"remote_logical_path"`
	Mode              string `json:"mode"`
	// ConflictPolicy 见 PolicyLWW / PolicyKeepBoth；空值按 lww 处理（存档默认）。
	ConflictPolicy string `json:"conflict_policy"`
	// PauseWhenRunning 命中这些进程名时暂停该目标的上传（避免与游戏抢 IO）。
	PauseWhenRunning []string `json:"pause_when_running"`
	// IgnoreGlobs 按文件名的 glob 过滤，默认已忽略 *.tmp/*.part 等临时后缀。
	IgnoreGlobs []string `json:"ignore_globs"`
}

// Config 是 agent 的完整配置（config.json）。
type Config struct {
	Server struct {
		BaseURL   string `json:"base_url"`
		Token     string `json:"token"`
		TokenFile string `json:"token_file"`
	} `json:"server"`
	Defaults struct {
		// PollSeconds 轮询间隔；<=0 用 1 秒。
		PollSeconds int `json:"poll_seconds"`
		// DebounceSeconds 静默期；<=0 用 3 秒。
		DebounceSeconds int `json:"debounce_seconds"`
		// RetrySeconds 单次失败后的退避；<=0 用 5 秒。
		RetrySeconds int `json:"retry_seconds"`
	} `json:"defaults"`
	// StateDir 放 state.json；空值用配置文件同目录。
	StateDir string   `json:"state_dir"`
	Targets  []Target `json:"targets"`
}

// Policy 返回该目标生效的冲突策略。
func (t Target) Policy() string {
	if t.ConflictPolicy == "" {
		return PolicyLWW
	}
	return t.ConflictPolicy
}

// NormalizedMode 返回生效的映射方式；空值按目录处理。
func (t Target) NormalizedMode() string {
	if t.Mode == "" {
		return ModeMirrorDir
	}
	return t.Mode
}

// PollInterval / Debounce / Retry 把配置转成时长，并给出默认值。
func (c *Config) PollInterval() time.Duration { return secondsOr(c.Defaults.PollSeconds, 1) }
func (c *Config) Debounce() time.Duration     { return secondsOr(c.Defaults.DebounceSeconds, 3) }
func (c *Config) RetryInterval() time.Duration {
	return secondsOr(c.Defaults.RetrySeconds, 5)
}

func secondsOr(v int, def int) time.Duration {
	if v <= 0 {
		v = def
	}
	return time.Duration(v) * time.Second
}

// ExpandPath 展开 ~ 并转成绝对路径。
func ExpandPath(p string) (string, error) {
	if p == "" {
		return "", errors.New("路径不能为空")
	}
	if strings.HasPrefix(p, "~") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("取用户主目录失败: %w", err)
		}
		p = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(p, "~"), string(os.PathSeparator)))
	}
	return filepath.Abs(p)
}

// LoadConfig 读取并校验配置。
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置失败: %w", err)
	}
	var c Config
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("解析配置失败: %w", err)
	}
	if strings.TrimSpace(c.Server.BaseURL) == "" {
		return nil, errors.New("配置缺少 server.base_url")
	}
	if len(c.Targets) == 0 {
		return nil, errors.New("配置至少要有一个 targets")
	}
	for i := range c.Targets {
		t := &c.Targets[i]
		if strings.TrimSpace(t.ID) == "" {
			return nil, fmt.Errorf("第 %d 个目标缺少 id", i+1)
		}
		if strings.TrimSpace(t.LocalPath) == "" {
			return nil, fmt.Errorf("目标 %s 缺少 local_path", t.ID)
		}
		if strings.TrimSpace(t.RemoteFolderID) == "" {
			return nil, fmt.Errorf("目标 %s 缺少 remote_folder_id（先 PUT /api/v1/folders/{id} 建目录）", t.ID)
		}
		if strings.TrimSpace(t.RemoteLogicalPath) == "" {
			return nil, fmt.Errorf("目标 %s 缺少 remote_logical_path", t.ID)
		}
		switch t.NormalizedMode() {
		case ModeSingleFile, ModeMirrorDir:
		default:
			return nil, fmt.Errorf("目标 %s 的 mode 必须是 %s 或 %s", t.ID, ModeSingleFile, ModeMirrorDir)
		}
		switch t.Policy() {
		case PolicyLWW, PolicyKeepBoth:
		default:
			return nil, fmt.Errorf("目标 %s 的 conflict_policy 必须是 %s 或 %s", t.ID, PolicyLWW, PolicyKeepBoth)
		}
		abs, err := ExpandPath(t.LocalPath)
		if err != nil {
			return nil, fmt.Errorf("目标 %s 的 local_path 不合法: %w", t.ID, err)
		}
		t.LocalPath = abs
	}
	return &c, nil
}

// Token 按优先级取令牌：配置里的 token → token_file → 环境变量 ARCHIVESYNC_TOKEN。
func (c *Config) Token(configPath string) (string, error) {
	if strings.TrimSpace(c.Server.Token) != "" {
		return strings.TrimSpace(c.Server.Token), nil
	}
	if strings.TrimSpace(c.Server.TokenFile) != "" {
		p := c.Server.TokenFile
		if !filepath.IsAbs(p) {
			p = filepath.Join(filepath.Dir(configPath), p)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return "", fmt.Errorf("读取令牌文件失败: %w", err)
		}
		if t := strings.TrimSpace(string(raw)); t != "" {
			return t, nil
		}
		return "", errors.New("令牌文件是空的")
	}
	if t := strings.TrimSpace(os.Getenv("ARCHIVESYNC_TOKEN")); t != "" {
		return t, nil
	}
	return "", errors.New("没有可用令牌：配置 token / token_file / 环境变量 ARCHIVESYNC_TOKEN 三选一")
}

// StateDirPath 返回状态目录（配置里没给就用配置文件同目录）。
func (c *Config) StateDirPath(configPath string) (string, error) {
	if strings.TrimSpace(c.StateDir) != "" {
		abs, err := ExpandPath(c.StateDir)
		if err != nil {
			return "", err
		}
		return abs, nil
	}
	return filepath.Dir(configPath), nil
}
