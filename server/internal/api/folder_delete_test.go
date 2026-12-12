package api_test

// 本文件从 HTTP 层验证「目录软删」端点（P2-S1，契约 §4.1）：
//
//   - DELETE /api/v1/folders/{id} 六种结果：200 删成功、200 幂等、409 有活跃对象、
//     409 有子目录、404 不存在、401 无令牌；
//   - 409 必须带 blocking 计数（客户端文案要填 {N} 个文件、{M} 个子文件夹）；
//   - 软删后 GET /api/v1/folders 仍返回该目录且 deleted:true；
//   - 软删写一条 entity_type=folder / operation=delete 的 changelog；
//   - 软删后 PUT 同 ID 能复活，changelog 记 operation=restore。

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// putFolder 是测试里的目录写入助手，返回 PUT 的响应体。
//
// parentID 传空串表示根目录；非空则建在它下面。父子关系只认 parent_id——
// logical_path 里的斜杠层级不参与判定，所以建子目录必须显式给 parent_id。
func putFolder(t *testing.T, ts *testServer, token, id, parentID, logicalPath, name string) map[string]any {
	t.Helper()

	payload := map[string]any{
		"logical_path": logicalPath,
		"name":         name,
	}
	if parentID != "" {
		payload["parent_id"] = parentID
	}

	code, body, raw := ts.doJSON(t, http.MethodPut, "/api/v1/folders/"+id, payload, token)
	if code != http.StatusOK {
		t.Fatalf("PUT 目录 %s 状态码 = %d，期望 200（响应 %q）", id, code, raw)
	}
	return body
}

// putObjectIn 是测试里的对象写入助手（需要 folder_id 时用它）。
func putObjectIn(t *testing.T, ts *testServer, token, id, folderID string) {
	t.Helper()

	code, _, raw := ts.doJSON(t, http.MethodPut, "/api/v1/objects/"+id, map[string]any{
		"folder_id":    folderID,
		"logical_path": "/GameSaves/" + id + ".sl2",
		"name":         id + ".sl2",
		"size":         100,
		"content_hash": "sha256:" + id,
	}, token)
	if code != http.StatusOK {
		t.Fatalf("PUT 对象 %s 状态码 = %d，期望 200（响应 %q）", id, code, raw)
	}
}

// countFolderChanges 数某个目录上的某类 changelog。
func countFolderChanges(t *testing.T, ts *testServer, folderID, operation string) int {
	t.Helper()

	var n int
	if err := ts.db.QueryRowContext(context.Background(),
		`SELECT COUNT(*) FROM changelog WHERE entity_type = 'folder' AND entity_id = ? AND operation = ?`,
		folderID, operation).Scan(&n); err != nil {
		t.Fatalf("统计目录 changelog 失败: %v", err)
	}
	return n
}

// TestDeleteFolderEndpointRequiresToken 验证 DELETE 目录端点受认证保护。
func TestDeleteFolderEndpointRequiresToken(t *testing.T) {
	ts := newMetadataTestServer(t)

	code, body, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/folders/fld_x", nil, "")
	if code != http.StatusUnauthorized {
		t.Fatalf("无令牌 DELETE 状态码 = %d，期望 401（响应 %q）", code, raw)
	}
	if got, _ := body["error"].(string); got != "unauthorized" {
		t.Fatalf("错误码 = %q，期望 unauthorized", got)
	}
}

// TestDeleteFolderEndpointEmptyFolder 验证空目录删除成功并回 deleted:true。
func TestDeleteFolderEndpointEmptyFolder(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "iPad Air 2", "iPadOS 15.8.2")

	putFolder(t, ts, token, "fld_del", "", "/Del", "Del")

	code, body, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/folders/fld_del", nil, token)
	if code != http.StatusOK {
		t.Fatalf("删除空目录状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if already, _ := body["already_deleted"].(bool); already {
		t.Errorf("首次删除 already_deleted = true，期望 false/缺省（响应 %q）", raw)
	}
	folder, ok := body["folder"].(map[string]any)
	if !ok {
		t.Fatalf("响应里没有 folder 对象: %q", raw)
	}
	if deleted, _ := folder["deleted"].(bool); !deleted {
		t.Fatalf("响应 folder.deleted = false，期望 true（响应 %q）", raw)
	}
	if got := countFolderChanges(t, ts, "fld_del", "delete"); got != 1 {
		t.Fatalf("folder/delete changelog 条数 = %d，期望 1", got)
	}
}

