package agent

import (
	"strings"
	"testing"
	"time"
)

// viewNow 是渲染测试的固定时钟：所有用例用同一时区，abs/rel 可精确断言。
var viewNow = time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)

// displayWidth 按终端列宽计算（CJK 等 East Asian Wide 字符按 2 列计）。
// 它本身就是被测实现的一部分：FormatHistory 的 80 列承诺由它守护。
func TestDisplayWidth(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"", 0},
		{"ver_6b2d236c51a124388ec7724b", 28},
		{"已固定", 6},
		{"当前·已固定", 11},
		{"59分钟前", 8},
		{"ab", 2},
	}
	for _, c := range cases {
		if got := displayWidth(c.in); got != c.want {
			t.Errorf("displayWidth(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestVersionKindLabel(t *testing.T) {
	cases := []struct {
		name string
		v    Version
		want string
	}{
		{"当前版本优先显示当前", Version{IsCurrent: true, CheckpointKind: "recent"}, "当前"},
		{"recent 映射最近", Version{CheckpointKind: "recent"}, "最近"},
		{"ten_minute 映射检查点", Version{CheckpointKind: "ten_minute"}, "检查点"},
		{"hourly 映射检查点", Version{CheckpointKind: "hourly"}, "检查点"},
		{"daily 映射检查点", Version{CheckpointKind: "daily"}, "检查点"},
		{"manual 映射已固定", Version{CheckpointKind: "manual"}, "已固定"},
		{"pre_restore 映射恢复前", Version{CheckpointKind: "pre_restore"}, "恢复前"},
		{"pinned 优先于 kind", Version{Pinned: true, CheckpointKind: "recent"}, "已固定"},
		{"未知 kind 显示历史", Version{CheckpointKind: "future_kind"}, "历史"},
		{"空 kind 显示历史", Version{}, "历史"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := VersionKindLabel(c.v); got != c.want {
				t.Errorf("VersionKindLabel(%+v) = %q, want %q", c.v, got, c.want)
			}
		})
	}
}

func TestHumanSize(t *testing.T) {
	cases := []struct {
		in   int64
		want string
	}{
		{0, "0 B"},
		{41, "41 B"},
		{1023, "1023 B"},
		{1024, "1.0 KB"},
		{44_199_736, "42.2 MB"},
		{2 << 30, "2.0 GB"},
	}
	for _, c := range cases {
		if got := HumanSize(c.in); got != c.want {
			t.Errorf("HumanSize(%d) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestShortDeviceID(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "-"},
		{"dev_0123456789abcdef01234567", "dev_012345"},
		{"dev_x", "dev_x"},
	}
	for _, c := range cases {
		if got := ShortDeviceID(c.in); got != c.want {
			t.Errorf("ShortDeviceID(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFormatVersionTime(t *testing.T) {
	cases := []struct {
		name    string
		created string
		now     time.Time
		wantAbs string
		wantRel string
	}{
		{"59 分钟前取分钟桶", "2026-11-28T11:01:00Z", viewNow, "11-28 11:01", "59分钟前"},
		{"60 分钟前进小时桶", "2026-11-28T11:00:00Z", viewNow, "11-28 11:00", "1小时前"},
		{"23 小时前", "2026-11-27T13:00:00Z", viewNow, "11-27 13:00", "23小时前"},
		{"24 小时前进天桶", "2026-11-27T12:00:00Z", viewNow, "11-27 12:00", "1天前"},
		{"29 天前", "2026-10-30T12:00:00Z", viewNow, "10-30 12:00", "29天前"},
		{"30 天前显示更早", "2026-10-29T12:00:00Z", viewNow, "10-29 12:00", "更早"},
		{"1 分钟内显示刚刚", "2026-11-28T11:59:30Z", viewNow, "11-28 11:59", "刚刚"},
		{"未来时间（时钟偏差）显示刚刚", "2026-11-28T12:05:00Z", viewNow, "11-28 12:05", "刚刚"},
		{"带时区偏移的输入按固定时钟时区显示", "2026-11-28T20:30:00+08:00", viewNow, "11-28 12:30", "刚刚"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			abs, rel := FormatVersionTime(c.created, c.now)
			if abs != c.wantAbs || rel != c.wantRel {
				t.Errorf("FormatVersionTime(%q) = (%q, %q), want (%q, %q)",
					c.created, abs, rel, c.wantAbs, c.wantRel)
			}
		})
	}
}

// historyRow 是 FormatHistory 对单版本输出的行（显示宽度对齐后的单行）。
// 断言列顺序：时间、类型、设备、大小、版本 ID（最后一列）。
func TestHistoryRowOrder(t *testing.T) {
	v := Version{
		ID:             "ver_6b2d236c51a124388ec7724b",
		Size:           44_199_736,
		ContentHash:    "sha256:3937819eac56",
		DeviceID:       "dev_0123456789abcdef01234567",
		CreatedAt:      "2026-11-28T11:01:00Z",
		IsCurrent:      false,
		CheckpointKind: "manual",
	}
	row := historyRow(v, viewNow)
	if strings.Contains(row, "\t") {
		t.Errorf("行不应包含 tab（对齐由显示宽度完成）：%q", row)
	}
	if strings.HasPrefix(row, "ver_") {
		t.Errorf("版本 ID 不能出现在第一列（时间列）：%q", row)
	}
	if !strings.HasSuffix(strings.TrimRight(row, " "), v.ID) {
		t.Errorf("版本 ID 应完整出现在最后一列：%q", row)
	}
	order := []string{"11-28 11:01", "59分钟前", "已固定", "dev_012345", "42.2 MB", v.ID}
	pos := -1
	for _, part := range order {
		i := strings.Index(row, part)
		if i < 0 {
			t.Fatalf("行缺 %q：%q", part, row)
		}
		if i <= pos {
			t.Errorf("列顺序错：%q 出现在 %q 之后：%q", part, row[max(pos, 0):pos+8], row)
		}
		pos = i
	}
}

func TestFormatHistoryFits80Columns(t *testing.T) {
	// 最坏组合：相对时间最长（59分钟前）、类型最宽（已固定）、设备 28 字符、
	// 大小 8 列、版本 ID 28 字符——所有行都必须 ≤ 80 显示列。
	list := VersionList{
		ObjectID:         "obj_acb5a2b2c949d9f1d222cfd3",
		CurrentVersionID: "ver_6b2d236c51a124388ec7724b",
		RetainedLimit:    5,
		Versions: []Version{
			{ID: "ver_6b2d236c51a124388ec7724b", Size: 1_047_556_096, DeviceID: "dev_0123456789abcdef01234567",
				CreatedAt: "2026-11-28T11:01:00Z", IsCurrent: true, CheckpointKind: "recent"},
			{ID: "ver_5b2d236c51a124388ec7724b", Size: 999_999_999, DeviceID: "dev_ffffffffffffffffffffffff",
				CreatedAt: "2026-11-28T11:01:00Z", CheckpointKind: "manual"},
			{ID: "ver_4b2d236c51a124388ec7724b", Size: 41, DeviceID: "",
				CreatedAt: "2026-10-29T12:00:00Z", CheckpointKind: "pre_restore"},
			{ID: "ver_3b2d236c51a124388ec7724b", Size: 41, DeviceID: "dev_aaaaaaaaaaaaaaaaaaaaaaaa",
				CreatedAt: "not-a-time", CheckpointKind: "future_kind"},
		},
	}
	out := FormatHistory(list, viewNow)
	t.Logf("渲染结果（\\n 后为行边界）：\n%s", out)
	for i, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if w := displayWidth(line); w > 80 {
			t.Errorf("第 %d 行宽 %d > 80：%q", i+1, w, line)
		}
	}
	if !strings.Contains(out, "当前") {
		t.Errorf("当前版本应有「当前」标记：%s", out)
	}
	if !strings.Contains(out, "历史") {
		t.Errorf("未知 kind 应显示「历史」不崩溃：%s", out)
	}
	// ver_ 不再是每行第一列：所有数据行的行首都不该是 ver_。
	for _, line := range strings.Split(strings.TrimRight(out, "\n"), "\n") {
		if strings.HasPrefix(line, "ver_") {
			t.Errorf("数据行不应以 ver_ 开头：%q", line)
		}
	}
}
