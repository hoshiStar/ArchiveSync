// 本文件实现设备指令队列的 HTTP 端点（P1-2.1，契约 §4.5）。
//
// 七个端点（全部挂 requireAuth，路由在 server.go routes() 里按 cmdSvc 是否
// 装配注册，未装配时整组端点不存在，旧客户端与其他部署形态无感知）：
//
//	POST /api/v1/commands                       发起指令（4.5.3）
//	GET  /api/v1/commands?role=&since=&limit=   按角色游标拉取（4.5.4）
//	GET  /api/v1/commands/{id}                  指令详情（4.5.5）
//	POST /api/v1/commands/{id}/accept           接受（4.5.6，租约服务端判定）
//	POST /api/v1/commands/{id}/complete         完成（4.5.7）
//	POST /api/v1/commands/{id}/fail             失败（4.5.8，error_code 枚举校验）
//	POST /api/v1/commands/{id}/cancel           取消（4.5.9，仅 queued）
//
// handler 只做三件事：取身份（令牌设备）、把 HTTP 错误映射到契约 §4.5 的错误码、
// 把 store 的指令行转成对外视图。状态迁移、租约、惰性过期、越权判定全在
// internal/metadata 的指令 store（command_store.go）里，哨兵错误到这里映射状态码。
package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"archivesync/server/internal/metadata"
)

// 指令队列专属错误码（契约 §5 已登记；沿用既有码不重复定义：
// invalid_request / not_found / version_pruned / object_in_recycle_bin /
// method_not_allowed / unauthorized 复用 auth.go 与 metadata.go 的常量）。
const (
	errCodeTargetDeviceRevoked  = "target_device_revoked"
	errCodeTargetNotCapable     = "target_not_capable"
	errCodeInvalidPayload       = "invalid_payload"
	errCodeForbiddenDevice      = "forbidden_device"
	errCodeCommandNotActionable = "command_not_actionable"
)

// CommandService 是 api 包对指令队列服务的最小依赖，由 *metadata.DB 满足。
//
// 拆成接口与 DBProbe 同理：handler 单测可以不建真库。RevokeDeviceAndCancelCommands
// 放在这里而不是 DeviceService，因为「撤销设备 + 联动取消指令」必须是同一个
// 事务（契约 4.5.2），只有同时持有两张表的指令 store 能提供；设备服务单独
// 调 Revoke 会把这件事拆成两个事务。
type CommandService interface {
	// CreateCommand 校验并写入一条 queued 指令（4.5.3 的校验顺序在 store 内冻结）。
	CreateCommand(ctx context.Context, sourceDeviceID, targetDeviceID, commandType string, payload metadata.CommandPayload, now time.Time) (metadata.Command, error)
	// ListCommandsByRole 按角色游标拉取（seq > since，seq 升序），返回该角色全部
	// 状态指令与该角色 latest_seq；拉取前先惰性过期。
	ListCommandsByRole(ctx context.Context, role, deviceID string, since int64, limit int, now time.Time) ([]metadata.Command, int64, error)
	// GetCommand 读单条指令并做 source/target 可见性校验。
	GetCommand(ctx context.Context, id, deviceID string, now time.Time) (metadata.Command, error)
	// AcceptCommand 由 target 接手：queued → running，租约语义见 4.5.6。
	AcceptCommand(ctx context.Context, id, deviceID string, now time.Time) (metadata.Command, error)
	// CompleteCommand 由 target 回执成功：running → done。
	CompleteCommand(ctx context.Context, id, deviceID string, result metadata.CommandResult, now time.Time) (metadata.Command, error)
	// FailCommand 由 target 回执失败：running → failed，error_code 枚举校验。
	FailCommand(ctx context.Context, id, deviceID string, errorCode string, now time.Time) (metadata.Command, error)
	// CancelCommand 由 source 取消：仅 queued。
	CancelCommand(ctx context.Context, id, deviceID string, now time.Time) (metadata.Command, error)
	// RevokeDeviceAndCancelCommands 在同一事务里撤销设备（devices.revoked_at +
	// 名下会话令牌吊销）并联动取消其 queued 指令（4.5.2）。错误口径与
	// device.Service.Revoke 一致：device.ErrNotFound / device.ErrAlreadyRevoked。
	RevokeDeviceAndCancelCommands(ctx context.Context, userID, id string, at time.Time) (int, error)
}

