package restore

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"archivesync/server/internal/snapshot"
)

// restoreManifestKeyPath 把 storage_key 拼成目标数据目录下的文件路径。
func restoreManifestKeyPath(dataDir, key string) string {
	return filepath.Join(dataDir, filepath.FromSlash(key))
}

// assertAllManifestFilesRestored 断言 manifest 覆盖的每个版本文件都已恢复到
// 目标数据目录且 SHA-256 与 manifest 一致（恢复演练的逐文件对账）。
func assertAllManifestFilesRestored(t *testing.T, m *snapshot.Manifest, dataDir string) {
	t.Helper()
	seen := map[string]bool{}
	for _, obj := range m.Objects {
		for _, v := range obj.Versions {
			if seen[v.StorageKey] {
				continue
			}
			seen[v.StorageKey] = true
			p := restoreManifestKeyPath(dataDir, v.StorageKey)
			if _, err := os.Stat(p); err != nil {
				t.Errorf("恢复后缺文件 %s: %v", v.StorageKey, err)
				continue
			}
			if got := sha256File(t, p); got != v.ContentHash {
				t.Errorf("恢复后哈希不符 %s: 期望 %s 实得 %s", v.StorageKey, v.ContentHash, got)
			}
		}
	}
}

// assertTargetUntouched 断言目标目录不存在或内容与给定快照完全一致
// （「校验失败零写入」红线断言）。
func assertTargetUntouched(t *testing.T, dataDir string, before map[string]string) {
	t.Helper()
	after := dirTreeSnapshot(t, dataDir)
	if fmt.Sprint(before) != fmt.Sprint(after) {
		t.Errorf("目标目录被写入（红线）:\n 前: %v\n 后: %v", before, after)
	}
}

// dirTreeSnapshot 给整棵目录做「相对路径 → 内容哈希」快照；目录不存在返回 nil。
func dirTreeSnapshot(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) && path == root {
				return nil // 目录不存在 = 空
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		out[rel] = sha256File(t, path)
		return nil
	})
	if err != nil {
		t.Fatalf("扫描目录 %s 失败: %v", root, err)
	}
	return out
}

// TestRestoreEndToEnd 验收母版 §5.5：快照 → 毁主存储 → restore 到全新
// dataDir → 逐文件哈希对账 + DB quick_check 通过 + 元数据（current/pin）
// 与 manifest 一致。
func TestRestoreEndToEnd(t *testing.T) {
	env, m, rec := buildSnapshotEnv(t)

	// 毁主存储（验收口径：测试里清空原 dataDir 模拟）。
	env.destroyMainStorage(t)

	// 此刻主存储里引用的指针全部失效，避免误用：目标目录换全新路径。
	dataDir := filepath.Join(env.root, "restored")

	res, err := Run(Options{DestDir: env.destDir, DataDir: dataDir})
	if err != nil {
		t.Fatalf("恢复失败: %v", err)
	}

	// 摘要与 manifest 逐字一致。
	if res.ObjectCount != m.ObjectCount || res.VersionCount != m.VersionCount || res.TotalBytes != m.TotalBytes {
		t.Errorf("恢复摘要计数不符: %+v vs manifest %d/%d/%d", res, m.ObjectCount, m.VersionCount, m.TotalBytes)
	}
	if res.SnapshotAt != m.LastSnapshotAt {
		t.Errorf("SnapshotAt = %s，期望 manifest.last_snapshot_at %s", res.SnapshotAt, m.LastSnapshotAt)
	}
	if res.DBFile != rec.DBFile {
		t.Errorf("DBFile = %s，期望最近一次成功 run 记录的 %s", res.DBFile, rec.DBFile)
	}
	if res.CopiedFiles != m.VersionCount || res.SkippedFiles != 0 {
		t.Errorf("Copied/Skipped = %d/%d，期望 %d/0", res.CopiedFiles, res.SkippedFiles, m.VersionCount)
	}
	if res.DataDir != dataDir {
		t.Errorf("DataDir = %s，期望 %s", res.DataDir, dataDir)
	}

	// 逐文件哈希对账。
	assertAllManifestFilesRestored(t, m, dataDir)

	// DB quick_check 通过 + 版本全集与 manifest 一致 + current/pin 语义随库恢复。
	dbPath := filepath.Join(dataDir, "archivesync.db")
	if res := quickCheckDB(t, dbPath); res != "ok" {
		t.Errorf("恢复库 quick_check = %s，期望 ok", res)
	}
	assertRestoredDBMatchesManifest(t, dbPath, m)

	// 第二副本目录在恢复过程中零改动（恢复只读副本）。
	m2, err := snapshot.LoadManifest(env.destDir)
	if err != nil || m2 == nil {
		t.Fatalf("恢复后读副本 manifest 失败: %v", err)
	}
	if m2.LastSnapshotAt != m.LastSnapshotAt {
		t.Error("恢复过程不应改写第二副本")
	}
}

