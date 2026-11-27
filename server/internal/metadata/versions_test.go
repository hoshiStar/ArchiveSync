// 本文件验证「历史版本列表」与「回滚内容指针」两条能力（改造方案 P0）。
//
// 断言口径：
//  1. 列表按创建时间倒序、limit 生效、不返回别的对象的版本；
//  2. 回滚只移动指针：current_version_id / size / content_hash 变成目标版本的值，
//     版本行数不变（不新增版本）；
//  3. 回滚写一条 op=restore 变更；重复回滚同一版本幂等（不写第二条）；
//  4. 回滚到被裁剪的版本 → ErrVersionNotFound；回滚墓碑对象 → ErrObjectTombstoned。
package metadata

import (
	"context"
	"errors"
	"testing"
	"time"
)

// seedObject 写一个对象并连续追加 n 个版本，返回对象 ID 与按时间正序的版本 ID。
func seedObject(t *testing.T, db *DB, objectID string, n int) []string {
	t.Helper()
	ctx := context.Background()
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		obj, ver, _, err := db.UpsertObject(ctx, DefaultUserID, ObjectInput{
			ID:          objectID,
			LogicalPath: "/GameSaves/ER0000.sl2",
			Name:        "ER0000.sl2",
			Size:        int64(100 + i),
			ContentHash: "sha256:" + objectID + "-" + string(rune('a'+i)),
		})
		if err != nil {
			t.Fatalf("写对象失败: %v", err)
		}
		if obj.ID != objectID {
			t.Fatalf("对象 ID = %s，期望 %s", obj.ID, objectID)
		}
		ids = append(ids, ver.ID)
		// 同一毫秒可能撞序，显式隔开一点，保证 created_at 单调。
		time.Sleep(2 * time.Millisecond)
	}
	return ids
}

func TestListVersionsOrderAndLimit(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	versions := seedObject(t, db, "obj_versions_order", 3)

	list, err := db.ListVersions(ctx, DefaultUserID, "obj_versions_order", 0)
	if err != nil {
		t.Fatalf("列版本失败: %v", err)
	}
	if len(list) != 3 {
		t.Fatalf("版本数 = %d，期望 3", len(list))
	}
	for i, want := range []string{versions[2], versions[1], versions[0]} {
		if list[i].ID != want {
			t.Fatalf("第 %d 条版本 ID = %s，期望 %s（倒序）", i, list[i].ID, want)
		}
	}

	limited, err := db.ListVersions(ctx, DefaultUserID, "obj_versions_order", 2)
	if err != nil {
		t.Fatalf("限制后列版本失败: %v", err)
	}
	if len(limited) != 2 || limited[0].ID != versions[2] {
		t.Fatalf("limit=2 结果不合预期: %+v", limited)
	}

	if _, err := db.ListVersions(ctx, "usr_other", "obj_versions_order", 0); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("越权查询错误 = %v，期望 ErrObjectNotFound", err)
	}
}

