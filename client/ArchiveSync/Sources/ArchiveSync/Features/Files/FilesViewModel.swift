//
//  FilesViewModel.swift
//  ArchiveSync
//
//  Task #19：文件 Tab（B1 列表 / B2 详情 / B3 文件夹设置 / B5 导入）状态。
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）：验收口径为结构审查 + 契约一致性 + 静态自查，
//  Mac + Xcode 编译属后续真机收口，不在本卡范围。
//
//  依据（grep 权威源码留痕）：
//  - 数据源 = SyncEngine 只读快照面（#19 增补，不改 #18 已验收方法语义）。
//  - 三态推导只调 EffectiveSyncEnabled.resolve（白砚预审口径③；VM 不重写）。
//  - 删除 = moveItemToTrash（回收站 30 天，无阻断确认 + toast 撤销——ui-spec §8.1）。
//  - 导入 = importFile（按所在文件夹三态决定是否生成上传任务——ui-spec §5.4）。
//

import SwiftUI

@MainActor
final class FilesViewModel: ObservableObject {

    // MARK: 发布状态
    /// 当前浏览的文件夹（nil = 根）。
    @Published var currentFolder: SyncEngine.FolderSnapshot?
    /// 当前文件夹的子文件夹（快照）。
    @Published var subfolders: [SyncEngine.FolderSnapshot] = []
    /// 当前文件夹内的文件（B1 行）。
    @Published var items: [SyncEngine.ItemSnapshot] = []
    /// 页面四态提示（§5.3：本地元数据即时渲染；错误不清空列表——P1）。
    @Published var notice: String?
    /// 导入 sheet（B5）。
    @Published var showImporter = false
    @Published var showCreateFolder = false
    @Published var newFolderName = ""
    /// 删除 toast（§8.1：「已移入回收站，30 天内可恢复」+ 撤销）。
    @Published var trashToast: SyncEngine.ItemSnapshot?
    /// 文件夹设置 sheet（B3）。
    @Published var folderSettingsTarget: SyncEngine.FolderSnapshot?
    /// 重命名弹窗（文件或文件夹；nil = 不展示）。
    @Published var renameTarget: RenameTarget?
    @Published var showRename = false
    @Published var renameText = ""
    /// 移动目标选择 sheet（文件或文件夹；nil = 不展示）。
    @Published var moveTarget: MoveTarget?
    /// 面包屑路径（B1 §5.2）：由 VM 在每次 load 后重算，
    /// 避免用面包屑回跳/目录改名后面包屑仍停在旧路径。
    @Published var breadcrumbChain: [SyncEngine.FolderSnapshot] = []

    /// 重命名对象（文件或文件夹同一入口）。
    enum RenameTarget {
        case file(SyncEngine.ItemSnapshot)
        case folder(SyncEngine.FolderSnapshot)

        var name: String {
            switch self {
            case .file(let item): return item.name
            case .folder(let folder): return folder.name
            }
        }
    }

    /// 移动对象（sheet(item:) 需要 Identifiable）。
    enum MoveTarget: Identifiable {
        case file(SyncEngine.ItemSnapshot)
        case folder(SyncEngine.FolderSnapshot)

        var id: UUID {
            switch self {
            case .file(let item): return item.localID
            case .folder(let folder): return folder.localID
            }
        }

        var name: String {
            switch self {
            case .file(let item): return item.name
            case .folder(let folder): return folder.name
            }
        }
    }

    private let engine: SyncEngine
    /// 同步结束通知（本地仍显示旧徽标 = 用户以为没同步，故同步结束即重算一次）。
    private var syncObserver: NSObjectProtocol?

    init(engine: SyncEngine = .shared) {
        self.engine = engine
        syncObserver = NotificationCenter.default.addObserver(
            forName: .archiveSyncSyncCycleFinished,
            object: nil,
            queue: .main
        ) { [weak self] _ in
            Task { @MainActor [weak self] in
                await self?.refreshAfterSyncCycle()
            }
        }
    }

    deinit {
        if let syncObserver = syncObserver {
            NotificationCenter.default.removeObserver(syncObserver)
        }
    }

    /// 同步结束后的静默刷新：只重算列表与徽标，不弹提示；
    /// 弹窗进行中（改名/移动）先不动，避免把用户正在操作的界面换掉。
    private func refreshAfterSyncCycle() async {
        guard moveTarget == nil, !showRename, !showCreateFolder else { return }
        await load(folder: currentFolder)
    }

    // MARK: 加载

