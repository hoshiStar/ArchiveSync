package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// APIError 是与服务端契约对应的错误。
//
// agent 只对两类错误做特殊处置：409 base_version_conflict（冲突策略分支）与
// 401（令牌失效，需要重新配对）。其余一律按「本次失败、下轮重试」处理，
// 但要把状态码与错误码打进日志，避免「同步不动了却不知道为什么」。
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("HTTP %d %s: %s", e.Status, e.Code, e.Message)
}

// IsBaseVersionConflict 判断是否为基线冲突。
func (e *APIError) IsBaseVersionConflict() bool {
	return e.Status == http.StatusConflict && e.Code == "base_version_conflict"
}

// Client 是服务端契约的最小客户端。
type Client struct {
	baseURL string
	token   string
	http    *http.Client
}

// NewClient 创建客户端。超时取 30 秒：存档很少超过几百 MB，
// 单个 8 MB 分块在慢网络下也足够；真正的长任务是 complete 之外的下载，
// 下载走独立的 10 分钟客户端。
//
// 传输层显式关闭 HTTP/2：实测 ngrok 免费隧道的 h2 会间歇性报
// "Error in the HTTP2 framing layer"，而 Go 的 Transport 在 ALPN 协商到 h2 后
// 不会自动退回 1.1。强制 1.1 后同一路径稳定 200，这是公网自建/隧道场景的通用做法。
func NewClient(baseURL, token string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http:    newHTTPClient(30 * time.Second),
	}
}

func newHTTPClient(timeout time.Duration) *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		// 强制 IPv4：ngrok 免费隧道的 IPv6 边缘实测会 200 有时、reset 有时；
		// 固定 tcp4 后同一路径稳定。私有部署（Caddy/内网）也通常是 v4。
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", addr)
		},
		// 关闭长连接复用：隧道会在空闲几十秒后单方面回收连接，复用到死连接时
		// 表现为「POST 收到 EOF」。每次新建连接的握手成本（~100ms）对存档同步可接受。
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		// 非 nil 的空 map = 明确不协商 h2（ngrok 免费隧道的 h2 帧会错）。
		TLSNextProto: map[string]func(string, *tls.Conn) http.RoundTripper{},
	}
	return &http.Client{Timeout: timeout, Transport: tr}
}

func (c *Client) do(ctx context.Context, method, path string, body any, extraHeaders map[string]string) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		if raw, ok := body.([]byte); ok {
			reader = bytes.NewReader(raw)
		} else {
			enc, err := json.Marshal(body)
			if err != nil {
				return 0, nil, fmt.Errorf("序列化请求失败: %w", err)
			}
			reader = bytes.NewReader(enc)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return 0, nil, fmt.Errorf("构造请求失败: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		if _, ok := body.([]byte); ok {
			req.Header.Set("Content-Type", "application/octet-stream")
		} else {
			req.Header.Set("Content-Type", "application/json")
		}
	} else if method == http.MethodPost || method == http.MethodPut {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("请求 %s %s 失败: %w", method, path, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return resp.StatusCode, nil, fmt.Errorf("读取响应失败: %w", err)
	}
	if resp.StatusCode >= 400 {
		apiErr := &APIError{Status: resp.StatusCode}
		var eb struct {
			Error   string `json:"error"`
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &eb) == nil {
			apiErr.Code = eb.Error
			apiErr.Message = eb.Message
		}
		if apiErr.Code == "" {
			apiErr.Code = "unknown"
		}
		return resp.StatusCode, raw, apiErr
	}
	return resp.StatusCode, raw, nil
}

// doRetry 只对「传输层错误」重试，业务错误（4xx/5xx 带错误码）立即返回。
// 适用对象必须是幂等操作：GET、幂等 PUT（建目录）、幂等回滚（重复指回同一版本）。
func (c *Client) doRetry(ctx context.Context, method, path string, body any, headers map[string]string) (int, []byte, error) {
	var lastErr error
	for i := 0; i < 3; i++ {
		status, raw, err := c.do(ctx, method, path, body, headers)
		if err == nil {
			return status, raw, nil
		}
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			return status, raw, err
		}
		lastErr = err
		if ctx.Err() != nil {
			return status, raw, ctx.Err()
		}
		select {
		case <-ctx.Done():
			return status, raw, ctx.Err()
		case <-time.After(time.Duration(1+2*i) * time.Second):
		}
	}
	return 0, nil, lastErr
}

