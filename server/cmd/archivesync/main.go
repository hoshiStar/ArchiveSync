// Command archivesync 是 ArchiveSync 私有服务端的入口。
//
// 启动顺序：加载配置 → 打开元数据库并跑迁移 → 起 HTTP 服务 → 等信号优雅关闭。
// 任何一步失败都以非零退出码结束，便于 Windows 服务包装器（SCM / 计划任务）
// 与安装脚本判断启动是否成功。
//
// 同一个二进制有两种运行方式，由父进程自动判别（见 service_windows.go）：
//   - 前台/计划任务：有控制台，Ctrl+C 或 SIGTERM 触发优雅关闭
//   - Windows 服务：被 SCM 拉起时走服务协议，服务的「停止」触发优雅关闭
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"archivesync/server/internal/api"
	"archivesync/server/internal/auth"
	"archivesync/server/internal/device"
	"archivesync/server/internal/metadata"
	"archivesync/server/internal/snapshot"
	"archivesync/server/internal/storage"
)

// version 是服务端语义版本，写进 /healthz。
// 用 -ldflags "-X main.version=..." 可在构建时覆盖。
var version = "0.1.0"

// serviceName 必须与安装脚本注册的服务名一致。
//
// sc.exe 把 binPath 起的进程和它注册的名字对上时靠的是 StartServiceCtrlDispatcher
// 传进去的表项名；名字不一致会让 SCM 认为服务没有响应，报 1053。
const serviceName = "ArchiveSync"

const (
	// 默认监听地址只绑回环：设计文档第 3 节第 77 行冻结「Caddy 反代终结 HTTPS 后
	// 转发 Go 服务」，Go 服务不直接对局域网暴露明文 HTTP。
	defaultListenAddr = "127.0.0.1:8080"
	// 默认数据目录，相对工作目录解析。
	defaultDataDir = "data"
	// 默认配置文件名，放在工作目录下。
	defaultConfigFile = "archivesync.json"

	envListenAddr = "ARCHIVESYNC_LISTEN_ADDR"
	envDataDir    = "ARCHIVESYNC_DATA_DIR"
	envConfigFile = "ARCHIVESYNC_CONFIG"
	envLogFile    = "ARCHIVESYNC_LOG_FILE"
	envRetention  = "ARCHIVESYNC_RETENTION_DAYS"
	envTokenTTL   = "ARCHIVESYNC_TOKEN_TTL"

	// defaultRetentionDays 是回收站保留天数（设计文档第 60/62 行冻结 30 天）。
	defaultRetentionDays = 30

	// commandRetentionDays 是终态指令行（done/failed/canceled/expired）的保留
	// 天数（P2-A2，P1-2.1 既定口径：90 天后物理删除）。非终态行不归它管。
	commandRetentionDays = 90

	// defaultTokenTTL 是会话令牌有效期，直接取认证包的默认值（30 天），
	// 避免同一个数字在 cmd 与 internal/auth 两处各写一遍、改一处忘另一处。
	defaultTokenTTL = auth.DefaultTokenTTL

	// maxTokenTTL 是令牌有效期的上限（100 年）。
	//
	// 这不是产品约束，是防溢出：纯秒数写法要乘 time.Second，
	// 一个手滑多打几个零的整数会让乘法溢出成一个负数或莫名其妙的短时长，
	// 而那时 d <= 0 的检查可能已经拦不住了。超过 100 年的值只能是笔误。
	maxTokenTTL = 100 * 365 * 24 * time.Hour

	// 优雅关闭的最长等待时间。超过就强制退出，避免 Windows 服务停止卡住。
	// 必须小于 SCM 默认的 30 秒停止超时，否则服务管理器会先报「停止失败」。
	shutdownTimeout = 10 * time.Second

	// 第二副本快照的默认值（设计 §4.1：每日一次，runs 留 30 份、DB 留 3 份）。
	// 三个数改动等于改产品默认行为，需同步设计文档 §4.1。
	defaultSnapshotIntervalHours = 24
	defaultSnapshotKeepRuns      = snapshot.DefaultKeepRuns
	defaultSnapshotKeepDB        = snapshot.DefaultKeepDB
)

