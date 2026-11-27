// 本文件从 HTTP 层验证 P0-2.2 的对外契约：
//
//   - PUT /folders 接受 version_retention / conflict_policy 两个新字段，
//     非法枚举 400 且不落库；GET /folders 回显；
//   - POST /api/v1/versions/{version_id}/pin 固定 / 取消固定；
//   - GET /objects/{id}/versions 返回 pinned / checkpoint_kind / retention 概要；
//   - 上传完成按目录策略裁剪：tiered 目录不受 5 版限制、pin 不被裁、
//     裁掉的版本磁盘文件真的被删（沿用「事务内删行、事务外删盘」钩子顺序）。
//
// 与 metadata 层测试的分工：那边断言 SQL 与事务，这边断言契约字段与编排顺序。
package api_test

import (
	"fmt"
	"net/http"
	"path/filepath"
	"testing"

	"archivesync/server/internal/metadata"
)

// seedObjectVersionsIn 依次写入 n 个版本（每次 PUT /objects 追加一版），
// 返回按序排列的版本 ID。folderID 可为空串（无目录对象）。
func seedObjectVersionsIn(t *testing.T, ts *testServer, token, objectID, folderID string, n int) []string {
	t.Helper()
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		code, body, raw := ts.doJSON(t, http.MethodPut, "/api/v1/objects/"+objectID, map[string]any{
			"folder_id":    folderID,
			"logical_path": "/GameSaves/" + objectID,
			"name":         objectID + ".sl2",
			"size":         100 + i,
			"content_hash": fmt.Sprintf("sha256:%s-%d", objectID, i),
		}, token)
		if code != http.StatusOK {
			t.Fatalf("写第 %d 版状态码 = %d，期望 200（响应 %q）", i, code, raw)
		}
		ver, _ := body["version"].(map[string]any)
		id, _ := ver["id"].(string)
		if id == "" {
			t.Fatalf("响应里没有版本 ID: %q", raw)
		}
		ids = append(ids, id)
	}
	return ids
}

// putRetentionFolder 建一个带保留/冲突策略的目录。
func putRetentionFolder(t *testing.T, ts *testServer, token, id, retention, conflict string) (int, map[string]any) {
	t.Helper()
	code, body, _ := ts.doJSON(t, http.MethodPut, "/api/v1/folders/"+id, map[string]any{
		"logical_path":      "/GameSaves/" + id,
		"name":              id,
		"version_retention": retention,
		"conflict_policy":   conflict,
	}, token)
	return code, body
}

// TestFolderRetentionFieldsHTTP 表驱动验证目录策略字段的写入、回显与非法值拒绝。
func TestFolderRetentionFieldsHTTP(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "SaveBox", "macOS 15")

	// 合法枚举写入并回显。
	cases := []struct{ retention, conflict string }{
		{"count", "keep_both"},
		{"count", "lww"},
		{"count", "handoff"},
		{"tiered", "keep_both"},
		{"tiered", "lww"},
		{"tiered", "handoff"},
	}
	for i, c := range cases {
		id := fmt.Sprintf("fld_ok_%d", i)
		code, _ := putRetentionFolder(t, ts, token, id, c.retention, c.conflict)
		if code != http.StatusOK {
			t.Fatalf("PUT 合法组合 (%s, %s) 状态码 = %d，期望 200", c.retention, c.conflict, code)
		}
		code, body, _ := ts.doJSON(t, http.MethodGet, "/api/v1/folders", nil, token)
		if code != http.StatusOK {
			t.Fatalf("GET folders 状态码 = %d", code)
		}
		found := false
		for _, f := range body["folders"].([]any) {
			folder := f.(map[string]any)
			if folder["id"] == id {
				found = true
				if got := folder["version_retention"]; got != c.retention {
					t.Errorf("目录 %s version_retention = %v，期望 %s", id, got, c.retention)
				}
				if got := folder["conflict_policy"]; got != c.conflict {
					t.Errorf("目录 %s conflict_policy = %v，期望 %s", id, got, c.conflict)
				}
			}
		}
		if !found {
			t.Fatalf("GET folders 里没有目录 %s", id)
		}
	}

	// 新建不带新字段 → 默认 count / keep_both（旧客户端路径）。
	code, body, _ := ts.doJSON(t, http.MethodPut, "/api/v1/folders/fld_legacy", map[string]any{
		"logical_path": "/Documents", "name": "Documents",
	}, token)
	if code != http.StatusOK {
		t.Fatalf("旧客户端 PUT 状态码 = %d，期望 200（响应体见测试日志）", code)
	}
	folder, _ := body["folder"].(map[string]any)
	if got := folder["version_retention"]; got != metadata.VersionRetentionCount {
		t.Errorf("旧客户端新建 version_retention = %v，期望 %s", got, metadata.VersionRetentionCount)
	}
	if got := folder["conflict_policy"]; got != metadata.ConflictPolicyKeepBoth {
		t.Errorf("旧客户端新建 conflict_policy = %v，期望 %s", got, metadata.ConflictPolicyKeepBoth)
	}

	// 非法枚举：400 且不落库（GET 回显仍是先前的合法值）。
	bad := []struct {
		field, value, errCode string
	}{
		{"version_retention", "five", "invalid_version_retention"},
		{"conflict_policy", "merge", "invalid_conflict_policy"},
	}
	for _, c := range bad {
		code, body, _ := ts.doJSON(t, http.MethodPut, "/api/v1/folders/fld_legacy", map[string]any{
			c.field: c.value,
		}, token)
		if code != http.StatusBadRequest {
			t.Fatalf("非法 %s=%s 状态码 = %d，期望 400", c.field, c.value, code)
		}
		if got, _ := body["error"].(string); got != c.errCode {
			t.Errorf("非法 %s=%s 错误码 = %q，期望 %q", c.field, c.value, got, c.errCode)
		}
	}
	_, body, _ = ts.doJSON(t, http.MethodGet, "/api/v1/folders", nil, token)
	for _, f := range body["folders"].([]any) {
		folder := f.(map[string]any)
		if folder["id"] == "fld_legacy" {
			if got := folder["version_retention"]; got != metadata.VersionRetentionCount {
				t.Errorf("非法请求后 version_retention = %v，期望保持 %s", got, metadata.VersionRetentionCount)
			}
		}
	}
}

