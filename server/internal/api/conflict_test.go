package api_test

// 本文件从 HTTP 层验证任务 #12 的服务端冲突检测（compare-and-swap）：
// 客户端改动所依据的基线版本，必须在提交那一刻与服务端的当前版本一致，
// 否则本次改动不能覆盖上去，返回 409 而不是静默顶掉别人的改动。
//
// 关键断言方向是「冲突时什么都没发生」：objects / object_versions / changelog
// 三张表不得多一行，磁盘正式存储目录下也不得多一个文件。

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// conflictCountRows 查一张表在给定条件下的行数。
func conflictCountRows(t *testing.T, us *uploadTestServer, query string, args ...any) int {
	t.Helper()
	var n int
	if err := us.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("查询失败（%s）: %v", query, err)
	}
	return n
}

// conflictCountFiles 数正式存储目录下有多少个文件（不含目录本身）。
func conflictCountFiles(t *testing.T, us *uploadTestServer, objectID string) int {
	t.Helper()
	dir := filepath.Join(us.store.Root(), "objects", objectID)
	var count int
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		if info.IsDir() {
			return nil
		}
		count++
		return nil
	})
	if err != nil {
		t.Fatalf("遍历存储目录失败: %v", err)
	}
	return count
}

// conflictUpload 走完 create → 分块 → complete，返回对象 ID、版本 ID 与响应体。
func conflictUpload(t *testing.T, us *uploadTestServer, tok string, payload map[string]any, content []byte) (string, string, map[string]any) {
	t.Helper()

	id, created := us.createUpload(t, tok, payload)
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
	return objectID, versionID, body
}

// conflictPrepareObject 先建一个对象并拿到它的当前版本，作为后续基线。
func conflictPrepareObject(t *testing.T, us *uploadTestServer, tok, name string, content []byte) (string, string) {
	t.Helper()
	objectID, versionID, _ := conflictUpload(t, us, tok, map[string]any{
		"logical_path":    "/Docs",
		"name":            name,
		"size":            len(content),
		"content_hash":    sha256Hex(content),
		"idempotency_key": "prep-" + name,
	}, content)
	return objectID, versionID
}

// TestBaseVersionMatchCommitsSuccessfully 验证基线与当前版本一致时正常提交。
//
// 这是冲突检测的正面路径：如果基线是对的，改动必须能提交出去，
// 否则功能就是「一律拒绝」，比不做还糟。
func TestBaseVersionMatchCommitsSuccessfully(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	base := []byte("base-content")
	objectID, baseVersion := conflictPrepareObject(t, us, tok, "match.bin", base)

	// 基于当前版本提交新内容。
	content := []byte("new-content-on-top-of-base")
	id, _ := us.createUpload(t, tok, map[string]any{
		"object_id":       objectID,
		"logical_path":    "/Docs",
		"name":            "match.bin",
		"size":            len(content),
		"content_hash":    sha256Hex(content),
		"idempotency_key": "match-2",
		"base_version_id": baseVersion,
	})
	if code, _, raw := us.putChunk(t, id, 0, content, tok); code != http.StatusOK {
		t.Fatalf("分块返回 %d，体 %s", code, raw)
	}
	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("基线一致的提交返回 %d，期望 200，体 %s", code, raw)
	}
	obj, _ := body["object"].(map[string]any)
	ver, _ := body["version"].(map[string]any)
	newVersionID, _ := ver["id"].(string)
	if newVersionID == "" {
		t.Fatalf("提交响应缺少新版本 ID: %s", raw)
	}
	if obj["current_version_id"] != newVersionID {
		t.Fatalf("提交后 current_version_id = %v，期望等于新版本 %s", obj["current_version_id"], newVersionID)
	}
	if newVersionID == baseVersion {
		t.Fatalf("新版本 ID 不应与基线相同")
	}
}

