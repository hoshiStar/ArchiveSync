package main

// 本文件验证服务端 snapshots 子命令（P1-3.2）：
//
//	snapshots                 列最近快照运行记录（人话表，80 列不折行）
//	snapshots verify <dir>    manifest 全量对账（缺失 / 哈希不符 / 孤儿三类清单）
//
// 渲染与对账都是纯函数（可直接断言）；cmd 层只做参数、读盘与退出语义。

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"archivesync/server/internal/snapshot"
)

// runEntryOf 造一条运行记录（测试辅助）：StartedAt 从记录名（时间戳）推导，
// 保证列表按名排序与按时间展示一致。
func runEntryOf(name, status, trigger, errText string, copied, versions int, total int64) snapshot.RunEntry {
	started := time.Time{}
	if at, err := time.Parse("20060102T150405", name); err == nil {
		started = at
	}
	return snapshot.RunEntry{
		Name: name,
		RunRecord: snapshot.RunRecord{
			Status: status, Trigger: trigger,
			StartedAt: started.Format(time.RFC3339), FinishedAt: started.Add(time.Second).Format(time.RFC3339),
			DurationMS: 1000, CopiedFiles: copied, VerifiedFiles: copied,
			ObjectCount: versions, VersionCount: versions, TotalBytes: total,
			Error: errText,
		},
	}
}

// TestFormatSnapshotsRunsEmpty 空记录的人话文案。
func TestFormatSnapshotsRunsEmpty(t *testing.T) {
	got := formatSnapshotsRuns(nil, 20, time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC))
	if got != "没有快照记录\n" {
		t.Fatalf("空列表输出 = %q", got)
	}
}

// TestFormatSnapshotsRunsRows 最新在前、触发与状态人话化、成功与失败两形态。
func TestFormatSnapshotsRunsRows(t *testing.T) {
	now := time.Date(2026, 11, 29, 10, 0, 30, 0, time.UTC)
	entries := []snapshot.RunEntry{
		runEntryOf("20261128T030000", "success", "schedule", "", 0, 5, 2429),
		runEntryOf("20261129T080000", "failed", "schedule", "snapshot: 1/3 个文件复制失败（下一轮自动补齐），首个: objects/obj_a/ver_b: 打开主存储文件失败", 2, 3, 1200),
		runEntryOf("20261129T095900", "success", "manual", "", 1, 1, 100),
	}
	out := formatSnapshotsRuns(entries, 20, now)
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	// 最新在前：第一条数据（跳过标题、空行、表头）是 09:59 的手动轮。
	if !strings.Contains(lines[3], "手动") {
		t.Fatalf("第一行数据应是最新手动轮: %q", lines[3])
	}
	if !strings.Contains(out, "定时") || !strings.Contains(out, "手动") {
		t.Fatalf("触发方式应人话化: %q", out)
	}
	if !strings.Contains(out, "成功") || !strings.Contains(out, "失败") {
		t.Fatalf("状态应人话化: %q", out)
	}
	if !strings.Contains(out, "覆盖 5 版 · 2.4 KB") {
		t.Fatalf("成功行应带覆盖摘要: %q", out)
	}
	if !strings.Contains(out, "复制失败") {
		t.Fatalf("失败行应带原因摘要: %q", out)
	}
}

// TestFormatSnapshotsRunsLimit 超出 limit 只显示最近 N 条并注明总数。
func TestFormatSnapshotsRunsLimit(t *testing.T) {
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	var entries []snapshot.RunEntry
	for i := 0; i < 5; i++ {
		entries = append(entries, runEntryOf(
			time.Date(2026, 11, 20+i, 3, 0, 0, 0, time.UTC).Format("20060102T150405"),
			"success", "schedule", "", 0, 1, 10))
	}
	out := formatSnapshotsRuns(entries, 2, now)
	if !strings.Contains(out, "共 5 条快照记录（显示最近 2 条）") {
		t.Fatalf("截断时应注明总数与显示数: %q", out)
	}
	if got := strings.Count(out, "\n"); got != 1+1+1+2 { // 标题 + 空行 + 表头 + 2 行数据
		t.Fatalf("应只渲染 2 行数据（换行 %d）: %q", got, out)
	}
	if !strings.Contains(out, "11-24 03:00") { // 最新一条（now 为 UTC，绝对时间按 UTC 渲染）
		t.Fatalf("应包含最新两条中的时间: %q", out)
	}
}

