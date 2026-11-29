// Package restore 实现 ArchiveSync 的「恢复演练」工具：从第二副本
// （快照目录）把全部版本内容与元数据库恢复到一个新的数据目录。
//
// 设计依据：docs/P1-3-第二副本-设计-2026-11-29.md §3.5、D8。恢复器只是
// 「搬运」，不含任何业务重建逻辑——对象文件按 storage_key 原样复制回
// <dataDir>/objects/，元数据库按「最近一次成功 run 记录引用的 DB」放回
// <dataDir>/archivesync.db，服务端即可直接启动。
//
// 安全红线（任务卡 §0.7）：
//   - 第一阶段完整性校验不通过 → 列清单报错退出，目标目录零写入；
//   - 目标数据目录非空默认拒绝（需 Force），覆盖前先清元数据库三件套
//     （archivesync.db / -wal / -shm）；
//   - 已存在且哈希一致的对象文件跳过，不一致的报错退出，绝不静默覆盖。
//
// 本包只读第二副本、只写目标数据目录，与快照引擎（internal/snapshot，
// 只读主存储、只写 dest_dir）方向相反、互不触碰。
package restore

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"archivesync/server/internal/snapshot"

	// 纯 Go SQLite 驱动：quick_check 需要。显式引入而不依赖 snapshot→
	// metadata 的传递副作用，包依赖关系一眼可读。
	_ "modernc.org/sqlite"
)

// 第二副本侧的固定布局名与命名规则（与 internal/snapshot 的 dest_dir 布局
// 一致，设计 §3.1；那边未导出，这里按恢复需要的最小集重述）。
const (
	manifestFileName = "manifest.json"
	dirDB            = "db"
	dirObjects       = "objects"
	dirRuns          = "runs"

	// manifestVersionV1 是设计 §3.2 冻结的 schema 版本，恢复器只认它。
	manifestVersionV1 = 1

	// statusSuccess 与 snapshot.RunRecord.Status 的成功值一致（那边常量未导出）。
	statusSuccess = "success"

	// dbFilePrefix/Suffix 是 DB 快照文件名规则（archivesync-<ts>.db）。
	dbFilePrefix = "archivesync-"
	dbFileSuffix = ".db"
)

// Mismatch 是一处「副本文件存在但内容对不上 manifest」的记录。
type Mismatch struct {
	// StorageKey 是版本存储键（objects/<oid>/<ver>）。
	StorageKey string
	// Want 是 manifest 里声明的内容哈希；Got 是副本文件实得 SHA-256。
	Want string
	Got  string
}

// VerificationReport 是第一阶段完整性校验（设计 §3.5 第 1 步）的报告。
type VerificationReport struct {
	// ObjectCount / VersionCount / TotalBytes 照抄 manifest 的计数头
	// （manifest 是唯一真相源）。
	ObjectCount  int
	VersionCount int
	TotalBytes   int64
	// CheckedFiles 是实际参与对账的版本文件数（去重后）。
	CheckedFiles int
	// Missing 是副本里缺失的 storage_key 清单。
	Missing []string
	// HashMismatch 是存在但 SHA-256 与 manifest 不符的清单（与 Missing 分列）。
	HashMismatch []Mismatch
}

// OK 报告完整性校验是否全部通过。
func (r *VerificationReport) OK() bool {
	return len(r.Missing) == 0 && len(r.HashMismatch) == 0
}

// VerificationError 表示第一阶段校验未通过。恢复在写目标目录任何东西之前
// 就已停止；Error() 产出可直接给用户看的分列清单。
type VerificationError struct {
	Report *VerificationReport
}

// maxListDisplay 是错误消息里每个清单最多逐条列出的条数，超出折叠为计数
// （被人为删掉一大批文件时消息不至于刷屏）。
const maxListDisplay = 20

func (e *VerificationError) Error() string {
	var b strings.Builder
	fmt.Fprintf(&b, "restore: 第二副本完整性校验未通过，恢复已停止（目标目录未写入任何内容）: 共检查 %d 个版本文件，缺失 %d 个，哈希不符 %d 个",
		e.Report.CheckedFiles, len(e.Report.Missing), len(e.Report.HashMismatch))
	if len(e.Report.Missing) > 0 {
		fmt.Fprintf(&b, "\n缺失的版本文件（%d）:", len(e.Report.Missing))
		for i, key := range e.Report.Missing {
			if i == maxListDisplay {
				fmt.Fprintf(&b, "\n  ……另有 %d 个未逐条列出", len(e.Report.Missing)-i)
				break
			}
			fmt.Fprintf(&b, "\n  - %s", key)
		}
	}
	if len(e.Report.HashMismatch) > 0 {
		fmt.Fprintf(&b, "\n哈希不符的版本文件（%d）:", len(e.Report.HashMismatch))
		for i, mm := range e.Report.HashMismatch {
			if i == maxListDisplay {
				fmt.Fprintf(&b, "\n  ……另有 %d 个未逐条列出", len(e.Report.HashMismatch)-i)
				break
			}
			fmt.Fprintf(&b, "\n  - %s（manifest 期望 %s，实得 %s）", mm.StorageKey, mm.Want, mm.Got)
		}
	}
	b.WriteString("\n请修复第二副本后重试（缺失/损坏的文件可通过重新快照补齐，也可先运行 snapshots verify 单独对账）。")
	return b.String()
}

