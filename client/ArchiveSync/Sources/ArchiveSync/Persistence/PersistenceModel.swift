// PersistenceModel.swift — Core Data 模型：纯代码 NSManagedObjectModel（tech-spec §4）。
//
// 选型理由（tech-spec §4.1）：iOS 15 最低 → SwiftData（iOS 17+）不可用；Core Data 覆盖。
// 用纯代码构建模型而非 .xcdatamodeld：Swift Package 纯文本友好、Windows 侧可审计、
// 避免 Xcode 私有格式漂移。实体与属性对应 tech-spec §4.2 表（6 实体）。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16）。

import Foundation
import CoreData

enum PersistenceModel {
    /// 单例模型（NSPersistentContainer 要求模型实例在整个生命周期内稳定）。
    static let shared: NSManagedObjectModel = build()

    // MARK: - 属性构造小工具

    private static func attr(_ name: String, _ type: NSAttributeType,
                             optional: Bool = false) -> NSAttributeDescription {
        let a = NSAttributeDescription()
        a.name = name
        a.attributeType = type
        a.isOptional = optional
        return a
    }

    private static func entity(_ name: String, _ managedClass: String,
                               _ attrs: [NSAttributeDescription]) -> NSEntityDescription {
        let e = NSEntityDescription()
        e.name = name
        e.managedObjectClassName = managedClass
        e.properties = attrs
        return e
    }

    // MARK: - 模型构建（tech-spec §4.2 六实体；iOS 15 兼容：UUID/Int64 原生支持）

    private static func build() -> NSManagedObjectModel {
        let model = NSManagedObjectModel()

        // CDFolder：目录树；syncEnabled 为推导落库的有效值（避免渲染遍历父链）。
        let folder = entity("CDFolder", "ManagedFolder", [
            attr("id", .UUIDAttributeType),
            attr("parentID", .UUIDAttributeType, optional: true),
            attr("name", .stringAttributeType, optional: true),
            attr("logicalPath", .stringAttributeType, optional: true),
            attr("syncMode", .stringAttributeType, optional: true),      // inherit/sync/localOnly 字面值
            attr("syncEnabled", .booleanAttributeType),  // 推导有效值落库
            attr("remoteFolderID", .stringAttributeType, optional: true),
            attr("createdAt", .dateAttributeType),
            attr("updatedAt", .dateAttributeType)
        ])

        // CDFileItem：本地文件账本（设计文档 §5 FileItem）。
        let fileItem = entity("CDFileItem", "ManagedFileItem", [
            attr("id", .UUIDAttributeType),
            attr("folderID", .UUIDAttributeType),
            attr("name", .stringAttributeType, optional: true),
            attr("relativePath", .stringAttributeType, optional: true),
            attr("mimeType", .stringAttributeType, optional: true),
            attr("size", .integer64AttributeType),
            attr("modifiedAt", .dateAttributeType, optional: true),
            attr("contentHash", .stringAttributeType, optional: true), // 懒算（上传前）
            attr("localURL", .stringAttributeType, optional: true),    // 沙盒相对路径（占位行可为空）
            attr("isPresentLocally", .booleanAttributeType),
            attr("deletedAt", .dateAttributeType, optional: true)      // 回收站本地镜像
        ])

        // CDSyncState：本地基线与九态（设计文档 §5 SyncState + L88 九态）。
        let syncState = entity("CDSyncState", "ManagedSyncState", [
            attr("fileID", .UUIDAttributeType),
            attr("remoteObjectID", .stringAttributeType, optional: true),
            attr("currentVersionID", .stringAttributeType, optional: true), // 下次上传 base_version_id
            attr("lastSyncedHash", .stringAttributeType, optional: true),
            attr("syncStatus", .stringAttributeType, optional: true),  // 九态字面值
            attr("lastSyncedAt", .dateAttributeType, optional: true),
            attr("lastError", .stringAttributeType, optional: true)
        ])

        // CDSyncTask：队列（设计文档 §5 SyncTask）。
        let syncTask = entity("CDSyncTask", "ManagedSyncTask", [
            attr("id", .UUIDAttributeType),
            attr("fileID", .UUIDAttributeType),
            attr("operation", .stringAttributeType, optional: true),  // upload/download/delete/manifest
            attr("status", .stringAttributeType, optional: true),
            attr("attemptCount", .integer32AttributeType),
            attr("byteOffset", .integer64AttributeType), // 断点续传落点（上传侧）
            attr("uploadID", .stringAttributeType, optional: true),
            attr("idempotencyKey", .UUIDAttributeType),  // 持久化，重试复用
            attr("createdAt", .dateAttributeType),
            attr("updatedAt", .dateAttributeType, optional: true),
            attr("lastError", .stringAttributeType, optional: true)
        ])

        // CDDevice：本机设备记录（凭据引用不存明文）。
        let device = entity("CDDevice", "ManagedDevice", [
            attr("id", .UUIDAttributeType),
            attr("displayName", .stringAttributeType, optional: true),
            attr("platform", .stringAttributeType, optional: true),
            attr("credentialReference", .stringAttributeType, optional: true), // Keychain 项引用
            attr("lastSeenAt", .dateAttributeType, optional: true)
        ])

        // CDChangelogCursor：增量游标（约定固定单行）。
        let cursor = entity("CDChangelogCursor", "ManagedChangelogCursor", [
            attr("id", .UUIDAttributeType),
            attr("lastSeq", .integer64AttributeType),  // 已应用游标
            attr("latestSeq", .integer64AttributeType),// 服务端最新序号
            attr("updatedAt", .dateAttributeType)
        ])

        model.entities = [folder, fileItem, syncState, syncTask, device, cursor]
        return model
    }
}

