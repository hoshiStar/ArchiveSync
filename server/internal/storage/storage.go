// Package storage 负责对象内容的落盘与读取。
//
// 冻结约束（设计文档 v1.2 第 3 节 + 第 5 节）：
//   - 对象存储 = 服务端本地磁盘目录，不做对象级去重，MVP 不设配额。
//   - 磁盘上的物理文件名必须用对象 ID / 内容哈希，绝不用用户的原始文件名。
//     理由（编程实测）：Windows NTFS 上 `? * : " < > |` 是非法字符直接报错；
//     结尾的点和空格会被静默吃掉（写 `trailingdot.txt.` 落成 `trailingdot.txt`）；
//     `CON.txt` / `NUL.txt` / `AUX.log` / `COM1.txt` 这类设备名写入「成功」且目录里可见，
//     但普通 Win32 路径读不回来。任何一条都会造成无声的数据错乱。
//   - 单文件上限 4 GB、分块 8 MB 为初值（第 172 行），服务端按分片流式落盘，
//     不得把整个文件读进内存。
//
// 落盘分两段，是「中断不留半成品」的实现方式：
//
//	上传期：字节写进 <dataDir>/tmp/<uploadID>.part（临时区，不是正式存储键）
//	提交期：算出 SHA-256 与声明一致后，才把临时文件 rename 到正式 storage_key
//
// rename 在同一磁盘卷内是原子的：进程在 rename 前后任一时刻被杀，正式存储键
// 要么不存在、要么是完整内容，不会出现「半个文件挂在 objects/<id>/ 下」。
package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// 冻结的传输参数。改这些值等于改产品规则，需同步改设计文档第 14 节第 7 条。
const (
	// DefaultChunkSize 是分块大小初值 8 MB。
	DefaultChunkSize int64 = 8 << 20
	// MaxObjectSize 是单文件上限初值 4 GB。
	MaxObjectSize int64 = 4 << 30
)

// 存储目录布局（相对 dataDir）。
const (
	// tmpDirName 存放未提交的临时分块文件。
	tmpDirName = "tmp"
	// objectRootName 是正式存储键的根目录，与 metadata.StorageKeyForVersion 保持一致
	// （storage_key 形如 objects/<object_id>/<version_id>）。
	objectRootName = "objects"
	// partSuffix 是临时文件后缀。以 .part 结尾让运维一眼能看出这是垃圾，
	// 也便于将来加「启动时清理孤儿临时文件」。
	partSuffix = ".part"
)

// 哨兵错误。HTTP 层按这些值映射状态码，绝不把内部原文透给客户端。
var (
	// ErrObjectNotFound 表示对象在存储里不存在。
	ErrObjectNotFound = errors.New("storage: 对象不存在")
	// ErrSizeLimitExceeded 表示超过单文件上限（当前初值 4 GB）。
	//
	// 设计文档第 190 行要求「超过 4 GB 直接拒绝并返回明确错误码」，
	// 所以这是一个需要被映射成具体 HTTP 错误码的业务错误，不是 panic 条件。
	ErrSizeLimitExceeded = errors.New("storage: 超过单文件大小上限")
	// ErrInvalidStorageKey 表示传入的存储键不合规范（含路径穿越、空段、绝对路径等）。
	//
	// 存储键来自数据库而不是用户输入，但仍然要校验：一旦哪天有代码把用户
	// 可控字符串拼进来，这里是最后一道闸（`..%2f` 之类能直接写出数据目录）。
	ErrInvalidStorageKey = errors.New("storage: 存储键不合法")
	// ErrHashMismatch 表示已接收字节流的 SHA-256 与声明的 content_hash 不一致。
	ErrHashMismatch = errors.New("storage: 内容哈希与声明不一致")
	// ErrIncompleteUpload 表示提交时已接收字节数与声明的 size 不符。
	ErrIncompleteUpload = errors.New("storage: 已接收字节数与声明大小不符")
)

// Blob 描述一段已落盘的对象内容。
type Blob struct {
	// StorageKey 是相对存储根的路径，形如 objects/<objectID>/<versionID>。
	// 它与用户可见文件名无关，因此不受文件名编码、大小写、Unicode 规范化影响。
	StorageKey string
	Size       int64
	// ContentHash 是内容 SHA-256（小写十六进制，无算法前缀）。
	ContentHash string
}

// Store 是对象内容的存储接口（#8 下载侧会复用 Open）。
type Store interface {
	// Put 从 r 读取内容并落盘，返回 Blob。
	// 读取过程中超过 limit 应立刻停止并返回 ErrSizeLimitExceeded，不要先写满磁盘再报错。
	Put(ctx context.Context, objectID, versionID string, r io.Reader, limit int64) (Blob, error)
	// Open 返回内容流，调用方负责 Close。
	Open(ctx context.Context, storageKey string) (io.ReadCloser, error)
	// Delete 删除一段对象内容（用户删除先进墓碑/回收站，此处只由清理任务调用）。
	Delete(ctx context.Context, storageKey string) error
}

