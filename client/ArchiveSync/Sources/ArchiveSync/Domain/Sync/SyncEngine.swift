// SyncEngine.swift — 同步引擎（Task #18 实现；tech-spec §3 全流程）。
//
// 五步增量同步循环（tech-spec §3.1）：
// ① 前置检查：已配置服务器且令牌有效（未配对静默返回）；NSLock 防重入。
// ② 拉增量：GET /api/v1/changelog?since=<lastSeq>&limit=100，循环到空批或追平
//    latest_seq；每条变更应用成功后才推进游标（失败即停，下轮同 since 重放）。
// ③ 合并待办：扫本地待上传（syncEnabled 目录、queuedUpload 态、带 base_version_id）。
// ④ 传输：并发 ≤ maxConcurrentTransfers(3)（分批并发、批间屏障）。
// ⑤ 提交基线：currentVersionID ← 响应 current_version_id、lastSyncedHash ← content_hash。
//
// 冲突处置（tech-spec §3.2 五步；409 base_version_conflict）：
// 不覆盖服务端版本；ConflictCopyNaming.makeConflictCopyName 生成
// `<原名>（冲突-<设备>-yyyyMMdd-HHmmss）<扩展名>` 副本另传（新对象、无基线、
// 新幂等键）；原文件基线更新为服务端最新并排队下载胜者版本；两份都保留。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #18）。

import Foundation
import CoreData

/// 重命名/移动的用户可见错误（LocalizedError 直接给 P4 三要素文案：发生了什么 + 下一步）。
enum FileMutationError: LocalizedError {
    case emptyName
    case invalidName
    case nameTaken
    case itemMissing
    case folderMissing
    case invalidTarget
    case fileOperation(String)

    var errorDescription: String? {
        switch self {
        case .emptyName:
            return "名称不能为空，请输入新的名称。"
        case .invalidName:
            return "名称不能包含「/」「:」，也不能是「.」或「..」，请换一个名称。"
        case .nameTaken:
            return "同一位置已有同名内容，请换一个名称。"
        case .itemMissing:
            return "该文件不存在或已在回收站，请刷新列表后重试。"
        case .folderMissing:
            return "目标文件夹不存在，请刷新列表后重试。"
        case .invalidTarget:
            return "不能把文件夹移动到它自己或它的子文件夹里，请换一个位置。"
        case .fileOperation(let message):
            return "文件操作失败：\(message)"
        }
    }
}


final class SyncEngine {
    static let shared = SyncEngine()

    /// 传输并发上限（设计文档 §14.7 冻结初值 3）。
    static let maxConcurrentTransfers = 3

    /// 最近一轮同步的错误摘要（UI 侧只读；nil = 上轮成功或从未跑过）。
    private(set) var lastSyncError: String?
    /// 跳过同步的原因（已配置服务器但令牌缺失等）；UI 侧只读，用于解释「为什么没同步」。
    private(set) var lastSkipReason: String?
    /// 401 后置位：令牌失效，需要重新配对（ui-spec §1 全局处置）。
    private(set) var needsReauthentication = false

    private let lock = NSLock()
    private var syncing = false

    // 暂停/取消意图（Task #19；C1/C2 任务页操作入口）。
    // shouldContinue 闭包在每个分块间隙被查询（TransferCoordinator.upload 不读库不碰 UI）。
    private let intentLock = NSLock()
    private var pausedFileIDs: Set<UUID> = []
    private var cancelledFileIDs: Set<UUID> = []

    /// 依赖注入（默认单例组合；测试可替换）。
    private let api: APIClient
    private let store: PersistenceController

    init(api: APIClient = .shared, store: PersistenceController = .shared) {
        self.api = api
        self.store = store
    }

    // MARK: - 引擎事件出口（P1-2.4 最小回调）
    //
    // SyncEngine 只负责发射事件；通知判定、开关、文案全部在
    // NotificationCoordinator（组合根 ArchiveSyncApp 把 sink 接到协调器）。
    // sink 为 nil（未接线 / 测试环境）时零开销。

    /// 事件出口：一轮同步结束 / 本机恢复与撤销结束。
    var eventSink: ((SyncEngineEvent) -> Void)?

    /// 本轮成功传输的对象数（上传 / 下载分别计数；备份证明的「已验证」口径）。
    /// 传输并发执行，经 counterLock 串行累加。
    private var cycleUploadedObjects = 0
    private var cycleDownloadedObjects = 0
    private let counterLock = NSLock()

    // MARK: - 入口

    /// 同步触发时机：前台激活 / 手动「立即同步」/ 后台调度窗口（设计文档 §14.10）。
    /// 未配置服务器时静默返回（本地功能不受影响，设计文档 §1 本地优先）；
    /// 已配置但令牌读不到时不算静默——置 needsReauthentication 并给出可见原因，
    /// 否则用户会以为「已连接、已同步」（P4：发生了什么 + 影响 + 下一步）。
    func syncIfNeeded() async {
        guard lock.try() else { return } // 已在同步：跳过本轮（防重入）
        defer { lock.unlock() }

        guard api.config != nil else {
            lastSkipReason = nil // 未配对属正常本地态，由 B1 顶部连接提示承担
            notifySyncCycleFinished()
            return
        }
        guard api.tokenProvider?() != nil else {
            needsReauthentication = true
            lastSkipReason = "同步令牌已丢失（本机读不到）。本地内容仍可用，重新配对后才能与服务端对齐。"
            notifySyncCycleFinished()
            return
        }

        lastSkipReason = nil
        counterLock.lock()
        cycleUploadedObjects = 0
        cycleDownloadedObjects = 0
        counterLock.unlock()
        var cycleSuccessful = false
        do {
            try await runSyncCycle()
            lastSyncError = nil
            needsReauthentication = false // 本轮通得过授权：解除失效标记
            cycleSuccessful = true
        } catch let APIClientError.http(err, code) {
            if code == 401 {
                // 契约 §0：令牌失效不区分原因，处置统一为重新配对。
                needsReauthentication = true
                lastSyncError = "连接已失效，需要重新配对。本地内容不受影响。"
            } else {
                lastSyncError = describe(error: err, statusCode: code)
            }
        } catch {
            lastSyncError = describe(error: error, statusCode: nil)
        }
        // P1-2.4 最小回调：本轮结果交给通知协调器（连续失败 / 首次备份成功 /
        // 备份证明的判定都在协调器内；未配置 / 令牌缺失的路径不发事件）。
        counterLock.lock()
        let uploaded = cycleUploadedObjects
        let downloaded = cycleDownloadedObjects
        counterLock.unlock()
        eventSink?(.cycleFinished(successful: cycleSuccessful,
                                  uploadedObjects: uploaded,
                                  downloadedObjects: downloaded,
                                  errorText: lastSyncError))
        notifySyncCycleFinished()
    }

    /// 每轮同步结束后广播：列表页据此刷新状态徽标（否则同步成功仍显示「待上传」）。
    private func notifySyncCycleFinished() {
        DispatchQueue.main.async {
            NotificationCenter.default.post(name: .archiveSyncSyncCycleFinished, object: self)
        }
    }


    /// 中文化错误摘要（ui-spec §11 文案纪律：发生了什么 + 影响 + 下一步）。
    private func describe(error: Error, statusCode: Int?) -> String {
        switch error {
        case TransferError.sizeLimitExceeded:
            return "文件超过 4 GiB 上限，未上传"
        case TransferError.fileUnreadable:
            return "本地文件无法读取，请检查文件是否仍存在"
        case TransferError.unrecoverableOffset:
            return "上传进度无法恢复，将从头上传（稍后自动重试）"
        case TransferError.sessionRebuildExhausted:
            return "上传会话过期且重建失败，稍后自动重试"
        case TransferError.hashMismatchAfterComplete:
            return "服务端校验内容不一致，将重算哈希后重传"
        case TransferError.downloadHashMismatch:
            return "下载内容校验失败，已丢弃未落盘"
        case TransferError.cancelled:
            // 暂停/取消是 UI 主动行为，uploadOne 的 cancelled 分支已单独落库，
            // 走到 describe 说明意图在落库后被清除——按可恢复提示处理。
            return "任务已按你的操作停止，可从任务列表继续"
        case APIClientError.certificateUntrusted:
            return "服务器证书未受信任，请先完成证书信任设置"
        case APIClientError.offline:
            return "网络不可用，本地文件不受影响，联网后自动继续"
        case APIClientError.timeout:
            return "连接超时，稍后自动重试"
        case APIClientError.decodeFailed:
            return "服务端响应格式异常"
        case APIClientError.http(let err, _):
            return err.message
        default:
            break // 其余错误类型落到下方通用文案（按状态码细分 429）
        }
        if statusCode == 429 {
            return "服务器请求过于频繁，稍后自动重试"
        }
        return "同步出现问题，稍后自动重试"
    }

    /// 重新配对成功后调用：清除令牌失效标志（UI 引导流程回主界面时触达）。
    func clearReauthentication() {
        needsReauthentication = false
    }

    // MARK: - 五步循环

    private func runSyncCycle() async throws {
        let ctx = store.newBackgroundContext()

        // ②'' 失败重试：上轮失败的 error 态任务重新入队（网络恢复后待办任务可继续）。
        try await SyncStore.perform(ctx) {
            try SyncStore.retryFailed(in: $0)
        }

        // ②' 目录对账先行：changelog 里 object 变更 materialize 时需要目录已就位
        //    （GET /folders 全量对账 + 三态重算，tech-spec §3.1）。
        let folders = try await api.requestJSON(expect: FoldersResponse.self,
                                                path: APIEndpoints.folders,
                                                method: "GET",
                                                token: true)
        try await SyncStore.perform(ctx) {
            try SyncStore.reconcileFolders(server: folders.folders, in: $0)
        }

        // ② 拉增量 + 应用（逐条应用成功才推进游标；失败即停本轮）。
        try await pullAndApplyChanges(ctx: ctx)

        // ③ 收集待上传（带 base_version_id 基线）。
        let uploads = try await SyncStore.perform(ctx) {
            try SyncStore.pendingUploadCandidates(in: $0)
        }

        // ④ 传输：分批并发（批内 ≤3、批间屏障；守住冻结并发上限）。
        var batch = [PendingUpload]()
        for candidate in uploads {
            batch.append(candidate)
            if batch.count == Self.maxConcurrentTransfers {
                try await runUploadBatch(batch, ctx: ctx)
                batch.removeAll()
            }
        }
        if !batch.isEmpty {
            try await runUploadBatch(batch, ctx: ctx)
        }

        // ④' 下载（queuedDownload 态；同样分批并发）。
        let downloads = try await SyncStore.perform(ctx) {
            // G-2：下载无 Range，暂停=挂起调度（意图集合在本引擎内，跳过暂停行）。
            try SyncStore.pendingDownloads(in: $0).filter { !self.hasPauseOrCancelIntent($0.fileID) }
        }
        var dbatch = [PendingDownload]()
        for d in downloads {
            dbatch.append(d)
            if dbatch.count == Self.maxConcurrentTransfers {
                try await runDownloadBatch(dbatch, ctx: ctx)
                dbatch.removeAll()
            }
        }
        if !dbatch.isEmpty {
            try await runDownloadBatch(dbatch, ctx: ctx)
        }
    }

