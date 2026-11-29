package api

// 遥测端点（P2-A1，契约 §4.8，拍板 a：服务端本地聚合，客户端默认关）。
//
// 两个端点都要求认证（令牌即设备身份，device_id 从令牌取，客户端自报无效）：
//   - POST /api/v1/telemetry/events：批量上报（≤100 条/批），202 Accepted；
//   - GET  /api/v1/telemetry/summary?days=30：本地聚合看板数据。

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"archivesync/server/internal/metadata"
)

// maxTelemetryBatch 是单批事件上限；超限 400（防呆不防恶：单用户自建场景）。
const maxTelemetryBatch = 100

// telemetryService 承载遥测端点对元数据库的依赖（仿 UploadsService 手法）。
type telemetryService struct {
	db *metadata.DB
}

// NewTelemetryService 构造遥测服务。
func NewTelemetryService(db *metadata.DB) *TelemetryService {
	return &TelemetryService{db: db}
}

// TelemetryService 是对外暴露的服务句柄（main 装配用）。
type TelemetryService = telemetryService

// handleTelemetryEvents 处理 POST /api/v1/telemetry/events。
func (s *Server) handleTelemetryEvents(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errorBody(errCodeUnauthorized, "缺少认证身份"))
		return
	}
	if s.teleSvc == nil {
		writeJSON(w, http.StatusNotFound, errorBody("not_found", "遥测服务未装配"))
		return
	}

	var req struct {
		Events []struct {
			Name       string         `json:"name"`
			Platform   string         `json:"platform"`
			AppVersion string         `json:"app_version"`
			Fields     map[string]any `json:"fields"`
		} `json:"events"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
			"请求体必须是 JSON：{events: [{name, platform, app_version, fields}]}"))
		return
	}
	if len(req.Events) == 0 {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "events 不能为空"))
		return
	}
	if len(req.Events) > maxTelemetryBatch {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
			"单批事件最多 "+strconv.Itoa(maxTelemetryBatch)+" 条"))
		return
	}

	evs := make([]metadata.TelemetryEventIn, 0, len(req.Events))
	for _, e := range req.Events {
		evs = append(evs, metadata.TelemetryEventIn{
			Name:       e.Name,
			Platform:   e.Platform,
			AppVersion: e.AppVersion,
			Fields:     e.Fields,
		})
	}
	n, err := s.teleSvc.db.AppendTelemetryEvents(r.Context(), id.Principal, id.Device.ID, evs, time.Now())
	if err != nil {
		var rejected *metadata.TelemetryAppendError
		if errors.As(err, &rejected) {
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, rejected.Error()))
			return
		}
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"accepted": n})
}

// handleTelemetrySummary 处理 GET /api/v1/telemetry/summary?days=30。
func (s *Server) handleTelemetrySummary(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errorBody(errCodeUnauthorized, "缺少认证身份"))
		return
	}
	if s.teleSvc == nil {
		writeJSON(w, http.StatusNotFound, errorBody("not_found", "遥测服务未装配"))
		return
	}
	days := parseDaysParam(r, 30)
	if days <= 0 || days > 365 {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "days 取值范围 1–365"))
		return
	}
	rows, err := s.teleSvc.db.TelemetrySummary(r.Context(), id.Principal, time.Now().AddDate(0, 0, -days))
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"days": days, "summary": rows})
}

// parseDaysParam 读 ?days=，缺省给 def。
func parseDaysParam(r *http.Request, def int) int {
	raw := r.URL.Query().Get("days")
	if raw == "" {
		return def
	}
	n := 0
	for _, c := range raw {
		if c < '0' || c > '9' {
			return -1
		}
		n = n*10 + int(c-'0')
		if n > 100000 {
			return -1
		}
	}
	if n == 0 {
		return -1
	}
	return n
}
