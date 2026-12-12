// 本文件实现元数据落盘相关的 HTTP 端点（任务 #4 的对外契约）。
//
// 端点清单：
//
//	GET    /api/v1/folders            列出文件夹与 sync_mode（受保护）
//	PUT    /api/v1/folders/{id}       设置 sync_mode / 建文件夹（受保护）
//	GET    /api/v1/objects?folder=    列出对象，默认排除墓碑（受保护）
//	PUT    /api/v1/objects/{id}       写入/更新对象元数据（受保护）
//	DELETE /api/v1/objects/{id}       置墓碑（逻辑删除，不物理删）（受保护）
//	GET    /api/v1/changelog?since=   增量拉取变更（受保护）
//
// 设计要点：
//   - 全部挂在 requireAuth 后面，user_id 一律取自令牌，不接受请求体里的 user_id
//     （否则任何客户端都能写别人的数据）。
//   - device_id 同样取自令牌对应的设备，不信任请求体：版本归属必须可追溯。
//   - 错误体统一 errorBody，绝不把 err.Error() 写进响应。
package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"archivesync/server/internal/metadata"
)

// 元数据端点专用的错误码。与 #3 的码并列，构成完整的对外契约。
const (
	errCodeConflict           = "conflict"
	errCodeBadSyncMode        = "invalid_sync_mode"
	errCodeInvalidRetention   = "invalid_version_retention"
	errCodeInvalidConflict    = "invalid_conflict_policy"
	errCodeVersionPruned      = "version_pruned"
	errCodeObjectInRecycleBin = "object_in_recycle_bin"
	errCodeFolderNotEmpty     = "folder_not_empty"
)

// MetadataService 是 api 包对元数据落盘服务的最小依赖，由 *metadata.DB 满足。
type MetadataService interface {
	// ListFolders 列出本用户所有文件夹。
	ListFolders(ctx context.Context, userID string) ([]metadata.Folder, error)
	// UpsertFolder 创建或更新文件夹，第二返回值表示是否本次新建。
	UpsertFolder(ctx context.Context, userID string, in metadata.FolderInput) (metadata.Folder, bool, error)
	// DeleteFolder 软删文件夹（只写 deleted_at，不级联）。第二返回值表示
	// 是否本来就已经删过（幂等重试）。目录下仍有未墓碑对象或未删子目录时
	// 返回 *metadata.FolderNotEmptyError，且不落库。
	DeleteFolder(ctx context.Context, userID, id string, at time.Time) (metadata.Folder, bool, error)
	// ListObjects 列出对象；includeTombstoned 为 false 时排除回收站里的。
	ListObjects(ctx context.Context, userID, folderID string, includeTombstoned bool) ([]metadata.Object, error)
	// GetObject 取单个对象（含回收站里的）；不存在或不属于本用户时返回
	// metadata.ErrObjectNotFound。客户端靠它拿到 current_version_id，
	// 那是下次上传要带的基线版本。
	GetObject(ctx context.Context, userID, id string) (metadata.Object, error)
	// UpsertObject 写入对象元数据并追加版本，第三返回值表示是否本次新建。
	UpsertObject(ctx context.Context, userID string, in metadata.ObjectInput) (metadata.Object, metadata.ObjectVersion, bool, error)
	// TombstoneObject 把对象置入回收站（逻辑删除）。
	TombstoneObject(ctx context.Context, userID, id string, at time.Time) (metadata.Object, error)
	// ListChanges 返回 seq > since 的变更与当前最新 seq。
	ListChanges(ctx context.Context, userID string, since int64, limit int) ([]metadata.Change, int64, error)
	// ListVersions 按创建时间倒序返回某对象的历史版本（回滚候选）。
	ListVersions(ctx context.Context, userID, objectID string, limit int) ([]metadata.ObjectVersion, error)
	// RestoreVersion 把对象内容指回某个历史版本，并写一条 op=restore 变更。
	// 第二个返回值是恢复前的 current_version_id（previous_version_id），
	// 客户端拿它做「撤销」；目标已是当前版本（幂等）时与目标版本相同。
	RestoreVersion(ctx context.Context, userID, objectID, versionID, deviceID string, at time.Time) (metadata.Object, string, error)
	// GetFolder 按 ID 读文件夹（版本列表的 retention 概要从对象反查目录策略）。
	GetFolder(ctx context.Context, userID, id string) (metadata.Folder, error)
	// PinVersion 手动固定 / 取消固定一个版本，并记录设备与时间。
	PinVersion(ctx context.Context, userID, versionID string, pinned bool,
		expiresAt *time.Time, deviceID string, at time.Time) (metadata.ObjectVersion, error)
	// GetVersion 按 ID 读一条版本行（P0-4.1）：handleGetObject 拿它回查
	// current_version_device_id，供 agent 的接力分级判定。版本 ID 来自
	// 已认证对象自身的 current_version_id，不构成越权通道。
	GetVersion(ctx context.Context, versionID string) (metadata.ObjectVersion, error)
	// SummarizeStorage 聚合本用户的版本占用（P1-2.5，契约 §4.6）：
	// 全部版本字节 / 回收站占用 / 按目录分组明细。磁盘余量不在这取——
	// 它是平台相关统计，handler 用 diskUsage()（diskusage_*.go）另取。
	SummarizeStorage(ctx context.Context, userID string) (metadata.StorageSummary, error)
}

