// 本文件是回收站恢复端点的 HTTP 层。
//
// 端点：POST /api/v1/objects/{id}/restore（受 requireAuth 保护）。
// 语义：
//   - 恢复到成功：200 + 恢复后的对象；
//   - 对象不存在或不属于该用户：404 not_found（不区分，防 ID 探测）；
//   - 对象当前不在回收站：409 already_active（客户端手里的状态过期了）。
package api

import (
	"errors"
	"net/http"
	"strings"

	"archivesync/server/internal/metadata"
)

// restoreResponse 是 POST /api/v1/objects/{id}/restore 的响应体。
type restoreResponse struct {
	Object objectView `json:"object"`
}

// lifecycleContext 取出当前身份与生命周期服务；服务未装配时按 500 处理。
func (s *Server) lifecycleContext(w http.ResponseWriter, r *http.Request) (identity, LifecycleService, bool) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errorBody(errCodeUnauthorized, "缺少 Bearer 令牌"))
		return identity{}, nil, false
	}
	if s.lifeSvc == nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
		return identity{}, nil, false
	}
	return id, s.lifeSvc, true
}

// handleRestoreObject 处理 POST /api/v1/objects/{id}/restore（受保护）。
func (s *Server) handleRestoreObject(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	id, svc, ok := s.lifecycleContext(w, r)
	if !ok {
		return
	}

	objectID := strings.TrimSpace(r.PathValue("id"))
	if objectID == "" {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "路径缺少对象 ID"))
		return
	}

	obj, err := svc.Restore(r.Context(), id.Principal, objectID)
	if err != nil {
		writeLifecycleError(w, err, "恢复对象")
		return
	}
	writeJSON(w, http.StatusOK, restoreResponse{Object: newObjectView(obj)})
}

// writeLifecycleError 把生命周期相关的哨兵错误映射成状态码。
//
// 注意 ErrObjectNotTombstoned 与 ErrObjectNotFound 必须分开：
// 前者是 409「对象其实还在」，后者是 404「没这个对象」。两者都回 404 的话，
// 客户端重复点「恢复」只会看到一个像丢文件的错误，无法判断该怎么处置。
func writeLifecycleError(w http.ResponseWriter, err error, subject string) {
	switch {
	case errors.Is(err, metadata.ErrObjectNotFound), errors.Is(err, metadata.ErrFolderNotFound):
		writeJSON(w, http.StatusNotFound, errorBody(errCodeNotFound, subject+"不存在"))
	case errors.Is(err, metadata.ErrObjectNotTombstoned):
		writeJSON(w, http.StatusConflict, errorBody(errCodeAlreadyActive, "该对象当前不在回收站，无需恢复"))
	case errors.Is(err, metadata.ErrInvalidInput):
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "请求字段不完整或取值越界"))
	default:
		// 默认分支不带 err.Error()：里面可能含 SQL 片段或磁盘路径。
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
	}
}
