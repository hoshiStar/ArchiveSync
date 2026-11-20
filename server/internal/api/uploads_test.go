package api_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"archivesync/server/internal/api"
	"archivesync/server/internal/auth"
	"archivesync/server/internal/device"
	"archivesync/server/internal/metadata"
	"archivesync/server/internal/storage"
)

// uploadTestServer 是装配完整的测试服务端（真实 SQLite + 真实存储 + 真实服务）。
//
// 刻意不用替身：本卡的核心风险在「临时文件与正式存储键的先后顺序」「事务里
// 各表的写入顺序」这类只有真跑才会暴露的地方，用替身测不出来。
type uploadTestServer struct {
	handler http.Handler
	db      *metadata.DB
	store   *storage.LocalStore
	srv     *httptest.Server
	dataDir string
}

// newUploadTestServer 建测试服务端。
func newUploadTestServer(t *testing.T) *uploadTestServer {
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

	store, err := storage.NewLocal(dataDir)
	if err != nil {
		t.Fatalf("初始化存储失败: %v", err)
	}

	authSvc := auth.NewService(db, metadata.DefaultUserID, auth.Options{})
	devSvc := device.NewService(db)
	upSvc := api.NewUploadService(db, store)

	handler := api.NewWithUploads(db, dataDir, "test", authSvc, devSvc, db, upSvc).Handler()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	return &uploadTestServer{handler: handler, db: db, store: store, srv: srv, dataDir: dataDir}
}

// token 走一遍配对流程拿会话令牌。
func (us *uploadTestServer) token(t *testing.T) string {
	t.Helper()

	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/pairing/request", nil, "")
	if code != http.StatusOK {
		t.Fatalf("配对请求返回 %d，期望 200，体 %s", code, raw)
	}
	codeStr, _ := body["code"].(string)
	if codeStr == "" {
		t.Fatalf("配对响应没有 code 字段: %s", raw)
	}

	code, body, raw = us.doJSON(t, http.MethodPost, "/api/v1/pairing/verify", map[string]any{
		"code":        codeStr,
		"device_name": "iPhone SE",
		"platform":    "iOS 15.8.2",
	}, "")
	if code != http.StatusOK {
		t.Fatalf("配对校验返回 %d，期望 200，体 %s", code, raw)
	}
	tok, _ := body["token"].(string)
	if tok == "" {
		t.Fatalf("配对响应没有 token 字段: %s", raw)
	}
	return tok
}

// doJSON 发一个 JSON 请求。
func (us *uploadTestServer) doJSON(t *testing.T, method, path string, payload any, bearer string) (int, map[string]any, string) {
	t.Helper()

	var reader io.Reader
	if payload != nil {
		buf, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("序列化请求体失败: %v", err)
		}
		reader = bytes.NewReader(buf)
	}
	req, err := http.NewRequest(method, us.srv.URL+path, reader)
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := us.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("发送请求失败: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读响应体失败: %v", err)
	}
	var parsed map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return resp.StatusCode, parsed, string(raw)
}

