// 本文件实现「历史版本列表」与「回滚到历史版本」两条服务端能力。
//
// 背景（游戏存档同步改造方案 §5.4、§6.2、§6.3）：
// 版本行本来就只增不改（见 content_store.go 头部硬约束），历史一直在库里，
// 缺的只是「能查」和「能指回去」两个入口。本文件只补这两件事，不改任何既有语义：
//
//   - 回滚不新增版本行、不动内容文件，只把 objects.current_version_id 指回
//     历史版本，并把 size / content_hash 同步成该版本的值；
//   - 回滚写一条 changelog op=restore（0001 迁移已允许该取值），客户端靠增量
//     拉取感知「某对象被回滚了」；
//   - 幂等：目标版本已经是当前版本时直接返回成功，不重复写 changelog；
//   - 恢复前固定（P0-3.1）：移动指针前把原 current 在同一事务内标记为
//     pre_restore 检查点（pinned=1、pin_expires_at=now+7 天），客户端拿
//     返回的 previous_version_id 做「撤销」；已在保护期内的固定不重复、
//     不刷新，手动永久固定不降级。
//
// 与 POST /api/v1/objects/{id}/restore 的区别：那个是「把对象从回收站恢复成可见」，
// 只清 tombstoned_at、不动内容；本文件是「把内容指回某个历史版本」，两者语义正交，
// 所以对外路径用 /rollback 而不是 /restore，避免客户端与文档混淆。
package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"archivesync/server/internal/versioning"
)

// 版本列表的分页默认值与上限。
//
// 上限 200 而不是无限：单对象版本数受保留策略约束（默认 5），
// 给 200 的余量是为了将来放宽保留数后仍能一次拉完，同时避免响应体失控。
const (
	DefaultVersionListLimit = 20
	MaxVersionListLimit     = 200
)

// PreRestorePinTTL 是恢复前检查点的保护窗口（任务卡 P0-3.1：7 天）。
// 窗口内该版本不参与裁剪，撤销（回滚到 previous_version_id）总是可用。
const PreRestorePinTTL = 7 * 24 * time.Hour

// 本文件的哨兵错误。API 层靠 errors.Is 映射状态码，不要用字符串比对。
var (
	// ErrVersionNotFound 表示版本不存在，或已被版本裁剪（prune）丢弃。
	// 两者对客户端是同一个结论：「这个版本已经取不回来了」。
	ErrVersionNotFound = errors.New("metadata: 版本不存在或已被裁剪")
	// ErrObjectTombstoned 表示对象还在回收站里，内容不可回滚。
	ErrObjectTombstoned = errors.New("metadata: 对象在回收站")
)

// clampVersionLimit 把请求的条数收进 [1, MaxVersionListLimit]。
func clampVersionLimit(limit int) int {
	if limit <= 0 {
		return DefaultVersionListLimit
	}
	if limit > MaxVersionListLimit {
		return MaxVersionListLimit
	}
	return limit
}

