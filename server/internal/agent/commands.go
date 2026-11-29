package agent

// P1-2.2：Agent 指令执行器与回执（契约 §4.5）。
//
// 手机（发起方）对某台 PC（执行方，即本机）发起「恢复到 PC」：指令在服务端
// 排队（发起方离线时显示「等待 PC 上线」），agent 随每轮 tick 拉取并逐条执行、
// 回执。本文件实现单条指令的执行与回执；拉取、游标推进与并发约束在
// pollCommands（sync.go 的 tick 每轮调用）。
//
// 执行序列（任务卡 P1-2.2 ③）：accept → 若目标 pause_when_running 且进程在
// 运行 → 直接回执失败 game_running（不出 GUI 阻塞，用户改从 PC 上操作）→
// POST /objects/{id}/rollback（指令参数的 object_id / version_id）→ 复用
// handoff.go fetchRemoteVersion 的下载 + SHA-256 校验 + 原子替换 → complete
// {result:{previous_version_id}}（取自 rollback 响应，撤销仍在 PC 侧完成）。
//
// 失败约定：任一步失败 → fail <error_code>，即终态、不重试，由手机重新发起。
// error_code 用契约 4.5.8 推荐集，其余一律 unknown + 稳定摘要（摘要不带路径
// 与文件名）。本地不留半替换：下载先落扫描器忽略的临时文件，校验通过才改名。
//
// 并发模型：执行在独立协程里跑（大档下载可能持续数分钟，不能卡住同步主循环），
// 通过 cmdEvents 把结果送回主循环；state 的读写只发生在主循环协程，执行协程
// 不碰 state，避免与同步轮的数据竞争。

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"time"
)

// 指令状态（契约 §4.5.2 的服务端枚举取值）。
const (
	commandStatusQueued   = "queued"
	commandStatusRunning  = "running"
	commandStatusDone     = "done"
	commandStatusFailed   = "failed"
	commandStatusCanceled = "canceled"
	commandStatusExpired  = "expired"
)

// CommandRoleTarget 是本机作为执行方拉取指令的 role 取值（契约 §4.5.4）。
const CommandRoleTarget = "target"

// fail 回执的 error_code 推荐集（契约 4.5.8：五码 + unknown，服务端做枚举
// 校验，其他值 400 invalid_request；前向兼容新增码先改契约）。
const (
	commandFailGameRunning    = "game_running"
	commandFailFileLocked     = "file_locked"
	commandFailDiskFull       = "disk_full"
	commandFailDownloadFailed = "download_failed"
	commandFailVersionPruned  = "version_pruned"
	commandFailUnknown        = "unknown"
)

// isTerminalCommandStatus 报告指令是否已到终态（游标可越过）。
func isTerminalCommandStatus(status string) bool {
	switch status {
	case commandStatusDone, commandStatusFailed, commandStatusCanceled, commandStatusExpired:
		return true
	}
	return false
}

// runningCommand 描述正在执行的指令：执行期间 tick 跳过该目标的同步轮
// （P1-2.2 ⑤，避免与本地上传交错），且重复拉取不会对它再次 accept
// （租约内的重复 accept 服务端幂等，4.5.6）。
type runningCommand struct {
	id       string
	targetID string
	// started 用于 restore_result 的耗时字段（P2-A1）；accept 成功时刻。
	started time.Time
}

// commandEvent 是执行协程送回主循环的回执事件：主循环据此清执行标记、
// （成功时）更新本地文件记录并落盘。
type commandEvent struct {
	CmdID string
	// OK 表示恢复已完成（本地已替换、SHA-256 校验通过）。
	OK bool
	// Code 是 fail 回执的错误码；为空且 OK=false 表示本轮没有执行
	//（接受失败，或指令已被取消/过期），指令留在服务端原状态，下轮再处理。
	Code string
	// Summary 是稳定摘要（日志用；不带路径与文件名）。
	Summary string
	// 成功时回传的本地记录更新（主循环写进 state.json）。
	TargetID  string
	Rel       string
	ObjectID  string
	VersionID string
	Hash      string
	Size      int64
}

// locateObject 按 object_id 反查本地目标与相对路径：恢复指令只带对象与版本，
// 要替换哪个文件由本机同步状态决定。找不到（对象不是本机同步的，或状态丢失）
// 返回 false，由调用方回执失败。
func (s *Syncer) locateObject(objectID string) (Target, string, bool) {
	for _, t := range s.cfg.Targets {
		rec := s.state.Target(t.ID)
		for rel, f := range rec.Files {
			if f.ObjectID == objectID {
				return t, rel, true
			}
		}
	}
	return Target{}, "", false
}

