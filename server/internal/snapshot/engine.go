package snapshot

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"archivesync/server/internal/metadata"
	"archivesync/server/internal/storage"
)

// ErrInProgress 表示已有快照在执行中（进程内互斥；P1-3.2 的手动触发端点
// 据此映射 409 snapshot_in_progress）。
var ErrInProgress = errors.New("snapshot: 已有快照在执行中")

// 设计 §4.1 的默认保留值（enabled 段可配）。
const (
	DefaultKeepRuns = 30
	DefaultKeepDB   = 3
)

// Options 是快照引擎的构造参数。
type Options struct {
	// UserID 是快照覆盖的用户（单用户产品固定 metadata.DefaultUserID）；
	// 留空取默认值。
	UserID string
	// ServerVersion 写进 manifest，用于恢复侧辨认快照出自哪个服务端版本。
	ServerVersion string
	// DestDir 是第二副本根目录（设计 §3.1 布局落在这里）。必填。
	DestDir string
	// KeepRuns / KeepDB 是 runs 记录与 DB 快照的保留份数；<= 0 取默认值。
	KeepRuns int
	KeepDB   int
}

// Engine 执行快照（设计 §3.3 runSnapshot）。
//
// 并发与安全边界：
//   - 快照与快照：进程内互斥（mu.TryLock），不并发；
//   - 快照与上传/裁剪：无锁冲突——本引擎对主存储只调 source.Open（只读），
//     对主库只做 VACUUM INTO（WAL 模式下读快照不阻塞写）与只读查询；
//     写路径全部落在 dest_dir 自己的目录里。
//   - 红线（设计 §0.7）：绝不删除/改写主存储的任何文件。
type Engine struct {
	// mainDB 是主元数据库：VACUUM INTO 的源，只读查询不直接走它
	// （目标清单读自 DB 快照副本，保证与交付的 DB 同一时点，见 D6）。
	mainDB *sql.DB
	// source 是主存储对象内容的只读入口。
	source storage.Store
	userID string

	serverVersion string
	destDir       string
	keepRuns      int
	keepDB        int

	// mu 保证快照不并发。TryLock 而不是 Lock：重复触发（调度 + 手动）
	// 应当立刻得到明确错误，而不是排队悄悄执行两遍。
	mu sync.Mutex

	// running 与 mu 配套的对外可观察标记：Run 持锁期间为 true。
	// P1-3.2 的状态端点（GET /api/v1/server/snapshots 的 in_progress）与
	// 手动触发的 409 预检查都读它；只做提示，不做互斥（互斥以 TryLock 为准）。
	running atomic.Bool

	// clock 可注入时钟（测试用）；生产为 time.Now。
	clock func() time.Time

	// 测试钩子（生产恒为 nil，同包测试注入）：
	// hookAfterDBSnapshot 在 DB 快照定格后调用，用于确定性地模拟
	// 「快照期间并发上传」窗口；hookCopyFile 在复制单个文件前调用，
	// 返回错误即模拟该文件复制中途失败（崩溃注入）。
	hookAfterDBSnapshot func()
	hookCopyFile        func(storageKey string) error
}

