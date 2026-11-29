package restore

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"archivesync/server/internal/metadata"
	"archivesync/server/internal/snapshot"
)

// buildSnapshotEnv 造一套标准演练输入：3 个对象 4 个版本（含 1 个手动固定
// 版本），并用快照引擎产出真实第二副本。
func buildSnapshotEnv(t *testing.T) (*drillEnv, *snapshot.Manifest, *snapshot.RunRecord) {
	t.Helper()
	env := newDrillEnv(t)
	ctx := context.Background()
	v1 := env.upload(t, "obj_save01", "/GameSaves/Sim/save01.dat", "save01-v1-content")
	env.upload(t, "obj_save01", "/GameSaves/Sim/save01.dat", "save01-v2-content")
	if _, err := env.db.PinVersion(ctx, metadata.DefaultUserID, v1.ID, true, nil, "", time.Now()); err != nil {
		t.Fatalf("PinVersion 失败: %v", err)
	}
	env.upload(t, "obj_save02", "/GameSaves/Sim/save02.dat", "save02-v1-content")
	env.upload(t, "obj_save03", "/Other/notes.txt", "notes-v1-content")
	m, rec := env.runSnapshot(t)
	return env, m, rec
}

// TestVerifyAudit 第一阶段完整性校验的分格测试：全过 / 缺文件 / 哈希不符 /
// 两者并存各自清单正确；manifest 层面的结构性问题直接报错。
func TestVerifyAudit(t *testing.T) {
	tests := []struct {
		name             string
		mutate           func(t *testing.T, env *drillEnv, m *snapshot.Manifest)
		wantErr          string // 非空 = 期望 Verify 返回 error 且消息包含该片段
		wantOK           bool
		wantMissing      []string
		wantMismatchKeys []string
	}{
		{
			name:   "完整副本全过",
			wantOK: true,
		},
		{
			name: "缺失一个版本文件",
			mutate: func(t *testing.T, env *drillEnv, m *snapshot.Manifest) {
				key := manifestVersionKey(t, m, 2, 0)
				if err := os.Remove(filepath.Join(env.destDir, filepath.FromSlash(key))); err != nil {
					t.Fatalf("删除副本文件失败: %v", err)
				}
			},
			wantMissing: nil, // 运行时填 manifestVersionKey(2,0)
		},
		{
			name: "一个文件哈希不符",
			mutate: func(t *testing.T, env *drillEnv, m *snapshot.Manifest) {
				key := manifestVersionKey(t, m, 0, 0)
				p := filepath.Join(env.destDir, filepath.FromSlash(key))
				// 等长篡改，让哈希对账成为唯一能拦住它的检查。
				body, err := os.ReadFile(p)
				if err != nil {
					t.Fatalf("读副本文件失败: %v", err)
				}
				tampered := make([]byte, len(body))
				for i := range tampered {
					tampered[i] = 'X'
				}
				if err := os.WriteFile(p, tampered, 0o644); err != nil {
					t.Fatalf("篡改副本文件失败: %v", err)
				}
			},
			wantMismatchKeys: nil, // 运行时填 manifestVersionKey(0,0)
		},
		{
			name: "缺失与哈希不符并存",
			mutate: func(t *testing.T, env *drillEnv, m *snapshot.Manifest) {
				missing := manifestVersionKey(t, m, 2, 0)
				if err := os.Remove(filepath.Join(env.destDir, filepath.FromSlash(missing))); err != nil {
					t.Fatalf("删除副本文件失败: %v", err)
				}
				bad := manifestVersionKey(t, m, 1, 0)
				p := filepath.Join(env.destDir, filepath.FromSlash(bad))
				if err := os.WriteFile(p, []byte("corrupted-content"), 0o644); err != nil {
					t.Fatalf("篡改副本文件失败: %v", err)
				}
			},
			wantMissing:      nil,
			wantMismatchKeys: nil,
		},
		{
			name: "manifest 缺失",
			mutate: func(t *testing.T, env *drillEnv, m *snapshot.Manifest) {
				if err := os.Remove(filepath.Join(env.destDir, "manifest.json")); err != nil {
					t.Fatalf("删除 manifest 失败: %v", err)
				}
			},
			wantErr: "manifest.json",
		},
		{
			name: "manifest 损坏",
			mutate: func(t *testing.T, env *drillEnv, m *snapshot.Manifest) {
				if err := os.WriteFile(filepath.Join(env.destDir, "manifest.json"), []byte("{not-json"), 0o644); err != nil {
					t.Fatalf("写损坏 manifest 失败: %v", err)
				}
			},
			wantErr: "manifest",
		},
		{
			name: "manifest 版本不支持",
			mutate: func(t *testing.T, env *drillEnv, m *snapshot.Manifest) {
				if err := os.WriteFile(filepath.Join(env.destDir, "manifest.json"),
					[]byte(`{"manifest_version": 99}`), 0o644); err != nil {
					t.Fatalf("写未知版本 manifest 失败: %v", err)
				}
			},
			wantErr: "manifest_version",
		},
		{
			name: "manifest 含路径穿越 storage_key",
			mutate: func(t *testing.T, env *drillEnv, m *snapshot.Manifest) {
				evil := `{"manifest_version":1,"objects":[{"object_id":"obj_evil","logical_path":"/x","name":"x",
					"current_version_id":"ver_a","versions":[{"version_id":"ver_a",
					"storage_key":"objects/../../outside","size":1,"content_hash":"00",
					"checkpoint_kind":"recent","pinned":false,"created_at":"2026-11-29T00:00:00Z"}]}]}`
				if err := os.WriteFile(filepath.Join(env.destDir, "manifest.json"), []byte(evil), 0o644); err != nil {
					t.Fatalf("写恶意 manifest 失败: %v", err)
				}
			},
			wantErr: "storage_key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, m, _ := buildSnapshotEnv(t)
			if tt.mutate != nil {
				tt.mutate(t, env, m)
			}
			// 运行时填充动态期望（依赖具体 storage_key）。
			wantMissing := tt.wantMissing
			wantMismatch := tt.wantMismatchKeys
			switch tt.name {
			case "缺失一个版本文件":
				wantMissing = []string{manifestVersionKey(t, m, 2, 0)}
			case "一个文件哈希不符":
				wantMismatch = []string{manifestVersionKey(t, m, 0, 0)}
			case "缺失与哈希不符并存":
				wantMissing = []string{manifestVersionKey(t, m, 2, 0)}
				wantMismatch = []string{manifestVersionKey(t, m, 1, 0)}
			}

			rep, err := Verify(env.destDir)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("期望结构性错误（含 %q），得到 nil（报告 %+v）", tt.wantErr, rep)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("错误消息应包含 %q，实际: %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Verify 失败: %v", err)
			}
			if rep.OK() != tt.wantOK {
				t.Errorf("OK() = %v，期望 %v（缺失 %v，不符 %v）", rep.OK(), tt.wantOK, rep.Missing, rep.HashMismatch)
			}
			sort.Strings(wantMissing)
			sort.Strings(rep.Missing)
			if strings.Join(rep.Missing, "|") != strings.Join(wantMissing, "|") {
				t.Errorf("缺失清单 = %v，期望 %v", rep.Missing, wantMissing)
			}
			var gotMismatch []string
			for _, mm := range rep.HashMismatch {
				gotMismatch = append(gotMismatch, mm.StorageKey)
			}
			sort.Strings(wantMismatch)
			sort.Strings(gotMismatch)
			if strings.Join(gotMismatch, "|") != strings.Join(wantMismatch, "|") {
				t.Errorf("哈希不符清单 = %v，期望 %v", gotMismatch, wantMismatch)
			}

			// 全过时分格字段与 manifest 计数逐字一致；清单无重复项。
			if tt.wantOK {
				if rep.ObjectCount != m.ObjectCount || rep.VersionCount != m.VersionCount || rep.TotalBytes != m.TotalBytes {
					t.Errorf("报告计数与 manifest 不符: %+v vs manifest %d/%d/%d",
						rep, m.ObjectCount, m.VersionCount, m.TotalBytes)
				}
				if rep.CheckedFiles != m.VersionCount {
					t.Errorf("CheckedFiles = %d，期望 %d", rep.CheckedFiles, m.VersionCount)
				}
			}
			// 哈希不符条目必须带期望/实得哈希，缺失条目不带。
			for _, mm := range rep.HashMismatch {
				if mm.Want == "" || mm.Got == "" || mm.Want == mm.Got {
					t.Errorf("哈希不符条目字段不完整: %+v", mm)
				}
			}
		})
	}
}

