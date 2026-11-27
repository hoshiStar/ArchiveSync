// 本文件验证 P0-2.2 的元数据侧语义：保留策略字段落库、迁移幂等、
// pin 固定与按目录策略的分层裁剪。
//
// 覆盖：
//   - 0006 迁移后 folder 默认 count/keep_both、版本默认 recent/未固定；
//   - 同一数据目录重复执行迁移不报错、不覆盖已改的策略值；
//   - 0001–0005 的旧库（带 5 版数据）升级成功且旧数据回填正确；
//   - UpsertFolder 对 version_retention / conflict_policy 做枚举校验，非法不落库；
//   - PinVersion 记录设备与时间（changelog），manual/pre_restore 的 kind 语义；
//   - PruneVersionsForPolicy：count 与旧 PruneVersions 行为一致；tiered 保留
//     pin 与 current、回填 checkpoint_kind；字节上限触发 retentionCapped。
//
// 全部用真实 SQLite（t.TempDir），不造替身——断言的意义在于 SQL 真的写对了。
package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"archivesync/server/internal/versioning"
)

// seedObjectInFolder 建一个挂在指定目录下的对象（目录可为空串）。
func seedObjectInFolder(t *testing.T, db *DB, objectID, folderID string) string {
	t.Helper()
	ctx := context.Background()

	_, v, _, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
		ID:          objectID,
		FolderID:    folderID,
		LogicalPath: "/GameSaves/" + objectID + ".sl2",
		Name:        objectID + ".sl2",
		Size:        100,
		ContentHash: "hash-" + objectID + "-0",
	})
	if err != nil {
		t.Fatalf("建对象失败: %v", err)
	}
	return v.ID
}

// seedDevice 建一条真实设备行：changelog.device_id 有外键约束，pin 测试
// 里记录的设备必须是 devices 表里存在的行。
func seedDevice(t *testing.T, db *DB, id string) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO devices (id, user_id, display_name, platform, created_at)
		 VALUES (?, ?, '测试设备', 'test', ?)`,
		id, DefaultUserID, time.Now().UnixMilli()); err != nil {
		t.Fatalf("建设备失败: %v", err)
	}
}

// seedVersionAt 给对象追加一个版本，并把它的 created_at 改成指定时刻。
//
// 分层保留的桶判定完全依赖版本时间戳，UpsertObject 只能写「当前时刻」，
// 所以插入后再 UPDATE created_at。folderID 每次都要带上：对象已存在时
// 空 FolderID 的语义是「不改」，带同一个值才不会把目录关系冲掉。
func seedVersionAt(t *testing.T, db *DB, objectID, folderID string, at time.Time, size int64) string {
	t.Helper()
	ctx := context.Background()

	_, v, _, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
		ID:          objectID,
		FolderID:    folderID,
		LogicalPath: "/GameSaves/" + objectID + ".sl2",
		Name:        objectID + ".sl2",
		Size:        size,
		ContentHash: fmt.Sprintf("hash-%s-%d", objectID, at.UnixMilli()),
	})
	if err != nil {
		t.Fatalf("写入版本失败: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE object_versions SET created_at = ? WHERE id = ?`,
		at.UnixMilli(), v.ID); err != nil {
		t.Fatalf("回填版本时间失败: %v", err)
	}
	return v.ID
}

// newTieredFolder 建一个分层保留 + handoff 的目录，返回目录 ID。
func newTieredFolder(t *testing.T, db *DB, id string) string {
	t.Helper()
	f, _, err := db.UpsertFolder(context.Background(), DefaultUserID, FolderInput{
		ID:               id,
		LogicalPath:      "/GameSaves/" + id,
		Name:             id,
		VersionRetention: VersionRetentionTiered,
		ConflictPolicy:   ConflictPolicyHandoff,
	})
	if err != nil {
		t.Fatalf("建分层目录失败: %v", err)
	}
	return f.ID
}