// TestPinVersionEndpointHTTP 验证 pin 端点：固定/取消固定、参数校验、404。
func TestPinVersionEndpointHTTP(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "SaveBox", "macOS 15")
	ids := seedObjectVersions(t, ts, token, "obj_pin_http", 3)
	target := ids[1]

	// 固定（永久）。
	code, body, raw := ts.doJSON(t, http.MethodPost, "/api/v1/versions/"+target+"/pin",
		map[string]any{"pinned": true}, token)
	if code != http.StatusOK {
		t.Fatalf("pin 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	ver, _ := body["version"].(map[string]any)
	if got, _ := ver["pinned"].(bool); !got {
		t.Errorf("pin 响应 pinned = %v，期望 true", ver["pinned"])
	}
	if got, _ := ver["checkpoint_kind"].(string); got != "manual" {
		t.Errorf("pin 响应 checkpoint_kind = %q，期望 manual", got)
	}

	// 取消固定。
	code, body, _ = ts.doJSON(t, http.MethodPost, "/api/v1/versions/"+target+"/pin",
		map[string]any{"pinned": false}, token)
	if code != http.StatusOK {
		t.Fatalf("取消固定状态码 = %d，期望 200", code)
	}
	ver, _ = body["version"].(map[string]any)
	if got, _ := ver["pinned"].(bool); got {
		t.Error("取消固定后 pinned = true，期望 false")
	}
	if got, _ := ver["checkpoint_kind"].(string); got != "recent" {
		t.Errorf("取消固定后 checkpoint_kind = %q，期望回退 recent", got)
	}

	// 带到期时间的固定。
	code, _, _ = ts.doJSON(t, http.MethodPost, "/api/v1/versions/"+target+"/pin",
		map[string]any{"pinned": true, "expires_at": "2026-12-27T00:00:00Z"}, token)
	if code != http.StatusOK {
		t.Fatalf("带 expires_at 的 pin 状态码 = %d，期望 200", code)
	}

	// 表驱动：非法请求与不存在版本。
	bad := []struct {
		name string
		body map[string]any
		code int
		err  string
		path string
	}{
		{"缺 pinned", map[string]any{}, http.StatusBadRequest, "invalid_pin_request", target},
		{"expires_at 非法", map[string]any{"pinned": true, "expires_at": "yesterday"}, http.StatusBadRequest, "invalid_pin_request", target},
		{"版本不存在", map[string]any{"pinned": true}, http.StatusNotFound, "version_pruned", "ver_missing"},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			code, body, _ := ts.doJSON(t, http.MethodPost, "/api/v1/versions/"+c.path+"/pin", c.body, token)
			if code != c.code {
				t.Fatalf("状态码 = %d，期望 %d", code, c.code)
			}
			if got, _ := body["error"].(string); got != c.err {
				t.Errorf("错误码 = %q，期望 %q", got, c.err)
			}
		})
	}

	// 无令牌 401；GET 方法 405。
	if code, _, _ := ts.doJSON(t, http.MethodPost, "/api/v1/versions/"+target+"/pin",
		map[string]any{"pinned": true}, ""); code != http.StatusUnauthorized {
		t.Errorf("无令牌状态码 = %d，期望 401", code)
	}
	if code, _, _ := ts.doJSON(t, http.MethodGet, "/api/v1/versions/"+target+"/pin", nil, token); code != http.StatusMethodNotAllowed {
		t.Errorf("GET pin 状态码 = %d，期望 405", code)
	}
}