// Folder 是服务端目录元数据的子集。
type Folder struct {
	ID          string `json:"id"`
	LogicalPath string `json:"logical_path"`
	Name        string `json:"name"`
	SyncMode    string `json:"sync_mode"`
	// P0-2.2 起 folder 行带保留/冲突策略，PUT 响应回显；旧服务端为空。
	VersionRetention string `json:"version_retention,omitempty"`
	ConflictPolicy   string `json:"conflict_policy,omitempty"`
}

// PutFolder 建/更新服务端目录（幂等）。保留旧签名给向导的 FolderCreator 接口用；
// agent 同步循环走 PutFolderPolicy，把保留/冲突策略一起下发。
func (c *Client) PutFolder(ctx context.Context, id, logicalPath, name, syncMode string) (Folder, error) {
	return c.PutFolderPolicy(ctx, id, logicalPath, name, syncMode, "", "")
}

// PutFolderPolicy 建/更新服务端目录，并把 version_retention / conflict_policy
// 写到 folder 行（P0-2.3）。服务端语义：省略的字段保持原值（新建取默认值），
// 所以空字符串字段不下发。
func (c *Client) PutFolderPolicy(ctx context.Context, id, logicalPath, name, syncMode, versionRetention, conflictPolicy string) (Folder, error) {
	body := map[string]string{
		"logical_path": logicalPath,
		"name":         name,
		"sync_mode":    syncMode,
	}
	if versionRetention != "" {
		body["version_retention"] = versionRetention
	}
	if conflictPolicy != "" {
		body["conflict_policy"] = conflictPolicy
	}
	var out struct {
		Folder Folder `json:"folder"`
	}
	_, raw, err := c.doRetry(ctx, http.MethodPut, "/api/v1/folders/"+url.PathEscape(id), body, nil)
	if err != nil {
		return Folder{}, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return Folder{}, fmt.Errorf("解析目录响应失败: %w", err)
	}
	return out.Folder, nil
}

// FolderBlocking 是 DELETE /api/v1/folders/{id} 返回 409 folder_not_empty 时
// 给出的阻断计数（未墓碑对象数 + 未删子目录数），GUI 据此提示用户先清空。
type FolderBlocking struct {
	Objects      int `json:"objects"`
	ChildFolders int `json:"child_folders"`
}

// FolderNotEmptyError 是服务端拒绝删除非空目录时返回的带计数错误。
// 桌面端「删除云端目录」按钮靠 errors.As 取出 Blocking 渲染冻结文案。
type FolderNotEmptyError struct {
	Message  string
	Blocking FolderBlocking
}

func (e *FolderNotEmptyError) Error() string { return e.Message }