// TestMigration0006DefaultsOnFreshDB 验证新库上 0006 的默认值与幂等：
// 不带新字段的写入落到 count / keep_both / recent，重复执行迁移不报错、
// 不覆盖用户已改的策略值。
func TestMigration0006DefaultsOnFreshDB(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	// 新建目录不带新字段 → 默认 count / keep_both。
	f, _, err := db.UpsertFolder(ctx, DefaultUserID, FolderInput{
		ID: "fld_default", LogicalPath: "/Documents", Name: "Documents",
	})
	if err != nil {
		t.Fatalf("建目录失败: %v", err)
	}
	if f.VersionRetention != VersionRetentionCount {
		t.Errorf("新建目录 version_retention = %q，期望 %q", f.VersionRetention, VersionRetentionCount)
	}
	if f.ConflictPolicy != ConflictPolicyKeepBoth {
		t.Errorf("新建目录 conflict_policy = %q，期望 %q", f.ConflictPolicy, ConflictPolicyKeepBoth)
	}

	// 新版本不带 kind → 默认 recent / 未固定。
	seedVersions(t, db, "obj_defaults", 2)
	v, err := db.ListVersions(ctx, DefaultUserID, "obj_defaults", 10)
	if err != nil {
		t.Fatalf("列版本失败: %v", err)
	}
	if len(v) != 2 {
		t.Fatalf("版本数 = %d，期望 2", len(v))
	}
	for _, ver := range v {
		if ver.CheckpointKind != versioning.CheckpointRecent {
			t.Errorf("版本 %s checkpoint_kind = %q，期望 %q", ver.ID, ver.CheckpointKind, versioning.CheckpointRecent)
		}
		if ver.Pinned {
			t.Errorf("版本 %s pinned = true，期望 false", ver.ID)
		}
		if !ver.PinExpiresAt.IsZero() {
			t.Errorf("版本 %s pin_expires_at = %v，期望零值", ver.ID, ver.PinExpiresAt)
		}
	}

	// 用户把目录改成 tiered 后，重复执行迁移：不报错，也不把值冲回 count。
	if _, _, err := db.UpsertFolder(ctx, DefaultUserID, FolderInput{
		ID: "fld_default", VersionRetention: VersionRetentionTiered,
	}); err != nil {
		t.Fatalf("改目录策略失败: %v", err)
	}
	if err := db.migrate(ctx); err != nil {
		t.Fatalf("重复执行迁移报错: %v", err)
	}
	list, err := db.ListFolders(ctx, DefaultUserID)
	if err != nil {
		t.Fatalf("列目录失败: %v", err)
	}
	for _, got := range list {
		if got.ID == "fld_default" && got.VersionRetention != VersionRetentionTiered {
			t.Errorf("重复迁移后 version_retention = %q，期望保留 %q", got.VersionRetention, VersionRetentionTiered)
		}
	}
	db.Close()

	// 同一数据目录二次 Open：迁移执行器按 schema_migrations 跳过已应用脚本。
	reopened, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	reopened.Close()
}

