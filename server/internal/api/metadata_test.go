package api_test

// 本文件从 HTTP 层验证任务 #4 的元数据端点契约：
// 文件夹三态、对象写入/更新/墓碑、changelog 增量。
// 与 auth_test.go 共用 testServer 与 doJSON/pairDevice 辅助，
// 唯一区别是装配完整（NewWithMetadata），因为要打元数据端点。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"archivesync/server/internal/api"
	"archivesync/server/internal/auth"
	"archivesync/server/internal/device"
	"archivesync/server/internal/metadata"
)

// newMetadataTestServer 装配一套含元数据服务的真实依赖 API。
func newMetadataTestServer(t *testing.T) *testServer {
	t.Helper()

	db, err := metadata.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("打开元数据库失败: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if err := db.EnsureUser(context.Background(), metadata.DefaultUserID, "测试用户"); err != nil {
		t.Fatalf("建用户失败: %v", err)
	}

	authSvc := auth.NewService(db, metadata.DefaultUserID, auth.Options{})
	devSvc := device.NewService(db)
	h := api.NewWithMetadata(db, t.TempDir(), "test", authSvc, devSvc, db).Handler()

	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	return &testServer{handler: h, db: db, srv: ts}
}

// TestMetadataEndpointsRequireToken 验证元数据端点全部受认证保护。
//
// 这是 #4 最容易漏的一条：端点用到了 identityFrom，但如果哪天忘了包
// requireAuth，user_id 就会取到空串，接口会「能通但写错人的数据」。
func TestMetadataEndpointsRequireToken(t *testing.T) {
	ts := newMetadataTestServer(t)

	cases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/folders"},
		{http.MethodPut, "/api/v1/folders/fld_x"},
		// P2-S1：目录软删与 PUT 共用 /api/v1/folders/{id}，同样必须过认证。
		{http.MethodDelete, "/api/v1/folders/fld_x"},
		{http.MethodGet, "/api/v1/objects"},
		{http.MethodPut, "/api/v1/objects/obj_x"},
		{http.MethodDelete, "/api/v1/objects/obj_x"},
		{http.MethodGet, "/api/v1/changelog"},
		// P1-2.5：服务端余量端点同口径受认证保护（契约 §4.6）。
		{http.MethodGet, "/api/v1/server/storage"},
	}
	for _, c := range cases {
		code, body, raw := ts.doJSON(t, c.method, c.path, nil, "")
		if code != http.StatusUnauthorized {
			t.Errorf("%s %s 无令牌状态码 = %d，期望 401（响应 %q）", c.method, c.path, code, raw)
			continue
		}
		if got, _ := body["error"].(string); got != "unauthorized" {
			t.Errorf("%s %s 错误码 = %q，期望 unauthorized", c.method, c.path, got)
		}
	}

	// 伪造令牌同样 401，不能被当成「匿名放行」。
	if code, _, _ := ts.doJSON(t, http.MethodGet, "/api/v1/folders", nil, "假token"); code != http.StatusUnauthorized {
		t.Errorf("伪造令牌访问 /api/v1/folders 状态码 = %d，期望 401", code)
	}
}

