// restore.go 承载 restore-from-snapshot 子命令（P1-3.3，设计 §3.5/D8）：
// 从第二副本（快照目录）把全部版本文件与元数据库恢复到目标数据目录。
// 核心逻辑在 internal/restore，这里只做命令行解析、分发与摘要输出。
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"archivesync/server/internal/metadata"
	"archivesync/server/internal/restore"
)

// restoreUsage 是 restore-from-snapshot 的帮助文本。设计 §3.5 要求恢复
// 语义边界同时写进 --help 与演练手册（server/docs/snapshot-drill.md），
// 两处口径必须一致。
const restoreUsage = `用法: archivesync restore-from-snapshot <第二副本目录> -data-dir <目标数据目录> [-force]

从第二副本（快照目录）把全部版本文件与元数据库恢复到目标数据目录，
恢复完成后即可直接启动服务端验证。

步骤:
  1. 完整性校验: 逐个版本文件对账第二副本（存在 + SHA-256 与 manifest 一致）。
     缺失/不符会分列清单并以非零码退出，此时目标目录不会写入任何内容。
  2. 恢复对象文件: 已存在且哈希一致的跳过；内容不一致的报错退出（-force 也不覆盖）。
  3. 恢复元数据库: 写入 <目标数据目录>/` + metadata.DBFileName + `。

参数:
  -data-dir string   目标数据目录（必填）。用全新目录；现有服务端的数据目录必须先停用旧实例。
  -force             目标目录非空时放行。覆盖元数据库前会先移除旧的 <db> / <db>-wal / <db>-shm。
  -h                 显示本帮助。

恢复语义边界（详见 server/docs/snapshot-drill.md）:
  - 恢复的是快照时点的版本全集（含当前版本指针、已固定版本与检查点）;
  - 变更记录（changelog）从快照时点新起步, 快照之后新配对的设备需要重新配对;
  - 主存储与第二副本是同一台服务器的两次实例化, 不能同时运行。
`

// dispatchSubcommand 是服务端子命令的唯一注册处：恢复工具这类「一次性
// 动作」命令在这里接管，不走服务启动路径。返回 handled=false 表示不是
// 子命令，调用方继续按服务端启动流程处理。
//
// 合并约定（P1-3.3 ↔ P1-3.2）：P1-3.2 的 snapshots / snapshots verify 也是
// 子命令——合并时把它们的 case 并入这一个 switch（按并集解决冲突），
// 各子命令的实现函数独立成块，不交叉改动。
func dispatchSubcommand(args []string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "restore-from-snapshot":
		return true, runRestoreFromSnapshot(args[1:], os.Stdout)
	}
	return false, nil
}

// runRestoreFromSnapshot 执行子命令：解析参数 → 恢复 → 打印摘要。
// 帮助请求（-h/-help）打印后按成功返回；其余错误原样返回，由 main 以
// 非零码退出（任务卡验收：校验失败非零退出）。
func runRestoreFromSnapshot(args []string, stdout io.Writer) error {
	// 帮助文本走 stdout；flag 包的解析报错也在这里就地显示，最终错误再由
	// main 以非零码结束（stderr）。
	opts, err := parseRestoreFromSnapshotArgs(args, stdout)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil // 帮助文本已打印
		}
		return err
	}
	res, err := restore.Run(opts)
	if err != nil {
		return err
	}
	printRestoreSummary(res, stdout)
	return nil
}

// parseRestoreFromSnapshotArgs 解析子命令参数。
//
// flag 包遇到第一个位置参数就停止解析，而设计冻结的用法是
// `restore-from-snapshot <dest_dir> -data-dir <新dataDir> [-force]`——
// 副本目录在前、旗标在后。这里先把旗标参数挪到位置参数之前再交给
// flag 包，让文档里的写法与惯用的「旗标在前」写法都能用。
func parseRestoreFromSnapshotArgs(args []string, usageOut io.Writer) (restore.Options, error) {
	fs := flag.NewFlagSet("restore-from-snapshot", flag.ContinueOnError)
	fs.SetOutput(usageOut)
	dataDir := fs.String("data-dir", "", "目标数据目录（必填，全新目录）")
	force := fs.Bool("force", false, "目标目录非空时放行（覆盖元数据库前先清三件套）")
	fs.Usage = func() { fmt.Fprint(usageOut, restoreUsage) }

	var positional, flagArgs []string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			continue
		}
		flagArgs = append(flagArgs, arg)
		// 带值的旗标用裸写法时，把它的值一起挪到旗标区。
		if (arg == "-data-dir" || arg == "--data-dir") && i+1 < len(args) {
			i++
			flagArgs = append(flagArgs, args[i])
		}
	}
	if err := fs.Parse(flagArgs); err != nil {
		return restore.Options{}, err
	}
	if len(fs.Args()) > 0 {
		return restore.Options{}, fmt.Errorf("restore-from-snapshot: 未识别的参数 %q（用法见 --help）", fs.Args())
	}
	if len(positional) != 1 {
		fs.Usage()
		return restore.Options{}, fmt.Errorf("restore-from-snapshot: 需要 1 个第二副本目录参数，得到 %d 个", len(positional))
	}
	if strings.TrimSpace(*dataDir) == "" {
		return restore.Options{}, fmt.Errorf("restore-from-snapshot: 缺少 -data-dir（目标数据目录 data_dir 不能为空）")
	}
	return restore.Options{
		DestDir: positional[0],
		DataDir: strings.TrimSpace(*dataDir),
		Force:   *force,
	}, nil
}

// printRestoreSummary 输出恢复摘要与启动验证指引（设计 §3.5 第 4 步）。
// 文案只用术语表词汇：第二副本 / 快照 / 恢复演练 / 已校验。
func printRestoreSummary(res *restore.Result, stdout io.Writer) {
	fmt.Fprintf(stdout, "恢复完成（已校验）\n")
	fmt.Fprintf(stdout, "  第二副本: %s\n", res.DestDir)
	fmt.Fprintf(stdout, "  快照时间: %s\n", res.SnapshotAt)
	fmt.Fprintf(stdout, "  对象数: %d，版本数: %d，总字节: %d\n", res.ObjectCount, res.VersionCount, res.TotalBytes)
	fmt.Fprintf(stdout, "  对象文件: 复制 %d 个，跳过 %d 个（已存在且哈希一致）\n", res.CopiedFiles, res.SkippedFiles)
	fmt.Fprintf(stdout, "  元数据库: %s → %s\n", res.DBFile, filepath.Join(res.DataDir, metadata.DBFileName))
	if res.DBSource == restore.DBSourceDir {
		fmt.Fprintf(stdout, "  注意: 未找到成功快照记录，元数据库按第二副本 db/ 目录最新快照兜底恢复\n")
	}
	if res.DBReplaced {
		fmt.Fprintf(stdout, "  已覆盖目标目录旧元数据库（连同 -wal/-shm 旁路一并移除）\n")
	}
	fmt.Fprintf(stdout, "启动服务端验证:\n")
	fmt.Fprintf(stdout, "  archivesync -data-dir %s -listen 127.0.0.1:8080\n", res.DataDir)
	fmt.Fprintf(stdout, "  然后访问 http://127.0.0.1:8080/healthz 确认服务正常；核对无误后按 server/docs/snapshot-drill.md 完成恢复演练的抽查步骤。\n")
	fmt.Fprintf(stdout, "提醒: 恢复的是快照时点的版本全集，变更记录与设备状态回到快照时点（快照之后新配对的设备需要重新配对）；新旧两套实例不要同时运行。\n")
}