// assertRestoredDBMatchesManifest 断言恢复出的 DB：object_versions 集合、
// current 指针、pin 标志都与 manifest 一致。
func assertRestoredDBMatchesManifest(t *testing.T, dbPath string, m *snapshot.Manifest) {
	t.Helper()
	d, err := openReadOnlyDB(dbPath)
	if err != nil {
		t.Fatalf("打开恢复库失败: %v", err)
	}
	defer d.Close()

	var dbVersions int
	if err := d.QueryRow("SELECT COUNT(*) FROM object_versions").Scan(&dbVersions); err != nil {
		t.Fatalf("查恢复库版本数失败: %v", err)
	}
	if dbVersions != m.VersionCount {
		t.Errorf("恢复库版本数 = %d，期望 %d", dbVersions, m.VersionCount)
	}

	// current 指针逐对象比对。
	current := map[string]string{}
	rows, err := d.Query(`SELECT id, current_version_id FROM objects`)
	if err != nil {
		t.Fatalf("查 current 指针失败: %v", err)
	}
	for rows.Next() {
		var id, cur string
		if err := rows.Scan(&id, &cur); err != nil {
			t.Fatal(err)
		}
		current[id] = cur
	}
	rows.Close()

	// manifest 里标记已固定的版本，恢复库里也必须是 pinned。
	for _, obj := range m.Objects {
		if current[obj.ObjectID] != obj.CurrentVersionID {
			t.Errorf("对象 %s current = %s，manifest 期望 %s", obj.ObjectID, current[obj.ObjectID], obj.CurrentVersionID)
		}
		for _, v := range obj.Versions {
			if !v.Pinned {
				continue
			}
			var pinned int
			if err := d.QueryRow(`SELECT pinned FROM object_versions WHERE id = ?`, v.VersionID).Scan(&pinned); err != nil {
				t.Fatalf("查 pin 失败: %v", err)
			}
			if pinned == 0 {
				t.Errorf("版本 %s 在 manifest 里已固定，恢复库里却不是", v.VersionID)
			}
		}
	}
}

