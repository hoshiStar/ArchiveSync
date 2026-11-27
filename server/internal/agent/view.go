package agent

import (
	"fmt"
	"strings"
	"time"
)

// history 的人话化渲染（P0-3.3）。
//
// 目标：非开发者一眼能看懂「这一版是什么时候、什么类型、来自哪台设备」。
// 列顺序固定为：时间（本地 + 相对）、类型、设备、大小、版本 ID（最后一列），
// ver_ 不再第一列；整表按终端显示宽度对齐，任何行不超过 80 列（CJK 按 2 列计）。
//
// 文案走术语表：当前 / 最近 / 检查点 / 已固定 / 恢复前；不认识的 kind 显示
// 「历史」，不崩溃、不把枚举字面量亮给用户（与 P0-2.4 iOS 侧同一口径）。

// 终端显示列宽预算：20+1+8+1+10+1+8+1+28 = 78 ≤ 80。
// 相对时间最长「59分钟前」= 8 列，所以时间列 20 = 11（MM-dd HH:mm）+1（·）+8。
const (
	historyColTime   = 20
	historyColKind   = 8  // 已固定 = 6 列，留 2 列余量
	historyColDevice = 10 // dev_ + 6 位 hex
	historyColSize   = 8  // 999.9 MB / 999.9 GB
	historyColVer    = 28 // ver_ + 24 位 hex，完整展示（rollback 要复制）
	historyGap       = " "
)

// FormatHistory 渲染 history 的完整输出：对象/当前两行 + 空行 + 表格。
// now 决定相对时间与时区（展示用 now 的位置，测试可注入固定时钟）。
func FormatHistory(list VersionList, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "对象 %s\n", list.ObjectID)
	fmt.Fprintf(&b, "当前 %s · 保留上限 %d 个\n\n", list.CurrentVersionID, list.RetainedLimit)
	b.WriteString(fitDisplay("时间", historyColTime) + historyGap)
	b.WriteString(fitDisplay("类型", historyColKind) + historyGap)
	b.WriteString(fitDisplay("设备", historyColDevice) + historyGap)
	b.WriteString(fitDisplay("大小", historyColSize) + historyGap)
	b.WriteString("版本ID\n")
	for _, v := range list.Versions {
		b.WriteString(historyRow(v, now))
		b.WriteByte('\n')
	}
	return b.String()
}

// historyRow 渲染一行版本（不含换行），列间用单空格对齐。
func historyRow(v Version, now time.Time) string {
	abs, rel := FormatVersionTime(v.CreatedAt, now)
	timeCell := rel
	switch {
	case abs == "":
	case rel == "":
		timeCell = abs
	default:
		timeCell = abs + "·" + rel
	}
	var b strings.Builder
	b.WriteString(fitDisplay(timeCell, historyColTime))
	b.WriteString(historyGap)
	b.WriteString(fitDisplay(VersionKindLabel(v), historyColKind))
	b.WriteString(historyGap)
	b.WriteString(fitDisplay(ShortDeviceID(v.DeviceID), historyColDevice))
	b.WriteString(historyGap)
	b.WriteString(fitDisplay(HumanSize(v.Size), historyColSize))
	b.WriteString(historyGap)
	b.WriteString(fitDisplay(v.ID, historyColVer))
	return b.String()
}

// VersionKindLabel 把版本的内部字段映射成术语表文案。
// 当前版本优先显示「当前」；固定优先于 kind（手动固定与恢复前固定都可能带 kind）。
func VersionKindLabel(v Version) string {
	switch {
	case v.IsCurrent:
		return "当前"
	case v.Pinned, v.CheckpointKind == "manual":
		return "已固定"
	case v.CheckpointKind == "pre_restore":
		return "恢复前"
	case v.CheckpointKind == "ten_minute", v.CheckpointKind == "hourly", v.CheckpointKind == "daily":
		return "检查点"
	case v.CheckpointKind == "recent":
		return "最近"
	default:
		return "历史"
	}
}

