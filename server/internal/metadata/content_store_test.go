// 本文件验证元数据落盘的四条硬约束（任务 #4）：
//
//  1. folders.sync_mode 三态：合法值原样落盘，非法值被拒且不写库。
//  2. objects 删除是逻辑删除：tombstoned_at 有值、行还在、默认查询看不到。
//  3. 每次内容变化追加一条 object_versions，objects.current_version_id 跟着走。
//  4. changelog.seq 单调不复用，since 增量只返回新变更。
//
// 全部用真实 SQLite（t.TempDir），不造替身——这些断言的意义就在于验证 SQL 真的写对了。
package metadata

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

// newTestDB 打开一个临时库并建好用户。
func newTestDB(t *testing.T) *DB {
	t.Helper()

	db, err := Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("打开元数据库失败: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if err := db.EnsureUser(context.Background(), DefaultUserID, "测试用户"); err != nil {
		t.Fatalf("建用户失败: %v", err)
	}
	return db
}

// TestFolderSyncModeThreeStates 验证三态都能写入，非法值被拒且库里没变化。
func TestFolderSyncModeThreeStates(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	for _, mode := range []string{SyncModeInherit, SyncModeSync, SyncModeLocalOnly} {
		t.Run(mode, func(t *testing.T) {
			id := "fld_" + mode
			f, created, err := db.UpsertFolder(ctx, DefaultUserID, FolderInput{
				ID:          id,
				LogicalPath: "/" + mode,
				Name:        mode,
				SyncMode:    mode,
			})
			if err != nil {
				t.Fatalf("写入 sync_mode=%s 失败: %v", mode, err)
			}
			if !created {
				t.Fatalf("首次写入 sync_mode=%s 时 created = false，期望 true", mode)
			}
			if f.SyncMode != mode {
				t.Fatalf("落盘 sync_mode = %q，期望 %q", f.SyncMode, mode)
			}

			// 从库里重读一遍，确认不是只改了内存里的结构体。
			list, err := db.ListFolders(ctx, DefaultUserID)
			if err != nil {
				t.Fatalf("列文件夹失败: %v", err)
			}
			var got string
			for _, item := range list {
				if item.ID == id {
					got = item.SyncMode
				}
			}
			if got != mode {
				t.Fatalf("重读 sync_mode = %q，期望 %q", got, mode)
			}
		})
	}

	// 非法值必须被拒，且不能悄悄回落成 inherit。
	_, _, err := db.UpsertFolder(ctx, DefaultUserID, FolderInput{
		ID:          "fld_bad",
		LogicalPath: "/bad",
		Name:        "bad",
		SyncMode:    "sometimes",
	})
	if !errors.Is(err, ErrInvalidSyncMode) {
		t.Fatalf("非法 sync_mode 的错误 = %v，期望 ErrInvalidSyncMode", err)
	}

	list, err := db.ListFolders(ctx, DefaultUserID)
	if err != nil {
		t.Fatalf("列文件夹失败: %v", err)
	}
	for _, item := range list {
		if item.ID == "fld_bad" {
			t.Fatalf("非法 sync_mode 的文件夹不应落库，但查到了 %+v", item)
		}
	}
}

// TestFolderUpdateIsIdempotent 验证重复提交相同状态不产生多余 changelog。
//
// 客户端重试、或「打开设置页再关掉」这类操作不该在增量流里制造噪音，
// 否则客户端会被无用变更反复唤醒。
func TestFolderUpdateIsIdempotent(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	in := FolderInput{ID: "fld_a", LogicalPath: "/a", Name: "a", SyncMode: SyncModeSync}
	if _, _, err := db.UpsertFolder(ctx, DefaultUserID, in); err != nil {
		t.Fatalf("首次写入失败: %v", err)
	}

	_, changes, err := db.ListChanges(ctx, DefaultUserID, 0, 0)
	if err != nil {
		t.Fatalf("读变更失败: %v", err)
	}
	if changes != 1 {
		t.Fatalf("创建文件夹后变更数 = %d，期望 1", changes)
	}

	// 完全相同的内容再写一次。
	_, created, err := db.UpsertFolder(ctx, DefaultUserID, in)
	if err != nil {
		t.Fatalf("重复写入失败: %v", err)
	}
	if created {
		t.Fatalf("重复写入时 created = true，期望 false")
	}

	_, changes, err = db.ListChanges(ctx, DefaultUserID, 0, 0)
	if err != nil {
		t.Fatalf("读变更失败: %v", err)
	}
	if changes != 1 {
		t.Fatalf("幂等重复提交后变更数 = %d，期望仍是 1（不该写新记录）", changes)
	}

	// 真正改了值才应该产生新变更。
	in.SyncMode = SyncModeLocalOnly
	if _, _, err := db.UpsertFolder(ctx, DefaultUserID, in); err != nil {
		t.Fatalf("更新 sync_mode 失败: %v", err)
	}
	_, changes, err = db.ListChanges(ctx, DefaultUserID, 0, 0)
	if err != nil {
		t.Fatalf("读变更失败: %v", err)
	}
	if changes != 2 {
		t.Fatalf("改 sync_mode 后变更数 = %d，期望 2", changes)
	}
}

