// 本文件实现第二副本快照的两个端点（P1-3.2，契约 §4.7）：
//
//	POST /api/v1/server/snapshots   手动触发（202 受理异步执行；409 snapshot_in_progress）
//	GET  /api/v1/server/snapshots   最近一次运行摘要（200 / 从未执行 last_run=null）
//
// handler 只做映射：方法分发、错误哨兵 → 状态码（§4.7 错误表）。快照本体全部在
// P1-3.1 的 internal/snapshot 引擎里，端点不复制任何执行逻辑；Trigger 的「异步
// goroutine」是生产服务实现（engineSnapshotService）的一部分——接口只约定语义
// （Trigger 立即返回表示受理），让测试能用注入的同步执行器替换真实引擎。
package api

import (
	"context"
	"errors"
	"log"
	"net/http"

	"archivesync/server/internal/snapshot"
)

// 快照端点错误码（契约 §4.7 新增的两个 snapshot_ 前缀码；其余复用既有集）。
const (
	errCodeSnapshotNotConfigured = "snapshot_not_configured"
	errCodeSnapshotInProgress    = "snapshot_in_progress"
)

// 快照端点的哨兵错误：SnapshotService 实现按 errors.Is 返回它们，handler
// 据此映射 409 / 400。api 包自定义哨兵而不是直接暴露 snapshot.ErrInProgress，
// 是为了让替身实现（测试）与生产实现共享同一套对外语义。
var (
	ErrSnapshotInProgress    = errors.New("snapshots: 已有快照在执行中")
	ErrSnapshotNotConfigured = errors.New("snapshots: 第二副本快照未配置")
)

const snapshotNotConfiguredMsg = "第二副本快照未配置：需在服务端配置文件启用 snapshot（enabled 与 dest_dir）"

// SnapshotService 是 api 包对第二副本快照能力的最小依赖（P1-3.2，契约 §4.7）。
//
// 生产实现见 NewSnapshotService（包装 P1-3.1 引擎）；测试注入同步执行器替身。
// 两个方法都只在快照已配置时有意义；未配置一律返回 ErrSnapshotNotConfigured，
// 由 handler 统一映射 400 snapshot_not_configured。
type SnapshotService interface {
	// Trigger 受理一次手动快照并异步执行。立即返回 nil 表示已受理（调用方回
	// 202）；已有快照在执行中（含调度轮）返回 ErrSnapshotInProgress；未配置
	// 返回 ErrSnapshotNotConfigured。ctx 是请求级 context：受理动作本身必须
	// 立即完成，后台执行不依赖它（见实现注记）。
	Trigger(ctx context.Context) error
	// Status 返回状态视图（契约 §4.7.2 响应体）。未配置返回 ErrSnapshotNotConfigured；
	// 运行记录不可读返回其他错误（handler 映射 500）。
	Status(ctx context.Context) (SnapshotStatus, error)
}

// SnapshotStatus 是 GET /api/v1/server/snapshots 的响应体（契约 §4.7.2，
// 字段即对外契约，改字段必须先改契约）。
type SnapshotStatus struct {
	DestDir    string           `json:"dest_dir"`
	InProgress bool             `json:"in_progress"`
	LastRun    *SnapshotRunView `json:"last_run"` // 从未执行 → null
}

// SnapshotRunView 是最近一次运行记录的摘要（契约 §4.7.2 last_run）。
// 字段集合冻结：失败明细只给计数（failed_files），逐文件明细留在 runs/<ts>.json。
type SnapshotRunView struct {
	Status        string `json:"status"`
	Trigger       string `json:"trigger"`
	StartedAt     string `json:"started_at"`
	FinishedAt    string `json:"finished_at"`
	DurationMS    int64  `json:"duration_ms"`
	CopiedFiles   int    `json:"copied_files"`
	VerifiedFiles int    `json:"verified_files"`
	FailedFiles   int    `json:"failed_files"`
	ObjectCount   int    `json:"object_count"`
	VersionCount  int    `json:"version_count"`
	TotalBytes    int64  `json:"total_bytes"`
	Error         string `json:"error"`
}

// handleServerSnapshots 处理 /api/v1/server/snapshots（挂 requireAuth）。
// 两个端点共用路径，方法在此分发：405 由 allowMethod 统一带 Allow 头。
func (s *Server) handleServerSnapshots(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet, http.MethodPost) {
		return
	}
	// requireAuth 已保证身份在 context 上，这是防御分支（与 metadataContext 同口径）。
	if _, ok := identityFrom(r.Context()); !ok {
		writeJSON(w, http.StatusUnauthorized, errorBody(errCodeUnauthorized, "令牌无效或已失效"))
		return
	}
	if r.Method == http.MethodPost {
		s.handleSnapshotTrigger(w, r)
		return
	}
	s.handleSnapshotStatus(w, r)
}

// handleSnapshotTrigger 处理 POST（契约 §4.7.1）：受理 → 202；进行中 → 409；
// 未配置 → 400。快照未注册路由的部署形态（未装配服务）根本走不到这里。
func (s *Server) handleSnapshotTrigger(w http.ResponseWriter, r *http.Request) {
	err := s.snapSvc.Trigger(r.Context())
	switch {
	case err == nil:
		writeJSON(w, http.StatusAccepted, map[string]bool{"accepted": true})
	case errors.Is(err, ErrSnapshotInProgress):
		writeJSON(w, http.StatusConflict, errorBody(errCodeSnapshotInProgress, "已有快照在执行中，请稍后再试"))
	case errors.Is(err, ErrSnapshotNotConfigured):
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeSnapshotNotConfigured, snapshotNotConfiguredMsg))
	default:
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
	}
}

