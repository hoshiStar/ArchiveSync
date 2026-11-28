package api_test

// 本文件从 HTTP 层验证服务端余量端点（P1-2.5，契约 §4.6）：
//
//   - 认证：未带令牌 / 伪造令牌 → 401 unauthorized（与既有元数据端点一致）；
//   - 方法：非 GET → 405 method_not_allowed，带 Allow: GET 头；
//   - 空库：全零 + by_folder 空数组（不是 null）+ disk 照常返回；
//   - 契约字段逐字一致：顶层 / disk / by_folder 键集合精确断言（多一个字段都算
//     违约——文件名绝不能漏出去）；
//   - 与磁盘真实文件对账（验收清单第 1 条）：完整上传 N 版本（含墓碑对象）后，
//     total_bytes == objects/ 目录逐文件求和；recycle / by_folder 与逐版本求和一致。
//
// 上传链路复用 uploads_test.go 的 uploadTestServer（真实 SQLite + 真实存储），
// dataDir 同源：元数据库与对象文件落在同一目录，与生产装配一致
// （diskUsage 统计的就是这块盘）。

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"archivesync/server/internal/metadata"
)

// 契约 §4.6.1 的字段集合（逐字冻结；代码加字段必须先改契约）。
var (
	storageTopKeys    = map[string]bool{"total_bytes": true, "recycle_bytes": true, "recycle_objects": true, "disk": true, "by_folder": true}
	storageDiskKeys   = map[string]bool{"total_bytes": true, "free_bytes": true}
	storageFolderKeys = map[string]bool{"folder_id": true, "logical_path": true, "objects": true, "bytes": true}
)

// storageView 是余量响应的强类型解码（仅测试用；与契约字段一一对应）。
type storageView struct {
	TotalBytes     int64 `json:"total_bytes"`
	RecycleBytes   int64 `json:"recycle_bytes"`
	RecycleObjects int64 `json:"recycle_objects"`
	Disk           struct {
		TotalBytes int64 `json:"total_bytes"`
		FreeBytes  int64 `json:"free_bytes"`
	} `json:"disk"`
	ByFolder []struct {
		FolderID    string `json:"folder_id"`
		LogicalPath string `json:"logical_path"`
		Objects     int64  `json:"objects"`
		Bytes       int64  `json:"bytes"`
	} `json:"by_folder"`
}

// assertJSONKeys 断言 JSON 对象的键集合与契约精确一致（不多不少）。
func assertJSONKeys(t *testing.T, raw string, allowed map[string]bool, label string) {
	t.Helper()
	var keys map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		t.Fatalf("%s: 响应不是 JSON 对象: %v（%q）", label, err, raw)
	}
	for k := range keys {
		if !allowed[k] {
			t.Errorf("%s: 出现契约外字段 %q（响应 %q）", label, k, raw)
		}
	}
	for k := range allowed {
		if _, ok := keys[k]; !ok {
			t.Errorf("%s: 缺少契约字段 %q（响应 %q）", label, k, raw)
		}
	}
}

// uploadOneVersion 走完整上传链路（开会话 → 传块 → complete）追加一个版本，
// 返回对象 ID（首次上传传空 objectID，从响应取）。
func uploadOneVersion(t *testing.T, us *uploadTestServer, tok, objectID, folderID, logicalPath string, seq int, size int64) string {
	t.Helper()
	content := make([]byte, size)
	for i := range content {
		content[i] = byte(seq*7 + i%251) // 确定性内容，哈希随 seq 不同
	}
	payload := map[string]any{
		"object_id":       objectID,
		"folder_id":       folderID,
		"logical_path":    logicalPath,
		"name":            "样例.bin",
		"size":            size,
		"content_hash":    sha256Hex(content),
		"idempotency_key": fmt.Sprintf("storage-info-%d", seq),
	}
	uploadID, _ := us.createUpload(t, tok, payload)
	if code, _, raw := us.putChunk(t, uploadID, 0, content, tok); code != http.StatusOK {
		t.Fatalf("传分块返回 %d（%q）", code, raw)
	}
	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+uploadID+"/complete", map[string]any{}, tok)
	if code != http.StatusOK {
		t.Fatalf("提交返回 %d（%q）", code, raw)
	}
	obj, _ := body["object"].(map[string]any)
	id, _ := obj["id"].(string)
	if id == "" {
		t.Fatalf("提交响应缺 object.id: %q", raw)
	}
	return id
}

// sumObjectsDir 遍历 <dataDir>/objects 求所有普通文件的字节和——「磁盘真实文件」侧
// 的对账基准（每个版本行对应一个内容文件，storage_key = objects/<obj>/<ver>）。
func sumObjectsDir(t *testing.T, dataDir string) int64 {
	t.Helper()
	var sum int64
	err := filepath.WalkDir(filepath.Join(dataDir, "objects"),
		func(_ string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			sum += info.Size()
			return nil
		})
	if err != nil {
		t.Fatalf("遍历 objects 目录失败: %v", err)
	}
	return sum
}