// snapshotConfig 是配置文件 snapshot 段（设计 §4.1）。
//
// 默认整体关闭（enabled=false）：不构造引擎、不起后台任务、不创建任何
// 目录文件——对既有部署零行为变化。
type snapshotConfig struct {
	// Enabled 总开关。默认 false。
	Enabled bool `json:"enabled"`
	// DestDir 是第二副本根目录。enabled=true 时必填，缺失拒绝启动。
	DestDir string `json:"dest_dir"`
	// IntervalHours 是快照间隔（小时）。<=0 取默认 24。
	IntervalHours int `json:"interval_hours"`
	// KeepRuns 是 runs 记录保留份数。<=0 取默认 30。
	KeepRuns int `json:"keep_runs"`
	// KeepDB 是 DB 快照保留份数。<=0 取默认 3。
	KeepDB int `json:"keep_db"`
}

// config 是服务端的运行配置。
//
// 来源优先级：命令行参数 > 环境变量 > 配置文件 > 内置默认值。
type config struct {
	// ListenAddr 是 Go 服务自己的监听地址，形如 127.0.0.1:8080。
	ListenAddr string `json:"listen_addr"`
	// DataDir 存放 SQLite 元数据库与后续的对象文件。
	DataDir string `json:"data_dir"`
	// LogFile 是进程日志的落盘路径。空表示只写标准错误。
	//
	// 服务模式下必须给：SCM 不捕获进程的 stdout/stderr，不给文件就一条日志都留不下，
	// 出问题时只能看到「服务启动失败」而没有任何线索。
	LogFile string `json:"log_file"`
	// RetentionDays 是回收站保留天数，超过这个天数的墓碑对象会被物理清理。
	//
	// 默认 30 来自设计文档第 60/62 行的冻结结论。可配置是为了让测试与运维能调整，
	// 但值必须 > 0：0 或负数会让下一次清理把刚删的东西立刻消灭，属于不可逆事故。
	RetentionDays int `json:"retention_days"`
	// TokenTTL 是配对成功后签发的会话令牌有效期。
	//
	// 配置文件里写字符串，支持 `720h` 这种时长写法，也支持纯秒数 `2592000`
	// （两者都按秒换算，便于运维照着默认值的秒数直接改）。
	// 默认 30 天（auth.DefaultTokenTTL）；非法或 <= 0 拒绝启动——令牌有效期
	// 配错会让所有设备在不可预期的时刻集体掉线，或者永不过期，两种都不能静默接受。
	TokenTTL durationSetting `json:"token_ttl"`
	// Snapshot 是第二副本快照段（设计 §4.1）。enabled=false（默认）时
	// 功能整体关闭，其余字段不校验、不生效。
	Snapshot snapshotConfig `json:"snapshot"`
}

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("[archivesync] ")

	// 先尽量早地把日志接到文件上：服务模式下 SCM 会吞掉 stderr，
	// 一旦后面在 svc.Run 里失败，没有文件就完全查不到原因。
	// 这里只做「粗扫参数 + 环境变量」，不参与优先级判定——真正的优先级在 loadConfig。
	if err := connectLogFile(earlyLogFile()); err != nil {
		log.Printf("日志文件打开失败，继续只写 stderr: %v", err)
	}
	defer closeLogFile()

	// 子命令（如 restore-from-snapshot）：一次性动作，不走服务启动路径。
	// Windows 服务由 SCM 拉起，不会带子命令参数；显式传入时这里直接接管，
	// 错误以非零码退出（任务卡验收：校验失败非零退出）。
	if handled, err := dispatchSubcommand(os.Args[1:]); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	// 被 SCM 拉起时走服务协议；否则按普通前台程序跑。
	// isWindowsService 出错（例如某些受限环境查不到父进程）时按前台处理，
	// 不能因为探测失败就让程序起不来。
	if asService, err := isWindowsService(); err == nil && asService {
		if err := runAsService(); err != nil {
			log.Printf("以 Windows 服务方式运行失败: %v", err)
			os.Exit(1)
		}
		return
	}

	// ---- 服务端子命令分发（P1-3.2；注册集中在 runSubcommand，一处清晰代码块）----
	//
	// 规则：第一个参数不以「-」开头即视为子命令名；其余情形（无参数、纯 flag）
	// 按服务端进程启动处理——与既有调用方式（archivesync -config …）完全兼容。
	// 当前子命令：snapshots / snapshots verify；P1-3.3 将在此并集
	// restore-from-snapshot（合并冲突按并集解决，各自新增 case）。
	if len(os.Args) > 1 && !strings.HasPrefix(os.Args[1], "-") {
		if err := runSubcommand(os.Args[1:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "错误:", err)
			os.Exit(1)
		}
		return
	}

	if err := run(); err != nil {
		log.Printf("启动失败: %v", err)
		os.Exit(1)
	}
}

