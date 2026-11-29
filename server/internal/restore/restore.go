package restore

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"archivesync/server/internal/snapshot"
)

// targetDBName 是恢复后元数据库在数据目录里的固定文件名（与
// metadata.DBFileName 同一口径，那边常量未导出，这里按恢复侧需要重述）。
const targetDBName = "archivesync.db"

// 元数据库三件套（本体 + WAL/SHM 旁路）。覆盖旧实例的数据目录时必须先
// 清掉三件套：残留的 -wal/-shm 会让 SQLite 拿旧旁路去「恢复」新库，直接损坏。
var targetDBTrio = []string{targetDBName, targetDBName + "-wal", targetDBName + "-shm"}

// DB 快照来源标记（Result.DBSource）。导出供 CLI 摘要区分展示。
const (
	// DBSourceRunRecord 表示元数据库取自最近一次成功 run 记录引用的 db_file（常规口径）。
	DBSourceRunRecord = "run_record"
	// DBSourceDir 表示 runs 记录缺失，按第二副本 db/ 目录最新快照兜底。
	DBSourceDir = "db_dir"
)

// Options 是恢复工具的输入。
type Options struct {
	// DestDir 是第二副本根目录（快照产物所在）。必填。
	DestDir string
	// DataDir 是目标数据目录（全新目录，或已停用实例的目录）。必填。
	DataDir string
	// Force 允许目标目录非空时继续（覆盖元数据库三件套；对象文件已存在
	// 且哈希一致的跳过、不一致的仍然报错退出——Force 不覆盖内容不同的文件）。
	Force bool
}

// Result 是一次恢复的摘要（设计 §3.5 第 4 步）。
type Result struct {
	DestDir string
	DataDir string
	// SnapshotAt 是 manifest.last_snapshot_at（快照时点）。
	SnapshotAt string
	// ObjectCount / VersionCount / TotalBytes 照抄 manifest 计数头。
	ObjectCount  int
	VersionCount int
	TotalBytes   int64
	// CopiedFiles / SkippedFiles 是对象文件的实际动作计数（跳过 = 已存在
	// 且哈希一致）。
	CopiedFiles  int
	SkippedFiles int
	// DBFile 是采用的第二副本侧 DB 快照文件名；DBSource 说明定位来源。
	DBFile   string
	DBSource string
	// DBReplaced 表示目标目录原有的元数据库三件套是否被移除覆盖。
	DBReplaced bool
}

// TargetNotEmptyError 表示目标数据目录非空、默认拒绝写入（安全红线）。
type TargetNotEmptyError struct {
	DataDir string
	Entries []string
}

func (e *TargetNotEmptyError) Error() string {
	preview := e.Entries
	if len(preview) > 5 {
		preview = preview[:5]
	}
	return fmt.Sprintf("restore: 目标数据目录 %s 非空，默认拒绝写入以防覆盖现有数据（共 %d 项，如 %v）。"+
		"确认它是全新目录、或旧实例已停用后，加 -force 重试", e.DataDir, len(e.Entries), preview)
}

// TargetConflictError 表示目标目录已有同名但内容不一致的版本文件。
// 这类文件 -force 也不覆盖：内容不同说明目标目录多半选错了。
type TargetConflictError struct {
	Conflicts []Mismatch
}

func (e *TargetConflictError) Error() string {
	first := e.Conflicts[0]
	return fmt.Sprintf("restore: 目标数据目录已有 %d 个同名但内容不一致的版本文件（首个: %s），为防误覆盖已停止恢复"+
		"（-force 也不覆盖内容不一致的文件）。若目标目录选错请换全新目录", len(e.Conflicts), first.StorageKey)
}

