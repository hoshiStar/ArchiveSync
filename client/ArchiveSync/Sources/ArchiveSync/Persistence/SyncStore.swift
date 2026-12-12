// SyncStore.swift — 同步引擎的 Core Data 存取层（Task #18）。
// 职责：changelog 游标、文件夹、文件项、同步状态、任务表的读写封装。
// 全部 async 方法由 SyncEngine 经 PersistenceController.newBackgroundContext()
// 的后台 context 上调用；写操作在 ctx.perform 内执行（async 变体），
// 同一 context 的并发写入由 perform 串行化保证安全。
//
// 幂等纪律（tech-spec §3.1）：changelog 应用全部按 upsert 语义写，
// 同一条变更重复应用不产生副作用（游标重放安全）。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #18）。

import Foundation
import CoreData

enum SyncStoreError: Error {
    case entityMissing
    case invalidRecord
}

enum SyncTaskStatus: String {
    case pending
    case running
    case done
    case failed
}

/// 一次待上传的本地文件快照（engine 从 store 扫出，逐个喂给 TransferCoordinator）。
struct PendingUpload {
    let fileID: UUID
    /// 已有远端对象则非空（带基线更新）；nil = 新对象（不带 base_version_id）。
    let remoteObjectID: String?
    let remoteFolderID: String
    let logicalPath: String
    let name: String
    let size: Int64
    /// 相对 Documents/ArchiveSync 根的 POSIX 路径（SyncStore.resolveLocalURL 解析）。
    let localURL: String
    let contentHash: String?
    /// 本地基线 current_version_id（CAS）；新对象为 nil。
    let baseVersionId: String?
    /// 持久化幂等键（重试复用同一键）。
    let idempotencyKey: String
}

/// 一次待下载的远端文件（SyncState.remoteObjectID → 落到 localURL）。
struct PendingDownload {
    let fileID: UUID
    let remoteObjectID: String
    let localURL: String
}

/// 冲突副本登记结果（engine 据此把副本作为独立新对象上传）。
struct CopyRegistration {
    let fileID: UUID
    let localURL: String
    let logicalPath: String
    let idempotencyKey: String
}

/// 文件位置快照（重命名/移动前读取；引擎据此做盘上操作与远端对齐）。
struct FileLocationSnapshot {
    let name: String
    let relativePath: String
    let folderID: UUID
    let remoteObjectID: String?
    let isPresentLocally: Bool
}

/// 文件夹位置快照（重命名/移动/远端推送用）。
struct FolderLocationSnapshot {
    let id: UUID
    let name: String
    let logicalPath: String
    let parentLocalID: UUID?
    let syncEnabled: Bool
    let remoteFolderID: String?
    let remoteParentID: String?
}

enum SyncStore {

    // MARK: - 通用（后台执行包装）

    /// 在后台 context 上串行执行写块（ctx.perform 的 async 适配）。
    /// body 接收同一 context（调用点统一写 `perform(ctx) { ctx in ... }`）。
    static func perform<T>(_ ctx: NSManagedObjectContext, _ body: @escaping (NSManagedObjectContext) throws -> T) async throws -> T {
        let box = ResultBox<T>()
        await withCheckedContinuation { (cont: CheckedContinuation<Void, Never>) in
            ctx.perform {
                box.result = Result { try body(ctx) }
                cont.resume()
            }
        }
        guard let result = box.result else {
            // perform 块必然先写结果再 resume；走到这里即编码错误。
            fatalError("SyncStore.perform: body 未产生结果")
        }
        switch result {
        case .success(let v): return v
        case .failure(let e): throw e
        }
    }

    private final class ResultBox<T> {
        var result: Result<T, Error>?
    }

    /// 相对路径 → 沙盒绝对 URL（Documents/ArchiveSync/<相对 POSIX 路径>）。
    static func resolveLocalURL(_ relative: String) -> URL {
        LocalStorageManager.rootDirectory.appendingPathComponent(relative)
    }

    /// 归档根目录本身（根级文件/目录的落点；与 relativePath("") 等价，语义更明确）。
    static var rootLocalURL: URL { LocalStorageManager.rootDirectory }

    // MARK: - 游标（CDChangelogCursor 单行）

    /// 取游标行（不存在则创建，lastSeq 从 0 起步 = 全量拉取）。
    @discardableResult
    static func cursor(in ctx: NSManagedObjectContext) throws -> ManagedChangelogCursor {
        let req = NSFetchRequest<ManagedChangelogCursor>(entityName: "CDChangelogCursor")
        req.fetchLimit = 1
        if let existing = try ctx.fetch(req).first { return existing }
        let c = ManagedChangelogCursor(context: ctx)
        c.id = UUID()
        c.lastSeq = 0
        c.latestSeq = 0
        c.updatedAt = Date()
        try ctx.save()
        return c
    }

    static func loadCursorState(in ctx: NSManagedObjectContext) throws -> (lastSeq: Int64, latestSeq: Int64) {
        let c = try cursor(in: ctx)
        return (c.lastSeq, c.latestSeq)
    }

    /// 游标推进：逐条变更成功应用后调用（失败不推进，下轮从同一 since 重放）。
    static func advanceCursor(in ctx: NSManagedObjectContext, to seq: Int64, latestSeq: Int64) throws {
        let c = try cursor(in: ctx)
        c.lastSeq = max(c.lastSeq, seq)
        c.latestSeq = latestSeq
        c.updatedAt = Date()
        try ctx.save()
    }

    // MARK: - 文件夹（CDFolder）

    static func allFolders(in ctx: NSManagedObjectContext) throws -> [ManagedFolder] {
        try ctx.fetch(NSFetchRequest<ManagedFolder>(entityName: "CDFolder"))
    }

    static func folder(id: UUID, in ctx: NSManagedObjectContext) throws -> ManagedFolder? {
        let req = NSFetchRequest<ManagedFolder>(entityName: "CDFolder")
        req.predicate = NSPredicate(format: "id == %@", id as CVarArg)
        req.fetchLimit = 1
        return try ctx.fetch(req).first
    }

    /// 目录是否允许下载（下载闸门的唯一判据）。
    /// 只有「目录行存在且有效值为 false」才拦——目录行缺失属于对账未完成，
    /// 按允许处理（fail-open）：否则占位行永远等不到目录，对象会被永久搁置。
    /// 目录行一旦对账到位，下一轮 pendingDownloads 的闸门会把它收敛回 localOnly。
    static func folderAllowsDownload(folderID: UUID?, in ctx: NSManagedObjectContext) throws -> Bool {
        guard let folderID = folderID, let f = try folder(id: folderID, in: ctx) else { return true }
        return f.syncEnabled
    }

