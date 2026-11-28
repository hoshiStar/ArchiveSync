package agent

// P0-4.1 的接力处置：resolve（三种 keep）与 conflicts 列表。
//
// 设计文档 v1.4 第 14 节第 5 条：存档类目标跨设备冲突不做「冲突副本」——
// 游戏只读固定文件名，副本等于读不到。停住等用户三选一：
//
//	remote 用云端的：下载 + 校验 + 原子替换，本地状态更新为远端版本；
//	local  保留本机并覆盖云端：以远端 current 为 base 重传（旧版进历史，可回滚）；
//	both   两份都留：先把本地旧档原子复制为 <原名>.local-backup-<yyyyMMdd-HHmmss>，
//	       原名文件保持可用，再按 local 上传。
//
// 本文件所有动作都只动「pending 里记录的那一个文件」：失败时 pending 原样
// 保留，下次可以再 resolve；成功才清 pending 并把状态写盘。

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// keep 处置选项取值。
const (
	KeepLocal  = "local"
	KeepRemote = "remote"
	KeepBoth   = "both"
)

// localBackupMarker 是 keep=both 备份文件名里的固定片段；
// 扫描器按它把这类文件挡在同步之外（见 scan.go ignored）。
const localBackupMarker = ".local-backup-"

// keepOptions 校验 keep 取值。
var keepOptions = map[string]bool{KeepLocal: true, KeepRemote: true, KeepBoth: true}

// ConflictInfo 是 conflicts 列表的一条（P0-4.1 第 4 条：远端时间/大小/设备）。
// 纯 state.json 读取，不打网络。
type ConflictInfo struct {
	TargetID        string
	Rel             string
	LocalPath       string
	ObjectID        string
	RemoteVersionID string
	RemoteDevice    string
	RemoteCreatedAt string
	RemoteSize      int64
	DetectedAt      time.Time
	// LocalSyncedAt 是本机文件记录里最近一次同步成功的时间（P0-4.2 托盘卡片
	// 的「本机是 HH:mm 的版本」数据源）；本机从未备份过该文件时为零值。
	LocalSyncedAt time.Time
}

// ListConflicts 列出所有待处置接力，按目标 ID + 相对路径排序，输出稳定。
func (s *Syncer) ListConflicts() []ConflictInfo {
	var out []ConflictInfo
	for id, rec := range s.state.Targets {
		t := s.targetConfig(id)
		for rel, p := range rec.Pending {
			info := ConflictInfo{
				TargetID:        id,
				Rel:             rel,
				ObjectID:        p.ObjectID,
				RemoteVersionID: p.RemoteVersionID,
				RemoteDevice:    p.RemoteDevice,
				RemoteCreatedAt: p.RemoteCreatedAt,
				RemoteSize:      p.RemoteSize,
				DetectedAt:      time.UnixMilli(p.DetectedAt),
			}
			if t != nil {
				info.LocalPath = localPathFor(*t, rel)
			}
			// 本机版本时间从文件记录取（托盘卡片用；P0-4.2）。
			if f, ok := rec.Files[rel]; ok && f.SyncedAt != 0 {
				info.LocalSyncedAt = time.UnixMilli(f.SyncedAt)
			}
			out = append(out, info)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].TargetID != out[j].TargetID {
			return out[i].TargetID < out[j].TargetID
		}
		return out[i].Rel < out[j].Rel
	})
	return out
}

// targetConfig 按目标 ID 找配置；目标已从 config.json 移除时返回 nil
// （pending 仍要列出来，只是给不出本地路径）。
func (s *Syncer) targetConfig(id string) *Target {
	for i := range s.cfg.Targets {
		if s.cfg.Targets[i].ID == id {
			return &s.cfg.Targets[i]
		}
	}
	return nil
}

// localPathFor 计算目标内相对路径对应的本地落盘路径。
func localPathFor(t Target, rel string) string {
	if t.NormalizedMode() == ModeSingleFile {
		return t.LocalPath
	}
	return filepath.Join(t.LocalPath, filepath.FromSlash(rel))
}

