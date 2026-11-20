package storage

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 孤儿临时文件的回收参数。
const (
	// DefaultPartTTL 是 tmp/ 下 .part 文件被视为「孤儿」的年龄阈值。
	//
	// 取值来源：与 metadata.DefaultUploadTTL（24 小时）对齐。
	// 理由：一个 .part 文件的 mtime 就是它最后一次被写入的时间，它必然晚于
	// 所属上传会话的创建时间。所以「mtime 比 TTL 更久没动」等价于「会话早就
	// 超过 24 小时有效期」——客户端此时再调 complete 只会拿到 410 upload_expired，
	// 不会再往这个会话里写。小于会话 TTL 会误删还活着的会话；大于会话 TTL 只是
	// 让垃圾多占一会儿磁盘。取等既安全又及时。
	//
	// storage 包不 import metadata（避免 api ← storage → metadata 的耦合），
	// 所以这里各持一份同值常量，由 storage_test.go 交叉断言两处相等。
	DefaultPartTTL = 24 * time.Hour
)

// ReclaimReport 描述一次孤儿临时文件回收的结果。
//
// 带计数的理由是运维需要确认回收真的在跑：一个只会返回 error 的清理函数
// 在日志里是「什么都没发生」和「清理了 0 个」无法区分。
type ReclaimReport struct {
	// Scanned 是扫描到的 .part 文件总数。
	Scanned int
	// Removed 是实际删除的文件数。
	Removed int
	// Skipped 是因为「未超龄」或「正被占用删不掉」而保留的文件数。
	Skipped int
	// BytesFreed 是删除文件释放的字节数（按删除前的文件大小累加）。
	BytesFreed int64
}

// Reclaimed 报告是否真的删了东西，供调用方决定要不要打日志。
func (r ReclaimReport) Reclaimed() bool { return r.Removed > 0 }

// ReclaimOrphanParts 清理 tmp/ 下超龄的孤儿 .part 文件。
//
// 职责边界（重要，改代码前先读）：
//
//	本函数只删磁盘文件，不动 upload_sessions 表里的任何一行。
//
// 为什么不动 DB 行：会话行的状态由 metadata 层的会话过期语义管理（超期
// complete 返回 410 upload_expired，AbortUploadSession 显式置 aborted）。
// 如果回收顺手把 DB 行删了，会出现「客户端拿着会话 ID 来续传，服务端说
// 会话不存在（404）」——而正确语义是「会话已过期（410）」，两者对客户端的
// 处置完全不同（一个该重新创建会话、一个该提示用户重新上传）。
// 所以这里只处理「字节垃圾」，会话生命周期留给 metadata。
//
// 由此带来的一个可接受状态：会话 status=open 但磁盘上 .part 已被回收。
// 客户端此时 PUT 会走 AppendChunk 从 offset=0 重建文件（因为 PartSize 返回 0），
// 行为上无害；若客户端从中间 offset 续传则拿到 ErrOffsetGap(409)，按契约
// 回到 offset=0 重传即可。这个边界在 api-contract.md 里写明。
//
// 绝不会误删正式内容：本函数只遍历 <root>/tmp，objects/ 区根本不在扫描范围内。
// 即使 tmp/ 里出现同名的奇怪文件，也要求后缀是 .part 才处理。
//
// 并发安全：删除前对每个文件取其会话锁（与 AppendChunk 共用同一把锁），
// 保证不会在别人正在写这个块时把它删掉。取不到锁时退让（不计错误）。
func (s *LocalStore) ReclaimOrphanParts(ctx context.Context, ttl time.Duration, now time.Time) (ReclaimReport, error) {
	var report ReclaimReport

	if ttl <= 0 {
		ttl = DefaultPartTTL
	}
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.Add(-ttl)

	dir := filepath.Join(s.root, tmpDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			// tmp/ 不存在说明还没开始过任何上传，没有垃圾可清。
			return report, nil
		}
		return report, fmt.Errorf("storage: 扫描临时目录失败: %w", err)
	}

	for _, entry := range entries {
		// ctx 取消时尽快收手：清理是后台任务，不该拖住关停。
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		lockKey := strings.TrimSuffix(name, partSuffix)
		if !strings.HasSuffix(name, partSuffix) || lockKey == "" {
			// 只认「<会话ID>.part」这种形态。两件事都不能省：
			//   - 非 .part 后缀（运维手工放的东西）一律不碰，清理权限要小；
			//   - 文件名恰好是 `.part`（去掉后缀后为空）也跳过——它不对应任何
			//     上传会话，删掉只是误伤。这一条是测试抓出来的：单看 HasSuffix
			//     会把 `.part` 判成孤儿。
			continue
		}
		report.Scanned++

		info, err := entry.Info()
		if err != nil {
			// 文件刚好被删掉的竞态：不算错误，计入跳过。
			report.Skipped++
			continue
		}
		if !info.ModTime().Before(cutoff) {
			// 未超龄：可能还是活跃上传，保留。
			report.Skipped++
			continue
		}

		// 与 AppendChunk 共用会话锁：正在被写入的文件不会被删在写一半时。
		// 锁的 key 就是去掉 .part 后缀的文件名——对分块上传即 uploadID，
		// 与 AppendChunk 用的 key 一致；对 Put 的临时文件（put-*.part）没有
		// 对应的 AppendChunk，取它自己的名字只是串行化自己。
		mu := s.lockFor(lockKey)
		if !mu.TryLock() {
			// 取不到锁说明此刻有人在写这个文件：让给写入方，下一轮再清。
			report.Skipped++
			continue
		}
		removed, size, err := removeShallow(dir, name)
		mu.Unlock()
		if err != nil {
			// 单个文件删不掉（Windows 上另一进程仍持有句柄是常见原因）不该
			// 让整轮清理失败——下一轮会再试。计入跳过即可。
			report.Skipped++
			continue
		}
		if removed {
			report.Removed++
			report.BytesFreed += size
		} else {
			report.Skipped++
		}
	}

	return report, nil
}