    /// 为本地导入创建目录行，默认继承父目录的同步策略。
    static func ensureLocalFolder(named name: String, logicalPath: String, parent: ManagedFolder?, in ctx: NSManagedObjectContext) throws -> ManagedFolder {
        if let existing = try allFolders(in: ctx).first(where: { $0.logicalPath == logicalPath }) { return existing }
        let f = ManagedFolder(context: ctx)
        f.id = UUID()
        f.name = name
        f.logicalPath = logicalPath
        f.parentID = parent?.id
        f.syncMode = FolderSyncMode.inherit.rawValue
        f.syncEnabled = parent?.syncEnabled ?? false
        f.remoteFolderID = nil
        f.createdAt = Date()
        f.updatedAt = Date()
        try ctx.save()
        return f
    }

    static func folder(byRemoteID remoteID: String, in ctx: NSManagedObjectContext) throws -> ManagedFolder? {
        let req = NSFetchRequest<ManagedFolder>(entityName: "CDFolder")
        req.predicate = NSPredicate(format: "remoteFolderID == %@", remoteID)
        req.fetchLimit = 1
        return try ctx.fetch(req).first
    }

    /// 服务端 FolderView → 本地行（upsert）。父级链接按 remoteFolderID 匹配本地行。
    static func upsertFolder(from view: FolderView, in ctx: NSManagedObjectContext) throws -> ManagedFolder {
        let managed: ManagedFolder
        if let existing = try folder(byRemoteID: view.id, in: ctx) {
            managed = existing
        } else {
            managed = ManagedFolder(context: ctx)
            managed.id = UUID()
            managed.remoteFolderID = view.id
            managed.createdAt = Date()
            // syncEnabled 是必填字段：新建行必须先落一个初值，随后由
            // recomputeSyncEnabled 按父链三态整树重算覆盖；不赋值会让 save 抛
            // NSValidationMissingMandatoryProperty(1570)，整轮同步在目录对账阶段失败。
            managed.syncEnabled = false
        }
        managed.name = view.name
        managed.logicalPath = view.logicalPath
        managed.syncMode = view.syncMode
        managed.updatedAt = Date()
        managed.parentID = try view.parentId.flatMap { try folder(byRemoteID: $0, in: ctx)?.id }
        try ctx.save()
        return managed
    }

    /// 三态有效值整树重算落库（tech-spec §3.5；父链或目录树变化后调用）。
    static func recomputeSyncEnabled(in ctx: NSManagedObjectContext) throws {
        let folders = try allFolders(in: ctx)
        let byID = Dictionary(folders.map { ($0.id, $0) }, uniquingKeysWith: { a, _ in a })
        for f in folders {
            let snap = FolderSnapshot(id: f.id,
                                      parentID: f.parentID,
                                      syncMode: FolderSyncMode(rawValue: f.syncMode ?? "") ?? .inherit)
            f.syncEnabled = EffectiveSyncEnabled.resolve(snap) { parentID in
                guard let pid = parentID else { return nil }
                guard let parent = byID[pid] else { return nil }
                return FolderSnapshot(id: parent.id,
                                      parentID: parent.parentID,
                                      syncMode: FolderSyncMode(rawValue: parent.syncMode ?? "") ?? .inherit)
            }
        }
        try ctx.save()
    }

    /// 目录全量对账：upsert 服务端现存目录；远端已删（deleted=true 或列表缺失）的
    /// 本地行移除——其下已同步文件由各自 object 级 delete/purge 变更驱动处置；
    /// 本地-only 文件保留（本地优先，不因远端目录消失而删本地内容）。
    static func reconcileFolders(server: [FolderView], in ctx: NSManagedObjectContext) throws {
        let before = try snapshotSyncEnabled(in: ctx)
        for view in server {
            if view.deleted {
                if let f = try folder(byRemoteID: view.id, in: ctx) { try removeFolderRow(f, in: ctx) }
            } else {
                _ = try upsertFolder(from: view, in: ctx)
            }
        }
        let presentIDs = Set(server.filter { !$0.deleted }.map { $0.id })
        for f in try allFolders(in: ctx) {
            if let rid = f.remoteFolderID, !presentIDs.contains(rid) {
                try removeFolderRow(f, in: ctx)
            }
        }
        try recomputeSyncEnabled(in: ctx)
        try applyFolderSyncScope(in: ctx, previousEnabled: before)
    }

    /// 目录有效值快照（重算前的 before 值；配合 applyFolderSyncScope 判定「真的变了」）。
    static func snapshotSyncEnabled(in ctx: NSManagedObjectContext) throws -> [UUID: Bool] {
        var out: [UUID: Bool] = [:]
        for f in try allFolders(in: ctx) { out[f.id] = f.syncEnabled }
        return out
    }

    /// 目录有效值变化后的对象级重定向（与 applyObjectChange 的下载闸门配套）：
    ///   · 目录从「仅本地」改回「同步」→ 其下没有本地内容的行补拉（回 queuedDownload）；
    ///   · 目录改成「仅本地」→ 其下仍排在下载队列的行压回 localOnly，不再下载。
    /// 已在本机的内容不动（设计文档 §14.4：改仅本地保留本地副本、停止后续同步）。
    ///
    /// 只在「有效值真的翻转」的目录上动手：localOnly 态同时承载「目录仅本地」与
    /// 「用户取消上传」两种含义，按状态无条件重定向会让取消掉的意图每轮复活。
    static func applyFolderSyncScope(in ctx: NSManagedObjectContext,
                                     previousEnabled: [UUID: Bool]) throws {
        let folders = try allFolders(in: ctx)
        let enabledByID = Dictionary(folders.map { ($0.id, $0.syncEnabled) }, uniquingKeysWith: { a, _ in a })
        // 早退：没有任何目录的有效值翻转时不必扫全表文件行（每轮同步都会走到这里）。
        // 新增目录（before 里没有）也算「变了」，只是下面逐行的 guard 会因为
        // previousEnabled 缺项而跳过它——多扫一次的代价远小于漏判的代价。
        var flipped = false
        for (id, enabled) in enabledByID where previousEnabled[id] != enabled { flipped = true; break }
        guard flipped else { return }
        // 逐行 fileItem 会是 N+1 查询；一次性把文件行预取进字典。
        let items = try ctx.fetch(NSFetchRequest<ManagedFileItem>(entityName: "CDFileItem"))
        let itemByID = Dictionary(items.map { ($0.id, $0) }, uniquingKeysWith: { a, _ in a })
        let req = NSFetchRequest<ManagedSyncState>(entityName: "CDSyncState")
        req.predicate = NSPredicate(format: "remoteObjectID != nil")
        var changed = false
        for s in try ctx.fetch(req) {
            guard let f = itemByID[s.fileID], f.deletedAt == nil else { continue }
            // 目录行缺失（占位 folderID / 目录刚被移除）没有「目录级决策」可翻转，跳过。
            guard let enabled = enabledByID[f.folderID],
                  let wasEnabled = previousEnabled[f.folderID],
                  wasEnabled != enabled else { continue }
            if enabled {
                // 恢复同步：本地没有内容才补拉；已有内容的行保持原态等上传流水线哈希比对。
                if !f.isPresentLocally, s.syncStatus == SyncStatus.localOnly.rawValue {
                    s.syncStatus = SyncStatus.queuedDownload.rawValue
                    changed = true
                }
            } else if s.syncStatus == SyncStatus.queuedDownload.rawValue {
                // 只压「还没开始传」的排队行；downloading 已在传输中，强行改态会让
                // commitDownloadSuccess 之后的落库与盘上事实不一致，留给本轮传完。
                s.syncStatus = SyncStatus.localOnly.rawValue
                changed = true
            }
        }
        if changed { try ctx.save() }
    }

