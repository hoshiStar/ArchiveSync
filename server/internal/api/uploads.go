// 本文件实现分块上传的三个 HTTP 端点与它们背后的编排服务。
//
// 为什么编排放在 api 包而不是 storage 或 metadata：
//   - storage 只管字节（临时文件、哈希、原子落位），它不该知道「对象」「版本」「changelog」；
//   - metadata 只管表（会话状态、对象、版本、变更），它不该知道磁盘怎么摆；
//   - 把「先落盘再落库」的先后顺序拼起来是编排职责，放 api 这一层最直白，
//     依赖方向也只是 api -> storage / metadata，不会出现环。
package api

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"archivesync/server/internal/metadata"
	"archivesync/server/internal/storage"
)

// 上传相关的错误码。沿用 {"error": "...", "message": "..."} 的错误体格式，
// 客户端靠 error 字段做分支，message 只给人看。
const (
	errCodeObjectTooLarge  = "object_too_large"
	errCodeHashMismatch    = "content_hash_mismatch"
	errCodeOffsetGap       = "offset_gap"
	errCodeChunkTooLarge   = "chunk_too_large"
	errCodeUploadClosed    = "upload_closed"
	errCodeUploadExpired   = "upload_expired"
	errCodeIncompleteBody  = "incomplete_upload"
	errCodeUploadAborted   = "upload_aborted"
	errCodeIdempotencyUsed = "idempotency_conflict"
	// errCodeBaseVersionConflict 表示客户端的基线版本已经过期：别的设备先提交了
	// 新版本，本次改动不能覆盖上去。
	errCodeBaseVersionConflict = "base_version_conflict"
	// errCodeInvalidBaseVersion 表示客户端给的 base_version_id 指向的版本不存在，
	// 或属于别的对象——属于客户端自己传错了。
	errCodeInvalidBaseVersion = "invalid_base_version"
)

// UploadsService 是分块上传的编排接口。
//
// 定义成接口而不是直接用具体类型，是为了让 handler 层可以注入替身测试错误分支；
// 生产路径由 NewUploadService 提供真实实现。
type UploadsService interface {
	// Create 开一个上传会话（或按幂等键复用）。
	Create(ctx context.Context, userID string, in UploadCreateInput) (UploadCreateResult, error)
	// Append 追加一个分块，返回服务端已接收的字节数。
	Append(ctx context.Context, userID, uploadID string, offset int64, body io.Reader) (UploadAppendResult, error)
	// Complete 校验哈希后把内容正式落成对象的一个新版本。
	Complete(ctx context.Context, userID, uploadID string) (UploadCompleteResult, error)
}

// UploadCreateInput 是开会话的入参（HTTP 层已做 JSON 解码）。
type UploadCreateInput struct {
	ObjectID       string
	FolderID       string
	LogicalPath    string
	Name           string
	Size           int64
	ContentHash    string
	IdempotencyKey string
	DeviceID       string
	// BaseVersionID 是客户端改动所依据的那个版本 ID。
	// 空串表示客户端没有基线，提交时不比对（保持旧客户端行为）。
	// 非空时在提交那一刻与对象当前版本比对，相等才提交，否则报冲突。
	BaseVersionID string
	// CheckpointKind 可选的版本检查点标记（P2-A5）：仅空或 session_end，
	// 其余 400——白名单不静默回落，仿 version_retention 先例。
	CheckpointKind string
}

// UploadCreateResult 是开会话的返回。
type UploadCreateResult struct {
	Session metadata.UploadSession
	Created bool
}

// UploadAppendResult 是追加分块的返回。
type UploadAppendResult struct {
	Session metadata.UploadSession
	// ByteOffset 是这次写入后服务端已接收的字节数。
	ByteOffset int64
}

// UploadCompleteResult 是提交的返回。
type UploadCompleteResult struct {
	Object  metadata.Object
	Version metadata.ObjectVersion
	Created bool
	// RetentionCapped 是提交后按目录策略裁剪时触发单对象字节上限的标记；
	// 裁剪失败或未装配裁剪钩子时为 false。
	RetentionCapped bool
}

