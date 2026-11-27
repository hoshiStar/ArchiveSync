package versioning_test

import (
	"fmt"
	"testing"
	"time"

	"archivesync/server/internal/versioning"
)

// ---------- 测试脚手架 ----------

type vopt func(*versioning.Version)

func withSize(n int64) vopt {
	return func(v *versioning.Version) { v.Size = n }
}

// withPinned 把版本标记为手动固定；exp 传零值表示永久。
func withPinned(exp time.Time) vopt {
	return func(v *versioning.Version) { v.Pinned = true; v.PinExpiresAt = exp }
}

func withKind(k string) vopt {
	return func(v *versioning.Version) { v.CheckpointKind = k }
}

// mk 造一个版本；id 与 CreatedAt 必填，其余按需。
func mk(id string, at time.Time, opts ...vopt) versioning.Version {
	v := versioning.Version{
		ID:         id,
		ObjectID:   "obj_1",
		StorageKey: "objects/obj_1/" + id,
		Size:       100,
		CreatedAt:  at,
	}
	for _, o := range opts {
		o(&v)
	}
	return v
}

// findIDs 返回 retained 里的 id 集合。
func idSet(vs []versioning.Version) map[string]bool {
	out := make(map[string]bool, len(vs))
	for _, v := range vs {
		out[v.ID] = true
	}
	return out
}

func kindOf(vs []versioning.Version, id string) string {
	for _, v := range vs {
		if v.ID == id {
			return v.CheckpointKind
		}
	}
	return "<absent>"
}

// smallPolicy 是聚焦单测用的迷你分层策略，便于手算期望集合。
func smallPolicy() versioning.Policy {
	return versioning.Policy{
		Mode:      versioning.ModeTiered,
		Recent:    2,
		TenMinute: 1,
		Hourly:    2,
		Daily:     2,
		MaxBytes:  2 << 30,
	}
}

// ---------- 默认参数 ----------

// TestDefaultPolicyMatchesDesignDoc 分层默认值逐项对齐设计文档 v1.4 第 14 节第 6 条。
func TestDefaultPolicyMatchesDesignDoc(t *testing.T) {
	tiered := versioning.DefaultPolicy(versioning.ModeTiered)
	if tiered.Mode != versioning.ModeTiered {
		t.Fatalf("Mode = %q，期望 tiered", tiered.Mode)
	}
	if tiered.Recent != 20 {
		t.Fatalf("Recent = %d，期望 20", tiered.Recent)
	}
	if tiered.TenMinute != 6 {
		t.Fatalf("TenMinute = %d，期望 6", tiered.TenMinute)
	}
	if tiered.Hourly != 24 {
		t.Fatalf("Hourly = %d，期望 24", tiered.Hourly)
	}
	if tiered.Daily != 30 {
		t.Fatalf("Daily = %d，期望 30", tiered.Daily)
	}
	if tiered.MaxBytes != int64(2)<<30 {
		t.Fatalf("MaxBytes = %d，期望 2 GiB = %d", tiered.MaxBytes, int64(2)<<30)
	}

	count := versioning.DefaultPolicy(versioning.ModeCount)
	if count.Mode != versioning.ModeCount || count.MaxVersions != 5 {
		t.Fatalf("count 默认 = %+v，期望 Mode=count、MaxVersions=5", count)
	}
}

// TestPlanTieredZeroPolicyNormalizes 策略字段为零值时回退到默认，而不是「一个都不留」。
func TestPlanTieredZeroPolicyNormalizes(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	versions := make([]versioning.Version, 0, 40)
	for i := 0; i < 40; i++ {
		versions = append(versions, mk(fmt.Sprintf("ver_%02d", i), now.Add(-time.Duration(i)*24*time.Hour)))
	}

	zero := versioning.Policy{Mode: versioning.ModeTiered}
	r1, p1, _ := versioning.PlanTiered(versions, "ver_00", now, zero)
	r2, p2, _ := versioning.PlanTiered(versions, "ver_00", now, versioning.DefaultPolicy(versioning.ModeTiered))

	if len(r1) != len(r2) || len(p1) != len(p2) {
		t.Fatalf("零值策略 保留 %d/裁 %d 与默认策略 保留 %d/裁 %d 不一致",
			len(r1), len(p1), len(r2), len(p2))
	}
	for i := range r1 {
		if r1[i].ID != r2[i].ID {
			t.Fatalf("第 %d 个保留版本 %s != %s", i, r1[i].ID, r2[i].ID)
		}
	}
}