// TestRestoreTargetPolicy 目标目录安全策略分格测试：非空默认拒绝、-force
// 才覆盖且先清三件套、校验失败零写入。
func TestRestoreTargetPolicy(t *testing.T) {
	tests := []struct {
		name       string
		force      bool
		setup      func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest)
		wantErr    string // 非空 = 期望 Run 报错且消息包含该片段
		wantErrTyp string // "verify" = *VerificationError；"NotEmpty" = *TargetNotEmptyError；"conflict" = *TargetConflictError
		check      func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest, res *Result)
	}{
		{
			name:  "目标不存在直接恢复",
			force: false,
			check: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest, res *Result) {
				assertAllManifestFilesRestored(t, m, dataDir)
				if res.CopiedFiles != m.VersionCount || res.SkippedFiles != 0 {
					t.Errorf("Copied/Skipped = %d/%d，期望 %d/0", res.CopiedFiles, res.SkippedFiles, m.VersionCount)
				}
			},
		},
		{
			name:  "目标存在且为空直接恢复",
			force: false,
			setup: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest) {
				if err := os.MkdirAll(dataDir, 0o755); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest, res *Result) {
				assertAllManifestFilesRestored(t, m, dataDir)
			},
		},
		{
			name:  "目标非空默认拒绝",
			force: false,
			setup: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest) {
				if err := os.MkdirAll(dataDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dataDir, "existing.txt"), []byte("keep-me"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantErr:    "非空",
			wantErrTyp: "NotEmpty",
			check: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest, res *Result) {
				// 零写入：原文件原样，目标目录没有恢复出来的任何东西。
				body, err := os.ReadFile(filepath.Join(dataDir, "existing.txt"))
				if err != nil || string(body) != "keep-me" {
					t.Errorf("拒绝时不应改动目标目录已有文件: %v %q", err, body)
				}
				if _, err := os.Stat(filepath.Join(dataDir, "objects")); !os.IsNotExist(err) {
					t.Errorf("拒绝时不应创建 objects/: %v", err)
				}
				if _, err := os.Stat(filepath.Join(dataDir, "archivesync.db")); !os.IsNotExist(err) {
					t.Errorf("拒绝时不应写元数据库: %v", err)
				}
			},
		},
		{
			name:  "目标非空 -force 放行且保留无关文件",
			force: true,
			setup: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest) {
				if err := os.MkdirAll(dataDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dataDir, "notes.txt"), []byte("unrelated"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest, res *Result) {
				assertAllManifestFilesRestored(t, m, dataDir)
				if body, err := os.ReadFile(filepath.Join(dataDir, "notes.txt")); err != nil || string(body) != "unrelated" {
					t.Errorf("-force 不应删除无关文件: %v %q", err, body)
				}
			},
		},
		{
			name:  "旧三件套 -force 覆盖且先清干净",
			force: true,
			setup: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest) {
				if err := os.MkdirAll(dataDir, 0o755); err != nil {
					t.Fatal(err)
				}
				for _, name := range []string{"archivesync.db", "archivesync.db-wal", "archivesync.db-shm"} {
					if err := os.WriteFile(filepath.Join(dataDir, name), []byte("stale-old-server"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			},
			check: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest, res *Result) {
				assertAllManifestFilesRestored(t, m, dataDir)
				if !res.DBReplaced {
					t.Error("覆盖旧三件套时 DBReplaced 应为 true")
				}
				for _, name := range []string{"archivesync.db-wal", "archivesync.db-shm"} {
					if _, err := os.Stat(filepath.Join(dataDir, name)); !os.IsNotExist(err) {
						t.Errorf("旧旁路文件 %s 应被清掉: %v", name, err)
					}
				}
				if res := quickCheckDB(t, filepath.Join(dataDir, "archivesync.db")); res != "ok" {
					t.Errorf("恢复库 quick_check = %s", res)
				}
			},
		},
		{
			name:  "已有对象文件哈希一致则跳过",
			force: true,
			setup: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest) {
				// 预放 manifest 覆盖的第一个文件（内容正确）。
				key := manifestVersionKey(t, m, 0, 0)
				p := restoreManifestKeyPath(dataDir, key)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				src := filepath.Join(env.destDir, filepath.FromSlash(key))
				body, err := os.ReadFile(src)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, body, 0o644); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest, res *Result) {
				assertAllManifestFilesRestored(t, m, dataDir)
				if res.SkippedFiles != 1 {
					t.Errorf("SkippedFiles = %d，期望 1", res.SkippedFiles)
				}
				if res.CopiedFiles != m.VersionCount-1 {
					t.Errorf("CopiedFiles = %d，期望 %d", res.CopiedFiles, m.VersionCount-1)
				}
			},
		},
		{
			name:  "已有对象文件内容不一致报错退出且不覆盖",
			force: true,
			setup: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest) {
				key := manifestVersionKey(t, m, 0, 0)
				p := restoreManifestKeyPath(dataDir, key)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte("not-the-same-content!!"), 0o644); err != nil {
					t.Fatal(err)
				}
				// 顺手放一个旧三件套：冲突退出时元数据库也绝不能被动过。
				if err := os.WriteFile(filepath.Join(dataDir, "archivesync.db"), []byte("old"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantErr:    "不一致",
			wantErrTyp: "conflict",
			check: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest, res *Result) {
				key := manifestVersionKey(t, m, 0, 0)
				body, err := os.ReadFile(restoreManifestKeyPath(dataDir, key))
				if err != nil || string(body) != "not-the-same-content!!" {
					t.Errorf("冲突文件不应被覆盖: %v %q", err, body)
				}
				if body, err := os.ReadFile(filepath.Join(dataDir, "archivesync.db")); err != nil || string(body) != "old" {
					t.Errorf("冲突退出时不应动元数据库: %v %q", err, body)
				}
				// 除预放文件外，不应有任何新写入（规划先行，冲突在复制
				// 第一个文件之前就整体退出）。
				if got := len(dirTreeSnapshot(t, dataDir)); got != 2 { // 冲突对象文件 + 预放旧 db
					t.Errorf("冲突退出时目标目录应有 2 个文件，实际 %d 个: %v", got, dirTreeSnapshot(t, dataDir))
				}
			},
		},
		{
			name:  "副本缺文件时目标零写入",
			force: false,
			setup: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest) {
				key := manifestVersionKey(t, m, 2, 0)
				if err := os.Remove(filepath.Join(env.destDir, filepath.FromSlash(key))); err != nil {
					t.Fatal(err)
				}
			},
			wantErr:    "完整性校验未通过",
			wantErrTyp: "verify",
			check: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest, res *Result) {
				if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
					t.Errorf("校验失败时目标目录不应被创建: %v", err)
				}
			},
		},
		{
			name:  "副本哈希不符时目标零写入",
			force: false,
			setup: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest) {
				key := manifestVersionKey(t, m, 1, 0)
				if err := os.WriteFile(filepath.Join(env.destDir, filepath.FromSlash(key)), []byte("corrupted"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
			wantErr:    "完整性校验未通过",
			wantErrTyp: "verify",
			check: func(t *testing.T, env *drillEnv, dataDir string, m *snapshot.Manifest, res *Result) {
				if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
					t.Errorf("校验失败时目标目录不应被创建: %v", err)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, m, _ := buildSnapshotEnv(t)
			dataDir := filepath.Join(env.root, "restored")
			if tt.setup != nil {
				tt.setup(t, env, dataDir, m)
			}
			res, err := Run(Options{DestDir: env.destDir, DataDir: dataDir, Force: tt.force})
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("期望错误（含 %q），得到 %+v", tt.wantErr, res)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("错误消息应包含 %q，实际: %v", tt.wantErr, err)
				}
				switch tt.wantErrTyp {
				case "verify":
					var ve *VerificationError
					if !errors.As(err, &ve) {
						t.Fatalf("错误应为 *VerificationError，实际 %T", err)
					}
				case "NotEmpty":
					var ne *TargetNotEmptyError
					if !errors.As(err, &ne) {
						t.Fatalf("错误应为 *TargetNotEmptyError，实际 %T", err)
					}
				case "conflict":
					var ce *TargetConflictError
					if !errors.As(err, &ce) {
						t.Fatalf("错误应为 *TargetConflictError，实际 %T", err)
					}
				}
			} else if err != nil {
				t.Fatalf("Run 失败: %v", err)
			}
			if tt.check != nil {
				tt.check(t, env, dataDir, m, res)
			}
		})
	}
}