// NewEngine 构造快照引擎并准备 dest_dir 目录布局。
//
// 注意：目录只在启用快照时（main.go 显式构造引擎）才创建——enabled=false
// 的进程不经过这里，磁盘上零痕迹。
func NewEngine(mainDB *sql.DB, source storage.Store, opts Options) (*Engine, error) {
	if mainDB == nil {
		return nil, fmt.Errorf("snapshot: 主元数据库不能为空")
	}
	if source == nil {
		return nil, fmt.Errorf("snapshot: 主存储入口不能为空")
	}
	if strings.TrimSpace(opts.DestDir) == "" {
		return nil, fmt.Errorf("snapshot: 第二副本目标目录（dest_dir）不能为空")
	}
	destDir, err := filepath.Abs(opts.DestDir)
	if err != nil {
		return nil, fmt.Errorf("snapshot: 解析目标目录 %q 失败: %w", opts.DestDir, err)
	}
	for _, sub := range []string{dirDB, dirObjects, dirRuns, dirTmp} {
		if err := os.MkdirAll(filepath.Join(destDir, sub), 0o755); err != nil {
			return nil, fmt.Errorf("snapshot: 创建第二副本目录 %s 失败: %w", sub, err)
		}
	}
	keepRuns := opts.KeepRuns
	if keepRuns <= 0 {
		keepRuns = DefaultKeepRuns
	}
	keepDB := opts.KeepDB
	if keepDB <= 0 {
		keepDB = DefaultKeepDB
	}
	userID := opts.UserID
	if userID == "" {
		userID = metadata.DefaultUserID
	}
	return &Engine{
		mainDB:        mainDB,
		source:        source,
		userID:        userID,
		serverVersion: opts.ServerVersion,
		destDir:       destDir,
		keepRuns:      keepRuns,
		keepDB:        keepDB,
		clock:         time.Now,
	}, nil
}

// DestDir 返回第二副本根目录（调度侧读上次成功时间用）。
func (e *Engine) DestDir() string { return e.destDir }

// InProgress 报告查询时刻是否有快照正在执行（Run 持互斥锁的整个窗口，
// 调度轮与手动轮同源）。这是尽力而为的状态提示，不是互斥原语：从受理
// （P1-3.2 的 202）到后台真正开跑之间有极短空窗读不到 true。
func (e *Engine) InProgress() bool { return e.running.Load() }

