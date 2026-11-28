// 本文件实现服务端余量聚合查询（P1-2.5，契约 §4.6）。
//
// 口径在 api-contract.md §4.6.1 冻结，改动前先改契约：
//   - total_bytes：该用户全部版本行（活跃对象 + 回收站对象）的 SUM(size)。
//     选全部版本而不是当前版本，是因为磁盘上每个历史版本都是一个真实文件
//     （storage_key 每版本一个），这个口径才能与 objects/ 区磁盘逐文件求和对账。
//   - recycle_bytes / recycle_objects：只统计墓碑对象（回收站）；是 total 的子集。
//     回收站对象不计入 by_folder（位置页明细页的「回收站占用行」单独展示它）。
//   - by_folder：只含活跃对象、folder_id 非空且 folders 表有对应行的分组；
//     空文件夹不出现；按 bytes 降序、同字节按 logical_path 升序，顺序稳定。
//
// 不物化、每次实时聚合：个人自建量级足够（十万级版本行再议物化，P2 backlog，
// 见任务卡 P1-2.5 风险注记）。三个查询放在同一个只读事务里，与 ListChanges
// 同一理由：保证 total / recycle / by_folder 来自同一快照，不会在并发提交时
// 拼出一组互相矛盾的数字。
package metadata

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// FolderStorageUsage 是 by_folder 的一个分组行（契约 §4.6.1）。
// JSON 表示由 api 层的视图负责（snake_case），store 层只出内存结构。
type FolderStorageUsage struct {
	FolderID    string
	LogicalPath string
	Objects     int64
	Bytes       int64
}

// StorageSummary 是服务端余量聚合的结果（契约 §4.6.1 响应体的数据面）。
// 磁盘余量不在 store 层取——它是平台相关统计（statfs / GetDiskFreeSpaceEx），
// 属 api 层职责，见 internal/api/diskusage_unix.go / diskusage_windows.go。
type StorageSummary struct {
	TotalBytes     int64
	RecycleBytes   int64
	RecycleObjects int64
	ByFolder       []FolderStorageUsage
}

// SummarizeStorage 聚合某用户的版本占用（P1-2.5）。
//
// 边界口径（契约 §4.6.1，测试锁定）：
//   - 空库返回全零，ByFolder 是空数组语义（非 nil）；
//   - folder_id 为空或目录行缺失的对象只进 total，不进 by_folder，
//     因此恒有 total ≥ Σ by_folder.bytes + recycle，差额即「无目录对象」。
func (d *DB) SummarizeStorage(ctx context.Context, userID string) (StorageSummary, error) {
	if strings.TrimSpace(userID) == "" {
		return StorageSummary{}, fmt.Errorf("%w: 用户 ID 不能为空", ErrInvalidInput)
	}

	tx, err := d.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return StorageSummary{}, fmt.Errorf("metadata: 开启余量聚合事务失败: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var s StorageSummary

	// 1) 全部版本字节（活跃 + 回收站对象）。
	const totalQ = `SELECT COALESCE(SUM(v.size), 0)
	                FROM object_versions v
	                JOIN objects o ON o.id = v.object_id
	                WHERE o.user_id = ?`
	if err := tx.QueryRowContext(ctx, totalQ, userID).Scan(&s.TotalBytes); err != nil {
		return StorageSummary{}, fmt.Errorf("metadata: 聚合版本总字节失败: %w", err)
	}

	// 2) 回收站占用：墓碑对象的版本字节合计与对象个数（去重，不是版本数）。
	const recycleQ = `SELECT COALESCE(SUM(v.size), 0), COUNT(DISTINCT o.id)
	                  FROM object_versions v
	                  JOIN objects o ON o.id = v.object_id
	                  WHERE o.user_id = ? AND o.tombstoned_at IS NOT NULL`
	if err := tx.QueryRowContext(ctx, recycleQ, userID).Scan(&s.RecycleBytes, &s.RecycleObjects); err != nil {
		return StorageSummary{}, fmt.Errorf("metadata: 聚合回收站占用失败: %w", err)
	}

	// 3) 按目录分组（活跃对象）。INNER JOIN folders 同时挡掉两类：
	//    folder_id 为空的对象、目录行缺失（或属于他人）的对象——它们只进 total。
	//    空文件夹没有行可分组，天然不出现。folders.id 是主键，join 至多一行，
	//    GROUP BY o.folder_id 即可（logical_path 函数依赖于它）。
	const folderQ = `SELECT o.folder_id, f.logical_path,
	                        COUNT(DISTINCT o.id), COALESCE(SUM(v.size), 0)
	                 FROM object_versions v
	                 JOIN objects o ON o.id = v.object_id
	                 JOIN folders f ON f.id = o.folder_id AND f.user_id = o.user_id
	                 WHERE o.user_id = ? AND o.tombstoned_at IS NULL
	                   AND o.folder_id IS NOT NULL AND o.folder_id <> ''
	                 GROUP BY o.folder_id
	                 ORDER BY COALESCE(SUM(v.size), 0) DESC, f.logical_path ASC, o.folder_id ASC`
	rows, err := tx.QueryContext(ctx, folderQ, userID)
	if err != nil {
		return StorageSummary{}, fmt.Errorf("metadata: 按目录聚合占用失败: %w", err)
	}
	s.ByFolder = make([]FolderStorageUsage, 0, 8)
	for rows.Next() {
		var u FolderStorageUsage
		if err := rows.Scan(&u.FolderID, &u.LogicalPath, &u.Objects, &u.Bytes); err != nil {
			rows.Close()
			return StorageSummary{}, fmt.Errorf("metadata: 解析目录占用行失败: %w", err)
		}
		s.ByFolder = append(s.ByFolder, u)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return StorageSummary{}, fmt.Errorf("metadata: 遍历目录占用失败: %w", err)
	}
	rows.Close()

	if err := tx.Commit(); err != nil {
		return StorageSummary{}, fmt.Errorf("metadata: 提交余量聚合事务失败: %w", err)
	}
	return s, nil
}
