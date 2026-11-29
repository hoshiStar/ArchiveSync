package snapshot

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"archivesync/server/internal/metadata"
	"archivesync/server/internal/storage"
)

// testEnv 是引擎测试的完整环境：主 dataDir（元数据库 + 对象存储）+ 第二副本 destDir。
type testEnv struct {
	root    string
	dataDir string
	destDir string
	db      *metadata.DB
	store   *storage.LocalStore
	eng     *Engine
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	root := t.TempDir()
	env := &testEnv{
		root:    root,
		dataDir: filepath.Join(root, "data"),
		destDir: filepath.Join(root, "backup"),
	}
	ctx := context.Background()
	var err error
	env.db, err = metadata.Open(ctx, env.dataDir)
	if err != nil {
		t.Fatalf("打开元数据库失败: %v", err)
	}
	t.Cleanup(func() { env.db.Close() })
	// objects.user_id 外键指向 users：与 serve() 相同，先建固定用户行。
	if err := env.db.EnsureUser(ctx, metadata.DefaultUserID, "测试用户"); err != nil {
		t.Fatalf("初始化用户记录失败: %v", err)
	}

	env.store, err = storage.NewLocal(env.dataDir)
	if err != nil {
		t.Fatalf("初始化对象存储失败: %v", err)
	}
	env.eng, err = NewEngine(env.db.DB, env.store, Options{
		UserID:        metadata.DefaultUserID,
		ServerVersion: "0.1.0",
		DestDir:       env.destDir,
	})
	if err != nil {
		t.Fatalf("构造快照引擎失败: %v", err)
	}
	// 固定时钟：快照时间戳与记录可断言。
	base := time.Date(2026, 11, 29, 3, 30, 0, 0, time.UTC)
	now := base
	env.eng.clock = func() time.Time {
		now = now.Add(time.Second)
		return now
	}
	return env
}

// upload 在主存储写入一版内容并登记元数据，返回版本行。
func (env *testEnv) upload(t *testing.T, objectID, logicalPath, content string) metadata.ObjectVersion {
	t.Helper()
	ctx := context.Background()
	obj, ver, _, err := env.db.UpsertObject(ctx, metadata.DefaultUserID, metadata.ObjectInput{
		ID:          objectID,
		LogicalPath: logicalPath,
		Name:        filepath.Base(logicalPath),
		Size:        int64(len(content)),
		ContentHash: hashOf(content),
	})
	if err != nil {
		t.Fatalf("登记对象元数据失败: %v", err)
	}
	blob, err := env.store.Put(ctx, obj.ID, ver.ID, strings.NewReader(content), 0)
	if err != nil {
		t.Fatalf("写入主存储内容失败: %v", err)
	}
	if blob.ContentHash != hashOf(content) {
		t.Fatalf("主存储哈希不一致: %s != %s", blob.ContentHash, hashOf(content))
	}
	return ver
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// mainStorageSnapshot 给主存储 objects/ 下所有文件做「相对路径 → SHA-256」快照，
// 用于断言快照过程对主存储零影响。
func (env *testEnv) mainStorageSnapshot(t *testing.T) map[string]string {
	t.Helper()
	root := filepath.Join(env.dataDir, "objects")
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		body, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out[rel] = hashOf(string(body))
		return nil
	})
	if err != nil {
		t.Fatalf("扫描主存储失败: %v", err)
	}
	return out
}

// manifestStorageKeys 返回现有 manifest 覆盖的 storage_key 集合。
func (env *testEnv) manifestStorageKeys(t *testing.T) map[string]bool {
	t.Helper()
	m, err := LoadManifest(env.destDir)
	if err != nil {
		t.Fatalf("读取 manifest 失败: %v", err)
	}
	keys := map[string]bool{}
	if m == nil {
		return keys
	}
	for _, obj := range m.Objects {
		for _, v := range obj.Versions {
			keys[v.StorageKey] = true
		}
	}
	return keys
}

