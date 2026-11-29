package metadata

// 遥测本地统计（P2-A1，拍板 a）：服务端 SQLite 聚合，客户端默认关。
//
// 口径（roadmap §6 + 拍板）：
//   - 事件名白名单 = roadmap §6 全集，越名拒绝；
//   - 不上传文件名、路径、内容哈希（红线在客户端保证，服务端只存 fields_json）；
//   - 聚合在 Go 侧做（单用户自建量级极小，SQL 窗口函数是杀鸡牛刀）。

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"time"
)

// telemetryEventNames 是事件名白名单（roadmap §6 全集）。越名 400。
var telemetryEventNames = map[string]bool{
	"app_launch":           true,
	"pair_qr_scanned":      true,
	"cert_trust_completed": true,
	"target_suggested":     true,
	"target_added":         true,
	"first_backup_success": true,
	"backup_result":        true,
	"version_pruned":       true,
	"restore_started":      true,
	"restore_result":       true,
	"restore_undo":         true,
	"handoff_prompt":       true,
	"handoff_resolution":   true,
	"sync_error_shown":     true,
	"sync_error_action":    true,
}

// TelemetryEventIn 是一条待入库的事件（API 层解出的请求体）。
type TelemetryEventIn struct {
	Name       string
	Platform   string
	AppVersion string
	Fields     map[string]any
}

// TelemetryAppendError 是批量入库的部分/全部失败原因：携带越名等可定位信息。
type TelemetryAppendError struct {
	Index int
	Reason string
}

func (e *TelemetryAppendError) Error() string {
	return fmt.Sprintf("metadata: 第 %d 条事件被拒: %s", e.Index+1, e.Reason)
}

// AppendTelemetryEvents 把一批事件落库，返回接受条数。任一事件越名整批拒绝
// （400 语义由 API 层映射），避免「收了一半」的脏聚合。
func (d *DB) AppendTelemetryEvents(
	ctx context.Context, userID, deviceID string, evs []TelemetryEventIn, now time.Time,
) (int, error) {
	if len(evs) == 0 {
		return 0, nil
	}
	for i, ev := range evs {
		if !telemetryEventNames[ev.Name] {
			return 0, &TelemetryAppendError{Index: i, Reason: fmt.Sprintf("事件名 %q 不在白名单", ev.Name)}
		}
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("metadata: 开启遥测事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	const q = `INSERT INTO telemetry_events
	             (ts, user_id, device_id, platform, app_version, name, fields_json)
	           VALUES (?, ?, ?, ?, ?, ?, ?)`
	for _, ev := range evs {
		fields := ev.Fields
		if fields == nil {
			fields = map[string]any{}
		}
		b, err := json.Marshal(fields)
		if err != nil {
			return 0, fmt.Errorf("metadata: 序列化遥测字段失败: %w", err)
		}
		if len(b) > 4096 {
			return 0, &TelemetryAppendError{Reason: "fields 超过 4KB 上限"}
		}
		if _, err := tx.ExecContext(ctx, q,
			now.UnixMilli(), userID, deviceID, ev.Platform, ev.AppVersion, ev.Name, string(b),
		); err != nil {
			return 0, fmt.Errorf("metadata: 写遥测事件失败: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("metadata: 提交遥测事务失败: %w", err)
	}
	return len(evs), nil
}

// TelemetrySummaryRow 是按事件名聚合出的一行看板数据。
type TelemetrySummaryRow struct {
	Name       string `json:"name"`
	Count      int64  `json:"count"`
	Success    int64  `json:"success"`
	Failure    int64  `json:"failure"`
	P50Ms      int64  `json:"p50_ms"`
	P95Ms      int64  `json:"p95_ms"`
	LastSeenAt string `json:"last_seen_at"`
}

// TelemetrySummary 聚合 [since, now] 窗口内的全部事件。
// *_result 类事件的成败取 fields.ok；耗时取 fields.duration_ms（毫秒），
// p50/p95 用最近邻秩（ceil(p*N)-1），小样本下就是「第 p 个」，够看板用。
func (d *DB) TelemetrySummary(ctx context.Context, userID string, since time.Time) ([]TelemetrySummaryRow, error) {
	const q = `SELECT name, ts, fields_json FROM telemetry_events
	            WHERE user_id = ? AND ts >= ?`
	rows, err := d.QueryContext(ctx, q, userID, since.UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("metadata: 读遥测事件失败: %w", err)
	}
	defer rows.Close()

	type agg struct {
		count   int64
		success int64
		failure int64
		durs    []float64
		lastTs  int64
	}
	byName := map[string]*agg{}
	for rows.Next() {
		var name string
		var ts int64
		var raw string
		if err := rows.Scan(&name, &ts, &raw); err != nil {
			return nil, fmt.Errorf("metadata: 扫遥测行失败: %w", err)
		}
		a := byName[name]
		if a == nil {
			a = &agg{}
			byName[name] = a
		}
		a.count++
		if ts > a.lastTs {
			a.lastTs = ts
		}
		var fields map[string]any
		if err := json.Unmarshal([]byte(raw), &fields); err != nil {
			continue // 字段坏了不拖垮整张看板：计数已加，成败/耗时按缺失处理
		}
		if ok, okExists := fields["ok"].(bool); okExists {
			if ok {
				a.success++
			} else {
				a.failure++
			}
		}
		if dur, ok := fields["duration_ms"].(float64); ok {
			a.durs = append(a.durs, dur)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("metadata: 遍历遥测行失败: %w", err)
	}

	names := make([]string, 0, len(byName))
	for n := range byName {
		names = append(names, n)
	}
	sort.Strings(names)

	out := make([]TelemetrySummaryRow, 0, len(names))
	for _, n := range names {
		a := byName[n]
		row := TelemetrySummaryRow{
			Name:    n,
			Count:   a.count,
			Success: a.success,
			Failure: a.failure,
		}
		if a.lastTs > 0 {
			row.LastSeenAt = time.UnixMilli(a.lastTs).UTC().Format(time.RFC3339)
		}
		if len(a.durs) > 0 {
			sort.Float64s(a.durs)
			row.P50Ms = int64(percentile(a.durs, 0.50))
			row.P95Ms = int64(percentile(a.durs, 0.95))
		}
		out = append(out, row)
	}
	return out, nil
}

// percentile 取最近邻秩的百分位值：slice 必须已升序。
func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(p*float64(len(sorted)) + 0.9999)
	if idx < 1 {
		idx = 1
	}
	if idx > len(sorted) {
		idx = len(sorted)
	}
	return sorted[idx-1]
}

// DeleteTelemetryBefore 物理删除早于 before 的遥测行（P2-A1 卫生项，
// 与 P2-A2 指令清理同一周期调度）。幂等。
func (d *DB) DeleteTelemetryBefore(ctx context.Context, before time.Time) (int64, error) {
	res, err := d.ExecContext(ctx, `DELETE FROM telemetry_events WHERE ts < ?`, before.UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("metadata: 清理遥测行失败: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// telemetryRowsCount 仅供测试与诊断：当前事件总行数。
func (d *DB) telemetryRowsCount(ctx context.Context) (int64, error) {
	var n int64
	err := d.QueryRowContext(ctx, `SELECT count(*) FROM telemetry_events`).Scan(&n)
	return n, err
}
