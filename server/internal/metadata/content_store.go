// 本文件实现 folders / objects / object_versions / changelog 四张表的落盘。
//
// 三条硬约束，改动这里之前先看：
//  1. 删除一律置墓碑（objects.tombstoned_at），绝不物理删行（设计文档第 60/129 行）。
//     objects 行没了，客户端就再也拿不到「这个东西被删过」的变更记录。
//  2. 每次内容变化都追加一条 object_versions，并把 objects.current_version_id
//     指过去；版本行只增不改，历史才可回滚（第 130 行）。
//  3. 任何 folder / object 变化都要写一条 changelog，seq 用 AUTOINCREMENT
//     保证单调且不复用——客户端拿它当增量游标，复用序号会让客户端丢变更。
//
// 磁盘存储键的约定：storage_key = objects/<object_id>/<version_id>。
// 绝不用用户可见文件名当磁盘路径：Windows 的非法字符、结尾点/空格、CON 这类
// 设备名会静默吞掉数据（实测见 deploy/README.md）。
package metadata

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 同步模式三态，取值必须与迁移文件 folders.sync_mode 的 CHECK 约束一致
// （设计文档第 116 行：子目录默认继承父级，可显式覆盖）。
const (
	SyncModeInherit   = "inherit"
	SyncModeSync      = "sync"
	SyncModeLocalOnly = "localOnly"
)

// changelog.entity_type 的取值，与迁移文件的 CHECK 约束一致。
const (
	EntityFolder  = "folder"
	EntityObject  = "object"
	EntityVersion = "version"
)

// changelog.operation 的取值，与迁移文件的 CHECK 约束一致。
//
// prune 与 purge 是里程碑 5 新增的两种操作，取值由 0003 迁移放宽 CHECK 后允许：
//   - prune：旧版本被版本裁剪策略丢弃（对象本身还在，只是少了一个历史版本）；
//   - purge：墓碑对象超过回收站保留期被物理删除（对象与全部版本一起消失，不可恢复）。
//
// 它们不能复用 delete：delete 表示「刚进回收站、还能恢复」，客户端收到 delete 要
// 把文件从列表里移走但保留在回收站；收到 purge 才可以把本地记录彻底删掉。
const (
	OpCreate  = "create"
	OpUpdate  = "update"
	OpDelete  = "delete"
	OpRestore = "restore"
	OpPrune   = "prune"
	OpPurge   = "purge"
)

// 变更列表的分页默认值与上限。
//
// 设计文档第 373-375 行把「列表分页大小」列为实现阶段确定的事项；
// 这里取 100/500 是因为单次响应要能在移动网络下一次传完，同时给客户端
// 一个足够大的追赶窗口。
const (
	DefaultChangeLimit = 100
	MaxChangeLimit     = 500
)

// 哨兵错误。API 层靠 errors.Is 映射成状态码，不要用字符串比对。
var (
	// ErrFolderNotFound 表示指定的文件夹不存在（或不属于该用户）。
	ErrFolderNotFound = errors.New("metadata: 文件夹不存在")
	// ErrObjectNotFound 表示指定的对象不存在（或不属于该用户）。
	ErrObjectNotFound = errors.New("metadata: 对象不存在")
	// ErrInvalidSyncMode 表示 sync_mode 不是三态之一。
	ErrInvalidSyncMode = errors.New("metadata: sync_mode 必须是 inherit/sync/localOnly 之一")
	// ErrInvalidVersionRetention 表示 version_retention 不是 count/tiered 之一。
	ErrInvalidVersionRetention = errors.New("metadata: version_retention 必须是 count/tiered 之一")
	// ErrInvalidConflictPolicy 表示 conflict_policy 不是 keep_both/lww/handoff 之一。
	ErrInvalidConflictPolicy = errors.New("metadata: conflict_policy 必须是 keep_both/lww/handoff 之一")
	// ErrInvalidInput 表示必填字段缺失或取值越界。
	ErrInvalidInput = errors.New("metadata: 输入不合法")
	// ErrPathConflict 表示同一用户下逻辑路径已被另一个 ID 占用。
	ErrPathConflict = errors.New("metadata: 逻辑路径已被占用")
	// ErrFolderNotEmpty 表示目录下还有未墓碑对象或未删子目录，不能软删。
	// 具体计数在 FolderNotEmptyError 里，API 层用 errors.As 取出来放进 409 响应体。
	ErrFolderNotEmpty = errors.New("metadata: 文件夹非空")
)

// FolderNotEmptyError 是 ErrFolderNotEmpty 的带计数形式。
//
// 为什么单独一个类型而不是往哨兵里塞字段：哨兵要能被 errors.Is 比对，
// 又要携带「还有几个文件、几个子目录」——这只有 Unwrap 到哨兵的独立类型
// 能同时满足。客户端靠这两个数给用户一句可操作的提示（设计节 §4）。
type FolderNotEmptyError struct {
	// Objects 是目录下未墓碑（仍在用）的对象数。
	Objects int
	// ChildFolders 是目录下未删除的子目录数。
	ChildFolders int
}

