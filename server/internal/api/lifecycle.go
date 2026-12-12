// 本文件实现里程碑 5 的「版本裁剪」与「回收站生命周期」的编排层。
//
// 为什么单独一个文件、单独一个服务：
//   - metadata 包只做「DB 事务内可回滚的部分」，把要删的 storage_key 交出来；
//   - storage 包只做字节，不知道什么是对象与版本；
//   - 「事务提交后删盘、删盘失败只记日志」这个先后顺序属于编排，放 api 层。
//
// 三件事的边界（与 metadata/lifecycle.go 的注释一一对应）：
//   - Restore：只清墓碑，不动内容，不产生磁盘操作；
//   - Prune：对象还在，只丢超出保留数量的旧版本（DB 行 + 磁盘文件）；
//   - PurgeExpired：墓碑超过保留期，对象连同全部版本一起物理消失（DB 行 + 磁盘文件）。
package api

import (
	"context"
	"log"
	"time"

	"archivesync/server/internal/metadata"
	"archivesync/server/internal/storage"
)

// errCodeAlreadyActive 表示对象当前不在回收站，无需恢复。
//
// 用 409 而不是 200：客户端拿到它就知道「手里的状态过期了」，而不是
// 「这次调用成功了」——静默返回 200 会让它误以为恢复动作真的改变了什么。
const errCodeAlreadyActive = "already_active"

// PruneOutcome 是一次版本裁剪对外的结果。
//
// VersionCounts 是裁剪后仍在的版本数，Pruned 是这次删掉的版本数，
// FailedDeletes 是「DB 行已删但磁盘文件没删掉」的个数——这个数大于 0 说明
// 留下了孤儿文件，需要后续人工或巡检清理，必须能看见，不能吞掉。
type PruneOutcome struct {
	ObjectID      string
	Remaining     int
	Pruned        int
	FailedDeletes int
	// RetentionCapped 表示本轮按目录策略裁剪时触发了单对象字节上限
	// （tiered 模式、保留集合总字节超 MaxBytes）。上传提交响应把它透传给
	// 客户端（retention_capped=true）：不重试、不报错，提示已固定版本仍保留。
	RetentionCapped bool
}

// PurgeOutcome 是一次回收站清理对外的结果。
type PurgeOutcome struct {
	Objects       int
	Versions      int
	Folders       int
	FailedDeletes int
}

// LifecycleService 是版本裁剪与回收站生命周期的编排接口。
//
// 定义成接口是为了让 handler 与上传路径可以注入替身测错误分支；
// 生产路径由 NewLifecycleService 提供真实实现。
type LifecycleService interface {
	// Restore 把对象从回收站恢复。
	Restore(ctx context.Context, userID, objectID string) (metadata.Object, error)
	// Prune 把某对象超出保留数量的旧版本裁掉（含磁盘文件）。
	Prune(ctx context.Context, userID, objectID string) (PruneOutcome, error)
	// PurgeExpired 物理删除墓碑超过保留期的对象（含全部版本与磁盘文件）。
	PurgeExpired(ctx context.Context, userID string) (PurgeOutcome, error)
}

// Lifecycle 是 LifecycleService 的真实实现。
type Lifecycle struct {
	db           *metadata.DB
	store        *storage.LocalStore
	versionsKeep int
	retention    time.Duration
	now          func() time.Time // 可替换时钟，供测试快进
}

// NewLifecycleService 构造函数。
//
// versionsKeep <= 0 时用 5，retention <= 0 时用 30 天——两个默认值都来自
// 设计文档第 60/62 行，改这些值等于改产品规则。
func NewLifecycleService(db *metadata.DB, store *storage.LocalStore) *Lifecycle {
	return &Lifecycle{
		db:           db,
		store:        store,
		versionsKeep: metadata.DefaultVersionsToKeep,
		retention:    metadata.DefaultRecycleBinRetention,
		now:          time.Now,
	}
}

// WithRetention 返回一个换了回收站保留期的副本，供 main.go 按配置构造。
func (l *Lifecycle) WithRetention(d time.Duration) *Lifecycle {
	if d <= 0 {
		return l
	}
	cp := *l
	cp.retention = d
	return &cp
}

// Retain 返回当前的保留期，供启动日志报告实际生效的配置。
func (l *Lifecycle) Retain() time.Duration { return l.retention }

