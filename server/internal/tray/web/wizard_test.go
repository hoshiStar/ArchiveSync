package web

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"archivesync/server/internal/agent"
	"archivesync/server/internal/discover"
)

// fakeFolders 记录 PutFolder 调用，可注入失败。
type fakeFolders struct {
	calls []struct {
		id, logicalPath, name, syncMode string
	}
	errOnID string
}

func (f *fakeFolders) PutFolder(_ context.Context, id, logicalPath, name, syncMode string) (agent.Folder, error) {
	if f.errOnID == "*" || f.errOnID == id {
		return agent.Folder{}, fmt.Errorf("模拟建目录失败")
	}
	f.calls = append(f.calls, struct {
		id, logicalPath, name, syncMode string
	}{id, logicalPath, name, syncMode})
	return agent.Folder{ID: id, LogicalPath: logicalPath, Name: name, SyncMode: syncMode}, nil
}

func cand(name, localPath string) discover.Candidate {
	return discover.Candidate{
		TemplateID:       "tpl-" + name,
		Name:             name,
		Kind:             "save",
		LocalPath:        localPath,
		Mode:             agent.ModeMirrorDir,
		ConflictPolicy:   agent.PolicyHandoff,
		PauseWhenRunning: []string{name + ".exe"},
		IgnoreGlobs:      []string{"*.tmp"},
		Retention:        agent.RetentionTiered,
		Confidence:       discover.ConfidenceHigh,
	}
}

func makeSaveDir(t *testing.T, name string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "save1.dat"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestValidateLocalPath 覆盖卡内「提交前校验：路径存在、可读、至少 1 个文件」。
func TestValidateLocalPath(t *testing.T) {
	empty := t.TempDir()
	full := makeSaveDir(t, "full")
	file := filepath.Join(full, "save1.dat")
	cases := []struct {
		name    string
		path    string
		mode    string
		wantErr string
	}{
		{"目录目标正常", full, agent.ModeMirrorDir, ""},
		{"单文件目标正常", file, agent.ModeSingleFile, ""},
		{"路径不存在", filepath.Join(full, "nope"), agent.ModeMirrorDir, "不存在"},
		{"空目录缺文件", empty, agent.ModeMirrorDir, "至少"},
		{"目录当单文件", full, agent.ModeSingleFile, "目录"},
		{"路径为空", "  ", agent.ModeMirrorDir, "为空"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateLocalPath(tc.path, tc.mode)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("期望通过，got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("期望错误含 %q，got %v", tc.wantErr, err)
			}
		})
	}
}

// TestCandidatesToTargets 覆盖候选/手动目录到 target 的映射与兜底规则。
func TestCandidatesToTargets(t *testing.T) {
	dir := makeSaveDir(t, "er")
	manual := makeSaveDir(t, "MySaves")

	targets, err := CandidatesToTargets(
		[]discover.Candidate{cand("Elden Ring", dir)},
		[]string{manual},
		"", // retention 空值 = 默认 tiered
		[]string{"extra.exe"},
		nil,
	)
	if err != nil {
		t.Fatalf("CandidatesToTargets: %v", err)
	}
	if len(targets) != 2 {
		t.Fatalf("应有 2 个目标，got %d: %+v", len(targets), targets)
	}
	er := targets[0]
	if er.RemoteLogicalPath != "/GameSaves/Elden Ring" {
		t.Fatalf("logical_path = %q", er.RemoteLogicalPath)
	}
	if er.Mode != agent.ModeMirrorDir || er.ConflictPolicy != agent.PolicyHandoff {
		t.Fatalf("mode/policy 错误: %+v", er)
	}
	if er.Kind != agent.KindSave || er.TargetRetention() != agent.RetentionTiered {
		t.Fatalf("kind/retention 错误: %+v", er)
	}
	// 暂停进程名合并去重。
	joined := strings.Join(er.PauseWhenRunning, ",")
	if !strings.Contains(joined, "Elden Ring.exe") || !strings.Contains(joined, "extra.exe") {
		t.Fatalf("暂停进程名缺失: %v", er.PauseWhenRunning)
	}
	// 手动目录兜底：mirror_dir + handoff + tiered，名字取目录名。
	manualT := targets[1]
	if manualT.RemoteLogicalPath != "/GameSaves/MySaves" {
		t.Fatalf("手动目录 logical_path = %q", manualT.RemoteLogicalPath)
	}
	if manualT.Kind != agent.KindSave || manualT.TargetRetention() != agent.RetentionTiered {
		t.Fatalf("手动目录 kind/retention 错误: %+v", manualT)
	}
}

// TestCandidatesToTargetsDedupe 同一路径候选优先，手动目录不覆盖候选；
// 重复候选只留一份。
func TestCandidatesToTargetsDedupe(t *testing.T) {
	dir := makeSaveDir(t, "game")
	targets, err := CandidatesToTargets(
		[]discover.Candidate{cand("Game", dir), cand("GameClone", dir)},
		[]string{dir},
		"", nil, nil,
	)
	if err != nil {
		t.Fatalf("CandidatesToTargets: %v", err)
	}
	if len(targets) != 1 {
		t.Fatalf("同一路径应只留 1 个目标，got %d", len(targets))
	}
	if targets[0].RemoteLogicalPath != "/GameSaves/Game" {
		t.Fatalf("应保留先到的候选名，got %q", targets[0].RemoteLogicalPath)
	}
}

// TestCandidatesToTargetsInvalidPath 校验失败整体拒绝。
func TestCandidatesToTargetsInvalidPath(t *testing.T) {
	_, err := CandidatesToTargets(
		[]discover.Candidate{cand("Ghost", filepath.Join(t.TempDir(), "missing"))},
		nil, "", nil, nil,
	)
	if err == nil {
		t.Fatal("不存在的候选应被拒绝")
	}
}

