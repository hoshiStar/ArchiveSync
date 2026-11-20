package api_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"archivesync/server/internal/api"
	"archivesync/server/internal/auth"
	"archivesync/server/internal/device"
	"archivesync/server/internal/metadata"
	"archivesync/server/internal/storage"
)

// contains 是 strings.Contains 的短别名，避免测试里满屏 strings.Contains。
func contains(s, sub string) bool { return strings.Contains(s, sub) }

// jsonUnmarshal 是 json.Unmarshal 的短别名。
func jsonUnmarshal(data []byte, v any) error { return json.Unmarshal(data, v) }

// otherUserID 是越权用例里「别人」的用户 ID。
const otherUserID = "usr_other"

// newDownloadTestServer 建一个装配了下载服务的测试服务端。
//
// 复用 uploads_test.go 里的 uploadTestServer 类型与全部辅助方法，
// 只是把 NewWithUploads 换成 NewWithDownloads——这样下载用例可以
// 先用上传端点真实写入内容，再从下载端点读回来，形成闭环而不是各自造数据。
func newDownloadTestServer(t *testing.T) *uploadTestServer {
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
	// 造第二个用户，供越权用例使用：上传端点永远写当前用户，
	// 造不出「别人的对象」，所以越权用例需要独立用户。
	if err := db.EnsureUser(t.Context(), otherUserID, "另一个人"); err != nil {
		t.Fatalf("初始化第二个用户失败: %v", err)
	}

	store, err := storage.NewLocal(dataDir)
	if err != nil {
		t.Fatalf("初始化存储失败: %v", err)
	}

	authSvc := auth.NewService(db, metadata.DefaultUserID, auth.Options{})
	devSvc := device.NewService(db)
	upSvc := api.NewUploadService(db, store)
	downSvc := api.NewDownloadService(db, store)

	handler := api.NewWithDownloads(db, dataDir, "test", authSvc, devSvc, db, upSvc, downSvc).Handler()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	return &uploadTestServer{handler: handler, db: db, store: store, srv: srv, dataDir: dataDir}
}

// seedObject 通过真实上传链路写入一个对象，返回 objectID 与 versionID。
//
// 刻意走 HTTP 上传端点而不是直接写库：下载侧要读的 storage_key 与
// content_hash 必须来自上传侧的真实产出，否则测的是「我伪造的数据能读回来」，
// 而不是「上传的东西能原样取回」。
func (us *uploadTestServer) seedObject(t *testing.T, tok, name string, content []byte, idemKey string) (string, string, string) {
	t.Helper()

	hash := sha256Hex(content)
	id, created := us.createUpload(t, tok, map[string]any{
		"folder_id":       "",
		"logical_path":    "/Documents",
		"name":            name,
		"size":            len(content),
		"content_hash":    hash,
		"idempotency_key": idemKey,
	})
	objectID, _ := created["object_id"].(string)

	code, _, raw := us.putChunk(t, id, 0, content, tok)
	if code != http.StatusOK {
		t.Fatalf("上传分块返回 %d，期望 200，体 %s", code, raw)
	}
	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("提交上传返回 %d，期望 200，体 %s", code, raw)
	}
	ver, _ := body["version"].(map[string]any)
	versionID, _ := ver["id"].(string)
	if objectID == "" || versionID == "" {
		t.Fatalf("种子对象缺少 ID: object=%q version=%q", objectID, versionID)
	}
	return objectID, versionID, hash
}