// TestFolderSyncModeOverHTTP 验证三态经 HTTP 写入后能原样读出，非法值被拒。
func TestFolderSyncModeOverHTTP(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "iPad Air 2", "iPadOS 15.8.2")

	for _, mode := range []string{"inherit", "sync", "localOnly"} {
		t.Run(mode, func(t *testing.T) {
			path := "/api/v1/folders/fld_" + mode
			code, body, raw := ts.doJSON(t, http.MethodPut, path, map[string]any{
				"logical_path": "/" + mode,
				"name":         mode,
				"sync_mode":    mode,
			}, token)
			if code != http.StatusOK {
				t.Fatalf("PUT %s 状态码 = %d，期望 200（响应 %q）", path, code, raw)
			}
			if created, _ := body["created"].(bool); !created {
				t.Errorf("首次 PUT 的 created = false，期望 true（响应 %q）", raw)
			}
			folder, ok := body["folder"].(map[string]any)
			if !ok {
				t.Fatalf("响应里没有 folder 对象: %q", raw)
			}
			if got, _ := folder["sync_mode"].(string); got != mode {
				t.Fatalf("落盘 sync_mode = %q，期望 %q", got, mode)
			}

			// 再走 GET 确认不是只回显了请求体。
			code, body, raw = ts.doJSON(t, http.MethodGet, "/api/v1/folders", nil, token)
			if code != http.StatusOK {
				t.Fatalf("GET /api/v1/folders 状态码 = %d，期望 200", code)
			}
			folders, ok := body["folders"].([]any)
			if !ok {
				t.Fatalf("响应里没有 folders 数组: %q", raw)
			}
			found := false
			for _, item := range folders {
				f, _ := item.(map[string]any)
				if id, _ := f["id"].(string); id == "fld_"+mode {
					found = true
					if got, _ := f["sync_mode"].(string); got != mode {
						t.Fatalf("GET 读到的 sync_mode = %q，期望 %q", got, mode)
					}
				}
			}
			if !found {
				t.Fatalf("GET /api/v1/folders 没返回刚写入的 fld_%s", mode)
			}
		})
	}

	// 非法 sync_mode 必须 400 且带稳定错误码，不能静默回落成 inherit。
	// 静默回落会让用户以为自己设了「仅本地」，实际文件还在上传。
	code, body, raw := ts.doJSON(t, http.MethodPut, "/api/v1/folders/fld_bad", map[string]any{
		"logical_path": "/bad",
		"name":         "bad",
		"sync_mode":    "sometimes",
	}, token)
	if code != http.StatusBadRequest {
		t.Fatalf("非法 sync_mode 状态码 = %d，期望 400（响应 %q）", code, raw)
	}
	if got, _ := body["error"].(string); got != "invalid_sync_mode" {
		t.Errorf("非法 sync_mode 错误码 = %q，期望 invalid_sync_mode", got)
	}

	// 确认它真的没落库。
	_, body, raw = ts.doJSON(t, http.MethodGet, "/api/v1/folders", nil, token)
	for _, item := range body["folders"].([]any) {
		f, _ := item.(map[string]any)
		if id, _ := f["id"].(string); id == "fld_bad" {
			t.Fatalf("非法 sync_mode 的文件夹不该落库，但 GET 返回了它: %q", raw)
		}
	}
}

