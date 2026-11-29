// 本文件实现服务端 snapshots 子命令（P1-3.2）：
//
//	archivesync snapshots                  列最近快照运行记录（人话表，80 列不折行）
//	archivesync snapshots verify <dir>     manifest 全量对账（缺失/哈希不符/孤儿 + 退出码）
//
// 与 archivesync-agent 的 commands 子命令同一套人话化约定：固定列宽按终端显示
// 宽度对齐（CJK 计 2 列），超长截断不折行。宽度辅助函数在 internal/agent/view.go
// 有同款实现（那边未导出且属客户端域，这里按最小集重写——与 snapshot 包重写
// safeStorageKey 同一先例）。
//
// 对账语义（设计 §3.5 第 1 步 / 母版 §5.6）：以 manifest.json 为唯一真相源，
// 逐 storage_key 校验文件存在 + SHA-256；「副本有、清单不再引用」的文件列为
// 孤儿（保留策略对象文件只增不减，孤儿是预期产物，不影响完整性判定）。
// 任何缺失或哈希不符 → 返回错误（main 分发块打印后以退出码 1 结束）；
// 全部通过（可带孤儿）→ 返回 nil（退出 0）。
package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"archivesync/server/internal/snapshot"
)

// runSubcommand 分发服务端子命令。
//
// 分发注册集中在这一个函数（P1-3.2 落地）：main.go 的入口块只做「第一个参数
// 不以 - 开头即视为子命令」的判定并调用这里。P1-3.3 将在此并集
// restore-from-snapshot——合并冲突按并集解决，各自新增 case 即可。
func runSubcommand(args []string, stdout io.Writer) error {
	switch args[0] {
	case "snapshots":
		return cmdSnapshots(args[1:], stdout)
	case "help", "-h", "--help":
		fmt.Fprint(stdout, serverSubcommandUsage())
		return nil
	default:
		return fmt.Errorf("未知子命令 %q（可用子命令: snapshots；无参数或 -config 启动服务端进程）", args[0])
	}
}

// serverSubcommandUsage 是子命令的用法说明（help 子命令与未知命令报错引用）。
func serverSubcommandUsage() string {
	return `archivesync — ArchiveSync 私有服务端

不带子命令（或只用 -config 等标志）时启动服务端进程。服务端子命令:

  snapshots [-config archivesync.json] [-limit 20]
      列出第二副本最近的快照运行记录（时间/触发/状态/复制/结果）
  snapshots verify <dest_dir>
      对第二副本做清单全量对账：逐 storage_key 校验文件存在与 SHA-256，
      列出缺失 / 哈希不符 / 孤儿三类清单；任何缺失或不符以非零退出
`
}

// cmdSnapshots 是 snapshots 子命令入口：不带参数（或只有 flag）列最近 runs；
// `snapshots verify <dest_dir>` 分流到对账（verify 带位置参数，必须先于 flag 解析判定）。
func cmdSnapshots(args []string, stdout io.Writer) error {
	if len(args) > 0 && args[0] == "verify" {
		return cmdSnapshotsVerify(args[1:], stdout)
	}
	fs := flag.NewFlagSet("snapshots", flag.ContinueOnError)
	configPath := fs.String("config", defaultConfigFile, "服务端配置文件路径")
	limit := fs.Int("limit", 20, "最多列多少条")
	if err := fs.Parse(args); err != nil {
		return err
	}
	sec, err := readSnapshotConfig(*configPath)
	if err != nil {
		return err
	}
	destDir := strings.TrimSpace(sec.DestDir)
	if destDir == "" {
		return errors.New("snapshot.dest_dir 未配置（第二副本快照未启用；先在服务端配置文件启用快照）")
	}
	entries, err := snapshot.ReadRunRecords(destDir)
	if err != nil {
		return fmt.Errorf("读取快照运行记录失败: %w", err)
	}
	fmt.Fprint(stdout, formatSnapshotsRuns(entries, *limit, time.Now()))
	return nil
}

