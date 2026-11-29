package metadata

// 指令 store（P1-2.1 第 ③ 步）的表驱动测试。
//
// 覆盖面按任务卡 P1-2.1 §「internal/metadata 指令 store」逐条对应：
//   - Create：target 归属 / 存在 / 未撤销 / platform 非 iOS / ≠source、
//     object 存在且不在回收站、version 存在未裁剪、expires_at = now + 24h；
//   - ListByRole：seq > since、按角色过滤、latest_seq 按角色、惰性过期先执行；
//   - Get：可见性校验（source / target）；
//   - Accept：queued→running、租约内幂等、租约超时刷新 accepted_at；
//   - Complete：running→done、result.previous_version_id；
//   - Fail：error_code 枚举校验（五码 + unknown）、running→failed；
//   - Cancel：仅 queued、running 时 ErrNotActionable（租约内带 ErrLeaseActive）；
//   - ExpireQueued：惰性、只动 queued；
//   - CancelForDevice：target 侧 target_revoked、source 侧 source_revoked、只动 queued。

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"archivesync/server/internal/device"
)

// 指令测试固定设备 ID。platform 用客户端实际上报的取值（iOS 端上报 "iOS"）。
const (
	cmdDevSource  = "dev_source_pc"
	cmdDevTarget  = "dev_target_pc"
	cmdDevTarget2 = "dev_target2_pc"
	cmdDevIOS     = "dev_ios_phone"
	cmdDevOther   = "dev_other_pc"
	cmdDevRevoked = "dev_revoked_pc"
)

// cmdTestBase 是全部用例共用的基准时刻，避免依赖 time.Now。
var cmdTestBase = time.Date(2026, 11, 28, 7, 0, 0, 0, time.UTC)

func newCommandTestDB(t *testing.T) *DB {
	t.Helper()
	db, err := Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatalf("Open 失败: %v", err)
	}
	t.Cleanup(func() { db.Close() })

	if err := db.EnsureUser(context.Background(), DefaultUserID, "指令测试用户"); err != nil {
		t.Fatalf("EnsureUser 失败: %v", err)
	}
	for _, dev := range []struct{ id, platform string }{
		{cmdDevSource, "windows"},
		{cmdDevTarget, "windows"},
		{cmdDevTarget2, "windows"},
		{cmdDevIOS, "iOS"},
		{cmdDevOther, "windows"},
		{cmdDevRevoked, "windows"},
	} {
		insertCommandTestDevice(t, db, dev.id, dev.platform, dev.id == cmdDevRevoked)
	}
	return db
}

func insertCommandTestDevice(t *testing.T, db *DB, id, platform string, revoked bool) {
	t.Helper()
	var revokedAt any
	if revoked {
		revokedAt = cmdTestBase.Add(-time.Hour).UnixMilli()
	}
	_, err := db.Exec(`INSERT INTO devices
	                   (id, user_id, display_name, platform, fingerprint, revoked_at, last_seen_at, created_at)
	                   VALUES (?, ?, ?, ?, '', ?, NULL, ?)`,
		id, DefaultUserID, id, platform, revokedAt, cmdTestBase.Add(-24*time.Hour).UnixMilli())
	if err != nil {
		t.Fatalf("插入设备 %s 失败: %v", id, err)
	}
}

// seedCommandObject 造一个两版本对象并裁掉旧版本，再造一个回收站对象。
// 返回：objectID、当前版本、已裁剪版本、回收站对象、回收站对象的当前版本。
func seedCommandObject(t *testing.T, db *DB) (string, string, string, string, string) {
	t.Helper()
	ctx := context.Background()

	const objID = "obj_cmdtest"
	in := ObjectInput{
		ID: objID, LogicalPath: "/CmdTest/save.dat", Name: "save.dat",
		Size: 10, ContentHash: "hash_v1", DeviceID: cmdDevTarget,
	}
	_, v1, _, err := db.UpsertObject(ctx, DefaultUserID, in)
	if err != nil {
		t.Fatalf("造第一版失败: %v", err)
	}
	in.ContentHash, in.Size = "hash_v2", int64(20)
	_, v2, _, err := db.UpsertObject(ctx, DefaultUserID, in)
	if err != nil {
		t.Fatalf("造第二版失败: %v", err)
	}

	// keep=1：保留当前版本 v2，裁掉 v1——用来测「version 已裁剪 → 拒绝」。
	if _, err := db.PruneVersions(ctx, DefaultUserID, objID, 1); err != nil {
		t.Fatalf("裁剪版本失败: %v", err)
	}

	const tombID = "obj_cmdtomb"
	tin := ObjectInput{
		ID: tombID, LogicalPath: "/CmdTest/gone.dat", Name: "gone.dat",
		Size: 5, ContentHash: "hash_tomb", DeviceID: cmdDevTarget,
	}
	tobj, tver, _, err := db.UpsertObject(ctx, DefaultUserID, tin)
	if err != nil {
		t.Fatalf("造回收站对象失败: %v", err)
	}
	if _, err := db.TombstoneObject(ctx, DefaultUserID, tombID, cmdTestBase); err != nil {
		t.Fatalf("置墓碑失败: %v", err)
	}
	_ = tobj
	return objID, v2.ID, v1.ID, tombID, tver.ID
}

func mustCreateCommand(t *testing.T, db *DB, source, target string, payload CommandPayload, now time.Time) Command {
	t.Helper()
	c, err := db.CreateCommand(context.Background(), source, target, CommandTypeRestoreRequest, payload, now)
	if err != nil {
		t.Fatalf("CreateCommand(%s→%s) 失败: %v", source, target, err)
	}
	return c
}