// TestListVersionsRetentionHTTP 验证版本列表的 retention 概要与版本新字段。
func TestListVersionsRetentionHTTP(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "SaveBox", "macOS 15")

	if code, _ := putRetentionFolder(t, ts, token, "fld_ret", "tiered", "handoff"); code != http.StatusOK {
		t.Fatalf("建 tiered 目录失败")
	}

	// 对象挂在 tiered 目录下：4 个版本（PUT /objects 每次追加一版）。
	seedObjectVersionsIn(t, ts, token, "obj_ret", "fld_ret", 4)

	code, body, _ := ts.doJSON(t, http.MethodGet, "/api/v1/objects/obj_ret/versions", nil, token)
	if code != http.StatusOK {
		t.Fatalf("GET versions 状态码 = %d", code)
	}
	ret, ok := body["retention"].(map[string]any)
	if !ok {
		t.Fatalf("versions 响应缺 retention 字段: %v", body)
	}
	if got, _ := ret["mode"].(string); got != "tiered" {
		t.Errorf("retention.mode = %q，期望 tiered", got)
	}
	if got, _ := ret["conflict_policy"].(string); got != "handoff" {
		t.Errorf("retention.conflict_policy = %q，期望 handoff", got)
	}
	for field, want := range map[string]float64{
		"recent": 20, "ten_minute": 6, "hourly": 24, "daily": 30,
		"max_bytes": float64(int64(2) << 30),
	} {
		if got, _ := ret[field].(float64); got != want {
			t.Errorf("retention.%s = %v，期望 %v", field, got, want)
		}
	}
	versions, _ := body["versions"].([]any)
	if len(versions) == 0 {
		t.Fatal("版本列表为空")
	}
	for _, v := range versions {
		ver := v.(map[string]any)
		if _, ok := ver["pinned"]; !ok {
			t.Errorf("版本 %v 缺 pinned 字段", ver["id"])
		}
		if got, _ := ver["checkpoint_kind"].(string); got != "recent" {
			t.Errorf("版本 %v checkpoint_kind = %q，期望 recent", ver["id"], got)
		}
	}

	// 无目录对象：retention 按 count / keep_both 默认回显。
	seedObjectVersionsIn(t, ts, token, "obj_ret_count", "", 2)
	code, body, _ = ts.doJSON(t, http.MethodGet, "/api/v1/objects/obj_ret_count/versions", nil, token)
	if code != http.StatusOK {
		t.Fatalf("GET versions（无目录对象）状态码 = %d", code)
	}
	ret, _ = body["retention"].(map[string]any)
	if got, _ := ret["mode"].(string); got != "count" {
		t.Errorf("无目录对象 retention.mode = %q，期望 count", got)
	}
	if got, _ := ret["max_versions"].(float64); got != 5 {
		t.Errorf("无目录对象 retention.max_versions = %v，期望 5", got)
	}
	if _, ok := ret["recent"]; ok {
		t.Error("count 模式的 retention 不应带 recent 字段")
	}
}