// locateObjectViaServer 服务端反查回退：本机 state 没有对象记录时（新机被指恢复、
// 换机续玩场景），按对象元数据的 folder_id 匹配已配置目标并推导 rel；推导不出
// （对象不在任何目标前缀下）视为不可执行。上传侧同思路先例见 sync.go 的
// adoptExistingObject（P0-4.1）。验收发现②（2026-11-29 实机联调）。
func (s *Syncer) locateObjectViaServer(ctx context.Context, objectID string) (Target, string, bool) {
	meta, err := s.client.GetObject(ctx, objectID)
	if err != nil {
		s.log.Printf("对象 %s 服务端反查失败: %v", shortObjectID(objectID), err)
		return Target{}, "", false
	}
	for _, t := range s.cfg.Targets {
		if t.RemoteFolderID != meta.FolderID {
			continue
		}
		if t.NormalizedMode() == ModeSingleFile {
			// 单文件目标：RemoteLogicalPath 即远端文件全路径；rel 与 state
			// 记录同取文件名。
			if meta.LogicalPath != t.RemoteLogicalPath {
				continue
			}
			return t, filepath.Base(meta.LogicalPath), true
		}
		prefix := strings.TrimSuffix(t.RemoteLogicalPath, "/") + "/"
		if !strings.HasPrefix(meta.LogicalPath, prefix) {
			continue
		}
		if rel := strings.TrimPrefix(meta.LogicalPath, prefix); rel != "" {
			return t, rel, true
		}
	}
	return Target{}, "", false
}

func shortObjectID(id string) string {
	if len(id) > 16 {
		return id[:16]
	}
	return id
}

// executeCommand 执行一条恢复指令并逐段回执（时序见文件头注释）。
//
// ctx 是 Run 的长生命周期 ctx，取消即中止本次执行——指令停在 running，
// 由服务端租约（accepted_at + 10 分钟）超时后的重新接手兜底：回滚幂等、
// 恢复前固定不重复，重新执行安全（契约 4.5.6 的「至少一次」）。
func (s *Syncer) executeCommand(ctx context.Context, cmd DeviceCommand, t Target, rel string) {
	ev := commandEvent{CmdID: cmd.ID}
	defer func() {
		select {
		case s.cmdEvents <- ev:
		case <-ctx.Done():
		}
	}()

	// 1. accept：queued → running。服务端对租约内的重复 accept 幂等（4.5.6）。
	if _, err := s.client.AcceptCommand(ctx, cmd.ID); err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.Status == http.StatusConflict {
			// command_not_actionable：指令已被取消或已过期，以服务端状态为准，
			// 不执行也不回执失败（对非 running 的 fail 同样是 409）。
			s.log.Printf("恢复指令已被取消或过期，跳过执行（游标在下轮越过终态）")
			return
		}
		// 网络等异常：指令保持 queued，下轮拉取自然重试。
		s.log.Printf("接受恢复指令失败，下轮重试: %v", err)
		return
	}

	localPath := localPathFor(t, rel)

	// 2. 游戏运行守卫：不出 GUI 阻塞，直接回执失败让发起方看到原因。
	if len(t.PauseWhenRunning) > 0 && s.gameProcessCheck(t.PauseWhenRunning) {
		s.failCommandReceipt(ctx, cmd.ID, &ev, commandFailGameRunning, "PC 正在运行游戏，未执行恢复")
		return
	}

	// 3. 服务端回滚到指令指定的版本（幂等；恢复前版本由服务端自动固定 7 天）。
	obj, previous, err := s.client.Rollback(ctx, cmd.Payload.ObjectID, cmd.Payload.VersionID)
	if err != nil {
		code, summary := commandFailUnknown, "服务端恢复被拒绝"
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			if apiErr.Code == "version_pruned" {
				code = commandFailVersionPruned
			}
			summary = fmt.Sprintf("服务端恢复被拒绝（HTTP %d %s）", apiErr.Status, apiErr.Code)
		}
		s.failCommandReceipt(ctx, cmd.ID, &ev, code, summary)
		return
	}

	// 4. 取指令版本的哈希与大小（校验基准）。版本不在历史里 = 已被裁剪。
	ver, found, err := s.versionByID(ctx, obj.ID, cmd.Payload.VersionID)
	if err != nil {
		s.failCommandReceipt(ctx, cmd.ID, &ev, commandFailUnknown, "取云端版本信息失败")
		return
	}
	if !found {
		s.failCommandReceipt(ctx, cmd.ID, &ev, commandFailVersionPruned, "版本已不在云端保留范围内")
		return
	}

	// 5. 下载 + SHA-256 校验 + 原子替换（与接力处置 resolveRemote 共用实现；
	//    回滚与下载之间若被并发写入顶掉当前版本，校验不过 → 失败回执，
	//    本地文件保持原内容，租约超时后重新执行）。
	hash, size, err := s.fetchRemoteVersion(ctx, obj.ID, localPath, ver)
	if err != nil {
		s.failCommandReceipt(ctx, cmd.ID, &ev, classifyRestoreStepError(err), "下载或校验云端版本失败")
		return
	}

	// 6. complete：回执恢复前版本。回执失败不回滚本地（恢复本身已成功），
	//    指令停在 running，服务端租约超时后允许重新执行，结果一致。
	if _, err := s.client.CompleteCommand(ctx, cmd.ID, CommandResult{PreviousVersionID: previous}); err != nil {
		s.log.Printf("警告：恢复已完成但回执发送失败，服务端租约超时后会重新核对: %v", err)
	}

	ev.OK = true
	ev.TargetID, ev.Rel = t.ID, rel
	ev.ObjectID, ev.VersionID = obj.ID, ver.ID
	ev.Hash, ev.Size = hash, size
	s.log.Printf("[%s] 已按手机指令恢复 %s（→ %s，%d B，SHA-256 %s 校验通过）", t.ID, rel, ver.ID, size, shortHash(hash))
}