    // MARK: - 第②步：拉增量并应用

    private func pullAndApplyChanges(ctx: NSManagedObjectContext) async throws {
        var since = try await SyncStore.perform(ctx) {
            try SyncStore.loadCursorState(in: $0).lastSeq
        }
        var guardCounter = 0
        while true {
            guardCounter += 1
            if guardCounter > 1000 { break } // 极端积压护栏：单轮最多 1000 批（10 万条）

            // GET /api/v1/changelog?since=<seq>&limit=100（服务端默认 100、上限 500）。
            let path = "\(APIEndpoints.changelog)?since=\(since)&limit=100"
            let page = try await api.requestJSON(expect: ChangelogResponse.self,
                                                 path: path,
                                                 method: "GET",
                                                 token: true)

            for change in page.changes {
                try await applyOne(change, ctx: ctx)
                // 游标逐条推进（每条一个事务；崩溃后从该条重放，幂等安全）。
                try await SyncStore.perform(ctx) {
                    try SyncStore.advanceCursor(in: $0, to: change.seq, latestSeq: page.latestSeq)
                }
            }

            since = page.changes.last?.seq ?? since
            // 追平判断：空批或已到 latest_seq（latest_seq 只做追平判断，不推进游标）。
            if page.changes.isEmpty || since >= page.latestSeq { break }
        }
    }

    /// 应用单条变更（六种 operation × 三种 entity 的路由）。
    private func applyOne(_ change: ChangeView, ctx: NSManagedObjectContext) async throws {
        switch change.entityType {
        case "object":
            // create/update 预取对象快照（materialize 需要真实字段与基线）；
            // delete/restore/purge/prune 不需要快照（store 按既有本地行处置）。
            var snapshot: ObjectView?
            if change.operation == "create" || change.operation == "update" {
                let resp = try await api.requestJSON(expect: ObjectGetResponse.self,
                                                     path: APIEndpoints.object(change.entityId),
                                                     method: "GET",
                                                     token: true)
                snapshot = resp.object
            }
            // Task #19 修复（白砚顺手项）：create/update 直接复用快照的 folderId 解析
            // 本地目录，不再对同一对象重复 GET /objects/{id}；
            // delete/restore/purge 按既有本地行处置，不需要目录归属（传 nil）。
            var folderID: UUID?
            if let remoteFolderID = snapshot?.folderId {
                folderID = try await SyncStore.perform(ctx) {
                    try SyncStore.folder(byRemoteID: remoteFolderID, in: $0)?.id
                }
            }
            let diskPath: String? = try await SyncStore.perform(ctx) {
                try SyncStore.applyObjectChange(view: change,
                                                object: snapshot,
                                                folderID: folderID,
                                                in: $0)
            }
            if let relative = diskPath {
                // purge：彻底删除本地副本（盘上文件一并删；行已在 store 内删）。
                try? FileManager.default.removeItem(at: SyncStore.resolveLocalURL(relative))
            }
        case "folder":
            // ChangeView 不带 name/sync_mode：目录树靠每轮全量对账（runSyncCycle ②'），
            // folder 级变更条目本身只推动游标。
            break
        case "version":
            // create/update = 新版本（object 行承载基线，无需动作）；
            // prune = 服务端裁剪旧版本（本地无版本历史，tech-spec §4.2；G-1 缺口）。
            break
        default:
            break // 未知 entity_type 向前兼容：不动本地，游标照常推进
        }
    }

    // MARK: - 第③④⑤步：上传批次（含冲突处置）

    private func runUploadBatch(_ batch: [PendingUpload], ctx: NSManagedObjectContext) async throws {
        try await withThrowingTaskGroup(of: Void.self) { group in
            for candidate in batch {
                group.addTask {
                    try await self.uploadOne(candidate, ctx: ctx)
                }
            }
            try await group.waitForAll()
        }
    }

    private func uploadOne(_ candidate: PendingUpload, ctx: NSManagedObjectContext) async throws {
        let fileURL = SyncStore.resolveLocalURL(candidate.localURL)
        guard FileManager.default.fileExists(atPath: fileURL.path) else {
            try await SyncStore.perform(ctx) {
                try SyncStore.markTaskFailed(fileID: candidate.fileID,
                                             message: "本地文件无法读取，请检查文件是否仍存在",
                                             in: $0)
            }
            return
        }

        // 哈希：优先用落库值；缺失则流式计算并落库（大文件纪律：不整读入内存）。
        var hash = candidate.contentHash
        if hash == nil || hash?.isEmpty == true {
            let computed = try ContentHasher.sha256Hex(of: fileURL)
            try await SyncStore.perform(ctx) {
                if let f = try SyncStore.fileItem(id: candidate.fileID, in: $0) {
                    f.contentHash = computed
                    try $0.save()
                }
            }
            hash = computed
        }
        guard let contentHash = hash, !contentHash.isEmpty else {
            try await SyncStore.perform(ctx) {
                try SyncStore.markTaskFailed(fileID: candidate.fileID, message: "无法计算文件哈希", in: $0)
            }
            return
        }

        let plan = UploadPlan(objectId: candidate.remoteObjectID,
                              folderId: candidate.remoteFolderID,
                              logicalPath: candidate.logicalPath,
                              name: candidate.name,
                              size: candidate.size,
                              contentHash: ContentHasher.normalized(contentHash),
                              idempotencyKey: candidate.idempotencyKey,
                              baseVersionId: candidate.baseVersionId)

        try await SyncStore.perform(ctx) {
            try SyncStore.markTaskRunning(fileID: candidate.fileID, in: $0)
        }

        do {
            let resp = try await TransferCoordinator.upload(plan,
                                                            at: fileURL,
                                                            api: api,
                                                            shouldContinue: { [weak self] in
                                                                guard let self else { return true }
                                                                return !self.hasPauseOrCancelIntent(candidate.fileID)
                                                            },
                                                            onProgress: { offset in
                                                                Task {
                                                                    try? await SyncStore.perform(ctx) {
                                                                        try SyncStore.updateTaskProgress(
                                                                            fileID: candidate.fileID,
                                                                            byteOffset: offset,
                                                                            in: $0)
                                                                    }
                                                                }
                                                            })
            // ⑤ 提交基线：currentVersionID ← current_version_id；lastSyncedHash ← content_hash。
            try await SyncStore.perform(ctx) {
                try SyncStore.commitUploadSuccess(fileID: candidate.fileID,
                                                  objectID: resp.object.id,
                                                  currentVersionId: resp.object.currentVersionId ?? resp.version.id,
                                                  contentHash: resp.object.contentHash,
                                                  in: $0)
            }
            // P1-2.4：本轮上传成功 +1（服务端已按 content_hash 校验通过）。
            counterLock.lock()
            cycleUploadedObjects += 1
            counterLock.unlock()
        } catch TransferError.baseVersionConflict {
            // 409 base_version_conflict：不覆盖服务端，转冲突五步（tech-spec §3.2）。
            try await resolveUploadConflict(candidate: candidate, fileURL: fileURL, contentHash: contentHash, ctx: ctx)
        } catch TransferError.cancelled {
            // 暂停/取消（ui-spec §6.2）：分块间隙退出，落库处置归这里。
            // 暂停：byteOffset 已由 onProgress 落库，回 queuedUpload（恢复=引擎同幂等键续传）；
            // 取消：意图作废，任务置 done、状态回 localOnly（服务端 .part 由 24h 回收，无需通知）。
            let wasCancelled = isCancelledIntent(candidate.fileID)
            try await SyncStore.perform(ctx) {
                if wasCancelled {
                    try SyncStore.markUploadCancelled(fileID: candidate.fileID, in: $0)
                } else {
                    try SyncStore.setFileItemStatus(fileID: candidate.fileID,
                                                    status: SyncStatus.queuedUpload.rawValue,
                                                    in: $0)
                }
            }
            clearIntent(fileID: candidate.fileID)
        } catch TransferError.hashMismatchAfterComplete {
            // 400 content_hash_mismatch：重算哈希、换新幂等键（参数变）整段重传一次。
            let recomputed = try ContentHasher.sha256Hex(of: fileURL)
            try await SyncStore.perform(ctx) {
                try SyncStore.swapTaskIdempotencyKey(fileID: candidate.fileID, in: $0)
                if let f = try SyncStore.fileItem(id: candidate.fileID, in: $0) {
                    f.contentHash = recomputed
                    try $0.save()
                }
            }
            let freshKey = try await SyncStore.perform(ctx) {
                try SyncStore.activeTask(forFileID: candidate.fileID, in: $0)?.idempotencyKey.uuidString
                    ?? candidate.idempotencyKey
            }
            let finalPlan = UploadPlan(objectId: candidate.remoteObjectID,
                                       folderId: candidate.remoteFolderID,
                                       logicalPath: candidate.logicalPath,
                                       name: candidate.name,
                                       size: candidate.size,
                                       contentHash: recomputed,
                                       idempotencyKey: freshKey,
                                       baseVersionId: candidate.baseVersionId)
            let resp = try await TransferCoordinator.upload(finalPlan, at: fileURL, api: api, onProgress: { _ in })
            try await SyncStore.perform(ctx) {
                try SyncStore.commitUploadSuccess(fileID: candidate.fileID,
                                                  objectID: resp.object.id,
                                                  currentVersionId: resp.object.currentVersionId ?? resp.version.id,
                                                  contentHash: resp.object.contentHash,
                                                  in: $0)
            }
        } catch {
            try await SyncStore.perform(ctx) {
                try SyncStore.markTaskFailed(fileID: candidate.fileID,
                                             message: self.describe(error: error, statusCode: nil),
                                             in: $0)
            }
        }
    }