// TestUploadPrunesByFolderPolicyHTTP 验证上传完成钩子按目录策略裁剪：
// tiered 目录 7 版全留（recent=20），count 目录 7 版裁 2；pin 版本跨 25 次写入
// 仍在，回滚到它之后能下载且哈希一致；被裁版本的磁盘文件被删（无孤儿）。
func TestUploadPrunesByFolderPolicyHTTP(t *testing.T) {
	ls := newLifecycleTestServer(t)
	tok := ls.token(t)

	code, _, _ := ls.doJSON(t, http.MethodPut, "/api/v1/folders/fld_http_tiered", map[string]any{
		"logical_path": "/GameSaves/tiered", "name": "tiered",
		"version_retention": "tiered", "conflict_policy": "handoff",
	}, tok)
	if code != http.StatusOK {
		t.Fatalf("建 tiered 目录失败")
	}

	// tiered 目录对象：先 PUT /objects 建首版，再上传 7 个 → 共 8 个版本全部保留。
	ls.doJSON(t, http.MethodPut, "/api/v1/objects/obj_http_tiered", map[string]any{
		"folder_id": "fld_http_tiered", "logical_path": "/GameSaves/ER0000.sl2",
		"name": "ER0000.sl2", "size": 1, "content_hash": "sha256:h",
	}, tok)
	for i := 0; i < 7; i++ {
		content := []byte(fmt.Sprintf("tiered-save-%d", i))
		uploadVersionIn(t, ls, tok, "obj_http_tiered", "fld_http_tiered", content, fmt.Sprintf("idem-tiered-%d", i))
	}
	if n := countMetadataVersions(t, ls, "obj_http_tiered"); n != 8 {
		t.Errorf("tiered 目录首版+7 次上传后版本数 = %d，期望 8", n)
	}

	// count 目录对象：首版 + 7 个上传 = 8 个版本，裁到 5。
	ls.doJSON(t, http.MethodPut, "/api/v1/folders/fld_http_count", map[string]any{
		"logical_path": "/Documents", "name": "Documents",
		"version_retention": "count", "conflict_policy": "keep_both",
	}, tok)
	ls.doJSON(t, http.MethodPut, "/api/v1/objects/obj_http_count", map[string]any{
		"folder_id": "fld_http_count", "logical_path": "/Documents/notes.txt",
		"name": "notes.txt", "size": 1, "content_hash": "sha256:h",
	}, tok)
	for i := 0; i < 7; i++ {
		content := []byte(fmt.Sprintf("doc-%d", i))
		uploadVersionIn(t, ls, tok, "obj_http_count", "fld_http_count", content, fmt.Sprintf("idem-count-%d", i))
	}
	if n := countMetadataVersions(t, ls, "obj_http_count"); n != 5 {
		t.Errorf("count 目录 7 次写入后版本数 = %d，期望 5", n)
	}

	// pin 最旧版本后连写 24 次（共 25 版）：pin 版本仍在；DB 与磁盘一致。
	first := uploadVersionIn(t, ls, tok, "obj_http_tiered", "fld_http_tiered", []byte("pinned-save"), "idem-pin-0")
	code, _, _ = ls.doJSON(t, http.MethodPost, "/api/v1/versions/"+first+"/pin",
		map[string]any{"pinned": true}, tok)
	if code != http.StatusOK {
		t.Fatalf("pin 失败")
	}
	for i := 1; i < 25; i++ {
		uploadVersionIn(t, ls, tok, "obj_http_tiered", "fld_http_tiered",
			[]byte(fmt.Sprintf("tiered-save-%02d", i)), fmt.Sprintf("idem-pin-%d", i))
	}
	if n := countMetadataVersions(t, ls, "obj_http_tiered"); n != 21 {
		t.Errorf("25 次写入后版本数 = %d，期望 21（recent 20 + pin 1）", n)
	}

	// pin 版本可下载：回滚到它之后内容与当初上传一致。
	code, _, _ = ls.doJSON(t, http.MethodPost, "/api/v1/objects/obj_http_tiered/rollback",
		map[string]any{"version_id": first}, tok)
	if code != http.StatusOK {
		t.Fatalf("回滚到 pin 版本状态码 = %d", code)
	}
	got, code := downloadContent(t, ls, tok, "obj_http_tiered")
	if code != http.StatusOK {
		t.Fatalf("下载 pin 版本内容状态码 = %d", code)
	}
	if string(got) != "pinned-save" {
		t.Errorf("pin 版本内容 = %q，期望 %q", got, "pinned-save")
	}

	// 磁盘无孤儿：objects 区文件数 = 该用户全部版本行数（tiered 21 + count 5）。
	diskFiles := countFilesUnder(t, filepath.Join(ls.dataDir, "objects"))
	if diskFiles != 21+5 {
		t.Errorf("objects 区文件数 = %d，期望 26（21 + 5，无孤儿无缺失）", diskFiles)
	}
}