// putChunk 发一个原始字节分块。
func (us *uploadTestServer) putChunk(t *testing.T, uploadID string, offset int64, chunk []byte, bearer string) (int, map[string]any, string) {
	t.Helper()

	url := us.srv.URL + "/api/v1/uploads/" + uploadID + "?offset=" + itoa64(offset)
	req, err := http.NewRequest(http.MethodPut, url, bytes.NewReader(chunk))
	if err != nil {
		t.Fatalf("构造分块请求失败: %v", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := us.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("发送分块失败: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("读分块响应失败: %v", err)
	}
	var parsed map[string]any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return resp.StatusCode, parsed, string(raw)
}

// itoa64 把 int64 转成十进制字符串（避免再引 strconv 到每个调用点）。
func itoa64(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}

// sha256Hex 算字节的 SHA-256。
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// createUpload 走 POST /api/v1/uploads 开会话，返回 uploadID。
func (us *uploadTestServer) createUpload(t *testing.T, tok string, payload map[string]any) (string, map[string]any) {
	t.Helper()
	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads", payload, tok)
	if code != http.StatusOK {
		t.Fatalf("创建上传会话返回 %d，期望 200，体 %s", code, raw)
	}
	id, _ := body["upload_id"].(string)
	if id == "" {
		t.Fatalf("创建会话响应没有 upload_id: %s", raw)
	}
	return id, body
}

// TestUploadEndpointsRequireToken 验证三个端点未认证一律 401 且不泄漏内部信息。
func TestUploadEndpointsRequireToken(t *testing.T) {
	us := newUploadTestServer(t)

	cases := []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/uploads"},
		{http.MethodPut, "/api/v1/uploads/upl_x?offset=0"},
		{http.MethodPost, "/api/v1/uploads/upl_x/complete"},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			var reader io.Reader
			if c.method == http.MethodPost {
				reader = strings.NewReader(`{"name":"a.txt"}`)
			} else {
				reader = strings.NewReader("data")
			}
			req, err := http.NewRequest(c.method, us.srv.URL+c.path, reader)
			if err != nil {
				t.Fatalf("构造请求失败: %v", err)
			}
			resp, err := us.srv.Client().Do(req)
			if err != nil {
				t.Fatalf("发送请求失败: %v", err)
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("状态码 = %d，期望 401，体 %s", resp.StatusCode, raw)
			}
			assertNoInternals(t, string(raw))
		})
	}
}

// TestUploadFullFlow 走完整流程：create → 两段分块 → complete。
//
// 逐项断言：byte_offset 递增、磁盘上出现正式存储键且内容正确、
// object_versions 的 content_hash 与声明一致、changelog 有一条 create。
func TestUploadFullFlow(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	part1 := bytes.Repeat([]byte("hello-"), 700) // 4200 B
	part2 := bytes.Repeat([]byte("world-"), 900) // 5400 B
	whole := append(append([]byte{}, part1...), part2...)
	hash := sha256Hex(whole)

	id, created := us.createUpload(t, tok, map[string]any{
		"folder_id":       "",
		"logical_path":    "/Documents",
		"name":            "report.bin",
		"size":            len(whole),
		"content_hash":    hash,
		"idempotency_key": "flow-1",
	})

	if created["chunk_size"].(float64) != float64(8<<20) {
		t.Fatalf("chunk_size = %v，期望 8388608", created["chunk_size"])
	}
	if created["byte_offset"].(float64) != 0 {
		t.Fatalf("新会话 byte_offset = %v，期望 0", created["byte_offset"])
	}
	objectID, _ := created["object_id"].(string)
	if objectID == "" {
		t.Fatalf("新会话应给出目标对象 ID: %v", created)
	}

	// 第一块
	code, body, raw := us.putChunk(t, id, 0, part1, tok)
	if code != http.StatusOK {
		t.Fatalf("第一块返回 %d，期望 200，体 %s", code, raw)
	}
	if got := int64(body["byte_offset"].(float64)); got != int64(len(part1)) {
		t.Fatalf("第一块后 byte_offset = %d，期望 %d", got, len(part1))
	}

	// 第二块
	code, body, raw = us.putChunk(t, id, int64(len(part1)), part2, tok)
	if code != http.StatusOK {
		t.Fatalf("第二块返回 %d，期望 200，体 %s", code, raw)
	}
	if got := int64(body["byte_offset"].(float64)); got != int64(len(whole)) {
		t.Fatalf("第二块后 byte_offset = %d，期望 %d", got, len(whole))
	}

	// 提交
	code, body, raw = us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("提交返回 %d，期望 200，体 %s", code, raw)
	}
	if createdFlag, ok := body["created"].(bool); !ok || !createdFlag {
		t.Fatalf("首次提交应 created=true，实际 %v", body["created"])
	}

	obj, _ := body["object"].(map[string]any)
	if obj == nil {
		t.Fatalf("提交响应缺少 object 字段: %s", raw)
	}
	if obj["id"] != objectID {
		t.Fatalf("对象 ID = %v，期望 %s", obj["id"], objectID)
	}
	if gotHash, _ := obj["content_hash"].(string); gotHash != hash {
		t.Fatalf("对象 content_hash = %s，期望 %s", gotHash, hash)
	}
	if gotSize := int64(obj["size"].(float64)); gotSize != int64(len(whole)) {
		t.Fatalf("对象 size = %d，期望 %d", gotSize, len(whole))
	}

	ver, _ := body["version"].(map[string]any)
	if ver == nil {
		t.Fatalf("提交响应缺少 version 字段: %s", raw)
	}
	storageKey, _ := ver["storage_key"].(string)
	wantKey := "objects/" + objectID + "/" + ver["id"].(string)
	if storageKey != wantKey {
		t.Fatalf("storage_key = %s，期望 %s", storageKey, wantKey)
	}
	if gotHash, _ := ver["content_hash"].(string); gotHash != hash {
		t.Fatalf("版本 content_hash = %s，期望 %s", gotHash, hash)
	}

	// 磁盘：正式存储键存在且内容逐字节一致。
	rc, err := us.store.Open(t.Context(), storageKey)
	if err != nil {
		t.Fatalf("磁盘上应存在正式存储键 %s，实际错误 %v", storageKey, err)
	}
	onDisk, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("读取磁盘内容失败: %v", err)
	}
	if !bytes.Equal(onDisk, whole) {
		t.Fatalf("磁盘内容长度 %d 与上传内容长度 %d 不一致", len(onDisk), len(whole))
	}
	if sha256Hex(onDisk) != hash {
		t.Fatalf("磁盘内容哈希与声明不一致")
	}

	// changelog 应有一条 create + version_id。
	code, body, raw = us.doJSON(t, http.MethodGet, "/api/v1/changelog?since=0", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("读 changelog 返回 %d，期望 200，体 %s", code, raw)
	}
	changes, _ := body["changes"].([]any)
	if len(changes) != 1 {
		t.Fatalf("变更条数 = %d，期望 1", len(changes))
	}
	first, _ := changes[0].(map[string]any)
	if first["operation"] != "create" {
		t.Fatalf("操作 = %v，期望 create", first["operation"])
	}
	if first["version_id"] != ver["id"] {
		t.Fatalf("变更里的 version_id = %v，期望 %v", first["version_id"], ver["id"])
	}
}