// Verify 对第二副本做第一阶段完整性校验（只读，不写任何目录）：
// 逐 storage_key 对账 dest_dir/objects/ 文件存在 + SHA-256 与 manifest 一致。
// manifest 缺失/损坏/版本不认/含非法 storage_key 时返回结构性错误。
//
// 该函数也被恢复流程第一步调用（Run），是「校验不过就不碰目标目录」的闸门。
func Verify(destDir string) (*VerificationReport, error) {
	m, err := loadManifestForRestore(destDir)
	if err != nil {
		return nil, err
	}
	rep := &VerificationReport{
		ObjectCount:  m.ObjectCount,
		VersionCount: m.VersionCount,
		TotalBytes:   m.TotalBytes,
	}
	seen := make(map[string]bool)
	for _, obj := range m.Objects {
		for _, v := range obj.Versions {
			if seen[v.StorageKey] {
				continue
			}
			seen[v.StorageKey] = true
			if err := safeStorageKey(v.StorageKey); err != nil {
				return nil, err
			}
			rep.CheckedFiles++
			got, err := fileSHA256(filepath.Join(destDir, filepath.FromSlash(v.StorageKey)))
			if errors.Is(err, os.ErrNotExist) {
				rep.Missing = append(rep.Missing, v.StorageKey)
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("restore: 读取副本文件 %s 失败: %w", v.StorageKey, err)
			}
			if got != v.ContentHash {
				rep.HashMismatch = append(rep.HashMismatch, Mismatch{
					StorageKey: v.StorageKey,
					Want:       v.ContentHash,
					Got:        got,
				})
			}
		}
	}
	sort.Strings(rep.Missing)
	sort.Slice(rep.HashMismatch, func(i, j int) bool {
		return rep.HashMismatch[i].StorageKey < rep.HashMismatch[j].StorageKey
	})
	return rep, nil
}

// loadManifestForRestore 读取并基本校验 manifest：缺失/损坏/版本不认都显式
// 报错（manifest 是唯一真相源，任何一样都意味着副本状态未知，不能动手恢复）。
func loadManifestForRestore(destDir string) (*snapshot.Manifest, error) {
	m, err := snapshot.LoadManifest(destDir)
	if err != nil {
		return nil, err // 损坏 JSON 的错误消息已由 snapshot 包给出
	}
	if m == nil {
		return nil, fmt.Errorf("restore: %s 缺少 manifest.json——该目录不是一份完整的第二副本，请确认目录后重试", destDir)
	}
	if m.SchemaVersion != manifestVersionV1 {
		return nil, fmt.Errorf("restore: manifest_version=%d 不受支持（本工具只认 %d），请升级服务端后再恢复",
			m.SchemaVersion, manifestVersionV1)
	}
	return m, nil
}

