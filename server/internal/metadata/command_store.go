// 本文件实现设备指令队列的 SQLite 落盘（P1-2.1）。
//
// 契约见 server/docs/api-contract.md §4.5（已按 2026-11-28 契约评审修订 2 对齐）。
// 三条硬约束，改动这里之前先看：
//  1. 全部状态迁移都在单个事务里完成，先读当前行再按条件 UPDATE（带状态谓词），
//     并发调用只有第一个能命中——与 auth_store.RedeemPairingCode 同款手法。
//  2. 游标一律用 seq（AUTOINCREMENT 单调），id 只是随机标识（cmd_ + 24 hex）。
//  3. 惰性过期：没有后台任务，「读取 / 拉取 / 对 queued 做动作」的路径在事务内
//     先把 expires_at 已过的 queued 置 expired；running 不受过期影响，只由租约管。
//
// 执行语义是「至少一次」：租约（accepted_at + CommandLeaseTTL）超时后允许 target
// 重新 accept 并重新执行，覆盖 agent 执行中崩溃、回执没发出的情况；重执行安全的
// 前提是回滚本身幂等、恢复前固定不重复（versions.go 的既有保证）。
package metadata

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"archivesync/server/internal/device"
)

// 指令类型与状态。type 的 CHECK 单值起步；新增类型先改契约再改迁移。
const (
	// CommandTypeRestoreRequest 是 v1 唯一的指令类型：远程恢复到历史版本。
	CommandTypeRestoreRequest = "restore_request"
)

const (
	// CommandStatusQueued 已受理，等待 target 拉取。
	CommandStatusQueued = "queued"
	// CommandStatusRunning target 已 accept，执行中（受 10 分钟租约约束）。
	CommandStatusRunning = "running"
	// CommandStatusDone 执行成功，result 可读。
	CommandStatusDone = "done"
	// CommandStatusFailed 执行失败，error_code 可读。
	CommandStatusFailed = "failed"
	// CommandStatusCanceled source 主动取消，或服务端因设备撤销联动取消。
	CommandStatusCanceled = "canceled"
	// CommandStatusExpired queued 超过 expires_at 被惰性置为过期。
	CommandStatusExpired = "expired"
)

// 指令时间参数（任务卡 P1-2.1 冻结值）。
const (
	// CommandLeaseTTL 是 running 租约：accepted_at + 10 分钟。超时视为 target
	// 失联，允许重新 accept 刷新 accepted_at 并重新执行（「至少一次」）。
	CommandLeaseTTL = 10 * time.Minute
	// CommandQueueTTL 是排队有效期：expires_at = created_at + 24 小时，只约束
	// queued；running 不受过期影响。
	CommandQueueTTL = 24 * time.Hour
)

// 指令角色（GET /commands?role= 的两个合法值）。
const (
	CommandRoleTarget = "target"
	CommandRoleSource = "source"
)

// commandErrorCodes 是 fail 的 error_code 枚举：推荐集五码 + unknown 兜底。
// 其他值由 FailCommand 拒绝（HTTP 层映射 400 invalid_request）；前向兼容新增
// 码时先改契约（api-contract.md 4.5.8）再改这里。
var commandErrorCodes = map[string]bool{
	"game_running":    true,
	"file_locked":     true,
	"disk_full":       true,
	"download_failed": true,
	"version_pruned":  true,
	"unknown":         true,
}

