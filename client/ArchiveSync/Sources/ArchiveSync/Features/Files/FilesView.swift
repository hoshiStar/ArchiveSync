//
//  FilesView.swift
//  ArchiveSync
//
//  Task #19：B1 文件列表（Tab 根 / 子文件夹 push 复用）。
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）：验收口径为结构审查 + 契约一致性 + 静态自查，
//  Mac + Xcode 编译属后续真机收口，不在本卡范围。
//
//  依据（grep 权威源码留痕）：
//  - 四态 = ui-spec §5.3；排序/路径回跳 = §5.2；行操作与删除 toast = §5.4/§8.1。
//  - 九态徽标 = SyncStatusBadge（§5.1 映射）；iPad 双栏由外层 MainTabView 的 NavigationView 处理（§12）。
//

import SwiftUI
import UniformTypeIdentifiers

/// B1 文件列表（根页与子文件夹页共用）。
struct FilesView: View {
    @StateObject private var vm = FilesViewModel()
    @State private var sortOrder: SortOrder = .name
    /// 初始目录（nil = 根）。push 进入时由 init(initialFolder:) 预置，
    /// .task 统一加载——避免 init 内 Task 与 .task 竞争重置回根目录。
    @State private var initialFolder: SyncEngine.FolderSnapshot?
    @State private var importerKind: ImportKind = .files

    private enum ImportKind { case files, folder }

    init(initialFolder: SyncEngine.FolderSnapshot? = nil) {
        _initialFolder = State(initialValue: initialFolder)
    }

    enum SortOrder: String, CaseIterable {
        case name = "名称"
        case modified = "修改时间"
        case size = "大小"
    }

    var body: some View {
        Group {
            if let folder = vm.currentFolder {
                content(navigationTitle: folder.name)
            } else {
                content(navigationTitle: "文件")
            }
        }
        .task {
            await vm.load(folder: initialFolder)
        }
        .fileImporter(isPresented: $vm.showImporter,
                      allowedContentTypes: importerKind == .files ? [.data] : [.folder],
                      allowsMultipleSelection: true) { result in
            if case .success(let urls) = result {
                Task {
                    if importerKind == .folder {
                        for url in urls { await vm.importFolder(at: url) }
                    } else {
                        for url in urls { await vm.importFile(at: url) }
                    }
                }
            }
        }
    }