// TestFormatSnapshotsRunsFits80Columns 任何行（含长错误、CJK、未知枚举）不超 80 列。
func TestFormatSnapshotsRunsFits80Columns(t *testing.T) {
	now := time.Date(2026, 11, 29, 10, 0, 0, 0, time.UTC)
	entries := []snapshot.RunEntry{
		runEntryOf("20261129T095900", "success", "manual", "", 9999, 12345, 1<<30),
		runEntryOf("20261129T080000", "failed", "schedule",
			strings.Repeat("快照失败原因很长", 40), 0, 0, 0),
		runEntryOf("20261129T070000", "success", "weird_trigger", "", 1, 1, 1),
		runEntryOf("20261129T060000", "weird_status", "startup", "", 1, 1, 1),
	}
	out := formatSnapshotsRuns(entries, 20, now)
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		if w := displayWidth(line); w > 80 {
			t.Fatalf("输出超 80 列（%d）：%q", w, line)
		}
	}
}

// writeVerifyFixture 造一个第二副本目录：manifest（versions 为 storage_key→内容）+ objects 文件。
func writeVerifyFixture(t *testing.T, versions map[string]string) string {
	t.Helper()
	dest := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dest, "objects"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := &snapshot.Manifest{
		SchemaVersion:   1,
		LastSnapshotAt:  "2026-11-29T03:30:00Z",
		ServerVersion:   "test",
		CoveredUntilSeq: 7,
		ObjectCount:     1,
		VersionCount:    len(versions),
		Objects:         []snapshot.ManifestObject{{ObjectID: "obj_a", LogicalPath: "/Saves/a.dat", Name: "a.dat", CurrentVersionID: "ver_a"}},
	}
	for key, content := range versions {
		sum := sha256.Sum256([]byte(content))
		m.TotalBytes += int64(len(content))
		path := filepath.Join(dest, filepath.FromSlash(key))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		m.Objects[0].Versions = append(m.Objects[0].Versions, snapshot.ManifestVersion{
			VersionID: filepath.Base(key), StorageKey: key,
			Size: int64(len(content)), ContentHash: hex.EncodeToString(sum[:]),
			CreatedAt: "2026-11-29T03:00:00Z",
		})
	}
	if err := snapshot.WriteManifest(dest, m); err != nil {
		t.Fatal(err)
	}
	return dest
}

// TestVerifySnapshotDirAllPass 全部通过：无缺失、无不符、无孤儿。
func TestVerifySnapshotDirAllPass(t *testing.T) {
	dest := writeVerifyFixture(t, map[string]string{
		"objects/obj_a/ver_1": "content-one",
		"objects/obj_a/ver_2": "content-two",
	})
	rep, err := verifySnapshotDir(dest)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Checked != 2 || len(rep.Missing) != 0 || len(rep.Mismatch) != 0 || len(rep.Orphans) != 0 {
		t.Fatalf("对账结果不符: %+v", rep)
	}
	out := formatSnapshotVerifyReport(rep)
	if !strings.Contains(out, "对账通过: 2 个版本逐一存在且 SHA-256 已校验") {
		t.Fatalf("通过文案不符: %q", out)
	}
}

// TestVerifySnapshotDirMissing 人为删除副本一个文件 → 列出缺失（验收清单第 3 条）。
func TestVerifySnapshotDirMissing(t *testing.T) {
	dest := writeVerifyFixture(t, map[string]string{
		"objects/obj_a/ver_1": "content-one",
		"objects/obj_a/ver_2": "content-two",
	})
	if err := os.Remove(filepath.Join(dest, "objects", "obj_a", "ver_2")); err != nil {
		t.Fatal(err)
	}
	rep, err := verifySnapshotDir(dest)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Missing) != 1 || rep.Missing[0] != "objects/obj_a/ver_2" {
		t.Fatalf("缺失清单不符: %+v", rep.Missing)
	}
	out := formatSnapshotVerifyReport(rep)
	if !strings.Contains(out, "缺失 1 个:") || !strings.Contains(out, "objects/obj_a/ver_2") {
		t.Fatalf("缺失输出不符: %q", out)
	}
	if !strings.Contains(out, "对账未通过: 缺失 1 · 哈希不符 0") {
		t.Fatalf("未通过汇总不符: %q", out)
	}
}