// --- Create ---

func TestCreateCommandValidation(t *testing.T) {
	db := newCommandTestDB(t)
	objID, curVer, prunedVer, tombID, tombVer := seedCommandObject(t, db)

	cases := []struct {
		name    string
		source  string
		target  string
		typ     string
		payload CommandPayload
		wantErr error
	}{
		{"target 不存在", cmdDevSource, "dev_nope", CommandTypeRestoreRequest,
			CommandPayload{ObjectID: objID, VersionID: curVer}, ErrNotFound},
		{"target 已撤销", cmdDevSource, cmdDevRevoked, CommandTypeRestoreRequest,
			CommandPayload{ObjectID: objID, VersionID: curVer}, ErrTargetRevoked},
		{"target 是 source 自己", cmdDevSource, cmdDevSource, CommandTypeRestoreRequest,
			CommandPayload{ObjectID: objID, VersionID: curVer}, ErrInvalidInput},
		{"target 是 iOS（遥控器不是执行者）", cmdDevSource, cmdDevIOS, CommandTypeRestoreRequest,
			CommandPayload{ObjectID: objID, VersionID: curVer}, ErrTargetNotCapable},
		{"指令类型非法", cmdDevSource, cmdDevTarget, "reboot",
			CommandPayload{ObjectID: objID, VersionID: curVer}, ErrInvalidInput},
		{"payload 缺 object_id", cmdDevSource, cmdDevTarget, CommandTypeRestoreRequest,
			CommandPayload{VersionID: curVer}, ErrInvalidInput},
		{"payload 缺 version_id", cmdDevSource, cmdDevTarget, CommandTypeRestoreRequest,
			CommandPayload{ObjectID: objID}, ErrInvalidInput},
		{"对象不存在", cmdDevSource, cmdDevTarget, CommandTypeRestoreRequest,
			CommandPayload{ObjectID: "obj_nope", VersionID: curVer}, ErrObjectNotFound},
		{"对象在回收站（墓碑是同一状态）", cmdDevSource, cmdDevTarget, CommandTypeRestoreRequest,
			CommandPayload{ObjectID: tombID, VersionID: tombVer}, ErrObjectTombstoned},
		{"版本不存在", cmdDevSource, cmdDevTarget, CommandTypeRestoreRequest,
			CommandPayload{ObjectID: objID, VersionID: "ver_nope"}, ErrVersionNotFound},
		{"版本已被裁剪", cmdDevSource, cmdDevTarget, CommandTypeRestoreRequest,
			CommandPayload{ObjectID: objID, VersionID: prunedVer}, ErrVersionNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := db.CreateCommand(context.Background(), tc.source, tc.target, tc.typ, tc.payload, cmdTestBase)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("CreateCommand 错误 = %v，期望 ErrIs %v", err, tc.wantErr)
			}
		})
	}
}