// TestUploadChunkRetransmitIsIdempotent 验证同一偏移重传不会把文件写长。
//
// 客户端在网络抖动下会重发同一块。若服务端按「追加」处理，文件就变成
// 两倍长，最后哈希校验失败，用户白传一遍。
func TestUploadChunkRetransmitIsIdempotent(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	part1 := bytes.Repeat([]byte("a"), 3000)
	part2 := bytes.Repeat([]byte("b"), 2000)
	whole := append(append([]byte{}, part1...), part2...)

	id, _ := us.createUpload(t, tok, map[string]any{
		"logical_path":    "/Docs",
		"name":            "idem.bin",
		"size":            len(whole),
		"content_hash":    sha256Hex(whole),
		"idempotency_key": "idem-1",
	})

	if code, _, raw := us.putChunk(t, id, 0, part1, tok); code != http.StatusOK {
		t.Fatalf("第一块返回 %d，体 %s", code, raw)
	}
	// 重传第一块
	code, body, raw := us.putChunk(t, id, 0, part1, tok)
	if code != http.StatusOK {
		t.Fatalf("重传第一块返回 %d，期望 200，体 %s", code, raw)
	}
	if got := int64(body["byte_offset"].(float64)); got != int64(len(part1)) {
		t.Fatalf("重传后 byte_offset = %d，期望 %d（不应累加）", got, len(part1))
	}

	if code, _, raw := us.putChunk(t, id, int64(len(part1)), part2, tok); code != http.StatusOK {
		t.Fatalf("第二块返回 %d，体 %s", code, raw)
	}

	code, body, raw = us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok)
	if code != http.StatusOK {
		t.Fatalf("提交返回 %d，期望 200，体 %s", code, raw)
	}
	ver, _ := body["version"].(map[string]any)
	rc, err := us.store.Open(t.Context(), ver["storage_key"].(string))
	if err != nil {
		t.Fatalf("打开正式键失败: %v", err)
	}
	onDisk, _ := io.ReadAll(rc)
	rc.Close()
	if len(onDisk) != len(whole) {
		t.Fatalf("磁盘内容长度 = %d，期望 %d（重传不应写长）", len(onDisk), len(whole))
	}
	if sha256Hex(onDisk) != sha256Hex(whole) {
		t.Fatalf("磁盘内容哈希与期望不一致")
	}
}