// ---------- 主路径：1 小时 60 次写盘 ----------

// TestPlanTieredHourOfWrites 验收第 1 条：1 小时 60 次写盘，
// 10 分钟桶 ≥ 6 个可恢复点，recent 20 个完整，current 始终保留。
func TestPlanTieredHourOfWrites(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	versions := make([]versioning.Version, 0, 60)
	for i := 0; i < 60; i++ {
		versions = append(versions, mk(fmt.Sprintf("ver_%02d", i), now.Add(-time.Duration(i)*time.Minute)))
	}

	retained, pruned, capped := versioning.PlanTiered(versions, "ver_00", now, versioning.DefaultPolicy(versioning.ModeTiered))

	if capped {
		t.Fatalf("小体量场景不应触发 2 GiB 上限")
	}
	kept := idSet(retained)
	prunedSet := idSet(pruned)

	// current 始终保留。
	if !kept["ver_00"] {
		t.Fatalf("当前版本 ver_00 被裁掉")
	}
	// recent 20 个完整：前 20 个入参一个不少。
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("ver_%02d", i)
		if !kept[id] {
			t.Fatalf("recent 环版本 %s 被裁掉", id)
		}
	}
	// 6 个 10 分钟桶（12:00/11:50/11:40/11:30/11:20/11:10）的桶内最新都要在。
	for _, id := range []string{"ver_00", "ver_01", "ver_11", "ver_21", "ver_31", "ver_41"} {
		if !kept[id] {
			t.Fatalf("10 分钟检查点 %s 被裁掉", id)
		}
	}
	// 桶内非最新的（如 ver_51 属于 11:00 桶，超出 TenMinute=6 的桶数上限）被裁。
	if !prunedSet["ver_51"] || !prunedSet["ver_59"] {
		t.Fatalf("桶内非最新版本未被裁: ver_51=%v ver_59=%v", prunedSet["ver_51"], prunedSet["ver_59"])
	}
	// 保留/裁剪合计不重不漏。
	if len(retained)+len(pruned) != 60 {
		t.Fatalf("保留 %d + 裁剪 %d != 60", len(retained), len(pruned))
	}
	// 回填 kind：recent 环内的桶赢家标 recent，环外的桶赢家标 ten_minute。
	for _, tc := range []struct{ id, want string }{
		{"ver_00", "recent"},
		{"ver_01", "recent"},
		{"ver_11", "recent"},
		{"ver_21", "ten_minute"},
		{"ver_31", "ten_minute"},
		{"ver_41", "ten_minute"},
	} {
		if got := kindOf(retained, tc.id); got != tc.want {
			t.Fatalf("%s kind = %q，期望 %q", tc.id, got, tc.want)
		}
	}
}

// ---------- 主路径：连续 40 天每天 1 次 ----------

// TestPlanTieredDailyCheckpointsAcrossFortyDays 验收第 2 条：
// 连续 7 天每天 1 次的日检查点全在；第 31 天起按规则清理。
func TestPlanTieredDailyCheckpointsAcrossFortyDays(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	versions := make([]versioning.Version, 0, 40)
	for i := 0; i < 40; i++ {
		versions = append(versions, mk(fmt.Sprintf("ver_%02d", i), now.Add(-time.Duration(i)*24*time.Hour)))
	}

	retained, pruned, capped := versioning.PlanTiered(versions, "ver_00", now, versioning.DefaultPolicy(versioning.ModeTiered))

	if capped {
		t.Fatalf("小体量场景不应触发 2 GiB 上限")
	}
	kept := idSet(retained)
	prunedSet := idSet(pruned)

	// 最近 7 天的日检查点全在。
	for i := 0; i < 7; i++ {
		id := fmt.Sprintf("ver_%02d", i)
		if !kept[id] {
			t.Fatalf("最近 7 天的日检查点 %s 被裁掉", id)
		}
	}
	// 恰好 30 天整（ver_30）属于第 31 个日桶，超出 Daily=30 的桶数上限，被清理；
	// 30 天内的每个日桶各留最新一个。
	if !idSet(pruned)["ver_30"] {
		t.Fatalf("恰好 30 天整的版本 ver_30 应被清理（第 31 个日桶）")
	}
	// 第 31 天（ver_31）起全部清理。
	for i := 30; i < 40; i++ {
		id := fmt.Sprintf("ver_%02d", i)
		if !prunedSet[id] {
			t.Fatalf("第 %d 天的版本 %s 应被清理", i+1, id)
		}
	}
	if len(retained) != 30 || len(pruned) != 10 {
		t.Fatalf("保留 %d / 裁剪 %d，期望 30 / 10", len(retained), len(pruned))
	}
	// recent 环内标 recent，环外的日检查点标 daily。
	if got := kindOf(retained, "ver_05"); got != "recent" {
		t.Fatalf("ver_05 kind = %q，期望 recent", got)
	}
	if got := kindOf(retained, "ver_25"); got != "daily" {
		t.Fatalf("ver_25 kind = %q，期望 daily", got)
	}
}

