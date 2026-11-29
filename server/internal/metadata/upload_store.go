// 本文件实现 upload_sessions 表的落盘：创建/读取/推进偏移/提交。
//
// 为什么单独一个文件：content_store.go 管的是「已存在的内容」的元数据，
// 上传会话管的是「内容还没到齐」的过程状态。两者生命周期不同，混在一起会
// 让 content_store.go 里那些「删除一律置墓碑」之类的硬约束读起来自相矛盾。
//
// 三条要点，改动前先看：
//  1. 上传会话不预先建 objects 行。新文件在提交前 objects 里没有记录，
//     所以目标位置存在 target_* 列里（见 migrations/0002_upload_targets.sql）。
//     这样用户中途放弃上传不会留下「有对象但没有内容」的空壳。
//  2. 提交（complete）必须在一个事务里同时完成：写 objects、追加
//     object_versions、回填 current_version_id、写一条 changelog、把会话置
//     completed。少一样客户端就会看到「内容到了但版本号没变」这类不一致。
//  3. 重复提交必须幂等。客户端网络重试可能连发两次 complete，第二次拿到
//     同一个版本，而不是又追加一个版本行——版本只增不改，重复追加就是污染历史。
package metadata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 上传会话状态，取值必须与迁移文件 upload_sessions.status 的 CHECK 约束一致。
const (
	UploadStatusOpen      = "open"
	UploadStatusCompleted = "completed"
	UploadStatusAborted   = "aborted"
	UploadStatusExpired   = "expired"
)

// 传输参数初值，与设计文档第 172 行、第 14 节第 7 条一致。
//
// 这里各写一份而不是跨包引用：metadata 不该依赖 storage（存储实现随时可能换），
// storage 也不该依赖 metadata。三处（本文件、storage 包、versioning 包）的值
// 必须相同，改动时同步改，测试里会交叉断言。
const (
	// DefaultUploadChunkSize 是分块大小初值 8 MB。
	DefaultUploadChunkSize int64 = 8 << 20
	// MaxUploadObjectSize 是单文件上限初值 4 GB。
	MaxUploadObjectSize int64 = 4 << 30
)

// DefaultUploadTTL 是上传会话的默认有效期。
//
// 定时长而不是短：断点续传的价值就在于「今天传一半，明天接着传」，
// 太短会让续传形同虚设；但也不能无限期，否则 tmp/ 目录会被废弃会话堆满。
const DefaultUploadTTL = 24 * time.Hour

// 上传会话相关的哨兵错误。HTTP 层按这些值映射状态码。
var (
	// ErrUploadSessionNotFound 表示会话不存在，或不属于当前用户（两种情况对外一致）。
	ErrUploadSessionNotFound = errors.New("metadata: 上传会话不存在")
	// ErrUploadSessionCompleted 表示会话已经提交过，不能再追加分块。
	ErrUploadSessionCompleted = errors.New("metadata: 上传会话已提交")
	// ErrUploadSessionExpired 表示会话已过期，需要重新创建。
	ErrUploadSessionExpired = errors.New("metadata: 上传会话已过期")
	// ErrUploadSessionAborted 表示会话已作废。
	ErrUploadSessionAborted = errors.New("metadata: 上传会话已作废")
	// ErrIdempotencyConflict 表示同一个幂等键被用于不同内容的会话。
	//
	// 这是客户端 bug 的典型症状（重试时把参数改了），必须报错而不是
	// 悄悄返回一个尺寸不对的旧会话——那样客户端会把内容传进错误的目标。
	ErrIdempotencyConflict = errors.New("metadata: 幂等键已用于不同内容的会话")
	// ErrBaseVersionConflict 表示提交时对象当前版本与客户端声明的基线版本不一致。
	//
	// 含义是：客户端改动所依据的那个版本，已经被别的设备提交的新版本顶掉了。
	// 这时服务端不能静默覆盖——只报告冲突，不写版本行、不写变更日志、
	// 不留正式存储文件。冲突副本由客户端生成后另传。
	ErrBaseVersionConflict = errors.New("metadata: 基线版本已过期，存在冲突")
	// ErrInvalidBaseVersion 表示 base_version_id 指向的版本不存在，或属于别的对象。
	//
	// 这是客户端 bug：它拿着一个服务端不认识的基线来提交，要么是本地状态
	// 过期到该重新拉取，要么是把别的对象的版本号填错了。两种都不该提交成功。
	ErrInvalidBaseVersion = errors.New("metadata: 基线版本无效")
)

