package storage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// newTestStore 在临时目录里建一个 LocalStore。
func newTestStore(t *testing.T) *LocalStore {
	t.Helper()
	s, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocal 失败: %v", err)
	}
	return s
}

// sha256Hex 算一段字节的 SHA-256，用于断言落盘内容与声明一致。
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// TestAppendChunkSequential 验证顺序分块能把内容拼成完整文件，
// 且 PartSize 与 HashPart 返回的字节数和哈希都与拼接结果一致。
func TestAppendChunkSequential(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	part1 := bytes.Repeat([]byte("A"), 4096)
	part2 := bytes.Repeat([]byte("B"), 4096)

	offset, err := s.AppendChunk(ctx, "upl_seq", 0, bytes.NewReader(part1), DefaultChunkSize, MaxObjectSize)
	if err != nil {
		t.Fatalf("第一块追加失败: %v", err)
	}
	if offset != int64(len(part1)) {
		t.Fatalf("第一块后 offset = %d，期望 %d", offset, len(part1))
	}

	offset, err = s.AppendChunk(ctx, "upl_seq", offset, bytes.NewReader(part2), DefaultChunkSize, MaxObjectSize)
	if err != nil {
		t.Fatalf("第二块追加失败: %v", err)
	}
	want := append(append([]byte{}, part1...), part2...)
	if offset != int64(len(want)) {
		t.Fatalf("第二块后 offset = %d，期望 %d", offset, len(want))
	}

	size, err := s.PartSize("upl_seq")
	if err != nil {
		t.Fatalf("PartSize 失败: %v", err)
	}
	if size != int64(len(want)) {
		t.Fatalf("PartSize = %d，期望 %d", size, len(want))
	}

	gotHash, gotSize, err := s.HashPart(ctx, "upl_seq")
	if err != nil {
		t.Fatalf("HashPart 失败: %v", err)
	}
	if gotSize != int64(len(want)) {
		t.Fatalf("HashPart 字节数 = %d，期望 %d", gotSize, len(want))
	}
	if gotHash != sha256Hex(want) {
		t.Fatalf("HashPart 哈希 = %s，期望 %s", gotHash, sha256Hex(want))
	}
}

// TestAppendChunkSameOffsetIsIdempotent 验证「同一偏移重传幂等」：
// 把同一块再传一遍，文件内容与大小都不变，不会变成两倍长。
//
// 这是断点续传在网络抖动下最常见的用法（上一个响应丢了，客户端不知道
// 服务端其实已经收到，于是重发同一块），如果这里不幂等，用户会拿到一个
// 中间夹着重复字节的坏文件，而且哈希校验才发现，等于白传一遍。
func TestAppendChunkSameOffsetIsIdempotent(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	chunk := bytes.Repeat([]byte("X"), 1024)
	if _, err := s.AppendChunk(ctx, "upl_idem", 0, bytes.NewReader(chunk), DefaultChunkSize, MaxObjectSize); err != nil {
		t.Fatalf("首次追加失败: %v", err)
	}

	offset, err := s.AppendChunk(ctx, "upl_idem", 0, bytes.NewReader(chunk), DefaultChunkSize, MaxObjectSize)
	if err != nil {
		t.Fatalf("重传同一块失败: %v", err)
	}
	if offset != int64(len(chunk)) {
		t.Fatalf("重传后 offset = %d，期望 %d（不应累加）", offset, len(chunk))
	}

	size, err := s.PartSize("upl_idem")
	if err != nil {
		t.Fatalf("PartSize 失败: %v", err)
	}
	if size != int64(len(chunk)) {
		t.Fatalf("重传后文件大小 = %d，期望 %d", size, len(chunk))
	}

	gotHash, _, err := s.HashPart(ctx, "upl_idem")
	if err != nil {
		t.Fatalf("HashPart 失败: %v", err)
	}
	if gotHash != sha256Hex(chunk) {
		t.Fatalf("重传后哈希与单块不一致，说明内容被写乱了")
	}
}

// TestAppendChunkOffsetGapRejected 验证偏移跳跃被拒：
// 服务端只收到 1024 字节时，要求从 5000 开始写必须报 ErrOffsetGap，
// 而不是先在中间填零——填零会让文件看起来「大小对了但内容错了」。
func TestAppendChunkOffsetGapRejected(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	chunk := bytes.Repeat([]byte("Y"), 1024)
	if _, err := s.AppendChunk(ctx, "upl_gap", 0, bytes.NewReader(chunk), DefaultChunkSize, MaxObjectSize); err != nil {
		t.Fatalf("首次追加失败: %v", err)
	}

	received, err := s.AppendChunk(ctx, "upl_gap", 5000, bytes.NewReader(chunk), DefaultChunkSize, MaxObjectSize)
	if !errors.Is(err, ErrOffsetGap) {
		t.Fatalf("偏移跳跃错误 = %v，期望 ErrOffsetGap", err)
	}
	if received != int64(len(chunk)) {
		t.Fatalf("拒绝后返回的已接收字节数 = %d，期望 %d（应告诉客户端真实进度）", received, len(chunk))
	}

	size, err := s.PartSize("upl_gap")
	if err != nil {
		t.Fatalf("PartSize 失败: %v", err)
	}
	if size != int64(len(chunk)) {
		t.Fatalf("被拒后文件大小 = %d，期望 %d（拒绝不应写入任何字节）", size, len(chunk))
	}
}