// handleSnapshotStatus 处理 GET（契约 §4.7.2）：运行记录不可读 → 500 固定文案
// （不把错误原文吐给客户端，副本目录的故障细节留给服务端日志）。
func (s *Server) handleSnapshotStatus(w http.ResponseWriter, r *http.Request) {
	st, err := s.snapSvc.Status(r.Context())
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, st)
	case errors.Is(err, ErrSnapshotNotConfigured):
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeSnapshotNotConfigured, snapshotNotConfiguredMsg))
	default:
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
	}
}

// engineSnapshotService 是 SnapshotService 的生产实现：包装 P1-3.1 快照引擎。
type engineSnapshotService struct {
	// eng 是快照引擎；nil 表示快照未配置（enabled=false），两个方法都回哨兵。
	eng *snapshot.Engine
	// baseCtx 是进程级 context：手动触发的后台执行派生自它。请求级 ctx 在
	// handler 返回后即被 net/http 取消，不能用于后台执行；用进程级 ctx 让
	// 服务端优雅关闭时在途快照被中断（runs 标 failed，下一轮自动补齐）。
	baseCtx context.Context
	// run 是同步执行一轮手动快照的函数；nil 时用默认实现（eng.Run(manual)）。
	// 独立成字段仅供测试替换，生产恒为 nil。
	run func(ctx context.Context) error
}

// NewSnapshotService 基于 P1-3.1 快照引擎构造快照端点服务（生产装配入口）。
//
// eng 为 nil 表示快照未配置：服务仍被装配（两条路由注册、认证照常），但
// Trigger / Status 一律返回 ErrSnapshotNotConfigured → 端点回 400
// snapshot_not_configured，客户端能区分「功能未开启」与旧版本服务端。
// baseCtx 见 engineSnapshotService.baseCtx。
func NewSnapshotService(baseCtx context.Context, eng *snapshot.Engine) SnapshotService {
	return &engineSnapshotService{eng: eng, baseCtx: baseCtx}
}

// Trigger 受理一次手动快照：引擎空闲则起后台 goroutine 执行并立即返回（202）；
// 引擎忙返回 ErrSnapshotInProgress（409，不排队）。
//
// 预检查与后台执行之间有 TOCTOU 空窗：受理瞬间调度轮恰好开跑时，后台这轮会被
// 引擎互斥拒绝（记日志后放弃，不产生空跑的 manual 记录）——契约 §4.7.1 已写明
// 「以 GET 状态为准」。
func (s *engineSnapshotService) Trigger(ctx context.Context) error {
	if s.eng == nil {
		return ErrSnapshotNotConfigured
	}
	if s.eng.InProgress() {
		return ErrSnapshotInProgress
	}
	run := s.run
	if run == nil {
		run = s.runEngine
	}
	go func() {
		if err := run(s.baseCtx); err != nil {
			if errors.Is(err, snapshot.ErrInProgress) {
				log.Printf("[snapshot] 手动快照受理后与另一轮撞车，本轮放弃（互斥不排队）: %v", err)
				return
			}
			log.Printf("[snapshot] 手动快照失败（下一轮自动补齐）: %v", err)
			return
		}
	}()
	return nil
}

// runEngine 同步执行一轮手动快照并按调度侧同一格式落日志（结果由 GET 端点与
// runs/<ts>.json 承载，日志只是运维旁证）。
func (s *engineSnapshotService) runEngine(ctx context.Context) error {
	rec, err := s.eng.Run(ctx, "manual")
	if err != nil {
		return err
	}
	log.Printf("[snapshot] 手动快照完成: 复制 %d 个文件（校验通过 %d），覆盖 %d 个对象 %d 个版本，耗时 %dms",
		rec.CopiedFiles, rec.VerifiedFiles, rec.ObjectCount, rec.VersionCount, rec.DurationMS)
	return nil
}

// Status 聚合状态视图：引擎的进行中标记 + 最近一次运行记录摘要。
// 只读 runs/（契约 §4.7.2：不读 manifest、不遍历 objects、不碰主存储）。
func (s *engineSnapshotService) Status(ctx context.Context) (SnapshotStatus, error) {
	if s.eng == nil {
		return SnapshotStatus{}, ErrSnapshotNotConfigured
	}
	entries, err := snapshot.ReadRunRecords(s.eng.DestDir())
	if err != nil {
		return SnapshotStatus{}, err
	}
	st := SnapshotStatus{
		DestDir:    s.eng.DestDir(),
		InProgress: s.eng.InProgress(),
	}
	if len(entries) > 0 {
		st.LastRun = runRecordToView(entries[len(entries)-1].RunRecord)
	}
	return st, nil
}

// runRecordToView 把引擎运行记录映射成契约视图（§4.7.2 字段口径）。
func runRecordToView(rec snapshot.RunRecord) *SnapshotRunView {
	return &SnapshotRunView{
		Status:        rec.Status,
		Trigger:       rec.Trigger,
		StartedAt:     rec.StartedAt,
		FinishedAt:    rec.FinishedAt,
		DurationMS:    rec.DurationMS,
		CopiedFiles:   rec.CopiedFiles,
		VerifiedFiles: rec.VerifiedFiles,
		FailedFiles:   len(rec.FailedFiles),
		ObjectCount:   rec.ObjectCount,
		VersionCount:  rec.VersionCount,
		TotalBytes:    rec.TotalBytes,
		Error:         rec.Error,
	}
}