// ---------- pin 与 pre_restore ----------

// TestPlanTieredPinnedSurvivesBeyondWindow 验收第 3 条前半：
// pinned 跨 30 天仍在，kind 回填为 manual。
func TestPlanTieredPinnedSurvivesBeyondWindow(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	versions := make([]versioning.Version, 0, 40)
	for i := 0; i < 40; i++ {
		v := mk(fmt.Sprintf("ver_%02d", i), now.Add(-time.Duration(i)*24*time.Hour))
		if i == 39 {
			v.Pinned = true // 最旧那个（39 天前）被用户手动固定
		}
		versions = append(versions, v)
	}

	retained, pruned, _ := versioning.PlanTiered(versions, "ver_00", now, versioning.DefaultPolicy(versioning.ModeTiered))

	kept := idSet(retained)
	prunedSet := idSet(pruned)
	if !kept["ver_39"] {
		t.Fatalf("pinned 版本 ver_39 被裁掉")
	}
	if got := kindOf(retained, "ver_39"); got != "manual" {
		t.Fatalf("ver_39 kind = %q，期望 manual", got)
	}
	// 30 天整及以内、未固定的版本（ver_30–ver_38）照常清理，pinned 不占它们的清理名额。
	for i := 30; i <= 38; i++ {
		if !prunedSet[fmt.Sprintf("ver_%02d", i)] {
			t.Fatalf("ver_%02d 应被清理", i)
		}
	}
	if len(retained) != 31 || len(pruned) != 9 {
		t.Fatalf("保留 %d / 裁剪 %d，期望 31 / 9", len(retained), len(pruned))
	}
}

// TestPlanTieredPreRestoreLifecycle 验收第 3 条后半 + 第 31 条降级规则：
// 未过期的 pre_restore 不裁；过期后转为普通检查点，是否保留由分层规则决定。
func TestPlanTieredPreRestoreLifecycle(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	build := func(expiry time.Time) []versioning.Version {
		return []versioning.Version{
			mk("ver_now", now),
			mk("ver_h1", now.Add(-time.Hour)),
			mk("ver_d5", now.Add(-5*24*time.Hour), withPinned(expiry), withKind(versioning.CheckpointPreRestore)),
			mk("ver_d10", now.Add(-10*24*time.Hour)),
			mk("ver_d40", now.Add(-40*24*time.Hour)),
		}
	}

	t.Run("未过期不裁", func(t *testing.T) {
		// 恢复发生在 3 天前：7 天保护期还有 2 天才到期。
		retained, pruned, _ := versioning.PlanTiered(build(now.Add(2*24*time.Hour)), "ver_now", now, smallPolicy())
		kept := idSet(retained)
		if !kept["ver_d5"] {
			t.Fatalf("未过期的 pre_restore 版本 ver_d5 被裁掉")
		}
		if got := kindOf(retained, "ver_d5"); got != "pre_restore" {
			t.Fatalf("ver_d5 kind = %q，期望 pre_restore", got)
		}
		if len(retained) != 3 || len(pruned) != 2 {
			t.Fatalf("保留 %d / 裁剪 %d，期望 3 / 2", len(retained), len(pruned))
		}
	})

	t.Run("过期且无规则选中则裁", func(t *testing.T) {
		// pin 已过期 1 天；Daily=2 只保 day0/day-5 两个桶……
		// 注意 ver_d5 的桶是 day-5，仍是赢家；这里把场景换成「过期后不在任何桶」：
		// 用更小的 Daily 让 day-5 桶出局。
		policy := smallPolicy()
		policy.Daily = 1
		retained, pruned, _ := versioning.PlanTiered(build(now.Add(-1*time.Hour)), "ver_now", now, policy)
		kept := idSet(retained)
		if kept["ver_d5"] {
			t.Fatalf("过期的 pre_restore 版本 ver_d5 不应再受保护")
		}
		if !idSet(pruned)["ver_d5"] {
			t.Fatalf("过期的 pre_restore 版本 ver_d5 应被清理")
		}
	})

	t.Run("过期后按规则转为普通检查点", func(t *testing.T) {
		// pin 已过期，但 ver_d5 是 day-5 桶的唯一成员，Daily=3 时被日检查点规则选中。
		policy := smallPolicy()
		policy.Daily = 3
		retained, _, _ := versioning.PlanTiered(build(now.Add(-1*time.Hour)), "ver_now", now, policy)
		if got := kindOf(retained, "ver_d5"); got != "daily" {
			t.Fatalf("过期 pre_restore 转普通检查点后 kind = %q，期望 daily", got)
		}
	})
}

