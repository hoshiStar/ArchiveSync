// 本文件验证版本裁剪与回收站生命周期的元数据侧语义（任务 #11）。
//
// 三条硬约束：
//  1. 裁剪保留最近 5 个版本，且当前版本永不删除（即使它不在最近 5 个里）。
//  2. 恢复只清墓碑，不动内容（current_version_id / size / content_hash 不变）。
//  3. 回收站清理按「墓碑时间严格早于截止时刻」判定，边界时刻的对象留库。
//
// 全部用真实 SQLite（t.TempDir），不造替身——断言的意义在于 SQL 真的写对了。
package metadata

import (
	"context"
	"errors"
	"testing"
	"time"
)

// seedVersions 造一个对象并连续写入 n 个版本，返回按写入顺序排列的版本 ID。
//
// 每次写入之间等 2ms：版本排序是 `ORDER BY created_at DESC, id DESC`，
// 而 created_at 存的是毫秒时间戳。若连写 7 次落在同一毫秒里，同毫秒的行会退化成
// 按随机版本 ID 排序，「最旧两个被裁」这类断言就会随机失败——那是测试自身的
// 时间分辨率问题，不是被测代码有问题。等 2ms 让时间戳严格递增。
func seedVersions(t *testing.T, db *DB, objectID string, n int) []string {
	t.Helper()
	ctx := context.Background()

	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		_, v, _, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
			ID:          objectID,
			LogicalPath: "/notes/" + objectID + ".txt",
			Name:        objectID + ".txt",
			Size:        int64(10 * (i + 1)),
			ContentHash: "hash-" + string(rune('a'+i)),
		})
		if err != nil {
			t.Fatalf("写入第 %d 个版本失败: %v", i+1, err)
		}
		ids = append(ids, v.ID)
		time.Sleep(2 * time.Millisecond)
	}
	return ids
}

// countVersions 数某对象当前在库的版本行数。
func countVersions(t *testing.T, db *DB, objectID string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM object_versions WHERE object_id = ?`, objectID).Scan(&n); err != nil {
		t.Fatalf("统计版本数失败: %v", err)
	}
	return n
}

// countChanges 数某用户某 operation 的 changelog 条数。
func countChanges(t *testing.T, db *DB, op string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM changelog WHERE user_id = ? AND operation = ?`,
		DefaultUserID, op).Scan(&n); err != nil {
		t.Fatalf("统计 changelog 失败: %v", err)
	}
	return n
}

// TestPruneVersionsKeepsLatestFive 验证 7 个版本裁剪后只剩 5 个，
// 且被裁掉的正是「最旧的那两个」，并给出待删磁盘键、逐版本写 changelog。
func TestPruneVersionsKeepsLatestFive(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	const objectID = "obj_prune"
	ids := seedVersions(t, db, objectID, 7)

	res, err := db.PruneVersions(ctx, DefaultUserID, objectID, 5)
	if err != nil {
		t.Fatalf("裁剪失败: %v", err)
	}
	if len(res.Pruned) != 2 {
		t.Fatalf("裁剪数量 = %d，期望 2（7 个版本保留 5 个）", len(res.Pruned))
	}
	if len(res.Kept) != 5 {
		t.Fatalf("保留数量 = %d，期望 5", len(res.Kept))
	}
	if got := countVersions(t, db, objectID); got != 5 {
		t.Fatalf("库里版本行数 = %d，期望 5", got)
	}

	// 被裁的必须是最早那两个版本（ids[0]、ids[1]），保留的必须是后五个（ids[2..6]）。
	// 注意 ids 是按写入顺序排的：ids[0] 最旧、ids[6] 最新，与库里的 DESC 排序相反。
	prunedIDs := map[string]bool{}
	for _, v := range res.Pruned {
		prunedIDs[v.ID] = true
	}
	for i := 0; i < 2; i++ {
		if !prunedIDs[ids[i]] {
			t.Fatalf("第 %d 个（最旧的）版本没被裁，期望它超出保留窗口被删", i)
		}
	}
	for i := 2; i < 7; i++ {
		if prunedIDs[ids[i]] {
			t.Fatalf("第 %d 个（较新的）版本被裁掉了，期望保留最近 5 个", i)
		}
	}

	// 磁盘键必须交出来，且每个都形如 objects/<object_id>/<version_id>。
	keys := res.PrunedStorageKeys()
	if len(keys) != 2 {
		t.Fatalf("待删磁盘键数量 = %d，期望 2", len(keys))
	}
	for _, k := range keys {
		if k != "objects/"+objectID+"/"+res.Pruned[0].ID && k != "objects/"+objectID+"/"+res.Pruned[1].ID {
			t.Fatalf("待删磁盘键 %q 不是被裁版本对应的键", k)
		}
	}

	// 每个被裁版本各写一条 op=prune（changelog.version_id 是单值列，无法汇总）。
	if got := countChanges(t, db, OpPrune); got != 2 {
		t.Fatalf("op=prune 的 changelog 条数 = %d，期望 2（按版本逐条记）", got)
	}
}

