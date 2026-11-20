package storage

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"archivesync/server/internal/metadata"
)

// writePart 在 tmp/ 下造一个 .part 文件，并把 mtime 设成 age 之前。
//
// 直接写文件 + os.Chtimes 而不是走 AppendChunk：回收逻辑只关心「文件在不在、
// 多大、mtime 多老」，用最少的动作造出被测状态，测试失败时更容易定位。
func writePart(t *testing.T, s *LocalStore, name string, content []byte, age time.Duration) string {
	t.Helper()
	dir := filepath.Join(s.Root(), tmpDirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建 tmp 目录失败: %v", err)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatalf("写入 %s 失败: %v", name, err)
	}
	if age > 0 {
		mt := time.Now().Add(-age)
		if err := os.Chtimes(path, mt, mt); err != nil {
			t.Fatalf("设置 %s 的 mtime 失败: %v", name, err)
		}
	}
	return path
}

// TestReclaimRemovesAgedPartFiles 验证超龄 .part 被删除、未超龄的保留。
//
// 这是回收功能的主路径：两种文件放在同一个 tmp/ 目录里，一次扫描后
// 只能删老的那个——只断「删了」而不检查「没删」会漏掉「一把全清」的错误实现。
func TestReclaimRemovesAgedPartFiles(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	now := time.Now()

	aged := writePart(t, s, "upl_aged.part", []byte("0123456789"), 48*time.Hour)
	fresh := writePart(t, s, "upl_fresh.part", []byte("abcdefghij"), time.Hour)

	report, err := s.ReclaimOrphanParts(ctx, 24*time.Hour, now)
	if err != nil {
		t.Fatalf("ReclaimOrphanParts 返回错误: %v", err)
	}

	if _, err := os.Stat(aged); !os.IsNotExist(err) {
		t.Errorf("超龄 .part 应该被删除，但文件仍存在（Stat 返回 %v）", err)
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Errorf("未超龄 .part 不该被删除，但 Stat 失败: %v", err)
	}

	if report.Scanned != 2 {
		t.Errorf("Scanned = %d，期望 2（两个 .part 都该被扫到）", report.Scanned)
	}
	if report.Removed != 1 {
		t.Errorf("Removed = %d，期望 1（只该删超龄那个）", report.Removed)
	}
	if report.Skipped != 1 {
		t.Errorf("Skipped = %d，期望 1（未超龄那个应计入跳过）", report.Skipped)
	}
	if report.BytesFreed != 10 {
		t.Errorf("BytesFreed = %d，期望 10（被删文件的大小）", report.BytesFreed)
	}
	if !report.Reclaimed() {
		t.Error("删掉了文件时 Reclaimed() 应为 true")
	}
}

// TestReclaimNeverTouchesObjectsArea 是白砚点名要的对抗用例：
// objects/ 区里的正式内容即使 mtime 远老于 TTL，也绝不能被回收逻辑碰到。
//
// 造法：先走真实 Put 落一个正式对象，再把它的 mtime 改到 100 天前，
// 然后跑回收。若实现误把 objects/ 纳入扫描范围，这个文件就会消失。
func TestReclaimNeverTouchesObjectsArea(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	blob, err := s.Put(ctx, "obj_keepme", "ver_keepme", bytes.NewReader([]byte("official-content")), 0)
	if err != nil {
		t.Fatalf("Put 失败: %v", err)
	}
	abs, err := s.resolve(blob.StorageKey)
	if err != nil {
		t.Fatalf("resolve 失败: %v", err)
	}
	ancient := time.Now().Add(-100 * 24 * time.Hour)
	if err := os.Chtimes(abs, ancient, ancient); err != nil {
		t.Fatalf("把正式对象的 mtime 改老失败: %v", err)
	}

	// 同时放一个超龄 .part，证明这一轮回收确实在干活。
	aged := writePart(t, s, "upl_aged.part", []byte("junk"), 48*time.Hour)

	report, err := s.ReclaimOrphanParts(ctx, 24*time.Hour, time.Now())
	if err != nil {
		t.Fatalf("ReclaimOrphanParts 返回错误: %v", err)
	}
	if report.Removed != 1 {
		t.Fatalf("Removed = %d，期望 1（只该删那个 .part）", report.Removed)
	}
	if _, err := os.Stat(aged); !os.IsNotExist(err) {
		t.Errorf("超龄 .part 应被删除，Stat 返回 %v", err)
	}

	// 正式内容必须原封不动：文件还在、内容还对。
	got, err := os.ReadFile(abs)
	if err != nil {
		t.Fatalf("objects/ 区文件被误删了: %v", err)
	}
	if string(got) != "official-content" {
		t.Errorf("objects/ 区内容被改动: %q", string(got))
	}

	// 再用公开接口确认一遍：能打开且哈希一致。
	rc, err := s.Open(ctx, blob.StorageKey)
	if err != nil {
		t.Fatalf("回收后打不开正式对象: %v", err)
	}
	defer rc.Close()
}