// ---------- 2 GiB 上限 ----------

// TestPlanTieredMaxBytesPrunesOldestFirst 验收第 4 条：
// 超上限按 daily→hourly→ten_minute→recent 从最旧裁起，pinned/current 不丢，
// 返回 retention_capped=true。
func TestPlanTieredMaxBytesPrunesOldestFirst(t *testing.T) {
	now := time.Date(2026, 11, 27, 11, 0, 0, 0, time.UTC)
	yesterday := now.AddDate(0, 0, -1)
	versions := []versioning.Version{
		mk("ver_10", now.Add(-4*time.Minute), withSize(1000)), // 今天，current
		mk("ver_09", now.Add(-9*time.Minute), withSize(1000)),
		mk("ver_08", now.Add(-14*time.Minute), withSize(1000)),
		mk("ver_07", now.Add(-19*time.Minute), withSize(1000), withPinned(time.Time{})),
		mk("ver_06", now.Add(-24*time.Minute), withSize(1000)),
		mk("ver_05", yesterday.Add(-4*time.Minute), withSize(1000)),
		mk("ver_04", yesterday.Add(-9*time.Minute), withSize(1000)),
		mk("ver_03", yesterday.Add(-14*time.Minute), withSize(1000)),
		mk("ver_02", yesterday.Add(-19*time.Minute), withSize(1000)),
		mk("ver_01", yesterday.Add(-24*time.Minute), withSize(1000)),
	}
	policy := versioning.Policy{
		Mode:      versioning.ModeTiered,
		Recent:    5,
		TenMinute: 1,
		Hourly:    2,
		Daily:     2,
		MaxBytes:  2000,
	}

	retained, pruned, capped := versioning.PlanTiered(versions, "ver_10", now, policy)

	if !capped {
		t.Fatalf("超 2 GiB（此处等比缩小为 2000 字节）必须返回 retention_capped=true")
	}
	kept := idSet(retained)
	if !kept["ver_10"] || !kept["ver_07"] {
		t.Fatalf("current/pinned 被裁掉: ver_10=%v ver_07=%v", kept["ver_10"], kept["ver_07"])
	}
	// 裁剪集合 = 字节裁剪划掉的（daily 最旧 ver_05 → recent 从旧到新
	// ver_06、ver_08、ver_09，ver_07 是 pinned 跳过）+ 从未被任何规则
	// 选中而直接出局的昨天旧版本（ver_01–ver_04）。
	wantPruned := map[string]bool{
		"ver_01": true, "ver_02": true, "ver_03": true, "ver_04": true,
		"ver_05": true, "ver_06": true, "ver_08": true, "ver_09": true,
	}
	gotPruned := idSet(pruned)
	if len(gotPruned) != len(wantPruned) {
		t.Fatalf("裁剪集合 = %v，期望 %v", gotPruned, wantPruned)
	}
	for id := range wantPruned {
		if !gotPruned[id] {
			t.Fatalf("裁剪集合缺 %s，实际 %v", id, gotPruned)
		}
	}
	var total int64
	for _, v := range retained {
		total += v.Size
	}
	if total > policy.MaxBytes {
		t.Fatalf("裁剪后总量 %d 仍超上限 %d", total, policy.MaxBytes)
	}
	if got := kindOf(retained, "ver_07"); got != "manual" {
		t.Fatalf("ver_07 kind = %q，期望 manual", got)
	}
}

