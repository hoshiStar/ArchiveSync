package metadata

// SummarizeStorage（P1-2.5，契约 §4.6.1）的表驱动测试。
//
// 口径逐条对应 api-contract.md §4.6.1 的字段表与边界口径：
//   - total_bytes = 全部版本行（活跃 + 回收站对象）的 SUM(size)，与磁盘逐文件求和同口径；
//   - recycle_bytes / recycle_objects 只统计墓碑对象，是 total 的子集；
//   - by_folder 只含活跃对象、folder_id 非空且 folders 表有对应行的分组，
//     空文件夹不出现，按 bytes 降序、同字节按 logical_path 升序；
//   - 空库全零；folder 无对象不出现在 by_folder（口径按契约写死）；
//   - 用户隔离：只聚合令牌用户自己的数据。

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

// newStorageSummaryDB 建一个带两个用户的空库（DefaultUserID + usr_other）。
func newStorageSummaryDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if err := db.EnsureUser(context.Background(), DefaultUserID, "余量测试用户"); err != nil {
		t.Fatalf("EnsureUser(DefaultUserID) 失败: %v", err)
	}
	if err := db.EnsureUser(context.Background(), "usr_other", "另一个用户"); err != nil {
		t.Fatalf("EnsureUser(usr_other) 失败: %v", err)
	}
	return db
}

// seedFolder 建一个目录行。
func seedFolder(t *testing.T, db *DB, userID, id, logicalPath, name string) {
	t.Helper()
	_, _, err := db.UpsertFolder(context.Background(), userID, FolderInput{
		ID: id, LogicalPath: logicalPath, Name: name,
	})
	if err != nil {
		t.Fatalf("UpsertFolder(%s) 失败: %v", id, err)
	}
}

// seedVersion 给对象追加一个版本（对象不存在则先建）。每次调用追加一个版本行，
// 与真实上传同路径（每版本一行，size 落在 object_versions.size）。
func seedVersion(t *testing.T, db *DB, userID, objID, folderID, logicalPath string, size int64) {
	t.Helper()
	_, _, _, err := db.UpsertObject(context.Background(), userID, ObjectInput{
		ID:          objID,
		FolderID:    folderID,
		LogicalPath: logicalPath,
		Name:        fmt.Sprintf("文件-%s", objID),
		Size:        size,
		ContentHash: fmt.Sprintf("sha256:%s-%d", objID, size),
	})
	if err != nil {
		t.Fatalf("UpsertObject(%s v=%d) 失败: %v", objID, size, err)
	}
}

// seedTombstone 把对象置入回收站。
func seedTombstone(t *testing.T, db *DB, userID, objID string) {
	t.Helper()
	if _, err := db.TombstoneObject(context.Background(), userID, objID, cmdTestBase); err != nil {
		t.Fatalf("TombstoneObject(%s) 失败: %v", objID, err)
	}
}

// assertSummary 断言聚合结果与期望逐字段一致（by_folder 连顺序一起比）。
func assertSummary(t *testing.T, got StorageSummary,
	wantTotal, wantRecycleBytes, wantRecycleObjects int64,
	wantByFolder []FolderStorageUsage, label string,
) {
	t.Helper()
	if got.TotalBytes != wantTotal {
		t.Errorf("%s: total_bytes = %d，期望 %d", label, got.TotalBytes, wantTotal)
	}
	if got.RecycleBytes != wantRecycleBytes {
		t.Errorf("%s: recycle_bytes = %d，期望 %d", label, got.RecycleBytes, wantRecycleBytes)
	}
	if got.RecycleObjects != wantRecycleObjects {
		t.Errorf("%s: recycle_objects = %d，期望 %d", label, got.RecycleObjects, wantRecycleObjects)
	}
	if len(got.ByFolder) != len(wantByFolder) {
		t.Errorf("%s: by_folder 行数 = %d，期望 %d（实际 %v）", label, len(got.ByFolder), len(wantByFolder), got.ByFolder)
	} else {
		for i, w := range wantByFolder {
			if got.ByFolder[i] != w {
				t.Errorf("%s: by_folder[%d] = %+v，期望 %+v", label, i, got.ByFolder[i], w)
			}
		}
	}
}

