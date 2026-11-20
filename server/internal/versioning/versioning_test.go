package versioning_test

import (
	"testing"
	"time"

	"archivesync/server/internal/versioning"
)

// mkVersions 造一批「按创建时间倒序」的版本，i 越小越新。
func mkVersions(n int) []versioning.Version {
	base := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	out := make([]versioning.Version, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, versioning.Version{
			ID:         "ver_" + string(rune('a'+i)),
			ObjectID:   "obj_1",
			StorageKey: "objects/obj_1/ver_" + string(rune('a'+i)),
			Size:       int64(100 + i),
			// 越靠前越新：用减法保证倒序。
			CreatedAt: base.Add(-time.Duration(i) * time.Minute),
		})
	}
	return out
}

// TestPlanKeepsNewestFive 是主路径：7 个版本、保留 5 个，裁掉最旧的两个。
func TestPlanKeepsNewestFive(t *testing.T) {
	versions := mkVersions(7)

	retained, pruned := versioning.Plan(versions, versions[0].ID, 5)

	if len(retained) != 5 {
		t.Fatalf("保留版本数 = %d，期望 5", len(retained))
	}
	if len(pruned) != 2 {
		t.Fatalf("裁剪版本数 = %d，期望 2", len(pruned))
	}
	// 必须裁掉最旧的两个（索 5、6），而不是任意两个。
	if pruned[0].ID != versions[5].ID || pruned[1].ID != versions[6].ID {
		t.Fatalf("裁剪的版本 = [%s %s]，期望 [%s %s]",
			pruned[0].ID, pruned[1].ID, versions[5].ID, versions[6].ID)
	}
	// 不重不漏：两个切片合起来正好是入参。
	if len(retained)+len(pruned) != len(versions) {
		t.Fatalf("保留 %d + 裁剪 %d != 总数 %d", len(retained), len(pruned), len(versions))
	}
}

// TestPlanKeepsCurrentOutsideWindow 是白砚预审第 3 条点名的边界：
// 当前版本恰好是最旧那个（恢复旧版本后的状态），它必须活下来，
// 代价是保留数会变成 keep+1。
func TestPlanKeepsCurrentOutsideWindow(t *testing.T) {
	versions := mkVersions(7)
	oldest := versions[6].ID

	retained, pruned := versioning.Plan(versions, oldest, 5)

	if len(pruned) != 1 {
		t.Fatalf("裁剪版本数 = %d，期望 1（当前版本占了一个保留名额）", len(pruned))
	}
	if pruned[0].ID == oldest {
		t.Fatalf("当前版本 %s 被裁掉了", oldest)
	}
	found := false
	for _, v := range retained {
		if v.ID == oldest {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("当前版本 %s 不在保留集里", oldest)
	}
	if len(retained) != 6 {
		t.Fatalf("保留版本数 = %d，期望 6（5 个窗口 + 1 个当前版本）", len(retained))
	}
}

// TestPlanNoOpUnderLimit 版本数不超上限时一个都不裁。
func TestPlanNoOpUnderLimit(t *testing.T) {
	versions := mkVersions(5)

	retained, pruned := versioning.Plan(versions, versions[0].ID, 5)

	if len(pruned) != 0 {
		t.Fatalf("裁剪版本数 = %d，期望 0", len(pruned))
	}
	if len(retained) != 5 {
		t.Fatalf("保留版本数 = %d，期望 5", len(retained))
	}
}

// TestPlanZeroKeepUsesDefault keep <= 0 时按默认 5 处理，不能当成「一个都不留」。
func TestPlanZeroKeepUsesDefault(t *testing.T) {
	versions := mkVersions(6)

	for _, keep := range []int{0, -1} {
		retained, pruned := versioning.Plan(versions, versions[0].ID, keep)
		if len(retained) != 5 {
			t.Fatalf("keep=%d 时保留 %d 个，期望 5（按默认策略）", keep, len(retained))
		}
		if len(pruned) != 1 {
			t.Fatalf("keep=%d 时裁掉 %d 个，期望 1", keep, len(pruned))
		}
	}
}

// TestPlanEmptyInput 空输入不 panic、不返回 nil 之外的东西。
func TestPlanEmptyInput(t *testing.T) {
	retained, pruned := versioning.Plan(nil, "ver_x", 5)
	if len(retained) != 0 || len(pruned) != 0 {
		t.Fatalf("空输入返回 保留 %d 裁剪 %d，期望都为 0", len(retained), len(pruned))
	}
}

// TestStorageKeysSkipsEmpty 空的 storage_key 不进删除列表：
// 拿空键去删文件在真实实现里会被当成非法键拒绝，这里就不该交出去。
func TestStorageKeysSkipsEmpty(t *testing.T) {
	versions := []versioning.Version{
		{ID: "ver_a", StorageKey: "objects/obj_1/ver_a"},
		{ID: "ver_b", StorageKey: ""},
		{ID: "ver_c", StorageKey: "objects/obj_1/ver_c"},
	}

	keys := versioning.StorageKeys(versions)

	if len(keys) != 2 {
		t.Fatalf("存储键数 = %d，期望 2（空键被跳过），实际 %v", len(keys), keys)
	}
	for _, k := range keys {
		if k == "" {
			t.Fatalf("存储键列表里出现了空串: %v", keys)
		}
	}
}

// TestConstantsMatchDesignDoc 冻结值与设计文档逐项对齐。
// 这三个数字一旦改动就是改产品规则，必须有测试拦住。
func TestConstantsMatchDesignDoc(t *testing.T) {
	if versioning.MaxVersionsPerObject != 5 {
		t.Fatalf("MaxVersionsPerObject = %d，期望 5（设计文档第 60 行）", versioning.MaxVersionsPerObject)
	}
	if versioning.RecycleBinRetention != 30*24*time.Hour {
		t.Fatalf("RecycleBinRetention = %v，期望 720h（设计文档第 62 行）", versioning.RecycleBinRetention)
	}
	if versioning.DefaultChunkSize != 8<<20 {
		t.Fatalf("DefaultChunkSize = %d，期望 8388608（设计文档第 172 行）", versioning.DefaultChunkSize)
	}
	if versioning.MaxObjectSize != int64(4)<<30 {
		t.Fatalf("MaxObjectSize = %d，期望 4294967296（设计文档第 190 行）", versioning.MaxObjectSize)
	}
}