// TestUploadOffsetGapRejected 验证偏移跳跃被拒（409 + offset_gap）。
func TestUploadOffsetGapRejected(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	part := bytes.Repeat([]byte("x"), 1000)
	id, _ := us.createUpload(t, tok, map[string]any{
		"logical_path":    "/Docs",
		"name":            "gap.bin",
		"size":            len(part) * 2,
		"content_hash":    sha256Hex(append(append([]byte{}, part...), part...)),
		"idempotency_key": "gap-1",
	})
	if code, _, raw := us.putChunk(t, id, 0, part, tok); code != http.StatusOK {
		t.Fatalf("第一块返回 %d，体 %s", code, raw)
	}

	code, body, raw := us.putChunk(t, id, 9000, part, tok)
	if code != http.StatusConflict {
		t.Fatalf("偏移跳跃返回 %d，期望 409，体 %s", code, raw)
	}
	if body["error"] != "offset_gap" {
		t.Fatalf("错误码 = %v，期望 offset_gap，体 %s", body["error"], raw)
	}
	assertNoInternals(t, raw)
}

// TestUploadHashMismatchRejectsWithoutPersisting 是本卡「不一致不落库不落盘」的核心断言：
// 声明一个错误的 content_hash，提交被拒，且 objects / object_versions / changelog
// 三张表都不得出现记录，objects/ 目录下也不得有文件。
func TestUploadHashMismatchRejectsWithoutPersisting(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	content := bytes.Repeat([]byte("data"), 500)
	id, created := us.createUpload(t, tok, map[string]any{
		"logical_path":    "/Docs",
		"name":            "bad.bin",
		"size":            len(content),
		"content_hash":    strings.Repeat("00", 32), // 故意错的哈希
		"idempotency_key": "bad-1",
	})
	objectID, _ := created["object_id"].(string)

	if code, _, raw := us.putChunk(t, id, 0, content, tok); code != http.StatusOK {
		t.Fatalf("分块返回 %d，体 %s", code, raw)
	}

	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok)
	if code != http.StatusBadRequest {
		t.Fatalf("哈希不符提交返回 %d，期望 400，体 %s", code, raw)
	}
	if body["error"] != "content_hash_mismatch" {
		t.Fatalf("错误码 = %v，期望 content_hash_mismatch，体 %s", body["error"], raw)
	}
	assertNoInternals(t, raw)

	// 元数据三张表都不应有记录。
	var objCount, verCount, changeCount int
	if err := us.db.QueryRow(`SELECT COUNT(*) FROM objects WHERE id = ?`, objectID).Scan(&objCount); err != nil {
		t.Fatalf("查 objects 失败: %v", err)
	}
	if objCount != 0 {
		t.Fatalf("哈希不符后 objects 行数 = %d，期望 0", objCount)
	}
	if err := us.db.QueryRow(`SELECT COUNT(*) FROM object_versions WHERE object_id = ?`, objectID).Scan(&verCount); err != nil {
		t.Fatalf("查 object_versions 失败: %v", err)
	}
	if verCount != 0 {
		t.Fatalf("哈希不符后 object_versions 行数 = %d，期望 0", verCount)
	}
	if err := us.db.QueryRow(`SELECT COUNT(*) FROM changelog`).Scan(&changeCount); err != nil {
		t.Fatalf("查 changelog 失败: %v", err)
	}
	if changeCount != 0 {
		t.Fatalf("哈希不符后 changelog 行数 = %d，期望 0", changeCount)
	}

	// 正式存储键不应存在。
	exists, err := us.store.Exists("objects/" + objectID + "/")
	if err == nil && exists {
		t.Fatalf("哈希不符不应在正式存储下留下文件")
	}
	if _, openErr := us.store.Open(t.Context(), "objects/"+objectID+"/"); openErr == nil {
		t.Fatalf("哈希不符不应能打开正式存储键")
	}
}