// quickCheckResult 对指定 DB 文件跑 PRAGMA quick_check，返回结果字符串。
func quickCheckResult(t *testing.T, path string) string {
	t.Helper()
	d, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro")
	if err != nil {
		t.Fatalf("打开 DB 快照失败: %v", err)
	}
	defer d.Close()
	var res string
	if err := d.QueryRow("PRAGMA quick_check").Scan(&res); err != nil {
		t.Fatalf("PRAGMA quick_check 失败: %v", err)
	}
	return res
}

// runRecordFiles 列出 runs/ 下的记录文件名。
func (env *testEnv) runRecordFiles(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(env.destDir, "runs"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("读取 runs 目录失败: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

// dbFiles 列出 db/ 下的 DB 快照文件名。
func (env *testEnv) dbFiles(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(env.destDir, "db"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatalf("读取 db 目录失败: %v", err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func assertNoTmpLeftovers(t *testing.T, destDir string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(destDir, "tmp"))
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		t.Fatalf("读取 tmp 目录失败: %v", err)
	}
	if len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Errorf("tmp/ 应无残留，实际: %v", names)
	}
}

// TestEngineRunFirstSnapshot 首次快照：目录布局、manifest 与主存储逐字一致
// （含 pin/checkpoint_kind）、DB 快照 quick_check 通过、covered_until_seq 对得上。
func TestEngineRunFirstSnapshot(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	v1 := env.upload(t, "obj_save01", "/GameSaves/Sim/save01.dat", "save01-content-v1")
	v2 := env.upload(t, "obj_save01", "/GameSaves/Sim/save01.dat", "save01-content-v2")
	v3 := env.upload(t, "obj_save02", "/GameSaves/Sim/save02.dat", "save02-content-v1")
	// 手动固定 save01 v1；save02 回滚到 v3 之前的 v3（构造 pre_restore 检查点）。
	if _, err := env.db.PinVersion(ctx, metadata.DefaultUserID, v1.ID, true, nil, "", time.Now()); err != nil {
		t.Fatalf("PinVersion 失败: %v", err)
	}
	// 先给 save02 再传一版，回滚后原 current 变 pre_restore。
	v4 := env.upload(t, "obj_save02", "/GameSaves/Sim/save02.dat", "save02-content-v2")
	if _, _, err := env.db.RestoreVersion(ctx, metadata.DefaultUserID, "obj_save02", v3.ID, "", time.Now()); err != nil {
		t.Fatalf("RestoreVersion 失败: %v", err)
	}

	rec, err := env.eng.Run(ctx, "schedule")
	if err != nil {
		t.Fatalf("Run 失败: %v", err)
	}
	if rec == nil || rec.Status != statusSuccess {
		t.Fatalf("运行记录状态 = %+v，期望 success", rec)
	}
	if rec.CopiedFiles != 4 {
		t.Errorf("CopiedFiles = %d，期望 4", rec.CopiedFiles)
	}
	if rec.DBFile == "" {
		t.Error("运行记录应包含 db_file")
	}

	// 目录布局。
	for _, name := range []string{"manifest.json", "db", "objects", "runs", "tmp"} {
		if _, err := os.Stat(filepath.Join(env.destDir, name)); err != nil {
			t.Errorf("dest_dir 缺少 %s: %v", name, err)
		}
	}

	// manifest 与主存储现状逐字一致。
	m, err := LoadManifest(env.destDir)
	if err != nil || m == nil {
		t.Fatalf("读取 manifest 失败: %v", err)
	}
	if m.SchemaVersion != 1 || m.ServerVersion != "0.1.0" {
		t.Errorf("manifest 元字段不符: %+v", m)
	}
	if m.ObjectCount != 2 || m.VersionCount != 4 || m.TotalBytes != int64(len("save01-content-v1"))*2+int64(len("save02-content-v1"))+int64(len("save02-content-v2")) {
		t.Errorf("manifest 计数字段不符: objects=%d versions=%d bytes=%d", m.ObjectCount, m.VersionCount, m.TotalBytes)
	}
	byObj := map[string]ManifestObject{}
	for _, o := range m.Objects {
		byObj[o.ObjectID] = o
	}
	s01 := byObj["obj_save01"]
	if s01.CurrentVersionID != v2.ID || len(s01.Versions) != 2 {
		t.Fatalf("save01 manifest 不符: %+v", s01)
	}
	for _, v := range s01.Versions {
		switch v.VersionID {
		case v1.ID:
			if !v.Pinned || v.CheckpointKind != "manual" {
				t.Errorf("v1 应为 manual pin: pinned=%v kind=%s", v.Pinned, v.CheckpointKind)
			}
		case v2.ID:
			if v.Pinned || v.CheckpointKind != "recent" {
				t.Errorf("v2 应为 recent 未固定: pinned=%v kind=%s", v.Pinned, v.CheckpointKind)
			}
		}
		if v.ContentHash != hashOf("save01-content-v1") && v.ContentHash != hashOf("save01-content-v2") {
			t.Errorf("版本哈希不符: %s", v.ContentHash)
		}
		if !strings.HasPrefix(v.StorageKey, "objects/obj_save01/") {
			t.Errorf("storage_key 形式不符: %s", v.StorageKey)
		}
	}
	s02 := byObj["obj_save02"]
	if s02.CurrentVersionID != v3.ID {
		t.Errorf("save02 当前版本应为回滚后的 v3")
	}
	preRestoreSeen := false
	for _, v := range s02.Versions {
		if v.VersionID == v4.ID {
			if !v.Pinned || v.CheckpointKind != "pre_restore" {
				t.Errorf("v4 应为 pre_restore 检查点: pinned=%v kind=%s", v.Pinned, v.CheckpointKind)
			}
			preRestoreSeen = true
		}
	}
	if !preRestoreSeen {
		t.Error("manifest 缺少 pre_restore 版本")
	}

	// DB 快照可用且一致。
	dbPath := filepath.Join(env.destDir, "db", rec.DBFile)
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("DB 快照不存在: %v", err)
	}
	if res := quickCheckResult(t, dbPath); res != "ok" {
		t.Errorf("quick_check = %s，期望 ok", res)
	}

	// covered_until_seq 与主库一致。
	var mainSeq int64
	if err := env.db.QueryRow("SELECT COALESCE(MAX(seq),0) FROM changelog").Scan(&mainSeq); err != nil {
		t.Fatal(err)
	}
	if rec.CoveredUntilSeq != mainSeq {
		t.Errorf("covered_until_seq = %d，主库 = %d", rec.CoveredUntilSeq, mainSeq)
	}

	assertNoTmpLeftovers(t, env.destDir)
}

// TestEngineSnapshotIdempotent 验收①：连跑两遍，第二遍 0 复制、manifest 语义稳定。
func TestEngineSnapshotIdempotent(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.upload(t, "obj_a", "/saves/a.dat", "content-a-v1")
	env.upload(t, "obj_b", "/saves/b.dat", "content-b-v1")

	rec1, err := env.eng.Run(ctx, "schedule")
	if err != nil {
		t.Fatalf("第一遍 Run 失败: %v", err)
	}
	if rec1.CopiedFiles != 2 {
		t.Errorf("第一遍 CopiedFiles = %d，期望 2", rec1.CopiedFiles)
	}
	m1, err := LoadManifest(env.destDir)
	if err != nil || m1 == nil {
		t.Fatalf("读取 manifest 失败: %v", err)
	}

	rec2, err := env.eng.Run(ctx, "schedule")
	if err != nil {
		t.Fatalf("第二遍 Run 失败: %v", err)
	}
	if rec2.CopiedFiles != 0 {
		t.Errorf("第二遍 CopiedFiles = %d，期望 0（幂等）", rec2.CopiedFiles)
	}
	m2, err := LoadManifest(env.destDir)
	if err != nil || m2 == nil {
		t.Fatalf("读取 manifest 失败: %v", err)
	}
	if !reflectDeepEqualKeys(t, m1, m2) {
		t.Error("两遍 manifest 覆盖集合应完全一致")
	}
	if m2.ObjectCount != m1.ObjectCount || m2.VersionCount != m1.VersionCount || m2.TotalBytes != m1.TotalBytes {
		t.Errorf("manifest 计数漂移: %+v vs %+v", m1, m2)
	}
	if m2.LastSnapshotAt == m1.LastSnapshotAt {
		t.Error("第二遍应刷新 last_snapshot_at（最近一次快照时间）")
	}
	if len(env.runRecordFiles(t)) != 2 {
		t.Errorf("runs 记录数 = %d，期望 2", len(env.runRecordFiles(t)))
	}
}

// reflectDeepEqualKeys 比较两份 manifest 的对象/版本集合（storage_key + hash + pin 等
// 全字段）是否一致，忽略 last_snapshot_at。
func reflectDeepEqualKeys(t *testing.T, a, b *Manifest) bool {
	t.Helper()
	strip := func(m *Manifest) *Manifest {
		cp := *m
		cp.LastSnapshotAt = ""
		return &cp
	}
	return fmt.Sprintf("%+v", strip(a)) == fmt.Sprintf("%+v", strip(b))
}

// TestEngineSnapshotIncrementAfterUploadAndPrune 验收②：快照后新增 2 版本 +
// 裁剪 1 版本 → 再快照只复制 2 个新 storage_key；manifest 与主存储 retention
// 现状精确一致。
func TestEngineSnapshotIncrementAfterUploadAndPrune(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.upload(t, "obj_a", "/saves/a.dat", "a-v1")
	env.upload(t, "obj_a", "/saves/a.dat", "a-v2")
	if _, err := env.eng.Run(ctx, "schedule"); err != nil {
		t.Fatalf("第一遍 Run 失败: %v", err)
	}
	before := env.manifestStorageKeys(t)
	if len(before) != 2 {
		t.Fatalf("首轮 manifest 应覆盖 2 个版本，实际 %d", len(before))
	}

	// 新增 2 版本。
	env.upload(t, "obj_a", "/saves/a.dat", "a-v3")
	env.upload(t, "obj_b", "/saves/b.dat", "b-v1")
	// 裁剪 1 版本：keep=2 保留 current（a-v3）与次新（a-v2），裁掉最旧的 a-v1。
	pruneResult, err := env.db.PruneVersions(ctx, metadata.DefaultUserID, "obj_a", 2)
	if err != nil {
		t.Fatalf("PruneVersions 失败: %v", err)
	}
	if len(pruneResult.Pruned) != 1 {
		t.Fatalf("应恰好裁掉 1 个版本，实际 %d", len(pruneResult.Pruned))
	}
	pruned := pruneResult.Pruned[0]
	// 与 api.Lifecycle 同口径：DB 行已删，调用方在事务外删盘。
	if err := env.store.Delete(ctx, pruned.StorageKey); err != nil {
		t.Fatalf("删除被裁剪版本的主存储文件失败: %v", err)
	}

	rec, err := env.eng.Run(ctx, "schedule")
	if err != nil {
		t.Fatalf("第二遍 Run 失败: %v", err)
	}
	if rec.CopiedFiles != 2 {
		t.Errorf("增量复制数 = %d，期望 2", rec.CopiedFiles)
	}
	after := env.manifestStorageKeys(t)
	if len(after) != 3 {
		t.Errorf("manifest 版本数 = %d，期望 3（新增 2、裁剪 1）", len(after))
	}
	// 裁剪的版本必须从 manifest 消失；新版本必须出现。
	var foundPruned bool
	for key := range after {
		if key == pruned.StorageKey {
			foundPruned = true
		}
	}
	if foundPruned {
		t.Errorf("被裁剪版本 %s 不应再出现在 manifest", pruned.StorageKey)
	}
	// manifest 与主存储 DB 的版本集合精确一致。
	want := map[string]bool{}
	rows, err := env.db.Query("SELECT storage_key FROM object_versions")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		want[k] = true
	}
	if fmt.Sprint(want) != fmt.Sprint(after) {
		t.Errorf("manifest 与 DB 版本集合不一致:\n manifest: %v\n DB:       %v", after, want)
	}
}

// TestEngineSnapshotDBConsistencyWithConcurrentUpload 验收③：快照期间并发上传
// → 本轮不含新版本、下轮补齐；quick_check 通过。
//
// 用 afterDBSnapshot 钩子在「DB 快照已定格」之后、目标清单读取之前提交上传，
// 确定性地模拟并发上传窗口（D6：上传不进本轮）。
func TestEngineSnapshotDBConsistencyWithConcurrentUpload(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	env.upload(t, "obj_a", "/saves/a.dat", "a-v1")
	if _, err := env.eng.Run(ctx, "schedule"); err != nil {
		t.Fatalf("首轮 Run 失败: %v", err)
	}

	concurrent := env.upload(t, "obj_a", "/saves/a.dat", "a-v2-concurrent")
	_ = concurrent
	// 重新挂钩子：下一轮 DB 快照定格后再上传一版（模拟快照期间并发的另一次上传）。
	env.eng.hookAfterDBSnapshot = func() {
		env.upload(t, "obj_b", "/saves/b.dat", "b-during-snapshot")
	}
	rec2, err := env.eng.Run(ctx, "schedule")
	if err != nil {
		t.Fatalf("第二轮 Run 失败: %v", err)
	}
	if rec2.CopiedFiles != 1 {
		t.Errorf("本轮 CopiedFiles = %d，期望 1（a-v2 在 DB 快照前已落库，属本轮）", rec2.CopiedFiles)
	}
	keys := env.manifestStorageKeys(t)
	if len(keys) != 2 {
		t.Errorf("本轮 manifest 应含 2 个版本，实际 %v", keys)
	}
	// 本轮 covered seq 应小于主库当前 seq（钩子里的上传已推进主库）。
	var mainSeq int64
	if err := env.db.QueryRow("SELECT COALESCE(MAX(seq),0) FROM changelog").Scan(&mainSeq); err != nil {
		t.Fatal(err)
	}
	if rec2.CoveredUntilSeq >= mainSeq {
		t.Errorf("covered seq %d 应小于主库 %d（并发上传不进本轮）", rec2.CoveredUntilSeq, mainSeq)
	}
	// DB 快照与 manifest 同源：快照 DB 里只有旧版本，quick_check 通过。
	dbPath := filepath.Join(env.destDir, "db", rec2.DBFile)
	if res := quickCheckResult(t, dbPath); res != "ok" {
		t.Errorf("quick_check = %s", res)
	}
	var versionRows int
	if err := env.db.QueryRow("SELECT COUNT(*) FROM object_versions").Scan(&versionRows); err != nil {
		t.Fatal(err)
	}
	if versionRows != 3 {
		t.Errorf("主库版本数 = %d，期望 3（快照前上传 + 钩子里的并发上传都已落库，只是后者不进本轮快照）", versionRows)
	}
	// 快照 DB 里只有 2 个版本（a-v1 + a-v2），钩子里的上传不进本轮。
	snapDB, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	var snapVersions int
	if err := snapDB.QueryRow("SELECT COUNT(*) FROM object_versions").Scan(&snapVersions); err != nil {
		t.Fatal(err)
	}
	snapDB.Close()
	if snapVersions != 2 {
		t.Errorf("快照 DB 版本数 = %d，期望 2（本轮不含并发上传）", snapVersions)
	}

	// 下轮补齐。
	env.eng.hookAfterDBSnapshot = nil
	rec3, err := env.eng.Run(ctx, "schedule")
	if err != nil {
		t.Fatalf("第三轮 Run 失败: %v", err)
	}
	if rec3.CopiedFiles != 1 {
		t.Errorf("下轮 CopiedFiles = %d，期望 1（补齐并发上传的版本）", rec3.CopiedFiles)
	}
	if keys := env.manifestStorageKeys(t); len(keys) != 3 {
		t.Errorf("最终 manifest 版本数 = %d，期望 3", len(keys))
	}
}

// TestEngineSnapshotCrashSafety 验收④：复制中途注入失败（模拟被 kill）→
// 主存储零影响、tmp 残留下轮清理、下一轮成功。
func TestEngineSnapshotCrashSafety(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	v1 := env.upload(t, "obj_a", "/saves/a.dat", "a-v1")
	v2 := env.upload(t, "obj_b", "/saves/b.dat", "b-v1")
	if _, err := env.eng.Run(ctx, "schedule"); err != nil {
		t.Fatalf("首轮 Run 失败: %v", err)
	}
	m1Body, err := os.ReadFile(filepath.Join(env.destDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}

	// 新增 2 版本后，注入复制失败（模拟复制中途被 kill：一部分文件已落、
	// 一个文件写了一半、后面的文件永远不会发生）。
	env.upload(t, "obj_a", "/saves/a.dat", "a-v2")
	victim := env.upload(t, "obj_c", "/saves/c.dat", "c-v1")
	// 基线在注入前取：之后主存储只应被断言为「原样」。
	mainBefore := env.mainStorageSnapshot(t)
	env.eng.hookCopyFile = func(key string) error {
		if key == victim.StorageKey {
			// 模拟半途而废：留一个 .part 残留（真实 kill 场景 tmp 会有残留），
			// 然后报错中断该文件的复制。
			part := filepath.Join(env.destDir, "tmp", "part-crash-sim.part")
			if err := os.WriteFile(part, []byte("half-written"), 0o644); err != nil {
				t.Errorf("写崩溃模拟残留失败: %v", err)
			}
			return fmt.Errorf("simulated crash during copy")
		}
		return nil
	}
	rec2, err := env.eng.Run(ctx, "schedule")
	if err == nil {
		t.Fatal("注入失败后 Run 应报错")
	}
	if rec2 == nil || rec2.Status != statusFailed {
		t.Fatalf("运行记录应为 failed: %+v", rec2)
	}
	if rec2.DBFile != "" {
		t.Errorf("失败轮的运行记录不应引用已回收的 DB 快照: %q", rec2.DBFile)
	}
	if len(rec2.FailedFiles) != 1 || rec2.FailedFiles[0].StorageKey != victim.StorageKey {
		t.Errorf("失败清单不符: %+v", rec2.FailedFiles)
	}
	// 主存储零影响。
	if mainAfter := env.mainStorageSnapshot(t); fmt.Sprint(mainAfter) != fmt.Sprint(mainBefore) {
		t.Error("主存储被快照过程改动（红线）")
	}
	// 注入的 .part 残留被本轮失败路径清理。
	assertNoTmpLeftovers(t, env.destDir)
	// 失败轮的 DB 已被回收，db/ 只剩首轮成功 DB。
	if dbs := env.dbFiles(t); len(dbs) != 1 {
		t.Errorf("db/ 文件数 = %d，期望 1（失败轮 DB 回收）", len(dbs))
	}
	// manifest 保持旧全集（真相源不指向没复制完的文件）。
	m2Body, err := os.ReadFile(filepath.Join(env.destDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(m2Body) != string(m1Body) {
		t.Error("失败轮不应改写 manifest.json")
	}

	// 崩溃残留（外部模拟 kill -9 后的场景）：tmp 半成品 + 未登记 DB 孤儿。
	if err := os.WriteFile(filepath.Join(env.destDir, "tmp", "part-stale.part"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	orphanDB := filepath.Join(env.destDir, "db", "archivesync-20991231T000000.db")
	if err := os.WriteFile(orphanDB, []byte("not-a-db"), 0o644); err != nil {
		t.Fatal(err)
	}

	env.eng.hookCopyFile = nil
	rec3, err := env.eng.Run(ctx, "schedule")
	if err != nil {
		t.Fatalf("下一轮 Run 失败: %v", err)
	}
	if rec3.CopiedFiles != 2 {
		t.Errorf("下一轮 CopiedFiles = %d，期望 2（补齐 a-v2 与 c-v1）", rec3.CopiedFiles)
	}
	keys := env.manifestStorageKeys(t)
	if len(keys) != 4 {
		t.Errorf("manifest 版本数 = %d，期望 4", len(keys))
	}
	if !keys[victim.StorageKey] || !keys[v2.StorageKey] || !keys[v1.StorageKey] {
		t.Errorf("manifest 应补齐全部版本: %v", keys)
	}
	assertNoTmpLeftovers(t, env.destDir)
	// db/ = 首轮成功 DB + 本轮成功 DB；孤儿 DB 被清理。
	dbs := env.dbFiles(t)
	if len(dbs) != 2 {
		t.Errorf("db/ 文件数 = %v，期望 2 份成功 DB", dbs)
	}
	for _, name := range dbs {
		if name == "archivesync-20991231T000000.db" {
			t.Errorf("崩溃孤儿 DB 应被清理，db/ = %v", dbs)
		}
	}
	// 主存储仍然零影响。
	if mainAfter := env.mainStorageSnapshot(t); fmt.Sprint(mainAfter) != fmt.Sprint(mainBefore) {
		t.Error("主存储被快照过程改动（红线，第二轮）")
	}
}

// TestEngineSnapshotHashMismatchFailsFile 复制出的内容与 content_hash 对不上
// 时：该文件记 failed、本轮不写 manifest、下轮重试（D7 逐文件对账）。
func TestEngineSnapshotHashMismatchFailsFile(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()

	ver := env.upload(t, "obj_a", "/saves/a.dat", "original-content")
	// 篡改主存储文件内容（模拟磁盘静默损坏），保持等长（16 字节）让
	// 哈希对账成为唯一能拦住它的检查。DB 哈希不变。
	if err := os.WriteFile(filepath.Join(env.dataDir, "objects", "obj_a", ver.ID), []byte("XXXXXXXXXXXXXXXX"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec, err := env.eng.Run(ctx, "schedule")
	if err == nil {
		t.Fatal("哈希对账失败应让本轮失败")
	}
	if rec == nil || len(rec.FailedFiles) != 1 {
		t.Fatalf("失败清单不符: %+v", rec)
	}
	if !strings.Contains(rec.FailedFiles[0].Error, "SHA-256") {
		t.Errorf("失败原因应是对账失败: %s", rec.FailedFiles[0].Error)
	}
	// 副本侧不能留下对不上账的文件。
	if _, err := os.Stat(filepath.Join(env.destDir, "objects", "obj_a", ver.ID)); !os.IsNotExist(err) {
		t.Errorf("对账失败的文件不应落位: %v", err)
	}
	if m, _ := LoadManifest(env.destDir); m != nil {
		t.Error("首轮失败不应写出 manifest")
	}
}

// TestEngineRunMutualExclusion 进程内互斥：快照执行中再次 Run 返回 ErrInProgress。
func TestEngineRunMutualExclusion(t *testing.T) {
	env := newTestEnv(t)
	env.upload(t, "obj_a", "/saves/a.dat", "content")

	env.eng.mu.Lock() // 模拟另一轮快照正在进行
	defer env.eng.mu.Unlock()

	if _, err := env.eng.Run(context.Background(), "manual"); err != ErrInProgress {
		t.Fatalf("并发 Run 应返回 ErrInProgress，得到 %v", err)
	}
}

// TestEngineRunContextCanceled ctx 取消时本轮失败且不留半成品。
func TestEngineRunContextCanceled(t *testing.T) {
	env := newTestEnv(t)
	env.upload(t, "obj_a", "/saves/a.dat", "content")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := env.eng.Run(ctx, "schedule"); err == nil {
		t.Fatal("ctx 已取消时 Run 应失败")
	}
	assertNoTmpLeftovers(t, env.destDir)
}

// TestEngineOptionsDefaults Options 归一化：keep 值取设计默认，dest_dir 缺失报错。
func TestEngineOptionsDefaults(t *testing.T) {
	dir := t.TempDir()
	db, err := metadata.Open(context.Background(), filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store, err := storage.NewLocal(filepath.Join(dir, "data"))
	if err != nil {
		t.Fatal(err)
	}

	if _, err := NewEngine(db.DB, store, Options{DestDir: ""}); err == nil {
		t.Error("dest_dir 为空应报错")
	}
	eng, err := NewEngine(db.DB, store, Options{DestDir: filepath.Join(dir, "dest")})
	if err != nil {
		t.Fatalf("构造失败: %v", err)
	}
	if eng.keepRuns != 30 || eng.keepDB != 3 {
		t.Errorf("keep 默认值应为 30/3，得到 %d/%d", eng.keepRuns, eng.keepDB)
	}
	if eng.userID == "" {
		t.Error("userID 默认值不应为空（单用户产品取 DefaultUserID）")
	}
}

// TestEngineRetentionCleanup 保留策略接线：keep_runs/keep_db 生效，
// 且清理后至少保留最新一份成功 DB 与对应记录（恢复可用性下限）。
func TestEngineRetentionCleanup(t *testing.T) {
	env := newTestEnv(t)
	env.eng.keepRuns = 2
	env.eng.keepDB = 1
	ctx := context.Background()

	env.upload(t, "obj_a", "/saves/a.dat", "content-v1")
	for i := 0; i < 3; i++ {
		if _, err := env.eng.Run(ctx, "schedule"); err != nil {
			t.Fatalf("第 %d 轮 Run 失败: %v", i+1, err)
		}
		env.upload(t, "obj_a", "/saves/a.dat", fmt.Sprintf("content-v%d", i+2))
	}
	if runs := env.runRecordFiles(t); len(runs) > 2 {
		t.Errorf("runs 记录数 = %d，期望不超过 keep_runs=2", len(runs))
	}
	if dbs := env.dbFiles(t); len(dbs) != 1 {
		t.Errorf("db/ 文件数 = %d，期望恰好 keep_db=1", len(dbs))
	}
	// 保留下来的 DB 必须是最新成功轮的（恢复语义），且 quick_check 通过。
	recs, err := ReadRunRecords(env.destDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) == 0 || recs[len(recs)-1].Status != statusSuccess {
		t.Fatalf("应保留最新成功记录: %+v", recs)
	}
	dbPath := filepath.Join(env.destDir, "db", recs[len(recs)-1].DBFile)
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("最新成功记录引用的 DB 不在: %v", err)
	}
	if res := quickCheckResult(t, dbPath); res != "ok" {
		t.Errorf("保留的 DB quick_check = %s", res)
	}
}

// TestEngineSourceFileMissing 主存储缺文件（版本行在、文件被外部删掉）时
// 该文件记 failed，不崩溃、不写 manifest，下一轮仍按同样方式失败直到修复。
func TestEngineSourceFileMissing(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	ver := env.upload(t, "obj_a", "/saves/a.dat", "content")
	if err := os.Remove(filepath.Join(env.dataDir, "objects", "obj_a", ver.ID)); err != nil {
		t.Fatal(err)
	}
	rec, err := env.eng.Run(ctx, "schedule")
	if err == nil {
		t.Fatal("主存储缺文件应让本轮失败")
	}
	if rec == nil || len(rec.FailedFiles) != 1 {
		t.Fatalf("失败清单不符: %+v", rec)
	}
	assertNoTmpLeftovers(t, env.destDir)
}

// TestEngineInProgressFlag InProgress 标记（P1-3.2 状态端点的「进行中」口径）：
// 空闲为 false；Run 执行中为 true（调度轮与手动轮同源）；结束后回到 false。
// 用 hookAfterDBSnapshot 在 DB 快照定格后挡住执行流，确定性地观察「执行中」窗口。
func TestEngineInProgressFlag(t *testing.T) {
	env := newTestEnv(t)
	env.upload(t, "obj_a", "/saves/a.dat", "content")

	if env.eng.InProgress() {
		t.Fatal("空闲引擎 InProgress 应为 false")
	}

	started := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	env.eng.hookAfterDBSnapshot = func() {
		once.Do(func() {
			close(started)
			<-release
		})
	}

	done := make(chan error, 1)
	go func() {
		_, err := env.eng.Run(context.Background(), "manual")
		done <- err
	}()

	<-started
	if !env.eng.InProgress() {
		t.Error("Run 执行中 InProgress 应为 true")
	}
	// 互斥入口在执行中返回 ErrInProgress（调度侧同一条路径）。
	if _, err := env.eng.Run(context.Background(), "manual"); !errors.Is(err, ErrInProgress) {
		t.Errorf("执行中再次 Run 应返回 ErrInProgress，得到 %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("首轮 Run 失败: %v", err)
	}
	if env.eng.InProgress() {
		t.Error("Run 结束后 InProgress 应回到 false")
	}
}
