// 本文件验证 P0-3.1「回滚前固定与撤销」的服务端语义（任务卡 §5）。
//
// 断言口径（对应验收清单）：
//  1. RestoreVersion 在移动 current_version_id 前，把原 current 固定为
//     pre_restore（pinned=1、pin_expires_at=now+7d、checkpoint_kind=pre_restore），
//     并返回恢复前版本 ID（previous_version_id）；
//  2. 重复恢复不重复固定：目标已是当前版本时幂等；往返恢复不刷新到期时间；
//     手动永久固定不被降级成 7 天；
//  3. 连续 6 次恢复/撤销，pre_restore 版本不被裁，DB 无重复 pin；
//  4. 恢复失败（版本不存在 / 墓碑）不产生 pin 副作用（事务回滚）；
//  5. pre_restore 到期后失去保护，按裁剪策略决定去留，不立即删；
//     被保留时转成普通检查点（checkpoint_kind 回 recent）。
package metadata

import (
	"context"
	"errors"
	"testing"
	"time"

	"archivesync/server/internal/versioning"
)

// findVersionIn 从版本列表里找指定 ID；找不到返回 false。
func findVersionIn(list []ObjectVersion, id string) (ObjectVersion, bool) {
	for _, v := range list {
		if v.ID == id {
			return v, true
		}
	}
	return ObjectVersion{}, false
}

// countPinChanges 统计 changelog 里 entity_type=version 的固定记录数。
// 每次真正的固定（含恢复前自动固定）恰好写一条，可用来断言「无重复 pin」。
func countPinChanges(t *testing.T, db *DB) int {
	t.Helper()
	changes, _, err := db.ListChanges(context.Background(), DefaultUserID, 0, 500)
	if err != nil {
		t.Fatalf("读变更失败: %v", err)
	}
	n := 0
	for _, c := range changes {
		if c.EntityType == EntityVersion && c.Operation == OpUpdate {
			n++
		}
	}
	return n
}

// pinVersionRow 直接改库造一个（可能已过期的）pre_restore 状态，
// 用于模拟「7 天前恢复留下的检查点」。
func pinVersionRow(t *testing.T, db *DB, versionID string, expires time.Time) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(),
		`UPDATE object_versions SET pinned = 1, pin_expires_at = ?, checkpoint_kind = ? WHERE id = ?`,
		expires.UnixMilli(), versioning.CheckpointPreRestore, versionID); err != nil {
		t.Fatalf("造 pre_restore 状态失败: %v", err)
	}
}

