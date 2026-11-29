package snapshot

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestPlanRunCleanup 表驱动：runs 保留最新 keep 份（按文件名时间戳降序）。
func TestPlanRunCleanup(t *testing.T) {
	cases := []struct {
		name  string
		names []string
		keep  int
		want  []string
	}{
		{
			name:  "未超限_不删",
			names: []string{"20261129T030000", "20261129T040000"},
			keep:  30,
			want:  nil,
		},
		{
			name: "超限_删最旧",
			names: []string{
				"20261127T030000", "20261128T030000", "20261129T030000",
			},
			keep: 2,
			want: []string{"20261127T030000"},
		},
		{
			name:  "keep 非正_保守不删",
			names: []string{"20261129T030000"},
			keep:  0,
			want:  nil,
		},
		{
			name:  "空目录_不删",
			names: nil,
			keep:  3,
			want:  nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := planRunCleanup(tc.names, tc.keep)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("planRunCleanup = %v，期望 %v", got, tc.want)
			}
		})
	}
}

// TestPlanDBCleanup 表驱动：db 快照清理。
// 规则（engine 头注释详述）：
//   - 名字晚于最近一次成功 run 记录 → 本轮崩溃/失败的孤儿 → 删；
//   - 其余按名字降序保留 keep_db 份，多余删；
//   - 从未成功过 → 全部视为孤儿删（首跑崩溃后不留半个 DB）。
func TestPlanDBCleanup(t *testing.T) {
	cases := []struct {
		name          string
		names         []string
		newestSuccess string
		keepDB        int
		want          []string
	}{
		{
			name: "正常_保留最近 keep_db 份成功 DB",
			names: []string{
				"archivesync-20260101T000000.db", "archivesync-20260102T000000.db",
				"archivesync-20260103T000000.db", "archivesync-20260104T000000.db",
			},
			newestSuccess: "20260104T000000",
			keepDB:        3,
			want:          []string{"archivesync-20260101T000000.db"},
		},
		{
			name:          "崩溃孤儿_晚于最近成功记录_删",
			names:         []string{"archivesync-20260102T000000.db", "archivesync-20260103T090000.db"},
			newestSuccess: "20260103T000000",
			keepDB:        3,
			want:          []string{"archivesync-20260103T090000.db"},
		},
		{
			name:          "从未成功_全部删",
			names:         []string{"archivesync-20260102T000000.db", "archivesync-20260103T000000.db"},
			newestSuccess: "",
			keepDB:        3,
			want:          []string{"archivesync-20260102T000000.db", "archivesync-20260103T000000.db"},
		},
		{
			name:          "同刻 DB 与成功记录_不算孤儿",
			names:         []string{"archivesync-20260103T000000.db"},
			newestSuccess: "20260103T000000",
			keepDB:        3,
			want:          nil,
		},
		{
			name:          "历史 DB 不足 keep_db_一个不删",
			names:         []string{"archivesync-20260102T000000.db"},
			newestSuccess: "20260102T000000",
			keepDB:        3,
			want:          nil,
		},
		{
			name:          "陌生文件名_不动（只清理本工具产物）",
			names:         []string{"archivesync-20260102T000000.db", "README.txt"},
			newestSuccess: "20260102T000000",
			keepDB:        3,
			want:          nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := planDBCleanup(tc.names, tc.newestSuccess, tc.keepDB)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("planDBCleanup = %v，期望 %v", got, tc.want)
			}
		})
	}
}