// removeShallow 删除 dir 下的一个名字，返回是否真的删掉以及文件大小。
//
// 不用 os.Remove 直接删是因为需要「删之前先量一下大小」给运维报告释放了多少，
// 又不能 Follow 符号链接（filepath.Join 之后如果 name 恰好指向外部会删错东西）。
// 这里用 os.Lstat 拿大小，且只在 name 不含路径分隔符时动手。
func removeShallow(dir, name string) (bool, int64, error) {
	if name == "" || name == "." || name == ".." ||
		strings.ContainsAny(name, `/\`) || filepath.Base(name) != name {
		return false, 0, fmt.Errorf("storage: 拒绝删除可疑文件名 %q", name)
	}
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, 0, nil
		}
		return false, 0, err
	}
	var size int64
	if !info.IsDir() {
		size = info.Size()
	}
	if err := os.Remove(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, 0, nil
		}
		return false, 0, err
	}
	return true, size, nil
}

// ReclaimOnStartup 是启动时回收的便捷入口，使用 DefaultPartTTL。
//
// 启动时扫一次的意义：进程被强杀（Windows 服务停止超时、断电、任务管理器结束）
// 时不会走任何清理代码，上次留下的 .part 只能靠下一次启动发现。
func (s *LocalStore) ReclaimOnStartup(ctx context.Context) (ReclaimReport, error) {
	return s.ReclaimOrphanParts(ctx, DefaultPartTTL, time.Now())
}

// StartReclaimer 起一个定时回收的 goroutine，返回停止函数。
//
// 定时扫的意义：服务长期不重启时，启动时那一次回收就再也不会发生，
// 而用户每天都会产生新的中断上传。间隔取 ttl/4，保证一个 .part 超龄后
// 最多再等 ttl/4 就被清掉，又不会频繁扫目录。
//
// 返回的 stop 函数是幂等的：重复调用只会 close 一次 channel。
// 调用方应在关停时先 stop 再退出，避免 goroutine 泄漏。
func (s *LocalStore) StartReclaimer(ctx context.Context, ttl, interval time.Duration, onReport func(ReclaimReport)) func() {
	if ttl <= 0 {
		ttl = DefaultPartTTL
	}
	if interval <= 0 {
		interval = ttl / 4
	}
	if interval <= 0 {
		interval = time.Hour
	}

	done := make(chan struct{})
	// 用 sync.Once 而不是 bool 标志：stop 函数可能被多处调用（正常关停、
	// defer、错误分支），bool 判断会有数据竞争，close 两次会 panic。
	var stopOnce sync.Once

	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				// 清理失败不影响服务运行，下一轮重试；这里只负责把结果报出去。
				report, err := s.ReclaimOrphanParts(ctx, ttl, time.Now())
				if onReport != nil && (err != nil || report.Reclaimed()) {
					onReport(report)
				}
			}
		}
	}()

	return func() {
		stopOnce.Do(func() { close(done) })
	}
}