// Run 执行一轮快照，返回运行记录。失败时记录状态为 failed 并返回错误；
// 增量语义保证下一轮自动补齐（设计 §3.3 第 4 步）。
//
// 流程（设计 §3.3）：
//  1. 清理上一轮崩溃残留（tmp 半成品、未登记的 DB 孤儿）；
//  2. VACUUM INTO 到 tmp → PRAGMA quick_check → 原子移动到 db/；
//  3. 联查目标清单——读自 DB 快照副本，与交付的 DB 同一时点（D6：
//     对象文件复制期间的新上传不进本轮，下轮增量补齐）；
//  4. 与现有 manifest 对比得增量集合，逐文件复制（.part → SHA-256 对账 →
//     rename 原子落位）；单文件失败记 failed，本轮继续其余文件；
//  5. 全部成功 → 原子写 manifest.json → 写 runs/<ts>.json → 按保留策略清理；
//     任一步失败 → 回收本轮 DB 快照与 tmp 残留，运行记录标 failed。
func (e *Engine) Run(ctx context.Context, trigger string) (*RunRecord, error) {
	if trigger == "" {
		trigger = "schedule"
	}
	if !e.mu.TryLock() {
		return nil, ErrInProgress
	}
	defer e.mu.Unlock()
	e.running.Store(true)
	defer e.running.Store(false)

	started := e.clock()
	rec := &RunRecord{Status: statusFailed, Trigger: trigger, StartedAt: rfc3339(started)}
	ts := nextTimestamp(e.destDir, started)

	// 1. 上一轮崩溃残留清理：tmp 半成品必清；db 孤儿（晚于最近成功记录、
	// 没有对应成功 run 记录的 DB）回收，保证恢复侧「成功记录 ↔ DB」不错位。
	e.sweepTmp()
	e.sweepOrphanDBs()

	// 2. DB 一致性快照。
	dbName, err := e.snapshotDatabase(ctx, ts)
	if err != nil {
		return e.finish(rec, ts, started, err)
	}
	rec.DBFile = dbName
	if e.hookAfterDBSnapshot != nil {
		e.hookAfterDBSnapshot()
	}

	// 3. 目标清单：读自 DB 快照副本（与交付 DB 同一时点）。
	target, coveredSeq, err := e.loadTargetList(ctx, filepath.Join(e.destDir, dirDB, dbName))
	if err != nil {
		e.removeRunDB(dbName)
		return e.finish(rec, ts, started, err)
	}

	// 4. 增量判定 + 逐文件复制。
	prev, err := LoadManifest(e.destDir)
	if err != nil {
		e.removeRunDB(dbName)
		return e.finish(rec, ts, started, err)
	}
	plan := planIncrement(target, prev)

	var failed []FailedFile
	copied := 0
	for _, item := range plan {
		if err := ctx.Err(); err != nil {
			failed = append(failed, FailedFile{StorageKey: item.StorageKey, Error: "上下文已取消: " + err.Error()})
			continue
		}
		if e.hookCopyFile != nil {
			if hookErr := e.hookCopyFile(item.StorageKey); hookErr != nil {
				failed = append(failed, FailedFile{StorageKey: item.StorageKey, Error: hookErr.Error()})
				continue
			}
		}
		if err := e.copyOne(ctx, item); err != nil {
			failed = append(failed, FailedFile{StorageKey: item.StorageKey, Error: err.Error()})
			continue
		}
		copied++
	}
	rec.CopiedFiles = copied
	rec.VerifiedFiles = copied
	rec.FailedFiles = failed
	rec.CoveredUntilSeq = coveredSeq
	rec.ObjectCount = countObjects(target)
	rec.VersionCount = len(target)
	rec.TotalBytes = sumBytes(target)

	if len(failed) > 0 {
		// 本轮失败：DB 快照与 tmp 残留都不留（manifest 不写，真相源保持
		// 上一个完整全集），下一轮从增量判定重新补齐。DB 已回收，记录里
		// 不再引用它，防止恢复侧（P1-3.3）误取失败轮的 DB。
		e.removeRunDB(dbName)
		e.sweepTmp()
		rec.DBFile = ""
		return e.finish(rec, ts, started,
			fmt.Errorf("snapshot: %d/%d 个文件复制失败（下一轮自动补齐），首个: %s: %s",
				len(failed), len(plan), failed[0].StorageKey, failed[0].Error))
	}

	// 5. 全部成功：manifest（唯一真相源）→ 运行记录 → 保留清理。
	m := buildManifest(target, coveredSeq, e.serverVersion, e.clock())
	if err := WriteManifest(e.destDir, m); err != nil {
		e.removeRunDB(dbName)
		e.sweepTmp()
		rec.DBFile = ""
		return e.finish(rec, ts, started, err)
	}
	rec.Status = statusSuccess
	return e.finish(rec, ts, started, nil)
}

// finish 补全运行记录的收尾字段、落盘并做保留清理。
// runErr 非 nil 表示本轮失败：记录原样落盘（状态 failed），错误透传给调用方。
func (e *Engine) finish(rec *RunRecord, ts string, started time.Time, runErr error) (*RunRecord, error) {
	end := e.clock()
	rec.FinishedAt = rfc3339(end)
	rec.DurationMS = end.Sub(started).Milliseconds()

	recErr := writeRunRecord(e.destDir, ts, rec)
	e.pruneRetention()
	if runErr != nil {
		return rec, runErr
	}
	if recErr != nil {
		// 快照本体已成功；记录没写成时下一轮会整体重算（0 复制 + 重写
		// manifest），方向安全，但要把异常暴露出来。
		return rec, fmt.Errorf("snapshot: 快照完成但运行记录写入失败: %w", recErr)
	}
	return rec, nil
}

