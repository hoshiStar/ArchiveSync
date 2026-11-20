// 本文件实现对象内容下载端点。
//
// 为什么单开一个文件而不是塞进 metadata.go：
//   - metadata.go 管的是「元数据的读写」（folder / object / changelog），
//     全程只有 JSON，响应体小、可以整份编码进内存；
//   - 下载是唯一一个「响应体是几 GB 流」的端点，它有自己的三条纪律：
//     不把内容读进内存、错误必须在写状态码之前判定、Content-Length 必须与实际字节一致。
//     这三条和 JSON 端点的写法完全不同，混在一起会让后来的人按 JSON 的习惯改坏它。
//
// 与上传侧的分工：uploads.go 负责「字节 → 磁盘 → 元数据」，本文件负责
// 「元数据 → 磁盘 → 字节」，方向相反但共用同一套 storage / metadata 依赖，
// 依赖方向依旧是 api -> storage / metadata，不会成环。
package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"archivesync/server/internal/metadata"
	"archivesync/server/internal/storage"
)

// 下载相关的错误码。沿用 {"error": "...", "message": "..."} 的格式。
const (
	// errCodeTombstoned 表示对象还在库里、但已被删除到回收站。
	// 单独给一个码而不是复用 not_found，是因为客户端的行为不同：
	// not_found 说明「服务端从没有这个文件」，客户端该停下来或重新上传；
	// object_tombstoned 说明「文件被删了、30 天内可恢复」，客户端该提示用户去回收站。
	errCodeTombstoned = "object_tombstoned"
	// errCodeContentMissing 表示元数据在、磁盘文件没了。
	// 这是服务端自身的故障（被手工删文件、盘坏了、恢复备份不完整），
	// 必须让运维看见，所以不伪装成 404。
	errCodeContentMissing = "content_missing"
)

// DownloadResult 是一次下载的产物。
//
// Body 由调用方负责 Close；Size 取自磁盘文件的真实长度，
// 不是元数据里记的 size——两者不一致时以磁盘为准（Content-Length 必须真的对）。
type DownloadResult struct {
	Object  metadata.Object
	Version metadata.ObjectVersion
	Body    io.ReadCloser
	Size    int64
}

// DownloadService 是下载的编排接口。
//
// 与 UploadsService 同样定义成接口，便于 handler 层测错误分支时注入替身。
type DownloadService interface {
	// Open 打开某个对象当前版本的内容流。
	//
	// 返回的错误语义（由 HTTP 层映射成状态码）：
	//   - metadata.ErrObjectNotFound：对象不存在或不属于该用户；
	//   - ErrObjectTombstoned：对象在回收站，拒绝下载；
	//   - storage.ErrObjectNotFound：元数据在但磁盘文件缺失（服务端故障）。
	Open(ctx context.Context, userID, objectID string) (DownloadResult, error)
}

// ErrObjectTombstoned 表示要下载的对象已被墓碑（在回收站）。
//
// 放在 api 包而不是 metadata 包：这不是「数据不存在」，而是「这条下载请求在
// 产品语义上被拒绝」，是 HTTP 层的判定，metadata 层只负责如实报告 tombstoned_at。
var ErrObjectTombstoned = errors.New("api: 对象已移入回收站")

// downloadService 是 DownloadService 的真实实现。
type downloadService struct {
	db    *metadata.DB
	store *storage.LocalStore
}

// NewDownloadService 构造函数。
func NewDownloadService(db *metadata.DB, store *storage.LocalStore) DownloadService {
	return &downloadService{db: db, store: store}
}

// Open 打开对象当前版本的内容流。
//
// 判定顺序有讲究，不能换：
//  1. 先按 (userID, objectID) 查对象——查不到就是 404，不区分「不存在」与「不是你的」，
//     否则可以用 ID 探测别人有哪些文件；
//  2. 再判墓碑——在回收站的对象必须拒绝，不能因为磁盘文件还在就让它下载；
//  3. 再查版本行拿到 storage_key——current_version_id 为空说明这个对象从没有过内容
//     （理论上不该出现，出现即数据不一致，按服务端故障处理）；
//  4. 最后开文件——打不开说明磁盘丢了，与「对象不存在」是两回事。
//
// 任何一步都不把文件读进内存：open 只返回 *os.File，读取交给上层的 io.Copy。
func (d *downloadService) Open(ctx context.Context, userID, objectID string) (DownloadResult, error) {
	obj, err := d.db.GetObject(ctx, userID, objectID)
	if err != nil {
		return DownloadResult{}, err
	}
	if obj.Tombstoned() {
		return DownloadResult{}, ErrObjectTombstoned
	}
	if strings.TrimSpace(obj.CurrentVersionID) == "" {
		// 对象存在但没有当前版本：数据不自洽，按磁盘缺失同语义（服务端故障）处理。
		return DownloadResult{}, storage.ErrObjectNotFound
	}

	version, err := d.db.GetVersion(ctx, obj.CurrentVersionID)
	if err != nil {
		return DownloadResult{}, err
	}

	body, err := d.store.Open(ctx, version.StorageKey)
	if err != nil {
		return DownloadResult{}, err
	}

	// 用磁盘真实长度做 Content-Length：元数据里的 size 是上传时声明的，
	// 一旦两者不一致（比如恢复备份只恢复了库没恢复文件、或手工替换过文件），
	// 按元数据写 Content-Length 会让客户端读到的字节数与声明不符，
	// 在 URLSession 里表现为「传输完成但校验失败」，比直接报错更难查。
	//
	// 这里只 stat 一次拿长度，不读内容——不破坏「流式返回」的约束。
	size := version.Size
	if f, ok := body.(*os.File); ok {
		if info, statErr := f.Stat(); statErr == nil {
			size = info.Size()
		}
	}

	return DownloadResult{Object: obj, Version: version, Body: body, Size: size}, nil
}