func TestCreateCommandQueued(t *testing.T) {
	db := newCommandTestDB(t)
	objID, curVer, _, _, _ := seedCommandObject(t, db)

	c, err := db.CreateCommand(context.Background(), cmdDevSource, cmdDevTarget,
		CommandTypeRestoreRequest, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
	if err != nil {
		t.Fatalf("CreateCommand 失败: %v", err)
	}
	if c.Status != CommandStatusQueued {
		t.Errorf("status = %q，期望 %q", c.Status, CommandStatusQueued)
	}
	if !strings.HasPrefix(c.ID, "cmd_") || len(c.ID) != len("cmd_")+24 {
		t.Errorf("id = %q，期望 cmd_ + 24 位十六进制", c.ID)
	}
	if c.Type != CommandTypeRestoreRequest {
		t.Errorf("type = %q，期望 %q", c.Type, CommandTypeRestoreRequest)
	}
	if c.SourceDeviceID != cmdDevSource || c.TargetDeviceID != cmdDevTarget {
		t.Errorf("source/target = %q/%q，期望 %q/%q", c.SourceDeviceID, c.TargetDeviceID, cmdDevSource, cmdDevTarget)
	}
	if c.Payload.ObjectID != objID || c.Payload.VersionID != curVer {
		t.Errorf("payload = %+v，期望 {object_id:%s version_id:%s}", c.Payload, objID, curVer)
	}
	if c.UserID != DefaultUserID {
		t.Errorf("user_id = %q，期望 %q", c.UserID, DefaultUserID)
	}
	if !c.ExpiresAt.Equal(cmdTestBase.Add(CommandQueueTTL)) {
		t.Errorf("expires_at = %v，期望 now+24h = %v", c.ExpiresAt, cmdTestBase.Add(CommandQueueTTL))
	}
	if !c.CreatedAt.Equal(cmdTestBase) {
		t.Errorf("created_at = %v，期望 %v", c.CreatedAt, cmdTestBase)
	}
	if !c.AcceptedAt.IsZero() || !c.FinishedAt.IsZero() {
		t.Errorf("accepted_at/finished_at 应为零值，得到 %v/%v", c.AcceptedAt, c.FinishedAt)
	}
	if c.Result != nil || c.ErrorCode != "" {
		t.Errorf("result/error_code 应为空，得到 %+v/%q", c.Result, c.ErrorCode)
	}
}

// --- ListByRole ---

func TestListCommandsByRole(t *testing.T) {
	db := newCommandTestDB(t)
	objID, curVer, _, _, _ := seedCommandObject(t, db)
	ctx := context.Background()

	c1 := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
	c2 := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget2, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
	c3 := mustCreateCommand(t, db, cmdDevOther, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)

	t.Run("role=target 只看执行方指令且按 seq 升序", func(t *testing.T) {
		got, latest, err := db.ListCommandsByRole(ctx, "target", cmdDevTarget, 0, 100, cmdTestBase)
		if err != nil {
			t.Fatalf("ListCommandsByRole 失败: %v", err)
		}
		if len(got) != 2 || got[0].ID != c1.ID || got[1].ID != c3.ID {
			t.Fatalf("target 视角 = %d 条（%v），期望 c1、c3 按 seq 升序", len(got), idsOf(got))
		}
		if latest != c3.Seq {
			t.Errorf("latest_seq = %d，期望该角色最新 %d", latest, c3.Seq)
		}
	})

	t.Run("role=source 只看发起方指令", func(t *testing.T) {
		got, latest, err := db.ListCommandsByRole(ctx, "source", cmdDevSource, 0, 100, cmdTestBase)
		if err != nil {
			t.Fatalf("ListCommandsByRole 失败: %v", err)
		}
		if len(got) != 2 || got[0].ID != c1.ID || got[1].ID != c2.ID {
			t.Fatalf("source 视角 = %d 条（%v），期望 c1、c2", len(got), idsOf(got))
		}
		if latest != c2.Seq {
			t.Errorf("latest_seq = %d，期望该角色最新 %d（不是全局 %d）", latest, c2.Seq, c3.Seq)
		}
	})

	t.Run("since 过滤 seq 大于游标的指令", func(t *testing.T) {
		got, latest, err := db.ListCommandsByRole(ctx, "target", cmdDevTarget, c1.Seq, 100, cmdTestBase)
		if err != nil {
			t.Fatalf("ListCommandsByRole 失败: %v", err)
		}
		if len(got) != 1 || got[0].ID != c3.ID {
			t.Fatalf("since=%d 后 target 视角 = %v，期望只剩 c3", c1.Seq, idsOf(got))
		}
		if latest != c3.Seq {
			t.Errorf("latest_seq = %d，期望 %d", latest, c3.Seq)
		}
	})

	t.Run("limit 夹到上限", func(t *testing.T) {
		got, _, err := db.ListCommandsByRole(ctx, "target", cmdDevTarget, 0, MaxChangeLimit+1, cmdTestBase)
		if err != nil {
			t.Fatalf("ListCommandsByRole 失败: %v", err)
		}
		if len(got) != 2 {
			t.Fatalf("超上限不应报错，实际 %d 条", len(got))
		}
	})

	t.Run("role 非法", func(t *testing.T) {
		_, _, err := db.ListCommandsByRole(ctx, "admin", cmdDevTarget, 0, 100, cmdTestBase)
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("role=admin 错误 = %v，期望 ErrInvalidInput", err)
		}
	})

	t.Run("拉取前先惰性过期", func(t *testing.T) {
		old := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget,
			CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase.Add(-25*time.Hour))
		got, _, err := db.ListCommandsByRole(ctx, "target", cmdDevTarget, 0, 100, cmdTestBase)
		if err != nil {
			t.Fatalf("ListCommandsByRole 失败: %v", err)
		}
		for _, c := range got {
			if c.ID == old.ID && c.Status != CommandStatusExpired {
				t.Errorf("过期指令 %s status = %q，期望 expired", old.ID, c.Status)
			}
		}
	})
}

func idsOf(cmds []Command) []string {
	out := make([]string, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, c.ID)
	}
	return out
}

// --- Get ---

func TestGetCommandVisibility(t *testing.T) {
	db := newCommandTestDB(t)
	objID, curVer, _, _, _ := seedCommandObject(t, db)
	ctx := context.Background()
	c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)

	cases := []struct {
		name    string
		id      string
		caller  string
		wantErr error
	}{
		{"source 可读", c.ID, cmdDevSource, nil},
		{"target 可读", c.ID, cmdDevTarget, nil},
		{"同用户其他设备不可读", c.ID, cmdDevOther, ErrForbidden},
		{"指令不存在", "cmd_nope00000000000000000000", cmdDevSource, ErrNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := db.GetCommand(ctx, tc.id, tc.caller, cmdTestBase)
			if tc.wantErr == nil {
				if err != nil {
					t.Fatalf("GetCommand 失败: %v", err)
				}
				if got.ID != c.ID {
					t.Errorf("id = %q，期望 %q", got.ID, c.ID)
				}
				return
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("GetCommand 错误 = %v，期望 ErrIs %v", err, tc.wantErr)
			}
		})
	}
}

func TestGetCommandLazilyExpires(t *testing.T) {
	db := newCommandTestDB(t)
	objID, curVer, _, _, _ := seedCommandObject(t, db)
	ctx := context.Background()

	c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget,
		CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase.Add(-25*time.Hour))
	got, err := db.GetCommand(ctx, c.ID, cmdDevSource, cmdTestBase)
	if err != nil {
		t.Fatalf("GetCommand 失败: %v", err)
	}
	if got.Status != CommandStatusExpired {
		t.Errorf("status = %q，期望读取时惰性置为 expired", got.Status)
	}
	if got.FinishedAt.IsZero() {
		t.Errorf("终态应写 finished_at（结束时刻）")
	}
}

// --- Accept ---