// TestAppendChunkTooLargeRejected 验证单块超过 chunk_size 被拒且不留残块。
func TestAppendChunkTooLargeRejected(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	var buf bytes.Buffer
	buf.WriteString("HEAD")
	big := bytes.Repeat([]byte("Z"), 4096)

	// 先写 4 字节，再用 maxChunk=1024 的会话传 4096 字节。
	if _, err := s.AppendChunk(ctx, "upl_big", 0, strings.NewReader("HEAD"), DefaultChunkSize, MaxObjectSize); err != nil {
		t.Fatalf("首块失败: %v", err)
	}
	_, err := s.AppendChunk(ctx, "upl_big", 4, bytes.NewReader(big), 1024, MaxObjectSize)
	if !errors.Is(err, ErrChunkTooLarge) {
		t.Fatalf("超分块错误 = %v，期望 ErrChunkTooLarge", err)
	}

	size, err := s.PartSize("upl_big")
	if err != nil {
		t.Fatalf("PartSize 失败: %v", err)
	}
	if size != 4 {
		t.Fatalf("超分块被拒后文件大小 = %d，期望 4（被拒的分块不应留下部分字节）", size)
	}
}

// TestAppendChunkTotalLimitRejected 验证超过单文件总上限被拒。
func TestAppendChunkTotalLimitRejected(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if _, err := s.AppendChunk(ctx, "upl_total", 0, strings.NewReader("12345"), DefaultChunkSize, 6); err != nil {
		t.Fatalf("首块失败: %v", err)
	}
	_, err := s.AppendChunk(ctx, "upl_total", 5, strings.NewReader("6789"), DefaultChunkSize, 6)
	if !errors.Is(err, ErrSizeLimitExceeded) {
		t.Fatalf("超总上限错误 = %v，期望 ErrSizeLimitExceeded", err)
	}

	size, err := s.PartSize("upl_total")
	if err != nil {
		t.Fatalf("PartSize 失败: %v", err)
	}
	if size != 5 {
		t.Fatalf("超上限被拒后文件大小 = %d，期望 5", size)
	}
}

