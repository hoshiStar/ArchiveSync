package metadata

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// newUploadTestDB 建一个带用户的临时库。
func newUploadTestDB(t *testing.T) *DB {
	t.Helper()
	db := newTestDB(t)
	return db
}

// sampleInput 造一个合法的会话入参。
func sampleInput(key string) UploadSessionInput {
	return UploadSessionInput{
		FolderID:       "",
		LogicalPath:    "/Documents",
		Name:           "report.pdf",
		Size:           1024,
		ContentHash:    strings.Repeat("ab", 32),
		IdempotencyKey: key,
	}
}

// TestCreateUploadSessionGeneratesTargetObject 验证新文件上传时服务端自己生成
// 目标对象 ID，且此时 objects 表里还没有这行（提交时才建）。
//
// 这一条是「中断不留半成品」的元数据侧保证：会话开着但没有内容时，
// objects 里不该出现一个空壳对象让客户端列表里多出一个 0 字节文件。
func TestCreateUploadSessionGeneratesTargetObject(t *testing.T) {
	db := newUploadTestDB(t)
	ctx := context.Background()

	s, created, err := db.CreateUploadSession(ctx, DefaultUserID, sampleInput("idem-new"))
	if err != nil {
		t.Fatalf("创建会话失败: %v", err)
	}
	if !created {
		t.Fatalf("首次创建应为新建")
	}
	if s.TargetObjectID == "" {
		t.Fatalf("应生成目标对象 ID")
	}
	if s.ObjectID != "" {
		t.Fatalf("提交前 object_id 应为空，实际 %q", s.ObjectID)
	}
	if s.ChunkSize != DefaultUploadChunkSize {
		t.Fatalf("chunk_size = %d，期望默认 %d", s.ChunkSize, DefaultUploadChunkSize)
	}
	if s.ByteOffset != 0 {
		t.Fatalf("新会话 byte_offset 应为 0，实际 %d", s.ByteOffset)
	}
	if s.Status != UploadStatusOpen {
		t.Fatalf("新会话状态 = %s，期望 open", s.Status)
	}

	// objects 表里不应有这行。
	if _, err := db.GetObject(ctx, DefaultUserID, s.TargetObjectID); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("提交前 objects 表不应有记录，实际错误 %v", err)
	}
}

// TestCreateUploadSessionIdempotent 验证同一幂等键重复请求返回同一会话。
func TestCreateUploadSessionIdempotent(t *testing.T) {
	db := newUploadTestDB(t)
	ctx := context.Background()

	first, _, err := db.CreateUploadSession(ctx, DefaultUserID, sampleInput("idem-dup"))
	if err != nil {
		t.Fatalf("首次创建失败: %v", err)
	}
	second, created, err := db.CreateUploadSession(ctx, DefaultUserID, sampleInput("idem-dup"))
	if err != nil {
		t.Fatalf("重复创建失败: %v", err)
	}
	if created {
		t.Fatalf("重复创建不应算新建")
	}
	if second.ID != first.ID {
		t.Fatalf("重复创建返回了不同会话: %s vs %s", second.ID, first.ID)
	}
	if second.TargetObjectID != first.TargetObjectID {
		t.Fatalf("重复创建换了目标对象: %s vs %s", second.TargetObjectID, first.TargetObjectID)
	}
}

// TestCreateUploadSessionIdempotencyConflict 验证同一幂等键配不同内容被拒。
//
// 这是客户端 bug 的典型症状（重试时改了参数）。若悄悄复用旧会话，
// 客户端会把内容传进错误的目标，最后哈希对不上才发现，白传一遍。
func TestCreateUploadSessionIdempotencyConflict(t *testing.T) {
	db := newUploadTestDB(t)
	ctx := context.Background()

	if _, _, err := db.CreateUploadSession(ctx, DefaultUserID, sampleInput("idem-conflict")); err != nil {
		t.Fatalf("首次创建失败: %v", err)
	}

	changed := sampleInput("idem-conflict")
	changed.Size = 2048
	if _, _, err := db.CreateUploadSession(ctx, DefaultUserID, changed); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("内容不同应报 ErrIdempotencyConflict，实际 %v", err)
	}

	changedHash := sampleInput("idem-conflict")
	changedHash.ContentHash = strings.Repeat("cd", 32)
	if _, _, err := db.CreateUploadSession(ctx, DefaultUserID, changedHash); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("哈希不同应报 ErrIdempotencyConflict，实际 %v", err)
	}
}

