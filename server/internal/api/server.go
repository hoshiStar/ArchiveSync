// Package api 组装 HTTP 路由并处理请求。
//
// MVP 只用标准库 net/http（设计文档第 3 节第 74 行：URLSession + HTTPS；
// 服务端用 Go REST API）。本任务只搭骨架，具体端点由后续里程碑补齐。
package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

// HealthStatus 是 /healthz 的响应体。
//
// 字段是对外契约，客户端与部署脚本会读它，改字段要同步改文档。
type HealthStatus struct {
	Status   string `json:"status"`           // 固定 "ok"，异常时由调用方决定语义
	Version  string `json:"version"`          // 服务端语义版本
	DataDir  string `json:"data_dir"`         // 元数据库所在目录，便于运维确认挂对了盘
	Database string `json:"database"`         // "ok" 或具体错误
	Time     string `json:"time"`             // RFC3339，便于确认响应不是缓存
	Uptime   string `json:"uptime,omitempty"` // 进程已运行时长
}

// DBProbe 是 api 包对元数据存储的最小依赖。
//
// 用接口而不是直接引用 *metadata.DB，是为了让 handler 单测不需要真建库。
type DBProbe interface {
	// PingContext 用于探活。超时由调用方给的 ctx 控制。
	// 用 PingContext 而不是 Ping，是为了让 handler 能对「数据库卡住」也设上限；
	// *sql.DB 直接满足这个签名。
	PingContext(ctx context.Context) error
	// Path 返回数据库文件路径，写进 /healthz 便于诊断。
	Path() string
}

// Server 持有 HTTP 层需要的依赖。
type Server struct {
	db        DBProbe
	dataDir   string
	version   string
	startedAt time.Time
	mux       *http.ServeMux
	authSvc   AuthService
	devSvc    DeviceService
	metaSvc   MetadataService
	upSvc     UploadsService
	downSvc   DownloadService
	lifeSvc   LifecycleService
	// teleSvc 是遥测服务（P2-A1）。为 nil 时两个遥测端点不注册（装配按需）。
	teleSvc *TelemetryService
	// cmdSvc 是指令队列服务（P1-2.1）。为 nil 时七个指令端点不注册，
	// 旧客户端与其他装配形态完全无感知；非 nil 时 handleRevokeDevice 也改走
	// 同事务的 RevokeDeviceAndCancelCommands（4.5.2 撤销联动）。
	cmdSvc CommandService
	// snapSvc 是第二副本快照服务（P1-3.2，契约 4.7）。为 nil 时两条快照路由
	// 不注册（最小构造形态与既有测试无感知）；生产 main.go 恒装配，快照未配置
	// （enabled=false）由服务自身映射 400 snapshot_not_configured。
	snapSvc SnapshotService
	// pairingLimits 是两个匿名配对端点的限流器。
	//
	// 默认由 newServer 装上生产阈值（见 ratelimit.go）；测试要放宽或关闭
	// 必须显式调 WithPairingRateLimit，不会因为「忘了传参」而默认不限流。
	pairingLimits pairingLimits
}

// pairingLimits 把两个端点的限流器分开：它们的阈值不同，共用一份会让
// 一次配对的两个请求互相挤占配额。
type pairingLimits struct {
	verify  *rateLimiter
	request *rateLimiter
}

// WithPairingRateLimit 返回一个换了配对限流阈值的副本，供测试放宽或关闭限流。
//
// 参数 <= 0 表示关闭该端点的限流。默认构造出来的 Server 一定是开启的，
// 这个方法是唯一的「关掉」入口，避免空配置变成绕过限流的后门。
func (s *Server) WithPairingRateLimit(verifyLimit, requestLimit int) *Server {
	cp := *s
	cp.mux = http.NewServeMux()
	cp.pairingLimits = pairingLimits{
		verify:  newRateLimiter(verifyLimit, pairingRateWindow),
		request: newRateLimiter(requestLimit, pairingRateWindow),
	}
	// 路由里存的是绑定在具体 receiver 上的方法值，换了副本必须重新注册，
	// 否则请求仍然进原来那个 Server（用的是旧限流器）。
	cp.routes()
	return &cp
}