// TestPruneVersionsKeepsCurrentEvenWhenItIsOldest 验证「当前版本永不删除」。
//
// 构造方式：写 7 个版本后，用直接 SQL 把 current_version_id 指回最早那个
// （模拟「恢复到旧版本」这种导致 current 不在最近窗口里的情形），再裁剪。
// 若实现只按窗口取前 5 个而不显式保护 current，这个测试会失败，且对象会失去内容。
func TestPruneVersionsKeepsCurrentEvenWhenItIsOldest(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	const objectID = "obj_prune_current"
	ids := seedVersions(t, db, objectID, 7)

	oldest := ids[0]
	if _, err := db.ExecContext(ctx,
		`UPDATE objects SET current_version_id = ? WHERE id = ? AND user_id = ?`,
		oldest, objectID, DefaultUserID); err != nil {
		t.Fatalf("把 current_version_id 指向最早版本失败: %v", err)
	}

	res, err := db.PruneVersions(ctx, DefaultUserID, objectID, 5)
	if err != nil {
		t.Fatalf("裁剪失败: %v", err)
	}

	// oldest 必须还在：它不在最近 5 个窗口里，但它是 current。
	var alive int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM object_versions WHERE id = ? AND object_id = ?`,
		oldest, objectID).Scan(&alive); err != nil {
		t.Fatalf("查 current 版本失败: %v", err)
	}
	if alive != 1 {
		t.Fatalf("当前版本 %q 被裁掉了——objects.current_version_id 会指向不存在的行", oldest)
	}

	// 保留集应是 5 个窗口版 + 1 个 current = 6 个，裁掉 1 个。
	if got := countVersions(t, db, objectID); got != 6 {
		t.Fatalf("库里版本行数 = %d，期望 6（5 个窗口版 + 当前版本）", got)
	}
	if len(res.Pruned) != 1 {
		t.Fatalf("裁剪数量 = %d，期望 1", len(res.Pruned))
	}
	for _, v := range res.Pruned {
		if v.ID == oldest {
			t.Fatalf("当前版本出现在被裁列表里")
		}
	}
}

// TestPruneVersionsNoOpUnderLimit 验证版本数没超限时不裁剪、也不写 changelog。
func TestPruneVersionsNoOpUnderLimit(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	const objectID = "obj_prune_small"
	seedVersions(t, db, objectID, 3)

	before := countChanges(t, db, OpPrune)
	res, err := db.PruneVersions(ctx, DefaultUserID, objectID, 5)
	if err != nil {
		t.Fatalf("裁剪失败: %v", err)
	}
	if len(res.Pruned) != 0 {
		t.Fatalf("裁剪数量 = %d，期望 0", len(res.Pruned))
	}
	if got := countVersions(t, db, objectID); got != 3 {
		t.Fatalf("版本行数 = %d，期望 3（未超限不该动）", got)
	}
	if after := countChanges(t, db, OpPrune); after != before {
		t.Fatalf("未发生裁剪却写了 changelog: %d -> %d", before, after)
	}
}

// TestPruneVersionsScopedToUser 验证别人裁不了我的对象。
func TestPruneVersionsScopedToUser(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	const objectID = "obj_prune_scope"
	seedVersions(t, db, objectID, 7)

	if err := db.EnsureUser(ctx, "usr_other", "另一个人"); err != nil {
		t.Fatalf("建第二个用户失败: %v", err)
	}
	if _, err := db.PruneVersions(ctx, "usr_other", objectID, 5); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("他人裁剪返回 %v，期望 ErrObjectNotFound", err)
	}
	if got := countVersions(t, db, objectID); got != 7 {
		t.Fatalf("越权裁剪竟然改了数据：版本行数 = %d，期望 7", got)
	}
}

// TestRestoreObjectClearsTombstoneOnly 验证恢复只清墓碑，内容字段一个都不动。
func TestRestoreObjectClearsTombstoneOnly(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	const objectID = "obj_restore"
	_, v, _, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
		ID:          objectID,
		LogicalPath: "/notes/r.txt",
		Name:        "r.txt",
		Size:        4096,
		ContentHash: "hash-restore",
	})
	if err != nil {
		t.Fatalf("写入对象失败: %v", err)
	}

	if _, err := db.TombstoneObject(ctx, DefaultUserID, objectID, time.Now()); err != nil {
		t.Fatalf("置墓碑失败: %v", err)
	}

	restored, err := db.RestoreObject(ctx, DefaultUserID, objectID, time.Now())
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	if restored.Tombstoned() {
		t.Fatalf("恢复后 tombstoned_at 仍有值: %v", restored.TombstonedAt)
	}
	if restored.CurrentVersionID != v.ID {
		t.Fatalf("恢复后 current_version_id = %q，期望仍是 %q（恢复不该回滚内容）", restored.CurrentVersionID, v.ID)
	}
	if restored.Size != 4096 || restored.ContentHash != "hash-restore" {
		t.Fatalf("恢复后 size/hash = %d/%q，期望 4096/hash-restore",
			restored.Size, restored.ContentHash)
	}
	if got := countChanges(t, db, OpRestore); got != 1 {
		t.Fatalf("op=restore 的 changelog 条数 = %d，期望 1", got)
	}

	// 恢复后默认列表里应该又能看到了。
	objs, err := db.ListObjects(ctx, DefaultUserID, "", false)
	if err != nil {
		t.Fatalf("列对象失败: %v", err)
	}
	found := false
	for _, o := range objs {
		if o.ID == objectID {
			found = true
		}
	}
	if !found {
		t.Fatalf("恢复后对象没出现在默认列表里")
	}
}

// TestRestoreObjectRejectsActiveObject 验证未墓碑的对象恢复返 ErrObjectNotTombstoned。
func TestRestoreObjectRejectsActiveObject(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	const objectID = "obj_restore_active"
	if _, _, _, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
		ID:          objectID,
		LogicalPath: "/notes/ra.txt",
		Name:        "ra.txt",
		Size:        1,
		ContentHash: "h",
	}); err != nil {
		t.Fatalf("写入对象失败: %v", err)
	}

	if _, err := db.RestoreObject(ctx, DefaultUserID, objectID, time.Now()); !errors.Is(err, ErrObjectNotTombstoned) {
		t.Fatalf("恢复未墓碑对象返回 %v，期望 ErrObjectNotTombstoned", err)
	}
	if got := countChanges(t, db, OpRestore); got != 0 {
		t.Fatalf("失败的恢复写了 changelog: %d 条", got)
	}
}

// TestRestoreObjectNotFound 验证恢复不存在的对象返 ErrObjectNotFound。
func TestRestoreObjectNotFound(t *testing.T) {
	db := newTestDB(t)
	if _, err := db.RestoreObject(context.Background(), DefaultUserID, "obj_missing", time.Now()); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("恢复不存在对象返回 %v，期望 ErrObjectNotFound", err)
	}
}

// TestPurgeExpiredTombstonesBoundary 验证 30 天边界的两个方向。
//
// 判定用「墓碑时间严格早于 cutoff」：
//   - 早一天（31 天前）→ 删除；
//   - 正好在 cutoff（30 天前）→ 留库；
//   - 晚一天（29 天前）→ 留库。
//
// 三条都是同一个 now 与 retention 下断言，不需要 sleep。
func TestPurgeExpiredTombstonesBoundary(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	now := time.Date(2026, 11, 18, 21, 0, 0, 0, time.UTC)
	retention := 30 * 24 * time.Hour

	type seed struct {
		id           string
		tombstonedAt time.Time
	}
	cases := []seed{
		{"obj_old", now.Add(-31 * 24 * time.Hour)},    // 超出：删
		{"obj_exact", now.Add(-retention)},            // 正好 30 天：留
		{"obj_recent", now.Add(-29 * 24 * time.Hour)}, // 未超：留
	}

	for _, c := range cases {
		if _, _, _, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
			ID:          c.id,
			LogicalPath: "/notes/" + c.id + ".txt",
			Name:        c.id + ".txt",
			Size:        10,
			ContentHash: "h",
		}); err != nil {
			t.Fatalf("写入 %s 失败: %v", c.id, err)
		}
		if _, err := db.TombstoneObject(ctx, DefaultUserID, c.id, c.tombstonedAt); err != nil {
			t.Fatalf("给 %s 置墓碑失败: %v", c.id, err)
		}
	}

	// 先只数：应该只有 obj_old 一个候选。
	n, err := db.CountExpiredTombstones(ctx, DefaultUserID, now, retention)
	if err != nil {
		t.Fatalf("统计过期墓碑失败: %v", err)
	}
	if n != 1 {
		t.Fatalf("过期墓碑数 = %d，期望 1（只有严格早于截止时刻那个）", n)
	}

	purged, err := db.PurgeExpiredTombstones(ctx, DefaultUserID, now, retention)
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if len(purged) != 1 || purged[0].ObjectID != "obj_old" {
		t.Fatalf("被清理的是 %v，期望只有 obj_old", purged)
	}

	// 边界两侧必须都还在。
	for _, id := range []string{"obj_exact", "obj_recent"} {
		var alive int
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM objects WHERE id = ?`, id).Scan(&alive); err != nil {
			t.Fatalf("查 %s 失败: %v", id, err)
		}
		if alive != 1 {
			t.Fatalf("%s 被清理了，期望留库（墓碑时间未严格早于截止时刻）", id)
		}
	}

	if got := countChanges(t, db, OpPurge); got != 1 {
		t.Fatalf("op=purge 的 changelog 条数 = %d，期望 1", got)
	}
}

