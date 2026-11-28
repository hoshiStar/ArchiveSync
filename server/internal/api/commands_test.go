// 本文件从 HTTP 层验证设备指令队列端点（P1-2.1 第二步，api/commands.go）：
//
//   - POST /api/v1/commands                    发起（校验顺序与错误码按契约 4.5.3）；
//   - GET  /api/v1/commands?role=&since=&limit= 游标拉取（参数校验、latest_seq、limit）；
//   - GET  /api/v1/commands/{id}                详情（source/target 可读，其他设备 403）；
//   - POST /api/v1/commands/{id}/accept         接受（租约幂等与超时刷新）；
//   - POST /api/v1/commands/{id}/complete       完成（result 透传到 source 视角）；
//   - POST /api/v1/commands/{id}/fail           失败（error_code 枚举校验）；
//   - POST /api/v1/commands/{id}/cancel         取消（仅 queued）；
//   - DELETE /api/v1/devices/{id}               撤销设备与指令取消同一事务（4.5.2）。
//
// 全部端点受 requireAuth 保护；时间字段 RFC 3339 UTC；空值 omitempty。
package api_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"archivesync/server/internal/api"
	"archivesync/server/internal/auth"
	"archivesync/server/internal/device"
	"archivesync/server/internal/metadata"
)

// newCommandsTestServer 起一个装配了指令队列服务的测试服务（其余同 newMetadataTestServer）。
//
// 配对限流显式关闭：指令用例里每条子用例都可能新配一台 target，默认阈值（60 秒
// 窗口 verify 10 / request 5）撑不住，忘了关会得到与被测逻辑无关的 429。
func newCommandsTestServer(t *testing.T) *testServer {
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
	h := api.NewWithMetadata(db, t.TempDir(), "test", authSvc, devSvc, db).
		WithCommands(db).
		WithPairingRateLimit(0, 0).
		Handler()

	ts := httptest.NewServer(h)
	t.Cleanup(ts.Close)

	return &testServer{handler: h, db: db, srv: ts}
}

// pairCommandEnv 配一对常用设备：source 是手机（iOS，遥控器），target 是 PC。
func pairCommandEnv(t *testing.T, ts *testServer) (srcTok, srcID, tgtTok, tgtID string) {
	t.Helper()
	srcTok, srcID = ts.pairDevice(t, "iPhone 15", "iOS 15")
	tgtTok, tgtID = ts.pairDevice(t, "书房 PC", "Windows 11")
	return
}

// pairPCWithToken 配一台新 PC 并返回 (令牌, 设备 ID)。指令用例里 target 常常
// 需要既是「设备的令牌」又是「指令的 target」，两个值都要拿。
func pairPCWithToken(t *testing.T, ts *testServer) (string, string) {
	t.Helper()
	return ts.pairDevice(t, "PC "+t.Name(), "Windows 11")
}

// mustPairPCID 只取设备 ID（发起期校验用例只需要一个合法 target ID）。
func mustPairPCID(t *testing.T, ts *testServer) string {
	t.Helper()
	_, id := pairPCWithToken(t, ts)
	return id
}

// mustCreateCommand 走 POST /commands 建一条指令，断言 200 并返回视图。
func mustCreateCommand(t *testing.T, ts *testServer, srcTok, tgtID, objectID, versionID string) map[string]any {
	t.Helper()
	code, body, raw := ts.doJSON(t, http.MethodPost, "/api/v1/commands", map[string]any{
		"target_device_id": tgtID,
		"type":             "restore_request",
		"payload":          map[string]any{"object_id": objectID, "version_id": versionID},
	}, srcTok)
	if code != http.StatusOK {
		t.Fatalf("发起指令状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	return body
}

// cmdStringField 从指令视图取字符串字段。
func cmdStringField(t *testing.T, view map[string]any, field string) string {
	t.Helper()
	v, _ := view[field].(string)
	if v == "" {
		t.Fatalf("指令视图里没有 %s: %v", field, view)
	}
	return v
}

// cmdID 取指令视图的 id。
func cmdID(t *testing.T, view map[string]any) string {
	t.Helper()
	return cmdStringField(t, view, "id")
}

// cmdCommand 在测试库里直接把一条指令的 accepted_at 回拨（模拟租约超时）。
// HTTP 层没有「快进时间」的入口，租约超时只能靠改库存量验证。
func cmdBackdateAcceptedAt(t *testing.T, ts *testServer, id string, at time.Time) {
	t.Helper()
	if _, err := ts.db.Exec(`UPDATE device_commands SET accepted_at = ? WHERE id = ?`,
		at.UnixMilli(), id); err != nil {
		t.Fatalf("回拨 accepted_at 失败: %v", err)
	}
}

// cmdBackdateExpiresAt 在测试库里直接把一条指令的 expires_at 回拨（模拟过期）。
func cmdBackdateExpiresAt(t *testing.T, ts *testServer, id string, at time.Time) {
	t.Helper()
	if _, err := ts.db.Exec(`UPDATE device_commands SET expires_at = ? WHERE id = ?`,
		at.UnixMilli(), id); err != nil {
		t.Fatalf("回拨 expires_at 失败: %v", err)
	}
}

// doRaw 发一个原始字符串体的请求（用于非法 JSON 等 doJSON 覆盖不到的形态）。
func (ts *testServer) doRaw(t *testing.T, method, path, rawBody, bearer string) (int, map[string]any, string) {
	t.Helper()

	req, err := http.NewRequest(method, ts.srv.URL+path, strings.NewReader(rawBody))
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}

	resp, err := ts.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("发请求失败: %v", err)
	}
	defer resp.Body.Close()

	var buf strings.Builder
	if _, err := io.Copy(&buf, resp.Body); err != nil {
		t.Fatalf("读响应体失败: %v", err)
	}
	raw := buf.String()

	var parsed map[string]any
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
			t.Fatalf("响应体不是合法 JSON（状态码 %d）: %q", resp.StatusCode, raw)
		}
	}
	return resp.StatusCode, parsed, raw
}