// run 是前台模式：装信号处理，然后交给 serve。
func run() error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 等信号：Ctrl+C 或 SIGTERM。
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	go func() {
		sig, ok := <-sigCh
		if !ok {
			return
		}
		log.Printf("收到信号 %s，开始优雅关闭", sig)
		cancel()
	}()

	return serve(ctx)
}

// serve 承载全部启动与运行逻辑，是前台模式和服务模式的共同内核。
//
// ctx 被取消即表示要关闭（前台模式来自信号，服务模式来自 SCM 的停止请求）。
func serve(ctx context.Context) error {
	// 服务模式下 os.Args 来自 binPath，与手工命令行同一套解析逻辑。
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if err := connectLogFile(cfg.LogFile); err != nil {
		log.Printf("日志文件 %s 打开失败，只写 stderr: %v", cfg.LogFile, err)
	}

	dataDir, err := filepath.Abs(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("解析数据目录 %q 失败: %w", cfg.DataDir, err)
	}

	log.Printf("版本 %s，监听 %s，数据目录 %s", version, cfg.ListenAddr, dataDir)

	// 元数据库：打开 + 跑迁移。放在起 HTTP 之前，避免服务对外可用但数据层没准备好。
	dbCtx, dbCancel := context.WithTimeout(ctx, 30*time.Second)
	defer dbCancel()

	db, err := metadata.Open(dbCtx, dataDir)
	if err != nil {
		return fmt.Errorf("初始化元数据库失败: %w", err)
	}
	defer db.Close()

	tables, err := db.Tables(dbCtx)
	if err != nil {
		return fmt.Errorf("读取表清单失败: %w", err)
	}
	log.Printf("元数据库就绪: %s（%d 张业务表: %s）",
		db.Path(), len(tables), strings.Join(tables, ", "))

	// 认证与设备服务。
	//
	// MVP 是单用户私有服务器：所有配对成功的设备都归属同一个固定用户。
	// 设备与凭据表都有外键指向 users，所以第一次配对之前必须先把这行用户建出来。
	if err := db.EnsureUser(dbCtx, metadata.DefaultUserID, "本机用户"); err != nil {
		return fmt.Errorf("初始化用户记录失败: %w", err)
	}
	authSvc := auth.NewService(db, metadata.DefaultUserID, auth.Options{TokenTTL: cfg.TokenTTL.Duration()})
	devSvc := device.NewService(db)

	// 对象存储：正式内容落在 <dataDir>/objects/<object_id>/<version_id>，
	// 上传中的分块落在 <dataDir>/tmp/<upload_id>.part。
	// 必须用绝对路径：临时文件与正式文件在同一卷上，rename 才是原子的。
	store, err := storage.NewLocal(dataDir)
	if err != nil {
		return fmt.Errorf("初始化对象存储失败: %w", err)
	}
	// 版本裁剪与回收站生命周期（任务 #11）。
	//
	// 保留期来自配置（默认 30 天，设计文档第 60/62 行冻结值）。
	lifeSvc := api.NewLifecycleService(db, store).
		WithRetention(time.Duration(cfg.RetentionDays) * 24 * time.Hour)
	upSvc := api.NewUploadServiceWithPruner(db, store, lifeSvc)
	downSvc := api.NewDownloadService(db, store)
	log.Printf("回收站保留期: %d 天；版本保留: %d 个", cfg.RetentionDays, metadata.DefaultVersionsToKeep)
	log.Printf("会话令牌有效期: %s", cfg.TokenTTL.Duration())

	// 回收 tmp/ 下的孤儿 .part 文件。
	//
	// 两个触发点都要，各有各管的情形：
	//   - 启动时扫一次：进程被强杀（服务停止超时、断电、任务管理器结束）时
	//     不会走任何清理代码，上次留下的临时文件只能靠下次启动发现。
	//   - 定时扫：服务连续运行几天不重启时，启动那一次就再也不会发生，
	//     而用户每天都会产生新的中断上传。
	//
	// 只删磁盘文件，不动 upload_sessions 表（边界说明见 storage/reclaim.go）。
	if report, err := store.ReclaimOnStartup(ctx); err != nil {
		// 清理失败不该阻止服务启动：它是后台维护动作，不是启动前置条件。
		log.Printf("[reclaim] 启动回收孤儿临时文件失败（不影响服务运行）: %v", err)
	} else if report.Reclaimed() {
		log.Printf("[reclaim] 启动回收孤儿临时文件: 删除 %d 个，跳过 %d 个，释放 %d 字节",
			report.Removed, report.Skipped, report.BytesFreed)
	}
	stopReclaimer := store.StartReclaimer(ctx, storage.DefaultPartTTL, 0, func(r storage.ReclaimReport) {
		log.Printf("[reclaim] 定时回收孤儿临时文件: 扫描 %d 个，删除 %d 个，跳过 %d 个，释放 %d 字节",
			r.Scanned, r.Removed, r.Skipped, r.BytesFreed)
	})
	defer stopReclaimer()

	// 回收站过期清理（任务 #11）。
	//
	// 与上面的 tmp/ 孤儿回收是两个独立逻辑，不共用函数：
	// 一个删的是「上传中断留下的半成品」，一个删的是「用户真正删掉且已过保留期的对象」。
	// 后者不可逆，所以阈值单独可配置、日志单独打，出问题时能一眼分清是哪个动作干的。
	if out, err := lifeSvc.PurgeExpired(ctx, metadata.DefaultUserID); err != nil {
		log.Printf("[purge] 启动清理过期回收站失败（不影响服务运行）: %v", err)
	} else if out.Objects > 0 {
		log.Printf("[purge] 启动清理过期回收站: 物理删除 %d 个对象、%d 个版本，删盘失败 %d 个",
			out.Objects, out.Versions, out.FailedDeletes)
	}
	stopPurge := startPeriodicPurge(ctx, lifeSvc, purgeInterval(cfg.RetentionDays))
	defer stopPurge()

	// 终态指令行清理（P2-A2）：done/failed/canceled/expired 保留 90 天。
	// 启动先清一遍（同回收站的启动清理口径），再挂周期任务。
	if n, err := db.DeleteFinishedCommandsBefore(ctx,
		time.Now().AddDate(0, 0, -commandRetentionDays)); err != nil {
		log.Printf("[command-purge] 启动清理终态指令失败（不影响服务运行）: %v", err)
	} else if n > 0 {
		log.Printf("[command-purge] 启动清理终态指令: 删除 %d 条（保留 %d 天）", n, commandRetentionDays)
	}
	stopCommandPurge := startPeriodicCommandPurge(ctx, db, purgeInterval(cfg.RetentionDays))
	defer stopCommandPurge()

	// 第二副本快照（P1-3.1，设计 §3.3/§3.4）。
	//
	// enabled=false（默认）时完全不构造引擎、不起后台任务——这是「零行为
	// 变化」的实现方式：不创建 dest_dir、不读 runs、不碰主存储。
	// 引擎对主存储只读（Open + VACUUM INTO 源），写入全部落在 dest_dir。
	stopSnapshots := func() {}
	var snapEngine *snapshot.Engine
	if cfg.Snapshot.Enabled {
		eng, err := snapshot.NewEngine(db.DB, store, snapshot.Options{
			UserID:        metadata.DefaultUserID,
			ServerVersion: version,
			DestDir:       cfg.Snapshot.DestDir,
			KeepRuns:      cfg.Snapshot.KeepRuns,
			KeepDB:        cfg.Snapshot.KeepDB,
		})
		if err != nil {
			return fmt.Errorf("初始化第二副本快照失败: %w", err)
		}
		snapEngine = eng
		log.Printf("第二副本快照已启用: 目标 %s，间隔 %d 小时（runs 留 %d 份，DB 留 %d 份）",
			cfg.Snapshot.DestDir, cfg.Snapshot.IntervalHours, cfg.Snapshot.KeepRuns, cfg.Snapshot.KeepDB)
		stopSnapshots = startPeriodicSnapshots(ctx, eng,
			time.Duration(cfg.Snapshot.IntervalHours)*time.Hour)
	}
	defer stopSnapshots()

	// 快照端点服务（P1-3.2，契约 §4.7）：恒装配。enabled=true 时端点接线引擎
	// （POST 手动触发异步执行、GET 读最近 runs 摘要）；enabled=false 时引擎为
	// nil，端点把请求映射成 400 snapshot_not_configured——客户端可诊断「功能
	// 未开启」，后台调度与 dest_dir 创建仍只在 enabled=true 时发生。
	snapSvc := api.NewSnapshotService(ctx, snapEngine)

	srv := &http.Server{
		Addr: cfg.ListenAddr,
		Handler: api.NewWithLifecycle(db, dataDir, version, authSvc, devSvc, db, upSvc, downSvc, lifeSvc).
			WithCommands(db).WithSnapshots(snapSvc).WithTelemetry(api.NewTelemetryService(db)).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// 不设 WriteTimeout：后续里程碑的大文件下载是长连接流式传输，
		// 写超时会把正常的大文件传输掐断。超时由客户端与分块逻辑控制。
	}

	// 先显式 Listen 再 Serve：端口被占用时能在打「已启动」日志之前就失败。
	// 否则日志会先报一行「HTTP 服务已启动」，紧接着又报失败，运维会以为启动成功过。
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("监听 %s 失败（端口被占用？）: %w", cfg.ListenAddr, err)
	}
	defer ln.Close()
	log.Printf("HTTP 服务已启动: http://%s/healthz", cfg.ListenAddr)

	// Serve 返回时把错误送进 channel，主 goroutine 统一处理退出码。
	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return fmt.Errorf("HTTP 服务异常退出: %w", err)
	case <-ctx.Done():
	}

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer shutdownCancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("优雅关闭超时: %w", err)
	}
	log.Printf("已关闭")
	return nil
}

