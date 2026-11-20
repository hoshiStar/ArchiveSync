package api_test

import (
	"net/http"
	"testing"
)

// 本文件对应任务 #13 第三件事的 HTTP 层验收：
// POST /api/v1/uploads（开会话）缺 logical_path / name 时必须立即返回
// 400 invalid_request——而不是先收完内容、到 complete 才失败。
//
// 校验本体在领域层（internal/metadata/upload_store.go 的 CreateUploadSession
// 开头两查），api 层 writeUploadError 把 ErrInvalidInput 映射成 400。
// 这两条测试用完整 HTTP 栈验证「客户端可见的行为」，与领域层测试互为补充：
// 领域层测试保证校验存在，这里保证错误穿过整条 HTTP 链后仍是契约承诺的形状。

// TestCreateUploadRejectsMissingLogicalPath 立即 400，且不建会话行。
func TestCreateUploadRejectsMissingLogicalPath(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads", map[string]any{
		// 故意不带 logical_path；name/hash/size/idempotency_key 都合法。
		"name":            "report.bin",
		"size":            1024,
		"content_hash":    sha256Hex([]byte("whatever")),
		"idempotency_key": "missing-logical-path",
	}, tok)
	if code != http.StatusBadRequest {
		t.Fatalf("缺 logical_path 创建会话返回 %d，期望 400，体 %s", code, raw)
	}
	if got, _ := body["error"].(string); got != "invalid_request" {
		t.Fatalf("error = %q，期望 invalid_request，体 %s", got, raw)
	}
	assertNoInternals(t, raw)

	// 反向断言：被拒请求不能留下会话行（否则客户端重试时幂等键撞上一个
	// 残缺会话，行为不可预期）。
	var count int
	if err := us.db.QueryRow(
		`SELECT COUNT(*) FROM upload_sessions WHERE idempotency_key = ?`,
		"missing-logical-path").Scan(&count); err != nil {
		t.Fatalf("查询会话数失败: %v", err)
	}
	if count != 0 {
		t.Fatalf("缺列请求不应留下会话行，实际 %d 行", count)
	}
}

// TestCreateUploadRejectsMissingName 同上，缺的是 name。
// 与缺 logical_path 分开写，避免「两个校验共用一个实现」时一条测试悄悄失效。
func TestCreateUploadRejectsMissingName(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads", map[string]any{
		"logical_path": "/Documents",
		// 故意不带 name。
		"size":            1024,
		"content_hash":    sha256Hex([]byte("whatever")),
		"idempotency_key": "missing-name",
	}, tok)
	if code != http.StatusBadRequest {
		t.Fatalf("缺 name 创建会话返回 %d，期望 400，体 %s", code, raw)
	}
	if got, _ := body["error"].(string); got != "invalid_request" {
		t.Fatalf("error = %q，期望 invalid_request，体 %s", got, raw)
	}
	assertNoInternals(t, raw)

	var count int
	if err := us.db.QueryRow(
		`SELECT COUNT(*) FROM upload_sessions WHERE idempotency_key = ?`,
		"missing-name").Scan(&count); err != nil {
		t.Fatalf("查询会话数失败: %v", err)
	}
	if count != 0 {
		t.Fatalf("缺列请求不应留下会话行，实际 %d 行", count)
	}
}

// TestCreateUploadRejectsBlankFields 纯空白等价于缺失（服务端 TrimSpace 后校验）。
// 客户端若用无默认值的文本框构造请求，最可能送出 "   " 而不是空串。
func TestCreateUploadRejectsBlankFields(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	for i, payload := range []map[string]any{
		{
			"logical_path":    "   ",
			"name":            "a.bin",
			"size":            1,
			"content_hash":    sha256Hex([]byte("x")),
			"idempotency_key": "blank-path",
		},
		{
			"logical_path":    "/Documents",
			"name":            "\t ",
			"size":            1,
			"content_hash":    sha256Hex([]byte("x")),
			"idempotency_key": "blank-name",
		},
	} {
		code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads", payload, tok)
		if code != http.StatusBadRequest {
			t.Fatalf("用例 %d 纯空白字段返回 %d，期望 400，体 %s", i, code, raw)
		}
		if got, _ := body["error"].(string); got != "invalid_request" {
			t.Fatalf("用例 %d error = %q，期望 invalid_request，体 %s", i, got, raw)
		}
	}
}
