package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Outcome 是单个文件一轮同步的结果，CLI 与日志共用。
type Outcome struct {
	TargetID  string
	Rel       string
	Action    string // skipped / uploaded / handoff / resolved / conflict / failed
	ObjectID  string
	VersionID string
	Size      int64
	Err       error
}

// ErrHandoffPending 是冲突分级判定为「另一台设备有更新档」时返回的哨兵：
// 不是失败，本地文件未动、云端未被覆盖，等用户用 resolve 处置（P0-4.1）。
var ErrHandoffPending = errors.New("接力：云端有另一台设备的更新存档，等待处置")

// P0-4.1 的三个时间常量：
const (
	// handoffNotifyInterval 同一 pending 的提示去重窗口（第 6 条）。
	handoffNotifyInterval = 24 * time.Hour
	// changelogPrefetchInterval 游戏未运行时的 changelog 预取间隔（第 5 条）。
	changelogPrefetchInterval = 5 * time.Minute
	// gameExitPollInterval 游戏退出检测的轮询间隔；退出后 10 秒内完成
	// 上传 + changelog 拉取（第 5 条），2 秒检测 + 立即唤醒留有足够余量。
	gameExitPollInterval = 2 * time.Second

	// checkpointKindSessionEnd 与服务端 metadata.CheckpointKindSessionEnd 对齐
	// （P2-A5）。agent 走 HTTP 不引 metadata 包，字面量两边各写一份，契约 §4.2 锚定。
	checkpointKindSessionEnd = "session_end"

	// agentAppVersion 是遥测 app_version 取值；构建时可用 -ldflags -X 覆盖。
	agentAppVersion = "dev"
)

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

	// now 可注入时钟（提示去重等时间判断的测试锚点）。
	now func() time.Time
	// gameProcessCheck 可注入的进程检测（默认 anyProcessRunning）。
	gameProcessCheck func(names []string) bool
	// gameRunning 记录「上一轮因游戏运行而跳过」的目标：ID → pause 进程名。
	// 游戏退出后 10 秒内必须补传一轮（P0-4.1 第 5 条），靠 checkGameExits 唤醒。
	gameRunning map[string][]string
	// sessionEndDue 记录「游戏刚退出、下一轮是补传轮次」的目标（P2-A5）：
	// 该轮产生的上传带 checkpoint_kind=session_end，iOS 时间线由此标出会话末档。
	// 标记在本轮消费后即清空——只有紧随退出的那一轮才算会话末档。
	sessionEndDue map[string]bool
	// telemetry 是本地统计上报器（P2-A1）；未启用时为 nil，所有调用点 nil 安全。
	telemetry *telemetryReporter
	// exitPullDue 表示刚发生游戏退出，下一轮 tick 结束后强制拉一次 changelog。
	exitPullDue bool
	// lastPullAt 上次 changelog 拉取时刻（5 分钟预取的节流锚点）。
	lastPullAt time.Time

	// P1-2.2 指令执行器：cmdEvents 接收执行协程的回执（Run 主循环消费），
	// cmdExec 记录正在执行的指令（同一时刻最多一条；仅主循环协程读写）。
	// 执行协程不碰 state，state 的读写只发生在主循环，避免数据竞争。
	cmdEvents chan commandEvent
	cmdExec   *runningCommand
}