func TestAcceptCommand(t *testing.T) {
	db := newCommandTestDB(t)
	objID, curVer, _, _, _ := seedCommandObject(t, db)
	ctx := context.Background()

	t.Run("不存在", func(t *testing.T) {
		_, err := db.AcceptCommand(ctx, "cmd_nope00000000000000000000", cmdDevTarget, cmdTestBase)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("错误 = %v，期望 ErrNotFound", err)
		}
	})

	t.Run("非 target 调用被拒", func(t *testing.T) {
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
		_, err := db.AcceptCommand(ctx, c.ID, cmdDevSource, cmdTestBase)
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("错误 = %v，期望 ErrForbidden", err)
		}
	})

	t.Run("queued → running 记 accepted_at", func(t *testing.T) {
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
		got, err := db.AcceptCommand(ctx, c.ID, cmdDevTarget, cmdTestBase.Add(time.Minute))
		if err != nil {
			t.Fatalf("AcceptCommand 失败: %v", err)
		}
		if got.Status != CommandStatusRunning {
			t.Errorf("status = %q，期望 running", got.Status)
		}
		if !got.AcceptedAt.Equal(cmdTestBase.Add(time.Minute)) {
			t.Errorf("accepted_at = %v，期望 accept 时刻", got.AcceptedAt)
		}
	})

	t.Run("租约内重复 accept 幂等且不刷新", func(t *testing.T) {
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
		first, err := db.AcceptCommand(ctx, c.ID, cmdDevTarget, cmdTestBase)
		if err != nil {
			t.Fatalf("首次 accept 失败: %v", err)
		}
		again, err := db.AcceptCommand(ctx, c.ID, cmdDevTarget, cmdTestBase.Add(5*time.Minute))
		if err != nil {
			t.Fatalf("租约内重复 accept 失败: %v", err)
		}
		if again.Status != CommandStatusRunning {
			t.Errorf("status = %q，期望 running", again.Status)
		}
		if !again.AcceptedAt.Equal(first.AcceptedAt) {
			t.Errorf("租约内重复 accept 不应刷新 accepted_at：%v vs %v", again.AcceptedAt, first.AcceptedAt)
		}
	})

	t.Run("租约超时后重新 accept 刷新 accepted_at", func(t *testing.T) {
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
		if _, err := db.AcceptCommand(ctx, c.ID, cmdDevTarget, cmdTestBase); err != nil {
			t.Fatalf("首次 accept 失败: %v", err)
		}
		// 超过 10 分钟租约后（agent 执行中崩溃的场景），允许重新接手。
		got, err := db.AcceptCommand(ctx, c.ID, cmdDevTarget, cmdTestBase.Add(CommandLeaseTTL+time.Minute))
		if err != nil {
			t.Fatalf("超租约 accept 失败: %v", err)
		}
		if got.Status != CommandStatusRunning {
			t.Errorf("status = %q，期望 running", got.Status)
		}
		if !got.AcceptedAt.Equal(cmdTestBase.Add(CommandLeaseTTL + time.Minute)) {
			t.Errorf("accepted_at = %v，期望刷新为重新接手时刻", got.AcceptedAt)
		}
	})

	t.Run("终态不可 accept", func(t *testing.T) {
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
		if _, err := db.AcceptCommand(ctx, c.ID, cmdDevTarget, cmdTestBase); err != nil {
			t.Fatalf("accept 失败: %v", err)
		}
		if _, err := db.CompleteCommand(ctx, c.ID, cmdDevTarget, CommandResult{PreviousVersionID: "ver_prev"}, cmdTestBase); err != nil {
			t.Fatalf("complete 失败: %v", err)
		}
		_, err := db.AcceptCommand(ctx, c.ID, cmdDevTarget, cmdTestBase)
		if !errors.Is(err, ErrNotActionable) {
			t.Fatalf("对 done accept 错误 = %v，期望 ErrNotActionable", err)
		}
	})

	t.Run("过期 queued 先惰性置 expired 再拒绝", func(t *testing.T) {
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget,
			CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase.Add(-25*time.Hour))
		_, err := db.AcceptCommand(ctx, c.ID, cmdDevTarget, cmdTestBase)
		if !errors.Is(err, ErrNotActionable) {
			t.Fatalf("错误 = %v，期望 ErrNotActionable", err)
		}
		got, err := db.GetCommand(ctx, c.ID, cmdDevSource, cmdTestBase)
		if err != nil {
			t.Fatalf("GetCommand 失败: %v", err)
		}
		if got.Status != CommandStatusExpired {
			t.Errorf("status = %q，期望 expired", got.Status)
		}
	})
}

// --- Complete / Fail ---