// WithCommands 返回一个装配了指令队列服务的副本（P1-2.1）。
//
// 与 WithPairingRateLimit 同款手法：路由里存的是绑定在具体 receiver 上的
// 方法值，换副本必须重建 mux 重断注册。生产启动路径在 NewWithLifecycle
// 之后链式调用（见 cmd/archivesync/main.go）；不链式调用则指令端点整体
// 不存在，不会出现「路由在了但服务没装配」的 500 半开状态。
func (s *Server) WithCommands(cmdSvc CommandService) *Server {
	cp := *s
	cp.cmdSvc = cmdSvc
	cp.mux = http.NewServeMux()
	cp.routes()
	return &cp
}

// WithTelemetry 返回一个装配了遥测服务的副本（P2-A1，契约 §4.8）。
func (s *Server) WithTelemetry(svc *TelemetryService) *Server {
	cp := *s
	cp.teleSvc = svc
	cp.mux = http.NewServeMux()
	cp.routes()
	return &cp
}

// WithSnapshots 返回一个装配了第二副本快照服务的副本（P1-3.2，契约 4.7）。
//
// 与 WithCommands 同款手法。svc 由 cmd.NewSnapshotService 构造：enabled=true
// 传引擎，enabled=false 传 nil（服务仍在、路由仍注册，端点把请求映射成
// 400 snapshot_not_configured，客户端可诊断「功能未开启」）；不链式调用则
// 两条快照路由整体不存在，最小装配形态（既有测试）完全无感知。
func (s *Server) WithSnapshots(svc SnapshotService) *Server {
	cp := *s
	cp.snapSvc = svc
	cp.mux = http.NewServeMux()
	cp.routes()
	return &cp
}

// New 构造 Server 并注册路由。
//
// 路由表集中在这里，后续里程碑加端点只改这一处。
func New(db DBProbe, dataDir, version string) *Server {
	return newServer(db, dataDir, version, nil, nil, nil, nil, nil, nil)
}

// NewWithServices 构造带认证与设备服务的 Server。
//
// 分开一个构造函数是为了让只测 /healthz 的用例不必造认证替身；
// 生产启动路径应该用 NewWithMetadata，否则 /api/v1 下的端点会因为服务为空而回 500。
func NewWithServices(db DBProbe, dataDir, version string, authSvc AuthService, devSvc DeviceService) *Server {
	return newServer(db, dataDir, version, authSvc, devSvc, nil, nil, nil, nil)
}

// NewWithMetadata 构造装配完整的 Server（认证 + 设备 + 元数据）。
//
// 生产启动路径用这个：少一个服务就会有一组端点回 500，
// 与其在生产里靠 500 发现漏装配，不如让唯一正确的构造函数只有这一个入口。
func NewWithMetadata(
	db DBProbe,
	dataDir, version string,
	authSvc AuthService,
	devSvc DeviceService,
	metaSvc MetadataService,
) *Server {
	return newServer(db, dataDir, version, authSvc, devSvc, metaSvc, nil, nil, nil)
}

// NewWithUploads 构造装配完整的 Server（认证 + 设备 + 元数据 + 分块上传）。
//
// 生产启动路径用这个——分块上传的端点没装配上传服务时一律回 500，
// 与其在生产里靠 500 发现漏装配，不如让正确的入口只有这一个。
func NewWithUploads(
	db DBProbe,
	dataDir, version string,
	authSvc AuthService,
	devSvc DeviceService,
	metaSvc MetadataService,
	upSvc UploadsService,
) *Server {
	return newServer(db, dataDir, version, authSvc, devSvc, metaSvc, upSvc, nil, nil)
}

// NewWithDownloads 构造装配完整的 Server（认证 + 设备 + 元数据 + 上传 + 下载）。
//
// 这是生产启动路径：下载端点没装配下载服务时会回 500，
// 与其在生产里靠 500 发现漏装配，不如让正确的入口只有这一个。
func NewWithDownloads(
	db DBProbe,
	dataDir, version string,
	authSvc AuthService,
	devSvc DeviceService,
	metaSvc MetadataService,
	upSvc UploadsService,
	downSvc DownloadService,
) *Server {
	return newServer(db, dataDir, version, authSvc, devSvc, metaSvc, upSvc, downSvc, nil)
}

// NewWithLifecycle 构造装配完整的 Server（认证 + 设备 + 元数据 + 上传 + 下载 + 生命周期）。
//
// 生产启动路径用这个：版本裁剪与回收站端点没装配生命期服务时一律回 500。
func NewWithLifecycle(
	db DBProbe,
	dataDir, version string,
	authSvc AuthService,
	devSvc DeviceService,
	metaSvc MetadataService,
	upSvc UploadsService,
	downSvc DownloadService,
	lifeSvc LifecycleService,
) *Server {
	return newServer(db, dataDir, version, authSvc, devSvc, metaSvc, upSvc, downSvc, lifeSvc)
}