// TestSummarizeStorageTableDriven 表驱动覆盖契约 §4.6.1 的口径与边界。
// 每个用例独立建库，互不污染。
func TestSummarizeStorageTableDriven(t *testing.T) {
	cases := []struct {
		name string
		seed func(t *testing.T, db *DB)
		// want 三元组 + by_folder（含期望顺序）。
		wantTotal, wantRecycleBytes, wantRecycleObjects int64
		wantByFolder                                    []FolderStorageUsage
	}{
		{
			name: "空库返回全零不报错",
			seed: func(t *testing.T, db *DB) {},
		},
		{
			// 契约 §4.6.1：回收站对象计入 recycle 不计入 by_folder；
			// 空文件夹不出现；无目录对象只进 total。
			// 对账：Σby_folder(2200) + recycle(3007) + 无目录(10) == total(5217)。
			name: "多版本与墓碑对账",
			seed: func(t *testing.T, db *DB) {
				seedFolder(t, db, DefaultUserID, "fld_a", "/A", "A")
				seedFolder(t, db, DefaultUserID, "fld_b", "/B", "B")
				seedFolder(t, db, DefaultUserID, "fld_c", "/C", "C")
				seedFolder(t, db, DefaultUserID, "fld_e", "/E", "空目录")
				seedFolder(t, db, DefaultUserID, "fld_t", "/T", "只剩回收站")

				seedVersion(t, db, DefaultUserID, "obj_a1", "fld_a", "/A/a1.bin", 100)
				seedVersion(t, db, DefaultUserID, "obj_a1", "fld_a", "/A/a1.bin", 200)
				seedVersion(t, db, DefaultUserID, "obj_a1", "fld_a", "/A/a1.bin", 300)
				seedVersion(t, db, DefaultUserID, "obj_a2", "fld_a", "/A/a2.bin", 50)
				seedVersion(t, db, DefaultUserID, "obj_b1", "fld_b", "/B/b1.bin", 400)
				seedVersion(t, db, DefaultUserID, "obj_b1", "fld_b", "/B/b1.bin", 500)
				seedVersion(t, db, DefaultUserID, "obj_c1", "fld_c", "/C/c1.bin", 650)
				seedVersion(t, db, DefaultUserID, "obj_n1", "", "/无目录.bin", 10)
				seedVersion(t, db, DefaultUserID, "obj_t1", "fld_t", "/T/t1.bin", 1000)
				seedVersion(t, db, DefaultUserID, "obj_t1", "fld_t", "/T/t1.bin", 2000)
				seedVersion(t, db, DefaultUserID, "obj_t2", "", "/无目录-回收站.bin", 7)
				seedTombstone(t, db, DefaultUserID, "obj_t1")
				seedTombstone(t, db, DefaultUserID, "obj_t2")
			},
			wantTotal:          5217,
			wantRecycleBytes:   3007,
			wantRecycleObjects: 2,
			wantByFolder: []FolderStorageUsage{
				{FolderID: "fld_b", LogicalPath: "/B", Objects: 1, Bytes: 900},
				{FolderID: "fld_a", LogicalPath: "/A", Objects: 2, Bytes: 650},
				{FolderID: "fld_c", LogicalPath: "/C", Objects: 1, Bytes: 650},
			},
		},
		{
			// 契约 §4.6.1：有目录行、没有活跃对象 → 不出现在 by_folder。
			name: "空文件夹不出现",
			seed: func(t *testing.T, db *DB) {
				seedFolder(t, db, DefaultUserID, "fld_empty", "/Empty", "空")
			},
		},
		{
			// 契约 §4.6.1：folder_id 为空的对象计入 total，不进 by_folder。
			name: "无目录对象只进 total",
			seed: func(t *testing.T, db *DB) {
				seedVersion(t, db, DefaultUserID, "obj_loose", "", "/loose.bin", 123)
			},
			wantTotal: 123,
		},
		{
			// folder_id 指向他人目录：FK 只约束 folders.id 存在，跨用户引用能落库；
			// 聚合按「目录行缺失」口径处理（计入 total，不进 by_folder）——
			// 别人的目录不该出现在我的占用明细里。
			name: "跨用户目录引用不进 by_folder",
			seed: func(t *testing.T, db *DB) {
				seedFolder(t, db, "usr_other", "fld_foreign", "/Foreign", "别人的")
				seedVersion(t, db, DefaultUserID, "obj_orphan", "fld_foreign", "/orphan.bin", 321)
			},
			wantTotal: 321,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			db := newStorageSummaryDB(t)
			c.seed(t, db)

			got, err := db.SummarizeStorage(context.Background(), DefaultUserID)
			if err != nil {
				t.Fatalf("SummarizeStorage 失败: %v", err)
			}
			assertSummary(t, got, c.wantTotal, c.wantRecycleBytes, c.wantRecycleObjects, c.wantByFolder, c.name)

			// 对账公式（契约 §4.6.1）：total ≥ Σ by_folder.bytes + recycle，
			// 差额只能来自无目录对象。逐用例恒等式断言。
			var sumByFolder int64
			for _, row := range got.ByFolder {
				sumByFolder += row.Bytes
			}
			if got.TotalBytes < sumByFolder+got.RecycleBytes {
				t.Errorf("对账失败: total(%d) < Σby_folder(%d)+recycle(%d)",
					got.TotalBytes, sumByFolder, got.RecycleBytes)
			}
			if got.ByFolder == nil {
				t.Errorf("by_folder 应为空数组语义（非 nil），实际 nil")
			}
		})
	}
}