// TestRestoreVersionPinsPreviousCurrent 用表驱动覆盖恢复前固定的各种前置状态：
// 原当前版本可能是普通版本、已是保护期内的 pre_restore、用户手动永久固定，
// 或一个已经过期的 pre_restore。wantExpires 用固定基准断言到期时间。
func TestRestoreVersionPinsPreviousCurrent(t *testing.T) {
	ctx := context.Background()
	at := time.Now()
	sevenDays := at.Add(7 * 24 * time.Hour)

	for _, c := range []struct {
		name string
		// setup 在恢复动作前执行；返回值没有用途，只为可读性留空。
		setup func(t *testing.T, db *DB, versions []string)
		// wantExpiresAt 期望恢复后原 current 的 pin_expires_at（零值表示永久固定）。
		wantExpiresAt time.Time
		// wantKind 期望恢复后原 current 的 checkpoint_kind。
		wantKind string
		// wantPins 期望全库的固定动作总数（changelog entity=version 计数）。
		wantPins int
	}{
		{
			name:          "普通当前版本被固定为 pre_restore，保护 7 天",
			setup:         func(t *testing.T, db *DB, versions []string) {},
			wantExpiresAt: sevenDays,
			wantKind:      versioning.CheckpointPreRestore,
			wantPins:      1,
		},
		{
			name: "已是未过期 pre_restore 时不重复固定、不刷新到期",
			setup: func(t *testing.T, db *DB, versions []string) {
				pinVersionRow(t, db, versions[2], at.Add(24*time.Hour))
			},
			wantExpiresAt: at.Add(24 * time.Hour),
			wantKind:      versioning.CheckpointPreRestore,
			wantPins:      0,
		},
		{
			name: "手动永久固定不被降级成 7 天",
			setup: func(t *testing.T, db *DB, versions []string) {
				if _, err := db.PinVersion(ctx, DefaultUserID, versions[2], true, nil, "", at); err != nil {
					t.Fatalf("手动固定失败: %v", err)
				}
			},
			wantExpiresAt: time.Time{},
			wantKind:      versioning.CheckpointManual,
			wantPins:      1, // 手动固定那一条；恢复不再追加
		},
		{
			name: "过期的 pre_restore 在再次恢复时获得新的保护窗",
			setup: func(t *testing.T, db *DB, versions []string) {
				pinVersionRow(t, db, versions[2], at.Add(-1*time.Hour))
			},
			wantExpiresAt: sevenDays,
			wantKind:      versioning.CheckpointPreRestore,
			wantPins:      1,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := newTestDB(t)
			versions := seedObject(t, db, "obj_restore_pin", 3)
			c.setup(t, db, versions)

			obj, prevID, err := db.RestoreVersion(ctx, DefaultUserID, "obj_restore_pin", versions[0], "", at)
			if err != nil {
				t.Fatalf("恢复失败: %v", err)
			}
			if prevID != versions[2] {
				t.Fatalf("previous_version_id = %s，期望恢复前的当前版本 %s", prevID, versions[2])
			}
			if obj.CurrentVersionID != versions[0] {
				t.Fatalf("恢复后当前版本 = %s，期望 %s", obj.CurrentVersionID, versions[0])
			}

			list, err := db.ListVersions(ctx, DefaultUserID, "obj_restore_pin", 0)
			if err != nil {
				t.Fatalf("列版本失败: %v", err)
			}
			prev, ok := findVersionIn(list, versions[2])
			if !ok {
				t.Fatalf("恢复前版本 %s 不在版本列表里", versions[2])
			}
			if !prev.Pinned {
				t.Error("原当前版本 pinned = false，期望 true")
			}
			if prev.CheckpointKind != c.wantKind {
				t.Errorf("checkpoint_kind = %q，期望 %q", prev.CheckpointKind, c.wantKind)
			}
			if c.wantExpiresAt.IsZero() {
				if !prev.PinExpiresAt.IsZero() {
					t.Errorf("pin_expires_at = %v，期望零值（永久）", prev.PinExpiresAt)
				}
			} else if prev.PinExpiresAt.UnixMilli() != c.wantExpiresAt.UnixMilli() {
				// 库里按毫秒存，比较也按毫秒口径。
				t.Errorf("pin_expires_at = %v，期望 %v", prev.PinExpiresAt, c.wantExpiresAt)
			}
			if got := countPinChanges(t, db); got != c.wantPins {
				t.Errorf("固定动作数 = %d，期望 %d", got, c.wantPins)
			}
		})
	}
}

// TestRestoreVersionIdempotentNoDuplicatePin 验证幂等分支：目标已是当前版本时
// 直接成功，previous_version_id 与 restored_from 相同，不写任何变更、不产生 pin。
func TestRestoreVersionIdempotentNoDuplicatePin(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	versions := seedObject(t, db, "obj_restore_idem", 3)

	// 先恢复到 v0：v2 被固定。
	if _, _, err := db.RestoreVersion(ctx, DefaultUserID, "obj_restore_idem", versions[0], "", time.Now()); err != nil {
		t.Fatalf("首次恢复失败: %v", err)
	}
	pins := countPinChanges(t, db)
	seqAfterRestore := func() int64 {
		_, latest, err := db.ListChanges(ctx, DefaultUserID, 0, 0)
		if err != nil {
			t.Fatalf("读最新 seq 失败: %v", err)
		}
		return latest
	}
	before := seqAfterRestore()

	// 重复恢复同一版本：幂等成功，不写 changelog，不追加 pin。
	obj, prevID, err := db.RestoreVersion(ctx, DefaultUserID, "obj_restore_idem", versions[0], "", time.Now())
	if err != nil {
		t.Fatalf("重复恢复失败: %v", err)
	}
	if prevID != versions[0] {
		t.Errorf("幂等恢复 previous_version_id = %s，期望与 restored_from 相同 %s", prevID, versions[0])
	}
	if obj.CurrentVersionID != versions[0] {
		t.Errorf("幂等恢复后当前版本 = %s，期望不变 %s", obj.CurrentVersionID, versions[0])
	}
	if after := seqAfterRestore(); after != before {
		t.Errorf("幂等恢复推进了 changelog seq（%d → %d），期望 0 条新变更", before, after)
	}
	if got := countPinChanges(t, db); got != pins {
		t.Errorf("固定动作数 = %d，期望不变 %d", got, pins)
	}
}