// TestVerifySnapshotDirHashMismatch 内容被改动 → 哈希不符清单带期望/实得短哈希。
func TestVerifySnapshotDirHashMismatch(t *testing.T) {
	dest := writeVerifyFixture(t, map[string]string{
		"objects/obj_a/ver_1": "content-one",
	})
	if err := os.WriteFile(filepath.Join(dest, "objects", "obj_a", "ver_1"), []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := verifySnapshotDir(dest)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Mismatch) != 1 || rep.Mismatch[0].Key != "objects/obj_a/ver_1" {
		t.Fatalf("不符清单不符: %+v", rep.Mismatch)
	}
	if rep.Mismatch[0].Want == rep.Mismatch[0].Got {
		t.Fatal("期望/实得哈希不应相同")
	}
	out := formatSnapshotVerifyReport(rep)
	if !strings.Contains(out, "哈希不符 1 个:") || !strings.Contains(out, "期望") || !strings.Contains(out, "实得") {
		t.Fatalf("哈希不符输出不符: %q", out)
	}
}

// TestVerifySnapshotDirOrphans 副本有、清单不再引用 → 孤儿清单（不影响通过）。
func TestVerifySnapshotDirOrphans(t *testing.T) {
	dest := writeVerifyFixture(t, map[string]string{
		"objects/obj_a/ver_1": "content-one",
	})
	orphan := filepath.Join(dest, "objects", "obj_old", "ver_dead")
	if err := os.MkdirAll(filepath.Dir(orphan), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(orphan, []byte("leftover"), 0o644); err != nil {
		t.Fatal(err)
	}
	rep, err := verifySnapshotDir(dest)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Missing) != 0 || len(rep.Mismatch) != 0 {
		t.Fatalf("孤儿不应影响完整性判定: %+v", rep)
	}
	if len(rep.Orphans) != 1 || rep.Orphans[0] != "objects/obj_old/ver_dead" {
		t.Fatalf("孤儿清单不符: %+v", rep.Orphans)
	}
	out := formatSnapshotVerifyReport(rep)
	if !strings.Contains(out, "对账通过") || !strings.Contains(out, "孤儿（副本有、清单不再引用）: 1 个") {
		t.Fatalf("孤儿输出不符: %q", out)
	}
}