// commandView 是指令的对外视图（4.5.4 第 2 条：同时是创建、详情与四个动作
// 端点的响应体）。空值一律 omitempty：result / error_code / accepted_at /
// finished_at 为空时字段不出现，不输出 null。时间 RFC 3339 UTC，与 §4.4
// 版本视图同口径（formatTime）。
type commandView struct {
	Seq            int64                   `json:"seq"`
	ID             string                  `json:"id"`
	SourceDeviceID string                  `json:"source_device_id"`
	TargetDeviceID string                  `json:"target_device_id"`
	Type           string                  `json:"type"`
	Status         string                  `json:"status"`
	Payload        metadata.CommandPayload `json:"payload"`
	Result         *metadata.CommandResult `json:"result,omitempty"`
	ErrorCode      string                  `json:"error_code,omitempty"`
	CreatedAt      string                  `json:"created_at"`
	AcceptedAt     string                  `json:"accepted_at,omitempty"`
	FinishedAt     string                  `json:"finished_at,omitempty"`
	ExpiresAt      string                  `json:"expires_at"`
}

// newCommandView 把 store 的指令行转成对外视图。user_id 不回显（同用户）。
func newCommandView(c metadata.Command) commandView {
	return commandView{
		Seq:            c.Seq,
		ID:             c.ID,
		SourceDeviceID: c.SourceDeviceID,
		TargetDeviceID: c.TargetDeviceID,
		Type:           c.Type,
		Status:         c.Status,
		Payload:        c.Payload,
		Result:         c.Result,
		ErrorCode:      c.ErrorCode,
		CreatedAt:      formatTime(c.CreatedAt),
		AcceptedAt:     formatTime(c.AcceptedAt),
		FinishedAt:     formatTime(c.FinishedAt),
		ExpiresAt:      formatTime(c.ExpiresAt),
	}
}

// commandsListResponse 是 GET /commands 的响应体（与 changelog 响应同构）。
type commandsListResponse struct {
	Since     int64         `json:"since"`
	LatestSeq int64         `json:"latest_seq"`
	Limit     int           `json:"limit"`
	Commands  []commandView `json:"commands"`
}

// createCommandRequest 是 POST /commands 的请求体（snake_case，与表列名一致）。
type createCommandRequest struct {
	TargetDeviceID string                  `json:"target_device_id"`
	Type           string                  `json:"type"`
	Payload        metadata.CommandPayload `json:"payload"`
}

// completeCommandRequest 是 POST .../complete 的请求体。
type completeCommandRequest struct {
	Result metadata.CommandResult `json:"result"`
}

// failCommandRequest 是 POST .../fail 的请求体。
type failCommandRequest struct {
	ErrorCode string `json:"error_code"`
}

// handleCommands 处理 /api/v1/commands：POST 发起（4.5.3）、GET 按角色拉取（4.5.4）。
func (s *Server) handleCommands(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPost, http.MethodGet) {
		return
	}
	switch r.Method {
	case http.MethodPost:
		s.handleCreateCommand(w, r)
	case http.MethodGet:
		s.handleListCommands(w, r)
	}
}

