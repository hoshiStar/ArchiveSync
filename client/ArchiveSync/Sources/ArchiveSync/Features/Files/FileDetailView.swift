//
//  FileDetailView.swift
//  ArchiveSync
//
//  Task #19：B2 文件详情（含已删除对象态；版本历史 G-1 占位）。
//  P0-2.4：版本行增徽标（已固定/检查点，统一中文映射，见 VersionLabels），
//  section footer 按目录保留策略（分层/5 版）说明。
//  P0-3.2：版本时间线——按本地日历日分组（今天/昨天/更早，更早默认折叠），
//  版本行主信息 = 相对时间 + 类型（自动/手动/会话结束/恢复前/来自设备名）+ 大小，
//  ver_ 收进详情 sheet；恢复确认文案改为「当前版本会保留，可撤销」；恢复成功后
//  顶部 banner + 30 分钟撤销入口（持 previous_version_id）；撤销期间有新存档
//  时二次确认；失败按「发生了什么/影响/下一步」三要素展示，本地文件不动。
//
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）：验收口径为结构审查 + 契约一致性 + 静态自查，
//  Mac + Xcode 编译属后续真机收口，不在本卡范围。
//
//  依据（grep 权威源码留痕）：
//  - 字段与布局 = ui-spec §5.5（名称/大小/类型/修改时间/本地状态/远端状态/所在文件夹/同步任务入口）。
//  - 已删除对象 = 「已在回收站 · 剩余 N 天」+ 恢复（§5.5）；G-1 版本列表端点已就绪（契约 §4.4.1）。
//  - 恢复/撤销 = 契约 §4.4.2（previous_version_id 即撤销目标，无需新端点）。
//  - 预览 = QuickLook（§12 流式，不整文件读入）。
//  - 文案 = 术语表（恢复 / 撤销 / 已固定 / 检查点），不出现 ver_ 主信息与内部枚举字面量。
//

import SwiftUI
import QuickLook

/// B2 文件详情。
struct FileDetailView: View {
    let itemID: UUID

    @Environment(\.scenePhase) private var scenePhase

    @State private var item: SyncEngine.ItemSnapshot?
    @State private var folderName: String?
    @State private var restoreNotice: String?
    @State private var showPreview = false
    @State private var previewURL: URL?

    // 版本历史（GET /objects/{id}/versions）。
    @State private var versions: SyncEngine.VersionHistory?
    @State private var versionsLoading = false
    @State private var versionsError: String?
    @State private var deviceNames: [String: String] = [:]

    // 版本时间线 + 恢复/撤销（P0-3.2）。
    @State private var confirmTarget: ConfirmTarget?
    @State private var inFlight = false          // 恢复或撤销进行中：禁用重复点击
    @State private var restoreSucceeded = false
    @State private var undo: UndoState?
    @State private var restoreError: SyncEngine.RestoreError?
    @State private var undoError: SyncEngine.RestoreError?
    @State private var versionDetail: SyncEngine.VersionRow?
    @State private var showEarlier = false       // 「更早」默认折叠
    @State private var clockNow = Date()         // 撤销窗口倒计时基准（定时刷新）

    // 远程恢复「恢复到 PC」（P1-2.3）：版本行 context menu 入口 → 设备选择 sheet
    // → 人话确认 → POST → 页面内状态卡（前台 5 秒轮询，退后台即停）。
    @State private var remoteRestoreVersion: SyncEngine.VersionRow?  // sheet(item:) 入口选中的版本
    @State private var remoteCommand: RemoteCommandCard?             // 状态卡模型（nil = 无进行中恢复）
    @State private var remoteRetryError: String?                     // 状态卡「重试」失败的提示
    @State private var pollActive = true                             // 前台轮询闸门（退后台置 false）

    // 单档导出（P1-2.3）：云端内容 → 临时目录 → 系统分享 → 清理临时文件。
    @State private var exporting = false
    @State private var exportReceived: Int64 = 0
    @State private var exportError: String?
    @State private var exportURL: URL?
    @State private var exportTask: Task<Void, Never>?
    @State private var showShareSheet = false

    /// 恢复确认 / 撤销二次确认共用一个 alert 槽（iOS 15 单 .alert(item:)）。
    private enum ConfirmTarget: Identifiable {
        case restore(SyncEngine.VersionRow)
        case undoNewWrites

        var id: String {
            switch self {
            case .restore(let row): return "restore-\(row.id)"
            case .undoNewWrites: return "undo-new-writes"
            }
        }
    }

    /// 撤销所需的最小状态：恢复前版本（撤销目标）+ 恢复后的当前版本（新写入检测基准）
    /// + 撤销窗口截止时间（30 分钟）。
    private struct UndoState {
        let previousVersionID: String
        let restoredToVersionID: String
        let deadline: Date
    }

    /// 轮询任务的复合键：指令变化或前后台切换都会重启轮询
    /// （退后台即停、回前台续轮——诚实边界，不伪装实时）。
    private struct RemotePollKey: Equatable {
        let commandID: String?
        let active: Bool
    }