// 本文件的哨兵错误。API 层靠 errors.Is 映射状态码，不要用字符串比对。
var (
	// ErrNotFound 表示指令不存在（或属于别的用户，按不存在处理防探测）。
	ErrNotFound = errors.New("metadata: 指令不存在")
	// ErrForbidden 表示调用设备不是该指令的 source / target 视角允许的参与者。
	// 详情读取要求 source 或 target；accept/complete/fail 只允许 target；
	// cancel 只允许 source。HTTP 层统一映射 403 forbidden_device。
	ErrForbidden = errors.New("metadata: 设备无权操作该指令")
	// ErrNotActionable 表示角色对、但当前状态不允许该动作。
	// HTTP 层映射 409 command_not_actionable。
	ErrNotActionable = errors.New("metadata: 指令状态不允许该操作")
	// ErrTargetRevoked 表示发起指令时 target 设备已被撤销。
	// HTTP 层映射 400 target_device_revoked。
	ErrTargetRevoked = errors.New("metadata: 目标设备已被撤销")
	// ErrTargetNotCapable 表示发起指令时 target 不具备执行能力
	//（v1 口径：platform 为 iOS——遥控器不是执行者）。HTTP 层映射 400 target_not_capable。
	ErrTargetNotCapable = errors.New("metadata: 目标设备不具备执行能力")
	// ErrLeaseActive 表示指令在 running 且租约未超时（执行方可能仍在工作）。
	// 与 ErrNotActionable 同时出现（cancel 拒绝场景），HTTP 层只看
	// ErrNotActionable 映射 409；需要区分「为什么不能取消」的调用方用它判断。
	ErrLeaseActive = errors.New("metadata: 指令租约未超时")
)

// CommandPayload 是指令参数，v1 为 {object_id, version_id}。
type CommandPayload struct {
	ObjectID  string `json:"object_id"`
	VersionID string `json:"version_id"`
}

// CommandResult 是 complete 的回执，原样保存，source 拉取时可读。
type CommandResult struct {
	PreviousVersionID string `json:"previous_version_id"`
}

// Command 对应 device_commands 的一行。UserID 是内部字段，对外视图不回显（同用户）。
// 时间为零值表示「未发生」（未 accept / 未结束），视图序列化时省略。
type Command struct {
	Seq            int64          `json:"seq"`
	ID             string         `json:"id"`
	UserID         string         `json:"-"`
	SourceDeviceID string         `json:"source_device_id"`
	TargetDeviceID string         `json:"target_device_id"`
	Type           string         `json:"type"`
	Status         string         `json:"status"`
	Payload        CommandPayload `json:"payload"`
	Result         *CommandResult `json:"result,omitempty"`
	ErrorCode      string         `json:"error_code,omitempty"`
	CreatedAt      time.Time      `json:"created_at"`
	AcceptedAt     time.Time      `json:"accepted_at,omitempty"`
	FinishedAt     time.Time      `json:"finished_at,omitempty"`
	ExpiresAt      time.Time      `json:"expires_at"`
}