func (e *FolderNotEmptyError) Error() string {
	return fmt.Sprintf("metadata: 文件夹非空（%d 个文件、%d 个子文件夹）", e.Objects, e.ChildFolders)
}

// Unwrap 让 errors.Is(err, ErrFolderNotEmpty) 成立。
func (e *FolderNotEmptyError) Unwrap() error { return ErrFolderNotEmpty }

// ValidSyncMode 判断取值是否是合法的同步模式。
func ValidSyncMode(mode string) bool {
	switch mode {
	case SyncModeInherit, SyncModeSync, SyncModeLocalOnly:
		return true
	default:
		return false
	}
}

// 目录级保留与冲突策略（设计文档 v1.4 第 14 节第 6 条、第 190 行）。
//
// 目录行只存模式，分层参数（recent/桶数/字节上限）是冻结默认值，
// 由 versioning.DefaultPolicy 统一给出——改参数等于改产品规则，去那里改。
const (
	// VersionRetentionCount 按个数保留（文档类，最近 5 版）。
	VersionRetentionCount = "count"
	// VersionRetentionTiered 分层保留（存档类）。
	VersionRetentionTiered = "tiered"

	// ConflictPolicyKeepBoth 冲突时两份都留（文档类默认）。
	ConflictPolicyKeepBoth = "keep_both"
	// ConflictPolicyLWW 同设备并发时后写胜（存档类同设备）。
	ConflictPolicyLWW = "lww"
	// ConflictPolicyHandoff 跨设备旧档不覆盖新档，等用户选择（存档类跨设备）。
	ConflictPolicyHandoff = "handoff"
)

// ValidVersionRetention 判断取值是否是合法的保留策略。
func ValidVersionRetention(mode string) bool {
	switch mode {
	case VersionRetentionCount, VersionRetentionTiered:
		return true
	default:
		return false
	}
}

// ValidConflictPolicy 判断取值是否是合法的冲突策略。
func ValidConflictPolicy(mode string) bool {
	switch mode {
	case ConflictPolicyKeepBoth, ConflictPolicyLWW, ConflictPolicyHandoff:
		return true
	default:
		return false
	}
}