// TestBaseVersionStaleRejectedWithoutSideEffects 验证基线过期时返回 409，
// 且对象表、版本表、变更日志三张表都不新增行、磁盘正式目录也不新增文件。
//
// 「什么都没发生」比「返回了 409」更重要：冲突的那份内容如果被写进库或写进
// 磁盘，用户的文件就被悄悄改掉了。
func TestBaseVersionStaleRejectedWithoutSideEffects(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	base := []byte("v1-content")
	objectID, baseVersion := conflictPrepareObject(t, us, tok, "stale.bin", base)

	// 另一个设备先提交了新版本：current 从 baseVersion 变成另一个版本。
	newer := []byte("v2-content-from-other-device")
	otherID, otherVersion, _ := conflictUpload(t, us, tok, map[string]any{
		"object_id":       objectID,
		"logical_path":    "/Docs",
		"name":            "stale.bin",
		"size":            len(newer),
		"content_hash":    sha256Hex(newer),
		"idempotency_key": "stale-other",
		"base_version_id": baseVersion,
	}, newer)
	if otherID != objectID {
		t.Fatalf("追加版本应落在同一对象上，实际 %s vs %s", otherID, objectID)
	}

	before := struct{ obj, ver, chg, files int }{
		obj:   conflictCountRows(t, us, `SELECT COUNT(*) FROM objects WHERE id = ?`, objectID),
		ver:   conflictCountRows(t, us, `SELECT COUNT(*) FROM object_versions WHERE object_id = ?`, objectID),
		chg:   conflictCountRows(t, us, `SELECT COUNT(*) FROM changelog WHERE entity_id = ?`, objectID),
		files: conflictCountFiles(t, us, objectID),
	}

	// 现在基于过期的 baseVersion 提交：应被拒。
	conflict := []byte("v3-content-with-stale-baseline")
	id, _ := us.createUpload(t, tok, map[string]any{
		"object_id":       objectID,
		"logical_path":    "/Docs",
		"name":            "stale.bin",
		"size":            len(conflict),
		"content_hash":    sha256Hex(conflict),
		"idempotency_key": "stale-conflict",
		"base_version_id": baseVersion,
	})
	if code, _, raw := us.putChunk(t, id, 0, conflict, tok); code != http.StatusOK {
		t.Fatalf("分块返回 %d，体 %s", code, raw)
	}

	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok)
	if code != http.StatusConflict {
		t.Fatalf("过期基线提交返回 %d，期望 409，体 %s", code, raw)
	}
	if body["error"] != "base_version_conflict" {
		t.Fatalf("错误码 = %v，期望 base_version_conflict，体 %s", body["error"], raw)
	}
	assertNoInternals(t, raw)

	after := struct{ obj, ver, chg, files int }{
		obj:   conflictCountRows(t, us, `SELECT COUNT(*) FROM objects WHERE id = ?`, objectID),
		ver:   conflictCountRows(t, us, `SELECT COUNT(*) FROM object_versions WHERE object_id = ?`, objectID),
		chg:   conflictCountRows(t, us, `SELECT COUNT(*) FROM changelog WHERE entity_id = ?`, objectID),
		files: conflictCountFiles(t, us, objectID),
	}
	if after.obj != before.obj {
		t.Fatalf("冲突后 objects 行数 = %d，期望仍为 %d", after.obj, before.obj)
	}
	if after.ver != before.ver {
		t.Fatalf("冲突后 object_versions 行数 = %d，期望仍为 %d（冲突内容不得落库）", after.ver, before.ver)
	}
	if after.chg != before.chg {
		t.Fatalf("冲突后 changelog 行数 = %d，期望仍为 %d（冲突内容不得写变更日志）", after.chg, before.chg)
	}
	if after.files != before.files {
		t.Fatalf("冲突后磁盘文件数 = %d，期望仍为 %d（冲突内容不得留在正式存储下）", after.files, before.files)
	}

	// 当前版本必须还是别人提交的那一版，不能被冲突的内容顶掉。
	var current string
	if err := us.db.QueryRow(`SELECT current_version_id FROM objects WHERE id = ?`, objectID).Scan(&current); err != nil {
		t.Fatalf("读当前版本失败: %v", err)
	}
	if current != otherVersion {
		t.Fatalf("当前版本 = %s，期望 %s（冲突提交不得改写当前版本）", current, otherVersion)
	}
}

// TestBaseVersionEmptyKeepsLegacyBehavior 验证不带基线时保持里程碑 7 的旧行为。
//
// 老客户端不会传 base_version_id，它的行为必须和以前完全一样：直接提交成功。
func TestBaseVersionEmptyKeepsLegacyBehavior(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	base := []byte("legacy-v1")
	objectID, _ := conflictPrepareObject(t, us, tok, "legacy.bin", base)

	// 不带 base_version_id，且对象当前版本已经不是客户端看到的那版，
	// 旧行为下依然允许提交。
	content := []byte("legacy-v2-without-baseline")
	id, _ := us.createUpload(t, tok, map[string]any{
		"object_id":       objectID,
		"logical_path":    "/Docs",
		"name":            "legacy.bin",
		"size":            len(content),
		"content_hash":    sha256Hex(content),
		"idempotency_key": "legacy-2",
	})
	if code, _, raw := us.putChunk(t, id, 0, content, tok); code != http.StatusOK {
		t.Fatalf("分块返回 %d，体 %s", code, raw)
	}
	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("不带基线的提交返回 %d，期望 200（保持旧行为），体 %s", code, raw)
	}
	obj, _ := body["object"].(map[string]any)
	if obj["id"] != objectID {
		t.Fatalf("对象 ID = %v，期望 %s", obj["id"], objectID)
	}
}