    var body: some View {
        Group {
            if let item = item {
                content(item)
            } else {
                EmptyStateCard(icon: "questionmark.circle",
                               title: "内容不存在或已移除",
                               subtitle: "请刷新列表后重试。")
            }
        }
        .task {
            await reload()
        }
        // 恢复到 PC 状态卡：前台 5 秒轮询（RemoteRestore.pollIntervalSeconds），
        // 退后台即停（pollActive 置 false，task(id:) 随之取消轮询）。
        .task(id: RemotePollKey(commandID: remoteCommand?.commandID, active: pollActive)) {
            await pollRemoteCommand()
        }
        .onChange(of: scenePhase) { phase in
            // 诚实边界（任务卡 ③）：App 退后台即停轮询，回前台自动续轮。
            pollActive = (phase == .active)
        }
        .onDisappear {
            // 离开页面：停导出任务并清理临时文件（分享面板收起回调亦会清理）。
            exportTask?.cancel()
            cleanupExportTemp()
        }
    }

    private func reload() async {
        let engine = SyncEngine.shared
        item = await engine.fetchItem(fileID: itemID)
        if let item = item {
            folderName = await engine.folderName(forItem: item)
        }
        if item?.remoteObjectID != nil {
            await loadVersions()
        } else {
            versions = nil
            versionsError = nil
            versionsLoading = false
        }
    }

    private func loadVersions() async {
        versionsLoading = true
        versionsError = nil
        let result = await SyncEngine.shared.fetchVersions(fileID: itemID)
        versionsLoading = false
        switch result {
        case .loaded(let history):
            versions = history
            // 版本行类型「来自 设备名」需要设备 ID → 显示名映射；列表取不到时回退类型文案。
            if history.versions.contains(where: { $0.deviceID != nil }) {
                deviceNames = await SyncEngine.shared.deviceNameMap()
            }
        case .failed(let message):
            versions = nil
            versionsError = message
        }
    }

    @ViewBuilder
    private func content(_ item: SyncEngine.ItemSnapshot) -> some View {
        List {
            restoreStatusSection

            // 恢复到 PC 状态卡（P1-2.3：queued → running → done / failed，
            // 重试入口在 failed 卡内；轮询失败保持上次状态并给出提示）。
            remoteRestoreSection

            // 已删除对象态（§5.5）。
            if let deletedAt = item.deletedAt {
                Section {
                    HStack {
                        Image(systemName: "trash")
                            .foregroundColor(.gray)
                        Text("已在回收站 · 剩余 \(RecycleBinText.remainingDays(from: deletedAt)) 天")
                            .font(.subheadline.bold())
                    }
                    Button {
                        Task { await restore() }
                    } label: {
                        Label("恢复到原位置", systemImage: "arrow.uturn.backward")
                    }
                } header: {
                    Text("回收站")
                } footer: {
                    Text("回收站保留 30 天，到期自动清除，清除后不可恢复。")
                }
            }

            // 基本信息（§5.5）。
            Section("信息") {
                row("名称", item.name)
                row("大小", ByteFormatter.fileSize(item.size))
                row("类型", MimeTypeText.display(for: item.name))
                row("修改时间", item.modifiedAt.map { DateFormatter.localizedString(from: $0, dateStyle: .long, timeStyle: .short) } ?? "—")
                if let folderName = folderName {
                    row("所在文件夹", folderName)
                }
            }

            // 同步状态（九态徽标 + 本地/远端分行——P2 文案）。
            Section("同步") {
                HStack {
                    Text("本地状态")
                    Spacer()
                    Text(item.isPresentLocally ? "本地可用" : "未在本地")
                        .foregroundColor(.secondary)
                }
                HStack {
                    Text("远端状态")
                    Spacer()
                    if item.remoteObjectID != nil {
                        SyncStatusBadge(status: item.status, showsCaption: true)
                    } else {
                        Text("未上传")
                            .foregroundColor(.secondary)
                    }
                }
                if let error = item.lastError {
                    Text(error)
                        .font(.footnote)
                        .foregroundColor(.red)
                }
            }

            // 版本历史（仅已上传到服务器的对象有远端基线；未上传文件不发版本请求）。
            if item.remoteObjectID != nil {
                versionHistorySection
            }

            // 预览（本地存在才可用；QuickLook 流式——§12）。
            if item.isPresentLocally {
                Section {
                    Button {
                        previewURL = SyncStore.resolveLocalURL(item.relativePath)
                        showPreview = true
                    } label: {
                        Label("预览", systemImage: "eye")
                    }
                }
            }

            // 单档导出（P1-2.3）：云端当前内容 → 临时目录 → 系统分享 → 清理临时文件；
            // 下载进度复用 ByteProgressRow（§12：进度更新节流由引擎回调侧保证）。
            if item.remoteObjectID != nil {
                Section {
                    if exporting {
                        HStack(spacing: 10) {
                            ProgressView()
                            Text("正在准备导出…")
                                .font(.footnote)
                                .foregroundColor(.secondary)
                        }
                        ByteProgressRow(byteOffset: exportReceived, totalSize: item.size)
                    } else {
                        Button {
                            startExport(item: item)
                        } label: {
                            Label("导出", systemImage: "square.and.arrow.up")
                        }
                    }
                    if let exportError {
                        ErrorBanner(text: exportError, onRetry: { startExport(item: item) })
                    }
                }
            }
        }
        .navigationTitle(item.name)
        .navigationBarTitleDisplayMode(.inline)
        // QuickLook 预览走 .sheet(QuickLookSheet)（iOS 15 基线；不用 iOS 15.4+ 的 .quickLookPreview）。
        .sheet(isPresented: $showPreview) {
            QuickLookSheet(url: previewURL)
        }
        .sheet(item: $versionDetail) { row in
            VersionDetailSheet(row: row,
                               timeText: VersionTimelineText.timeText(row.createdAt, now: clockNow),
                               typeText: typeText(row),
                               deviceLabel: deviceLabel(row))
        }
        // 恢复到 PC：设备选择 → 人话确认 → POST（P1-2.3；iOS 15 基线 sheet）。
        .sheet(item: $remoteRestoreVersion) { row in
            RemoteRestoreSheet(version: row) { target in
                await submitRemoteRestore(to: target, version: row)
            }
        }
        // 导出分享面板（iOS 15 基线 UIActivityViewController，不用 ShareLink）。
        // 面板收起（完成或取消）即同步 isPresented 绑定并清理临时文件——不残留半文件。
        .sheet(isPresented: $showShareSheet) {
            if let exportURL {
                ShareSheet(items: [exportURL]) { _ in
                    showShareSheet = false // 活动面板自行 dismiss 时同步绑定（个别系统版本不回写）
                    cleanupExportTemp()
                }
            }
        }
        // 恢复确认 / 撤销二次确认（单 alert 槽；文案为任务卡冻结措辞）。
        .alert(item: $confirmTarget) { target in
            switch target {
            case .restore(let row):
                return Alert(
                    title: Text(VersionTimelineText.restoreConfirmTitle),
                    message: Text(VersionTimelineText.restoreConfirmMessage),
                    primaryButton: .destructive(Text("恢复")) {
                        Task { await performRestore(row) }
                    },
                    secondaryButton: .cancel()
                )
            case .undoNewWrites:
                return Alert(
                    title: Text(VersionTimelineText.undoNewWritesTitle),
                    message: Text(VersionTimelineText.undoNewWritesConfirm),
                    primaryButton: .destructive(Text(VersionTimelineText.undoButtonTitle)) {
                        Task { await performUndo(force: true) }
                    },
                    secondaryButton: .cancel()
                )
            }
        }
        // 撤销窗口倒计时：每 15 秒刷新时钟，窗口过期后撤销入口自动收起。
        .onReceive(Timer.publish(every: 15, on: .main, in: .common).autoconnect()) { moment in
            clockNow = moment
        }
    }

