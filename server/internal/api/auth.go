// 本文件实现设备认证相关的 HTTP 端点与认证中间件。
//
// 端点清单（任务 #3 的对外契约）：
//
//	POST   /api/v1/pairing/request   签发一次性配对码（无需认证）
//	POST   /api/v1/pairing/verify    用配对码换会话令牌（无需认证）
//	GET    /api/v1/devices           列出本用户的设备（受保护）
//	DELETE /api/v1/devices/{id}      撤销设备（受保护）
//
// 除 pairing/request 与 pairing/verify 之外，所有 /api/v1 端点都经过 requireAuth。
package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"archivesync/server/internal/auth"
	"archivesync/server/internal/device"
)

// 错误码常量。这些字符串是对外契约，客户端靠它做分支，不要随手改。
const (
	errCodeInvalidRequest = "invalid_request"
	errCodeInvalidCode    = "invalid_pairing_code"
	errCodeExpiredCode    = "pairing_code_expired"
	errCodeUnauthorized   = "unauthorized"
	errCodeNotFound       = "not_found"
	errCodeInternal       = "internal_error"
)

// AuthService 是 api 包对认证服务的最小依赖，由 auth.Service 满足。
type AuthService interface {
	// RequestPairing 签发配对码，返回落库记录与明文（明文只出现这一次）。
	RequestPairing(ctx context.Context) (auth.PairingCode, string, error)
	// VerifyPairing 核销配对码并签发会话令牌，返回明文令牌。
	VerifyPairing(ctx context.Context, rawCode, deviceName, platform, fingerprint string) (auth.SessionToken, device.Device, string, error)
	// Authenticate 校验 Bearer 令牌明文。
	Authenticate(ctx context.Context, plainToken string) (auth.SessionToken, device.Device, error)
}

// DeviceService 是 api 包对设备服务的最小依赖，由 device.Service 满足。
type DeviceService interface {
	List(ctx context.Context, userID string, includeRevoked bool) ([]device.Device, error)
	Revoke(ctx context.Context, userID, id string, at time.Time) error
	// Touch 刷新设备最后活动时间；失败不影响认证结论，调用方忽略错误。
	Touch(ctx context.Context, id string, at time.Time) error
}

// authContextKey 是放认证结果的 context key 类型。
//
// 用私有类型而不是字符串，避免和其他包塞进 context 的值撞键。
type authContextKey struct{}

// identity 是认证通过后挂在请求 context 上的身份信息。
type identity struct {
	Token     auth.SessionToken
	Device    device.Device
	Principal string // 用户 ID
}

// identityFrom 从请求 context 取出认证身份。未认证时返回零值，第二返回值为 false。
func identityFrom(ctx context.Context) (identity, bool) {
	v, ok := ctx.Value(authContextKey{}).(identity)
	return v, ok
}

// requireAuth 包装受保护端点：从 Authorization: Bearer 取令牌并校验。
//
// 三种失效情况（不存在/已过期/已撤销）对外一律回同一个 401 响应体与错误码，
// 不区分原因——区分它等于告诉攻击者「这个令牌曾经存在」。
// 内部错误只回 500 与固定文案，绝不把 err.Error() 写进响应。
func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.authSvc == nil {
			// 没装配认证服务说明服务端配置有问题，属于内部错误而非客户端未认证。
			writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "认证服务未初始化"))
			return
		}

		token, ok := bearerToken(r)
		if !ok {
			w.Header().Set("WWW-Authenticate", `Bearer realm="archivesync"`)
			writeJSON(w, http.StatusUnauthorized, errorBody(errCodeUnauthorized, "缺少 Bearer 令牌"))
			return
		}

		tok, dev, err := s.authSvc.Authenticate(r.Context(), token)
		if err != nil {
			switch {
			case errors.Is(err, auth.ErrTokenNotFound),
				errors.Is(err, auth.ErrTokenExpired),
				errors.Is(err, auth.ErrTokenRevoked):
				w.Header().Set("WWW-Authenticate", `Bearer realm="archivesync", error="invalid_token"`)
				writeJSON(w, http.StatusUnauthorized, errorBody(errCodeUnauthorized, "令牌无效或已失效"))
			default:
				writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
			}
			return
		}

		// 回写最后活动时间：节流窗口内不重复写库；Touch 失败不改变认证结论。
		if s.devSvc != nil && shouldTouchDevice(dev, time.Now()) {
			_ = s.devSvc.Touch(r.Context(), dev.ID, time.Now())
		}

		ctx := context.WithValue(r.Context(), authContextKey{}, identity{
			Token:     tok,
			Device:    dev,
			Principal: tok.UserID,
		})
		next(w, r.WithContext(ctx))
	}
}

// bearerToken 从 Authorization 头取出 Bearer 令牌。
//
// 方案名大小写不敏感（RFC 7235：auth-scheme 是 case-insensitive），
// 所以同时接受 "Bearer" 与 "bearer"。
func bearerToken(r *http.Request) (string, bool) {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if h == "" {
		return "", false
	}
	const prefix = "bearer "
	if len(h) <= len(prefix) || !strings.EqualFold(h[:len(prefix)], prefix) {
		return "", false
	}
	token := strings.TrimSpace(h[len(prefix):])
	if token == "" {
		return "", false
	}
	return token, true
}

