package main

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"archivesync/server/internal/metadata"
	"archivesync/server/internal/snapshot"
)

// buildRestoreFixture 手工构造一份最小第二副本（1 对象 1 版本 + manifest +
// 成功 run 记录 + 能过 quick_check 的 DB 快照）。
//
// 恢复核心逻辑已在 internal/restore 全量测试过（那边用的是真实快照引擎产物、
// 含毁主存储的端到端），这里只需要能驱动 CLI 接线的最小真实输入。
func buildRestoreFixture(t *testing.T) (destDir, storageKey, content string) {
	t.Helper()
	destDir = t.TempDir()
	content = "restore-cli-fixture-content"
	sum := sha256.Sum256([]byte(content))
	hash := hex.EncodeToString(sum[:])
	storageKey = "objects/obj_cli1/ver_cli1"

	p := filepath.Join(destDir, filepath.FromSlash(storageKey))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	// DB 快照：真实 SQLite（quick_check 要过），带最小业务表。
	dbDir := filepath.Join(destDir, "db")
	if err := os.MkdirAll(dbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dbDir, "archivesync-20261129T033000.db")
	d, err := sql.Open("sqlite", "file:"+filepath.ToSlash(dbPath))
	if err != nil {
		t.Fatalf("创建 DB 快照失败: %v", err)
	}
	if _, err := d.Exec(`CREATE TABLE objects (id TEXT PRIMARY KEY, current_version_id TEXT)`); err != nil {
		t.Fatalf("建表失败: %v", err)
	}
	if _, err := d.Exec(`INSERT INTO objects (id, current_version_id) VALUES ('obj_cli1', 'ver_cli1')`); err != nil {
		t.Fatalf("插入失败: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}

	// manifest（schema v1 冻结字段）。
	m := snapshot.Manifest{
		SchemaVersion:   1,
		LastSnapshotAt:  "2026-11-29T03:30:00Z",
		ServerVersion:   "0.1.0-test",
		CoveredUntilSeq: 1,
		ObjectCount:     1,
		VersionCount:    1,
		TotalBytes:      int64(len(content)),
		Objects: []snapshot.ManifestObject{{
			ObjectID:         "obj_cli1",
			LogicalPath:      "/Drill/cli.txt",
			Name:             "cli.txt",
			CurrentVersionID: "ver_cli1",
			Versions: []snapshot.ManifestVersion{{
				VersionID:      "ver_cli1",
				StorageKey:     storageKey,
				Size:           int64(len(content)),
				ContentHash:    hash,
				CheckpointKind: "recent",
				Pinned:         false,
				CreatedAt:      "2026-11-29T03:30:00Z",
			}},
		}},
	}
	body, err := json.MarshalIndent(&m, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "manifest.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}

	// 成功 run 记录：恢复定位元数据库的口径来源。
	rec := snapshot.RunRecord{
		Status:       "success",
		StartedAt:    "2026-11-29T03:30:00Z",
		DBFile:       "archivesync-20261129T033000.db",
		ObjectCount:  1,
		VersionCount: 1,
	}
	body, err = json.MarshalIndent(&rec, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(destDir, "runs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "runs", "20261129T033000.json"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	return destDir, storageKey, content
}

// TestParseRestoreFromSnapshotArgs 命令行形态分格测试：设计冻结的
// 「位置参数在前」与惯用的「旗标在前」都必须可用。
func TestParseRestoreFromSnapshotArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantDest string
		wantData string
		wantFoce bool
		wantErr  string // 非空 = 期望报错且消息包含该片段
	}{
		{
			name:     "设计冻结写法：副本目录在前",
			args:     []string{"/dest", "-data-dir", "/data"},
			wantDest: "/dest",
			wantData: "/data",
		},
		{
			name:     "旗标在前也接受",
			args:     []string{"-data-dir", "/data", "/dest"},
			wantDest: "/dest",
			wantData: "/data",
		},
		{
			name:     "等号写法",
			args:     []string{"/dest", "-data-dir=/data"},
			wantDest: "/dest",
			wantData: "/data",
		},
		{
			name:     "双横线写法",
			args:     []string{"/dest", "--data-dir", "/data"},
			wantDest: "/dest",
			wantData: "/data",
		},
		{
			name:     "force 旗标",
			args:     []string{"-force", "/dest", "-data-dir", "/data"},
			wantDest: "/dest",
			wantData: "/data",
			wantFoce: true,
		},
		{
			name:    "缺 -data-dir",
			args:    []string{"/dest"},
			wantErr: "data_dir",
		},
		{
			name:    "缺副本目录",
			args:    []string{"-data-dir", "/data"},
			wantErr: "第二副本目录",
		},
		{
			name:    "多余位置参数",
			args:    []string{"/dest", "/another", "-data-dir", "/data"},
			wantErr: "需要 1 个第二副本目录参数",
		},
		{
			name:    "未知旗标",
			args:    []string{"/dest", "-data-dir", "/data", "-nope"},
			wantErr: "-nope",
		},
		{
			name:    "-data-dir 缺值",
			args:    []string{"/dest", "-data-dir"},
			wantErr: "flag needs an argument",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			opts, err := parseRestoreFromSnapshotArgs(tt.args, io.Discard)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("期望错误（含 %q），得到 %+v", tt.wantErr, opts)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("错误消息应包含 %q，实际: %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("解析失败: %v", err)
			}
			if opts.DestDir != tt.wantDest || opts.DataDir != tt.wantData {
				t.Errorf("DestDir/DataDir = %q/%q，期望 %q/%q", opts.DestDir, opts.DataDir, tt.wantDest, tt.wantData)
			}
			if opts.Force != tt.wantFoce {
				t.Errorf("Force = %v，期望 %v", opts.Force, tt.wantFoce)
			}
		})
	}
}

// TestRestoreFromSnapshotHelp -h 打印帮助（含恢复语义边界）并以成功退出。
func TestRestoreFromSnapshotHelp(t *testing.T) {
	var buf bytes.Buffer
	if err := runRestoreFromSnapshot([]string{"-h"}, &buf); err != nil {
		t.Fatalf("-h 应以成功退出，得到错误: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"restore-from-snapshot", "-data-dir", "-force", "恢复语义边界", "重新配对", "不能同时运行"} {
		if !strings.Contains(out, want) {
			t.Errorf("帮助文本应包含 %q", want)
		}
	}
}

// TestRunRestoreFromSnapshotEndToEnd 走真实 CLI 函数：解析参数 → 恢复 →
// 摘要输出 → 目标目录逐文件与元数据库可查。
func TestRunRestoreFromSnapshotEndToEnd(t *testing.T) {
	dest, key, content := buildRestoreFixture(t)
	dataDir := filepath.Join(t.TempDir(), "restored")

	var buf bytes.Buffer
	if err := runRestoreFromSnapshot([]string{dest, "-data-dir", dataDir}, &buf); err != nil {
		t.Fatalf("恢复失败: %v", err)
	}
	out := buf.String()
	for _, want := range []string{"恢复完成（已校验）", "对象数: 1", "版本数: 1", "archivesync-20261129T033000.db", "healthz", "重新配对"} {
		if !strings.Contains(out, want) {
			t.Errorf("恢复摘要应包含 %q，实际输出:\n%s", want, out)
		}
	}

	// 目标目录逐文件对账。
	p := filepath.Join(dataDir, filepath.FromSlash(key))
	body, err := os.ReadFile(p)
	if err != nil || string(body) != content {
		t.Errorf("恢复出的对象文件不符: %v %q", err, body)
	}
	if res := quickCheckCLI(t, filepath.Join(dataDir, metadata.DBFileName)); res != "ok" {
		t.Errorf("恢复库 quick_check = %s", res)
	}
}

// TestDispatchSubcommand 子命令分发：本卡命令被接管，未知命令继续走服务启动。
func TestDispatchSubcommand(t *testing.T) {
	handled, err := dispatchSubcommand([]string{"restore-from-snapshot", "-h"})
	if !handled || err != nil {
		t.Errorf("restore-from-snapshot 应被接管且 -h 成功: handled=%v err=%v", handled, err)
	}

	// 坏参数也被接管（错误返回给调用方决定退出码），不能落回服务启动路径。
	handled, err = dispatchSubcommand([]string{"restore-from-snapshot"})
	if !handled || err == nil {
		t.Errorf("缺参数应报错且仍被接管: handled=%v err=%v", handled, err)
	}

	if handled, _ := dispatchSubcommand(nil); handled {
		t.Error("无参数不应被接管")
	}
	if handled, _ := dispatchSubcommand([]string{"serve-someday"}); handled {
		t.Error("未知命令不应被接管")
	}
}

// quickCheckCLI 对指定 DB 文件跑 PRAGMA quick_check。
func quickCheckCLI(t *testing.T, path string) string {
	t.Helper()
	d, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+"?mode=ro")
	if err != nil {
		t.Fatalf("打开 DB 失败: %v", err)
	}
	defer d.Close()
	var res string
	if err := d.QueryRow("PRAGMA quick_check").Scan(&res); err != nil {
		t.Fatalf("PRAGMA quick_check 失败: %v", err)
	}
	return res
}