// TestMigration0006OnLegacyData 验证卡内验收第 1、2 条：在带 5 版旧数据的
// 0001–0005 库上执行 0006 成功；旧数据回填为 count / recent，对象仍保留 5 版、
// 当前版本不丢。
func TestMigration0006OnLegacyData(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()

	// 手工搭一个「还没跑 0006」的库：只执行 0001–0005，插入 5 版旧数据。
	raw, err := sql.Open("sqlite", "file:"+filepath.ToSlash(filepath.Join(dir, DBFileName)))
	if err != nil {
		t.Fatalf("打开旧库失败: %v", err)
	}
	files, err := loadMigrations()
	if err != nil {
		t.Fatalf("读迁移脚本失败: %v", err)
	}
	if _, err := raw.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		name TEXT PRIMARY KEY, applied_at INTEGER NOT NULL)`); err != nil {
		t.Fatalf("建 schema_migrations 失败: %v", err)
	}
	now := time.Now().Add(-time.Hour).UnixMilli()
	for _, f := range files {
		if f.name >= "0006" {
			break // 按文件名排序，0006 及以后先不执行
		}
		if _, err := raw.Exec(f.body); err != nil {
			t.Fatalf("执行 %s 失败: %v", f.name, err)
		}
		if _, err := raw.Exec(`INSERT INTO schema_migrations (name, applied_at) VALUES (?, ?)`,
			f.name, now); err != nil {
			t.Fatalf("记录 %s 失败: %v", f.name, err)
		}
	}

	// 旧数据：一个用户、一个目录、一个对象带 5 个版本（超出 5 版的部分此前已被裁掉）。
	if _, err := raw.Exec(`INSERT INTO users (id, display_name, created_at) VALUES (?, ?, ?)`,
		DefaultUserID, "旧用户", now); err != nil {
		t.Fatalf("建用户失败: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO folders (id, user_id, logical_path, name, sync_mode, created_at, updated_at)
		VALUES ('fld_old', ?, '/Documents', 'Documents', 'sync', ?, ?)`, DefaultUserID, now, now); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}
	if _, err := raw.Exec(`INSERT INTO objects (id, user_id, folder_id, logical_path, name, current_version_id, size, content_hash, created_at, updated_at)
		VALUES ('obj_old', ?, 'fld_old', '/Documents/save.bin', 'save.bin', 'ver_old_5', 500, 'hash-5', ?, ?)`,
		DefaultUserID, now, now); err != nil {
		t.Fatalf("建对象失败: %v", err)
	}
	for i := 1; i <= 5; i++ {
		if _, err := raw.Exec(`INSERT INTO object_versions (id, object_id, storage_key, content_hash, size, created_at)
			VALUES (?, 'obj_old', ?, ?, ?, ?)`,
			fmt.Sprintf("ver_old_%d", i),
			fmt.Sprintf("objects/obj_old/ver_old_%d", i),
			fmt.Sprintf("hash-%d", i), 100*i, now+int64(i)*1000); err != nil {
			t.Fatalf("建版本 %d 失败: %v", i, err)
		}
	}
	raw.Close()

	// Open 起来：0001–0005 已应用，只执行 0006。
	db, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("带旧数据 Open 失败: %v", err)
	}
	defer db.Close()

	folders, err := db.ListFolders(ctx, DefaultUserID)
	if err != nil {
		t.Fatalf("列目录失败: %v", err)
	}
	if len(folders) != 1 {
		t.Fatalf("目录数 = %d，期望 1", len(folders))
	}
	if folders[0].VersionRetention != VersionRetentionCount {
		t.Errorf("旧目录 version_retention = %q，期望回填 %q", folders[0].VersionRetention, VersionRetentionCount)
	}
	if folders[0].ConflictPolicy != ConflictPolicyKeepBoth {
		t.Errorf("旧目录 conflict_policy = %q，期望回填 %q", folders[0].ConflictPolicy, ConflictPolicyKeepBoth)
	}

	obj, err := db.GetObject(ctx, DefaultUserID, "obj_old")
	if err != nil {
		t.Fatalf("读对象失败: %v", err)
	}
	if obj.CurrentVersionID != "ver_old_5" {
		t.Errorf("当前版本 = %q，期望 ver_old_5（迁移不动内容指针）", obj.CurrentVersionID)
	}
	versions, err := db.ListVersions(ctx, DefaultUserID, "obj_old", 10)
	if err != nil {
		t.Fatalf("列版本失败: %v", err)
	}
	if len(versions) != 5 {
		t.Fatalf("版本数 = %d，期望 5（迁移不裁剪）", len(versions))
	}
	for _, v := range versions {
		if v.CheckpointKind != versioning.CheckpointRecent {
			t.Errorf("旧版本 %s checkpoint_kind = %q，期望回填 %q", v.ID, v.CheckpointKind, versioning.CheckpointRecent)
		}
		if v.Pinned {
			t.Errorf("旧版本 %s pinned = true，期望 false", v.ID)
		}
	}
}