    // MARK: - 冲突五步（409 base_version_conflict；tech-spec §3.2 + ui-spec §7.1）

    private func resolveUploadConflict(candidate: PendingUpload,
                                       fileURL: URL,
                                       contentHash: String,
                                       ctx: NSManagedObjectContext) async throws {
        // ① 重拉对象取服务端最新状态（先提交成功方保留原名；服务端胜者版本不动）。
        guard let remoteObjectID = candidate.remoteObjectID else { return } // 新对象不会有基线冲突
        let serverObject: ObjectView
        do {
            let resp = try await api.requestJSON(expect: ObjectGetResponse.self,
                                                 path: APIEndpoints.object(remoteObjectID),
                                                 method: "GET",
                                                 token: true)
            serverObject = resp.object
        } catch APIClientError.http(_, 404) {
            // 对象已不存在（删除竞态）：本地改为全新对象上传（无基线）即可。
            try await SyncStore.perform(ctx) {
                let s = try SyncStore.ensureSyncState(forFileID: candidate.fileID, in: $0)
                s.remoteObjectID = nil
                s.currentVersionID = nil
                s.syncStatus = SyncStatus.queuedUpload.rawValue
                try $0.save()
            }
            return
        }

        // ② 冲突副本名：<原名>（冲突-<设备>-yyyyMMdd-HHmmss）<扩展名>（设备本地时区）。
        let deviceName = (try await SyncStore.perform(ctx) {
            SyncStore.deviceDisplayName(in: $0)
        }) ?? "设备"
        let copyName = ConflictCopyNaming.makeConflictCopyName(originalName: candidate.name,
                                                               deviceName: deviceName)
        let parentRelative = (candidate.localURL as NSString).deletingLastPathComponent
        let copyRelative = parentRelative.isEmpty ? copyName : parentRelative + "/" + copyName

        // ③ 磁盘复制原内容为副本（copy 语义；原件保留在原路径）。
        try LocalStorageManager.copyItem(at: fileURL,
                                         to: SyncStore.resolveLocalURL(copyRelative))

        // ④ 登记副本为独立本地文件（新 fileID、无基线、新幂等键）+
        //    原文件基线更新为服务端最新、排队下载胜者版本（两份都保留）。
        //    副本挂在与原文件同一个本地目录下。
        let registration = try await SyncStore.perform(ctx) {
            guard let original = try SyncStore.fileItem(id: candidate.fileID, in: $0) else {
                throw SyncStoreError.entityMissing
            }
            let reg = try SyncStore.registerConflictCopy(name: copyName,
                                                         relativePath: copyRelative,
                                                         folderID: original.folderID,
                                                         size: candidate.size,
                                                         contentHash: ContentHasher.normalized(contentHash),
                                                         in: $0)
            try SyncStore.markConflictOriginal(fileID: candidate.fileID, serverObject: serverObject, in: $0)
            return reg
        }

        // ⑤ 副本作为独立新对象上传：新 logical_path（目录不变、文件名=副本名）、
        //    无 baseVersionId、新幂等键。同秒同名撞车 → 409 conflict → 任务失败提示改名。
        let copyLogicalPath = parentFolderLogicalPath(of: candidate.logicalPath) + "/" + copyName
        let copyPlan = UploadPlan(objectId: nil,
                                  folderId: candidate.remoteFolderID,
                                  logicalPath: copyLogicalPath,
                                  name: copyName,
                                  size: candidate.size,
                                  contentHash: ContentHasher.normalized(contentHash),
                                  idempotencyKey: registration.idempotencyKey,
                                  baseVersionId: nil)
        do {
            let resp = try await TransferCoordinator.upload(copyPlan,
                                                            at: SyncStore.resolveLocalURL(copyRelative),
                                                            api: api,
                                                            onProgress: { _ in })
            try await SyncStore.perform(ctx) {
                try SyncStore.commitUploadSuccess(fileID: registration.fileID,
                                                  objectID: resp.object.id,
                                                  currentVersionId: resp.object.currentVersionId ?? resp.version.id,
                                                  contentHash: resp.object.contentHash,
                                                  in: $0)
            }
        } catch {
            try await SyncStore.perform(ctx) {
                try SyncStore.markTaskFailed(fileID: registration.fileID,
                                             message: self.describe(error: error, statusCode: nil),
                                             in: $0)
            }
        }
    }

    /// 从 logical_path 取父目录部分（"docs/报告.pdf" → "docs"；根级返回空串）。
    private func parentFolderLogicalPath(of logicalPath: String) -> String {
        guard let idx = logicalPath.lastIndex(of: "/") else { return "" }
        return String(logicalPath[logicalPath.startIndex..<idx])
    }

    // MARK: - 下载批次

    private func runDownloadBatch(_ batch: [PendingDownload], ctx: NSManagedObjectContext) async throws {
        try await withThrowingTaskGroup(of: Void.self) { group in
            for d in batch {
                group.addTask {
                    do {
                        let destination = SyncStore.resolveLocalURL(d.localURL)
                        let result = try await TransferCoordinator.download(objectID: d.remoteObjectID,
                                                                            to: destination,
                                                                            api: self.api,
                                                                            onProgress: { _ in })
                        try await SyncStore.perform(ctx) {
                            try SyncStore.commitDownloadSuccess(fileID: d.fileID,
                                                                serverHash: result.hash,
                                                                size: result.size,
                                                                in: $0)
                        }
                        // P1-2.4：本轮下载成功 +1（X-Content-SHA256 校验已通过）。
                        self.counterLock.lock()
                        self.cycleDownloadedObjects += 1
                        self.counterLock.unlock()
                    } catch {
                        try? await SyncStore.perform(ctx) {
                            try SyncStore.markDownloadFailed(fileID: d.fileID,
                                                             message: self.describe(error: error, statusCode: nil),
                                                             in: $0)
                        }
                    }
                }
            }
            try await group.waitForAll()
        }
    }

    // MARK: - 冲突处置占位保留（骨架公开签名；内部已由 resolveUploadConflict 承接）

    /// 兼容 #16 骨架公开面：无参冲突处置 = 触发一轮同步（冲突在传输中自动处置）。
    func handleUploadConflict() async {
        await syncIfNeeded()
    }

    // MARK: - UI 只读快照面（Task #19；ViewModel 唯一数据入口）
    //
    // tech-spec §1 依赖方向：UI 层不直接碰 Core Data，只经 SyncEngine 拿值快照。
    // 本节全部只读，不改状态、不发网络请求；结构体字段是 UI 需要的最小集。

    /// 目录树节点快照（B1 文件列表 / B3 文件夹设置）。
    /// Identifiable：sheet(item:) / ForEach 直接用。
    struct FolderSnapshot: Identifiable {
        let localID: UUID
        /// Identifiable 要求：与 localID 同值（行唯一键 = Folder.id）。
        var id: UUID { localID }
        /// 远端 folder id（本地纯目录为 nil——契约由服务端建目录后才产生）。
        let remoteID: String?
        let name: String
        let logicalPath: String
        /// 三态原始值（inherit/sync/localOnly，FolderSyncMode.rawValue）。
        let syncMode: String
        /// 有效值（继承推导后的落库值，ManagedFolder.syncEnabled）。
        let syncEnabled: Bool
        let parentLocalID: UUID?
    }

    /// 文件行快照（B1 列表 / C1 任务 / C3 冲突 / C4 回收站共用）。
    /// Identifiable：ForEach 直接用。
    struct ItemSnapshot: Identifiable {
        let localID: UUID
        /// Identifiable 要求：与 localID 同值（行唯一键 = FileItem.id）。
        var id: UUID { localID }
        let name: String
        let folderLocalID: UUID
        let size: Int64
        let modifiedAt: Date?
        let relativePath: String
        let isPresentLocally: Bool
        /// 远端对象 id（nil = 纯本地文件，未上传过）。
        let remoteObjectID: String?
        /// 当前服务端版本 id（nil = 未持有远端基线；版本历史里标「当前」用）。
        let currentVersionID: String?
        /// 九态（SyncStatus.rawValue；无 state 行时按本地存在性给 localOnly）。
        let status: String
        let deletedAt: Date?
        /// 最近一次同步错误（error 态行内展示）。
        let lastError: String?
        /// 字节进度（uploading/downloading 行；来自最近一次 updateTaskProgress）。
        let byteOffset: Int64
    }

    /// 任务行快照（C1 任务列表 / C2 任务详情）。Identifiable：ForEach 直接用。
    struct TaskSnapshot: Identifiable {
        let id: UUID
        let fileID: UUID
        let fileName: String
        let operation: String
        let status: String
        let attemptCount: Int
        let byteOffset: Int64
        /// 文件总大小（取自 FileItem.size；进度条总量口径=真实大小，非估算）。
        let size: Int64
        let updatedAt: Date?
        let lastError: String?
    }

    /// 根目录 + 全部目录（B1 根级渲染与 B3 父链推导都用它；本地内存推导，不发请求）。
    func fetchFolderTree() async -> [FolderSnapshot] {
        let ctx = store.newBackgroundContext()
        return (try? await SyncStore.perform(ctx) { ctx in
            try SyncStore.allFolders(in: ctx).map { f in
                FolderSnapshot(localID: f.id,
                               remoteID: f.remoteFolderID,
                               name: f.name ?? "",
                               logicalPath: f.logicalPath ?? "",
                               syncMode: f.syncMode ?? FolderSyncMode.inherit.rawValue,
                               syncEnabled: f.syncEnabled,
                               parentLocalID: f.parentID)
            }
        }) ?? []
    }

    /// 某目录下的文件行（B1；deletedAt != nil 的行只在回收站查询里出现）。
    func fetchItems(folderID: UUID, includeDeleted: Bool = false) async -> [ItemSnapshot] {
        let ctx = store.newBackgroundContext()
        return (try? await SyncStore.perform(ctx) { ctx in
            try SyncStore.fileItems(folderID: folderID, includeDeleted: includeDeleted, in: ctx)
                .map { Self.makeItemSnapshot($0) }
        }) ?? []
    }