    /// 移除目录行：已同步文件标记 pendingDelete（等 object 级墓碑/清理变更），
    /// 本地-only 文件保留但目录行删除后由 UI 层按 orphan 兜底显示（本卡不做 UI）。
    static func removeFolderRow(_ folder: ManagedFolder, in ctx: NSManagedObjectContext) throws {
        let fid = folder.id
        let req = NSFetchRequest<ManagedFileItem>(entityName: "CDFileItem")
        req.predicate = NSPredicate(format: "folderID == %@ AND deletedAt == nil", fid as CVarArg)
        let items = try ctx.fetch(req)
        for item in items {
            if let state = try syncState(forFileID: item.id, in: ctx), state.remoteObjectID != nil {
                state.syncStatus = SyncStatus.pendingDelete.rawValue
                item.deletedAt = Date()
            }
        }
        ctx.delete(folder)
        try ctx.save()
    }

    // MARK: - 文件项与同步状态

    static func fileItem(id: UUID, in ctx: NSManagedObjectContext) throws -> ManagedFileItem? {
        let req = NSFetchRequest<ManagedFileItem>(entityName: "CDFileItem")
        req.predicate = NSPredicate(format: "id == %@", id as CVarArg)
        req.fetchLimit = 1
        return try ctx.fetch(req).first
    }

    static func syncState(forFileID fileID: UUID, in ctx: NSManagedObjectContext) throws -> ManagedSyncState? {
        let req = NSFetchRequest<ManagedSyncState>(entityName: "CDSyncState")
        req.predicate = NSPredicate(format: "fileID == %@", fileID as CVarArg)
        req.fetchLimit = 1
        return try ctx.fetch(req).first
    }

    /// 取或建 SyncState（新文件首次进入同步范围时调用）。
    @discardableResult
    static func ensureSyncState(forFileID fileID: UUID, in ctx: NSManagedObjectContext) throws -> ManagedSyncState {
        if let s = try syncState(forFileID: fileID, in: ctx) { return s }
        let s = ManagedSyncState(context: ctx)
        s.fileID = fileID
        s.syncStatus = SyncStatus.localOnly.rawValue
        try ctx.save()
        return s
    }

    /// 按 remoteObjectID 找本地状态（changelog 应用入口）。
    static func syncState(byRemoteObjectID objectID: String, in ctx: NSManagedObjectContext) throws -> ManagedSyncState? {
        let req = NSFetchRequest<ManagedSyncState>(entityName: "CDSyncState")
        req.predicate = NSPredicate(format: "remoteObjectID == %@", objectID)
        req.fetchLimit = 1
        return try ctx.fetch(req).first
    }

    // MARK: - changelog 应用（六种 operation × 三种 entity）

    /// 应用 object 级变更（create/update/delete/restore/purge；prune 由 applyPrune）。
    /// object：create/update 时由 engine 预取的对象快照（materialize 填真实字段与基线），
    /// 其余 operation 传 nil。返回 purge 时应删除的本地文件相对路径（nil = 无盘上动作）。
    /// 缺本地 FileItem 时自动 materialize（字段齐全可下载，无需二次对账）。
    static func applyObjectChange(view: ChangeView,
                                  object: ObjectView?,
                                  folderID: UUID?,
                                  in ctx: NSManagedObjectContext) throws -> String? {
        guard let op = ChangelogOperation(rawValue: view.operation) else {
            return nil // 未知 operation 向前兼容：应用游标但不动本地
        }
        let state = try syncState(byRemoteObjectID: view.entityId, in: ctx)

        switch op {
        case .create, .update:
            // 仅本地目录（syncEnabled == false）下的对象不下载：落 localOnly 态，等目录
            // 改回同步时再由 applyFolderSyncScope 补拉。这是新设备首轮全量拉取的唯一闸门——
            // 客户端此前只在上传侧看 syncEnabled，下载侧完全没有判断，导致新配对的设备
            // 会把服务端所有历史对象（含「仅本地」目录）整批拉下来。
            let syncEnabled = try folderAllowsDownload(folderID: folderID, in: ctx)
            let s = try state ?? ensureMaterializedState(object: object,
                                                         folderID: folderID,
                                                         syncEnabled: syncEnabled,
                                                         in: ctx)
            s.remoteObjectID = view.entityId
            // 服务端有新版本：本地非本地编辑态则排队下载；本地有未提交修改则保持
            // queuedUpload/uploading（后续上传流水线以 CAS 提交，409 走冲突流程）。
            if !syncEnabled {
                // 仅本地目录：只记远端 id，不进下载队列。只压「还没开始传」的排队态——
                // inSync 行不动（本地内容与它记录的基线仍一致，压成 localOnly 会让
                // 「有内容 + 仅本地」的行在目录改回同步后既不上传也不下载，永久搁置）；
                // conflict 等需用户处置的态也不覆盖。
                if s.syncStatus == SyncStatus.queuedDownload.rawValue {
                    s.syncStatus = SyncStatus.localOnly.rawValue
                }
            } else if s.syncStatus != SyncStatus.queuedUpload.rawValue,
               s.syncStatus != SyncStatus.uploading.rawValue,
               s.syncStatus != SyncStatus.conflict.rawValue {
                s.syncStatus = SyncStatus.queuedDownload.rawValue
            }
            try ctx.save()
            return nil

        case .delete:
            if let s = state {
                s.syncStatus = SyncStatus.pendingDelete.rawValue
                if let f = try fileItem(id: s.fileID, in: ctx) { f.deletedAt = Date() }
                try ctx.save()
            }
            return nil // 本地没有该对象记录：无动作（新设备全量拉取时由列表对账兜底）

        case .restore:
            if let s = state {
                let f = try fileItem(id: s.fileID, in: ctx)
                // 有基线 = 本地内容与它记录的版本仍一致 → inSync（无论目录是否仅本地，
                // 这个态都是诚实的，且目录改回同步后不需要任何补拉）。
                // 无基线才需要排队；此时仅本地目录不能排队（否则徽标显示「等待下载」
                // 却永远不会下），落 localOnly，等目录改回同步由 applyFolderSyncScope 补拉。
                if s.lastSyncedHash != nil {
                    s.syncStatus = SyncStatus.inSync.rawValue
                } else if try folderAllowsDownload(folderID: f?.folderID, in: ctx) {
                    s.syncStatus = SyncStatus.queuedDownload.rawValue
                } else {
                    s.syncStatus = SyncStatus.localOnly.rawValue
                }
                f?.deletedAt = nil
                try ctx.save()
            }
            return nil

        case .purge:
            var diskPath: String?
            if let s = state {
                if let f = try fileItem(id: s.fileID, in: ctx) {
                    diskPath = f.localURL
                    ctx.delete(f)
                }
                ctx.delete(s)
                try ctx.save()
            }
            return diskPath

        case .prune:
            // 本地无版本历史实体（tech-spec §4.2 无版本表；版本列表是 ui-spec G-1 缺口），
            // current_version_id 由服务端保证永不被裁，本地基线不受影响 → 无动作。
            return nil
        }
    }

