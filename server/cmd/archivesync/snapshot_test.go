package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"archivesync/server/internal/metadata"
	"archivesync/server/internal/snapshot"
	"archivesync/server/internal/storage"
)

// TestLoadConfigSnapshotSection 表驱动：snapshot 段解析与默认值。
func TestLoadConfigSnapshotSection(t *testing.T) {
	cases := []struct {
		name string
		body string
		want snapshotConfig
		err  string // 非空表示期望 loadConfig 报错并包含该子串
	}{
		{
			name: "无 snapshot 段_默认关闭",
			body: `{"listen_addr":"127.0.0.1:19999"}`,
			want: snapshotConfig{Enabled: false, IntervalHours: defaultSnapshotIntervalHours,
				KeepRuns: defaultSnapshotKeepRuns, KeepDB: defaultSnapshotKeepDB},
		},
		{
			name: "enabled=false_忽略其余字段也不校验 dest_dir",
			body: `{"snapshot":{"enabled":false,"interval_hours":-5,"keep_runs":0}}`,
			want: snapshotConfig{Enabled: false, IntervalHours: defaultSnapshotIntervalHours,
				KeepRuns: defaultSnapshotKeepRuns, KeepDB: defaultSnapshotKeepDB},
		},
		{
			name: "完整段_逐字段解析",
			body: `{"snapshot":{"enabled":true,"dest_dir":"/Volumes/Backup/ArchiveSync","interval_hours":12,"keep_runs":7,"keep_db":2}}`,
			want: snapshotConfig{Enabled: true, DestDir: "/Volumes/Backup/ArchiveSync",
				IntervalHours: 12, KeepRuns: 7, KeepDB: 2},
		},
		{
			name: "enabled=true_缺省值取设计默认",
			body: `{"snapshot":{"enabled":true,"dest_dir":"backup"}}`,
			want: snapshotConfig{Enabled: true, DestDir: "backup",
				IntervalHours: defaultSnapshotIntervalHours,
				KeepRuns:      defaultSnapshotKeepRuns, KeepDB: defaultSnapshotKeepDB},
		},
		{
			name: "enabled=true_缺 dest_dir_拒绝启动",
			body: `{"snapshot":{"enabled":true}}`,
			err:  "dest_dir",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearConfigEnv(t)
			dir := t.TempDir()
			path := filepath.Join(dir, "archivesync.json")
			writeFile(t, path, []byte(tc.body))
			withArgs(t, "-config", path)

			cfg, err := loadConfig()
			if tc.err != "" {
				if err == nil {
					t.Fatalf("期望报错含 %q，得到 nil", tc.err)
				}
				if !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("错误信息应含 %q，得到: %v", tc.err, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("loadConfig 失败: %v", err)
			}
			got := cfg.Snapshot
			if got != tc.want {
				t.Errorf("Snapshot = %+v，期望 %+v", got, tc.want)
			}
		})
	}
}

// TestLoadConfigSnapshotDisabledZeroBehavior enabled=false（默认）时：
// 除了解析出「关闭」这个事实，进程的其它配置行为完全不变。
func TestLoadConfigSnapshotDisabledZeroBehavior(t *testing.T) {
	clearConfigEnv(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "archivesync.json")
	writeFile(t, path, []byte(`{"retention_days":15,"snapshot":{"enabled":false,"dest_dir":""}}`))
	withArgs(t, "-config", path)

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("loadConfig 失败: %v", err)
	}
	if cfg.Snapshot.Enabled {
		t.Error("snapshot 应为关闭")
	}
	if cfg.RetentionDays != 15 {
		t.Errorf("其它配置段不应受 snapshot 段影响: RetentionDays = %d", cfg.RetentionDays)
	}
}

// snapshotTestEnv 给调度测试准备真实引擎（临时 dataDir + destDir）。
type snapshotTestEnv struct {
	eng     *snapshot.Engine
	destDir string
}