// uploadService 是 UploadsService 的真实实现。
type uploadService struct {
	db    *metadata.DB
	store *storage.LocalStore
	// pruner 是可选的版本裁剪钩子。为 nil 时不裁剪，保持 #7 的原行为。
	// 用接口而不是 *lifecycleService，是为了让上传测试不必造完整生命周期服务。
	pruner versionPruner
}

// versionPruner 是「提交新版本后顺带裁剪旧版本」所需的最小能力。
type versionPruner interface {
	Prune(ctx context.Context, userID, objectID string) (PruneOutcome, error)
}

// NewUploadService 构造函数（不裁剪版本）。
func NewUploadService(db *metadata.DB, store *storage.LocalStore) UploadsService {
	return &uploadService{db: db, store: store}
}

// NewUploadServiceWithPruner 构造函数，提交新版本后自动裁剪该对象的旧版本。
//
// 裁剪失败不影响上传结果：版本已经落盘落库、客户端拿到的 200 是真的；
// 只是多留了旧版本，等下次提交或人工执行时再裁。把裁剪错误往上抛会让
// 一次成功的上传变成失败，用户会重传，反而多产生版本。
func NewUploadServiceWithPruner(db *metadata.DB, store *storage.LocalStore, pruner versionPruner) UploadsService {
	return &uploadService{db: db, store: store, pruner: pruner}
}

// Create 开一个上传会话。
//
// 4 GB 上限在写任何字节之前就拒掉：先收 4 GB 再报错，等于让用户白等一次传输。
// 上限是初值（设计文档第 172 行），所以错误码单独给出，方便将来放宽时客户端不改代码。
func (u *uploadService) Create(ctx context.Context, userID string, in UploadCreateInput) (UploadCreateResult, error) {
	if in.Size > storage.MaxObjectSize {
		return UploadCreateResult{}, storage.ErrSizeLimitExceeded
	}
	hash, err := storage.NormalizeContentHash(in.ContentHash)
	if err != nil {
		return UploadCreateResult{}, err
	}

	session, created, err := u.db.CreateUploadSession(ctx, userID, metadata.UploadSessionInput{
		ObjectID:       in.ObjectID,
		FolderID:       in.FolderID,
		LogicalPath:    in.LogicalPath,
		Name:           in.Name,
		Size:           in.Size,
		ContentHash:    hash,
		IdempotencyKey: in.IdempotencyKey,
		DeviceID:       in.DeviceID,
		BaseVersionID:  in.BaseVersionID,
		CheckpointKind: in.CheckpointKind,
	})
	if err != nil {
		return UploadCreateResult{}, err
	}
	return UploadCreateResult{Session: session, Created: created}, nil
}

// Append 追加一个分块。
//
// 顺序是「先按会话状态挡掉不该写的请求 → 再写临时文件 → 最后更新数据库偏移」。
// 反过来先更新偏移的话，写到一半失败会让数据库声称收到了实际不存在的字节，
// 客户端下次续传就会从错误位置开始。
func (u *uploadService) Append(
	ctx context.Context,
	userID, uploadID string,
	offset int64,
	body io.Reader,
) (UploadAppendResult, error) {
	session, err := u.db.GetUploadSession(ctx, userID, uploadID)
	if err != nil {
		return UploadAppendResult{}, err
	}
	if err := checkSessionWritable(session, time.Now()); err != nil {
		return UploadAppendResult{}, err
	}

	received, err := u.store.AppendChunk(ctx, session.ID, offset, body,
		session.ChunkSize, storage.MaxObjectSize)
	if err != nil {
		return UploadAppendResult{Session: session, ByteOffset: received}, err
	}

	session.ByteOffset = received
	if err := u.db.UpdateUploadOffset(ctx, userID, session.ID, received); err != nil {
		return UploadAppendResult{Session: session, ByteOffset: received}, err
	}
	return UploadAppendResult{Session: session, ByteOffset: received}, nil
}

