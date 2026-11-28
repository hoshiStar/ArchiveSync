//
//  SyncCenterView.swift — C1 任务列表 + C3 冲突列表 + C4 回收站（ui-spec §6/§7.2/§8）
//  Task #19 客户端 SwiftUI 界面落地。
//
//  依据（写码时逐条对照）：
//  - ui-spec §6.1：三分组=运行中（上传/下载执行）/等待中（排队+等待调度）/失败（含原因+重试）；
//    运行中组顶「同时最多 3 个任务」；顶部状态条区分自动/手动同步；低电量信息条；
//    仅 Wi-Fi 蜂窝下等待中显示「等待 Wi-Fi」标签。
//  - ui-spec §6.4 四态：空「没有进行中的同步任务」+立即同步；失败分组常驻行内重试整页不报错。
//  - ui-spec §7.2：冲突入口=TabBar 角标+冲突列表（按文件分组，原文件+副本两行）+冲突横幅。
//  - ui-spec §8.2：回收站=墓碑列表（原文件名/原位置/删除时间/剩余 N 天）+恢复（409 静默刷新/404 提示）
//    +「回收站保留 30 天」说明；不提供立即清空（契约无清理端点）。
//  - 数据来源：SyncEngine.fetchTasks()/fetchConflictItems()/fetchTrashItems()/fetchSyncSummary()。
//  - 暂停/取消/重试：engine.pauseUpload/cancelUpload/pauseDownload/resumeTask/syncNow（#19 新增）。
//
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）。
//

import SwiftUI

struct SyncCenterView: View {
    @StateObject private var vm = SyncCenterViewModel()

    var body: some View {
        // 注意：外层 NavigationView 由 RootView 的 MainTabView 提供，
        // 这里不再自带（避免双层导航条）。
        Group {
            if vm.showConflicts {
                ConflictListView(vm: vm)
            } else if vm.showRecycleBin {
                RecycleBinView(vm: vm)
            } else {
                TaskListView(vm: vm)
            }
        }
        .onAppear { vm.bump() }
    }
}

// MARK: - C1 任务列表（同步 Tab 根页）

struct TaskListView: View {
    @ObservedObject var vm: SyncCenterViewModel

    var body: some View {
        // 外层 NavigationView 由 MainTabView 提供，这里只挂标题与工具条。
        content
            .navigationTitle("同步")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .navigationBarTrailing) {
                    // §7.2 入口：冲突角标（橙色圆点数字）。
                    Button { vm.showConflicts = true } label: {
                        ZStack(alignment: .topTrailing) {
                            Image(systemName: "exclamationmark.triangle")
                            if vm.conflictCount > 0 {
                                Text("\(vm.conflictCount)")
                                    .font(.caption2.weight(.bold))
                                    .foregroundColor(.white)
                                    .padding(4)
                                    .background(Circle().fill(.orange))
                                    .offset(x: 10, y: -10)
                            }
                        }
                    }
                    .accessibilityLabel("冲突列表")
                }
                ToolbarItem(placement: .navigationBarTrailing) {
                    // §8 入口：回收站。
                    Button { vm.showRecycleBin = true } label: {
                        Image(systemName: "trash")
                    }
                    .accessibilityLabel("回收站")
                }
            }
    }

    @ViewBuilder
    private var content: some View {
        List {
            // §6.4 错误态：失败分组常驻，整页不报错。
            if let err = vm.summary?.lastSyncError {
                InfoBanner(text: err)
            }
            if let s = vm.summary, s.needsReauthentication {
                ErrorBanner(text: "连接已失效，需要重新配对。本地文件不受影响。", onRetry: nil)
            }

            // §6.1 顶部状态条 + 手动立即同步。
            HStack {
                VStack(alignment: .leading, spacing: 4) {
                    Text(vm.autoSyncCaption)
                        .font(.footnote)
                        .foregroundColor(.secondary)
                    if let s = vm.summary {
                        Text("已同步到第 \(s.lastSeq) 条变更（服务器最新 \(s.latestSeq)）")
                            .font(.caption2)
                            .foregroundColor(.secondary)
                    }
                }
                Spacer()
                Button("立即同步") { vm.syncNow() }
                    .buttonStyle(.borderedProminent)
                    .disabled(vm.summary == nil)
            }
            .listRowSeparator(.hidden)

            // P1-2.3：进行中的「恢复到 PC」——一条任务卡（点击回跳文件详情），
            // 不新增独立页面；退后台后状态以下次打开为准（诚实边界）。
            if !vm.inFlightRestores.isEmpty {
                Section(header: Text("进行中的恢复")) {
                    ForEach(vm.inFlightRestores) { restore in
                        InFlightRestoreRow(restore: restore)
                    }
                }
            }

            if vm.tasks.isEmpty {
                // §6.4 空态。
                VStack(spacing: 8) {
                    Text("没有进行中的同步任务")
                        .font(.callout)
                    if let s = vm.summary {
                        Text("本地与服务器已对齐到第 \(s.latestSeq) 条变更")
                            .font(.caption)
                            .foregroundColor(.secondary)
                    }
                    Button("立即同步") { vm.syncNow() }
                        .buttonStyle(.bordered)
                }
                .frame(maxWidth: .infinity)
                .padding(.vertical, 24)
                .listRowSeparator(.hidden)
            } else {
                if !vm.running.isEmpty {
                    Section(header: Text("运行中（同时最多 3 个任务）")) {
                        ForEach(vm.running) { t in
                            TaskRow(task: t,
                                    onPause: { vm.pause(t) },
                                    onCancel: { vm.cancel(t) })
                        }
                    }
                }
                if !vm.pending.isEmpty {
                    Section(header: Text("等待中")) {
                        ForEach(vm.pending) { t in
                            TaskRow(task: t, onPause: nil, onCancel: nil)
                        }
                    }
                }
                if !vm.failed.isEmpty {
                    // §6.1 失败分组：含原因+重试。
                    Section(header: Text("失败")) {
                        ForEach(vm.failed) { t in
                            FailedTaskRow(task: t, onRetry: { vm.retry(t) })
                        }
                    }
                }
            }
        }
        .refreshable { await vm.reload() }
    }
}