    private func content(navigationTitle title: String) -> some View {
        List {
            if let notice = vm.notice {
                Section {
                    InfoBanner(text: notice)
                }
                .listRowBackground(Color.clear)
            }

            // 路径回跳（§5.2：顶部路径可点中间层级）。
            Section {
                BreadcrumbBar(vm: vm)
            }
            .listRowBackground(Color.clear)

            // 子文件夹（递归 push 同一视图类型——§5.2）。
            Section {
                ForEach(vm.subfolders, id: \.localID) { folder in
                    NavigationLink {
                        FilesView(initialFolder: folder)
                    } label: {
                        HStack {
                            Image(systemName: "folder")
                                .foregroundColor(.blue)
                            VStack(alignment: .leading, spacing: 2) {
                                Text(folder.name)
                                HStack(spacing: 6) {
                                    SyncStatusBadge(status: folder.syncEnabled ? "inSync" : "localOnly", showsCaption: false)
                                    if isOverridden(folder) {
                                        // 语义 = 该目录自带策略、不继承上级（不是文件被覆盖），
                                        // 所以文案写「独立策略」避免误读成「已覆盖文件」。
                                        Text("独立策略")
                                            .font(.caption2)
                                            .foregroundColor(.orange)
                                    }
                                }
                            }
                        }
                    }
                    .swipeActions(edge: .trailing, allowsFullSwipe: false) {
                        Button {
                            vm.beginMove(folder: folder)
                        } label: {
                            Label("移动", systemImage: "folder")
                        }
                        .tint(.indigo)
                        Button {
                            vm.beginRename(folder: folder)
                        } label: {
                            Label("重命名", systemImage: "pencil")
                        }
                        .tint(.orange)
                        Button("设置") {
                            vm.folderSettingsTarget = folder
                        }
                        .tint(.blue)
                    }
                }
            } header: {
                Text("文件夹")
            }

            // 文件行（九态徽标；冲突行橙色左边框优先级最高——§5.1）。
            Section {
                ForEach(sortedItems, id: \.localID) { item in
                    NavigationLink {
                        FileDetailView(itemID: item.localID)
                    } label: {
                        ItemRow(item: item)
                    }
                    .listRowBackground(
                        Color.clear.overlay(
                            Rectangle()
                                .fill(Color.orange)
                                .frame(width: 4)
                                .opacity(ConflictNameBadge.isConflictCopy(item.name) ? 1 : 0),
                            alignment: .leading
                        )
                    )
                    .swipeActions(edge: .trailing, allowsFullSwipe: false) {
                        Button(role: .destructive) {
                            Task { await vm.trashItem(item) }
                        } label: {
                            Label("删除", systemImage: "trash")
                        }
                        Button {
                            vm.beginMove(item: item)
                        } label: {
                            Label("移动", systemImage: "folder")
                        }
                        .tint(.indigo)
                        Button {
                            vm.beginRename(item: item)
                        } label: {
                            Label("重命名", systemImage: "pencil")
                        }
                        .tint(.orange)
                    }
                }
                .onDelete { offsets in
                    let targets = offsets.map { sortedItems[$0] }
                    Task {
                        for item in targets {
                            await vm.trashItem(item)
                        }
                    }
                }
            } header: {
                Text("文件")
            }

            // 空态（§5.3：区分「空文件夹」与「启用同步且服务器无内容」）。
            if vm.subfolders.isEmpty && vm.items.isEmpty {
                Section {
                    EmptyStateCard(
                        icon: "folder",
                        title: vm.currentFolder == nil ? "还没有文件" : "此文件夹为空",
                        subtitle: "导入文件后，会按所在文件夹的同步设置决定是否上传。",
                        actionTitle: "导入文件"
                    ) {
                        vm.showImporter = true
                    }
                }
                .listRowBackground(Color.clear)
            }
        }
        .navigationTitle(title)
        .toolbar {
            ToolbarItem(placement: .navigationBarTrailing) {
                Menu {
                    Button { importerKind = .files; vm.showImporter = true } label: {
                        Label("导入文件", systemImage: "doc.badge.plus")
                    }
                    Button { importerKind = .folder; vm.showImporter = true } label: {
                        Label("导入文件夹", systemImage: "folder.badge.plus")
                    }
                    Button { vm.showCreateFolder = true } label: {
                        Label("新建文件夹", systemImage: "folder")
                    }
                } label: { Image(systemName: "plus") }
                .accessibilityLabel("添加内容")
            }
            ToolbarItem(placement: .navigationBarTrailing) {
                Menu {
                    Picker("排序", selection: $sortOrder) {
                        ForEach(SortOrder.allCases, id: \.self) { order in
                            Text(order.rawValue).tag(order)
                        }
                    }
                } label: {
                    Image(systemName: "arrow.up.arrow.down")
                }
            }
        }
        .sheet(item: $vm.folderSettingsTarget) { folder in
            NavigationView { // iOS 15 基线：不用 NavigationStack（ui-spec §12）
                FolderSettingsView(folder: folder)
            }
        }
        .alert("新建文件夹", isPresented: $vm.showCreateFolder) {
            TextField("文件夹名称", text: $vm.newFolderName)
            Button("取消", role: .cancel) { vm.newFolderName = "" }
            Button("创建") { Task { await vm.createSubfolder(named: vm.newFolderName); vm.newFolderName = "" } }
        }
        .alert("重命名", isPresented: $vm.showRename, presenting: vm.renameTarget) { _ in
            TextField("新名称", text: $vm.renameText)
            Button("取消", role: .cancel) { vm.cancelRename() }
            Button("保存") { Task { await vm.commitRename() } }
        } message: { target in
            Text("「\(target.name)」将改为新名称，本机立即生效。")
        }
        .sheet(item: $vm.moveTarget) { target in
            MoveDestinationView(vm: vm, target: target)
        }
        .overlay(alignment: .bottom) {
            if let toastItem = vm.trashToast {
                TrashToast(item: toastItem) {
                    Task { await vm.undoTrash() }
                } onDismiss: {
                    vm.trashToast = nil
                }
                .padding(.bottom, 12)
                .transition(.move(edge: .bottom).combined(with: .opacity))
            }
        }
        .animation(.easeInOut(duration: 0.2), value: vm.trashToast != nil)
    }

    private var sortedItems: [SyncEngine.ItemSnapshot] {
        switch sortOrder {
        case .name: return vm.items.sorted { $0.name.localizedStandardCompare($1.name) == .orderedAscending }
        case .modified: return vm.items.sorted { ($0.modifiedAt ?? .distantPast) > ($1.modifiedAt ?? .distantPast) }
        case .size: return vm.items.sorted { $0.size > $1.size }
        }
    }

    /// 覆盖判定（B1 徽标描边；细节收敛在 B3——ui-spec §4）。
    private func isOverridden(_ folder: SyncEngine.FolderSnapshot) -> Bool {
        folder.syncMode != FolderSyncMode.inherit.rawValue
    }
}

// MARK: - 行组件

private struct ItemRow: View {
    let item: SyncEngine.ItemSnapshot

    var body: some View {
        HStack(spacing: 10) {
            Image(systemName: "doc")
                .foregroundColor(.blue)
            VStack(alignment: .leading, spacing: 2) {
                Text(item.name)
                    .lineLimit(1)
                HStack(spacing: 8) {
                    SyncStatusBadge(status: item.status)
                    if ConflictNameBadge.isConflictCopy(item.name) {
                        ConflictNameBadge(name: item.name)
                    }
                }
            }
            Spacer()
            Text(ByteFormatter.fileSize(item.size))
                .font(.caption)
                .foregroundColor(.secondary)
        }
    }
}

