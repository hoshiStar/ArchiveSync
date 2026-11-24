// 本文件是「历史版本」相关的 HTTP 层（游戏存档同步改造方案 §6.2 / §6.3）。
//
// 端点：
//
//	GET  /api/v1/objects/{id}/versions?limit=      列出历史版本（受保护）
//	POST /api/v1/objects/{id}/rollback             把内容指回某个历史版本（受保护）
//
// 与既有端点的关系：不改任何既有语义，只补读取与回滚两个入口。
// 路径用 /rollback 而不是 /restore，因为 /restore 已被「回收站恢复为可见」占用，
// 两者语义正交（一个是清墓碑，一个是移动内容指针）。
package api

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"archivesync/server/internal/metadata"
)

// errCodeInvalidVersionID 用于回滚请求里缺少或格式不合法的版本 ID。
const errCodeInvalidVersionID = "invalid_version_id"

// versionListView 是对外的单条历史版本。
//
// 不返回 storage_key：那是服务端磁盘布局细节，客户端不需要也不该依赖。
// is_current 让客户端不用自己比对，直接标出「当前正在用的那一版」。
type versionListView struct {
	ID          string `json:"id"`
	Size        int64  `json:"size"`
	ContentHash string `json:"content_hash"`
	DeviceID    string `json:"device_id,omitempty"`
	CreatedAt   string `json:"created_at"`
	IsCurrent   bool   `json:"is_current"`
}

// versionsResponse 是 GET /api/v1/objects/{id}/versions 的响应体。
//
// retained_limit 返回当前生效的保留数：客户端据此告诉用户「比这更早的版本
// 已经取不回来了」，避免用户点回滚时才拿到 404。
type versionsResponse struct {
	ObjectID         string            `json:"object_id"`
	CurrentVersionID string            `json:"current_version_id"`
	RetainedLimit    int               `json:"retained_limit"`
	Versions         []versionListView `json:"versions"`
}

// handleListObjectVersions 处理 GET /api/v1/objects/{id}/versions（受保护）。
func (s *Server) handleListObjectVersions(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	id, svc, ok := s.metadataContext(w, r)
	if !ok {
		return
	}

	objectID := strings.TrimSpace(r.PathValue("id"))
	if objectID == "" {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "路径缺少对象 ID"))
		return
	}

	limit := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
				"limit 必须是正整数"))
			return
		}
		limit = v
	}

	obj, err := svc.GetObject(r.Context(), id.Principal, objectID)
	if err != nil {
		s.writeMetadataError(w, err, "对象")
		return
	}
	versions, err := svc.ListVersions(r.Context(), id.Principal, objectID, limit)
	if err != nil {
		s.writeMetadataError(w, err, "对象")
		return
	}

	out := versionsResponse{
		ObjectID:         obj.ID,
		CurrentVersionID: obj.CurrentVersionID,
		RetainedLimit:    metadata.DefaultVersionsToKeep,
		Versions:         make([]versionListView, 0, len(versions)),
	}
	for _, v := range versions {
		out.Versions = append(out.Versions, versionListView{
			ID:          v.ID,
			Size:        v.Size,
			ContentHash: v.ContentHash,
			DeviceID:    v.DeviceID,
			CreatedAt:   formatTime(v.CreatedAt),
			IsCurrent:   v.ID == obj.CurrentVersionID,
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// rollbackRequest 是 POST /api/v1/objects/{id}/rollback 的请求体。
type rollbackRequest struct {
	VersionID string `json:"version_id"`
}

// rollbackResponse 是 POST /api/v1/objects/{id}/rollback 的响应体。
//
// restored_from 回显实际生效的版本 ID，便于客户端在「已经是当前版本」这种
// 幂等场景下确认自己拿到的是同一个结论。
type rollbackResponse struct {
	Object       objectView `json:"object"`
	RestoredFrom string     `json:"restored_from"`
}

// handleRollbackObject 处理 POST /api/v1/objects/{id}/rollback（受保护）。
//
// device_id 取自令牌：回滚也是一次变更，必须可追溯到「哪台设备把哪版指回去的」。
func (s *Server) handleRollbackObject(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	id, svc, ok := s.metadataContext(w, r)
	if !ok {
		return
	}

	objectID := strings.TrimSpace(r.PathValue("id"))
	if objectID == "" {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "路径缺少对象 ID"))
		return
	}

	var req rollbackRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
			"请求体必须是 JSON，含 version_id 字段"))
		return
	}
	versionID := strings.TrimSpace(req.VersionID)
	if versionID == "" {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidVersionID,
			"version_id 不能为空"))
		return
	}

	obj, err := svc.RestoreVersion(r.Context(), id.Principal, objectID, versionID, id.Device.ID, time.Now())
	if err != nil {
		s.writeMetadataError(w, err, "对象")
		return
	}

	writeJSON(w, http.StatusOK, rollbackResponse{
		Object:       newObjectView(obj),
		RestoredFrom: versionID,
	})
}