// TestVerifyHashMismatchCarriesHashes 篡改场景里实得哈希必须是篡改内容的哈希。
func TestVerifyHashMismatchCarriesHashes(t *testing.T) {
	env, m, _ := buildSnapshotEnv(t)
	key := manifestVersionKey(t, m, 0, 1)
	p := filepath.Join(env.destDir, filepath.FromSlash(key))
	if err := os.WriteFile(p, []byte("totally-different"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := Verify(env.destDir)
	if err != nil {
		t.Fatal(err)
	}
	if rep.OK() {
		t.Fatal("篡改后校验应不通过")
	}
	if len(rep.HashMismatch) != 1 {
		t.Fatalf("哈希不符清单 = %d 条，期望 1 条", len(rep.HashMismatch))
	}
	mm := rep.HashMismatch[0]
	if mm.StorageKey != key {
		t.Errorf("不符条目 storage_key = %s，期望 %s", mm.StorageKey, key)
	}
	if mm.Got != hashOf("totally-different") {
		t.Errorf("实得哈希 = %s，期望篡改内容哈希 %s", mm.Got, hashOf("totally-different"))
	}
}

// TestLocateDBSnapshot 定位口径（移交口径）：最近一次成功 run 记录引用的
// db_file，而不是 db/ 目录里最新的文件；失败记录不参与。
func TestLocateDBSnapshot(t *testing.T) {
	tests := []struct {
		name        string
		mutate      func(t *testing.T, env *drillEnv, rec *snapshot.RunRecord)
		wantErr     string // 非空 = 期望报错且消息包含该片段
		wantDBFile  func(rec *snapshot.RunRecord) string
		wantFromRun bool
	}{
		{
			name:        "成功记录优先",
			wantDBFile:  func(rec *snapshot.RunRecord) string { return rec.DBFile },
			wantFromRun: true,
		},
		{
			name: "更晚的失败记录不参与定位",
			mutate: func(t *testing.T, env *drillEnv, rec *snapshot.RunRecord) {
				// 时间戳更晚的失败轮：DBFile 为空（引擎失败轮的常态）。
				env.writeRunRecordFile(t, "20991231T000000", &snapshot.RunRecord{Status: "failed", DBFile: ""})
			},
			wantDBFile:  func(rec *snapshot.RunRecord) string { return rec.DBFile },
			wantFromRun: true,
		},
		{
			name: "失败记录即便残留 db_file 也被忽略",
			mutate: func(t *testing.T, env *drillEnv, rec *snapshot.RunRecord) {
				env.writeRunRecordFile(t, "20991231T000001", &snapshot.RunRecord{
					Status: "failed", DBFile: "archivesync-19990101T000000.db",
				})
			},
			wantDBFile:  func(rec *snapshot.RunRecord) string { return rec.DBFile },
			wantFromRun: true,
		},
		{
			name: "成功记录引用的 DB 缺失必须报错",
			mutate: func(t *testing.T, env *drillEnv, rec *snapshot.RunRecord) {
				if err := os.Remove(filepath.Join(env.destDir, "db", rec.DBFile)); err != nil {
					t.Fatalf("删除 DB 快照失败: %v", err)
				}
			},
			wantErr: "DB",
		},
		{
			name: "runs 全部缺失时兜底取 db 目录最新",
			mutate: func(t *testing.T, env *drillEnv, rec *snapshot.RunRecord) {
				if err := os.RemoveAll(filepath.Join(env.destDir, "runs")); err != nil {
					t.Fatalf("删除 runs 目录失败: %v", err)
				}
				// 再造一个名字更晚的合法命名 DB 文件（模拟外部多出的文件）。
				if err := os.WriteFile(filepath.Join(env.destDir, "db", "archivesync-20980101T000000.db"),
					[]byte("junk-not-a-db"), 0o644); err != nil {
					t.Fatalf("伪造 DB 文件失败: %v", err)
				}
			},
			wantDBFile:  func(rec *snapshot.RunRecord) string { return "archivesync-20980101T000000.db" },
			wantFromRun: false,
		},
		{
			name: "runs 与 db 都没有时报错",
			mutate: func(t *testing.T, env *drillEnv, rec *snapshot.RunRecord) {
				if err := os.RemoveAll(filepath.Join(env.destDir, "runs")); err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(filepath.Join(env.destDir, "db")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "DB",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env, _, rec := buildSnapshotEnv(t)
			if tt.mutate != nil {
				tt.mutate(t, env, rec)
			}

			got, fromRun, err := locateDBSnapshot(env.destDir)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("期望错误（含 %q），得到 %s", tt.wantErr, got)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("错误消息应包含 %q，实际: %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("locateDBSnapshot 失败: %v", err)
			}
			if want := tt.wantDBFile(rec); got != want {
				t.Errorf("定位 DB = %s，期望 %s", got, want)
			}
			if fromRun != tt.wantFromRun {
				t.Errorf("fromRunRecord = %v，期望 %v", fromRun, tt.wantFromRun)
			}
		})
	}
}

// TestQuickCheckDBFile quick_check 门禁：好库通过，坏库拒绝。
func TestQuickCheckDBFile(t *testing.T) {
	env, _, rec := buildSnapshotEnv(t)
	good := filepath.Join(env.destDir, "db", rec.DBFile)
	if err := quickCheckDBFile(good); err != nil {
		t.Errorf("合法 DB 快照应通过 quick_check: %v", err)
	}

	bad := filepath.Join(env.root, "corrupt.db")
	if err := os.WriteFile(bad, []byte("this is not a sqlite database at all"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := quickCheckDBFile(bad); err == nil {
		t.Error("损坏文件应被 quick_check 拒绝")
	}

	if err := quickCheckDBFile(filepath.Join(env.root, "no-such-file.db")); err == nil {
		t.Error("不存在的文件应报错")
	}
}