// LocalStore 把对象内容存在服务端本地磁盘上。
//
// 并发安全：内部只用 mu 保护「同一个上传会话不能同时被两个请求追加」，
// 不同会话之间完全并行（各自一个文件）。
type LocalStore struct {
	root string // dataDir 的绝对路径

	mu    sync.Mutex
	locks map[string]*sync.Mutex // 按 uploadID 的细粒度锁
}

// NewLocal 在 dataDir 下准备存储目录并返回实现。
//
// root 必须是绝对路径：临时文件与正式文件必须在同一卷上，rename 才是原子的。
// 相对路径会随进程工作目录漂移，Windows 服务模式下工作目录是 C:\Windows\System32，
// 这里直接拒绝而不是帮忙猜测。
func NewLocal(dataDir string) (*LocalStore, error) {
	if strings.TrimSpace(dataDir) == "" {
		return nil, fmt.Errorf("storage: 数据目录不能为空")
	}
	root, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, fmt.Errorf("storage: 解析数据目录失败: %w", err)
	}
	for _, sub := range []string{tmpDirName, objectRootName} {
		if err := os.MkdirAll(filepath.Join(root, sub), 0o755); err != nil {
			return nil, fmt.Errorf("storage: 创建目录 %s 失败: %w", sub, err)
		}
	}
	// 用接口断言保证 *LocalStore 真的满足 Store（编译期即可发现签名漂移）。
	var _ Store = (*LocalStore)(nil)
	return &LocalStore{root: root, locks: make(map[string]*sync.Mutex)}, nil
}

// Root 返回存储根目录，供诊断与测试使用。
func (s *LocalStore) Root() string { return s.root }

// Put 直接把一段完整内容写入正式存储键（单次流式写，适合小文件与内部调用）。
//
// limit <= 0 时用 MaxObjectSize。写入走「临时文件 + rename」，与分块上传
// 提交路径共用同一套原子语义：中途失败不会在正式存储键留下半个文件。
func (s *LocalStore) Put(ctx context.Context, objectID, versionID string, r io.Reader, limit int64) (Blob, error) {
	if limit <= 0 || limit > MaxObjectSize {
		limit = MaxObjectSize
	}
	key, err := StorageKeyForVersion(objectID, versionID)
	if err != nil {
		return Blob{}, err
	}

	tmp, err := s.createTemp("put")
	if err != nil {
		return Blob{}, err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		tmp.Close()
		os.Remove(tmpPath)
	}

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, hasher), io.LimitReader(r, limit+1))
	if err != nil {
		cleanup()
		return Blob{}, fmt.Errorf("storage: 写入内容失败: %w", err)
	}
	if written > limit {
		cleanup()
		return Blob{}, ErrSizeLimitExceeded
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return Blob{}, fmt.Errorf("storage: 刷盘失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return Blob{}, fmt.Errorf("storage: 关闭临时文件失败: %w", err)
	}

	if err := s.commitTemp(tmpPath, key); err != nil {
		os.Remove(tmpPath)
		return Blob{}, err
	}
	return Blob{StorageKey: key, Size: written, ContentHash: hex.EncodeToString(hasher.Sum(nil))}, nil
}

// Open 打开正式存储键对应的内容流。调用方负责 Close。
func (s *LocalStore) Open(ctx context.Context, storageKey string) (io.ReadCloser, error) {
	abs, err := s.resolve(storageKey)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrObjectNotFound
		}
		return nil, fmt.Errorf("storage: 打开内容失败: %w", err)
	}
	return f, nil
}

// Delete 删除正式存储键对应的内容（幂等：文件本来不存在也算成功）。
func (s *LocalStore) Delete(ctx context.Context, storageKey string) error {
	abs, err := s.resolve(storageKey)
	if err != nil {
		return err
	}
	if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("storage: 删除内容失败: %w", err)
	}
	return nil
}

// Exists 报告正式存储键对应的文件是否存在（供下载侧区分 404 与 500）。
func (s *LocalStore) Exists(storageKey string) (bool, error) {
	abs, err := s.resolve(storageKey)
	if err != nil {
		return false, err
	}
	st, err := os.Stat(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("storage: 读取内容状态失败: %w", err)
	}
	return !st.IsDir(), nil
}