// NewSyncer 创建同步器。
func NewSyncer(cfg *Config, client *Client, state *State, logger *log.Logger) *Syncer {
	if logger == nil {
		logger = log.New(os.Stdout, "", log.LstdFlags)
	}
	s := &Syncer{
		cfg:              cfg,
		client:           client,
		state:            state,
		log:              logger,
		wake:             make(chan struct{}, 1),
		now:              time.Now,
		gameProcessCheck: anyProcessRunning,
		gameRunning:      map[string][]string{},
		sessionEndDue:    map[string]bool{},
		cmdEvents:        make(chan commandEvent, 8),
	}
	if cfg != nil && cfg.Telemetry.Enabled {
		s.telemetry = &telemetryReporter{
			client:  client,
			device:  state.DeviceID,
			version: agentAppVersion,
			logger:  logger,
		}
	}
	return s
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
// sessionEnd 为 true 时（游戏退出后的补传轮，P2-A5），本轮产生的上传带
// checkpoint_kind=session_end。
func (s *Syncer) SyncFile(ctx context.Context, t Target, rel, path string, sessionEnd bool) Outcome {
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

	objID, verID, err := s.upload(ctx, t, rel, path, hash, info.Size(), prev, hasPrev, sessionEnd)
	if err != nil {
		if errors.Is(err, ErrHandoffPending) {
			// 接力不是失败：本地文件未动、云端未被覆盖，等用户处置。
			out.Action = "handoff"
			return out
		}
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

// adoptExistingObject 在本地没有对象记录（新机器 / 状态丢失）时，按 logical_path
// 反查服务端已有对象，兑现 agent.md §6「换机续同步」的承诺（2026-11-28 双机联调
// 发现上传路径漏接，会产生同路径重复对象、跨设备接力无法触发）。
// 返回：对象 ID、服务端当前版本（作上传基线）、内容是否与当前版本一致。
// 反查只比对未回收对象（列表端点默认排除墓碑）。
func (s *Syncer) adoptExistingObject(ctx context.Context, t Target, rel, hash string, size int64) (string, string, bool, error) {
	objs, err := s.client.ListObjects(ctx, t.RemoteFolderID)
	if err != nil {
		return "", "", false, err
	}
	want := RemoteLogicalPathFor(t, rel)
	for _, o := range objs {
		if strings.TrimSuffix(o.LogicalPath, "/") != strings.TrimSuffix(want, "/") {
			continue
		}
		if o.CurrentVersionID == "" {
			return o.ID, "", false, nil
		}
		if normalizeHash(o.ContentHash) == hash && o.Size == size {
			return o.ID, o.CurrentVersionID, true, nil
		}
		return o.ID, o.CurrentVersionID, false, nil
	}
	return "", "", false, nil
}

// upload 执行一次三步上传，并在基线冲突时按策略重试一次。
func (s *Syncer) upload(ctx context.Context, t Target, rel, path, hash string, size int64, prev FileRecord, hasPrev bool, sessionEnd bool) (string, string, error) {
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
	if sessionEnd {
		// P2-A5：会话末档标记随上传会话透传，服务端落到版本行。
		in.CheckpointKind = checkpointKindSessionEnd
	}
	if hasPrev && prev.ObjectID != "" {
		in.ObjectID = prev.ObjectID
		in.BaseVersionID = prev.VersionID
	} else if objID, baseVer, identical, adoptErr := s.adoptExistingObject(ctx, t, rel, hash, size); adoptErr != nil {
		// 反查失败不阻塞主路径：记日志后按新建继续（行为与旧版一致）。
		s.log.Printf("[%s] %s 反查已有对象失败（按新建继续）: %v", t.ID, rel, adoptErr)
	} else if objID != "" {
		if identical {
			// 服务端当前版本与本地上传内容一致：直接采纳，不产生重复版本。
			s.log.Printf("[%s] %s 服务端已有相同内容版本，直接采纳不重传", t.ID, rel)
			return objID, baseVer, nil
		}
		// 复用已有对象，以服务端当前版本为基线：反查与上传之间另一台设备
		// 又写入时走正常 409 冲突路径（P0-4.1 分级），不会静默覆盖。
		in.ObjectID = objID
		in.BaseVersionID = baseVer
		in.IdempotencyKey = idempotencyKey(t.ID, rel, hash, size, baseVer)
	}

	obj, ver, capped, err := s.client.UploadFile(ctx, path, in)
	var apiErr *APIError
	if err == nil {
		// 服务端在下发的版本行里告诉我们本机是哪台设备（P0-4.1）：
		// 记下来，冲突分级拿它比对，不靠显示名。
		s.noteOwnDevice(ver.DeviceID)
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

	// 冲突分级（P0-4.1）：服务端当前版本由另一台设备上传且策略是 handoff 时，
	// 不重试、不上传，写 pending 转入接力等待处置；其余情况按现逻辑 lww 重试。
	if s.gradeConflict(ctx, t, rel, meta, prev) {
		return in.ObjectID, "", ErrHandoffPending
	}

	in.BaseVersionID = meta.CurrentVersionID
	// 换基线等于换了一份新目标，键里必须带上基线：继续用旧键会命中
	// idempotency_conflict（同一把钥匙指向了不同的提交目标）。
	in.IdempotencyKey = idempotencyKey(t.ID, rel, hash, size, meta.CurrentVersionID)
	obj2, ver2, capped2, err2 := s.client.UploadFile(ctx, path, in)
	if err2 != nil {
		return in.ObjectID, "", fmt.Errorf("lww 重试仍失败: %w", err2)
	}
	s.noteOwnDevice(ver2.DeviceID)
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

// noteOwnDevice 记录服务端下发的本机设备 ID（P0-4.1）。
//
// 本机是谁，客户端说了不算：版本行里的 device_id 是服务端在接收时从令牌取的，
// 客户端只能原样记录。接力分级用它与 current_version_device_id 做相等性比对。
func (s *Syncer) noteOwnDevice(deviceID string) {
	if deviceID == "" || s.state.DeviceID == deviceID {
		return
	}
	s.state.DeviceID = deviceID
	if err := s.state.Save(); err != nil {
		s.log.Printf("警告：本机设备 ID 写盘失败，重启后需重新学习: %v", err)
	}
}

// gradeConflict 冲突分级（P0-4.1 第 2 条，设计文档 v1.4 第 14 节第 5 条）：
//
//	handoff 策略 + 服务端当前版本的 device_id ≠ 本机 → true（调用方不重试，
//	写 pending 转接力）；其余情况 → false，按原 lww 逻辑重试。
//
// 判定只看服务端下发的 device_id：显示名可以重名、可以改，拿它比对必然误判。
// 服务端没回查到设备（旧数据 / 字段省略，见契约 §4.1）或本机 device 未知时，
// 无法证明「不是本机」，回退到原有 lww 行为，不做静默拦截。
// 本机 device 未知时，用「本机上次上传的版本在服务端记录的 device_id」兑底——
// 那个版本正是这台机器传的，服务端落的库可信。
func (s *Syncer) gradeConflict(ctx context.Context, t Target, rel string, meta ObjectMeta, prev FileRecord) bool {
	if t.Policy() != PolicyHandoff {
		return false
	}
	if meta.CurrentVersionDeviceID == "" {
		return false
	}
	list, err := s.client.ListVersions(ctx, meta.ID, 200)
	if err != nil {
		s.log.Printf("[%s] %s 冲突分级取版本列表失败，按 lww 兑底: %v", t.ID, rel, err)
		return false
	}
	own := s.state.DeviceID
	if own == "" && prev.VersionID != "" {
		for _, v := range list.Versions {
			if v.ID == prev.VersionID && v.DeviceID != "" {
				own = v.DeviceID
				s.noteOwnDevice(own)
				break
			}
		}
	}
	if own == "" || meta.CurrentVersionDeviceID == own {
		return false
	}

	// 跨设备且远端更新：停住。本地文件未动、云端未被覆盖，等用户选择。
	createdAt := ""
	for _, v := range list.Versions {
		if v.ID == meta.CurrentVersionID {
			createdAt = v.CreatedAt
			break
		}
	}
	// 重新检测到同一远端版本时不抹掉上一轮的提示去重时间戳：pending 每轮
	// 都会重写，若全量覆盖，LastNotifiedAt 归零会让 24 小时去重（第 6 条）
	// 失效、每轮 once 重复提示。远端版本变化视为新接力，提示时间重置。
	lastNotified := int64(0)
	if prev, ok := s.state.Target(t.ID).Pending[rel]; ok && prev.RemoteVersionID == meta.CurrentVersionID {
		lastNotified = prev.LastNotifiedAt
	}
	s.state.SetPending(t.ID, rel, PendingConflict{
		ObjectID:        meta.ID,
		RemoteVersionID: meta.CurrentVersionID,
		RemoteDevice:    meta.CurrentVersionDeviceID,
		RemoteSize:      meta.Size,
		RemoteCreatedAt: createdAt,
		DetectedAt:      NowMillis(s.now()),
		LastNotifiedAt:  lastNotified,
	})
	if err := s.state.Save(); err != nil {
		s.log.Printf("[%s] 警告：接力 pending 写盘失败，重启后需重新发现: %v", t.ID, err)
	}
	s.log.Printf("[%s] %s 冲突分级：远端设备 %s ≠ 本机 %s，转入接力等待处置（本地文件未动，云端未被覆盖）", t.ID, rel, meta.CurrentVersionDeviceID, own)
	s.notifyHandoff(t.ID, rel)
	s.refreshHandoffStatus()
	return true
}

// notifyHandoff 向用户提示一条接力，同一 pending 24 小时内只提示一次（第 6 条）。
// 提示即日志一行（托盘弹窗是 P0-4.2 的事）；conflicts 命令不受去重限制，
// 用户手动查看永远可见。
func (s *Syncer) notifyHandoff(targetID, rel string) {
	rec := s.state.Target(targetID)
	p, ok := rec.Pending[rel]
	if !ok {
		return
	}
	nowMs := NowMillis(s.now())
	if p.LastNotifiedAt != 0 && nowMs-p.LastNotifiedAt < handoffNotifyInterval.Milliseconds() {
		return
	}
	p.LastNotifiedAt = nowMs
	s.state.SetPending(targetID, rel, p)
	if err := s.state.Save(); err != nil {
		s.log.Printf("[%s] 警告：提示时间写盘失败: %v", targetID, err)
	}
	s.log.Printf("[%s] 接力：%s 云端有设备 %s 在 %s 保存的新档（%d 字节），本机等待处置；执行 resolve -target %s -path %s -keep local|remote|both，或 conflicts 查看全部",
		targetID, rel, p.RemoteDevice, p.RemoteCreatedAt, p.RemoteSize, targetID, rel)
}

// refreshHandoffStatus 把待处置接力总数同步进状态快照，供托盘四态机
// 转「接力待处置」（P0-4.2 的入口在 internal/tray，这里只报数）。
func (s *Syncer) refreshHandoffStatus() {
	n := 0
	for _, rec := range s.state.Targets {
		n += len(rec.Pending)
	}
	s.hub.update(func(st *Status) {
		st.PendingConflicts = n
		st.HandoffPending = n > 0
	})
}

// PullChangelog 增量拉取一次变更并把游标推进到服务端 latest_seq（第 5 条）。
// 游标落盘在 state.json：进程重启后从上次位置继续，不重复也不丢段。
func (s *Syncer) PullChangelog(ctx context.Context) {
	changes, latest, err := s.client.ListChanges(ctx, s.state.ChangelogSeq)
	if err != nil {
		s.log.Printf("changelog 拉取失败，下轮重试: %v", err)
		return
	}
	if latest > s.state.ChangelogSeq {
		s.state.ChangelogSeq = latest
		if err := s.state.Save(); err != nil {
			s.log.Printf("警告：changelog 游标写盘失败: %v", err)
		}
	}
	if len(changes) > 0 {
		s.log.Printf("changelog 已拉取 %d 条变更，游标推进到 %d", len(changes), latest)
	}
}

// maybePullChangelog 游戏未运行时每 5 分钟预取一次 changelog（第 5 条）。
// 游戏运行中不预取：那时磁盘 IO 与网络都该让给游戏。
func (s *Syncer) maybePullChangelog(ctx context.Context, now time.Time, gameActive bool) {
	if gameActive {
		return
	}
	if !s.lastPullAt.IsZero() && now.Sub(s.lastPullAt) < changelogPrefetchInterval {
		return
	}
	s.lastPullAt = now
	s.PullChangelog(ctx)
}

// checkGameExits 找出「上一轮游戏还在跑、这轮退出了」的目标；发现即返回 true，
// 调用方立即跑一轮补传（配合 gameExitPollInterval = 2s，满足「退出后 10 秒内
// 完成一轮上传 + changelog 拉取」）。
func (s *Syncer) checkGameExits() bool {
	woken := false
	for id, names := range s.gameRunning {
		if s.gameProcessCheck(names) {
			continue
		}
		delete(s.gameRunning, id)
		// P2-A5：紧随退出的补传轮是会话末档，该轮上传打 session_end。
		s.sessionEndDue[id] = true
		s.log.Printf("[%s] 游戏已退出，立即执行补传轮次", id)
		woken = true
	}
	return woken
}

// RunOnce 对一个目标跑一轮：确保目录 → 扫描 → 同步稳定文件。
func (s *Syncer) RunOnce(ctx context.Context, t Target, sc *Scanner, now time.Time) ([]Outcome, error) {
	// P2-S4：目标级暂停优先于进程检测——暂停的目标连游戏进程表都不该去查，
	// 更不该建目录/扫描/上传。返回 nil Outcome，下游报告「本轮无备份结果」。
	if t.Paused {
		s.log.Printf("[%s] 目标已暂停，跳过本轮", t.ID)
		return nil, nil
	}
	if len(t.PauseWhenRunning) > 0 && s.gameProcessCheck(t.PauseWhenRunning) {
		s.gameRunning[t.ID] = t.PauseWhenRunning
		s.log.Printf("[%s] 检测到游戏进程在运行，本轮跳过（pause_when_running）", t.ID)
		return nil, nil
	}
	// P2-A5：本目标是否为「游戏退出后的补传轮」。读出即清——只有紧随退出的
	// 那一轮打 session_end；本轮没产生上传也照清，不推迟到以后的轮次。
	sessionEnd := s.sessionEndDue[t.ID]
	delete(s.sessionEndDue, t.ID)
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
		outs = append(outs, s.SyncFile(ctx, t, c.Rel, c.Path, sessionEnd))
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
	s.telemetry.Event("app_launch", map[string]any{"paired": len(s.cfg.Targets) > 0})

	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	// 游戏退出检测：游戏运行中按目标跳过上传；退出后靠这个 2 秒定时器在
	// 10 秒内唤醒补传轮次（P0-4.1 第 5 条）。
	gameTicker := time.NewTicker(gameExitPollInterval)
	defer gameTicker.Stop()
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
			s.tick(ctx, scanners, s.now())
		case ev := <-s.cmdEvents:
			// 恢复指令执行协程的回执（P1-2.2）：清执行标记、更新本地记录。
			s.handleCommandEvent(ev)
		case <-gameTicker.C:
			if s.checkGameExits() {
				s.exitPullDue = true
				s.tick(ctx, scanners, s.now())
			}
		}
	}
}

func (s *Syncer) tick(ctx context.Context, scanners map[string]*Scanner, now time.Time) {
	start := time.Now()
	// P2-A1：backup_result 只报真实执行的轮次——暂停早退（attempted=false）不报，
	// 没发生备份就没有结果；ok = 全目标无错；firstErr 取首个错误。
	var attempted, ok bool = false, true
	var firstErr string
	defer func() { s.reportBackupResult(start, attempted, ok, firstErr) }()
	if s.pauseCheck != nil {
		if paused, reason := s.pauseCheck(); paused {
			s.hub.update(func(st *Status) {
				st.Paused, st.PauseReason, st.CurrentTarget = true, reason, ""
			})
			return
		}
	}
	attempted = true
	s.hub.update(func(st *Status) { st.Paused, st.PauseReason = false, "" })
	anyUpload := false
	for _, t := range s.cfg.Targets {
		if s.cmdExec != nil && s.cmdExec.targetID == t.ID {
			// 该目标正在执行恢复指令（P1-2.2 ⑤）：跳过同步轮，避免恢复的下载
			// 替换与本地上传交错（复用 handoff pending 时按目标停传的思路）。
			s.log.Printf("[%s] 正在执行恢复指令，本轮同步跳过", t.ID)
			continue
		}
		s.hub.update(func(st *Status) { st.CurrentTarget = t.ID })
		sc := scanners[t.ID]
		roundErr := func() error {
			outs, err := s.RunOnce(ctx, t, sc, now)
			for _, o := range outs {
				if o.Err != nil {
					s.log.Printf("[%s] %s 失败: %v", t.ID, o.Rel, o.Err)
					if firstErr == "" {
						firstErr = o.Err.Error()
					}
				}
				if o.Action == "uploaded" {
					anyUpload = true
				}
			}
			return err
		}()
		if roundErr != nil && firstErr == "" {
			firstErr = roundErr.Error()
		}
		if firstErr != "" {
			ok = false
		}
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
	s.refreshHandoffStatus()
	// 指令拉取（P1-2.2 ②）：每轮顺带拉一次发给本机的恢复指令，游标推进与
	// 执行调度在 pollCommands（手动暂停在上方已提前返回，暂停期间不拉不执行）。
	s.pollCommands(ctx)
	// changelog 拉取时机（P0-4.1 第 5 条）：游戏退出后的补传轮强制拉一次；
	// 有实际上传的轮次拉一次；其余在游戏未运行时每 5 分钟预取一次。
	force := s.exitPullDue
	s.exitPullDue = false
	switch {
	case force || anyUpload:
		s.PullChangelog(ctx)
	default:
		s.maybePullChangelog(ctx, now, len(s.gameRunning) > 0)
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
//
// 平台分派走 build tag：probe_windows.go（Toolhelp32 原生快照）与
// probe_unix.go（ps stat= 解析）各定义一份 systemMatchedProcesses。
// 曾经 runtime.GOOS 分支引用 build-tag 符号，GOOS=linux/darwin 交叉编译
// undefined（验收发现⑥，2026-11-29 实机验收）——平台差异落在平台文件，
// 与 exec_windows/exec_other、diskusage_windows/diskusage_unix 同一惯例。
func MatchedProcesses(names []string) []string {
	if processProbe != nil {
		return processProbe(names)
	}
	return systemMatchedProcesses(names)
}

// matchProcessText 在（已小写化的）进程列表文本里找命中的目标名，去重、跳过空名。
func matchProcessText(text string, names []string) []string {
	seen := map[string]bool{}
	var matched []string
	for _, n := range names {
		if n == "" || seen[n] {
			continue
		}
		if strings.Contains(text, strings.ToLower(n)) {
			seen[n] = true
			matched = append(matched, n)
		}
	}
	return matched
}

// matchUnixProcessOutput 解析 `ps -A -o stat=,comm=` 输出：stat 含 Z（zombie）或
// E（trying to exit）的行是已死进程，跳过；其余行按 comm 子串命中目标名（去重）。
func matchUnixProcessOutput(out string, names []string) []string {
	var matched []string
	seen := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		stat, comm, _ := strings.Cut(line, " ")
		if strings.ContainsAny(stat, "ZE") {
			continue
		}
		for _, n := range matchProcessText(strings.ToLower(comm), names) {
			if !seen[n] {
				seen[n] = true
				matched = append(matched, n)
			}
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