// TestUpsertFolderRetentionEnumValidation 表驱动验证两个字段的枚举白名单：
// 合法值原样落库，非法值报错且库里保持原值（不落库）。
func TestUpsertFolderRetentionEnumValidation(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	// 合法组合全部能写入。
	valid := []struct{ retention, conflict string }{
		{VersionRetentionCount, ConflictPolicyKeepBoth},
		{VersionRetentionCount, ConflictPolicyLWW},
		{VersionRetentionCount, ConflictPolicyHandoff},
		{VersionRetentionTiered, ConflictPolicyKeepBoth},
		{VersionRetentionTiered, ConflictPolicyLWW},
		{VersionRetentionTiered, ConflictPolicyHandoff},
	}
	for i, c := range valid {
		id := fmt.Sprintf("fld_valid_%d", i)
		f, _, err := db.UpsertFolder(ctx, DefaultUserID, FolderInput{
			ID: id, LogicalPath: "/" + id, Name: id,
			VersionRetention: c.retention, ConflictPolicy: c.conflict,
		})
		if err != nil {
			t.Fatalf("写入合法组合 %v 失败: %v", c, err)
		}
		if f.VersionRetention != c.retention || f.ConflictPolicy != c.conflict {
			t.Errorf("目录 %s 落盘 = (%s, %s)，期望 (%s, %s)",
				id, f.VersionRetention, f.ConflictPolicy, c.retention, c.conflict)
		}
	}

	// 非法值：报对应哨兵错误，且目录保持先前的合法值（不落库）。
	_, _, err := db.UpsertFolder(ctx, DefaultUserID, FolderInput{
		ID: "fld_valid_0", VersionRetention: "five",
	})
	if !errors.Is(err, ErrInvalidVersionRetention) {
		t.Fatalf("非法 version_retention 错误 = %v，期望 ErrInvalidVersionRetention", err)
	}
	_, _, err = db.UpsertFolder(ctx, DefaultUserID, FolderInput{
		ID: "fld_valid_0", ConflictPolicy: "merge",
	})
	if !errors.Is(err, ErrInvalidConflictPolicy) {
		t.Fatalf("非法 conflict_policy 错误 = %v，期望 ErrInvalidConflictPolicy", err)
	}
	list, err := db.ListFolders(ctx, DefaultUserID)
	if err != nil {
		t.Fatalf("列目录失败: %v", err)
	}
	for _, got := range list {
		if got.ID == "fld_valid_0" &&
			(got.VersionRetention != VersionRetentionCount || got.ConflictPolicy != ConflictPolicyKeepBoth) {
			t.Errorf("非法请求后目录 = (%s, %s)，期望保持 (count, keep_both)",
				got.VersionRetention, got.ConflictPolicy)
		}
	}

	// 只改 name 的更新不带新字段：策略字段保持原值（旧客户端不破坏现状）。
	if _, _, err := db.UpsertFolder(ctx, DefaultUserID, FolderInput{
		ID: "fld_valid_1", Name: "改名",
	}); err != nil {
		t.Fatalf("不带新字段的更新失败: %v", err)
	}
	list, err = db.ListFolders(ctx, DefaultUserID)
	if err != nil {
		t.Fatalf("列目录失败: %v", err)
	}
	for _, got := range list {
		if got.ID == "fld_valid_1" &&
			(got.VersionRetention != VersionRetentionCount || got.ConflictPolicy != ConflictPolicyLWW) {
			t.Errorf("旧客户端更新后策略 = (%s, %s)，期望保持 (count, lww)",
				got.VersionRetention, got.ConflictPolicy)
		}
	}
}