// TestSubmitSuccessToEnd 覆盖「配对成功才写配置」与 folder 幂等 PUT。
func TestSubmitSuccessToEnd(t *testing.T) {
	dir := makeSaveDir(t, "game")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	fk := &fakeFolders{}
	req := SubmitRequest{
		BaseURL:    "https://sync.example.com",
		Token:      "tok-123",
		Candidates: []discover.Candidate{cand("Game", dir)},
	}
	cfg, _, err := Submit(t.Context(), cfgPath, fk, req)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if len(fk.calls) != 1 {
		t.Fatalf("应 PUT 1 个目录，got %d", len(fk.calls))
	}
	call := fk.calls[0]
	if call.syncMode != "sync" || call.logicalPath != "/GameSaves/Game" {
		t.Fatalf("folder PUT 参数错误: %+v", call)
	}
	if call.id == "" {
		t.Fatal("目录 ID 应由 agent 侧生成（UUID v4）")
	}
	if err := validateUUIDv4(call.id); err != nil {
		t.Fatalf("目录 ID 不是 UUID v4: %v", err)
	}
	// 落盘内容。
	got, err := agent.LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if got.Server.BaseURL != "https://sync.example.com" || got.Server.Token != "tok-123" {
		t.Fatalf("服务端信息未写入: %+v", got.Server)
	}
	if len(got.Targets) != 1 || got.Targets[0].RemoteFolderID != call.id {
		t.Fatalf("target 与 folder ID 不一致: %+v", got.Targets)
	}

	// 重复提交：同路径复用同一 folder ID（服务端同 ID 幂等）。
	fk2 := &fakeFolders{}
	cfg2, _, err := Submit(t.Context(), cfgPath, fk2, req)
	if err != nil {
		t.Fatalf("重复 Submit: %v", err)
	}
	if len(fk2.calls) != 1 || fk2.calls[0].id != call.id {
		t.Fatalf("重复提交应复用 folder ID: got %+v want %s", fk2.calls, call.id)
	}
	if cfg2.Targets[0].ID != cfg.Targets[0].ID {
		t.Fatal("重复提交不应生成新的 target ID")
	}
}

// TestSubmitFolderPutFailureNoWrite 目录创建失败时不落盘。
func TestSubmitFolderPutFailureNoWrite(t *testing.T) {
	dir := makeSaveDir(t, "game")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	fk := &fakeFolders{errOnID: "*"}
	_, _, err := Submit(t.Context(), cfgPath, fk, SubmitRequest{
		BaseURL: "https://x", Token: "t",
		Candidates: []discover.Candidate{cand("Game", dir)},
	})
	if err == nil {
		t.Fatal("PUT 失败应返回错误")
	}
	if _, serr := os.Stat(cfgPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatal("失败后不应写配置")
	}
}

// TestSubmitInvalidPathNoWrite 路径校验失败时不应触发任何 PUT、不落盘。
func TestSubmitInvalidPathNoWrite(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	fk := &fakeFolders{}
	_, _, err := Submit(t.Context(), cfgPath, fk, SubmitRequest{
		BaseURL: "https://x", Token: "t",
		Candidates: []discover.Candidate{cand("Ghost", filepath.Join(t.TempDir(), "nope"))},
	})
	if err == nil {
		t.Fatal("路径校验失败应返回错误")
	}
	if len(fk.calls) != 0 {
		t.Fatal("校验失败不应触发目录 PUT")
	}
	if _, serr := os.Stat(cfgPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatal("校验失败不应写配置")
	}
}

// TestSubmitRepairsBrokenConfig 损坏配置作为修复入口：成功提交后覆盖为合法配置。
func TestSubmitRepairsBrokenConfig(t *testing.T) {
	dir := makeSaveDir(t, "game")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte("{ 不是 JSON"), 0o600); err != nil {
		t.Fatal(err)
	}
	fk := &fakeFolders{}
	if _, _, err := Submit(t.Context(), cfgPath, fk, SubmitRequest{
		BaseURL: "https://x", Token: "t",
		Candidates: []discover.Candidate{cand("Game", dir)},
	}); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if _, err := agent.LoadConfig(cfgPath); err != nil {
		t.Fatalf("修复后配置仍不可用: %v", err)
	}
}

// TestSubmitRequiresToken 未配对不允许写配置。
func TestSubmitRequiresToken(t *testing.T) {
	dir := makeSaveDir(t, "game")
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	fk := &fakeFolders{}
	if _, _, err := Submit(t.Context(), cfgPath, fk, SubmitRequest{
		BaseURL:    "https://x",
		Candidates: []discover.Candidate{cand("Game", dir)},
	}); err == nil {
		t.Fatal("未配对应拒绝提交")
	}
	if _, serr := os.Stat(cfgPath); !errors.Is(serr, os.ErrNotExist) {
		t.Fatal("未配对不应写配置")
	}
}

// TestSubmitNoTargets 一个目标都没有时拒绝。
func TestSubmitNoTargets(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.json")
	fk := &fakeFolders{}
	if _, _, err := Submit(t.Context(), cfgPath, fk, SubmitRequest{BaseURL: "https://x", Token: "t"}); err == nil {
		t.Fatal("零目标应拒绝")
	}
}

// TestValidateUUIDv4 UUID v4 形状。
func TestValidateUUIDv4(t *testing.T) {
	if err := validateUUIDv4(NewUUIDv4()); err != nil {
		t.Fatalf("自生成的 UUID 不合法: %v", err)
	}
	if err := validateUUIDv4("not-a-uuid"); err == nil {
		t.Fatal("应拒绝非 UUID")
	}
}