// WithClock 返回一个换了时钟的副本，供测试快进 30 天而不用真的等。
//
// 沿用 auth 包 TestPairingCodeExpires 的做法：所有时间相关判定都从 now 取，
// 测试注入固定时钟即可断言边界两侧，比 sleep 稳定且快。
func (l *Lifecycle) WithClock(now func() time.Time) *Lifecycle {
	if now == nil {
		return l
	}
	cp := *l
	cp.now = now
	return &cp
}

// Restore 把对象从回收站恢复。没有磁盘操作。
func (l *Lifecycle) Restore(ctx context.Context, userID, objectID string) (metadata.Object, error) {
	return l.db.RestoreObject(ctx, userID, objectID, l.now())
}

// Prune 裁掉某对象超出保留数量的旧版本。
//
// 顺序是「先删 DB 行（事务内，可回滚）→ 事务提交后删磁盘文件」。
// 反过来先删盘的话，事务一旦回滚就留下「版本行还在、文件没了」的坏状态，
// 客户端下载直接 500 content_missing，比留个孤儿文件严重得多。
// 因此删盘失败只累计计数并记日志，不回滚也不报错。
func (l *Lifecycle) Prune(ctx context.Context, userID, objectID string) (PruneOutcome, error) {
	// 按对象所属目录的保留策略裁剪：count（含无目录的旧数据）与旧 5 版行为
	// 完全一致；tiered 走分层保留，pin 与 current 不裁，并回传是否触字节上限。
	res, capped, err := l.db.PruneVersionsForPolicy(ctx, userID, objectID, l.now())
	if err != nil {
		return PruneOutcome{}, err
	}

	out := PruneOutcome{
		ObjectID:        objectID,
		Remaining:       len(res.Kept),
		Pruned:          len(res.Pruned),
		RetentionCapped: capped,
	}
	for _, key := range res.PrunedStorageKeys() {
		if err := l.store.Delete(ctx, key); err != nil {
			out.FailedDeletes++
			log.Printf("[prune] 裁剪版本后删除内容文件失败（留作孤儿待清理）: storage_key=%s err=%v", key, err)
		}
	}
	return out, nil
}

// PurgeExpired 物理删除墓碑超过保留期的对象。
//
// 同样的顺序约束：DB 事务提交之后才删盘。
func (l *Lifecycle) PurgeExpired(ctx context.Context, userID string) (PurgeOutcome, error) {
	purged, err := l.db.PurgeExpiredTombstones(ctx, userID, l.now(), l.retention)
	if err != nil {
		return PurgeOutcome{}, err
	}

	out := PurgeOutcome{Objects: len(purged)}
	for _, p := range purged {
		out.Versions += len(p.Versions)
		for _, key := range p.PurgedStorageKeys() {
			if err := l.store.Delete(ctx, key); err != nil {
				out.FailedDeletes++
				log.Printf("[purge] 清理回收站后删除内容文件失败（留作孤儿待清理）: storage_key=%s err=%v", key, err)
			}
		}
		// 全部版本文件删完后，objects/<object_id>/ 会留一个空目录。
		// 空目录不占空间，但会让「这个对象还在不在」变难判断——运维按目录
		// 盘点磁盘时会以为对象还在。顺手删掉；非空（有删失败的文件）就留着。
		if err := l.store.RemoveObjectDirIfEmpty(p.ObjectID); err != nil {
			out.FailedDeletes++
			log.Printf("[purge] 清理空对象目录失败（留待下次清理）: object_id=%s err=%v", p.ObjectID, err)
		}
	}

	// 目录软删行的清理（设计节 §3.3）：只删「已软删超期 且 目录下已无任何
	// 对象行（含墓碑）」的 folders 行。放在对象清理之后同一轮里，是因为
	// 对象的物理删除会改变「目录下还有没有对象行」这个判定——先清对象再判
	// 目录，同一轮里就能把刚腾空的目录一起收掉，不用再多等一天。
	purgedFolders, err := l.db.PurgeExpiredFolders(ctx, userID, l.now(), l.retention)
	if err != nil {
		// 目录清理失败不该让整轮清理报错：对象侧已经提交，重跑一轮自然重试。
		log.Printf("[purge] 清理过期目录失败（留待下次清理）: %v", err)
	} else {
		out.Folders = len(purgedFolders)
		for _, p := range purgedFolders {
			log.Printf("[purge] 已物理删除软删超期的空目录: folder_id=%s logical_path=%s", p.FolderID, p.LogicalPath)
		}
	}
	return out, nil
}
