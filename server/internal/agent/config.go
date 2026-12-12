package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// 冲突策略取值，与服端契约里 folders 的 conflict_policy 保持同名。
// 服务端字段自 P0-2.2（迁移 0006）起开放：agent 首次 PUT /folders 会把生效值
// 下发到 folder 行（见 Target.FolderConflictPolicy）；本地冲突行为仍由
// sync.go 按目标配置判断（handoff 的分支在 P0-4.1 落地，此前按 lww 兑底）。
const (
	// PolicyLWW 最后写入生效：冲突时取服务端最新版本作新基线重传一次，
	// 被覆盖的版本留在服务端历史里（受保留窗口约束），随时可回滚。
	PolicyLWW = "lww"
	// PolicyKeepBoth 保留双方：冲突时不覆盖服务端，只在本地记录冲突并跳过，
	// 由用户决定后续处置（适合文档，不适合存档）。
	PolicyKeepBoth = "keep_both"
	// PolicyHandoff 接力：远端由另一台设备更新且比本地新时停住等用户处置。
	// 本地行为在 P0-4.1 落地；在此之前 sync.go 只对 keep_both 分支，
	// handoff 目标按 lww 兜底（不会更糟，只是暂时不弹接力提示）。
	// 向导（P0-1.3）对存档目标统一写入该值。
	PolicyHandoff = "handoff"
)

// 目标类型（kind）与保留策略（retention）：字段命名由 P0-1.3 先定下，
// P0-2.3（Agent 目标类型与保留配置）直接复用，不另造同义字段。
const (
	// KindSave 游戏存档（向导选中的目标统一是它）。
	KindSave = "save"
	// KindDoc 普通文档。
	KindDoc = "doc"
)

const (
	// RetentionTiered 分层保留：recent + 10 分钟/小时/日检查点（设计文档 §6 汇总表第 6 行）。
	RetentionTiered = "tiered"
	// RetentionCount 固定版数（文档默认，保持旧 5 版行为）。
	RetentionCount = "count"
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
	// Kind 目标类型：save（存档）/ doc（文档）；空值按映射方式推导
	//（single_file→save，mirror_dir→doc），见 TargetKind。
	Kind string `json:"kind,omitempty"`
	// Retention 保留策略：tiered（分层，存档默认）/ count（固定版数，文档默认），
	// 空值按目标类型推导，见 TargetRetention。首次 PUT /folders 时随
	// version_retention 下发到服务端 folder 行（P0-2.3）。
	Retention string `json:"retention,omitempty"`
	// Paused 是目标级暂停（P2-S4）：true 时同步循环对该目标整体早退，
	// 不碰进程检测、不建目录、不扫描。旧配置没有该字段 → false → 零回归。
	// 与全局 pause.json（Syncer.pauseCheck）并存，互不覆盖。
	Paused bool `json:"paused,omitempty"`
}

// IsPaused 返回该目标是否被显式暂停（目标级暂停优先于进程检测）。
func (t Target) IsPaused() bool { return t.Paused }