// TestSummarizeStorageDiskReconciliation 与磁盘真实文件对账（验收清单第 1 条的
// store 层部分）：构造 N 版本场景（含墓碑对象），total/recycle/by_folder 字节数
// 与「逐版本行求和」一致——版本行与磁盘文件一一对应（storage_key 每版本一个文件），
// 该求和即磁盘 objects/ 区的真实字节数；HTTP 层与真实文件的对账在
// internal/api/storage_info_test.go 里直接遍历 objects/ 目录断言。
func TestSummarizeStorageDiskReconciliation(t *testing.T) {
	db := newStorageSummaryDB(t)
	ctx := context.Background()

	seedFolder(t, db, DefaultUserID, "fld_saves", "/Saves", "存档")
	seedFolder(t, db, DefaultUserID, "fld_docs", "/Docs", "文档")

	// N 版本场景：3 个对象共 6 个版本 + 1 个墓碑对象 2 个版本。
	type seeded struct {
		sizes []int64
	}
	plan := []struct {
		objID, folderID, path string
		sizes                 []int64
		tombstone             bool
	}{
		{"obj_s1", "fld_saves", "/Saves/save1.dat", []int64{1024, 2048, 4096}, false},
		{"obj_s2", "fld_saves", "/Saves/save2.dat", []int64{512}, false},
		{"obj_d1", "fld_docs", "/Docs/note.txt", []int64{128, 256}, false},
		{"obj_dead", "fld_saves", "/Saves/old.dat", []int64{8192, 16384}, true},
	}

	var wantTotal, wantRecycle int64
	wantFolderBytes := map[string]int64{}
	wantFolderObjects := map[string]int64{}
	activeObjects := map[string]bool{}
	for _, p := range plan {
		for _, size := range p.sizes {
			seedVersion(t, db, DefaultUserID, p.objID, p.folderID, p.path, size)
			wantTotal += size
			if p.tombstone {
				wantRecycle += size
			} else {
				wantFolderBytes[p.folderID] += size
			}
		}
		if p.tombstone {
			seedTombstone(t, db, DefaultUserID, p.objID)
		} else {
			activeObjects[p.folderID] = true
			wantFolderObjects[p.folderID]++
		}
	}

	got, err := db.SummarizeStorage(ctx, DefaultUserID)
	if err != nil {
		t.Fatalf("SummarizeStorage 失败: %v", err)
	}

	if got.TotalBytes != wantTotal {
		t.Errorf("total_bytes = %d，期望逐版本求和 %d", got.TotalBytes, wantTotal)
	}
	if got.RecycleBytes != wantRecycle {
		t.Errorf("recycle_bytes = %d，期望墓碑版本求和 %d", got.RecycleBytes, wantRecycle)
	}
	if got.RecycleObjects != 1 {
		t.Errorf("recycle_objects = %d，期望 1", got.RecycleObjects)
	}
	// by_folder 与「逐活跃版本求和」一致；objects 为活跃对象去重数。
	for _, row := range got.ByFolder {
		if row.Bytes != wantFolderBytes[row.FolderID] {
			t.Errorf("by_folder[%s].bytes = %d，期望逐活跃版本求和 %d",
				row.FolderID, row.Bytes, wantFolderBytes[row.FolderID])
		}
		if row.Objects != wantFolderObjects[row.FolderID] {
			t.Errorf("by_folder[%s].objects = %d，期望 %d",
				row.FolderID, row.Objects, wantFolderObjects[row.FolderID])
		}
	}
	if len(got.ByFolder) != len(activeObjects) {
		t.Errorf("by_folder 行数 = %d，期望 %d（%v）", len(got.ByFolder), len(activeObjects), got.ByFolder)
	}
}