// TestRestoreUndoSixCyclesGuarded 验收项「连续 6 次恢复/撤销，pre_restore 不被裁，
// DB 无重复 pin」：count 目录（保留 5 版）下交替恢复到最旧/最新版本，每轮之间
// 按策略裁剪，恢复前检查点必须始终幸存，且每个版本只被固定一次（到期不刷新）。
func TestRestoreUndoSixCyclesGuarded(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)
	const objectID = "obj_guard6"
	versions := seedObject(t, db, objectID, 7) // v[0] 最旧，v[6] 最新且是初始 current
	now := time.Now()

	pinExpiry := map[string]time.Time{}
	targets := []string{versions[0], versions[6], versions[0], versions[6], versions[0], versions[6]}
	for i, target := range targets {
		_, prevID, err := db.RestoreVersion(ctx, DefaultUserID, objectID, target, "", now)
		if err != nil {
			t.Fatalf("第 %d 次恢复失败: %v", i+1, err)
		}
		wantPrev := versions[6]
		if target == versions[6] {
			wantPrev = versions[0]
		}
		if prevID != wantPrev {
			t.Fatalf("第 %d 次恢复 previous_version_id = %s，期望 %s", i+1, prevID, wantPrev)
		}

		// 每轮之间按目录策略裁剪（无目录 → count，保留 5 版）。
		if _, _, err := db.PruneVersionsForPolicy(ctx, DefaultUserID, objectID, now); err != nil {
			t.Fatalf("第 %d 轮裁剪失败: %v", i+1, err)
		}

		list, err := db.ListVersions(ctx, DefaultUserID, objectID, 0)
		if err != nil {
			t.Fatalf("第 %d 轮列版本失败: %v", i+1, err)
		}
		for _, guard := range []string{versions[0], versions[6]} {
			if _, ok := findVersionIn(list, guard); !ok {
				t.Fatalf("第 %d 轮后恢复前检查点 %s 被裁剪", i+1, guard)
			}
		}

		// 记录每个检查点第一次的到期时间：后续轮次不得刷新（无重复 pin）。
		for _, guard := range []string{versions[0], versions[6]} {
			v, _ := findVersionIn(list, guard)
			if first, seen := pinExpiry[guard]; seen {
				if !v.PinExpiresAt.Equal(first) {
					t.Fatalf("第 %d 轮后 %s 的 pin_expires_at 被刷新（%v → %v）", i+1, guard, first, v.PinExpiresAt)
				}
			} else if v.Pinned {
				pinExpiry[guard] = v.PinExpiresAt
			}
		}
	}

	// 6 轮后 DB 无重复 pin：恰好两个版本处于固定态，固定动作恰好两条。
	list, err := db.ListVersions(ctx, DefaultUserID, objectID, 0)
	if err != nil {
		t.Fatalf("终态列版本失败: %v", err)
	}
	pinnedCount := 0
	for _, v := range list {
		if v.Pinned {
			pinnedCount++
		}
	}
	if pinnedCount != 2 {
		t.Errorf("终态固定版本数 = %d，期望 2", pinnedCount)
	}
	if got := countPinChanges(t, db); got != 2 {
		t.Errorf("固定动作总数 = %d，期望 2（往返不重复固定）", got)
	}
}

// TestRestoreVersionFailureLeavesNoPin 验收项「恢复失败不产生 pin 副作用」：
// 版本不存在与墓碑对象两条失败路径都不允许留下 pinned=1 的行或变更记录。
func TestRestoreVersionFailureLeavesNoPin(t *testing.T) {
	ctx := context.Background()

	for _, c := range []struct {
		name string
		want error
		// setup 返回要恢复的目标版本 ID。
		setup func(t *testing.T, db *DB, objectID string, versions []string) string
	}{
		{
			name: "版本不存在",
			want: ErrVersionNotFound,
			setup: func(t *testing.T, db *DB, objectID string, versions []string) string {
				return "ver_missing"
			},
		},
		{
			name: "对象在回收站",
			want: ErrObjectTombstoned,
			setup: func(t *testing.T, db *DB, objectID string, versions []string) string {
				if _, err := db.TombstoneObject(ctx, DefaultUserID, objectID, time.Now()); err != nil {
					t.Fatalf("置墓碑失败: %v", err)
				}
				return versions[2]
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := newTestDB(t)
			const objectID = "obj_restore_fail"
			versions := seedObject(t, db, objectID, 3)
			target := c.setup(t, db, objectID, versions)

			if _, _, err := db.RestoreVersion(ctx, DefaultUserID, objectID, target, "", time.Now()); !errors.Is(err, c.want) {
				t.Fatalf("错误 = %v，期望 %v", err, c.want)
			}

			// 无 pin 副作用：所有版本行保持未固定，changelog 无 restore / pin。
			list, err := db.ListVersions(ctx, DefaultUserID, objectID, 0)
			if err != nil {
				t.Fatalf("列版本失败: %v", err)
			}
			for _, v := range list {
				if v.Pinned || !v.PinExpiresAt.IsZero() || v.CheckpointKind != versioning.CheckpointRecent {
					t.Errorf("版本 %s 被失败路径污染：pinned=%v expires=%v kind=%q",
						v.ID, v.Pinned, v.PinExpiresAt, v.CheckpointKind)
				}
			}
			changes, _, err := db.ListChanges(ctx, DefaultUserID, 0, 500)
			if err != nil {
				t.Fatalf("读变更失败: %v", err)
			}
			for _, ch := range changes {
				if ch.Operation == OpRestore || (ch.EntityType == EntityVersion && ch.Operation == OpUpdate) {
					t.Errorf("失败路径写了变更：entity=%s op=%s", ch.EntityType, ch.Operation)
				}
			}
		})
	}
}