// TestObjectTombstoneIsLogicalDelete 验证墓碑：行还在、时间落了盘、默认查不到。
func TestObjectTombstoneIsLogicalDelete(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	obj, _, created, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
		ID:          "obj_1",
		LogicalPath: "/docs/report.pdf",
		Name:        "report.pdf",
		Size:        1024,
		ContentHash: "hash-v1",
	})
	if err != nil {
		t.Fatalf("写入对象失败: %v", err)
	}
	if !created {
		t.Fatalf("首次写入对象时 created = false，期望 true")
	}

	// 未删除时默认可见。
	visible, err := db.ListObjects(ctx, DefaultUserID, "", false)
	if err != nil {
		t.Fatalf("列对象失败: %v", err)
	}
	if len(visible) != 1 {
		t.Fatalf("未删除时对象数 = %d，期望 1", len(visible))
	}

	at := time.Now()
	gone, err := db.TombstoneObject(ctx, DefaultUserID, obj.ID, at)
	if err != nil {
		t.Fatalf("置墓碑失败: %v", err)
	}
	if !gone.Tombstoned() {
		t.Fatalf("置墓碑后 Tombstoned() = false，期望 true")
	}
	if gone.TombstonedAt.IsZero() {
		t.Fatalf("置墓碑后 TombstonedAt 是零值，期望有删除时间")
	}

	// 默认查询看不到——这是「回收站」语义的一半。
	visible, err = db.ListObjects(ctx, DefaultUserID, "", false)
	if err != nil {
		t.Fatalf("列对象失败: %v", err)
	}
	if len(visible) != 0 {
		t.Fatalf("墓碑后默认查询对象数 = %d，期望 0", len(visible))
	}

	// include_tombstoned 看得到——这是另一半，且必须带删除时间。
	all, err := db.ListObjects(ctx, DefaultUserID, "", true)
	if err != nil {
		t.Fatalf("列对象失败: %v", err)
	}
	if len(all) != 1 {
		t.Fatalf("include_tombstoned 时对象数 = %d，期望 1", len(all))
	}
	if !all[0].Tombstoned() || all[0].TombstonedAt.IsZero() {
		t.Fatalf("include_tombstoned 返回的对象没有墓碑信息: %+v", all[0])
	}

	// 行还在：物理删除会让客户端再也拿不到「这东西被删过」的线索。
	var count int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM objects WHERE id = ?`, obj.ID).Scan(&count); err != nil {
		t.Fatalf("直查 objects 失败: %v", err)
	}
	if count != 1 {
		t.Fatalf("objects 表里该行的数量 = %d，期望 1（逻辑删除不删行）", count)
	}

	// 重复删除幂等：不报错，也不写第二条 delete 变更。
	if _, err := db.TombstoneObject(ctx, DefaultUserID, obj.ID, at.Add(time.Second)); err != nil {
		t.Fatalf("重复置墓碑应幂等成功，实际报错: %v", err)
	}
	_, latest, err := db.ListChanges(ctx, DefaultUserID, 0, 0)
	if err != nil {
		t.Fatalf("读变更失败: %v", err)
	}
	// 创建 1 条 + 删除 1 条 = 2 条；重复删除不该出现第 3 条。
	if latest != 2 {
		t.Fatalf("重复删除后最新 seq = %d，期望 2（重复删除不写变更）", latest)
	}
}

// TestObjectUpdateAppendsVersion 验证每次内容变化追加一个版本，且字段都对。
func TestObjectUpdateAppendsVersion(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	const objectID = "obj_ver"

	obj, v1, created, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
		ID:          objectID,
		LogicalPath: "/notes/a.txt",
		Name:        "a.txt",
		Size:        10,
		ContentHash: "hash-a",
	})
	if err != nil {
		t.Fatalf("首次写入失败: %v", err)
	}
	if !created {
		t.Fatalf("首次写入 created = false，期望 true")
	}
	if v1.StorageKey != "objects/"+objectID+"/"+v1.ID {
		t.Fatalf("storage_key = %q，期望 objects/%s/<version_id>", v1.StorageKey, objectID)
	}
	if obj.CurrentVersionID != v1.ID {
		t.Fatalf("current_version_id = %q，期望 %q", obj.CurrentVersionID, v1.ID)
	}

	// 第二次写入：内容变了。
	obj2, v2, created2, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
		ID:          objectID,
		LogicalPath: "/notes/a.txt",
		Name:        "a.txt",
		Size:        20,
		ContentHash: "hash-b",
	})
	if err != nil {
		t.Fatalf("第二次写入失败: %v", err)
	}
	if created2 {
		t.Fatalf("第二次写入 created = true，期望 false")
	}
	if v2.ID == v1.ID {
		t.Fatalf("两次写入的版本 ID 相同（%q），期望不同", v2.ID)
	}
	if obj2.CurrentVersionID != v2.ID {
		t.Fatalf("更新后 current_version_id = %q，期望指向新版本 %q", obj2.CurrentVersionID, v2.ID)
	}
	if obj2.Size != 20 || obj2.ContentHash != "hash-b" {
		t.Fatalf("更新后 objects 的 size/hash = %d/%q，期望 20/hash-b", obj2.Size, obj2.ContentHash)
	}

	// 版本行数必须是 2，且每个版本的 storage_key 唯一。
	var versionCount int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM object_versions WHERE object_id = ?`, objectID).Scan(&versionCount); err != nil {
		t.Fatalf("统计版本数失败: %v", err)
	}
	if versionCount != 2 {
		t.Fatalf("版本数 = %d，期望 2（每次内容变化追加一条）", versionCount)
	}

	rows, err := db.QueryContext(ctx,
		`SELECT storage_key, content_hash, size FROM object_versions
		 WHERE object_id = ? ORDER BY created_at ASC, id ASC`, objectID)
	if err != nil {
		t.Fatalf("查版本失败: %v", err)
	}
	defer rows.Close()

	seen := map[string]bool{}
	i := 0
	for rows.Next() {
		var key, hash string
		var size int64
		if err := rows.Scan(&key, &hash, &size); err != nil {
			t.Fatalf("扫版本行失败: %v", err)
		}
		if seen[key] {
			t.Fatalf("storage_key %q 重复，违反唯一约束语义", key)
		}
		seen[key] = true

		wantHash := "hash-a"
		var wantSize int64 = 10
		if i == 1 {
			wantHash, wantSize = "hash-b", 20
		}
		if hash != wantHash || size != wantSize {
			t.Fatalf("第 %d 个版本的 hash/size = %q/%d，期望 %q/%d", i, hash, size, wantHash, wantSize)
		}
		i++
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历版本失败: %v", err)
	}
}