// readSnapshotConfig 只读配置文件的 snapshot 段（CLI 展示用途）：
// 不做服务端启动校验（enabled 与 dest_dir 的强约束只在 loadConfig 里管进程）。
func readSnapshotConfig(path string) (snapshotConfig, error) {
	body, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return snapshotConfig{}, fmt.Errorf("未找到配置文件 %s（第二副本快照未配置）", path)
	}
	if err != nil {
		return snapshotConfig{}, fmt.Errorf("读取配置文件 %s 失败: %w", path, err)
	}
	// 与 loadConfig 同口径：剥掉 Windows 记事本 / PowerShell 写入的 UTF-8 BOM。
	body = bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF})
	var cfg struct {
		Snapshot snapshotConfig `json:"snapshot"`
	}
	if err := json.Unmarshal(body, &cfg); err != nil {
		return snapshotConfig{}, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
	}
	return cfg.Snapshot, nil
}

// cmdSnapshotsVerify 对第二副本做 manifest 全量对账（D7 / 母版 §5.6）。
//
// 报告永远先打到 stdout（给人看与归档），缺失或不符再返回错误——main 分发块
// 打印单行原因并以退出码 1 结束；全过（可带孤儿）返回 nil，退出 0。
func cmdSnapshotsVerify(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("snapshots verify", flag.ContinueOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) != 1 {
		return errors.New("用法: archivesync snapshots verify <dest_dir>（第二副本根目录）")
	}
	rep, err := verifySnapshotDir(rest[0])
	if err != nil {
		return err
	}
	fmt.Fprint(stdout, formatSnapshotVerifyReport(rep))
	if len(rep.Missing) > 0 || len(rep.Mismatch) > 0 {
		return fmt.Errorf("第二副本对账未通过: 缺失 %d · 哈希不符 %d（副本内容与清单不一致，恢复前必须先处理）",
			len(rep.Missing), len(rep.Mismatch))
	}
	return nil
}

// snapshotHashMismatch 是哈希不符的单条记录（期望/实得都是完整 hex，展示时截短）。
type snapshotHashMismatch struct {
	Key  string
	Want string
	Got  string
}

// snapshotVerifyReport 是一次对账的结果（纯数据，渲染与退出码判定都基于它）。
type snapshotVerifyReport struct {
	DestDir  string
	Manifest *snapshot.Manifest
	// Checked 是实际逐文件校验过的版本数（= manifest 覆盖的全部版本）。
	Checked  int
	Missing  []string // 清单有、副本无（含存在但不可读）
	Mismatch []snapshotHashMismatch
	Orphans  []string // 副本有、清单不再引用（objects/ 下的相对路径）
}

// verifySnapshotDir 对 dest_dir 做全量对账。manifest 缺失或损坏一律显式报错：
// 绝不能把「读不到清单」当成「空清单」——那会把整份副本误判为完整。
func verifySnapshotDir(destDir string) (*snapshotVerifyReport, error) {
	m, err := snapshot.LoadManifest(destDir)
	if err != nil {
		return nil, err
	}
	if m == nil {
		return nil, fmt.Errorf("manifest.json 不存在于 %s（第二副本还没有快照，或目录不对）", destDir)
	}

	rep := &snapshotVerifyReport{DestDir: destDir, Manifest: m}
	covered := make(map[string]bool)
	for _, obj := range m.Objects {
		for _, v := range obj.Versions {
			covered[v.StorageKey] = true
			rep.Checked++
			body, err := os.ReadFile(filepath.Join(destDir, filepath.FromSlash(v.StorageKey)))
			if err != nil {
				rep.Missing = append(rep.Missing, v.StorageKey)
				continue
			}
			sum := sha256.Sum256(body)
			if got := hex.EncodeToString(sum[:]); got != v.ContentHash {
				rep.Mismatch = append(rep.Mismatch, snapshotHashMismatch{
					Key: v.StorageKey, Want: v.ContentHash, Got: got,
				})
			}
		}
	}

	// 孤儿：objects/ 下存在、manifest 不再引用的文件。objects/ 不存在（从未
	// 复制过任何版本）时没有孤儿可列。
	objectsRoot := filepath.Join(destDir, "objects")
	if _, statErr := os.Stat(objectsRoot); statErr == nil {
		walkErr := filepath.WalkDir(objectsRoot, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			rel, err := filepath.Rel(destDir, path)
			if err != nil {
				return err
			}
			if key := filepath.ToSlash(rel); !covered[key] {
				rep.Orphans = append(rep.Orphans, key)
			}
			return nil
		})
		if walkErr != nil {
			return nil, fmt.Errorf("遍历副本 objects 目录失败: %w", walkErr)
		}
		sort.Strings(rep.Orphans)
	}
	return rep, nil
}