// TestExpiredPreRestoreAfterSevenDays 验收项「pre_restore 7 天后按策略降级，不立删」：
//   - tiered：过期的恢复前检查点只要仍被某条保留规则选中就保留，但 kind 降级为
//     该规则的检查点类型；
//   - count：过期的恢复前检查点失去裁剪保护，被保留时同样转成普通检查点。
func TestExpiredPreRestoreAfterSevenDays(t *testing.T) {
	ctx := context.Background()
	now := time.Now()

	t.Run("tiered 降级为命中的规则且不删除", func(t *testing.T) {
		db := newTestDB(t)
		if _, _, err := db.UpsertFolder(ctx, DefaultUserID, FolderInput{
			ID: "fld_guard_tiered", LogicalPath: "/GameSaves/guard", Name: "guard",
			VersionRetention: VersionRetentionTiered,
		}); err != nil {
			t.Fatalf("建 tiered 目录失败: %v", err)
		}
		versions := seedObject(t, db, "obj_guard_tiered", 2)
		pinVersionRow(t, db, versions[0], now.Add(-1*time.Hour)) // 已过期

		if _, _, err := db.PruneVersionsForPolicy(ctx, DefaultUserID, "obj_guard_tiered", now); err != nil {
			t.Fatalf("裁剪失败: %v", err)
		}

		list, err := db.ListVersions(ctx, DefaultUserID, "obj_guard_tiered", 0)
		if err != nil {
			t.Fatalf("列版本失败: %v", err)
		}
		v, ok := findVersionIn(list, versions[0])
		if !ok {
			t.Fatal("过期的恢复前检查点被立即删除，期望按规则保留")
		}
		if v.CheckpointKind != versioning.CheckpointRecent {
			t.Errorf("过期后 checkpoint_kind = %q，期望降级为 %q", v.CheckpointKind, versioning.CheckpointRecent)
		}
	})

	t.Run("count 失去保护且被保留时降级", func(t *testing.T) {
		db := newTestDB(t)
		versions := seedObject(t, db, "obj_guard_count", 7)      // count 保留 5 版：v[0]/v[1] 在窗口外
		pinVersionRow(t, db, versions[1], now.Add(-1*time.Hour)) // 已过期

		if _, _, err := db.PruneVersionsForPolicy(ctx, DefaultUserID, "obj_guard_count", now); err != nil {
			t.Fatalf("裁剪失败: %v", err)
		}

		list, err := db.ListVersions(ctx, DefaultUserID, "obj_guard_count", 0)
		if err != nil {
			t.Fatalf("列版本失败: %v", err)
		}
		if _, ok := findVersionIn(list, versions[1]); ok {
			t.Error("过期的恢复前检查点在 count 目录仍被保护，期望按普通旧版本裁掉")
		}
	})

	t.Run("count 未过期的恢复前检查点不被裁剪", func(t *testing.T) {
		db := newTestDB(t)
		versions := seedObject(t, db, "obj_guard_count_live", 7)
		// 模拟 6 天前的一次恢复留下的检查点：仍在保护期内。
		pinVersionRow(t, db, versions[1], now.Add(24*time.Hour))

		if _, _, err := db.PruneVersionsForPolicy(ctx, DefaultUserID, "obj_guard_count_live", now); err != nil {
			t.Fatalf("裁剪失败: %v", err)
		}

		list, err := db.ListVersions(ctx, DefaultUserID, "obj_guard_count_live", 0)
		if err != nil {
			t.Fatalf("列版本失败: %v", err)
		}
		if _, ok := findVersionIn(list, versions[1]); !ok {
			t.Fatal("保护期内的恢复前检查点被裁剪，撤销将不可用")
		}
	})
}