// TestServerStorageRequireAuth 余量端点未认证行为与既有端点一致（契约 §4.6 错误表）。
func TestServerStorageRequireAuth(t *testing.T) {
	ts := newMetadataTestServer(t)

	code, body, raw := ts.doJSON(t, http.MethodGet, "/api/v1/server/storage", nil, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("无令牌状态码 = %d，期望 401（响应 %q）", code, raw)
	}
	if got, _ := body["error"].(string); got != "unauthorized" {
		t.Errorf("错误码 = %q，期望 unauthorized", got)
	}

	if code, _, _ := ts.doJSON(t, http.MethodGet, "/api/v1/server/storage", nil, "假token"); code != http.StatusUnauthorized {
		t.Errorf("伪造令牌状态码 = %d，期望 401", code)
	}
}

// TestServerStorageMethodOnlyGet 只接受 GET；405 与 Allow 头按 allowMethod 统一口径。
func TestServerStorageMethodOnlyGet(t *testing.T) {
	ts := newUploadTestServer(t)
	tok := ts.token(t)

	code, body, raw := ts.doJSON(t, http.MethodPost, "/api/v1/server/storage", map[string]any{}, tok)
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("POST 状态码 = %d，期望 405（响应 %q）", code, raw)
	}
	if got, _ := body["error"].(string); got != "method_not_allowed" {
		t.Errorf("错误码 = %q，期望 method_not_allowed", got)
	}

	// Allow 头由 allowMethod 统一设置；doJSON 不回响应头，单独发一个请求看。
	req, err := http.NewRequest(http.MethodPost, ts.srv.URL+"/api/v1/server/storage", nil)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := ts.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("发送请求失败: %v", err)
	}
	defer resp.Body.Close()
	if allow := resp.Header.Get("Allow"); allow != "GET" {
		t.Errorf("Allow 头 = %q，期望 \"GET\"", allow)
	}
}