// UploadSession 是一次分块上传的过程状态。
type UploadSession struct {
	ID              string
	UserID          string
	ObjectID        string // 提交成功后才有值
	DeviceID        string
	IdempotencyKey  string
	TotalSize       int64
	ChunkSize       int64
	ByteOffset      int64 // 服务端已接收的字节数
	ExpectedHash    string
	Status          string
	ResultVersionID string
	// BaseVersionID 是客户端改动所依据的那个版本 ID（客户端本地看到的当前版本）。
	// 空串表示客户端没有基线，提交时不比对，保持旧客户端的行为。
	BaseVersionID string
	// CheckpointKind 随会话保存的版本检查点标记（P2-A5）：仅 ''/'session_end'，
	// complete 时落到版本行；空串 = 既有行为（DDL 默认 recent）。
	CheckpointKind string
	// 目标位置：会话期间保存，提交时才写进 objects。
	TargetObjectID    string
	TargetFolderID    string
	TargetLogicalPath string
	TargetName        string
	ExpiresAt         time.Time
	CreatedAt         time.Time
	UpdatedAt         time.Time
}

// Closed 报告会话是否已经不能追加分块。
func (s UploadSession) Closed() bool { return s.Status != UploadStatusOpen }

// Expired 报告会话是否已过期（以给定时刻判断，便于测试注入时钟）。
func (s UploadSession) Expired(now time.Time) bool { return !now.Before(s.ExpiresAt) }

// UploadSessionInput 是创建会话的入参。
type UploadSessionInput struct {
	// ObjectID 为空表示新建对象（服务端生成 ID）；非空表示给已有对象上新版本。
	ObjectID string
	// BaseVersionID 是客户端改动所依据的那个版本 ID。
	//
	// 空串表示客户端没有基线，提交时不比对（完全保持旧客户端行为）；
	// 非空时在提交那一刻与 objects.current_version_id 比对，相等才提交。
	BaseVersionID string
	// FolderID / LogicalPath / Name 只在新建对象时需要。
	FolderID    string
	LogicalPath string
	Name        string

	Size        int64
	ContentHash string
	// IdempotencyKey 必填：客户端重试同一个请求不应该开出两个会话。
	IdempotencyKey string
	DeviceID       string
	// CheckpointKind 可选的版本检查点标记（P2-A5）：仅空或 session_end，
	// API 层白名单校验后透传；complete 时落到版本行。
	CheckpointKind string
	// ChunkSize 为 0 时用默认 8 MB。
	ChunkSize int64
	// TTL 为 0 时用 DefaultUploadTTL。
	TTL time.Duration
}

