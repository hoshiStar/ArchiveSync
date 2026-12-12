package agent

// P2-S4 桌面端目标管理：目标级暂停、清理本机副本、重新同步、
// 删除云端目录、移除同步关系。只操作「云端已确认同步过」的记录，
// 纯本地文件一律不碰；所有写盘都走 state.Save() / SaveConfig() 的原子写。

import (
	"context"
	"errors"
	"fmt"
	"os"
)

// ReleaseTarget 清理目标的本机副本：删除所有「云端已确认同步过」的本地文件，
// 并从 state 的文件记录里移除对应条目（否则下一轮会把「文件消失」当异常刷日志，
// 或更糟——当成新文件重新上传）。
//
// 只删 Files 里带 ObjectID 的 rel；纯本地文件（state 里没有记录）一个都不动。
// 目录目标只删文件、保留目录本身；单文件目标删该文件。返回实际删除的文件数。
func ReleaseTarget(ctx context.Context, t Target, sc *Scanner, st *State) (int, error) {
	_ = ctx // 本地操作，不需要网络；保留 ctx 与其余动作签名一致。
	_ = sc  // 接口兼容（GUI 侧注入点保留扫描器参数）；清理只看 state 记录。
	if st == nil {
		return 0, errors.New("状态未初始化")
	}
	rec := st.Target(t.ID)
	released := 0
	var firstErr error
	for rel, f := range rec.Files {
		if f.ObjectID == "" {
			// 纯本地文件：不在管理范围，绝不删除。
			continue
		}
		path := localPathFor(t, rel)
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			if firstErr == nil {
				firstErr = fmt.Errorf("删除 %s 失败: %w", path, err)
			}
			continue
		}
		delete(rec.Files, rel)
		released++
	}
	// rec 是 Target() 返回的副本，必须写回 map 再 Save。
	st.PutTarget(t.ID, *rec)
	if err := st.Save(); err != nil {
		return released, err
	}
	return released, firstErr
}

// RestoreTarget 重新同步目标：对 state 里每个有 ObjectID 的记录从云端下载并
// 校验 hash 后落回原相对路径。复用 handoff.go 的 fetchRemoteVersion 实现
//（.archivesync-part 临时文件 → SHA-256/大小校验 → os.Rename 原子替换），
// 并额外校验落盘内容的 hash 与 FileRecord.Hash 一致；校验不过报错，
// 本地文件保持原样一个字节不动。成功后更新 FileRecord.MTimeMillis。
func RestoreTarget(ctx context.Context, client *Client, st *State, t Target) (int, error) {
	if client == nil {
		return 0, errors.New("客户端未初始化")
	}
	if st == nil {
		return 0, errors.New("状态未初始化")
	}
	rec := st.Target(t.ID)
	// 复用 fetchRemoteVersion：它只用 s.client.Download，构造最小 Syncer 即可。
	s := &Syncer{client: client}
	restored := 0
	var firstErr error
	for rel, f := range rec.Files {
		if f.ObjectID == "" {
			continue
		}
		meta, err := client.GetObject(ctx, f.ObjectID)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("取服务端对象 %s 失败: %w", f.ObjectID, err)
			}
			continue
		}
		// currentVersionInfo 取当前版本的哈希与大小（走同一套版本列表口径）。
		want, err := s.currentVersionInfo(ctx, meta)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", rel, err)
			}
			continue
		}
		path := localPathFor(t, rel)
		hash, _, err := s.fetchRemoteVersion(ctx, f.ObjectID, path, want)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("恢复 %s 失败: %w", rel, err)
			}
			continue
		}
		// fetchRemoteVersion 已校验服务端当前版本哈希；这里再与本地记录核对，
		// 不一致说明本地基线已失真，报错而不是偷偷改基线（避免掩盖错档）。
		if f.Hash != "" && normalizeHash(f.Hash) != hash {
			if firstErr == nil {
				firstErr = fmt.Errorf("恢复 %s 后哈希与本地记录不一致：期望 %s，实际 %s", rel, f.Hash, hash)
			}
			continue
		}
		if info, statErr := os.Stat(path); statErr == nil {
			f.MTimeMillis = NowMillis(info.ModTime())
			f.Hash = hash
			f.Size = want.Size
			f.VersionID = meta.CurrentVersionID
			rec.Files[rel] = f
		}
		restored++
	}
	st.PutTarget(t.ID, *rec)
	if err := st.Save(); err != nil {
		return restored, err
	}
	return restored, firstErr
}

