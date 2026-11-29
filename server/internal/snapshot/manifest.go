// Package snapshot 实现 ArchiveSync 的「第二副本快照」：把主存储中
// retention 保留中的全部版本内容 + 一致性元数据库，增量复制到配置的
// 外部目录（dest_dir），以 manifest.json 为唯一真相源。
//
// 设计依据：docs/P1-3-第二副本-设计-2026-11-29.md（八项决策 2026-11-29 拍板）。
// 安全红线（设计 §0.7）：只读主存储（只调 Open，绝不写/删）；只写 dest_dir；
// 禁止任何删除主存储文件的逻辑。
//
// dest_dir 布局（设计 §3.1）：
//
//	<dest_dir>/
//	├── manifest.json                 # 全量清单，每次成功快照后原子替换
//	├── db/archivesync-<ts>.db        # VACUUM INTO 一致性 DB（保留最近 keep_db 份）
//	├── objects/<object_id>/<version_id>  # 版本内容，与主存储同构，只增不减
//	└── runs/<ts>.json                # 每次执行记录（保留最近 keep_runs 份）
//	└── tmp/                          # 本包临时区（.part / DB 中转），启动时清空
package snapshot

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// dest_dir 下的固定布局名。objects/ 与主存储同构（storage_key 直接作相对路径）。
const (
	manifestFileName = "manifest.json"
	dirDB            = "db"
	dirObjects       = "objects"
	dirRuns          = "runs"
	dirTmp           = "tmp"

	dbFilePrefix = "archivesync-"
	dbFileSuffix = ".db"
	partSuffix   = ".part"

	// manifestVersionV1 是设计 §3.2 冻结的 schema 版本。
	manifestVersionV1 = 1

	statusSuccess = "success"
	statusFailed  = "failed"
)

// ManifestVersion 是 manifest 里一个版本的冻结字段集（设计 §3.2，v1）。
//
// 字段顺序即 JSON 输出顺序，与设计文档样例逐字一致；manifest_test.go
// 用冻结键测试锁定，改任何字段名/顺序都必须先改设计文档。
type ManifestVersion struct {
	VersionID      string `json:"version_id"`
	StorageKey     string `json:"storage_key"`
	Size           int64  `json:"size"`
	ContentHash    string `json:"content_hash"`
	CheckpointKind string `json:"checkpoint_kind"`
	Pinned         bool   `json:"pinned"`
	CreatedAt      string `json:"created_at"`
}

// ManifestObject 是 manifest 里一个对象的冻结字段集（设计 §3.2，v1）。
type ManifestObject struct {
	ObjectID         string            `json:"object_id"`
	LogicalPath      string            `json:"logical_path"`
	Name             string            `json:"name"`
	CurrentVersionID string            `json:"current_version_id"`
	Versions         []ManifestVersion `json:"versions"`
}

// Manifest 是 manifest.json 的整体结构（设计 §3.2，v1 冻结 schema）。
//
// 语义要点：只含「快照时点 retention 仍保留着」的版本。回收站里的墓碑对象
// 同样保留在主存储与 DB 中（回收站 30 天保留期），因此也随快照覆盖——
// 恢复语义（D8）= 版本级完整，DB 放回后墓碑状态由 DB 自身承载。
type Manifest struct {
	SchemaVersion   int              `json:"manifest_version"`
	LastSnapshotAt  string           `json:"last_snapshot_at"`
	ServerVersion   string           `json:"server_version"`
	CoveredUntilSeq int64            `json:"covered_until_seq"`
	ObjectCount     int              `json:"object_count"`
	VersionCount    int              `json:"version_count"`
	TotalBytes      int64            `json:"total_bytes"`
	Objects         []ManifestObject `json:"objects"`
}

// manifestPath 返回 manifest.json 的完整路径。
func manifestPath(destDir string) string {
	return filepath.Join(destDir, manifestFileName)
}

// LoadManifest 读现有 manifest；文件不存在返回 (nil, nil)。
//
// 损坏（JSON 解析失败）必须显式报错：调用方绝不能把损坏清单当空清单——
// 那会触发全量重拷并覆盖真相源，掩盖副本侧已经出现的问题。
func LoadManifest(destDir string) (*Manifest, error) {
	body, err := os.ReadFile(manifestPath(destDir))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("snapshot: 读取 manifest 失败: %w", err)
	}
	var m Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("snapshot: manifest.json 不是合法 JSON（副本目录可能损坏）: %w", err)
	}
	return &m, nil
}

// WriteManifest 原子写 manifest.json：先写 tmp 下的临时文件，刷盘后
// rename 落位。rename 在同一卷内是原子的——进程在任一时刻被杀，
// manifest.json 要么是旧全集、要么是新全集，不会出现半个 JSON。
func WriteManifest(destDir string, m *Manifest) error {
	tmpDir := filepath.Join(destDir, dirTmp)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return fmt.Errorf("snapshot: 创建临时目录失败: %w", err)
	}
	body, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return fmt.Errorf("snapshot: 序列化 manifest 失败: %w", err)
	}
	body = append(body, '\n')

	tmp, err := os.CreateTemp(tmpDir, "manifest-*"+partSuffix)
	if err != nil {
		return fmt.Errorf("snapshot: 创建 manifest 临时文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("snapshot: 写 manifest 临时文件失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("snapshot: 刷盘 manifest 失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("snapshot: 关闭 manifest 临时文件失败: %w", err)
	}
	if err := renameReplace(tmpPath, manifestPath(destDir)); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("snapshot: manifest 落位失败: %w", err)
	}
	return nil
}

// renameReplace 把 src 原子地挪到 dst，dst 已存在时覆盖。
//
// os.Rename 在 Windows 上不能覆盖已存在的文件，所以先试 Rename，
// 失败且目标确实存在时删掉目标再重试一次。中间的微秒级窗口内 dst
// 短暂缺失：本包所有调用点的 dst 都是「本包自己的产物」（manifest.json、
// 本轮新建的 DB/版本文件），窗口内最坏结果是该文件暂时不存在，与
// storage 包 commitTemp 的既有取舍一致。
func renameReplace(src, dst string) error {
	err := os.Rename(src, dst)
	if err == nil {
		return nil
	}
	if _, statErr := os.Stat(dst); statErr != nil {
		// 目标不存在还失败，说明是别的问题（权限/跨卷），原样返回 rename 的错误。
		return fmt.Errorf("snapshot: rename %s -> %s 失败: %w", src, dst, err)
	}
	if rmErr := os.Remove(dst); rmErr != nil {
		return fmt.Errorf("snapshot: 覆盖旧文件 %s 失败: %w", dst, rmErr)
	}
	if err := os.Rename(src, dst); err != nil {
		return fmt.Errorf("snapshot: rename %s -> %s 失败: %w", src, dst, err)
	}
	return nil
}