// Complete 校验已接收内容的 SHA-256 与声明一致后落成新版本。
//
// 哈希不一致时「不落库不落盘」：不写任何元数据、不把临时文件移动到正式存储键。
// 临时文件保留在 tmp/ 下，客户端可以重传出错的分块后再 complete，
// 不必从头传一遍——这才是断点续传在真实网络下的用法。
func (u *uploadService) Complete(ctx context.Context, userID, uploadID string) (UploadCompleteResult, error) {
	session, err := u.db.GetUploadSession(ctx, userID, uploadID)
	if err != nil {
		return UploadCompleteResult{}, err
	}

	// 已经提交过：直接把当初的版本原样返回（网络重试不该再追加一个版本）。
	if session.Status == metadata.UploadStatusCompleted {
		obj, ver, created, err := u.db.CompleteUploadSession(ctx, userID, session.ID,
			session.ResultVersionID, "", session.ExpectedHash, session.TotalSize)
		if err != nil {
			return UploadCompleteResult{}, err
		}
		return UploadCompleteResult{Object: obj, Version: ver, Created: created}, nil
	}
	if err := checkSessionWritable(session, time.Now()); err != nil {
		return UploadCompleteResult{}, err
	}

	// 基线预检：在动磁盘之前先问一句「你改的那一版还是当前版本吗」。
	// 不做这一步的话，冲突的提交会先把临时文件挪到正式存储键，再在事务里被判冲突，
	// 白白在磁盘上留下一个没有版本行的孤儿文件，还得回滚删除。
	// 预检通过不代表一定没有冲突——事务里还会再判一次——但绝大多数冲突在这里就被挡下。
	if err := u.db.CheckBaseVersion(ctx, userID, session.TargetObjectID, session.BaseVersionID); err != nil {
		return UploadCompleteResult{}, err
	}

	size, err := u.store.PartSize(session.ID)
	if err != nil {
		return UploadCompleteResult{}, err
	}
	if size != session.TotalSize {
		// 字节数不符就别算哈希了：省一次全文件读取，错误信息也更直白。
		return UploadCompleteResult{}, storage.ErrIncompleteUpload
	}

	gotHash, _, err := u.store.HashPart(ctx, session.ID)
	if err != nil {
		return UploadCompleteResult{}, err
	}
	if !strings.EqualFold(gotHash, session.ExpectedHash) {
		return UploadCompleteResult{}, storage.ErrHashMismatch
	}

	// 版本 ID 与存储键在这里就定下来：内容按这个键落盘，元数据随后引用同一个键。
	// 反过来（先落库再落盘）会在落盘失败时留下指向不存在文件的版本行。
	versionID := metadata.NewVersionID()
	storageKey, err := storage.StorageKeyForVersion(session.TargetObjectID, versionID)
	if err != nil {
		return UploadCompleteResult{}, err
	}

	blob, err := u.store.CommitPart(ctx, session.ID, storageKey, gotHash)
	if err != nil {
		return UploadCompleteResult{}, err
	}

	obj, ver, created, err := u.db.CompleteUploadSession(ctx, userID, session.ID,
		versionID, blob.StorageKey, blob.ContentHash, blob.Size)
	if err != nil {
		// 元数据没写成功：把刚落位的正式文件删掉，避免留下「有文件没记录」的孤儿。
		// 这一步失败也只能放弃——但至少不会让正式存储键带着无主内容长期存在。
		if delErr := u.store.Delete(ctx, blob.StorageKey); delErr != nil {
			return UploadCompleteResult{}, errors.Join(err, delErr)
		}
		return UploadCompleteResult{}, err
	}

	// 走到这里说明本次调用真的追加了一个新版本：既已提交过的会话在上面就
	// 提前 return 了，不会重复追加。所以裁剪条件不能写成 created——created 的
	// 含义是「对象是这次新建的」，给已有对象追加第 2、3 个版本时它是 false，
	// 按 created 判断会导致只有首次上传才裁剪、之后版本无限堆积。
	result := UploadCompleteResult{Object: obj, Version: ver, Created: created}
	if u.pruner != nil {
		// 传入 ctx 会被请求结束取消；裁剪是提交后的收尾工作，用 WithoutCancel 让它跑完。
		out, pruneErr := u.pruner.Prune(context.WithoutCancel(ctx), userID, obj.ID)
		if pruneErr != nil {
			// 裁剪失败不影响上传结果，见 NewUploadServiceWithPruner 的注释。
			log.Printf("[prune] 提交新版本后裁剪旧版本失败（本次上传仍成功）: object_id=%s err=%v", obj.ID, pruneErr)
		} else {
			result.RetentionCapped = out.RetentionCapped
			if out.Pruned > 0 || out.FailedDeletes > 0 {
				log.Printf("[prune] 提交新版本后裁剪旧版本: object_id=%s 删除 %d 个版本，保留 %d 个，删盘失败 %d 个",
					obj.ID, out.Pruned, out.Remaining, out.FailedDeletes)
			}
		}
	}
	return result, nil
}