// DeleteFolder 从服务端软删目录（P2-S4 / S1 DELETE /api/v1/folders/{id}）。
// 服务端拒绝非空目录时返回 409 folder_not_empty 并带 blocking 计数；
// 重复删除是幂等意图（200 + already_deleted），不视为错误。
func (c *Client) DeleteFolder(ctx context.Context, folderID string) error {
	_, raw, err := c.doRetry(ctx, http.MethodDelete, "/api/v1/folders/"+url.PathEscape(folderID), nil, nil)
	if err == nil {
		return nil
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict && apiErr.Code == "folder_not_empty" {
		out := &FolderNotEmptyError{Message: apiErr.Message}
		var eb struct {
			Blocking FolderBlocking `json:"blocking"`
		}
		if json.Unmarshal(raw, &eb) == nil {
			out.Blocking = eb.Blocking
		}
		return out
	}
	return err
}

// ObjectMeta 是服务端对象元数据。
type ObjectMeta struct {
	ID               string `json:"id"`
	FolderID         string `json:"folder_id"`
	LogicalPath      string `json:"logical_path"`
	Name             string `json:"name"`
	CurrentVersionID string `json:"current_version_id"`
	// Tombstoned 标记服务端对象在回收站（回收站对象不参与目录软删计数）。
	Tombstoned bool `json:"tombstoned,omitempty"`
	// CurrentVersionDeviceID 是当前版本的上传设备（P0-4.1，服务端下发）。
	// 冲突分级拿它与本机 device_id 比对；空表示服务端未回查到（旧数据），
	// 此时回退到原有 lww 行为。
	CurrentVersionDeviceID string `json:"current_version_device_id"`
	Size                   int64  `json:"size"`
	ContentHash            string `json:"content_hash"`
}

// GetObject 读单个对象元数据（含 current_version_id，冲突重试用它拿新基线）。
func (c *Client) GetObject(ctx context.Context, objectID string) (ObjectMeta, error) {
	var out struct {
		Object ObjectMeta `json:"object"`
	}
	_, raw, err := c.doRetry(ctx, http.MethodGet, "/api/v1/objects/"+url.PathEscape(objectID), nil, nil)
	if err != nil {
		return ObjectMeta{}, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return ObjectMeta{}, fmt.Errorf("解析对象响应失败: %w", err)
	}
	return out.Object, nil
}

// ListObjects 按目录列对象。新机器没有本地状态时，靠它用 logical_path 反查 object_id，
// 免得「换台电脑想回滚」却找不到对象。
func (c *Client) ListObjects(ctx context.Context, folderID string) ([]ObjectMeta, error) {
	path := "/api/v1/objects"
	if folderID != "" {
		path += "?folder=" + url.QueryEscape(folderID)
	}
	var out struct {
		Objects []ObjectMeta `json:"objects"`
	}
	_, raw, err := c.doRetry(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("解析对象列表失败: %w", err)
	}
	return out.Objects, nil
}

// UploadCreate 是开会话的返回。
type UploadCreate struct {
	UploadID   string `json:"upload_id"`
	ObjectID   string `json:"object_id"`
	ChunkSize  int64  `json:"chunk_size"`
	ByteOffset int64  `json:"byte_offset"`
	TotalSize  int64  `json:"total_size"`
}

// UploadInput 是开会话的入参；ObjectID 为空表示新建对象。
type UploadInput struct {
	ObjectID       string
	FolderID       string
	LogicalPath    string
	Name           string
	Size           int64
	ContentHash    string
	IdempotencyKey string
	BaseVersionID  string
	// CheckpointKind 可选的版本检查点标记（P2-A5）：仅空或 session_end，
	// 服务端白名单校验，随上传会话落到版本行。
	CheckpointKind string
}

// PostTelemetryEvents 批量上报遥测事件（P2-A1，契约 §4.8）。服务端 202 即成功。
func (c *Client) PostTelemetryEvents(ctx context.Context, events []telemetryEventOut) error {
	body := map[string]any{"events": events}
	_, _, err := c.do(ctx, http.MethodPost, "/api/v1/telemetry/events", body, nil)
	return err
}

// CreateUpload 开上传会话。
func (c *Client) CreateUpload(ctx context.Context, in UploadInput) (UploadCreate, error) {
	body := map[string]any{
		"folder_id":       in.FolderID,
		"logical_path":    in.LogicalPath,
		"name":            in.Name,
		"size":            in.Size,
		"content_hash":    in.ContentHash,
		"idempotency_key": in.IdempotencyKey,
	}
	if in.ObjectID != "" {
		body["object_id"] = in.ObjectID
	}
	if in.BaseVersionID != "" {
		body["base_version_id"] = in.BaseVersionID
	}
	if in.CheckpointKind != "" {
		body["checkpoint_kind"] = in.CheckpointKind
	}
	var out UploadCreate
	_, raw, err := c.do(ctx, http.MethodPost, "/api/v1/uploads", body, nil)
	if err != nil {
		return UploadCreate{}, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return UploadCreate{}, fmt.Errorf("解析上传会话响应失败: %w", err)
	}
	if out.ChunkSize <= 0 {
		out.ChunkSize = 8 << 20
	}
	return out, nil
}

// UploadFile 走完三步上传：开会话 → 逐块 PUT → complete，返回完成后的版本。
// 第三个返回值 RetentionCapped 表示提交后的按目录策略裁剪触达单对象字节上限
// （契约 retention_capped，P0-2.2）：此时版本已正常创建，调用方不重试、不报错，
// 只提示「历史已到上限，已固定的版本仍保留」。
//
// 顺序不能省：分块 PUT 的 offset 必须显式给出（服务端拒绝隐式续传，见契约 2.2），
// 所以这里按 byte_offset 自己算偏移，不做「猜测续传」。
//
// 外面套一层网络错误重试：公网隧道（ngrok 免费版实测）会偶发把请求断成 EOF。
// 重试之所以安全，是因为幂等键是确定性的（同一份内容 = 同一个会话）：
// 第二次 CreateUpload 会拿回同一个会话和已经推进过的 byte_offset，
// 不会重复传已完成的分块；complete 对已完成会话也是「原样返回当初的版本」。
func (c *Client) UploadFile(ctx context.Context, file string, in UploadInput) (ObjectMeta, Version, bool, error) {
	const attempts = 4
	var lastErr error
	for i := 0; i < attempts; i++ {
		obj, ver, capped, err := c.uploadOnce(ctx, file, in)
		if err == nil {
			return obj, ver, capped, nil
		}
		lastErr = err
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			// 业务错误（冲突、校验失败、401）重试没有意义，直接交给上层。
			return ObjectMeta{}, Version{}, false, err
		}
		if ctx.Err() != nil {
			break
		}
		// 1s、3s 退避；第三次失败就不再等。
		if i < attempts-1 {
			select {
			case <-ctx.Done():
				return ObjectMeta{}, Version{}, false, ctx.Err()
			case <-time.After(time.Duration(1+2*i) * time.Second):
			}
		}
	}
	return ObjectMeta{}, Version{}, false, fmt.Errorf("上传重试 %d 次仍失败: %w", attempts, lastErr)
}