// TestObjectResurrectFromTombstone 验证对已墓碑对象重新上传会复活它。
func TestObjectResurrectFromTombstone(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	obj, _, _, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
		ID: "obj_r", LogicalPath: "/x.txt", Name: "x.txt", Size: 1, ContentHash: "h1",
	})
	if err != nil {
		t.Fatalf("写入失败: %v", err)
	}
	if _, err := db.TombstoneObject(ctx, DefaultUserID, obj.ID, time.Now()); err != nil {
		t.Fatalf("置墓碑失败: %v", err)
	}

	back, _, created, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
		ID: obj.ID, LogicalPath: "/x.txt", Name: "x.txt", Size: 2, ContentHash: "h2",
	})
	if err != nil {
		t.Fatalf("复活写入失败: %v", err)
	}
	if created {
		t.Fatalf("复活时 created = true，期望 false（对象行还在）")
	}
	if back.Tombstoned() {
		t.Fatalf("复活后 Tombstoned() = true，期望 false")
	}

	changes, _, err := db.ListChanges(ctx, DefaultUserID, 0, 0)
	if err != nil {
		t.Fatalf("读变更失败: %v", err)
	}
	// create / delete / restore 三条，最后一条 operation 必须是 restore。
	if len(changes) != 3 {
		t.Fatalf("变更数 = %d，期望 3（create + delete + restore）", len(changes))
	}
	if changes[2].Operation != OpRestore {
		t.Fatalf("最后一条变更的 operation = %q，期望 %q", changes[2].Operation, OpRestore)
	}
}