// checkSessionWritable 判断会话当前是否还能接收字节。
func checkSessionWritable(s metadata.UploadSession, now time.Time) error {
	switch {
	case s.Status == metadata.UploadStatusCompleted:
		return metadata.ErrUploadSessionCompleted
	case s.Status == metadata.UploadStatusAborted:
		return metadata.ErrUploadSessionAborted
	case s.Status == metadata.UploadStatusExpired:
		return metadata.ErrUploadSessionExpired
	case s.Expired(now):
		return metadata.ErrUploadSessionExpired
	}
	return nil
}

// uploadCreateRequest 是 POST /api/v1/uploads 的请求体。
//
// 没有 user_id / device_id：都从令牌取，客户端自报归属等于可以伪造归属。
type uploadCreateRequest struct {
	ObjectID       string `json:"object_id"`
	FolderID       string `json:"folder_id"`
	LogicalPath    string `json:"logical_path"`
	Name           string `json:"name"`
	Size           int64  `json:"size"`
	ContentHash    string `json:"content_hash"`
	IdempotencyKey string `json:"idempotency_key"`
	// BaseVersionID 是客户端改动所依据的版本 ID，可选。
	// 留空表示客户端没有基线，服务端提交时不比对。
	BaseVersionID string `json:"base_version_id"`
	// CheckpointKind 可选的版本检查点标记（P2-A5）：仅空或 session_end，
	// 其余 400——白名单不静默回落，仿 version_retention 先例。
	CheckpointKind string `json:"checkpoint_kind"`
}

// uploadCreateResponse 是开会话的响应体。
type uploadCreateResponse struct {
	UploadID   string `json:"upload_id"`
	ObjectID   string `json:"object_id"`
	ChunkSize  int64  `json:"chunk_size"`
	ByteOffset int64  `json:"byte_offset"`
	TotalSize  int64  `json:"total_size"`
	Status     string `json:"status"`
	ExpiresAt  string `json:"expires_at"`
	Created    bool   `json:"created"`
}

// handleCreateUpload 处理 POST /api/v1/uploads（受保护）。
func (s *Server) handleCreateUpload(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	id, svc, ok := s.uploadContext(w, r)
	if !ok {
		return
	}

	var req uploadCreateRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
			"请求体必须是 JSON，可含 object_id、folder_id、logical_path、name、size、content_hash、idempotency_key、base_version_id、checkpoint_kind 九个字段"))
		return
	}
	switch strings.TrimSpace(req.CheckpointKind) {
	case "", metadata.CheckpointKindSessionEnd:
	default:
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
			"checkpoint_kind 仅接受空或 session_end"))
		return
	}

	res, err := svc.Create(r.Context(), id.Principal, UploadCreateInput{
		ObjectID:       strings.TrimSpace(req.ObjectID),
		FolderID:       strings.TrimSpace(req.FolderID),
		LogicalPath:    strings.TrimSpace(req.LogicalPath),
		Name:           strings.TrimSpace(req.Name),
		Size:           req.Size,
		ContentHash:    req.ContentHash,
		IdempotencyKey: strings.TrimSpace(req.IdempotencyKey),
		DeviceID:       id.Device.ID,
		BaseVersionID:  strings.TrimSpace(req.BaseVersionID),
		CheckpointKind: strings.TrimSpace(req.CheckpointKind),
	})
	if err != nil {
		writeUploadError(w, err, "上传会话")
		return
	}

	writeJSON(w, http.StatusOK, uploadCreateResponse{
		UploadID:   res.Session.ID,
		ObjectID:   res.Session.TargetObjectID,
		ChunkSize:  res.Session.ChunkSize,
		ByteOffset: res.Session.ByteOffset,
		TotalSize:  res.Session.TotalSize,
		Status:     res.Session.Status,
		ExpiresAt:  formatTime(res.Session.ExpiresAt),
		Created:    res.Created,
	})
}