// TestSummarizeStorageUserIsolation 只聚合令牌用户自己的数据（越权同 404 口径的
// 数据面版本：别的用户的占用一行都不该出现）。
func TestSummarizeStorageUserIsolation(t *testing.T) {
	db := newStorageSummaryDB(t)

	seedFolder(t, db, DefaultUserID, "fld_mine", "/Mine", "我的")
	seedVersion(t, db, DefaultUserID, "obj_mine", "fld_mine", "/Mine/a.bin", 100)
	seedTombstone(t, db, DefaultUserID, "obj_mine")

	seedFolder(t, db, "usr_other", "fld_theirs", "/Theirs", "别人的")
	seedVersion(t, db, "usr_other", "obj_theirs", "fld_theirs", "/Theirs/b.bin", 999999)

	mine, err := db.SummarizeStorage(context.Background(), DefaultUserID)
	if err != nil {
		t.Fatalf("SummarizeStorage(mine) 失败: %v", err)
	}
	if mine.TotalBytes != 100 || mine.RecycleBytes != 100 || mine.RecycleObjects != 1 {
		t.Errorf("我的汇总 = %+v，期望 total/recycle=100、objects=1", mine)
	}
	if len(mine.ByFolder) != 0 {
		t.Errorf("回收站对象不应出现在 by_folder: %v", mine.ByFolder)
	}

	theirs, err := db.SummarizeStorage(context.Background(), "usr_other")
	if err != nil {
		t.Fatalf("SummarizeStorage(theirs) 失败: %v", err)
	}
	if theirs.TotalBytes != 999999 || theirs.RecycleBytes != 0 {
		t.Errorf("对方汇总 = %+v，期望 total=999999、recycle=0", theirs)
	}
	if len(theirs.ByFolder) != 1 || theirs.ByFolder[0].FolderID != "fld_theirs" {
		t.Errorf("对方 by_folder = %v，期望只含 fld_theirs", theirs.ByFolder)
	}
}

// TestSummarizeStorageRejectsEmptyUser 空/空白用户 ID 拒绝（ErrInvalidInput）。
func TestSummarizeStorageRejectsEmptyUser(t *testing.T) {
	db := newStorageSummaryDB(t)
	for _, uid := range []string{"", "   "} {
		if _, err := db.SummarizeStorage(context.Background(), uid); !errors.Is(err, ErrInvalidInput) {
			t.Errorf("userID=%q 期望 ErrInvalidInput，实际 %v", uid, err)
		}
	}
}
