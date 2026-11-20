// 本文件验证版本裁剪与回收站生命周期的 HTTP 与编排语义（任务 #11）。
//
// 覆盖：
//   - 上传 7 个版本后库里只剩 5 个，且被裁版本的磁盘文件真的被删（filepath.Walk 计数）；
//   - 恢复端点 200 / 404 / 409 / 401 / 405，恢复后能重新下载；
//   - 30 天清理两个方向：未超期不删、超期「对象 + 版本 + 磁盘」三处都无残留；
//   - 清理/裁剪的 changelog 有对应 op 记录。
//
// 与 metadata 层测试的分工：那边断言 SQL 与事务，这边断言「编排顺序」与
// 「磁盘真的被删」，所以必须用真实存储 + 真实 HTTP，不能造替身。
package api_test

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"archivesync/server/internal/api"
	"archivesync/server/internal/auth"
	"archivesync/server/internal/device"
	"archivesync/server/internal/metadata"
	"archivesync/server/internal/storage"
)

// lifecycleTestServer 是装配了生命周期服务的测试服务端。
type lifecycleTestServer struct {
	*uploadTestServer
	life *api.Lifecycle
}

// newLifecycleTestServer 建装配了生命周期服务的测试服务端。
//
// 不复用 newUploadTestServer 再改 handler：httptest.Server 一创建就开始服务，
// 事后替换 Handler 会和正在处理的请求抢同一个字段。这里从零装配一次，
// 顺带把上传服务换成带裁剪钩子的版本（上传新版本后自动裁剪旧版本）。
func newLifecycleTestServer(t *testing.T) *lifecycleTestServer {
	t.Helper()

	dataDir := t.TempDir()
	db, err := metadata.Open(t.Context(), dataDir)
	if err != nil {
		t.Fatalf("打开元数据库失败: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if err := db.EnsureUser(t.Context(), metadata.DefaultUserID, "测试用户"); err != nil {
		t.Fatalf("初始化用户失败: %v", err)
	}

	store, err := storage.NewLocal(dataDir)
	if err != nil {
		t.Fatalf("初始化存储失败: %v", err)
	}

	life := api.NewLifecycleService(db, store)
	authSvc := auth.NewService(db, metadata.DefaultUserID, auth.Options{})
	devSvc := device.NewService(db)
	upSvc := api.NewUploadServiceWithPruner(db, store, life)
	downSvc := api.NewDownloadService(db, store)

	handler := api.NewWithLifecycle(db, dataDir, "test", authSvc, devSvc, db, upSvc, downSvc, life).Handler()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	return &lifecycleTestServer{
		uploadTestServer: &uploadTestServer{handler: handler, db: db, store: store, srv: srv, dataDir: dataDir},
		life:             life,
	}
}

// countFilesUnder 递归数某目录下的文件个数（目录不存在返回 0）。
//
// 白砚在预审里要求用 filepath.Walk 计数验证磁盘删除，而不是只查 DB 行数：
// 行删了但磁盘文件还在是最隐蔽的泄漏，只有走一遍磁盘才看得见。
func countFilesUnder(t *testing.T, root string) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(root, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.IsDir() {
			n++
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("遍历 %s 失败: %v", root, err)
	}
	return n
}

// uploadVersion 给已有对象再传一个新版本，返回新版本 ID。
func (ls *lifecycleTestServer) uploadVersion(t *testing.T, tok, objectID string, content []byte, idemKey string) string {
	t.Helper()

	hash := sha256Hex(content)
	code, created, raw := ls.doJSON(t, http.MethodPost, "/api/v1/uploads", map[string]any{
		"object_id":       objectID,
		"logical_path":    "/Documents",
		"name":            "report.bin",
		"size":            len(content),
		"content_hash":    hash,
		"idempotency_key": idemKey,
	}, tok)
	if code != http.StatusOK {
		t.Fatalf("创建版本上传会话返回 %d，期望 200，体 %s", code, raw)
	}
	uploadID, _ := created["upload_id"].(string)

	code, _, raw = ls.putChunk(t, uploadID, 0, content, tok)
	if code != http.StatusOK {
		t.Fatalf("上传分块返回 %d，期望 200，体 %s", code, raw)
	}
	code, body, raw := ls.doJSON(t, http.MethodPost, "/api/v1/uploads/"+uploadID+"/complete", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("提交上传返回 %d，期望 200，体 %s", code, raw)
	}
	ver, _ := body["version"].(map[string]any)
	versionID, _ := ver["id"].(string)
	if versionID == "" {
		t.Fatalf("提交响应没有版本 ID: %s", raw)
	}
	return versionID
}

// TestUploadPrunesOldVersions 上传 7 个版本后只剩 5 个，且被裁版本的磁盘文件被删掉。
func TestUploadPrunesOldVersions(t *testing.T) {
	ls := newLifecycleTestServer(t)
	tok := ls.token(t)

	// 第 1 个版本走正常播种链路。
	objectID, _, _ := ls.seedObject(t, tok, "report.bin", []byte("v1"), "prune-1")

	// 再传 6 个，凑满 7 个版本。
	for i := 2; i <= 7; i++ {
		content := []byte("version-" + itoa64(int64(i)) + "-payload")
		ls.uploadVersion(t, tok, objectID, content, "prune-"+itoa64(int64(i)))
	}

	ctx := context.Background()
	var versionCount int
	if err := ls.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM object_versions WHERE object_id = ?`, objectID).Scan(&versionCount); err != nil {
		t.Fatalf("统计版本数失败: %v", err)
	}
	if versionCount != metadata.DefaultVersionsToKeep {
		t.Fatalf("版本行数 = %d，期望 %d（超出部分被裁剪）", versionCount, metadata.DefaultVersionsToKeep)
	}

	// 磁盘上该对象的文件数必须与版本行数一致——被裁版本的内容文件要真的删掉。
	objectDir := filepath.Join(ls.dataDir, "objects", objectID)
	if got := countFilesUnder(t, objectDir); got != metadata.DefaultVersionsToKeep {
		t.Fatalf("磁盘文件数 = %d，期望 %d（裁剪要同时删掉旧版本的存储文件）", got, metadata.DefaultVersionsToKeep)
	}

	// changelog 里必须有 prune 记录，条数等于被裁的 2 个版本。
	var pruneCount int
	if err := ls.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM changelog WHERE user_id = ? AND operation = ?`,
		metadata.DefaultUserID, metadata.OpPrune).Scan(&pruneCount); err != nil {
		t.Fatalf("统计 prune changelog 失败: %v", err)
	}
	if pruneCount != 2 {
		t.Fatalf("op=prune 条数 = %d，期望 2", pruneCount)
	}

	// 当前版本必须还在磁盘上、还能下载。
	var currentVersionID string
	if err := ls.db.QueryRowContext(ctx,
		`SELECT current_version_id FROM objects WHERE id = ?`, objectID).Scan(&currentVersionID); err != nil {
		t.Fatalf("读 current_version_id 失败: %v", err)
	}
	code, _, body := ls.getContent(t, objectID, tok, http.MethodGet)
	if code != http.StatusOK {
		t.Fatalf("裁剪后下载当前版本返回 %d，期望 200", code)
	}
	if len(body) == 0 {
		t.Fatalf("裁剪后下载到 0 字节，当前版本内容文件被误删了")
	}
}

