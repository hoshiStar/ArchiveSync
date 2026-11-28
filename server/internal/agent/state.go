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
	// Pending 是待处置的接力（P0-4.1）：键是目标内的相对路径（/ 分隔）。
	// 冲突分级判定为「远端设备 ≠ 本机」时写入；用户 resolve 处置后清除。
	Pending map[string]PendingConflict `json:"pending,omitempty"`
}

// PendingConflict 是一次跨设备冲突的待处置记录（P0-4.1，设计文档 v1.4 第 14 节第 5 条）。
//
// remote_device 用服务端下发的 device_id，不用设备显示名——显示名可以重名、
// 可以被改，拿它做比对必然误判。DetectedAt / LastNotifiedAt 用毫秒，
// 与本文件其余时间戳口径一致。
type PendingConflict struct {
	ObjectID        string `json:"object_id"`
	RemoteVersionID string `json:"remote_version_id"`
	RemoteDevice    string `json:"remote_device"`
	RemoteSize      int64  `json:"remote_size,omitempty"`
	// RemoteCreatedAt 是远端版本的创建时间（RFC 3339，服务端下发）。
	RemoteCreatedAt string `json:"remote_created_at,omitempty"`
	// DetectedAt 是本机发现该接力的时刻。
	DetectedAt int64 `json:"detected_at_ms"`
	// LastNotifiedAt 是最近一次向用户提示该接力的时刻；
	// 同一 pending 24 小时内只提示一次（P0-4.1 第 6 条），0 = 从未提示。
	LastNotifiedAt int64 `json:"last_notified_at_ms,omitempty"`
}

// State 是 state.json 的整体结构，按 target ID 分组，键是目标内的相对路径。
type State struct {
	Version int                     `json:"version"`
	Targets map[string]TargetRecord `json:"targets"`
	// DeviceID 是服务端下发的本机设备 ID（P0-4.1）：每次上传成功后从响应
	// version.device_id 记录。接力分级拿它与服务端 current_version_device_id
	// 比对——两边都是服务端落的库，客户端只做相等性判断。
	DeviceID string `json:"device_id,omitempty"`
	// ChangelogSeq 是已拉取的变更游标（P0-4.1 第 5 条）：下次从 seq > 它拉。
	ChangelogSeq int64 `json:"changelog_seq,omitempty"`
	// CommandsSeq 是已处置的指令游标（P1-2.2，契约 §4.5.4）：下次拉取 seq > 它。
	// 只越过连续的终态指令（done/failed/canceled/expired）；排队中 / 执行中的
	// 指令挡住游标，保证 agent 重启后能重新拉取接手（服务端租约超时后允许
	// 重新执行）。旧 state.json 没有该字段按 0 处理，行为不变。
	CommandsSeq int64 `json:"commands_seq,omitempty"`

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
	if rec.Pending == nil {
		rec.Pending = map[string]PendingConflict{}
	}
	return &rec
}

// SetPending 记录（覆盖）一条待处置接力，并写回目标状态。
func (s *State) SetPending(targetID, rel string, p PendingConflict) {
	rec := s.Target(targetID)
	if rec.Pending == nil {
		rec.Pending = map[string]PendingConflict{}
	}
	rec.Pending[rel] = p
	s.PutTarget(targetID, *rec)
}

// ClearPending 清除一条待处置接力；不存在时是无害的空操作。
func (s *State) ClearPending(targetID, rel string) {
	rec := s.Target(targetID)
	if _, ok := rec.Pending[rel]; !ok {
		return
	}
	delete(rec.Pending, rel)
	s.PutTarget(targetID, *rec)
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