func (c *Client) uploadOnce(ctx context.Context, file string, in UploadInput) (ObjectMeta, Version, bool, error) {
	session, err := c.CreateUpload(ctx, in)
	if err != nil {
		return ObjectMeta{}, Version{}, false, err
	}

	f, err := openForRead(file)
	if err != nil {
		return ObjectMeta{}, Version{}, false, err
	}
	defer f.Close()

	offset := session.ByteOffset
	for offset < in.Size {
		remain := in.Size - offset
		chunk := session.ChunkSize
		if remain < chunk {
			chunk = remain
		}
		buf := make([]byte, chunk)
		if _, err := f.ReadAt(buf, offset); err != nil && !errors.Is(err, io.EOF) {
			return ObjectMeta{}, Version{}, false, fmt.Errorf("读本地文件失败: %w", err)
		}
		path := fmt.Sprintf("/api/v1/uploads/%s?offset=%d", url.PathEscape(session.UploadID), offset)
		if _, _, err := c.do(ctx, http.MethodPut, path, buf, nil); err != nil {
			return ObjectMeta{}, Version{}, false, err
		}
		offset += int64(len(buf))
	}

	var done struct {
		Object  ObjectMeta `json:"object"`
		Version Version    `json:"version"`
		// retention_capped：提交后按目录策略裁剪触达单对象字节上限（P0-2.2）。
		RetentionCapped bool `json:"retention_capped"`
	}
	_, raw, err := c.do(ctx, http.MethodPost,
		"/api/v1/uploads/"+url.PathEscape(session.UploadID)+"/complete", map[string]any{}, nil)
	if err != nil {
		return ObjectMeta{}, Version{}, false, err
	}
	if err := json.Unmarshal(raw, &done); err != nil {
		return ObjectMeta{}, Version{}, false, fmt.Errorf("解析提交响应失败: %w", err)
	}
	return done.Object, done.Version, done.RetentionCapped, nil
}

// Version 是历史版本的一条。
type Version struct {
	ID          string `json:"id"`
	Size        int64  `json:"size"`
	ContentHash string `json:"content_hash"`
	DeviceID    string `json:"device_id"`
	CreatedAt   string `json:"created_at"`
	IsCurrent   bool   `json:"is_current"`
	// P0-2.2 起契约 4.4.1 带这两个字段：history 的人话「类型」列靠它们
	// 映射成「最近 / 检查点 / 已固定 / 恢复前」。旧服务端没有时为零值，
	// 映射层显示「历史」。
	Pinned         bool   `json:"pinned"`
	CheckpointKind string `json:"checkpoint_kind"`
}

// VersionList 是 GET versions 的响应。
type VersionList struct {
	ObjectID         string    `json:"object_id"`
	CurrentVersionID string    `json:"current_version_id"`
	RetainedLimit    int       `json:"retained_limit"`
	Versions         []Version `json:"versions"`
}