// TestBaseVersionUnknownRejected 验证基线指向不存在的版本时返回 400。
//
// 这不是冲突，是客户端把版本 ID 写错了：该重传而不是重试。
func TestBaseVersionUnknownRejected(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	base := []byte("unknown-base")
	objectID, _ := conflictPrepareObject(t, us, tok, "unknown.bin", base)

	content := []byte("content-with-unknown-base")
	id, _ := us.createUpload(t, tok, map[string]any{
		"object_id":       objectID,
		"logical_path":    "/Docs",
		"name":            "unknown.bin",
		"size":            len(content),
		"content_hash":    sha256Hex(content),
		"idempotency_key": "unknown-1",
		"base_version_id": "ver_this_version_does_not_exist",
	})
	if code, _, raw := us.putChunk(t, id, 0, content, tok); code != http.StatusOK {
		t.Fatalf("分块返回 %d，体 %s", code, raw)
	}

	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok)
	if code != http.StatusBadRequest {
		t.Fatalf("未知基线提交返回 %d，期望 400，体 %s", code, raw)
	}
	if body["error"] != "invalid_base_version" {
		t.Fatalf("错误码 = %v，期望 invalid_base_version，体 %s", body["error"], raw)
	}
	assertNoInternals(t, raw)

	if n := conflictCountRows(t, us, `SELECT COUNT(*) FROM object_versions WHERE object_id = ?`, objectID); n != 1 {
		t.Fatalf("未知基线后版本行数 = %d，期望仍为 1", n)
	}
}

// TestBaseVersionOfOtherObjectRejected 验证基线指向别的对象的版本时返回 400。
func TestBaseVersionOfOtherObjectRejected(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	base := []byte("mine")
	objectID, _ := conflictPrepareObject(t, us, tok, "mine.bin", base)

	// 另一个对象的版本 ID。
	_, otherVersion := conflictPrepareObject(t, us, tok, "other.bin", []byte("theirs"))

	content := []byte("cross-object-base")
	id, _ := us.createUpload(t, tok, map[string]any{
		"object_id":       objectID,
		"logical_path":    "/Docs",
		"name":            "mine.bin",
		"size":            len(content),
		"content_hash":    sha256Hex(content),
		"idempotency_key": "cross-1",
		"base_version_id": otherVersion,
	})
	if code, _, raw := us.putChunk(t, id, 0, content, tok); code != http.StatusOK {
		t.Fatalf("分块返回 %d，体 %s", code, raw)
	}

	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok)
	if code != http.StatusBadRequest {
		t.Fatalf("跨对象基线提交返回 %d，期望 400，体 %s", code, raw)
	}
	if body["error"] != "invalid_base_version" {
		t.Fatalf("错误码 = %v，期望 invalid_base_version，体 %s", body["error"], raw)
	}
	assertNoInternals(t, raw)
}

// TestBaseVersionCompleteIsIdempotent 验证同一会话重复提交仍返回同一版本。
//
// 客户端超时重试是常态：重复 complete 不能追加第二个版本，也不能因为
// 基线已经过期（自己提交成功后基线就旧了）而报冲突。
func TestBaseVersionCompleteIsIdempotent(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	base := []byte("idem-base")
	objectID, baseVersion := conflictPrepareObject(t, us, tok, "idem.bin", base)

	content := []byte("idem-content")
	id, _ := us.createUpload(t, tok, map[string]any{
		"object_id":       objectID,
		"logical_path":    "/Docs",
		"name":            "idem.bin",
		"size":            len(content),
		"content_hash":    sha256Hex(content),
		"idempotency_key": "idem-base-1",
		"base_version_id": baseVersion,
	})
	if code, _, raw := us.putChunk(t, id, 0, content, tok); code != http.StatusOK {
		t.Fatalf("分块返回 %d，体 %s", code, raw)
	}

	code, first, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("首次提交返回 %d，体 %s", code, raw)
	}
	code, second, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("重复提交返回 %d，期望 200（幂等），体 %s", code, raw)
	}
	fv, _ := first["version"].(map[string]any)
	sv, _ := second["version"].(map[string]any)
	if fv["id"] != sv["id"] {
		t.Fatalf("重复提交返回了不同版本: %v vs %v", fv["id"], sv["id"])
	}
	if n := conflictCountRows(t, us, `SELECT COUNT(*) FROM object_versions WHERE object_id = ?`, objectID); n != 2 {
		t.Fatalf("版本行数 = %d，期望 2（基线版本 + 新版本），重复提交不应追加", n)
	}
}

