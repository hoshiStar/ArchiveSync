// Package versioning 负责对象版本的保留策略：哪些版本留、哪些版本裁。
//
// 这里只放「判定」——纯函数，不碰数据库也不碰磁盘。真正删行由
// internal/metadata、真正删文件由 internal/api 的编排层完成，原因是
// 删磁盘文件必须发生在数据库事务之外（事务只能回滚数据库，删掉的文件回不来）。
// 把判定与副作用分开，才能让「留哪些」这条产品规则被单独测透。
//
// 冻结约束（设计文档第 60 行、第 130 行）：
//   - 每个对象保留最近 5 个版本，超出后按创建时间清理最旧版本。
//   - 回收站保留 30 天；删除一律先进墓碑，因此没有阻断式二次确认。
//   - 当前版本永不删除：objects.current_version_id 指向的版本即使排在
//     保留窗口之外（例如恢复了一个很旧的版本），也必须留在库里。
//   - 单对象最坏占用 = 5 × 4 GB ≈ 20 GB（第 172 行单文件上限为初值），
//     存储告警与配额属后续版本，MVP 不设配额。
package versioning

import (
	"errors"
	"time"
)

// 冻结的保留策略参数。改这些值等于改产品规则，需同步改设计文档第 14 节。
const (
	// MaxVersionsPerObject 是每个对象保留的版本数上限。
	MaxVersionsPerObject = 5
	// RecycleBinRetention 是回收站保留时长。
	RecycleBinRetention = 30 * 24 * time.Hour
	// DefaultChunkSize 是分块大小初值 8 MB。
	DefaultChunkSize = 8 << 20
	// MaxObjectSize 是单文件上限初值 4 GB。
	MaxObjectSize = int64(4) << 30
)

// ErrNoVersion 表示对象没有任何版本可回滚。
var ErrNoVersion = errors.New("versioning: 对象没有可用版本")

// Version 对应服务端 object_versions 表的一行。
type Version struct {
	ID          string
	ObjectID    string
	StorageKey  string
	ContentHash string
	Size        int64
	DeviceID    string
	CreatedAt   time.Time
}

// Plan 决定一个对象的哪些版本留下、哪些可以裁掉。
//
// versions 必须按创建时间倒序（最新在前），与 object_versions 的查询顺序一致。
// currentID 是 objects.current_version_id，始终保留。
// keep <= 0 时按 MaxVersionsPerObject 处理。
//
// 返回的 retained 与 pruned 合起来是入参的一个划分，不重不漏；
// 两者都保持入参的相对顺序，方便调用方按序删行、按序删文件。
func Plan(versions []Version, currentID string, keep int) (retained, pruned []Version) {
	if keep <= 0 {
		keep = MaxVersionsPerObject
	}
	retained = make([]Version, 0, len(versions))
	pruned = make([]Version, 0, len(versions))

	for i, v := range versions {
		// 窗口内的前 keep 个一律保留；窗口外的只有当前版本例外。
		// 写成「i < keep || v.ID == currentID」而不是先切窗口再回补，
		// 是为了让「当前版本永不删」这条规则在代码里一眼看得见。
		if i < keep || (currentID != "" && v.ID == currentID) {
			retained = append(retained, v)
			continue
		}
		pruned = append(pruned, v)
	}
	return retained, pruned
}

// StorageKeys 提取一批版本的磁盘存储键，供调用方在事务提交后逐个删文件。
func StorageKeys(versions []Version) []string {
	keys := make([]string, 0, len(versions))
	for _, v := range versions {
		if v.StorageKey != "" {
			keys = append(keys, v.StorageKey)
		}
	}
	return keys
}
