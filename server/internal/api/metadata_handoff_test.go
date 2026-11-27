// P0-4.1 对象视图补 current_version_device_id 的 HTTP 层测试：
//
// GET /api/v1/objects/{id} 与 PUT /api/v1/objects/{id} 的响应必须带
// current_version_device_id —— Agent 在收到 409 base_version_conflict 后，
// 靠它判断「服务端当前版本是本机传的还是另一台设备传的」（设计文档 v1.4
// 第 14 节第 5 条：分级判定靠服务端下发的 device_id，不靠显示名）。
//
// 契约（api-contract.md §4.1）：该字段只出现在单对象 GET/PUT 响应里；
// 列表端点不回查版本行，字段省略。
package api_test

import (
	"net/http"
	"testing"
)

// metadataHandoffUpload 走完一次三步上传，返回对象 ID 与版本 ID。
func metadataHandoffUpload(t *testing.T, us *uploadTestServer, tok, logicalPath string, content []byte) (string, string) {
	t.Helper()
	id, created := us.createUpload(t, tok, map[string]any{
		"logical_path":    logicalPath,
		"name":            "ER0000.sl2",
		"size":            len(content),
		"content_hash":    sha256Hex(content),
		"idempotency_key": "handoff-" + logicalPath,
	})
	objectID, _ := created["object_id"].(string)
	if code, _, raw := us.putChunk(t, id, 0, content, tok); code != http.StatusOK {
		t.Fatalf("上传分块返回 %d，体 %s", code, raw)
	}
	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("提交返回 %d，期望 200，体 %s", code, raw)
	}
	ver, _ := body["version"].(map[string]any)
	versionID, _ := ver["id"].(string)
	if objectID == "" || versionID == "" {
		t.Fatalf("提交响应缺少对象或版本 ID: %s", raw)
	}
	return objectID, versionID
}

// metadataHandoffPair 走一遍配对，返回令牌明文与服务端登记的设备 ID。
func metadataHandoffPair(t *testing.T, us *uploadTestServer, name, platform string) (string, string) {
	t.Helper()
	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/pairing/request", nil, "")
	if code != http.StatusOK {
		t.Fatalf("配对请求返回 %d，体 %s", code, raw)
	}
	codeStr, _ := body["code"].(string)
	code, body, raw = us.doJSON(t, http.MethodPost, "/api/v1/pairing/verify", map[string]any{
		"code":        codeStr,
		"device_name": name,
		"platform":    platform,
	}, "")
	if code != http.StatusOK {
		t.Fatalf("配对校验返回 %d，体 %s", code, raw)
	}
	tok, _ := body["token"].(string)
	dev, _ := body["device"].(map[string]any)
	devID, _ := dev["id"].(string)
	if tok == "" || devID == "" {
		t.Fatalf("配对响应缺 token/device.id: %s", raw)
	}
	return tok, devID
}

func TestGetObjectReturnsCurrentVersionDeviceID(t *testing.T) {
	us := newUploadTestServer(t)

	// 设备 A 上传第一版，设备 B 上传第二版：current_version_device_id 必须是 B。
	tokA, _ := metadataHandoffPair(t, us, "PC-A", "windows")
	objectID, _ := metadataHandoffUpload(t, us, tokA, "/GameSaves/ER/ER0000.sl2", []byte("save from A"))

	tokB, devB := metadataHandoffPair(t, us, "PC-B", "darwin")
	contentB := []byte("save from B!")
	id2, created := us.createUpload(t, tokB, map[string]any{
		"object_id":       objectID,
		"logical_path":    "/GameSaves/ER/ER0000.sl2",
		"name":            "ER0000.sl2",
		"size":            len(contentB),
		"content_hash":    sha256Hex(contentB),
		"idempotency_key": "handoff-b",
	})
	if code, _, raw := us.putChunk(t, id2, 0, contentB, tokB); code != http.StatusOK {
		t.Fatalf("B 上传分块返回 %d，体 %s", code, raw)
	}
	if code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id2+"/complete", nil, tokB); code != http.StatusOK {
		t.Fatalf("B 提交返回 %d，期望 200，体 %s（会话 %v）", code, raw, created)
	} else {
		_ = body
	}

	code, body, raw := us.doJSON(t, http.MethodGet, "/api/v1/objects/"+objectID, nil, tokB)
	if code != http.StatusOK {
		t.Fatalf("GET 对象返回 %d，体 %s", code, raw)
	}
	obj, _ := body["object"].(map[string]any)
	if obj == nil {
		t.Fatalf("响应缺少 object: %s", raw)
	}
	got, _ := obj["current_version_device_id"].(string)
	if got == "" {
		t.Fatalf("GET /objects/{id} 响应缺 current_version_device_id: %s", raw)
	}
	if got != devB {
		t.Fatalf("current_version_device_id = %s，期望当前版本上传设备 %s", got, devB)
	}

	// PUT 响应（对象 upsert 追加新版本）也应带该字段，且指向新版本的设备。
	code, body, raw = us.doJSON(t, http.MethodPut, "/api/v1/objects/"+objectID, map[string]any{
		"folder_id":    "",
		"logical_path": "/GameSaves/ER/ER0000.sl2",
		"name":         "ER0000.sl2",
		"size":         3,
		"content_hash": sha256Hex([]byte("xyz")),
	}, tokB)
	if code != http.StatusOK {
		t.Fatalf("PUT 对象返回 %d，体 %s", code, raw)
	}
	obj, _ = body["object"].(map[string]any)
	if obj == nil {
		t.Fatalf("PUT 响应缺少 object: %s", raw)
	}
	if got, _ := obj["current_version_device_id"].(string); got == "" {
		t.Fatalf("PUT /objects/{id} 响应缺 current_version_device_id: %s", raw)
	}
}