// TestUploadIncompleteBytesRejected 验证声明 size 与实际收到的字节数不符时被拒。
func TestUploadIncompleteBytesRejected(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	content := bytes.Repeat([]byte("z"), 100)
	id, _ := us.createUpload(t, tok, map[string]any{
		"logical_path":    "/Docs",
		"name":            "short.bin",
		"size":            len(content) + 500, // 声明比实际多
		"content_hash":    sha256Hex(content),
		"idempotency_key": "short-1",
	})
	if code, _, raw := us.putChunk(t, id, 0, content, tok); code != http.StatusOK {
		t.Fatalf("分块返回 %d，体 %s", code, raw)
	}

	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok)
	if code != http.StatusBadRequest {
		t.Fatalf("字节数不符返回 %d，期望 400，体 %s", code, raw)
	}
	if body["error"] != "incomplete_upload" {
		t.Fatalf("错误码 = %v，期望 incomplete_upload，体 %s", body["error"], raw)
	}
	assertNoInternals(t, raw)
}

// TestUploadOverSizeLimitRejected 验证 size 超过 4 GB 在开会话时就被拒。
//
// 拒在第一步而不是等到传完：先收 4 GB 再报错，等于让用户白等一次传输。
func TestUploadOverSizeLimitRejected(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads", map[string]any{
		"logical_path":    "/Docs",
		"name":            "huge.bin",
		"size":            int64(4<<30) + 1,
		"content_hash":    strings.Repeat("ab", 32),
		"idempotency_key": "huge-1",
	}, tok)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超 4 GB 返回 %d，期望 413，体 %s", code, raw)
	}
	if body["error"] != "object_too_large" {
		t.Fatalf("错误码 = %v，期望 object_too_large，体 %s", body["error"], raw)
	}
	assertNoInternals(t, raw)

	// 刚好 4 GB 应被接受（上限是含端点的）。
	code, _, raw = us.doJSON(t, http.MethodPost, "/api/v1/uploads", map[string]any{
		"logical_path":    "/Docs",
		"name":            "edge.bin",
		"size":            int64(4 << 30),
		"content_hash":    strings.Repeat("ab", 32),
		"idempotency_key": "edge-1",
	}, tok)
	if code != http.StatusOK {
		t.Fatalf("正好 4 GB 返回 %d，期望 200，体 %s", code, raw)
	}
}