func TestCompleteCommand(t *testing.T) {
	db := newCommandTestDB(t)
	objID, curVer, _, _, _ := seedCommandObject(t, db)
	ctx := context.Background()

	running := func(t *testing.T) Command {
		t.Helper()
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
		if _, err := db.AcceptCommand(ctx, c.ID, cmdDevTarget, cmdTestBase); err != nil {
			t.Fatalf("accept 失败: %v", err)
		}
		return c
	}

	t.Run("不存在", func(t *testing.T) {
		_, err := db.CompleteCommand(ctx, "cmd_nope00000000000000000000", cmdDevTarget, CommandResult{}, cmdTestBase)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("错误 = %v，期望 ErrNotFound", err)
		}
	})

	t.Run("非 target 调用被拒", func(t *testing.T) {
		c := running(t)
		_, err := db.CompleteCommand(ctx, c.ID, cmdDevSource, CommandResult{PreviousVersionID: "ver_prev"}, cmdTestBase)
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("错误 = %v，期望 ErrForbidden", err)
		}
	})

	t.Run("queued 不可 complete", func(t *testing.T) {
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
		_, err := db.CompleteCommand(ctx, c.ID, cmdDevTarget, CommandResult{PreviousVersionID: "ver_prev"}, cmdTestBase)
		if !errors.Is(err, ErrNotActionable) {
			t.Fatalf("错误 = %v，期望 ErrNotActionable", err)
		}
	})

	t.Run("running → done 透传 previous_version_id", func(t *testing.T) {
		c := running(t)
		got, err := db.CompleteCommand(ctx, c.ID, cmdDevTarget, CommandResult{PreviousVersionID: "ver_prev"}, cmdTestBase.Add(2*time.Minute))
		if err != nil {
			t.Fatalf("CompleteCommand 失败: %v", err)
		}
		if got.Status != CommandStatusDone {
			t.Errorf("status = %q，期望 done", got.Status)
		}
		if got.Result == nil || got.Result.PreviousVersionID != "ver_prev" {
			t.Errorf("result = %+v，期望 previous_version_id=ver_prev", got.Result)
		}
		if got.FinishedAt.IsZero() {
			t.Errorf("done 应写 finished_at")
		}
	})

	t.Run("done 不可重复 complete", func(t *testing.T) {
		c := running(t)
		if _, err := db.CompleteCommand(ctx, c.ID, cmdDevTarget, CommandResult{PreviousVersionID: "ver_prev"}, cmdTestBase); err != nil {
			t.Fatalf("首次 complete 失败: %v", err)
		}
		_, err := db.CompleteCommand(ctx, c.ID, cmdDevTarget, CommandResult{PreviousVersionID: "ver_other"}, cmdTestBase)
		if !errors.Is(err, ErrNotActionable) {
			t.Fatalf("错误 = %v，期望 ErrNotActionable", err)
		}
	})
}

func TestFailCommand(t *testing.T) {
	db := newCommandTestDB(t)
	objID, curVer, _, _, _ := seedCommandObject(t, db)
	ctx := context.Background()

	running := func(t *testing.T) Command {
		t.Helper()
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
		if _, err := db.AcceptCommand(ctx, c.ID, cmdDevTarget, cmdTestBase); err != nil {
			t.Fatalf("accept 失败: %v", err)
		}
		return c
	}

	t.Run("不存在", func(t *testing.T) {
		_, err := db.FailCommand(ctx, "cmd_nope00000000000000000000", cmdDevTarget, "file_locked", cmdTestBase)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("错误 = %v，期望 ErrNotFound", err)
		}
	})

	t.Run("非 target 调用被拒", func(t *testing.T) {
		c := running(t)
		_, err := db.FailCommand(ctx, c.ID, cmdDevSource, "file_locked", cmdTestBase)
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("错误 = %v，期望 ErrForbidden", err)
		}
	})

	t.Run("queued 不可 fail", func(t *testing.T) {
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
		_, err := db.FailCommand(ctx, c.ID, cmdDevTarget, "file_locked", cmdTestBase)
		if !errors.Is(err, ErrNotActionable) {
			t.Fatalf("错误 = %v，期望 ErrNotActionable", err)
		}
	})

	t.Run("error_code 枚举校验", func(t *testing.T) {
		for _, code := range []string{
			"game_running", "file_locked", "disk_full", "download_failed", "version_pruned", "unknown",
		} {
			c := running(t)
			got, err := db.FailCommand(ctx, c.ID, cmdDevTarget, code, cmdTestBase)
			if err != nil {
				t.Fatalf("error_code=%s 失败: %v", code, err)
			}
			if got.Status != CommandStatusFailed || got.ErrorCode != code {
				t.Errorf("error_code=%s → status=%q error_code=%q，期望 failed/%s", code, got.Status, got.ErrorCode, code)
			}
			if got.FinishedAt.IsZero() {
				t.Errorf("failed 应写 finished_at")
			}
		}
	})

	t.Run("error_code 超出枚举被拒", func(t *testing.T) {
		c := running(t)
		_, err := db.FailCommand(ctx, c.ID, cmdDevTarget, "meh", cmdTestBase)
		if !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("错误 = %v，期望 ErrInvalidInput（HTTP 层映射 400）", err)
		}
		got, err := db.GetCommand(ctx, c.ID, cmdDevTarget, cmdTestBase)
		if err != nil {
			t.Fatalf("GetCommand 失败: %v", err)
		}
		if got.Status != CommandStatusRunning {
			t.Errorf("被拒后 status = %q，期望仍为 running", got.Status)
		}
	})
}

// --- Cancel ---