// getContent 发下载请求，返回状态码、响应头与响应体字节。
func (us *uploadTestServer) getContent(t *testing.T, objectID, bearer, method string) (int, http.Header, []byte) {
	t.Helper()

	req, err := http.NewRequest(method, us.srv.URL+"/api/v1/objects/"+objectID+"/content", nil)
	if err != nil {
		t.Fatalf("构造下载请求失败: %v", err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := us.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("发送下载请求失败: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读下载响应失败: %v", err)
	}
	return resp.StatusCode, resp.Header, raw
}

// TestDownloadRequiresToken 未带令牌一律 401，且不泄漏内部信息。
func TestDownloadRequiresToken(t *testing.T) {
	us := newDownloadTestServer(t)

	code, _, raw := us.getContent(t, "obj_whatever", "", http.MethodGet)
	if code != http.StatusUnauthorized {
		t.Fatalf("状态码 = %d，期望 401，体 %s", code, raw)
	}
	assertNoInternals(t, string(raw))
}

// TestDownloadContentMatchesUpload 是下载侧最重要的一条：
// 上传什么、下载回来必须逐字节一致，且长度与哈希头都对得上。
//
// 断言刻意覆盖三个独立来源：响应体字节、Content-Length 头、X-Content-SHA256 头。
// 只对其中一个会漏掉「头对但体错」这类问题——客户端按 Content-Length 分配缓冲，
// 数字不对会截断或挂住，而哈希头不对则会让客户端误报文件损坏。
func TestDownloadContentMatchesUpload(t *testing.T) {
	us := newDownloadTestServer(t)
	tok := us.token(t)

	content := bytes.Repeat([]byte("download-me-"), 1234) // 14808 B
	objectID, _, wantHash := us.seedObject(t, tok, "报告 v1.bin", content, "dl-1")

	code, header, got := us.getContent(t, objectID, tok, http.MethodGet)
	if code != http.StatusOK {
		t.Fatalf("下载返回 %d，期望 200，体 %s", code, got)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("下载内容长度 %d 与上传内容长度 %d 不一致", len(got), len(content))
	}
	if sha256Hex(got) != wantHash {
		t.Fatalf("下载内容 SHA-256 = %s，期望 %s", sha256Hex(got), wantHash)
	}

	// Content-Length 必须等于真实字节数。
	if header.Get("Content-Length") != itoa64(int64(len(content))) {
		t.Fatalf("Content-Length = %q，期望 %d", header.Get("Content-Length"), len(content))
	}
	// X-Content-SHA256 必须来自上传时算出的值。
	if gotHash := header.Get("X-Content-SHA256"); gotHash != wantHash {
		t.Fatalf("X-Content-SHA256 = %q，期望 %s", gotHash, wantHash)
	}
	// Content-Type 固定为二进制流（客户端按字节处理，不猜类型）。
	if ct := header.Get("Content-Type"); ct != "application/octet-stream" {
		t.Fatalf("Content-Type = %q，期望 application/octet-stream", ct)
	}
	// 内容不可缓存：同一 URL 在不同版本下内容不同，缓存会返回旧字节。
	if cc := header.Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q，期望 no-store", cc)
	}
	// 文件名走 RFC 5987，中文名必须被百分号编码而不是原样塞进头里。
	if cd := header.Get("Content-Disposition"); cd == "" || !contains(cd, "filename*=UTF-8''") {
		t.Fatalf("Content-Disposition = %q，期望含 filename*=UTF-8''", cd)
	}
}

// TestDownloadHeadReturnsHeadersOnly 验证 HEAD 只回头不返体。
//
// iOS 侧常先用 HEAD 拿大小与哈希再决定要不要下整份，
// 若 HEAD 也吐字节，等于把文件读了一遍扔掉，浪费带宽与服务端 IO。
func TestDownloadHeadReturnsHeadersOnly(t *testing.T) {
	us := newDownloadTestServer(t)
	tok := us.token(t)

	content := bytes.Repeat([]byte("head-only-"), 500)
	objectID, _, wantHash := us.seedObject(t, tok, "head.bin", content, "dl-head")

	code, header, body := us.getContent(t, objectID, tok, http.MethodHead)
	if code != http.StatusOK {
		t.Fatalf("HEAD 返回 %d，期望 200，体 %s", code, body)
	}
	if len(body) != 0 {
		t.Fatalf("HEAD 不应返回响应体，实际 %d 字节", len(body))
	}
	if header.Get("Content-Length") != itoa64(int64(len(content))) {
		t.Fatalf("HEAD 的 Content-Length = %q，期望 %d", header.Get("Content-Length"), len(content))
	}
	if header.Get("X-Content-SHA256") != wantHash {
		t.Fatalf("HEAD 的 X-Content-SHA256 = %q，期望 %s", header.Get("X-Content-SHA256"), wantHash)
	}
}