// handleCreateCommand 处理 POST /api/v1/commands（4.5.3）。
//
// source 一律取令牌设备（不接受请求体自报，与上传 / 元数据端点同口径）。
// 校验顺序与错误码由 store 冻结，这里只做哨兵 → HTTP 的映射：
//
//	ErrNotFound（target 不存在 / 跨用户）→ 404 not_found
//	ErrTargetRevoked                    → 400 target_device_revoked
//	ErrInvalidInput（target=source、类型、payload 结构）→ 400 invalid_payload
//	ErrTargetNotCapable                 → 400 target_not_capable
//	ErrObjectNotFound                   → 404 not_found
//	ErrObjectTombstoned                 → 409 object_in_recycle_bin
//	ErrVersionNotFound                  → 404 version_pruned
func (s *Server) handleCreateCommand(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errorBody(errCodeUnauthorized, "令牌无效或已失效"))
		return
	}
	if s.cmdSvc == nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "指令服务未初始化"))
		return
	}

	var req createCommandRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
			"请求体必须是 JSON，且只含 target_device_id、type、payload 三个字段"))
		return
	}

	cmd, err := s.cmdSvc.CreateCommand(r.Context(), id.Device.ID, req.TargetDeviceID, req.Type, req.Payload, time.Now())
	if err != nil {
		switch {
		case errors.Is(err, metadata.ErrNotFound):
			writeJSON(w, http.StatusNotFound, errorBody(errCodeNotFound, "目标设备不存在"))
		case errors.Is(err, metadata.ErrTargetRevoked):
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeTargetDeviceRevoked, "目标设备已被撤销"))
		case errors.Is(err, metadata.ErrInvalidInput):
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidPayload, "指令类型或参数不合法（target 不能是发起设备本身）"))
		case errors.Is(err, metadata.ErrTargetNotCapable):
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeTargetNotCapable, "目标设备不具备执行能力（iOS 设备只能发起，不能执行）"))
		case errors.Is(err, metadata.ErrObjectNotFound):
			writeJSON(w, http.StatusNotFound, errorBody(errCodeNotFound, "对象不存在"))
		case errors.Is(err, metadata.ErrObjectTombstoned):
			writeJSON(w, http.StatusConflict, errorBody(errCodeObjectInRecycleBin, "对象在回收站里"))
		case errors.Is(err, metadata.ErrVersionNotFound):
			writeJSON(w, http.StatusNotFound, errorBody(errCodeVersionPruned, "版本不存在或已被裁剪"))
		default:
			writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
		}
		return
	}

	writeJSON(w, http.StatusOK, newCommandView(cmd))
}

// handleListCommands 处理 GET /api/v1/commands?role=target|source&since=<seq>&limit=（4.5.4）。
//
// 参数口径与 GET /changelog 一致：since / limit 缺省有默认值，给了但不合法
// （非数字、负数、limit 非正）→ 400 invalid_request；role 只接受 target / source。
// limit 回显实际生效值（默认 100，超上限截到 500）。
func (s *Server) handleListCommands(w http.ResponseWriter, r *http.Request) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errorBody(errCodeUnauthorized, "令牌无效或已失效"))
		return
	}
	if s.cmdSvc == nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "指令服务未初始化"))
		return
	}

	q := r.URL.Query()

	role := strings.TrimSpace(q.Get("role"))
	if role != metadata.CommandRoleTarget && role != metadata.CommandRoleSource {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
			"role 必须是 target 或 source"))
		return
	}

	var since int64
	if raw := strings.TrimSpace(q.Get("since")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
				"since 必须是非负整数（指令序号）"))
			return
		}
		since = v
	}

	limit := 0
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
				"limit 必须是正整数"))
			return
		}
		limit = v
	}

	cmds, latest, err := s.cmdSvc.ListCommandsByRole(r.Context(), role, id.Device.ID, since, limit, time.Now())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
		return
	}

	effectiveLimit := limit
	if effectiveLimit <= 0 {
		effectiveLimit = metadata.DefaultChangeLimit
	}
	if effectiveLimit > metadata.MaxChangeLimit {
		effectiveLimit = metadata.MaxChangeLimit
	}

	out := commandsListResponse{
		Since:     since,
		LatestSeq: latest,
		Limit:     effectiveLimit,
		Commands:  make([]commandView, 0, len(cmds)),
	}
	for _, c := range cmds {
		out.Commands = append(out.Commands, newCommandView(c))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleGetCommand 处理 GET /api/v1/commands/{id}（4.5.5）。
func (s *Server) handleGetCommand(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errorBody(errCodeUnauthorized, "令牌无效或已失效"))
		return
	}
	if s.cmdSvc == nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "指令服务未初始化"))
		return
	}

	cmd, err := s.cmdSvc.GetCommand(r.Context(), r.PathValue("id"), id.Device.ID, time.Now())
	if err != nil {
		s.writeCommandActionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newCommandView(cmd))
}

// handleAcceptCommand 处理 POST /api/v1/commands/{id}/accept（4.5.6）。
//
// 无请求体；租约判定（幂等 / 超时重新接手）全在服务端，客户端不参与。
func (s *Server) handleAcceptCommand(w http.ResponseWriter, r *http.Request) {
	s.handleCommandAction(w, r, func(svc CommandService, id, deviceID string, now time.Time) (metadata.Command, error) {
		return svc.AcceptCommand(r.Context(), id, deviceID, now)
	})
}

