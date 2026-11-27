package web

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"archivesync/server/internal/agent"
	"archivesync/server/internal/discover"
)

// FolderCreator 是向导建远端目录所需的最小服务端能力。
// 生产实现是 *agent.Client（PUT /api/v1/folders/{id}，同 ID 幂等）——
// 复用现有契约语义，本卡不改服务端。
type FolderCreator interface {
	PutFolder(ctx context.Context, id, logicalPath, name, syncMode string) (agent.Folder, error)
}

// SubmitRequest 是向导「开始备份」一次提交的全部内容。
type SubmitRequest struct {
	// BaseURL 与 Token 来自第 1 步配对成功的结果；Token 为空即未配对，
	// 一律拒绝写配置（配对成功才写配置，避免半成品）。
	BaseURL string
	Token   string
	// Candidates 是第 2 步勾选的扫描候选（原样回传）。
	Candidates []discover.Candidate
	// ManualDirs 是「手动选择目录」兜底；mirror_dir + handoff + tiered。
	ManualDirs []string
	// Retention 全局保留策略确认值（第 3 步）；空值/未知值按 tiered。
	Retention string
	// PauseNames 是第 3 步填写的暂停进程名，与候选自带的合并去重。
	PauseNames []string
	// Autostart 第 3 步的开机自启勾选，写进 config.json 的 tray 字段。
	Autostart bool
}

// gameSavesPrefix 是远端逻辑路径前缀（任务卡 P0-1.3 第 6 条）。
const gameSavesPrefix = "/GameSaves/"

// ValidateLocalPath 提交前校验：路径存在、可读；目录目标还要有至少 1 个文件。
// 返回的 message 直接展示给用户。
func ValidateLocalPath(path, mode string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("路径为空")
	}
	st, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("路径不存在或不可访问: %s", path)
	}
	if mode == agent.ModeSingleFile {
		if st.IsDir() {
			return fmt.Errorf("目标是文件，实际却是目录: %s", path)
		}
		f, err := os.Open(path)
		if err != nil {
			return fmt.Errorf("文件不可读: %s: %v", path, err)
		}
		_ = f.Close()
		return nil
	}
	if !st.IsDir() {
		return fmt.Errorf("目标是目录，实际却是文件: %s", path)
	}
	d, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("目录不可读: %s: %v", path, err)
	}
	defer d.Close()
	entries, err := d.ReadDir(-1)
	if err != nil {
		return fmt.Errorf("目录不可读: %s: %v", path, err)
	}
	for _, e := range entries {
		if e.Type().IsRegular() {
			return nil
		}
	}
	return fmt.Errorf("目录里没有任何文件（至少需要 1 个）: %s", path)
}

// targetIdentity 记录已有配置里同一本地路径的 target/folder ID；
// 重复运行向导时复用，保证服务端同 ID 幂等。
type targetIdentity struct {
	targetID string
	folderID string
}

// CandidatesToTargets 把勾选的候选与手动目录转成 agent.Target。
//
// 规则：
//   - 远端逻辑路径统一挂到 /GameSaves/<名字>；
//   - 目标类型一律 save，保留策略默认 tiered（候选可自带覆盖）；
//   - 同一本地路径只留一个目标，先到的优先（候选优先于手动目录）——
//     手动兜底不会被扫描器覆盖；
//   - 已有配置里同一本地路径的目标复用其 target/folder ID，
//     重复运行向导对服务端是同 ID 幂等更新，不产生重复目录。
func CandidatesToTargets(cands []discover.Candidate, manualDirs []string, retention string, pauseNames []string, existing *agent.Config) ([]agent.Target, error) {
	prev := map[string]targetIdentity{}
	if existing != nil {
		for _, t := range existing.Targets {
			key := absKey(t.LocalPath)
			if key == "" {
				continue
			}
			prev[key] = targetIdentity{targetID: t.ID, folderID: t.RemoteFolderID}
		}
	}

	retention = normalizeRetention(retention)
	seen := map[string]bool{}
	var targets []agent.Target

	for _, c := range cands {
		mode := c.Mode
		if mode == "" {
			mode = agent.ModeMirrorDir
		}
		ret := retention
		if c.Retention != "" {
			ret = normalizeRetention(c.Retention)
		}
		if err := add(c.LocalPath, displayName(c.Name, c.LocalPath), mode, c.ConflictPolicy, c.IgnoreGlobs, mergePause(c.PauseWhenRunning, pauseNames), ret, &targets, seen, prev); err != nil {
			return nil, err
		}
	}
	for _, m := range manualDirs {
		if err := add(m, displayName("", m), agent.ModeMirrorDir, agent.PolicyHandoff, nil, pauseNames, retention, &targets, seen, prev); err != nil {
			return nil, err
		}
	}
	return targets, nil
}