// Run 执行恢复（设计 §3.5）：
//
//  1. 第一阶段完整性校验：逐 storage_key 对账副本 objects/ 文件存在 +
//     SHA-256 与 manifest 一致；不过 → 列清单退出，目标目录零写入；
//  2. 定位元数据库快照（最近一次成功 run 记录引用的 db_file）并 quick_check；
//  3. 目标目录安全检查：非空默认拒绝（Force 放行）；
//  4. 规划对象复制（先全量规划再动手：目标已有一致文件跳过、不一致整体
//     退出且一个文件都不写）；
//  5. 逐文件复制（tmp 暂存 → 边复制边算哈希 → rename 落位）；
//  6. 最后写元数据库：清三件套（如有）→ tmp 暂存 → quick_check → 落位。
//     DB 放最后：它是「不可回头」的一步，之前任何失败都不动旧实例的库。
func Run(opts Options) (*Result, error) {
	absDest, absData, err := normalizeDirs(opts)
	if err != nil {
		return nil, err
	}

	// 1. 完整性校验（只读副本；不过闸门绝不碰目标目录）。
	rep, err := Verify(absDest)
	if err != nil {
		return nil, err
	}
	if !rep.OK() {
		return nil, &VerificationError{Report: rep}
	}

	// 2. 定位并预检元数据库快照（同样只读副本）。
	dbName, dbFromRun, err := locateDBSnapshot(absDest)
	if err != nil {
		return nil, err
	}
	dbSrc := filepath.Join(absDest, dirDB, dbName)
	if err := quickCheckDBFile(dbSrc); err != nil {
		return nil, err
	}
	dbSource := DBSourceRunRecord
	if !dbFromRun {
		dbSource = DBSourceDir
	}

	m, err := loadManifestForRestore(absDest)
	if err != nil {
		return nil, err // Verify 已读过一遍，这里再取一次用于规划；中途被改动的情形由复制期哈希对账兜底
	}

	// 3. 目标目录安全检查：非空默认拒绝（红线）。
	entries, dbTrioExists, err := inspectTarget(absData)
	if err != nil {
		return nil, err
	}
	if len(entries) > 0 && !opts.Force {
		return nil, &TargetNotEmptyError{DataDir: absData, Entries: entries}
	}

	// 4. 规划对象复制：全部判定完才动手，任何冲突在写盘之前整体退出。
	type copyItem struct {
		version snapshot.ManifestVersion
	}
	var plan []copyItem
	var skipped int
	var conflicts []Mismatch
	for _, obj := range m.Objects {
		for _, v := range obj.Versions {
			dst := filepath.Join(absData, filepath.FromSlash(v.StorageKey))
			got, err := fileSHA256(dst)
			switch {
			case errors.Is(err, os.ErrNotExist):
				plan = append(plan, copyItem{version: v})
			case err != nil:
				return nil, fmt.Errorf("restore: 读取目标文件 %s 失败: %w", dst, err)
			case got == v.ContentHash:
				skipped++
			default:
				conflicts = append(conflicts, Mismatch{StorageKey: v.StorageKey, Want: v.ContentHash, Got: got})
			}
		}
	}
	if len(conflicts) > 0 {
		return nil, &TargetConflictError{Conflicts: conflicts}
	}

	// 5. 执行对象复制。
	if err := os.MkdirAll(filepath.Join(absData, dirObjects), 0o755); err != nil {
		return nil, fmt.Errorf("restore: 创建目标对象目录失败: %w", err)
	}
	tmpDir := filepath.Join(absData, "tmp")
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return nil, fmt.Errorf("restore: 创建目标临时目录失败: %w", err)
	}
	var staged []string // 本轮创建的暂存文件；收尾统一清理（已 rename 走的是无害空操作）
	defer func() {
		for _, p := range staged {
			_ = os.Remove(p)
		}
	}()

	copied := 0
	for _, item := range plan {
		src := filepath.Join(absDest, filepath.FromSlash(item.version.StorageKey))
		dst := filepath.Join(absData, filepath.FromSlash(item.version.StorageKey))
		stagedPath, err := stageFile(src, tmpDir, &staged,
			item.version.ContentHash, item.version.Size)
		if err != nil {
			return nil, err
		}
		if err := landStaged(stagedPath, dst); err != nil {
			return nil, err
		}
		copied++
	}

	// 6. 元数据库（最后一步，不可回头）：清三件套 → tmp 暂存 → quick_check
	// → 原子落位。quick_check 过了才允许落位，坏库永远到不了正式路径。
	dbReplaced := false
	if dbTrioExists {
		for _, name := range targetDBTrio {
			if err := os.Remove(filepath.Join(absData, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("restore: 移除目标目录旧元数据库 %s 失败: %w", name, err)
			}
		}
		dbReplaced = true
	}
	dbStaged, err := stageFile(dbSrc, tmpDir, &staged, "", -1)
	if err != nil {
		return nil, err
	}
	if err := quickCheckDBFile(dbStaged); err != nil {
		return nil, err
	}
	if err := landStaged(dbStaged, filepath.Join(absData, targetDBName)); err != nil {
		return nil, fmt.Errorf("restore: 元数据库落位失败: %w", err)
	}

	return &Result{
		DestDir:      absDest,
		DataDir:      absData,
		SnapshotAt:   m.LastSnapshotAt,
		ObjectCount:  m.ObjectCount,
		VersionCount: m.VersionCount,
		TotalBytes:   m.TotalBytes,
		CopiedFiles:  copied,
		SkippedFiles: skipped,
		DBFile:       dbName,
		DBSource:     dbSource,
		DBReplaced:   dbReplaced,
	}, nil
}