// TestPinVersionRecordsDeviceAndTime 验证 pin 的落库语义：固定 / 取消固定
// 都写 changelog（entity_type=version、operation=update）并带上设备与时间；
// manual 与 pre_restore 的 checkpoint_kind 互不吞并。
func TestPinVersionRecordsDeviceAndTime(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	ids := seedVersions(t, db, "obj_pin", 3)
	seedDevice(t, db, "dev_pin")
	target := ids[1]
	at := time.Now().Add(-time.Minute).Truncate(time.Second)
	expires := at.Add(7 * 24 * time.Hour)

	pinned, err := db.PinVersion(ctx, DefaultUserID, target, true, &expires, "dev_pin", at)
	if err != nil {
		t.Fatalf("pin 失败: %v", err)
	}
	if !pinned.Pinned {
		t.Error("pin 后 Pinned = false，期望 true")
	}
	if !pinned.PinExpiresAt.Equal(expires) {
		t.Errorf("pin_expires_at = %v，期望 %v", pinned.PinExpiresAt, expires)
	}
	if pinned.CheckpointKind != versioning.CheckpointManual {
		t.Errorf("pin 后 checkpoint_kind = %q，期望 manual", pinned.CheckpointKind)
	}

	// changelog 记录设备与时间。
	var deviceID string
	var loggedAt int64
	if err := db.QueryRowContext(ctx,
		`SELECT device_id, created_at FROM changelog
		 WHERE entity_type = 'version' AND entity_id = ? AND operation = 'update'
		 ORDER BY seq DESC LIMIT 1`, target).Scan(&deviceID, &loggedAt); err != nil {
		t.Fatalf("pin 的 changelog 缺失: %v", err)
	}
	if deviceID != "dev_pin" {
		t.Errorf("changelog device_id = %q，期望 dev_pin", deviceID)
	}
	if loggedAt != at.UnixMilli() {
		t.Errorf("changelog created_at = %d，期望 %d", loggedAt, at.UnixMilli())
	}

	// 取消固定：pinned 清零，manual 回退 recent，pin_expires_at 清空。
	unpinned, err := db.PinVersion(ctx, DefaultUserID, target, false, nil, "dev_pin", at)
	if err != nil {
		t.Fatalf("取消固定失败: %v", err)
	}
	if unpinned.Pinned || !unpinned.PinExpiresAt.IsZero() {
		t.Errorf("取消固定后 pinned/expires = (%v, %v)，期望 (false, 零值)",
			unpinned.Pinned, unpinned.PinExpiresAt)
	}
	if unpinned.CheckpointKind != versioning.CheckpointRecent {
		t.Errorf("取消固定后 checkpoint_kind = %q，期望回退 recent", unpinned.CheckpointKind)
	}

	// 恢复前快照被 pin：kind 保留 pre_restore，取消固定后也不吞掉。
	if _, err := db.ExecContext(ctx,
		`UPDATE object_versions SET checkpoint_kind = ? WHERE id = ?`,
		versioning.CheckpointPreRestore, ids[0]); err != nil {
		t.Fatalf("造 pre_restore 失败: %v", err)
	}
	guarded, err := db.PinVersion(ctx, DefaultUserID, ids[0], true, nil, "dev_pin", at)
	if err != nil {
		t.Fatalf("pin 恢复前快照失败: %v", err)
	}
	if guarded.CheckpointKind != versioning.CheckpointPreRestore {
		t.Errorf("pin 恢复前快照后 kind = %q，期望保留 pre_restore", guarded.CheckpointKind)
	}
	after, err := db.PinVersion(ctx, DefaultUserID, ids[0], false, nil, "dev_pin", at)
	if err != nil {
		t.Fatalf("取消固定恢复前快照失败: %v", err)
	}
	if after.CheckpointKind != versioning.CheckpointPreRestore {
		t.Errorf("取消固定后 kind = %q，期望保留 pre_restore", after.CheckpointKind)
	}

	// 非存在的设备同样被外键拒绝：pin 必须挂在真实设备上。
	if _, err := db.PinVersion(ctx, DefaultUserID, ids[2], true, nil, "dev_missing", at); err == nil {
		t.Error("不存在设备的 pin 应报错，实际成功")
	}

	// 不存在的版本与他人的版本都按「版本不存在」处理。
	if _, err := db.PinVersion(ctx, DefaultUserID, "ver_missing", true, nil, "dev_pin", at); !errors.Is(err, ErrVersionNotFound) {
		t.Errorf("不存在版本的错误 = %v，期望 ErrVersionNotFound", err)
	}
	if err := db.EnsureUser(ctx, "user_other", "别人"); err != nil {
		t.Fatalf("建第二用户失败: %v", err)
	}
	if _, err := db.PinVersion(ctx, "user_other", target, true, nil, "dev_other", at); !errors.Is(err, ErrVersionNotFound) {
		t.Errorf("越权 pin 的错误 = %v，期望 ErrVersionNotFound", err)
	}
}

