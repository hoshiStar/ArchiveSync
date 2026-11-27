package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// FileRecord 是一个本地文件与服务端对象的对应关系。
//
// 为什么本地要存 object_id / version_id：服务端每次上传都要 base_version_id 才能做
// 冲突检测（契约 2.3），而这个基线只有「上一次自己传上去的版本」才是准确的；
// 每次先 GET 一遍也能拿到，但会让「文件每 3 秒保存一次」的场景把请求量翻倍。
type FileRecord struct {
	ObjectID  string `json:"object_id"`
	VersionID string `json:"version_id"`
	// Hash 是带 sha256: 前缀的归一化形式（与服务端 storage.NormalizeContentHash 一致）。
	Hash string `json:"hash"`
	Size int64  `json:"size"`
	// MTimeMillis 用来快速判定「文件没动过」，命中就完全不读文件内容。
	MTimeMillis int64 `json:"mtime_ms"`
	SyncedAt    int64 `json:"synced_at_ms"`
}

// TargetRecord 是一个目标的本地状态。
type TargetRecord struct {
	// FolderReady 表示服务端目录已确认存在（省掉每轮一次 PUT）。
	FolderReady bool `json:"folder_ready"`
	// AppliedRetention / AppliedConflictPolicy 记录上次下发给服务端 folder 行的
	// 保留/冲突策略（P0-2.3）。与当前配置的推导值一致时不再打 PUT；
	// 不一致（首次运行、改 kind 或改配置）时只更新 folder 行，不重传文件。
	// 旧 state.json 没有这两个字段 → 空值 → 视为「未下发」，下一轮补一次 PUT。
	AppliedRetention      string                `json:"applied_retention,omitempty"`
	AppliedConflictPolicy string                `json:"applied_conflict_policy,omitempty"`
	Files                 map[string]FileRecord `json:"files"`
}

// State 是 state.json 的整体结构，按 target ID 分组，键是目标内的相对路径。
type State struct {
	Version int                     `json:"version"`
	Targets map[string]TargetRecord `json:"targets"`

	path string
}

// LoadState 读取状态文件；文件不存在时返回空状态（首次运行是正常路径，不是错误）。
func LoadState(dir string) (*State, error) {
	s := &State{Version: 1, Targets: map[string]TargetRecord{}}
	s.path = filepath.Join(dir, "state.json")

	raw, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取状态文件失败: %w", err)
	}
	if len(raw) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(raw, s); err != nil {
		return nil, fmt.Errorf("解析状态文件失败: %w", err)
	}
	if s.Targets == nil {
		s.Targets = map[string]TargetRecord{}
	}
	s.path = filepath.Join(dir, "state.json")
	return s, nil
}

// Save 原子写回状态（先写临时文件再 rename），避免断电留半截 JSON。
func (s *State) Save() error {
	if s.path == "" {
		return errors.New("状态文件路径未初始化")
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return fmt.Errorf("创建状态目录失败: %w", err)
	}
	raw, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return fmt.Errorf("序列化状态失败: %w", err)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return fmt.Errorf("写状态临时文件失败: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return fmt.Errorf("落状态文件失败: %w", err)
	}
	return nil
}

// Target 取（不存在则创建）某目标的状态。
func (s *State) Target(id string) *TargetRecord {
	if s.Targets == nil {
		s.Targets = map[string]TargetRecord{}
	}
	rec, ok := s.Targets[id]
	if !ok {
		rec = TargetRecord{Files: map[string]FileRecord{}}
	}
	if rec.Files == nil {
		rec.Files = map[string]FileRecord{}
	}
	return &rec
}

// PutTarget 把修改后的目标状态写回。
func (s *State) PutTarget(id string, rec TargetRecord) {
	if s.Targets == nil {
		s.Targets = map[string]TargetRecord{}
	}
	s.Targets[id] = rec
}

// NowMillis 统一用毫秒，和状态文件里的字段口径一致。
func NowMillis(t time.Time) int64 { return t.UnixNano() / int64(time.Millisecond) }