// failCommandReceipt 回执失败并记录稳定摘要（不带路径与文件名）。
func (s *Syncer) failCommandReceipt(ctx context.Context, cmdID string, ev *commandEvent, code, summary string) {
	ev.Code, ev.Summary = code, summary
	if _, err := s.client.FailCommand(ctx, cmdID, code); err != nil {
		// 回执本身也失败：指令停在 running，租约超时后服务端允许重新执行。
		s.log.Printf("警告：失败回执发送失败（%s），服务端租约超时后会重新执行: %v", code, err)
	}
}

// versionByID 在版本历史里找指定版本（found=false 表示已被裁剪或不存在）。
func (s *Syncer) versionByID(ctx context.Context, objectID, versionID string) (Version, bool, error) {
	list, err := s.client.ListVersions(ctx, objectID, 200)
	if err != nil {
		return Version{}, false, err
	}
	for _, v := range list.Versions {
		if v.ID == versionID {
			return v, true, nil
		}
	}
	return Version{}, false, nil
}

// handleCommandEvent 在主循环（Run 的 select）里处理执行回执：清执行标记，
// 成功时把文件记录写进 state 并落盘——不落盘的话，下轮会把恢复后的内容当成
// 「本地新变化」再传一遍，把刚恢复的版本顶回去。
func (s *Syncer) handleCommandEvent(ev commandEvent) {
	if s.cmdExec != nil && s.cmdExec.id == ev.CmdID {
		s.cmdExec = nil
	}
	var restoreDur int64
	if s.cmdExec != nil && s.cmdExec.id == ev.CmdID && !s.cmdExec.started.IsZero() {
		restoreDur = time.Since(s.cmdExec.started).Milliseconds()
	}
	switch {
	case ev.OK:
		if t := s.targetConfig(ev.TargetID); t != nil {
			s.updateFileRecord(*t, ev.Rel, ev.ObjectID, ev.VersionID, ev.Hash, ev.Size)
			if err := s.state.Save(); err != nil {
				s.log.Printf("警告：恢复后的状态写盘失败，下轮可能重传: %v", err)
			}
		} else {
			s.log.Printf("警告：恢复完成但目标配置已移除，文件记录未更新")
		}
		s.telemetry.Event("restore_result", map[string]any{
			"ok": true, "target_id": ev.TargetID, "duration_ms": restoreDur,
		})
	case ev.Code != "":
		s.log.Printf("恢复指令执行失败（%s）：%s", ev.Code, ev.Summary)
		s.telemetry.Event("restore_result", map[string]any{
			"ok": false, "error_code": ev.Code, "target_id": ev.TargetID, "duration_ms": restoreDur,
		})
	default:
		s.log.Printf("恢复指令本轮未执行，等待下轮处理")
	}
}

// classifyRestoreStepError 把下载 / 校验 / 替换阶段的错误映射进契约推荐集：
// 磁盘满 → disk_full，文件被占用（替换被锁）→ file_locked，其余 → download_failed。
func classifyRestoreStepError(err error) string {
	switch {
	case isDiskFull(err):
		return commandFailDiskFull
	case isFileLocked(err):
		return commandFailFileLocked
	default:
		return commandFailDownloadFailed
	}
}

