package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Outcome 是单个文件一轮同步的结果，CLI 与日志共用。
type Outcome struct {
	TargetID  string
	Rel       string
	Action    string // skipped / uploaded / conflict / failed
	ObjectID  string
	VersionID string
	Size      int64
	Err       error
}

// Syncer 把扫描结果翻译成上传，并维护本地状态。
type Syncer struct {
	cfg    *Config
	client *Client
	state  *State
	log    *log.Logger

	hub        statusHub
	pauseCheck func() (bool, string)
	// wake 是容量 1 的唤醒信号（托盘「立即备份」用）；满员时 WakeNow 直接返回，
	// 不会堆积多个待跑轮次。
	wake chan struct{}
}

// NewSyncer 创建同步器。
func NewSyncer(cfg *Config, client *Client, state *State, logger *log.Logger) *Syncer {
	if logger == nil {
		logger = log.New(os.Stdout, "", log.LstdFlags)
	}
	return &Syncer{cfg: cfg, client: client, state: state, log: logger, wake: make(chan struct{}, 1)}
}

// SetStatusListener 注册轮次状态回调（任务卡 P0-1.1：托盘由该回调驱动状态机）。
func (s *Syncer) SetStatusListener(fn StatusListener) { s.hub.setListener(fn) }

// Status 返回当前轮次状态快照。
func (s *Syncer) Status() Status { return s.hub.snapshot() }

// SetPauseCheck 注入全局暂停判定（托盘的 pause.json 在这里生效）。
// 返回 true 表示本轮暂停；nil 表示不暂停。只在每轮开始检查，不中断进行中的上传。
func (s *Syncer) SetPauseCheck(fn func() (paused bool, reason string)) { s.pauseCheck = fn }

// WakeNow 非阻塞地请求立刻跑一轮（托盘「立即备份」「恢复后补传」用）。
func (s *Syncer) WakeNow() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// EnsureFolder 首次运行或策略变化时把目标目录登记到服务端（幂等 PUT）。
//
// P0-2.3：PUT 同时下发 version_retention 与 conflict_policy（存档默认 tiered/
// handoff，文档默认 count/keep_both，显式配置优先）。state.json 记录上次下发的
// 策略：两者一致就不打 PUT（FolderReady 缓存语义不变）；不一致（首次运行、
// 改 kind 或改配置）只更新 folder 行，不重传文件——文件是否重传只看内容哈希，
// 与 folder 元数据无关。
func (s *Syncer) EnsureFolder(ctx context.Context, t Target) error {
	rec := s.state.Target(t.ID)
	retention := t.TargetRetention()
	conflict := t.FolderConflictPolicy()
	if rec.FolderReady && rec.AppliedRetention == retention && rec.AppliedConflictPolicy == conflict {
		return nil
	}
	name := pathBase(t.RemoteLogicalPath)
	if _, err := s.client.PutFolderPolicy(ctx, t.RemoteFolderID, t.RemoteLogicalPath, name, "sync", retention, conflict); err != nil {
		return fmt.Errorf("登记服务端目录失败: %w", err)
	}
	policyChanged := rec.FolderReady
	rec.FolderReady = true
	rec.AppliedRetention = retention
	rec.AppliedConflictPolicy = conflict
	s.state.PutTarget(t.ID, *rec)
	if err := s.state.Save(); err != nil {
		return err
	}
	if policyChanged {
		s.log.Printf("[%s] 保留策略变化，已更新服务端目录（保留 %s、冲突 %s），文件不重传", t.ID, retention, conflict)
	} else {
		s.log.Printf("[%s] 服务端目录已就绪 %s (%s，保留 %s、冲突 %s)", t.ID, t.RemoteLogicalPath, t.RemoteFolderID, retention, conflict)
	}
	return nil
}