// handleCompleteCommand 处理 POST /api/v1/commands/{id}/complete（4.5.7）。
func (s *Server) handleCompleteCommand(w http.ResponseWriter, r *http.Request) {
	var req completeCommandRequest
	s.handleCommandActionWithBody(w, r, &req, func(svc CommandService, id, deviceID string, now time.Time) (metadata.Command, error) {
		return svc.CompleteCommand(r.Context(), id, deviceID, req.Result, now)
	})
}

// handleFailCommand 处理 POST /api/v1/commands/{id}/fail（4.5.8）。
func (s *Server) handleFailCommand(w http.ResponseWriter, r *http.Request) {
	var req failCommandRequest
	s.handleCommandActionWithBody(w, r, &req, func(svc CommandService, id, deviceID string, now time.Time) (metadata.Command, error) {
		return svc.FailCommand(r.Context(), id, deviceID, req.ErrorCode, now)
	})
}

// handleCancelCommand 处理 POST /api/v1/commands/{id}/cancel（4.5.9）。无请求体。
func (s *Server) handleCancelCommand(w http.ResponseWriter, r *http.Request) {
	s.handleCommandAction(w, r, func(svc CommandService, id, deviceID string, now time.Time) (metadata.Command, error) {
		return svc.CancelCommand(r.Context(), id, deviceID, now)
	})
}

// handleCommandAction 是 accept / cancel（无请求体动作）的共用骨架。
func (s *Server) handleCommandAction(
	w http.ResponseWriter, r *http.Request,
	call func(svc CommandService, id, deviceID string, now time.Time) (metadata.Command, error),
) {
	s.handleCommandActionWithBody(w, r, nil, call)
}

// handleCommandActionWithBody 是四个动作端点的共用骨架：
// 方法校验（仅 POST）→ 身份 → 可选请求体解码 → 调服务 → 统一错误映射。
//
// accept / cancel 不解码请求体（契约没有为它们定义 body；发什么都被忽略），
// complete / fail 的 body 由调用方给出 dst 解码，非法 JSON / 未知字段 →
// 400 invalid_request（4.5.10）。
func (s *Server) handleCommandActionWithBody(
	w http.ResponseWriter, r *http.Request,
	dst any,
	call func(svc CommandService, id, deviceID string, now time.Time) (metadata.Command, error),
) {
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errorBody(errCodeUnauthorized, "令牌无效或已失效"))
		return
	}
	if s.cmdSvc == nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "指令服务未初始化"))
		return
	}

	if dst != nil {
		if err := decodeJSON(r, dst); err != nil {
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
				"请求体必须是 JSON，且字段名正确"))
			return
		}
	}

	cmd, err := call(s.cmdSvc, r.PathValue("id"), id.Device.ID, time.Now())
	if err != nil {
		s.writeCommandActionError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, newCommandView(cmd))
}

// writeCommandActionError 把动作端点与详情的错误哨兵映射到契约 4.5.10 的
// 状态码与错误码：
//
//	ErrNotFound      → 404 not_found
//	ErrForbidden     → 403 forbidden_device
//	ErrNotActionable → 409 command_not_actionable（ErrLeaseActive 包含在内，
//	                   成因仍是「状态不允许该动作」）
//	ErrInvalidInput  → 400 invalid_request（fail 的 error_code 枚举校验）
func (s *Server) writeCommandActionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, metadata.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errorBody(errCodeNotFound, "指令不存在"))
	case errors.Is(err, metadata.ErrForbidden):
		writeJSON(w, http.StatusForbidden, errorBody(errCodeForbiddenDevice, "该设备无权操作这条指令"))
	case errors.Is(err, metadata.ErrNotActionable):
		writeJSON(w, http.StatusConflict, errorBody(errCodeCommandNotActionable, "指令当前状态不允许该操作"))
	case errors.Is(err, metadata.ErrInvalidInput):
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
			"error_code 必须是 game_running / file_locked / disk_full / download_failed / version_pruned / unknown"))
	default:
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
	}
}