func TestCancelCommand(t *testing.T) {
	db := newCommandTestDB(t)
	objID, curVer, _, _, _ := seedCommandObject(t, db)
	ctx := context.Background()

	t.Run("不存在", func(t *testing.T) {
		_, err := db.CancelCommand(ctx, "cmd_nope00000000000000000000", cmdDevSource, cmdTestBase)
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("错误 = %v，期望 ErrNotFound", err)
		}
	})

	t.Run("非 source 调用被拒", func(t *testing.T) {
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
		_, err := db.CancelCommand(ctx, c.ID, cmdDevTarget, cmdTestBase)
		if !errors.Is(err, ErrForbidden) {
			t.Fatalf("错误 = %v，期望 ErrForbidden", err)
		}
	})

	t.Run("queued → canceled 写 finished_at 不写 error_code", func(t *testing.T) {
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
		got, err := db.CancelCommand(ctx, c.ID, cmdDevSource, cmdTestBase.Add(time.Minute))
		if err != nil {
			t.Fatalf("CancelCommand 失败: %v", err)
		}
		if got.Status != CommandStatusCanceled {
			t.Errorf("status = %q，期望 canceled", got.Status)
		}
		if got.FinishedAt.IsZero() {
			t.Errorf("canceled 应写 finished_at（结束时刻）")
		}
		if got.ErrorCode != "" {
			t.Errorf("主动取消不写 error_code，得到 %q", got.ErrorCode)
		}
	})

	t.Run("running 租约内拒绝且携带 ErrLeaseActive", func(t *testing.T) {
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
		if _, err := db.AcceptCommand(ctx, c.ID, cmdDevTarget, cmdTestBase); err != nil {
			t.Fatalf("accept 失败: %v", err)
		}
		_, err := db.CancelCommand(ctx, c.ID, cmdDevSource, cmdTestBase.Add(5*time.Minute))
		if !errors.Is(err, ErrNotActionable) {
			t.Fatalf("错误 = %v，期望 ErrNotActionable（HTTP 409 command_not_actionable）", err)
		}
		if !errors.Is(err, ErrLeaseActive) {
			t.Fatalf("租约内的 running 取消应同时命中 ErrLeaseActive，得到 %v", err)
		}
	})

	t.Run("running 租约已超仍不可取消", func(t *testing.T) {
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
		if _, err := db.AcceptCommand(ctx, c.ID, cmdDevTarget, cmdTestBase); err != nil {
			t.Fatalf("accept 失败: %v", err)
		}
		_, err := db.CancelCommand(ctx, c.ID, cmdDevSource, cmdTestBase.Add(CommandLeaseTTL+time.Hour))
		if !errors.Is(err, ErrNotActionable) {
			t.Fatalf("错误 = %v，期望 ErrNotActionable", err)
		}
		if errors.Is(err, ErrLeaseActive) {
			t.Fatalf("租约已超时不应命中 ErrLeaseActive，得到 %v", err)
		}
	})

	t.Run("终态不可取消", func(t *testing.T) {
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
		if _, err := db.AcceptCommand(ctx, c.ID, cmdDevTarget, cmdTestBase); err != nil {
			t.Fatalf("accept 失败: %v", err)
		}
		if _, err := db.CompleteCommand(ctx, c.ID, cmdDevTarget, CommandResult{PreviousVersionID: "ver_prev"}, cmdTestBase); err != nil {
			t.Fatalf("complete 失败: %v", err)
		}
		_, err := db.CancelCommand(ctx, c.ID, cmdDevSource, cmdTestBase)
		if !errors.Is(err, ErrNotActionable) {
			t.Fatalf("错误 = %v，期望 ErrNotActionable", err)
		}
	})

	t.Run("过期 queued 先惰性置 expired 再拒绝", func(t *testing.T) {
		c := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget,
			CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase.Add(-25*time.Hour))
		_, err := db.CancelCommand(ctx, c.ID, cmdDevSource, cmdTestBase)
		if !errors.Is(err, ErrNotActionable) {
			t.Fatalf("错误 = %v，期望 ErrNotActionable", err)
		}
	})
}

// --- ExpireQueued ---

func TestExpireQueuedCommands(t *testing.T) {
	db := newCommandTestDB(t)
	objID, curVer, _, _, _ := seedCommandObject(t, db)
	ctx := context.Background()

	// 过期 queued：created_at = now-25h → expires_at = now-1h。
	expired := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget,
		CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase.Add(-25*time.Hour))
	// 不过期 queued。
	fresh := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget,
		CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
	// running 不受过期影响（由租约管）：先 accept 再整体过期扫描。
	runningCmd := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget,
		CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase.Add(-25*time.Hour))
	if _, err := db.AcceptCommand(ctx, runningCmd.ID, cmdDevTarget, cmdTestBase.Add(-24*time.Hour)); err != nil {
		t.Fatalf("accept 失败: %v", err)
	}

	n, err := db.ExpireQueuedCommands(ctx, cmdTestBase)
	if err != nil {
		t.Fatalf("ExpireQueuedCommands 失败: %v", err)
	}
	if n != 1 {
		t.Errorf("过期条数 = %d，期望 1（只动 queued）", n)
	}

	for _, tc := range []struct{ id, want string }{
		{expired.ID, CommandStatusExpired},
		{fresh.ID, CommandStatusQueued},
		{runningCmd.ID, CommandStatusRunning},
	} {
		got, err := db.GetCommand(ctx, tc.id, cmdDevSource, cmdTestBase)
		if err != nil {
			t.Fatalf("GetCommand(%s) 失败: %v", tc.id, err)
		}
		if got.Status != tc.want {
			t.Errorf("%s status = %q，期望 %q", tc.id, got.Status, tc.want)
		}
	}

	// 幂等：再跑一遍不再命中。
	n, err = db.ExpireQueuedCommands(ctx, cmdTestBase)
	if err != nil {
		t.Fatalf("第二次 ExpireQueuedCommands 失败: %v", err)
	}
	if n != 0 {
		t.Errorf("第二次过期条数 = %d，期望 0", n)
	}
}

// --- CancelForDevice（撤销联动）---