// logFileHandle 保存当前打开的日志文件，供 connectLogFile/closeLogFile 复用。
var logFileHandle *os.File

// minPurgeInterval 是回收站定时清理的最短间隔。
//
// 清理要扫表并对每个过期对象删磁盘文件，跑太勤纯属浪费；
// 而回收站是 30 天粒度的东西，一小时一次已经远超需要。
const minPurgeInterval = time.Hour

// purgeInterval 把保留天数换算成定时清理间隔。
//
// 取保留期的 1/4（30 天 → 约 7.5 天一次）会太稀疏：用户删完后悔的窗口是 30 天，
// 但「过期后多久真的消失」用户期望是「差不多就没了」。这里固定一小时一次，
// 与 tmp/ 孤儿回收的 6 小时形成区分——回收站清理更关乎用户可见行为，值得勤一点。
func purgeInterval(retentionDays int) time.Duration {
	_ = retentionDays
	return minPurgeInterval
}

// startPeriodicPurge 起一个定时清理回收站的 goroutine，返回幂等的停止函数。
//
// 失败只记日志：清理是后台维护动作，不能因为它出错就把整个服务拖停。
func startPeriodicPurge(ctx context.Context, svc *api.Lifecycle, interval time.Duration) func() {
	if svc == nil {
		return func() {}
	}
	if interval <= 0 {
		interval = minPurgeInterval
	}
	done := make(chan struct{})
	var stopOnce sync.Once
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				out, err := svc.PurgeExpired(ctx, metadata.DefaultUserID)
				if err != nil {
					log.Printf("[purge] 定时清理过期回收站失败（下一轮重试）: %v", err)
					continue
				}
				if out.Objects > 0 {
					log.Printf("[purge] 定时清理过期回收站: 物理删除 %d 个对象、%d 个版本，删盘失败 %d 个",
						out.Objects, out.Versions, out.FailedDeletes)
				}
			}
		}
	}()
	return func() { stopOnce.Do(func() { close(done) }) }
}

