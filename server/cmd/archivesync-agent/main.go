// Command archivesync-agent 是桌面端存档同步 agent。
//
// 四个子命令：
//   - run       常驻监听（轮询 + 静默期 + 双采样），把本地存档变化传上云
//   - once      只跑一轮，用于验证与计划任务
//   - history   列某个存档对象的历史版本
//   - rollback  把服务端某个历史版本回滚，并下载到本地覆盖（原子替换）
//
// 与 iOS 客户端的分工：agent 负责「桌面游戏目录 ↔ 云端」，iOS 只读浏览与回滚，
// 不参与写入，避免两端同时往一个 Groovy 存档里塞不同内容。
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
	case "-h", "--help", "help":
		usage()
		return
	default:
		err = fmt.Errorf("未知子命令 %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "错误: %v\n", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Print(`archivesync-agent — ArchiveSync 桌面存档同步

用法:
  archivesync-agent run       -config <config.json>            常驻监听
  archivesync-agent once      -config <config.json>            跑一轮后退出
  archivesync-agent history   -config <config.json> -target <id> [-path <相对路径>] [-limit 20]
  archivesync-agent rollback  -config <config.json> -target <id> [-path <相对路径>] -version <ver_id>
  archivesync-agent resolve   -config <config.json> -target <id> [-path <相对路径>] -keep local|remote|both
  archivesync-agent conflicts -config <config.json>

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
					total++
				case o.Action == "uploaded":
					fmt.Printf("UPLOAD  %-14s %-40s %d B  %s -> %s\n", o.TargetID, o.Rel, o.Size, o.ObjectID, o.VersionID)
					total++
				case o.Action == "skipped":
					fmt.Printf("SKIP    %-14s %-40s 无变化\n", o.TargetID, o.Rel)
				}
			}
		}
		fmt.Printf("本轮完成，上传 %d 个文件\n", total)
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
	fmt.Printf("对象 %s（当前版本 %s，保留上限 %d 个）\n\n", list.ObjectID, list.CurrentVersionID, list.RetainedLimit)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "版本ID\t大小\t内容哈希\t创建时间\t当前")
	for _, v := range list.Versions {
		mark := ""
		if v.IsCurrent {
			mark = "← current"
		}
		fmt.Fprintf(w, "%s\t%d B\t%s\t%s\t%s\n", v.ID, v.Size, shortHash(v.ContentHash), v.CreatedAt, mark)
	}
	return w.Flush()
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

	obj, err := client.Rollback(ctx, objID, *version)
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
	return nil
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