// TestRunRecordRoundTrip 运行记录写读往返；损坏的记录文件被跳过而不是报错
// （崩溃可能留下半个 JSON，清理与补跑判定不能被它卡死）。
func TestRunRecordRoundTrip(t *testing.T) {
	dir := t.TempDir()
	rec := RunRecord{
		Status:          statusSuccess,
		Trigger:         "schedule",
		StartedAt:       "2026-11-29T03:30:00Z",
		FinishedAt:      "2026-11-29T03:30:02Z",
		DurationMS:      2000,
		ObjectCount:     2,
		VersionCount:    5,
		TotalBytes:      2429,
		CopiedFiles:     5,
		VerifiedFiles:   5,
		DBFile:          "archivesync-20261129T033000.db",
		CoveredUntilSeq: 41,
	}
	if err := writeRunRecord(dir, "20261129T033000", &rec); err != nil {
		t.Fatalf("writeRunRecord 失败: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "runs", "20261129T033000.json")); err != nil {
		t.Fatalf("runs 记录未落盘: %v", err)
	}

	entries, err := ReadRunRecords(dir)
	if err != nil {
		t.Fatalf("ReadRunRecords 失败: %v", err)
	}
	if len(entries) != 1 || entries[0].Name != "20261129T033000" {
		t.Fatalf("ReadRunRecords = %+v", entries)
	}
	if entries[0].Status != statusSuccess || entries[0].CopiedFiles != 5 || entries[0].DBFile != rec.DBFile {
		t.Errorf("往返不一致: %+v", entries[0])
	}

	// 损坏记录被跳过。
	if err := os.WriteFile(filepath.Join(dir, "runs", "bad.json"), []byte("{oops"), 0o644); err != nil {
		t.Fatal(err)
	}
	entries, err = ReadRunRecords(dir)
	if err != nil {
		t.Fatalf("ReadRunRecords 遇到损坏文件不应报错: %v", err)
	}
	if len(entries) != 1 {
		t.Errorf("损坏记录应被跳过，得到 %d 条", len(entries))
	}
}

// TestLastSuccessAt 最近成功快照时刻：runs 记录优先，manifest 兜底。
func TestLastSuccessAt(t *testing.T) {
	t.Run("无任何记录", func(t *testing.T) {
		dir := t.TempDir()
		if _, ok, err := LastSuccessAt(dir); ok || err != nil {
			t.Errorf("期望 (false, nil)，得到 ok=%v err=%v", ok, err)
		}
	})

	t.Run("只有失败记录_视为无成功", func(t *testing.T) {
		dir := t.TempDir()
		rec := &RunRecord{Status: statusFailed, StartedAt: "2026-11-29T03:30:00Z"}
		if err := writeRunRecord(dir, "20261129T033000", rec); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := LastSuccessAt(dir); ok || err != nil {
			t.Errorf("失败记录不算成功快照: ok=%v err=%v", ok, err)
		}
	})

	t.Run("成功记录_返回其开始时刻", func(t *testing.T) {
		dir := t.TempDir()
		rec := &RunRecord{Status: statusSuccess, StartedAt: "2026-11-29T03:30:00Z"}
		if err := writeRunRecord(dir, "20261129T033000", rec); err != nil {
			t.Fatal(err)
		}
		got, ok, err := LastSuccessAt(dir)
		if !ok || err != nil {
			t.Fatalf("期望 ok=true，得到 ok=%v err=%v", ok, err)
		}
		want := time.Date(2026, 11, 29, 3, 30, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Errorf("LastSuccessAt = %v，期望 %v", got, want)
		}
	})

	t.Run("多条记录_取最新", func(t *testing.T) {
		dir := t.TempDir()
		old := &RunRecord{Status: statusSuccess, StartedAt: "2026-11-28T03:30:00Z"}
		new := &RunRecord{Status: statusSuccess, StartedAt: "2026-11-29T09:30:00Z"}
		if err := writeRunRecord(dir, "20261128T033000", old); err != nil {
			t.Fatal(err)
		}
		if err := writeRunRecord(dir, "20261129T093000", new); err != nil {
			t.Fatal(err)
		}
		got, ok, _ := LastSuccessAt(dir)
		if !ok || !got.Equal(time.Date(2026, 11, 29, 9, 30, 0, 0, time.UTC)) {
			t.Errorf("应取最新成功记录，得到 %v ok=%v", got, ok)
		}
	})

	t.Run("无 runs 记录但 manifest 有快照时间_兜底", func(t *testing.T) {
		dir := t.TempDir()
		m := fixtureManifest()
		if err := WriteManifest(dir, m); err != nil {
			t.Fatal(err)
		}
		got, ok, err := LastSuccessAt(dir)
		if !ok || err != nil {
			t.Fatalf("期望走 manifest 兜底 ok=true，得到 ok=%v err=%v", ok, err)
		}
		if want := "2026-11-29T03:30:00Z"; !strings.HasPrefix(got.UTC().Format(time.RFC3339), "2026-11-29T03:30:00") {
			t.Errorf("manifest 兜底时间 = %v，期望 %s", got, want)
		}
	})
}