// handleDownloadContent 处理 GET /api/v1/objects/{id}/content（受保护）。
func (s *Server) handleDownloadContent(w http.ResponseWriter, r *http.Request) {
	if !allowMethod(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	id, svc, ok := s.downloadContext(w, r)
	if !ok {
		return
	}

	objectID := strings.TrimSpace(r.PathValue("id"))
	if objectID == "" {
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "路径缺少对象 ID"))
		return
	}

	res, err := svc.Open(r.Context(), id.Principal, objectID)
	if err != nil {
		writeDownloadError(w, err)
		return
	}
	defer res.Body.Close()

	// 先把状态码与头写完，再流式拷字节。
	// 反过来的话，一旦拷贝中途失败，状态码已经发出去了，客户端会收到 200 + 半个文件，
	// 而服务端无从纠正——这正是「先定头、再流体」的原因。
	header := w.Header()
	header.Set("Content-Type", "application/octet-stream")
	header.Set("Content-Length", strconv.FormatInt(res.Size, 10))
	// 内容哈希随响应给客户端，供其自行校验落地字节。
	// 值是上传时服务端算出的 SHA-256，不是下载时现算的——
	// 现算需要把流读两遍或整个缓存，与「流式不占内存」直接冲突。
	if res.Version.ContentHash != "" {
		header.Set("X-Content-SHA256", res.Version.ContentHash)
	}
	// 文件名用 RFC 5987 的 filename* 形式：用户文件名可能含中文与空格，
	// 直接塞进 filename= 会因为非 ASCII 被很多客户端截断或乱码。
	if res.Object.Name != "" {
		header.Set("Content-Disposition", "attachment; filename*=UTF-8''"+urlEncodeName(res.Object.Name))
	}
	header.Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)

	if r.Method == http.MethodHead {
		// HEAD 只要头，不写体。已设置 Content-Length，客户端据此知道大小。
		return
	}
	// io.Copy 内部用 32 KB 的缓冲反复 Read/Write，整个文件从不进内存。
	// 拷贝失败（客户端断开、磁盘读错）时已无法改状态码，只能记在响应之外；
	// 这里不额外记录日志，因为 http.Server 会记录这个连接的异常。
	io.Copy(w, res.Body)
}

// downloadContext 取认证身份与下载服务，缺失时写响应并返回 false。
func (s *Server) downloadContext(w http.ResponseWriter, r *http.Request) (identity, DownloadService, bool) {
	id, ok := identityFrom(r.Context())
	if !ok {
		writeJSON(w, http.StatusUnauthorized, errorBody(errCodeUnauthorized, "令牌无效或已失效"))
		return identity{}, nil, false
	}
	if s.downSvc == nil {
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "下载服务未初始化"))
		return identity{}, nil, false
	}
	return id, s.downSvc, true
}

// writeDownloadError 把下载路径上的错误映射成状态码与固定文案。
//
// 三条边界各自的语义（写清楚，避免以后被改混）：
//   - 404 not_found：对象从未存在，或不属于当前用户（两者对外不区分，防 ID 探测）；
//   - 410 object_tombstoned：对象在回收站。用 410 Gone 而不是 404，是因为资源确实
//     存在过、且 30 天内可恢复，客户端可以据此提示「去回收站恢复」；
//   - 500 content_missing：元数据在、磁盘文件没了。这是服务端故障，
//     文案里绝不能出现磁盘路径（攻击者可据此推断目录结构，运维信息只进日志）。
func writeDownloadError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrObjectTombstoned):
		writeJSON(w, http.StatusGone, errorBody(errCodeTombstoned,
			"该对象已移入回收站，30 天内可在回收站恢复后再下载"))
	case errors.Is(err, storage.ErrObjectNotFound):
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeContentMissing,
			"该对象的内容文件在服务端缺失，请联系服务端维护者检查数据目录"))
	case errors.Is(err, metadata.ErrObjectNotFound):
		writeJSON(w, http.StatusNotFound, errorBody(errCodeNotFound, "对象不存在"))
	case errors.Is(err, metadata.ErrInvalidInput):
		writeJSON(w, http.StatusBadRequest, errorBody(errCodeInvalidRequest, "请求参数不合法"))
	case errors.Is(err, storage.ErrInvalidStorageKey):
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeContentMissing,
			"该对象的内容文件在服务端缺失，请联系服务端维护者检查数据目录"))
	default:
		writeJSON(w, http.StatusInternalServerError, errorBody(errCodeInternal, "服务端内部错误"))
	}
}

// urlEncodeName 把文件名编码成 RFC 5987 的 ext-value 形式（UTF-8 百分号编码）。
//
// 不能直接用 url.PathEscape：它会把空格编成 %20 是对的，但对 ' 和 ( ) 等字符
// 保留原样，而 RFC 5987 要求除 attr-char 之外一律百分号编码。
// 这里保守处理：只放行 attr-char 白名单，其余按 UTF-8 字节逐个编 %XX，
// 保证中文、空格、引号、分号都不会破坏 Content-Disposition 头。
func urlEncodeName(name string) string {
	const attrChar = "!#$&+-.^_`|~"
	var b strings.Builder
	for _, r := range []byte(name) {
		c := rune(r)
		if (c >= '0' && c <= '9') || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') ||
			strings.ContainsRune(attrChar, c) {
			b.WriteByte(r)
			continue
		}
		b.WriteString("%")
		hex := strings.ToUpper(strconv.FormatInt(int64(r), 16))
		if len(hex) < 2 {
			// 百分号编码必须是两位十六进制，%A 这种会被客户端当成非法转义。
			b.WriteString("0")
		}
		b.WriteString(hex)
	}
	return b.String()
}
