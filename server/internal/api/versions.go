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
	"archivesync/server/internal/versioning"
)

// errCodeInvalidVersionID 用于回滚请求里缺少或格式不合法的版本 ID。
const errCodeInvalidVersionID = "invalid_version_id"

// errCodeInvalidPinRequest 用于 pin 请求体缺 pinned 或 expires_at 非法。
const errCodeInvalidPinRequest = "invalid_pin_request"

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
	// P0-2.2：固定标记与检查点类型。客户端按术语表映射成
	// 「已固定 / 检查点」等中文，不把枚举字面量直接展示。
	Pinned         bool   `json:"pinned"`
	PinExpiresAt   string `json:"pin_expires_at,omitempty"`
	CheckpointKind string `json:"checkpoint_kind"`
}

// retentionView 是对象所属目录的保留策略概要。
//
// 目录行只存模式，参数是 versioning.DefaultPolicy 的冻结默认值：
// count 回 max_versions；tiered 回分层参数与单对象字节上限。omitempty
// 让两种模式各自只出现属于自己的字段。
type retentionView struct {
	Mode           string `json:"mode"`
	ConflictPolicy string `json:"conflict_policy"`
	MaxVersions    int    `json:"max_versions,omitempty"`
	Recent         int    `json:"recent,omitempty"`
	TenMinute      int    `json:"ten_minute,omitempty"`
	Hourly         int    `json:"hourly,omitempty"`
	Daily          int    `json:"daily,omitempty"`
	MaxBytes       int64  `json:"max_bytes,omitempty"`
}

// newRetentionView 从目录行构建策略概要；目录为空（对象不在任何目录下）
// 按默认值 count / keep_both 回显。
func newRetentionView(folder metadata.Folder) retentionView {
	mode := folder.VersionRetention
	if mode == "" {
		mode = versioning.ModeCount
	}
	conflict := folder.ConflictPolicy
	if conflict == "" {
		conflict = metadata.ConflictPolicyKeepBoth
	}
	policy := versioning.DefaultPolicy(mode)
	v := retentionView{Mode: mode, ConflictPolicy: conflict}
	if mode == versioning.ModeCount {
		v.MaxVersions = policy.MaxVersions
		return v
	}
	v.Recent = policy.Recent
	v.TenMinute = policy.TenMinute
	v.Hourly = policy.Hourly
	v.Daily = policy.Daily
	v.MaxBytes = policy.MaxBytes
	return v
}

// versionsResponse 是 GET /api/v1/objects/{id}/versions 的响应体。
//
// retained_limit 返回当前生效的保留数：客户端据此告诉用户「比这更早的版本
// 已经取不回来了」，避免用户点回滚时才拿到 404。
type versionsResponse struct {
	ObjectID         string            `json:"object_id"`
	CurrentVersionID string            `json:"current_version_id"`
	RetainedLimit    int               `json:"retained_limit"`
	Retention        retentionView     `json:"retention"`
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

	// retention 概要从对象所属目录读；对象不在任何目录（或目录已被删）时
	// 按默认值回显，旧数据照常可用。
	retention := newRetentionView(metadata.Folder{})
	if obj.FolderID != "" {
		if folder, err := svc.GetFolder(r.Context(), id.Principal, obj.FolderID); err == nil {
			retention = newRetentionView(folder)
		}
	}

	out := versionsResponse{
		ObjectID:         obj.ID,
		CurrentVersionID: obj.CurrentVersionID,
		RetainedLimit:    metadata.DefaultVersionsToKeep,
		Retention:        retention,
		Versions:         make([]versionListView, 0, len(versions)),
	}
	for _, v := range versions {
		view := versionListView{
			ID:             v.ID,
			Size:           v.Size,
			ContentHash:    v.ContentHash,
			DeviceID:       v.DeviceID,
			CreatedAt:      formatTime(v.CreatedAt),
			IsCurrent:      v.ID == obj.CurrentVersionID,
			Pinned:         v.Pinned,
			CheckpointKind: v.CheckpointKind,
		}
		if !v.PinExpiresAt.IsZero() {
			view.PinExpiresAt = formatTime(v.PinExpiresAt)
		}
		if view.CheckpointKind == "" {
			view.CheckpointKind = versioning.CheckpointRecent
		}
		out.Versions = append(out.Versions, view)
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
// previous_version_id（P0-3.1）是恢复前的 current_version_id：撤销 = 客户端
// 再调一次本端点、version_id 传它；恢复前的版本已被服务端固定为 pre_restore，
// 7 天内不会被裁剪。旧客户端忽略该字段仍可工作。
type rollbackResponse struct {
	Object            objectView `json:"object"`
	RestoredFrom      string     `json:"restored_from"`
	PreviousVersionID string     `json:"previous_version_id"`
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

	obj, prevID, err := svc.RestoreVersion(r.Context(), id.Principal, objectID, versionID, id.Device.ID, time.Now())
	if err != nil {
		s.writeMetadataError(w, err, "对象")
		return
	}

	writeJSON(w, http.StatusOK, rollbackResponse{
		Object:            newObjectView(obj),
		RestoredFrom:      versionID,
		PreviousVersionID: prevID,
	})
}

// pinRequest 是 POST /api/v1/versions/{version_id}/pin 的请求体。
//
// pinned 用指针是为了区分「没传」与「false」：省略 pinned 的请求体是拼错，
// 静默当成 false 会让用户以为固定成功了。
type pinRequest struct {
	Pinned    *bool  `json:"pinned"`
	ExpiresAt string `json:"expires_at"`
}

// pinResponse 是 pin 端点的响应体。
type pinResponse struct {
	Version versionListView `json:"version"`
}

// handlePinVersion 处理 POST /api/v1/versions/{version_id}/pin（受保护）。
//
// device_id 取自令牌：固定 / 取消固定也是一次变更，必须可追溯到
// 「哪台设备在什么时候固定了哪一版」。
func (s *Server) handlePinVersion(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	id, svc, ok := s.metadataContext(w, r)
	if !ok {
		return
	}

	versionID := strings.TrimSpace(r.PathValue("version_id"))
	if versionID == "" {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "路径缺少版本 ID"))
		return
	}

	var req pinRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidPinRequest,
			"请求体必须是 JSON，含 pinned（必填布尔）与可选 expires_at"))
		return
	}
	if req.Pinned == nil {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidPinRequest,
			"pinned 必填：true 固定，false 取消固定"))
		return
	}

	var expires *time.Time
	if raw := strings.TrimSpace(req.ExpiresAt); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidPinRequest,
				"expires_at 必须是 RFC 3339 格式，例如 2026-12-27T00:00:00Z"))
			return
		}
		expires = &t
	}

	ver, err := svc.PinVersion(r.Context(), id.Principal, versionID, *req.Pinned, expires, id.Device.ID, time.Now())
	if err != nil {
		s.writeMetadataError(w, err, "版本")
		return
	}

	view := versionListView{
		ID:             ver.ID,
		Size:           ver.Size,
		ContentHash:    ver.ContentHash,
		DeviceID:       ver.DeviceID,
		CreatedAt:      formatTime(ver.CreatedAt),
		Pinned:         ver.Pinned,
		CheckpointKind: ver.CheckpointKind,
	}
	if !ver.PinExpiresAt.IsZero() {
		view.PinExpiresAt = formatTime(ver.PinExpiresAt)
	}
	writeJSON(w, http.StatusOK, pinResponse{Version: view})
}
