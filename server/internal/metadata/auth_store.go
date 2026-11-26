// 本文件实现 auth.Store 与 device.Store 的 SQLite 落盘。
//
// 两条硬约束，改动这里之前先看：
//  1. 秘密材料只存 SHA-256 哈希，库里绝不出现配对码或会话令牌的明文（设计文档第 127 行）。
//  2. 撤销设备必须让该设备已签发的会话令牌立刻失效，所以 Revoke 在一个事务里
//     同时置 devices.revoked_at 与对应 credentials.revoked_at。
package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"archivesync/server/internal/auth"
	"archivesync/server/internal/device"
)

// DefaultUserID 是 MVP 单用户自建场景下的固定用户 ID。
//
// 设计文档第 168 行把认证定义为「设备配对码换会话令牌」，没有多租户概念：
// 一台私有服务器属于一个人，所有配对成功的设备都归属这个用户。
// 用固定 ID 而不是每次启动新建，保证重启后设备归属不变。
const DefaultUserID = "usr_local"

// EnsureUser 保证 users 表里存在指定用户，不存在则创建。
//
// 设备与凭据都有外键指向 users，所以第一次配对之前必须先把用户建出来。
func (d *DB) EnsureUser(ctx context.Context, userID, displayName string) error {
	if userID == "" {
		return fmt.Errorf("metadata: 用户 ID 不能为空")
	}
	const q = `INSERT INTO users (id, display_name, created_at) VALUES (?, ?, ?)
	           ON CONFLICT(id) DO NOTHING`
	if _, err := d.ExecContext(ctx, q, userID, displayName, time.Now().UnixMilli()); err != nil {
		return fmt.Errorf("metadata: 创建用户 %s 失败: %w", userID, err)
	}
	return nil
}

// CreatePairingCode 保存配对码哈希。明文由调用方持有，不进这个函数。
func (d *DB) CreatePairingCode(ctx context.Context, c auth.PairingCode) error {
	const q = `INSERT INTO credentials
	             (id, user_id, device_id, kind, secret_hash, expires_at, revoked_at, created_at)
	           VALUES (?, ?, NULL, 'pairing_code', ?, ?, NULL, ?)`
	if _, err := d.ExecContext(ctx, q,
		c.ID, c.UserID, c.Hash,
		c.ExpiresAt.UnixMilli(), c.CreatedAt.UnixMilli(),
	); err != nil {
		return fmt.Errorf("metadata: 保存配对码失败: %w", err)
	}
	return nil
}