// MARK: - NSManagedObject 子类（Task #18：补 @NSManaged 属性后引擎可类型安全读写；
// 属性名与上方 NSEntityDescription 属性名逐字一致，@objc 名与 managedObjectClassName 对齐）

@objc(ManagedFolder)
public final class ManagedFolder: NSManagedObject {
    @NSManaged public var id: UUID
    @NSManaged public var parentID: UUID?
    @NSManaged public var name: String?
    @NSManaged public var logicalPath: String?
    @NSManaged public var syncMode: String?
    @NSManaged public var syncEnabled: Bool
    @NSManaged public var remoteFolderID: String?
    @NSManaged public var createdAt: Date
    @NSManaged public var updatedAt: Date
}

@objc(ManagedFileItem)
public final class ManagedFileItem: NSManagedObject {
    @NSManaged public var id: UUID
    @NSManaged public var folderID: UUID
    @NSManaged public var name: String?
    @NSManaged public var relativePath: String?
    @NSManaged public var mimeType: String?
    @NSManaged public var size: Int64   // 标量可选（Int64?）无法桥接 ObjC，保持非可选；占位行落 0
    @NSManaged public var modifiedAt: Date?
    @NSManaged public var contentHash: String?
    @NSManaged public var localURL: String?
    @NSManaged public var isPresentLocally: Bool
    @NSManaged public var deletedAt: Date?
}

@objc(ManagedSyncState)
public final class ManagedSyncState: NSManagedObject {
    @NSManaged public var fileID: UUID
    @NSManaged public var remoteObjectID: String?
    @NSManaged public var currentVersionID: String?
    @NSManaged public var lastSyncedHash: String?
    @NSManaged public var syncStatus: String?
    @NSManaged public var lastSyncedAt: Date?
    @NSManaged public var lastError: String?
}

@objc(ManagedSyncTask)
public final class ManagedSyncTask: NSManagedObject {
    @NSManaged public var id: UUID
    @NSManaged public var fileID: UUID
    @NSManaged public var operation: String?
    @NSManaged public var status: String?
    @NSManaged public var attemptCount: Int32
    @NSManaged public var byteOffset: Int64
    @NSManaged public var uploadID: String?
    @NSManaged public var idempotencyKey: UUID
    @NSManaged public var createdAt: Date
    @NSManaged public var updatedAt: Date?
    @NSManaged public var lastError: String?
}

@objc(ManagedDevice)
public final class ManagedDevice: NSManagedObject {
    @NSManaged public var id: UUID
    @NSManaged public var displayName: String?
    @NSManaged public var platform: String?
    @NSManaged public var credentialReference: String?
    @NSManaged public var lastSeenAt: Date?
}

@objc(ManagedChangelogCursor)
public final class ManagedChangelogCursor: NSManagedObject {
    @NSManaged public var id: UUID
    @NSManaged public var lastSeq: Int64
    @NSManaged public var latestSeq: Int64
    @NSManaged public var updatedAt: Date
}