// TestDeleteFolderEndpointIdempotent 验证重复删除回 200 且 already_deleted:true，
// changelog 仍然只有一条。
func TestDeleteFolderEndpointIdempotent(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "iPad Air 2", "iPadOS 15.8.2")

	putFolder(t, ts, token, "fld_twice", "", "/Twice", "Twice")

	if code, _, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/folders/fld_twice", nil, token); code != http.StatusOK {
		t.Fatalf("首次删除状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	code, body, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/folders/fld_twice", nil, token)
	if code != http.StatusOK {
		t.Fatalf("重复删除状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if already, _ := body["already_deleted"].(bool); !already {
		t.Fatalf("重复删除 already_deleted = false，期望 true（响应 %q）", raw)
	}
	if got := countFolderChanges(t, ts, "fld_twice", "delete"); got != 1 {
		t.Fatalf("folder/delete changelog 条数 = %d，期望 1（幂等不写第二条）", got)
	}
}

// TestDeleteFolderEndpointRejectsActiveObjects 验证目录下有未删对象时 409，
// 且响应带 blocking.objects 计数——客户端文案要填这个数。
func TestDeleteFolderEndpointRejectsActiveObjects(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "iPad Air 2", "iPadOS 15.8.2")

	putFolder(t, ts, token, "fld_busy", "", "/Busy", "Busy")
	putObjectIn(t, ts, token, "obj_1", "fld_busy")
	putObjectIn(t, ts, token, "obj_2", "fld_busy")

	code, body, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/folders/fld_busy", nil, token)
	if code != http.StatusConflict {
		t.Fatalf("删除非空目录状态码 = %d，期望 409（响应 %q）", code, raw)
	}
	if got, _ := body["error"].(string); got != "folder_not_empty" {
		t.Fatalf("错误码 = %q，期望 folder_not_empty（响应 %q）", got, raw)
	}
	blocking, ok := body["blocking"].(map[string]any)
	if !ok {
		t.Fatalf("409 响应里没有 blocking 对象: %q", raw)
	}
	if got, _ := blocking["objects"].(float64); int(got) != 2 {
		t.Fatalf("blocking.objects = %v，期望 2（响应 %q）", blocking["objects"], raw)
	}
	if got, _ := blocking["child_folders"].(float64); int(got) != 0 {
		t.Fatalf("blocking.child_folders = %v，期望 0", blocking["child_folders"])
	}

	// 409 不能留下半删状态：目录必须还是「没删」。
	_, listBody, _ := ts.doJSON(t, http.MethodGet, "/api/v1/folders", nil, token)
	folders, _ := listBody["folders"].([]any)
	for _, item := range folders {
		f, _ := item.(map[string]any)
		if id, _ := f["id"].(string); id == "fld_busy" {
			if deleted, _ := f["deleted"].(bool); deleted {
				t.Fatal("409 之后目录被标成 deleted:true，期望仍是活跃目录")
			}
		}
	}
}

// TestDeleteFolderEndpointRejectsChildFolders 验证有未删子目录时 409 且计数正确。
func TestDeleteFolderEndpointRejectsChildFolders(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "iPad Air 2", "iPadOS 15.8.2")

	putFolder(t, ts, token, "fld_p", "", "/P", "P")
	putFolder(t, ts, token, "fld_c1", "fld_p", "/P/A", "A")
	putFolder(t, ts, token, "fld_c2", "fld_p", "/P/B", "B")

	code, body, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/folders/fld_p", nil, token)
	if code != http.StatusConflict {
		t.Fatalf("删除含子目录的目录状态码 = %d，期望 409（响应 %q）", code, raw)
	}
	blocking, ok := body["blocking"].(map[string]any)
	if !ok {
		t.Fatalf("409 响应里没有 blocking 对象: %q", raw)
	}
	if got, _ := blocking["child_folders"].(float64); int(got) != 2 {
		t.Fatalf("blocking.child_folders = %v，期望 2", blocking["child_folders"])
	}
}