// ListVersions 列历史版本。
func (c *Client) ListVersions(ctx context.Context, objectID string, limit int) (VersionList, error) {
	path := "/api/v1/objects/" + url.PathEscape(objectID) + "/versions"
	if limit > 0 {
		path += "?limit=" + strconv.Itoa(limit)
	}
	var out VersionList
	_, raw, err := c.doRetry(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return VersionList{}, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return VersionList{}, fmt.Errorf("解析版本列表失败: %w", err)
	}
	return out, nil
}

// Rollback 把对象内容指回历史版本，返回回滚后的对象与恢复前版本 ID
// （previous_version_id，契约 4.4.2 第 5 条，P0-3.1）：CLI 靠它拼「撤销」命令。
// 旧服务端没有该字段时返回空串，撤销提示缺席但回滚本身不受影响。
func (c *Client) Rollback(ctx context.Context, objectID, versionID string) (ObjectMeta, string, error) {
	var out struct {
		Object            ObjectMeta `json:"object"`
		PreviousVersionID string     `json:"previous_version_id"`
	}
	_, raw, err := c.doRetry(ctx, http.MethodPost,
		"/api/v1/objects/"+url.PathEscape(objectID)+"/rollback",
		map[string]string{"version_id": versionID}, nil)
	if err != nil {
		return ObjectMeta{}, "", err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return ObjectMeta{}, "", fmt.Errorf("解析回滚响应失败: %w", err)
	}
	return out.Object, out.PreviousVersionID, nil
}

// Change 是 changelog 的一条变更（agent 只用得到其中几列）。
type Change struct {
	Seq        int64  `json:"seq"`
	EntityType string `json:"entity_type"`
	EntityID   string `json:"entity_id"`
	Operation  string `json:"operation"`
	VersionID  string `json:"version_id,omitempty"`
	DeviceID   string `json:"device_id,omitempty"`
	CreatedAt  string `json:"created_at,omitempty"`
}

// ListChanges 增量拉取变更（P0-4.1 第 5 条：游戏退出后的补传轮次与空闲预取
// 都要拉一次 changelog，把游标推进到服务端 latest_seq）。since 传当前游标；
// 返回这批变更与服务端最新 seq。
func (c *Client) ListChanges(ctx context.Context, since int64) ([]Change, int64, error) {
	path := "/api/v1/changelog?since=" + strconv.FormatInt(since, 10)
	var out struct {
		Changes   []Change `json:"changes"`
		LatestSeq int64    `json:"latest_seq"`
	}
	_, raw, err := c.doRetry(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return nil, 0, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, 0, fmt.Errorf("解析变更响应失败: %w", err)
	}
	return out.Changes, out.LatestSeq, nil
}

// Download 把对象当前版本内容写到 dest（先写 .part 再 rename，保证原子）。
//
// 下载用独立的 10 分钟超时客户端：存档可能几百 MB，30 秒超时会在慢网络上误杀。
func (c *Client) Download(ctx context.Context, objectID, dest string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		c.baseURL+"/api/v1/objects/"+url.PathEscape(objectID)+"/content", nil)
	if err != nil {
		return fmt.Errorf("构造下载请求失败: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	client := newHTTPClient(10 * time.Minute)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("下载失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		apiErr := &APIError{Status: resp.StatusCode, Code: "unknown"}
		var eb struct {
			Error   string `json:"error"`
			Message string `json:"message"`
			// 下载端点的字段名与其它端点不同，这里兼容两种。
			Code2 string `json:"code"`
		}
		if json.Unmarshal(raw, &eb) == nil {
			if eb.Error != "" {
				apiErr.Code = eb.Error
			} else if eb.Code2 != "" {
				apiErr.Code = eb.Code2
			}
			apiErr.Message = eb.Message
		}
		return apiErr
	}

	return writeAtomically(dest, resp.Body)
}

// ---------------------------------------------------------------------------
// 设备指令队列（P1-2.2，契约 §4.5）：手机发起恢复到 PC，本机拉取执行并回执。
// 服务端不做推送，一切靠轮询拉取；路径与字段以契约 §4.5 为准。
// ---------------------------------------------------------------------------

// CommandPayload 是指令参数，v1 为 {object_id, version_id}。
type CommandPayload struct {
	ObjectID  string `json:"object_id"`
	VersionID string `json:"version_id"`
}