    /// object create/update 但本地无对应行：materialize（字段从对象快照补齐：
    /// 目录链接、文件名、relativePath、大小；内容等下载流水线写入）。
    private static func ensureMaterializedState(object: ObjectView?,
                                                folderID: UUID?,
                                                syncEnabled: Bool,
                                                in ctx: NSManagedObjectContext) throws -> ManagedSyncState {
        let s = ManagedSyncState(context: ctx)
        s.fileID = UUID()
        s.remoteObjectID = object?.id
        // 仅本地目录：落 localOnly，不进下载队列（否则新设备首轮会把
        // 服务端所有历史对象整批拉下来，含已标为「仅本地」的目录）。
        s.syncStatus = syncEnabled
            ? SyncStatus.queuedDownload.rawValue
            : SyncStatus.localOnly.rawValue
        let f = ManagedFileItem(context: ctx)
        f.id = s.fileID
        f.folderID = folderID ?? UUID() // 目录未对账时占位；对账步骤补齐
        if let object = object {
            f.name = object.name
            f.relativePath = object.logicalPath
            f.size = object.size
            f.contentHash = object.contentHash
        }
        f.localURL = object.map { relativePath(forLogicalPath: $0.logicalPath) } ?? ""
        f.modifiedAt = Date()
        f.isPresentLocally = false
        try ctx.save()
        return s
    }

    /// 远端 logical_path（"/docs/报告.pdf"）→ 本地相对路径（"docs/报告.pdf"）。
    static func relativePath(forLogicalPath logicalPath: String) -> String {
        var p = logicalPath
        while p.hasPrefix("/") { p.removeFirst() }
        return p
    }

    // MARK: - 失败重试（每轮同步开始时调用；"网络恢复后待办任务可继续"）

    /// error 态重新入队：本地文件存在且在同步范围 → 回 queuedUpload（重传）；
    /// 否则有远端对象 → 回 queuedDownload（补拉）。同轮失败不再无限循环
    /// （失败会重新落 error，下轮再试；无退避属初版取舍）。
    static func retryFailed(in ctx: NSManagedObjectContext) throws {
        let req = NSFetchRequest<ManagedSyncState>(entityName: "CDSyncState")
        req.predicate = NSPredicate(format: "syncStatus == %@", SyncStatus.error.rawValue)
        for s in try ctx.fetch(req) {
            guard let f = try fileItem(id: s.fileID, in: ctx) else { continue }
            let presentLocally = (f.isPresentLocally && f.deletedAt == nil)
            // 仅本地目录下的行两个方向都不重试（目录改回同步时由 applyFolderSyncScope 补拉；
            // 本地内容按 §14.4 保留）。否则会落一个永远不动、徽标却显示「等待上传」的态。
            let enabled = try folderAllowsDownload(folderID: f.folderID, in: ctx)
            if !enabled {
                s.syncStatus = SyncStatus.localOnly.rawValue
                s.lastError = nil
                continue
            }
            if presentLocally {
                s.syncStatus = SyncStatus.queuedUpload.rawValue
            } else if s.remoteObjectID != nil {
                s.syncStatus = SyncStatus.queuedDownload.rawValue
            } else {
                continue // 既无本地内容也无远端对象：保持 error 待用户处置
            }
            s.lastError = nil
        }
        try ctx.save()
    }

    // MARK: - 待上传扫描

    /// 扫描应上传的本地文件（syncEnabled 且挂有 remoteFolderID 的目录下）。
    /// 哈希懒重算由 engine 做（store 不算哈希，保持存储层薄）。
    static func pendingUploadCandidates(in ctx: NSManagedObjectContext) throws -> [PendingUpload] {
        let folders = try allFolders(in: ctx).filter { $0.syncEnabled && $0.remoteFolderID != nil }
        var out: [PendingUpload] = []
        for folder in folders {
            let fid = folder.id
            guard let rid = folder.remoteFolderID else { continue }
            let req = NSFetchRequest<ManagedFileItem>(entityName: "CDFileItem")
            req.predicate = NSPredicate(format: "folderID == %@ AND deletedAt == nil AND isPresentLocally == YES",
                                        fid as CVarArg)
            let items = try ctx.fetch(req)
            for item in items {
                guard let state = try syncState(forFileID: item.id, in: ctx) else {
                    // 无状态 = 从未同步过的新文件：现建状态与任务键。
                    let s = try ensureSyncState(forFileID: item.id, in: ctx)
                    s.syncStatus = SyncStatus.queuedUpload.rawValue
                    let key = try ensureTaskKey(fileID: item.id, in: ctx)
                    try ctx.save()
                    out.append(PendingUpload(fileID: item.id,
                                             remoteObjectID: nil,
                                             remoteFolderID: rid,
                                             logicalPath: logicalPath(for: item, folder: folder),
                                             name: item.name ?? "",
                                             size: item.size,
                                             localURL: item.localURL ?? "",
                                             contentHash: item.contentHash,
                                             baseVersionId: nil,
                                             idempotencyKey: key))
                    continue
                }
                // 只挑明确排队态；uploading/inSync/conflict/pendingDelete/error 不进本轮。
                guard state.syncStatus == SyncStatus.queuedUpload.rawValue else { continue }
                let key = try ensureTaskKey(fileID: item.id, in: ctx)
                out.append(PendingUpload(fileID: item.id,
                                         remoteObjectID: state.remoteObjectID,
                                         remoteFolderID: rid,
                                         logicalPath: logicalPath(for: item, folder: folder),
                                         name: item.name ?? "",
                                         size: item.size,
                                         localURL: item.localURL ?? "",
                                         contentHash: item.contentHash,
                                         baseVersionId: state.currentVersionID,
                                         idempotencyKey: key))
            }
        }
        return out
    }

    /// logical_path 规则（tech-spec §2.2）：服务端目录 logicalPath + "/" + 文件名。
    static func logicalPath(for item: ManagedFileItem, folder: ManagedFolder) -> String {
        let base = folder.logicalPath ?? ""
        let name = item.name ?? ""
        if base.isEmpty { return "/" + name }
        if base.hasSuffix("/") { return base + name }
        return base + "/" + name
    }

    /// 取或建持久化幂等键（CDSyncTask.idempotencyKey，UUID；重试复用同一键）。
    @discardableResult
    static func ensureTaskKey(fileID: UUID, in ctx: NSManagedObjectContext) throws -> String {
        if let task = try activeTask(forFileID: fileID, in: ctx) {
            return task.idempotencyKey.uuidString
        }
        let t = ManagedSyncTask(context: ctx)
        t.id = UUID()
        t.fileID = fileID
        t.operation = "upload"
        t.status = SyncTaskStatus.pending.rawValue
        t.attemptCount = 0
        t.byteOffset = 0
        t.idempotencyKey = UUID()
        t.createdAt = Date()
        t.updatedAt = Date()
        try ctx.save()
        return t.idempotencyKey.uuidString
    }