// startPeriodicCommandPurge 起一个定时清理终态指令行的 goroutine（P2-A2），
// 返回幂等的停止函数。仿 startPeriodicPurge：失败只记日志，不拖停服务。
func startPeriodicCommandPurge(ctx context.Context, db *metadata.DB, interval time.Duration) func() {
	if db == nil {
		return func() {}
	}
	if interval <= 0 {
		interval = minPurgeInterval
	}
	done := make(chan struct{})
	var stopOnce sync.Once
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				n, err := db.DeleteFinishedCommandsBefore(ctx,
					time.Now().AddDate(0, 0, -commandRetentionDays))
				if err != nil {
					log.Printf("[command-purge] 定时清理终态指令失败（下一轮重试）: %v", err)
					continue
				}
				if n > 0 {
					log.Printf("[command-purge] 定时清理终态指令: 删除 %d 条（保留 %d 天）", n, commandRetentionDays)
				}
			}
		}
	}()
	return func() { stopOnce.Do(func() { close(done) }) }
}

// startPeriodicSnapshots 起一个定时快照 goroutine（仿 startPeriodicPurge 模式：
// goroutine + ticker + ctx 取消），返回幂等的停止函数。
//
// 与 startPeriodicPurge 的三点差异：
//   - 启动时先做「补跑判定」：距上次成功快照（读 runs/manifest）超过间隔，
//     或从未成功过 → 立即跑一次。否则每日快照在进程每天重启的部署形态下
//     （计划任务/服务每天重启）可能永远等不到 ticker 到点。
//   - 失败只记日志不退出：外接盘未挂载等故障靠下轮自动重试（最终一致），
//     recent 结果可在 runs 记录里查看（P1-3.2 出状态端点）。
//   - 停止函数会取消派生 ctx 并等待 goroutine 退出：保证调用方（serve 的
//     defer 链）继续往下走时（关 HTTP、关数据库）不再有快照在后台写盘。
func startPeriodicSnapshots(ctx context.Context, eng *snapshot.Engine, interval time.Duration) func() {
	if eng == nil {
		return func() {}
	}
	if interval <= 0 {
		interval = time.Duration(defaultSnapshotIntervalHours) * time.Hour
	}
	// 派生 ctx：停止时先取消，让执行中的一轮快照尽快中断（VACUUM INTO 与
	// 逐文件复制都走 ctx），再等 goroutine 退出。
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	stopped := make(chan struct{})
	var stopOnce sync.Once
	go func() {
		defer close(stopped)
		defer cancel()
		if last, ok, err := snapshot.LastSuccessAt(eng.DestDir()); err != nil {
			log.Printf("[snapshot] 读取上次成功快照时间失败（跳过启动补跑判定，按定时执行）: %v", err)
		} else if !ok || time.Since(last) > interval {
			logSnapshotResult(runSnapshot(sctx, eng, "startup"))
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-sctx.Done():
				return
			case <-done:
				return
			case <-ticker.C:
				logSnapshotResult(runSnapshot(sctx, eng, "schedule"))
			}
		}
	}()
	return func() {
		stopOnce.Do(func() {
			cancel()
			close(done)
			<-stopped
		})
	}
}