// newServer 是几个构造函数共用的装配逻辑。
func newServer(
	db DBProbe,
	dataDir, version string,
	authSvc AuthService,
	devSvc DeviceService,
	metaSvc MetadataService,
	upSvc UploadsService,
	downSvc DownloadService,
	lifeSvc LifecycleService,
) *Server {
	s := &Server{
		db:        db,
		dataDir:   dataDir,
		version:   version,
		startedAt: time.Now(),
		mux:       http.NewServeMux(),
		authSvc:   authSvc,
		devSvc:    devSvc,
		metaSvc:   metaSvc,
		upSvc:     upSvc,
		downSvc:   downSvc,
		lifeSvc:   lifeSvc,
		// 生产阈值在这里装上，而不是等 main.go 传：漏传就等于不限流，
		// 而漏传是启动时看不出来的错误。要放宽只能在测试里显式调用
		// WithPairingRateLimit。
		pairingLimits: pairingLimits{
			verify:  newRateLimiter(defaultPairingVerifyLimit, pairingRateWindow),
			request: newRateLimiter(defaultPairingRequestLimit, pairingRateWindow),
		},
	}
	s.routes()
	return s
}

// routes 注册所有路由。
//
// pairing/request 与 pairing/verify 是唯一两个匿名可访问的 /api/v1 端点
// （客户端此时还没有令牌，必须能走到）；其余全部包一层 requireAuth。
func (s *Server) routes() {
	s.mux.HandleFunc("/healthz", s.handleHealthz)

	s.mux.HandleFunc("/api/v1/pairing/request", s.handlePairingRequest)
	s.mux.HandleFunc("/api/v1/pairing/verify", s.handlePairingVerify)

	s.mux.HandleFunc("/api/v1/devices", s.requireAuth(s.handleListDevices))
	s.mux.HandleFunc("/api/v1/devices/{id}", s.requireAuth(s.handleRevokeDevice))

	// 元数据落盘端点（任务 #4）：全部受认证保护。
	// user_id 与 device_id 一律取自令牌，不接受请求体自报。
	s.mux.HandleFunc("/api/v1/folders", s.requireAuth(s.handleListFolders))
	s.mux.HandleFunc("/api/v1/folders/{id}", s.requireAuth(s.handleFolderByID))
	s.mux.HandleFunc("/api/v1/objects", s.requireAuth(s.handleListObjects))
	s.mux.HandleFunc("/api/v1/objects/{id}", s.requireAuth(s.handleObjectByID))
	s.mux.HandleFunc("/api/v1/changelog", s.requireAuth(s.handleChangelog))

	// 分块上传端点（任务 #7）：全部受认证保护。
	// 请求体是原始字节（不是 JSON），偏移走 ?offset= 查询参数。
	s.mux.HandleFunc("/api/v1/uploads", s.requireAuth(s.handleCreateUpload))
	s.mux.HandleFunc("/api/v1/uploads/{id}", s.requireAuth(s.handleAppendUpload))
	s.mux.HandleFunc("/api/v1/uploads/{id}/complete", s.requireAuth(s.handleCompleteUpload))

	// 对象内容下载（任务 #8）：受认证保护，流式返回字节。
	s.mux.HandleFunc("/api/v1/objects/{id}/content", s.requireAuth(s.handleDownloadContent))

	// 历史版本（游戏存档同步改造方案 P0）：列版本 + 回滚内容指针。
	// 与下面的回收站恢复语义正交，路径不复用 /restore。
	s.mux.HandleFunc("/api/v1/objects/{id}/versions", s.requireAuth(s.handleListObjectVersions))
	s.mux.HandleFunc("/api/v1/objects/{id}/rollback", s.requireAuth(s.handleRollbackObject))

	// 版本固定（P0-2.2）：手动 pin 不参与分层裁剪，路径挂在版本维度。
	s.mux.HandleFunc("/api/v1/versions/{version_id}/pin", s.requireAuth(s.handlePinVersion))

	// 回收站恢复（任务 #11）：受认证保护。
	s.mux.HandleFunc("/api/v1/objects/{id}/restore", s.requireAuth(s.handleRestoreObject))

	// 设备指令队列（P1-2.1，契约 4.5）：七个端点。只在指令服务装配后才注册，
	// 未装配的部署形态（现有 20 条路由）完全无感知。上面 20 条既有路由一律不动。
	if s.teleSvc != nil {
		s.mux.HandleFunc("/api/v1/telemetry/events", s.requireAuth(s.handleTelemetryEvents))
		s.mux.HandleFunc("/api/v1/telemetry/summary", s.requireAuth(s.handleTelemetrySummary))
	}
	if s.cmdSvc != nil {
		s.mux.HandleFunc("/api/v1/commands", s.requireAuth(s.handleCommands))
		s.mux.HandleFunc("/api/v1/commands/{id}", s.requireAuth(s.handleGetCommand))
		s.mux.HandleFunc("/api/v1/commands/{id}/accept", s.requireAuth(s.handleAcceptCommand))
		s.mux.HandleFunc("/api/v1/commands/{id}/complete", s.requireAuth(s.handleCompleteCommand))
		s.mux.HandleFunc("/api/v1/commands/{id}/fail", s.requireAuth(s.handleFailCommand))
		s.mux.HandleFunc("/api/v1/commands/{id}/cancel", s.requireAuth(s.handleCancelCommand))
	}

	// 服务端余量端点（P1-2.5，契约 4.6）：只读统计。与指令端点不同，它依赖的
	// metaSvc 在生产构造路径里恒已装配，故无条件注册；服务未装配时按元数据
	// 端点同一口径回 500（metadataContext 防御分支）。
	s.mux.HandleFunc("/api/v1/server/storage", s.requireAuth(s.handleServerStorage))

	// 第二副本快照端点（P1-3.2，契约 4.7）：手动触发 + 状态查询共用一条路径，
	// 方法在 handler 内分发。只在快照服务装配后注册（生产 main.go 恒装配；
	// enabled=false 由服务自身回 400 snapshot_not_configured，见 WithSnapshots）。
	if s.snapSvc != nil {
		s.mux.HandleFunc("/api/v1/server/snapshots", s.requireAuth(s.handleServerSnapshots))
	}
}