    /// 取该文件的活跃任务（非 done 的最近一条）。
    static func activeTask(forFileID fileID: UUID, in ctx: NSManagedObjectContext) throws -> ManagedSyncTask? {
        let req = NSFetchRequest<ManagedSyncTask>(entityName: "CDSyncTask")
        req.predicate = NSPredicate(format: "fileID == %@ AND status != %@", fileID as CVarArg, SyncTaskStatus.done.rawValue)
        req.sortDescriptors = [NSSortDescriptor(key: "createdAt", ascending: false)]
        req.fetchLimit = 1
        return try ctx.fetch(req).first
    }

    // MARK: - 任务状态推进（上传流水线逐块回调落库）

    static func markTaskRunning(fileID: UUID, in ctx: NSManagedObjectContext) throws {
        if let t = try activeTask(forFileID: fileID, in: ctx) {
            t.status = SyncTaskStatus.running.rawValue
            t.updatedAt = Date()
            try ctx.save()
        }
    }

    static func updateTaskProgress(fileID: UUID, byteOffset: Int64, in ctx: NSManagedObjectContext) throws {
        if let t = try activeTask(forFileID: fileID, in: ctx) {
            t.byteOffset = byteOffset
            t.updatedAt = Date()
            try ctx.save()
        }
    }

    static func markTaskFailed(fileID: UUID, message: String, in ctx: NSManagedObjectContext) throws {
        if let t = try activeTask(forFileID: fileID, in: ctx) {
            t.status = SyncTaskStatus.failed.rawValue
            t.lastError = message
            t.updatedAt = Date()
            try ctx.save()
        }
        if let s = try syncState(forFileID: fileID, in: ctx) {
            s.syncStatus = SyncStatus.error.rawValue
            s.lastError = message
            s.lastSyncedAt = Date()
            try ctx.save()
        }
    }

    /// 哈希不匹配重传：换新幂等键（参数变，旧键必 idempotency_conflict）。
    @discardableResult
    static func swapTaskIdempotencyKey(fileID: UUID, in ctx: NSManagedObjectContext) throws -> String {
        if let t = try activeTask(forFileID: fileID, in: ctx) {
            t.idempotencyKey = UUID()
            t.status = SyncTaskStatus.pending.rawValue
            t.byteOffset = 0
            t.updatedAt = Date()
            try ctx.save()
            return t.idempotencyKey.uuidString
        }
        return try ensureTaskKey(fileID: fileID, in: ctx)
    }

    /// 上传成功：提交基线（tech-spec §3.1 第⑤步）。
    static func commitUploadSuccess(fileID: UUID,
                                    objectID: String,
                                    currentVersionId: String?,
                                    contentHash: String,
                                    in ctx: NSManagedObjectContext) throws {
        let s = try ensureSyncState(forFileID: fileID, in: ctx)
        s.remoteObjectID = objectID
        if let v = currentVersionId { s.currentVersionID = v }
        s.lastSyncedHash = ContentHasher.normalized(contentHash)
        s.syncStatus = SyncStatus.inSync.rawValue
        s.lastSyncedAt = Date()
        s.lastError = nil
        if let t = try activeTask(forFileID: fileID, in: ctx) {
            t.status = SyncTaskStatus.done.rawValue
            t.updatedAt = Date()
        }
        try ctx.save()
    }

    // MARK: - 冲突副本登记（409 base_version_conflict 处置；tech-spec §3.2）

    /// 原文件：基线更新为服务端最新，状态转 queuedDownload（服务端胜者版本下载回原名）。
    static func markConflictOriginal(fileID: UUID, serverObject: ObjectView, in ctx: NSManagedObjectContext) throws {
        let s = try ensureSyncState(forFileID: fileID, in: ctx)
        s.remoteObjectID = serverObject.id
        s.currentVersionID = serverObject.currentVersionId
        // 与 applyObjectChange 同一道下载闸门：目录在冲突处置期间被改成「仅本地」时，
        // 胜者版本不下载，落 localOnly（本地副本按 §14.4 保留）。
        let folderID = try fileItem(id: fileID, in: ctx)?.folderID
        let enabled = try folderAllowsDownload(folderID: folderID, in: ctx)
        s.syncStatus = enabled
            ? SyncStatus.queuedDownload.rawValue
            : SyncStatus.localOnly.rawValue
        s.lastError = nil
        try ctx.save()
    }

    /// 登记冲突副本为新本地文件（新 fileID、无 remoteObjectID、无基线、新幂等键）。
    /// localURL/logicalPath 由调用方算好传入（副本名已按 ConflictCopyNaming 生成）。
    static func registerConflictCopy(name: String,
                                     relativePath: String,
                                     folderID: UUID,
                                     size: Int64,
                                     contentHash: String,
                                     in ctx: NSManagedObjectContext) throws -> CopyRegistration {
        let f = ManagedFileItem(context: ctx)
        f.id = UUID()
        f.folderID = folderID
        f.name = name
        f.relativePath = relativePath
        f.size = size
        f.contentHash = contentHash
        f.localURL = relativePath
        f.modifiedAt = Date()
        f.isPresentLocally = true

        let s = ManagedSyncState(context: ctx)
        s.fileID = f.id
        s.syncStatus = SyncStatus.queuedUpload.rawValue

        let t = ManagedSyncTask(context: ctx)
        t.id = UUID()
        t.fileID = f.id
        t.operation = "upload"
        t.status = SyncTaskStatus.pending.rawValue
        t.attemptCount = 0
        t.byteOffset = 0
        t.idempotencyKey = UUID()
        t.createdAt = Date()
        t.updatedAt = Date()

        try ctx.save()
        return CopyRegistration(fileID: f.id,
                                localURL: relativePath,
                                logicalPath: "",
                                idempotencyKey: t.idempotencyKey.uuidString)
    }

    // MARK: - 待下载扫描与提交

    static func pendingDownloads(in ctx: NSManagedObjectContext) throws -> [PendingDownload] {
        let req = NSFetchRequest<ManagedSyncState>(entityName: "CDSyncState")
        req.predicate = NSPredicate(format: "syncStatus == %@ AND remoteObjectID != nil",
                                    SyncStatus.queuedDownload.rawValue)
        // 预取文件行与目录有效值：逐行 fileItem/folder 会变成 2N 次查询。
        let items = try ctx.fetch(NSFetchRequest<ManagedFileItem>(entityName: "CDFileItem"))
        let itemByID = Dictionary(items.map { ($0.id, $0) }, uniquingKeysWith: { a, _ in a })
        let folders = try allFolders(in: ctx)
        let enabledByID = Dictionary(folders.map { ($0.id, $0.syncEnabled) }, uniquingKeysWith: { a, _ in a })
        var out: [PendingDownload] = []
        for s in try ctx.fetch(req) {
            guard let oid = s.remoteObjectID else { continue }
            guard let f = itemByID[s.fileID], let u = f.localURL, !u.isEmpty else {
                continue // 无落盘目标（materialize 占位未对账），下轮对账补齐后再下载
            }
            // 二道闸：目录已被改成「仅本地」时把状态压回 localOnly，不再下载。
            // 第一道闸在 applyObjectChange，这里兜住「排队后目录才被改」的窗口。
            // 目录行缺失按允许（fail-open，同 folderAllowsDownload）。
            if enabledByID[f.folderID] == false {
                s.syncStatus = SyncStatus.localOnly.rawValue
                continue
            }
            out.append(PendingDownload(fileID: s.fileID, remoteObjectID: oid, localURL: u))
        }
        try ctx.save()
        return out
    }