// normalizeDirs 解析并校验两个目录参数：非空、绝对化、不能相同、不能互为
// 祖先——恢复进第二副本目录自己会污染真相源，必须当场拒绝。
func normalizeDirs(opts Options) (string, string, error) {
	dest := strings.TrimSpace(opts.DestDir)
	data := strings.TrimSpace(opts.DataDir)
	if dest == "" {
		return "", "", fmt.Errorf("restore: 第二副本目录（dest_dir）不能为空")
	}
	if data == "" {
		return "", "", fmt.Errorf("restore: 目标数据目录（data_dir）不能为空")
	}
	absDest, err := filepath.Abs(dest)
	if err != nil {
		return "", "", fmt.Errorf("restore: 解析第二副本目录 %q 失败: %w", dest, err)
	}
	absData, err := filepath.Abs(data)
	if err != nil {
		return "", "", fmt.Errorf("restore: 解析目标数据目录 %q 失败: %w", data, err)
	}
	if absData == absDest {
		return "", "", fmt.Errorf("restore: 目标数据目录与第二副本目录相同（%s）——恢复会污染第二副本，请换目录", absDest)
	}
	for _, pair := range []struct{ inner, outer string }{
		{absData, absDest}, // 目标在副本之内
		{absDest, absData}, // 副本在目标之内
	} {
		if rel, err := filepath.Rel(pair.outer, pair.inner); err == nil &&
			rel != ".." && rel != "." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", "", fmt.Errorf("restore: 目录 %s 在目录 %s 之内，二者不能互为嵌套（会污染第二副本或误伤目标目录）",
				pair.inner, pair.outer)
		}
	}
	return absDest, absData, nil
}

// inspectTarget 检查目标数据目录现状：返回顶层条目名与「元数据库三件套
// 是否存在」。目录不存在视为全新。
func inspectTarget(dataDir string) ([]string, bool, error) {
	st, err := os.Stat(dataDir)
	if os.IsNotExist(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("restore: 读取目标数据目录 %s 失败: %w", dataDir, err)
	}
	if !st.IsDir() {
		return nil, false, fmt.Errorf("restore: 目标数据目录 %s 不是目录", dataDir)
	}
	dirEntries, err := os.ReadDir(dataDir)
	if err != nil {
		return nil, false, fmt.Errorf("restore: 读取目标数据目录 %s 失败: %w", dataDir, err)
	}
	names := make([]string, 0, len(dirEntries))
	trio := false
	for _, e := range dirEntries {
		names = append(names, e.Name())
		for _, t := range targetDBTrio {
			if e.Name() == t {
				trio = true
			}
		}
	}
	return names, trio, nil
}

// stageFile 把 src 的内容复制进 tmpDir 的暂存文件，边复制边算 SHA-256，
// 并（可选）做字节数与哈希对账。wantHash 为空串时跳过哈希对账（元数据库
// 没有 manifest 条目可对，落位前用 quick_check 把关），wantSize < 0 时跳过
// 字节数对账。返回暂存文件路径；失败时清理暂存并返回错误。
func stageFile(src, tmpDir string, staged *[]string, wantHash string, wantSize int64) (string, error) {
	in, err := os.Open(src)
	if err != nil {
		return "", fmt.Errorf("restore: 打开源文件 %s 失败: %w", src, err)
	}
	defer in.Close()

	tmp, err := os.CreateTemp(tmpDir, "restore-*.part")
	if err != nil {
		return "", fmt.Errorf("restore: 创建暂存文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	*staged = append(*staged, tmpPath)

	h := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, h), in)
	if err != nil {
		tmp.Close()
		return "", fmt.Errorf("restore: 复制 %s 失败: %w", src, err)
	}
	if wantSize >= 0 && written != wantSize {
		tmp.Close()
		return "", fmt.Errorf("restore: 复制 %s 字节数 %d 与元数据 %d 不符", src, written, wantSize)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", fmt.Errorf("restore: 刷盘 %s 失败: %w", src, err)
	}
	if err := tmp.Close(); err != nil {
		return "", fmt.Errorf("restore: 关闭暂存文件失败: %w", err)
	}
	if wantHash != "" {
		if got := hex.EncodeToString(h.Sum(nil)); got != wantHash {
			return "", fmt.Errorf("restore: 复制 %s 后哈希对账不符（期望 %s 实得 %s）——副本文件在第一阶段校验后发生了变化，请重新快照",
				src, wantHash, got)
		}
	}
	return tmpPath, nil
}

// landStaged 把暂存文件原子挪到正式位置（暂存与正式位置同在目标数据目录
// 之下，rename 同卷原子）。
func landStaged(tmpPath, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return fmt.Errorf("restore: 创建目标目录失败: %w", err)
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return fmt.Errorf("restore: 文件落位 %s 失败: %w", dst, err)
	}
	return nil
}