// ResolvePending 处置一条接力（P0-4.1 第 3 条）。
//
// 失败路径（网络断、校验不过、文件被占用）不动 pending、不动本地文件；
// 成功路径清 pending、更新文件记录并落盘。
func (s *Syncer) ResolvePending(ctx context.Context, t Target, rel string, keep string) (Outcome, error) {
	out := Outcome{TargetID: t.ID, Rel: rel}
	if !keepOptions[keep] {
		return out, fmt.Errorf("keep 必须是 %s、%s 或 %s 之一", KeepLocal, KeepRemote, KeepBoth)
	}
	rec := s.state.Target(t.ID)
	p, ok := rec.Pending[rel]
	if !ok {
		return out, fmt.Errorf("%s 没有待处置的接力（用 conflicts 命令查看全部）", rel)
	}
	localPath := localPathFor(t, rel)

	switch keep {
	case KeepRemote:
		outVer, err := s.resolveRemote(ctx, t, rel, localPath, s.pendingObjectID(t, rel))
		if err != nil {
			return out, err
		}
		out.Action, out.ObjectID, out.VersionID = "resolved", p.ObjectID, outVer
		s.log.Printf("[%s] %s 已改用云端版本（%s），本地已校验替换", t.ID, rel, outVer)
	case KeepLocal, KeepBoth:
		backupPath := ""
		if keep == KeepBoth {
			var err error
			backupPath, err = backupLocalCopy(localPath, s.now())
			if err != nil {
				return out, fmt.Errorf("备份本地旧档失败，未做任何改动: %w", err)
			}
			s.log.Printf("[%s] %s 本地旧档已备份为 %s", t.ID, rel, filepath.Base(backupPath))
		}
		outVer, err := s.resolveLocal(ctx, t, rel, localPath)
		if err != nil {
			return out, err
		}
		out.Action, out.ObjectID, out.VersionID = "resolved", p.ObjectID, outVer
		s.log.Printf("[%s] %s 已按本机版本覆盖云端（旧版本保留在历史中）", t.ID, rel)
	default:
		return out, fmt.Errorf("keep 必须是 %s、%s 或 %s 之一", KeepLocal, KeepRemote, KeepBoth)
	}

	// 成功才走到这里：清 pending、刷新状态、落盘。
	s.state.ClearPending(t.ID, rel)
	if err := s.state.Save(); err != nil {
		return out, fmt.Errorf("处置已完成但状态写盘失败（重启后可能再次提示）: %w", err)
	}
	s.refreshHandoffStatus()
	return out, nil
}

// resolveRemote 用云端的：下载当前版本 + 哈希校验 + 原子替换本地文件，
// 文件记录对齐到远端版本。objectID 由调用方给出：接力处置取 pending 记录，
// 恢复指令执行器取指令参数（commands.go）。
func (s *Syncer) resolveRemote(ctx context.Context, t Target, rel, localPath, objectID string) (string, error) {
	meta, err := s.client.GetObject(ctx, objectID)
	if err != nil {
		return "", fmt.Errorf("取服务端对象失败: %w", err)
	}
	ver, err := s.currentVersionInfo(ctx, meta)
	if err != nil {
		return "", err
	}
	hash, size, err := s.fetchRemoteVersion(ctx, meta.ID, localPath, ver)
	if err != nil {
		return "", err
	}
	s.updateFileRecord(t, rel, meta.ID, ver.ID, hash, size)
	return ver.ID, nil
}

// fetchRemoteVersion 下载 objectID 当前内容，SHA-256 与大小校验通过后原子
// 替换 localPath（P1-2.2：先落临时文件、校验通过才改名——哈希不一致等任何
// 失败路径本地文件都保持原内容一个字节不动；接力处置与恢复指令执行器共用）。
// 返回落盘内容的哈希与大小（文件记录用本地实算值，与服务端 storage 口径一致）。
func (s *Syncer) fetchRemoteVersion(ctx context.Context, objectID, localPath string, want Version) (string, int64, error) {
	// 临时名带 .archivesync-part 后缀（扫描器 defaultTempSuffixes 忽略），
	// 中途崩溃最多残留一个被忽略的临时文件，不会产生半替换的存档。
	stage := localPath + ".archivesync-part"
	if err := s.client.Download(ctx, objectID, stage); err != nil {
		os.Remove(stage)
		return "", 0, fmt.Errorf("下载云端版本失败（本地文件未动）: %w", err)
	}
	hash, size, err := hashFile(stage)
	if err != nil {
		os.Remove(stage)
		return "", 0, fmt.Errorf("校验下载内容失败: %w", err)
	}
	// 哈希不一致说明内容在传输或服务端被改，不能装作成功，更不能把错的内容
	// 留在本地：删掉临时文件，原名文件保持原样。
	if normalizeHash(want.ContentHash) != hash || want.Size != size {
		os.Remove(stage)
		return "", 0, fmt.Errorf("下载内容校验不过：期望 %s/%d，实际 %s/%d（本地文件未替换）",
			want.ContentHash, want.Size, hash, size)
	}
	if err := os.Rename(stage, localPath); err != nil {
		os.Remove(stage)
		return "", 0, fmt.Errorf("替换本地文件失败: %w", err)
	}
	return hash, size, nil
}