// RedeemPairingCode 原子核销配对码并登记/复用设备、写入会话令牌哈希。
//
// 整个过程放在一个事务里：并发提交同一个配对码时，只有第一个 UPDATE 能命中
// revoked_at IS NULL 那一行，第二个的 RowsAffected 会是 0，直接被拒。
// 如果拆成「先查后改」的两次独立语句，两台设备会同时拿到有效凭据。
//
// 指纹复用（B3）：dev.Fingerprint 非空且命中同用户未撤销的同指纹设备行时，
// 沿用该行身份，刷新显示名/平台/活动时间，吊销该名下旧会话令牌，新令牌挂到
// 同一设备行；未命中才插入新设备行。被撤销的身份不参与复用。
func (d *DB) RedeemPairingCode(
	ctx context.Context,
	codeHash string,
	now time.Time,
	dev device.Device,
	tok auth.SessionToken,
) (device.Device, error) {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return device.Device{}, fmt.Errorf("metadata: 开启核销事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var (
		credID    string
		expiresAt sql.NullInt64
		revokedAt sql.NullInt64
	)
	err = tx.QueryRowContext(ctx,
		`SELECT id, expires_at, revoked_at FROM credentials
		 WHERE secret_hash = ? AND kind = 'pairing_code'`,
		codeHash,
	).Scan(&credID, &expiresAt, &revokedAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return device.Device{}, auth.ErrInvalidPairingCode
	case err != nil:
		return device.Device{}, fmt.Errorf("metadata: 查询配对码失败: %w", err)
	}

	// 已被核销过的码：一次性，二次使用一律无效。
	// 这里不区分「已用过」和「不存在」，避免把码的存在性泄漏给爆破方。
	if revokedAt.Valid {
		return device.Device{}, auth.ErrInvalidPairingCode
	}
	if !expiresAt.Valid || expiresAt.Int64 <= now.UnixMilli() {
		return device.Device{}, auth.ErrPairingCodeExpired
	}

	res, err := tx.ExecContext(ctx,
		`UPDATE credentials SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`,
		now.UnixMilli(), credID,
	)
	if err != nil {
		return device.Device{}, fmt.Errorf("metadata: 核销配对码失败: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil {
		return device.Device{}, fmt.Errorf("metadata: 读取核销结果失败: %w", err)
	} else if n != 1 {
		// 另一个请求抢先核销了同一个码。
		return device.Device{}, auth.ErrInvalidPairingCode
	}

	deviceID := dev.ID

	// 指纹复用：命中未撤销的同指纹身份行则沿用该行，不新建设备条目。
	if dev.Fingerprint != "" {
		var existingID string
		err = tx.QueryRowContext(ctx,
			`SELECT id FROM devices
			 WHERE user_id = ? AND fingerprint = ? AND revoked_at IS NULL`,
			dev.UserID, dev.Fingerprint,
		).Scan(&existingID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			// 未命中：走下面的新建设备行。
		case err != nil:
			return device.Device{}, fmt.Errorf("metadata: 查询指纹设备失败: %w", err)
		default:
			if _, err := tx.ExecContext(ctx,
				`UPDATE devices SET display_name = ?, platform = ?, fingerprint = ?, last_seen_at = ?
				 WHERE id = ?`,
				dev.DisplayName, dev.Platform, dev.Fingerprint, now.UnixMilli(), existingID,
			); err != nil {
				return device.Device{}, fmt.Errorf("metadata: 复用设备行失败: %w", err)
			}
			// 复用身份等于重新签发凭据：旧会话令牌一并吊销，不能让两份令牌同时有效。
			if _, err := tx.ExecContext(ctx,
				`UPDATE credentials SET revoked_at = ?
				 WHERE device_id = ? AND kind = 'session_token' AND revoked_at IS NULL`,
				now.UnixMilli(), existingID,
			); err != nil {
				return device.Device{}, fmt.Errorf("metadata: 吊销复用设备旧令牌失败: %w", err)
			}
			deviceID = existingID
		}
	}

	if deviceID == dev.ID {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO devices
			   (id, user_id, display_name, platform, fingerprint, revoked_at, last_seen_at, created_at)
			 VALUES (?, ?, ?, ?, ?, NULL, ?, ?)`,
			dev.ID, dev.UserID, dev.DisplayName, dev.Platform, dev.Fingerprint,
			now.UnixMilli(), dev.CreatedAt.UnixMilli(),
		); err != nil {
			return device.Device{}, fmt.Errorf("metadata: 登记设备失败: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO credentials
		   (id, user_id, device_id, kind, secret_hash, expires_at, revoked_at, created_at)
		 VALUES (?, ?, ?, 'session_token', ?, ?, NULL, ?)`,
		tok.ID, tok.UserID, deviceID, tok.Hash,
		tok.ExpiresAt.UnixMilli(), tok.CreatedAt.UnixMilli(),
	); err != nil {
		return device.Device{}, fmt.Errorf("metadata: 写入会话令牌失败: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return device.Device{}, fmt.Errorf("metadata: 提交核销事务失败: %w", err)
	}

	saved := device.Device{
		ID:          deviceID,
		UserID:      dev.UserID,
		DisplayName: dev.DisplayName,
		Platform:    dev.Platform,
		Fingerprint: dev.Fingerprint,
		LastSeenAt:  now,
		CreatedAt:   dev.CreatedAt,
	}
	return saved, nil
}

// LookupSessionToken 按令牌哈希取出令牌与所属设备，并判断是否仍然有效。
//
// 三种失效原因分别返回不同哨兵错误，但 HTTP 层对外统一回 401，
// 不告诉客户端「你的令牌是过期还是被撤销」——那属于服务端内部状态。
func (d *DB) LookupSessionToken(
	ctx context.Context,
	tokenHash string,
	now time.Time,
) (auth.SessionToken, device.Device, error) {
	const q = `SELECT c.id, c.user_id, COALESCE(c.device_id, ''), c.expires_at, c.revoked_at, c.created_at,
	                  d.id, d.user_id, d.display_name, d.platform, d.revoked_at, d.last_seen_at, d.created_at
	           FROM credentials c
	           JOIN devices d ON d.id = c.device_id
	           WHERE c.secret_hash = ? AND c.kind = 'session_token'`

	var (
		tok            auth.SessionToken
		tokExpires     sql.NullInt64
		tokRevoked     sql.NullInt64
		tokCreated     int64
		dev            device.Device
		devRevoked     sql.NullInt64
		devLastSeen    sql.NullInt64
		devCreated     int64
		scannedDevID   string
		scannedDevUser string
	)
	err := d.QueryRowContext(ctx, q, tokenHash).Scan(
		&tok.ID, &tok.UserID, &tok.DeviceID, &tokExpires, &tokRevoked, &tokCreated,
		&scannedDevID, &scannedDevUser, &dev.DisplayName, &dev.Platform,
		&devRevoked, &devLastSeen, &devCreated,
	)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return auth.SessionToken{}, device.Device{}, auth.ErrTokenNotFound
	case err != nil:
		return auth.SessionToken{}, device.Device{}, fmt.Errorf("metadata: 查询会话令牌失败: %w", err)
	}

	tok.Hash = tokenHash
	tok.CreatedAt = time.UnixMilli(tokCreated)
	if tokExpires.Valid {
		tok.ExpiresAt = time.UnixMilli(tokExpires.Int64)
	}
	dev.ID = scannedDevID
	dev.UserID = scannedDevUser
	dev.CreatedAt = time.UnixMilli(devCreated)
	if devRevoked.Valid {
		dev.RevokedAt = time.UnixMilli(devRevoked.Int64)
	}
	if devLastSeen.Valid {
		dev.LastSeenAt = time.UnixMilli(devLastSeen.Int64)
	}

	if tokRevoked.Valid {
		tok.RevokedAt = time.UnixMilli(tokRevoked.Int64)
		return tok, dev, auth.ErrTokenRevoked
	}
	// 设备被撤销等于它名下所有凭据失效，哪怕令牌本身没被单独撤销。
	if devRevoked.Valid {
		return tok, dev, auth.ErrTokenRevoked
	}
	if tokExpires.Valid && tokExpires.Int64 <= now.UnixMilli() {
		return tok, dev, auth.ErrTokenExpired
	}
	return tok, dev, nil
}

// List 列出某用户的设备。includeRevoked 为 false 时只返回未撤销设备；
// 已撤销的凭据条目默认不在设备管理列表里占位。
func (d *DB) List(ctx context.Context, userID string, includeRevoked bool) ([]device.Device, error) {
	q := `SELECT id, user_id, display_name, platform, fingerprint, revoked_at, last_seen_at, created_at
	           FROM devices WHERE user_id = ?`
	args := []any{userID}
	if !includeRevoked {
		q += ` AND revoked_at IS NULL`
	}
	q += ` ORDER BY created_at ASC`
	rows, err := d.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("metadata: 列出设备失败: %w", err)
	}
	defer rows.Close()

	var out []device.Device
	for rows.Next() {
		var (
			dev        device.Device
			revokedAt  sql.NullInt64
			lastSeenAt sql.NullInt64
			createdAt  int64
		)
		if err := rows.Scan(&dev.ID, &dev.UserID, &dev.DisplayName, &dev.Platform, &dev.Fingerprint,
			&revokedAt, &lastSeenAt, &createdAt); err != nil {
			return nil, fmt.Errorf("metadata: 扫描设备失败: %w", err)
		}
		dev.CreatedAt = time.UnixMilli(createdAt)
		if revokedAt.Valid {
			dev.RevokedAt = time.UnixMilli(revokedAt.Int64)
		}
		if lastSeenAt.Valid {
			dev.LastSeenAt = time.UnixMilli(lastSeenAt.Int64)
		}
		out = append(out, dev)
	}
	return out, rows.Err()
}