// runSnapshot 执行一轮快照，返回摘要字符串（成功）或错误。
func runSnapshot(ctx context.Context, eng *snapshot.Engine, trigger string) (string, error) {
	rec, err := eng.Run(ctx, trigger)
	if err != nil {
		if errors.Is(err, snapshot.ErrInProgress) {
			return "", fmt.Errorf("已有快照在执行中（%w），跳过本次触发", err)
		}
		return "", err
	}
	return fmt.Sprintf("复制 %d 个文件（校验通过 %d），覆盖 %d 个对象 %d 个版本，耗时 %dms，DB 快照 %s",
		rec.CopiedFiles, rec.VerifiedFiles, rec.ObjectCount, rec.VersionCount, rec.DurationMS, rec.DBFile), nil
}

// logSnapshotResult 把一轮快照的结果按成功/失败落日志。
func logSnapshotResult(summary string, err error) {
	if err != nil {
		log.Printf("[snapshot] 快照失败（下一轮自动重试）: %v", err)
		return
	}
	log.Printf("[snapshot] 快照完成: %s", summary)
}

// connectLogFile 把日志同时写到 stderr 与文件。
//
// 路径为空时是空操作（保持只写 stderr）。重复调用会先关掉上一个文件，
// 因为服务模式早期用 earlyLogFile() 接过一次，serve 里读到的正式配置可能覆盖它。
func connectLogFile(path string) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(abs, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	if logFileHandle != nil {
		_ = logFileHandle.Close()
	}
	logFileHandle = f
	log.SetOutput(io.MultiWriter(os.Stderr, f))
	return nil
}

// closeLogFile 在退出前把缓冲刷掉并关文件。
func closeLogFile() {
	if logFileHandle == nil {
		return
	}
	_ = logFileHandle.Close()
	logFileHandle = nil
	log.SetOutput(os.Stderr)
}

