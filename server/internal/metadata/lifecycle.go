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

// 本文件实现里程碑 5 的「版本裁剪」与「回收站生命周期」。
//
// 三条职责边界（白砚在 Task#11 预审里点名要求写清楚）：
//
//  1. 磁盘删除不进 DB 事务。
//     SQLite 事务只能回滚数据库，删掉的文件回不来。所以这里的每个函数都只做
//     「DB 内可回滚的部分」，把要删的磁盘 storage_key 通过返回值交给调用方，
//     由调用方在事务提交之后删。删盘失败只记日志、留成孤儿文件，等待后续清理
//     兜底——反过来（先删盘再提交事务）如果事务回滚，就会出现「版本行还在、
//     内容文件没了」，客户端下载会拿到 500 content_missing，比留孤儿严重得多。
//
//  2. 裁剪（prune）与清理（purge）是两件事，不合并。
//     prune：对象还在，只丢弃超出保留数量的旧版本，记 op=prune。
//     purge：墓碑超过回收站保留期，对象连同全部版本一起物理删除，记 op=purge。
//     两者都不改 upload_sessions，也不碰 tmp/ 目录（那是 storage 包的事）。
//
//  3. 当前版本永不删除。
//     objects.current_version_id 指向的版本必须在裁剪后存活，否则对象会指向
//     一个不存在的版本。恢复旧版本这种场景下「当前版本」可能正是最旧的那个，
//     所以判定必须显式把 current 排进保留集，不能只按「最近 N 个」算。

// ErrObjectNotTombstoned 表示对象当前不在回收站，无需恢复。
//
// 单独一个哨兵错误而不是复用 ErrInvalidInput：API 层要据此返回 409 already_active，
// 让客户端知道「你拿的是过期状态，对象其实还在」。
var ErrObjectNotTombstoned = errors.New("metadata: 对象不在回收站")

// 保留策略的默认值。
//
// 设计文档第 60 行冻结：每个对象保留最近 5 个版本、回收站保留 30 天。
// 这两个数改起来等于改产品规则，必须同步改设计文档第 14 节，所以集中放这里。
const (
	// DefaultVersionsToKeep 是每个对象保留的版本数。
	DefaultVersionsToKeep = 5
	// DefaultRecycleBinRetention 是墓碑对象的保留时长。
	DefaultRecycleBinRetention = 30 * 24 * time.Hour
)

// PruneResult 是一次版本裁剪的结果。
//
// Pruned 里的版本记录的是「已经从数据库删掉的行」，它们的 StorageKey 交给调用方
// 在事务外删除磁盘文件；Kept 是裁剪后仍然保留的版本（按创建时间倒序），
// 便于调用方直接回给客户端或写日志。
type PruneResult struct {
	ObjectID string
	Kept     []ObjectVersion
	Pruned   []ObjectVersion
}

// PrunedCount 返回本次裁掉的版本数。
func (r PruneResult) PrunedCount() int { return len(r.Pruned) }

// PrunedStorageKeys 返回需要删盘的 storage_key 列表。
func (r PruneResult) PrunedStorageKeys() []string {
	keys := make([]string, 0, len(r.Pruned))
	for _, v := range r.Pruned {
		keys = append(keys, v.StorageKey)
	}
	return keys
}

// PurgedObject 是一个被回收站清理掉的墓碑对象。
//
// Versions 里的 StorageKey 同样要在事务外删盘。
type PurgedObject struct {
	ObjectID string
	Versions []ObjectVersion
}

// PurgedStorageKeys 返回该对象全部需要删盘的 storage_key。
func (p PurgedObject) PurgedStorageKeys() []string {
	keys := make([]string, 0, len(p.Versions))
	for _, v := range p.Versions {
		keys = append(keys, v.StorageKey)
	}
	return keys
}