// pollCommands 每轮 tick 顺带拉取发给本机的指令并逐条处置（P1-2.2 ②，
// 契约 §4.5.4：role=target、since=已处置游标，只执行 status=queued）。
//
// 游标推进规则（state.json.commands_seq）：只越过**连续的终态前缀**——遇到
// queued / running 就停住，中间态指令始终留在游标之后，本机重启后才能通过
// 重新拉取接手（服务端租约超时后允许重新 accept 并重新执行，至少一次语义）。
//
// 每轮最多启动一条指令的执行：大档恢复可能持续数分钟，串行执行避免两个恢复
// 互相踩；执行期间该目标的同步轮由 tick 跳过（⑤），其余目标照常同步。
func (s *Syncer) pollCommands(ctx context.Context) {
	cmds, _, err := s.client.PullCommands(ctx, CommandRoleTarget, s.state.CommandsSeq, 0)
	if err != nil {
		s.log.Printf("指令拉取失败，下轮重试: %v", err)
		return
	}
	cursor := s.state.CommandsSeq
	prefixTerminal := true
	var start *DeviceCommand
	for i := range cmds {
		cmd := cmds[i]
		switch {
		case isTerminalCommandStatus(cmd.Status):
			// 终态：游标可越过，但只越过连续终态前缀（有中间态挡着就不动）。
			if prefixTerminal && cmd.Seq > cursor {
				cursor = cmd.Seq
			}
		case cmd.Status == commandStatusQueued:
			prefixTerminal = false
			if start == nil && s.cmdExec == nil {
				start = &cmds[i]
			}
		case cmd.Status == commandStatusRunning:
			prefixTerminal = false
			if s.cmdExec != nil && s.cmdExec.id == cmd.ID {
				// 本机正在执行：租约内不重复 accept（4.5.6），等回执。
				continue
			}
			if start == nil && s.cmdExec == nil {
				start = s.reacceptRunning(ctx, cmd)
			}
		default:
			// 未知状态按中间态处理：游标不越过，留待下轮观察。
			prefixTerminal = false
		}
	}
	if cursor > s.state.CommandsSeq {
		s.state.CommandsSeq = cursor
		if err := s.state.Save(); err != nil {
			s.log.Printf("警告：指令游标写盘失败，重启后可能重复拉取: %v", err)
		}
	}
	if start == nil {
		return
	}
	// 启动执行前先定位目标：本地 state 无记录时（新机被指恢复、换机续玩场景）
	// 走服务端元数据反查回退；两者都失败则 accept 后再回执失败——契约没有
	// queued → failed 迁移，未 accept 直发 fail 会被 409 command_not_actionable
	// 拒绝、指令永久卡 queued 并每轮重复（验收发现②，2026-11-29 实机联调）。
	t, rel, ok := s.locateObject(start.Payload.ObjectID)
	if !ok {
		t, rel, ok = s.locateObjectViaServer(ctx, start.Payload.ObjectID)
	}
	if !ok {
		if _, err := s.client.AcceptCommand(ctx, start.ID); err != nil {
			s.log.Printf("恢复指令 %s accept 失败，下一轮重试: %v", start.ID, err)
			return
		}
		ev := commandEvent{CmdID: start.ID}
		s.log.Printf("恢复指令的对象不属于本机任何已配置同步目标，回执失败")
		s.failCommandReceipt(ctx, start.ID, &ev, commandFailUnknown, "本机没有该存档对应的同步目标")
		// 事件投递给主循环（与 executeCommand 的 defer 同一口径）；本路径未占
		// 执行位，handleCommandEvent 清理是幂等的。
		select {
		case s.cmdEvents <- ev:
		case <-ctx.Done():
		}
		return
	}
	s.cmdExec = &runningCommand{id: start.ID, targetID: t.ID, started: time.Now()}
	go s.executeCommand(ctx, *start, t, rel)
}

// reacceptRunning 处理「本机没有在执行的 running 指令」——上一进程执行中
// 崩溃的残留。服务端租约（accepted_at + 10 分钟）内重复 accept 原样返回
// （不动，等租约到期）；超时后刷新 accepted_at 并允许重新执行（至少一次），
// 只有租约被刷新时才重新执行。
func (s *Syncer) reacceptRunning(ctx context.Context, cmd DeviceCommand) *DeviceCommand {
	fresh, err := s.client.AcceptCommand(ctx, cmd.ID)
	if err != nil {
		s.log.Printf("重新接手恢复指令失败，下轮重试: %v", err)
		return nil
	}
	if fresh.Status != commandStatusRunning || fresh.AcceptedAt == cmd.AcceptedAt {
		// 租约未超时（或拉取与接手之间已到终态）：等待，游标不越过。
		return nil
	}
	return &fresh
}