// Get 按 ID 取设备，不存在返回 device.ErrNotFound。
func (d *DB) Get(ctx context.Context, id string) (device.Device, error) {
	const q = `SELECT id, user_id, display_name, platform, fingerprint, revoked_at, last_seen_at, created_at
	           FROM devices WHERE id = ?`
	var (
		dev        device.Device
		revokedAt  sql.NullInt64
		lastSeenAt sql.NullInt64
		createdAt  int64
	)
	err := d.QueryRowContext(ctx, q, id).Scan(&dev.ID, &dev.UserID, &dev.DisplayName, &dev.Platform, &dev.Fingerprint,
		&revokedAt, &lastSeenAt, &createdAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return device.Device{}, device.ErrNotFound
	case err != nil:
		return device.Device{}, fmt.Errorf("metadata: 查询设备失败: %w", err)
	}
	dev.CreatedAt = time.UnixMilli(createdAt)
	if revokedAt.Valid {
		dev.RevokedAt = time.UnixMilli(revokedAt.Int64)
	}
	if lastSeenAt.Valid {
		dev.LastSeenAt = time.UnixMilli(lastSeenAt.Int64)
	}
	return dev, nil
}

// Revoke 撤销设备并同时吊销它名下所有未撤销的会话令牌。
//
// 两步必须在同一个事务里：只置 devices.revoked_at 而漏掉 credentials 的话，
// 旧令牌仍然能通过「令牌未撤销」的检查（虽然 LookupSessionToken 也会查设备状态，
// 但把凭据一起置撤销是纵深防御，也让「凭据已被撤销」这个事实在库里可查）。
func (d *DB) Revoke(ctx context.Context, userID, id string, at time.Time) error {
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("metadata: 开启撤销事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE devices SET revoked_at = ? WHERE id = ? AND user_id = ? AND revoked_at IS NULL`,
		at.UnixMilli(), id, userID,
	)
	if err != nil {
		return fmt.Errorf("metadata: 撤销设备失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("metadata: 读取撤销结果失败: %w", err)
	}
	if n == 0 {
		// 要么设备不存在/不属于该用户，要么早就撤销了。交给调用方判断。
		var revokedAt sql.NullInt64
		err := tx.QueryRowContext(ctx,
			`SELECT revoked_at FROM devices WHERE id = ? AND user_id = ?`, id, userID,
		).Scan(&revokedAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return device.ErrNotFound
		case err != nil:
			return fmt.Errorf("metadata: 确认设备状态失败: %w", err)
		}
		if revokedAt.Valid {
			return device.ErrAlreadyRevoked
		}
		return device.ErrNotFound
	}

	if _, err := tx.ExecContext(ctx,
		`UPDATE credentials SET revoked_at = ?
		 WHERE device_id = ? AND kind = 'session_token' AND revoked_at IS NULL`,
		at.UnixMilli(), id,
	); err != nil {
		return fmt.Errorf("metadata: 吊销设备令牌失败: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("metadata: 提交撤销事务失败: %w", err)
	}
	return nil
}

// Touch 更新设备最后活动时间。
func (d *DB) Touch(ctx context.Context, id string, at time.Time) error {
	const q = `UPDATE devices SET last_seen_at = ? WHERE id = ?`
	if _, err := d.ExecContext(ctx, q, at.UnixMilli(), id); err != nil {
		return fmt.Errorf("metadata: 更新设备活动时间失败: %w", err)
	}
	return nil
}