    /// B1 根页（nil 文件夹）：不在任何目录下的本地文件行。
    /// 现实来源：materialize 占位行（folderID 为空 UUID，靠对账补齐——#18 取舍披露）
    /// 与跨目录导入的兜底；store 侧排除已存在的目录 id，避免根页把子目录文件也列出来。
    func fetchRootItems() async -> [ItemSnapshot] {
        let ctx = store.newBackgroundContext()
        return (try? await SyncStore.perform(ctx) { ctx in
            try SyncStore.rootFileItems(in: ctx).map { Self.makeItemSnapshot($0) }
        }) ?? []
    }

    /// 回收站（C4）：全部 deletedAt != nil 的行，按删除时间倒序。
    func fetchTrashItems() async -> [ItemSnapshot] {
        let ctx = store.newBackgroundContext()
        return (try? await SyncStore.perform(ctx) { ctx in
            try SyncStore.trashItems(in: ctx).map { Self.makeItemSnapshot($0) }
        }) ?? []
    }

    /// 单文件快照（B2 文件详情 / C2 任务详情按 fileID 取行；含回收站行）。
    /// 返回 nil = 本地无此文件行。
    func fetchItem(fileID: UUID) async -> ItemSnapshot? {
        let ctx = store.newBackgroundContext()
        return (try? await SyncStore.perform(ctx) { ctx in
            guard let f = try SyncStore.fileItem(id: fileID, in: ctx) else { return nil }
            return Self.makeItemSnapshot(f)
        }) ?? nil
    }

    /// 所在文件夹名（B2 文件详情「所在文件夹」行）：沿 folderLocalID 查树。
    /// 返回 nil = 文件夹行已不存在（如远端对账后删除）。
    func folderName(forItem item: ItemSnapshot) async -> String? {
        let tree = await fetchFolderTree()
        guard let folder = tree.first(where: { $0.localID == item.folderLocalID }) else { return nil }
        return folder.name
    }

    /// 冲突副本行（C3）：按文件名「（冲突-」模式推导。
    /// 已知缺口（交付披露）：#18 的 SyncStore 不产生 conflict 态（applyObjectChange
    /// 排除表没有写入点），副本识别只能靠命名模式；引擎侧补 conflict 写入属后续卡。
    func fetchConflictItems() async -> [ItemSnapshot] {
        let ctx = store.newBackgroundContext()
        return (try? await SyncStore.perform(ctx) { ctx in
            try SyncStore.fileItems(folderID: nil, includeDeleted: false, in: ctx)
                .filter { $0.name?.contains("（冲突-") == true }
                .map { Self.makeItemSnapshot($0) }
        }) ?? []
    }

    /// C1 任务列表（三分组的数据源；UI 按 status 分组，这里不做分组）。
    func fetchTasks() async -> [TaskSnapshot] {
        let ctx = store.newBackgroundContext()
        return (try? await SyncStore.perform(ctx) { ctx in
            try SyncStore.recentTasks(limit: 200, in: ctx).map { t in
                TaskSnapshot(id: t.id,
                             fileID: t.fileID,
                             fileName: (try? SyncStore.fileItem(id: t.fileID, in: ctx))??.name ?? "",
                             operation: t.operation ?? "",
                             status: t.status ?? SyncTaskStatus.pending.rawValue,
                             attemptCount: Int(t.attemptCount),
                             byteOffset: t.byteOffset,
                             size: (try? SyncStore.fileItem(id: t.fileID, in: ctx))??.size ?? 0,
                             updatedAt: t.updatedAt,
                             lastError: t.lastError)
            }
        }) ?? []
    }

    /// 同步中心顶部：游标与最近错误。
    struct SyncCenterSummary {
        let lastSeq: Int64
        let latestSeq: Int64
        let lastSyncError: String?
        let needsReauthentication: Bool
    }

    func fetchSyncSummary() async -> SyncCenterSummary {
        let ctx = store.newBackgroundContext()
        let cursor = (try? await SyncStore.perform(ctx) { ctx in
            try SyncStore.loadCursorState(in: ctx)
        }) ?? (lastSeq: 0, latestSeq: 0)
        return SyncCenterSummary(lastSeq: cursor.lastSeq,
                                 latestSeq: cursor.latestSeq,
                                 lastSyncError: lastSyncError,
                                 needsReauthentication: needsReauthentication)
    }

    // MARK: 服务器余量（P1-2.5；契约 §4.6 GET /server/storage）
    //
    // D1 私有云卡片的「已用 / 剩余」与占用明细页的数据源。只读统计、低频调用
    // （页面出现与下拉刷新时各一次），没有轮询——余量不是实时状态。

    /// 服务器余量取数结果（卡片与明细页共用；failed 携带三要素一体文案）。
    enum StorageOutcome {
        case loaded(ServerStorageResponse)
        case failed(String)
    }

    /// 拉取服务器余量与占用明细（契约 §4.6.1；占用口径详见 DTO 注释）。
    /// 拉取失败不抛异常：返回 .failed 三要素文案，卡片退回「已连接」基础态、
    /// 明细页显示错误行——不做虚假展示，本地功能不受影响。
    func fetchServerStorage() async -> StorageOutcome {
        guard api.config != nil, api.tokenProvider?() != nil else {
            return .failed("尚未连接服务器。本地功能不受影响。请先连接服务器，再查看服务器余量。")
        }
        do {
            let resp = try await api.requestJSON(expect: ServerStorageResponse.self,
                                                 path: APIEndpoints.serverStorage,
                                                 method: "GET",
                                                 token: true)
            return .loaded(resp)
        } catch let error as APIClientError {
            return .failed(ErrorText.forConnectionError(error))
        } catch {
            return .failed("服务器余量暂时读不到。本地功能不受影响。请稍后刷新重试。")
        }
    }

    private static func makeItemSnapshot(_ f: ManagedFileItem) -> ItemSnapshot {
        // 状态读取与状态写入分离：这里只读 ManagedSyncState（引擎写），UI 不落库。
        var status = SyncStatus.localOnly.rawValue
        var remote: String?
        var currentVersion: String?
        var lastError: String?
        var offset: Int64 = 0
        if let ctx = f.managedObjectContext,
           let s = try? SyncStore.syncState(forFileID: f.id, in: ctx) {
            status = s.syncStatus ?? SyncStatus.localOnly.rawValue
            remote = s.remoteObjectID
            currentVersion = s.currentVersionID
            lastError = s.lastError
        }
        if let ctx = f.managedObjectContext,
           let t = try? SyncStore.activeTask(forFileID: f.id, in: ctx) {
            offset = t.byteOffset
        }
        return ItemSnapshot(localID: f.id,
                            name: f.name ?? "",
                            folderLocalID: f.folderID,
                            size: f.size,
                            modifiedAt: f.modifiedAt,
                            relativePath: f.relativePath ?? "",
                            isPresentLocally: f.isPresentLocally,
                            remoteObjectID: remote,
                            currentVersionID: currentVersion,
                            status: status,
                            deletedAt: f.deletedAt,
                            lastError: lastError,
                            byteOffset: offset)
    }

    // MARK: - 暂停/取消意图（Task #19；ui-spec §6.2 真暂停：保留字节进度可恢复）

    /// 查询意图（TransferCoordinator 分块间隙调用；线程安全）。
    private func hasPauseOrCancelIntent(_ fileID: UUID) -> Bool {
        intentLock.lock()
        defer { intentLock.unlock() }
        return pausedFileIDs.contains(fileID) || cancelledFileIDs.contains(fileID)
    }

    private func isCancelledIntent(_ fileID: UUID) -> Bool {
        intentLock.lock()
        defer { intentLock.unlock() }
        return cancelledFileIDs.contains(fileID)
    }

    private func clearIntent(fileID: UUID) {
        intentLock.lock()
        defer { intentLock.unlock() }
        pausedFileIDs.remove(fileID)
        cancelledFileIDs.remove(fileID)
    }

    /// 暂停上传（C1/C2 暂停按钮）：挂起分块发送，byteOffset 保留（恢复=同幂等键续传）。
    /// 若任务不在传输中则无副作用（UI 幂等）。
    func pauseUpload(fileID: UUID) {
        intentLock.lock()
        defer { intentLock.unlock() }
        cancelledFileIDs.remove(fileID)
        pausedFileIDs.insert(fileID)
    }

    /// 取消上传（C1/C2 取消按钮）：作废本地意图（服务端 .part 由 24h 回收——契约 §6）。
    func cancelUpload(fileID: UUID) {
        intentLock.lock()
        defer { intentLock.unlock() }
        pausedFileIDs.remove(fileID)
        cancelledFileIDs.insert(fileID)
    }

    /// 暂停下载（G-2：契约无 Range，恢复=从头下载；挂起调度即暂停）。
    /// 下轮 runSyncCycle 前 pendingDownloads 查询会跳过暂停集合里的行。
    func pauseDownload(fileID: UUID) {
        intentLock.lock()
        defer { intentLock.unlock() }
        pausedFileIDs.insert(fileID)
    }

    /// 恢复任务（暂停的逆操作）：清除意图 + 触发一轮同步（任务回到调度视野）。
    func resumeTask(fileID: UUID) {
        clearIntent(fileID: fileID)
        Task { await syncIfNeeded() }
    }

    /// 手动「立即同步」（C1 顶部按钮 / 设置页）。
    func syncNow() {
        Task { await syncIfNeeded() }
    }

    // MARK: - 用户动作（Task #19；ui-spec §5.4/§8）

    /// 删除文件（B1 行操作）：本地立即移入回收站目录 + 置 pendingDelete；
    /// 远端墓碑由引擎下一轮按本地 deletedAt 处置（契约 DELETE /objects/{id} 幂等）。
    /// 返回 false = 文件不存在（UI 提示刷新）。
    @discardableResult
    func moveItemToTrash(fileID: UUID) async -> Bool {
        let ctx = store.newBackgroundContext()
        do {
            let relative: String? = try await SyncStore.perform(ctx) { ctx in
                guard let f = try SyncStore.fileItem(id: fileID, in: ctx),
                      f.deletedAt == nil else { return nil }
                try SyncStore.markLocalDeleted(fileID: fileID, in: ctx)
                return f.localURL
            }
            guard let relative = relative, !relative.isEmpty else { return false }
            let url = SyncStore.resolveLocalURL(relative)
            if FileManager.default.fileExists(atPath: url.path) {
                try LocalStorageManager.trashItem(at: url)
            }
            return true
        } catch {
            return false
        }
    }