// ---------------------------------------------------------------------------
// commands 子命令的人话化列表（P1-2.2 ⑥，风格对齐 P0-3.3 history）：
// 时间（本地 + 相对）/ 来源设备 / 状态 / 结果，任何行不超过 80 列；
// 文案走术语表（等待 PC 上线 等），不认识的枚举不亮内部字面量。
// ---------------------------------------------------------------------------

// 列宽预算：20+1+10+1+12+1+34 = 79 ≤ 80。
const (
	commandsColTime   = 20
	commandsColDevice = 10 // dev_ + 6 位 hex（与 history 的设备列同宽）
	commandsColStatus = 12 // 「等待 PC 上线」= 12 列
	commandsColResult = 34
)

// CommandStatusLabel 把指令状态映射成术语表文案（不认识的显示「未知状态」）。
func CommandStatusLabel(status string) string {
	switch status {
	case commandStatusQueued:
		return "等待 PC 上线"
	case commandStatusRunning:
		return "PC 执行中"
	case commandStatusDone:
		return "已完成"
	case commandStatusFailed:
		return "失败"
	case commandStatusCanceled:
		return "已取消"
	case commandStatusExpired:
		return "已过期"
	default:
		return "未知状态"
	}
}

// CommandFailureLabel 把失败 / 联动取消的 error_code 映射成人话；
// 未知码一律「恢复失败」，不亮内部枚举（与 iOS 侧同一口径）。
func CommandFailureLabel(code string) string {
	switch code {
	case commandFailGameRunning:
		return "PC 正在运行游戏"
	case commandFailFileLocked:
		return "本地文件被占用"
	case commandFailDiskFull:
		return "磁盘空间不足"
	case commandFailDownloadFailed:
		return "云端下载失败"
	case commandFailVersionPruned:
		return "版本已超出保留范围"
	case "target_revoked":
		return "本机已被移除配对"
	case "source_revoked":
		return "发起设备已被移除配对"
	default:
		return "恢复失败"
	}
}

// FormatCommands 渲染 commands 子命令的完整输出。cmds 按服务端返回的 seq
// 升序传入，展示时最新一条在最上面。
func FormatCommands(cmds []DeviceCommand, now time.Time) string {
	if len(cmds) == 0 {
		return "没有恢复指令记录\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "共 %d 条恢复指令：\n\n", len(cmds))
	b.WriteString(fitDisplay("时间", commandsColTime) + historyGap)
	b.WriteString(fitDisplay("来源设备", commandsColDevice) + historyGap)
	b.WriteString(fitDisplay("状态", commandsColStatus) + historyGap)
	b.WriteString(fitDisplay("结果", commandsColResult) + "\n")
	for i := len(cmds) - 1; i >= 0; i-- {
		b.WriteString(commandsRow(cmds[i], now))
		b.WriteByte('\n')
	}
	return b.String()
}

// commandsRow 渲染一行指令（不含换行）。
func commandsRow(cmd DeviceCommand, now time.Time) string {
	abs, rel := FormatVersionTime(cmd.CreatedAt, now)
	timeCell := rel
	switch {
	case abs == "":
	case rel == "":
		timeCell = abs
	default:
		timeCell = abs + "·" + rel
	}
	var b strings.Builder
	b.WriteString(fitDisplay(timeCell, commandsColTime))
	b.WriteString(historyGap)
	b.WriteString(fitDisplay(ShortDeviceID(cmd.SourceDeviceID), commandsColDevice))
	b.WriteString(historyGap)
	b.WriteString(fitDisplay(CommandStatusLabel(cmd.Status), commandsColStatus))
	b.WriteString(historyGap)
	b.WriteString(fitDisplay(commandResultText(cmd), commandsColResult))
	return b.String()
}

// commandResultText 计算结果列：done 带可撤销提示（恢复前版本短 ID），
// failed / 联动取消带人话原因，其余显示 -。
func commandResultText(cmd DeviceCommand) string {
	switch cmd.Status {
	case commandStatusDone:
		if cmd.Result != nil && cmd.Result.PreviousVersionID != "" {
			return "已恢复 · 可撤销 " + cmd.Result.PreviousVersionID
		}
		return "已恢复"
	case commandStatusFailed:
		return CommandFailureLabel(cmd.ErrorCode)
	case commandStatusCanceled:
		if cmd.ErrorCode != "" {
			return CommandFailureLabel(cmd.ErrorCode)
		}
	}
	return "-"
}
