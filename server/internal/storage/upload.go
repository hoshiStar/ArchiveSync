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
)

// 分块上传的错误。
var (
	// ErrOffsetGap 表示请求的偏移超过了服务端已接收的字节数（中间缺块）。
	// 客户端应该按返回的 byte_offset 重新对齐再传，而不是盲目重试。
	ErrOffsetGap = errors.New("storage: 偏移超出已接收字节数，中间有缺口")
	// ErrChunkTooLarge 表示单个分块超过 chunk_size。
	ErrChunkTooLarge = errors.New("storage: 分块超过允许大小")
)

// partFile 是一个上传会话对应的临时文件在磁盘上的位置。
//
// 用 <dataDir>/tmp/<uploadID>.part 而不是 per-session 随机名：
// 服务重启后同一会话仍能从同一个文件断点续传，不需要额外的映射表。
func (s *LocalStore) partFile(uploadID string) (string, error) {
	if !validSegment(uploadID) {
		return "", ErrInvalidStorageKey
	}
	return filepath.Join(s.root, tmpDirName, uploadID+partSuffix), nil
}

// lockFor 取某个上传会话的互斥锁。
//
// 同一会话的并发分块必须串行：两个请求同时 seek+write 会把字节写串，
// 而客户端看到的新 offset 也会互相覆盖。不同会话不互相阻塞。
func (s *LocalStore) lockFor(uploadID string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.locks[uploadID]
	if !ok {
		m = &sync.Mutex{}
		s.locks[uploadID] = m
	}
	return m
}

// AppendChunk 把一个分块按 offset 写入会话临时文件，返回写入后的 byte_offset。
//
// 偏移语义（与 resultDefinition「校验偏移连续、同偏移重传幂等」对应）：
//   - offset == 已接收字节数 → 正常追加
//   - offset <  已接收字节数 → 视为重传旧块：先把文件截断到 offset 再写入，
//     同偏移重传因此幂等（覆盖已写块），不会产生重复字节
//   - offset >  已接收字节数 → ErrOffsetGap，客户端必须从真实 offset 续传
//
// maxChunk 是本次允许写入的字节上限（chunk_size），超过返回 ErrChunkTooLarge。
// totalLimit 是单文件总上限（4 GB），超过返回 ErrSizeLimitExceeded。
func (s *LocalStore) AppendChunk(
	ctx context.Context,
	uploadID string,
	offset int64,
	chunk io.Reader,
	maxChunk, totalLimit int64,
) (int64, error) {
	if offset < 0 {
		return 0, fmt.Errorf("%w: 偏移不能为负", ErrInvalidStorageKey)
	}
	if maxChunk <= 0 {
		maxChunk = DefaultChunkSize
	}
	if totalLimit <= 0 || totalLimit > MaxObjectSize {
		totalLimit = MaxObjectSize
	}

	path, err := s.partFile(uploadID)
	if err != nil {
		return 0, err
	}

	mu := s.lockFor(uploadID)
	mu.Lock()
	defer mu.Unlock()

	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return 0, fmt.Errorf("storage: 打开临时文件失败: %w", err)
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("storage: 读取临时文件状态失败: %w", err)
	}
	received := st.Size()

	switch {
	case offset == received:
		// 正常追加
	case offset < received:
		// 重传旧块：截断到该偏移，随后的写入覆盖原有字节。
		// 这是「同一偏移重传幂等」的实现方式，也顺带支持客户端回退重传。
		if err := f.Truncate(offset); err != nil {
			return 0, fmt.Errorf("storage: 截断临时文件失败: %w", err)
		}
		received = offset
	default:
		return received, ErrOffsetGap
	}

	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return received, fmt.Errorf("storage: 定位写入位置失败: %w", err)
	}

	// 多留 1 字节用于判断是否超过分块上限，不多读整份文件。
	written, err := io.Copy(f, io.LimitReader(chunk, maxChunk+1))
	if err != nil {
		// 写入失败时把文件截回 received，避免留下半块。
		_ = f.Truncate(received)
		return received, fmt.Errorf("storage: 写入分块失败: %w", err)
	}
	if written > maxChunk {
		_ = f.Truncate(received)
		return received, ErrChunkTooLarge
	}
	if received+written > totalLimit {
		_ = f.Truncate(received)
		return received, ErrSizeLimitExceeded
	}
	if err := f.Sync(); err != nil {
		_ = f.Truncate(received)
		return received, fmt.Errorf("storage: 刷盘失败: %w", err)
	}
	return received + written, nil
}