// TestCommandEndpointsRequireToken 验证 7 个指令端点全部受 requireAuth 保护。
func TestCommandEndpointsRequireToken(t *testing.T) {
	ts := newCommandsTestServer(t)

	cases := []struct{ method, path string }{
		{http.MethodPost, "/api/v1/commands"},
		{http.MethodGet, "/api/v1/commands"},
		{http.MethodGet, "/api/v1/commands/cmd_nope00000000000000000000"},
		{http.MethodPost, "/api/v1/commands/cmd_nope00000000000000000000/accept"},
		{http.MethodPost, "/api/v1/commands/cmd_nope00000000000000000000/complete"},
		{http.MethodPost, "/api/v1/commands/cmd_nope00000000000000000000/fail"},
		{http.MethodPost, "/api/v1/commands/cmd_nope00000000000000000000/cancel"},
	}
	for _, c := range cases {
		if code, _, _ := ts.doJSON(t, c.method, c.path, nil, ""); code != http.StatusUnauthorized {
			t.Errorf("%s %s 无令牌状态码 = %d，期望 401", c.method, c.path, code)
		}
	}
}

// TestCommandLifecycleHTTP 全链路：发起 → target 拉取 → accept → complete，
// previous_version_id 从 complete 透传到 source 视角（详情与拉取都能读到）。
func TestCommandLifecycleHTTP(t *testing.T) {
	ts := newCommandsTestServer(t)
	srcTok, srcID, tgtTok, tgtID := pairCommandEnv(t, ts)
	ids := seedObjectVersions(t, ts, srcTok, "obj_cmd_life", 2)

	// 1. 发起：响应是 queued 视图，未发生的字段不出现（omitempty）。
	cmd := mustCreateCommand(t, ts, srcTok, tgtID, "obj_cmd_life", ids[1])
	if got := cmdStringField(t, cmd, "status"); got != "queued" {
		t.Fatalf("status = %q，期望 queued", got)
	}
	if got := cmdStringField(t, cmd, "source_device_id"); got != srcID {
		t.Fatalf("source_device_id = %q，期望 %q（source 取自令牌）", got, srcID)
	}
	if got := cmdStringField(t, cmd, "target_device_id"); got != tgtID {
		t.Fatalf("target_device_id = %q，期望 %q", got, tgtID)
	}
	if got := cmdStringField(t, cmd, "type"); got != "restore_request" {
		t.Fatalf("type = %q，期望 restore_request", got)
	}
	payload, _ := cmd["payload"].(map[string]any)
	if payload["object_id"] != "obj_cmd_life" || payload["version_id"] != ids[1] {
		t.Fatalf("payload 回显错误: %v", payload)
	}
	if seq, _ := cmd["seq"].(float64); seq <= 0 {
		t.Fatalf("seq = %v，期望正整数", cmd["seq"])
	}
	if id := cmdID(t, cmd); len(id) != len("cmd_")+24 || id[:4] != "cmd_" {
		t.Fatalf("id = %q，期望 cmd_ + 24 hex", id)
	}
	if _, err := time.Parse(time.RFC3339, cmdStringField(t, cmd, "created_at")); err != nil {
		t.Fatalf("created_at 不是 RFC 3339: %v", err)
	}
	if _, err := time.Parse(time.RFC3339, cmdStringField(t, cmd, "expires_at")); err != nil {
		t.Fatalf("expires_at 不是 RFC 3339: %v", err)
	}
	for _, absent := range []string{"result", "error_code", "accepted_at", "finished_at"} {
		if _, ok := cmd[absent]; ok {
			t.Fatalf("queued 视图不应出现 %s: %v", absent, cmd)
		}
	}
	// created_at 与 expires_at 相差 24h（排队有效期）。
	created, _ := time.Parse(time.RFC3339, cmdStringField(t, cmd, "created_at"))
	expires, _ := time.Parse(time.RFC3339, cmdStringField(t, cmd, "expires_at"))
	if d := expires.Sub(created); d < 23*time.Hour || d > 25*time.Hour {
		t.Fatalf("expires_at - created_at = %v，期望约 24h", d)
	}

	id := cmdID(t, cmd)

	// 2. target 拉取：role=target，响应结构与 changelog 同构。
	code, body, raw := ts.doJSON(t, http.MethodGet, "/api/v1/commands?role=target&since=0", nil, tgtTok)
	if code != http.StatusOK {
		t.Fatalf("拉取指令状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if body["since"] != float64(0) || body["limit"] != float64(100) {
		t.Fatalf("since/limit 回显错误: %v", body)
	}
	if latest, _ := body["latest_seq"].(float64); latest < 1 {
		t.Fatalf("latest_seq = %v，期望 ≥ 1", body["latest_seq"])
	}
	cmds, _ := body["commands"].([]any)
	if len(cmds) != 1 {
		t.Fatalf("commands 数 = %d，期望 1（响应 %q）", len(cmds), raw)
	}
	first, _ := cmds[0].(map[string]any)
	if got, _ := first["id"].(string); got != id {
		t.Fatalf("拉到的指令 id = %q，期望 %q", got, id)
	}

	// 3. source 拉取：role=source 也能看到（同一指令的另一个角色视角）。
	code, body, _ = ts.doJSON(t, http.MethodGet, "/api/v1/commands?role=source&since=0", nil, srcTok)
	if code != http.StatusOK {
		t.Fatalf("source 拉取状态码 = %d，期望 200", code)
	}
	if srcCmds, _ := body["commands"].([]any); len(srcCmds) != 1 {
		t.Fatalf("role=source commands 数 = %d，期望 1", len(srcCmds))
	}

	// 4. accept：queued → running，accepted_at 出现。
	code, cmd, raw = ts.doJSON(t, http.MethodPost, "/api/v1/commands/"+id+"/accept", nil, tgtTok)
	if code != http.StatusOK {
		t.Fatalf("accept 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if got := cmdStringField(t, cmd, "status"); got != "running" {
		t.Fatalf("accept 后 status = %q，期望 running", got)
	}
	cmdStringField(t, cmd, "accepted_at")
	if _, ok := cmd["finished_at"]; ok {
		t.Fatal("running 视图不应出现 finished_at")
	}

	// 5. complete：result 原样保存。
	code, cmd, raw = ts.doJSON(t, http.MethodPost, "/api/v1/commands/"+id+"/complete",
		map[string]any{"result": map[string]any{"previous_version_id": "ver_prev"}}, tgtTok)
	if code != http.StatusOK {
		t.Fatalf("complete 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if got := cmdStringField(t, cmd, "status"); got != "done" {
		t.Fatalf("complete 后 status = %q，期望 done", got)
	}
	res, _ := cmd["result"].(map[string]any)
	if res["previous_version_id"] != "ver_prev" {
		t.Fatalf("complete 回显 result 错误: %v", cmd["result"])
	}
	cmdStringField(t, cmd, "finished_at")

	// 6. previous_version_id 从 source 视角可读：详情 + 拉取。
	code, cmd, raw = ts.doJSON(t, http.MethodGet, "/api/v1/commands/"+id, nil, srcTok)
	if code != http.StatusOK {
		t.Fatalf("source 读详情状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	res, _ = cmd["result"].(map[string]any)
	if res == nil || res["previous_version_id"] != "ver_prev" {
		t.Fatalf("source 详情里读不到 previous_version_id: %v", cmd["result"])
	}

	code, body, _ = ts.doJSON(t, http.MethodGet, "/api/v1/commands?role=source&since=0", nil, srcTok)
	if code != http.StatusOK {
		t.Fatalf("source 拉取状态码 = %d，期望 200", code)
	}
	srcCmds, _ := body["commands"].([]any)
	doneView, _ := srcCmds[0].(map[string]any)
	res, _ = doneView["result"].(map[string]any)
	if res == nil || res["previous_version_id"] != "ver_prev" {
		t.Fatalf("source 拉取里读不到 previous_version_id: %v", doneView["result"])
	}

	// 7. 翻页：since 用本批最后一条 seq，下一批为空。
	since := int64(first["seq"].(float64))
	code, body, _ = ts.doJSON(t, http.MethodGet,
		"/api/v1/commands?role=target&since="+strconv.FormatInt(since, 10), nil, tgtTok)
	if code != http.StatusOK {
		t.Fatalf("翻页拉取状态码 = %d，期望 200", code)
	}
	if cmds, _ := body["commands"].([]any); len(cmds) != 0 {
		t.Fatalf("翻页后 commands 数 = %d，期望 0", len(cmds))
	}
	if body["since"] != float64(since) {
		t.Fatalf("翻页 since 回显错误: %v", body["since"])
	}
}

// TestCommandCreateValidationHTTP 表驱动：创建期校验顺序与错误码（契约 4.5.3 冻结）。
func TestCommandCreateValidationHTTP(t *testing.T) {
	ts := newCommandsTestServer(t)
	srcTok, srcID, _, _ := pairCommandEnv(t, ts)
	ids := seedObjectVersions(t, ts, srcTok, "obj_cmd_val", 1)
	seedObjectVersions(t, ts, srcTok, "obj_cmd_tomb", 1)

	_, revID := pairPCWithToken(t, ts) // 旧 PC：先配好再撤销
	_, iosID := ts.pairDevice(t, "iPad", "iOS")
	if code, _, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/devices/"+revID, nil, srcTok); code != http.StatusOK {
		t.Fatalf("撤销旧 PC 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if code, _, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/objects/obj_cmd_tomb", nil, srcTok); code != http.StatusOK {
		t.Fatalf("置墓碑状态码 = %d，期望 200（响应 %q）", code, raw)
	}

	pcID := mustPairPCID(t, ts)
	cases := []struct {
		name       string
		body       map[string]any
		wantStatus int
		wantErr    string
	}{
		{
			name:       "target 不存在",
			body:       map[string]any{"target_device_id": "dev_nope", "type": "restore_request", "payload": map[string]any{"object_id": "obj_cmd_val", "version_id": ids[0]}},
			wantStatus: http.StatusNotFound,
			wantErr:    "not_found",
		},
		{
			name:       "target 是 source 自己",
			body:       map[string]any{"target_device_id": srcID, "type": "restore_request", "payload": map[string]any{"object_id": "obj_cmd_val", "version_id": ids[0]}},
			wantStatus: http.StatusBadRequest,
			wantErr:    "invalid_payload",
		},
		{
			name:       "target 为 iOS（遥控器不是执行者）",
			body:       map[string]any{"target_device_id": iosID, "type": "restore_request", "payload": map[string]any{"object_id": "obj_cmd_val", "version_id": ids[0]}},
			wantStatus: http.StatusBadRequest,
			wantErr:    "target_not_capable",
		},
		{
			name:       "target 已被撤销",
			body:       map[string]any{"target_device_id": revID, "type": "restore_request", "payload": map[string]any{"object_id": "obj_cmd_val", "version_id": ids[0]}},
			wantStatus: http.StatusBadRequest,
			wantErr:    "target_device_revoked",
		},
		{
			name:       "类型非法",
			body:       map[string]any{"target_device_id": pcID, "type": "reboot", "payload": map[string]any{"object_id": "obj_cmd_val", "version_id": ids[0]}},
			wantStatus: http.StatusBadRequest,
			wantErr:    "invalid_payload",
		},
		{
			name:       "payload 缺 version_id",
			body:       map[string]any{"target_device_id": pcID, "type": "restore_request", "payload": map[string]any{"object_id": "obj_cmd_val"}},
			wantStatus: http.StatusBadRequest,
			wantErr:    "invalid_payload",
		},
		{
			name:       "对象不存在",
			body:       map[string]any{"target_device_id": pcID, "type": "restore_request", "payload": map[string]any{"object_id": "obj_nope", "version_id": ids[0]}},
			wantStatus: http.StatusNotFound,
			wantErr:    "not_found",
		},
		{
			name:       "版本不存在或已裁剪",
			body:       map[string]any{"target_device_id": pcID, "type": "restore_request", "payload": map[string]any{"object_id": "obj_cmd_val", "version_id": "ver_nope"}},
			wantStatus: http.StatusNotFound,
			wantErr:    "version_pruned",
		},
		{
			name:       "对象在回收站",
			body:       map[string]any{"target_device_id": pcID, "type": "restore_request", "payload": map[string]any{"object_id": "obj_cmd_tomb", "version_id": ids[0]}},
			wantStatus: http.StatusConflict,
			wantErr:    "object_in_recycle_bin",
		},
		{
			name:       "请求体含未知字段",
			body:       map[string]any{"target_device_id": pcID, "type": "restore_request", "payload": map[string]any{"object_id": "obj_cmd_val", "version_id": ids[0]}, "unexpected": true},
			wantStatus: http.StatusBadRequest,
			wantErr:    "invalid_request",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body, raw := ts.doJSON(t, http.MethodPost, "/api/v1/commands", tc.body, srcTok)
			if code != tc.wantStatus {
				t.Fatalf("状态码 = %d，期望 %d（响应 %q）", code, tc.wantStatus, raw)
			}
			if got, _ := body["error"].(string); got != tc.wantErr {
				t.Fatalf("error = %q，期望 %q（响应 %q）", got, tc.wantErr, raw)
			}
		})
	}

	// 请求体不是合法 JSON → 400 invalid_request（decodeJSON 层）。
	code, body, raw := ts.doRaw(t, http.MethodPost, "/api/v1/commands", "{not json", srcTok)
	if code != http.StatusBadRequest {
		t.Fatalf("非法 JSON 状态码 = %d，期望 400（响应 %q）", code, raw)
	}
	if got, _ := body["error"].(string); got != "invalid_request" {
		t.Fatalf("error = %q，期望 invalid_request", got)
	}

	// 无令牌 → 401。
	if code, _, _ := ts.doJSON(t, http.MethodPost, "/api/v1/commands", cases[0].body, ""); code != http.StatusUnauthorized {
		t.Fatalf("无令牌状态码 = %d，期望 401", code)
	}
}

// TestCommandQueryValidationHTTP 表驱动：GET /commands 的参数校验与 limit 口径。
func TestCommandQueryValidationHTTP(t *testing.T) {
	ts := newCommandsTestServer(t)
	srcTok, _, tgtTok, _ := pairCommandEnv(t, ts)

	cases := []struct {
		name       string
		query      string
		wantStatus int
		wantErr    string
	}{
		{"缺 role", "", http.StatusBadRequest, "invalid_request"},
		{"role 非法", "role=bogus", http.StatusBadRequest, "invalid_request"},
		{"since 非法", "role=target&since=abc", http.StatusBadRequest, "invalid_request"},
		{"since 负数", "role=target&since=-1", http.StatusBadRequest, "invalid_request"},
		{"limit 非法", "role=target&limit=abc", http.StatusBadRequest, "invalid_request"},
		{"limit 零", "role=target&limit=0", http.StatusBadRequest, "invalid_request"},
		{"limit 负数", "role=target&limit=-5", http.StatusBadRequest, "invalid_request"},
		{"合法默认", "role=target&since=0", http.StatusOK, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body, raw := ts.doJSON(t, http.MethodGet, "/api/v1/commands?"+tc.query, nil, srcTok)
			if code != tc.wantStatus {
				t.Fatalf("状态码 = %d，期望 %d（响应 %q）", code, tc.wantStatus, raw)
			}
			if tc.wantErr != "" {
				if got, _ := body["error"].(string); got != tc.wantErr {
					t.Fatalf("error = %q，期望 %q", got, tc.wantErr)
				}
			}
		})
	}

	// limit 超上限截到 500 并回显实际生效值。
	code, body, raw := ts.doJSON(t, http.MethodGet, "/api/v1/commands?role=target&since=0&limit=999", nil, srcTok)
	if code != http.StatusOK {
		t.Fatalf("limit=999 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if body["limit"] != float64(500) {
		t.Fatalf("limit 回显 = %v，期望 500", body["limit"])
	}
	// 空结果时 commands 是空数组而不是 null。
	if cmds, _ := body["commands"].([]any); cmds == nil {
		t.Fatalf("commands 为 null，期望空数组: %q", raw)
	}

	// 方法不对 → 405 + method_not_allowed。
	code, body, _ = ts.doJSON(t, http.MethodPut, "/api/v1/commands", nil, srcTok)
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT /commands 状态码 = %d，期望 405", code)
	}
	if got, _ := body["error"].(string); got != "method_not_allowed" {
		t.Fatalf("error = %q，期望 method_not_allowed", got)
	}
	code, body, _ = ts.doJSON(t, http.MethodPut, "/api/v1/commands/cmd_nope00000000000000000000", nil, srcTok)
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT /commands/{id} 状态码 = %d，期望 405", code)
	}

	// 无令牌 → 401。
	if code, _, _ := ts.doJSON(t, http.MethodGet, "/api/v1/commands?role=target", nil, ""); code != http.StatusUnauthorized {
		t.Fatalf("无令牌状态码 = %d，期望 401", code)
	}

	// latest_seq 按角色过滤：src 发一条给新 PC 后，src 的 source 角色有值，
	// src 的 target 角色仍为 0（它没有作为 target 的指令）。
	ids := seedObjectVersions(t, ts, srcTok, "obj_cmd_q", 1)
	cmd := mustCreateCommand(t, ts, srcTok, mustPairPCID(t, ts), "obj_cmd_q", ids[0])
	seq, _ := cmd["seq"].(float64)

	code, body, _ = ts.doJSON(t, http.MethodGet, "/api/v1/commands?role=source&since=0", nil, srcTok)
	if code != http.StatusOK || body["latest_seq"] != seq {
		t.Fatalf("role=source latest_seq = %v，期望 %v", body["latest_seq"], seq)
	}
	code, body, _ = ts.doJSON(t, http.MethodGet, "/api/v1/commands?role=target&since=0", nil, srcTok)
	if code != http.StatusOK || body["latest_seq"] != float64(0) {
		t.Fatalf("src 的 target 角色 latest_seq = %v，期望 0（按角色过滤）", body["latest_seq"])
	}
	_ = tgtTok
}

// TestCommandRoleErrorsHTTP 表驱动：详情与四个动作端点的越权 403 与 404。
func TestCommandRoleErrorsHTTP(t *testing.T) {
	ts := newCommandsTestServer(t)
	srcTok, _, tgtTok, _ := pairCommandEnv(t, ts)
	thirdTok, _ := ts.pairDevice(t, "客厅 Mac", "macOS 15")

	// 指令的 target 是另一台新 PC：pairCommandEnv 的 tgt 不是本用例指令的 target，
	// 于是「pairCommandEnv 的 src / tgt」两端都不是这台 PC，正好做越权方。
	tgtTok2, tgtID2 := pairPCWithToken(t, ts)
	ids := seedObjectVersions(t, ts, srcTok, "obj_cmd_role", 1)
	cmd := mustCreateCommand(t, ts, srcTok, tgtID2, "obj_cmd_role", ids[0])
	id := cmdID(t, cmd)

	cases := []struct {
		name       string
		method     string
		path       string
		body       map[string]any
		token      string
		wantStatus int
		wantErr    string
	}{
		{"同用户其他设备读详情", http.MethodGet, "/api/v1/commands/" + id, nil, thirdTok, http.StatusForbidden, "forbidden_device"},
		{"非 target 调 accept", http.MethodPost, "/api/v1/commands/" + id + "/accept", nil, srcTok, http.StatusForbidden, "forbidden_device"},
		{"非 target 调 complete", http.MethodPost, "/api/v1/commands/" + id + "/complete", map[string]any{"result": map[string]any{"previous_version_id": "v"}}, srcTok, http.StatusForbidden, "forbidden_device"},
		{"非 target 调 fail", http.MethodPost, "/api/v1/commands/" + id + "/fail", map[string]any{"error_code": "unknown"}, srcTok, http.StatusForbidden, "forbidden_device"},
		{"非 source 调 cancel", http.MethodPost, "/api/v1/commands/" + id + "/cancel", nil, tgtTok2, http.StatusForbidden, "forbidden_device"},
		{"详情 404", http.MethodGet, "/api/v1/commands/cmd_nope00000000000000000000", nil, srcTok, http.StatusNotFound, "not_found"},
		{"accept 404", http.MethodPost, "/api/v1/commands/cmd_nope00000000000000000000/accept", nil, tgtTok, http.StatusNotFound, "not_found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body, raw := ts.doJSON(t, tc.method, tc.path, tc.body, tc.token)
			if code != tc.wantStatus {
				t.Fatalf("状态码 = %d，期望 %d（响应 %q）", code, tc.wantStatus, raw)
			}
			if got, _ := body["error"].(string); got != tc.wantErr {
				t.Fatalf("error = %q，期望 %q", got, tc.wantErr)
			}
		})
	}

	// target 自己读详情是 200（正路对照，防止 403 是全局误伤）。
	if code, _, raw := ts.doJSON(t, http.MethodGet, "/api/v1/commands/"+id, nil, tgtTok2); code != http.StatusOK {
		t.Fatalf("target 读详情状态码 = %d，期望 200（响应 %q）", code, raw)
	}
}

// TestCommandStateErrorsHTTP 表驱动：状态不允许该动作 → 409 command_not_actionable；
// fail 的 error_code 枚举校验 → 400 invalid_request。
func TestCommandStateErrorsHTTP(t *testing.T) {
	ts := newCommandsTestServer(t)
	srcTok, _, _, _ := pairCommandEnv(t, ts)
	ids := seedObjectVersions(t, ts, srcTok, "obj_cmd_state", 1)

	// newCmd 发一条指令并返回 (指令 id, target 的令牌)。
	newCmd := func() (string, string) {
		t.Helper()
		pcTok, pcID := pairPCWithToken(t, ts)
		return cmdID(t, mustCreateCommand(t, ts, srcTok, pcID, "obj_cmd_state", ids[0])), pcTok
	}
	accept := func(id, tok string) {
		t.Helper()
		if code, _, raw := ts.doJSON(t, http.MethodPost, "/api/v1/commands/"+id+"/accept", nil, tok); code != http.StatusOK {
			t.Fatalf("accept %s 状态码 = %d，期望 200（响应 %q）", id, code, raw)
		}
	}
	complete := func(id, tok string) {
		t.Helper()
		if code, _, raw := ts.doJSON(t, http.MethodPost, "/api/v1/commands/"+id+"/complete",
			map[string]any{"result": map[string]any{"previous_version_id": "v"}}, tok); code != http.StatusOK {
			t.Fatalf("complete %s 状态码 = %d，期望 200（响应 %q）", id, code, raw)
		}
	}

	cases := []struct {
		name       string
		prepare    func() (id, tok string) // 返回就绪指令 id 与该用例的调用方令牌
		method     string
		suffix     string
		body       map[string]any
		wantStatus int
		wantErr    string
	}{
		{
			name:       "对 queued complete",
			prepare:    newCmd,
			method:     http.MethodPost,
			suffix:     "/complete",
			body:       map[string]any{"result": map[string]any{"previous_version_id": "v"}},
			wantStatus: http.StatusConflict,
			wantErr:    "command_not_actionable",
		},
		{
			name:       "对 queued fail",
			prepare:    newCmd,
			method:     http.MethodPost,
			suffix:     "/fail",
			body:       map[string]any{"error_code": "unknown"},
			wantStatus: http.StatusConflict,
			wantErr:    "command_not_actionable",
		},
		{
			name: "对 running cancel（由 source 调，角色对、状态不对）",
			prepare: func() (string, string) {
				id, tok := newCmd()
				accept(id, tok)
				return id, srcTok
			},
			method:     http.MethodPost,
			suffix:     "/cancel",
			wantStatus: http.StatusConflict,
			wantErr:    "command_not_actionable",
		},
		{
			name: "对 done accept",
			prepare: func() (string, string) {
				id, tok := newCmd()
				accept(id, tok)
				complete(id, tok)
				return id, tok
			},
			method:     http.MethodPost,
			suffix:     "/accept",
			wantStatus: http.StatusConflict,
			wantErr:    "command_not_actionable",
		},
		{
			name: "fail 的 error_code 不在枚举内",
			prepare: func() (string, string) {
				id, tok := newCmd()
				accept(id, tok)
				return id, tok
			},
			method:     http.MethodPost,
			suffix:     "/fail",
			body:       map[string]any{"error_code": "alien_invasion"},
			wantStatus: http.StatusBadRequest,
			wantErr:    "invalid_request",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, tok := tc.prepare()
			code, body, raw := ts.doJSON(t, tc.method, "/api/v1/commands/"+id+tc.suffix, tc.body, tok)
			if code != tc.wantStatus {
				t.Fatalf("状态码 = %d，期望 %d（响应 %q）", code, tc.wantStatus, raw)
			}
			if got, _ := body["error"].(string); got != tc.wantErr {
				t.Fatalf("error = %q，期望 %q", got, tc.wantErr)
			}
		})
	}
}