    /// 进入/刷新某文件夹（nil = 根）。本地元数据即时渲染（本地优先）。
    /// 根页文件 = folderID 不匹配任何目录行的行（materialize 占位/纯本地根级文件）；
    /// 引擎侧 fetchRootItems 用 SyncStore.fileItems(folderID: nil) 过滤（Task #19 增补）。
    func load(folder: SyncEngine.FolderSnapshot?) async {
        let tree = await engine.fetchFolderTree()
        // 目录改名/移动后快照会过期：按 localID 重新取一次，导航标题与路径跟着刷新。
        if let folder = folder {
            currentFolder = tree.first(where: { $0.localID == folder.localID }) ?? folder
        } else {
            currentFolder = nil
        }
        subfolders = tree.filter { $0.parentLocalID == currentFolder?.localID }
        breadcrumbChain = breadcrumbChain(in: tree, for: currentFolder)
        if let folderID = currentFolder?.localID {
            items = await engine.fetchItems(folderID: folderID, includeDeleted: false)
        } else {
            items = await engine.fetchRootItems()
        }
        await refreshConnectionNotice()
    }

    /// 连接提示（B1 顶部）：未连接/已断开时提示本地可用（P1/P4）。
    private func refreshConnectionNotice() async {
        if !SessionStore.isPaired() {
            notice = "未连接服务器：以下为本地内容，连接服务器后可选择同步。"
        } else if engine.needsReauthentication {
            // 令牌缺失/401 时给出具体原因（「为什么没同步」），而不是笼统的已失效。
            notice = engine.lastSkipReason ?? "连接已失效，需要重新配对。本地功能不受影响。"
        } else if let err = engine.lastSyncError, !err.isEmpty {
            // 同步失败必须可见：否则用户会以为本地内容已经上传（P4）。
            notice = err
        } else {
            notice = nil
        }
    }

    // MARK: 浏览

    /// 顶部路径（B1：可点中间层级回跳——ui-spec §5.2）。
    func breadcrumb() async -> [SyncEngine.FolderSnapshot] {
        let tree = await engine.fetchFolderTree()
        return breadcrumbChain(in: tree, for: currentFolder)
    }

    /// 由已知的目录树推导面包屑（父链上溯）；不触发二次取树。
    private func breadcrumbChain(in tree: [SyncEngine.FolderSnapshot], for folder: SyncEngine.FolderSnapshot?) -> [SyncEngine.FolderSnapshot] {
        guard var folder = folder else { return [] }
        var chain = [folder]
        var guardCount = 0
        while let parent = folder.parentLocalID.flatMap({ id in tree.first(where: { $0.localID == id }) }),
              guardCount < tree.count {
            chain.insert(parent, at: 0)
            folder = parent
            guardCount += 1
        }
        return chain
    }

    // MARK: 操作（§5.4 行操作）

    /// 导入（B5 Files 选择器回调）：按所在文件夹三态决定是否生成上传任务。
    /// importFile 非 throws（失败返回 false）——错误文案按 P4 三要素给「下一步」。
    func importFile(at url: URL) async {
        // nil 表示根目录；SyncEngine.importFile 支持根级文件导入。
        let ok = await engine.importFile(at: url, into: currentFolder?.localID)
        if ok {
            await load(folder: currentFolder)
        } else {
            notice = "导入失败：文件未能拷入本地库，原文件保持原位不受影响。请确认存储空间后重试。"
        }
    }

    /// 递归导入系统 Files 中选中的目录，保留相对目录结构。
    func importFolder(at url: URL) async {
        do {
            try await engine.importFolder(at: url, into: currentFolder?.localID)
            await load(folder: currentFolder)
        } catch {
            notice = "导入文件夹失败：\(error.localizedDescription)"
        }
    }

    /// 删除 → 回收站（无阻断确认；toast + 撤销入口——§8.1）。
    func trashItem(_ item: SyncEngine.ItemSnapshot) async {
        if await engine.moveItemToTrash(fileID: item.localID) {
            trashToast = item
            await load(folder: currentFolder)
        } else {
            notice = "该内容不存在或已移除。请刷新列表后重试。"
        }
    }

    /// toast 上的「撤销」：立即恢复（§8.1 撤销 = 立即 restore）。
    func undoTrash() async {
        guard let item = trashToast else { return }
        _ = await engine.restoreObject(fileID: item.localID)
        trashToast = nil
        await load(folder: currentFolder)
    }

    // MARK: 重命名 / 移动（行操作；盘上与元数据一起改，服务器靠重传对齐）

    func beginRename(item: SyncEngine.ItemSnapshot) {
        renameTarget = .file(item)
        renameText = item.name
        showRename = true
    }

    func beginRename(folder: SyncEngine.FolderSnapshot) {
        renameTarget = .folder(folder)
        renameText = folder.name
        showRename = true
    }

    func cancelRename() {
        renameTarget = nil
        renameText = ""
    }

