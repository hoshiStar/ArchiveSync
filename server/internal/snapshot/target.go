package snapshot

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// targetVersion 是一次快照要覆盖的单个版本，字段来自
// objects × object_versions 联查（设计 §3.3 第 2 步）。
//
// 口径（设计 §3.2 要点）：只含「当时 retention 仍保留着」的版本。
// 版本裁剪（prune）与回收站清理（purge）都是物理删行，因此
// object_versions 里现存的所有行就是 retention 保留中的全集，
// 联查无需再按策略重算——manifest 与主存储 retention 现状逐字一致。
// 回收站里的墓碑对象同样保留中（30 天保留期），一并覆盖。
type targetVersion struct {
	ObjectID         string
	LogicalPath      string
	Name             string
	CurrentVersionID string
	VersionID        string
	StorageKey       string
	Size             int64
	ContentHash      string
	CheckpointKind   string
	Pinned           bool
	CreatedAt        time.Time
}

// dbQueryer 是目标清单查询需要的最小 DB 能力：*sql.DB 满足它，
// 因此同一份查询既可跑在主库、也可跑在快照 DB 副本上。
type dbQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// loadTargetList 联查 objects × object_versions 生成目标清单，并返回
// 该库当前最大 changelog seq（manifest.covered_until_seq，可观测对账用）。
//
// 设计 D6 的一致性保证：调用方把这个查询跑在 VACUUM INTO 产出的 DB 副本上，
// 清单与随快照交付的 DB 来自同一时点——对象文件复制期间的新上传不在本轮。
func loadTargetList(ctx context.Context, q dbQueryer, userID string) ([]targetVersion, int64, error) {
	const qVersions = `SELECT o.id, o.logical_path, o.name, o.current_version_id,
		                      v.id, v.storage_key, v.size, v.content_hash,
		                      v.checkpoint_kind, v.pinned, v.created_at
		               FROM objects o
		               JOIN object_versions v ON v.object_id = o.id
		               WHERE o.user_id = ?
		               ORDER BY o.id ASC, v.created_at ASC, v.id ASC`
	rows, err := q.QueryContext(ctx, qVersions, userID)
	if err != nil {
		return nil, 0, fmt.Errorf("snapshot: 联查对象版本失败: %w", err)
	}
	defer rows.Close()

	var out []targetVersion
	for rows.Next() {
		var (
			t          targetVersion
			currentVer sql.NullString
			pinned     int64
			createdAt  int64
		)
		if err := rows.Scan(&t.ObjectID, &t.LogicalPath, &t.Name, &currentVer,
			&t.VersionID, &t.StorageKey, &t.Size, &t.ContentHash,
			&t.CheckpointKind, &pinned, &createdAt); err != nil {
			return nil, 0, fmt.Errorf("snapshot: 解析对象版本行失败: %w", err)
		}
		t.CurrentVersionID = currentVer.String
		t.Pinned = pinned != 0
		t.CreatedAt = time.UnixMilli(createdAt)
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("snapshot: 遍历对象版本失败: %w", err)
	}

	var covered int64
	if err := q.QueryRowContext(ctx,
		`SELECT COALESCE(MAX(seq), 0) FROM changelog`).Scan(&covered); err != nil {
		return nil, 0, fmt.Errorf("snapshot: 读取 changelog 最大序号失败: %w", err)
	}
	return out, covered, nil
}

// planIncrement 对比目标清单与现有 manifest，得出「主存储有、副本无」的
// 增量 storage_key 集合（设计 §3.3 第 3 步）。prev 为 nil（首次快照或
// manifest 缺失）时全量复制。输出保持目标清单的相对顺序，保证逐文件
// 复制的顺序可复现。
func planIncrement(target []targetVersion, prev *Manifest) []targetVersion {
	covered := make(map[string]bool)
	if prev != nil {
		for _, obj := range prev.Objects {
			for _, v := range obj.Versions {
				covered[v.StorageKey] = true
			}
		}
	}
	var out []targetVersion
	for _, t := range target {
		if covered[t.StorageKey] {
			continue
		}
		out = append(out, t)
	}
	return out
}

// buildManifest 由目标清单构建新的全量 manifest（设计 §3.2 schema v1）。
//
// 排序：对象按 object_id 升序、版本按 created_at 再 version_id 升序——
// 与联查的 ORDER BY 一致，使 manifest 内容只由库内数据决定（幂等稳定）。
func buildManifest(target []targetVersion, coveredUntilSeq int64, serverVersion string, at time.Time) *Manifest {
	grouped := make(map[string]*ManifestObject)
	order := make([]string, 0, 8)
	var versionCount int
	var totalBytes int64

	sorted := make([]targetVersion, len(target))
	copy(sorted, target)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].ObjectID != sorted[j].ObjectID {
			return sorted[i].ObjectID < sorted[j].ObjectID
		}
		if !sorted[i].CreatedAt.Equal(sorted[j].CreatedAt) {
			return sorted[i].CreatedAt.Before(sorted[j].CreatedAt)
		}
		return sorted[i].VersionID < sorted[j].VersionID
	})

	for _, t := range sorted {
		obj, ok := grouped[t.ObjectID]
		if !ok {
			obj = &ManifestObject{
				ObjectID:         t.ObjectID,
				LogicalPath:      t.LogicalPath,
				Name:             t.Name,
				CurrentVersionID: t.CurrentVersionID,
			}
			grouped[t.ObjectID] = obj
			order = append(order, t.ObjectID)
		}
		obj.Versions = append(obj.Versions, ManifestVersion{
			VersionID:      t.VersionID,
			StorageKey:     t.StorageKey,
			Size:           t.Size,
			ContentHash:    t.ContentHash,
			CheckpointKind: t.CheckpointKind,
			Pinned:         t.Pinned,
			CreatedAt:      t.CreatedAt.UTC().Format(time.RFC3339),
		})
		versionCount++
		totalBytes += t.Size
	}

	m := &Manifest{
		SchemaVersion:   manifestVersionV1,
		LastSnapshotAt:  at.UTC().Format(time.RFC3339),
		ServerVersion:   serverVersion,
		CoveredUntilSeq: coveredUntilSeq,
		ObjectCount:     len(order),
		VersionCount:    versionCount,
		TotalBytes:      totalBytes,
		Objects:         make([]ManifestObject, 0, len(order)),
	}
	for _, id := range order {
		m.Objects = append(m.Objects, *grouped[id])
	}
	return m
}

// safeStorageKey 校验来自 DB 的 storage_key 可以安全地拼进副本目录路径：
// 必须是 objects/<段>/<段>，段内无分隔符、穿越与 NUL。与 storage 包的
// validSegment 同一口径（那边未导出，这里按快照需要的最小集重写）。
// 键由服务端自己写库生成，正常全部合法；校验是防御 DB 被外部改动后的
// 路径逃逸。
func safeStorageKey(key string) error {
	normalized := strings.ReplaceAll(key, `\`, "/")
	parts := strings.Split(normalized, "/")
	if len(parts) != 3 || parts[0] != dirObjects {
		return fmt.Errorf("snapshot: storage_key %q 不是 objects/<id>/<ver> 形式", key)
	}
	for _, seg := range parts[1:] {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("snapshot: storage_key %q 含非法路径段", key)
		}
		if strings.ContainsAny(seg, `:`+"\x00") {
			return fmt.Errorf("snapshot: storage_key %q 含非法字符", key)
		}
	}
	return nil
}