func TestCancelCommandsForDevice(t *testing.T) {
	db := newCommandTestDB(t)
	objID, curVer, _, _, _ := seedCommandObject(t, db)
	ctx := context.Background()

	// 该设备作为 target 的 queued 指令 → canceled + target_revoked。
	asTargetQueued := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
	// 该设备作为 target 的 running 指令 → 不动（联动只动 queued）。
	asTargetRunning := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
	if _, err := db.AcceptCommand(ctx, asTargetRunning.ID, cmdDevTarget, cmdTestBase); err != nil {
		t.Fatalf("accept 失败: %v", err)
	}
	// 该设备作为 source 的 queued 指令 → canceled + source_revoked。
	asSourceQueued := mustCreateCommand(t, db, cmdDevTarget, cmdDevTarget2, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
	// 该设备作为 target 的 done 指令 → 不动。
	asTargetDone := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
	if _, err := db.AcceptCommand(ctx, asTargetDone.ID, cmdDevTarget, cmdTestBase); err != nil {
		t.Fatalf("accept 失败: %v", err)
	}
	if _, err := db.CompleteCommand(ctx, asTargetDone.ID, cmdDevTarget, CommandResult{PreviousVersionID: "ver_prev"}, cmdTestBase); err != nil {
		t.Fatalf("complete 失败: %v", err)
	}
	// 与被撤销设备无关的指令 → 不动。
	unrelated := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget2, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)

	n, err := db.CancelCommandsForDevice(ctx, cmdDevTarget, cmdTestBase)
	if err != nil {
		t.Fatalf("CancelCommandsForDevice 失败: %v", err)
	}
	if n != 2 {
		t.Errorf("联动取消条数 = %d，期望 2（target 侧 queued + source 侧 queued）", n)
	}

	// 对端视角可见取消结果。
	cases := []struct {
		id       string
		viewer   string
		wantSt   string
		wantCode string
	}{
		{asTargetQueued.ID, cmdDevSource, CommandStatusCanceled, "target_revoked"},
		{asSourceQueued.ID, cmdDevTarget2, CommandStatusCanceled, "source_revoked"},
		{asTargetRunning.ID, cmdDevSource, CommandStatusRunning, ""},
		{asTargetDone.ID, cmdDevSource, CommandStatusDone, ""},
		{unrelated.ID, cmdDevSource, CommandStatusQueued, ""},
	}
	for _, tc := range cases {
		got, err := db.GetCommand(ctx, tc.id, tc.viewer, cmdTestBase)
		if err != nil {
			t.Fatalf("GetCommand(%s) 失败: %v", tc.id, err)
		}
		if got.Status != tc.wantSt {
			t.Errorf("%s status = %q，期望 %q", tc.id, got.Status, tc.wantSt)
		}
		if got.ErrorCode != tc.wantCode {
			t.Errorf("%s error_code = %q，期望 %q", tc.id, got.ErrorCode, tc.wantCode)
		}
	}
}

// --- 撤销设备与指令取消同一事务（P1-2.1 第二步）---