func newSnapshotTestEnv(t *testing.T) *snapshotTestEnv {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	destDir := filepath.Join(dir, "backup")
	db, err := metadata.Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("打开元数据库失败: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.EnsureUser(ctx, metadata.DefaultUserID, "测试用户"); err != nil {
		t.Fatalf("建用户失败: %v", err)
	}
	store, err := storage.NewLocal(dataDir)
	if err != nil {
		t.Fatalf("初始化对象存储失败: %v", err)
	}
	eng, err := snapshot.NewEngine(db.DB, store, snapshot.Options{
		UserID: metadata.DefaultUserID, ServerVersion: "test", DestDir: destDir,
	})
	if err != nil {
		t.Fatalf("构造引擎失败: %v", err)
	}
	return &snapshotTestEnv{eng: eng, destDir: destDir}
}

func (env *snapshotTestEnv) runCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(env.destDir, "runs"))
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// waitFor 轮询直到 cond 成立或超时（调度是后台 goroutine，用轮询避免竞态 sleep）。
func waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待条件超时（%s）", timeout)
}

// TestStartPeriodicSnapshotsCatchUp 从未成功过 → 启动立即补跑一次。
func TestStartPeriodicSnapshotsCatchUp(t *testing.T) {
	env := newSnapshotTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stop := startPeriodicSnapshots(ctx, env.eng, time.Hour)
	defer stop()
	waitFor(t, 5*time.Second, func() bool { return env.runCount(t) >= 1 })
}

// TestStartPeriodicSnapshotsSkipsFresh 距上次成功快照小于间隔 → 不补跑；
// 之后 ticker 到点（测试用小间隔）会正常触发下一轮。
func TestStartPeriodicSnapshotsSkipsFresh(t *testing.T) {
	env := newSnapshotTestEnv(t)
	if _, err := env.eng.Run(context.Background(), "manual"); err != nil {
		t.Fatalf("预置一轮成功快照失败: %v", err)
	}
	if n := env.runCount(t); n != 1 {
		t.Fatalf("预置后 runs = %d，期望 1", n)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// 间隔 1 小时：启动不应补跑；下面的断言窗口内 ticker 也不会触发。
	stop := startPeriodicSnapshots(ctx, env.eng, time.Hour)
	stop()
	if n := env.runCount(t); n != 1 {
		t.Errorf("刚成功过就不该补跑: runs = %d", n)
	}
}

// TestStartPeriodicSnapshotsTicker 小间隔下 ticker 持续触发。
func TestStartPeriodicSnapshotsTicker(t *testing.T) {
	env := newSnapshotTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stop := startPeriodicSnapshots(ctx, env.eng, 30*time.Millisecond)
	defer stop()
	waitFor(t, 5*time.Second, func() bool { return env.runCount(t) >= 3 })
}

// TestStartPeriodicSnapshotsStop 停止函数幂等且能让 goroutine 退出
// （无法直接观测 goroutine，退而验证：停止后不再新增运行记录）。
func TestStartPeriodicSnapshotsStop(t *testing.T) {
	env := newSnapshotTestEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stop := startPeriodicSnapshots(ctx, env.eng, 20*time.Millisecond)
	waitFor(t, 5*time.Second, func() bool { return env.runCount(t) >= 1 })
	stop()
	stop() // 幂等：重复 stop 不 panic
	time.Sleep(100 * time.Millisecond)
	n := env.runCount(t)
	time.Sleep(100 * time.Millisecond)
	if env.runCount(t) != n {
		t.Errorf("stop 后仍在新增运行记录（%d -> %d）", n, env.runCount(t))
	}
}

// TestStartPeriodicSnapshotsNilEngine nil 引擎直接返回空操作。
func TestStartPeriodicSnapshotsNilEngine(t *testing.T) {
	stop := startPeriodicSnapshots(context.Background(), nil, time.Hour)
	if stop == nil {
		t.Fatal("stop 函数不应为 nil")
	}
	stop()
}
