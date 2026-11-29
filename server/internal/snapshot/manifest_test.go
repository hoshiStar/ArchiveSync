package snapshot

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// fixtureManifest 返回一份带完整字段的 manifest，供往返与冻结字段测试复用。
func fixtureManifest() *Manifest {
	return &Manifest{
		SchemaVersion:   1,
		LastSnapshotAt:  "2026-11-29T03:30:00Z",
		ServerVersion:   "0.1.0",
		CoveredUntilSeq: 41,
		ObjectCount:     2,
		VersionCount:    5,
		TotalBytes:      2429,
		Objects: []ManifestObject{
			{
				ObjectID:         "obj_aaaa",
				LogicalPath:      "/GameSaves/SimTest/save01.dat",
				Name:             "save01.dat",
				CurrentVersionID: "ver_0002",
				Versions: []ManifestVersion{
					{
						VersionID:      "ver_0002",
						StorageKey:     "objects/obj_aaaa/ver_0002",
						Size:           548,
						ContentHash:    "aaa111",
						CheckpointKind: "pre_restore",
						Pinned:         true,
						CreatedAt:      "2026-11-29T03:00:00Z",
					},
					{
						VersionID:      "ver_0001",
						StorageKey:     "objects/obj_aaaa/ver_0001",
						Size:           512,
						ContentHash:    "bbb222",
						CheckpointKind: "recent",
						Pinned:         false,
						CreatedAt:      "2026-11-28T03:00:00Z",
					},
				},
			},
			{
				ObjectID:         "obj_bbbb",
				LogicalPath:      "/GameSaves/SimTest/save02.dat",
				Name:             "save02.dat",
				CurrentVersionID: "ver_0003",
				Versions: []ManifestVersion{
					{
						VersionID:      "ver_0003",
						StorageKey:     "objects/obj_bbbb/ver_0003",
						Size:           1369,
						ContentHash:    "ccc333",
						CheckpointKind: "manual",
						Pinned:         true,
						CreatedAt:      "2026-11-29T01:00:00Z",
					},
				},
			},
		},
	}
}

// TestManifestJSONFrozenSchema 锁定设计 §3.2 的 schema v1 冻结字段：
// 字段名逐字一致、无多余字段、出现顺序与设计文档样例一致（便于人工 diff 与
// 下游工具按序读取）。
func TestManifestJSONFrozenSchema(t *testing.T) {
	m := fixtureManifest()
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("序列化 manifest 失败: %v", err)
	}
	raw := string(body)

	// 顶层字段：名集合精确等于冻结集合，且按设计文档样例顺序出现。
	topKeys := []string{"manifest_version", "last_snapshot_at", "server_version",
		"covered_until_seq", "object_count", "version_count", "total_bytes", "objects"}
	assertFrozenKeys(t, raw, topKeys, "manifest 顶层")

	// 对象字段。
	objKeys := []string{"object_id", "logical_path", "name", "current_version_id", "versions"}
	assertFrozenKeys(t, raw, objKeys, "manifest 对象")

	// 版本字段。
	verKeys := []string{"version_id", "storage_key", "size", "content_hash",
		"checkpoint_kind", "pinned", "created_at"}
	assertFrozenKeys(t, raw, verKeys, "manifest 版本")

	// 键集合不能有多余字段：反序列化成 map 数键数。
	var top map[string]any
	if err := json.Unmarshal(body, &top); err != nil {
		t.Fatalf("反序列化失败: %v", err)
	}
	if len(top) != len(topKeys) {
		t.Errorf("manifest 顶层字段数 = %d，期望 %d（冻结 schema 不允许多余字段）: %v",
			len(top), len(topKeys), raw)
	}
	objs, ok := top["objects"].([]any)
	if !ok || len(objs) == 0 {
		t.Fatalf("objects 应为非空数组: %v", raw)
	}
	objRaw, err := json.Marshal(objs[0])
	if err != nil {
		t.Fatal(err)
	}
	var objDecoded map[string]any
	if err := json.Unmarshal(objRaw, &objDecoded); err != nil {
		t.Fatalf("反序列化对象失败: %v", err)
	}
	if len(objDecoded) != len(objKeys) {
		t.Errorf("对象字段数 = %d，期望 %d（冻结 schema 不允许多余字段）", len(objDecoded), len(objKeys))
	}
	versions, ok := objDecoded["versions"].([]any)
	if !ok || len(versions) == 0 {
		t.Fatalf("versions 应为非空数组")
	}
	verRaw, err := json.Marshal(versions[0])
	if err != nil {
		t.Fatal(err)
	}
	var verDecoded map[string]any
	if err := json.Unmarshal(verRaw, &verDecoded); err != nil {
		t.Fatalf("反序列化版本失败: %v", err)
	}
	if len(verDecoded) != len(verKeys) {
		t.Errorf("版本字段数 = %d，期望 %d（冻结 schema 不允许多余字段）", len(verDecoded), len(verKeys))
	}
}