// snapshotDatabase 执行 VACUUM INTO → quick_check → 移动到 db/（设计 §3.3 第 1 步）。
// 返回 db 文件名（不含目录）。
func (e *Engine) snapshotDatabase(ctx context.Context, ts string) (string, error) {
	name := dbFilePrefix + ts + dbFileSuffix
	tmpPath := filepath.Join(e.destDir, dirTmp, name)
	// VACUUM INTO 要求目标文件不存在（ts 保证唯一），产出单文件一致性 DB；
	// 源库处于 WAL 模式，读取不阻塞业务写入。
	if _, err := e.mainDB.ExecContext(ctx, "VACUUM INTO ?", tmpPath); err != nil {
		os.Remove(tmpPath)
		return "", fmt.Errorf("snapshot: VACUUM INTO 失败: %w", err)
	}
	if err := quickCheckFile(tmpPath); err != nil {
		os.Remove(tmpPath)
		return "", err
	}
	dst := filepath.Join(e.destDir, dirDB, name)
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		os.Remove(tmpPath)
		return "", fmt.Errorf("snapshot: 创建 db 目录失败: %w", err)
	}
	if err := renameReplace(tmpPath, dst); err != nil {
		os.Remove(tmpPath)
		return "", err
	}
	return name, nil
}

// quickCheckFile 对 DB 文件跑 PRAGMA quick_check（设计 D6）。
// 只读连接用完即关：Windows 上打开的句柄会阻止后续 rename/删除。
func quickCheckFile(path string) error {
	d, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro")
	if err != nil {
		return fmt.Errorf("snapshot: 打开 DB 快照失败: %w", err)
	}
	defer d.Close()
	var res string
	if err := d.QueryRow("PRAGMA quick_check").Scan(&res); err != nil {
		return fmt.Errorf("snapshot: PRAGMA quick_check 失败: %w", err)
	}
	if res != "ok" {
		return fmt.Errorf("snapshot: PRAGMA quick_check 未通过: %s", res)
	}
	return nil
}

// loadTargetList 从 DB 快照副本联查目标清单。
func (e *Engine) loadTargetList(ctx context.Context, dbPath string) ([]targetVersion, int64, error) {
	d, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath)+"?mode=ro")
	if err != nil {
		return nil, 0, fmt.Errorf("snapshot: 打开 DB 快照失败: %w", err)
	}
	defer d.Close()
	return loadTargetList(ctx, d, e.userID)
}

// copyOne 复制单个版本文件到副本（设计 §3.3 第 4 步）：
// 主存储只读打开 → 写 dest_dir/tmp 的 .part → SHA-256 与 content_hash 对账
// → rename 原子落位。对账失败不留半成品在正式位置。
func (e *Engine) copyOne(ctx context.Context, item targetVersion) error {
	if err := safeStorageKey(item.StorageKey); err != nil {
		return err
	}
	src, err := e.source.Open(ctx, item.StorageKey)
	if err != nil {
		return fmt.Errorf("打开主存储文件失败: %w", err)
	}
	defer src.Close()

	tmpDir := filepath.Join(e.destDir, dirTmp)
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return fmt.Errorf("创建临时目录失败: %w", err)
	}
	tmp, err := os.CreateTemp(tmpDir, "part-*"+partSuffix)
	if err != nil {
		return fmt.Errorf("创建临时文件失败: %w", err)
	}
	tmpPath := tmp.Name()
	fail := func(err error) error {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}

	hasher := sha256.New()
	written, err := io.Copy(io.MultiWriter(tmp, hasher), src)
	if err != nil {
		return fail(fmt.Errorf("复制内容失败: %w", err))
	}
	if written != item.Size {
		return fail(fmt.Errorf("复制字节数 %d 与元数据 %d 不符", written, item.Size))
	}
	if err := tmp.Sync(); err != nil {
		return fail(fmt.Errorf("刷盘失败: %w", err))
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("关闭临时文件失败: %w", err)
	}
	if got := hex.EncodeToString(hasher.Sum(nil)); got != item.ContentHash {
		os.Remove(tmpPath)
		return fmt.Errorf("SHA-256 对账失败: 期望 %s 实得 %s", item.ContentHash, got)
	}

	dst := filepath.Join(e.destDir, filepath.FromSlash(item.StorageKey))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		os.Remove(tmpPath)
		return fmt.Errorf("创建对象目录失败: %w", err)
	}
	if err := renameReplace(tmpPath, dst); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}

