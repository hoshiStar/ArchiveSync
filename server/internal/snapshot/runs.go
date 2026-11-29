package snapshot

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// RunRecord 是一次快照执行的运行记录（runs/<ts>.json，设计 §3.1/§4.3）。
//
// 结构不属于冻结 schema（冻结的只有 manifest），字段按「起止/耗时/复制数/
// 校验结果/失败清单」编排。DBFile 记录本轮 DB 快照的文件名：恢复工具
// （P1-3.3）应取「最近一次成功 run 记录引用的 DB」，而不是简单取 db/ 里
// 最新的文件——失败/崩溃轮的 DB 已被清理，但以记录为准更稳。
type RunRecord struct {
	// Status 取值 success / failed。
	Status        string       `json:"status"`
	Trigger       string       `json:"trigger"`
	StartedAt     string       `json:"started_at"`
	FinishedAt    string       `json:"finished_at"`
	DurationMS    int64        `json:"duration_ms"`
	ObjectCount   int          `json:"object_count"`
	VersionCount  int          `json:"version_count"`
	TotalBytes    int64        `json:"total_bytes"`
	CopiedFiles   int          `json:"copied_files"`
	VerifiedFiles int          `json:"verified_files"`
	FailedFiles   []FailedFile `json:"failed_files,omitempty"`
	// DBFile 是本轮 VACUUM INTO 产出的 DB 文件名（不含 db/ 目录前缀）；
	// 失败轮在清理后为空。
	DBFile string `json:"db_file,omitempty"`
	// CoveredUntilSeq 是本轮 DB 快照时点的 changelog 最大序号。
	CoveredUntilSeq int64  `json:"covered_until_seq"`
	Error           string `json:"error,omitempty"`
}

// FailedFile 是复制对账失败的单个文件记录。
type FailedFile struct {
	StorageKey string `json:"storage_key"`
	Error      string `json:"error"`
}

// RunEntry 是一条已落盘的运行记录及其文件名（不含扩展名）。Name 是 runs/<ts>.json
// 的时间戳，可按字符串比较即按时间比较。
type RunEntry struct {
	Name string
	RunRecord
}

// writeRunRecord 原子写 runs/<ts>.json（tmp + rename，与 manifest 同一套语义）。
func writeRunRecord(destDir, ts string, rec *RunRecord) error {
	runsDir := filepath.Join(destDir, dirRuns)
	if err := os.MkdirAll(runsDir, 0o755); err != nil {
		return fmt.Errorf("snapshot: 创建 runs 目录失败: %w", err)
	}
	body, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("snapshot: 序列化运行记录失败: %w", err)
	}
	body = append(body, '\n')

	tmpDir := filepath.Join(destDir, dirTmp)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return fmt.Errorf("snapshot: 创建临时目录失败: %w", err)
	}
	tmp, err := os.CreateTemp(tmpDir, "run-*"+partSuffix)
	if err != nil {
		return fmt.Errorf("snapshot: 创建运行记录临时文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(body); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return fmt.Errorf("snapshot: 写运行记录临时文件失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("snapshot: 关闭运行记录临时文件失败: %w", err)
	}
	if err := renameReplace(tmpPath, filepath.Join(runsDir, ts+".json")); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("snapshot: 运行记录落位失败: %w", err)
	}
	return nil
}