// TestUploadCompleteIsIdempotentOverHTTP 验证重复 complete 返回同一版本、不追加版本行。
func TestUploadCompleteIsIdempotentOverHTTP(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	content := bytes.Repeat([]byte("i"), 256)
	id, _ := us.createUpload(t, tok, map[string]any{
		"logical_path":    "/Docs",
		"name":            "twice.bin",
		"size":            len(content),
		"content_hash":    sha256Hex(content),
		"idempotency_key": "twice-1",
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

	var versionCount int
	if err := us.db.QueryRow(`SELECT COUNT(*) FROM object_versions`).Scan(&versionCount); err != nil {
		t.Fatalf("查版本数失败: %v", err)
	}
	if versionCount != 1 {
		t.Fatalf("版本行数 = %d，期望 1（重复提交不应追加）", versionCount)
	}
}

// TestUploadAppendAfterCompleteRejected 验证已提交的会话不能再传分块（409 upload_closed）。
func TestUploadAppendAfterCompleteRejected(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	content := bytes.Repeat([]byte("c"), 64)
	id, _ := us.createUpload(t, tok, map[string]any{
		"logical_path":    "/Docs",
		"name":            "closed.bin",
		"size":            len(content),
		"content_hash":    sha256Hex(content),
		"idempotency_key": "closed-1",
	})
	if code, _, raw := us.putChunk(t, id, 0, content, tok); code != http.StatusOK {
		t.Fatalf("分块返回 %d，体 %s", code, raw)
	}
	if code, _, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok); code != http.StatusOK {
		t.Fatalf("提交返回 %d，体 %s", code, raw)
	}

	code, body, raw := us.putChunk(t, id, int64(len(content)), content, tok)
	if code != http.StatusConflict {
		t.Fatalf("已提交后再传分块返回 %d，期望 409，体 %s", code, raw)
	}
	if body["error"] != "upload_closed" {
		t.Fatalf("错误码 = %v，期望 upload_closed，体 %s", body["error"], raw)
	}
	assertNoInternals(t, raw)
}

// TestUploadUnknownSessionReturns404 验证不存在的会话 ID 返回 404。
func TestUploadUnknownSessionReturns404(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	code, body, raw := us.putChunk(t, "upl_does_not_exist", 0, []byte("x"), tok)
	if code != http.StatusNotFound {
		t.Fatalf("未知会话返回 %d，期望 404，体 %s", code, raw)
	}
	if body["error"] != "not_found" {
		t.Fatalf("错误码 = %v，期望 not_found，体 %s", body["error"], raw)
	}
	assertNoInternals(t, raw)
}

// TestUploadMissingOffsetRejected 验证 PUT 不带 offset 时返回 400 并给出可操作提示。
func TestUploadMissingOffsetRejected(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	req, err := http.NewRequest(http.MethodPut, us.srv.URL+"/api/v1/uploads/upl_x", strings.NewReader("x"))
	if err != nil {
		t.Fatalf("构造请求失败: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	resp, err := us.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("发送请求失败: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("缺 offset 返回 %d，期望 400，体 %s", resp.StatusCode, raw)
	}
	if !strings.Contains(string(raw), "offset") {
		t.Fatalf("错误信息应提到 offset，实际 %s", raw)
	}
	assertNoInternals(t, string(raw))
}

// TestUploadMethodNotAllowed 验证方法不对时返回 405 且带 Allow 头。
func TestUploadMethodNotAllowed(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	cases := []struct {
		method    string
		path      string
		wantAllow string
	}{
		{http.MethodGet, "/api/v1/uploads", "POST"},
		{http.MethodDelete, "/api/v1/uploads/upl_x", "PUT"},
		{http.MethodGet, "/api/v1/uploads/upl_x/complete", "POST"},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			req, err := http.NewRequest(c.method, us.srv.URL+c.path, nil)
			if err != nil {
				t.Fatalf("构造请求失败: %v", err)
			}
			req.Header.Set("Authorization", "Bearer "+tok)
			resp, err := us.srv.Client().Do(req)
			if err != nil {
				t.Fatalf("发送请求失败: %v", err)
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusMethodNotAllowed {
				t.Fatalf("状态码 = %d，期望 405，体 %s", resp.StatusCode, raw)
			}
			if allow := resp.Header.Get("Allow"); !strings.Contains(allow, c.wantAllow) {
				t.Fatalf("Allow 头 = %q，期望包含 %s", allow, c.wantAllow)
			}
			assertNoInternals(t, string(raw))
		})
	}
}

// TestUploadSameIdempotencyKeyReusesSession 验证同一幂等键重复创建返回同一会话。
func TestUploadSameIdempotencyKeyReusesSession(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	payload := map[string]any{
		"logical_path":    "/Docs",
		"name":            "reuse.bin",
		"size":            128,
		"content_hash":    strings.Repeat("ab", 32),
		"idempotency_key": "reuse-1",
	}
	firstID, _ := us.createUpload(t, tok, payload)

	code, body, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads", payload, tok)
	if code != http.StatusOK {
		t.Fatalf("重复创建返回 %d，期望 200，体 %s", code, raw)
	}
	if body["upload_id"] != firstID {
		t.Fatalf("重复创建返回不同会话: %v vs %s", body["upload_id"], firstID)
	}
	if createdFlag, ok := body["created"].(bool); !ok || createdFlag {
		t.Fatalf("重复创建应 created=false，实际 %v", body["created"])
	}

	// 参数改了就要冲突。
	changed := map[string]any{
		"logical_path":    "/Docs",
		"name":            "reuse.bin",
		"size":            256,
		"content_hash":    strings.Repeat("ab", 32),
		"idempotency_key": "reuse-1",
	}
	code, body, raw = us.doJSON(t, http.MethodPost, "/api/v1/uploads", changed, tok)
	if code != http.StatusConflict {
		t.Fatalf("参数变更返回 %d，期望 409，体 %s", code, raw)
	}
	if body["error"] != "idempotency_conflict" {
		t.Fatalf("错误码 = %v，期望 idempotency_conflict，体 %s", body["error"], raw)
	}
	assertNoInternals(t, raw)
}

// TestUploadChunkOverSizeRejected 验证单块超过 8 MB 被拒。
func TestUploadChunkOverSizeRejected(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	total := int64(8<<20) + 1024
	hash := strings.Repeat("ab", 32)
	id, _ := us.createUpload(t, tok, map[string]any{
		"logical_path":    "/Docs",
		"name":            "bigchunk.bin",
		"size":            total,
		"content_hash":    hash,
		"idempotency_key": "bigchunk-1",
	})

	// 传一块刚好超过 8 MB 的内容。
	big := bytes.Repeat([]byte("q"), int(8<<20)+1)
	code, _, raw := us.putChunk(t, id, 0, big, tok)
	if code != http.StatusRequestEntityTooLarge {
		t.Fatalf("超大分块返回 %d，期望 413，体 %s", code, raw)
	}
}

// TestUploadFailedUploadLeavesNoOfficialObject 验证放弃的上传不会在正式存储下留文件。
func TestUploadFailedUploadLeavesNoOfficialObject(t *testing.T) {
	us := newUploadTestServer(t)
	tok := us.token(t)

	part := bytes.Repeat([]byte("p"), 512)
	id, created := us.createUpload(t, tok, map[string]any{
		"logical_path":    "/Docs",
		"name":            "abandoned.bin",
		"size":            len(part) * 2,
		"content_hash":    strings.Repeat("cd", 32),
		"idempotency_key": "abandon-1",
	})
	objectID, _ := created["object_id"].(string)

	if code, _, raw := us.putChunk(t, id, 0, part, tok); code != http.StatusOK {
		t.Fatalf("分块返回 %d，体 %s", code, raw)
	}
	// 只传一半就提交：应因字节数不符被拒。
	code, _, raw := us.doJSON(t, http.MethodPost, "/api/v1/uploads/"+id+"/complete", nil, tok)
	if code != http.StatusBadRequest {
		t.Fatalf("半途提交返回 %d，期望 400，体 %s", code, raw)
	}

	// 正式存储键不应存在（临时文件在 tmp/ 下，不在 objects/ 下）。
	if _, err := us.store.Open(t.Context(), "objects/"+objectID+"/"+objectID); err == nil {
		t.Fatalf("放弃的上传不应产生正式文件")
	}

	var objCount int
	if err := us.db.QueryRow(`SELECT COUNT(*) FROM objects`).Scan(&objCount); err != nil {
		t.Fatalf("查 objects 失败: %v", err)
	}
	if objCount != 0 {
		t.Fatalf("放弃的上传不应留下 objects 行，实际 %d", objCount)
	}
}