// add 校验并把一个路径转成 target；同路径先到先得，已有配置同路径复用 ID。
func add(localPath, name, mode, conflict string, ignore, pause []string, retention string, targets *[]agent.Target, seen map[string]bool, prev map[string]targetIdentity) error {
	abs, err := agent.ExpandPath(localPath)
	if err != nil {
		return fmt.Errorf("路径不合法 %s: %w", localPath, err)
	}
	key := absKey(abs)
	if key == "" || seen[key] {
		return nil
	}
	seen[key] = true
	if err := ValidateLocalPath(abs, mode); err != nil {
		return err
	}
	if conflict == "" {
		conflict = agent.PolicyHandoff
	}
	id := prev[key]
	if id.targetID == "" {
		id.targetID = NewUUIDv4()
	}
	if id.folderID == "" {
		id.folderID = NewUUIDv4()
	}
	*targets = append(*targets, agent.Target{
		ID:                id.targetID,
		LocalPath:         abs,
		RemoteFolderID:    id.folderID,
		RemoteLogicalPath: gameSavesPrefix + name,
		Mode:              mode,
		ConflictPolicy:    conflict,
		PauseWhenRunning:  pause,
		IgnoreGlobs:       ignore,
		Kind:              agent.KindSave,
		Retention:         retention,
	})
	return nil
}

// Submit 执行向导的落盘流程。顺序固定：
//
//  1. 校验全部目标路径（存在、可读、至少 1 个文件）——失败什么都不动；
//  2. 用配对得到的令牌逐个 PUT /api/v1/folders/{id}（同 ID 幂等）；
//  3. 全部成功后才写 config.json（配对成功才写配置）。
//
// 任一步失败时 config.json 保持原样，可直接重试。
func Submit(ctx context.Context, cfgPath string, client FolderCreator, req SubmitRequest) (*agent.Config, error) {
	if client == nil {
		return nil, errors.New("缺少服务端客户端")
	}
	if strings.TrimSpace(req.Token) == "" {
		return nil, errors.New("尚未完成配对，不能写配置（请先完成第 1 步连接）")
	}
	base, err := NormalizeBaseURL(req.BaseURL)
	if err != nil {
		return nil, err
	}

	existing, _ := agent.LoadConfig(cfgPath) // 损坏/缺失按全新处理：向导也是修复入口
	targets, err := CandidatesToTargets(req.Candidates, req.ManualDirs, req.Retention, req.PauseNames, existing)
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, errors.New("至少要选择一个存档目录")
	}

	// 幂等建目录：同 ID 重复 PUT 是服务端定义的更新语义（复用现有 folder PUT）。
	for _, t := range targets {
		folderName := strings.TrimPrefix(t.RemoteLogicalPath, gameSavesPrefix)
		if _, err := client.PutFolder(ctx, t.RemoteFolderID, t.RemoteLogicalPath, folderName, "sync"); err != nil {
			return nil, fmt.Errorf("创建远端目录 %s 失败: %w", t.RemoteLogicalPath, err)
		}
	}

	cfg := existing
	if cfg == nil {
		cfg = &agent.Config{}
	}
	cfg.Server.BaseURL = base
	cfg.Server.Token = req.Token
	cfg.Targets = targets
	cfg.Tray.Autostart = req.Autostart
	if err := agent.SaveConfig(cfgPath, cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// displayName 取目标展示名：候选用模板名，手动目录取目录名。
func displayName(name, localPath string) string {
	name = strings.TrimSpace(name)
	if name != "" {
		return name
	}
	return baseName(localPath)
}

// baseName 取路径最后一段（兼容两种分隔符）。
func baseName(p string) string {
	p = strings.TrimRight(strings.TrimSpace(p), `/\`)
	if i := strings.LastIndexAny(p, `/\`); i >= 0 {
		p = p[i+1:]
	}
	if p == "" || p == "." {
		return "Save"
	}
	return p
}

// normalizeRetention 归一化保留策略；空/未知值按 tiered（向导默认分层）。
func normalizeRetention(s string) string {
	if s == agent.RetentionCount {
		return agent.RetentionCount
	}
	return agent.RetentionTiered
}

// mergePause 合并暂停进程名并按小写去重，保持首次出现的顺序。
func mergePause(lists ...[]string) []string {
	seen := map[string]bool{}
	var out []string
	for _, list := range lists {
		for _, n := range list {
			n = strings.TrimSpace(n)
			if n == "" {
				continue
			}
			key := strings.ToLower(n)
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, n)
		}
	}
	return out
}

// absKey 把路径转成比较键（绝对路径 + 清理）。
func absKey(p string) string {
	if p == "" {
		return ""
	}
	abs, err := agent.ExpandPath(p)
	if err != nil {
		return ""
	}
	return filepath.Clean(abs)
}