// FormatVersionTime 把 RFC3339 时间转成本地绝对时间 + 相对时间。
// 展示时区取 now 的位置（生产传 time.Now()，即本地时区；测试传固定时钟）。
// 解析失败返回原始字符串与空相对时间，调用方照常截断显示，不报错。
func FormatVersionTime(created string, now time.Time) (abs, rel string) {
	t, err := time.Parse(time.RFC3339, created)
	if err != nil {
		return created, ""
	}
	t = t.In(now.Location())
	abs = t.Format("01-02 15:04")
	d := now.Sub(t)
	switch {
	case d < time.Minute: // 含时钟偏差导致的未来时间
		rel = "刚刚"
	case d < time.Hour:
		rel = fmt.Sprintf("%d分钟前", int(d.Minutes()))
	case d < 24*time.Hour:
		rel = fmt.Sprintf("%d小时前", int(d.Hours()))
	case d < 30*24*time.Hour:
		rel = fmt.Sprintf("%d天前", int(d.Hours()/24))
	default:
		rel = "更早"
	}
	return abs, rel
}

// HumanSize 把字节数转成人话：1023 B → 1.0 KB → 999.9 MB → 999.9 GB。
// 同一档内超过 1000 就进位，保证任何值最多占 8 个显示列。
func HumanSize(n int64) string {
	f := float64(n)
	if f < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	for _, u := range []string{"KB", "MB", "GB"} {
		f /= 1024
		if f < 1000 || u == "GB" {
			return fmt.Sprintf("%.1f %s", f, u)
		}
	}
	return fmt.Sprintf("%.1f GB", f)
}

// ShortDeviceID 把 28 字符的 dev_... 截成不超过 10 列的短 ID（history 80 列预算）；
// 完整 ID 服务端与详情侧才有，CLI 只需要「能认出是哪台设备」。空值显示 -。
// 不负责补齐对齐，对齐由 historyRow 的 fitDisplay 完成。
func ShortDeviceID(id string) string {
	if strings.TrimSpace(id) == "" {
		return "-"
	}
	if displayWidth(id) <= historyColDevice {
		return id
	}
	return fitDisplay(id, historyColDevice)
}

// runeWidth 按终端惯例计算单个字符的显示列宽：
// 控制字符 0 列，CJK/全角/emoji 等 East Asian Wide 2 列，其余 1 列。
func runeWidth(r rune) int {
	switch {
	case r < 32, r >= 0x7F && r < 0xA0:
		return 0
	case isWideRune(r):
		return 2
	default:
		return 1
	}
}

func isWideRune(r rune) bool {
	switch {
	case r >= 0x1100 && r <= 0x115F, // Hangul Jamo
		r >= 0x2E80 && r <= 0x303E, // CJK 部首、康熙部首
		r >= 0x3041 && r <= 0x33FF, // 假名、CJK 符号
		r >= 0x3400 && r <= 0x4DBF, // CJK 扩展 A
		r >= 0x4E00 && r <= 0x9FFF, // CJK 基本区
		r >= 0xA000 && r <= 0xA4CF, // 彝文
		r >= 0xAC00 && r <= 0xD7A3, // Hangul 音节
		r >= 0xF900 && r <= 0xFAFF, // CJK 兼容
		r >= 0xFE30 && r <= 0xFE4F, // CJK 兼容形式
		r >= 0xFF00 && r <= 0xFF60, // 全角形式
		r >= 0xFFE0 && r <= 0xFFE6, // 全角符号
		r >= 0x1F300 && r <= 0x1F64F,
		r >= 0x1F900 && r <= 0x1F9FF: // emoji
		return true
	}
	return false
}

// displayWidth 计算字符串占用的终端列宽（这就是「80 列不折行」的度量单位）。
func displayWidth(s string) int {
	w := 0
	for _, r := range s {
		w += runeWidth(r)
	}
	return w
}

// fitDisplay 把字符串对齐到指定显示宽度：不足补空格，超长按列宽截断
// （不会把一个 CJK 字符切半，也不会因为截断点在宽字符前面而少一格）。
func fitDisplay(s string, w int) string {
	dw := displayWidth(s)
	if dw == w {
		return s
	}
	if dw < w {
		return s + strings.Repeat(" ", w-dw)
	}
	var b strings.Builder
	cur := 0
	for _, r := range s {
		rw := runeWidth(r)
		if cur+rw > w {
			break
		}
		b.WriteRune(r)
		cur += rw
	}
	for cur < w {
		b.WriteByte(' ')
		cur++
	}
	return b.String()
}