// RemoveObjectDirIfEmpty 删除某对象的目录，仅当它已经空了。
//
// 回收站清理把某对象的全部版本文件删完后，objects/<object_id>/ 会留下一个
// 空目录。空目录不占空间、也不影响功能，但会让「这个对象还在不在」变难判断：
// 运维按目录数盘点磁盘时会以为对象还在。所以顺手删掉。
//
// 目录非空（说明还有删失败的文件）或不存在时不报错：前者留待下次清理兜底，
// 后者本来就没事。这个函数只做「能删就删」，不做正确性断言。
func (s *LocalStore) RemoveObjectDirIfEmpty(objectID string) error {
	if !validSegment(objectID) {
		return ErrInvalidStorageKey
	}
	dir := filepath.Join(s.root, objectRootName, objectID)
	if err := os.Remove(dir); err != nil {
		// 目录非空（文件没删干净）或已经不存在，都不算这次清理失败。
		if errors.Is(err, os.ErrNotExist) || isDirNotEmpty(err) {
			return nil
		}
		return fmt.Errorf("storage: 删除对象目录失败: %w", err)
	}
	return nil
}

// isDirNotEmpty 判断 os.Remove 的失败原因是不是「目录非空」。
//
// Windows 返回的是 ERROR_DIR_NOT_EMPTY，Go 没有导出成哨兵错误，
// 只能靠 syscall.Errno 的字符串比对——这比拿错误文本做子串匹配可靠，
// 至少不会因为系统语言不同而失效。
func isDirNotEmpty(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	return errno == syscall.ENOTEMPTY || errno == syscall.EEXIST
}

// StorageKeyForVersion 生成磁盘存储键：objects/<object_id>/<version_id>。
//
// 与 metadata.StorageKeyForVersion 输出的字符串必须逐字节相同（#4 已冻结该格式），
// 两边各写一份是为了避免 storage 反向依赖 metadata（下载侧会单独用 storage）。
func StorageKeyForVersion(objectID, versionID string) (string, error) {
	if !validSegment(objectID) || !validSegment(versionID) {
		return "", ErrInvalidStorageKey
	}
	return objectRootName + "/" + objectID + "/" + versionID, nil
}

// validSegment 校验作为单个路径段的 ID 是否安全。
//
// 拒绝：空、`.`、`..`、含 `/` 或 `\`、含盘符冒号、含 NUL、Windows 保留设备名。
// ID 由服务端 crypto/rand 生成，这些分支正常不可达，属于防御性校验。
func validSegment(s string) bool {
	if s == "" || s == "." || s == ".." {
		return false
	}
	if strings.ContainsAny(s, `/\:`+"\x00") {
		return false
	}
	switch strings.ToUpper(s) {
	case "CON", "PRN", "AUX", "NUL",
		"COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9",
		"LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9":
		return false
	}
	return true
}

// resolve 把相对存储键解析成绝对路径，并保证结果落在存储根内。
//
// 用 filepath.Rel 复核而不是靠字符串前缀比较：`objects/../..` 这类键
// 前缀检查会漏掉，Rel 展开后能看出来。
func (s *LocalStore) resolve(storageKey string) (string, error) {
	key := strings.TrimSpace(storageKey)
	if key == "" || filepath.IsAbs(key) {
		return "", ErrInvalidStorageKey
	}
	// 统一成斜杠再判断，避免 Windows 上 `objects\id\ver` 绕过 `..` 检查。
	normalized := strings.ReplaceAll(key, `\`, "/")
	for _, seg := range strings.Split(normalized, "/") {
		if !validSegment(seg) {
			return "", ErrInvalidStorageKey
		}
	}

	abs := filepath.Join(s.root, filepath.FromSlash(normalized))
	rel, err := filepath.Rel(s.root, abs)
	if err != nil {
		return "", ErrInvalidStorageKey
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", ErrInvalidStorageKey
	}
	return abs, nil
}

// createTemp 在 tmp/ 下建一个临时文件。
func (s *LocalStore) createTemp(prefix string) (*os.File, error) {
	dir := filepath.Join(s.root, tmpDirName)
	return os.CreateTemp(dir, prefix+"-*"+partSuffix)
}

// commitTemp 把临时文件原子地移动到正式存储键位置。
//
// 目标已存在时直接覆盖：同一 storage_key 重传意味着同一次提交被重试，
// 内容按定义相同（哈希校验在调用方已通过），覆盖是幂等语义。
//
// os.Rename 在 Windows 上不能覆盖已存在的文件，所以先尝试 Rename，
// 失败且目标存在时再删目标后重试一次——这中间有个微秒级窗口，
// 但此时正式键下要么是完整旧内容、要么什么都没有，不会是半成品。
func (s *LocalStore) commitTemp(tmpPath, storageKey string) error {
	abs, err := s.resolve(storageKey)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return fmt.Errorf("storage: 创建对象目录失败: %w", err)
	}
	if err := os.Rename(tmpPath, abs); err == nil {
		return nil
	}
	if _, statErr := os.Stat(abs); statErr != nil {
		return fmt.Errorf("storage: 落位失败: %w", err)
	}
	if rmErr := os.Remove(abs); rmErr != nil {
		return fmt.Errorf("storage: 覆盖旧内容失败: %w", rmErr)
	}
	if err := os.Rename(tmpPath, abs); err != nil {
		return fmt.Errorf("storage: 落位失败: %w", err)
	}
	return nil
}