// deviceTouchInterval 是活动时间回写的节流窗口：窗口内重复请求不重复写库。
const deviceTouchInterval = time.Minute

// shouldTouchDevice 判断是否需要回写活动时间：首次见到，或距上次活动已超过节流窗口。
func shouldTouchDevice(dev device.Device, now time.Time) bool {
	if dev.LastSeenAt.IsZero() {
		return true
	}
	return now.Sub(dev.LastSeenAt) >= deviceTouchInterval
}

// errorBody 是统一的错误响应体。
//
// 只放稳定的错误码与给人看的短句，不放内部错误原文、不放堆栈、不放 SQL。
func errorBody(code, message string) map[string]string {
	return map[string]string{"error": code, "message": message}
}

// pairingRequestResponse 是 POST /api/v1/pairing/request 的响应体。
//
// Code 是配对码明文，只在这一次响应里出现，服务端库里只有它的 SHA-256。
type pairingRequestResponse struct {
	Code             string `json:"code"`
	ExpiresAt        string `json:"expires_at"`
	ExpiresInSeconds int64  `json:"expires_in_seconds"`
	Note             string `json:"note"`
}

// deviceView 是对外的设备表示。
type deviceView struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Platform    string `json:"platform"`
	CreatedAt   string `json:"created_at"`
	LastSeenAt  string `json:"last_seen_at,omitempty"`
	RevokedAt   string `json:"revoked_at,omitempty"`
	Revoked     bool   `json:"revoked"`
}

// newDeviceView 把内部结构转成对外 JSON。
func newDeviceView(d device.Device) deviceView {
	v := deviceView{
		ID:          d.ID,
		DisplayName: d.DisplayName,
		Platform:    d.Platform,
		CreatedAt:   formatTime(d.CreatedAt),
		Revoked:     d.Revoked(),
	}
	if !d.LastSeenAt.IsZero() {
		v.LastSeenAt = formatTime(d.LastSeenAt)
	}
	if !d.RevokedAt.IsZero() {
		v.RevokedAt = formatTime(d.RevokedAt)
	}
	return v
}

// pairingVerifyResponse 是 POST /api/v1/pairing/verify 的响应体。
//
// Token 是会话令牌明文，只在这里出现一次；客户端应存进 Keychain。
type pairingVerifyResponse struct {
	Token     string     `json:"token"`
	TokenType string     `json:"token_type"`
	ExpiresAt string     `json:"expires_at"`
	Device    deviceView `json:"device"`
}

// allowMethod 校验请求方法，不匹配时写 405 与 Allow 头并返回 false。
//
// 路由用的是「路径 + 方法在 handler 里判断」而不是 ServeMux 的
// "POST /path" 模式，因为方法不匹配时要给出可读的 JSON 错误体与 Allow 头，
// 而这在 handler 外面统一处理更清楚。
func allowMethod(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	for _, m := range methods {
		if r.Method == m {
			return true
		}
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	writeJSON(w, http.StatusMethodNotAllowed, errorBody("method_not_allowed", "该端点只接受 "+strings.Join(methods, "/")))
	return false
}

// handlePairingRequest 处理 POST /api/v1/pairing/request。
func (s *Server) handlePairingRequest(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	// 限流放在方法检查之后：方法不对的请求先拿到 405 与 Allow 头，
	// 不该被计一次数、也不该变成 429（客户端会更困惑）。
	if limitedByRate(w, r, s.pairingLimits.request, "生成配对码") {
		return
	}
	if s.authSvc == nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "认证服务未初始化"))
		return
	}
	rec, code, err := s.authSvc.RequestPairing(r.Context())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
		return
	}
	ttl := time.Until(rec.ExpiresAt)
	if ttl < 0 {
		ttl = 0
	}
	writeJSON(w, http.StatusOK, pairingRequestResponse{
		Code:             code,
		ExpiresAt:        formatTime(rec.ExpiresAt),
		ExpiresInSeconds: int64(ttl.Round(time.Second).Seconds()),
		Note:             "该配对码只能使用一次，请立即在客户端输入。",
	})
}

// pairingVerifyRequest 是 POST /api/v1/pairing/verify 的请求体。
type pairingVerifyRequest struct {
	Code        string `json:"code"`
	Device      string `json:"device_name"`
	Platform    string `json:"platform"`
	Fingerprint string `json:"device_fingerprint"`
}