// TestDeleteFolderEndpointNotFound 验证不存在的目录 404。
func TestDeleteFolderEndpointNotFound(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "iPad Air 2", "iPadOS 15.8.2")

	code, body, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/folders/fld_missing", nil, token)
	if code != http.StatusNotFound {
		t.Fatalf("删除不存在的目录状态码 = %d，期望 404（响应 %q）", code, raw)
	}
	if got, _ := body["error"].(string); got != "not_found" {
		t.Fatalf("错误码 = %q，期望 not_found", got)
	}
}

// TestDeleteFolderEndpointListStillShowsDeleted 验证软删后列表仍返回该目录、
// deleted:true——客户端靠这个区分「被删了」与「对账缺行」。
func TestDeleteFolderEndpointListStillShowsDeleted(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "iPad Air 2", "iPadOS 15.8.2")

	putFolder(t, ts, token, "fld_gone", "", "/Gone", "Gone")
	if code, _, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/folders/fld_gone", nil, token); code != http.StatusOK {
		t.Fatalf("删除状态码 = %d，期望 200（响应 %q）", code, raw)
	}

	code, body, raw := ts.doJSON(t, http.MethodGet, "/api/v1/folders", nil, token)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/folders 状态码 = %d，期望 200", code)
	}
	folders, ok := body["folders"].([]any)
	if !ok {
		t.Fatalf("响应里没有 folders 数组: %q", raw)
	}
	for _, item := range folders {
		f, _ := item.(map[string]any)
		if id, _ := f["id"].(string); id == "fld_gone" {
			if deleted, _ := f["deleted"].(bool); !deleted {
				t.Fatal("软删后列表里 fld_gone 的 deleted = false，期望 true")
			}
			return
		}
	}
	t.Fatal("软删后列表里找不到 fld_gone，期望仍在（带 deleted:true）")
}

// TestPutFolderRevivesDeletedOverHTTP 验证软删后 PUT 同 ID 复活，
// 且 changelog 记 operation=restore 而不是 update。
func TestPutFolderRevivesDeletedOverHTTP(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "iPad Air 2", "iPadOS 15.8.2")

	putFolder(t, ts, token, "fld_rev", "", "/Rev", "Rev")
	if code, _, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/folders/fld_rev", nil, token); code != http.StatusOK {
		t.Fatalf("删除状态码 = %d，期望 200（响应 %q）", code, raw)
	}

	body := putFolder(t, ts, token, "fld_rev", "", "/Rev", "Rev")
	folder, ok := body["folder"].(map[string]any)
	if !ok {
		t.Fatalf("复活响应里没有 folder 对象: %v", body)
	}
	if deleted, _ := folder["deleted"].(bool); deleted {
		t.Fatalf("复活后 deleted = true，期望 false（响应 %v）", body)
	}
	if created, _ := body["created"].(bool); created {
		t.Errorf("复活不该算 created=true（响应 %v）", body)
	}
	if got := countFolderChanges(t, ts, "fld_rev", "restore"); got != 1 {
		t.Fatalf("folder/restore changelog 条数 = %d，期望 1", got)
	}
}

// TestDeleteFolderEndpointWrongMethod 验证 GET /api/v1/folders/{id} 是 405 且
// Allow 头同时列出 PUT 与 DELETE（同一注册点分发的意义就在这）。
func TestDeleteFolderEndpointWrongMethod(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "iPad Air 2", "iPadOS 15.8.2")

	req, err := http.NewRequest(http.MethodGet, ts.srv.URL+"/api/v1/folders/fld_x", nil)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := ts.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("发请求失败: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET 目录状态码 = %d，期望 405", resp.StatusCode)
	}
	allow := resp.Header.Get("Allow")
	for _, m := range []string{http.MethodPut, http.MethodDelete} {
		if !containsMethod(allow, m) {
			t.Fatalf("Allow = %q，期望同时包含 %s", allow, m)
		}
	}
}

// containsMethod 在 Allow 头里找方法名（逗号分隔）。
func containsMethod(allow, method string) bool {
	for _, part := range strings.Split(allow, ",") {
		if strings.TrimSpace(part) == method {
			return true
		}
	}
	return false
}