    /// 撤销删除（toast 8 秒窗口）/ 回收站恢复（C4）：POST /objects/{id}/restore。
    /// 处置（契约 §4）：200 成功回原位；409 already_active 静默刷新（返回 true）；
    /// 404 该对象已不存在（返回 false，UI 提示列表已刷新）。
    func restoreObject(fileID: UUID) async -> Bool {
        guard api.config != nil, api.tokenProvider?() != nil else { return false }
        let ctx = store.newBackgroundContext()
        // 先取远端 id（本地行可能已是 pendingDelete）。
        let objectID: String? = (try? await SyncStore.perform(ctx) { ctx in
            try SyncStore.syncState(forFileID: fileID, in: ctx)?.remoteObjectID
        }) ?? nil
        guard let objectID = objectID else { return false }
        do {
            _ = try await api.requestJSON(expect: RestoreResponse.self,
                                          path: APIEndpoints.objectRestore(objectID),
                                          method: "POST",
                                          token: true)
            try await SyncStore.perform(ctx) { ctx in
                try SyncStore.markRestoredLocally(fileID: fileID, in: ctx)
            }
            await syncIfNeeded() // 恢复后拉一轮增量，保持九态即时收敛
            return true
        } catch APIClientError.http(_, 409) {
            // already_active：对象本来就不在回收站——本地对齐即可，静默刷新。
            try? await SyncStore.perform(ctx) { ctx in
                try SyncStore.markRestoredLocally(fileID: fileID, in: ctx)
            }
            return true
        } catch APIClientError.http(_, 404) {
            return false
        } catch {
            return false
        }
    }

    // MARK: - 版本历史与回滚

    /// 版本历史一行（UI 只读快照；字段对齐服务端 VersionListItem）。
    /// pinned / checkpointKind 由 UI 层经 VersionLabels 映射为中文徽标，不在本层展开。
    struct VersionRow: Identifiable {
        let id: String
        let size: Int64
        let contentHash: String
        let deviceID: String?
        let createdAt: String
        let isCurrent: Bool
        let pinned: Bool
        let checkpointKind: String?
    }

    /// 对象所属目录的保留策略概要（P0-2.2）；旧服务端缺失时 mode/maxVersions 均为 nil，
    /// UI 按 count 口径回退。
    struct RetentionSummary {
        let mode: String?
        let maxVersions: Int?
    }

    /// 一次版本列表查询结果。
    struct VersionHistory: Identifiable {
        let objectID: String
        let currentVersionID: String?
        let retainedLimit: Int
        let retention: RetentionSummary?
        let versions: [VersionRow]
        var id: String { objectID }
    }

    /// 版本列表查询结果（Result 的 Failure 被约束为 Error，这里直接用枚举带中文文案）。
    enum VersionsOutcome {
        case loaded(VersionHistory)
        case failed(String)
    }

    /// 拉取远端版本列表。失败以中文文案摘要返回，供详情页展示与重试。
    func fetchVersions(fileID: UUID) async -> VersionsOutcome {
        guard api.config != nil, api.tokenProvider?() != nil else {
            return .failed("未登录或同步未开启")
        }
        let ctx = store.newBackgroundContext()
        let objectID: String? = (try? await SyncStore.perform(ctx) { ctx in
            try SyncStore.syncState(forFileID: fileID, in: ctx)?.remoteObjectID
        }) ?? nil
        guard let objectID else {
            return .failed("文件尚未上传到服务器，没有版本历史")
        }
        do {
            let resp = try await api.requestJSON(expect: VersionsResponse.self,
                                                 path: APIEndpoints.objectVersions(objectID),
                                                 method: "GET",
                                                 token: true)
            let rows = resp.versions.map { v in
                VersionRow(id: v.id,
                           size: v.size,
                           contentHash: v.contentHash,
                           deviceID: v.deviceId,
                           createdAt: v.createdAt,
                           isCurrent: v.isCurrent,
                           pinned: v.pinned ?? false,
                           checkpointKind: v.checkpointKind)
            }
            return .loaded(VersionHistory(objectID: resp.objectID,
                                           currentVersionID: resp.currentVersionID,
                                           retainedLimit: resp.retainedLimit,
                                           retention: resp.retention.map {
                                               RetentionSummary(mode: $0.mode, maxVersions: $0.maxVersions)
                                           },
                                           versions: rows))
        } catch {
            return .failed(describe(error: error, statusCode: nil))
        }
    }

    /// 恢复 / 撤销失败的三要素文案（ui-spec §11 文案纪律：发生了什么 / 影响 / 下一步）。
    /// 失败时本地文件始终不动（指针后移在前、下载校验在后，任一步失败都不替换本地内容）。
    struct RestoreError {
        let what: String
        let impact: String
        let next: String
    }

    /// 恢复结果：ok（携带恢复前版本，供撤销）/ 目标版本已取不回（404）/ 其他失败。
    enum RollbackOutcome {
        case ok(previousVersionID: String?)
        case versionMissing(RestoreError)
        case failed(RestoreError)
    }

    /// 撤销结果：ok / 恢复之后有新存档（需 UI 二次确认后 force 重试）/
    /// 目标版本已取不回 / 其他失败。
    enum UndoOutcome {
        case ok
        case newWrites
        case versionMissing(RestoreError)
        case failed(RestoreError)
    }

    /// 恢复到指定历史版本（UI 统一「恢复」；术语表：回滚仅 CLI 用）。
    /// 顺序对齐 agent CLI：先改云端指针 → 立刻下载该版本覆盖本地 → 哈希/大小校验 → 回填基线；
    /// 否则下一轮同步会把本地旧内容当成新更新重传，把刚恢复掉的时间点顶回去。
    /// P1-2.4：结果经 eventSink 发出（恢复完成 / 恢复失败通知判定在协调器）；
    /// isUndo=true 表示这是「撤销一次恢复」的内部委托（undoRollback → 这里）。
    func rollbackVersion(fileID: UUID, versionID: String, isUndo: Bool = false) async -> RollbackOutcome {
        let outcome = await performRollback(fileID: fileID, versionID: versionID)
        // 撤销路径内部也走本方法：同一事件出口，文案由 isUndo 区分（已恢复 / 已撤销）。
        let fileHint: String? = (try? await SyncStore.perform(store.newBackgroundContext()) { ctx in
            try SyncStore.fileItem(id: fileID, in: ctx)?.name
        }) ?? nil
        switch outcome {
        case .ok:
            eventSink?(.restoreFinished(successful: true, isUndo: isUndo,
                                        fileHint: fileHint, errorText: nil))
        case .versionMissing(let e):
            eventSink?(.restoreFinished(successful: false, isUndo: isUndo,
                                        fileHint: fileHint,
                                        errorText: "\(e.what)。\(e.next)"))
        case .failed(let e):
            eventSink?(.restoreFinished(successful: false, isUndo: isUndo,
                                        fileHint: fileHint,
                                        errorText: "\(e.what)。\(e.next)"))
        }
        return outcome
    }

    /// rollbackVersion 的原有主体（P1-2.4 拆出：外层包一层事件发射，逻辑不变）。
    private func performRollback(fileID: UUID, versionID: String) async -> RollbackOutcome {
        guard api.config != nil, api.tokenProvider?() != nil else {
            return .failed(RestoreError(what: "尚未连接服务器",
                                        impact: "版本没有变化，本地文件不受影响",
                                        next: "请先连接服务器，再重新恢复"))
        }
        let ctx = store.newBackgroundContext()
        let location = (try? await SyncStore.perform(ctx) { ctx in
            (try SyncStore.fileLocation(fileID: fileID, in: ctx),
             try SyncStore.syncState(forFileID: fileID, in: ctx)?.remoteObjectID)
        }) ?? (nil, nil)
        guard let info = location.0, let objectID = location.1 else {
            return .failed(RestoreError(what: "找不到这份文件的本地记录",
                                        impact: "版本没有变化，本地文件不受影响",
                                        next: "请刷新列表后重试"))
        }
        do {
            let resp = try await api.requestJSON(RollbackRequest(versionID: versionID),
                                                 expect: RollbackResponse.self,
                                                 path: APIEndpoints.objectRollback(objectID),
                                                 method: "POST",
                                                 token: true)
            let destination = SyncStore.resolveLocalURL(info.relativePath)
            let result = try await TransferCoordinator.download(objectID: resp.object.id,
                                                                to: destination,
                                                                api: api,
                                                                onProgress: { _ in })
            let wantHash = ContentHasher.normalized(resp.object.contentHash)
            guard ContentHasher.normalized(result.hash) == wantHash else {
                return .failed(RestoreError(what: "恢复后的内容校验不一致",
                                            impact: "本地文件未替换，仍是恢复前的内容",
                                            next: "可重新点一次「恢复」；反复出现请导出诊断日志反馈"))
            }
            guard result.size == resp.object.size else {
                return .failed(RestoreError(what: "恢复后的大小与服务器不一致",
                                            impact: "本地文件未替换，仍是恢复前的内容",
                                            next: "可重新点一次「恢复」；反复出现请导出诊断日志反馈"))
            }
            try await SyncStore.perform(ctx) { ctx in
                try SyncStore.commitRollbackSuccess(fileID: fileID,
                                                    objectID: resp.object.id,
                                                    currentVersionId: resp.object.currentVersionId,
                                                    contentHash: resp.object.contentHash,
                                                    size: resp.object.size,
                                                    in: ctx)
            }
            await syncIfNeeded()
            return .ok(previousVersionID: resp.previousVersionID)
        } catch APIClientError.http(let err, 404) {
            return .versionMissing(RestoreError(what: "该时间点已超出保留范围，服务器上已取不回",
                                                impact: "版本没有变化，本地文件不受影响",
                                                next: "请在版本列表里另选一个仍显示的时间点"))
        } catch {
            return .failed(RestoreError(what: describe(error: error, statusCode: nil),
                                        impact: "版本没有变化，本地文件不受影响",
                                        next: "请检查网络或服务器状态后重试"))
        }
    }