// TestRevokeDeviceAndCancelCommands 锁定「撤销设备」与「指令联动取消」的原子性：
// devices.revoked_at、credentials 吊销、queued 指令置 canceled 必须在一个事务里
// 完成；重复撤销幂等（ErrAlreadyRevoked），不存在返回 device.ErrNotFound。
func TestRevokeDeviceAndCancelCommands(t *testing.T) {
	db := newCommandTestDB(t)
	objID, curVer, _, _, _ := seedCommandObject(t, db)
	ctx := context.Background()

	// cmdDevTarget 名下塞一条未撤销的会话令牌凭据，验证它随撤销一起被吊销。
	_, err := db.Exec(`INSERT INTO credentials
	                    (id, user_id, device_id, kind, secret_hash, expires_at, revoked_at, created_at)
	                    VALUES ('cred_cmd_revoke', ?, ?, 'session_token', 'hash_cmd_revoke', ?, NULL, ?)`,
		DefaultUserID, cmdDevTarget,
		cmdTestBase.Add(24*time.Hour).UnixMilli(), cmdTestBase.Add(-time.Hour).UnixMilli())
	if err != nil {
		t.Fatalf("插入令牌凭据失败: %v", err)
	}

	asTargetQueued := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
	asSourceQueued := mustCreateCommand(t, db, cmdDevTarget, cmdDevTarget2, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
	asTargetRunning := mustCreateCommand(t, db, cmdDevSource, cmdDevTarget, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
	if _, err := db.AcceptCommand(ctx, asTargetRunning.ID, cmdDevTarget, cmdTestBase); err != nil {
		t.Fatalf("accept 失败: %v", err)
	}

	n, err := db.RevokeDeviceAndCancelCommands(ctx, DefaultUserID, cmdDevTarget, cmdTestBase)
	if err != nil {
		t.Fatalf("RevokeDeviceAndCancelCommands 失败: %v", err)
	}
	if n != 2 {
		t.Errorf("联动取消条数 = %d，期望 2（target 侧 + source 侧各一条 queued）", n)
	}

	// 设备已撤销、令牌已吊销。
	var revokedAt sql.NullInt64
	if err := db.QueryRow(`SELECT revoked_at FROM devices WHERE id = ?`, cmdDevTarget).Scan(&revokedAt); err != nil {
		t.Fatalf("查询设备撤销状态失败: %v", err)
	}
	if !revokedAt.Valid {
		t.Errorf("设备 %s 未被撤销", cmdDevTarget)
	}
	if err := db.QueryRow(`SELECT revoked_at FROM credentials WHERE id = 'cred_cmd_revoke'`).Scan(&revokedAt); err != nil {
		t.Fatalf("查询凭据吊销状态失败: %v", err)
	}
	if !revokedAt.Valid {
		t.Error("撤销设备后名下会话令牌未被吊销")
	}

	// 指令侧：queued 全部 canceled，running 不动。
	cases := []struct {
		id       string
		viewer   string
		wantSt   string
		wantCode string
	}{
		{asTargetQueued.ID, cmdDevSource, CommandStatusCanceled, "target_revoked"},
		{asSourceQueued.ID, cmdDevTarget2, CommandStatusCanceled, "source_revoked"},
		{asTargetRunning.ID, cmdDevSource, CommandStatusRunning, ""},
	}
	for _, tc := range cases {
		got, err := db.GetCommand(ctx, tc.id, tc.viewer, cmdTestBase)
		if err != nil {
			t.Fatalf("GetCommand(%s) 失败: %v", tc.id, err)
		}
		if got.Status != tc.wantSt {
			t.Errorf("%s status = %q，期望 %q", tc.id, got.Status, tc.wantSt)
		}
		if got.ErrorCode != tc.wantCode {
			t.Errorf("%s error_code = %q，期望 %q", tc.id, got.ErrorCode, tc.wantCode)
		}
	}

	// 重复撤销：幂等，ErrAlreadyRevoked，不再动指令。
	mustCreateCommand(t, db, cmdDevSource, cmdDevTarget2, CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase.Add(time.Minute))
	n, err = db.RevokeDeviceAndCancelCommands(ctx, DefaultUserID, cmdDevTarget, cmdTestBase.Add(time.Minute))
	if !errors.Is(err, device.ErrAlreadyRevoked) {
		t.Fatalf("重复撤销 err = %v，期望 device.ErrAlreadyRevoked", err)
	}
	if n != 0 {
		t.Errorf("重复撤销联动条数 = %d，期望 0", n)
	}

	// 不存在（或不属于该用户）的设备：device.ErrNotFound。
	if _, err := db.RevokeDeviceAndCancelCommands(ctx, DefaultUserID, "dev_nope", cmdTestBase); !errors.Is(err, device.ErrNotFound) {
		t.Fatalf("撤销不存在设备 err = %v，期望 device.ErrNotFound", err)
	}
}

// TestDeleteFinishedCommandsBefore 覆盖 P2-A2：终态行（finished_at 早于阈值）物理
// 删除，queued 等非终态行保留，幂等。finished_at 用直接 SQL 回填，与状态流转时刻解耦
// （方法只按 finished_at 过滤，不关心行是什么时候进入终态的）。
func TestDeleteFinishedCommandsBefore(t *testing.T) {
	db := newCommandTestDB(t)
	ctx := context.Background()
	objID, curVer, _, _, _ := seedCommandObject(t, db)

	runToTerminal := func(c Command, errCode string) {
		t.Helper()
		if _, err := db.AcceptCommand(ctx, c.ID, cmdDevTarget, cmdTestBase.Add(time.Minute)); err != nil {
			t.Fatalf("accept %s 失败: %v", c.ID, err)
		}
		if errCode == "" {
			if _, err := db.CompleteCommand(ctx, c.ID, cmdDevTarget, CommandResult{}, cmdTestBase.Add(2*time.Minute)); err != nil {
				t.Fatalf("complete %s 失败: %v", c.ID, err)
			}
			return
		}
		if _, err := db.FailCommand(ctx, c.ID, cmdDevTarget, errCode, cmdTestBase.Add(2*time.Minute)); err != nil {
			t.Fatalf("fail %s 失败: %v", c.ID, err)
		}
	}
	mk := func() Command {
		return mustCreateCommand(t, db, cmdDevSource, cmdDevTarget,
			CommandPayload{ObjectID: objID, VersionID: curVer}, cmdTestBase)
	}

	done := mk()
	runToTerminal(done, "")
	failed := mk()
	runToTerminal(failed, "game_running")
	canceled := mk()
	if _, err := db.CancelCommand(ctx, canceled.ID, cmdDevSource, cmdTestBase.Add(time.Minute)); err != nil {
		t.Fatalf("cancel 失败: %v", err)
	}
	queued := mk() // 非终态：任何情况下都不许被清理碰到

	// 回填全部终态行的 finished_at 到 91 天前。
	backdated := cmdTestBase.Add(-91 * 24 * time.Hour).UnixMilli()
	if _, err := db.Exec(`UPDATE device_commands SET finished_at = ?
	                      WHERE status IN ('done','failed','canceled')`, backdated); err != nil {
		t.Fatalf("回填 finished_at 失败: %v", err)
	}

	cutoff := cmdTestBase.Add(90 * 24 * time.Hour)
	n, err := db.DeleteFinishedCommandsBefore(ctx, cutoff)
	if err != nil {
		t.Fatalf("清理失败: %v", err)
	}
	if n != 3 {
		t.Fatalf("删除条数 = %d，期望 3（done/failed/canceled）", n)
	}
	var status string
	if err := db.QueryRow(`SELECT status FROM device_commands WHERE id = ?`, queued.ID).Scan(&status); err != nil {
		t.Fatalf("queued 行不应被清理: %v", err)
	}
	if status != CommandStatusQueued {
		t.Fatalf("queued 行 status = %q，不应被改动", status)
	}
	if n2, err := db.DeleteFinishedCommandsBefore(ctx, cutoff); err != nil || n2 != 0 {
		t.Fatalf("幂等第二遍 = (%d, %v)，期望 (0, nil)", n2, err)
	}
}