    /// 下载成功：本地副本落定、基线对齐服务端（tech-spec §3.4）。
    static func commitDownloadSuccess(fileID: UUID,
                                      serverHash: String,
                                      size: Int64,
                                      in ctx: NSManagedObjectContext) throws {
        let s = try ensureSyncState(forFileID: fileID, in: ctx)
        s.lastSyncedHash = ContentHasher.normalized(serverHash)
        s.syncStatus = SyncStatus.inSync.rawValue
        s.lastSyncedAt = Date()
        s.lastError = nil
        if let f = try fileItem(id: s.fileID, in: ctx) {
            f.isPresentLocally = true
            f.deletedAt = nil
            if f.size == 0 { f.size = size } // 占位行（size 0）用服务端实际大小补齐
        }
        if let t = try activeTask(forFileID: fileID, in: ctx) {
            t.status = SyncTaskStatus.done.rawValue
            t.updatedAt = Date()
        }
        try ctx.save()
    }

    /// 回滚成功：云端指针指回历史版本，本地已下载旧版覆盖落定。
    /// 与上传/下载基线一致：currentVersionID、lastSyncedHash、size 全部对齐回滚后的对象，
    /// 避免下一轮同步把本地旧内容当成新更新重传、把刚回滚掉的版本顶回去。
    static func commitRollbackSuccess(fileID: UUID,
                                      objectID: String,
                                      currentVersionId: String?,
                                      contentHash: String,
                                      size: Int64,
                                      in ctx: NSManagedObjectContext) throws {
        let s = try ensureSyncState(forFileID: fileID, in: ctx)
        s.remoteObjectID = objectID
        if let v = currentVersionId { s.currentVersionID = v }
        s.lastSyncedHash = ContentHasher.normalized(contentHash)
        s.syncStatus = SyncStatus.inSync.rawValue
        s.lastSyncedAt = Date()
        s.lastError = nil
        if let f = try fileItem(id: s.fileID, in: ctx) {
            f.isPresentLocally = true
            f.deletedAt = nil
            f.size = size // 落盘内容已换成旧版，大小以服务端实际为准
        }
        if let t = try activeTask(forFileID: fileID, in: ctx) {
            t.status = SyncTaskStatus.done.rawValue
            t.updatedAt = Date()
        }
        try ctx.save()
    }

    static func markDownloadFailed(fileID: UUID, message: String, in ctx: NSManagedObjectContext) throws {
        try markTaskFailed(fileID: fileID, message: message, in: ctx)
    }

    // MARK: - 暂停/取消落库处置（Task #19；ui-spec §6.2）

    /// 取消上传：意图作废——任务置 done（不再重试）、状态回 localOnly（基线/远端 id 保留：
    /// 若对象已存在，对账会让它回 queuedDownload 重新拉取；.part 由服务端 24h 回收——契约 §6）。
    static func markUploadCancelled(fileID: UUID, in ctx: NSManagedObjectContext) throws {
        let s = try ensureSyncState(forFileID: fileID, in: ctx)
        s.syncStatus = SyncStatus.localOnly.rawValue
        s.lastError = nil
        if let t = try activeTask(forFileID: fileID, in: ctx) {
            t.status = SyncTaskStatus.done.rawValue
            t.updatedAt = Date()
        }
        try ctx.save()
    }

    /// 暂停后恢复 / 冲突处置后的状态归位：只改状态行（不动任务、不动基线）。
    static func setFileItemStatus(fileID: UUID,
                                  status: String,
                                  in ctx: NSManagedObjectContext) throws {
        let s = try ensureSyncState(forFileID: fileID, in: ctx)
        s.syncStatus = status
        s.lastError = nil
        try ctx.save()
    }

    // MARK: - 设备名（冲突副本命名用）

    static func deviceDisplayName(in ctx: NSManagedObjectContext) -> String? {
        let req = NSFetchRequest<ManagedDevice>(entityName: "CDDevice")
        req.fetchLimit = 1
        return (try? ctx.fetch(req))?.first?.displayName
    }

    // MARK: - UI 只读查询与用户动作落库（Task #19）
    //
    // 本节配合 SyncEngine 的 UI 快照面：查询返回 Managed 对象（engine 侧转值快照），
    // 用户动作只改本地库（远端请求由 engine 发，保持「引擎是唯一网络组件」边界）。

    /// 目录下文件行（B1）。folderID 为 nil 时跨全目录（C3 冲突扫描用）。
    static func fileItems(folderID: UUID?,
                          includeDeleted: Bool,
                          in ctx: NSManagedObjectContext) throws -> [ManagedFileItem] {
        let req = NSFetchRequest<ManagedFileItem>(entityName: "CDFileItem")
        if let folderID = folderID {
            req.predicate = includeDeleted
                ? NSPredicate(format: "folderID == %@", folderID as CVarArg)
                : NSPredicate(format: "folderID == %@ AND deletedAt == nil", folderID as CVarArg)
        } else {
            req.predicate = includeDeleted ? nil : NSPredicate(format: "deletedAt == nil")
        }
        req.sortDescriptors = [NSSortDescriptor(key: "name", ascending: true)]
        return try ctx.fetch(req)
    }

    /// 根页文件（B1 根目录）：不归属任何目录行的文件行。
    /// 不能直接复用 fileItems(folderID: nil)——那条谓词只过滤 deletedAt，会把子目录
    /// 里的文件也带出来（根页显示全库文件）。这里显式排除已存在的目录 id。
    static func rootFileItems(in ctx: NSManagedObjectContext) throws -> [ManagedFileItem] {
        let folderIDs = Set(try allFolders(in: ctx).map { $0.id })
        let all = try ctx.fetch(NSFetchRequest<ManagedFileItem>(entityName: "CDFileItem"))
        return all
            .filter { $0.deletedAt == nil && !folderIDs.contains($0.folderID) }
            .sorted { ($0.name ?? "").localizedStandardCompare($1.name ?? "") == .orderedAscending }
    }

    /// 回收站（C4）：deletedAt != nil，按删除时间倒序。
    static func trashItems(in ctx: NSManagedObjectContext) throws -> [ManagedFileItem] {
        let req = NSFetchRequest<ManagedFileItem>(entityName: "CDFileItem")
        req.predicate = NSPredicate(format: "deletedAt != nil")
        req.sortDescriptors = [NSSortDescriptor(key: "deletedAt", ascending: false)]
        return try ctx.fetch(req)
    }

