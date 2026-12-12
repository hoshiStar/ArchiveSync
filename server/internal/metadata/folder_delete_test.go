package metadata

import (
	"context"
	"errors"
	"testing"
	"time"
)

// 本文件覆盖「目录软删」（P2-S1）的 metadata 层语义：
//
//   - DeleteFolder 只写 deleted_at，不动物件行、不级联；
//   - 目录下还有未墓碑对象或未删子目录时返回 *FolderNotEmptyError 且**不落库**；
//   - 重复删除幂等，不写第二条 changelog；
//   - 软删后的目录仍被 ListFolders 返回，且 Deleted() 为真；
//   - 软删后的目录被 PUT 会复活（清 deleted_at + op=restore）；
//   - PurgeExpiredFolders 只删「已软删超期 且 目录下无任何对象行」的行。

func seedFolderRow(t *testing.T, db *DB, id, parentID, logicalPath, name string) {
	t.Helper()
	if _, _, err := db.UpsertFolder(context.Background(), DefaultUserID, FolderInput{
		ID:          id,
		ParentID:    parentID,
		LogicalPath: logicalPath,
		Name:        name,
	}); err != nil {
		t.Fatalf("建目录 %s 失败: %v", id, err)
	}
}

func seedObjectIn(t *testing.T, db *DB, objectID, folderID string) {
	t.Helper()
	if _, _, _, err := db.UpsertObject(context.Background(), DefaultUserID, ObjectInput{
		ID:          objectID,
		FolderID:    folderID,
		LogicalPath: "/GameSaves/" + objectID + ".sl2",
		Name:        objectID + ".sl2",
		Size:        100,
		ContentHash: "sha256:" + objectID,
	}); err != nil {
		t.Fatalf("建对象 %s 失败: %v", objectID, err)
	}
}