// MARK: - 任务行（C1 行 + C2 详情入口）

struct TaskRow: View {
    let task: SyncEngine.TaskSnapshot
    let onPause: (() -> Void)?
    let onCancel: (() -> Void)?

    @State private var showDetail = false

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack {
                Image(systemName: task.operation == "upload" ? "arrow.up.circle" : "arrow.down.circle")
                    .foregroundColor(task.operation == "upload" ? .blue : .green)
                Text(task.fileName)
                    .font(.callout.weight(.medium))
                    .lineLimit(1)
                Spacer()
                Button("详情") { showDetail = true }
                    .font(.caption)
            }
            ByteProgressRow(byteOffset: task.byteOffset, totalSize: task.size)
            HStack {
                Text(task.operation == "upload" ? "上传" : "下载")
                Text("第 \(task.attemptCount) 次尝试")
                Spacer()
                if let onPause { Button("暂停", action: onPause).font(.caption) }
                if let onCancel { Button("取消", action: onCancel).font(.caption) }
            }
            .font(.caption)
            .foregroundColor(.secondary)
        }
        .padding(.vertical, 2)
        .background(
            NavigationLink("", destination: TaskDetailView(task: task), isActive: $showDetail)
                .opacity(0)
        )
    }
}

struct FailedTaskRow: View {
    let task: SyncEngine.TaskSnapshot
    let onRetry: (() -> Void)?

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack {
                Image(systemName: "exclamationmark.circle.fill")
                    .foregroundColor(.red)
                Text(task.fileName).font(.callout.weight(.medium)).lineLimit(1)
                Spacer()
                if let onRetry { Button("重试", action: onRetry).font(.caption) }
            }
            if let err = task.lastError {
                Text(err).font(.caption).foregroundColor(.red).lineLimit(2)
            }
        }
        .padding(.vertical, 2)
    }
}

// MARK: - 进行中的「恢复到 PC」任务卡（P1-2.3；点击回跳文件详情，不新增独立页面）

/// 一条进行中恢复的行：文件名 + 状态（等待 PC 上线 / PC 执行中）+ 目标设备；
/// 对象仍在本地时整行可点进文件详情（状态卡在详情页接续展示）。
struct InFlightRestoreRow: View {
    let restore: SyncEngine.InFlightCommand

    var body: some View {
        rowContent
            .modifier(InFlightRestoreLink(restore: restore))
    }

    private var rowContent: some View {
        HStack(spacing: 10) {
            Image(systemName: "desktopcomputer.and.arrow.down")
                .foregroundColor(.blue)
            VStack(alignment: .leading, spacing: 3) {
                Text(restore.fileName ?? "恢复到 PC")
                    .font(.callout.weight(.medium))
                    .lineLimit(1)
                HStack(spacing: 6) {
                    Text(InFlightRestoreText.title(for: restore.command))
                        .font(.caption)
                        .foregroundColor(.secondary)
                    if let target = restore.targetDeviceName {
                        Text("· \(target)")
                            .font(.caption)
                            .foregroundColor(.secondary)
                    }
                }
            }
            Spacer()
        }
        .padding(.vertical, 2)
    }
}