// folderView 是对外的文件夹表示。
//
// sync_mode 原样透出三态（inherit/sync/localOnly）；客户端自己按父链推导
// 有效值，服务端不替它算——设计文档第 116/123 行把 syncEnabled 留在客户端。
type folderView struct {
	ID               string `json:"id"`
	ParentID         string `json:"parent_id,omitempty"`
	LogicalPath      string `json:"logical_path"`
	Name             string `json:"name"`
	SyncMode         string `json:"sync_mode"`
	VersionRetention string `json:"version_retention"`
	ConflictPolicy   string `json:"conflict_policy"`
	Deleted          bool   `json:"deleted"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
}

// newFolderView 把内部结构转成对外 JSON。
func newFolderView(f metadata.Folder) folderView {
	return folderView{
		ID:               f.ID,
		ParentID:         f.ParentID,
		LogicalPath:      f.LogicalPath,
		Name:             f.Name,
		SyncMode:         f.SyncMode,
		VersionRetention: f.VersionRetention,
		ConflictPolicy:   f.ConflictPolicy,
		Deleted:          f.Deleted(),
		CreatedAt:        formatTime(f.CreatedAt),
		UpdatedAt:        formatTime(f.UpdatedAt),
	}
}

// objectView 是对外的对象表示。
//
// TombstonedAt 只在对象已进回收站时出现（omitempty）；验收时要能据此断言
// 「删除时间确实落了盘」，而不只是数一数条数。
// CurrentVersionDeviceID 只在单对象 GET 与 PUT 响应里出现（P0-4.1，见
// handleGetObject / handlePutObject）：列表端点不逐对象回查版本行，
// 那是 N+1 查询且列表场景用不到。客户端拿它做接力分级判定（契约 §4.1）。
type objectView struct {
	ID                     string `json:"id"`
	FolderID               string `json:"folder_id,omitempty"`
	LogicalPath            string `json:"logical_path"`
	Name                   string `json:"name"`
	CurrentVersionID       string `json:"current_version_id,omitempty"`
	CurrentVersionDeviceID string `json:"current_version_device_id,omitempty"`
	Size                   int64  `json:"size"`
	ContentHash            string `json:"content_hash"`
	Tombstoned             bool   `json:"tombstoned"`
	TombstonedAt           string `json:"tombstoned_at,omitempty"`
	CreatedAt              string `json:"created_at"`
	UpdatedAt              string `json:"updated_at"`
}

// newObjectView 把内部结构转成对外 JSON。
func newObjectView(o metadata.Object) objectView {
	v := objectView{
		ID:               o.ID,
		FolderID:         o.FolderID,
		LogicalPath:      o.LogicalPath,
		Name:             o.Name,
		CurrentVersionID: o.CurrentVersionID,
		Size:             o.Size,
		ContentHash:      o.ContentHash,
		Tombstoned:       o.Tombstoned(),
		CreatedAt:        formatTime(o.CreatedAt),
		UpdatedAt:        formatTime(o.UpdatedAt),
	}
	if !o.TombstonedAt.IsZero() {
		v.TombstonedAt = formatTime(o.TombstonedAt)
	}
	return v
}

// versionView 是对外的版本表示。
type versionView struct {
	ID          string `json:"id"`
	ObjectID    string `json:"object_id"`
	StorageKey  string `json:"storage_key"`
	ContentHash string `json:"content_hash"`
	Size        int64  `json:"size"`
	DeviceID    string `json:"device_id,omitempty"`
	CreatedAt   string `json:"created_at"`
}

// changeView 是对外的一条变更记录。
type changeView struct {
	Seq        int64  `json:"seq"`
	EntityType string `json:"entity_type"`
	EntityID   string `json:"entity_id"`
	Operation  string `json:"operation"`
	VersionID  string `json:"version_id,omitempty"`
	DeviceID   string `json:"device_id,omitempty"`
	CreatedAt  string `json:"created_at"`
}

// foldersResponse 是 GET /api/v1/folders 的响应体。
type foldersResponse struct {
	Folders []folderView `json:"folders"`
}

// handleListFolders 处理 GET /api/v1/folders（受保护）。
func (s *Server) handleListFolders(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	id, svc, ok := s.metadataContext(w, r)
	if !ok {
		return
	}

	list, err := svc.ListFolders(r.Context(), id.Principal)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
		return
	}

	out := foldersResponse{Folders: make([]folderView, 0, len(list))}
	for _, f := range list {
		out.Folders = append(out.Folders, newFolderView(f))
	}
	writeJSON(w, http.StatusOK, out)
}

// folderPutRequest 是 PUT /api/v1/folders/{id} 的请求体。
//
// 所有字段可空：更新时留空即保持原值；新建时 logical_path 与 name 必填。
// sync_mode 给非法值时返回 400，不静默回落成 inherit——静默回落会让用户
// 以为自己设了「仅本地」，实际却在上传。
type folderPutRequest struct {
	LogicalPath string `json:"logical_path"`
	Name        string `json:"name"`
	ParentID    string `json:"parent_id"`
	SyncMode    string `json:"sync_mode"`
	// P0-2.2：保留/冲突策略，可省略。省略即保持原值（新建取默认值），
	// 旧客户端不带这两个字段时行为与此前完全一致。
	VersionRetention string `json:"version_retention"`
	ConflictPolicy   string `json:"conflict_policy"`
}

// folderPutResponse 是 PUT /api/v1/folders/{id} 的响应体。
type folderPutResponse struct {
	Folder  folderView `json:"folder"`
	Created bool       `json:"created"`
}

// handleFolderByID 按方法分发 /api/v1/folders/{id} 的 PUT 与 DELETE。
//
// 与 handleObjectByID 同理：同一路径多个方法共用一个注册点，405 的 Allow 头
// 才能把两种方法都列出来；拆成两个注册点会互相覆盖。
func (s *Server) handleFolderByID(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPut:
		s.handlePutFolder(w, r)
	case http.MethodDelete:
		s.handleDeleteFolder(w, r)
	default:
		allowMethod(w, r, http.MethodPut, http.MethodDelete)
	}
}

// handlePutFolder 处理 PUT /api/v1/folders/{id}（受保护）。
func (s *Server) handlePutFolder(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPut) {
		return
	}
	id, svc, ok := s.metadataContext(w, r)
	if !ok {
		return
	}

	folderID := strings.TrimSpace(r.PathValue("id"))
	if folderID == "" {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "路径缺少文件夹 ID"))
		return
	}

	var req folderPutRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
			"请求体必须是 JSON，可含 logical_path、name、parent_id、sync_mode 四个字符串字段"))
		return
	}

	if req.SyncMode != "" && !metadata.ValidSyncMode(req.SyncMode) {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeBadSyncMode,
			"sync_mode 必须是 inherit、sync 或 localOnly 之一"))
		return
	}
	// 白名单校验在 handler 层就拒掉：非法枚举 400 且不落库，与 sync_mode 同理——
	// 静默回落会让用户以为自己设了分层保留，实际还在按 5 版裁剪。
	if req.VersionRetention != "" && !metadata.ValidVersionRetention(req.VersionRetention) {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRetention,
			"version_retention 必须是 count 或 tiered 之一"))
		return
	}
	if req.ConflictPolicy != "" && !metadata.ValidConflictPolicy(req.ConflictPolicy) {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidConflict,
			"conflict_policy 必须是 keep_both、lww 或 handoff 之一"))
		return
	}

	f, created, err := svc.UpsertFolder(r.Context(), id.Principal, metadata.FolderInput{
		ID:               folderID,
		LogicalPath:      req.LogicalPath,
		Name:             req.Name,
		ParentID:         req.ParentID,
		SyncMode:         req.SyncMode,
		VersionRetention: req.VersionRetention,
		ConflictPolicy:   req.ConflictPolicy,
	})
	if err != nil {
		s.writeMetadataError(w, err, "文件夹")
		return
	}

	writeJSON(w, http.StatusOK, folderPutResponse{Folder: newFolderView(f), Created: created})
}

// folderDeleteResponse 是 DELETE /api/v1/folders/{id} 的响应体。
//
// AlreadyDeleted 区分「这次真的删了」与「本来就已经删过」，两者都回 200：
// 删除是幂等意图，客户端重试不该被当成错误（与 tombstoneResponse 同口径）。
type folderDeleteResponse struct {
	Folder         folderView `json:"folder"`
	AlreadyDeleted bool       `json:"already_deleted,omitempty"`
}

// folderBlocking 是 409 folder_not_empty 里的阻塞计数。
//
// 单独给结构而不是拼进 message 字符串：客户端要拿这两个数做「先删 N 个文件、
// 再删 M 个子文件夹」的引导文案（设计节 §4 冻结句），字符串解析必然出错。
type folderBlocking struct {
	Objects      int `json:"objects"`
	ChildFolders int `json:"child_folders"`
}

// handleDeleteFolder 处理 DELETE /api/v1/folders/{id}（受保护）。
//
// 软删：只写 deleted_at + 一条 changelog(folder, delete)，不动物件行、不级联。
// 目录下仍有未墓碑对象或未删子目录时 409 folder_not_empty 且不落库——
// 级联删除等于一次点击毁掉整棵子树，且硬删会顺着 ON DELETE CASCADE 静默连坐。
func (s *Server) handleDeleteFolder(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodDelete) {
		return
	}
	id, svc, ok := s.metadataContext(w, r)
	if !ok {
		return
	}

	folderID := strings.TrimSpace(r.PathValue("id"))
	if folderID == "" {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "路径缺少文件夹 ID"))
		return
	}

	f, alreadyDeleted, err := svc.DeleteFolder(r.Context(), id.Principal, folderID, time.Now())
	if err != nil {
		// 非空是预期路径而非异常：要把计数放进响应体，所以不能走 writeMetadataError
		// 的通用 500/409 分支。
		var notEmpty *metadata.FolderNotEmptyError
		if errors.As(err, &notEmpty) {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":    errCodeFolderNotEmpty,
				"message":  "文件夹里还有未删除的文件或子文件夹，请先处理它们",
				"blocking": folderBlocking{Objects: notEmpty.Objects, ChildFolders: notEmpty.ChildFolders},
			})
			return
		}
		s.writeMetadataError(w, err, "文件夹")
		return
	}

	writeJSON(w, http.StatusOK, folderDeleteResponse{
		Folder:         newFolderView(f),
		AlreadyDeleted: alreadyDeleted,
	})
}

// objectsResponse 是 GET /api/v1/objects 的响应体。
type objectsResponse struct {
	Objects           []objectView `json:"objects"`
	IncludeTombstoned bool         `json:"include_tombstoned"`
}

// handleListObjects 处理 GET /api/v1/objects?folder={id}&include_tombstoned=true（受保护）。
func (s *Server) handleListObjects(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	id, svc, ok := s.metadataContext(w, r)
	if !ok {
		return
	}

	q := r.URL.Query()
	folderID := strings.TrimSpace(q.Get("folder"))
	includeRaw := strings.TrimSpace(q.Get("include_tombstoned"))

	includeTombstoned := false
	if includeRaw != "" {
		v, err := strconv.ParseBool(includeRaw)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
				"include_tombstoned 只接受 true 或 false"))
			return
		}
		includeTombstoned = v
	}

	list, err := svc.ListObjects(r.Context(), id.Principal, folderID, includeTombstoned)
	if err != nil {
		s.writeMetadataError(w, err, "对象")
		return
	}

	out := objectsResponse{
		Objects:           make([]objectView, 0, len(list)),
		IncludeTombstoned: includeTombstoned,
	}
	for _, o := range list {
		out.Objects = append(out.Objects, newObjectView(o))
	}
	writeJSON(w, http.StatusOK, out)
}

// objectPutRequest 是 PUT /api/v1/objects/{id} 的请求体。
//
// 没有 user_id / device_id：两者都从令牌取。客户端能自报归属就等于能伪造归属。
type objectPutRequest struct {
	FolderID    string `json:"folder_id"`
	LogicalPath string `json:"logical_path"`
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	ContentHash string `json:"content_hash"`
}

// objectPutResponse 是 PUT /api/v1/objects/{id} 的响应体。
type objectPutResponse struct {
	Object  objectView  `json:"object"`
	Version versionView `json:"version"`
	Created bool        `json:"created"`
}

// handleObjectByID 按方法分发 /api/v1/objects/{id} 的 GET、PUT 与 DELETE。
//
// 同一路径几种方法共用一个注册点，是为了让 405 的 Allow 头同时列出它们
// （GET、PUT、DELETE）。分成多个注册点会互相覆盖，后注册的赢，另一个变成 405。
func (s *Server) handleObjectByID(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleGetObject(w, r)
	case http.MethodPut:
		s.handlePutObject(w, r)
	case http.MethodDelete:
		s.handleDeleteObject(w, r)
	default:
		allowMethod(w, r, http.MethodGet, http.MethodPut, http.MethodDelete)
	}
}

// objectGetResponse 是 GET /api/v1/objects/{id} 的响应体。
type objectGetResponse struct {
	Object objectView `json:"object"`
}

// handleGetObject 处理 GET /api/v1/objects/{id}（受保护）。
//
// 只返回对象元数据（含 current_version_id），不返回内容本体——内容要走
// GET /api/v1/objects/{id}/content。
//
// current_version_id 是客户端下一次上传要带的基线版本：客户端在本地改完文件后，
// 把它看到的那个版本 ID 作为 base_version_id 传上来，服务端才知道这次改动是
// 基于哪一版做的。
func (s *Server) handleGetObject(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	id, svc, ok := s.metadataContext(w, r)
	if !ok {
		return
	}

	objectID := strings.TrimSpace(r.PathValue("id"))
	if objectID == "" {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "路径缺少对象 ID"))
		return
	}

	obj, err := svc.GetObject(r.Context(), id.Principal, objectID)
	if err != nil {
		s.writeMetadataError(w, err, "对象")
		return
	}

	// current_version_device_id（P0-4.1）：agent 在 409 后用它判定接力，
	// 等于本机 device → lww 重试；不等于 → 停住等用户处置。回查失败
	// 不让整个请求失败：字段省略，客户端按契约回退到原有 lww 行为。
	view := newObjectView(obj)
	if obj.CurrentVersionID != "" {
		if ver, err := svc.GetVersion(r.Context(), obj.CurrentVersionID); err == nil {
			view.CurrentVersionDeviceID = ver.DeviceID
		}
	}

	writeJSON(w, http.StatusOK, objectGetResponse{Object: view})
}

// handlePutObject 处理 PUT /api/v1/objects/{id}（受保护）。
//
// 幂等 upsert：不存在则创建；已存在则更新并追加一个新版本；已墓碑则复活。
// 每次调用都会追加版本行（版本只增不改），因此连续两次 PUT 会产生两条
// changelog 与两个版本——这是增量同步需要的，不是重复写入。
func (s *Server) handlePutObject(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodPut) {
		return
	}
	id, svc, ok := s.metadataContext(w, r)
	if !ok {
		return
	}

	objectID := strings.TrimSpace(r.PathValue("id"))
	if objectID == "" {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "路径缺少对象 ID"))
		return
	}

	var req objectPutRequest
	if err := decodeJSON(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
			"请求体必须是 JSON，可含 folder_id、logical_path、name、size、content_hash 五个字段"))
		return
	}

	obj, ver, created, err := svc.UpsertObject(r.Context(), id.Principal, metadata.ObjectInput{
		ID:          objectID,
		FolderID:    req.FolderID,
		LogicalPath: req.LogicalPath,
		Name:        req.Name,
		Size:        req.Size,
		ContentHash: req.ContentHash,
		DeviceID:    id.Device.ID,
	})
	if err != nil {
		s.writeMetadataError(w, err, "对象")
		return
	}

	writeJSON(w, http.StatusOK, objectPutResponse{
		Object:  objectViewWithDevice(newObjectView(obj), ver.DeviceID),
		Version: newVersionView(ver),
		Created: created,
	})
}

// objectViewWithDevice 给对象视图补当前版本的设备 ID（P0-4.1）：
// PUT 追加的新版本就是当前版本，设备直接取本次写入的版本行，不用再回查。
func objectViewWithDevice(v objectView, deviceID string) objectView {
	if v.CurrentVersionID != "" {
		v.CurrentVersionDeviceID = deviceID
	}
	return v
}

// newVersionView 把内部版本结构转成对外 JSON。
func newVersionView(v metadata.ObjectVersion) versionView {
	return versionView{
		ID:          v.ID,
		ObjectID:    v.ObjectID,
		StorageKey:  v.StorageKey,
		ContentHash: v.ContentHash,
		Size:        v.Size,
		DeviceID:    v.DeviceID,
		CreatedAt:   formatTime(v.CreatedAt),
	}
}

// tombstoneResponse 是 DELETE /api/v1/objects/{id} 的响应体。
//
// AlreadyTombstoned 用于区分「这次真的删了」与「本来就在回收站」，
// 两者都回 200：删除是幂等意图，客户端重试不该被当成错误。
type tombstoneResponse struct {
	Object            objectView `json:"object"`
	AlreadyTombstoned bool       `json:"already_tombstoned,omitempty"`
}

// handleDeleteObject 处理 DELETE /api/v1/objects/{id}（受保护）。
func (s *Server) handleDeleteObject(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodDelete) {
		return
	}
	id, svc, ok := s.metadataContext(w, r)
	if !ok {
		return
	}

	objectID := strings.TrimSpace(r.PathValue("id"))
	if objectID == "" {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "路径缺少对象 ID"))
		return
	}

	// 先读一次当前状态，用来判断「本来就在回收站」——TombstoneObject 对已墓碑
	// 对象是幂等返回，光看它的返回值分不出这两种情况。
	before, err := svc.ListObjects(r.Context(), id.Principal, "", true)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
		return
	}
	wasTombstoned := false
	for _, o := range before {
		if o.ID == objectID {
			wasTombstoned = o.Tombstoned()
			break
		}
	}

	obj, err := svc.TombstoneObject(r.Context(), id.Principal, objectID, time.Now())
	if err != nil {
		s.writeMetadataError(w, err, "对象")
		return
	}

	writeJSON(w, http.StatusOK, tombstoneResponse{
		Object:            newObjectView(obj),
		AlreadyTombstoned: wasTombstoned,
	})
}

// changelogResponse 是 GET /api/v1/changelog 的响应体。
//
// LatestSeq 是「服务端当前最新序号」，不是本批最后一条的序号：客户端拿它
// 判断自己是否已追平。两个值为 0 表示还没有任何变更。
type changelogResponse struct {
	Changes   []changeView `json:"changes"`
	Since     int64        `json:"since"`
	LatestSeq int64        `json:"latest_seq"`
	Limit     int          `json:"limit"`
}

// handleChangelog 处理 GET /api/v1/changelog?since={seq}&limit={n}（受保护）。
func (s *Server) handleChangelog(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet) {
		return
	}
	id, svc, ok := s.metadataContext(w, r)
	if !ok {
		return
	}

	q := r.URL.Query()

	var since int64
	if raw := strings.TrimSpace(q.Get("since")); raw != "" {
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || v < 0 {
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
				"since 必须是非负整数（变更序号）"))
			return
		}
		since = v
	}

	limit := 0
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
				"limit 必须是正整数"))
			return
		}
		limit = v
	}

	changes, latest, err := svc.ListChanges(r.Context(), id.Principal, since, limit)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
		return
	}

	effectiveLimit := limit
	if effectiveLimit <= 0 {
		effectiveLimit = metadata.DefaultChangeLimit
	}
	if effectiveLimit > metadata.MaxChangeLimit {
		effectiveLimit = metadata.MaxChangeLimit
	}

	out := changelogResponse{
		Changes:   make([]changeView, 0, len(changes)),
		Since:     since,
		LatestSeq: latest,
		Limit:     effectiveLimit,
	}
	for _, c := range changes {
		out.Changes = append(out.Changes, changeView{
			Seq:        c.Seq,
			EntityType: c.EntityType,
			EntityID:   c.EntityID,
			Operation:  c.Operation,
			VersionID:  c.VersionID,
			DeviceID:   c.DeviceID,
			CreatedAt:  formatTime(c.CreatedAt),
		})
	}
	writeJSON(w, http.StatusOK, out)
}

// metadataContext 取认证身份与元数据服务，缺失时写响应并返回 false。
//
// 认证身份缺失在正常流程里不会发生（requireAuth 已经拦过），这里是防御性分支；
// 服务未装配则是部署配置错误，属内部错误。
func (s *Server) metadataContext(w http.ResponseWriter, r *http.Request) (identity, MetadataService, bool) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errorBody(errCodeUnauthorized, "令牌无效或已失效"))
		return identity{}, nil, false
	}
	if s.metaSvc == nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "元数据服务未初始化"))
		return identity{}, nil, false
	}
	return id, s.metaSvc, true
}

// writeMetadataError 把元数据层的哨兵错误映射成状态码与固定文案。
//
// 默认分支统一 500 且不带 err.Error()：SQL 语句、表名、约束名都属于内部细节，
// 客户端拿不到也不该拿到。
func (s *Server) writeMetadataError(w http.ResponseWriter, err error, subject string) {
	switch {
	case errors.Is(err, metadata.ErrInvalidSyncMode):
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeBadSyncMode,
			"sync_mode 必须是 inherit、sync 或 localOnly 之一"))
	case errors.Is(err, metadata.ErrInvalidVersionRetention):
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRetention,
			"version_retention 必须是 count 或 tiered 之一"))
	case errors.Is(err, metadata.ErrInvalidConflictPolicy):
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidConflict,
			"conflict_policy 必须是 keep_both、lww 或 handoff 之一"))
	case errors.Is(err, metadata.ErrInvalidInput):
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest,
			"请求字段不完整或取值越界"))
	case errors.Is(err, metadata.ErrPathConflict):
		writeJSON(w, http.StatusConflict, errorBody(errCodeConflict,
			"该逻辑路径已被占用，请换一个路径"))
	case errors.Is(err, metadata.ErrFolderNotEmpty):
		// 兜底分支：handleDeleteFolder 已经在上面自己处理了带计数的 409，
		// 走到这里说明是别的调用方（未来新增）没接住，给一个不带计数的 409。
		writeJSON(w, http.StatusConflict, errorBody(errCodeFolderNotEmpty,
			"文件夹里还有未删除的文件或子文件夹，请先处理它们"))
	case errors.Is(err, metadata.ErrFolderNotFound):
		writeJSON(w, http.StatusNotFound, errorBody(errCodeNotFound, subject+"不存在"))
	case errors.Is(err, metadata.ErrObjectNotFound):
		writeJSON(w, http.StatusNotFound, errorBody(errCodeNotFound, subject+"不存在"))
	case errors.Is(err, metadata.ErrVersionNotFound):
		// 版本行可能从未存在，也可能已被版本裁剪丢掉；对客户端是同一个结论，
		// 所以统一 404 version_pruned 并把「能回滚多远」写进文案（P4 三要素）。
		writeJSON(w, http.StatusNotFound, errorBody(errCodeVersionPruned,
			"该版本不存在或已超出保留窗口，无法回滚；只能回滚最近 "+strconv.Itoa(metadata.DefaultVersionsToKeep)+" 个版本"))
	case errors.Is(err, metadata.ErrObjectTombstoned):
		writeJSON(w, http.StatusConflict, errorBody(errCodeObjectInRecycleBin,
			"对象在回收站里，请先恢复对象再回滚内容"))
	default:
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
	}
}