func folderRowCount(t *testing.T, db *DB, folderID string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM folders WHERE id = ?`, folderID).Scan(&n); err != nil {
		t.Fatalf("查目录 %s 失败: %v", folderID, err)
	}
	return n
}

// TestDeleteFolderEmptySucceeds 验证空目录软删成功：deleted_at 落库、
// 写且只写一条 folder/delete、目录行仍在。
func TestDeleteFolderEmptySucceeds(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	seedFolderRow(t, db, "fld_empty", "", "/Empty", "Empty")

	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	f, already, err := db.DeleteFolder(ctx, DefaultUserID, "fld_empty", now)
	if err != nil {
		t.Fatalf("软删空目录失败: %v", err)
	}
	if already {
		t.Fatal("首次删除不该返回 alreadyDeleted=true")
	}
	if !f.Deleted() || !f.DeletedAt.Equal(now) {
		t.Fatalf("deleted_at = %v，期望 %v", f.DeletedAt, now)
	}

	if n := folderRowCount(t, db, "fld_empty"); n != 1 {
		t.Fatalf("软删后目录行数 = %d，期望 1（软删不删行）", n)
	}
	if got := countChanges(t, db, OpDelete); got != 1 {
		t.Fatalf("op=delete 条数 = %d，期望 1", got)
	}
}

// TestDeleteFolderIdempotent 验证重复删除回 alreadyDeleted=true 且不写第二条 changelog。
func TestDeleteFolderIdempotent(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	seedFolderRow(t, db, "fld_twice", "", "/Twice", "Twice")

	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	if _, _, err := db.DeleteFolder(ctx, DefaultUserID, "fld_twice", now); err != nil {
		t.Fatalf("首次软删失败: %v", err)
	}
	f, already, err := db.DeleteFolder(ctx, DefaultUserID, "fld_twice", now.Add(time.Minute))
	if err != nil {
		t.Fatalf("重复软删失败: %v", err)
	}
	if !already {
		t.Fatal("重复删除应返回 alreadyDeleted=true")
	}
	if !f.DeletedAt.Equal(now) {
		t.Fatalf("重复删除改写了 deleted_at = %v，期望保持 %v", f.DeletedAt, now)
	}
	if got := countChanges(t, db, OpDelete); got != 1 {
		t.Fatalf("op=delete 条数 = %d，期望 1（幂等不写第二条）", got)
	}
}

// TestDeleteFolderRejectsActiveObjects 验证目录下还有未墓碑对象时拒绝，
// 且**不落库**（deleted_at 必须仍为空），计数正确。
func TestDeleteFolderRejectsActiveObjects(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	seedFolderRow(t, db, "fld_busy", "", "/Busy", "Busy")
	seedObjectIn(t, db, "obj_a", "fld_busy")
	seedObjectIn(t, db, "obj_b", "fld_busy")

	_, _, err := db.DeleteFolder(ctx, DefaultUserID, "fld_busy", time.Now())
	if !errors.Is(err, ErrFolderNotEmpty) {
		t.Fatalf("错误 = %v，期望 ErrFolderNotEmpty", err)
	}
	var notEmpty *FolderNotEmptyError
	if !errors.As(err, &notEmpty) {
		t.Fatalf("错误类型 = %T，期望 *FolderNotEmptyError", err)
	}
	if notEmpty.Objects != 2 || notEmpty.ChildFolders != 0 {
		t.Fatalf("阻塞计数 = %+v，期望 objects=2 child_folders=0", notEmpty)
	}

	// 不落库是硬要求：409 路径上留下半删状态，客户端会看到「删了又还在」。
	var deletedAt *int64
	if err := db.QueryRowContext(ctx,
		`SELECT deleted_at FROM folders WHERE id = ?`, "fld_busy").Scan(&deletedAt); err != nil {
		t.Fatalf("查 deleted_at 失败: %v", err)
	}
	if deletedAt != nil {
		t.Fatalf("deleted_at = %d，期望 NULL（拒绝路径不能落库）", *deletedAt)
	}
	if got := countChanges(t, db, OpDelete); got != 0 {
		t.Fatalf("op=delete 条数 = %d，期望 0", got)
	}
}

// TestDeleteFolderRejectsChildFolders 验证有未删子目录时拒绝，计数正确。
func TestDeleteFolderRejectsChildFolders(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	seedFolderRow(t, db, "fld_parent", "", "/Parent", "Parent")
	seedFolderRow(t, db, "fld_child1", "fld_parent", "/Parent/A", "A")
	seedFolderRow(t, db, "fld_child2", "fld_parent", "/Parent/B", "B")

	_, _, err := db.DeleteFolder(ctx, DefaultUserID, "fld_parent", time.Now())
	if !errors.Is(err, ErrFolderNotEmpty) {
		t.Fatalf("错误 = %v，期望 ErrFolderNotEmpty", err)
	}
	var notEmpty *FolderNotEmptyError
	if !errors.As(err, &notEmpty) {
		t.Fatalf("错误类型 = %T，期望 *FolderNotEmptyError", err)
	}
	if notEmpty.Objects != 0 || notEmpty.ChildFolders != 2 {
		t.Fatalf("阻塞计数 = %+v，期望 objects=0 child_folders=2", notEmpty)
	}
}

// TestDeleteFolderAfterChildrenCleared 验证「对象全墓碑 + 子目录已删」后可以删成功——
// 前置条件只认活跃行，墓碑对象与已删子目录不挡路。
func TestDeleteFolderAfterChildrenCleared(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	seedFolderRow(t, db, "fld_clear", "", "/Clear", "Clear")
	seedFolderRow(t, db, "fld_sub", "fld_clear", "/Clear/Sub", "Sub")
	seedObjectIn(t, db, "obj_c", "fld_clear")

	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)

	// 先删子目录，再墓碑对象，最后删父目录。
	if _, _, err := db.DeleteFolder(ctx, DefaultUserID, "fld_sub", now); err != nil {
		t.Fatalf("删子目录失败: %v", err)
	}
	if _, err := db.TombstoneObject(ctx, DefaultUserID, "obj_c", now); err != nil {
		t.Fatalf("置墓碑失败: %v", err)
	}

	f, already, err := db.DeleteFolder(ctx, DefaultUserID, "fld_clear", now)
	if err != nil {
		t.Fatalf("删父目录失败: %v", err)
	}
	if already || !f.Deleted() {
		t.Fatalf("alreadyDeleted=%v deleted=%v，期望 false/true", already, f.Deleted())
	}
}

// TestDeleteFolderNotFound 验证不存在 / 别人的目录一律 ErrFolderNotFound（不泄露存在性）。
func TestDeleteFolderNotFound(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	if _, _, err := db.DeleteFolder(ctx, DefaultUserID, "fld_missing", time.Now()); !errors.Is(err, ErrFolderNotFound) {
		t.Fatalf("错误 = %v，期望 ErrFolderNotFound", err)
	}

	// 别的用户看同一个 ID 也是不存在。
	seedFolderRow(t, db, "fld_other", "", "/Other", "Other")
	if _, _, err := db.DeleteFolder(ctx, "user_other", "fld_other", time.Now()); !errors.Is(err, ErrFolderNotFound) {
		t.Fatalf("跨用户删除错误 = %v，期望 ErrFolderNotFound", err)
	}
}

// TestListFoldersIncludesDeleted 验证软删后目录仍在列表里且 Deleted() 为真——
// 客户端靠这个区分「被删了」与「对账缺行」。
func TestListFoldersIncludesDeleted(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	seedFolderRow(t, db, "fld_keep", "", "/Keep", "Keep")
	seedFolderRow(t, db, "fld_gone", "", "/Gone", "Gone")

	if _, _, err := db.DeleteFolder(ctx, DefaultUserID, "fld_gone", time.Now()); err != nil {
		t.Fatalf("软删失败: %v", err)
	}

	list, err := db.ListFolders(ctx, DefaultUserID)
	if err != nil {
		t.Fatalf("列目录失败: %v", err)
	}
	seen := map[string]bool{}
	for _, f := range list {
		seen[f.ID] = f.Deleted()
	}
	if deleted, ok := seen["fld_gone"]; !ok || !deleted {
		t.Fatalf("fld_gone 在列表里 deleted=%v 存在=%v，期望 deleted=true 且存在", deleted, ok)
	}
	if deleted, ok := seen["fld_keep"]; !ok || deleted {
		t.Fatalf("fld_keep 在列表里 deleted=%v 存在=%v，期望 deleted=false 且存在", deleted, ok)
	}
}

// TestUpsertFolderRevivesDeleted 验证软删后的目录被 PUT 复活：
// deleted_at 清空 + changelog 记 op=restore（不是 update），
// 且「字段全等」也不能走幂等捷径绕过复活。
func TestUpsertFolderRevivesDeleted(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	seedFolderRow(t, db, "fld_revive", "", "/Revive", "Revive")
	if _, _, err := db.DeleteFolder(ctx, DefaultUserID, "fld_revive", time.Now()); err != nil {
		t.Fatalf("软删失败: %v", err)
	}

	// 完全相同的字段再 PUT 一次：必须复活，不能被「字段全等 → 幂等返回」吞掉。
	f, created, err := db.UpsertFolder(ctx, DefaultUserID, FolderInput{
		ID:          "fld_revive",
		LogicalPath: "/Revive",
		Name:        "Revive",
	})
	if err != nil {
		t.Fatalf("复活失败: %v", err)
	}
	if created {
		t.Fatal("复活不该算作新建")
	}
	if f.Deleted() {
		t.Fatalf("复活后 deleted_at = %v，期望零值", f.DeletedAt)
	}
	if got := countChanges(t, db, OpRestore); got != 1 {
		t.Fatalf("op=restore 条数 = %d，期望 1", got)
	}
}

// TestPurgeExpiredFoldersKeepsFolderWithObjects 验证「到期但目录下仍有对象行
//（含墓碑）」时**不删**：回收站对象恢复要靠目录行定位原位。
func TestPurgeExpiredFoldersKeepsFolderWithObjects(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	retention := 30 * 24 * time.Hour

	seedFolderRow(t, db, "fld_hasobj", "", "/HasObj", "HasObj")
	seedObjectIn(t, db, "obj_tomb", "fld_hasobj")
	if _, err := db.TombstoneObject(ctx, DefaultUserID, "obj_tomb", now.Add(-40*24*time.Hour)); err != nil {
		t.Fatalf("置墓碑失败: %v", err)
	}
	// 目录先软删、且已超期。
	if _, _, err := db.DeleteFolder(ctx, DefaultUserID, "fld_hasobj", now.Add(-40*24*time.Hour)); err != nil {
		t.Fatalf("软删失败: %v", err)
	}

	purged, err := db.PurgeExpiredFolders(ctx, DefaultUserID, now, retention)
	if err != nil {
		t.Fatalf("清理目录失败: %v", err)
	}
	if len(purged) != 0 {
		t.Fatalf("清理了 %v，期望一个都不删（目录下还有墓碑对象行）", purged)
	}
	if n := folderRowCount(t, db, "fld_hasobj"); n != 1 {
		t.Fatalf("目录行数 = %d，期望 1", n)
	}
}

// TestPurgeExpiredFoldersDeletesEmptyFolder 验证「到期且目录下无任何对象行」时删行 + op=purge。
func TestPurgeExpiredFoldersDeletesEmptyFolder(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	retention := 30 * 24 * time.Hour

	seedFolderRow(t, db, "fld_aged", "", "/Aged", "Aged")
	if _, _, err := db.DeleteFolder(ctx, DefaultUserID, "fld_aged", now.Add(-40*24*time.Hour)); err != nil {
		t.Fatalf("软删失败: %v", err)
	}

	purged, err := db.PurgeExpiredFolders(ctx, DefaultUserID, now, retention)
	if err != nil {
		t.Fatalf("清理目录失败: %v", err)
	}
	if len(purged) != 1 || purged[0].FolderID != "fld_aged" {
		t.Fatalf("清理结果 = %v，期望只有 fld_aged", purged)
	}
	if n := folderRowCount(t, db, "fld_aged"); n != 0 {
		t.Fatalf("清理后目录行数 = %d，期望 0", n)
	}
	if got := countChanges(t, db, OpPurge); got != 1 {
		t.Fatalf("op=purge 条数 = %d，期望 1", got)
	}
}

// TestPurgeExpiredFoldersKeepsFreshFolder 验证未到期（含边界等于截止时刻）不删。
func TestPurgeExpiredFoldersKeepsFreshFolder(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	retention := 30 * 24 * time.Hour

	seedFolderRow(t, db, "fld_exact", "", "/Exact", "Exact")
	seedFolderRow(t, db, "fld_recent", "", "/Recent", "Recent")
	if _, _, err := db.DeleteFolder(ctx, DefaultUserID, "fld_exact", now.Add(-retention)); err != nil {
		t.Fatalf("软删 fld_exact 失败: %v", err)
	}
	if _, _, err := db.DeleteFolder(ctx, DefaultUserID, "fld_recent", now.Add(-29*24*time.Hour)); err != nil {
		t.Fatalf("软删 fld_recent 失败: %v", err)
	}

	purged, err := db.PurgeExpiredFolders(ctx, DefaultUserID, now, retention)
	if err != nil {
		t.Fatalf("清理目录失败: %v", err)
	}
	if len(purged) != 0 {
		t.Fatalf("清理了 %v，期望边界两侧都留库", purged)
	}
	for _, id := range []string{"fld_exact", "fld_recent"} {
		if n := folderRowCount(t, db, id); n != 1 {
			t.Fatalf("%s 行数 = %d，期望 1", id, n)
		}
	}
}