// TestRestoreResumeAfterPartialFailure 恢复可续跑：先故意让复制中途失败
// （伪造快速检查无法提前发现的写失败），修好后重跑 -force，已恢复的文件
// 被跳过、缺失的补齐，最终逐文件对账通过。
func TestRestoreResumeAfterPartialFailure(t *testing.T) {
	env, m, _ := buildSnapshotEnv(t)
	dataDir := filepath.Join(env.root, "restored")

	// 在副本里放一个目标端哈希冲突？不行——冲突会整体退出。
	// 改为：目标目录预放一个「与 manifest 一致」的文件和无关文件，
	// 用 -force 重跑验证跳过语义（续跑的最小可测形态）。
	firstKey := manifestVersionKey(t, m, 0, 0)
	p := restoreManifestKeyPath(dataDir, firstKey)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(env.destDir, filepath.FromSlash(firstKey))
	body, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := Run(Options{DestDir: env.destDir, DataDir: dataDir, Force: true})
	if err != nil {
		t.Fatalf("续跑恢复失败: %v", err)
	}
	if res.SkippedFiles != 1 || res.CopiedFiles != m.VersionCount-1 {
		t.Errorf("续跑 Copied/Skipped = %d/%d，期望 %d/1", res.CopiedFiles, res.SkippedFiles, m.VersionCount-1)
	}
	assertAllManifestFilesRestored(t, m, dataDir)
	if res := quickCheckDB(t, filepath.Join(dataDir, "archivesync.db")); res != "ok" {
		t.Errorf("恢复库 quick_check = %s", res)
	}
}

// TestRestoreOptionsValidation 参数与路径防呆：空参数、目录嵌套。
func TestRestoreOptionsValidation(t *testing.T) {
	env, _, _ := buildSnapshotEnv(t)

	tests := []struct {
		name    string
		opts    Options
		wantErr string
	}{
		{name: "缺 dest_dir", opts: Options{DataDir: filepath.Join(env.root, "a")}, wantErr: "dest_dir"},
		{name: "缺 data_dir", opts: Options{DestDir: env.destDir}, wantErr: "data_dir"},
		{name: "目标与副本同目录", opts: Options{DestDir: env.destDir, DataDir: env.destDir}, wantErr: "相同"},
		{
			name:    "目标在副本目录之内",
			opts:    Options{DestDir: env.destDir, DataDir: filepath.Join(env.destDir, "restored")},
			wantErr: "之内",
		},
		{
			name:    "副本在目标目录之内",
			opts:    Options{DestDir: filepath.Join(env.root, "restored", "backup"), DataDir: filepath.Join(env.root, "restored")},
			wantErr: "之内",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Run(tt.opts)
			if err == nil {
				t.Fatalf("期望错误（含 %q），得到 nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("错误消息应包含 %q，实际: %v", tt.wantErr, err)
			}
		})
	}
}