// uploadChunkResponse 是 PUT /api/v1/uploads/{id} 的响应体。
type uploadChunkResponse struct {
	UploadID   string `json:"upload_id"`
	ByteOffset int64  `json:"byte_offset"`
	TotalSize  int64  `json:"total_size"`
	ChunkSize  int64  `json:"chunk_size"`
}

// handleAppendUpload 处理 PUT /api/v1/uploads/{id}（受保护）。
//
// 请求体就是原始字节，不是 JSON：分块可能几百 KB 到 8 MB，
// 再包一层 base64 会多传 33% 且白白多一次解码拷贝。
// 偏移通过 ?offset= 查询参数给出，缺省表示「接着上次的位置继续」，
// 这样客户端在网络中断后不必先查一次再传。
func (s *Server) handleAppendUpload(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPut) {
		return
	}
	id, svc, ok := s.uploadContext(w, r)
	if !ok {
		return
	}

	uploadID := strings.TrimSpace(r.PathValue("id"))
	if uploadID == "" {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "路径缺少上传会话 ID"))
		return
	}

	// 限制请求体大小：一个分块最多 chunk_size（8 MB），留一点余量用于判断超限，
	// 再大的请求不必读进临时文件。
	limit := storage.DefaultChunkSize + 1
	body := http.MaxBytesReader(w, r.Body, limit)

	var offset int64 = -1
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
				"offset 必须是非负整数"))
			return
		}
		offset = parsed
	}
	if offset < 0 {
		// 没给偏移：从 0 开始写没意义（会覆盖已有内容），所以要求显式给出。
		// 客户端本来就知道自己传到哪了，会话里也带着 byte_offset。
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
			"缺少 offset 查询参数（服务端已接收的字节数见开会话与上次分块响应里的 byte_offset）"))
		return
	}

	res, err := svc.Append(r.Context(), id.Principal, uploadID, offset, body)
	if err != nil {
		writeUploadError(w, err, "上传会话")
		return
	}
	writeJSON(w, http.StatusOK, uploadChunkResponse{
		UploadID:   res.Session.ID,
		ByteOffset: res.ByteOffset,
		TotalSize:  res.Session.TotalSize,
		ChunkSize:  res.Session.ChunkSize,
	})
}

// uploadCompleteResponse 是 POST /api/v1/uploads/{id}/complete 的响应体。
type uploadCompleteResponse struct {
	Object  objectView  `json:"object"`
	Version versionView `json:"version"`
	Created bool        `json:"created"`
	// RetentionCapped：本次提交后的按目录策略裁剪触发了单对象字节上限。
	// 始终回（false 也回），旧客户端忽略未知字段不受影响。
	RetentionCapped bool `json:"retention_capped"`
}

// handleCompleteUpload 处理 POST /api/v1/uploads/{id}/complete（受保护）。
func (s *Server) handleCompleteUpload(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPost) {
		return
	}
	id, svc, ok := s.uploadContext(w, r)
	if !ok {
		return
	}

	uploadID := strings.TrimSpace(r.PathValue("id"))
	if uploadID == "" {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "路径缺少上传会话 ID"))
		return
	}

	res, err := svc.Complete(r.Context(), id.Principal, uploadID)
	if err != nil {
		writeUploadError(w, err, "上传会话")
		return
	}
	writeJSON(w, http.StatusOK, uploadCompleteResponse{
		Object:          newObjectView(res.Object),
		Version:         newVersionView(res.Version),
		Created:         res.Created,
		RetentionCapped: res.RetentionCapped,
	})
}

// uploadContext 取认证身份与上传服务，缺失时写响应并返回 false。
func (s *Server) uploadContext(w http.ResponseWriter, r *http.Request) (identity, UploadsService, bool) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errorBody(errCodeUnauthorized, "令牌无效或已失效"))
		return identity{}, nil, false
	}
	if s.upSvc == nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "上传服务未初始化"))
		return identity{}, nil, false
	}
	return id, s.upSvc, true
}

