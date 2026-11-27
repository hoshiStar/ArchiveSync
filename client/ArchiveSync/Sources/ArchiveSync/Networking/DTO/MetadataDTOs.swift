// MetadataDTOs.swift — 文件夹/对象/变更日志元数据 DTO（契约 §3/§4；
// JSON 键逐字对齐 server/internal/api/metadata.go 与 lifecycle_handlers.go）。
// 服务端 ID 一律按不透明字符串处理（与 APIEndpoints 路径参数口径一致）。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16）。

import Foundation

/// 文件夹视图（metadata.go:60-69）。
struct FolderView: Codable {
    let id: String
    let parentId: String?
    let logicalPath: String
    let name: String
    /// inherit/sync/localOnly 字面值；转 Domain 的 FolderSyncMode（rawValue 与其一致）。
    let syncMode: String
    let deleted: Bool
    let createdAt: String
    let updatedAt: String

    enum CodingKeys: String, CodingKey {
        case id
        case parentId = "parent_id"
        case logicalPath = "logical_path"
        case name
        case syncMode = "sync_mode"
        case deleted
        case createdAt = "created_at"
        case updatedAt = "updated_at"
    }
}

/// GET /api/v1/folders 响应（metadata.go:146-147；包裹键是 folders）。
struct FoldersResponse: Codable {
    let folders: [FolderView]
}

/// PUT /api/v1/folders/{id} 请求体（metadata.go:178-183；全可空，留空=保持原值）。
struct FolderPutRequest: Codable {
    let logicalPath: String?
    let name: String?
    let parentId: String?
    /// 仅发三态合法字面值（否则 400 invalid_sync_mode；UI 侧只出三态选择器）。
    let syncMode: String?

    enum CodingKeys: String, CodingKey {
        case logicalPath = "logical_path"
        case name
        case parentId = "parent_id"
        case syncMode = "sync_mode"
    }
}

/// PUT /api/v1/folders/{id} 响应（metadata.go:186-189）。
struct FolderPutResponse: Codable {
    let folder: FolderView
    let created: Bool
}

/// 对象视图（metadata.go:89-101）。
struct ObjectView: Codable {
    let id: String
    let folderId: String?
    let logicalPath: String
    let name: String
    /// 下次上传 base_version_id 的来源（契约 §4 注明）。
    let currentVersionId: String?
    let size: Int64
    let contentHash: String
    let tombstoned: Bool
    let tombstonedAt: String?
    let createdAt: String
    let updatedAt: String

    enum CodingKeys: String, CodingKey {
        case id
        case folderId = "folder_id"
        case logicalPath = "logical_path"
        case name
        case currentVersionId = "current_version_id"
        case size
        case contentHash = "content_hash"
        case tombstoned
        case tombstonedAt = "tombstoned_at"
        case createdAt = "created_at"
        case updatedAt = "updated_at"
    }
}

/// GET /api/v1/objects?folder=&include_tombstoned= 响应（metadata.go:236-239）。
struct ObjectsResponse: Codable {
    let objects: [ObjectView]
    let includeTombstoned: Bool

    enum CodingKeys: String, CodingKey {
        case objects
        case includeTombstoned = "include_tombstoned"
    }
}

/// PUT /api/v1/objects/{id} 请求体（metadata.go:285-291）。
/// MVP 客户端不直写元数据（元数据由上传会话代管）；保留 DTO 备用。
struct ObjectPutRequest: Codable {
    let folderId: String?
    let logicalPath: String?
    let name: String?
    let size: Int64?
    let contentHash: String?

    enum CodingKeys: String, CodingKey {
        case folderId = "folder_id"
        case logicalPath = "logical_path"
        case name
        case size
        case contentHash = "content_hash"
    }
}

/// PUT /api/v1/objects/{id} 响应（metadata.go:294-298）。
struct ObjectPutResponse: Codable {
    let object: ObjectView
    let version: VersionView
    let created: Bool
}

/// GET /api/v1/objects/{id} 响应（metadata.go:318-320）。
struct ObjectGetResponse: Codable {
    let object: ObjectView
}

/// DELETE /api/v1/objects/{id} 响应（metadata.go:419-422）。
struct TombstoneResponse: Codable {
    let object: ObjectView
    let alreadyTombstoned: Bool?

    enum CodingKeys: String, CodingKey {
        case object
        case alreadyTombstoned = "already_tombstoned"
    }
}

/// POST /api/v1/objects/{id}/restore 响应（lifecycle_handlers.go:19-21）。
struct RestoreResponse: Codable {
    let object: ObjectView
}