// fileSHA256 流式计算文件 SHA-256；文件不存在返回 os.ErrNotExist 包装错误。
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// safeStorageKey 校验来自 manifest 的 storage_key 可以安全地拼进本地路径：
// 必须是 objects/<段>/<段>，段内无分隔符、无穿越、无 NUL。与 snapshot 包的
// 同名函数同口径（那边未导出，这里按恢复需要的最小集重写）。manifest 由
// 服务端自己写出，正常全部合法；校验是防 manifest 被外部改动后的路径逃逸。
func safeStorageKey(key string) error {
	normalized := strings.ReplaceAll(key, `\`, "/")
	parts := strings.Split(normalized, "/")
	if len(parts) != 3 || parts[0] != dirObjects {
		return fmt.Errorf("restore: manifest 含非法 storage_key %q（不是 objects/<id>/<ver> 形式）", key)
	}
	for _, seg := range parts[1:] {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("restore: manifest 含非法 storage_key %q（路径段非法）", key)
		}
		if strings.ContainsAny(seg, `:`+"\x00") {
			return fmt.Errorf("restore: manifest 含非法 storage_key %q（含非法字符）", key)
		}
	}
	return nil
}

// locateDBSnapshot 定位应恢复的元数据库快照。
//
// 口径（P1-3.1 移交约定）：优先取「最近一次成功 run 记录引用的 db_file」，
// 而不是简单取 db/ 目录里最新的文件——失败/崩溃轮可能留下时间戳更晚的
// 残留，成功记录才是与 manifest 同一时点的真相。runs 记录全部缺失时
// （runs/ 被手动清理的极端情形）兜底取 db/ 里合法命名的最新文件。
// 返回 (文件名, 是否来自成功记录, 错误)。
func locateDBSnapshot(destDir string) (string, bool, error) {
	dbFile, ok, err := latestSuccessRunDBFile(destDir)
	if err != nil {
		return "", false, err
	}
	if ok {
		if !safeDBFileName(dbFile) {
			return "", false, fmt.Errorf("restore: 成功快照记录里的 db_file %q 不合法，副本可能被外部改动", dbFile)
		}
		path := filepath.Join(destDir, dirDB, dbFile)
		if _, err := os.Stat(path); err != nil {
			return "", false, fmt.Errorf("restore: 最近一次成功快照记录引用的 DB 快照 %s 不在副本中（副本可能被外部改动，请先重新快照）: %w", dbFile, err)
		}
		return dbFile, true, nil
	}

	// 兜底：runs 记录全缺，按文件名（=时间戳，可排序）取最新一份合法 DB。
	entries, err := os.ReadDir(filepath.Join(destDir, dirDB))
	if err != nil {
		return "", false, fmt.Errorf("restore: 找不到可恢复的元数据库快照（没有成功快照记录，读取 db/ 目录也失败）: %w", err)
	}
	newest := ""
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !isRecognizedDBName(name) {
			continue
		}
		if name > newest {
			newest = name
		}
	}
	if newest == "" {
		return "", false, fmt.Errorf("restore: 找不到可恢复的元数据库快照（没有成功快照记录，db/ 目录也没有 archivesync-*.db）")
	}
	return newest, false, nil
}

// latestSuccessRunDBFile 扫 runs/ 找最近一次成功快照记录引用的 DB 文件名。
//
// 与 snapshot 包 readRunRecords 同口径：按文件名升序（=时间升序）扫描，
// 损坏记录跳过（崩溃可能留半个 JSON），取最后一个 status=success 且带
// db_file 的记录。没有则返回 ok=false（不报错，交给兜底路径）。
func latestSuccessRunDBFile(destDir string) (string, bool, error) {
	entries, err := os.ReadDir(filepath.Join(destDir, dirRuns))
	if os.IsNotExist(err) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("restore: 读取 runs 目录失败: %w", err)
	}
	bestName := ""
	bestDB := ""
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(destDir, dirRuns, e.Name()))
		if err != nil {
			continue // 读一半被清理等竞态：按缺失处理
		}
		var rec snapshot.RunRecord
		if err := json.Unmarshal(body, &rec); err != nil {
			continue // 损坏记录跳过
		}
		if rec.Status != statusSuccess || rec.DBFile == "" {
			continue
		}
		name := strings.TrimSuffix(e.Name(), ".json")
		if name >= bestName {
			bestName = name
			bestDB = rec.DBFile
		}
	}
	if bestName == "" {
		return "", false, nil
	}
	return bestDB, true, nil
}

// safeDBFileName 校验来自 run 记录的 db_file 是纯文件名（不含路径分隔符与
// 穿越），防止记录被改动后拼出逃逸路径。
func safeDBFileName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, `/\`+"\x00")
}

// isRecognizedDBName 判断文件名是否是本工具产出的 DB 快照命名
// （archivesync-<ts>.db）；陌生文件不参与兜底选择。
func isRecognizedDBName(name string) bool {
	return strings.HasPrefix(name, dbFilePrefix) && strings.HasSuffix(name, dbFileSuffix)
}

// quickCheckDBFile 对 DB 文件跑 PRAGMA quick_check（与快照引擎同一道门禁，
// 设计 D6）。只读连接用完即关，不留 -wal/-shm 残留。
func quickCheckDBFile(path string) error {
	d, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro")
	if err != nil {
		return fmt.Errorf("restore: 打开元数据库快照失败: %w", err)
	}
	defer d.Close()
	var res string
	if err := d.QueryRow("PRAGMA quick_check").Scan(&res); err != nil {
		return fmt.Errorf("restore: PRAGMA quick_check 失败: %w", err)
	}
	if res != "ok" {
		return fmt.Errorf("restore: 元数据库快照未通过完整性检查（quick_check: %s），请重新快照后再恢复", res)
	}
	return nil
}