    /// C1 任务列表：最近 N 条任务（按更新时间倒序；UI 分组，store 不分组）。
    static func recentTasks(limit: Int, in ctx: NSManagedObjectContext) throws -> [ManagedSyncTask] {
        let req = NSFetchRequest<ManagedSyncTask>(entityName: "CDSyncTask")
        req.sortDescriptors = [NSSortDescriptor(key: "updatedAt", ascending: false)]
        req.fetchLimit = limit
        return try ctx.fetch(req)
    }

    /// 删除文件落库（B1 行操作第一半）：pendingDelete + deletedAt + 移除进行中任务。
    /// 盘上文件移动（trashItem）由 engine 在事务外执行（文件系统操作不进 Core Data 事务）。
    static func markLocalDeleted(fileID: UUID, in ctx: NSManagedObjectContext) throws {
        guard let f = try fileItem(id: fileID, in: ctx) else { return } // 无行则无需落库
        let s = try ensureSyncState(forFileID: fileID, in: ctx)
        f.deletedAt = Date()
        // 契约语义：删除 = 远端置墓碑（幂等）；本地九态进回收站视图。
        s.syncStatus = SyncStatus.pendingDelete.rawValue
        s.lastError = nil
        // 进行中的任务作废（否则下一轮会按旧意图继续传/下）。
        if let t = try activeTask(forFileID: fileID, in: ctx) {
            t.status = SyncTaskStatus.done.rawValue
            t.updatedAt = Date()
        }
        try ctx.save()
    }

    /// 恢复落库（C4 / toast 撤销）：deletedAt 清空 + 状态回排队（基线仍在则 inSync）。
    static func markRestoredLocally(fileID: UUID, in ctx: NSManagedObjectContext) throws {
        guard let f = try fileItem(id: fileID, in: ctx) else { return }
        let s = try ensureSyncState(forFileID: fileID, in: ctx)
        f.deletedAt = nil
        f.isPresentLocally = true
        // 恢复后本地内容与服务端一致（基线仍在 → inSync 是诚实的态，且目录改回同步时
        // 不需要任何补拉）。只有「从未同步成功过」的行才需要排队；此时若目录是仅本地，
        // 排队会被上传扫描跳过、徽标却一直显示「等待上传」，故直接落 localOnly。
        if s.lastSyncedHash != nil {
            s.syncStatus = SyncStatus.inSync.rawValue
        } else if try folderAllowsDownload(folderID: f.folderID, in: ctx) {
            // 从未同步成功过：恢复只是本地意图，仍要上传。
            s.syncStatus = SyncStatus.queuedUpload.rawValue
        } else {
            s.syncStatus = SyncStatus.localOnly.rawValue
        }
        s.lastError = nil
        try ctx.save()
    }

    /// 导入落库（B5 sheet）：拷入本地根 + 建 FileItem 行 + queuedUpload（若目录启用同步）。
    /// 文件拷贝在 store 内做（destined 路径由 relativePath 决定，必须同事务一致）。
    /// folder 为 nil = 根级导入（B1 根页兜底来源）：无 logicalPath 前缀、无目录归属
    /// （folderID 落占位 UUID，与 ensureMaterializedState 的对账补齐约定一致）。
    static func importLocalFile(at sourceURL: URL,
                                folder: ManagedFolder?,
                                in ctx: NSManagedObjectContext) throws -> ManagedFileItem {
        let logical = (folder?.logicalPath ?? "") + "/" + (sourceURL.lastPathComponent)
        let relative = relativePath(forLogicalPath: logical)
        let dest = resolveLocalURL(relative)
        let accessed = sourceURL.startAccessingSecurityScopedResource()
        defer { if accessed { sourceURL.stopAccessingSecurityScopedResource() } }
        _ = try LocalStorageManager.importFile(from: sourceURL,
                                               into: dest.deletingLastPathComponent())

        let f = ManagedFileItem(context: ctx)
        f.id = UUID()
        f.folderID = folder?.id ?? UUID() // 根级导入：无目录归属占位，对账/移动后补齐
        f.name = sourceURL.lastPathComponent
        f.relativePath = relative
        f.mimeType = nil // MVP 不做类型嗅探（QuickLook 按扩展名渲染）
        f.size = Int64((try? FileManager.default.attributesOfItem(atPath: dest.path)[.size] as? NSNumber)?.int64Value ?? 0)
        f.modifiedAt = Date()
        f.contentHash = nil // 上传前由 engine 流式懒算（uploadOne 既有路径）
        f.localURL = relative
        f.isPresentLocally = true
        f.deletedAt = nil

        let s = try ensureSyncState(forFileID: f.id, in: ctx)
        let syncEnabled = folder?.syncEnabled ?? false // 根级导入默认 localOnly（无三态上下文）
        s.syncStatus = syncEnabled
            ? SyncStatus.queuedUpload.rawValue
            : SyncStatus.localOnly.rawValue
        if syncEnabled {
            _ = try ensureTaskKey(fileID: f.id, in: ctx)
        }
        try ctx.save()
        return f
    }

    // MARK: - 重命名 / 移动（B1 行操作；本地优先，服务器对齐由引擎尽力而为）

    /// 改名/移动前的文件位置快照。回收站行（deletedAt != nil）不算可操作对象。
    static func fileLocation(fileID: UUID, in ctx: NSManagedObjectContext) throws -> FileLocationSnapshot? {
        guard let f = try fileItem(id: fileID, in: ctx), f.deletedAt == nil else { return nil }
        let remote = try syncState(forFileID: fileID, in: ctx)?.remoteObjectID
        return FileLocationSnapshot(name: f.name ?? "",
                                    relativePath: f.relativePath ?? f.localURL ?? "",
                                    folderID: f.folderID,
                                    remoteObjectID: remote,
                                    isPresentLocally: f.isPresentLocally)
    }

    /// 文件夹位置快照（含远端 id 与父级远端 id，供 PUT /folders 推送）。
    static func folderLocation(folderID: UUID, in ctx: NSManagedObjectContext) throws -> FolderLocationSnapshot? {
        guard let f = try folder(id: folderID, in: ctx) else { return nil }
        let remoteParent = try f.parentID.flatMap { pid in
            try folder(id: pid, in: ctx)?.remoteFolderID
        }
        return FolderLocationSnapshot(id: f.id,
                                      name: f.name ?? "",
                                      logicalPath: f.logicalPath ?? "",
                                      parentLocalID: f.parentID,
                                      syncEnabled: f.syncEnabled,
                                      remoteFolderID: f.remoteFolderID,
                                      remoteParentID: remoteParent)
    }

