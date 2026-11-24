package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// openForRead 打开文件用于读取。
//
// 单独抽出来是为了将来在 Windows 上加「独占打开检测」（方案 §5.1 第二闸）：
// 如果文件被游戏以独占模式写，OpenFile 会直接失败，此刻就不该上传。
func openForRead(path string) (*os.File, error) {
	return os.Open(path)
}

// hashFile 计算文件内容的 SHA-256，返回不带前缀的小写 hex。
//
// 服务端的 content_hash 存储时已归一化（无 sha256: 前缀），agent 本地也统一用
// 无前缀形式，比较时就不用反复剥前缀。
func hashFile(path string) (string, int64, error) {
	f, err := openForRead(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

// HashFile 是 hashFile 的导出版本，CLI 回滚后做本地校验用。
func HashFile(path string) (string, int64, error) { return hashFile(path) }

// normalizeHash 容忍两种写法（带或不带 sha256: 前缀），统一成无前缀小写。
func normalizeHash(h string) string {
	h = strings.TrimSpace(strings.ToLower(h))
	return strings.TrimPrefix(h, "sha256:")
}

// writeAtomically 把 r 的内容写到 dest：先写 dest+".part"，成功后 rename。
// 与客户端下载落盘、回滚落盘共用同一实现——落盘要么是旧内容，要么是新内容，
// 不会出现「写了一半的存档」。
func writeAtomically(dest string, r io.Reader) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return fmt.Errorf("创建目标目录失败: %w", err)
	}
	tmp := dest + ".archivesync-part"
	f, err := os.Create(tmp)
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		os.Remove(tmp)
		return fmt.Errorf("写临时文件失败: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("关闭临时文件失败: %w", err)
	}
	if err := os.Rename(tmp, dest); err != nil {
		os.Remove(tmp)
		return fmt.Errorf("替换目标文件失败: %w", err)
	}
	return nil
}
