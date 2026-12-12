// Command archivesync-agent 是桌面端存档同步 agent。
//
// 子命令：
//   - run       常驻监听（轮询 + 静默期 + 双采样），把本地存档变化传上云
//   - once      只跑一轮，用于验证与计划任务
//   - history   列某个存档对象的历史版本
//   - rollback  把服务端某个历史版本回滚，并下载到本地覆盖（原子替换）
//   - resolve   处置跨设备接力（conflicts 先列出待处置项）
//   - conflicts 列出待处置的接力（纯本地状态）
//   - commands  列出发给本机的恢复指令（手机发起的「恢复到 PC」，P1-2.2）
//   - targets   桌面端目标管理（P2-S4）：list/pause/resume/release/restore/delete/remove
//
// 与 iOS 客户端的分工：agent 负责「桌面游戏目录 ↔ 云端」；iOS 是遥控器，
// 只读浏览、发起恢复与回滚提示，不参与写入，避免两端同时往一个 Groovy
// 存档里塞不同内容。
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"archivesync/server/internal/agent"
)

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	var err error
	switch os.Args[1] {
	case "run":
		err = cmdRun(os.Args[2:], false)
	case "once":
		err = cmdRun(os.Args[2:], true)
	case "history":
		err = cmdHistory(os.Args[2:])
	case "rollback":
		err = cmdRollback(os.Args[2:])
	case "resolve":
		err = cmdResolve(os.Args[2:])
	case "conflicts":
		err = cmdConflicts(os.Args[2:])
	case "commands":
		err = cmdCommands(os.Args[2:])
	case "targets":
		err = cmdTargets(os.Args[2:])
	case "-h", "--help", "help":
		usage()
		return
	default:
		err = fmt.Errorf("未知子命令 %q", os.Args[1])
	}
	if err != nil {
		// rollback 沿用 FAILED 约定（P0-3.3）：单行原因，不吞 stderr，退出码非 0。
		// 换行压成空格，保证失败原因永远是一行，验被脚本与人工都能直接读。
		if os.Args[1] == "rollback" {
			fmt.Fprintf(os.Stderr, "FAILED %s\n", strings.ReplaceAll(err.Error(), "\n", " "))
		} else {
			fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		}
		os.Exit(1)
	}
}

func usage() {
	fmt.Print(`archivesync-agent — ArchiveSync 桌面存档同步

用法:
  archivesync-agent run       -config <config.json>            常驻监听
  archivesync-agent once      -config <config.json>            跑一轮后退出
  archivesync-agent history   -config <config.json> -target <id> [-path <相对路径>] [-limit 20]
  archivesync-agent rollback  -config <config.json> -target <id> [-path <相对路径>] -version <ver_id> [--force]
  archivesync-agent resolve   -config <config.json> -target <id> [-path <相对路径>] -keep local|remote|both
  archivesync-agent conflicts -config <config.json>
  archivesync-agent commands  -config <config.json> [-limit 20]
  archivesync-agent targets list   -config <config.json>
  archivesync-agent targets pause|resume|release|restore|remove -config <config.json> -target <id>
  archivesync-agent targets delete -config <config.json> -target <id> --yes

rollback 前会检查目标的 pause_when_running 进程：游戏在跑时默认拒绝（本地文件不动），
确认游戏已退出后重试，或加 --force 继续。成功后打印撤销命令（回到恢复前版本）。

令牌优先级: 配置 server.token → server.token_file → 环境变量 ARCHIVESYNC_TOKEN
`)
}

// setup 是三个命令共用的初始化：读配置、取令牌、连状态。
func setup(configPath string) (*agent.Config, *agent.Client, *agent.State, error) {
	cfg, err := agent.LoadConfig(configPath)
	if err != nil {
		return nil, nil, nil, err
	}
	token, err := cfg.Token(configPath)
	if err != nil {
		return nil, nil, nil, err
	}
	dir, err := cfg.StateDirPath(configPath)
	if err != nil {
		return nil, nil, nil, err
	}
	state, err := agent.LoadState(dir)
	if err != nil {
		return nil, nil, nil, err
	}
	return cfg, agent.NewClient(cfg.Server.BaseURL, token), state, nil
}