// uploadVersionIn 给指定对象（带目录）再传一个新版本，返回新版本 ID。
//
// 必须带 folder_id：complete 时服务端按会话里的 target 更新对象行，
// 不带会把对象的目录关系清空（既有语义，本卡不改）。
func uploadVersionIn(t *testing.T, ls *lifecycleTestServer, tok, objectID, folderID string, content []byte, idemKey string) string {
	t.Helper()

	hash := sha256Hex(content)
	code, created, raw := ls.doJSON(t, http.MethodPost, "/api/v1/uploads", map[string]any{
		"object_id":       objectID,
		"folder_id":       folderID,
		"logical_path":    "/GameSaves/" + objectID,
		"name":            objectID + ".sav",
		"size":            len(content),
		"content_hash":    hash,
		"idempotency_key": idemKey,
	}, tok)
	if code != http.StatusOK {
		t.Fatalf("创建上传会话返回 %d，期望 200，体 %s", code, raw)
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

// countMetadataVersions 数某对象当前在库的版本行数。
func countMetadataVersions(t *testing.T, ls *lifecycleTestServer, objectID string) int {
	t.Helper()
	var n int
	if err := ls.db.QueryRow(`SELECT COUNT(*) FROM object_versions WHERE object_id = ?`,
		objectID).Scan(&n); err != nil {
		t.Fatalf("统计版本数失败: %v", err)
	}
	return n
}

// downloadContent 拉取对象当前内容字节。
func downloadContent(t *testing.T, ls *lifecycleTestServer, token, objectID string) ([]byte, int) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, ls.srv.URL+"/api/v1/objects/"+objectID+"/content", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := ls.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("下载失败: %v", err)
	}
	defer resp.Body.Close()
	buf := make([]byte, 0, 1024)
	tmp := make([]byte, 512)
	for {
		n, err := resp.Body.Read(tmp)
		buf = append(buf, tmp[:n]...)
		if err != nil {
			break
		}
	}
	return buf, resp.StatusCode
}

// TestPinProtectedAcrossPrunes 补一条验收路径：pin 后连续写入 10 次（tiered），
// pin 版本可下载且哈希一致（与上面 25 版路径互为长短两种规模）。
func TestPinProtectedAcrossPrunes(t *testing.T) {
	ls := newLifecycleTestServer(t)
	tok := ls.token(t)

	ls.doJSON(t, http.MethodPut, "/api/v1/folders/fld_pin10", map[string]any{
		"logical_path": "/GameSaves/pin10", "name": "pin10",
		"version_retention": "tiered", "conflict_policy": "lww",
	}, tok)
	ls.doJSON(t, http.MethodPut, "/api/v1/objects/obj_pin10", map[string]any{
		"folder_id": "fld_pin10", "logical_path": "/GameSaves/pin10.sav",
		"name": "pin10.sav", "size": 1, "content_hash": "sha256:h",
	}, tok)

	pinnedContent := []byte("the-good-save")
	pinned := uploadVersionIn(t, ls, tok, "obj_pin10", "fld_pin10", pinnedContent, "idem-good")
	if code, _, _ := ls.doJSON(t, http.MethodPost, "/api/v1/versions/"+pinned+"/pin",
		map[string]any{"pinned": true}, tok); code != http.StatusOK {
		t.Fatal("pin 失败")
	}
	for i := 0; i < 10; i++ {
		uploadVersionIn(t, ls, tok, "obj_pin10", "fld_pin10",
			[]byte(fmt.Sprintf("autosave-%02d", i)), fmt.Sprintf("idem-pin10-%d", i))
	}

	// pin 版本仍在版本列表里且标记正确。
	_, body, _ := ls.doJSON(t, http.MethodGet, "/api/v1/objects/obj_pin10/versions", nil, tok)
	var pinnedFound bool
	for _, v := range body["versions"].([]any) {
		ver := v.(map[string]any)
		if ver["id"] == pinned {
			pinnedFound = true
			if got, _ := ver["pinned"].(bool); !got {
				t.Error("pin 版本在列表里 pinned = false")
			}
			if got, _ := ver["checkpoint_kind"].(string); got != "manual" {
				t.Errorf("pin 版本 checkpoint_kind = %q，期望 manual", got)
			}
		}
	}
	if !pinnedFound {
		t.Fatalf("pin 版本 %s 不在版本列表里", pinned)
	}

	// 可下载：回滚后内容哈希一致。
	ls.doJSON(t, http.MethodPost, "/api/v1/objects/obj_pin10/rollback",
		map[string]any{"version_id": pinned}, tok)
	got, code := downloadContent(t, ls, tok, "obj_pin10")
	if code != http.StatusOK || string(got) != string(pinnedContent) {
		t.Errorf("pin 版本下载 = (%d, %q)，期望 (200, %q)", code, got, pinnedContent)
	}
}