// TestChangelogSeqMonotonicAcrossEntityTypes 验证跨实体类型的 seq 单调。
//
// 客户端只有一个游标，folder 与 object 的变更共用同一串序号才可能不丢不重。
func TestChangelogSeqMonotonicAcrossEntityTypes(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	for i := 0; i < 3; i++ {
		if _, _, err := db.UpsertFolder(ctx, DefaultUserID, FolderInput{
			ID:          fmt.Sprintf("fld_%d", i),
			LogicalPath: fmt.Sprintf("/dir%d", i),
			Name:        fmt.Sprintf("dir%d", i),
		}); err != nil {
			t.Fatalf("写入文件夹 %d 失败: %v", i, err)
		}
		if _, _, _, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
			ID:          fmt.Sprintf("obj_%d", i),
			LogicalPath: fmt.Sprintf("/file%d.txt", i),
			Name:        fmt.Sprintf("file%d.txt", i),
			Size:        int64(i + 1),
			ContentHash: fmt.Sprintf("h%d", i),
		}); err != nil {
			t.Fatalf("写入对象 %d 失败: %v", i, err)
		}
	}

	changes, latest, err := db.ListChanges(ctx, DefaultUserID, 0, 0)
	if err != nil {
		t.Fatalf("读变更失败: %v", err)
	}
	if len(changes) != 6 {
		t.Fatalf("变更数 = %d，期望 6", len(changes))
	}
	if latest != changes[len(changes)-1].Seq {
		t.Fatalf("latest_seq = %d，期望等于最后一条的 seq %d", latest, changes[len(changes)-1].Seq)
	}
	for i := 1; i < len(changes); i++ {
		if changes[i].Seq <= changes[i-1].Seq {
			t.Fatalf("第 %d 条 seq = %d 未大于前一条 %d，单调性被破坏",
				i, changes[i].Seq, changes[i-1].Seq)
		}
	}
}

// TestChangelogSinceIsIncremental 验证 since 增量只返回新变更，且续拉幂等。
func TestChangelogSinceIsIncremental(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	if _, _, err := db.UpsertFolder(ctx, DefaultUserID, FolderInput{
		ID: "fld_s", LogicalPath: "/s", Name: "s",
	}); err != nil {
		t.Fatalf("写入失败: %v", err)
	}

	first, latest1, err := db.ListChanges(ctx, DefaultUserID, 0, 0)
	if err != nil {
		t.Fatalf("读变更失败: %v", err)
	}
	if len(first) != 1 {
		t.Fatalf("首次拉取变更数 = %d，期望 1", len(first))
	}

	// since = 最新 seq 时应当什么都不返回，且 latest 不变（幂等续拉）。
	empty, latest2, err := db.ListChanges(ctx, DefaultUserID, latest1, 0)
	if err != nil {
		t.Fatalf("续拉失败: %v", err)
	}
	if len(empty) != 0 {
		t.Fatalf("since=latest 时返回 %d 条，期望 0 条", len(empty))
	}
	if latest2 != latest1 {
		t.Fatalf("since=latest 时 latest_seq 从 %d 变成 %d，期望不变", latest1, latest2)
	}

	// 再来一条新变更，只应返回它。
	if _, _, _, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
		ID: "obj_s", LogicalPath: "/s.txt", Name: "s.txt", Size: 1, ContentHash: "h",
	}); err != nil {
		t.Fatalf("写入对象失败: %v", err)
	}
	next, latest3, err := db.ListChanges(ctx, DefaultUserID, latest1, 0)
	if err != nil {
		t.Fatalf("增量拉取失败: %v", err)
	}
	if len(next) != 1 {
		t.Fatalf("增量返回 %d 条，期望 1 条", len(next))
	}
	if next[0].Seq <= latest1 {
		t.Fatalf("增量返回的 seq = %d 未大于游标 %d", next[0].Seq, latest1)
	}
	if latest3 <= latest1 {
		t.Fatalf("latest_seq 从 %d 变成 %d，期望增大", latest1, latest3)
	}
}