// DeleteTargetRemote 删除云端目录。先检查目录下是否还有未墓碑对象
//（GET /api/v1/objects?folder={id} 默认排除墓碑），有则返回带计数的错误；
// 全部清空后才调 DELETE /api/v1/folders/{id}（S1 新增端点，幂等）。
func DeleteTargetRemote(ctx context.Context, client *Client, st *State, t Target) error {
	if client == nil {
		return errors.New("客户端未初始化")
	}
	objs, err := client.ListObjects(ctx, t.RemoteFolderID)
	if err != nil {
		return fmt.Errorf("列出云端目录对象失败: %w", err)
	}
	active := 0
	for _, o := range objs {
		if !o.Tombstoned {
			active++
		}
	}
	if active > 0 {
		// 冻结文案（设计节 §4 / 契约 4.1.1）：这个文件夹里还有 {N} 个文件、{M} 个子文件夹。请先删除或清空它们。
		// 客户端 ListObjects 预检只能拿到未墓碑对象数，子目录数由服务端 409 的 blocking 给出权威值，
		// 这里按 0 预填；真正的 blocking.child_folders 以 DeleteFolder 返回的 409 为准。
		return &FolderNotEmptyError{
			Message:  fmt.Sprintf("这个文件夹里还有 %d 个文件、0 个子文件夹。请先删除或清空它们。", active),
			Blocking: FolderBlocking{Objects: active, ChildFolders: 0},
		}
	}
	if err := client.DeleteFolder(ctx, t.RemoteFolderID); err != nil {
		return err
	}
	if st != nil {
		// 目录已删：清掉该目标的本地文件记录（云端对象已墓碑/清空，
		// 本地记录留着只会让后续 restore 拿到死 object_id）。
		delete(st.Targets, t.ID)
		if err := st.Save(); err != nil {
			return err
		}
	}
	return nil
}

// RemoveTargetFromConfig 从配置里移除一个目标（A 语义：只解除本机同步关系）。
// 不动本地文件、不动云端对象；先原子写 config，再删 state 里该目标的记录。
// 注意 cfg 会被原地修改，调用方（托盘）收到后据此 OnConfigSaved。
func RemoveTargetFromConfig(configPath string, cfg *Config, st *State, targetID string) error {
	if cfg == nil {
		return errors.New("配置未初始化")
	}
	idx := -1
	for i, t := range cfg.Targets {
		if t.ID == targetID {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("配置里没有 id=%s 的目标", targetID)
	}
	cfg.Targets = append(cfg.Targets[:idx], cfg.Targets[idx+1:]...)
	if err := SaveConfig(configPath, cfg); err != nil {
		return err
	}
	if st != nil {
		delete(st.Targets, targetID)
		if err := st.Save(); err != nil {
			return err
		}
	}
	return nil
}

// TargetLocalUsage 统计目标在 state 中有记录且本地仍存在的文件的字节数与个数。
// 供 targets list 与设置页「本机占用」列共用，避免两处口径漂移。
func TargetLocalUsage(t Target, st *State) (int64, int) {
	if st == nil {
		return 0, 0
	}
	var bytes int64
	count := 0
	for rel, f := range st.Target(t.ID).Files {
		if f.ObjectID == "" {
			continue
		}
		info, err := os.Stat(localPathFor(t, rel))
		if err != nil || info.IsDir() {
			continue
		}
		bytes += info.Size()
		count++
	}
	return bytes, count
}

// humanBytes 把字节数转成人类可读形式（设置页 JS 侧有对应实现，这里给 CLI）。
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	v, u := float64(n), "B"
	for _, s := range []string{"KB", "MB", "GB", "TB"} {
		v /= unit
		u = s
		if v < unit {
			break
		}
	}
	return fmt.Sprintf("%.1f %s", v, u)
}