// CommandResult 是完成回执（complete 的 result）：恢复前版本 ID。
// 撤销仍在 PC 侧完成，手机只拿它做提示。
type CommandResult struct {
	PreviousVersionID string `json:"previous_version_id"`
}

// DeviceCommand 是指令视图（契约 §4.5.4）：创建、拉取、详情与四个动作端点的
// 响应体同一结构。result / error_code / accepted_at / finished_at 为空时缺席
// （omitempty，服务端不输出 null）。
type DeviceCommand struct {
	Seq            int64          `json:"seq"`
	ID             string         `json:"id"`
	SourceDeviceID string         `json:"source_device_id"`
	TargetDeviceID string         `json:"target_device_id"`
	Type           string         `json:"type"`
	Status         string         `json:"status"`
	Payload        CommandPayload `json:"payload"`
	Result         *CommandResult `json:"result,omitempty"`
	ErrorCode      string         `json:"error_code,omitempty"`
	CreatedAt      string         `json:"created_at"`
	AcceptedAt     string         `json:"accepted_at,omitempty"`
	FinishedAt     string         `json:"finished_at,omitempty"`
	ExpiresAt      string         `json:"expires_at"`
}

// PullCommands 按角色游标拉取指令（契约 §4.5.4）：since 是已处置的 **seq**
// （不是指令 id），返回 seq > since 的该角色全部状态指令（seq 升序）与服务端
// 该角色最新 seq（latest_seq 仅参考，翻页判定不依赖它）。limit <= 0 用服务端
// 默认（100，上限 500）。游标何时推进由调用方决定：只越过终态指令。
func (c *Client) PullCommands(ctx context.Context, role string, since int64, limit int) ([]DeviceCommand, int64, error) {
	path := fmt.Sprintf("/api/v1/commands?role=%s&since=%d", url.QueryEscape(role), since)
	if limit > 0 {
		path += "&limit=" + strconv.Itoa(limit)
	}
	var out struct {
		Commands  []DeviceCommand `json:"commands"`
		LatestSeq int64           `json:"latest_seq"`
	}
	_, raw, err := c.doRetry(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return nil, 0, err
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, 0, fmt.Errorf("解析指令响应失败: %w", err)
	}
	return out.Commands, out.LatestSeq, nil
}

// AcceptCommand 接受指令（queued → running，契约 §4.5.6）。服务端幂等：租约
// （accepted_at + 10 分钟）内的重复 accept 原样返回当前视图；超租约后刷新
// accepted_at 并允许重新执行（「至少一次」）。
func (c *Client) AcceptCommand(ctx context.Context, id string) (DeviceCommand, error) {
	return c.commandAction(ctx, "/api/v1/commands/"+url.PathEscape(id)+"/accept", nil)
}

// CompleteCommand 回执完成（running → done，契约 §4.5.7）。
func (c *Client) CompleteCommand(ctx context.Context, id string, result CommandResult) (DeviceCommand, error) {
	return c.commandAction(ctx, "/api/v1/commands/"+url.PathEscape(id)+"/complete",
		map[string]any{"result": result})
}

// FailCommand 回执失败（running → failed，契约 §4.5.8）。errorCode 必须在
// 推荐集（game_running / file_locked / disk_full / download_failed /
// version_pruned）+ unknown 内，其他值服务端 400 invalid_request。
func (c *Client) FailCommand(ctx context.Context, id, errorCode string) (DeviceCommand, error) {
	return c.commandAction(ctx, "/api/v1/commands/"+url.PathEscape(id)+"/fail",
		map[string]string{"error_code": errorCode})
}

// commandAction 是三个动作端点的共用骨架：POST + 指令视图解析。
//
// 不做传输层重试：complete / fail 的重放可能撞上 409 command_not_actionable
// （第一次实际已成功但响应丢失），语义含混；传输失败留下的 running 指令由
// 服务端租约超时后的重新接手兜底（回滚幂等，重新执行结果一致）。
func (c *Client) commandAction(ctx context.Context, path string, body any) (DeviceCommand, error) {
	_, raw, err := c.do(ctx, http.MethodPost, path, body, nil)
	if err != nil {
		return DeviceCommand{}, err
	}
	var out DeviceCommand
	if err := json.Unmarshal(raw, &out); err != nil {
		return DeviceCommand{}, fmt.Errorf("解析指令响应失败: %w", err)
	}
	return out, nil
}
