package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// newVersionFakeServer 起一个最小假服务端，path→响应体；断言请求方法与路径。
func newVersionFakeServer(t *testing.T, wantMethod, wantPath string, resp map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != wantPath {
			t.Errorf("路径 = %q, want %q", r.URL.Path, wantPath)
		}
		if r.Method != wantMethod {
			t.Errorf("方法 = %q, want %q", r.Method, wantMethod)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

// TestRollbackParsesPreviousVersionID：P0-3.1 起 rollback 响应带 previous_version_id，
// CLI 靠它拼「撤销」命令；必须解析出来，丢了撤销就不可用。
func TestRollbackParsesPreviousVersionID(t *testing.T) {
	ts := newVersionFakeServer(t, http.MethodPost, "/api/v1/objects/obj_1/rollback", map[string]any{
		"object":              map[string]any{"id": "obj_1", "current_version_id": "ver_target", "size": 41, "content_hash": "sha256:ab"},
		"restored_from":       "ver_target",
		"previous_version_id": "ver_prev0123456789012",
	})
	defer ts.Close()

	c := NewClient(ts.URL, "tok")
	obj, prev, err := c.Rollback(context.Background(), "obj_1", "ver_target")
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if prev != "ver_prev0123456789012" {
		t.Errorf("previous_version_id = %q, want %q", prev, "ver_prev0123456789012")
	}
	if obj.CurrentVersionID != "ver_target" {
		t.Errorf("object.current_version_id = %q, want ver_target", obj.CurrentVersionID)
	}
}

// TestRollbackMissingPreviousIsEmpty：旧服务端（P0-3.1 之前）没有该字段，
// 返回空串而不是报错——撤销提示缺席，回滚本身照常。
func TestRollbackMissingPreviousIsEmpty(t *testing.T) {
	ts := newVersionFakeServer(t, http.MethodPost, "/api/v1/objects/obj_1/rollback", map[string]any{
		"object":        map[string]any{"id": "obj_1", "current_version_id": "ver_target", "size": 41, "content_hash": "sha256:ab"},
		"restored_from": "ver_target",
	})
	defer ts.Close()

	c := NewClient(ts.URL, "tok")
	_, prev, err := c.Rollback(context.Background(), "obj_1", "ver_target")
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if prev != "" {
		t.Errorf("旧服务端无 previous_version_id，应返回空串，got %q", prev)
	}
}

// TestListVersionsParsesPinnedFields：契约 4.4.1 的 pinned / checkpoint_kind
// 要进 Version 结构，history 的人话「类型」列靠它们。
func TestListVersionsParsesPinnedFields(t *testing.T) {
	ts := newVersionFakeServer(t, http.MethodGet, "/api/v1/objects/obj_1/versions", map[string]any{
		"object_id":          "obj_1",
		"current_version_id": "ver_a",
		"retained_limit":     5,
		"versions": []map[string]any{
			{"id": "ver_a", "size": 41, "content_hash": "sha256:a", "device_id": "dev_x",
				"created_at": "2026-11-28T11:01:00Z", "is_current": true,
				"pinned": false, "checkpoint_kind": "recent"},
			{"id": "ver_b", "size": 42, "content_hash": "sha256:b", "device_id": "dev_y",
				"created_at": "2026-11-28T10:01:00Z", "is_current": false,
				"pinned": true, "checkpoint_kind": "pre_restore"},
		},
	})
	defer ts.Close()

	c := NewClient(ts.URL, "tok")
	list, err := c.ListVersions(context.Background(), "obj_1", 20)
	if err != nil {
		t.Fatalf("ListVersions: %v", err)
	}
	if len(list.Versions) != 2 {
		t.Fatalf("版本数 = %d, want 2", len(list.Versions))
	}
	if list.Versions[0].CheckpointKind != "recent" || list.Versions[0].Pinned {
		t.Errorf("v1 解析错: kind=%q pinned=%v", list.Versions[0].CheckpointKind, list.Versions[0].Pinned)
	}
	if list.Versions[1].CheckpointKind != "pre_restore" || !list.Versions[1].Pinned {
		t.Errorf("v2 解析错: kind=%q pinned=%v", list.Versions[1].CheckpointKind, list.Versions[1].Pinned)
	}
}
