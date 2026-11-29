package snapshot

import (
	"strings"
	"testing"
	"time"
)

func tv(objectID, versionID string, size int64) targetVersion {
	return targetVersion{
		ObjectID:         objectID,
		LogicalPath:      "/saves/" + objectID + ".dat",
		Name:             objectID + ".dat",
		CurrentVersionID: "cur",
		VersionID:        versionID,
		StorageKey:       "objects/" + objectID + "/" + versionID,
		Size:             size,
		ContentHash:      "hash-" + versionID,
		CheckpointKind:   "recent",
		Pinned:           false,
		CreatedAt:        time.Date(2026, 11, 29, 3, 0, 0, 0, time.UTC),
	}
}

func manifestWithKeys(keys ...string) *Manifest {
	m := &Manifest{SchemaVersion: 1}
	byObj := map[string]int{} // object_id -> m.Objects 下标
	for _, key := range keys {
		parts := strings.Split(key, "/")
		if len(parts) != 3 {
			panic("manifestWithKeys: 非法 storage_key " + key)
		}
		oid, vid := parts[1], parts[2]
		idx, ok := byObj[oid]
		if !ok {
			m.Objects = append(m.Objects, ManifestObject{ObjectID: oid})
			idx = len(m.Objects) - 1
			byObj[oid] = idx
		}
		m.Objects[idx].Versions = append(m.Objects[idx].Versions,
			ManifestVersion{VersionID: vid, StorageKey: key})
	}
	return m
}

// TestPlanIncrement 表驱动：增量 = 主存储有、manifest 无。
func TestPlanIncrement(t *testing.T) {
	all := []targetVersion{
		tv("obj_a", "ver_1", 10),
		tv("obj_a", "ver_2", 20),
		tv("obj_b", "ver_3", 30),
	}
	cases := []struct {
		name string
		prev *Manifest
		want []string
	}{
		{
			name: "无 manifest_全量复制",
			prev: nil,
			want: []string{"objects/obj_a/ver_1", "objects/obj_a/ver_2", "objects/obj_b/ver_3"},
		},
		{
			name: "已全覆盖_零复制",
			prev: manifestWithKeys("objects/obj_a/ver_1", "objects/obj_a/ver_2", "objects/obj_b/ver_3"),
			want: nil,
		},
		{
			name: "部分覆盖_只补缺失",
			prev: manifestWithKeys("objects/obj_a/ver_1"),
			want: []string{"objects/obj_a/ver_2", "objects/obj_b/ver_3"},
		},
		{
			name: "manifest 多出已被裁剪的键_不影响增量",
			prev: manifestWithKeys("objects/obj_a/ver_1", "objects/obj_x/ver_9"),
			want: []string{"objects/obj_a/ver_2", "objects/obj_b/ver_3"},
		},
		{
			name: "目标为空_零复制",
			prev: nil,
			want: nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target := all
			if tc.name == "目标为空_零复制" {
				target = nil
			}
			got := planIncrement(target, tc.prev)
			keys := make([]string, 0, len(got))
			for _, item := range got {
				keys = append(keys, item.StorageKey)
			}
			if len(keys) != len(tc.want) {
				t.Fatalf("planIncrement = %v，期望 %v", keys, tc.want)
			}
			for i := range keys {
				if keys[i] != tc.want[i] {
					t.Errorf("planIncrement[%d] = %s，期望 %s（顺序应与目标清单一致，保证可复现）", i, keys[i], tc.want[i])
				}
			}
		})
	}
}

// TestBuildManifest 验证 manifest 构建：分组、计数、字节合计、排序与字段透传。
func TestBuildManifest(t *testing.T) {
	a1 := tv("obj_a", "ver_1", 100)
	a2 := tv("obj_a", "ver_2", 200)
	b1 := tv("obj_b", "ver_3", 300)
	a2.Pinned = true
	a2.CheckpointKind = "pre_restore"
	target := []targetVersion{a2, a1, b1} // 故意乱序：构建应按 object_id 与 created_at 排稳

	at := time.Date(2026, 11, 29, 3, 30, 0, 0, time.UTC)
	m := buildManifest(target, 41, "0.1.0", at)

	if m.SchemaVersion != 1 {
		t.Errorf("SchemaVersion = %d，期望 1", m.SchemaVersion)
	}
	if m.LastSnapshotAt != "2026-11-29T03:30:00Z" {
		t.Errorf("LastSnapshotAt = %q，期望 RFC3339 UTC", m.LastSnapshotAt)
	}
	if m.ServerVersion != "0.1.0" {
		t.Errorf("ServerVersion = %q", m.ServerVersion)
	}
	if m.CoveredUntilSeq != 41 {
		t.Errorf("CoveredUntilSeq = %d，期望 41", m.CoveredUntilSeq)
	}
	if m.ObjectCount != 2 {
		t.Errorf("ObjectCount = %d，期望 2", m.ObjectCount)
	}
	if m.VersionCount != 3 {
		t.Errorf("VersionCount = %d，期望 3", m.VersionCount)
	}
	if m.TotalBytes != 600 {
		t.Errorf("TotalBytes = %d，期望 600", m.TotalBytes)
	}
	if len(m.Objects) != 2 {
		t.Fatalf("Objects = %d 组，期望 2", len(m.Objects))
	}
	if m.Objects[0].ObjectID != "obj_a" || m.Objects[1].ObjectID != "obj_b" {
		t.Errorf("对象应按 object_id 升序: %s, %s", m.Objects[0].ObjectID, m.Objects[1].ObjectID)
	}
	if len(m.Objects[0].Versions) != 2 {
		t.Fatalf("obj_a 版本数 = %d，期望 2", len(m.Objects[0].Versions))
	}
	if m.Objects[0].Versions[0].VersionID != "ver_1" || m.Objects[0].Versions[1].VersionID != "ver_2" {
		t.Errorf("版本应按 created_at 升序: %s, %s",
			m.Objects[0].Versions[0].VersionID, m.Objects[0].Versions[1].VersionID)
	}
	v2 := m.Objects[0].Versions[1]
	if !v2.Pinned || v2.CheckpointKind != "pre_restore" {
		t.Errorf("pin/checkpoint_kind 应逐字透传: pinned=%v kind=%s", v2.Pinned, v2.CheckpointKind)
	}
	if v2.CreatedAt != "2026-11-29T03:00:00Z" {
		t.Errorf("created_at 应为 RFC3339 UTC: %q", v2.CreatedAt)
	}
	if m.Objects[0].CurrentVersionID != "cur" || m.Objects[0].LogicalPath != "/saves/obj_a.dat" {
		t.Errorf("对象级字段应来自联查: %+v", m.Objects[0])
	}
}

// TestBuildManifestEmpty 空目标（空库）也要产出合法 manifest。
func TestBuildManifestEmpty(t *testing.T) {
	m := buildManifest(nil, 0, "0.1.0", time.Date(2026, 11, 29, 3, 30, 0, 0, time.UTC))
	if m.ObjectCount != 0 || m.VersionCount != 0 || m.TotalBytes != 0 {
		t.Errorf("空库计数字段应为 0: %+v", m)
	}
	if m.Objects == nil {
		// 允许 nil（JSON 里是 null）或空数组；此处只要求不 panic、计数正确。
		t.Log("Objects 为 nil，JSON 输出为 null")
	}
}