    // MARK: - 恢复状态（顶部 banner / 三要素错误）

    @ViewBuilder
    private var restoreStatusSection: some View {
        if restoreError != nil || undoError != nil {
            Section {
                restoreErrorCard
            }
            .listRowBackground(Color.clear)
        }
        if restoreSucceeded {
            Section {
                restoreSuccessBanner
            }
            .listRowBackground(Color.clear)
        }
    }

    /// 恢复/撤销失败：错误三要素（发生了什么 / 影响 / 下一步）。
    private var restoreErrorCard: some View {
        VStack(alignment: .leading, spacing: 8) {
            if let e = restoreError ?? undoError {
                Label("发生了什么", systemImage: "exclamationmark.triangle.fill")
                    .font(.caption.bold())
                    .foregroundColor(.red)
                Text(e.what)
                    .font(.footnote)
                Label("影响", systemImage: "tray")
                    .font(.caption.bold())
                    .foregroundColor(.orange)
                Text(e.impact)
                    .font(.footnote)
                Label("下一步", systemImage: "arrow.triangle.turn.up.right.circle")
                    .font(.caption.bold())
                    .foregroundColor(.blue)
                Text(e.next)
                    .font(.footnote)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    /// 恢复成功 banner：已恢复；当前版本已保留 + 撤销（30 分钟窗口内可点）。
    private var restoreSuccessBanner: some View {
        VStack(alignment: .leading, spacing: 8) {
            HStack(spacing: 6) {
                Image(systemName: "checkmark.circle.fill")
                    .foregroundColor(.green)
                Text(VersionTimelineText.restoreSuccessBanner)
                    .font(.subheadline.bold())
            }
            if let state = undo {
                if clockNow < state.deadline {
                    HStack(spacing: 10) {
                        Button {
                            Task { await performUndo(force: false) }
                        } label: {
                            if inFlight {
                                ProgressView()
                            } else {
                                Text(VersionTimelineText.undoButtonTitle)
                            }
                        }
                        .buttonStyle(.bordered)
                        .disabled(inFlight)
                        Text("恢复前的版本，\(VersionTimelineText.undoWindowMinutes) 分钟内可撤销")
                            .font(.caption2)
                            .foregroundColor(.secondary)
                    }
                } else {
                    Text(VersionTimelineText.undoWindowExpiredNote)
                        .font(.caption2)
                        .foregroundColor(.secondary)
                }
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    // MARK: - 版本时间线（今天 / 昨天 / 更早）

    @ViewBuilder
    private var versionHistorySection: some View {
        Section {
            if versionsLoading {
                HStack(spacing: 10) {
                    ProgressView()
                    Text("加载版本历史…")
                        .font(.footnote)
                        .foregroundColor(.secondary)
                }
            } else if let versionsError {
                Text(versionsError)
                    .font(.footnote)
                    .foregroundColor(.red)
                Button("重试") {
                    Task { await loadVersions() }
                }
            } else if let history = versions {
                if history.versions.isEmpty {
                    Text("暂无历史版本")
                        .font(.footnote)
                        .foregroundColor(.secondary)
                }
            } else {
                Text("暂无历史版本")
                    .font(.footnote)
                    .foregroundColor(.secondary)
            }
        } header: {
            Text("版本历史")
        } footer: {
            // P0-2.4：footer 按目录保留策略说明（tiered → 分层文案；count/缺失 → 5 版文案）。
            // 无版本时保持旧占位行为，不显示 footer。
            if let history = versions, !history.versions.isEmpty {
                Text(VersionLabels.retentionFooter(mode: history.retention?.mode,
                                                   maxVersions: history.retention?.maxVersions,
                                                   retainedLimit: history.retainedLimit))
            }
        }

        if let history = versions, !history.versions.isEmpty, versionsError == nil {
            versionGroup(.today)
            versionGroup(.yesterday)
            earlierSection(count: rows(in: .earlier).count)
        }
    }

    private func versionGroup(_ group: VersionTimelineText.Group) -> some View {
        let groupRows = rows(in: group)
        return Group {
            if !groupRows.isEmpty {
                Section(group.title) {
                    ForEach(groupRows) { versionRow($0) }
                }
            }
        }
    }

    /// 「更早」组：默认只显示展开入口（任务卡：更早默认折叠）。
    private func earlierSection(count: Int) -> some View {
        Group {
            if count > 0 {
                Section(VersionTimelineText.Group.earlier.title) {
                    if showEarlier {
                        ForEach(rows(in: .earlier)) { versionRow($0) }
                    }
                    Button(VersionTimelineText.earlierToggleTitle(count: count, expanded: showEarlier)) {
                        withAnimation { showEarlier.toggle() }
                    }
                    .font(.footnote)
                }
            }
        }
    }

    private func rows(in group: VersionTimelineText.Group) -> [SyncEngine.VersionRow] {
        guard let history = versions else { return [] }
        return history.versions.filter {
            VersionTimelineText.group($0.createdAt, now: clockNow) == group
        }
    }

    @ViewBuilder
    private func versionRow(_ row: SyncEngine.VersionRow) -> some View {
        let isCurrent = row.isCurrent || row.id == versions?.currentVersionID
        HStack(alignment: .center, spacing: 8) {
            VStack(alignment: .leading, spacing: 3) {
                HStack(spacing: 6) {
                    // 主信息第一行：相对时间（今天 HH:mm / 昨天 HH:mm / MM-dd HH:mm）。
                    Text(VersionTimelineText.timeText(row.createdAt, now: clockNow))
                        .font(.subheadline)
                    if isCurrent {
                        Text("当前")
                            .font(.caption2.bold())
                            .foregroundColor(.green)
                    }
                    // P0-2.4 徽标：已固定（绿）/ 检查点（灰）等，统一经 VersionLabels 中文映射；
                    // VoiceOver 读完整说法（如「已固定版本」），不读内部枚举字面量。
                    if let badge = VersionLabels.badge(pinned: row.pinned,
                                                       checkpointKind: row.checkpointKind,
                                                       isCurrent: isCurrent) {
                        Text(badge.text)
                            .font(.caption2.bold())
                            .foregroundColor(badgeColor(badge.tone))
                            .accessibilityLabel(Text(badge.accessibilityLabel))
                    }
                }
                // 主信息第二行：类型（自动/手动/会话结束/恢复前/来自设备名）+ 大小；
                // ver_ 版本号只收进详情 sheet，不作为行主信息。
                Text("\(typeText(row)) · \(ByteFormatter.fileSize(row.size))")
                    .font(.footnote)
                    .foregroundColor(.secondary)
            }
            Spacer()
            Button {
                versionDetail = row
            } label: {
                Image(systemName: "info.circle")
            }
            .buttonStyle(.borderless)
            .accessibilityLabel(Text("版本详情"))
            if !isCurrent {
                Button {
                    confirmTarget = .restore(row)
                } label: {
                    Text("恢复")
                }
                .buttonStyle(.borderless)
                .disabled(inFlight) // 恢复中禁用重复点击
            } else {
                Text("当前版本")
                    .font(.footnote)
                    .foregroundColor(.secondary)
            }
        }
        // 恢复到 PC 入口（P1-2.3）：版本行 context menu → 设备选择 sheet；
        // 手机发起、目标 PC 执行（术语表：恢复到 PC，不写远程回滚/下发指令）。
        .contextMenu {
            Button {
                remoteRestoreVersion = row
            } label: {
                Label(RemoteRestore.entryMenuTitle, systemImage: "desktopcomputer")
            }
        }
    }

    /// 版本行类型：来自其他设备 → 「来自 设备名」；否则按检查点类型映射（自动/手动/会话结束/恢复前）。
    private func typeText(_ row: SyncEngine.VersionRow) -> String {
        if let from = VersionTimelineText.deviceText(deviceID: row.deviceID,
                                                     deviceName: row.deviceID.flatMap { deviceNames[$0] },
                                                     localDeviceName: SessionStore.deviceName()) {
            return from
        }
        return VersionTimelineText.kindText(checkpointKind: row.checkpointKind, pinned: row.pinned)
    }

    /// 详情 sheet 里的来源文案：设备名优先；解析不出时回退设备标识前段（详情层允许）。
    private func deviceLabel(_ row: SyncEngine.VersionRow) -> String? {
        guard let deviceID = row.deviceID, !deviceID.isEmpty else { return nil }
        if let name = deviceNames[deviceID], !name.isEmpty { return name }
        return String(deviceID.prefix(12))
    }

    // MARK: - 恢复 / 撤销动作

    private func performRestore(_ row: SyncEngine.VersionRow) async {
        guard !inFlight else { return }
        inFlight = true
        let outcome = await SyncEngine.shared.rollbackVersion(fileID: itemID, versionID: row.id)
        inFlight = false
        restoreError = nil
        undoError = nil
        switch outcome {
        case .ok(let previousVersionID):
            restoreSucceeded = true
            undo = previousVersionID.map {
                UndoState(previousVersionID: $0,
                          restoredToVersionID: row.id,
                          deadline: VersionTimelineText.undoDeadline(after: Date()))
            }
            await reload()
        case .versionMissing(let e), .failed(let e):
            // 恢复失败不改变当前版本：此前的撤销状态保留，banner 不撤。
            restoreError = e
        }
    }

    private func performUndo(force: Bool) async {
        guard let state = undo, !state.previousVersionID.isEmpty, !inFlight else { return }
        inFlight = true
        let outcome = await SyncEngine.shared.undoRollback(fileID: itemID,
                                                           previousVersionID: state.previousVersionID,
                                                           expectedCurrentVersionID: state.restoredToVersionID,
                                                           overridingNewWrites: force)
        inFlight = false
        switch outcome {
        case .ok:
            restoreSucceeded = false
            undo = nil
            restoreError = nil
            undoError = nil
            await reload()
        case .newWrites:
            // 恢复之后有新存档：先问一次再动手（任务卡冻结文案）。
            confirmTarget = .undoNewWrites
        case .versionMissing(let e), .failed(let e):
            undoError = e
        }
    }

    private func restore() async {
        guard let item = item else { return }
        let ok = await SyncEngine.shared.restoreObject(fileID: item.localID)
        restoreNotice = ok ? "已恢复。后续同步会自动处理。" : "该对象已不存在，列表已刷新。"
        await reload()
    }

    // MARK: - 恢复到 PC（P1-2.3；契约 §4.5 指令队列）

    /// 状态卡 section：发起后页面内展示 queued → running → done / failed，
    /// failed 卡带人话原因与重试入口（任务卡 ③）。
    @ViewBuilder
    private var remoteRestoreSection: some View {
        if let card = remoteCommand {
            Section {
                RemoteCommandCardView(card: card) {
                    Task { await retryRemoteRestore() }
                }
            } header: {
                Text(RemoteRestore.sectionHeader)
            }
            if let err = remoteRetryError {
                Section {
                    ErrorBanner(text: err, onRetry: {
                        Task { await retryRemoteRestore() }
                    })
                }
                .listRowBackground(Color.clear)
            }
        }
    }

    /// 前台 5 秒轮询 GET /commands/{id}（诚实边界：退后台即停、回前台续轮；
    /// 视图销毁随 .task 取消）。轮询失败保持上次状态并标记 pollFailed 提示，
    /// 不中断循环；到终态即停。
    private func pollRemoteCommand() async {
        while !Task.isCancelled {
            guard pollActive, let card = remoteCommand else { return }
            let state = card.view.map {
                RemoteRestore.cardState(status: $0.status, errorCode: $0.errorCode)
            } ?? .waiting
            if RemoteRestore.isTerminal(state) { return }
            do {
                try await Task.sleep(nanoseconds: UInt64(RemoteRestore.pollIntervalSeconds) * 1_000_000_000)
            } catch {
                return // 任务被取消（退后台 / 视图销毁）
            }
            guard pollActive, remoteCommand?.commandID == card.commandID else { return }
            if let fresh = await SyncEngine.shared.fetchCommand(id: card.commandID) {
                // P1-2.4：状态迁移 → 通知协调器（「进行中 → 终态」判定在协调器，
                // 重复轮询同一终态不会重复通知；开关关闭时静默）。
                NotificationCoordinator.shared.remoteCommandStatusChanged(
                    commandID: card.commandID,
                    previousStatus: card.view?.status,
                    newStatus: fresh.status,
                    targetName: card.targetDeviceName,
                    fileName: item?.name,
                    errorCode: fresh.errorCode)
                remoteCommand?.view = fresh
                remoteCommand?.pollFailed = false
            } else {
                remoteCommand?.pollFailed = true
            }
        }
    }

    /// 发起恢复到 PC（确认页提交）。成功：收起 sheet、进入状态卡；失败：返回
    /// 三要素文案（sheet 内展示，用户可改选设备或重试）。
    private func submitRemoteRestore(to target: DeviceView,
                                     version: SyncEngine.VersionRow) async -> String? {
        guard let objectID = item?.remoteObjectID else {
            return "该文件尚未上传到服务器，不能发起恢复。"
        }
        let outcome = await SyncEngine.shared.postCommand(targetDeviceID: target.id,
                                                          objectID: objectID,
                                                          versionID: version.id)
        switch outcome {
        case .accepted(let view):
            remoteRetryError = nil
            remoteCommand = RemoteCommandCard(commandID: view.id,
                                              targetDeviceID: target.id,
                                              targetDeviceName: target.displayName,
                                              objectID: objectID,
                                              versionID: version.id,
                                              view: view)
            remoteRestoreVersion = nil // 受理成功：收起 sheet，页面内状态卡接手
            return nil
        case .failed(let message):
            return message
        }
    }

    /// 状态卡重试（failed / expired 卡）：重新发起同参数恢复（新指令替换状态卡，
    /// 旧指令保持历史）；失败提示在状态卡下方的 ErrorBanner 展示。
    private func retryRemoteRestore() async {
        guard let card = remoteCommand else { return }
        remoteRetryError = nil
        let outcome = await SyncEngine.shared.postCommand(targetDeviceID: card.targetDeviceID,
                                                          objectID: card.objectID,
                                                          versionID: card.versionID)
        switch outcome {
        case .accepted(let view):
            remoteCommand = RemoteCommandCard(commandID: view.id,
                                              targetDeviceID: card.targetDeviceID,
                                              targetDeviceName: card.targetDeviceName,
                                              objectID: card.objectID,
                                              versionID: card.versionID,
                                              view: view)
        case .failed(let message):
            remoteRetryError = message
        }
    }

    // MARK: - 单档导出（P1-2.3）

    /// 导出临时目录（tmp 下独立目录；分享结束/失败/离开页面统一清理）。
    private var exportTempDirectory: URL {
        FileManager.default.temporaryDirectory
            .appendingPathComponent("archivesync-export", isDirectory: true)
    }

    private func cleanupExportTemp() {
        try? FileManager.default.removeItem(at: exportTempDirectory)
        exportURL = nil
    }

    /// 导出：云端当前内容下载到临时目录（原文件名作分享文件名），完成后弹系统
    /// 分享面板；失败/取消清理临时目录，不残留半文件。
    private func startExport(item: SyncEngine.ItemSnapshot) {
        guard !exporting, item.remoteObjectID != nil else { return }
        exportError = nil
        exporting = true
        exportReceived = 0
        let directory = exportTempDirectory
        // 文件名剥除路径非法字符（分享出去的文件名即此名，含扩展名）。
        let fileName = item.name.replacingOccurrences(of: "/", with: "_")
        let destination = directory.appendingPathComponent(fileName)
        exportTask = Task {
            // 上次残留（如分享未结束就离开页面）先清掉，不掺进本次导出。
            try? FileManager.default.removeItem(at: directory)
            do {
                try FileManager.default.createDirectory(at: directory,
                                                        withIntermediateDirectories: true)
            } catch {
                exporting = false
                exportError = "导出失败：无法创建临时文件。请重试。"
                return
            }
            let outcome = await SyncEngine.shared.exportObject(fileID: itemID,
                                                               to: destination,
                                                               onProgress: { received in
                                                                   exportReceived = received
                                                               })
            switch outcome {
            case .file(let url):
                exporting = false
                exportURL = url
                showShareSheet = true
            case .failed(let message):
                exporting = false
                cleanupExportTemp()
                exportError = message
            }
        }
    }

    /// 徽标色调 → 颜色（逻辑在 VersionLabels，颜色属表现层）。
    private func badgeColor(_ tone: VersionLabels.Tone) -> Color {
        switch tone {
        case .green: return .green
        case .gray: return .gray
        }
    }

    private func row(_ title: String, _ value: String) -> some View {
        HStack {
            Text(title)
            Spacer()
            Text(value)
                .foregroundColor(.secondary)
                .lineLimit(1)
        }
    }
}

/// 「恢复到 PC」状态卡模型（本文件内使用）：保留发起参数（重试入口用）+
/// 最近一次指令视图（轮询更新）。
private struct RemoteCommandCard: Identifiable, Equatable {
    var id: String { commandID }
    let commandID: String
    let targetDeviceID: String
    let targetDeviceName: String?
    let objectID: String
    let versionID: String
    var view: CommandView?
    var pollFailed: Bool = false
}

/// 恢复到 PC 状态卡（P1-2.3）：queued → running → done / failed（+ canceled /
/// expired）；failed / expired 卡带重试入口；done 卡展示可撤销提示
/// （撤销仍在 PC 侧完成，手机只提示）。文案统一经 RemoteRestore（术语表）。
private struct RemoteCommandCardView: View {
    let card: RemoteCommandCard
    let onRetry: () -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            stateContent
            if card.pollFailed {
                Text(RemoteRestore.pollUnavailableNote)
                    .font(.caption2)
                    .foregroundColor(.secondary)
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    @ViewBuilder
    private var stateContent: some View {
        let state = card.view.map {
            RemoteRestore.cardState(status: $0.status, errorCode: $0.errorCode)
        } ?? .waiting
        switch state {
        case .waiting:
            LabeledState(icon: "clock",
                         iconColor: .blue,
                         spinning: true,
                         title: RemoteRestore.waitingTitle,
                         note: RemoteRestore.waitingNote)
        case .running:
            LabeledState(icon: "desktopcomputer.and.arrow.down",
                         iconColor: .blue,
                         spinning: true,
                         title: RemoteRestore.runningTitle,
                         note: RemoteRestore.runningNote)
        case .done:
            VStack(alignment: .leading, spacing: 6) {
                HStack(spacing: 6) {
                    Image(systemName: "checkmark.circle.fill")
                        .foregroundColor(.green)
                    Text(RemoteRestore.doneTitle(targetName: card.targetDeviceName))
                        .font(.subheadline.bold())
                }
                if card.view?.result?.previousVersionID != nil,
                   let hint = RemoteRestore.undoHintText(hasPreviousVersion: true) {
                    Text(hint)
                        .font(.footnote)
                        .foregroundColor(.secondary)
                }
            }
        case .failed(let reason):
            VStack(alignment: .leading, spacing: 6) {
                HStack(spacing: 6) {
                    Image(systemName: "exclamationmark.circle.fill")
                        .foregroundColor(.red)
                    Text(reason)
                        .font(.footnote)
                }
                Button(RemoteRestore.retryTitle, action: onRetry)
                    .buttonStyle(.bordered)
                    .font(.subheadline)
            }
        case .canceled:
            LabeledState(icon: "xmark.circle",
                         iconColor: .gray,
                         spinning: false,
                         title: RemoteRestore.canceledTitle,
                         note: RemoteRestore.canceledNote)
        case .expired:
            VStack(alignment: .leading, spacing: 6) {
                LabeledState(icon: "clock.badge.exclamationmark",
                             iconColor: .orange,
                             spinning: false,
                             title: RemoteRestore.expiredTitle,
                             note: RemoteRestore.expiredNote)
                Button(RemoteRestore.retryTitle, action: onRetry)
                    .buttonStyle(.bordered)
                    .font(.subheadline)
            }
        case .unknown:
            LabeledState(icon: "questionmark.circle",
                         iconColor: .gray,
                         spinning: false,
                         title: RemoteRestore.unknownTitle,
                         note: RemoteRestore.unknownNote)
        }
    }

    /// 状态行（图标 + 标题 + 说明；spinning 的状态带转轮）。
    private struct LabeledState: View {
        let icon: String
        let iconColor: Color
        let spinning: Bool
        let title: String
        let note: String

        var body: some View {
            HStack(alignment: .top, spacing: 8) {
                if spinning {
                    ProgressView()
                } else {
                    Image(systemName: icon)
                        .foregroundColor(iconColor)
                }
                VStack(alignment: .leading, spacing: 3) {
                    Text(title)
                        .font(.subheadline.bold())
                    Text(note)
                        .font(.footnote)
                        .foregroundColor(.secondary)
                }
            }
        }
    }
}

/// 恢复到 PC 的设备选择 → 人话确认（P1-2.3，iOS 15 基线 sheet + NavigationView）。
/// 选择页：GET /devices 过滤后的候选（已撤销 / iOS / 本机剔除；「最近活跃 X 分钟前」，
/// 不承诺在线态）；确认页：版本时间 / 大小 / 目标设备 / 「PC 执行时游戏需关闭」→ POST。
private struct RemoteRestoreSheet: View {
    let version: SyncEngine.VersionRow
    /// 提交回调：返回 nil = 受理成功（外层收起 sheet 进入状态卡）；返回文案 = 失败提示。
    let onSubmit: (DeviceView) async -> String?

    @Environment(\.dismiss) private var dismiss
    @State private var targets: [DeviceView] = []
    @State private var loading = true
    @State private var loadError: String?
    @State private var picked: DeviceView?
    @State private var submitting = false
    @State private var postError: String?

    var body: some View {
        NavigationView {
            Group {
                if picked != nil {
                    confirmPage
                } else {
                    pickerPage
                }
            }
            .navigationTitle(picked == nil ? RemoteRestore.pickerTitle : RemoteRestore.confirmTitle)
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button(picked == nil ? RemoteRestore.confirmCancelTitle : RemoteRestore.backTitle) {
                        if picked != nil {
                            picked = nil // 回设备选择
                            postError = nil
                        } else {
                            dismiss()
                        }
                    }
                }
            }
        }
        .navigationViewStyle(.stack)
        .task {
            await loadTargets()
        }
    }

    // MARK: 设备选择页

    private var pickerPage: some View {
        List {
            if loading {
                HStack(spacing: 10) {
                    ProgressView()
                    Text(RemoteRestore.pickerLoading)
                        .font(.footnote)
                        .foregroundColor(.secondary)
                }
            } else if let loadError {
                Section {
                    ErrorBanner(text: loadError, onRetry: { Task { await loadTargets() } })
                }
                .listRowBackground(Color.clear)
            } else if targets.isEmpty {
                Section {
                    Text(RemoteRestore.pickerEmpty)
                        .font(.footnote)
                        .foregroundColor(.secondary)
                }
            } else {
                Section {
                    ForEach(targets, id: \.id) { device in
                        Button {
                            picked = device
                            postError = nil
                        } label: {
                            HStack {
                                Image(systemName: "desktopcomputer")
                                    .foregroundColor(.blue)
                                VStack(alignment: .leading, spacing: 2) {
                                    Text(device.displayName)
                                        .foregroundColor(.primary)
                                    Text(RemoteRestore.lastSeenText(device.lastSeenAt, now: Date()))
                                        .font(.caption2)
                                        .foregroundColor(.secondary)
                                }
                                Spacer()
                                Image(systemName: "chevron.right")
                                    .font(.caption)
                                    .foregroundColor(.secondary)
                            }
                        }
                    }
                }
                Section {
                    Text(RemoteRestore.pickerFooter)
                        .font(.caption2)
                        .foregroundColor(.secondary)
                }
            }
        }
    }

    // MARK: 人话确认页（版本时间 / 大小 / 目标设备 / PC 执行时游戏需关闭）

    private var confirmPage: some View {
        List {
            Section {
                detailRow(RemoteRestore.confirmRowVersionTime,
                          VersionTimelineText.timeText(version.createdAt, now: Date()))
                detailRow(RemoteRestore.confirmRowVersionSize,
                          ByteFormatter.fileSize(version.size))
                detailRow(RemoteRestore.confirmRowTargetDevice,
                          picked?.displayName ?? "—")
            }
            Section {
                HStack(alignment: .top, spacing: 8) {
                    Image(systemName: "exclamationmark.triangle")
                        .foregroundColor(.orange)
                    Text(RemoteRestore.confirmGameNote)
                        .font(.footnote)
                }
            }
            if let postError {
                Section {
                    ErrorBanner(text: postError, onRetry: nil)
                }
                .listRowBackground(Color.clear)
            }
            Section {
                Button {
                    Task { await submit() }
                } label: {
                    HStack {
                        if submitting {
                            ProgressView()
                        }
                        Text(RemoteRestore.confirmSubmitTitle)
                    }
                }
                .disabled(submitting)
            }
        }
    }

    private func submit() async {
        guard let target = picked, !submitting else { return }
        submitting = true
        let error = await onSubmit(target)
        submitting = false
        if let error = error {
            postError = error // 受理失败：sheet 保留，展示三要素提示可重试
        }
        // 受理成功：外层 submitRemoteRestore 已置 sheet item 为 nil（收起并进入状态卡）。
    }

    private func loadTargets() async {
        loading = true
        loadError = nil
        let outcome = await SyncEngine.shared.fetchRestorableTargets()
        loading = false
        switch outcome {
        case .loaded(let list):
            targets = list
        case .failed(let message):
            loadError = message
        }
    }

    private func detailRow(_ title: String, _ value: String) -> some View {
        HStack {
            Text(title)
            Spacer()
            Text(value)
                .foregroundColor(.secondary)
                .lineLimit(1)
        }
        .font(.subheadline)
    }
}

/// 版本详情 sheet（P0-3.2）：ver_ 版本号只在详情层出现，时间线行不展示内部 ID。
private struct VersionDetailSheet: View {
    let row: SyncEngine.VersionRow
    let timeText: String
    let typeText: String
    let deviceLabel: String?

    var body: some View {
        NavigationView {
            List {
                Section("版本详情") {
                    detailRow("版本号", row.id)
                    detailRow("时间", timeText)
                    detailRow("类型", typeText)
                    detailRow("大小", ByteFormatter.fileSize(row.size))
                    detailRow("来源", deviceLabel ?? "—")
                    detailRow("内容校验", row.contentHash)
                }
            }
            .navigationTitle("版本详情")
            .navigationBarTitleDisplayMode(.inline)
        }
        .navigationViewStyle(.stack)
    }

    private func detailRow(_ title: String, _ value: String) -> some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(title)
                .font(.caption)
                .foregroundColor(.secondary)
            Text(value)
                .font(.footnote)
                .textSelection(.enabled)
        }
    }
}

/// QuickLook 容器（iOS 15 兼容写法；不用 .quickLookPreview 修饰符——那是 iOS 15.4+ 的有限场景）。
private struct QuickLookSheet: UIViewControllerRepresentable {
    let url: URL?

    func makeUIViewController(context: Context) -> QLPreviewController {
        let controller = QLPreviewController()
        controller.dataSource = context.coordinator
        return controller
    }

    func updateUIViewController(_ controller: QLPreviewController, context: Context) {
        context.coordinator.url = url
        controller.reloadData()
    }

    func makeCoordinator() -> Coordinator { Coordinator(url: url) }

    final class Coordinator: NSObject, QLPreviewControllerDataSource {
        var url: URL?
        init(url: URL?) { self.url = url }

        func numberOfPreviewItems(in controller: QLPreviewController) -> Int {
            url == nil ? 0 : 1
        }

        func previewController(_ controller: QLPreviewController, previewItemAt index: Int) -> QLPreviewItem {
            (url as! NSURL)
        }
    }
}

/// 回收站剩余天数（§8.2：30-已滞留；30 天 = 契约冻结值 RecycleBinRetention）。
enum RecycleBinText {
    static let retentionDays = 30
    static func remainingDays(from deletedAt: Date, now: Date = Date()) -> Int {
        let days = Int(now.timeIntervalSince(deletedAt) / 86_400)
        return max(retentionDays - days, 0)
    }
}

/// 字节格式化（B1 行/C2 详情共用）。
enum ByteFormatter {
    static func fileSize(_ bytes: Int64) -> String {
        ByteCountFormatter.string(fromByteCount: bytes, countStyle: .file)
    }
}

/// 类型显示（B2；无复杂 mime 推断，按扩展名粗分——P6 不展示内部细节）。
enum MimeTypeText {
    static func display(for fileName: String) -> String {
        let ext = (fileName as NSString).pathExtension.lowercased()
        switch ext {
        case "jpg", "jpeg", "png", "gif", "heic": return "图片"
        case "mp4", "mov", "avi", "mkv": return "视频"
        case "mp3", "m4a", "wav", "flac": return "音频"
        case "zip", "rar", "7z", "tar", "gz": return "压缩包"
        case "pdf": return "PDF"
        case "doc", "docx", "pages", "txt", "md", "rtf": return "文档"
        case "xls", "xlsx", "numbers", "csv": return "表格"
        case "ppt", "pptx", "key": return "演示文稿"
        case "": return "文件"
        default: return "文件（.\(ext)）"
        }
    }
}