// TestVerifySnapshotDirNoManifest manifest 缺失 / 损坏 → 显式报错（绝不当空清单）。
func TestVerifySnapshotDirNoManifest(t *testing.T) {
	dest := t.TempDir()
	if _, err := verifySnapshotDir(dest); err == nil {
		t.Fatal("manifest 缺失应报错")
	}
	if err := os.WriteFile(filepath.Join(dest, "manifest.json"), []byte("{broken"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := verifySnapshotDir(dest); err == nil {
		t.Fatal("manifest 损坏应报错")
	}
}

// TestCmdSnapshotsVerifyExit 退出语义：全过/仅孤儿 → nil（退出 0）；缺失或不符 → 返回错误（非零）。
func TestCmdSnapshotsVerifyExit(t *testing.T) {
	dest := writeVerifyFixture(t, map[string]string{
		"objects/obj_a/ver_1": "content-one",
	})
	var out bytes.Buffer
	if err := cmdSnapshotsVerify([]string{dest}, &out); err != nil {
		t.Fatalf("全过应退出 0（nil），得到 %v", err)
	}
	if err := os.Remove(filepath.Join(dest, "objects", "obj_a", "ver_1")); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err := cmdSnapshotsVerify([]string{dest}, &out)
	if err == nil {
		t.Fatal("缺失文件应返回错误（退出非零）")
	}
	if !strings.Contains(err.Error(), "缺失 1") {
		t.Fatalf("错误应带计数: %v", err)
	}
	if !strings.Contains(out.String(), "objects/obj_a/ver_1") {
		t.Fatalf("报告应先落到 stdout: %q", out.String())
	}
}

// writeRunsFile 把一条运行记录写成 runs/<name>.json（测试辅助）。
func writeRunsFile(t *testing.T, destDir, name string, rec snapshot.RunRecord) {
	t.Helper()
	runsDir := filepath.Join(destDir, "runs")
	if err := os.MkdirAll(runsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runsDir, name+".json"), append(body, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// writeListConfig 写一份最小服务端配置文件并返回配置路径。
func writeListConfig(t *testing.T, dir, destDir string) string {
	t.Helper()
	body := fmt.Sprintf(`{"listen_addr":"127.0.0.1:19999","snapshot":{"enabled":%t,"dest_dir":%q}}`,
		destDir != "", destDir)
	path := filepath.Join(dir, "archivesync.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestCmdSnapshotsList 端到端：配置 → runs 文件 → 人话表输出（80 列内）。
func TestCmdSnapshotsList(t *testing.T) {
	dir := t.TempDir()
	destDir := filepath.Join(dir, "backup")
	writeRunsFile(t, destDir, "20261129T095900", snapshot.RunRecord{
		Status: "success", Trigger: "manual",
		StartedAt: "2026-11-29T09:59:00Z", FinishedAt: "2026-11-29T09:59:01Z",
		DurationMS: 1000, CopiedFiles: 2, VerifiedFiles: 2,
		ObjectCount: 1, VersionCount: 2, TotalBytes: 2429,
	})
	writeRunsFile(t, destDir, "20261128T030000", snapshot.RunRecord{
		Status: "failed", Trigger: "schedule",
		StartedAt: "2026-11-28T03:00:00Z", FinishedAt: "2026-11-28T03:00:02Z",
		DurationMS: 2000, CopiedFiles: 0, VerifiedFiles: 0,
		ObjectCount: 1, VersionCount: 1, TotalBytes: 100,
		Error: "snapshot: VACUUM INTO 失败（下一轮自动补齐）",
	})
	cfgPath := writeListConfig(t, dir, destDir)

	var out bytes.Buffer
	if err := cmdSnapshots([]string{"-config", cfgPath}, &out); err != nil {
		t.Fatalf("snapshots 失败: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, "手动") || !strings.Contains(got, "定时") {
		t.Fatalf("触发方式应人话化: %q", got)
	}
	if !strings.Contains(got, "覆盖 2 版 · 2.4 KB") {
		t.Fatalf("成功行应带覆盖摘要: %q", got)
	}
	if !strings.Contains(got, "VACUUM INTO 失败") {
		t.Fatalf("失败行应带原因: %q", got)
	}
	for _, line := range strings.Split(got, "\n") {
		if line == "" {
			continue
		}
		if w := displayWidth(line); w > 80 {
			t.Fatalf("输出超 80 列（%d）：%q", w, line)
		}
	}
}

// TestCmdSnapshotsListNotConfigured 未配置 dest_dir / 配置缺失 → 明确报错。
func TestCmdSnapshotsListNotConfigured(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeListConfig(t, dir, "")
	var out bytes.Buffer
	err := cmdSnapshots([]string{"-config", cfgPath}, &out)
	if err == nil || !strings.Contains(err.Error(), "dest_dir") {
		t.Fatalf("缺 dest_dir 应报错，得到 %v", err)
	}
	err = cmdSnapshots([]string{"-config", filepath.Join(dir, "absent.json")}, &out)
	if err == nil || !strings.Contains(err.Error(), "未找到配置文件") {
		t.Fatalf("配置缺失应报错，得到 %v", err)
	}
}

// TestRunSubcommandDispatch 分发块：snapshots 进列表、verify 进对账、未知报错、help 出用法。
func TestRunSubcommandDispatch(t *testing.T) {
	dir := t.TempDir()
	destDir := filepath.Join(dir, "backup")
	writeRunsFile(t, destDir, "20261129T095900", snapshot.RunRecord{
		Status: "success", Trigger: "manual",
		StartedAt: "2026-11-29T09:59:00Z", FinishedAt: "2026-11-29T09:59:01Z",
		CopiedFiles: 0, VerifiedFiles: 0, ObjectCount: 0, VersionCount: 0,
	})
	if err := snapshot.WriteManifest(destDir, &snapshot.Manifest{
		SchemaVersion: 1, Objects: []snapshot.ManifestObject{},
	}); err != nil {
		t.Fatal(err)
	}
	cfgPath := writeListConfig(t, dir, destDir)

	var out bytes.Buffer
	if err := runSubcommand([]string{"snapshots", "-config", cfgPath}, &out); err != nil {
		t.Fatalf("snapshots 子命令失败: %v", err)
	}
	if !strings.Contains(out.String(), "共 1 条快照记录") {
		t.Fatalf("snapshots 应走列表: %q", out.String())
	}

	out.Reset()
	if err := runSubcommand([]string{"snapshots", "verify", destDir}, &out); err != nil {
		t.Fatalf("空清单 verify 应通过: %v", err)
	}
	if !strings.Contains(out.String(), "对账通过") {
		t.Fatalf("verify 应走对账: %q", out.String())
	}

	out.Reset()
	err := runSubcommand([]string{"no_such_cmd"}, &out)
	if err == nil || !strings.Contains(err.Error(), "未知子命令") {
		t.Fatalf("未知子命令应报错，得到 %v", err)
	}

	out.Reset()
	if err := runSubcommand([]string{"help"}, &out); err != nil {
		t.Fatalf("help 失败: %v", err)
	}
	if !strings.Contains(out.String(), "snapshots verify") {
		t.Fatalf("help 应含子命令用法: %q", out.String())
	}
}