// TestObjectWriteUpdateAndTombstoneOverHTTP 验证对象的三段生命周期。
func TestObjectWriteUpdateAndTombstoneOverHTTP(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, deviceID := ts.pairDevice(t, "iPad Air 2", "iPadOS 15.8.2")

	// 第一次 PUT：新建。
	code, body, raw := ts.doJSON(t, http.MethodPut, "/api/v1/objects/obj_life", map[string]any{
		"logical_path": "/docs/report.pdf",
		"name":         "report.pdf",
		"size":         1024,
		"content_hash": "hash-v1",
	}, token)
	if code != http.StatusOK {
		t.Fatalf("首次 PUT 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if created, _ := body["created"].(bool); !created {
		t.Errorf("首次 PUT 的 created = false，期望 true")
	}
	obj1, _ := body["object"].(map[string]any)
	v1, ok := body["version"].(map[string]any)
	if !ok {
		t.Fatalf("响应里没有 version 对象: %q", raw)
	}
	if got := v1["storage_key"]; got != "objects/obj_life/"+v1["id"].(string) {
		t.Errorf("storage_key = %v，期望 objects/obj_life/<version_id>", got)
	}
	// device_id 必须来自令牌，不是请求体（请求体里根本没这个字段）。
	if got, _ := v1["device_id"].(string); got != deviceID {
		t.Errorf("version.device_id = %q，期望令牌对应设备 %q", got, deviceID)
	}

	// 第二次 PUT：内容变了，必须追加新版本。
	code, body, raw = ts.doJSON(t, http.MethodPut, "/api/v1/objects/obj_life", map[string]any{
		"logical_path": "/docs/report.pdf",
		"name":         "report.pdf",
		"size":         2048,
		"content_hash": "hash-v2",
	}, token)
	if code != http.StatusOK {
		t.Fatalf("第二次 PUT 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if created, _ := body["created"].(bool); created {
		t.Errorf("第二次 PUT 的 created = true，期望 false")
	}
	obj2, _ := body["object"].(map[string]any)
	v2, _ := body["version"].(map[string]any)
	if v2["id"] == v1["id"] {
		t.Fatalf("两次 PUT 的版本 ID 相同（%v），期望不同", v2["id"])
	}
	if obj1["current_version_id"] == obj2["current_version_id"] {
		t.Errorf("更新后 current_version_id 没变，仍是 %v", obj2["current_version_id"])
	}
	if size, _ := obj2["size"].(float64); size != 2048 {
		t.Errorf("更新后 size = %v，期望 2048", obj2["size"])
	}

	// 默认查询能看到（未删除）。
	code, body, raw = ts.doJSON(t, http.MethodGet, "/api/v1/objects", nil, token)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/objects 状态码 = %d，期望 200", code)
	}
	if got := len(body["objects"].([]any)); got != 1 {
		t.Fatalf("未删除时对象数 = %d，期望 1（响应 %q）", got, raw)
	}
	if inc, _ := body["include_tombstoned"].(bool); inc {
		t.Errorf("默认请求的 include_tombstoned = true，期望 false")
	}

	// DELETE：置墓碑。
	code, body, raw = ts.doJSON(t, http.MethodDelete, "/api/v1/objects/obj_life", nil, token)
	if code != http.StatusOK {
		t.Fatalf("DELETE 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	gone, _ := body["object"].(map[string]any)
	if tomb, _ := gone["tombstoned"].(bool); !tomb {
		t.Errorf("DELETE 后 tombstoned = false，期望 true")
	}
	if ts2, _ := gone["tombstoned_at"].(string); ts2 == "" {
		t.Errorf("DELETE 响应缺少 tombstoned_at，客户端无法显示回收站时间: %q", raw)
	}
	if already, _ := body["already_tombstoned"].(bool); already {
		t.Errorf("首次 DELETE 的 already_tombstoned = true，期望 false")
	}

	// 默认查询看不到墓碑。
	_, body, raw = ts.doJSON(t, http.MethodGet, "/api/v1/objects", nil, token)
	if got := len(body["objects"].([]any)); got != 0 {
		t.Fatalf("墓碑后默认查询对象数 = %d，期望 0（响应 %q）", got, raw)
	}

	// include_tombstoned=true 看得到，且带删除时间。
	_, body, raw = ts.doJSON(t, http.MethodGet, "/api/v1/objects?include_tombstoned=true", nil, token)
	items, ok := body["objects"].([]any)
	if !ok {
		t.Fatalf("响应里没有 objects 数组: %q", raw)
	}
	if len(items) != 1 {
		t.Fatalf("include_tombstoned 时对象数 = %d，期望 1（响应 %q）", len(items), raw)
	}
	item, _ := items[0].(map[string]any)
	if tomb, _ := item["tombstoned"].(bool); !tomb {
		t.Errorf("include_tombstoned 返回的对象 tombstoned = false")
	}
	if ts2, _ := item["tombstoned_at"].(string); ts2 == "" {
		t.Errorf("include_tombstoned 返回的对象缺少 tombstoned_at: %q", raw)
	}

	// 重复 DELETE 幂等：200 且 already_tombstoned=true。
	code, body, raw = ts.doJSON(t, http.MethodDelete, "/api/v1/objects/obj_life", nil, token)
	if code != http.StatusOK {
		t.Fatalf("重复 DELETE 状态码 = %d，期望 200（幂等）（响应 %q）", code, raw)
	}
	if already, _ := body["already_tombstoned"].(bool); !already {
		t.Errorf("重复 DELETE 的 already_tombstoned = false，期望 true（响应 %q）", raw)
	}
}

// TestChangelogOverHTTP 验证增量拉取：since 之后只返回新变更，latest_seq 单调。
func TestChangelogOverHTTP(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "iPad Air 2", "iPadOS 15.8.2")

	// 先写一个文件夹。
	code, _, raw := ts.doJSON(t, http.MethodPut, "/api/v1/folders/fld_c", map[string]any{
		"logical_path": "/c",
		"name":         "c",
	}, token)
	if code != http.StatusOK {
		t.Fatalf("PUT 文件夹状态码 = %d，期望 200（响应 %q）", code, raw)
	}

	code, body, raw := ts.doJSON(t, http.MethodGet, "/api/v1/changelog", nil, token)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/changelog 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	changes, ok := body["changes"].([]any)
	if !ok {
		t.Fatalf("响应里没有 changes 数组: %q", raw)
	}
	if len(changes) != 1 {
		t.Fatalf("首次拉取变更数 = %d，期望 1（响应 %q）", len(changes), raw)
	}
	first, _ := changes[0].(map[string]any)
	if got, _ := first["entity_type"].(string); got != "folder" {
		t.Errorf("变更 entity_type = %q，期望 folder", got)
	}
	if got, _ := first["operation"].(string); got != "create" {
		t.Errorf("变更 operation = %q，期望 create", got)
	}
	latest1, _ := body["latest_seq"].(float64)
	if latest1 <= 0 {
		t.Fatalf("latest_seq = %v，期望正整数", body["latest_seq"])
	}

	// since=latest 必须返回空且 latest 不变（客户端据此判断已追平）。
	code, body, raw = ts.doJSON(t, http.MethodGet, "/api/v1/changelog?since="+itoa(int64(latest1)), nil, token)
	if code != http.StatusOK {
		t.Fatalf("since 续拉状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if got := len(body["changes"].([]any)); got != 0 {
		t.Fatalf("since=latest 返回 %d 条，期望 0 条（响应 %q）", got, raw)
	}
	if got, _ := body["latest_seq"].(float64); int64(got) != int64(latest1) {
		t.Fatalf("since=latest 时 latest_seq 从 %v 变成 %v，期望不变", latest1, body["latest_seq"])
	}

	// 再写一个对象，只应增量返回它。
	code, _, raw = ts.doJSON(t, http.MethodPut, "/api/v1/objects/obj_c", map[string]any{
		"logical_path": "/c.txt",
		"name":         "c.txt",
		"size":         7,
		"content_hash": "h",
	}, token)
	if code != http.StatusOK {
		t.Fatalf("PUT 对象状态码 = %d，期望 200（响应 %q）", code, raw)
	}

	code, body, raw = ts.doJSON(t, http.MethodGet, "/api/v1/changelog?since="+itoa(int64(latest1)), nil, token)
	if code != http.StatusOK {
		t.Fatalf("增量续拉状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	next := body["changes"].([]any)
	if len(next) != 1 {
		t.Fatalf("增量返回 %d 条，期望 1 条（响应 %q）", len(next), raw)
	}
	only, _ := next[0].(map[string]any)
	if got, _ := only["entity_type"].(string); got != "object" {
		t.Errorf("增量变更 entity_type = %q，期望 object", got)
	}
	if seq, _ := only["seq"].(float64); int64(seq) <= int64(latest1) {
		t.Errorf("增量返回的 seq = %v 未大于游标 %v", seq, latest1)
	}
	if vid, _ := only["version_id"].(string); vid == "" {
		t.Errorf("对象变更缺少 version_id，客户端无法定位版本: %q", raw)
	}
	if got, _ := body["latest_seq"].(float64); int64(got) <= int64(latest1) {
		t.Errorf("latest_seq 从 %v 变成 %v，期望增大", latest1, got)
	}

	// 非法 since 必须 400，不能悄悄当成 0 全量重放（那样客户端会反复处理旧变更）。
	code, body, raw = ts.doJSON(t, http.MethodGet, "/api/v1/changelog?since=abc", nil, token)
	if code != http.StatusBadRequest {
		t.Fatalf("非法 since 状态码 = %d，期望 400（响应 %q）", code, raw)
	}
	if got, _ := body["error"].(string); got != "invalid_request" {
		t.Errorf("非法 since 错误码 = %q，期望 invalid_request", got)
	}
}

// TestMetadataMethodNotAllowed 验证 405 都带正确的 Allow 头。
func TestMetadataMethodNotAllowed(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "iPad Air 2", "iOS")

	cases := []struct {
		method    string
		path      string
		wantAllow string
	}{
		{http.MethodPost, "/api/v1/folders", "GET"},
		{http.MethodGet, "/api/v1/folders/fld_x", "PUT"},
		{http.MethodPost, "/api/v1/objects", "GET"},
		{http.MethodPost, "/api/v1/objects/obj_x", "PUT"},
		{http.MethodGet, "/api/v1/changelog", ""},
	}
	for _, c := range cases {
		req, err := http.NewRequest(c.method, ts.srv.URL+c.path, nil)
		if err != nil {
			t.Fatalf("构造请求失败: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := ts.srv.Client().Do(req)
		if err != nil {
			t.Fatalf("发请求失败: %v", err)
		}
		resp.Body.Close()

		if c.wantAllow == "" {
			// GET /api/v1/changelog 是合法方法，这里只验证它不会被误判成 405。
			if resp.StatusCode != http.StatusOK {
				t.Errorf("%s %s 状态码 = %d，期望 200", c.method, c.path, resp.StatusCode)
			}
			continue
		}
		if resp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s %s 状态码 = %d，期望 405", c.method, c.path, resp.StatusCode)
			continue
		}
		if got := resp.Header.Get("Allow"); !strings.Contains(got, c.wantAllow) {
			t.Errorf("%s %s Allow 头 = %q，期望含 %q", c.method, c.path, got, c.wantAllow)
		}
	}

	// /api/v1/objects/{id} 的 Allow 必须同时列出 GET、PUT 与 DELETE：
	// 三者共用一个注册点就是为了让 405 说全。
	req, err := http.NewRequest(http.MethodPost, ts.srv.URL+"/api/v1/objects/obj_x", nil)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := ts.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("发请求失败: %v", err)
	}
	resp.Body.Close()
	allow := resp.Header.Get("Allow")
	for _, want := range []string{"GET", "PUT", "DELETE"} {
		if !strings.Contains(allow, want) {
			t.Errorf("Allow 头 = %q，期望同时含 GET、PUT 与 DELETE", allow)
		}
	}
}

// TestMetadataErrorsDoNotLeakInternals 反向断言：元数据端点的错误响应
// 不含 SQL、表名、Go 包路径等内部细节。
func TestMetadataErrorsDoNotLeakInternals(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "iPad Air 2", "iOS")

	responses := []string{}

	// 各类错误各来一发。
	c, _, r := ts.doJSON(t, http.MethodPut, "/api/v1/folders/fld_l", map[string]any{
		"logical_path": "/l", "name": "l", "sync_mode": "喂",
	}, token)
	if c >= 400 {
		responses = append(responses, r)
	}

	c, _, r = ts.doJSON(t, http.MethodPut, "/api/v1/objects/obj_l", map[string]any{
		"size": -1,
	}, token)
	if c >= 400 {
		responses = append(responses, r)
	}

	c, _, r = ts.doJSON(t, http.MethodGet, "/api/v1/changelog?since=-5", nil, token)
	if c >= 400 {
		responses = append(responses, r)
	}

	c, _, r = ts.doJSON(t, http.MethodGet, "/api/v1/objects?include_tombstoned=maybe", nil, token)
	if c >= 400 {
		responses = append(responses, r)
	}

	c, _, r = ts.doJSON(t, http.MethodDelete, "/api/v1/objects/obj_nope", nil, token)
	if c >= 400 {
		responses = append(responses, r)
	}

	if len(responses) < 4 {
		t.Fatalf("只收到 %d 条错误响应，用例没跑全", len(responses))
	}

	forbidden := []string{
		"sql:", "SQL", "sqlite", "SELECT", "INSERT", "UPDATE objects",
		"archivesync/server", ".go:", "goroutine", "panic",
		"folders.sync_mode", "check constraint", "CHECK constraint",
		"C:\\", "/home/", "metadata:",
	}
	for _, raw := range responses {
		for _, f := range forbidden {
			if strings.Contains(raw, f) {
				t.Errorf("错误响应泄漏内部信息 %q: %s", f, raw)
			}
		}
	}
}

// itoa 是 strconv.FormatInt 的短别名，本文件多处拼查询串，写全太吵。
func itoa(v int64) string { return strconv.FormatInt(v, 10) }