// formatSnapshotVerifyReport 渲染对账报告（stdout 归档件就是这个文本）。
func formatSnapshotVerifyReport(rep *snapshotVerifyReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "第二副本: %s\n", rep.DestDir)
	m := rep.Manifest
	fmt.Fprintf(&b, "清单: %d 个对象 · %d 个版本 · %s · 最近快照 %s\n\n",
		m.ObjectCount, m.VersionCount, humanBytes(m.TotalBytes), m.LastSnapshotAt)

	switch {
	case len(rep.Missing) == 0 && len(rep.Mismatch) == 0 && rep.Checked == 0:
		b.WriteString("对账通过: 清单没有任何版本（空快照）\n")
	case len(rep.Missing) == 0 && len(rep.Mismatch) == 0:
		fmt.Fprintf(&b, "对账通过: %d 个版本逐一存在且 SHA-256 已校验\n", rep.Checked)
	default:
		if len(rep.Missing) > 0 {
			fmt.Fprintf(&b, "缺失 %d 个:\n", len(rep.Missing))
			for _, k := range rep.Missing {
				fmt.Fprintf(&b, "  %s\n", k)
			}
		}
		if len(rep.Mismatch) > 0 {
			fmt.Fprintf(&b, "哈希不符 %d 个:\n", len(rep.Mismatch))
			for _, mm := range rep.Mismatch {
				fmt.Fprintf(&b, "  %s\n", mm.Key)
				fmt.Fprintf(&b, "    期望 %s 实得 %s\n", shortHashForVerify(mm.Want), shortHashForVerify(mm.Got))
			}
		}
		fmt.Fprintf(&b, "对账未通过: 缺失 %d · 哈希不符 %d\n", len(rep.Missing), len(rep.Mismatch))
	}
	if len(rep.Orphans) > 0 {
		fmt.Fprintf(&b, "孤儿（副本有、清单不再引用）: %d 个\n", len(rep.Orphans))
		for _, k := range rep.Orphans {
			fmt.Fprintf(&b, "  %s\n", k)
		}
	}
	return b.String()
}

// shortHashForVerify 把哈希截成可辨认的 16 位（期望/实得同行不折行的预算内）。
func shortHashForVerify(h string) string {
	h = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(h)), "sha256:")
	if len(h) > 16 {
		return h[:16] + "…"
	}
	return h
}

// ---- 人话表渲染（列宽预算 80，与 agent history/commands 同一约定） ----

// 终端显示列宽预算：20+1+8+1+8+1+8+1+32 = 80。
// 时间列 20 = 11（MM-dd HH:mm）+1（·）+8（最长「59分钟前」）；结果列吃剩余预算。
const (
	snapColTime   = 20
	snapColTrig   = 8
	snapColStat   = 8
	snapColCopy   = 8
	snapColResult = 32
	snapGap       = " "
)