func findTarget(cfg *agent.Config, id string) (agent.Target, error) {
	for _, t := range cfg.Targets {
		if t.ID == id {
			return t, nil
		}
	}
	return agent.Target{}, fmt.Errorf("配置里没有 id=%s 的目标", id)
}

func cmdRun(args []string, once bool) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	config := fs.String("config", "config.json", "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, client, state, err := setup(*config)
	if err != nil {
		return err
	}
	logger := log.New(os.Stdout, "", log.LstdFlags)

	if once {
		// once 模式没有「两轮采样」的时间窗，所以显式等一个静默期让文件先落定，
		// 再手动喂两轮扫描（两轮之间 sleep 一个轮询间隔），行为与常驻模式一致。
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		syncer := agent.NewSyncer(cfg, client, state, logger)
		total := 0
		handoffs := 0
		for _, t := range cfg.Targets {
			sc := agent.NewScanner(t, 0)
			if _, _, err := sc.Ready(time.Now()); err != nil {
				return err
			}
			time.Sleep(cfg.PollInterval())
			outs, err := syncer.RunOnce(ctx, t, sc, time.Now())
			if err != nil {
				logger.Printf("[%s] %v", t.ID, err)
				continue
			}
			for _, o := range outs {
				switch {
				case o.Err != nil:
					fmt.Printf("FAILED  %-14s %-40s %v\n", o.TargetID, o.Rel, o.Err)
				case o.Action == "handoff":
					fmt.Printf("HANDOFF %-14s %-40s 云端有另一台设备的更新存档，等待处置（conflicts / resolve）\n", o.TargetID, o.Rel)
					handoffs++
				case o.Action == "uploaded":
					fmt.Printf("UPLOAD  %-14s %-40s %d B  %s -> %s\n", o.TargetID, o.Rel, o.Size, o.ObjectID, o.VersionID)
					total++
				case o.Action == "skipped":
					fmt.Printf("SKIP    %-14s %-40s 无变化\n", o.TargetID, o.Rel)
				}
			}
		}
		// 接力停住的文件没上传，不计入上传数；有待处置时单独说明，避免误导。
		switch {
		case handoffs > 0:
			fmt.Printf("本轮完成，上传 %d 个文件，%d 条接力待处置（conflicts 查看，resolve 处置）\n", total, handoffs)
		default:
			fmt.Printf("本轮完成，上传 %d 个文件\n", total)
		}
		// P0-4.1：once 轮次也补一次 changelog 拉取，保持与常驻模式同口径。
		syncer.PullChangelog(ctx)
		return nil
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return agent.NewSyncer(cfg, client, state, logger).Run(ctx)
}

// resolve 找出「目标 + 相对路径」对应的对象与本地落盘路径。
//
// 优先用本地状态（准确、零请求）；新机器没有状态时退化为按 logical_path 反查。
func resolve(ctx context.Context, client *agent.Client, state *agent.State, t agent.Target, rel string) (string, string, error) {
	if rel == "" {
		if t.NormalizedMode() != agent.ModeSingleFile {
			return "", "", errors.New("目录目标需要用 -path 指定文件（相对 local_path）")
		}
		rel = filepath.Base(t.LocalPath)
	}
	localPath := filepath.Join(t.LocalPath, filepath.FromSlash(rel))
	if t.NormalizedMode() == agent.ModeSingleFile {
		localPath = t.LocalPath
		rel = filepath.Base(t.LocalPath)
	}

	rec := state.Target(t.ID)
	if f, ok := rec.Files[rel]; ok && f.ObjectID != "" {
		return f.ObjectID, localPath, nil
	}
	objs, err := client.ListObjects(ctx, t.RemoteFolderID)
	if err != nil {
		return "", "", err
	}
	want := agent.RemoteLogicalPathFor(t, rel)
	for _, o := range objs {
		if strings.TrimSuffix(o.LogicalPath, "/") == strings.TrimSuffix(want, "/") {
			return o.ID, localPath, nil
		}
	}
	return "", "", fmt.Errorf("服务端找不到 %s（本地也没同步记录）", want)
}

func cmdHistory(args []string) error {
	fs := flag.NewFlagSet("history", flag.ContinueOnError)
	config := fs.String("config", "config.json", "配置文件路径")
	target := fs.String("target", "", "目标 id")
	rel := fs.String("path", "", "相对路径（目录目标必填）")
	limit := fs.Int("limit", 20, "最多列多少条")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *target == "" {
		return errors.New("需要 -target")
	}
	cfg, client, state, err := setup(*config)
	if err != nil {
		return err
	}
	t, err := findTarget(cfg, *target)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	objID, _, err := resolve(ctx, client, state, t, *rel)
	if err != nil {
		return err
	}
	list, err := client.ListVersions(ctx, objID, *limit)
	if err != nil {
		return err
	}
	// P0-3.3 人话化：时间（本地+相对）、类型、设备、大小、版本 ID（最后一列），
	// 整体不超 80 列；ver_ 不再第一列。渲染在 internal/agent 包内单测覆盖。
	fmt.Print(agent.FormatHistory(list, time.Now()))
	return nil
}

func shortHash(h string) string {
	h = strings.TrimPrefix(strings.TrimSpace(h), "sha256:")
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

func cmdRollback(args []string) error {
	fs := flag.NewFlagSet("rollback", flag.ContinueOnError)
	config := fs.String("config", "config.json", "配置文件路径")
	target := fs.String("target", "", "目标 id")
	rel := fs.String("path", "", "相对路径（目录目标必填）")
	version := fs.String("version", "", "要回滚到的版本 id")
	force := fs.Bool("force", false, "游戏进程在跑时仍然继续（默认拒绝）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *target == "" || *version == "" {
		return errors.New("需要 -target 和 -version")
	}
	cfg, client, state, err := setup(*config)
	if err != nil {
		return err
	}
	t, err := findTarget(cfg, *target)
	if err != nil {
		return err
	}
	// P0-3.3：回滚前检查 pause_when_running 进程，放在一切网络/磁盘动作之前，
	// 命中时默认拒绝（退出码非 0、本地文件不动），--force 才继续并显式提示。
	warn, guardErr := guardRollback(agent.MatchedProcesses(t.PauseWhenRunning), *force)
	if warn != "" {
		fmt.Println(warn)
	}
	if guardErr != nil {
		return guardErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	objID, localPath, err := resolve(ctx, client, state, t, *rel)
	if err != nil {
		return err
	}
	list, err := client.ListVersions(ctx, objID, 200)
	if err != nil {
		return err
	}
	var want *agent.Version
	for i := range list.Versions {
		if list.Versions[i].ID == *version {
			want = &list.Versions[i]
			break
		}
	}
	if want == nil {
		return fmt.Errorf("对象 %s 的历史里没有版本 %s（可能已被裁剪）", objID, *version)
	}

	obj, previous, err := client.Rollback(ctx, objID, *version)
	if err != nil {
		return err
	}
	fmt.Printf("服务端已回滚: %s → %s（内容 %d B）\n", obj.LogicalPath, obj.CurrentVersionID, obj.Size)

	// 回滚不只是改云端指针，本地也要落成旧内容，否则下一轮 agent 会把旧文件
	// 当成「本地更新」再传一遍，把刚回滚掉的版本顶回去。
	if err := client.Download(ctx, objID, localPath); err != nil {
		return fmt.Errorf("回滚成功但下载到本地失败（本地仍是新内容，注意下轮会被重传）: %w", err)
	}
	hash, size, err := agent.HashFile(localPath)
	if err != nil {
		return err
	}
	if normalizeHash(hash) != normalizeHash(want.ContentHash) || size != want.Size {
		return fmt.Errorf("本地落盘校验失败：期望 %s/%d，实际 %s/%d", want.ContentHash, want.Size, hash, size)
	}

	rec := state.Target(t.ID)
	relKey := *rel
	if t.NormalizedMode() == agent.ModeSingleFile {
		relKey = filepath.Base(t.LocalPath)
	}
	info, statErr := os.Stat(localPath)
	rec.Files[relKey] = agent.FileRecord{
		ObjectID:  objID,
		VersionID: *version,
		Hash:      normalizeHash(hash),
		Size:      size,
		SyncedAt:  time.Now().UnixNano() / int64(time.Millisecond),
	}
	if statErr == nil {
		rec.Files[relKey] = withMTime(rec.Files[relKey], info.ModTime())
	}
	state.PutTarget(t.ID, *rec)
	if err := state.Save(); err != nil {
		return err
	}
	fmt.Printf("本地已恢复: %s（SHA-256 %s 校验通过）\n", localPath, shortHash(hash))
	// P0-3.1 契约：rollback 响应带 previous_version_id（恢复前版本，服务端已 pin
	// 7 天）。旧服务端没有该字段时缺席提示，回滚本身不受影响。
	if previous != "" {
		fmt.Printf("撤销本次恢复（回到恢复前版本）:\n  %s\n", undoCommand(*config, t.ID, relKey, previous))
	}
	return nil
}

// guardRollback 是 rollback 的 pause_when_running 守卫（P0-3.3）：
// 命中游戏进程且未加 --force 时拒绝，错误信息单行、点名进程并说明本地文件未改动；
// 加了 --force 时放行，但返回一行显式警告（调用方必须原样打印）。
func guardRollback(matched []string, force bool) (string, error) {
	if len(matched) == 0 {
		return "", nil
	}
	names := strings.Join(matched, ", ")
	if force {
		return fmt.Sprintf("警告：检测到游戏进程 %s 正在运行，已按 --force 继续回滚", names), nil
	}
	return "", fmt.Errorf("游戏进程 %s 正在运行，已取消回滚（本地文件未改动；确认游戏已退出后重试，或加 --force 继续）", names)
}

// undoCommand 拼出可直接复制执行的撤销命令：回滚到恢复前版本（previous_version_id）。
// -config 带上真实路径，保证从任何目录粘贴都能跑。
func undoCommand(configPath, targetID, rel, previous string) string {
	return fmt.Sprintf("archivesync-agent rollback -config %s -target %s -path %s -version %s",
		configPath, targetID, rel, previous)
}

func withMTime(r agent.FileRecord, t time.Time) agent.FileRecord {
	r.MTimeMillis = t.UnixNano() / int64(time.Millisecond)
	return r
}

func normalizeHash(h string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(h)), "sha256:")
}

// cmdResolve 处置一条接力（P0-4.1）：用云端的 / 保留本机并覆盖云端 / 两份都留。
//
// -keep remote  下载云端新档，校验后原子替换本地文件；
// -keep local   以云端当前版本为基线重传本机内容（被覆盖的版本留在历史里）；
// -keep both    先把本地旧档复制为 <原名>.local-backup-<时间>，再按 local 上传。
func cmdResolve(args []string) error {
	fs := flag.NewFlagSet("resolve", flag.ContinueOnError)
	config := fs.String("config", "config.json", "配置文件路径")
	target := fs.String("target", "", "目标 id")
	rel := fs.String("path", "", "相对路径（目录目标必填）")
	keep := fs.String("keep", "", "处置方式: local（保留本机并覆盖云端）| remote（用云端的）| both（两份都留）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *target == "" {
		return errors.New("需要 -target")
	}
	if *keep == "" {
		return fmt.Errorf("需要 -keep local|remote|both")
	}
	cfg, client, state, err := setup(*config)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	logger := log.New(os.Stdout, "", log.LstdFlags)
	s := agent.NewSyncer(cfg, client, state, logger)
	out, err := s.ResolvePendingByPath(ctx, *target, *rel, *keep)
	if err != nil {
		return err
	}
	fmt.Printf("已处置: %s（%s → %s）\n", out.Rel, *keep, out.VersionID)
	return nil
}

// cmdCommands 列出发给本机的最近恢复指令（P1-2.2）：手机发起「恢复到 PC」后
// 的排队 / 执行 / 结果都在这里可见，实机调试入口。
// 展示为最近 N 条（服务端按 seq 升序返回，这里最新在最上面），80 列不折行。
func cmdCommands(args []string) error {
	fs := flag.NewFlagSet("commands", flag.ContinueOnError)
	config := fs.String("config", "config.json", "配置文件路径")
	limit := fs.Int("limit", 20, "最多列多少条")
	if err := fs.Parse(args); err != nil {
		return err
	}
	_, client, _, err := setup(*config)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmds, _, err := client.PullCommands(ctx, agent.CommandRoleTarget, 0, *limit)
	if err != nil {
		return err
	}
	fmt.Print(agent.FormatCommands(cmds, time.Now()))
	return nil
}

// cmdTargets 是 P2-S4 桌面端目标管理的 CLI 入口。
// 子命令：list / pause / resume / release / restore / delete / remove。
// delete 不带 --yes 时零动作（仿 rollback --force 纪律），先列对象让用户看清数量。
func cmdTargets(args []string) error {
	if len(args) == 0 {
		return errors.New("targets 需要子命令: list|pause|resume|release|restore|delete|remove")
	}
	switch args[0] {
	case "list":
		return cmdTargetsList(args[1:])
	case "pause", "resume":
		return cmdTargetsPause(args[0] == "pause", args[1:])
	case "release":
		return cmdTargetsRelease(args[1:])
	case "restore":
		return cmdTargetsRestore(args[1:])
	case "delete":
		return cmdTargetsDelete(args[1:])
	case "remove":
		return cmdTargetsRemove(args[1:])
	default:
		return fmt.Errorf("未知的 targets 子命令 %q", args[0])
	}
}

// targetFlags 是 targets 子命令共用的 flag 集合。
type targetFlags struct {
	fs     *flag.FlagSet
	config *string
	target *string
}

func newTargetFlags(name string) *targetFlags {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	return &targetFlags{
		fs:     fs,
		config: fs.String("config", "config.json", "配置文件路径"),
		target: fs.String("target", "", "目标 id"),
	}
}

func (f *targetFlags) parse(args []string) error {
	if err := f.fs.Parse(args); err != nil {
		return err
	}
	if *f.target == "" {
		return errors.New("需要 -target")
	}
	return nil
}

func cmdTargetsList(args []string) error {
	fs := flag.NewFlagSet("targets list", flag.ContinueOnError)
	config := fs.String("config", "config.json", "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, _, state, err := setup(*config)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "ID\t本地路径\t云端目录\tpaused\t本机文件数\t占用字节")
	for _, t := range cfg.Targets {
		bytes, count := agent.TargetLocalUsage(t, state)
		fmt.Fprintf(w, "%s\t%s\t%s\t%t\t%d\t%s (%d B)\n",
			t.ID, t.LocalPath, t.RemoteFolderID, t.Paused, count, agent.HumanBytes(bytes), bytes)
	}
	return w.Flush()
}

func cmdTargetsPause(paused bool, args []string) error {
	name := "resume"
	if paused {
		name = "pause"
	}
	f := newTargetFlags("targets " + name)
	if err := f.parse(args); err != nil {
		return err
	}
	cfg, _, _, err := setup(*f.config)
	if err != nil {
		return err
	}
	found := false
	for i := range cfg.Targets {
		if cfg.Targets[i].ID == *f.target {
			cfg.Targets[i].Paused = paused
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("配置里没有 id=%s 的目标", *f.target)
	}
	if err := agent.SaveConfig(*f.config, cfg); err != nil {
		return err
	}
	if paused {
		fmt.Printf("目标 %s 已暂停\n", *f.target)
	} else {
		fmt.Printf("目标 %s 已恢复\n", *f.target)
	}
	return nil
}

func cmdTargetsRelease(args []string) error {
	f := newTargetFlags("targets release")
	if err := f.parse(args); err != nil {
		return err
	}
	cfg, _, state, err := setup(*f.config)
	if err != nil {
		return err
	}
	t, err := findTarget(cfg, *f.target)
	if err != nil {
		return err
	}
	sc := agent.NewScanner(t, 0)
	n, err := agent.ReleaseTarget(context.Background(), t, sc, state)
	if err != nil {
		return err
	}
	fmt.Printf("已清理本机副本，释放 %d 个文件\n", n)
	return nil
}

func cmdTargetsRestore(args []string) error {
	f := newTargetFlags("targets restore")
	if err := f.parse(args); err != nil {
		return err
	}
	cfg, client, state, err := setup(*f.config)
	if err != nil {
		return err
	}
	t, err := findTarget(cfg, *f.target)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	n, err := agent.RestoreTarget(ctx, client, state, t)
	if err != nil {
		return err
	}
	fmt.Printf("已重新同步 %d 个文件\n", n)
	return nil
}

func cmdTargetsDelete(args []string) error {
	fs := flag.NewFlagSet("targets delete", flag.ContinueOnError)
	config := fs.String("config", "config.json", "配置文件路径")
	target := fs.String("target", "", "目标 id")
	yes := fs.Bool("yes", false, "确认删除云端目录（不带此参数零动作）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *target == "" {
		return errors.New("需要 -target")
	}
	// --yes 纪律：检查在最前面，不带就不建连接、不列对象、零动作。
	if !*yes {
		return errors.New("删除云端目录需要 --yes 确认（先看清将删除的对象数量再执行）")
	}
	cfg, client, state, err := setup(*config)
	if err != nil {
		return err
	}
	t, err := findTarget(cfg, *target)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	objs, err := client.ListObjects(ctx, t.RemoteFolderID)
	if err != nil {
		return err
	}
	active := 0
	for _, o := range objs {
		if !o.Tombstoned {
			active++
		}
	}
	fmt.Printf("将删除目标 %s 的云端目录 %s，共 %d 个文件（对象已全部进回收站，30 天内可恢复）\n",
		t.ID, t.RemoteFolderID, active)
	if active > 0 {
		return fmt.Errorf("目录里还有 %d 个未墓碑文件，请先清理再删除（桌面端「清理本机副本」不会删云端对象）", active)
	}
	if err := agent.DeleteTargetRemote(ctx, client, state, t); err != nil {
		return err
	}
	fmt.Printf("云端目录 %s 已删除\n", t.RemoteFolderID)
	return nil
}

func cmdTargetsRemove(args []string) error {
	f := newTargetFlags("targets remove")
	if err := f.parse(args); err != nil {
		return err
	}
	cfg, _, state, err := setup(*f.config)
	if err != nil {
		return err
	}
	if err := agent.RemoveTargetFromConfig(*f.config, cfg, state, *f.target); err != nil {
		return err
	}
	fmt.Printf("已停止同步此目录：%s（本地文件与云端对象未动）\n", *f.target)
	return nil
}

// cmdConflicts 列出所有待处置的接力（远端时间/大小/设备），纯本地状态，不打网络。
func cmdConflicts(args []string) error {
	fs := flag.NewFlagSet("conflicts", flag.ContinueOnError)
	config := fs.String("config", "config.json", "配置文件路径")
	if err := fs.Parse(args); err != nil {
		return err
	}
	cfg, client, state, err := setup(*config)
	if err != nil {
		return err
	}
	logger := log.New(os.Stdout, "", log.LstdFlags)
	s := agent.NewSyncer(cfg, client, state, logger)

	list := s.ListConflicts()
	if len(list) == 0 {
		fmt.Println("没有待处置的接力")
		return nil
	}
	fmt.Printf("共 %d 条待处置接力：\n\n", len(list))
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "目标\t文件\t远端设备\t远端时间\t大小\t发现时间\t处置命令")
	for _, c := range list {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%d B\t%s\tresolve -target %s -path %s -keep local|remote|both\n",
			c.TargetID, c.Rel, c.RemoteDevice, c.RemoteCreatedAt, c.RemoteSize,
			c.DetectedAt.Local().Format("2006-01-02 15:04:05"), c.TargetID, c.Rel)
	}
	return w.Flush()
}