/// 行内可达性：fileID 可解析时挂 NavigationLink 回跳文件详情；解析不出（对象
/// 不在本地）时只展示状态。
private struct InFlightRestoreLink: ViewModifier {
    let restore: SyncEngine.InFlightCommand

    func body(content: Content) -> some View {
        if let fileID = restore.fileID {
            NavigationLink { FileDetailView(itemID: fileID) } label: { content }
        } else {
            content
        }
    }
}

/// 进行中恢复的行文案（状态机复用 RemoteRestore.cardState；单档卡片不重复三要素）。
enum InFlightRestoreText {
    static func title(for command: CommandView) -> String {
        switch RemoteRestore.cardState(status: command.status, errorCode: command.errorCode) {
        case .waiting: return RemoteRestore.waitingTitle
        case .running: return RemoteRestore.runningTitle
        case .done, .failed, .canceled, .expired, .unknown:
            // 数据源只收 queued / running；此处兜底不展示终态细节（详情页承担）。
            return RemoteRestore.sectionHeader
        }
    }
}

// MARK: - C3 冲突列表（§7.2 按文件分组）

struct ConflictListView: View {
    @ObservedObject var vm: SyncCenterViewModel

    var body: some View {
        // 外层 NavigationView 由 MainTabView 提供。
        List {
            // §7.2 冲突横幅（固定文案，不挑胜负）。
            Section {
                InfoBanner(text: "检测到 \(vm.conflictItems.count) 个冲突。两份内容都已保留：一份保留原文件名（先同步成功的），一份以「（冲突-设备-时间）」命名。点开可查看处理建议。")
            }
            Section(header: Text("冲突文件（按文件夹分组）")) {
                ForEach(vm.conflictGroups, id: \.0) { group in
                    Section(header: Text(group.0)) {
                        ForEach(group.1) { item in
                            NavigationLink(destination: ConflictDetailView(copyItem: item)) {
                                HStack {
                                    Image(systemName: "exclamationmark.triangle.fill")
                                        .foregroundColor(.orange)
                                    VStack(alignment: .leading, spacing: 2) {
                                        Text(item.name).font(.callout).lineLimit(1)
                                        if let d = item.modifiedAt {
                                            Text(DateFormatter.localizedString(from: d, dateStyle: .short, timeStyle: .short))
                                                .font(.caption2).foregroundColor(.secondary)
                                        }
                                    }
                                }
                            }
                        }
                    }
                }
            }
        }
        .navigationTitle("冲突")
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .navigationBarLeading) {
                Button("返回") { vm.showConflicts = false }
            }
        }
    }
}

// MARK: - C4 回收站（§8.2）

struct RecycleBinView: View {
    @ObservedObject var vm: SyncCenterViewModel

    var body: some View {
        // 外层 NavigationView 由 MainTabView 提供。
        List {
            Section {
                // §8.2 顶部说明。
                Text("回收站保留 30 天，到期自动清除，清除后不可恢复。")
                    .font(.footnote)
                    .foregroundColor(.secondary)
            }
            if vm.trashItems.isEmpty {
                // §8.4 空态。
                Text("回收站为空。删除的文件会在这里保留 30 天。")
                    .font(.callout)
                    .foregroundColor(.secondary)
            } else {
                ForEach(vm.trashItems) { item in
                    TrashRow(item: item, onRestore: { Task { await vm.restore(item) } })
                }
            }
        }
        .navigationTitle("回收站")
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .navigationBarLeading) {
                Button("返回") { vm.showRecycleBin = false }
            }
        }
        .alert(item: $vm.restoreNotice) { n in
            Alert(title: Text("恢复结果"), message: Text(n.message), dismissButton: .default(Text("好")))
        }
    }
}

struct TrashRow: View {
    let item: SyncEngine.ItemSnapshot
    let onRestore: (() -> Void)?

    var body: some View {
        HStack {
            Image(systemName: "trash").foregroundColor(.secondary)
            VStack(alignment: .leading, spacing: 2) {
                Text(item.name).font(.callout).lineLimit(1)
                if let d = item.deletedAt {
                    // §8.2：删除时间 + 剩余 N 天（30-已滞留）。
                    Text("删除于 \(DateFormatter.localizedString(from: d, dateStyle: .short, timeStyle: .short)) · 剩余 \(RecycleBinText.remainingDays(from: d)) 天")
                        .font(.caption2)
                        .foregroundColor(.secondary)
                }
            }
            Spacer()
            if let onRestore { Button("恢复", action: onRestore).font(.caption) }
        }
    }
}

// MARK: - ViewModel（只依赖 SyncEngine 快照面）

