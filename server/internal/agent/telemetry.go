package agent

// 遥测上报（P2-A1，拍板 a）：默认关（cfg.Telemetry.Enabled=false 时零网络行为）。
//
// 上报是尽力而为：任何失败只记日志，绝不影响同步主路径；事件构造遵守 roadmap §6
// 红线——不上传文件名、路径、内容哈希（错误码与耗时不算敏感）。

import (
	"context"
	"log"
	"runtime"
	"time"
)

// TelemetryConfig 是 config.json 的 telemetry 段（P2-A1）。
type TelemetryConfig struct {
	// Enabled 是「本地统计」总开关，默认 false：完全不上报。
	Enabled bool `json:"enabled"`
}

// telemetryReporter 把事件批量发给服务端 /api/v1/telemetry/events。
// 单例挂在 Syncer 上；nil = 未启用，所有方法直接返回。
type telemetryReporter struct {
	client  *Client
	device  string
	version string
	logger  *log.Logger
}

// telemetryEventOut 是上报请求体里的一条事件（服务端契约 §4.8 的成员）。
type telemetryEventOut struct {
	Name       string         `json:"name"`
	Platform   string         `json:"platform"`
	AppVersion string         `json:"app_version"`
	Fields     map[string]any `json:"fields,omitempty"`
}

// Event 尽力上报一条事件：异步 + 3 秒超时，失败只记日志。
func (r *telemetryReporter) Event(name string, fields map[string]any) {
	if r == nil || !r.enabled() || name == "" {
		return
	}
	ev := telemetryEventOut{Name: name, Platform: runtime.GOOS, AppVersion: r.version, Fields: fields}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := r.client.PostTelemetryEvents(ctx, []telemetryEventOut{ev}); err != nil {
			r.logger.Printf("[telemetry] 上报 %s 失败（忽略）: %v", name, err)
		}
	}()
}

// enabled 由构造保证：nil receiver 或未启用都返回 false。
func (r *telemetryReporter) enabled() bool { return r != nil && r.client != nil }

// reportBackupResult 上报每轮备份结果（P2-A1）。attempted=false（暂停轮）不上报——
// 没发生备份就没有结果。ok=false 时带首个错误（服务端 fields 4KB 上限兜底）。
func (s *Syncer) reportBackupResult(start time.Time, attempted, ok bool, firstErr string) {
	if s == nil || !attempted {
		return
	}
	fields := map[string]any{"ok": ok, "duration_ms": time.Since(start).Milliseconds()}
	if !ok && firstErr != "" {
		fields["error_code"] = firstErr
	}
	s.telemetry.Event("backup_result", fields)
}
