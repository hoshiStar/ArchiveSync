// Package syncer 是同步决策与增量变更的核心包（目录名沿用设计文档第 10 节的 sync/）。
//
// 包名取 syncer 而不是 sync，是为了避免与标准库 sync 在导入方撞名——
// 目录名保持 server/internal/sync 以满足第 10 节的目录结构约定。
//
// 本任务只放骨架，实现在里程碑 5（选择性双向同步）。
//
// 冻结约束（设计文档第 7 节、第 14 节）；
//   - 变动先本地落库、再产生远端任务；前台窗口优先，不承诺即时同步。
//   - 同一基线双方并发修改 → 保留两份，默认不覆盖；
//     冲突副本命名 `<原名>（冲突-<设备>-<时间>）<扩展名>`。
//     注意：后缀会占用约 35 个字符的文件名预算（实测用 31 字符样例），
//     原名过长时该命名在 NTFS 上会直接超过 255 上限而失败，需要业务层回退策略。
//   - 客户端按 ChangeLog 单调序号增量拉取（GET /changes?since={cursor}）。
package syncer

import (
	"context"
	"errors"
	"time"
)

// 哨兵错误。
var (
	ErrConflict    = errors.New("sync: 检测到并发修改冲突")
	ErrCursorStale = errors.New("sync: 变更游标过旧，需全量重扫")
)

// Change 对应服务端 changelog 表的一行，供客户端增量拉取。
type Change struct {
	// Seq 是单调递增的变更序号，作为客户端游标。
	Seq        int64
	EntityType string // folder / object / version
	EntityID   string
	Operation  string // create / update / delete / restore
	VersionID  string
	DeviceID   string
	CreatedAt  time.Time
}

// ChangeLister 是 sync 依赖的变更读取接口，由 metadata 包实现。
type ChangeLister interface {
	// Since 返回 seq > cursor 的变更，按 seq 升序，最多 limit 条。
	Since(ctx context.Context, userID string, cursor int64, limit int) ([]Change, error)
}

// ConflictPolicy 描述冲突发生时保留哪一份。
//
// 设计文档第 58 行：双方并发修改保留两份、默认不覆盖。
// 因此策略目前只有一种取值，保留这个类型是为了给后续「让用户选保留哪份」留位置。
type ConflictPolicy int

const (
	// KeepBoth 保留两份：原名归服务端现有版本，客户端版本改名为冲突副本。
	KeepBoth ConflictPolicy = iota
)