// sweepTmp 清空 dest_dir/tmp：本轮开始时里面只可能残留上一轮崩溃的半成品
// （.part、DB/manifest/runs 中转文件）。快照互斥且 tmp 只归本包使用，全清安全。
func (e *Engine) sweepTmp() {
	tmpDir := filepath.Join(e.destDir, dirTmp)
	entries, err := os.ReadDir(tmpDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		_ = os.RemoveAll(filepath.Join(tmpDir, entry.Name()))
	}
}

// sweepOrphanDBs 回收 db/ 下「晚于最近一次成功 run 记录」的孤儿 DB
// （崩溃或失败轮遗留）。规则详见 planDBCleanup。
func (e *Engine) sweepOrphanDBs() {
	newestSuccess, err := newestSuccessRecordName(e.destDir)
	if err != nil {
		return // 读不了记录时不动 db/：宁可多留，不误删
	}
	names := e.dbFileNames()
	for _, name := range planDBCleanup(names, newestSuccess, e.keepDB) {
		_ = os.Remove(filepath.Join(e.destDir, dirDB, name))
	}
}

// pruneRetention 按保留策略清理旧 runs 与旧 DB（设计 §4.4）。尽力而为：
// 清理失败不影响本轮结果，下轮再试。
func (e *Engine) pruneRetention() {
	runNames := e.runRecordNames()
	for _, name := range planRunCleanup(runNames, e.keepRuns) {
		_ = os.Remove(filepath.Join(e.destDir, dirRuns, name+".json"))
	}
	newestSuccess, err := newestSuccessRecordName(e.destDir)
	if err != nil {
		return
	}
	for _, name := range planDBCleanup(e.dbFileNames(), newestSuccess, e.keepDB) {
		_ = os.Remove(filepath.Join(e.destDir, dirDB, name))
	}
}

func (e *Engine) runRecordNames() []string {
	entries, err := os.ReadDir(filepath.Join(e.destDir, dirRuns))
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		names = append(names, strings.TrimSuffix(entry.Name(), ".json"))
	}
	return names
}

func (e *Engine) dbFileNames() []string {
	entries, err := os.ReadDir(filepath.Join(e.destDir, dirDB))
	if err != nil {
		return nil
	}
	var names []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		names = append(names, entry.Name())
	}
	return names
}

// removeRunDB 尽力删除本轮 DB 快照（失败路径回收，防止「DB 有版本行、
// 对应文件没复制」的错位组合被恢复侧拿到）。
func (e *Engine) removeRunDB(name string) {
	if name == "" {
		return
	}
	_ = os.Remove(filepath.Join(e.destDir, dirDB, name))
}

// nextTimestamp 生成本轮快照时间戳（UTC，秒级；同秒冲突时追加纳秒后缀）。
// 文件名可排序 = 按时间可排序，runs/db 的保留清理按名字比较即为按时间比较。
func nextTimestamp(destDir string, at time.Time) string {
	base := at.UTC().Format("20060102T150405")
	_, runExists := os.Stat(filepath.Join(destDir, dirRuns, base+".json"))
	_, dbExists := os.Stat(filepath.Join(destDir, dirDB, dbFilePrefix+base+dbFileSuffix))
	if os.IsNotExist(runExists) && os.IsNotExist(dbExists) {
		return base
	}
	// 快照互斥，同秒第二轮只可能来自连续两次手动触发；纳秒后缀保证唯一。
	return fmt.Sprintf("%s-%09d", base, at.Nanosecond())
}

func rfc3339(at time.Time) string { return at.UTC().Format(time.RFC3339) }

func countObjects(target []targetVersion) int {
	seen := make(map[string]bool, len(target))
	for _, t := range target {
		seen[t.ObjectID] = true
	}
	return len(seen)
}

func sumBytes(target []targetVersion) int64 {
	var total int64
	for _, t := range target {
		total += t.Size
	}
	return total
}