// TestDownloadUnknownObjectReturns404 不存在的对象返回 404 + JSON。
func TestDownloadUnknownObjectReturns404(t *testing.T) {
	us := newDownloadTestServer(t)
	tok := us.token(t)

	code, header, raw := us.getContent(t, "obj_does_not_exist", tok, http.MethodGet)
	if code != http.StatusNotFound {
		t.Fatalf("状态码 = %d，期望 404，体 %s", code, raw)
	}
	if ct := header.Get("Content-Type"); !contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q，期望 JSON", ct)
	}
	var parsed map[string]any
	if err := jsonUnmarshal(raw, &parsed); err != nil {
		t.Fatalf("错误体不是合法 JSON: %v，体 %s", err, raw)
	}
	if parsed["error"] != "not_found" {
		t.Fatalf("error = %v，期望 not_found", parsed["error"])
	}
	assertNoInternals(t, string(raw))
}

// TestDownloadTombstonedRejected 墓碑对象必须拒绝下载，且语义可区分。
//
// 用 410 Gone 而不是 404：资源确实存在过、30 天内可恢复，
// 客户端据此可以提示「去回收站恢复」，而 404 会让客户端以为文件从未存在。
func TestDownloadTombstonedRejected(t *testing.T) {
	us := newDownloadTestServer(t)
	tok := us.token(t)

	content := bytes.Repeat([]byte("to-be-deleted-"), 200)
	objectID, _, _ := us.seedObject(t, tok, "soon-deleted.bin", content, "dl-tomb")

	// 先确认删除前能下载。
	code, _, raw := us.getContent(t, objectID, tok, http.MethodGet)
	if code != http.StatusOK {
		t.Fatalf("删除前下载返回 %d，期望 200，体 %s", code, raw)
	}

	// 置墓碑。
	dcode, _, draw := us.doJSON(t, http.MethodDelete, "/api/v1/objects/"+objectID, nil, tok)
	if dcode != http.StatusOK {
		t.Fatalf("删除对象返回 %d，期望 200，体 %s", dcode, draw)
	}

	code, header, raw := us.getContent(t, objectID, tok, http.MethodGet)
	if code != http.StatusGone {
		t.Fatalf("墓碑对象下载返回 %d，期望 410，体 %s", code, raw)
	}
	if ct := header.Get("Content-Type"); !contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q，期望 JSON", ct)
	}
	var parsed map[string]any
	if err := jsonUnmarshal(raw, &parsed); err != nil {
		t.Fatalf("错误体不是合法 JSON: %v，体 %s", err, raw)
	}
	if parsed["error"] != "object_tombstoned" {
		t.Fatalf("error = %v，期望 object_tombstoned", parsed["error"])
	}
	assertNoInternals(t, string(raw))
	if contains(string(raw), "tombstoned_at") {
		t.Fatalf("错误体不该暴露内部字段名: %s", raw)
	}
}