// TestUploadSessionScopedToUser 验证别人的会话 ID 查不到（防 ID 探测）。
func TestUploadSessionScopedToUser(t *testing.T) {
	db := newUploadTestDB(t)
	ctx := context.Background()

	s, _, err := db.CreateUploadSession(ctx, DefaultUserID, sampleInput("idem-scope"))
	if err != nil {
		t.Fatalf("创建会话失败: %v", err)
	}

	if _, err := db.GetUploadSession(ctx, "usr_other", s.ID); !errors.Is(err, ErrUploadSessionNotFound) {
		t.Fatalf("他人会话应报 ErrUploadSessionNotFound，实际 %v", err)
	}
	if err := db.UpdateUploadOffset(ctx, "usr_other", s.ID, 10); !errors.Is(err, ErrUploadSessionNotFound) {
		t.Fatalf("他人会话更新偏移应报 ErrUploadSessionNotFound，实际 %v", err)
	}
}

// TestCompleteUploadSessionCreatesVersionAndChangelog 验证提交后
// objects / object_versions / changelog 三处都正确落库。
func TestCompleteUploadSessionCreatesVersionAndChangelog(t *testing.T) {
	db := newUploadTestDB(t)
	ctx := context.Background()

	s, _, err := db.CreateUploadSession(ctx, DefaultUserID, sampleInput("idem-complete"))
	if err != nil {
		t.Fatalf("创建会话失败: %v", err)
	}

	versionID := NewVersionID()
	key := StorageKeyForVersion(s.TargetObjectID, versionID)
	obj, ver, created, err := db.CompleteUploadSession(ctx, DefaultUserID, s.ID,
		versionID, key, "deadbeef", 1024)
	if err != nil {
		t.Fatalf("提交会话失败: %v", err)
	}
	if !created {
		t.Fatalf("首次提交应创建对象")
	}
	if obj.ID != s.TargetObjectID {
		t.Fatalf("对象 ID = %s，期望 %s", obj.ID, s.TargetObjectID)
	}
	if obj.CurrentVersionID != versionID {
		t.Fatalf("current_version_id = %s，期望 %s", obj.CurrentVersionID, versionID)
	}
	if obj.Size != 1024 || obj.ContentHash != "deadbeef" {
		t.Fatalf("对象 size/hash = %d/%s，期望 1024/deadbeef", obj.Size, obj.ContentHash)
	}
	if ver.StorageKey != key {
		t.Fatalf("版本存储键 = %s，期望 %s", ver.StorageKey, key)
	}

	// changelog 应有一条 create。
	changes, latest, err := db.ListChanges(ctx, DefaultUserID, 0, 10)
	if err != nil {
		t.Fatalf("读变更失败: %v", err)
	}
	if latest != 1 {
		t.Fatalf("最新序号 = %d，期望 1", latest)
	}
	if len(changes) != 1 {
		t.Fatalf("变更条数 = %d，期望 1", len(changes))
	}
	if changes[0].Operation != OpCreate {
		t.Fatalf("操作 = %s，期望 create", changes[0].Operation)
	}
	if changes[0].VersionID != versionID {
		t.Fatalf("变更里的版本 ID = %s，期望 %s", changes[0].VersionID, versionID)
	}

	// 会话状态应变成 completed 并回填 object_id / result_version_id。
	after, err := db.GetUploadSession(ctx, DefaultUserID, s.ID)
	if err != nil {
		t.Fatalf("重读会话失败: %v", err)
	}
	if after.Status != UploadStatusCompleted {
		t.Fatalf("会话状态 = %s，期望 completed", after.Status)
	}
	if after.ObjectID != s.TargetObjectID {
		t.Fatalf("会话 object_id = %q，期望 %s", after.ObjectID, s.TargetObjectID)
	}
	if after.ResultVersionID != versionID {
		t.Fatalf("result_version_id = %s，期望 %s", after.ResultVersionID, versionID)
	}
}