// TestPurgeExpiredTombstonesCascadesVersions 验证清理会连版本一起消失，
// 并把每个版本的磁盘键交出来——否则磁盘上的内容文件永远没人删。
func TestPurgeExpiredTombstonesCascadesVersions(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	const objectID = "obj_purge_cascade"
	ids := seedVersions(t, db, objectID, 3)

	now := time.Date(2026, 11, 18, 21, 0, 0, 0, time.UTC)
	if _, err := db.TombstoneObject(ctx, DefaultUserID, objectID, now.Add(-40*24*time.Hour)); err != nil {
		t.Fatalf("置墓碑失败: %v", err)
	}

	purged, err := db.PurgeExpiredTombstones(ctx, DefaultUserID, now, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if len(purged) != 1 {
		t.Fatalf("清理对象数 = %d，期望 1", len(purged))
	}
	if len(purged[0].Versions) != 3 {
		t.Fatalf("交出的版本数 = %d，期望 3", len(purged[0].Versions))
	}
	keys := purged[0].PurgedStorageKeys()
	if len(keys) != 3 {
		t.Fatalf("待删磁盘键数 = %d，期望 3", len(keys))
	}
	want := map[string]bool{}
	for _, id := range ids {
		want["objects/"+objectID+"/"+id] = true
	}
	for _, k := range keys {
		if !want[k] {
			t.Fatalf("待删磁盘键 %q 不属于该对象的版本", k)
		}
	}

	// objects 与 object_versions 都必须清干净（后者靠 ON DELETE CASCADE）。
	if got := countVersions(t, db, objectID); got != 0 {
		t.Fatalf("清理后版本行数 = %d，期望 0（外键 CASCADE 没生效？）", got)
	}
	var alive int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM objects WHERE id = ?`, objectID).Scan(&alive); err != nil {
		t.Fatalf("查对象失败: %v", err)
	}
	if alive != 0 {
		t.Fatalf("清理后 objects 行还在，期望物理删除")
	}
}

// TestPurgeExpiredTombstonesEmpty 验证没有过期墓碑时返回空且不写 changelog。
func TestPurgeExpiredTombstonesEmpty(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	purged, err := db.PurgeExpiredTombstones(ctx, DefaultUserID, time.Now(), 30*24*time.Hour)
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if len(purged) != 0 {
		t.Fatalf("空库清理返回 %d 个对象，期望 0", len(purged))
	}
	if got := countChanges(t, db, OpPurge); got != 0 {
		t.Fatalf("空库清理写了 %d 条 changelog", got)
	}
}