func pathBase(p string) string {
	p = strings.TrimSuffix(p, "/")
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

// SyncFile 同步单个文件：先做本地幂等跳过，再上传，冲突按策略处置。
func (s *Syncer) SyncFile(ctx context.Context, t Target, rel, path string) Outcome {
	out := Outcome{TargetID: t.ID, Rel: rel}
	info, err := os.Stat(path)
	if err != nil {
		out.Action, out.Err = "failed", err
		return out
	}
	if info.IsDir() {
		out.Action = "skipped"
		return out
	}
	out.Size = info.Size()

	rec := s.state.Target(t.ID)
	prev, hasPrev := rec.Files[rel]
	if hasPrev && prev.Size == info.Size() && prev.MTimeMillis == NowMillis(info.ModTime()) && prev.Hash != "" {
		// 文件戳没过：连哈希都不算，这是「存档在跑但没保存」时最常见的一轮。
		out.Action, out.ObjectID, out.VersionID = "skipped", prev.ObjectID, prev.VersionID
		return out
	}

	hash, _, err := hashFile(path)
	if err != nil {
		out.Action, out.Err = "failed", err
		return out
	}
	if hasPrev && normalizeHash(prev.Hash) == hash && prev.Size == info.Size() {
		// 内容没变（只是被 touch 过）：刷新 mtime 缓存即可，不产生新版本。
		prev.MTimeMillis = NowMillis(info.ModTime())
		rec.Files[rel] = prev
		s.state.PutTarget(t.ID, *rec)
		_ = s.state.Save()
		out.Action, out.ObjectID, out.VersionID = "skipped", prev.ObjectID, prev.VersionID
		return out
	}

	objID, verID, err := s.upload(ctx, t, rel, path, hash, info.Size(), prev, hasPrev)
	if err != nil {
		out.Action, out.Err = "failed", err
		if objID != "" {
			out.ObjectID = objID
		}
		return out
	}

	rec = s.state.Target(t.ID)
	rec.Files[rel] = FileRecord{
		ObjectID:    objID,
		VersionID:   verID,
		Hash:        hash,
		Size:        info.Size(),
		MTimeMillis: NowMillis(info.ModTime()),
		SyncedAt:    NowMillis(time.Now()),
	}
	s.state.PutTarget(t.ID, *rec)
	if err := s.state.Save(); err != nil {
		s.log.Printf("[%s] 警告：状态写盘失败，下轮可能重传同一版本: %v", t.ID, err)
	}
	out.Action, out.ObjectID, out.VersionID = "uploaded", objID, verID
	s.log.Printf("[%s] 已上传 %s (%d B, %s)", t.ID, rel, info.Size(), shortHash(hash))
	return out
}

func shortHash(h string) string {
	h = normalizeHash(h)
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// idempotencyKey 由「目标 + 相对路径 + 内容哈希 + 大小 + 基线版本」确定性生成。
//
// 这里刻意不用时间戳：公网隧道（ngrok 免费版）实测会偶发把 POST 断成 EOF，
// 时间戳键会让每次重试都开一个新会话、从头再传；确定性键则让重试拿回同一个
// 会话和已推进的 byte_offset，只补没传完的部分。基线也进键，是为了「换基线重试」
// （lww）能形成一个新目标，而不是撞上 idempotency_conflict。
func idempotencyKey(targetID, rel, hash string, size int64, base string) string {
	key := fmt.Sprintf("agent-%s-%s-%s-%d", targetID, strings.ReplaceAll(rel, "/", "_"), shortHash(hash), size)
	if base != "" {
		key += "-" + shortHash(base)
	}
	return key
}

// upload 执行一次三步上传，并在基线冲突时按策略重试一次。
func (s *Syncer) upload(ctx context.Context, t Target, rel, path, hash string, size int64, prev FileRecord, hasPrev bool) (string, string, error) {
	baseVer := ""
	if hasPrev {
		baseVer = prev.VersionID
	}
	in := UploadInput{
		FolderID:       t.RemoteFolderID,
		LogicalPath:    RemoteLogicalPathFor(t, rel),
		Name:           filepath.Base(path),
		Size:           size,
		ContentHash:    hash,
		IdempotencyKey: idempotencyKey(t.ID, rel, hash, size, baseVer),
	}
	if hasPrev && prev.ObjectID != "" {
		in.ObjectID = prev.ObjectID
		in.BaseVersionID = prev.VersionID
	}

	obj, ver, capped, err := s.client.UploadFile(ctx, path, in)
	var apiErr *APIError
	if err == nil {
		if capped {
			// retention_capped（契约 P0-2.2）：版本已正常创建，只是历史被裁到了
			// 上限。不重试、不报错，只提示用户已固定版本不受影响。
			s.log.Printf("[%s] %s 历史已到 2 GB 上限，已固定版本仍保留", t.ID, rel)
		}
		base := obj.CurrentVersionID
		if base == "" {
			base = ver.ID
		}
		return obj.ID, base, nil
	}
	if !errors.As(err, &apiErr) || !apiErr.IsBaseVersionConflict() {
		return in.ObjectID, "", err
	}

	// 冲突：说明服务端有别的设备的版本，本地基线过期了。
	if t.Policy() == PolicyKeepBoth {
		s.log.Printf("[%s] %s 冲突（保留双方策略，本轮不覆盖）", t.ID, rel)
		return in.ObjectID, "", fmt.Errorf("基线冲突：服务端有更新版本，keep_both 策略下次再试")
	}
	if in.ObjectID == "" {
		return "", "", err // 新建对象不该有基线，冲突说明契约用法有误
	}

	meta, getErr := s.client.GetObject(ctx, in.ObjectID)
	if getErr != nil {
		return in.ObjectID, "", fmt.Errorf("冲突后取服务端基线失败: %w", getErr)
	}
	// 服务端已经有和我们内容一致的版本（另一台设备刚传了同一份存档）：
	// 不必再传，直接把基线跟上，避免制造一个内容相同的版本。
	if normalizeHash(meta.ContentHash) == hash && meta.Size == size {
		s.log.Printf("[%s] %s 服务端已有相同内容版本，跳过重传", t.ID, rel)
		return meta.ID, meta.CurrentVersionID, nil
	}

	in.BaseVersionID = meta.CurrentVersionID
	// 换基线等于换了一份新目标，键里必须带上基线：继续用旧键会命中
	// idempotency_conflict（同一把钥匙指向了不同的提交目标）。
	in.IdempotencyKey = idempotencyKey(t.ID, rel, hash, size, meta.CurrentVersionID)
	obj2, ver2, capped2, err2 := s.client.UploadFile(ctx, path, in)
	if err2 != nil {
		return in.ObjectID, "", fmt.Errorf("lww 重试仍失败: %w", err2)
	}
	if capped2 {
		s.log.Printf("[%s] %s 历史已到 2 GB 上限，已固定版本仍保留", t.ID, rel)
	}
	s.log.Printf("[%s] %s 冲突按 lww 覆盖，旧版本保留在历史中", t.ID, rel)
	base := obj2.CurrentVersionID
	if base == "" {
		base = ver2.ID
	}
	return obj2.ID, base, nil
}

// RunOnce 对一个目标跑一轮：确保目录 → 扫描 → 同步稳定文件。
func (s *Syncer) RunOnce(ctx context.Context, t Target, sc *Scanner, now time.Time) ([]Outcome, error) {
	if len(t.PauseWhenRunning) > 0 && anyProcessRunning(t.PauseWhenRunning) {
		s.log.Printf("[%s] 检测到游戏进程在运行，本轮跳过（pause_when_running）", t.ID)
		return nil, nil
	}
	if err := s.EnsureFolder(ctx, t); err != nil {
		return nil, err
	}
	ready, gone, err := sc.Ready(now)
	if err != nil {
		return nil, err
	}
	for _, g := range gone {
		rel, _ := filepath.Rel(t.LocalPath, g)
		s.log.Printf("[%s] 本地文件消失 %s（删除同步是 P1，服务端版本保留）", t.ID, filepath.ToSlash(rel))
	}
	var outs []Outcome
	for _, c := range ready {
		outs = append(outs, s.SyncFile(ctx, t, c.Rel, c.Path))
	}
	return outs, nil
}

// Run 是常驻循环：每个轮询周期对每个目标跑一轮，单个目标失败不影响其它目标。
func (s *Syncer) Run(ctx context.Context) error {
	poll := s.cfg.PollInterval()
	debounce := s.cfg.Debounce()
	scanners := map[string]*Scanner{}
	for _, t := range s.cfg.Targets {
		scanners[t.ID] = NewScanner(t, debounce)
	}
	s.log.Printf("agent 启动：%d 个目标，轮询 %s，静默期 %s", len(s.cfg.Targets), poll, debounce)

	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	// 启动先跑一轮：此时 Seen 还只有 1，不会立即上传，只建立基线快照。
	s.tick(ctx, scanners, time.Now())
	for {
		select {
		case <-ctx.Done():
			s.log.Printf("agent 停止：%v", ctx.Err())
			return nil
		case now := <-ticker.C:
			s.tick(ctx, scanners, now)
		case <-s.wake:
			s.tick(ctx, scanners, time.Now())
		}
	}
}

func (s *Syncer) tick(ctx context.Context, scanners map[string]*Scanner, now time.Time) {
	if s.pauseCheck != nil {
		if paused, reason := s.pauseCheck(); paused {
			s.hub.update(func(st *Status) {
				st.Paused, st.PauseReason, st.CurrentTarget = true, reason, ""
			})
			return
		}
	}
	s.hub.update(func(st *Status) { st.Paused, st.PauseReason = false, "" })
	for _, t := range s.cfg.Targets {
		s.hub.update(func(st *Status) { st.CurrentTarget = t.ID })
		sc := scanners[t.ID]
		roundErr := func() error {
			outs, err := s.RunOnce(ctx, t, sc, now)
			for _, o := range outs {
				if o.Err != nil {
					s.log.Printf("[%s] %s 失败: %v", t.ID, o.Rel, o.Err)
				}
			}
			return err
		}()
		s.hub.update(func(st *Status) {
			st.CurrentTarget = ""
			if roundErr != nil {
				st.LastError = roundErr.Error()
				return
			}
			st.LastError = ""
			st.LastSuccessAt = now
		})
	}
}

// processProbe 是进程检测的注入点：托盘/测试可替换，nil 时用系统命令实现
// （沙箱与某些容器环境里 ps / tasklist 不可用，集成测试靠注入点模拟「游戏在跑」）。
var processProbe func(names []string) []string

// SetProcessProbe 注册进程检测实现；传 nil 恢复系统命令实现。
// 与 Syncer.SetPauseCheck 同一风格：只在进程启动早期设置一次。
func SetProcessProbe(fn func(names []string) []string) { processProbe = fn }

// MatchedProcesses 返回 names 中正在运行的进程名子集（按包含匹配，大小写不敏感）。
// sync.go 的 pause_when_running 暂停判定与 rollback 的运行中守卫（P0-3.3）共用；
// 返回子集而不是 bool，是为了提示里能点名是哪个进程在跑。检测失败返回 nil
// （宁可同步/回滚，也不要因为检测失败而永久卡住）。
func MatchedProcesses(names []string) []string {
	if processProbe != nil {
		return processProbe(names)
	}
	var out []byte
	var err error
	if runtime.GOOS == "windows" {
		out, err = exec.Command("tasklist", "/FO", "CSV", "/NH").Output()
	} else {
		out, err = exec.Command("ps", "-A", "-o", "comm=").Output()
	}
	if err != nil {
		return nil
	}
	text := strings.ToLower(string(out))
	var matched []string
	for _, n := range names {
		if n == "" {
			continue
		}
		if strings.Contains(text, strings.ToLower(n)) {
			matched = append(matched, n)
		}
	}
	return matched
}

// anyProcessRunning 用系统自带进程列表判断游戏是否在跑。
//
// 只用系统命令（ps / tasklist），不引第三方库。
func anyProcessRunning(names []string) bool {
	return len(MatchedProcesses(names)) > 0
}