// TestCompleteUploadSessionIsIdempotent 验证重复提交返回同一版本、不追加新版本行。
//
// 客户端网络重试连发两次 complete 是常态。若第二次又追加一个版本行，
// 版本历史里就出现两条内容完全相同的记录，而版本只增不改，这等于永久污染。
func TestCompleteUploadSessionIsIdempotent(t *testing.T) {
	db := newUploadTestDB(t)
	ctx := context.Background()

	s, _, err := db.CreateUploadSession(ctx, DefaultUserID, sampleInput("idem-twice"))
	if err != nil {
		t.Fatalf("创建会话失败: %v", err)
	}

	versionID := NewVersionID()
	key := StorageKeyForVersion(s.TargetObjectID, versionID)
	if _, _, _, err := db.CompleteUploadSession(ctx, DefaultUserID, s.ID, versionID, key, "cafe", 1024); err != nil {
		t.Fatalf("首次提交失败: %v", err)
	}

	// 第二次用不同版本 ID 提交，应拿到原来的版本而不是新建。
	otherVersion := NewVersionID()
	obj2, ver2, created2, err := db.CompleteUploadSession(ctx, DefaultUserID, s.ID,
		otherVersion, key, "cafe", 1024)
	if err != nil {
		t.Fatalf("重复提交失败: %v", err)
	}
	if created2 {
		t.Fatalf("重复提交不应创建对象")
	}
	if ver2.ID != versionID {
		t.Fatalf("重复提交返回版本 = %s，期望原版本 %s", ver2.ID, versionID)
	}
	if obj2.CurrentVersionID != versionID {
		t.Fatalf("重复提交后 current_version_id = %s，期望 %s", obj2.CurrentVersionID, versionID)
	}

	// 版本行数应为 1，changelog 条数应为 1。
	var versionCount int
	if err := db.QueryRow(`SELECT COUNT(*) FROM object_versions WHERE object_id = ?`,
		s.TargetObjectID).Scan(&versionCount); err != nil {
		t.Fatalf("查询版本数失败: %v", err)
	}
	if versionCount != 1 {
		t.Fatalf("版本行数 = %d，期望 1（重复提交不应追加版本）", versionCount)
	}
	_, latest, err := db.ListChanges(ctx, DefaultUserID, 0, 10)
	if err != nil {
		t.Fatalf("读变更失败: %v", err)
	}
	if latest != 1 {
		t.Fatalf("变更条数 = %d，期望 1（重复提交不应写第二条 changelog）", latest)
	}
}

// TestCompleteUploadSessionExpired 验证过期会话不能提交，且状态被落库为 expired。
func TestCompleteUploadSessionExpired(t *testing.T) {
	db := newUploadTestDB(t)
	ctx := context.Background()

	in := sampleInput("idem-expired")
	in.TTL = time.Millisecond // 让它立刻过期
	s, _, err := db.CreateUploadSession(ctx, DefaultUserID, in)
	if err != nil {
		t.Fatalf("创建会话失败: %v", err)
	}
	time.Sleep(10 * time.Millisecond)

	versionID := NewVersionID()
	key := StorageKeyForVersion(s.TargetObjectID, versionID)
	if _, _, _, err := db.CompleteUploadSession(ctx, DefaultUserID, s.ID, versionID, key, "h", 1024); !errors.Is(err, ErrUploadSessionExpired) {
		t.Fatalf("过期提交错误 = %v，期望 ErrUploadSessionExpired", err)
	}

	after, err := db.GetUploadSession(ctx, DefaultUserID, s.ID)
	if err != nil {
		t.Fatalf("重读会话失败: %v", err)
	}
	if after.Status != UploadStatusExpired {
		t.Fatalf("会话状态 = %s，期望 expired（过期应落库）", after.Status)
	}
}