private struct BreadcrumbBar: View {
    @ObservedObject var vm: FilesViewModel

    var body: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: 4) {
                Button("文件") {
                    Task { await vm.load(folder: nil) }
                }
                ForEach(vm.breadcrumbChain, id: \.localID) { folder in
                    Text("›").foregroundColor(.secondary)
                    Button(folder.name) {
                        Task { await vm.load(folder: folder) }
                    }
                }
            }
            .font(.footnote)
        }
    }
}

/// 移动目标选择（§5.4 行操作）：列出可用文件夹，点选后由 ViewModel 提交。
/// 文件可去任意其他文件夹；文件夹的候选已剔除自己与子树（VM 侧防环）。
private struct MoveDestinationView: View {
    @ObservedObject var vm: FilesViewModel
    let target: FilesViewModel.MoveTarget

    @Environment(\.dismiss) private var dismiss
    @State private var folders: [SyncEngine.FolderSnapshot] = []
    @State private var canMoveToRoot = false
    @State private var loading = true

    var body: some View {
        NavigationView { // iOS 15 基线：不用 NavigationStack（ui-spec §12）
            List {
                if canMoveToRoot {
                    Section {
                        Button {
                            Task { await vm.commitMoveToRoot() }
                        } label: {
                            HStack(spacing: 10) {
                                Image(systemName: "tray")
                                    .foregroundColor(.secondary)
                                VStack(alignment: .leading, spacing: 2) {
                                    Text("根目录")
                                    Text("移到所有文件夹之外")
                                        .font(.caption2)
                                        .foregroundColor(.secondary)
                                }
                                Spacer()
                            }
                        }
                    } header: {
                        Text("把「\(target.name)」移动到")
                            .textCase(nil) // 分组列表会把 header 自动大写，文件名要保持原样
                    }
                }

                Section {
                    ForEach(folders, id: \.localID) { folder in
                        Button {
                            Task { await vm.commitMove(to: folder) }
                        } label: {
                            HStack(spacing: 10) {
                                Image(systemName: "folder")
                                    .foregroundColor(.blue)
                                VStack(alignment: .leading, spacing: 2) {
                                    Text(folder.name)
                                    // 根级目录的 logicalPath 是「/名字」，去掉前导斜杠后与名字相同，
                                    // 重复显示没有信息量。
                                    if let path = displayPath(for: folder) {
                                        Text(path)
                                            .font(.caption2)
                                            .foregroundColor(.secondary)
                                            .lineLimit(1)
                                    }
                                }
                                Spacer()
                            }
                        }
                    }
                } header: {
                    Text(canMoveToRoot ? "或移动到某个文件夹" : "把「\(target.name)」移动到")
                        .textCase(nil)
                }

                if !loading && folders.isEmpty {
                    Section {
                        Text(canMoveToRoot
                             ? "没有其他文件夹可选。可以移回上级或根目录。"
                             : "还没有可以移动到的其他文件夹。先在文件页新建一个文件夹。")
                            .font(.footnote)
                            .foregroundColor(.secondary)
                    }
                }
            }
            .navigationTitle("移动")
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("取消") { dismiss() }
                }
            }
            .task {
                let destinations = await vm.moveDestinations()
                folders = destinations.folders
                canMoveToRoot = destinations.canMoveToRoot
                loading = false
            }
        }
    }

    /// 目录行副标题：逻辑路径去掉前导「/」后与名字相同就不显示（避免「SyncTest / /SyncTest」）。
    private func displayPath(for folder: SyncEngine.FolderSnapshot) -> String? {
        let raw = folder.logicalPath
        let normalized = raw.hasPrefix("/") ? String(raw.dropFirst()) : raw
        return normalized == folder.name ? nil : raw
    }
}

/// 删除 toast（§8.1：toast + 8 秒自动消失 + 撤销）。
private struct TrashToast: View {
    let item: SyncEngine.ItemSnapshot
    let undo: () -> Void
    let onDismiss: () -> Void

    var body: some View {
        HStack {
            Text("「\(item.name)」已移入回收站，30 天内可恢复。")
                .font(.footnote)
                .lineLimit(2)
            Spacer()
            Button("撤销", action: undo)
                .font(.footnote.bold())
            Button {
                onDismiss()
            } label: {
                Image(systemName: "xmark")
                    .font(.caption2)
            }
        }
        .padding(12)
        .background(.thinMaterial, in: RoundedRectangle(cornerRadius: 12))
        .padding(.horizontal, 16)
        .task {
            // ~8 秒自动消失（§8.1）。
            try? await Task.sleep(nanoseconds: 8_000_000_000)
            onDismiss()
        }
    }
}
