// 本文件是包内测试：验证上传完成响应的 retention_capped 字段接线。
//
// retention_capped 由「上传提交 → 按目录策略裁剪」链路透出，真实触发要
// 单对象历史超 2 GiB，HTTP 层无法真传；这里用包内可见的 versionPruner
// 替身把裁剪结果注入 uploadService，断言 service 返回值与 HTTP JSON 字段
// 都带上了这个标记（端到端的真实触发由 metadata 层的字节上限测试覆盖）。
package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"archivesync/server/internal/auth"
	"archivesync/server/internal/device"
	"archivesync/server/internal/metadata"
	"archivesync/server/internal/storage"
)

// fakePruner 是 versionPruner 的替身，返回预置的裁剪结果。
type fakePruner struct {
	outcome PruneOutcome
	err     error
}

func (f fakePruner) Prune(context.Context, string, string) (PruneOutcome, error) {
	return f.outcome, f.err
}

// TestCompleteResponseCarriesRetentionCapped 验证提交响应带 retention_capped，
// 且替身报 true 时 JSON 里是 true、默认路径是 false。
func TestCompleteResponseCarriesRetentionCapped(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome PruneOutcome
		want    bool
	}{
		{"未触上限", PruneOutcome{ObjectID: "obj_cap", Remaining: 5, Pruned: 1}, false},
		{"触上限", PruneOutcome{ObjectID: "obj_cap", Remaining: 12, Pruned: 3, RetentionCapped: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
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

			upSvc := NewUploadServiceWithPruner(db, store, fakePruner{outcome: tc.outcome})
			authSvc := auth.NewService(db, metadata.DefaultUserID, auth.Options{})
			devSvc := device.NewService(db)
			handler := NewWithLifecycle(db, dataDir, "test", authSvc, devSvc, db,
				upSvc, NewDownloadService(db, store), NewLifecycleService(db, store)).Handler()
			srv := httptest.NewServer(handler)
			t.Cleanup(srv.Close)

			// 配对拿令牌。
			post := func(method, path string, body string, bearer string) (int, string) {
				req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
				if bearer != "" {
					req.Header.Set("Authorization", "Bearer "+bearer)
				}
				req.Header.Set("Content-Type", "application/json")
				resp, err := srv.Client().Do(req)
				if err != nil {
					t.Fatalf("请求 %s 失败: %v", path, err)
				}
				defer resp.Body.Close()
				var buf strings.Builder
				tmp := make([]byte, 1024)
				for {
					n, err := resp.Body.Read(tmp)
					buf.Write(tmp[:n])
					if err != nil {
						break
					}
				}
				return resp.StatusCode, buf.String()
			}

			code, body := post(http.MethodPost, "/api/v1/pairing/request", "", "")
			if code != http.StatusOK {
				t.Fatalf("配对请求状态码 = %d", code)
			}
			var codeText string
			for _, piece := range strings.Split(body, "\"code\":\"") {
				if len(piece) > 8 {
					codeText = piece[:8]
					break
				}
			}
			code, body = post(http.MethodPost, "/api/v1/pairing/verify",
				`{"code":"`+codeText+`","device_name":"SaveBox","platform":"test"}`, "")
			if code != http.StatusOK {
				t.Fatalf("配对校验状态码 = %d，体 %s", code, body)
			}
			var token string
			if idx := strings.Index(body, `"token":"`); idx >= 0 {
				token = body[idx+len(`"token":"`):]
				if end := strings.Index(token, `"`); end >= 0 {
					token = token[:end]
				}
			}
			if token == "" {
				t.Fatalf("配对响应没有令牌: %s", body)
			}

			// 建目录：上传会话要求 folder_id 已存在。
			code, body = post(http.MethodPut, "/api/v1/folders/fld_cap",
				`{"logical_path":"/GameSaves/cap","name":"cap"}`, token)
			if code != http.StatusOK {
				t.Fatalf("建目录状态码 = %d，体 %s", code, body)
			}

			// 开会话：不带 object_id（对象尚不存在），服务端按 logical_path 新建对象。
			code, body = post(http.MethodPost, "/api/v1/uploads",
				`{"folder_id":"fld_cap","logical_path":"/GameSaves/cap.sav","name":"cap.sav",`+
					`"size":5,"content_hash":"`+sha256HexForTest([]byte("hello"))+`",`+
					`"idempotency_key":"idem-cap"}`, token)
			if code != http.StatusOK {
				t.Fatalf("开会话状态码 = %d，体 %s", code, body)
			}
			uploadID := extractJSONString(t, body, "upload_id")
			req, _ := http.NewRequest(http.MethodPut, srv.URL+"/api/v1/uploads/"+uploadID+"?offset=0",
				strings.NewReader("hello"))
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatalf("传分块失败: %v", err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("传分块状态码 = %d", resp.StatusCode)
			}

			code, body = post(http.MethodPost, "/api/v1/uploads/"+uploadID+"/complete", "", token)
			if code != http.StatusOK {
				t.Fatalf("提交状态码 = %d，体 %s", code, body)
			}
			got := strings.Contains(body, `"retention_capped":true`)
			if got != tc.want {
				t.Errorf("complete 响应 retention_capped = %v，期望 %v（体 %s）", got, tc.want, body)
			}
		})
	}
}

// extractJSONString 从扁平 JSON 里取一个顶层字符串字段（测试用，不引解析器）。
func extractJSONString(t *testing.T, body, field string) string {
	t.Helper()
	key := `"` + field + `":"`
	idx := strings.Index(body, key)
	if idx < 0 {
		t.Fatalf("响应缺 %s 字段: %s", field, body)
	}
	rest := body[idx+len(key):]
	end := strings.Index(rest, `"`)
	if end < 0 {
		t.Fatalf("响应 %s 字段不完整: %s", field, body)
	}
	return rest[:end]
}

// sha256HexForTest 计算字节串的 SHA-256 十六进制（NormalizeContentHash
// 接受的裸哈希格式）。
func sha256HexForTest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