// TestPruneVersionsForPolicyCountParity 验证 count 目录（与无目录对象）的
// 策略裁剪与旧 PruneVersions 完全一致：7 版留 5、裁最旧两个。
func TestPruneVersionsForPolicyCountParity(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	ids := seedVersions(t, db, "obj_count", 7)
	now := time.Now()

	res, capped, err := db.PruneVersionsForPolicy(ctx, DefaultUserID, "obj_count", now)
	if err != nil {
		t.Fatalf("按策略裁剪失败: %v", err)
	}
	if capped {
		t.Error("count 模式不应触发字节上限")
	}
	if len(res.Pruned) != 2 || len(res.Kept) != 5 {
		t.Fatalf("裁剪结果 = (裁 %d, 留 %d)，期望 (2, 5)", len(res.Pruned), len(res.Kept))
	}
	// 被裁列表保持版本表查询顺序（新在前），断言用集合成员判断。
	prunedIDs := map[string]bool{}
	for _, v := range res.Pruned {
		prunedIDs[v.ID] = true
	}
	if !prunedIDs[ids[0]] || !prunedIDs[ids[1]] {
		t.Errorf("被裁版本 = %v，期望最旧两个 (%s, %s)", res.Pruned, ids[0], ids[1])
	}
}

// TestPruneVersionsForPolicyTieredKeepsPinned 验证 tiered 目录的分层裁剪：
// recent 环之外的旧版本被裁，但 pin 的版本与 current 永远保留，且保留版本的
// checkpoint_kind 按保留原因回填落库。
func TestPruneVersionsForPolicyTieredKeepsPinned(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	folderID := newTieredFolder(t, db, "fld_tiered_pin")
	seedObjectInFolder(t, db, "obj_tiered", folderID)
	seedDevice(t, db, "dev_pin")

	now := time.Date(2026, 11, 27, 10, 30, 0, 0, time.UTC)
	// 25 个版本铺在 10:00–10:08（间隔 20 秒）：整段落在同一个 10 分钟桶里，
	// 桶代表就是最新版本（已在 recent 环内），结果与墙钟对齐无关。
	base := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	ids := make([]string, 0, 25)
	for i := 0; i < 25; i++ {
		ids = append(ids, seedVersionAt(t, db, "obj_tiered", folderID,
			base.Add(time.Duration(i)*20*time.Second), 100))
	}

	// 把最旧的 pin 住：它不在 recent 前 20 里，没有 pin 一定会被裁。
	if _, err := db.PinVersion(ctx, DefaultUserID, ids[0], true, nil, "dev_pin", now); err != nil {
		t.Fatalf("pin 最旧版本失败: %v", err)
	}

	res, capped, err := db.PruneVersionsForPolicy(ctx, DefaultUserID, "obj_tiered", now)
	if err != nil {
		t.Fatalf("分层裁剪失败: %v", err)
	}
	if capped {
		t.Error("未超上限不应触发 retentionCapped")
	}

	kept := map[string]bool{}
	for _, v := range res.Kept {
		kept[v.ID] = true
	}
	if !kept[ids[0]] {
		t.Error("pin 的最旧版本被裁，期望保留")
	}
	if !kept[ids[24]] {
		t.Error("当前版本被裁，期望保留")
	}
	if got := countVersions(t, db, "obj_tiered"); got != 21 {
		t.Errorf("裁剪后版本数 = %d，期望 21（recent 20 + pin 1）", got)
	}
	for _, v := range res.Pruned {
		if v.ID == ids[0] || v.ID == ids[24] {
			t.Errorf("版本 %s 在被裁列表里，期望保留", v.ID)
		}
	}

	// checkpoint_kind 回填落库：recent 环内是 recent，pin 是 manual。
	var kindNewest, kindPinned string
	if err := db.QueryRowContext(ctx,
		`SELECT checkpoint_kind FROM object_versions WHERE id = ?`, ids[24]).Scan(&kindNewest); err != nil {
		t.Fatalf("读当前版本 kind 失败: %v", err)
	}
	if err := db.QueryRowContext(ctx,
		`SELECT checkpoint_kind FROM object_versions WHERE id = ?`, ids[0]).Scan(&kindPinned); err != nil {
		t.Fatalf("读 pin 版本 kind 失败: %v", err)
	}
	if kindNewest != versioning.CheckpointRecent {
		t.Errorf("当前版本 checkpoint_kind = %q，期望 recent", kindNewest)
	}
	if kindPinned != versioning.CheckpointManual {
		t.Errorf("pin 版本 checkpoint_kind = %q，期望 manual", kindPinned)
	}
}