// Handler 返回可直接交给 http.Server 的 handler。
func (s *Server) Handler() http.Handler { return s.mux }

// handleHealthz 处理 GET /healthz。
//
// 语义：进程活着且元数据库可 ping 就返回 200；数据库不可用返回 503。
// 只接受 GET/HEAD，其他方法返回 405 并带 Allow 头。
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error": "method_not_allowed",
		})
		return
	}

	status := HealthStatus{
		Status:   "ok",
		Version:  s.version,
		DataDir:  s.dataDir,
		Database: "ok",
		Time:     time.Now().Format(time.RFC3339),
		Uptime:   time.Since(s.startedAt).Round(time.Second).String(),
	}

	code := http.StatusOK
	if s.db != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.db.PingContext(ctx); err != nil {
			// 不把内部错误原文直接吐给客户端，只标记状态，细节留在日志里。
			status.Status = "degraded"
			status.Database = "unavailable"
			code = http.StatusServiceUnavailable
		}
	}

	writeJSON(w, code, status)
}

// writeJSON 统一写出 JSON 响应。
//
// 编码失败时头已经发出去了，无法再改状态码，只记在 ResponseWriter 里由上层日志捕获；
// 这里不 panic，避免一个响应写坏拖垮整个服务。
func writeJSON(w http.ResponseWriter, code int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(payload)
}

// maxJSONBody 是请求体大小上限。
//
// 配对请求只有三个短字符串，1 MB 已经极其宽松；设上限是为了不让一个
// 畸形请求把内存吃光。后续上传对象走的是分块端点，不会走这里。
const maxJSONBody = 1 << 20

// decodeJSON 解析请求体 JSON，并拒绝未知字段。
//
// 拒绝未知字段（DisallowUnknownFields）是有意的：客户端把 deviceName 写成
// device 时，如果静默忽略就会得到一个「设备名为空」的 400，排查成本高；
// 直接报「有未知字段」能让对接方立刻看出字段名拼错。
func decodeJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("请求体为空")
	}
	dec := json.NewDecoder(io.LimitReader(r.Body, maxJSONBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	// 允许尾随空白，但拒绝第二个 JSON 值——那多半是客户端拼错了请求体。
	if dec.More() {
		return errors.New("请求体包含多个 JSON 值")
	}
	return nil
}