// ReadRunRecords 读全部运行记录，按文件名（时间戳）升序返回。
// 损坏的记录文件跳过：崩溃可能留下半个 JSON，清理与补跑判定不能被它卡死。
// 导出给 P1-3.2 使用：状态端点取「最近一次记录」（取末位），CLI `snapshots`
// 子命令列最近历史。
func ReadRunRecords(destDir string) ([]RunEntry, error) {
	runsDir := filepath.Join(destDir, dirRuns)
	entries, err := os.ReadDir(runsDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("snapshot: 读取 runs 目录失败: %w", err)
	}
	var out []RunEntry
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		body, err := os.ReadFile(filepath.Join(runsDir, e.Name()))
		if err != nil {
			continue // 读一半被清理等竞态：按缺失处理
		}
		var rec RunRecord
		if err := json.Unmarshal(body, &rec); err != nil {
			continue // 损坏记录跳过
		}
		out = append(out, RunEntry{Name: strings.TrimSuffix(e.Name(), ".json"), RunRecord: rec})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// LastSuccessAt 返回最近一次成功快照的时刻：优先读 runs 记录，没有成功
// 记录时用 manifest.last_snapshot_at 兜底（调度「启动补跑」判定用）。
// 从未成功过返回 ok=false。
func LastSuccessAt(destDir string) (time.Time, bool, error) {
	entries, err := ReadRunRecords(destDir)
	if err != nil {
		return time.Time{}, false, err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Status != statusSuccess {
			continue
		}
		at, err := time.Parse(time.RFC3339, entries[i].StartedAt)
		if err != nil {
			// 记录损坏（时钟被改过等）：当作没有这次成功，继续往前找。
			continue
		}
		return at, true, nil
	}

	// runs 兜底：manifest 的 last_snapshot_at（首跑成功但记录被清理的极端情形）。
	m, err := LoadManifest(destDir)
	if err != nil || m == nil {
		return time.Time{}, false, err
	}
	at, err := time.Parse(time.RFC3339, m.LastSnapshotAt)
	if err != nil {
		return time.Time{}, false, nil
	}
	return at, true, nil
}

// planRunCleanup 返回应删除的 runs 记录名：按名字（时间戳）降序保留最新
// keep 份。keep <= 0 时不删任何东西（保守：清理参数异常宁可多留历史）。
func planRunCleanup(names []string, keep int) []string {
	if keep <= 0 || len(names) <= keep {
		return nil
	}
	sorted := append([]string(nil), names...)
	sort.Strings(sorted)
	return sorted[:len(sorted)-keep]
}

// planDBCleanup 返回应删除的 db 快照文件名。names 是 db/ 下的完整文件名
// （archivesync-<ts>.db）；newestSuccessTS 是最近一次成功 run 记录的时间戳，
// 空串表示从未成功过。
//
// 规则（崩溃安全的关键，engine 注释详述）：
//   - 晚于最近成功记录的 DB = 崩溃/失败轮的孤儿 → 删（防止恢复工具拿到
//     「DB 有版本行、文件没复制」的错位组合）；
//   - 其余按名字降序保留最新 keepDB 份，多余删；
//   - 陌生文件名不动（只清理本工具自己的产物）。
func planDBCleanup(names []string, newestSuccessTS string, keepDB int) []string {
	recognized := make([]string, 0, len(names))
	var orphans []string
	for _, name := range names {
		ts, ok := dbTimestamp(name)
		if !ok {
			continue // 陌生文件不动
		}
		if newestSuccessTS == "" || ts > newestSuccessTS {
			orphans = append(orphans, name)
			continue
		}
		recognized = append(recognized, name)
	}
	sorted := append([]string(nil), recognized...)
	sort.Strings(sorted)
	var stale []string
	if keepDB > 0 && len(sorted) > keepDB {
		stale = sorted[:len(sorted)-keepDB]
	}
	return append(orphans, stale...)
}

// dbTimestamp 从 db 快照文件名提取时间戳；不匹配本包命名规则的返回 false。
func dbTimestamp(name string) (string, bool) {
	if !strings.HasPrefix(name, dbFilePrefix) || !strings.HasSuffix(name, dbFileSuffix) {
		return "", false
	}
	return strings.TrimSuffix(strings.TrimPrefix(name, dbFilePrefix), dbFileSuffix), true
}

// newestSuccessRecordName 返回最近一次成功 run 记录的名字（时间戳）。
func newestSuccessRecordName(destDir string) (string, error) {
	entries, err := ReadRunRecords(destDir)
	if err != nil {
		return "", err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i].Status == statusSuccess {
			return entries[i].Name, nil
		}
	}
	return "", nil
}