    /// 子树文件夹（含自身），按层级从浅到深排序——远端推送必须父先子后，
    /// 否则子目录的 parent_id 指向一个还没改名的父目录。
    static func folderSubtreeLocations(folderID: UUID, in ctx: NSManagedObjectContext) throws -> [FolderLocationSnapshot] {
        let all = try allFolders(in: ctx)
        var ids: Set<UUID> = [folderID]
        var changed = true
        var guardCounter = 0
        while changed {
            changed = false
            guardCounter += 1
            if guardCounter > all.count + 1 { break } // 数据环护栏
            for f in all {
                guard let parent = f.parentID, ids.contains(parent), !ids.contains(f.id) else { continue }
                ids.insert(f.id)
                changed = true
            }
        }
        return all
            .filter { ids.contains($0.id) }
            .sorted { ($0.logicalPath ?? "").split(separator: "/").count < ($1.logicalPath ?? "").split(separator: "/").count }
            .compactMap { try? folderLocation(folderID: $0.id, in: ctx) }
    }

    /// 改名/移动落库：name / relativePath / localURL 一起改；folderID 非 nil 时改归属。
    /// 盘上文件移动由 engine 在事务外先完成（文件系统操作不进 Core Data 事务）。
    static func applyFileRelocation(fileID: UUID,
                                    name: String,
                                    relativePath: String,
                                    folderID: UUID?,
                                    in ctx: NSManagedObjectContext) throws {
        guard let f = try fileItem(id: fileID, in: ctx) else {
            throw SyncStoreError.entityMissing
        }
        f.name = name
        f.relativePath = relativePath
        f.localURL = relativePath
        // 根级文件不归属任何目录行：移动到根目录时这里写入一个不在目录表里的占位 id
        // （与根级导入口径一致，fetchRootItems / rootFileItems 按「folderID 不属于已有目录」识别）。
        f.folderID = folderID ?? UUID()
        f.modifiedAt = Date()
        try ctx.save()
    }

    /// 已同步文件改名/移动后重新排队上传（服务端靠新路径的上传落库对齐路径）。
    /// 刻意不走 PUT /objects/{id}：那条接口会追加一条没有内容文件的版本行，
    /// 对象的 current_version_id 指过去之后，下载会 500 content_missing。
    /// 返回 false = 所在目录没启用同步 / 没远端目录，无法排队（纯本地操作）。
    @discardableResult
    static func scheduleReuploadAfterRelocation(fileID: UUID, in ctx: NSManagedObjectContext) throws -> Bool {
        guard let f = try fileItem(id: fileID, in: ctx), f.deletedAt == nil, f.isPresentLocally else { return false }
        guard let s = try syncState(forFileID: fileID, in: ctx), s.remoteObjectID != nil else { return false }
        if s.syncStatus == SyncStatus.pendingDelete.rawValue { return false }
        guard let folder = try folder(id: f.folderID, in: ctx),
              folder.syncEnabled,
              folder.remoteFolderID != nil else { return false }
        // 旧任务的幂等键绑定了旧路径参数，必须先作废再取新键（契约：同键参数不同 → 409）。
        if let t = try activeTask(forFileID: fileID, in: ctx) {
            t.status = SyncTaskStatus.done.rawValue
            t.updatedAt = Date()
        }
        s.syncStatus = SyncStatus.queuedUpload.rawValue
        s.lastError = nil
        _ = try ensureTaskKey(fileID: fileID, in: ctx)
        try ctx.save()
        return true
    }

    /// 目录改名/移动落库：自身字段 + 子树 logicalPath 与文件 relativePath 批量重写，
    /// 子树内已同步文件一并排队重传（服务端路径靠上传落库对齐）。父链变化后重算三态。
    static func applyFolderRelocation(folderID: UUID,
                                      newName: String,
                                      newParentID: UUID?,
                                      newLogicalPath: String,
                                      in ctx: NSManagedObjectContext) throws {
        guard let target = try folder(id: folderID, in: ctx) else {
            throw SyncStoreError.entityMissing
        }
        let oldPrefix = target.logicalPath ?? ""

        target.name = newName
        target.parentID = newParentID
        target.logicalPath = newLogicalPath
        target.updatedAt = Date()

        // 子树（BFS；数据环护栏避免死循环）。
        let all = try allFolders(in: ctx)
        var subtree: Set<UUID> = [folderID]
        var changed = true
        var guardCounter = 0
        while changed {
            changed = false
            guardCounter += 1
            if guardCounter > all.count + 1 { break }
            for f in all {
                guard let parent = f.parentID, subtree.contains(parent), !subtree.contains(f.id) else { continue }
                subtree.insert(f.id)
                changed = true
            }
        }

        // 后代目录：保留相对后缀，只换前缀（"/A/B" 在 A→X 后变 "/X/B"）。
        for f in all where subtree.contains(f.id) && f.id != folderID {
            guard !oldPrefix.isEmpty,
                  let path = f.logicalPath,
                  path.hasPrefix(oldPrefix + "/") else { continue }
            f.logicalPath = newLogicalPath + String(path.dropFirst(oldPrefix.count))
            f.updatedAt = Date()
        }

        // 子树内文件：relativePath/localURL 按新目录路径重算（名字不变）。
        let folderByID = Dictionary(all.map { ($0.id, $0) }, uniquingKeysWith: { a, _ in a })
        let items = try ctx.fetch(NSFetchRequest<ManagedFileItem>(entityName: "CDFileItem"))
        for item in items where item.deletedAt == nil && subtree.contains(item.folderID) {
            guard let f = folderByID[item.folderID] else { continue }
            let relative = relativePath(forLogicalPath: logicalPath(for: item, folder: f))
            item.relativePath = relative
            item.localURL = relative
        }

        // 父链变化 → 三态整树重算；跨目录移动可能让整棵子树的「仅本地/同步」翻转，
        // 对象层同样要跟着重定向（挪进仅本地目录 = 撤销其下的排队下载）。
        let before = try snapshotSyncEnabled(in: ctx)
        try recomputeSyncEnabled(in: ctx)
        try applyFolderSyncScope(in: ctx, previousEnabled: before)
        try ctx.save()

        // 已同步文件的远端路径同样要对齐（内容不变，但服务端只认上传落库的新路径）。
        for item in items where item.deletedAt == nil && subtree.contains(item.folderID) {
            _ = try? scheduleReuploadAfterRelocation(fileID: item.id, in: ctx)
        }
    }

    /// 三态保存（B3）：写 sync_mode + 整树有效值重算（recomputeSyncEnabled）。
    static func setFolderSyncMode(folderID: UUID, mode: String, in ctx: NSManagedObjectContext) throws {
        guard FolderSyncMode(rawValue: mode) != nil else {
            throw SyncStoreError.invalidRecord
        }
        guard let f = try folder(id: folderID, in: ctx) else {
            throw SyncStoreError.entityMissing
        }
        f.syncMode = mode
        f.updatedAt = Date()
        let before = try snapshotSyncEnabled(in: ctx)
        try recomputeSyncEnabled(in: ctx)
        // 三态变化立刻生效到对象层：改成「仅本地」撤销排队中的下载，改回「同步」
        // 补拉本地缺失的内容（否则要等下一轮目录对账才收敛）。
        try applyFolderSyncScope(in: ctx, previousEnabled: before)
        try ctx.save()
    }
}