    /// 提交改名：先让弹窗关闭，再执行；失败时用顶部提示给出下一步。
    func commitRename() async {
        guard let target = renameTarget else { return }
        let name = renameText
        renameTarget = nil
        renameText = ""
        do {
            let outcome: SyncEngine.MutationOutcome
            switch target {
            case .file(let item):
                outcome = try await engine.renameItem(fileID: item.localID, to: name)
            case .folder(let folder):
                outcome = try await engine.renameFolder(folderID: folder.localID, to: name)
            }
            await load(folder: currentFolder)
            notice = outcome.warning
        } catch {
            notice = error.localizedDescription
        }
    }

    func beginMove(item: SyncEngine.ItemSnapshot) {
        moveTarget = .file(item)
    }

    func beginMove(folder: SyncEngine.FolderSnapshot) {
        moveTarget = .folder(folder)
    }

    /// 可用的移动目标：文件可去任意其他文件夹；文件夹不能去自己或自己的子树。
    /// 根目录选项只在当前浏览的是某个文件夹时提供（在根页移动没有意义）。
    struct MoveDestinations {
        let canMoveToRoot: Bool
        let folders: [SyncEngine.FolderSnapshot]
    }

    func moveDestinations() async -> MoveDestinations {
        let tree = await engine.fetchFolderTree()
        let sorted = tree.sorted { $0.logicalPath.localizedStandardCompare($1.logicalPath) == .orderedAscending }
        let canMoveToRoot = currentFolder != nil
        guard let target = moveTarget else { return MoveDestinations(canMoveToRoot: canMoveToRoot, folders: sorted) }
        switch target {
        case .file(let item):
            let folders = sorted.filter { $0.localID != item.folderLocalID }
            return MoveDestinations(canMoveToRoot: canMoveToRoot, folders: folders)
        case .folder(let folder):
            let blocked = descendantIDs(of: folder.localID, in: tree).union([folder.localID])
            // 已在顶层的目录，根目录就是它现在的父目录，不必再给这个选项。
            let folders = sorted.filter { !blocked.contains($0.localID) }
            return MoveDestinations(canMoveToRoot: currentFolder != nil && folder.parentLocalID != nil, folders: folders)
        }
    }

    /// 提交移动；成功即关闭 sheet，失败保留 sheet 并在顶部说明原因。
    func commitMove(to folder: SyncEngine.FolderSnapshot) async {
        await commitMove(folderLocalID: folder.localID)
    }

    /// 移到根目录（不归属任何文件夹）。
    func commitMoveToRoot() async {
        await commitMove(folderLocalID: nil)
    }

    private func commitMove(folderLocalID: UUID?) async {
        guard let target = moveTarget else { return }
        do {
            let outcome: SyncEngine.MutationOutcome
            switch target {
            case .file(let item):
                outcome = try await engine.moveItem(fileID: item.localID, toFolderID: folderLocalID)
            case .folder(let source):
                outcome = try await engine.moveFolder(folderID: source.localID, toParentID: folderLocalID)
            }
            moveTarget = nil
            await load(folder: currentFolder)
            notice = outcome.warning
        } catch {
            notice = error.localizedDescription
        }
    }

    private func descendantIDs(of folderID: UUID, in tree: [SyncEngine.FolderSnapshot]) -> Set<UUID> {
        var ids: Set<UUID> = []
        var changed = true
        var guardCounter = 0
        while changed {
            changed = false
            guardCounter += 1
            if guardCounter > tree.count + 1 { break }
            for f in tree {
                guard let parent = f.parentLocalID else { continue }
                if (parent == folderID || ids.contains(parent)), !ids.contains(f.localID) {
                    ids.insert(f.localID)
                    changed = true
                }
            }
        }
        return ids
    }

    // MARK: 三态（B3）

    /// 新建子文件夹（默认 inherit——ui-spec §4 冻结）。
    func createSubfolder(named name: String) async {
        do {
            let parentURL = currentFolder.map { SyncStore.resolveLocalURL($0.logicalPath) }
            _ = try LocalStorageManager.createFolder(named: name, under: parentURL)
            guard await engine.createLocalFolder(named: name, parentLocalID: currentFolder?.localID) else {
                notice = "文件夹已创建，但列表记录保存失败。请重新进入文件页刷新。"
                return
            }
            await load(folder: currentFolder)
        } catch {
            notice = "新建文件夹失败：\(error.localizedDescription)。"
        }
    }

    /// 保存三态（B3 Menu；引擎侧 recomputeSyncEnabled 整树重算）。
    func saveFolderSyncMode(folder: SyncEngine.FolderSnapshot, mode: FolderSyncMode) async {
        _ = await engine.saveFolderSyncMode(folderLocalID: folder.localID, mode: mode)
        await load(folder: currentFolder)
    }
}