// TestRestoreOverHTTP 恢复端点：未认证 401、不存在 404、未墓碑 409、正常 200 且能重新下载。
func TestRestoreOverHTTP(t *testing.T) {
	ls := newLifecycleTestServer(t)
	tok := ls.token(t)

	objectID, _, _ := ls.seedObject(t, tok, "restore-me.bin", []byte("restore-payload"), "restore-1")

	// 1) 未认证。
	code, _, raw := ls.doJSON(t, http.MethodPost, "/api/v1/objects/"+objectID+"/restore", nil, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("未认证恢复返回 %d，期望 401，体 %s", code, raw)
	}
	assertNoInternals(t, raw)

	// 2) 未墓碑 → 409 already_active。
	code, body, raw := ls.doJSON(t, http.MethodPost, "/api/v1/objects/"+objectID+"/restore", nil, tok)
	if code != http.StatusConflict {
		t.Fatalf("恢复未墓碑对象返回 %d，期望 409，体 %s", code, raw)
	}
	if got, _ := body["error"].(string); got != "already_active" {
		t.Fatalf("错误码 = %q，期望 already_active，体 %s", got, raw)
	}

	// 3) 删除后再下载必须 410。
	code, _, raw = ls.doJSON(t, http.MethodDelete, "/api/v1/objects/"+objectID, nil, tok)
	if code != http.StatusOK {
		t.Fatalf("删除对象返回 %d，期望 200，体 %s", code, raw)
	}
	code, _, _ = ls.getContent(t, objectID, tok, http.MethodGet)
	if code != http.StatusGone {
		t.Fatalf("墓碑对象下载返回 %d，期望 410", code)
	}

	// 4) 恢复 → 200，且响应里 tombstoned 为 false。
	code, body, raw = ls.doJSON(t, http.MethodPost, "/api/v1/objects/"+objectID+"/restore", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("恢复返回 %d，期望 200，体 %s", code, raw)
	}
	obj, _ := body["object"].(map[string]any)
	if obj == nil {
		t.Fatalf("恢复响应没有 object 字段: %s", raw)
	}
	if tomb, ok := obj["tombstoned"].(bool); !ok || tomb {
		t.Fatalf("恢复后 tombstoned = %v，期望 false，体 %s", obj["tombstoned"], raw)
	}

	// 5) 恢复后能重新下载，内容与上传时一致。
	code, header, downloaded := ls.getContent(t, objectID, tok, http.MethodGet)
	if code != http.StatusOK {
		t.Fatalf("恢复后下载返回 %d，期望 200", code)
	}
	if string(downloaded) != "restore-payload" {
		t.Fatalf("恢复后下载内容 = %q，期望 restore-payload", string(downloaded))
	}
	if got := header.Get("X-Content-SHA256"); got != sha256Hex([]byte("restore-payload")) {
		t.Fatalf("恢复后下载哈希头 = %q，与上传内容不符", got)
	}

	// 6) 恢复不存在的对象 → 404。
	code, _, raw = ls.doJSON(t, http.MethodPost, "/api/v1/objects/obj_missing/restore", nil, tok)
	if code != http.StatusNotFound {
		t.Fatalf("恢复不存在对象返回 %d，期望 404，体 %s", code, raw)
	}
	assertNoInternals(t, raw)

	// 7) 方法不对 → 405 且带 Allow: POST。
	// 405 断言要看响应头，而 doJSON 只回状态码/JSON/原文，所以另发一次原始请求。
	req405, err := http.NewRequest(http.MethodGet, ls.srv.URL+"/api/v1/objects/"+objectID+"/restore", nil)
	if err != nil {
		t.Fatalf("构造 405 请求失败: %v", err)
	}
	req405.Header.Set("Authorization", "Bearer "+tok)
	resp405, err := ls.srv.Client().Do(req405)
	if err != nil {
		t.Fatalf("发送 405 请求失败: %v", err)
	}
	defer resp405.Body.Close()
	if resp405.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET 恢复端点返回 %d，期望 405", resp405.StatusCode)
	}
	if allow := resp405.Header.Get("Allow"); !strings.Contains(allow, http.MethodPost) {
		t.Fatalf("405 响应 Allow = %q，期望包含 POST", allow)
	}

	// 恢复必须写一条 op=restore。
	var restoreCount int
	if err := ls.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM changelog WHERE user_id = ? AND operation = ?`,
		metadata.DefaultUserID, metadata.OpRestore).Scan(&restoreCount); err != nil {
		t.Fatalf("统计 restore changelog 失败: %v", err)
	}
	if restoreCount != 1 {
		t.Fatalf("op=restore 条数 = %d，期望 1", restoreCount)
	}
}

// TestPurgeExpiredOverHTTP 30 天清理两个方向：未超期不删，超期「对象 + 版本 + 磁盘」全清。
//
// 时钟注入用 Lifecycle.WithClock，不 sleep 真等 30 天。
func TestPurgeExpiredOverHTTP(t *testing.T) {
	ls := newLifecycleTestServer(t)
	tok := ls.token(t)

	oldID, oldVersionID, _ := ls.seedObject(t, tok, "old.bin", []byte("old-payload"), "purge-old")
	freshID, _, _ := ls.seedObject(t, tok, "fresh.bin", []byte("fresh-payload"), "purge-fresh")

	// 把两个对象都删除，但「删除时间」拉开：old 是 40 天前，fresh 是 10 天前。
	now := time.Now()
	if _, err := ls.db.TombstoneObject(context.Background(), metadata.DefaultUserID, oldID, now.Add(-40*24*time.Hour)); err != nil {
		t.Fatalf("给 old 置墓碑失败: %v", err)
	}
	if _, err := ls.db.TombstoneObject(context.Background(), metadata.DefaultUserID, freshID, now.Add(-10*24*time.Hour)); err != nil {
		t.Fatalf("给 fresh 置墓碑失败: %v", err)
	}

	// 用固定时钟跑清理：now 就是「现在」，保留期 30 天。
	fixed := ls.life.WithClock(func() time.Time { return now })
	out, err := fixed.PurgeExpired(context.Background(), metadata.DefaultUserID)
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if out.Objects != 1 {
		t.Fatalf("清理对象数 = %d，期望 1（只有 40 天前那个）", out.Objects)
	}
	if out.Versions != 1 {
		t.Fatalf("清理版本数 = %d，期望 1", out.Versions)
	}
	if out.FailedDeletes != 0 {
		t.Fatalf("删盘失败数 = %d，期望 0", out.FailedDeletes)
	}

	ctx := context.Background()

	// old 三处都必须消失：objects 行、版本行、磁盘文件。
	var oldAlive int
	if err := ls.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM objects WHERE id = ?`, oldID).Scan(&oldAlive); err != nil {
		t.Fatalf("查 old 对象失败: %v", err)
	}
	if oldAlive != 0 {
		t.Fatalf("old 的 objects 行还在，期望物理删除")
	}
	var oldVerCount int
	if err := ls.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM object_versions WHERE id = ?`, oldVersionID).Scan(&oldVerCount); err != nil {
		t.Fatalf("查 old 版本失败: %v", err)
	}
	if oldVerCount != 0 {
		t.Fatalf("old 的版本行还在，期望随对象一起删掉")
	}
	if files := countFilesUnder(t, filepath.Join(ls.dataDir, "objects", oldID)); files != 0 {
		t.Fatalf("old 目录下还有 %d 个磁盘文件，期望全删", files)
	}
	// 文件删干净后，objects/<object_id>/ 这个空目录也该被清掉：
	// 留着空目录会让「对象还在不在」靠目录数判断时得出错误结论。
	if _, statErr := os.Stat(filepath.Join(ls.dataDir, "objects", oldID)); !errors.Is(statErr, fs.ErrNotExist) {
		t.Fatalf("old 的对象目录仍然存在（statErr=%v），期望随文件一起清掉", statErr)
	}

	// fresh 必须原样留着（对象、版本、磁盘都在）。
	var freshAlive int
	if err := ls.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM objects WHERE id = ?`, freshID).Scan(&freshAlive); err != nil {
		t.Fatalf("查 fresh 对象失败: %v", err)
	}
	if freshAlive != 1 {
		t.Fatalf("fresh 被误删了，期望留库（才 10 天）")
	}
	if files := countFilesUnder(t, filepath.Join(ls.dataDir, "objects", freshID)); files != 1 {
		t.Fatalf("fresh 的磁盘文件数 = %d，期望 1（未超期不该动）", files)
	}

	// 清理必须写 op=purge。
	var purgeCount int
	if err := ls.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM changelog WHERE user_id = ? AND operation = ?`,
		metadata.DefaultUserID, metadata.OpPurge).Scan(&purgeCount); err != nil {
		t.Fatalf("统计 purge changelog 失败: %v", err)
	}
	if purgeCount != 1 {
		t.Fatalf("op=purge 条数 = %d，期望 1", purgeCount)
	}
}

// TestLifecycleDefaultsMatchDesignDoc 交叉断言两个包里的保留常量一致。
//
// 为什么单独一条：版本数的默认值在 metadata，上传服务与 storage 各持一份读取方，
// 有人改一边忘了另一边时，这条会立刻失败，而不是等用户发现「说好留 5 个变成 3 个」。
func TestLifecycleDefaultsMatchDesignDoc(t *testing.T) {
	if metadata.DefaultVersionsToKeep != 5 {
		t.Fatalf("DefaultVersionsToKeep = %d，设计文档第 60 行冻结为 5", metadata.DefaultVersionsToKeep)
	}
	if metadata.DefaultRecycleBinRetention != 30*24*time.Hour {
		t.Fatalf("DefaultRecycleBinRetention = %v，设计文档第 60/62 行冻结为 30 天",
			metadata.DefaultRecycleBinRetention)
	}
	// storage 的 tmp/ 回收阈值与会话有效期对齐，属于另一套逻辑，此处只断言它存在且为正。
	if storage.DefaultPartTTL <= 0 {
		t.Fatalf("storage.DefaultPartTTL = %v，期望正值", storage.DefaultPartTTL)
	}
}