// resolveLocal 保留本机并覆盖云端：以远端 current 为 base 重传，
// 被覆盖的远端版本留在服务端历史里，随时可回滚。
func (s *Syncer) resolveLocal(ctx context.Context, t Target, rel, localPath string) (string, error) {
	meta, err := s.client.GetObject(ctx, s.pendingObjectID(t, rel))
	if err != nil {
		return "", fmt.Errorf("取服务端对象失败: %w", err)
	}
	hash, size, err := hashFile(localPath)
	if err != nil {
		return "", fmt.Errorf("读本地文件失败: %w", err)
	}
	in := UploadInput{
		ObjectID:       meta.ID,
		FolderID:       t.RemoteFolderID,
		LogicalPath:    RemoteLogicalPathFor(t, rel),
		Name:           filepath.Base(localPath),
		Size:           size,
		ContentHash:    hash,
		IdempotencyKey: idempotencyKey(t.ID, rel, hash, size, meta.CurrentVersionID),
		BaseVersionID:  meta.CurrentVersionID,
	}
	_, ver, _, err := s.client.UploadFile(ctx, localPath, in)
	if err != nil {
		return "", fmt.Errorf("以远端为基线重传失败（本地文件未动，云端未被覆盖）: %w", err)
	}
	s.noteOwnDevice(ver.DeviceID)
	s.updateFileRecord(t, rel, meta.ID, ver.ID, hash, size)
	return ver.ID, nil
}

// pendingObjectID 取 pending 里记录的对象 ID；pending 已被清（并发处置）时给不出。
func (s *Syncer) pendingObjectID(t Target, rel string) string {
	rec := s.state.Target(t.ID)
	if p, ok := rec.Pending[rel]; ok && p.ObjectID != "" {
		return p.ObjectID
	}
	// pending 缺 object_id（旧记录）时退回文件记录或按路径反查由上层报错。
	if f, ok := rec.Files[rel]; ok {
		return f.ObjectID
	}
	return ""
}

// currentVersionInfo 拿当前版本的哈希与大小，下载校验用。
func (s *Syncer) currentVersionInfo(ctx context.Context, meta ObjectMeta) (Version, error) {
	list, err := s.client.ListVersions(ctx, meta.ID, 200)
	if err != nil {
		return Version{}, fmt.Errorf("取版本列表失败: %w", err)
	}
	for _, v := range list.Versions {
		if v.ID == meta.CurrentVersionID {
			return v, nil
		}
	}
	return Version{}, fmt.Errorf("当前版本 %s 在历史列表中找不到（可能已被裁剪）", meta.CurrentVersionID)
}

// updateFileRecord 把处置结果写进目标文件记录（含 mtime，幂等跳过才准）。
func (s *Syncer) updateFileRecord(t Target, rel, objectID, versionID, hash string, size int64) {
	rec := s.state.Target(t.ID)
	f := rec.Files[rel]
	f.ObjectID = objectID
	f.VersionID = versionID
	f.Hash = hash
	f.Size = size
	f.SyncedAt = NowMillis(s.now())
	if info, err := os.Stat(localPathFor(t, rel)); err == nil {
		f.MTimeMillis = NowMillis(info.ModTime())
	}
	rec.Files[rel] = f
	s.state.PutTarget(t.ID, *rec)
}

// backupLocalCopy 把本地旧档原子复制为 <原名>.local-backup-<yyyyMMdd-HHmmss>。
//
// 时间取处置时刻（产生备份的设备本地时区），格式不含任何文件名非法字符；
// 先写同目录临时文件再 rename：复制中断最多留一个 .tmp（扫描器本来就忽略），
// 不会出现半截的备份文件，原名文件全程不动。
func backupLocalCopy(path string, now time.Time) (string, error) {
	src, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer src.Close()
	dst := path + localBackupMarker + now.Format("20060102-150405")
	tmp := dst + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(f, src); err != nil {
		f.Close()
		os.Remove(tmp)
		return "", fmt.Errorf("复制本地旧档失败: %w", err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("写备份文件失败: %w", err)
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return "", fmt.Errorf("落备份文件失败: %w", err)
	}
	return dst, nil
}

// ResolvePendingByPath 是给 CLI 用的入口：按目标 ID + 相对路径处置。
// 目标不存在时返回错误。
func (s *Syncer) ResolvePendingByPath(ctx context.Context, targetID, rel, keep string) (Outcome, error) {
	t := s.targetConfig(targetID)
	if t == nil {
		return Outcome{}, fmt.Errorf("配置里没有 id=%s 的目标", targetID)
	}
	if rel == "" && t.NormalizedMode() == ModeSingleFile {
		rel = filepath.Base(t.LocalPath)
	}
	return s.ResolvePending(ctx, *t, rel, keep)
}