// TestCommitPartIsAtomicAndClean 验证提交后：正式存储键存在且内容正确，
// 临时文件消失，objects/ 下不多出无关文件。
func TestCommitPartIsAtomicAndClean(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	content := []byte("hello archive sync")
	if _, err := s.AppendChunk(ctx, "upl_commit", 0, bytes.NewReader(content), DefaultChunkSize, MaxObjectSize); err != nil {
		t.Fatalf("追加失败: %v", err)
	}

	key, err := StorageKeyForVersion("obj_1", "ver_1")
	if err != nil {
		t.Fatalf("StorageKeyForVersion 失败: %v", err)
	}
	hash, _, err := s.HashPart(ctx, "upl_commit")
	if err != nil {
		t.Fatalf("HashPart 失败: %v", err)
	}
	blob, err := s.CommitPart(ctx, "upl_commit", key, hash)
	if err != nil {
		t.Fatalf("CommitPart 失败: %v", err)
	}
	if blob.StorageKey != key {
		t.Fatalf("Blob.StorageKey = %s，期望 %s", blob.StorageKey, key)
	}
	if blob.Size != int64(len(content)) {
		t.Fatalf("Blob.Size = %d，期望 %d", blob.Size, len(content))
	}

	// 正式键可读且内容一致。
	rc, err := s.Open(ctx, key)
	if err != nil {
		t.Fatalf("Open 正式键失败: %v", err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("读取正式内容失败: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("正式内容 = %q，期望 %q", got, content)
	}

	// 临时文件必须已经不在（rename 是移动，不是复制）。
	exists, err := s.Exists(key)
	if err != nil {
		t.Fatalf("Exists 失败: %v", err)
	}
	if !exists {
		t.Fatalf("正式存储键应该存在")
	}
	partPath := filepath.Join(s.Root(), tmpDirName, "upl_commit"+partSuffix)
	if _, statErr := os.Stat(partPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("临时文件应已被移走，stat 错误 = %v", statErr)
	}
}

// TestFailedUploadLeavesNoOfficialObject 是本卡「中断不留半成品」的核心断言：
// 只传了部分分块就放弃，objects/ 目录下必须一个文件都没有。
func TestFailedUploadLeavesNoOfficialObject(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	if _, err := s.AppendChunk(ctx, "upl_half", 0, strings.NewReader("only half"), DefaultChunkSize, MaxObjectSize); err != nil {
		t.Fatalf("追加失败: %v", err)
	}
	// 模拟客户端放弃：丢弃临时文件。
	if err := s.DiscardPart("upl_half"); err != nil {
		t.Fatalf("DiscardPart 失败: %v", err)
	}

	// objects/ 下不应有任何文件。
	root := filepath.Join(s.Root(), objectRootName)
	err := filepath.Walk(root, func(path string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !info.IsDir() {
			t.Errorf("objects/ 下出现了文件 %s，中断的上传不应污染正式存储", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("遍历 objects 目录失败: %v", err)
	}
}

// TestDeleteIsIdempotent 验证删除不存在的键也返回 nil。
func TestDeleteIsIdempotent(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	key, _ := StorageKeyForVersion("obj_x", "ver_x")
	if err := s.Delete(ctx, key); err != nil {
		t.Fatalf("删除不存在的键应返回 nil，实际 %v", err)
	}

	content := []byte("bye")
	if _, err := s.Put(ctx, "obj_x", "ver_x", bytes.NewReader(content), 0); err != nil {
		t.Fatalf("Put 失败: %v", err)
	}
	if err := s.Delete(ctx, key); err != nil {
		t.Fatalf("删除已存在的键失败: %v", err)
	}
	exists, err := s.Exists(key)
	if err != nil {
		t.Fatalf("Exists 失败: %v", err)
	}
	if exists {
		t.Fatalf("删除后文件仍然存在")
	}
}

// TestPutRejectsOversize 验证 Put 在读满 limit+1 字节时立刻拒绝。
func TestPutRejectsOversize(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	_, err := s.Put(ctx, "obj_big", "ver_big", strings.NewReader(strings.Repeat("q", 100)), 10)
	if !errors.Is(err, ErrSizeLimitExceeded) {
		t.Fatalf("超限错误 = %v，期望 ErrSizeLimitExceeded", err)
	}
	exists, statErr := s.Exists("objects/obj_big/ver_big")
	if statErr != nil {
		t.Fatalf("Exists 失败: %v", statErr)
	}
	if exists {
		t.Fatalf("超限失败后不应留下正式文件")
	}
}

// TestStorageKeyRejectsTraversal 验证存储键校验挡住路径穿越。
//
// 这些键来自数据库，正常不会是这样；但存储层是最后一道闸，
// 一旦哪天有人把用户可控字符串拼进来，这里必须挡住。
func TestStorageKeyRejectsTraversal(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	bad := []string{
		"",
		"objects/../etc/passwd",
		`objects\..\..\windows`,
		"/absolute/path",
		"objects//empty",
		"objects/./x",
	}
	for _, key := range bad {
		if _, err := s.Open(ctx, key); !errors.Is(err, ErrInvalidStorageKey) {
			t.Errorf("Open(%q) 错误 = %v，期望 ErrInvalidStorageKey", key, err)
		}
		if err := s.Delete(ctx, key); !errors.Is(err, ErrInvalidStorageKey) {
			t.Errorf("Delete(%q) 错误 = %v，期望 ErrInvalidStorageKey", key, err)
		}
	}

	// 合法键不应被误拒。
	good, err := StorageKeyForVersion("obj_ok", "ver_ok")
	if err != nil {
		t.Fatalf("合法 ID 被 StorageKeyForVersion 拒绝: %v", err)
	}
	if good != "objects/obj_ok/ver_ok" {
		t.Fatalf("存储键格式 = %s，期望 objects/obj_ok/ver_ok", good)
	}

	// Windows 保留设备名必须被拒（CON.txt 之类写进去读不回来）。
	if _, err := StorageKeyForVersion("CON", "ver_1"); !errors.Is(err, ErrInvalidStorageKey) {
		t.Errorf("Windows 设备名 CON 应被拒绝，实际错误 %v", err)
	}
}

// TestNormalizeContentHash 验证客户端哈希的规范化与拒绝。
func TestNormalizeContentHash(t *testing.T) {
	valid := strings.Repeat("ab", 32) // 64 位十六进制
	cases := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{"原样", valid, valid, false},
		{"大写转小写", strings.ToUpper(valid), valid, false},
		{"去 sha256: 前缀", "sha256:" + valid, valid, false},
		{"去 sha256= 前缀", "sha256=" + valid, valid, false},
		{"前后空格", "  " + valid + "  ", valid, false},
		{"长度不足", "abc", "", true},
		{"非十六进制", strings.Repeat("zz", 32), "", true},
		{"空串", "", "", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := NormalizeContentHash(c.in)
			if c.wantErr {
				if !errors.Is(err, ErrHashMismatch) {
					t.Fatalf("错误 = %v，期望 ErrHashMismatch", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("不应报错，实际 %v", err)
			}
			if got != c.want {
				t.Fatalf("结果 = %s，期望 %s", got, c.want)
			}
		})
	}
}

// TestConstantsMatchDesignDoc 确认冻结值与设计文档第 14 节第 7 条一致。
// 改这些值等于改产品规则，必须是显式改动。
func TestConstantsMatchDesignDoc(t *testing.T) {
	if DefaultChunkSize != 8<<20 {
		t.Errorf("分块大小 = %d，设计文档冻结值 8388608（8 MB）", DefaultChunkSize)
	}
	if MaxObjectSize != 4<<30 {
		t.Errorf("单文件上限 = %d，设计文档冻结值 4294967296（4 GB）", MaxObjectSize)
	}
}