// CreateCommand 校验并写入一条 queued 指令，返回完整视图。
//
// source 取调用方设备（HTTP 层从令牌取，不在请求体里指定）；校验顺序与契约
// 4.5.3 冻结的一致：
//  1. target 属同一用户且存在（ErrNotFound，防 ID 探测不区分「不存在」与「别人的」）；
//  2. target 未撤销（ErrTargetRevoked）；
//  3. target 不是 source 自己（ErrInvalidInput）；
//  4. target 具备执行能力：platform 非 iOS（ErrTargetNotCapable，大小写不敏感——
//     iOS 客户端上报 "iOS"）；
//  5. 指令类型与 payload 结构（ErrInvalidInput）；
//  6. payload 指向的对象存在（ErrObjectNotFound）且不在回收站（ErrObjectTombstoned）；
//  7. version_id 指向的版本存在且未被裁剪（ErrVersionNotFound——裁剪即删行，
//     两者对客户端是同一个结论）。
//
// 全部通过才写入，expires_at = now + 24h。校验与写入在同一个事务里，读到的
// 设备 / 对象状态与写入那一刻一致。
func (d *DB) CreateCommand(
	ctx context.Context,
	sourceDeviceID, targetDeviceID, commandType string,
	payload CommandPayload,
	now time.Time,
) (Command, error) {
	if now.IsZero() {
		now = time.Now()
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return Command{}, fmt.Errorf("metadata: 开启指令创建事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// source 设备从令牌来，正常必然存在；查不出来按不存在处理，顺带取 user_id
	// 作为后续所有归属校验的锚点。
	var userID string
	err = tx.QueryRowContext(ctx,
		`SELECT user_id FROM devices WHERE id = ?`, sourceDeviceID,
	).Scan(&userID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Command{}, ErrNotFound
	case err != nil:
		return Command{}, fmt.Errorf("metadata: 查询发起设备失败: %w", err)
	}

	// 1/2. target 存在且属同一用户。不区分「不存在」与「别的用户的」，防探测。
	var (
		targetPlatform string
		targetRevoked  sql.NullInt64
	)
	err = tx.QueryRowContext(ctx,
		`SELECT platform, revoked_at FROM devices WHERE id = ? AND user_id = ?`,
		targetDeviceID, userID,
	).Scan(&targetPlatform, &targetRevoked)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Command{}, ErrNotFound
	case err != nil:
		return Command{}, fmt.Errorf("metadata: 查询目标设备失败: %w", err)
	}

	if targetRevoked.Valid {
		return Command{}, ErrTargetRevoked
	}
	if targetDeviceID == sourceDeviceID {
		return Command{}, fmt.Errorf("%w: target 不能是 source 自己", ErrInvalidInput)
	}
	if strings.EqualFold(targetPlatform, "ios") {
		return Command{}, fmt.Errorf("%w: 目标设备 platform 为 iOS（遥控器不是执行者）", ErrTargetNotCapable)
	}

	if commandType != CommandTypeRestoreRequest {
		return Command{}, fmt.Errorf("%w: 未知指令类型 %q", ErrInvalidInput, commandType)
	}
	if strings.TrimSpace(payload.ObjectID) == "" || strings.TrimSpace(payload.VersionID) == "" {
		return Command{}, fmt.Errorf("%w: payload 缺 object_id 或 version_id", ErrInvalidInput)
	}

	obj, err := getObjectTx(ctx, tx, userID, payload.ObjectID)
	if err != nil {
		return Command{}, err
	}
	if obj.Tombstoned() {
		// 墓碑与回收站是同一状态（仓内只有一个 tombstoned_at），契约 4.5.3：
		// 409 object_in_recycle_bin，410 只属下载端点。
		return Command{}, ErrObjectTombstoned
	}
	if _, err := versionOfObjectTx(ctx, tx, payload.ObjectID, payload.VersionID); err != nil {
		return Command{}, err
	}

	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		return Command{}, fmt.Errorf("metadata: 序列化指令参数失败: %w", err)
	}
	cmd := Command{
		ID:             newID("cmd"),
		UserID:         userID,
		SourceDeviceID: sourceDeviceID,
		TargetDeviceID: targetDeviceID,
		Type:           commandType,
		Status:         CommandStatusQueued,
		Payload:        payload,
		CreatedAt:      now,
		ExpiresAt:      now.Add(CommandQueueTTL),
	}
	const ins = `INSERT INTO device_commands
	             (id, user_id, source_device_id, target_device_id, type, status,
	              payload, result, error_code, created_at, accepted_at, finished_at, expires_at)
	             VALUES (?, ?, ?, ?, ?, ?, ?, NULL, NULL, ?, NULL, NULL, ?)`
	res, err := tx.ExecContext(ctx, ins,
		cmd.ID, cmd.UserID, cmd.SourceDeviceID, cmd.TargetDeviceID, cmd.Type, cmd.Status,
		string(payloadJSON), cmd.CreatedAt.UnixMilli(), cmd.ExpiresAt.UnixMilli(),
	)
	if err != nil {
		return Command{}, fmt.Errorf("metadata: 写入指令失败: %w", err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return Command{}, fmt.Errorf("metadata: 读取指令序号失败: %w", err)
	}
	cmd.Seq = seq

	if err := tx.Commit(); err != nil {
		return Command{}, fmt.Errorf("metadata: 提交指令创建事务失败: %w", err)
	}
	return cmd, nil
}

// ListCommandsByRole 按角色游标拉取：返回该设备作为 role 的、seq > since 的全部
// 状态指令（seq 升序），以及该角色当前最新 seq（latest_seq，仅参考；翻页用本批
// 最后一条的 seq 作下次 since）。limit 口径与 GET /changelog 同一组常量。
//
// 拉取前先在同一个事务里把该角色可见范围内已过 expires_at 的 queued 惰性置为
// expired（契约 4.5.2：拉取是惰性过期的触发时机之一）。
func (d *DB) ListCommandsByRole(
	ctx context.Context,
	role, deviceID string,
	since int64,
	limit int,
	now time.Time,
) ([]Command, int64, error) {
	switch role {
	case CommandRoleTarget, CommandRoleSource:
	default:
		return nil, 0, fmt.Errorf("%w: role 必须是 target 或 source", ErrInvalidInput)
	}
	if since < 0 {
		since = 0
	}
	if now.IsZero() {
		now = time.Now()
	}
	limit = clampChangeLimit(limit)

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("metadata: 开启指令拉取事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := expireQueuedForRoleTx(ctx, tx, role, deviceID, now); err != nil {
		return nil, 0, err
	}

	roleCol := "target_device_id"
	if role == CommandRoleSource {
		roleCol = "source_device_id"
	}
	q := `SELECT seq, id, user_id, source_device_id, target_device_id, type, status,
	             payload, result, error_code, created_at, accepted_at, finished_at, expires_at
	      FROM device_commands
	      WHERE ` + roleCol + ` = ? AND seq > ?
	      ORDER BY seq ASC LIMIT ?`
	rows, err := tx.QueryContext(ctx, q, deviceID, since, limit)
	if err != nil {
		return nil, 0, fmt.Errorf("metadata: 查询指令失败: %w", err)
	}
	out := make([]Command, 0, limit)
	for rows.Next() {
		c, err := scanCommand(rows)
		if err != nil {
			rows.Close()
			return nil, 0, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, 0, fmt.Errorf("metadata: 遍历指令失败: %w", err)
	}
	rows.Close()

	// latest_seq 按角色过滤（评审修订 2 第 5 条），与上面同一事务快照。
	var latest int64
	err = tx.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM device_commands WHERE `+roleCol+` = ?`,
		deviceID,
	).Scan(&latest)
	if err != nil {
		return nil, 0, fmt.Errorf("metadata: 查询指令最新序号失败: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return nil, 0, fmt.Errorf("metadata: 提交指令拉取事务失败: %w", err)
	}
	return out, latest, nil
}

// GetCommand 读单条指令并做可见性校验：仅 source / target 可读，同用户其他设备
// 返回 ErrForbidden（HTTP 403 forbidden_device）；不存在返回 ErrNotFound。
// 读取是惰性过期的触发时机之一。
func (d *DB) GetCommand(ctx context.Context, id, deviceID string, now time.Time) (Command, error) {
	if now.IsZero() {
		now = time.Now()
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return Command{}, fmt.Errorf("metadata: 开启指令读取事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	c, err := getCommandTx(ctx, tx, id, now)
	if err != nil {
		return Command{}, err
	}
	if deviceID != c.SourceDeviceID && deviceID != c.TargetDeviceID {
		return Command{}, ErrForbidden
	}
	if err := tx.Commit(); err != nil {
		return Command{}, fmt.Errorf("metadata: 提交指令读取事务失败: %w", err)
	}
	return c, nil
}

// AcceptCommand 由 target 接手指令：queued → running 并记 accepted_at。
//
// 幂等与租约（契约 4.5.6，评审修订 2 第 6 条——服务端判定）：
//   - status=running 且 accepted_at + 10 分钟 < now：视为 target 失联后重新接手，
//     允许重新 accept，刷新 accepted_at（target 可重新执行，「至少一次」）；
//   - status=running 且租约未超时：幂等返回当前视图，不刷新 accepted_at；
//   - 其余状态：ErrNotActionable。
//
// 客户端不需要、也不应自行按 accepted_at 判断租约。queued 已过 expires_at 的
// 在本事务内先惰性置 expired（accept 也是一次读取），随后按 not actionable 拒绝。
func (d *DB) AcceptCommand(ctx context.Context, id, deviceID string, now time.Time) (Command, error) {
	return d.mutateCommand(ctx, id, deviceID, "accept", now, func(c Command) (mutation, error) {
		if deviceID != c.TargetDeviceID {
			return mutation{}, ErrForbidden
		}
		switch c.Status {
		case CommandStatusQueued:
			return mutation{status: CommandStatusRunning, setAcceptedAt: true}, nil
		case CommandStatusRunning:
			if leaseExpired(c, now) {
				// 超时视为失联后重新接手：刷新租约起点。
				return mutation{status: CommandStatusRunning, setAcceptedAt: true}, nil
			}
			// 租约内重复 accept：幂等，什么都不改。
			return mutation{}, nil
		default:
			return mutation{}, ErrNotActionable
		}
	})
}

// CompleteCommand 由 target 回执成功：running → done，result 原样保存
// （source 拉取 / 读详情可见 previous_version_id）。非 running → ErrNotActionable。
func (d *DB) CompleteCommand(
	ctx context.Context, id, deviceID string, result CommandResult, now time.Time,
) (Command, error) {
	return d.mutateCommand(ctx, id, deviceID, "complete", now, func(c Command) (mutation, error) {
		if deviceID != c.TargetDeviceID {
			return mutation{}, ErrForbidden
		}
		if c.Status != CommandStatusRunning {
			return mutation{}, ErrNotActionable
		}
		return mutation{status: CommandStatusDone, setFinishedAt: true, result: &result, hasResult: true}, nil
	})
}

// FailCommand 由 target 回执失败：running → failed 并写入 error_code。
//
// error_code 按推荐集五码（game_running / file_locked / disk_full /
// download_failed / version_pruned）+ unknown 做枚举校验，其他值拒绝且不改状态
// （ErrInvalidInput，HTTP 层映射 400 invalid_request）。非 running → ErrNotActionable。
func (d *DB) FailCommand(
	ctx context.Context, id, deviceID, errorCode string, now time.Time,
) (Command, error) {
	return d.mutateCommand(ctx, id, deviceID, "fail", now, func(c Command) (mutation, error) {
		if deviceID != c.TargetDeviceID {
			return mutation{}, ErrForbidden
		}
		if c.Status != CommandStatusRunning {
			return mutation{}, ErrNotActionable
		}
		if !commandErrorCodes[errorCode] {
			return mutation{}, fmt.Errorf("%w: 未知 error_code %q（推荐集五码 + unknown）", ErrInvalidInput, errorCode)
		}
		return mutation{status: CommandStatusFailed, setFinishedAt: true, errorCode: errorCode}, nil
	})
}

// CancelCommand 由 source 取消指令：只有 queued 可取消（queued → canceled，写
// finished_at，不写 error_code——主动取消不是失败）。running 时拒绝并返回
// ErrNotActionable；租约未超时的 running 同时命中 ErrLeaseActive（HTTP 层仍只映射
// 409 command_not_actionable，需要区分原因的调用方用 errors.Is 判断）。
// 终态一律 ErrNotActionable。queued 已过 expires_at 的先惰性置 expired 再拒绝。
func (d *DB) CancelCommand(ctx context.Context, id, deviceID string, now time.Time) (Command, error) {
	return d.mutateCommand(ctx, id, deviceID, "cancel", now, func(c Command) (mutation, error) {
		if deviceID != c.SourceDeviceID {
			return mutation{}, ErrForbidden
		}
		switch c.Status {
		case CommandStatusQueued:
			return mutation{status: CommandStatusCanceled, setFinishedAt: true}, nil
		case CommandStatusRunning:
			if leaseActive(c, now) {
				// 同时命中两个哨兵：409 的成因是「执行中且租约未超时」。
				return mutation{}, fmt.Errorf("%w: %w", ErrNotActionable, ErrLeaseActive)
			}
			return mutation{}, ErrNotActionable
		default:
			return mutation{}, ErrNotActionable
		}
	})
}

// ExpireQueuedCommands 把全库范围内已过 expires_at 的 queued 指令置为 expired
// （写 finished_at），返回命中条数。幂等：已 expired 的不再命中。
//
// 惰性语义（契约 4.5.2）由各读取 / 拉取 / 动作路径在事务内触发；这个全库入口
// 供运维命令或后续清理任务使用，本步没有后台任务调它。
func (d *DB) ExpireQueuedCommands(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = time.Now()
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("metadata: 开启指令过期事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	n, err := expireQueuedTx(ctx, tx, now)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("metadata: 提交指令过期事务失败: %w", err)
	}
	return n, nil
}

// RevokeDeviceAndCancelCommands 是 P1-2.1 第二步的撤销联动入口：把
// auth_store.Revoke 的设备撤销（devices.revoked_at + 名下会话令牌吊销）与
// cancelCommandsForDeviceTx 的指令取消放进**同一个事务**，返回联动取消的指令条数。
//
// 契约 4.5.2「撤销设备联动」要求同一事务；拆开会在中间状态暴露「设备已撤销但
// 指令还在排队」。错误口径与 Revoke 完全一致：设备不存在或不属于该用户返回
// device.ErrNotFound，已撤销返回 device.ErrAlreadyRevoked（幂等，不再动指令），
// 由 device.Service 透传、api 层的 handleRevokeDevice 调用。
func (d *DB) RevokeDeviceAndCancelCommands(ctx context.Context, userID, id string, at time.Time) (int, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("metadata: 开启撤销联动事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE devices SET revoked_at = ? WHERE id = ? AND user_id = ? AND revoked_at IS NULL`,
		at.UnixMilli(), id, userID,
	)
	if err != nil {
		return 0, fmt.Errorf("metadata: 撤销设备失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("metadata: 读取撤销结果失败: %w", err)
	}
	if n == 0 {
		// 与 Revoke 同款判定：区分「不存在/不属于该用户」与「早已撤销」。
		var revokedAt sql.NullInt64
		err := tx.QueryRowContext(ctx,
			`SELECT revoked_at FROM devices WHERE id = ? AND user_id = ?`, id, userID,
		).Scan(&revokedAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return 0, device.ErrNotFound
		case err != nil:
			return 0, fmt.Errorf("metadata: 确认设备状态失败: %w", err)
		}
		if revokedAt.Valid {
			return 0, device.ErrAlreadyRevoked
		}
		return 0, device.ErrNotFound
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE credentials SET revoked_at = ?
		 WHERE device_id = ? AND kind = 'session_token' AND revoked_at IS NULL`,
		at.UnixMilli(), id,
	); err != nil {
		return 0, fmt.Errorf("metadata: 吊销设备令牌失败: %w", err)
	}

	canceled, err := cancelCommandsForDeviceTx(ctx, tx, id, at)
	if err != nil {
		return 0, err
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("metadata: 提交撤销联动事务失败: %w", err)
	}
	return canceled, nil
}

// CancelCommandsForDevice 是设备撤销的指令联动：把该设备**作为 target** 的
// queued 指令置 canceled（error_code=target_revoked）、**作为 source** 的 queued
// 指令置 canceled（error_code=source_revoked），返回命中条数。只动 queued——
// running 由租约管，终态不动。被撤销设备的令牌已失效，取消结果由对端在
// 轮询 / 读详情时看到。
//
// 核心逻辑在 cancelCommandsForDeviceTx，可与设备撤销（auth_store.Revoke 同款
// 事务形态）共事务调用；本步的 HTTP 接线属下一步（P1-2.1 后段）。
func (d *DB) CancelCommandsForDevice(ctx context.Context, deviceID string, now time.Time) (int, error) {
	if now.IsZero() {
		now = time.Now()
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("metadata: 开启指令联动取消事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	n, err := cancelCommandsForDeviceTx(ctx, tx, deviceID, now)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("metadata: 提交指令联动取消事务失败: %w", err)
	}
	return n, nil
}

// --- 内部实现 ---

// mutation 描述一次状态迁移要写什么；零值 mutation 表示幂等返回（不改行）。
type mutation struct {
	status        string
	setAcceptedAt bool
	setFinishedAt bool
	result        *CommandResult
	errorCode     string
	// hasResult 区分「写 result」与「不动 result」；fail 不清空已有 result 列
	//（正常不会有，防御性保留语义）。
	hasResult bool
}

// mutateCommand 是四个动作端点共用的骨架：同一事务里取行（含惰性过期）→
// 角色校验 + 状态迁移判定 → 条件 UPDATE。判定逻辑由调用方给出，返回零值
// mutation 表示幂等返回当前视图。
func (d *DB) mutateCommand(
	ctx context.Context,
	id, deviceID, action string,
	now time.Time,
	decide func(Command) (mutation, error),
) (Command, error) {
	if now.IsZero() {
		now = time.Now()
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return Command{}, fmt.Errorf("metadata: 开启指令%s事务失败: %w", action, err)
	}
	defer func() { _ = tx.Rollback() }()

	c, err := getCommandTx(ctx, tx, id, now)
	if err != nil {
		return Command{}, err
	}

	m, err := decide(c)
	if err != nil {
		return c, err
	}
	if m != (mutation{}) {
		// 带原状态谓词的条件 UPDATE：并发下只有状态仍符合预期的那个请求生效。
		set := `UPDATE device_commands SET status = ?`
		args := []any{m.status}
		if m.setAcceptedAt {
			set += `, accepted_at = ?`
			args = append(args, now.UnixMilli())
		}
		if m.setFinishedAt {
			set += `, finished_at = ?`
			args = append(args, now.UnixMilli())
		}
		if m.hasResult {
			if m.result != nil {
				b, err := json.Marshal(*m.result)
				if err != nil {
					return c, fmt.Errorf("metadata: 序列化指令回执失败: %w", err)
				}
				set += `, result = ?`
				args = append(args, string(b))
			} else {
				set += `, result = NULL`
			}
		}
		if m.errorCode != "" {
			set += `, error_code = ?`
			args = append(args, m.errorCode)
		}
		set += ` WHERE id = ? AND status = ?`
		args = append(args, c.ID, c.Status)

		res, err := tx.ExecContext(ctx, set, args...)
		if err != nil {
			return c, fmt.Errorf("metadata: 写指令%s结果失败: %w", action, err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			// 并发请求抢先改了状态：让调用方按当前状态重新走一遍判定。
			return c, ErrNotActionable
		}

		// 就地刷新视图，避免再读一次库。
		c.Status = m.status
		if m.setAcceptedAt {
			c.AcceptedAt = now
		}
		if m.setFinishedAt {
			c.FinishedAt = now
		}
		if m.hasResult {
			c.Result = m.result
		}
		if m.errorCode != "" {
			c.ErrorCode = m.errorCode
		}
	}

	if err := tx.Commit(); err != nil {
		return c, fmt.Errorf("metadata: 提交指令%s事务失败: %w", action, err)
	}
	return c, nil
}

// getCommandTx 在事务内按 ID 取指令（含惰性过期：queued 且已过 expires_at 的
// 先置 expired 再返回，让调用方看到最新状态）。不存在返回 ErrNotFound。
func getCommandTx(ctx context.Context, tx *sql.Tx, id string, now time.Time) (Command, error) {
	const q = `SELECT seq, id, user_id, source_device_id, target_device_id, type, status,
	                  payload, result, error_code, created_at, accepted_at, finished_at, expires_at
	           FROM device_commands WHERE id = ?`
	c, err := scanCommand(tx.QueryRowContext(ctx, q, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Command{}, ErrNotFound
	}
	if err != nil {
		return Command{}, err
	}
	if c.Status == CommandStatusQueued && c.ExpiresAt.Before(now) {
		if _, err := expireQueuedTx(ctx, tx, now); err != nil {
			return Command{}, err
		}
		c.Status = CommandStatusExpired
		c.FinishedAt = now
	}
	return c, nil
}

// scanCommand 把一行 device_commands 扫成 Command。
func scanCommand(row interface{ Scan(dest ...any) error }) (Command, error) {
	var (
		c          Command
		payload    string
		result     sql.NullString
		errorCode  sql.NullString
		createdAt  int64
		acceptedAt sql.NullInt64
		finishedAt sql.NullInt64
		expiresAt  int64
	)
	err := row.Scan(&c.Seq, &c.ID, &c.UserID, &c.SourceDeviceID, &c.TargetDeviceID,
		&c.Type, &c.Status, &payload, &result, &errorCode,
		&createdAt, &acceptedAt, &finishedAt, &expiresAt)
	if err != nil {
		return Command{}, fmt.Errorf("metadata: 扫描指令行失败: %w", err)
	}
	if err := json.Unmarshal([]byte(payload), &c.Payload); err != nil {
		return Command{}, fmt.Errorf("metadata: 解析指令参数失败: %w", err)
	}
	if result.Valid && result.String != "" {
		var r CommandResult
		if err := json.Unmarshal([]byte(result.String), &r); err != nil {
			return Command{}, fmt.Errorf("metadata: 解析指令回执失败: %w", err)
		}
		c.Result = &r
	}
	c.ErrorCode = errorCode.String
	c.CreatedAt = time.UnixMilli(createdAt)
	c.AcceptedAt = timeFromNull(acceptedAt)
	c.FinishedAt = timeFromNull(finishedAt)
	c.ExpiresAt = time.UnixMilli(expiresAt)
	return c, nil
}

// expireQueuedTx 把全库已过 expires_at 的 queued 置 expired（写 finished_at）。
func expireQueuedTx(ctx context.Context, tx *sql.Tx, now time.Time) (int64, error) {
	res, err := tx.ExecContext(ctx,
		`UPDATE device_commands
		 SET status = 'expired', finished_at = ?
		 WHERE status = 'queued' AND expires_at < ?`,
		now.UnixMilli(), now.UnixMilli(),
	)
	if err != nil {
		return 0, fmt.Errorf("metadata: 惰性过期指令失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("metadata: 读取过期结果失败: %w", err)
	}
	return n, nil
}

// expireQueuedForRoleTx 是 ListByRole 的惰性过期入口：只动该设备在该角色下
// 可见范围内的过期 queued（与拉取过滤条件一致）。
func expireQueuedForRoleTx(ctx context.Context, tx *sql.Tx, role, deviceID string, now time.Time) error {
	roleCol := "target_device_id"
	if role == CommandRoleSource {
		roleCol = "source_device_id"
	}
	q := `UPDATE device_commands
	      SET status = 'expired', finished_at = ?
	      WHERE status = 'queued' AND expires_at < ? AND ` + roleCol + ` = ?`
	if _, err := tx.ExecContext(ctx, q, now.UnixMilli(), now.UnixMilli(), deviceID); err != nil {
		return fmt.Errorf("metadata: 拉取前惰性过期失败: %w", err)
	}
	return nil
}

// cancelCommandsForDeviceTx 是撤销联动的核心：target 侧写 target_revoked、
// source 侧写 source_revoked，只动 queued，返回命中条数。设计成事务内函数，
// 供设备撤销路径共事务调用（接线在下一步）。
func cancelCommandsForDeviceTx(ctx context.Context, tx *sql.Tx, deviceID string, now time.Time) (int, error) {
	const q = `UPDATE device_commands
	           SET status = 'canceled', error_code = CASE
	               WHEN target_device_id = ? THEN 'target_revoked'
	               WHEN source_device_id = ? THEN 'source_revoked'
	           END,
	           finished_at = ?
	           WHERE status = 'queued' AND (target_device_id = ? OR source_device_id = ?)`
	res, err := tx.ExecContext(ctx, q, deviceID, deviceID, now.UnixMilli(), deviceID, deviceID)
	if err != nil {
		return 0, fmt.Errorf("metadata: 指令联动取消失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("metadata: 读取联动取消结果失败: %w", err)
	}
	return int(n), nil
}

// leaseActive 报告 running 指令的租约（accepted_at + 10 分钟）是否仍在有效期内。
func leaseActive(c Command, now time.Time) bool {
	return !c.AcceptedAt.IsZero() && now.Before(c.AcceptedAt.Add(CommandLeaseTTL))
}

// leaseExpired 报告 running 指令的租约是否已超时（accepted_at + 10 分钟 < now）。
func leaseExpired(c Command, now time.Time) bool {
	return c.AcceptedAt.IsZero() || !now.Before(c.AcceptedAt.Add(CommandLeaseTTL))
}

// DeleteFinishedCommandsBefore 物理删除 finished_at 早于 before 的终态指令行
// （P2-A2：done/failed/canceled/expired 保留 90 天后清理，P1-2.1 既定口径的落地）。
// 非终态行不碰：queued 走 expires_at 惰性过期（ExpireQueuedCommands），running 走
// 租约续期——清理只收终态，两者各管一头。幂等：已删的行第二遍不再命中。
func (d *DB) DeleteFinishedCommandsBefore(ctx context.Context, before time.Time) (int64, error) {
	res, err := d.ExecContext(ctx,
		`DELETE FROM device_commands
		  WHERE status IN ('done','failed','canceled','expired')
		    AND finished_at IS NOT NULL AND finished_at < ?`,
		before.UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("metadata: 清理终态指令失败: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}