func TestRestoreVersionMovesPointerOnly(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	versions := seedObject(t, db, "obj_restore", 3)

	before, err := db.GetObject(ctx, DefaultUserID, "obj_restore")
	if err != nil {
		t.Fatalf("读对象失败: %v", err)
	}
	if before.CurrentVersionID != versions[2] {
		t.Fatalf("当前版本 = %s，期望最新 %s", before.CurrentVersionID, versions[2])
	}

	restored, prevID, err := db.RestoreVersion(ctx, DefaultUserID, "obj_restore", versions[0], "", time.Now())
	if err != nil {
		t.Fatalf("回滚失败: %v", err)
	}
	// P0-3.1：返回恢复前的当前版本，客户端靠它做撤销。
	if prevID != versions[2] {
		t.Errorf("previous_version_id = %s，期望恢复前的 current %s", prevID, versions[2])
	}
	if restored.CurrentVersionID != versions[0] {
		t.Fatalf("回滚后当前版本 = %s，期望 %s", restored.CurrentVersionID, versions[0])
	}
	if restored.Size != 100 {
		t.Fatalf("回滚后 size = %d，期望 100（第一版）", restored.Size)
	}
	if restored.ContentHash != "sha256:obj_restore-a" {
		t.Fatalf("回滚后 hash = %s，期望第一版的值", restored.ContentHash)
	}

	// 版本行数不变：回滚只移动指针，不追加版本。
	after, err := db.ListVersions(ctx, DefaultUserID, "obj_restore", 0)
	if err != nil {
		t.Fatalf("回滚后列版本失败: %v", err)
	}
	if len(after) != 3 {
		t.Fatalf("回滚后版本数 = %d，期望仍为 3（不新增版本）", len(after))
	}

	// changelog 里应有一条 op=restore 指向第一版。
	changes, _, err := db.ListChanges(ctx, DefaultUserID, 0, 500)
	if err != nil {
		t.Fatalf("读变更失败: %v", err)
	}
	found := false
	for _, c := range changes {
		if c.Operation == OpRestore && c.EntityID == "obj_restore" && c.VersionID == versions[0] {
			found = true
		}
	}
	if !found {
		t.Fatalf("没有找到 op=restore 指向 %s 的变更", versions[0])
	}

	// 幂等：再回滚到同一版本不写第二条 changelog。
	seqBefore := changes[len(changes)-1].Seq
	if _, _, err := db.RestoreVersion(ctx, DefaultUserID, "obj_restore", versions[0], "", time.Now()); err != nil {
		t.Fatalf("重复回滚失败: %v", err)
	}
	changes2, _, err := db.ListChanges(ctx, DefaultUserID, seqBefore, 500)
	if err != nil {
		t.Fatalf("重复回滚后读变更失败: %v", err)
	}
	if len(changes2) != 0 {
		t.Fatalf("重复回滚写了 %d 条变更，期望 0（幂等）", len(changes2))
	}
}

func TestRestoreVersionRejectsPrunedAndTombstoned(t *testing.T) {
	ctx := context.Background()
	db := newTestDB(t)

	versions := seedObject(t, db, "obj_restore_reject", 7)
	// 裁到 3 个：最老的那些版本会被删掉，回滚它们必须 404 语义。
	if _, err := db.PruneVersions(ctx, DefaultUserID, "obj_restore_reject", 3); err != nil {
		t.Fatalf("裁剪失败: %v", err)
	}

	if _, _, err := db.RestoreVersion(ctx, DefaultUserID, "obj_restore_reject", versions[0], "", time.Now()); !errors.Is(err, ErrVersionNotFound) {
		t.Fatalf("回滚已裁剪版本错误 = %v，期望 ErrVersionNotFound", err)
	}

	if _, _, err := db.RestoreVersion(ctx, DefaultUserID, "obj_restore_reject", "", "", time.Now()); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("空版本 ID 错误 = %v，期望 ErrInvalidInput", err)
	}

	// 别的对象的版本不能被借来用。
	other := seedObject(t, db, "obj_restore_other", 1)
	if _, _, err := db.RestoreVersion(ctx, DefaultUserID, "obj_restore_reject", other[0], "", time.Now()); !errors.Is(err, ErrVersionNotFound) {
		t.Fatalf("跨对象版本错误 = %v，期望 ErrVersionNotFound", err)
	}

	// 墓碑对象不能回滚内容。
	if _, err := db.TombstoneObject(ctx, DefaultUserID, "obj_restore_reject", time.Now()); err != nil {
		t.Fatalf("置墓碑失败: %v", err)
	}
	if _, _, err := db.RestoreVersion(ctx, DefaultUserID, "obj_restore_reject", versions[6], "", time.Now()); !errors.Is(err, ErrObjectTombstoned) {
		t.Fatalf("墓碑对象回滚错误 = %v，期望 ErrObjectTombstoned", err)
	}
}