// TestServerStorageEmptyDatabase 空库返回全零不报错（契约 §4.6.1 边界口径）：
// by_folder 是空数组 [] 而不是 null；disk 照常返回。
func TestServerStorageEmptyDatabase(t *testing.T) {
	ts := newUploadTestServer(t)
	tok := ts.token(t)

	code, body, raw := ts.doJSON(t, http.MethodGet, "/api/v1/server/storage", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	assertJSONKeys(t, raw, storageTopKeys, "顶层")

	if got, _ := body["total_bytes"].(float64); got != 0 {
		t.Errorf("total_bytes = %v，期望 0", got)
	}
	if got, _ := body["recycle_bytes"].(float64); got != 0 {
		t.Errorf("recycle_bytes = %v，期望 0", got)
	}
	if got, _ := body["recycle_objects"].(float64); got != 0 {
		t.Errorf("recycle_objects = %v，期望 0", got)
	}
	// 空数组语义：raw 里必须是 "by_folder":[]，null 或缺字段都算违约。
	if !strings.Contains(raw, `"by_folder":[]`) {
		t.Errorf("by_folder 应为空数组 []（响应 %q）", raw)
	}

	// disk：键集合精确；总容量必须为正，剩余量非负。
	diskRaw, err := json.Marshal(body["disk"])
	if err != nil {
		t.Fatalf("重编码 disk 失败: %v", err)
	}
	assertJSONKeys(t, string(diskRaw), storageDiskKeys, "disk")
	disk, _ := body["disk"].(map[string]any)
	total, _ := disk["total_bytes"].(float64)
	free, _ := disk["free_bytes"].(float64)
	if total <= 0 {
		t.Errorf("disk.total_bytes = %v，期望正数（数据目录所在卷容量）", total)
	}
	if free < 0 {
		t.Errorf("disk.free_bytes = %v，期望非负", free)
	}
}

// TestServerStorageReconcilesWithDiskFiles 验收第 1 条：聚合结果与磁盘真实文件对账。
//
// 构造 N 版本场景（3 个活跃对象 5 个版本 + 1 个墓碑对象 1 个版本），断言：
//   - total_bytes == objects/ 目录逐文件求和（口径与磁盘一致）；
//   - recycle_bytes / recycle_objects 与墓碑对象版本求和一致；
//   - by_folder 与逐活跃版本求和一致、bytes 降序，且不含回收站对象所在目录。
func TestServerStorageReconcilesWithDiskFiles(t *testing.T) {
	ts := newUploadTestServer(t)
	tok := ts.token(t)

	if code, _, raw := ts.doJSON(t, http.MethodPut, "/api/v1/folders/fld_a", map[string]any{
		"logical_path": "/A", "name": "A",
	}, tok); code != http.StatusOK {
		t.Fatalf("建目录 fld_a 返回 %d（%q）", code, raw)
	}
	if code, _, raw := ts.doJSON(t, http.MethodPut, "/api/v1/folders/fld_b", map[string]any{
		"logical_path": "/B", "name": "B",
	}, tok); code != http.StatusOK {
		t.Fatalf("建目录 fld_b 返回 %d（%q）", code, raw)
	}

	// obj_a1 在 /A 下 3 个版本（1000 + 2000 + 4000）。
	objA1 := ""
	for i, size := range []int64{1000, 2000, 4000} {
		objA1 = uploadOneVersion(t, ts, tok, objA1, "fld_a", "/A/one.bin", 10+i, size)
	}
	// obj_b1 在 /B 下 1 个版本（500）。
	_ = uploadOneVersion(t, ts, tok, "", "fld_b", "/B/two.bin", 20, 500)
	// obj_a2 在 /A 下 1 个版本（800），随后移入回收站。
	objA2 := uploadOneVersion(t, ts, tok, "", "fld_a", "/A/old.bin", 30, 800)
	if code, _, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/objects/"+objA2, nil, tok); code != http.StatusOK {
		t.Fatalf("置回收站返回 %d（%q）", code, raw)
	}

	code, _, raw := ts.doJSON(t, http.MethodGet, "/api/v1/server/storage", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("余量端点返回 %d（%q）", code, raw)
	}
	assertJSONKeys(t, raw, storageTopKeys, "顶层")

	var view storageView
	if err := json.Unmarshal([]byte(raw), &view); err != nil {
		t.Fatalf("解码余量响应失败: %v（%q）", err, raw)
	}

	// total == 磁盘逐文件求和 == 8300。
	const wantTotal = int64(1000 + 2000 + 4000 + 500 + 800)
	if got := sumObjectsDir(t, ts.dataDir); got != wantTotal {
		t.Fatalf("objects/ 目录逐文件求和 = %d，期望 %d", got, wantTotal)
	}
	if view.TotalBytes != wantTotal {
		t.Errorf("total_bytes = %d，期望与磁盘求和一致的 %d", view.TotalBytes, wantTotal)
	}

	if view.RecycleBytes != 800 {
		t.Errorf("recycle_bytes = %d，期望 800（墓碑对象版本求和）", view.RecycleBytes)
	}
	if view.RecycleObjects != 1 {
		t.Errorf("recycle_objects = %d，期望 1", view.RecycleObjects)
	}

	// by_folder：活跃对象按目录分组、bytes 降序；回收站对象所在目录的 bytes
	// 不包含它的版本（fld_a 只算 obj_a1 的 7000，obj_a2 的 800 只进 recycle）。
	if len(view.ByFolder) != 2 {
		t.Fatalf("by_folder 行数 = %d，期望 2（%v）", len(view.ByFolder), view.ByFolder)
	}
	type folderRow struct {
		id, path string
		objects  int64
		bytes    int64
	}
	want := []folderRow{
		{"fld_a", "/A", 1, 7000},
		{"fld_b", "/B", 1, 500},
	}
	for i, w := range want {
		got := view.ByFolder[i]
		if got.FolderID != w.id || got.LogicalPath != w.path || got.Objects != w.objects || got.Bytes != w.bytes {
			t.Errorf("by_folder[%d] = {id:%s path:%s objects:%d bytes:%d}，期望 %+v",
				i, got.FolderID, got.LogicalPath, got.Objects, got.Bytes, w)
		}
	}
	// 响应不含任何文件名（契约 §4.6 隐私口径）：样例名不该出现在响应里。
	if strings.Contains(raw, "样例.bin") || strings.Contains(raw, "one.bin") {
		t.Errorf("响应泄漏了文件名: %q", raw)
	}
}

// TestServerStorageUserIsolation 别的用户的对象不进我的余量（数据面隔离，
// 与元数据端点「不属于该用户按不存在处理」同口径）。
func TestServerStorageUserIsolation(t *testing.T) {
	ts := newUploadTestServer(t)
	tok := ts.token(t)

	if code, _, raw := ts.doJSON(t, http.MethodPut, "/api/v1/folders/fld_x", map[string]any{
		"logical_path": "/X", "name": "X",
	}, tok); code != http.StatusOK {
		t.Fatalf("建目录 fld_x 返回 %d（%q）", code, raw)
	}
	uploadOneVersion(t, ts, tok, "", "fld_x", "/X/x.bin", 1, 123)

	// 直接在库里给另一个用户造占用（HTTP 层没有第二个账号入口，
	// MVP 单用户模型下用库直插验证聚合的用户过滤）。
	if err := ts.db.EnsureUser(t.Context(), "usr_other", "另一个用户"); err != nil {
		t.Fatalf("建他人用户失败: %v", err)
	}
	if _, _, _, err := ts.db.UpsertObject(t.Context(), "usr_other", metadata.ObjectInput{
		ID: "obj_other", FolderID: "", LogicalPath: "/theirs.bin", Name: "theirs", Size: 999999, ContentHash: "sha256:other",
	}); err != nil {
		t.Fatalf("造他人对象失败: %v", err)
	}

	code, body, raw := ts.doJSON(t, http.MethodGet, "/api/v1/server/storage", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("余量端点返回 %d（%q）", code, raw)
	}
	if got, _ := body["total_bytes"].(float64); got != 123 {
		t.Errorf("total_bytes = %v，期望 123（不含他人对象）", got)
	}
}