// Config 是 agent 的完整配置（config.json）。
type Config struct {
	Server struct {
		BaseURL   string `json:"base_url"`
		Token     string `json:"token"`
		TokenFile string `json:"token_file"`
		// Fingerprint 是本机持久化的稳定设备指纹（B3）。agent 自身不发起配对，
		// 该值由配对引导/脚本写入，供后续设备身份复用；留空则不上报。
		Fingerprint string `json:"fingerprint"`
		// PreviousBaseURL 是切换到远程地址（魔术域名）之前的局域网地址。
		// 由远程向导（P1-1.2）写入，供「切回局域网地址」一键还原；
		// 旧配置无该字段时为空，agent 行为不变（字段仅向导读写，同步循环不消费）。
		// 切回后清空，落盘时省略（omitempty），旧版本客户端仍可读。
		PreviousBaseURL string `json:"previous_base_url,omitempty"`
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
	// Tray 是托盘 GUI 侧的偏好，与 config.json 双向同步（设计文档 §12）。
	Tray struct {
		// Autostart 开机自启；向导第 3 步询问并写盘，默认关闭。
		Autostart bool `json:"autostart"`
	} `json:"tray"`
	// Telemetry 是本地统计上报开关（P2-A1，拍板 a）：默认关。
	// 关 = 完全不上报，无任何网络行为变化；开 = 按 roadmap §6 白名单事件上报。
	Telemetry struct {
		Enabled bool `json:"enabled"`
	} `json:"telemetry"`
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

// TargetKind 返回生效的目标类型；空值按映射方式推导（P0-2.3 的默认规则）。
func (t Target) TargetKind() string {
	if t.Kind != "" {
		return t.Kind
	}
	if t.NormalizedMode() == ModeSingleFile {
		return KindSave
	}
	return KindDoc
}

// TargetRetention 返回生效的保留策略；空值按目标类型推导。
func (t Target) TargetRetention() string {
	if t.Retention != "" {
		return t.Retention
	}
	if t.TargetKind() == KindSave {
		return RetentionTiered
	}
	return RetentionCount
}

// FolderConflictPolicy 返回首次/更新 PUT /folders 时下发给 folder 行的冲突策略：
// 显式配置优先；空值按目标类型取契约默认（存档 handoff、文档 keep_both）。
//
// 注意与 Policy() 的区别：Policy() 是本地冲突行为的兑底（旧配置空值按 lww，
// 行为不变）；folder 行下发的是契约默认，供服务端裁剪与其它端展示、接力判定用。
func (t Target) FolderConflictPolicy() string {
	if t.ConflictPolicy != "" {
		return t.ConflictPolicy
	}
	if t.TargetKind() == KindSave {
		return PolicyHandoff
	}
	return PolicyKeepBoth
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

// ExpandPath 展开 ~ 并转成绝对路径（相对路径按当前工作目录解析）。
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

// resolveRelativeToConfig 解析配置里的路径：~ 照常展开，相对路径按
// **配置文件所在目录**解析而不是按进程的当前工作目录。
//
// 为什么重要：同一份 config.json 可能被双击 exe、计划任务、Windows 服务、
// 或者手动 cd 进某个目录后运行。按 cwd 解析的话，每次落到的 state.json 和
// local_path 都可能不一样，agent 就认不出「这个存档我同步过」，
// 会把同一份存档当新对象重传，历史里多出一个孤立对象。
func resolveRelativeToConfig(configPath, p string) (string, error) {
	if p == "" {
		return "", errors.New("路径不能为空")
	}
	if strings.HasPrefix(p, "~") {
		return ExpandPath(p)
	}
	absConfig, err := filepath.Abs(configPath)
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(filepath.Dir(absConfig), p)
	}
	return filepath.Abs(p)
}

// LoadConfig 读取并校验配置。
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("读取配置失败: %w", err)
	}
	// Windows 记事本、PowerShell 5.1 的 `Set-Content -Encoding UTF8`、以及不少
	// 编辑器默认会写 UTF-8 BOM。json.Decoder 遇到 BOM 会直接报
	// `invalid character '\ufeff' looking for beginning of value`，
	// 用户看到的现象是「照文档写了个 JSON 却启动不了」。这里先剥掉 BOM，
	// 与服务端 cmd/archivesync/main.go 的 loadConfig 保持一致。
	raw = bytes.TrimPrefix(raw, []byte{0xEF, 0xBB, 0xBF})
	var c Config
	if err := json.Unmarshal(raw, &c); err != nil {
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
		case PolicyLWW, PolicyKeepBoth, PolicyHandoff:
		default:
			return nil, fmt.Errorf("目标 %s 的 conflict_policy 必须是 %s、%s 或 %s", t.ID, PolicyLWW, PolicyKeepBoth, PolicyHandoff)
		}
		switch t.Kind {
		case "", KindSave, KindDoc:
		default:
			return nil, fmt.Errorf("目标 %s 的 kind 必须是 %s 或 %s", t.ID, KindSave, KindDoc)
		}
		switch t.Retention {
		case "", RetentionTiered, RetentionCount:
		default:
			return nil, fmt.Errorf("目标 %s 的 retention 必须是 %s 或 %s", t.ID, RetentionTiered, RetentionCount)
		}
		abs, err := resolveRelativeToConfig(path, t.LocalPath)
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
// 相对路径按配置文件所在目录解析，见 resolveRelativeToConfig。
func (c *Config) StateDirPath(configPath string) (string, error) {
	if strings.TrimSpace(c.StateDir) != "" {
		return resolveRelativeToConfig(configPath, c.StateDir)
	}
	abs, err := filepath.Abs(configPath)
	if err != nil {
		return "", err
	}
	return filepath.Dir(abs), nil
}

// saveHooks 是 SaveConfig 的测试注入点（模拟「进程被杀」等中断）。
type saveHooks struct {
	// beforeRename 在 rename 前调用；返回错误即中止本次写入。
	beforeRename func() error
}

// SaveConfig 把配置原子写盘，顺序固定：
//
//  1. 已有 config.json 先备份为 config.json.bak（GUI 写入前备份，设计文档 §12）；
//  2. 写 config.json.tmp → fsync → rename 到位；
//  3. 文件权限 0600（任务卡 P0-1.3 第 5 条）。
//
// 任何一步失败都不碰现有 config.json：写中断最多残留 .tmp，而 LoadConfig
// 只读 config.json，旧配置始终可用；下一次成功写入会 rename 消费掉残留的 .tmp。
// 备份失败直接中止——宁可不动盘，也不能在没有备份的情况下覆盖旧配置。
func SaveConfig(path string, c *Config) error {
	return saveConfig(path, c, saveHooks{})
}

func saveConfig(path string, c *Config, hooks saveHooks) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("配置路径不能为空")
	}
	raw, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化配置失败: %w", err)
	}
	raw = append(raw, '\n')

	// 1. 备份旧配置（存在才备份）。
	old, err := os.ReadFile(path)
	if err == nil {
		if err := os.WriteFile(path+".bak", old, 0o600); err != nil {
			return fmt.Errorf("备份旧配置失败: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("读取旧配置失败: %w", err)
	}

	// 2. 写 tmp 并 fsync：进程在 rename 前被杀，config.json 原样保留。
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("写临时配置失败: %w", err)
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("写临时配置失败: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("刷盘临时配置失败: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("关闭临时配置失败: %w", err)
	}

	// 3. 测试钩子：模拟 rename 前被 kill。此时 .tmp 已存在，正式文件未动。
	if hooks.beforeRename != nil {
		if err := hooks.beforeRename(); err != nil {
			return err
		}
	}

	// 4. rename 原子替换（同目录内，避免跨设备 rename）。
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("替换配置失败: %w", err)
	}

	// 5. 目录 fsync 保证 rename 持久化（尽力而为；部分平台不支持目录 Sync）。
	if dir, err := os.Open(filepath.Dir(path)); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	// 6. 权限兜底（OpenFile 的 perm 受 umask 影响，rename 后再补一次）。
	_ = os.Chmod(path, 0o600)
	return nil
}