// TestConcurrentCompleteOnSameBaseYieldsOneConflict 验证两个设备同时基于
// 同一基线提交时：一个成功，另一个稳定拿到 409，而不是 500。
//
// 500 代表服务端内部错误（多半是数据库锁冲突），对客户端毫无意义；
// 409 base_version_conflict 才是这个场景真正的答案。
// 这个断言针对的就是「偶发 500」这个必须修的问题，所以要真的并发发请求。
func TestConcurrentCompleteOnSameBaseYieldsOneConflict(t *testing.T) {
	us := newUploadTestServer(t)
	tokA := us.token(t)
	tokB := us.token(t)

	base := []byte("concurrent-base")
	objectID, baseVersion := conflictPrepareObject(t, us, tokA, "concurrent.bin", base)

	// 两个会话都基于同一个基线，内容不同。
	uploadIDs := make([]string, 0, 2)
	for i, content := range [][]byte{[]byte("device-A-content"), []byte("device-B-content")} {
		tok := tokA
		if i == 1 {
			tok = tokB
		}
		id, _ := us.createUpload(t, tok, map[string]any{
			"object_id":       objectID,
			"logical_path":    "/Docs",
			"name":            "concurrent.bin",
			"size":            len(content),
			"content_hash":    sha256Hex(content),
			"idempotency_key": "concurrent-" + string(rune('A'+i)),
			"base_version_id": baseVersion,
		})
		if code, _, raw := us.putChunk(t, id, 0, content, tok); code != http.StatusOK {
			t.Fatalf("分块返回 %d，体 %s", code, raw)
		}
		uploadIDs = append(uploadIDs, id)
	}

	type result struct {
		code int
		body map[string]any
		raw  string
		err  error
	}
	results := make(chan result, len(uploadIDs))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for _, id := range uploadIDs {
		wg.Add(1)
		go func(uploadID string) {
			defer wg.Done()
			<-start // 让两个请求尽量同时发出
			req, err := http.NewRequest(http.MethodPost, us.srv.URL+"/api/v1/uploads/"+uploadID+"/complete", nil)
			if err != nil {
				results <- result{err: err}
				return
			}
			req.Header.Set("Authorization", "Bearer "+tokA)
			resp, err := us.srv.Client().Do(req)
			if err != nil {
				results <- result{err: err}
				return
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			var parsed map[string]any
			_ = json.Unmarshal(raw, &parsed)
			results <- result{code: resp.StatusCode, body: parsed, raw: string(raw)}
		}(id)
	}
	close(start)
	wg.Wait()
	close(results)

	okCount, conflictCount, otherCount := 0, 0, 0
	for r := range results {
		if r.err != nil {
			t.Fatalf("并发提交请求失败: %v", r.err)
		}
		switch r.code {
		case http.StatusOK:
			okCount++
		case http.StatusConflict:
			errCode, _ := r.body["error"].(string)
			// 必须是基线冲突：两个请求是各自的会话，抢的不是同一个会话，
			// 所以输的那一方应该拿到 base_version_conflict。
			// 若是 upload_closed 说明比对被会话抢占逻辑抢先了，语义不对。
			if errCode != "base_version_conflict" {
				t.Fatalf("并发冲突的错误码 = %q，期望 base_version_conflict，体 %s", errCode, r.raw)
			}
			conflictCount++
		default:
			otherCount++
			t.Fatalf("并发提交返回 %d，期望 200 或 409，不能是 500 这类内部错误，体 %s", r.code, r.raw)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("并发提交结果 = 成功 %d 个、冲突 %d 个，期望各 1 个", okCount, conflictCount)
	}

	// 只有一份内容落库。
	if n := conflictCountRows(t, us, `SELECT COUNT(*) FROM object_versions WHERE object_id = ?`, objectID); n != 2 {
		t.Fatalf("版本行数 = %d，期望 2（基线版本 + 胜出者一份）", n)
	}
	// 磁盘上也只能有胜出者那一份：输的那份虽已挪到正式存储键，
	// 但没有版本行，必须被删掉，不能留下孤儿文件。
	if n := conflictCountFiles(t, us, objectID); n != 2 {
		t.Fatalf("磁盘文件数 = %d，期望 2（基线版本 + 胜出者一份），冲突方的不该留下", n)
	}
}

// TestGetObjectReturnsCurrentVersion 验证 GET /api/v1/objects/{id} 返回
// current_version_id——客户端下一次上传要带的基线就是它。
func TestGetObjectReturnsCurrentVersion(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	content := []byte("get-object-content")
	objectID, versionID := conflictPrepareObject(t, us, tok, "get.bin", content)

	code, body, raw := us.doJSON(t, http.MethodGet, "/api/v1/objects/"+objectID, nil, tok)
	if code != http.StatusOK {
		t.Fatalf("读对象返回 %d，期望 200，体 %s", code, raw)
	}
	obj, _ := body["object"].(map[string]any)
	if obj == nil {
		t.Fatalf("响应缺少 object 字段: %s", raw)
	}
	if obj["id"] != objectID {
		t.Fatalf("对象 ID = %v，期望 %s", obj["id"], objectID)
	}
	if obj["current_version_id"] != versionID {
		t.Fatalf("current_version_id = %v，期望 %s", obj["current_version_id"], versionID)
	}

	// 不存在的对象返回 404。
	code, body, raw = us.doJSON(t, http.MethodGet, "/api/v1/objects/obj_not_exist", nil, tok)
	if code != http.StatusNotFound {
		t.Fatalf("读不存在的对象返回 %d，期望 404，体 %s", code, raw)
	}
	if body["error"] != "not_found" {
		t.Fatalf("错误码 = %v，期望 not_found，体 %s", body["error"], raw)
	}
	assertNoInternals(t, raw)
}

// TestGetObjectRequiresToken 验证新端点也受认证保护。
func TestGetObjectRequiresToken(t *testing.T) {
	us := newUploadTestServer(t)

	req, err := http.NewRequest(http.MethodGet, us.srv.URL+"/api/v1/objects/obj_x", nil)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	resp, err := us.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("发请求失败: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("无令牌读对象返回 %d，期望 401，体 %s", resp.StatusCode, raw)
	}
	assertNoInternals(t, string(raw))
}

// TestUploadSessionKeepsBaseVersion 验证会话里确实记住了基线版本。
//
// 这是「客户端传的基线有没有被服务端收到」的断言：字段如果没存下来，
// 提交时的比对就永远拿不到基线，冲突检测形同虚设。
func TestUploadSessionKeepsBaseVersion(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	base := []byte("keep-base")
	objectID, baseVersion := conflictPrepareObject(t, us, tok, "keep.bin", base)

	content := []byte("keep-content")
	id, _ := us.createUpload(t, tok, map[string]any{
		"object_id":       objectID,
		"logical_path":    "/Docs",
		"name":            "keep.bin",
		"size":            len(content),
		"content_hash":    sha256Hex(content),
		"idempotency_key": "keep-1",
		"base_version_id": baseVersion,
	})

	var stored string
	if err := us.db.QueryRow(`SELECT base_version_id FROM upload_sessions WHERE id = ?`, id).Scan(&stored); err != nil {
		t.Fatalf("读会话基线失败: %v", err)
	}
	if stored != baseVersion {
		t.Fatalf("会话里存的基线 = %q，期望 %q", stored, baseVersion)
	}
}

// TestUploadCreateRejectsUnknownJSONField 验证开会话时未知字段仍被拒。
//
// 加了新字段后，decodeJSON 的严格模式不能被放松：拼错的字段名必须报错，
// 否则客户端会以为基线传上去了，其实没传。
func TestUploadCreateRejectsUnknownJSONField(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads", map[string]any{
		"logical_path":    "/Docs",
		"name":            "typo.bin",
		"size":            10,
		"content_hash":    strings.Repeat("ab", 32),
		"idempotency_key": "typo-1",
		"base_version":    "ver_x", // 少写了 _id
	}, tok)
	if code != http.StatusBadRequest {
		t.Fatalf("未知字段返回 %d，期望 400，体 %s", code, raw)
	}
	if body["error"] != "invalid_request" {
		t.Fatalf("错误码 = %v，期望 invalid_request，体 %s", body["error"], raw)
	}
	assertNoInternals(t, raw)
}