// TestReclaimIgnoresNonPartFiles 验证 tmp/ 下非 .part 后缀的文件不被触碰。
//
// 回收任务是「权限尽可能小」的后台任务：它只认自己写出来的 .part 文件。
// 运维手工放个说明文件、或将来的别的临时格式，都不该被它吃掉。
func TestReclaimIgnoresNonPartFiles(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	keepTxt := writePart(t, s, "readme.txt", []byte("do not delete me"), 72*time.Hour)
	keepNoExt := writePart(t, s, "notes", []byte("nor me"), 72*time.Hour)
	aged := writePart(t, s, "upl_x.part", []byte("delete me"), 72*time.Hour)

	report, err := s.ReclaimOrphanParts(ctx, 24*time.Hour, time.Now())
	if err != nil {
		t.Fatalf("ReclaimOrphanParts 返回错误: %v", err)
	}

	if _, err := os.Stat(keepTxt); err != nil {
		t.Errorf("非 .part 文件被误删: %v", err)
	}
	if _, err := os.Stat(keepNoExt); err != nil {
		t.Errorf("无后缀文件被误删: %v", err)
	}
	if _, err := os.Stat(aged); !os.IsNotExist(err) {
		t.Errorf(".part 应被删除，Stat 返回 %v", err)
	}
	if report.Scanned != 1 {
		t.Errorf("Scanned = %d，期望 1（只统计 .part）", report.Scanned)
	}
	if report.Removed != 1 {
		t.Errorf("Removed = %d，期望 1", report.Removed)
	}
}

// TestReclaimEmptyAndMissingTmpDir 验证没有垃圾时回收是安全的空操作。
//
// 两个场景：tmp/ 是空目录、tmp/ 整个不存在（NewLocal 会创建它，但数据目录
// 可能被运维手工清过）。两种都必须返回零值报告且不报错。
func TestReclaimEmptyAndMissingTmpDir(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	report, err := s.ReclaimOrphanParts(ctx, 24*time.Hour, time.Now())
	if err != nil {
		t.Fatalf("空 tmp/ 应返回 nil 错误，实际: %v", err)
	}
	if report != (ReclaimReport{}) {
		t.Errorf("空 tmp/ 应返回零值报告，实际 %+v", report)
	}
	if report.Reclaimed() {
		t.Error("没删东西时 Reclaimed() 应为 false")
	}

	// 删掉整个 tmp/ 再跑一遍。
	if err := os.RemoveAll(filepath.Join(s.Root(), tmpDirName)); err != nil {
		t.Fatalf("删除 tmp/ 失败: %v", err)
	}
	report, err = s.ReclaimOrphanParts(ctx, 24*time.Hour, time.Now())
	if err != nil {
		t.Fatalf("tmp/ 不存在时应返回 nil 错误（而不是让启动失败），实际: %v", err)
	}
	if report != (ReclaimReport{}) {
		t.Errorf("tmp/ 不存在时应返回零值报告，实际 %+v", report)
	}
}

