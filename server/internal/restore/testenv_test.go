package restore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"archivesync/server/internal/metadata"
	"archivesync/server/internal/snapshot"
	"archivesync/server/internal/storage"
)

// drillEnv 搭一套「主存储 + 第二副本」的真实环境。
//
// 恢复测试的输入不是手工拼的 manifest，而是 P1-3.1 快照引擎的真实产物
// （manifest/runs/DB/objects 的文件名与布局全部来自引擎）——恢复器测的
// 就是它将来真正要面对的目录。
type drillEnv struct {
	root    string
	dataDir string
	destDir string
	db      *metadata.DB
	store   *storage.LocalStore
}

func newDrillEnv(t *testing.T) *drillEnv {
	t.Helper()
	root := t.TempDir()
	env := &drillEnv{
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
	t.Cleanup(func() {
		// destroyMainStorage 可能已提前关库并置 nil（发现⑦），跳过即可。
		if env.db != nil {
			env.db.Close()
		}
	})
	// objects.user_id 外键指向 users：与 serve() 相同，先建固定用户行。
	if err := env.db.EnsureUser(ctx, metadata.DefaultUserID, "演练用户"); err != nil {
		t.Fatalf("初始化用户记录失败: %v", err)
	}
	env.store, err = storage.NewLocal(env.dataDir)
	if err != nil {
		t.Fatalf("初始化对象存储失败: %v", err)
	}
	return env
}

// upload 写一版内容并登记元数据（与 snapshot 包引擎测试同口径）。
func (e *drillEnv) upload(t *testing.T, objectID, logicalPath, content string) metadata.ObjectVersion {
	t.Helper()
	ctx := context.Background()
	obj, ver, _, err := e.db.UpsertObject(ctx, metadata.DefaultUserID, metadata.ObjectInput{
		ID:          objectID,
		LogicalPath: logicalPath,
		Name:        filepath.Base(logicalPath),
		Size:        int64(len(content)),
		ContentHash: hashOf(content),
	})
	if err != nil {
		t.Fatalf("登记对象元数据失败: %v", err)
	}
	blob, err := e.store.Put(ctx, obj.ID, ver.ID, strings.NewReader(content), 0)
	if err != nil {
		t.Fatalf("写入主存储内容失败: %v", err)
	}
	if blob.ContentHash != hashOf(content) {
		t.Fatalf("主存储哈希不一致: %s != %s", blob.ContentHash, hashOf(content))
	}
	return ver
}

// runSnapshot 用快照引擎产出真实第二副本，返回 manifest 与运行记录。
func (e *drillEnv) runSnapshot(t *testing.T) (*snapshot.Manifest, *snapshot.RunRecord) {
	t.Helper()
	eng, err := snapshot.NewEngine(e.db.DB, e.store, snapshot.Options{
		UserID:        metadata.DefaultUserID,
		ServerVersion: "0.1.0-test",
		DestDir:       e.destDir,
	})
	if err != nil {
		t.Fatalf("构造快照引擎失败: %v", err)
	}
	rec, err := eng.Run(context.Background(), "schedule")
	if err != nil {
		t.Fatalf("快照执行失败: %v", err)
	}
	m, err := snapshot.LoadManifest(e.destDir)
	if err != nil || m == nil {
		t.Fatalf("读取 manifest 失败: %v", err)
	}
	return m, rec
}

// destroyMainStorage 模拟「主存储被毁」：整个 dataDir 原地清空。
//
// 先显式关掉元数据库再清空：Windows 上 SQLite 打开中的库文件（含 WAL 旁路）
// 不能被 RemoveAll，会报「被另一进程使用」——POSIX 允许 unlink 打开中的文件，
// 所以 macOS 上从未暴露（验收发现⑦，2026-11-29 Windows 实机回归）。
// 演练语义本来就要求「库已随主存储一起被毁」，先关库更贴合口径。
// t.Cleanup 里的 Close 依然会跑：sql.DB.Close 幂等，重复调用安全。
func (e *drillEnv) destroyMainStorage(t *testing.T) {
	t.Helper()
	if e.db != nil {
		if err := e.db.Close(); err != nil {
			t.Fatalf("关闭元数据库失败: %v", err)
		}
		e.db = nil
	}
	if err := os.RemoveAll(e.dataDir); err != nil {
		t.Fatalf("清空主存储失败: %v", err)
	}
}

// writeRunRecordFile 直接往 runs/ 落一条运行记录 JSON（测试伪造记录用，
// 字段契约与 snapshot.RunRecord 一致）。
func (e *drillEnv) writeRunRecordFile(t *testing.T, ts string, rec *snapshot.RunRecord) {
	t.Helper()
	dir := filepath.Join(e.destDir, "runs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建 runs 目录失败: %v", err)
	}
	body, err := json.Marshal(rec)
	if err != nil {
		t.Fatalf("序列化运行记录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, ts+".json"), body, 0o644); err != nil {
		t.Fatalf("写运行记录失败: %v", err)
	}
}

func hashOf(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// sha256File 流式计算文件 SHA-256（测试断言用）。
func sha256File(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("打开 %s 失败: %v", path, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		t.Fatalf("计算 %s 哈希失败: %v", path, err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// quickCheckDB 对指定 DB 文件跑 PRAGMA quick_check，返回结果字符串。
func quickCheckDB(t *testing.T, path string) string {
	t.Helper()
	d, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro")
	if err != nil {
		t.Fatalf("打开 DB 失败: %v", err)
	}
	defer d.Close()
	var res string
	if err := d.QueryRow("PRAGMA quick_check").Scan(&res); err != nil {
		t.Fatalf("PRAGMA quick_check 失败: %v", err)
	}
	return res
}

// openReadOnlyDB 以只读模式打开一个 SQLite 文件（测试查恢复库用）。
func openReadOnlyDB(path string) (*sql.DB, error) {
	return sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro")
}

// manifestVersionKey 返回 manifest 里某个对象第 idx 个版本的 storage_key。
func manifestVersionKey(t *testing.T, m *snapshot.Manifest, objectIdx, versionIdx int) string {
	t.Helper()
	if objectIdx >= len(m.Objects) {
		t.Fatalf("manifest 只有 %d 个对象，取第 %d 个越界", len(m.Objects), objectIdx)
	}
	versions := m.Objects[objectIdx].Versions
	if versionIdx >= len(versions) {
		t.Fatalf("对象 %s 只有 %d 个版本，取第 %d 个越界", m.Objects[objectIdx].ObjectID, len(versions), versionIdx)
	}
	return versions[versionIdx].StorageKey
}