// writeUploadError 把存储与元数据层的哨兵错误映射成状态码与固定文案。
//
// 默认分支统一 500 且不带 err.Error()：SQL、磁盘路径、约束名都是内部细节，
// 一旦回给客户端，攻击者就能据此推断服务端目录结构与库表。
func writeUploadError(w http.ResponseWriter, err error, subject string) {
	switch {
	case errors.Is(err, storage.ErrSizeLimitExceeded):
		writeJSON(w, http.StatusRequestEntityTooLarge, errorBody(errCodeObjectTooLarge,
			"单文件超过 4 GB 上限，服务端无法接收"))
	case errors.Is(err, storage.ErrHashMismatch):
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeHashMismatch,
			"已接收内容的 SHA-256 与声明的 content_hash 不一致，请重传出错的分块后再提交"))
	case errors.Is(err, storage.ErrIncompleteUpload):
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeIncompleteBody,
			"已接收字节数与声明的 size 不一致，请先把剩余分块传完"))
	case errors.Is(err, storage.ErrOffsetGap):
		writeJSON(w, http.StatusConflict, errorBody(errCodeOffsetGap,
			"请求的 offset 超过了服务端已接收的字节数，请按响应里的 byte_offset 续传"))
	case errors.Is(err, storage.ErrChunkTooLarge):
		writeJSON(w, http.StatusRequestEntityTooLarge, errorBody(errCodeChunkTooLarge,
			"单个分块超过 8 MB，请拆小后重传"))
	case errors.Is(err, storage.ErrInvalidStorageKey):
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "请求参数不合法"))
	case errors.Is(err, metadata.ErrUploadSessionCompleted):
		writeJSON(w, http.StatusConflict, errorBody(errCodeUploadClosed,
			"该上传会话已提交完成，如需上传新版本请重新创建会话"))
	case errors.Is(err, metadata.ErrUploadSessionExpired):
		writeJSON(w, http.StatusGone, errorBody(errCodeUploadExpired,
			"该上传会话已过期，请重新创建会话"))
	case errors.Is(err, metadata.ErrUploadSessionAborted):
		writeJSON(w, http.StatusGone, errorBody(errCodeUploadAborted,
			"该上传会话已作废，请重新创建会话"))
	case errors.Is(err, metadata.ErrIdempotencyConflict):
		writeJSON(w, http.StatusConflict, errorBody(errCodeIdempotencyUsed,
			"该 idempotency_key 已用于内容不同的上传会话，请换一个键"))
	case errors.Is(err, metadata.ErrBaseVersionConflict):
		// 冲突不是客户端的错，也不是服务端的错：两边都基于同一版改，服务器只能
		// 保留先到的那份。客户端要自己去拉最新版本，把自己的改动作为冲突副本另传。
		writeJSON(w, http.StatusConflict, errorBody(errCodeBaseVersionConflict,
			"基线版本已被其它设备的新版本覆盖，本次改动未提交，请重新拉取最新版本后以冲突副本另传"))
	case errors.Is(err, metadata.ErrInvalidBaseVersion):
		// 基线指向的版本不存在或属于别的对象：客户端传错了版本 ID。
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidBaseVersion,
			"base_version_id 指向的版本不存在或不属于该对象"))
	case errors.Is(err, metadata.ErrUploadSessionNotFound):
		writeJSON(w, http.StatusNotFound, errorBody(errCodeNotFound, subject+"不存在"))
	case errors.Is(err, metadata.ErrObjectNotFound):
		// 单独一条：开会话时 object_id 指向的对象不存在也会走到这里。
		// 若与上一条合并成 subject+"不存在"，客户端会收到「上传会话不存在」——
		// 而它明明还没拿到会话 ID，这条消息只会把人引到错误的方向。
		writeJSON(w, http.StatusNotFound, errorBody(errCodeNotFound, "对象不存在"))
	case errors.Is(err, metadata.ErrInvalidInput):
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
			"请求字段不完整或取值越界"))
	case errors.Is(err, metadata.ErrPathConflict):
		writeJSON(w, http.StatusConflict, errorBody(errCodeConflict,
			"该逻辑路径已被占用，请换一个路径"))
	case errors.Is(err, metadata.ErrFolderNotFound):
		writeJSON(w, http.StatusNotFound, errorBody(errCodeNotFound, "文件夹不存在"))
	default:
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
	}
}