// TestChangelogTwoWritesProduceTwoSeqs 验证同一对象连续两次 PUT 产生两条不同 seq。
//
// 「seq 不平复用」不等于「不允许连续变更」——这两件事很容易在验收时被混为一谈。
func TestChangelogTwoWritesProduceTwoSeqs(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	in := ObjectInput{ID: "obj_two", LogicalPath: "/two.txt", Name: "two.txt", Size: 1, ContentHash: "h1"}
	if _, _, _, err := db.UpsertObject(ctx, DefaultUserID, in); err != nil {
		t.Fatalf("首次写入失败: %v", err)
	}
	in.Size = 2
	in.ContentHash = "h2"
	if _, _, _, err := db.UpsertObject(ctx, DefaultUserID, in); err != nil {
		t.Fatalf("第二次写入失败: %v", err)
	}

	changes, _, err := db.ListChanges(ctx, DefaultUserID, 0, 0)
	if err != nil {
		t.Fatalf("读变更失败: %v", err)
	}
	if len(changes) != 2 {
		t.Fatalf("两次写入产生 %d 条变更，期望 2 条", len(changes))
	}
	if changes[1].Seq <= changes[0].Seq {
		t.Fatalf("第二条 seq %d 未大于第一条 %d", changes[1].Seq, changes[0].Seq)
	}
	if changes[0].Operation != OpCreate || changes[1].Operation != OpUpdate {
		t.Fatalf("操作类型 = %q,%q，期望 create,update", changes[0].Operation, changes[1].Operation)
	}
	for _, c := range changes {
		if c.VersionID == "" {
			t.Fatalf("seq=%d 的变更没有 version_id，客户端无法据此定位版本", c.Seq)
		}
	}
}

// TestListObjectsFiltersByFolder 验证按文件夹过滤，且不串到别的用户。
func TestListObjectsFiltersByFolder(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	folder, _, err := db.UpsertFolder(ctx, DefaultUserID, FolderInput{
		ID: "fld_f", LogicalPath: "/f", Name: "f",
	})
	if err != nil {
		t.Fatalf("建文件夹失败: %v", err)
	}

	if _, _, _, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
		ID: "obj_in", FolderID: folder.ID, LogicalPath: "/f/in.txt", Name: "in.txt",
		Size: 1, ContentHash: "h1",
	}); err != nil {
		t.Fatalf("写入对象失败: %v", err)
	}
	if _, _, _, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
		ID: "obj_out", LogicalPath: "/out.txt", Name: "out.txt", Size: 1, ContentHash: "h2",
	}); err != nil {
		t.Fatalf("写入对象失败: %v", err)
	}

	inFolder, err := db.ListObjects(ctx, DefaultUserID, folder.ID, false)
	if err != nil {
		t.Fatalf("按文件夹列对象失败: %v", err)
	}
	if len(inFolder) != 1 || inFolder[0].ID != "obj_in" {
		t.Fatalf("按文件夹过滤得到 %+v，期望只有 obj_in", inFolder)
	}

	all, err := db.ListObjects(ctx, DefaultUserID, "", false)
	if err != nil {
		t.Fatalf("列全部对象失败: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("全部对象数 = %d，期望 2", len(all))
	}

	// 另一个用户看不到任何东西（按 user_id 隔离）。
	other, err := db.ListObjects(ctx, "usr_other", "", true)
	if err != nil {
		t.Fatalf("列他人对象失败: %v", err)
	}
	if len(other) != 0 {
		t.Fatalf("其他用户看到 %d 个对象，期望 0（按 user_id 隔离）", len(other))
	}
}