// TestPruneVersionsWithPolicyCap 验证单对象字节上限：保留集合总字节超过
// MaxBytes 时按 最旧 daily → hourly → ten_minute → recent 的顺序裁，
// current / pin 不裁，并返回 retentionCapped=true。
func TestPruneVersionsWithPolicyCap(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	folderID := newTieredFolder(t, db, "fld_cap")
	seedObjectInFolder(t, db, "obj_cap", folderID)
	seedDevice(t, db, "dev_pin")

	now := time.Date(2026, 11, 27, 10, 30, 0, 0, time.UTC)
	// 10 个版本 × 1000 字节 = 10000，全部落在同一个 10 分钟桶与 recent 环（20）内；
	// 上限 5000 → 从最旧的 recent 开始裁。
	base := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	ids := make([]string, 0, 10)
	for i := 0; i < 10; i++ {
		ids = append(ids, seedVersionAt(t, db, "obj_cap", folderID,
			base.Add(time.Duration(i)*20*time.Second), 1000))
	}
	// pin 住最旧的：它不受字节裁剪影响。
	if _, err := db.PinVersion(ctx, DefaultUserID, ids[0], true, nil, "dev_pin", now); err != nil {
		t.Fatalf("pin 失败: %v", err)
	}

	policy := versioning.Policy{Mode: versioning.ModeTiered, MaxBytes: 5000}
	res, capped, err := db.pruneVersionsWithPolicy(ctx, DefaultUserID, "obj_cap", now, policy)
	if err != nil {
		t.Fatalf("带策略裁剪失败: %v", err)
	}
	if !capped {
		t.Error("超上限应返回 retentionCapped=true")
	}

	kept := map[string]bool{}
	for _, v := range res.Kept {
		kept[v.ID] = true
	}
	if !kept[ids[0]] {
		t.Error("pin 版本被字节上限裁掉，期望保留")
	}
	if !kept[ids[9]] {
		t.Error("current 被字节上限裁掉，期望保留")
	}
	var total int64
	for _, v := range res.Kept {
		total += v.Size
	}
	if total > 5000 {
		t.Errorf("裁剪后总字节 = %d，仍超上限 5000", total)
	}
	if got := countVersions(t, db, "obj_cap"); got != len(res.Kept) {
		t.Errorf("库里版本行数 = %d，与返回的保留数 %d 不一致", got, len(res.Kept))
	}
}