// TestPlanTieredMaxBytesNeverDropsProtected 全部可裁对象清光仍超上限时，
// current/pinned 也不裁，只如实报告 retention_capped=true。
func TestPlanTieredMaxBytesNeverDropsProtected(t *testing.T) {
	gib := int64(1) << 30
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	versions := []versioning.Version{
		mk("ver_cur", now, withSize(3*gib)),
		mk("ver_mid", now.Add(-2*time.Hour), withSize(gib/2)),
		mk("ver_pin", now.Add(-3*24*time.Hour), withSize(3*gib/2), withPinned(time.Time{})),
	}
	policy := versioning.Policy{
		Mode:      versioning.ModeTiered,
		Recent:    10,
		TenMinute: 1,
		Hourly:    1,
		Daily:     1,
		MaxBytes:  2 * gib,
	}

	retained, pruned, capped := versioning.PlanTiered(versions, "ver_cur", now, policy)

	if !capped {
		t.Fatalf("无法降到上限内时应返回 retention_capped=true")
	}
	kept := idSet(retained)
	if !kept["ver_cur"] || !kept["ver_pin"] {
		t.Fatalf("current/pinned 不可裁: ver_cur=%v ver_pin=%v", kept["ver_cur"], kept["ver_pin"])
	}
	if !idSet(pruned)["ver_mid"] || len(pruned) != 1 {
		t.Fatalf("应只裁掉可裁的 ver_mid，实际 %v", idSet(pruned))
	}
}

// ---------- count 模式与旧 Plan() 黄金对比 ----------

// TestPlanTieredCountModeMatchesPlanGolden 验收第 5 条：
// count 模式行为与旧 Plan() 完全一致（同一批入参逐项对比）。
func TestPlanTieredCountModeMatchesPlanGolden(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	mkDescending := func(n int) []versioning.Version {
		out := make([]versioning.Version, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, mk(fmt.Sprintf("ver_%02d", i), now.Add(-time.Duration(i)*time.Minute)))
		}
		return out
	}

	cases := []struct {
		name      string
		n         int
		currentIx int
		keep      int
	}{
		{"7 版留 5", 7, 0, 5},
		{"当前版本在窗口外", 7, 6, 5},
		{"不超上限", 5, 0, 5},
		{"keep 缺省走默认 5", 6, 0, 0},
		{"窗口收窄到 3", 12, 5, 3},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			versions := mkDescending(tc.n)
			currentID := versions[tc.currentIx].ID

			wantKept, wantPruned := versioning.Plan(versions, currentID, tc.keep)
			gotKept, gotPruned, capped := versioning.PlanTiered(versions, currentID, now,
				versioning.Policy{Mode: versioning.ModeCount, MaxVersions: tc.keep})

			if capped {
				t.Fatalf("count 模式不应触发字节上限")
			}
			if len(wantKept) != len(gotKept) || len(wantPruned) != len(gotPruned) {
				t.Fatalf("Plan 保留 %d/裁 %d，PlanTiered(count) 保留 %d/裁 %d",
					len(wantKept), len(wantPruned), len(gotKept), len(gotPruned))
			}
			for i := range wantKept {
				if wantKept[i].ID != gotKept[i].ID {
					t.Fatalf("保留[%d] = %s，期望 %s", i, gotKept[i].ID, wantKept[i].ID)
				}
			}
			for i := range wantPruned {
				if wantPruned[i].ID != gotPruned[i].ID {
					t.Fatalf("裁剪[%d] = %s，期望 %s", i, gotPruned[i].ID, wantPruned[i].ID)
				}
			}
		})
	}
}

// ---------- 固定时钟边界 ----------

// TestPlanTieredCrossMonth 验收第 6 条（跨月）：
// 1 月 31 日与 2 月 1 日的版本分属两个日桶；上上月的旧档出窗被清。
func TestPlanTieredCrossMonth(t *testing.T) {
	now := time.Date(2026, 2, 1, 0, 20, 0, 0, time.UTC)
	versions := []versioning.Version{
		mk("ver_b", now.Add(-5*time.Minute)), // 2026-02-01 00:15，current
		mk("ver_a", time.Date(2026, 1, 31, 23, 30, 0, 0, time.UTC)),
		mk("ver_c", time.Date(2025, 12, 31, 12, 0, 0, 0, time.UTC)), // 32 天前，出 30 天窗
	}
	policy := versioning.Policy{Mode: versioning.ModeTiered, Recent: 1, TenMinute: 2, Hourly: 2, Daily: 3, MaxBytes: 2 << 30}

	retained, pruned, _ := versioning.PlanTiered(versions, "ver_b", now, policy)

	kept := idSet(retained)
	if !kept["ver_a"] || !kept["ver_b"] {
		t.Fatalf("跨月两个日检查点应都在: ver_a=%v ver_b=%v", kept["ver_a"], kept["ver_b"])
	}
	if !idSet(pruned)["ver_c"] {
		t.Fatalf("上上月旧档 ver_c 应被清理")
	}
	if got := kindOf(retained, "ver_a"); got != "ten_minute" {
		t.Fatalf("ver_a kind = %q，期望 ten_minute", got)
	}
}