    /// 撤销一次恢复：回滚到 previous_version_id（契约 §4.4.2 第 7 条，服务端对恢复前
    /// 检查点固定 7 天，撤销总是可达；客户端窗口 30 分钟由 UI 控制入口）。
    /// overridingNewWrites=false 时先核对当前版本：恢复之后若有新存档写入
    /// （current_version_id 变化），返回 .newWrites，由 UI 二次确认后传 true 重试。
    func undoRollback(fileID: UUID,
                      previousVersionID: String,
                      expectedCurrentVersionID: String?,
                      overridingNewWrites: Bool) async -> UndoOutcome {
        if !overridingNewWrites, let expected = expectedCurrentVersionID {
            let versions = await fetchVersions(fileID: fileID)
            if case .loaded(let history) = versions,
               let current = history.currentVersionID, current != expected {
                return .newWrites
            }
        }
        let result = await rollbackVersion(fileID: fileID, versionID: previousVersionID, isUndo: true)
        switch result {
        case .ok: return .ok
        case .versionMissing(let e): return .versionMissing(e)
        case .failed(let e): return .failed(e)
        }
    }

    /// 设备 ID → 显示名（版本时间线「来自 设备名」用）；失败返回空表，UI 回退类型文案。
    func deviceNameMap() async -> [String: String] {
        guard api.config != nil, api.tokenProvider?() != nil else { return [:] }
        do {
            let resp = try await api.requestJSON(expect: DevicesResponse.self,
                                                 path: APIEndpoints.devices,
                                                 method: "GET",
                                                 token: true)
            var map: [String: String] = [:]
            for device in resp.devices where !device.revoked {
                map[device.id] = device.displayName
            }
            return map
        } catch {
            return [:]
        }
    }

    // MARK: - 远程恢复指令（P1-2.3；契约 §4.5 设备指令队列）
    //
    // 手机是「保险箱遥控器」：发起恢复指令、轮询状态；执行在目标 PC（P1-2.2）。
    // 服务端不做推送——App 前台 5 秒轮询 GET /commands/{id}，退后台即停
    // （诚实边界，间隔见 RemoteRestore.pollIntervalSeconds）。
    // 用户可见文案经 RemoteRestore / ErrorText 映射术语表词汇，不透出内部字面量。

    /// 发起「恢复到 PC」的结果：受理（queued 视图）/ 失败（三要素一体文案）。
    enum CommandPostOutcome {
        case accepted(CommandView)
        case failed(String)
    }

    /// 设备列表拉取结果（设备选择页；failed 携带人话文案）。
    enum DevicesOutcome {
        case loaded([DeviceView])
        case failed(String)
    }

    /// 本机发起、仍在进行中的恢复指令（同步中心任务卡数据源；role=source）。
    struct InFlightCommand: Identifiable {
        /// 指令 id（指令视图唯一键）。
        let id: String
        let command: CommandView
        /// 本地文件行（点击任务卡回跳文件详情用）；对象不在本地时为 nil。
        let fileID: UUID?
        let fileName: String?
        /// 目标设备显示名（deviceNameMap 解析不出时为 nil，UI 不露设备 ID）。
        let targetDeviceName: String?
    }

    /// 可发起「恢复到 PC」的设备候选：GET /devices 经 RemoteRestore.restorableTargets
    /// 过滤（剔除已撤销、iOS、本机同名兜底），最近活跃倒序；不承诺在线态。
    func fetchRestorableTargets() async -> DevicesOutcome {
        guard api.config != nil, api.tokenProvider?() != nil else {
            return .failed("尚未连接服务器。请先连接服务器，再发起恢复。")
        }
        do {
            let resp = try await api.requestJSON(expect: DevicesResponse.self,
                                                 path: APIEndpoints.devices,
                                                 method: "GET",
                                                 token: true)
            return .loaded(RemoteRestore.restorableTargets(from: resp.devices,
                                                           selfDeviceName: SessionStore.deviceName()))
        } catch let error as APIClientError {
            return .failed(ErrorText.forConnectionError(error))
        } catch {
            return .failed("设备列表获取失败。请检查网络或服务器状态后重试。")
        }
    }

    /// 发起「恢复到 PC」：POST /commands（契约 §4.5.3；source 取令牌设备，
    /// 不在请求体自报）。创建期错误码（target_device_revoked / target_not_capable /
    /// invalid_payload / object_in_recycle_bin / version_pruned / not_found 等）
    /// 走 ErrorText.forCode 三要素文案；受理成功返回 queued 指令视图。
    func postCommand(targetDeviceID: String, objectID: String, versionID: String) async -> CommandPostOutcome {
        guard api.config != nil, api.tokenProvider?() != nil else {
            return .failed("尚未连接服务器。恢复没有发起，任何内容都没有变化。请先连接服务器，再重新发起。")
        }
        let body = CommandCreateRequest(targetDeviceID: targetDeviceID,
                                        type: CommandType.restoreRequest,
                                        payload: CommandPayload(objectID: objectID, versionID: versionID))
        do {
            let view = try await api.requestJSON(body,
                                                 expect: CommandView.self,
                                                 path: APIEndpoints.commands,
                                                 method: "POST",
                                                 token: true)
            return .accepted(view)
        } catch let error as APIClientError {
            return .failed(ErrorText.forConnectionError(error))
        } catch {
            return .failed("恢复没有发起，任何内容都没有变化。请检查网络或服务器状态后重试。")
        }
    }

    /// 拉取单条指令详情（契约 §4.5.5；前台 5 秒轮询用）。
    /// 失败返回 nil：轮询方保持上次状态、下轮重试，不中断轮询循环。
    func fetchCommand(id: String) async -> CommandView? {
        guard api.config != nil, api.tokenProvider?() != nil else { return nil }
        return try? await api.requestJSON(expect: CommandView.self,
                                          path: APIEndpoints.command(id),
                                          method: "GET",
                                          token: true)
    }

    /// 按角色拉取指令页（契约 §4.5.4 role=target；since 是非负整数 seq 游标，
    /// 翻页用本批最后一条的 seq）。本机是遥控器、v1 不会被指派执行（服务端拒绝
    /// iOS 目标），该方法按契约对齐提供；本机发起的进行中指令见 fetchInFlightCommands()。
    /// 失败返回 nil（调用方下轮重试）。
    func fetchTargetCommands(since: Int64 = 0, limit: Int = 100) async -> CommandsResponse? {
        guard api.config != nil, api.tokenProvider?() != nil else { return nil }
        return try? await api.requestJSON(expect: CommandsResponse.self,
                                          path: "\(APIEndpoints.commands)?role=target&since=\(since)&limit=\(limit)",
                                          method: "GET",
                                          token: true)
    }

    /// 本机发起、仍在进行中的恢复指令（同步中心「进行中的恢复」任务卡数据源）。
    /// seq 在创建时固定、不随状态迁移推进，游标拉不到旧指令的状态变化，
    /// 因此从 since=0 整页拉全量再过滤 queued / running（指令为手动发起的低频
    /// 动作，个人自建量级可接受；服务端 24 小时过期惰性兜底积压）。
    /// fileID / fileName 经本地同步状态反查（点击任务卡回跳文件详情用）；
    /// 对象不在本地时为 nil（仍可看状态，不可回跳）。
    func fetchInFlightCommands() async -> [InFlightCommand] {
        guard api.config != nil, api.tokenProvider?() != nil else { return [] }
        var since: Int64 = 0
        var collected: [CommandView] = []
        var guardCounter = 0
        while guardCounter < 100 { // 护栏：最多 100 页 × 100 条
            guardCounter += 1
            guard let page = try? await api.requestJSON(
                expect: CommandsResponse.self,
                path: "\(APIEndpoints.commands)?role=source&since=\(since)&limit=100",
                method: "GET",
                token: true) else {
                break // 网络失败：返回已收集部分，下次刷新继续
            }
            for cmd in page.commands where cmd.status == "queued" || cmd.status == "running" {
                collected.append(cmd)
            }
            since = page.commands.last?.seq ?? since
            if page.commands.isEmpty || since >= page.latestSeq { break }
        }
        guard !collected.isEmpty else { return [] }

        let ctx = store.newBackgroundContext()
        let resolved = (try? await SyncStore.perform(ctx) { ctx -> [String: (UUID, String)] in
            var map: [String: (UUID, String)] = [:]
            for cmd in collected {
                if let state = try SyncStore.syncState(byRemoteObjectID: cmd.payload.objectID, in: ctx),
                   let file = try SyncStore.fileItem(id: state.fileID, in: ctx) {
                    map[cmd.id] = (file.id, file.name ?? "")
                }
            }
            return map
        }) ?? [:]
        let deviceNames = await deviceNameMap()
        return collected
            .sorted { $0.createdAt > $1.createdAt } // 新发起的在前
            .map { cmd in
                InFlightCommand(id: cmd.id,
                                command: cmd,
                                fileID: resolved[cmd.id]?.0,
                                fileName: resolved[cmd.id]?.1,
                                targetDeviceName: deviceNames[cmd.targetDeviceID])
            }
    }

    // MARK: - 单档导出（P1-2.3）

    /// 导出结果：文件就绪（供分享面板使用）/ 失败（三要素一体文案）。
    enum ExportOutcome {
        case file(URL)
        case failed(String)
    }

    /// 把云端当前内容下载到 UI 提供的临时位置（临时目录内；分享结束由 UI 清理），
    /// 供系统分享面板使用。经 TransferCoordinator.download：流式写临时文件、
    /// X-Content-SHA256 校验、原子落位——校验失败不留半截内容（取消/失败时
    /// UI 负责清理临时目录，不残留半文件）。
    func exportObject(fileID: UUID,
                      to destination: URL,
                      onProgress: @escaping (Int64) -> Void) async -> ExportOutcome {
        guard api.config != nil, api.tokenProvider?() != nil else {
            return .failed("尚未连接服务器。导出没有开始，本地文件不受影响。请先连接服务器，再导出。")
        }
        let ctx = store.newBackgroundContext()
        let objectID: String? = (try? await SyncStore.perform(ctx) { ctx in
            try SyncStore.syncState(forFileID: fileID, in: ctx)?.remoteObjectID
        }) ?? nil
        guard let objectID = objectID else {
            return .failed("该文件尚未上传到服务器，没有可导出的云端内容。本地文件不受影响。")
        }
        do {
            _ = try await TransferCoordinator.download(objectID: objectID,
                                                       to: destination,
                                                       api: api,
                                                       onProgress: onProgress)
            return .file(destination)
        } catch let error as APIClientError {
            return .failed(ErrorText.forConnectionError(error))
        } catch TransferError.downloadHashMismatch {
            return .failed("下载内容校验失败，导出已取消。临时文件已清理，原文件不受影响。请重试。")
        } catch is CancellationError {
            return .failed("导出已取消。临时文件已清理，原文件不受影响。")
        } catch {
            return .failed("导出失败。临时文件已清理，原文件不受影响。请重试。")
        }
    }