// Folder 是 folders 表的一行。
type Folder struct {
	ID               string
	UserID           string
	ParentID         string // 空表示顶层
	LogicalPath      string
	Name             string
	SyncMode         string
	VersionRetention string
	ConflictPolicy   string
	DeletedAt        time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// Deleted 表示该文件夹已被逻辑删除。
func (f Folder) Deleted() bool { return !f.DeletedAt.IsZero() }

// Object 是 objects 表的一行。
type Object struct {
	ID               string
	UserID           string
	FolderID         string // 空表示不在任何已登记文件夹下
	LogicalPath      string
	Name             string
	CurrentVersionID string
	Size             int64
	ContentHash      string
	TombstonedAt     time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// Tombstoned 表示该对象已在回收站里。
func (o Object) Tombstoned() bool { return !o.TombstonedAt.IsZero() }

// ObjectVersion 是 object_versions 表的一行。
//
// Pinned / PinExpiresAt / CheckpointKind 来自 0006 迁移：pin（含恢复前保护）
// 不参与分层裁剪；CheckpointKind 记录保留原因，写入时默认 recent。
type ObjectVersion struct {
	ID             string
	ObjectID       string
	StorageKey     string
	ContentHash    string
	Size           int64
	DeviceID       string
	CreatedAt      time.Time
	Pinned         bool
	PinExpiresAt   time.Time // 零值表示永久（或未固定）
	CheckpointKind string
}

// Change 是 changelog 表的一行，供客户端增量拉取。
type Change struct {
	Seq        int64
	UserID     string
	EntityType string
	EntityID   string
	Operation  string
	VersionID  string
	DeviceID   string
	CreatedAt  time.Time
}

// FolderInput 是写入文件夹的入参。
//
// 空字符串表示「本次不改这个字段」：更新时留空即保持原值，
// 新建时留空则取默认值（sync_mode 默认 inherit）。
type FolderInput struct {
	ID          string
	LogicalPath string
	Name        string
	ParentID    string
	SyncMode    string
	// VersionRetention / ConflictPolicy 可空：更新时留空即保持原值，
	// 新建时留空取默认值（count / keep_both）。非法枚举直接拒（ErrInvalid*）。
	VersionRetention string
	ConflictPolicy   string
}

// ObjectInput 是写入对象元数据的入参。
type ObjectInput struct {
	ID          string
	FolderID    string
	LogicalPath string
	Name        string
	Size        int64
	ContentHash string
	DeviceID    string
}

// UpsertFolder 创建或更新一个文件夹，并写一条 changelog。
//
// 第二个返回值表示是否是本次新建。更新时如果字段值都没变，不写 changelog——
// 客户端重复提交相同状态不该在增量流里产生噪音。
func (d *DB) UpsertFolder(ctx context.Context, userID string, in FolderInput) (Folder, bool, error) {
	if strings.TrimSpace(userID) == "" {
		return Folder{}, false, fmt.Errorf("%w: 用户 ID 不能为空", ErrInvalidInput)
	}
	if strings.TrimSpace(in.ID) == "" {
		return Folder{}, false, fmt.Errorf("%w: 文件夹 ID 不能为空", ErrInvalidInput)
	}
	if in.SyncMode != "" && !ValidSyncMode(in.SyncMode) {
		return Folder{}, false, ErrInvalidSyncMode
	}
	if in.VersionRetention != "" && !ValidVersionRetention(in.VersionRetention) {
		return Folder{}, false, fmt.Errorf("%w: %q", ErrInvalidVersionRetention, in.VersionRetention)
	}
	if in.ConflictPolicy != "" && !ValidConflictPolicy(in.ConflictPolicy) {
		return Folder{}, false, fmt.Errorf("%w: %q", ErrInvalidConflictPolicy, in.ConflictPolicy)
	}

	now := time.Now()

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return Folder{}, false, fmt.Errorf("metadata: 开启文件夹事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := getFolderTx(ctx, tx, userID, in.ID)
	switch {
	case err == nil:
		// 已存在：只覆盖本次给出的非空字段。
		next := existing
		if in.LogicalPath != "" {
			next.LogicalPath = in.LogicalPath
		}
		if in.Name != "" {
			next.Name = in.Name
		}
		if in.ParentID != "" {
			next.ParentID = in.ParentID
		}
		if in.SyncMode != "" {
			next.SyncMode = in.SyncMode
		}
		if in.VersionRetention != "" {
			next.VersionRetention = in.VersionRetention
		}
		if in.ConflictPolicy != "" {
			next.ConflictPolicy = in.ConflictPolicy
		}

		if next.LogicalPath == existing.LogicalPath &&
			next.Name == existing.Name &&
			next.ParentID == existing.ParentID &&
			next.SyncMode == existing.SyncMode &&
			next.VersionRetention == existing.VersionRetention &&
			next.ConflictPolicy == existing.ConflictPolicy &&
			!existing.Deleted() {
			// 幂等重复提交：不写 changelog，直接返回现有状态。
			//
			// 已软删的行不能走这条捷径：字段全等也必须复活，否则客户端拿到的
			// deleted:true 与刚成功的 PUT 互相矛盾。
			return existing, false, nil
		}

		// 软删后的目录被重新 PUT = 复活（设计节 §3.3）：清 deleted_at 并记
		// op=restore 而不是 op=update。客户端收到 restore 才把行从「已删除」
		// 挪回正常列表；记成 update 会让它一直留在删除态。
		reviving := existing.Deleted()

		const q = `UPDATE folders
		           SET parent_id = ?, logical_path = ?, name = ?, sync_mode = ?,
		               version_retention = ?, conflict_policy = ?, deleted_at = NULL, updated_at = ?
		           WHERE id = ? AND user_id = ?`
		if _, err := tx.ExecContext(ctx, q,
			nullText(next.ParentID), next.LogicalPath, next.Name, next.SyncMode,
			next.VersionRetention, next.ConflictPolicy, now.UnixMilli(),
			in.ID, userID,
		); err != nil {
			return Folder{}, false, wrapConstraint(err, "更新文件夹失败")
		}

		op := OpUpdate
		if reviving {
			op = OpRestore
		}
		if err := insertChange(ctx, tx, userID, EntityFolder, in.ID, op, "", "", now); err != nil {
			return Folder{}, false, err
		}

		next.DeletedAt = time.Time{}
		next.UpdatedAt = now
		if err := tx.Commit(); err != nil {
			return Folder{}, false, fmt.Errorf("metadata: 提交文件夹更新失败: %w", err)
		}
		return next, false, nil

	case errors.Is(err, ErrFolderNotFound):
		// 新建：逻辑路径与名称是必填项，缺了就没有可用的目录节点。
		if strings.TrimSpace(in.LogicalPath) == "" || strings.TrimSpace(in.Name) == "" {
			return Folder{}, false, fmt.Errorf("%w: 新建文件夹必须给出 logical_path 与 name", ErrInvalidInput)
		}
		mode := in.SyncMode
		if mode == "" {
			mode = SyncModeInherit
		}
		retention := in.VersionRetention
		if retention == "" {
			retention = VersionRetentionCount
		}
		conflict := in.ConflictPolicy
		if conflict == "" {
			conflict = ConflictPolicyKeepBoth
		}

		const q = `INSERT INTO folders
		             (id, user_id, parent_id, logical_path, name, sync_mode,
		              version_retention, conflict_policy, deleted_at, created_at, updated_at)
		           VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)`
		if _, err := tx.ExecContext(ctx, q,
			in.ID, userID, nullText(in.ParentID), in.LogicalPath, in.Name, mode,
			retention, conflict,
			now.UnixMilli(), now.UnixMilli(),
		); err != nil {
			return Folder{}, false, wrapConstraint(err, "创建文件夹失败")
		}

		if err := insertChange(ctx, tx, userID, EntityFolder, in.ID, OpCreate, "", "", now); err != nil {
			return Folder{}, false, err
		}

		f := Folder{
			ID:               in.ID,
			UserID:           userID,
			ParentID:         in.ParentID,
			LogicalPath:      in.LogicalPath,
			Name:             in.Name,
			SyncMode:         mode,
			VersionRetention: retention,
			ConflictPolicy:   conflict,
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if err := tx.Commit(); err != nil {
			return Folder{}, false, fmt.Errorf("metadata: 提交文件夹创建失败: %w", err)
		}
		return f, true, nil

	default:
		return Folder{}, false, err
	}
}

// ListFolders 列出本用户的所有文件夹，按逻辑路径升序。
func (d *DB) ListFolders(ctx context.Context, userID string) ([]Folder, error) {
	const q = `SELECT id, user_id, parent_id, logical_path, name, sync_mode,
	                  version_retention, conflict_policy, deleted_at, created_at, updated_at
	           FROM folders WHERE user_id = ?
	           ORDER BY logical_path ASC, id ASC`
	rows, err := d.QueryContext(ctx, q, userID)
	if err != nil {
		return nil, fmt.Errorf("metadata: 查询文件夹失败: %w", err)
	}
	defer rows.Close()

	out := make([]Folder, 0, 16)
	for rows.Next() {
		f, err := scanFolder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: 遍历文件夹失败: %w", err)
	}
	return out, nil
}

// DeleteFolder 软删一个文件夹：只写 deleted_at，不动物件行、不级联。
//
// 为什么是软删而不是硬删（设计节 D3/D4）：
//   - folders.parent_id 是 ON DELETE CASCADE、objects.folder_id 是 ON DELETE SET NULL，
//     硬删一行会静默连坐整棵子树，一次误点就毁掉用户全部存档目录结构；
//   - 回收站里的对象要能在 30 天内恢复，恢复靠 logical_path 定位原位，
//     目录行必须先活着。
//
// 前置条件（拒绝而非级联）：目录下还有未墓碑对象或未删子目录时返回
// *FolderNotEmptyError，且**不落库**——409 路径上不能留下半删状态。
//
// 第二个返回值是「本来就已经删过」：重复删除是幂等意图，客户端重试不该被当成
// 错误，也不该在增量流里制造第二条 delete 记录（与 TombstoneObject 同口径）。
func (d *DB) DeleteFolder(ctx context.Context, userID, id string, at time.Time) (Folder, bool, error) {
	if strings.TrimSpace(userID) == "" {
		return Folder{}, false, fmt.Errorf("%w: 用户 ID 不能为空", ErrInvalidInput)
	}
	if strings.TrimSpace(id) == "" {
		return Folder{}, false, fmt.Errorf("%w: 文件夹 ID 不能为空", ErrInvalidInput)
	}
	if at.IsZero() {
		at = time.Now()
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return Folder{}, false, fmt.Errorf("metadata: 开启文件夹删除事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	f, err := getFolderTx(ctx, tx, userID, id)
	if err != nil {
		return Folder{}, false, err
	}

	if f.Deleted() {
		// 已经在软删状态：直接返回，不写第二条 changelog。
		return f, true, nil
	}

	// 先判后写：两个计数都在 UPDATE 之前取，非空就整笔回滚，绝不留下
	// 「deleted_at 写了但对象还在」的中间态。
	var objects, childFolders int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM objects WHERE folder_id = ? AND user_id = ? AND tombstoned_at IS NULL`,
		id, userID,
	).Scan(&objects); err != nil {
		return Folder{}, false, fmt.Errorf("metadata: 统计目录内对象失败: %w", err)
	}
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM folders WHERE parent_id = ? AND user_id = ? AND deleted_at IS NULL`,
		id, userID,
	).Scan(&childFolders); err != nil {
		return Folder{}, false, fmt.Errorf("metadata: 统计子目录失败: %w", err)
	}
	if objects > 0 || childFolders > 0 {
		return Folder{}, false, &FolderNotEmptyError{Objects: objects, ChildFolders: childFolders}
	}

	const q = `UPDATE folders SET deleted_at = ?, updated_at = ? WHERE id = ? AND user_id = ?`
	if _, err := tx.ExecContext(ctx, q, at.UnixMilli(), at.UnixMilli(), id, userID); err != nil {
		return Folder{}, false, fmt.Errorf("metadata: 软删文件夹失败: %w", err)
	}
	if err := insertChange(ctx, tx, userID, EntityFolder, id, OpDelete, "", "", at); err != nil {
		return Folder{}, false, err
	}

	f.DeletedAt = at
	f.UpdatedAt = at
	if err := tx.Commit(); err != nil {
		return Folder{}, false, fmt.Errorf("metadata: 提交文件夹删除失败: %w", err)
	}
	return f, false, nil
}

// UpsertObject 写入对象元数据，并追加一条版本、一条 changelog。
//
// 语义（与 PUT /api/v1/objects/{id} 一致）：
//   - 对象不存在 → 新建（changelog operation=create）
//   - 对象存在且未墓碑 → 更新当前版本指针（operation=update）
//   - 对象已墓碑 → 复活（operation=restore），因为本卡没有单独的恢复端点，
//     而客户端对墓碑对象重新上传内容是最自然的「还原」动作
//
// 第三个返回值表示是否本次新建。
// CheckpointKindSessionEnd 是「游戏退出后补传轮次」的版本检查点标记（P2-A5）。
// 该 kind 由 agent 在补传轮次的上传里携带、随会话透传落库；pin/pre_restore 等
// 其余 kind 由 rollback/pin 路径在版本行创建之后单独写，不经此处。
const CheckpointKindSessionEnd = "session_end"

// versionKindOrDefault 把空 kind 归一成版本行 DDL 默认 'recent'；非空原样返回。
// 白名单（只放行空 / session_end）在 API 层与 StartUpload 各挡一次。
func versionKindOrDefault(kind string) string {
	if kind == "" {
		return "recent"
	}
	return kind
}

func (d *DB) UpsertObject(ctx context.Context, userID string, in ObjectInput) (Object, ObjectVersion, bool, error) {
	if strings.TrimSpace(userID) == "" {
		return Object{}, ObjectVersion{}, false, fmt.Errorf("%w: 用户 ID 不能为空", ErrInvalidInput)
	}
	if strings.TrimSpace(in.ID) == "" {
		return Object{}, ObjectVersion{}, false, fmt.Errorf("%w: 对象 ID 不能为空", ErrInvalidInput)
	}
	if strings.TrimSpace(in.LogicalPath) == "" || strings.TrimSpace(in.Name) == "" {
		return Object{}, ObjectVersion{}, false, fmt.Errorf("%w: logical_path 与 name 不能为空", ErrInvalidInput)
	}
	if in.Size < 0 {
		return Object{}, ObjectVersion{}, false, fmt.Errorf("%w: size 不能为负数", ErrInvalidInput)
	}

	now := time.Now()

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return Object{}, ObjectVersion{}, false, fmt.Errorf("metadata: 开启对象事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	existing, err := getObjectTx(ctx, tx, userID, in.ID)
	created := errors.Is(err, ErrObjectNotFound)
	if err != nil && !created {
		return Object{}, ObjectVersion{}, false, err
	}

	versionID := newID("ver")
	version := ObjectVersion{
		ID:          versionID,
		ObjectID:    in.ID,
		StorageKey:  StorageKeyForVersion(in.ID, versionID),
		ContentHash: in.ContentHash,
		Size:        in.Size,
		DeviceID:    in.DeviceID,
		CreatedAt:   now,
	}

	operation := OpUpdate
	switch {
	case created:
		operation = OpCreate
	case existing.Tombstoned():
		operation = OpRestore
	}

	// 写入顺序不能随便换：object_versions.object_id 有外键指向 objects(id)，
	// 所以必须先让 objects 行存在，再插版本行。
	// （先插版本会报 `FOREIGN KEY constraint failed (787)`，新对象必然失败。）
	if created {
		// current_version_id 先留 NULL，等版本行插进去拿到合法 ID 再回填——
		// objects.current_version_id 没有外键约束，但它指向的行此刻还不存在。
		const insObject = `INSERT INTO objects
		                     (id, user_id, folder_id, logical_path, name, current_version_id,
		                      size, content_hash, tombstoned_at, created_at, updated_at)
		                   VALUES (?, ?, ?, ?, ?, NULL, ?, ?, NULL, ?, ?)`
		if _, err := tx.ExecContext(ctx, insObject,
			in.ID, userID, nullText(in.FolderID), in.LogicalPath, in.Name,
			in.Size, in.ContentHash, now.UnixMilli(), now.UnixMilli(),
		); err != nil {
			return Object{}, ObjectVersion{}, false, wrapConstraint(err, "创建对象失败")
		}
	}

	// 版本行只增不改：同一份内容重复上报也各算一个版本，
	// 由版本裁剪策略（里程碑 4-5）决定何时清理，而不是在这里悄悄去重。
	const insVersion = `INSERT INTO object_versions
	                      (id, object_id, storage_key, content_hash, size, device_id, created_at)
	                    VALUES (?, ?, ?, ?, ?, ?, ?)`
	if _, err := tx.ExecContext(ctx, insVersion,
		version.ID, in.ID, version.StorageKey, in.ContentHash, in.Size,
		nullText(in.DeviceID), now.UnixMilli(),
	); err != nil {
		return Object{}, ObjectVersion{}, false, wrapConstraint(err, "写入对象版本失败")
	}

	if created {
		const setCurrent = `UPDATE objects SET current_version_id = ?, updated_at = ?
		                    WHERE id = ? AND user_id = ?`
		if _, err := tx.ExecContext(ctx, setCurrent, version.ID, now.UnixMilli(), in.ID, userID); err != nil {
			return Object{}, ObjectVersion{}, false, wrapConstraint(err, "回填当前版本失败")
		}
	} else {
		// tombstoned_at 显式置 NULL：更新/复活都要让对象重新可见。
		const updObject = `UPDATE objects
		                   SET folder_id = ?, logical_path = ?, name = ?, current_version_id = ?,
		                       size = ?, content_hash = ?, tombstoned_at = NULL, updated_at = ?
		                   WHERE id = ? AND user_id = ?`
		if _, err := tx.ExecContext(ctx, updObject,
			nullText(in.FolderID), in.LogicalPath, in.Name, version.ID,
			in.Size, in.ContentHash, now.UnixMilli(), in.ID, userID,
		); err != nil {
			return Object{}, ObjectVersion{}, false, wrapConstraint(err, "更新对象失败")
		}
	}

	if err := insertChange(ctx, tx, userID, EntityObject, in.ID, operation, version.ID, in.DeviceID, now); err != nil {
		return Object{}, ObjectVersion{}, false, err
	}

	obj := Object{
		ID:               in.ID,
		UserID:           userID,
		FolderID:         in.FolderID,
		LogicalPath:      in.LogicalPath,
		Name:             in.Name,
		CurrentVersionID: version.ID,
		Size:             in.Size,
		ContentHash:      in.ContentHash,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if !created {
		obj.CreatedAt = existing.CreatedAt
	}

	if err := tx.Commit(); err != nil {
		return Object{}, ObjectVersion{}, false, fmt.Errorf("metadata: 提交对象写入失败: %w", err)
	}
	return obj, version, created, nil
}

// GetObject 按 ID 读一个对象（含已墓碑的）。
//
// 与 ListObjects 不同，这里必须能读到墓碑对象：下载侧要区分「从来没存在过」
// 与「已在回收站」，两者对客户端的语义完全不同（一个是 404，一个是 410 或拒绝）。
// 不属于该用户的对象按不存在处理，避免用 ID 探测别人的数据。
func (d *DB) GetObject(ctx context.Context, userID, id string) (Object, error) {
	if strings.TrimSpace(id) == "" {
		return Object{}, fmt.Errorf("%w: 对象 ID 不能为空", ErrInvalidInput)
	}
	const q = `SELECT id, user_id, folder_id, logical_path, name, current_version_id,
	                  size, content_hash, tombstoned_at, created_at, updated_at
	           FROM objects WHERE id = ? AND user_id = ?`
	row := d.QueryRowContext(ctx, q, id, userID)
	o, err := scanObject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Object{}, ErrObjectNotFound
	}
	if err != nil {
		return Object{}, err
	}
	return o, nil
}

// GetVersion 按 ID 读一条版本行。
//
// 下载侧靠它把 current_version_id 翻成磁盘存储键。
func (d *DB) GetVersion(ctx context.Context, id string) (ObjectVersion, error) {
	if strings.TrimSpace(id) == "" {
		return ObjectVersion{}, fmt.Errorf("%w: 版本 ID 不能为空", ErrInvalidInput)
	}
	const q = `SELECT id, object_id, storage_key, content_hash, size, device_id, created_at,
	                  pinned, pin_expires_at, checkpoint_kind
	           FROM object_versions WHERE id = ?`
	var (
		v          ObjectVersion
		deviceID   sql.NullString
		createdAt  int64
		pinned     int64
		pinExpires sql.NullInt64
	)
	err := d.QueryRowContext(ctx, q, id).Scan(&v.ID, &v.ObjectID, &v.StorageKey,
		&v.ContentHash, &v.Size, &deviceID, &createdAt,
		&pinned, &pinExpires, &v.CheckpointKind)
	if errors.Is(err, sql.ErrNoRows) {
		return ObjectVersion{}, ErrObjectNotFound
	}
	if err != nil {
		return ObjectVersion{}, fmt.Errorf("metadata: 读取对象版本失败: %w", err)
	}
	v.DeviceID = deviceID.String
	v.CreatedAt = time.UnixMilli(createdAt)
	v.Pinned = pinned != 0
	v.PinExpiresAt = timeFromNull(pinExpires)
	return v, nil
}

// StorageKeyForVersion 生成磁盘存储键：objects/<object_id>/<version_id>。
//
// 用 ID 而不是用户文件名，见本文件头部的说明。
func StorageKeyForVersion(objectID, versionID string) string {
	return "objects/" + objectID + "/" + versionID
}

// ListObjects 列出本用户的对象。
//
// folderID 非空时只列该文件夹下的对象。默认排除墓碑（回收站里的对象），
// includeTombstoned=true 时才包含——第 194-199 行的界面默认不该看到已删对象。
func (d *DB) ListObjects(ctx context.Context, userID, folderID string, includeTombstoned bool) ([]Object, error) {
	var (
		sb   strings.Builder
		args []any
	)
	sb.WriteString(`SELECT id, user_id, folder_id, logical_path, name, current_version_id,
	                       size, content_hash, tombstoned_at, created_at, updated_at
	                FROM objects WHERE user_id = ?`)
	args = append(args, userID)

	if folderID != "" {
		sb.WriteString(" AND folder_id = ?")
		args = append(args, folderID)
	}
	if !includeTombstoned {
		sb.WriteString(" AND tombstoned_at IS NULL")
	}
	sb.WriteString(" ORDER BY logical_path ASC, id ASC")

	rows, err := d.QueryContext(ctx, sb.String(), args...)
	if err != nil {
		return nil, fmt.Errorf("metadata: 查询对象失败: %w", err)
	}
	defer rows.Close()

	out := make([]Object, 0, 16)
	for rows.Next() {
		o, err := scanObject(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: 遍历对象失败: %w", err)
	}
	return out, nil
}

// TombstoneObject 把对象置入回收站（逻辑删除），并写一条 changelog。
//
// 已墓碑的对象重复删除不报错也不重复写 changelog：删除是幂等意图，
// 客户端重试不该制造一堆 delete 记录。
func (d *DB) TombstoneObject(ctx context.Context, userID, id string, at time.Time) (Object, error) {
	if strings.TrimSpace(id) == "" {
		return Object{}, fmt.Errorf("%w: 对象 ID 不能为空", ErrInvalidInput)
	}
	if at.IsZero() {
		at = time.Now()
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return Object{}, fmt.Errorf("metadata: 开启墓碑事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	obj, err := getObjectTx(ctx, tx, userID, id)
	if err != nil {
		return Object{}, err
	}

	if obj.Tombstoned() {
		// 已经在回收站：直接返回现有状态，不写第二条 changelog。
		return obj, nil
	}

	const q = `UPDATE objects SET tombstoned_at = ?, updated_at = ? WHERE id = ? AND user_id = ?`
	if _, err := tx.ExecContext(ctx, q, at.UnixMilli(), at.UnixMilli(), id, userID); err != nil {
		return Object{}, fmt.Errorf("metadata: 置墓碑失败: %w", err)
	}

	if err := insertChange(ctx, tx, userID, EntityObject, id, OpDelete, "", "", at); err != nil {
		return Object{}, err
	}

	obj.TombstonedAt = at
	obj.UpdatedAt = at
	if err := tx.Commit(); err != nil {
		return Object{}, fmt.Errorf("metadata: 提交墓碑失败: %w", err)
	}
	return obj, nil
}

// ListChanges 返回 seq > since 的变更，按 seq 升序，并给出当前最新 seq。
//
// 两个查询放在同一个只读事务里，保证「这批变更」与「最新 seq」来自同一快照；
// 否则客户端可能拿到一个比实际数据更旧的 latest_seq，误以为已经追平。
// limit <= 0 时用 DefaultChangeLimit，超过 MaxChangeLimit 时截到上限。
func (d *DB) ListChanges(ctx context.Context, userID string, since int64, limit int) ([]Change, int64, error) {
	if since < 0 {
		since = 0
	}
	limit = clampChangeLimit(limit)

	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, fmt.Errorf("metadata: 开启变更读取事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const q = `SELECT seq, user_id, entity_type, entity_id, operation, version_id, device_id, created_at
	           FROM changelog WHERE user_id = ? AND seq > ?
	           ORDER BY seq ASC LIMIT ?`
	rows, err := tx.QueryContext(ctx, q, userID, since, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("metadata: 查询变更失败: %w", err)
	}

	out := make([]Change, 0, limit)
	for rows.Next() {
		var (
			c         Change
			versionID sql.NullString
			deviceID  sql.NullString
			createdAt int64
		)
		if err := rows.Scan(&c.Seq, &c.UserID, &c.EntityType, &c.EntityID, &c.Operation,
			&versionID, &deviceID, &createdAt); err != nil {
			rows.Close()
			return nil, 0, fmt.Errorf("metadata: 解析变更行失败: %w", err)
		}
		c.VersionID = versionID.String
		c.DeviceID = deviceID.String
		c.CreatedAt = time.UnixMilli(createdAt)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, fmt.Errorf("metadata: 遍历变更失败: %w", err)
	}
	rows.Close()

	latest, err := latestSeqTx(ctx, tx, userID)
	if err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, fmt.Errorf("metadata: 提交变更读取事务失败: %w", err)
	}
	return out, latest, nil
}

// clampChangeLimit 把请求的分页大小夹到合理区间。
func clampChangeLimit(limit int) int {
	switch {
	case limit <= 0:
		return DefaultChangeLimit
	case limit > MaxChangeLimit:
		return MaxChangeLimit
	default:
		return limit
	}
}

// latestSeqTx 取该用户当前最大的变更序号，没有变更时返回 0。
func latestSeqTx(ctx context.Context, tx *sql.Tx, userID string) (int64, error) {
	var latest int64
	err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM changelog WHERE user_id = ?`, userID,
	).Scan(&latest)
	if err != nil {
		return 0, fmt.Errorf("metadata: 查询最新序号失败: %w", err)
	}
	return latest, nil
}

// getFolderTx 在事务内按 ID 读文件夹；不属于该用户时按不存在处理，防止用 ID 探测。
func getFolderTx(ctx context.Context, tx *sql.Tx, userID, id string) (Folder, error) {
	const q = `SELECT id, user_id, parent_id, logical_path, name, sync_mode,
	                  version_retention, conflict_policy, deleted_at, created_at, updated_at
	           FROM folders WHERE id = ? AND user_id = ?`
	row := tx.QueryRowContext(ctx, q, id, userID)
	f, err := scanFolder(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Folder{}, ErrFolderNotFound
	}
	if err != nil {
		return Folder{}, err
	}
	return f, nil
}

// getObjectTx 在事务内按 ID 读对象；不属于该用户时按不存在处理。
func getObjectTx(ctx context.Context, tx *sql.Tx, userID, id string) (Object, error) {
	const q = `SELECT id, user_id, folder_id, logical_path, name, current_version_id,
	                  size, content_hash, tombstoned_at, created_at, updated_at
	           FROM objects WHERE id = ? AND user_id = ?`
	row := tx.QueryRowContext(ctx, q, id, userID)
	o, err := scanObject(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Object{}, ErrObjectNotFound
	}
	if err != nil {
		return Object{}, err
	}
	return o, nil
}

// rowScanner 让 *sql.Row 与 *sql.Rows 共用同一套扫描代码。
type rowScanner interface {
	Scan(dest ...any) error
}

// scanFolder 把一行扫成 Folder。
func scanFolder(row rowScanner) (Folder, error) {
	var (
		f         Folder
		parentID  sql.NullString
		deletedAt sql.NullInt64
		createdAt int64
		updatedAt int64
	)
	if err := row.Scan(&f.ID, &f.UserID, &parentID, &f.LogicalPath, &f.Name, &f.SyncMode,
		&f.VersionRetention, &f.ConflictPolicy,
		&deletedAt, &createdAt, &updatedAt); err != nil {
		return Folder{}, err
	}
	f.ParentID = parentID.String
	f.DeletedAt = timeFromNull(deletedAt)
	f.CreatedAt = time.UnixMilli(createdAt)
	f.UpdatedAt = time.UnixMilli(updatedAt)
	return f, nil
}

// scanObject 把一行扫成 Object。
func scanObject(row rowScanner) (Object, error) {
	var (
		o            Object
		folderID     sql.NullString
		versionID    sql.NullString
		tombstonedAt sql.NullInt64
		createdAt    int64
		updatedAt    int64
	)
	if err := row.Scan(&o.ID, &o.UserID, &folderID, &o.LogicalPath, &o.Name, &versionID,
		&o.Size, &o.ContentHash, &tombstonedAt, &createdAt, &updatedAt); err != nil {
		return Object{}, err
	}
	o.FolderID = folderID.String
	o.CurrentVersionID = versionID.String
	o.TombstonedAt = timeFromNull(tombstonedAt)
	o.CreatedAt = time.UnixMilli(createdAt)
	o.UpdatedAt = time.UnixMilli(updatedAt)
	return o, nil
}

// insertChange 追加一条 changelog。
//
// version_id / device_id 为空时写 NULL 而不是空串：这两列有外键约束，
// 空串会直接触发 FOREIGN KEY constraint failed。
func insertChange(
	ctx context.Context,
	tx *sql.Tx,
	userID, entityType, entityID, operation, versionID, deviceID string,
	at time.Time,
) error {
	const q = `INSERT INTO changelog
	             (user_id, entity_type, entity_id, operation, version_id, device_id, created_at)
	           VALUES (?, ?, ?, ?, ?, ?, ?)`
	if _, err := tx.ExecContext(ctx, q,
		userID, entityType, entityID, operation,
		nullText(versionID), nullText(deviceID), at.UnixMilli(),
	); err != nil {
		return fmt.Errorf("metadata: 写入变更记录失败: %w", err)
	}
	return nil
}

// newID 生成带前缀的随机 ID（前缀 + 24 位十六进制）。
//
// 用 crypto/rand 而不是时间戳：版本 ID 会进 storage_key（唯一索引），
// 高并发下时间戳可能撞车，撞了会直接违反 ux_object_versions_storage_key。
func newID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand 失败意味着系统熵源不可用，继续跑只会生成可预测的 ID，
		// 与其静默降级不如直接崩，让部署方看到问题。
		panic("metadata: 生成随机 ID 失败: " + err.Error())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

// nullText 把空串转成 SQL NULL，配合可空外键列使用。
func nullText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// timeFromNull 把可空毫秒时间戳转成 time.Time，NULL 返回零值。
func timeFromNull(n sql.NullInt64) time.Time {
	if !n.Valid {
		return time.Time{}
	}
	return time.UnixMilli(n.Int64)
}

// wrapConstraint 把 SQLite 的唯一约束冲突翻成可判定的哨兵错误。
//
// 只认「逻辑路径被占用」这一类：重名目录是用户能自己解决的冲突，
// 应该在 409 里告诉他换一个路径，而不是笼统回 500。
func wrapConstraint(err error, action string) error {
	if err == nil {
		return nil
	}
	if strings.Contains(err.Error(), "UNIQUE constraint failed") &&
		strings.Contains(err.Error(), "logical_path") {
		return fmt.Errorf("%w: %s 时 %v", ErrPathConflict, action, err)
	}
	return fmt.Errorf("metadata: %s: %w", action, err)
}