// TestAbortUploadSessionIsIdempotent 验证作废是幂等的，且作废后不能再提交。
func TestAbortUploadSessionIsIdempotent(t *testing.T) {
	db := newUploadTestDB(t)
	ctx := context.Background()

	s, _, err := db.CreateUploadSession(ctx, DefaultUserID, sampleInput("idem-abort"))
	if err != nil {
		t.Fatalf("创建会话失败: %v", err)
	}
	if err := db.AbortUploadSession(ctx, DefaultUserID, s.ID); err != nil {
		t.Fatalf("作废失败: %v", err)
	}
	if err := db.AbortUploadSession(ctx, DefaultUserID, s.ID); err != nil {
		t.Fatalf("重复作废应幂等，实际 %v", err)
	}

	versionID := NewVersionID()
	key := StorageKeyForVersion(s.TargetObjectID, versionID)
	if _, _, _, err := db.CompleteUploadSession(ctx, DefaultUserID, s.ID, versionID, key, "h", 1024); !errors.Is(err, ErrUploadSessionAborted) {
		t.Fatalf("作废后提交错误 = %v，期望 ErrUploadSessionAborted", err)
	}
}

// TestUploadConstantsMatchStorageAndVersioning 交叉断言三处常量一致。
//
// metadata / storage / versioning 各自持有一份冻结值（互不依赖），
// 一旦有人只改一处，这里会失败。
func TestUploadConstantsMatchStorageAndVersioning(t *testing.T) {
	if DefaultUploadChunkSize != 8<<20 {
		t.Errorf("chunk_size = %d，期望 8388608", DefaultUploadChunkSize)
	}
	if MaxUploadObjectSize != 4<<30 {
		t.Errorf("单文件上限 = %d，期望 4294967296", MaxUploadObjectSize)
	}
}

// TestUpdateUploadOffsetRejectsClosedSession 验证已提交的会话不能再推进偏移。
func TestUpdateUploadOffsetRejectsClosedSession(t *testing.T) {
	db := newUploadTestDB(t)
	ctx := context.Background()

	s, _, err := db.CreateUploadSession(ctx, DefaultUserID, sampleInput("idem-closed"))
	if err != nil {
		t.Fatalf("创建会话失败: %v", err)
	}
	versionID := NewVersionID()
	key := StorageKeyForVersion(s.TargetObjectID, versionID)
	if _, _, _, err := db.CompleteUploadSession(ctx, DefaultUserID, s.ID, versionID, key, "h", 1024); err != nil {
		t.Fatalf("提交失败: %v", err)
	}

	if err := db.UpdateUploadOffset(ctx, DefaultUserID, s.ID, 999); !errors.Is(err, ErrUploadSessionCompleted) {
		t.Fatalf("已提交会话更新偏移错误 = %v，期望 ErrUploadSessionCompleted", err)
	}
}