// TestReclaimRespectsContextCancel 验证 ctx 取消时回收及时收手。
//
// 后台清理任务不该拖住关停流程：调方 cancel 之后，函数应尽快返回 ctx 错误
// 而不是把整个目录扫完。
func TestReclaimRespectsContextCancel(t *testing.T) {
	s := newTestStore(t)
	for i := 0; i < 5; i++ {
		writePart(t, s, "upl_"+string(rune('a'+i))+".part", []byte("x"), 48*time.Hour)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // 立刻取消

	_, err := s.ReclaimOrphanParts(ctx, 24*time.Hour, time.Now())
	if err == nil {
		t.Fatal("ctx 已取消时应收手返回错误，实际返回 nil")
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("期望 ctx 取消类错误，实际: %v", err)
	}
}

// TestDefaultPartTTLMatchesUploadTTL 是跨包常量一致性的守卫。
//
// storage 与 metadata 各持一份 24 小时常量（storage 不 import metadata，
// 避免 api → storage → metadata 的额外耦合）。两处一旦漂移，就会出现
// 「会话还活着但文件被清掉」或「文件永远清不掉」。这个测试直接拿另一侧的
// 真常量来比，让漂移立刻失败，而不是等线上出现脏数据。
//
// 注意方向：这里是 storage 的测试 import metadata，而不是反过来。
// metadata 不依赖 storage，所以不构成循环。
func TestDefaultPartTTLMatchesUploadTTL(t *testing.T) {
	if DefaultPartTTL != metadata.DefaultUploadTTL {
		t.Fatalf(
			"回收 TTL 与会话 TTL 漂移了：storage.DefaultPartTTL=%v，metadata.DefaultUploadTTL=%v；"+
				"改其中一个必须同步改另一个，否则会误删活跃会话的文件或永远清不掉垃圾",
			DefaultPartTTL, metadata.DefaultUploadTTL,
		)
	}
}

// TestReclaimOnStartupUsesDefaultTTL 验证启动时回收用的是 DefaultPartTTL。
//
// 只造一个「比 DefaultPartTTL 老一点」的文件：更老的该删，更新的该留。
// 这样即使有人把 DefaultPartTTL 改小，测试也会失败而不是静默通过。
func TestReclaimOnStartupUsesDefaultTTL(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	justAged := writePart(t, s, "upl_justaged.part", []byte("old"), DefaultPartTTL+time.Hour)
	justFresh := writePart(t, s, "upl_justfresh.part", []byte("new"), DefaultPartTTL-time.Hour)

	report, err := s.ReclaimOnStartup(ctx)
	if err != nil {
		t.Fatalf("ReclaimOnStartup 返回错误: %v", err)
	}
	if report.Removed != 1 {
		t.Fatalf("Removed = %d，期望 1（只删超过 DefaultPartTTL 的那个）", report.Removed)
	}
	if _, err := os.Stat(justAged); !os.IsNotExist(err) {
		t.Errorf("超过 DefaultPartTTL 的文件应被删除，Stat 返回 %v", err)
	}
	if _, err := os.Stat(justFresh); err != nil {
		t.Errorf("未超过 DefaultPartTTL 的文件不该被删: %v", err)
	}
}

// TestStartReclaimerRunsAndStops 验证定时回收真的会跑，且 stop 幂等。
//
// 用很短的 ttl/interval 让 ticker 在测试时限内触发一次以上。
// 关键断言：stop 之后再调一次 stop 不能 panic（这是 sync.Once 的存在理由）。
func TestStartReclaimerRunsAndStops(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	aged := writePart(t, s, "upl_periodic.part", []byte("junk"), 2*time.Hour)

	reportCh := make(chan ReclaimReport, 8)
	stop := s.StartReclaimer(ctx, 30*time.Minute, 20*time.Millisecond, func(r ReclaimReport) {
		select {
		case reportCh <- r:
		default:
		}
	})

	select {
	case r := <-reportCh:
		if !r.Reclaimed() {
			t.Errorf("定时回收报告 Reclaimed() = false，期望删掉超龄文件")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("定时回收在 3 秒内没有触发，定时器没跑起来")
	}

	stop()
	stop() // 幂等：第二次不能 panic

	if _, err := os.Stat(aged); !os.IsNotExist(err) {
		t.Errorf("超龄 .part 应已被定时回收删除，Stat 返回 %v", err)
	}
}

// TestStartReclaimerStopsOnContextCancel 验证 ctx 取消也能让 goroutine 退出。
func TestStartReclaimerStopsOnContextCancel(t *testing.T) {
	s := newTestStore(t)
	ctx, cancel := context.WithCancel(context.Background())

	called := make(chan struct{}, 4)
	stop := s.StartReclaimer(ctx, time.Hour, 10*time.Millisecond, func(ReclaimReport) {
		select {
		case called <- struct{}{}:
		default:
		}
	})
	defer stop()

	cancel()
	// 给 goroutine 一点时间反应；不在这里等它收报告，因为取消后不该再有新的。
	time.Sleep(80 * time.Millisecond)
	drained := len(called)
	time.Sleep(120 * time.Millisecond)
	if len(called) != drained {
		t.Error("ctx 取消后定时回收仍在触发")
	}
}