@MainActor
final class SyncCenterViewModel: ObservableObject {
    @Published var summary: SyncEngine.SyncCenterSummary?
    @Published var tasks: [SyncEngine.TaskSnapshot] = []
    @Published var conflictItems: [SyncEngine.ItemSnapshot] = []
    @Published var trashItems: [SyncEngine.ItemSnapshot] = []
    /// P1-2.3：进行中的「恢复到 PC」指令（queued / running；点击回跳文件详情）。
    @Published var inFlightRestores: [SyncEngine.InFlightCommand] = []
    @Published var showConflicts = false
    @Published var showRecycleBin = false
    /// C4 恢复结果提示（alert(item:) 需 Identifiable）。
    @Published var restoreNotice: RestoreNotice?

    struct RestoreNotice: Identifiable {
        let id = UUID()
        let message: String
    }

    private let engine = SyncEngine.shared
    /// C3 分组名解析用目录树快照（reload 时刷新）。
    private var cachedFolderTree: [SyncEngine.FolderSnapshot] = []

    var running: [SyncEngine.TaskSnapshot] {
        tasks.filter { $0.status == SyncTaskStatus.running.rawValue }
    }
    var pending: [SyncEngine.TaskSnapshot] {
        tasks.filter { $0.status == SyncTaskStatus.pending.rawValue }
    }
    var failed: [SyncEngine.TaskSnapshot] {
        tasks.filter { $0.status == SyncTaskStatus.failed.rawValue }
    }
    var conflictCount: Int { conflictItems.count }

    /// §6.1 顶部状态条文案（机会式触发，不承诺即时）。
    var autoSyncCaption: String {
        if engine.needsReauthentication { return "连接已失效：重新配对前不会自动同步" }
        return "自动同步在打开 App、手动触发和系统允许的后台窗口进行；不承诺任意时刻即时同步。"
    }

    /// §7.2 冲突分组：按所在文件夹分组（0=文件夹名，1=该组内冲突项）。
    /// 文件夹名取自引擎目录树（只读快照），无归属时兜底「文件夹」。
    var conflictGroups: [(String, [SyncEngine.ItemSnapshot])] {
        var folderNames: [UUID: String] = [:]
        for f in cachedFolderTree { folderNames[f.localID] = f.name }
        let groups = Dictionary(grouping: conflictItems, by: { $0.folderLocalID })
        return groups.map { key, items in
            (folderNames[key] ?? items.first?.folderNameHint ?? "文件夹", items)
        }
        .sorted { $0.0 < $1.0 }
    }

    func bump() {
        Task { await reload() }
    }

    func reload() async {
        summary = await engine.fetchSyncSummary()
        tasks = await engine.fetchTasks()
        conflictItems = await engine.fetchConflictItems()
        trashItems = await engine.fetchTrashItems()
        inFlightRestores = await engine.fetchInFlightCommands()
        cachedFolderTree = await engine.fetchFolderTree()
    }

    func syncNow() {
        engine.syncNow()
        Task { await reload() }
    }

    /// C2 暂停（上传/下载统一走意图集合；G-2 下载暂停=挂起调度）。
    func pause(_ t: SyncEngine.TaskSnapshot) {
        if t.operation == "upload" { engine.pauseUpload(fileID: t.fileID) }
        else { engine.pauseDownload(fileID: t.fileID) }
    }

    /// C2 取消（仅上传有取消语义；下载取消=暂停同义，因契约无 Range）。
    func cancel(_ t: SyncEngine.TaskSnapshot) {
        if t.operation == "upload" { engine.cancelUpload(fileID: t.fileID) }
        else { engine.pauseDownload(fileID: t.fileID) }
    }

    /// 失败重试/恢复任务：清意图+触发同步。
    func retry(_ t: SyncEngine.TaskSnapshot) {
        engine.resumeTask(fileID: t.fileID)
        Task { await reload() }
    }

    /// C4 恢复：200 成功回原位；409 already_active 静默刷新；404 提示已不存在（§8.2）。
    func restore(_ item: SyncEngine.ItemSnapshot) async {
        let ok = await engine.restoreObject(fileID: item.localID)
        if ok {
            restoreNotice = RestoreNotice(message: "已恢复，文件回到原位置。")
        } else {
            restoreNotice = RestoreNotice(message: "该对象已不存在或无法恢复，列表已刷新。")
        }
        await reload()
    }
}

// MARK: - 分组名提示（快照面无文件夹名时的轻量推导）

extension SyncEngine.ItemSnapshot {
    /// C3 分组显示兜底（真实文件夹名由列表页传入时覆盖）。
    var folderNameHint: String { "文件夹" }
}