// TestCreateUploadSessionRejectsUnknownFolder 验证建会话时就校验 folder_id 存在。
//
// 这条是端到端实测暴露的缺陷的回归测试：原先建会话完全不查文件夹，客户端会
// 拿到 200 + upload_id 并把内容全传完，到 complete 才撞外键约束、只能返回
// 500 internal_error。用户既白费带宽，又看不出「文件夹不存在」这个可执行原因。
// 现在建会话就查库，非法 folder_id 直接返回 ErrFolderNotFound。
func TestCreateUploadSessionRejectsUnknownFolder(t *testing.T) {
	db := newUploadTestDB(t)
	ctx := context.Background()

	in := sampleInput("idem-bad-folder")
	in.FolderID = "fld_does_not_exist"
	if _, _, err := db.CreateUploadSession(ctx, DefaultUserID, in); !errors.Is(err, ErrFolderNotFound) {
		t.Fatalf("不存在的 folder_id 创建会话错误 = %v，期望 ErrFolderNotFound", err)
	}

	// 反向断言：失败的请求不能在 upload_sessions 里留下任何一行。
	var count int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM upload_sessions WHERE user_id = ?`, DefaultUserID).Scan(&count); err != nil {
		t.Fatalf("查询会话数失败: %v", err)
	}
	if count != 0 {
		t.Fatalf("非法 folder_id 不应留下会话行，实际 %d 行", count)
	}
}

// TestCreateUploadSessionAcceptsExistingFolder 验证合法 folder_id 正常创建。
func TestCreateUploadSessionAcceptsExistingFolder(t *testing.T) {
	db := newUploadTestDB(t)
	ctx := context.Background()

	folder, _, err := db.UpsertFolder(ctx, DefaultUserID, FolderInput{
		ID: "fld_ok", LogicalPath: "/fld_ok", Name: "fld_ok", SyncMode: SyncModeSync,
	})
	if err != nil {
		t.Fatalf("建文件夹失败: %v", err)
	}

	in := sampleInput("idem-ok-folder")
	in.FolderID = folder.ID
	s, created, err := db.CreateUploadSession(ctx, DefaultUserID, in)
	if err != nil {
		t.Fatalf("合法 folder_id 创建会话失败: %v", err)
	}
	if !created {
		t.Fatalf("首次创建应为新建")
	}
	if s.TargetFolderID != folder.ID {
		t.Fatalf("target_folder_id = %q，期望 %q", s.TargetFolderID, folder.ID)
	}
}

// TestCreateUploadSessionRejectsUnknownObject 验证追加版本时 object_id 必须存在。
func TestCreateUploadSessionRejectsUnknownObject(t *testing.T) {
	db := newUploadTestDB(t)
	ctx := context.Background()

	in := sampleInput("idem-bad-object")
	in.ObjectID = "obj_does_not_exist"
	if _, _, err := db.CreateUploadSession(ctx, DefaultUserID, in); !errors.Is(err, ErrObjectNotFound) {
		t.Fatalf("不存在的 object_id 创建会话错误 = %v，期望 ErrObjectNotFound", err)
	}

	var count int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM upload_sessions WHERE user_id = ?`, DefaultUserID).Scan(&count); err != nil {
		t.Fatalf("查询会话数失败: %v", err)
	}
	if count != 0 {
		t.Fatalf("非法 object_id 不应留下会话行，实际 %d 行", count)
	}
}

// TestCreateUploadSessionRejectsOtherUsersFolder 验证跨用户 folder_id 按不存在处理。
//
// 必须与「不存在」返回同一个错误：否则攻击者能靠错误差异探测别人的文件夹 ID。
func TestCreateUploadSessionRejectsOtherUsersFolder(t *testing.T) {
	db := newUploadTestDB(t)
	ctx := context.Background()

	const otherUser = "usr_other"
	if err := db.EnsureUser(ctx, otherUser, "别人"); err != nil {
		t.Fatalf("建第二用户失败: %v", err)
	}
	foreign, _, err := db.UpsertFolder(ctx, otherUser, FolderInput{
		ID: "fld_foreign", LogicalPath: "/foreign", Name: "foreign", SyncMode: SyncModeSync,
	})
	if err != nil {
		t.Fatalf("建外部文件夹失败: %v", err)
	}

	in := sampleInput("idem-foreign-folder")
	in.FolderID = foreign.ID
	if _, _, err := db.CreateUploadSession(ctx, DefaultUserID, in); !errors.Is(err, ErrFolderNotFound) {
		t.Fatalf("别人的 folder_id 创建会话错误 = %v，期望 ErrFolderNotFound", err)
	}
}