    /// 重命名/移动的结果：本地一定已生效；warning 只描述服务器侧尚未对齐的情况。
    struct MutationOutcome {
        let warning: String?
        static let ok = MutationOutcome(warning: nil)
    }

    /// 重命名文件：盘上改名 → 元数据更新 → 已同步对象排队重传（服务端按新路径落库）。
    func renameItem(fileID: UUID, to newName: String) async throws -> MutationOutcome {
        let name = try Self.validatedName(newName)
        let ctx = store.newBackgroundContext()
        let snapshot = try await SyncStore.perform(ctx) { ctx in
            try SyncStore.fileLocation(fileID: fileID, in: ctx)
        }
        guard let info = snapshot else { throw FileMutationError.itemMissing }
        guard info.name != name else { return .ok }

        let oldURL = SyncStore.resolveLocalURL(info.relativePath)
        let newURL = oldURL.deletingLastPathComponent().appendingPathComponent(name)
        if info.isPresentLocally, FileManager.default.fileExists(atPath: oldURL.path) {
            if FileManager.default.fileExists(atPath: newURL.path) { throw FileMutationError.nameTaken }
            do {
                _ = try LocalStorageManager.renameItem(at: oldURL, to: name)
            } catch {
                throw FileMutationError.fileOperation(error.localizedDescription)
            }
        }

        let parentRelative = (info.relativePath as NSString).deletingLastPathComponent
        let newRelative = parentRelative.isEmpty ? name : "\(parentRelative)/\(name)"
        try await SyncStore.perform(ctx) { ctx in
            try SyncStore.applyFileRelocation(fileID: fileID,
                                              name: name,
                                              relativePath: newRelative,
                                              // 改名不动目录归属：必须回填原 folderID（传 nil 会被当成
                                              // 「移到根目录」，写进一个不属于任何目录的占位 id）。
                                              folderID: info.folderID,
                                              in: ctx)
        }
        return await alignFileRemoteAfterRelocation(fileID: fileID,
                                                    hadRemoteObject: info.remoteObjectID != nil,
                                                    action: "改名")
    }

    /// 移动文件到另一个文件夹；toFolderID 传 nil = 移到根目录（不归属任何目录行）。
    func moveItem(fileID: UUID, toFolderID: UUID?) async throws -> MutationOutcome {
        let ctx = store.newBackgroundContext()
        let payload = try await SyncStore.perform(ctx) { ctx -> (FileLocationSnapshot?, FolderLocationSnapshot?) in
            (try SyncStore.fileLocation(fileID: fileID, in: ctx),
             try toFolderID.flatMap { try SyncStore.folderLocation(folderID: $0, in: ctx) })
        }
        guard let info = payload.0 else { throw FileMutationError.itemMissing }
        var target: FolderLocationSnapshot?
        if let toFolderID = toFolderID {
            guard let found = payload.1 else { throw FileMutationError.folderMissing }
            guard found.id != info.folderID else { return .ok }
            target = found
        } else if info.relativePath == info.name {
            return .ok // 本来就在根级（无目录归属，路径就是文件名）
        }

        let sourceURL = SyncStore.resolveLocalURL(info.relativePath)
        let targetDir = target.map { SyncStore.resolveLocalURL($0.logicalPath) } ?? SyncStore.rootLocalURL
        if info.isPresentLocally, FileManager.default.fileExists(atPath: sourceURL.path) {
            let destURL = targetDir.appendingPathComponent(info.name)
            if FileManager.default.fileExists(atPath: destURL.path) { throw FileMutationError.nameTaken }
            do {
                try FileManager.default.createDirectory(at: targetDir, withIntermediateDirectories: true)
                try LocalStorageManager.moveItem(at: sourceURL, to: destURL)
            } catch {
                throw FileMutationError.fileOperation(error.localizedDescription)
            }
        }

        let base = target.map { SyncStore.relativePath(forLogicalPath: $0.logicalPath) } ?? ""
        let newRelative = base.isEmpty ? info.name : "\(base)/\(info.name)"
        try await SyncStore.perform(ctx) { ctx in
            try SyncStore.applyFileRelocation(fileID: fileID,
                                              name: info.name,
                                              relativePath: newRelative,
                                              folderID: target?.id,
                                              in: ctx)
        }
        guard info.remoteObjectID != nil else { return .ok }
        guard let target = target else {
            return MutationOutcome(warning: "已在本机移动到根目录。根目录不在同步范围内，服务器上的原对象仍留在原文件夹。")
        }
        guard target.syncEnabled, target.remoteFolderID != nil else {
            return MutationOutcome(warning: "已在本机移动。目标文件夹未启用同步，服务器上的原对象仍留在旧位置。")
        }
        _ = try? await SyncStore.perform(ctx) { ctx in
            try SyncStore.scheduleReuploadAfterRelocation(fileID: fileID, in: ctx)
        }
        syncNow()
        return .ok
    }

    /// 重命名文件夹：盘上改名 → 自身与子树路径重写 → 远端目录树尽力推送。
    func renameFolder(folderID: UUID, to newName: String) async throws -> MutationOutcome {
        let name = try Self.validatedName(newName)
        let ctx = store.newBackgroundContext()
        let snapshot = try await SyncStore.perform(ctx) { ctx in
            try SyncStore.folderLocation(folderID: folderID, in: ctx)
        }
        guard let folder = snapshot else { throw FileMutationError.folderMissing }
        guard folder.name != name else { return .ok }

        let oldURL = SyncStore.resolveLocalURL(folder.logicalPath)
        let newURL = oldURL.deletingLastPathComponent().appendingPathComponent(name, isDirectory: true)
        if FileManager.default.fileExists(atPath: oldURL.path) {
            if FileManager.default.fileExists(atPath: newURL.path) { throw FileMutationError.nameTaken }
            do {
                _ = try LocalStorageManager.renameItem(at: oldURL, to: name)
            } catch {
                throw FileMutationError.fileOperation(error.localizedDescription)
            }
        }

        let parentLogical = (folder.logicalPath as NSString).deletingLastPathComponent
        let parentPrefix = parentLogical == "/" ? "" : parentLogical
        let newLogical = Self.childLogicalPath(parent: parentPrefix, name: name)
        try await SyncStore.perform(ctx) { ctx in
            try SyncStore.applyFolderRelocation(folderID: folderID,
                                                newName: name,
                                                newParentID: folder.parentLocalID,
                                                newLogicalPath: newLogical,
                                                in: ctx)
        }
        return await alignFolderRemoteAfterRelocation(folderID: folderID,
                                                      hadRemoteFolder: folder.remoteFolderID != nil,
                                                      action: "改名")
    }

    /// 移动文件夹（连同子树）：防环校验 → 盘上移动 → 子树路径重写 → 远端尽力推送。
    /// toParentID 传 nil = 移到根目录（目录行 parentID = nil，路径为顶层名字）。
    func moveFolder(folderID: UUID, toParentID: UUID?) async throws -> MutationOutcome {
        let tree = await fetchFolderTree()
        guard let folder = tree.first(where: { $0.localID == folderID }) else {
            throw FileMutationError.folderMissing
        }
        let parent: FolderSnapshot?
        if let toParentID = toParentID {
            guard let found = tree.first(where: { $0.localID == toParentID }) else {
                throw FileMutationError.folderMissing
            }
            guard found.localID != folder.localID else { throw FileMutationError.invalidTarget }
            // 目标不能落在自己的子树里：沿目标父链上溯，碰到自己就说明是「移动到自己下面」。
            var cursor: FolderSnapshot? = found
            var guardCounter = 0
            while let current = cursor {
                if current.localID == folder.localID { throw FileMutationError.invalidTarget }
                cursor = current.parentLocalID.flatMap { id in tree.first(where: { $0.localID == id }) }
                guardCounter += 1
                if guardCounter > tree.count + 1 { break }
            }
            parent = found
        } else {
            guard folder.parentLocalID != nil else { return .ok } // 已经是顶层目录
            parent = nil
        }
        let newLogical = parent.map { Self.childLogicalPath(parent: $0.logicalPath, name: folder.name) } ?? folder.name
        guard newLogical != folder.logicalPath else { return .ok } // 已在该父目录下

        let sourceURL = SyncStore.resolveLocalURL(folder.logicalPath)
        let targetParentURL = parent.map { SyncStore.resolveLocalURL($0.logicalPath) } ?? SyncStore.rootLocalURL
        let destURL = targetParentURL.appendingPathComponent(folder.name, isDirectory: true)
        if FileManager.default.fileExists(atPath: sourceURL.path) {
            if FileManager.default.fileExists(atPath: destURL.path) { throw FileMutationError.nameTaken }
            do {
                try FileManager.default.createDirectory(at: targetParentURL, withIntermediateDirectories: true)
                try LocalStorageManager.moveItem(at: sourceURL, to: destURL)
            } catch {
                throw FileMutationError.fileOperation(error.localizedDescription)
            }
        }

        let ctx = store.newBackgroundContext()
        try await SyncStore.perform(ctx) { ctx in
            try SyncStore.applyFolderRelocation(folderID: folderID,
                                                newName: folder.name,
                                                newParentID: parent?.localID,
                                                newLogicalPath: newLogical,
                                                in: ctx)
        }
        return await alignFolderRemoteAfterRelocation(folderID: folderID,
                                                      hadRemoteFolder: folder.remoteID != nil,
                                                      action: "移动")
    }