// TestPlanTieredDSTSpringForward 验收第 6 条（夏令时）：
// 2026-03-08 美国东部春令时，本地钟 02:00 直接跳到 03:00。
// 桶计算只看 UTC 绝对时刻：本地 01:30 EST（06:30Z）与 03:30 EDT（07:30Z）
// 相距 1 小时，应落在两个不同的小时桶里、都保留。
func TestPlanTieredDSTSpringForward(t *testing.T) {
	est := time.FixedZone("EST", -5*3600)
	edt := time.FixedZone("EDT", -4*3600)
	now := time.Date(2026, 3, 8, 4, 0, 0, 0, edt) // 08:00Z
	versions := []versioning.Version{
		mk("ver_b", time.Date(2026, 3, 8, 3, 30, 0, 0, edt)), // 07:30Z，current
		mk("ver_a", time.Date(2026, 3, 8, 1, 30, 0, 0, est)), // 06:30Z
	}
	policy := versioning.Policy{Mode: versioning.ModeTiered, Recent: 1, TenMinute: 1, Hourly: 2, Daily: 2, MaxBytes: 2 << 30}

	retained, pruned, _ := versioning.PlanTiered(versions, "ver_b", now, policy)

	kept := idSet(retained)
	if !kept["ver_a"] || !kept["ver_b"] {
		t.Fatalf("夏令时两侧的小时检查点应都在: ver_a=%v ver_b=%v", kept["ver_a"], kept["ver_b"])
	}
	if len(pruned) != 0 {
		t.Fatalf("不应有裁剪，实际 %v", idSet(pruned))
	}
	if got := kindOf(retained, "ver_a"); got != "hourly" {
		t.Fatalf("ver_a kind = %q，期望 hourly（UTC 桶，与本地钟跳变无关）", got)
	}
}

// TestPlanTieredSameSecondWrites 验收第 6 条（同一秒多次写入）：
// 同一秒的多个版本入参有序（与 created_at DESC 查询的稳定性约定一致），
// recent 环之外只留桶内第一个，其余同秒版本被裁。
func TestPlanTieredSameSecondWrites(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	sameSecond := now
	versions := []versioning.Version{
		mk("ver_a", sameSecond), // current，同一秒第一个
		mk("ver_b", sameSecond),
		mk("ver_c", sameSecond),
		mk("ver_old", now.Add(-10*24*time.Hour)),
	}
	policy := versioning.Policy{Mode: versioning.ModeTiered, Recent: 1, TenMinute: 1, Hourly: 1, Daily: 2, MaxBytes: 2 << 30}

	retained, pruned, _ := versioning.PlanTiered(versions, "ver_a", now, policy)

	kept := idSet(retained)
	prunedSet := idSet(pruned)
	if !kept["ver_a"] {
		t.Fatalf("current ver_a 被裁掉")
	}
	if !prunedSet["ver_b"] || !prunedSet["ver_c"] {
		t.Fatalf("同一秒的后续写入 ver_b/ver_c 应被裁，实际保留 %v", kept)
	}
	if !kept["ver_old"] {
		t.Fatalf("10 天前的日检查点 ver_old 被裁掉")
	}
	if got := kindOf(retained, "ver_old"); got != "daily" {
		t.Fatalf("ver_old kind = %q，期望 daily", got)
	}
}

// ---------- 退化输入 ----------

// TestPlanTieredEmptyInput 空输入不 panic、不产生保留或裁剪。
func TestPlanTieredEmptyInput(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	retained, pruned, capped := versioning.PlanTiered(nil, "", now, versioning.DefaultPolicy(versioning.ModeTiered))
	if len(retained) != 0 || len(pruned) != 0 || capped {
		t.Fatalf("空输入得到 保留 %d / 裁剪 %d / capped=%v", len(retained), len(pruned), capped)
	}
}