// TestDownloadMissingFileIs500WithoutPath 元数据在、磁盘文件没了 → 500 且不泄漏路径。
//
// 这是服务端故障（手工删文件、盘坏、恢复备份不完整），不能伪装成 404：
// 伪装成 404 会让备份恢复的缺口永远没人发现。同时文案里绝不能出现磁盘路径，
// 否则攻击者能据此推断目录结构。
func TestDownloadMissingFileIs500WithoutPath(t *testing.T) {
	us := newDownloadTestServer(t)
	tok := us.token(t)

	content := bytes.Repeat([]byte("vanish-"), 300)
	objectID, versionID, _ := us.seedObject(t, tok, "gone.bin", content, "dl-missing")

	// 直接删磁盘文件，模拟「元数据还在、字节没了」。
	diskPath := filepath.Join(us.dataDir, "objects", objectID, versionID)
	if err := os.Remove(diskPath); err != nil {
		t.Fatalf("删除磁盘文件失败: %v（路径 %s）", err, diskPath)
	}

	code, header, raw := us.getContent(t, objectID, tok, http.MethodGet)
	if code != http.StatusInternalServerError {
		t.Fatalf("状态码 = %d，期望 500，体 %s", code, raw)
	}
	if ct := header.Get("Content-Type"); !contains(ct, "application/json") {
		t.Fatalf("Content-Type = %q，期望 JSON", ct)
	}
	var parsed map[string]any
	if err := jsonUnmarshal(raw, &parsed); err != nil {
		t.Fatalf("错误体不是合法 JSON: %v，体 %s", err, raw)
	}
	if parsed["error"] != "content_missing" {
		t.Fatalf("error = %v，期望 content_missing", parsed["error"])
	}
	// 关键反向断言：响应里不能出现磁盘路径的任何片段。
	for _, leak := range []string{us.dataDir, "objects", versionID, objectID, ".bin", "storage"} {
		if contains(string(raw), leak) {
			t.Fatalf("错误体泄漏了内部信息 %q: %s", leak, raw)
		}
	}
	// 还要保证「500 且说到做到」——不能既报错又给了一半内容。
	if len(raw) > 512 {
		t.Fatalf("500 响应体过大（%d 字节），可能混入了内容", len(raw))
	}
}

// TestDownloadOtherUsersObjectReturns404 越权访问返回 404，不区分是否存在。
//
// 若越权返回 403，攻击者就能拿 ID 探测「别人有哪些对象」。
// MVP 虽是单用户，但这条防御性校验必须成立——将来多用户时它就是靠得住的边界。
func TestDownloadOtherUsersObjectReturns404(t *testing.T) {
	us := newDownloadTestServer(t)
	tok := us.token(t)

	// 直接造一条属于 usr_other 的对象与版本（上传端点永远写当前用户，造不出别人的）。
	content := []byte("someone-elses-secret")
	hash := sha256Hex(content)
	const otherObjectID = "obj_other_user"
	const otherVersionID = "ver_other_user"

	if _, err := us.db.ExecContext(t.Context(),
		`INSERT INTO objects (id, user_id, folder_id, logical_path, name, current_version_id, size, content_hash, created_at, updated_at)
		 VALUES (?, 'usr_other', NULL, '/Secret', 'secret.bin', ?, ?, ?, 1, 1)`,
		otherObjectID, otherVersionID, len(content), hash,
	); err != nil {
		t.Fatalf("造他人对象失败: %v", err)
	}
	// 磁盘上真的放一份内容，确保 404 是因为越权而不是因为文件缺失。
	if err := os.MkdirAll(filepath.Join(us.dataDir, "objects", otherObjectID), 0o755); err != nil {
		t.Fatalf("建目录失败: %v", err)
	}
	if err := os.WriteFile(filepath.Join(us.dataDir, "objects", otherObjectID, otherVersionID), content, 0o644); err != nil {
		t.Fatalf("写他人内容失败: %v", err)
	}
	if _, err := us.db.ExecContext(t.Context(),
		`INSERT INTO object_versions (id, object_id, storage_key, content_hash, size, created_at)
		 VALUES (?, ?, ?, ?, ?, 1)`,
		otherVersionID, otherObjectID, "objects/"+otherObjectID+"/"+otherVersionID, hash, len(content),
	); err != nil {
		t.Fatalf("造他人版本失败: %v", err)
	}

	code, _, raw := us.getContent(t, otherObjectID, tok, http.MethodGet)
	if code != http.StatusNotFound {
		t.Fatalf("越权访问返回 %d，期望 404（不区分是否存在），体 %s", code, raw)
	}
	if contains(string(raw), "secret") {
		t.Fatalf("错误体泄漏了对象内容或文件名: %s", raw)
	}
	assertNoInternals(t, string(raw))
}