    /// 文件改名/移动后的服务器对齐：已同步对象排队重传（服务端只认上传落库的新路径）。
    private func alignFileRemoteAfterRelocation(fileID: UUID,
                                                hadRemoteObject: Bool,
                                                action: String) async -> MutationOutcome {
        guard hadRemoteObject else { return .ok }
        let ctx = store.newBackgroundContext()
        let scheduled = (try? await SyncStore.perform(ctx) { ctx in
            try SyncStore.scheduleReuploadAfterRelocation(fileID: fileID, in: ctx)
        }) ?? false
        if scheduled {
            syncNow()
            return .ok
        }
        return MutationOutcome(warning: "已在本机\(action)。该文件所在文件夹未启用同步，服务器上的旧位置不会自动更新。")
    }

    /// 目录改名/移动后的服务器对齐：父级先于子级 PUT /api/v1/folders/{id}。
    private func alignFolderRemoteAfterRelocation(folderID: UUID,
                                                  hadRemoteFolder: Bool,
                                                  action: String) async -> MutationOutcome {
        guard hadRemoteFolder else { return .ok }
        let pushed = await pushFolderSubtree(folderID: folderID)
        if pushed {
            syncNow()
            return .ok
        }
        return MutationOutcome(warning: "已在本地\(action)。服务器暂未更新这个目录的位置，连接服务器后可再触发一次同步。")
    }

    /// 把目录子树位置推给服务端（有远端 id 的目录逐个 PUT；父先子后）。
    private func pushFolderSubtree(folderID: UUID) async -> Bool {
        guard api.config != nil, api.tokenProvider?() != nil else { return false }
        let ctx = store.newBackgroundContext()
        let folders = (try? await SyncStore.perform(ctx) { ctx in
            try SyncStore.folderSubtreeLocations(folderID: folderID, in: ctx)
        }) ?? []
        var allOK = true
        for folder in folders {
            guard let remoteID = folder.remoteFolderID else { continue }
            let ok = await pushFolderLocation(remoteID: remoteID,
                                              name: folder.name,
                                              logicalPath: folder.logicalPath,
                                              parentRemoteID: folder.remoteParentID)
            if !ok { allOK = false }
        }
        return allOK
    }

    private func pushFolderLocation(remoteID: String,
                                    name: String,
                                    logicalPath: String,
                                    parentRemoteID: String?) async -> Bool {
        guard api.config != nil, api.tokenProvider?() != nil else { return false }
        do {
            _ = try await api.requestJSON(FolderPutRequest(logicalPath: logicalPath,
                                                           name: name,
                                                           parentId: parentRemoteID,
                                                           syncMode: nil),
                                          expect: FolderPutResponse.self,
                                          path: APIEndpoints.folder(remoteID),
                                          method: "PUT",
                                          token: true)
            return true
        } catch {
            return false
        }
    }

    /// 名称校验（空名/路径分隔符/相对路径特殊名一律拒绝，先于任何盘上操作）。
    private static func validatedName(_ raw: String) throws -> String {
        let name = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !name.isEmpty else { throw FileMutationError.emptyName }
        guard !name.contains("/"),
              !name.contains(":"),
              name != ".",
              name != ".." else {
            throw FileMutationError.invalidName
        }
        return name
    }

    private static func childLogicalPath(parent: String, name: String) -> String {
        var prefix = parent
        while prefix.hasSuffix("/") { prefix.removeLast() }
        return prefix + "/" + name
    }

    /// 导入文件（B5 sheet）：拷入本地根 + 建元数据行（三态由所在目录决定，
    /// 上传任务由引擎下轮扫描生成——不在 UI 里直接发请求）。
    /// folderLocalID 传 nil = 根级导入（B1 根页兜底来源；与 fetchRootItems 口径一致）。
    func importFile(at sourceURL: URL, into folderLocalID: UUID?) async -> Bool {
        let ctx = store.newBackgroundContext()
        do {
            return try await SyncStore.perform(ctx) { ctx in
                let folder = try folderLocalID.flatMap { try SyncStore.folder(id: $0, in: ctx) }
                let item = try SyncStore.importLocalFile(at: sourceURL,
                                                         folder: folder,
                                                         in: ctx)
                _ = item
                return true
            }
        } catch {
            return false
        }
    }

    /// 导入一个文件夹树：逐目录登记元数据、逐文件进入现有上传队列。
    func importFolder(at sourceURL: URL, into folderLocalID: UUID?) async throws {
        let rootAccess = sourceURL.startAccessingSecurityScopedResource()
        defer { if rootAccess { sourceURL.stopAccessingSecurityScopedResource() } }
        let rootName = sourceURL.lastPathComponent
        let rootCtx = store.newBackgroundContext()
        let rootFolder = try await SyncStore.perform(rootCtx) { ctx -> UUID in
            let parent = try folderLocalID.flatMap { try SyncStore.folder(id: $0, in: ctx) }
            let parentPath = parent?.logicalPath ?? ""
            let path = parentPath.isEmpty ? rootName : "\(parentPath)/\(rootName)"
            return try SyncStore.ensureLocalFolder(named: rootName, logicalPath: path, parent: parent, in: ctx).id
        }
        guard let enumerator = FileManager.default.enumerator(at: sourceURL, includingPropertiesForKeys: [.isDirectoryKey, .isRegularFileKey, .isHiddenKey]) else {
            throw CocoaError(.fileReadUnknown)
        }
        for case let url as URL in enumerator {
            let values = try url.resourceValues(forKeys: [.isDirectoryKey, .isRegularFileKey, .isHiddenKey])
            if values.isHidden == true { continue }
            let relative = String(url.path.dropFirst(sourceURL.path.count)).trimmingCharacters(in: CharacterSet(charactersIn: "/"))
            guard !relative.isEmpty else { continue }
            let parts = relative.split(separator: "/").map(String.init)
            var parentID = rootFolder
            var path = rootName
            if parts.count > 1 {
                for part in parts.dropLast() {
                    path += "/" + part
                    let ctx = store.newBackgroundContext()
                    parentID = try await SyncStore.perform(ctx) { c in
                        let p = try SyncStore.folder(id: parentID, in: c)
                        return try SyncStore.ensureLocalFolder(named: part, logicalPath: path, parent: p, in: c).id
                    }
                }
            }
            if values.isDirectory == true {
                path += "/" + parts.last!
                let ctx = store.newBackgroundContext()
                _ = try await SyncStore.perform(ctx) { c in
                    try SyncStore.ensureLocalFolder(named: parts.last!, logicalPath: path, parent: SyncStore.folder(id: parentID, in: c), in: c)
                }
            } else if values.isRegularFile == true {
                let access = url.startAccessingSecurityScopedResource()
                defer { if access { url.stopAccessingSecurityScopedResource() } }
                let ctx = store.newBackgroundContext()
                try await SyncStore.perform(ctx) { c in
                    guard let parent = try SyncStore.folder(id: parentID, in: c) else { throw SyncStoreError.entityMissing }
                    _ = try SyncStore.importLocalFile(at: url, folder: parent, in: c)
                }
            }
        }
        await syncIfNeeded()
    }

    /// 文件夹三态保存（B3）：写库 + 整树有效值重算（复用 #18 recomputeSyncEnabled，
    /// UI 不重写推导——qaChecklist ③）。
    func saveFolderSyncMode(folderLocalID: UUID, mode: FolderSyncMode) async -> Bool {
        let ctx = store.newBackgroundContext()
        do {
            try await SyncStore.perform(ctx) { ctx in
                try SyncStore.setFolderSyncMode(folderID: folderLocalID,
                                                mode: mode.rawValue,
                                                in: ctx)
            }
            return true
        } catch {
            return false
        }
    }

    /// 创建本地文件夹元数据，使文件页树与沙盒目录保持一致。
    func createLocalFolder(named name: String, parentLocalID: UUID?) async -> Bool {
        let ctx = store.newBackgroundContext()
        do {
            try await SyncStore.perform(ctx) { ctx in
                let parent = try parentLocalID.flatMap { try SyncStore.folder(id: $0, in: ctx) }
                let parentPath = parent?.logicalPath ?? ""
                let logicalPath = parentPath.isEmpty ? name : "\(parentPath)/\(name)"
                _ = try SyncStore.ensureLocalFolder(named: name,
                                                    logicalPath: logicalPath,
                                                    parent: parent,
                                                    in: ctx)
            }
            return true
        } catch {
            return false
        }
    }

    /// 诊断摘要（E5 关于与诊断）：版本/连接状态/游标进度/最近错误。
    /// ui-spec §9 E5 冻结口径：不含文件名或文件内容。
    func diagnosticSummary() async -> String {
        var lines: [String] = []
        let info = Bundle.main.infoDictionary
        let v = info?["CFBundleShortVersionString"] as? String ?? "—"
        let b = info?["CFBundleVersion"] as? String ?? "—"
        lines.append("App 版本：\(v)（构建 \(b)）")
        if let baseURL = api.config?.baseURL {
            lines.append("服务器：已配置（\(baseURL.absoluteString)）")
            let paired = SessionStore.isPaired()
            lines.append("配对状态：\(paired ? "已配对" : "未完成配对")")
        } else {
            lines.append("服务器：未连接")
        }
        lines.append("连接有效性：\(needsReauthentication ? "令牌已失效，需要重新配对" : "正常")")
        if let err = lastSyncError, !err.isEmpty {
            lines.append("最近一次同步错误：\(err)")
        } else {
            lines.append("最近一次同步错误：无")
        }
        // 游标进度（只读，不触发网络）。
        let ctx = store.newBackgroundContext()
        let cursor = (try? await SyncStore.perform(ctx) { ctx in
            try SyncStore.loadCursorState(in: ctx)
        }) ?? nil
        if let (lastSeq, latestSeq) = cursor {
            lines.append("增量游标：已应用到第 \(lastSeq) 条 / 服务器最新第 \(latestSeq) 条")
        } else {
            lines.append("增量游标：不可用")
        }
        return lines.joined(separator: "\n")
    }
}

// MARK: - 通知

extension Notification.Name {
    /// 每轮同步结束（成功 / 失败 / 跳过）后广播一次：列表页据此重算状态徽标与顶部提示。
    /// 用通知而非 SwiftUI 观察态，避免在 Domain 层引入 UI 框架依赖。
    static let archiveSyncSyncCycleFinished = Notification.Name("archiveSync.syncCycleFinished")
}