// assertFrozenKeys 断言 raw JSON 中这批键都存在，且出现顺序与给定顺序一致。
func assertFrozenKeys(t *testing.T, raw string, keys []string, what string) {
	t.Helper()
	pos := -1
	for _, key := range keys {
		idx := strings.Index(raw, `"`+key+`":`)
		if idx < 0 {
			t.Errorf("%s 缺少冻结字段 %q", what, key)
			continue
		}
		if idx <= pos {
			t.Errorf("%s 字段 %q 出现顺序与设计文档不一致（%d <= %d）", what, key, idx, pos)
		}
		pos = idx
	}
}

// TestManifestRoundTripAtomic 验证写→读往返一致，且重复写是「原子替换」：
// 覆盖旧内容、不留临时文件。
func TestManifestRoundTripAtomic(t *testing.T) {
	dir := t.TempDir()
	want := fixtureManifest()

	if err := WriteManifest(dir, want); err != nil {
		t.Fatalf("WriteManifest 失败: %v", err)
	}
	got, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest 失败: %v", err)
	}
	if got == nil {
		t.Fatal("LoadManifest 返回 nil，期望读回刚写入的 manifest")
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("往返不一致:\n got: %+v\nwant: %+v", got, want)
	}

	// 覆盖写：内容替换 + tmp 无残留。
	want.LastSnapshotAt = "2026-11-29T09:00:00Z"
	want.CoveredUntilSeq = 42
	if err := WriteManifest(dir, want); err != nil {
		t.Fatalf("覆盖 WriteManifest 失败: %v", err)
	}
	got, err = LoadManifest(dir)
	if err != nil {
		t.Fatalf("第二次 LoadManifest 失败: %v", err)
	}
	if got.LastSnapshotAt != "2026-11-29T09:00:00Z" || got.CoveredUntilSeq != 42 {
		t.Errorf("覆盖写后内容未替换: last=%q seq=%d", got.LastSnapshotAt, got.CoveredUntilSeq)
	}
	assertDirEmpty(t, filepath.Join(dir, "tmp"))
}

// TestLoadManifestMissing 目录里没有 manifest.json 时返回 (nil, nil)，
// 由调用方决定「当作空清单」。
func TestLoadManifestMissing(t *testing.T) {
	dir := t.TempDir()
	got, err := LoadManifest(dir)
	if err != nil {
		t.Fatalf("LoadManifest 对不存在文件应不报错，得到: %v", err)
	}
	if got != nil {
		t.Errorf("LoadManifest = %+v，期望 nil", got)
	}
}

// TestLoadManifestCorruptFails manifest 损坏必须显式报错：
// 引擎不能把损坏清单当空清单（那会触发全量重拷并覆盖真相源）。
func TestLoadManifestCorruptFails(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), []byte("{not-json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadManifest(dir); err == nil {
		t.Fatal("LoadManifest 对损坏 JSON 应报错，得到 nil")
	}
}

func assertDirEmpty(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		t.Fatalf("读取目录 %s 失败: %v", dir, err)
	}
	if len(entries) != 0 {
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("目录 %s 应为空，实际: %v", dir, names)
	}
}
