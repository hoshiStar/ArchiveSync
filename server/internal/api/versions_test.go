// 本文件从 HTTP 层验证历史版本端点（改造方案 P0，api/versions.go）：
//
//   - GET  /api/v1/objects/{id}/versions   列表形状、倒序、is_current、
//     retained_limit 与「越权对象按 404」；
//   - POST /api/v1/objects/{id}/rollback   回滚成功、版本不存在 404 version_pruned、
//     空 version_id 400 invalid_version_id、墓碑对象 409 object_tombstoned；
//   - 两个端点都受 requireAuth 保护（无令牌 401）。
package api_test

import (
	"net/http"
	"testing"
)

// seedObjectVersions 依次写 n 个版本，返回最后一次响应的版本 ID（当前版本）。
func seedObjectVersions(t *testing.T, ts *testServer, token, objectID string, n int) []string {
	t.Helper()
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		code, body, raw := ts.doJSON(t, http.MethodPut, "/api/v1/objects/"+objectID, map[string]any{
			"logical_path": "/GameSaves/ER0000.sl2",
			"name":         "ER0000.sl2",
			"size":         100 + i,
			"content_hash": "sha256:seed-" + objectID + "-v" + string(rune('0'+i)),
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

func TestObjectVersionsEndpointsRequireToken(t *testing.T) {
	ts := newMetadataTestServer(t)

	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/objects/obj_x/versions"},
		{http.MethodPost, "/api/v1/objects/obj_x/rollback"},
	} {
		if code, _, _ := ts.doJSON(t, c.method, c.path, nil, ""); code != http.StatusUnauthorized {
			t.Errorf("%s %s 无令牌状态码 = %d，期望 401", c.method, c.path, code)
		}
	}
}

func TestListObjectVersionsHTTP(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "SteamDeck", "macOS 15")

	ids := seedObjectVersions(t, ts, token, "obj_ver_list", 3)

	code, body, raw := ts.doJSON(t, http.MethodGet, "/api/v1/objects/obj_ver_list/versions", nil, token)
	if code != http.StatusOK {
		t.Fatalf("GET versions 状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if got, _ := body["current_version_id"].(string); got != ids[2] {
		t.Fatalf("current_version_id = %q，期望 %q", got, ids[2])
	}
	if got, _ := body["retained_limit"].(float64); got != 5 {
		t.Fatalf("retained_limit = %v，期望 5", got)
	}

	versions, _ := body["versions"].([]any)
	if len(versions) != 3 {
		t.Fatalf("版本数 = %d，期望 3（响应 %q）", len(versions), raw)
	}
	first, _ := versions[0].(map[string]any)
	if got, _ := first["id"].(string); got != ids[2] {
		t.Fatalf("首条版本 = %q，期望最新 %q（倒序）", got, ids[2])
	}
	if isCurrent, _ := first["is_current"].(bool); !isCurrent {
		t.Fatalf("首条版本 is_current = false，期望 true")
	}
	if _, ok := first["storage_key"]; ok {
		t.Fatalf("响应不该暴露 storage_key（服务端磁盘布局细节）")
	}

	// limit 生效；非正整数被拒。
	if code, body, _ := ts.doJSON(t, http.MethodGet, "/api/v1/objects/obj_ver_list/versions?limit=2", nil, token); code != http.StatusOK {
		t.Fatalf("limit=2 状态码 = %d，期望 200", code)
	} else if vs, _ := body["versions"].([]any); len(vs) != 2 {
		t.Fatalf("limit=2 返回 %d 条，期望 2", len(vs))
	}
	if code, _, _ := ts.doJSON(t, http.MethodGet, "/api/v1/objects/obj_ver_list/versions?limit=0", nil, token); code != http.StatusBadRequest {
		t.Fatalf("limit=0 状态码 = %d，期望 400", code)
	}

	// 不存在的对象按 404，不泄露「别人的对象存在」。
	if code, _, _ := ts.doJSON(t, http.MethodGet, "/api/v1/objects/obj_not_exist/versions", nil, token); code != http.StatusNotFound {
		t.Fatalf("不存在对象状态码 = %d，期望 404", code)
	}
}

func TestRollbackObjectHTTP(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "SteamDeck", "macOS 15")

	ids := seedObjectVersions(t, ts, token, "obj_ver_rollback", 3)

	// 回滚到第一版。
	code, body, raw := ts.doJSON(t, http.MethodPost, "/api/v1/objects/obj_ver_rollback/rollback",
		map[string]any{"version_id": ids[0]}, token)
	if code != http.StatusOK {
		t.Fatalf("回滚状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	obj, _ := body["object"].(map[string]any)
	if got, _ := obj["current_version_id"].(string); got != ids[0] {
		t.Fatalf("回滚后 current_version_id = %q，期望 %q", got, ids[0])
	}
	if got, _ := obj["size"].(float64); got != 100 {
		t.Fatalf("回滚后 size = %v，期望 100（第一版）", got)
	}
	if got, _ := body["restored_from"].(string); got != ids[0] {
		t.Fatalf("restored_from = %q，期望 %q", got, ids[0])
	}

	// 回滚后版本列表长度不变，且 is_current 跟到第一版。
	_, vbody, _ := ts.doJSON(t, http.MethodGet, "/api/v1/objects/obj_ver_rollback/versions", nil, token)
	versions, _ := vbody["versions"].([]any)
	if len(versions) != 3 {
		t.Fatalf("回滚后版本数 = %d，期望仍为 3（不新增版本行）", len(versions))
	}
	last, _ := versions[len(versions)-1].(map[string]any)
	if got, _ := last["id"].(string); got != ids[0] {
		t.Fatalf("末条版本 = %q，期望 %q", got, ids[0])
	}
	if isCurrent, _ := last["is_current"].(bool); !isCurrent {
		t.Fatalf("回滚后第一版 is_current = false，期望 true")
	}

	// 空 version_id → 400 invalid_version_id。
	code, body, _ = ts.doJSON(t, http.MethodPost, "/api/v1/objects/obj_ver_rollback/rollback",
		map[string]any{"version_id": "  "}, token)
	if code != http.StatusBadRequest {
		t.Fatalf("空 version_id 状态码 = %d，期望 400", code)
	}
	if got, _ := body["error"].(string); got != "invalid_version_id" {
		t.Fatalf("空 version_id 错误码 = %q，期望 invalid_version_id", got)
	}

	// 不存在的版本 → 404 version_pruned（与「已裁剪」同一结论）。
	code, body, _ = ts.doJSON(t, http.MethodPost, "/api/v1/objects/obj_ver_rollback/rollback",
		map[string]any{"version_id": "ver_not_exist"}, token)
	if code != http.StatusNotFound {
		t.Fatalf("不存在版本状态码 = %d，期望 404", code)
	}
	if got, _ := body["error"].(string); got != "version_pruned" {
		t.Fatalf("不存在版本错误码 = %q，期望 version_pruned", got)
	}

	// 墓碑对象不能回滚内容 → 409 object_tombstoned。
	if code, _, raw := ts.doJSON(t, http.MethodDelete, "/api/v1/objects/obj_ver_rollback", nil, token); code != http.StatusOK {
		t.Fatalf("置墓碑状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	code, body, _ = ts.doJSON(t, http.MethodPost, "/api/v1/objects/obj_ver_rollback/rollback",
		map[string]any{"version_id": ids[1]}, token)
	if code != http.StatusConflict {
		t.Fatalf("墓碑对象回滚状态码 = %d，期望 409", code)
	}
	if got, _ := body["error"].(string); got != "object_in_recycle_bin" {
		t.Fatalf("墓碑对象回滚错误码 = %q，期望 object_tombstoned", got)
	}
}

// TestRollbackResponsePreviousVersionID 验证 P0-3.1：回滚响应带 previous_version_id
// （恢复前的 current），撤销 = 再回滚到它，内容哈希与恢复前一致；旧客户端依赖的
// restored_from 字段保留不变。
func TestRollbackResponsePreviousVersionID(t *testing.T) {
	ts := newMetadataTestServer(t)
	token, _ := ts.pairDevice(t, "SteamDeck", "macOS 15")

	ids := seedObjectVersions(t, ts, token, "obj_undo", 3)

	// 恢复到第一版：previous_version_id 指向恢复前的 current（第三版）。
	code, body, raw := ts.doJSON(t, http.MethodPost, "/api/v1/objects/obj_undo/rollback",
		map[string]any{"version_id": ids[0]}, token)
	if code != http.StatusOK {
		t.Fatalf("回滚状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if got, _ := body["restored_from"].(string); got != ids[0] {
		t.Errorf("restored_from = %q，期望 %q（旧客户端兼容字段保留）", got, ids[0])
	}
	if got, _ := body["previous_version_id"].(string); got != ids[2] {
		t.Fatalf("previous_version_id = %q，期望 %q", got, ids[2])
	}

	// 恢复前的检查点在版本列表里已被固定为 pre_restore。
	_, vbody, _ := ts.doJSON(t, http.MethodGet, "/api/v1/objects/obj_undo/versions", nil, token)
	for _, av := range vbody["versions"].([]any) {
		v, _ := av.(map[string]any)
		if id, _ := v["id"].(string); id == ids[2] {
			if pinned, _ := v["pinned"].(bool); !pinned {
				t.Error("恢复前版本 pinned = false，期望 true")
			}
			if kind, _ := v["checkpoint_kind"].(string); kind != "pre_restore" {
				t.Errorf("恢复前版本 checkpoint_kind = %q，期望 pre_restore", kind)
			}
		}
	}

	// 撤销 = 再回滚到 previous_version_id：内容哈希回到恢复前水平。
	code, body, raw = ts.doJSON(t, http.MethodPost, "/api/v1/objects/obj_undo/rollback",
		map[string]any{"version_id": ids[2]}, token)
	if code != http.StatusOK {
		t.Fatalf("撤销状态码 = %d，期望 200（响应 %q）", code, raw)
	}
	if got, _ := body["previous_version_id"].(string); got != ids[0] {
		t.Errorf("撤销后 previous_version_id = %q，期望 %q", got, ids[0])
	}
	obj, _ := body["object"].(map[string]any)
	if got, _ := obj["content_hash"].(string); got != "sha256:seed-obj_undo-v2" {
		t.Errorf("撤销后 content_hash = %q，期望恢复前的 %q", got, "sha256:seed-obj_undo-v2")
	}
	if got, _ := obj["current_version_id"].(string); got != ids[2] {
		t.Errorf("撤销后 current_version_id = %q，期望 %q", got, ids[2])
	}

	// 幂等：目标已是当前版本时 previous_version_id 与 restored_from 相同。
	code, body, _ = ts.doJSON(t, http.MethodPost, "/api/v1/objects/obj_undo/rollback",
		map[string]any{"version_id": ids[2]}, token)
	if code != http.StatusOK {
		t.Fatalf("幂等恢复状态码 = %d，期望 200", code)
	}
	if got, _ := body["previous_version_id"].(string); got != ids[2] {
		t.Errorf("幂等恢复 previous_version_id = %q，期望与 restored_from 相同 %q", got, ids[2])
	}

	// 失败路径无 pin 副作用：回滚不存在的版本后，列表里不应出现任何 pinned。
	if code, _, _ := ts.doJSON(t, http.MethodPost, "/api/v1/objects/obj_undo/rollback",
		map[string]any{"version_id": "ver_missing"}, token); code != http.StatusNotFound {
		t.Fatalf("不存在版本状态码 = %d，期望 404", code)
	}
	_, vbody, _ = ts.doJSON(t, http.MethodGet, "/api/v1/objects/obj_undo/versions", nil, token)
	for _, av := range vbody["versions"].([]any) {
		v, _ := av.(map[string]any)
		if id, _ := v["id"].(string); id == ids[1] {
			if pinned, _ := v["pinned"].(bool); pinned {
				t.Errorf("未参与恢复的版本 %s 不应被固定", id)
			}
		}
	}
}