// RestoreVersion 把对象的内容指回某个历史版本，并写一条 op=restore 变更。
//
// 四条约束：
//  1. 版本必须属于该对象——只按 version_id 查会让 A 对象指向 B 对象的版本；
//  2. 不新增版本行、不动存储文件，回滚是「指针移动」，因此零传输；
//  3. 对象在回收站时拒绝：回滚内容不该顺带把对象复活，那是 restore 端点的事；
//  4. 恢复前固定（P0-3.1）：移动 current_version_id 前，先把原 current 标记为
//     pinned=1、pin_expires_at=at+7 天、checkpoint_kind=pre_restore——整个动作
//     与指针移动在同一个事务里，任何一步失败全部回滚，不会留下半截固定。
//     已在保护期内的固定（手动或恢复前）不重复、不刷新到期；已过期的
//     pre_restore 在再次恢复时获得新的保护窗。
//
// 第二个返回值是恢复前的 current_version_id（previous_version_id），客户端
// 拿它做「撤销」：再调一次本方法指回该版本即可，服务端靠 pin 保证它在
// 保护期内未被裁剪。目标版本已是当前版本（幂等）时与目标版本相同。
//
// 幂等：目标版本已是当前版本时不写 changelog（重复调用不制造变更噪音）。
func (d *DB) RestoreVersion(
	ctx context.Context, userID, objectID, versionID, deviceID string, at time.Time,
) (Object, string, error) {
	if strings.TrimSpace(objectID) == "" {
		return Object{}, "", fmt.Errorf("%w: 对象 ID 不能为空", ErrInvalidInput)
	}
	if strings.TrimSpace(versionID) == "" {
		return Object{}, "", fmt.Errorf("%w: 版本 ID 不能为空", ErrInvalidInput)
	}
	if at.IsZero() {
		at = time.Now()
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return Object{}, "", fmt.Errorf("metadata: 开启回滚事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	obj, err := getObjectTx(ctx, tx, userID, objectID)
	if err != nil {
		return Object{}, "", err
	}
	if obj.Tombstoned() {
		return Object{}, "", ErrObjectTombstoned
	}
	if obj.CurrentVersionID == versionID {
		return obj, obj.CurrentVersionID, nil // 已经是这个版本：幂等返回，不写 changelog
	}

	target, err := versionOfObjectTx(ctx, tx, objectID, versionID)
	if err != nil {
		return Object{}, "", err
	}

	// 恢复前固定（P0-3.1）：先固定原 current，再移动指针；同一事务，失败全回滚。
	prevID := obj.CurrentVersionID
	prev, err := versionOfObjectTx(ctx, tx, objectID, prevID)
	if err != nil {
		return Object{}, "", fmt.Errorf("metadata: 读取恢复前版本失败: %w", err)
	}
	if !pinActive(prev, at) {
		expires := at.Add(PreRestorePinTTL)
		const pinQ = `UPDATE object_versions
		              SET pinned = 1, pin_expires_at = ?, checkpoint_kind = ?
		              WHERE id = ?`
		if _, err := tx.ExecContext(ctx, pinQ,
			expires.UnixMilli(), versioning.CheckpointPreRestore, prevID,
		); err != nil {
			return Object{}, "", fmt.Errorf("metadata: 写恢复前固定失败: %w", err)
		}
		// 与手动固定同一口径：固定动作记一条 version 变更，可追溯谁在何时固定。
		if err := insertChange(ctx, tx, userID, EntityVersion, prevID, OpUpdate, prevID, deviceID, at); err != nil {
			return Object{}, "", err
		}
	}

	const q = `UPDATE objects
	           SET current_version_id = ?, size = ?, content_hash = ?, updated_at = ?
	           WHERE id = ? AND user_id = ?`
	if _, err := tx.ExecContext(ctx, q,
		target.ID, target.Size, target.ContentHash, at.UnixMilli(), objectID, userID,
	); err != nil {
		return Object{}, "", fmt.Errorf("metadata: 回滚版本失败: %w", err)
	}

	if err := insertChange(ctx, tx, userID, EntityObject, objectID, OpRestore, versionID, deviceID, at); err != nil {
		return Object{}, "", err
	}

	obj.CurrentVersionID = target.ID
	obj.Size = target.Size
	obj.ContentHash = target.ContentHash
	obj.UpdatedAt = at

	if err := tx.Commit(); err != nil {
		return Object{}, "", fmt.Errorf("metadata: 提交回滚失败: %w", err)
	}
	return obj, prevID, nil
}

// pinActive 判断版本当前是否处于未过期的固定状态（手动或恢复前）：
// pinned 且（永久，或到期时刻尚未过去）。零值 PinExpiresAt 表示永久。
func pinActive(v ObjectVersion, now time.Time) bool {
	if !v.Pinned {
		return false
	}
	return v.PinExpiresAt.IsZero() || v.PinExpiresAt.After(now)
}

// versionOfObjectTx 在事务内读某对象的指定版本；不属于该对象按「版本不存在」处理。
func versionOfObjectTx(ctx context.Context, tx *sql.Tx, objectID, versionID string) (ObjectVersion, error) {
	const q = `SELECT id, object_id, storage_key, content_hash, size, device_id, created_at,
	                  pinned, pin_expires_at, checkpoint_kind
	           FROM object_versions WHERE id = ? AND object_id = ?`
	var (
		v          ObjectVersion
		deviceID   sql.NullString
		createdAt  int64
		pinned     int64
		pinExpires sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, q, versionID, objectID).Scan(
		&v.ID, &v.ObjectID, &v.StorageKey, &v.ContentHash, &v.Size, &deviceID, &createdAt,
		&pinned, &pinExpires, &v.CheckpointKind)
	if errors.Is(err, sql.ErrNoRows) {
		return ObjectVersion{}, ErrVersionNotFound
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

// GetFolder 按 ID 读文件夹；不属于该用户时按不存在处理（防 ID 探测）。
//
// 版本列表的 retention 概要与按策略裁剪都要从对象反查目录行，这里给一个
// 事务外的只读入口；写路径仍走 UpsertFolder。
func (d *DB) GetFolder(ctx context.Context, userID, id string) (Folder, error) {
	const q = `SELECT id, user_id, parent_id, logical_path, name, sync_mode,
	                  version_retention, conflict_policy, deleted_at, created_at, updated_at
	           FROM folders WHERE id = ? AND user_id = ?`
	f, err := scanFolder(d.QueryRowContext(ctx, q, id, userID))
	if errors.Is(err, sql.ErrNoRows) {
		return Folder{}, ErrFolderNotFound
	}
	if err != nil {
		return Folder{}, fmt.Errorf("metadata: 读取文件夹失败: %w", err)
	}
	return f, nil
}

// PinVersion 手动固定（或取消固定）一个版本，并记录设备与时间。
//
// 语义（设计文档 v1.4 第 14 节第 6 条、P0 任务卡 P0-2.2）：
//   - pinned=true：pinned 置 1，checkpoint_kind 置 manual（pre_restore 除外，
//     恢复前保护身份不吞）；pin_expires_at 为 nil 表示永久；
//   - pinned=false：pinned 清零、到期时间清空，manual 回退 recent，
//     pre_restore 等其他 kind 不动；
//   - 每次 pin / 取消都写一条 changelog（entity_type=version、operation=update），
//     device_id 取调用方传入的令牌设备，时间为调用方时刻——「谁在什么时候固定」
//     由此可查。
//
// 版本不存在或不属于该用户 → ErrVersionNotFound（越权与缺失同一结论，不泄露）。
// 固定动作本身不碰当前版本指针，也不产生磁盘操作。
func (d *DB) PinVersion(
	ctx context.Context, userID, versionID string, pinned bool,
	expiresAt *time.Time, deviceID string, at time.Time,
) (ObjectVersion, error) {
	if strings.TrimSpace(versionID) == "" {
		return ObjectVersion{}, fmt.Errorf("%w: 版本 ID 不能为空", ErrInvalidInput)
	}
	if at.IsZero() {
		at = time.Now()
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return ObjectVersion{}, fmt.Errorf("metadata: 开启固定事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 归属校验：join objects 限定 user_id，跨用户的版本 ID 按「版本不存在」处理。
	const q = `SELECT v.id, v.object_id, v.storage_key, v.content_hash, v.size,
	                  v.device_id, v.created_at, v.pinned, v.pin_expires_at, v.checkpoint_kind
	           FROM object_versions v JOIN objects o ON o.id = v.object_id
	           WHERE v.id = ? AND o.user_id = ?`
	var (
		v          ObjectVersion
		creator    sql.NullString
		createdAt  int64
		pinnedFlag int64
		pinExpires sql.NullInt64
	)
	err = tx.QueryRowContext(ctx, q, versionID, userID).Scan(
		&v.ID, &v.ObjectID, &v.StorageKey, &v.ContentHash, &v.Size, &creator, &createdAt,
		&pinnedFlag, &pinExpires, &v.CheckpointKind)
	if errors.Is(err, sql.ErrNoRows) {
		return ObjectVersion{}, ErrVersionNotFound
	}
	if err != nil {
		return ObjectVersion{}, fmt.Errorf("metadata: 读取对象版本失败: %w", err)
	}
	v.DeviceID = creator.String
	v.CreatedAt = time.UnixMilli(createdAt)
	v.Pinned = pinnedFlag != 0
	v.PinExpiresAt = timeFromNull(pinExpires)

	next := v
	var expires any
	if pinned {
		next.Pinned = true
		if next.CheckpointKind != versioning.CheckpointPreRestore {
			next.CheckpointKind = versioning.CheckpointManual
		}
		if expiresAt != nil {
			next.PinExpiresAt = *expiresAt
			expires = expiresAt.UnixMilli()
		} else {
			next.PinExpiresAt = time.Time{}
			expires = nil
		}
	} else {
		next.Pinned = false
		next.PinExpiresAt = time.Time{}
		expires = nil
		if next.CheckpointKind == versioning.CheckpointManual {
			next.CheckpointKind = versioning.CheckpointRecent
		}
	}

	const upd = `UPDATE object_versions
	             SET pinned = ?, pin_expires_at = ?, checkpoint_kind = ?
	             WHERE id = ?`
	var pinnedValue int64
	if next.Pinned {
		pinnedValue = 1
	}
	if _, err := tx.ExecContext(ctx, upd,
		pinnedValue, expires, next.CheckpointKind, versionID); err != nil {
		return ObjectVersion{}, fmt.Errorf("metadata: 更新固定状态失败: %w", err)
	}

	// 「谁在什么时候固定」记进 changelog：device_id 与 created_at 都来自本次调用。
	if err := insertChange(ctx, tx, userID, EntityVersion, versionID, OpUpdate, versionID, deviceID, at); err != nil {
		return ObjectVersion{}, err
	}

	if err := tx.Commit(); err != nil {
		return ObjectVersion{}, fmt.Errorf("metadata: 提交固定失败: %w", err)
	}
	return next, nil
}