// formatSnapshotsRuns 渲染 snapshots 子命令的完整输出：标题 + 空行 + 表格，
// 最新一条在最上面（entries 按文件名升序传入，倒序渲染）。
func formatSnapshotsRuns(entries []snapshot.RunEntry, limit int, now time.Time) string {
	if len(entries) == 0 {
		return "没有快照记录\n"
	}
	if limit <= 0 {
		limit = 20
	}
	shown := entries
	if len(entries) > limit {
		shown = entries[len(entries)-limit:]
	}
	var b strings.Builder
	if len(shown) < len(entries) {
		fmt.Fprintf(&b, "共 %d 条快照记录（显示最近 %d 条）：\n\n", len(entries), len(shown))
	} else {
		fmt.Fprintf(&b, "共 %d 条快照记录：\n\n", len(shown))
	}
	b.WriteString(fitDisplay("时间", snapColTime) + snapGap)
	b.WriteString(fitDisplay("触发", snapColTrig) + snapGap)
	b.WriteString(fitDisplay("状态", snapColStat) + snapGap)
	b.WriteString(fitDisplay("复制", snapColCopy) + snapGap)
	b.WriteString("结果\n")
	for i := len(shown) - 1; i >= 0; i-- {
		b.WriteString(snapshotsRow(shown[i].RunRecord, now))
		b.WriteByte('\n')
	}
	return b.String()
}

// snapshotsRow 渲染一行运行记录（不含换行）。复制与校验恒等（引擎口径：
// SHA-256 对账通过才算复制成功），单列展示；结果列成功给覆盖摘要、失败给
// 单行原因（完整明细在 runs/<ts>.json）。
func snapshotsRow(rec snapshot.RunRecord, now time.Time) string {
	var b strings.Builder
	b.WriteString(fitDisplay(snapTimeCell(rec.StartedAt, now), snapColTime))
	b.WriteString(snapGap)
	b.WriteString(fitDisplay(snapshotTriggerLabel(rec.Trigger), snapColTrig))
	b.WriteString(snapGap)
	b.WriteString(fitDisplay(snapshotStatusLabel(rec.Status), snapColStat))
	b.WriteString(snapGap)
	b.WriteString(fitDisplay(fmt.Sprintf("%d 个", rec.CopiedFiles), snapColCopy))
	b.WriteString(snapGap)
	b.WriteString(fitDisplay(snapshotsResultCell(rec), snapColResult))
	return b.String()
}

// snapshotsResultCell 计算结果列：成功 = 覆盖摘要；失败 = 单行原因；空错误显示 -。
func snapshotsResultCell(rec snapshot.RunRecord) string {
	if rec.Status != "success" {
		if strings.TrimSpace(rec.Error) == "" {
			return "-"
		}
		return rec.Error
	}
	return fmt.Sprintf("覆盖 %d 版 · %s", rec.VersionCount, humanBytes(rec.TotalBytes))
}

// snapshotTriggerLabel 把触发方式映射成术语表文案；未知的原样展示（截断兜底）。
func snapshotTriggerLabel(trigger string) string {
	switch trigger {
	case "schedule":
		return "定时"
	case "startup":
		return "启动补跑"
	case "manual":
		return "手动"
	default:
		return trigger
	}
}

// snapshotStatusLabel 把运行状态映射成文案；未知的原样展示（不崩溃、不臆断）。
func snapshotStatusLabel(status string) string {
	switch status {
	case "success":
		return "成功"
	case "failed":
		return "失败"
	default:
		return status
	}
}

// snapTimeCell 把 RFC3339 时间转成本地绝对时间 + 相对时间（与 agent history
// 同一展示约定：now 决定时区，解析失败原样返回并靠截断兜底）。
func snapTimeCell(created string, now time.Time) (cell string) {
	t, err := time.Parse(time.RFC3339, created)
	if err != nil {
		return created
	}
	t = t.In(now.Location())
	abs := t.Format("01-02 15:04")
	d := now.Sub(t)
	var rel string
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
	return abs + "·" + rel
}

// humanBytes 把字节数转成人话：1023 B → 1.0 KB → 999.9 MB → 999.9 GB。
// 同一档内超过 1000 就进位，保证任何值最多占 8 个显示列。
func humanBytes(n int64) string {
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

// ---- 终端显示宽度辅助（与 internal/agent/view.go 同款，见文件头注记） ----

// runeWidth 按终端惯例计算单个字符的显示列宽：控制字符 0 列，CJK/全角等
// East Asian Wide 2 列，其余 1 列。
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
// （不会把一个 CJK 字符切半）。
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