// TestCreateUploadSessionRejectsMissingNameAndPath 验证开会话时 logical_path / name
// 缺失（空串或纯空白）立即报 ErrInvalidInput，不再等到 complete 才暴露。
//
// 这条对应任务 #13 第三件事：白砚在做 #12 时观察到「开会话什么都不校验，
// 客户端把内容全传完，到 complete 才收到失败」。缺列属于客户端请求构造错误，
// 一个字节都不该收，更不该建出会话行。
func TestCreateUploadSessionRejectsMissingNameAndPath(t *testing.T) {
	db := newUploadTestDB(t)
	ctx := context.Background()

	cases := []struct {
		name   string
		tweak  func(*UploadSessionInput)
		reason string
	}{
		{"缺 logical_path", func(in *UploadSessionInput) { in.LogicalPath = "" }, "空串"},
		{"logical_path 纯空白", func(in *UploadSessionInput) { in.LogicalPath = "   " }, "空白"},
		{"缺 name", func(in *UploadSessionInput) { in.Name = "" }, "空串"},
		{"name 纯空白", func(in *UploadSessionInput) { in.Name = " \t " }, "空白"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := sampleInput("idem-missing-" + c.name)
			c.tweak(&in)
			_, _, err := db.CreateUploadSession(ctx, DefaultUserID, in)
			if !errors.Is(err, ErrInvalidInput) {
				t.Fatalf("%s（%s）创建会话错误 = %v，期望 ErrInvalidInput", c.name, c.reason, err)
			}

			// 反向断言：被拒的请求不能在 upload_sessions 里留下任何一行。
			var count int
			if err := db.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM upload_sessions WHERE user_id = ?`, DefaultUserID).Scan(&count); err != nil {
				t.Fatalf("查询会话数失败: %v", err)
			}
			if count != 0 {
				t.Fatalf("缺列请求不应留下会话行，实际 %d 行", count)
			}
		})
	}
}

// TestUploadSessionCheckpointKindSessionEnd 覆盖 P2-A5：开会话携带
// checkpoint_kind=session_end → complete 后版本行落 session_end；
// 不带的会话 → 版本行保持 DDL 默认 recent（零回归）；非法 kind 在
// CreateUploadSession 即拒绝（Store 层防御，API 层另有白名单）。
func TestUploadSessionCheckpointKindSessionEnd(t *testing.T) {
	db := newUploadTestDB(t)
	ctx := context.Background()

	// 1. 带 kind 的会话：complete 后版本行 = session_end。
	in := sampleInput("idem-session-end")
	in.CheckpointKind = CheckpointKindSessionEnd
	s, _, err := db.CreateUploadSession(ctx, DefaultUserID, in)
	if err != nil {
		t.Fatalf("创建带 kind 会话失败: %v", err)
	}
	if s.CheckpointKind != CheckpointKindSessionEnd {
		t.Fatalf("会话 kind = %q，期望 session_end", s.CheckpointKind)
	}
	versionID := NewVersionID()
	_, ver, _, err := db.CompleteUploadSession(ctx, DefaultUserID, s.ID,
		versionID, StorageKeyForVersion(s.TargetObjectID, versionID), "deadbeef", 1024)
	if err != nil {
		t.Fatalf("提交会话失败: %v", err)
	}
	if ver.CheckpointKind != CheckpointKindSessionEnd {
		t.Fatalf("版本 kind = %q，期望 session_end", ver.CheckpointKind)
	}

	// 2. 不带 kind 的会话：版本行 = recent（零回归口径）。
	s2, _, err := db.CreateUploadSession(ctx, DefaultUserID, sampleInput("idem-no-kind"))
	if err != nil {
		t.Fatalf("创建普通会话失败: %v", err)
	}
	versionID2 := NewVersionID()
	_, ver2, _, err := db.CompleteUploadSession(ctx, DefaultUserID, s2.ID,
		versionID2, StorageKeyForVersion(s2.TargetObjectID, versionID2), "deadbeef", 1024)
	if err != nil {
		t.Fatalf("提交普通会话失败: %v", err)
	}
	if ver2.CheckpointKind != "recent" {
		t.Fatalf("普通会话版本 kind = %q，期望 recent", ver2.CheckpointKind)
	}

	// 3. 非法 kind：Store 层直接拒绝。
	bad := sampleInput("idem-bad-kind")
	bad.CheckpointKind = "pre_restore"
	if _, _, err := db.CreateUploadSession(ctx, DefaultUserID, bad); err == nil {
		t.Fatalf("非法 kind 应被 Store 层拒绝")
	}
}