// PartSize 返回会话已接收的字节数，没有临时文件时返回 0。
func (s *LocalStore) PartSize(uploadID string) (int64, error) {
	path, err := s.partFile(uploadID)
	if err != nil {
		return 0, err
	}
	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil
		}
		return 0, fmt.Errorf("storage: 读取临时文件状态失败: %w", err)
	}
	return st.Size(), nil
}

// HashPart 计算会话临时文件的 SHA-256 与实际字节数（流式读，不整份进内存）。
func (s *LocalStore) HashPart(ctx context.Context, uploadID string) (string, int64, error) {
	path, err := s.partFile(uploadID)
	if err != nil {
		return "", 0, err
	}

	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", 0, ErrObjectNotFound
		}
		return "", 0, fmt.Errorf("storage: 打开临时文件失败: %w", err)
	}
	defer f.Close()

	hasher := sha256.New()
	n, err := io.Copy(hasher, f)
	if err != nil {
		return "", 0, fmt.Errorf("storage: 计算内容哈希失败: %w", err)
	}
	return hex.EncodeToString(hasher.Sum(nil)), n, nil
}

// CommitPart 把会话临时文件原子落位到正式存储键。
//
// 调用前必须已经校验过哈希与大小（这是「不一致不落盘」的分界线）。
// 返回正式的 Blob 描述。
func (s *LocalStore) CommitPart(ctx context.Context, uploadID, storageKey string, contentHash string) (Blob, error) {
	path, err := s.partFile(uploadID)
	if err != nil {
		return Blob{}, err
	}

	mu := s.lockFor(uploadID)
	mu.Lock()
	defer mu.Unlock()

	st, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Blob{}, ErrObjectNotFound
		}
		return Blob{}, fmt.Errorf("storage: 读取临时文件状态失败: %w", err)
	}
	if err := s.commitTemp(path, storageKey); err != nil {
		return Blob{}, err
	}
	return Blob{StorageKey: storageKey, Size: st.Size(), ContentHash: contentHash}, nil
}

// DiscardPart 删除会话临时文件（提交失败、会话作废时调用）。幂等。
func (s *LocalStore) DiscardPart(uploadID string) error {
	path, err := s.partFile(uploadID)
	if err != nil {
		return err
	}
	mu := s.lockFor(uploadID)
	mu.Lock()
	defer mu.Unlock()

	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("storage: 删除临时文件失败: %w", err)
	}
	return nil
}

// NormalizeContentHash 把客户端声明的哈希规范成可比较形式。
//
// 客户端可能带 `sha256:` 前缀、大写十六进制，或前后空格；这些都不该导致
// 「内容其实一致但被判不一致」。只认 SHA-256 一种算法，长度必须 64 位十六进制，
// 否则返回 ErrHashMismatch 的包装错误（调用方按 400 处理）。
func NormalizeContentHash(raw string) (string, error) {
	h := strings.ToLower(strings.TrimSpace(raw))
	h = strings.TrimPrefix(h, "sha256:")
	h = strings.TrimPrefix(h, "sha256=")
	if len(h) != 64 {
		return "", fmt.Errorf("%w: 需要的格式是 64 位十六进制 SHA-256", ErrHashMismatch)
	}
	for _, c := range h {
		isDigit := c >= '0' && c <= '9'
		isHex := c >= 'a' && c <= 'f'
		if !isDigit && !isHex {
			return "", fmt.Errorf("%w: 需要的格式是 64 位十六进制 SHA-256", ErrHashMismatch)
		}
	}
	return h, nil
}