// handlePairingVerify 处理 POST /api/v1/pairing/verify。
//
// 成功返回 200 + 令牌明文；配对码格式错/不存在/已被用过返回 401；
// 已过期返回 401 但用不同错误码，便于客户端提示「重新生成配对码」；
// 请求体不合法返回 400。
func (s *Server) handlePairingVerify(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	// 限流必须在核销配对码之前：这是唯一一个「拿猜测换令牌」的入口，
	// 不在这里挡，8 位码就只剩一次性这一层防护。
	if limitedByRate(w, r, s.pairingLimits.verify, "校验配对码") {
		return
	}
	if s.authSvc == nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "认证服务未初始化"))
		return
	}

	var req pairingVerifyRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "请求体必须是 JSON，且包含 code、device_name、platform 三个字符串字段"))
		return
	}

	tok, dev, plainToken, err := s.authSvc.VerifyPairing(r.Context(), req.Code, req.Device, req.Platform, req.Fingerprint)
	if err != nil {
		switch {
		case errors.Is(err, auth.ErrPairingCodeFormat):
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "配对码必须是 8 位数字"))
		case errors.Is(err, auth.ErrDeviceInfoMissing):
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "设备名称与平台不能为空"))
		case errors.Is(err, auth.ErrFingerprintInvalid):
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "设备指纹不合法或过长"))
		case errors.Is(err, auth.ErrInvalidPairingCode):
			writeJSON(w, http.StatusUnauthorized, errorBody(errCodeInvalidCode, "配对码无效或已被使用"))
		case errors.Is(err, auth.ErrPairingCodeExpired):
			writeJSON(w, http.StatusUnauthorized, errorBody(errCodeExpiredCode, "配对码已过期，请重新生成"))
		default:
			writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
		}
		return
	}

	writeJSON(w, http.StatusOK, pairingVerifyResponse{
		Token:     plainToken,
		TokenType: "Bearer",
		ExpiresAt: formatTime(tok.ExpiresAt),
		Device:    newDeviceView(dev),
	})
}

// devicesResponse 是 GET /api/v1/devices 的响应体。
type devicesResponse struct {
	Devices []deviceView `json:"devices"`
}

// handleListDevices 处理 GET /api/v1/devices（受保护）。
//
// 同时充当「认证中间件是否真的生效」的可观测端点：不带令牌必须 401。
func (s *Server) handleListDevices(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	id, ok := identityFrom(r.Context())
	if !ok {
		// 正常不会走到这里（requireAuth 已经拦过），防御性返回，不泄漏细节。
		writeJSON(w, http.StatusUnauthorized, errorBody(errCodeUnauthorized, "令牌无效或已失效"))
		return
	}
	if s.devSvc == nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "设备服务未初始化"))
		return
	}

	// 默认隐藏已撤销设备；带 ?include_revoked=true 才一并返回归档条目。
	includeRevoked := r.URL.Query().Get("include_revoked") == "true" ||
		r.URL.Query().Get("include_revoked") == "1"
	list, err := s.devSvc.List(r.Context(), id.Principal, includeRevoked)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
		return
	}

	out := devicesResponse{Devices: make([]deviceView, 0, len(list))}
	for _, d := range list {
		out.Devices = append(out.Devices, newDeviceView(d))
	}
	writeJSON(w, http.StatusOK, out)
}

// revokeResponse 是 DELETE /api/v1/devices/{id} 的响应体。
type revokeResponse struct {
	DeviceID       string `json:"device_id"`
	Revoked        bool   `json:"revoked"`
	AlreadyRevoked bool   `json:"already_revoked,omitempty"`
}

// handleRevokeDevice 处理 DELETE /api/v1/devices/{id}（受保护）。
//
// 语义选择：重复撤销同一设备返回 200 + already_revoked=true 而不是 404，
// 因为「撤销」是幂等意图，客户端重试不该被当成错误。
// 设备不存在（或不属于本用户）返回 404，两者不区分，避免用设备 ID 探测存在性。
func (s *Server) handleRevokeDevice(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodDelete) {
		return
	}
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errorBody(errCodeUnauthorized, "令牌无效或已失效"))
		return
	}
	if s.cmdSvc == nil && s.devSvc == nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "设备服务未初始化"))
		return
	}

	deviceID := r.PathValue("id")
	if strings.TrimSpace(deviceID) == "" {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "路径缺少设备 ID"))
		return
	}

	// 撤销与指令联动取消（契约 4.5.2）：指令服务装配时走同事务的
	// RevokeDeviceAndCancelCommands——设备撤销、名下会话令牌吊销、queued 指令
	// 置 canceled 在一个事务里完成，不会暴露「设备已撤销但指令还在排队」的
	// 中间状态；未装配指令服务的旧装配形态仍走 devSvc.Revoke，行为不变。
	var err error
	switch {
	case s.cmdSvc != nil:
		_, err = s.cmdSvc.RevokeDeviceAndCancelCommands(r.Context(), id.Principal, deviceID, time.Now())
	case s.devSvc != nil:
		err = s.devSvc.Revoke(r.Context(), id.Principal, deviceID, time.Now())
	default:
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "设备服务未初始化"))
		return
	}

	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, revokeResponse{DeviceID: deviceID, Revoked: true})
	case errors.Is(err, device.ErrAlreadyRevoked):
		writeJSON(w, http.StatusOK, revokeResponse{DeviceID: deviceID, Revoked: true, AlreadyRevoked: true})
	case errors.Is(err, device.ErrNotFound):
		writeJSON(w, http.StatusNotFound, errorBody(errCodeNotFound, "设备不存在"))
	default:
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
	}
}

// formatTime 把时间格式化成 RFC3339；零值返回空串，配合 omitempty 让字段消失。
func formatTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
