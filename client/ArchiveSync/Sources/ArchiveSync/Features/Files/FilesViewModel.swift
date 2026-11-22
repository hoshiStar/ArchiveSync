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

    private let engine: SyncEngine

    init(engine: SyncEngine = .shared) {
        self.engine = engine
    }

    // MARK: 加载

    /// 进入/刷新某文件夹（nil = 根）。本地元数据即时渲染（本地优先）。
    /// 根页文件 = folderID 不匹配任何目录行的行（materialize 占位/纯本地根级文件）；
    /// 引擎侧 fetchRootItems 用 SyncStore.fileItems(folderID: nil) 过滤（Task #19 增补）。
    func load(folder: SyncEngine.FolderSnapshot?) async {
        currentFolder = folder
        let tree = await engine.fetchFolderTree()
        subfolders = tree.filter { $0.parentLocalID == folder?.localID }
        if let folderID = folder?.localID {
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
        } else if SyncEngine.shared.needsReauthentication {
            notice = "连接已失效，需要重新配对。本地功能不受影响。"
        } else {
            notice = nil
        }
    }

    // MARK: 浏览

    /// 顶部路径（B1：可点中间层级回跳——ui-spec §5.2）。
    func breadcrumb() async -> [SyncEngine.FolderSnapshot] {
        guard var folder = currentFolder else { return [] }
        var chain = [folder]
        let tree = await engine.fetchFolderTree()
        while let parent = folder.parentLocalID.flatMap({ id in tree.first(where: { $0.localID == id }) }) {
            chain.insert(parent, at: 0)
            folder = parent
        }
        return chain
    }

    // MARK: 操作（§5.4 行操作）

    /// 导入（B5 Files 选择器回调）：按所在文件夹三态决定是否生成上传任务。
    /// importFile 非 throws（失败返回 false）——错误文案按 P4 三要素给「下一步」。
    func importFile(at url: URL) async {
        guard let folder = currentFolder else { return }
        let ok = await engine.importFile(at: url, into: folder.localID)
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

    /// 重命名（行操作；本地文件与元数据一起改，同步由引擎按基线对账）。
    func renameItem(_ item: SyncEngine.ItemSnapshot, to newName: String) async {
        do {
            let fileURL = SyncStore.resolveLocalURL(item.relativePath)
            _ = try LocalStorageManager.renameItem(at: fileURL, to: newName)
            await load(folder: currentFolder)
        } catch {
            notice = "重命名失败：\(error.localizedDescription)。"
        }
    }

    /// 移动到其他文件夹（行操作）。
    func moveItem(_ item: SyncEngine.ItemSnapshot, to folder: SyncEngine.FolderSnapshot) async {
        do {
            let sourceURL = SyncStore.resolveLocalURL(item.relativePath)
            let targetDir = SyncStore.resolveLocalURL(folder.logicalPath)
            try LocalStorageManager.moveItem(at: sourceURL, to: targetDir)
            await load(folder: currentFolder)
        } catch {
            notice = "移动失败：\(error.localizedDescription)。"
        }
    }

    // MARK: 三态（B3）

    /// 新建子文件夹（默认 inherit——ui-spec §4 冻结）。
    func createSubfolder(named name: String) async {
        do {
            let parentURL = currentFolder.map { SyncStore.resolveLocalURL($0.logicalPath) }
            _ = try LocalStorageManager.createFolder(named: name, under: parentURL)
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