// RestoreObject 把对象从回收站恢复（清空 tombstoned_at）并写一条 op=restore。
//
// 三种结果：
//   - 对象不存在（或不属于该用户）→ ErrObjectNotFound；
//   - 对象当前不在回收站 → ErrObjectNotTombstoned（API 层映射 409 already_active）；
//   - 成功 → 返回恢复后的对象。
//
// 重复恢复不做成幂等成功：客户端拿到 409 才知道自己手里的状态过期了，
// 静默返回 200 会让它误以为这次调用真的改变了什么。
func (d *DB) RestoreObject(ctx context.Context, userID, id string, at time.Time) (Object, error) {
	if strings.TrimSpace(id) == "" {
		return Object{}, fmt.Errorf("%w: 对象 ID 不能为空", ErrInvalidInput)
	}
	if at.IsZero() {
		at = time.Now()
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return Object{}, fmt.Errorf("metadata: 开启恢复事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	obj, err := getObjectTx(ctx, tx, userID, id)
	if err != nil {
		return Object{}, err
	}
	if !obj.Tombstoned() {
		return Object{}, ErrObjectNotTombstoned
	}

	// 只清 tombstoned_at，不动 current_version_id / size / content_hash：
	// 恢复的是「这个对象重新可见」，而不是回滚内容。回滚到某个历史版本是另一个操作。
	const q = `UPDATE objects SET tombstoned_at = NULL, updated_at = ? WHERE id = ? AND user_id = ?`
	if _, err := tx.ExecContext(ctx, q, at.UnixMilli(), id, userID); err != nil {
		return Object{}, fmt.Errorf("metadata: 恢复对象失败: %w", err)
	}

	if err := insertChange(ctx, tx, userID, EntityObject, id, OpRestore, obj.CurrentVersionID, "", at); err != nil {
		return Object{}, err
	}

	if err := tx.Commit(); err != nil {
		return Object{}, fmt.Errorf("metadata: 提交恢复失败: %w", err)
	}

	obj.TombstonedAt = time.Time{}
	obj.UpdatedAt = at
	return obj, nil
}

// ListVersions 返回某对象的历史版本，按创建时间倒序（最新在前）。
//
// limit <= 0 时用 DefaultVersionListLimit，超过 MaxVersionListLimit 时截到上限；
// 限制在 SQL 层做，避免把整段历史读进内存再截断。
//
// 同毫秒创建的版本用 id 兜底排序，避免测试里连续插入拿到不稳定顺序。
func (d *DB) ListVersions(ctx context.Context, userID, objectID string, limit int) ([]ObjectVersion, error) {
	if _, err := d.GetObject(ctx, userID, objectID); err != nil {
		return nil, err
	}
	return d.listVersionsUnscoped(ctx, objectID, limit)
}

// listVersionsUnscoped 只按 object_id 取版本，不做归属校验。
// 调用方必须已经确认过该对象属于这个用户（GetObject / getObjectTx）。
func (d *DB) listVersionsUnscoped(ctx context.Context, objectID string, limit int) ([]ObjectVersion, error) {
	const q = `SELECT id, object_id, storage_key, content_hash, size, device_id, created_at,
	                  pinned, pin_expires_at, checkpoint_kind
	           FROM object_versions WHERE object_id = ?
	           ORDER BY created_at DESC, id DESC LIMIT ?`
	rows, err := d.QueryContext(ctx, q, objectID, clampVersionLimit(limit))
	if err != nil {
		return nil, fmt.Errorf("metadata: 查询对象版本失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]ObjectVersion, 0, 8)
	for rows.Next() {
		var (
			v          ObjectVersion
			deviceID   sql.NullString
			createdAt  int64
			pinned     int64
			pinExpires sql.NullInt64
		)
		if err := rows.Scan(&v.ID, &v.ObjectID, &v.StorageKey, &v.ContentHash,
			&v.Size, &deviceID, &createdAt,
			&pinned, &pinExpires, &v.CheckpointKind); err != nil {
			return nil, fmt.Errorf("metadata: 解析对象版本失败: %w", err)
		}
		v.DeviceID = deviceID.String
		v.CreatedAt = time.UnixMilli(createdAt)
		v.Pinned = pinned != 0
		v.PinExpiresAt = timeFromNull(pinExpires)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: 遍历对象版本失败: %w", err)
	}
	return out, nil
}

// PruneVersions 把某对象超出 keep 个的旧版本删掉，并写 op=prune 变更记录。
//
// keep <= 0 时用 DefaultVersionsToKeep。
//
// 返回值里的 Pruned 是「已经从数据库删掉的版本行」，调用方必须在事务提交之后
// 逐个删掉它们的磁盘文件。反过来做（先删盘再提交事务）在事务回滚时会留下
// 「版本行还在、文件没了」的坏状态，客户端下载直接 500。
//
// 写几条 changelog：每个被裁剪的版本各写一条 op=prune（version_id 指向该版本）。
// changelog 的 version_id 是单值列，一条汇总行装不下多个版本 ID，而客户端要
// 把每个被裁掉的版本从本地版本列表里精确移除，因此按版本逐条记。条数即裁剪数量。
func (d *DB) PruneVersions(ctx context.Context, userID, objectID string, keep int) (PruneResult, error) {
	if strings.TrimSpace(objectID) == "" {
		return PruneResult{}, fmt.Errorf("%w: 对象 ID 不能为空", ErrInvalidInput)
	}
	if keep <= 0 {
		keep = DefaultVersionsToKeep
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return PruneResult{}, fmt.Errorf("metadata: 开启裁剪事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	obj, err := getObjectTx(ctx, tx, userID, objectID)
	if err != nil {
		return PruneResult{}, err
	}

	versions, err := versionsTx(ctx, tx, objectID)
	if err != nil {
		return PruneResult{}, err
	}

	result := PruneResult{ObjectID: objectID}
	if len(versions) <= keep {
		result.Kept = versions
		return result, nil
	}

	// 保留判定交给 versioning.Plan——产品规则（保留 5 个 + 当前版本永不删）
	// 集中在那一个纯函数里，由它自己的测试覆盖；这里只负责把判定结果落到库里。
	plan := make([]versioning.Version, 0, len(versions))
	for _, v := range versions {
		plan = append(plan, versioning.Version{
			ID:          v.ID,
			ObjectID:    v.ObjectID,
			StorageKey:  v.StorageKey,
			ContentHash: v.ContentHash,
			Size:        v.Size,
			DeviceID:    v.DeviceID,
			CreatedAt:   v.CreatedAt,
		})
	}
	retained, pruned := versioning.Plan(plan, obj.CurrentVersionID, keep)

	// 按 ID 回查原始 ObjectVersion，避免在两个结构之间来回转换丢字段。
	byID := make(map[string]ObjectVersion, len(versions))
	for _, v := range versions {
		byID[v.ID] = v
	}
	for _, v := range retained {
		result.Kept = append(result.Kept, byID[v.ID])
	}
	for _, v := range pruned {
		result.Pruned = append(result.Pruned, byID[v.ID])
	}

	if len(result.Pruned) == 0 {
		return result, nil
	}

	const delVersion = `DELETE FROM object_versions WHERE id = ? AND object_id = ?`
	for _, v := range result.Pruned {
		if _, err := tx.ExecContext(ctx, delVersion, v.ID, objectID); err != nil {
			return PruneResult{}, fmt.Errorf("metadata: 删除旧版本失败: %w", err)
		}
	}

	now := time.Now()
	for _, v := range result.Pruned {
		if err := insertChange(ctx, tx, userID, EntityObject, objectID, OpPrune, v.ID, "", now); err != nil {
			return PruneResult{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return PruneResult{}, fmt.Errorf("metadata: 提交裁剪失败: %w", err)
	}
	return result, nil
}

// PruneVersionsForPolicy 按对象所属目录的保留策略裁剪旧版本。
//
// 目录 version_retention = count（或对象不属于任何目录）时与 PruneVersions
// 的默认行为完全一致（保留最近 5 个 + current）；tiered 时走分层保留
// （versioning.PlanTiered），pin 与 current 永不裁，并把保留版本的
// checkpoint_kind 按保留原因回填落库。第二个返回值表示本轮触发了
// 单对象字节上限（retention_capped），调用方随响应透出。
// 与 PruneVersions 同样的约束：只在事务内删行，磁盘文件由调用方在事务外删。
func (d *DB) PruneVersionsForPolicy(
	ctx context.Context, userID, objectID string, now time.Time,
) (PruneResult, bool, error) {
	policy, err := d.policyForObject(ctx, userID, objectID)
	if err != nil {
		return PruneResult{}, false, err
	}
	return d.pruneVersionsWithPolicy(ctx, userID, objectID, now, policy)
}

// policyForObject 读对象生效的保留策略：对象有目录时用目录的
// version_retention，否则（旧客户端/根级对象）按文档类 count。
func (d *DB) policyForObject(ctx context.Context, userID, objectID string) (versioning.Policy, error) {
	obj, err := d.GetObject(ctx, userID, objectID)
	if err != nil {
		return versioning.Policy{}, err
	}
	mode := versioning.ModeCount
	if obj.FolderID != "" {
		f, err := d.GetFolder(ctx, userID, obj.FolderID)
		if err == nil && f.VersionRetention == VersionRetentionTiered {
			mode = versioning.ModeTiered
		} else if err != nil && !errors.Is(err, ErrFolderNotFound) {
			return versioning.Policy{}, err
		}
	}
	return versioning.DefaultPolicy(mode), nil
}

// keepProtectedPins 把未过期的固定版本（手动 pin 或恢复前检查点）从裁剪名单
// 拢回保留名单（P0-3.1：count 目录的裁剪也不裁未过期 pin），并把已过期的
// pre_restore 降级成普通检查点（checkpoint_kind=recent，借既有的 kind 回填落库）。
// 传入列表保持原相对顺序；拢回的版本追加在保留名单尾部，裁剪删行不依赖顺序。
func keepProtectedPins(retained, pruned []versioning.Version, now time.Time) ([]versioning.Version, []versioning.Version) {
	out := make([]versioning.Version, 0, len(retained)+len(pruned))
	out = append(out, retained...)
	stillPruned := make([]versioning.Version, 0, len(pruned))
	for _, v := range pruned {
		if v.Pinned && (v.PinExpiresAt.IsZero() || v.PinExpiresAt.After(now)) {
			out = append(out, v)
			continue
		}
		stillPruned = append(stillPruned, v)
	}
	for i := range out {
		if out[i].CheckpointKind == versioning.CheckpointPreRestore &&
			!out[i].PinExpiresAt.IsZero() && !out[i].PinExpiresAt.After(now) {
			out[i].CheckpointKind = versioning.CheckpointRecent
		}
	}
	return out, stillPruned
}

// pruneVersionsWithPolicy 是 PruneVersionsForPolicy 的实现体，策略由调用方给定
// （内部测试用它注入小字节上限验证 retention_capped）。
//
// 事务边界与 PruneVersions 相同：读对象与版本 → 纯函数判定 → 事务内删行 +
// 回填 kind + 写 op=prune 变更 → 提交；Pruned 的 storage_key 交调用方删盘。
func (d *DB) pruneVersionsWithPolicy(
	ctx context.Context, userID, objectID string, now time.Time, policy versioning.Policy,
) (PruneResult, bool, error) {
	if strings.TrimSpace(objectID) == "" {
		return PruneResult{}, false, fmt.Errorf("%w: 对象 ID 不能为空", ErrInvalidInput)
	}
	if now.IsZero() {
		now = time.Now()
	}

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return PruneResult{}, false, fmt.Errorf("metadata: 开启裁剪事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	obj, err := getObjectTx(ctx, tx, userID, objectID)
	if err != nil {
		return PruneResult{}, false, err
	}

	versions, err := versionsTx(ctx, tx, objectID)
	if err != nil {
		return PruneResult{}, false, err
	}

	plan := make([]versioning.Version, 0, len(versions))
	for _, v := range versions {
		plan = append(plan, versioning.Version{
			ID:             v.ID,
			ObjectID:       v.ObjectID,
			StorageKey:     v.StorageKey,
			ContentHash:    v.ContentHash,
			Size:           v.Size,
			DeviceID:       v.DeviceID,
			CreatedAt:      v.CreatedAt,
			Pinned:         v.Pinned,
			PinExpiresAt:   v.PinExpiresAt,
			CheckpointKind: v.CheckpointKind,
		})
	}

	var (
		retained, pruned []versioning.Version
		capped           bool
	)
	if policy.Mode == versioning.ModeCount {
		retained, pruned = versioning.Plan(plan, obj.CurrentVersionID, policy.MaxVersions)
		// P0-3.1：count 目录也不裁未过期的固定版本（含恢复前检查点）——
		// 对应路线图验收「『恢复前』版本 7 天内不可被裁剪（即使已超版本数）」。
		// 到期后失去保护，按普通旧版本参与裁剪；被保留时降级成普通检查点。
		retained, pruned = keepProtectedPins(retained, pruned, now)
	} else {
		retained, pruned, capped = versioning.PlanTiered(plan, obj.CurrentVersionID, now, policy)
	}

	// 按 ID 回查原始 ObjectVersion，避免在两个结构之间来回转换丢字段。
	byID := make(map[string]ObjectVersion, len(versions))
	for _, v := range versions {
		byID[v.ID] = v
	}
	result := PruneResult{ObjectID: objectID}
	for _, v := range retained {
		kept := byID[v.ID]
		// 分层计划回填的保留原因落库（count 模式仅在 pre_restore 过期降级时改 kind，见 keepProtectedPins）。
		if v.CheckpointKind != kept.CheckpointKind {
			if _, err := tx.ExecContext(ctx,
				`UPDATE object_versions SET checkpoint_kind = ? WHERE id = ?`,
				v.CheckpointKind, v.ID); err != nil {
				return PruneResult{}, false, fmt.Errorf("metadata: 回填检查点类型失败: %w", err)
			}
		}
		kept.CheckpointKind = v.CheckpointKind
		result.Kept = append(result.Kept, kept)
	}
	for _, v := range pruned {
		result.Pruned = append(result.Pruned, byID[v.ID])
	}

	if len(result.Pruned) == 0 {
		if err := tx.Commit(); err != nil {
			return PruneResult{}, false, fmt.Errorf("metadata: 提交裁剪失败: %w", err)
		}
		return result, capped, nil
	}

	const delVersion = `DELETE FROM object_versions WHERE id = ? AND object_id = ?`
	for _, v := range result.Pruned {
		if _, err := tx.ExecContext(ctx, delVersion, v.ID, objectID); err != nil {
			return PruneResult{}, false, fmt.Errorf("metadata: 删除旧版本失败: %w", err)
		}
	}

	for _, v := range result.Pruned {
		if err := insertChange(ctx, tx, userID, EntityObject, objectID, OpPrune, v.ID, "", now); err != nil {
			return PruneResult{}, false, err
		}
	}

	if err := tx.Commit(); err != nil {
		return PruneResult{}, false, fmt.Errorf("metadata: 提交裁剪失败: %w", err)
	}
	return result, capped, nil
}

// versionsTx 在事务内按创建时间倒序读某对象的全部版本。
func versionsTx(ctx context.Context, tx *sql.Tx, objectID string) ([]ObjectVersion, error) {
	const q = `SELECT id, object_id, storage_key, content_hash, size, device_id, created_at,
	                  pinned, pin_expires_at, checkpoint_kind
	           FROM object_versions WHERE object_id = ?
	           ORDER BY created_at DESC, id DESC`
	rows, err := tx.QueryContext(ctx, q, objectID)
	if err != nil {
		return nil, fmt.Errorf("metadata: 查询对象版本失败: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]ObjectVersion, 0, 8)
	for rows.Next() {
		var (
			v          ObjectVersion
			deviceID   sql.NullString
			createdAt  int64
			pinned     int64
			pinExpires sql.NullInt64
		)
		if err := rows.Scan(&v.ID, &v.ObjectID, &v.StorageKey, &v.ContentHash,
			&v.Size, &deviceID, &createdAt,
			&pinned, &pinExpires, &v.CheckpointKind); err != nil {
			return nil, fmt.Errorf("metadata: 解析对象版本失败: %w", err)
		}
		v.DeviceID = deviceID.String
		v.CreatedAt = time.UnixMilli(createdAt)
		v.Pinned = pinned != 0
		v.PinExpiresAt = timeFromNull(pinExpires)
		out = append(out, v)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: 遍历对象版本失败: %w", err)
	}
	return out, nil
}

// PurgeExpiredTombstones 把墓碑时间早于 now-retention 的对象硬删。
//
// retention <= 0 时用 DefaultRecycleBinRetention。设计文档第 62 行冻结为 30 天。
//
// 一个事务内完成：读候选 → 读各自的版本（留 storage_key）→ 删 objects 行
// （object_versions 与 upload_sessions 都有 ON DELETE CASCADE，会跟着走）→
// 每个对象写一条 op=purge。返回的对象列表里的 storage_key 由调用方在
// 事务提交后删盘。
//
// 只处理「墓碑时间严格早于截止时刻」的对象：等于截止时刻的留在库里，
// 这样测试用固定时钟能把边界两侧都稳定断言出来。
func (d *DB) PurgeExpiredTombstones(
	ctx context.Context, userID string, now time.Time, retention time.Duration,
) ([]PurgedObject, error) {
	if retention <= 0 {
		retention = DefaultRecycleBinRetention
	}
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.Add(-retention)

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("metadata: 开启回收站清理事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const q = `SELECT id FROM objects
	           WHERE user_id = ? AND tombstoned_at IS NOT NULL AND tombstoned_at < ?
	           ORDER BY tombstoned_at ASC, id ASC`
	rows, err := tx.QueryContext(ctx, q, userID, cutoff.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("metadata: 查询过期墓碑失败: %w", err)
	}

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("metadata: 解析过期墓碑失败: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("metadata: 遍历过期墓碑失败: %w", err)
	}
	rows.Close()

	if len(ids) == 0 {
		return nil, nil
	}

	purged := make([]PurgedObject, 0, len(ids))
	for _, id := range ids {
		versions, err := versionsTx(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM objects WHERE id = ? AND user_id = ?`, id, userID); err != nil {
			return nil, fmt.Errorf("metadata: 删除墓碑对象失败: %w", err)
		}
		if err := insertChange(ctx, tx, userID, EntityObject, id, OpPurge, "", "", now); err != nil {
			return nil, err
		}
		purged = append(purged, PurgedObject{ObjectID: id, Versions: versions})
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("metadata: 提交回收站清理失败: %w", err)
	}
	return purged, nil
}

// PurgedFolder 是一次目录清理删掉的行（供调用方统计与日志）。
type PurgedFolder struct {
	FolderID    string
	LogicalPath string
}

// PurgeExpiredFolders 物理删除软删超过保留期、且目录下已无任何对象行
//（含墓碑）的文件夹行，并各写一条 op=purge 的 changelog。
//
// 「已无任何对象行」这个条件是必须的，不是保险（设计节 §3.3）：回收站里的
// 对象要能在 30 天内被恢复，而恢复要靠 logical_path 定位原位——目录行先没了，
// 对象就再也恢复不回去。所以目录行的寿命必须覆盖它下面所有对象行的寿命，
// 包括那些自己也要再等 30 天的墓碑。
//
// 子目录不在这里单独判：子目录自己也是 folders 行，各自走一遍同样的判定，
// 天然满足「子先于父被删」——父目录下的子目录行还在，父目录就不会被删。
func (d *DB) PurgeExpiredFolders(
	ctx context.Context, userID string, now time.Time, retention time.Duration,
) ([]PurgedFolder, error) {
	if retention <= 0 {
		retention = DefaultRecycleBinRetention
	}
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.Add(-retention)

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("metadata: 开启目录清理事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const q = `SELECT f.id, f.logical_path FROM folders f
	           WHERE f.user_id = ? AND f.deleted_at IS NOT NULL AND f.deleted_at < ?
	             AND NOT EXISTS (SELECT 1 FROM objects o WHERE o.folder_id = f.id)
	             AND NOT EXISTS (SELECT 1 FROM folders c WHERE c.parent_id = f.id)
	           ORDER BY f.deleted_at ASC, f.id ASC`
	rows, err := tx.QueryContext(ctx, q, userID, cutoff.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("metadata: 查询过期目录失败: %w", err)
	}

	var targets []PurgedFolder
	for rows.Next() {
		var p PurgedFolder
		if err := rows.Scan(&p.FolderID, &p.LogicalPath); err != nil {
			rows.Close()
			return nil, fmt.Errorf("metadata: 解析过期目录失败: %w", err)
		}
		targets = append(targets, p)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("metadata: 遍历过期目录失败: %w", err)
	}
	rows.Close()

	if len(targets) == 0 {
		return nil, nil
	}

	for _, p := range targets {
		if _, err := tx.ExecContext(ctx,
			`DELETE FROM folders WHERE id = ? AND user_id = ?`, p.FolderID, userID,
		); err != nil {
			return nil, fmt.Errorf("metadata: 删除过期目录失败: %w", err)
		}
		if err := insertChange(ctx, tx, userID, EntityFolder, p.FolderID, OpPurge, "", "", now); err != nil {
			return nil, err
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("metadata: 提交目录清理失败: %w", err)
	}
	return targets, nil
}

// CountExpiredTombstones 只数不清，供启动日志报告与测试断言用。
func (d *DB) CountExpiredTombstones(
	ctx context.Context, userID string, now time.Time, retention time.Duration,
) (int, error) {
	if retention <= 0 {
		retention = DefaultRecycleBinRetention
	}
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.Add(-retention)

	var n int
	err := d.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM objects
		  WHERE user_id = ? AND tombstoned_at IS NOT NULL AND tombstoned_at < ?`,
		userID, cutoff.UnixMilli(),
	).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("metadata: 统计过期墓碑失败: %w", err)
	}
	return n, nil
}