/// GET /api/v1/objects/{id}/versions 单条历史版本（versions.go versionListView）。
/// 不返回 storage_key（服务端磁盘布局细节，客户端不依赖）；is_current 由服务端标出当前版。
/// pinned / checkpointKind 为 P0-2.2 新增：pinned 固定标记；checkpoint_kind ∈
/// recent / ten_minute / hourly / daily / manual / pre_restore。两者只在 UI 层经
/// VersionLabels 映射为中文徽标，不把枚举字面量直接展示。可选解码兼容旧服务端。
struct VersionListItem: Codable, Identifiable {
    let id: String
    let size: Int64
    let contentHash: String
    let deviceId: String?
    let createdAt: String
    let isCurrent: Bool
    let pinned: Bool?
    let checkpointKind: String?

    enum CodingKeys: String, CodingKey {
        case id
        case size
        case contentHash = "content_hash"
        case deviceId = "device_id"
        case createdAt = "created_at"
        case isCurrent = "is_current"
        case pinned
        case checkpointKind = "checkpoint_kind"
    }
}

/// GET /api/v1/objects/{id}/versions 的 retention 概要（versions.go retentionView，P0-2.2）。
/// 目录行只存模式，参数为服务端冻结默认值；两种模式各自只出现属于自己的字段，
/// 因此数值字段全部可选。mode ∈ count / tiered；未知模式由 UI 按 count 口径回退。
struct RetentionSummaryView: Codable {
    let mode: String?
    let conflictPolicy: String?
    let maxVersions: Int?
    let recent: Int?
    let tenMinute: Int?
    let hourly: Int?
    let daily: Int?
    let maxBytes: Int64?

    enum CodingKeys: String, CodingKey {
        case mode
        case conflictPolicy = "conflict_policy"
        case maxVersions = "max_versions"
        case recent
        case tenMinute = "ten_minute"
        case hourly
        case daily
        case maxBytes = "max_bytes"
    }
}

/// GET /api/v1/objects/{id}/versions 响应（versions.go versionsResponse）。
/// retainedLimit = 当前生效保留数：客户端据此提示更早版本已取不回。
struct VersionsResponse: Codable {
    let objectID: String
    let currentVersionID: String?
    let retainedLimit: Int
    /// 对象所属目录的保留策略概要（P0-2.2）；旧服务端缺失时按 count 口径回退。
    let retention: RetentionSummaryView?
    let versions: [VersionListItem]

    enum CodingKeys: String, CodingKey {
        case objectID = "object_id"
        case currentVersionID = "current_version_id"
        case retainedLimit = "retained_limit"
        case retention
        case versions
    }
}

/// POST /api/v1/objects/{id}/rollback 请求体（versions.go rollbackRequest）。
struct RollbackRequest: Codable {
    let versionID: String

    enum CodingKeys: String, CodingKey {
        case versionID = "version_id"
    }
}

/// POST /api/v1/objects/{id}/rollback 响应（versions.go rollbackResponse）。
/// restoredFrom 回显实际生效版本 ID，幂等场景下便于确认结论一致。
struct RollbackResponse: Codable {
    let object: ObjectView
    let restoredFrom: String
    /// 恢复前的当前版本 ID（P0-3.1）：客户端持它做「撤销」——再回滚到该版本即可。
    /// 旧服务端缺失时为 nil，客户端不提供撤销入口（banner 仍显示恢复成功）。
    let previousVersionID: String?

    enum CodingKeys: String, CodingKey {
        case object
        case restoredFrom = "restored_from"
        case previousVersionID = "previous_version_id"
    }
}

/// 版本视图（metadata.go:124-132）。
struct VersionView: Codable {
    let id: String
    let objectId: String
    let storageKey: String
    let contentHash: String
    let size: Int64
    let deviceId: String?
    let createdAt: String

    enum CodingKeys: String, CodingKey {
        case id
        case objectId = "object_id"
        case storageKey = "storage_key"
        case contentHash = "content_hash"
        case size
        case deviceId = "device_id"
        case createdAt = "created_at"
    }
}

/// 变更日志条目（metadata.go:135-143）。
/// entityType ∈ folder/object/version；operation ∈ create/update/delete/restore/prune/purge
/// （Domain 层 ChangelogOperation/ChangelogEntityType enum，rawValue 一致）。
struct ChangeView: Codable {
    let seq: Int64
    let entityType: String
    let entityId: String
    let operation: String
    let versionId: String?
    let deviceId: String?
    let createdAt: String

    enum CodingKeys: String, CodingKey {
        case seq
        case entityType = "entity_type"
        case entityId = "entity_id"
        case operation
        case versionId = "version_id"
        case deviceId = "device_id"
        case createdAt = "created_at"
    }
}

/// GET /api/v1/changelog?since=&limit= 响应（metadata.go:471-476）。
/// latestSeq 是服务端当前最新序号（判断是否追平）；游标推进以 changes 最大 seq 为准。
struct ChangelogResponse: Codable {
    let changes: [ChangeView]
    let since: Int64
    let latestSeq: Int64
    let limit: Int

    enum CodingKeys: String, CodingKey {
        case changes
        case since
        case latestSeq = "latest_seq"
        case limit
    }
}