// earlyLogFile 在正式配置解析之前猜一下日志文件路径。
//
// 优先环境变量，其次命令行里的 -log-file。两者都没有就返回空。
// 这里刻意不处理「配置文件里的 log_file」——那需要先读文件，
// 而读文件本身就可能失败，等服务模式走到 serve 里再用正式配置接管。
func earlyLogFile() string {
	if v := strings.TrimSpace(os.Getenv(envLogFile)); v != "" {
		return v
	}
	for i, arg := range os.Args[1:] {
		switch {
		case arg == "-log-file" || arg == "--log-file":
			if i+2 <= len(os.Args[1:]) {
				return strings.TrimSpace(os.Args[1:][i+1])
			}
		case strings.HasPrefix(arg, "-log-file="):
			return strings.TrimSpace(strings.TrimPrefix(arg, "-log-file="))
		case strings.HasPrefix(arg, "--log-file="):
			return strings.TrimSpace(strings.TrimPrefix(arg, "--log-file="))
		}
	}
	return ""
}

// loadConfig 按「默认值 → 配置文件 → 环境变量 → 命令行参数」组装配置。
//
// 配置文件不存在不算错误（纯环境变量部署是合法用法）；存在但格式错误要报错，
// 避免带着半截配置启动、后面出现难以定位的行为差异。
func loadConfig() (config, error) {
	cfg := config{
		ListenAddr:    defaultListenAddr,
		DataDir:       defaultDataDir,
		RetentionDays: defaultRetentionDays,
		TokenTTL:      durationSetting{value: defaultTokenTTL},
	}

	// 配置路径本身也可能由环境变量或参数指定，所以先解析路径再读文件。
	configPath := defaultConfigFile
	if v := strings.TrimSpace(os.Getenv(envConfigFile)); v != "" {
		configPath = v
	}

	fs := flag.NewFlagSet(os.Args[0], flag.ContinueOnError)
	listenFlag := fs.String("listen", "", "HTTP 监听地址，默认 "+defaultListenAddr)
	dataFlag := fs.String("data-dir", "", "数据目录，默认 "+defaultDataDir)
	configFlag := fs.String("config", configPath, "配置文件路径，默认 "+defaultConfigFile)
	logFlag := fs.String("log-file", "", "日志文件路径，默认只写标准错误（服务模式建议指定）")
	retentionFlag := fs.Int("retention-days", 0, "回收站保留天数，默认 30")
	tokenTTLFlag := fs.String("token-ttl", "", "会话令牌有效期，支持 720h 或纯秒数，默认 "+defaultTokenTTL.String())
	showVersion := fs.Bool("version", false, "打印版本号后退出")
	if err := fs.Parse(os.Args[1:]); err != nil {
		return config{}, err
	}
	if *showVersion {
		fmt.Println(version)
		os.Exit(0)
	}
	if *configFlag != "" {
		configPath = *configFlag
	}

	// 配置文件（可选）。
	body, err := os.ReadFile(configPath)
	switch {
	case err == nil:
		// Windows 记事本、PowerShell 5.1 的 `Set-Content -Encoding UTF8`、
		// 以及不少编辑器默认会写 UTF-8 BOM。json.Unmarshal 遇到 BOM 会直接报
		// `invalid character '\ufeff' looking for beginning of value`，
		// 用户看到的现象是「照文档写了个 JSON 却启动不了」。这里先剥掉 BOM。
		body = bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF})
		if err := json.Unmarshal(body, &cfg); err != nil {
			return config{}, fmt.Errorf("解析配置文件 %s 失败: %w", configPath, err)
		}
		log.Printf("已读取配置文件 %s", configPath)
	case errors.Is(err, os.ErrNotExist):
		log.Printf("未找到配置文件 %s，使用默认值与环境变量", configPath)
	default:
		return config{}, fmt.Errorf("读取配置文件 %s 失败: %w", configPath, err)
	}

	// 环境变量覆盖。
	if v := strings.TrimSpace(os.Getenv(envListenAddr)); v != "" {
		cfg.ListenAddr = v
	}
	if v := strings.TrimSpace(os.Getenv(envDataDir)); v != "" {
		cfg.DataDir = v
	}
	if v := strings.TrimSpace(os.Getenv(envLogFile)); v != "" {
		cfg.LogFile = v
	}
	if v := strings.TrimSpace(os.Getenv(envRetention)); v != "" {
		n, convErr := strconv.Atoi(v)
		if convErr != nil {
			return config{}, fmt.Errorf("环境变量 %s 不是整数: %w", envRetention, convErr)
		}
		cfg.RetentionDays = n
	}
	if v := strings.TrimSpace(os.Getenv(envTokenTTL)); v != "" {
		d, convErr := parseDurationSetting(v)
		if convErr != nil {
			return config{}, fmt.Errorf("环境变量 %s 无效: %w", envTokenTTL, convErr)
		}
		cfg.TokenTTL = durationSetting{value: d, set: true}
	}

	// 命令行参数优先级最高。
	if *listenFlag != "" {
		cfg.ListenAddr = *listenFlag
	}
	if *dataFlag != "" {
		cfg.DataDir = *dataFlag
	}
	if *logFlag != "" {
		cfg.LogFile = *logFlag
	}
	if *retentionFlag != 0 {
		cfg.RetentionDays = *retentionFlag
	}
	if *tokenTTLFlag != "" {
		d, convErr := parseDurationSetting(*tokenTTLFlag)
		if convErr != nil {
			return config{}, fmt.Errorf("命令行参数 -token-ttl 无效: %w", convErr)
		}
		cfg.TokenTTL = durationSetting{value: d, set: true}
	}

	cfg.ListenAddr = strings.TrimSpace(cfg.ListenAddr)
	cfg.DataDir = strings.TrimSpace(cfg.DataDir)
	cfg.LogFile = strings.TrimSpace(cfg.LogFile)

	// 拒绝空监听地址：net.Listen("") 会监听所有网卡，与「只绑回环」的默认相反，
	// 静默放行等于把服务暴露出去。只写端口的写法补上回环主机。
	if cfg.ListenAddr == "" {
		return config{}, fmt.Errorf("监听地址不能为空（可用 %s）", defaultListenAddr)
	}
	if strings.HasPrefix(cfg.ListenAddr, ":") {
		cfg.ListenAddr = "127.0.0.1" + cfg.ListenAddr
		log.Printf("监听地址未指定主机，已补为 %s", cfg.ListenAddr)
	}
	if cfg.DataDir == "" {
		return config{}, fmt.Errorf("数据目录不能为空（可用 %s）", defaultDataDir)
	}
	// 拒绝非正的保留天数：0 或负数会让下一次清理把刚删的对象立刻物理消灭，
	// 而回收站的意义正是「删了还能反悔」。这类值只能是配置写错，必须当场失败。
	if cfg.RetentionDays <= 0 {
		return config{}, fmt.Errorf("回收站保留天数必须大于 0（默认 %d），当前为 %d", defaultRetentionDays, cfg.RetentionDays)
	}
	// 令牌有效期同理：<= 0 会让签发出的令牌立即过期（所有设备都配不上对），
	// 超过上限则多半是单位写错（把秒写成了纳秒）。两种都必须当场失败。
	if cfg.TokenTTL.Duration() <= 0 {
		return config{}, fmt.Errorf("会话令牌有效期必须大于 0（默认 %s）", defaultTokenTTL)
	}
	if cfg.TokenTTL.Duration() > maxTokenTTL {
		return config{}, fmt.Errorf("会话令牌有效期不能超过 %s，当前为 %s", maxTokenTTL, cfg.TokenTTL.Duration())
	}

	// snapshot 段：enabled=false（默认）时不校验其余字段——功能整体关闭，
	// 配了半截也不影响启动（零行为变化）。enabled=true 时 dest_dir 必填，
	// 否则快照会静默地无处可写；间隔与保留数 <=0 归一到设计默认值。
	cfg.Snapshot.DestDir = strings.TrimSpace(cfg.Snapshot.DestDir)
	if cfg.Snapshot.Enabled {
		if cfg.Snapshot.DestDir == "" {
			return config{}, fmt.Errorf("snapshot.enabled=true 时必须配置 snapshot.dest_dir（第二副本目标目录）")
		}
	}
	if cfg.Snapshot.IntervalHours <= 0 {
		cfg.Snapshot.IntervalHours = defaultSnapshotIntervalHours
	}
	if cfg.Snapshot.KeepRuns <= 0 {
		cfg.Snapshot.KeepRuns = defaultSnapshotKeepRuns
	}
	if cfg.Snapshot.KeepDB <= 0 {
		cfg.Snapshot.KeepDB = defaultSnapshotKeepDB
	}

	return cfg, nil
}