// CreateUploadSession 创建（或按幂等键复用）一个上传会话。
//
// 第二个返回值表示是否本次新建。幂等键已存在且参数一致时返回原会话，
// 参数不一致时返回 ErrIdempotencyConflict。
func (d *DB) CreateUploadSession(ctx context.Context, userID string, in UploadSessionInput) (UploadSession, bool, error) {
	if strings.TrimSpace(userID) == "" {
		return UploadSession{}, false, fmt.Errorf("%w: 用户 ID 不能为空", ErrInvalidInput)
	}
	if strings.TrimSpace(in.IdempotencyKey) == "" {
		return UploadSession{}, false, fmt.Errorf("%w: idempotency_key 不能为空", ErrInvalidInput)
	}
	if in.Size < 0 {
		return UploadSession{}, false, fmt.Errorf("%w: size 不能为负数", ErrInvalidInput)
	}
	if strings.TrimSpace(in.ContentHash) == "" {
		return UploadSession{}, false, fmt.Errorf("%w: content_hash 不能为空", ErrInvalidInput)
	}
	// logical_path 与 name 在开会话时就要有：CompleteUploadSession 第 364 行
	// 本来也会因为缺这两列报 ErrInvalidInput，但那是客户端把几 GB 内容全传完之后
	// 才发生的失败，和「folder_id 不存在」是同一类白费带宽的问题。
	// 这里提前到建会话时挡住，客户端拿到的第一个响应就是 400 invalid_request。
	if strings.TrimSpace(in.LogicalPath) == "" {
		return UploadSession{}, false, fmt.Errorf("%w: logical_path 不能为空", ErrInvalidInput)
	}
	if strings.TrimSpace(in.Name) == "" {
		return UploadSession{}, false, fmt.Errorf("%w: name 不能为空", ErrInvalidInput)
	}

	chunkSize := in.ChunkSize
	if chunkSize <= 0 {
		chunkSize = DefaultUploadChunkSize
	}
	ttl := in.TTL
	if ttl <= 0 {
		ttl = DefaultUploadTTL
	}

	now := time.Now()

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return UploadSession{}, false, fmt.Errorf("metadata: 开启上传会话事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 幂等键先查：命中就复用，避免客户端重试开出第二个会话（两个会话各自
	// 写一半内容，最后都会 complete 失败）。
	existing, err := getUploadSessionByIdemKeyTx(ctx, tx, userID, in.IdempotencyKey)
	switch {
	case err == nil:
		if !sameUploadTarget(existing, in) {
			return UploadSession{}, false, ErrIdempotencyConflict
		}
		if err := tx.Commit(); err != nil {
			return UploadSession{}, false, fmt.Errorf("metadata: 提交上传会话事务失败: %w", err)
		}
		return existing, false, nil
	case errors.Is(err, ErrUploadSessionNotFound):
		// 继续新建
	default:
		return UploadSession{}, false, err
	}

	// 目标位置先校验再建会话：folder_id 或 object_id 不存在时立刻失败。
	//
	// 为什么不等 complete 才失败（原先就是这么做的，端到端实测暴露了问题）：
	// 建会话不做校验时，客户端会拿到 200 + upload_id，然后把几百 MB 内容全传完，
	// 到 complete 才因为外键约束失败，而那条错误只能落成 500 internal_error
	// ——用户既丢了带宽，又拿不到「文件夹不存在」这个可执行的信息。
	// 现在提前到建会话时查一次库，非法目标直接返回 404 not_found。
	folderID := strings.TrimSpace(in.FolderID)
	if folderID != "" {
		if _, err := getFolderTx(ctx, tx, userID, folderID); err != nil {
			return UploadSession{}, false, err
		}
	}
	targetObjectID := strings.TrimSpace(in.ObjectID)
	if targetObjectID != "" {
		// 追加新版本：对象必须已存在且属于该用户，否则同样按不存在处理。
		if _, err := getObjectTx(ctx, tx, userID, targetObjectID); err != nil {
			return UploadSession{}, false, err
		}
	} else {
		targetObjectID = newID("obj")
	}

	// Store 层防御性白名单：API 层已校验，这里再挡一次（P2-A5）。
	if in.CheckpointKind != "" && in.CheckpointKind != CheckpointKindSessionEnd {
		return UploadSession{}, false, fmt.Errorf("%w: checkpoint_kind 仅接受空或 session_end", ErrInvalidInput)
	}

	sessionID := newID("upl")
	s := UploadSession{
		ID:                sessionID,
		UserID:            userID,
		DeviceID:          in.DeviceID,
		IdempotencyKey:    in.IdempotencyKey,
		TotalSize:         in.Size,
		ChunkSize:         chunkSize,
		ByteOffset:        0,
		ExpectedHash:      strings.ToLower(strings.TrimSpace(in.ContentHash)),
		Status:            UploadStatusOpen,
		BaseVersionID:     strings.TrimSpace(in.BaseVersionID),
		CheckpointKind:    strings.TrimSpace(in.CheckpointKind),
		TargetObjectID:    targetObjectID,
		TargetFolderID:    in.FolderID,
		TargetLogicalPath: in.LogicalPath,
		TargetName:        in.Name,
		ExpiresAt:         now.Add(ttl),
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	// object_id 列保持 NULL：它带外键指向 objects(id)，此刻对象还没建。
	const q = `INSERT INTO upload_sessions
	             (id, user_id, object_id, device_id, idempotency_key, total_size, chunk_size,
	              byte_offset, expected_hash, status, expires_at, created_at, updated_at,
	              target_object_id, target_folder_id, target_logical_path, target_name,
	              result_version_id, base_version_id, checkpoint_kind)
	           VALUES (?, ?, NULL, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?)`
	if _, err := tx.ExecContext(ctx, q,
		s.ID, userID, nullText(s.DeviceID), s.IdempotencyKey, s.TotalSize, s.ChunkSize,
		s.ExpectedHash, s.Status, s.ExpiresAt.UnixMilli(), now.UnixMilli(), now.UnixMilli(),
		s.TargetObjectID, s.TargetFolderID, s.TargetLogicalPath, s.TargetName,
		s.BaseVersionID, s.CheckpointKind,
	); err != nil {
		return UploadSession{}, false, fmt.Errorf("metadata: 创建上传会话失败: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return UploadSession{}, false, fmt.Errorf("metadata: 提交上传会话事务失败: %w", err)
	}
	return s, true, nil
}

// GetUploadSession 按 ID 读会话；不属于该用户时按不存在处理，防止用 ID 探测。
func (d *DB) GetUploadSession(ctx context.Context, userID, id string) (UploadSession, error) {
	const q = `SELECT ` + uploadSessionColumns + ` FROM upload_sessions WHERE id = ? AND user_id = ?`
	row := d.QueryRowContext(ctx, q, id, userID)
	s, err := scanUploadSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return UploadSession{}, ErrUploadSessionNotFound
	}
	if err != nil {
		return UploadSession{}, err
	}
	return s, nil
}

// UpdateUploadOffset 更新会话已接收字节数。
func (d *DB) UpdateUploadOffset(ctx context.Context, userID, id string, offset int64) error {
	if offset < 0 {
		return fmt.Errorf("%w: offset 不能为负数", ErrInvalidInput)
	}
	const q = `UPDATE upload_sessions SET byte_offset = ?, updated_at = ?
	           WHERE id = ? AND user_id = ? AND status = ?`
	res, err := d.ExecContext(ctx, q, offset, time.Now().UnixMilli(), id, userID, UploadStatusOpen)
	if err != nil {
		return fmt.Errorf("metadata: 更新上传偏移失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("metadata: 更新上传偏移失败: %w", err)
	}
	if n == 0 {
		// 没有更新到行：要么会话不存在/不属于该用户，要么已经不在 open 状态。
		// 再查一次把两者分开，好让 HTTP 层给出可操作的错误。
		s, getErr := d.GetUploadSession(ctx, userID, id)
		if getErr != nil {
			return getErr
		}
		if s.Closed() {
			return ErrUploadSessionCompleted
		}
		return ErrUploadSessionNotFound
	}
	return nil
}

// CompleteUploadSession 把一次上传正式落成对象的一个新版本。
//
// versionID / storageKey 由调用方（storage 层）提前确定：内容已经按这个键
// 落盘成功，元数据必须引用同一个键，所以不能再让这里自己生成。
//
// 幂等：会话已经是 completed 时，返回它当初提交的版本，created=false。
func (d *DB) CompleteUploadSession(
	ctx context.Context,
	userID, sessionID, versionID, storageKey, contentHash string,
	size int64,
) (Object, ObjectVersion, bool, error) {
	// 刻意不在这里校验 storageKey：会话已经 completed 时走的是「原样返回当初
	// 那个版本」的分支，根本用不到 storageKey，调用方传空串是正常情况。
	// 校验放到真正要建版本行之前。
	if strings.TrimSpace(versionID) == "" {
		return Object{}, ObjectVersion{}, false, fmt.Errorf("%w: 版本 ID 不能为空", ErrInvalidInput)
	}
	if size < 0 {
		return Object{}, ObjectVersion{}, false, fmt.Errorf("%w: size 不能为负数", ErrInvalidInput)
	}

	now := time.Now()

	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return Object{}, ObjectVersion{}, false, fmt.Errorf("metadata: 开启提交事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	session, err := getUploadSessionTx(ctx, tx, userID, sessionID)
	if err != nil {
		return Object{}, ObjectVersion{}, false, err
	}

	// 已完成：直接回当初的版本，不再追加行。
	if session.Status == UploadStatusCompleted {
		obj, objErr := getObjectTx(ctx, tx, userID, session.TargetObjectID)
		if objErr != nil {
			return Object{}, ObjectVersion{}, false, objErr
		}
		ver, verErr := getVersionTx(ctx, tx, session.ResultVersionID)
		if verErr != nil {
			return Object{}, ObjectVersion{}, false, verErr
		}
		return obj, ver, false, nil
	}
	if session.Status == UploadStatusAborted {
		return Object{}, ObjectVersion{}, false, ErrUploadSessionAborted
	}
	if session.Expired(now) {
		// 过期顺手落库，省得下次还要再判一遍。
		if _, uErr := tx.ExecContext(ctx,
			`UPDATE upload_sessions SET status = ?, updated_at = ? WHERE id = ?`,
			UploadStatusExpired, now.UnixMilli(), sessionID,
		); uErr != nil {
			return Object{}, ObjectVersion{}, false, fmt.Errorf("metadata: 标记会话过期失败: %w", uErr)
		}
		if cErr := tx.Commit(); cErr != nil {
			return Object{}, ObjectVersion{}, false, fmt.Errorf("metadata: 提交会话过期状态失败: %w", cErr)
		}
		return Object{}, ObjectVersion{}, false, ErrUploadSessionExpired
	}

	if strings.TrimSpace(session.TargetLogicalPath) == "" || strings.TrimSpace(session.TargetName) == "" {
		return Object{}, ObjectVersion{}, false, fmt.Errorf("%w: 会话缺少目标路径或文件名", ErrInvalidInput)
	}
	if strings.TrimSpace(storageKey) == "" {
		return Object{}, ObjectVersion{}, false, fmt.Errorf("%w: 存储键不能为空", ErrInvalidInput)
	}

	// 基线比对必须在这一刻、这个事务里做：会话里记的基线是客户端改动时看到的
	// 那个版本，只有在真正提交这一刻与对象当前版本比，才能保证「先提交的赢，
	// 后提交的那个拿到冲突而不是把别人的改动顶掉」。
	//
	// 放在抢占会话之前：冲突时整个事务回滚，会话仍是 open，客户端可以另建会话
	// 带着正确基线重传（冲突副本由客户端生成后另传）。
	if err := checkBaseVersionTx(ctx, tx, session); err != nil {
		return Object{}, ObjectVersion{}, false, err
	}

	// 抢占会话：只有把 status 从 open 改成 completed 的那个请求算提交成功。
	// 并发的第二个请求 RowsAffected=0，会走到下面的冲突分支重新读状态。
	//
	// 这里刻意不写 object_id：该列有外键指向 objects(id)，而 objects 行
	// 要到下面才建。先写它会立刻报 FOREIGN KEY constraint failed (787)。
	// object_id 与 result_version_id 等在对象落库之后再回填。
	const claim = `UPDATE upload_sessions
	               SET status = ?, byte_offset = ?, updated_at = ?
	               WHERE id = ? AND user_id = ? AND status = ?`
	res, err := tx.ExecContext(ctx, claim,
		UploadStatusCompleted, size, now.UnixMilli(),
		sessionID, userID, UploadStatusOpen,
	)
	if err != nil {
		return Object{}, ObjectVersion{}, false, wrapConstraint(err, "抢占上传会话失败")
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Object{}, ObjectVersion{}, false, fmt.Errorf("metadata: 抢占上传会话失败: %w", err)
	}
	if n == 0 {
		return Object{}, ObjectVersion{}, false, ErrUploadSessionCompleted
	}

	existing, err := getObjectTx(ctx, tx, userID, session.TargetObjectID)
	created := errors.Is(err, ErrObjectNotFound)
	if err != nil && !created {
		return Object{}, ObjectVersion{}, false, err
	}

	version := ObjectVersion{
		ID:             versionID,
		ObjectID:       session.TargetObjectID,
		StorageKey:     storageKey,
		ContentHash:    contentHash,
		Size:           size,
		DeviceID:       session.DeviceID,
		CreatedAt:      now,
		CheckpointKind: versionKindOrDefault(session.CheckpointKind),
	}

	operation := OpUpdate
	switch {
	case created:
		operation = OpCreate
	case existing.Tombstoned():
		operation = OpRestore
	}

	// 与 content_store.go 的 UpsertObject 同一顺序：先让 objects 行存在，
	// 再插版本行（object_versions.object_id 有外键指向 objects(id)）。
	if created {
		const insObject = `INSERT INTO objects
		                     (id, user_id, folder_id, logical_path, name, current_version_id,
		                      size, content_hash, tombstoned_at, created_at, updated_at)
		                   VALUES (?, ?, ?, ?, ?, NULL, ?, ?, NULL, ?, ?)`
		if _, err := tx.ExecContext(ctx, insObject,
			session.TargetObjectID, userID, nullText(session.TargetFolderID),
			session.TargetLogicalPath, session.TargetName,
			size, contentHash, now.UnixMilli(), now.UnixMilli(),
		); err != nil {
			return Object{}, ObjectVersion{}, false, wrapConstraint(err, "创建对象失败")
		}
	}

	const insVersion = `INSERT INTO object_versions
	                      (id, object_id, storage_key, content_hash, size, device_id,
	                       created_at, checkpoint_kind)
	                    VALUES (?, ?, ?, ?, ?, ?, ?, ?)`
	if _, err := tx.ExecContext(ctx, insVersion,
		version.ID, session.TargetObjectID, storageKey, contentHash, size,
		nullText(session.DeviceID), now.UnixMilli(),
		versionKindOrDefault(session.CheckpointKind),
	); err != nil {
		return Object{}, ObjectVersion{}, false, wrapConstraint(err, "写入对象版本失败")
	}

	if created {
		const setCurrent = `UPDATE objects SET current_version_id = ?, updated_at = ?
		                    WHERE id = ? AND user_id = ?`
		if _, err := tx.ExecContext(ctx, setCurrent, version.ID, now.UnixMilli(),
			session.TargetObjectID, userID,
		); err != nil {
			return Object{}, ObjectVersion{}, false, wrapConstraint(err, "回填当前版本失败")
		}
	} else {
		const updObject = `UPDATE objects
		                   SET folder_id = ?, logical_path = ?, name = ?, current_version_id = ?,
		                       size = ?, content_hash = ?, tombstoned_at = NULL, updated_at = ?
		                   WHERE id = ? AND user_id = ?`
		if _, err := tx.ExecContext(ctx, updObject,
			nullText(session.TargetFolderID), session.TargetLogicalPath, session.TargetName,
			version.ID, size, contentHash, now.UnixMilli(),
			session.TargetObjectID, userID,
		); err != nil {
			return Object{}, ObjectVersion{}, false, wrapConstraint(err, "更新对象失败")
		}
	}

	if err := insertChange(ctx, tx, userID, EntityObject, session.TargetObjectID,
		operation, version.ID, session.DeviceID, now,
	); err != nil {
		return Object{}, ObjectVersion{}, false, err
	}

	// 对象行此时才存在，现在才能回填外键列 object_id（见上面 claim 的注释）。
	const backfill = `UPDATE upload_sessions SET object_id = ?, result_version_id = ?
	                  WHERE id = ? AND user_id = ?`
	if _, err := tx.ExecContext(ctx, backfill, session.TargetObjectID, version.ID,
		sessionID, userID,
	); err != nil {
		return Object{}, ObjectVersion{}, false, wrapConstraint(err, "回填会话结果失败")
	}

	obj := Object{
		ID:               session.TargetObjectID,
		UserID:           userID,
		FolderID:         session.TargetFolderID,
		LogicalPath:      session.TargetLogicalPath,
		Name:             session.TargetName,
		CurrentVersionID: version.ID,
		Size:             size,
		ContentHash:      contentHash,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if !created {
		obj.CreatedAt = existing.CreatedAt
	}

	if err := tx.Commit(); err != nil {
		return Object{}, ObjectVersion{}, false, fmt.Errorf("metadata: 提交对象写入失败: %w", err)
	}
	return obj, version, created, nil
}

// checkBaseVersionTx 在提交事务内校验客户端给的基线版本。
//
// 规则：
//   - 没有基线（空串）：不做任何校验，保持旧客户端的行为。
//   - 基线指向的版本不存在、或属于别的对象：基线无效，报 ErrInvalidBaseVersion。
//   - 基线是这个对象的版本，但不是对象当前版本：基线已过期，报 ErrBaseVersionConflict。
//
// 整个判断必须在同一个写事务里完成：先读当前版本、再写新版本，中间不能有别的
// 写入插进来，否则「读到的是旧版本、写进去的是新版本」就会把别人的改动顶掉。
// 数据库连接串已开启写事务立即取锁（_txlock=immediate），两个并发提交会排队，
// 后到的那个一定会读到前一个刚写进去的当前版本。
func checkBaseVersionTx(ctx context.Context, tx *sql.Tx, session UploadSession) error {
	base := strings.TrimSpace(session.BaseVersionID)
	if base == "" {
		return nil
	}

	obj, err := getObjectTx(ctx, tx, session.UserID, session.TargetObjectID)
	if errors.Is(err, ErrObjectNotFound) {
		return fmt.Errorf("%w: 对象 %s 不存在", ErrInvalidBaseVersion, session.TargetObjectID)
	}
	if err != nil {
		return err
	}

	ver, err := getVersionTx(ctx, tx, base)
	if errors.Is(err, ErrObjectNotFound) {
		return fmt.Errorf("%w: 版本 %s 不存在", ErrInvalidBaseVersion, base)
	}
	if err != nil {
		return err
	}
	if ver.ObjectID != obj.ID {
		return fmt.Errorf("%w: 版本 %s 不属于对象 %s", ErrInvalidBaseVersion, base, obj.ID)
	}

	return compareCurrentVersion(obj, base)
}

// compareCurrentVersion 比对对象当前版本与客户端基线。
//
// 基线为空表示客户端没有基线，不做校验；基线与当前版本不一致表示在客户端
// 改动之后、这次提交之前，有别的设备提交了新版本，本次改动必须报冲突而不是
// 覆盖上去。
func compareCurrentVersion(obj Object, base string) error {
	base = strings.TrimSpace(base)
	if base == "" {
		return nil
	}
	if obj.CurrentVersionID != base {
		return fmt.Errorf("%w: 基线 %s 与当前版本 %s 不一致",
			ErrBaseVersionConflict, base, obj.CurrentVersionID)
	}
	return nil
}

// CheckBaseVersion 在事务外做提交前的预检：判断客户端给的基线此刻是否还有效。
//
// 用途是让提交请求在动磁盘之前就发现冲突：冲突时不写版本行、不写变更日志、
// 也不把临时文件挪到正式存储键，临时文件保留，客户端可以重新取最新版本后
// 另建会话重传。
//
// 预检只是提前告知，最终判定仍在 CompleteUploadSession 的事务里做一次；
// 预检通过之后、事务判定之前如果别人抢先提交，事务里会再拦一次。
func (d *DB) CheckBaseVersion(ctx context.Context, userID, objectID, baseVersionID string) error {
	base := strings.TrimSpace(baseVersionID)
	if base == "" {
		return nil
	}

	obj, err := d.GetObject(ctx, userID, objectID)
	if errors.Is(err, ErrObjectNotFound) {
		return fmt.Errorf("%w: 对象 %s 不存在", ErrInvalidBaseVersion, objectID)
	}
	if err != nil {
		return err
	}

	ver, err := d.GetVersion(ctx, base)
	if errors.Is(err, ErrObjectNotFound) {
		return fmt.Errorf("%w: 版本 %s 不存在", ErrInvalidBaseVersion, base)
	}
	if err != nil {
		return err
	}
	if ver.ObjectID != obj.ID {
		return fmt.Errorf("%w: 版本 %s 不属于对象 %s", ErrInvalidBaseVersion, base, obj.ID)
	}

	return compareCurrentVersion(obj, base)
}

// AbortUploadSession 把会话置为作废（客户端主动放弃时调用）。幂等。
func (d *DB) AbortUploadSession(ctx context.Context, userID, id string) error {
	const q = `UPDATE upload_sessions SET status = ?, updated_at = ?
	           WHERE id = ? AND user_id = ? AND status = ?`
	res, err := d.ExecContext(ctx, q, UploadStatusAborted, time.Now().UnixMilli(),
		id, userID, UploadStatusOpen)
	if err != nil {
		return fmt.Errorf("metadata: 作废上传会话失败: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("metadata: 作废上传会话失败: %w", err)
	}
	if n == 0 {
		s, getErr := d.GetUploadSession(ctx, userID, id)
		if getErr != nil {
			return getErr
		}
		if s.Status == UploadStatusAborted {
			return nil // 幂等
		}
		return ErrUploadSessionCompleted
	}
	return nil
}

// NewVersionID 生成一个对象版本 ID。
//
// 导出是因为分块上传的提交路径需要「先按这个 ID 把内容落到正式存储键，
// 再让元数据引用同一个键」：版本 ID 必须在落盘之前就确定，
// 不能等元数据层自己生成（那样磁盘上的键和数据库里的键对不上）。
func NewVersionID() string { return newID("ver") }

// uploadSessionColumns 是查会话时统一的列清单，保证各处扫描顺序一致。
const uploadSessionColumns = `id, user_id, object_id, device_id, idempotency_key,
	       total_size, chunk_size, byte_offset, expected_hash, status, result_version_id,
	       target_object_id, target_folder_id, target_logical_path, target_name,
	       expires_at, created_at, updated_at, base_version_id, checkpoint_kind`

// scanUploadSession 把一行扫成 UploadSession。
func scanUploadSession(row rowScanner) (UploadSession, error) {
	var (
		s         UploadSession
		objectID  sql.NullString
		deviceID  sql.NullString
		expiresAt int64
		createdAt int64
		updatedAt int64
	)
	if err := row.Scan(&s.ID, &s.UserID, &objectID, &deviceID, &s.IdempotencyKey,
		&s.TotalSize, &s.ChunkSize, &s.ByteOffset, &s.ExpectedHash, &s.Status, &s.ResultVersionID,
		&s.TargetObjectID, &s.TargetFolderID, &s.TargetLogicalPath, &s.TargetName,
		&expiresAt, &createdAt, &updatedAt, &s.BaseVersionID, &s.CheckpointKind,
	); err != nil {
		return UploadSession{}, err
	}
	s.ObjectID = objectID.String
	s.DeviceID = deviceID.String
	s.ExpiresAt = time.UnixMilli(expiresAt)
	s.CreatedAt = time.UnixMilli(createdAt)
	s.UpdatedAt = time.UnixMilli(updatedAt)
	return s, nil
}

// getUploadSessionTx 在事务内按 ID 读会话。
func getUploadSessionTx(ctx context.Context, tx *sql.Tx, userID, id string) (UploadSession, error) {
	const q = `SELECT ` + uploadSessionColumns + ` FROM upload_sessions WHERE id = ? AND user_id = ?`
	row := tx.QueryRowContext(ctx, q, id, userID)
	s, err := scanUploadSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return UploadSession{}, ErrUploadSessionNotFound
	}
	if err != nil {
		return UploadSession{}, err
	}
	return s, nil
}

// getUploadSessionByIdemKeyTx 在事务内按幂等键读会话。
func getUploadSessionByIdemKeyTx(ctx context.Context, tx *sql.Tx, userID, key string) (UploadSession, error) {
	const q = `SELECT ` + uploadSessionColumns + ` FROM upload_sessions
	           WHERE user_id = ? AND idempotency_key = ?`
	row := tx.QueryRowContext(ctx, q, userID, key)
	s, err := scanUploadSession(row)
	if errors.Is(err, sql.ErrNoRows) {
		return UploadSession{}, ErrUploadSessionNotFound
	}
	if err != nil {
		return UploadSession{}, err
	}
	return s, nil
}

// getVersionTx 在事务内按版本 ID 读版本行。
func getVersionTx(ctx context.Context, tx *sql.Tx, id string) (ObjectVersion, error) {
	const q = `SELECT id, object_id, storage_key, content_hash, size, device_id, created_at,
	                  pinned, pin_expires_at, checkpoint_kind
	           FROM object_versions WHERE id = ?`
	var (
		v          ObjectVersion
		deviceID   sql.NullString
		createdAt  int64
		pinned     int64
		pinExpires sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, q, id).Scan(&v.ID, &v.ObjectID, &v.StorageKey,
		&v.ContentHash, &v.Size, &deviceID, &createdAt,
		&pinned, &pinExpires, &v.CheckpointKind)
	if errors.Is(err, sql.ErrNoRows) {
		return ObjectVersion{}, ErrObjectNotFound
	}
	if err != nil {
		return ObjectVersion{}, fmt.Errorf("metadata: 读取对象版本失败: %w", err)
	}
	v.DeviceID = deviceID.String
	v.CreatedAt = time.UnixMilli(createdAt)
	v.Pinned = pinned != 0
	v.PinExpiresAt = timeFromNull(pinExpires)
	return v, nil
}

// sameUploadTarget 判断幂等命中的旧会话与新请求是否指向同一目标同一内容。
func sameUploadTarget(s UploadSession, in UploadSessionInput) bool {
	if s.TotalSize != in.Size {
		return false
	}
	if !strings.EqualFold(s.ExpectedHash, strings.TrimSpace(in.ContentHash)) {
		return false
	}
	if objID := strings.TrimSpace(in.ObjectID); objID != "" && s.TargetObjectID != objID {
		return false
	}
	return true
}