// TestDownloadMethodNotAllowed 非 GET/HEAD 返回 405 并带 Allow 头。
func TestDownloadMethodNotAllowed(t *testing.T) {
	us := newDownloadTestServer(t)
	tok := us.token(t)

	content := []byte("methods")
	objectID, _, _ := us.seedObject(t, tok, "m.bin", content, "dl-method")

	code, header, raw := us.getContent(t, objectID, tok, http.MethodPost)
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("POST 返回 %d，期望 405，体 %s", code, raw)
	}
	allow := header.Get("Allow")
	if !contains(allow, "GET") || !contains(allow, "HEAD") {
		t.Fatalf("Allow = %q，期望含 GET 与 HEAD", allow)
	}
	assertNoInternals(t, string(raw))
}

// TestDownloadAfterNewVersionServesCurrent 下载永远返回当前版本的内容。
//
// 对象被更新后，旧版本仍留在 object_versions 里（可回滚），
// 但 GET content 必须给最新那份——否则用户改了文件却下到旧内容，比报错更难查。
func TestDownloadAfterNewVersionServesCurrent(t *testing.T) {
	us := newDownloadTestServer(t)
	tok := us.token(t)

	first := bytes.Repeat([]byte("old-content-"), 100)
	objectID, firstVersion, _ := us.seedObject(t, tok, "evolving.bin", first, "dl-v1")

	// 用同一 object_id 再传一次新内容 → 同一对象追加新版本。
	// 必须显式带 object_id：不带的话服务端会生成一个新对象
	// （upload_store.go:173-175 的语义），那就测不到「当前版本」这条了。
	second := bytes.Repeat([]byte("new-content-"), 200)
	secondHash := sha256Hex(second)
	id, _ := us.createUpload(t, tok, map[string]any{
		"object_id":       objectID,
		"folder_id":       "",
		"logical_path":    "/Documents",
		"name":            "evolving.bin",
		"size":            len(second),
		"content_hash":    secondHash,
		"idempotency_key": "dl-v2",
	})
	if code, _, raw := us.putChunk(t, id, 0, second, tok); code != http.StatusOK {
		t.Fatalf("上传新版分块返回 %d，体 %s", code, raw)
	}
	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("提交新版返回 %d，体 %s", code, raw)
	}
	ver, _ := body["version"].(map[string]any)
	newVersion, _ := ver["id"].(string)
	if newVersion == "" || newVersion == firstVersion {
		t.Fatalf("新版版本 ID = %q，期望与旧版 %q 不同", newVersion, firstVersion)
	}

	code, header, got := us.getContent(t, objectID, tok, http.MethodGet)
	if code != http.StatusOK {
		t.Fatalf("下载返回 %d，期望 200，体 %s", code, got)
	}
	if !bytes.Equal(got, second) {
		t.Fatalf("下载到的不是当前版本内容：长度 %d，期望 %d", len(got), len(second))
	}
	if sha256Hex(got) != secondHash {
		t.Fatalf("下载内容哈希与当前版本不一致")
	}
	if header.Get("X-Content-SHA256") != secondHash {
		t.Fatalf("X-Content-SHA256 = %q，期望 %s", header.Get("X-Content-SHA256"), secondHash)
	}
	if header.Get("Content-Length") != itoa64(int64(len(second))) {
		t.Fatalf("Content-Length = %q，期望 %d", header.Get("Content-Length"), len(second))
	}
}