// TestCommandLeaseReacceptHTTP 验证租约语义（契约 4.5.6）：
// 租约内重复 accept 幂等（accepted_at 不刷新）；租约超时后 target 可重新
// accept（刷新 accepted_at，重新执行），随后仍可 complete。
func TestCommandLeaseReacceptHTTP(t *testing.T) {
	ts := newCommandsTestServer(t)
	srcTok, _, tgtTok, tgtID := pairCommandEnv(t, ts)
	ids := seedObjectVersions(t, ts, srcTok, "obj_cmd_lease", 1)
	id := cmdID(t, mustCreateCommand(t, ts, srcTok, tgtID, "obj_cmd_lease", ids[0]))

	// 首次 accept。
	_, cmd, _ := ts.doJSON(t, http.MethodPost, "/api/v1/commands/"+id+"/accept", nil, tgtTok)
	cmdStringField(t, cmd, "accepted_at")

	// 租约内重复 accept：200 幂等，accepted_at 不刷新。同秒内两次 accept 的
	// RFC 3339 字符串无法区分，改成先回拨 2 分钟（仍在 10 分钟租约内），
	// 幂等的重复 accept 应保持回拨后的时刻，而不是拉到当前时刻。
	inLease := time.Now().Add(-2 * time.Minute)
	cmdBackdateAcceptedAt(t, ts, id, inLease)
	code, cmd, raw := ts.doJSON(t, http.MethodPost, "/api/v1/commands/"+id+"/accept", nil, tgtTok)
	if code != http.StatusOK {
		t.Fatalf("租约内重复 accept 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	keptAt, _ := time.Parse(time.RFC3339, cmdStringField(t, cmd, "accepted_at"))
	if d := time.Since(keptAt); d < 90*time.Second {
		t.Fatalf("租约内重复 accept 刷新了 accepted_at（距现在仅 %v，期望仍是回拨后的 ~2 分钟前）", d)
	}
	if got := cmdStringField(t, cmd, "status"); got != "running" {
		t.Fatalf("租约内重复 accept 后 status = %q，期望 running", got)
	}

	// 回拨 accepted_at 超过 10 分钟租约：重新 accept 允许并刷新 accepted_at。
	cmdBackdateAcceptedAt(t, ts, id, time.Now().Add(-11*time.Minute))
	code, cmd, raw = ts.doJSON(t, http.MethodPost, "/api/v1/commands/"+id+"/accept", nil, tgtTok)
	if code != http.StatusOK {
		t.Fatalf("租约超时后 accept 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	refreshedAt, _ := time.Parse(time.RFC3339, cmdStringField(t, cmd, "accepted_at"))
	if d := time.Since(refreshedAt); d > time.Minute {
		t.Fatalf("租约超时后重新 accept 未刷新 accepted_at（距现在 %v，期望当前时刻附近）", d)
	}

	// 重新执行后 complete 仍成功（「至少一次」闭环）。
	code, cmd, raw = ts.doJSON(t, http.MethodPost, "/api/v1/commands/"+id+"/complete",
		map[string]any{"result": map[string]any{"previous_version_id": "ver_lease"}}, tgtTok)
	if code != http.StatusOK {
		t.Fatalf("重新 accept 后 complete 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if got := cmdStringField(t, cmd, "status"); got != "done" {
		t.Fatalf("complete 后 status = %q，期望 done", got)
	}
}

// TestCommandLazyExpireHTTP 验证惰性过期（契约 4.5.2）：
// 过了 expires_at 的 queued 在读取 / 拉取时被置 expired；对它做动作 409。
func TestCommandLazyExpireHTTP(t *testing.T) {
	ts := newCommandsTestServer(t)
	srcTok, _, tgtTok, tgtID := pairCommandEnv(t, ts)
	ids := seedObjectVersions(t, ts, srcTok, "obj_cmd_exp", 1)
	id := cmdID(t, mustCreateCommand(t, ts, srcTok, tgtID, "obj_cmd_exp", ids[0]))

	cmdBackdateExpiresAt(t, ts, id, time.Now().Add(-time.Hour))

	// 拉取触发惰性过期：状态 expired，finished_at 出现。
	code, body, raw := ts.doJSON(t, http.MethodGet, "/api/v1/commands?role=target&since=0", nil, tgtTok)
	if code != http.StatusOK {
		t.Fatalf("拉取状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	cmds, _ := body["commands"].([]any)
	if len(cmds) != 1 {
		t.Fatalf("commands 数 = %d，期望 1", len(cmds))
	}
	view, _ := cmds[0].(map[string]any)
	if got, _ := view["status"].(string); got != "expired" {
		t.Fatalf("过期后 status = %q，期望 expired", got)
	}
	if _, ok := view["finished_at"].(string); !ok {
		t.Fatalf("expired 视图应有 finished_at: %v", view)
	}

	// 详情同样读到 expired。
	code, view, raw = ts.doJSON(t, http.MethodGet, "/api/v1/commands/"+id, nil, srcTok)
	if code != http.StatusOK {
		t.Fatalf("source 读详情状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if got, _ := view["status"].(string); got != "expired" {
		t.Fatalf("详情 status = %q，期望 expired", got)
	}

	// 对 expired 的动作 → 409 command_not_actionable（accept 与 cancel 两侧）。
	if code, body, _ := ts.doJSON(t, http.MethodPost, "/api/v1/commands/"+id+"/accept", nil, tgtTok); code != http.StatusConflict {
		t.Fatalf("对 expired accept 状态码 = %d，期望 409", code)
	} else if got, _ := body["error"].(string); got != "command_not_actionable" {
		t.Fatalf("对 expired accept error = %q，期望 command_not_actionable", got)
	}
	if code, body, _ := ts.doJSON(t, http.MethodPost, "/api/v1/commands/"+id+"/cancel", nil, srcTok); code != http.StatusConflict {
		t.Fatalf("对 expired cancel 状态码 = %d，期望 409", code)
	} else if got, _ := body["error"].(string); got != "command_not_actionable" {
		t.Fatalf("对 expired cancel error = %q，期望 command_not_actionable", got)
	}
}

// TestCommandRevokeLinkageHTTP 验证撤销联动（契约 4.5.2）：
// DELETE /devices/{id} 同一事务里撤销设备 + 吊销令牌 + 取消 queued 指令；
// target 侧写 target_revoked、source 侧写 source_revoked，running 不动，
// 对端（未被撤销的一方）读得到；被撤销设备的令牌立即失效。
func TestCommandRevokeLinkageHTTP(t *testing.T) {
	ts := newCommandsTestServer(t)
	srcTok, _, tgtTok, tgtID := pairCommandEnv(t, ts)
	pc3Tok, pc3ID := pairPCWithToken(t, ts)
	ids := seedObjectVersions(t, ts, srcTok, "obj_cmd_rev", 1)

	// cmdT：tgt 作为 target；cmdS：tgt 作为 source（发给 pc3）；cmdR：running。
	cmdT := cmdID(t, mustCreateCommand(t, ts, srcTok, tgtID, "obj_cmd_rev", ids[0]))
	cmdS := cmdID(t, mustCreateCommand(t, ts, tgtTok, pc3ID, "obj_cmd_rev", ids[0]))
	cmdR := cmdID(t, mustCreateCommand(t, ts, srcTok, tgtID, "obj_cmd_rev", ids[0]))
	if code, _, raw := ts.doJSON(t, http.MethodPost, "/api/v1/commands/"+cmdR+"/accept", nil, tgtTok); code != http.StatusOK {
		t.Fatalf("accept cmdR 状态码 = %d，期望 200（响应 %q）", code, raw)
	}

	// 撤销 tgt（用 src 的令牌调，同用户任意设备可撤）。
	code, body, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/devices/"+tgtID, nil, srcTok)
	if code != http.StatusOK {
		t.Fatalf("撤销设备状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if got, _ := body["device_id"].(string); got != tgtID {
		t.Fatalf("撤销响应 device_id = %q，期望 %q", got, tgtID)
	}
	if revoked, _ := body["revoked"].(bool); !revoked {
		t.Fatalf("撤销响应 revoked = %v，期望 true（响应 %q）", body["revoked"], raw)
	}

	// 被撤销设备的令牌立即失效（同一事务吊销了 session_token）。
	if code, _, _ := ts.doJSON(t, http.MethodGet, "/api/v1/devices", nil, tgtTok); code != http.StatusUnauthorized {
		t.Fatalf("被撤销设备令牌状态码 = %d，期望 401", code)
	}

	// 对端读得到取消结果：target 侧 target_revoked、source 侧 source_revoked。
	checkCanceled := func(id, viewerTok, wantCode string) {
		t.Helper()
		code, view, raw := ts.doJSON(t, http.MethodGet, "/api/v1/commands/"+id, nil, viewerTok)
		if code != http.StatusOK {
			t.Fatalf("读指令 %s 状态码 = %d，期望 200（响应 %q）", id, code, raw)
		}
		if got, _ := view["status"].(string); got != "canceled" {
			t.Fatalf("指令 %s status = %q，期望 canceled（视图 %v）", id, got, view)
		}
		if got, _ := view["error_code"].(string); got != wantCode {
			t.Fatalf("指令 %s error_code = %q，期望 %q", id, got, wantCode)
		}
		if _, ok := view["finished_at"].(string); !ok {
			t.Fatalf("canceled 视图应有 finished_at: %v", view)
		}
	}
	checkCanceled(cmdT, srcTok, "target_revoked") // target 被撤，source（src）读得到
	checkCanceled(cmdS, pc3Tok, "source_revoked") // source 被撤，target（pc3）读得到

	// running 不受联动影响：仍是 running。
	code, view, raw := ts.doJSON(t, http.MethodGet, "/api/v1/commands/"+cmdR, nil, srcTok)
	if code != http.StatusOK {
		t.Fatalf("读 cmdR 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if got, _ := view["status"].(string); got != "running" {
		t.Fatalf("running 指令 status = %q，期望 running（联动只动 queued）", got)
	}

	// source 视角拉取也能看到 canceled（轮询路径）：src 名下 2 条（cmdT 已
	// canceled + cmdR 仍 running；cmdS 的 source 是被撤销的 tgt，不在 src 视角）。
	code, body, _ = ts.doJSON(t, http.MethodGet, "/api/v1/commands?role=source&since=0", nil, srcTok)
	if code != http.StatusOK {
		t.Fatalf("source 拉取状态码 = %d，期望 200", code)
	}
	srcCmds, _ := body["commands"].([]any)
	if len(srcCmds) != 2 {
		t.Fatalf("source 角色指令数 = %d，期望 2（响应 %q）", len(srcCmds), raw)
	}
}

// TestCommandsDoNotDisturbExistingRoutes 旧客户端无感知：装配指令端点后，
// 既有端点行为不变（同一服务上完成配对、写对象、拉 changelog、列设备）。
func TestCommandsDoNotDisturbExistingRoutes(t *testing.T) {
	ts := newCommandsTestServer(t)
	tok, _ := ts.pairDevice(t, "旧客户端 PC", "Windows 11")

	if code, _, raw := ts.doJSON(t, http.MethodGet, "/api/v1/devices", nil, tok); code != http.StatusOK {
		t.Fatalf("列设备状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	seedObjectVersions(t, ts, tok, "obj_cmd_compat", 1)
	if code, _, raw := ts.doJSON(t, http.MethodGet, "/api/v1/changelog?since=0", nil, tok); code != http.StatusOK {
		t.Fatalf("拉 changelog 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if code, _, raw := ts.doJSON(t, http.MethodGet, "/healthz", nil, ""); code != http.StatusOK {
		t.Fatalf("healthz 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
}
