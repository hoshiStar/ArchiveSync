//
//  FileDetailView.swift
//  ArchiveSync
//
//  Task #19：B2 文件详情（含已删除对象态；版本历史 G-1 占位）。
//  P0-2.4：版本行增徽标（已固定/检查点，统一中文映射，见 VersionLabels），
//  section footer 按目录保留策略（分层/5 版）说明；完整改造在 P0-3.2。
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）：验收口径为结构审查 + 契约一致性 + 静态自查，
//  Mac + Xcode 编译属后续真机收口，不在本卡范围。
//
//  依据（grep 权威源码留痕）：
//  - 字段与布局 = ui-spec §5.5（名称/大小/类型/修改时间/本地状态/远端状态/所在文件夹/同步任务入口）。
//  - 已删除对象 = 「已在回收站 · 剩余 N 天」+ 恢复（§5.5）；G-1 版本列表端点未定义 → 占位说明（§13 G-1）。
//  - 预览 = QuickLook（§12 流式，不整文件读入）。
//

import SwiftUI
import QuickLook

/// B2 文件详情。
struct FileDetailView: View {
    let itemID: UUID

    @State private var item: SyncEngine.ItemSnapshot?
    @State private var folderName: String?
    @State private var restoreNotice: String?
    @State private var showPreview = false
    @State private var previewURL: URL?

    // 版本历史 + 回滚（GET /objects/{id}/versions、POST /objects/{id}/rollback）。
    @State private var versions: SyncEngine.VersionHistory?
    @State private var versionsLoading = false
    @State private var versionsError: String?
    @State private var rollingBackVersionID: String?
    @State private var confirmRollback: SyncEngine.VersionRow?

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
        case .failed(let message):
            versions = nil
            versionsError = message
        }
    }

    @ViewBuilder
    private func content(_ item: SyncEngine.ItemSnapshot) -> some View {
        List {
            if let notice = restoreNotice {
                Section {
                    InfoBanner(text: notice)
                }
                .listRowBackground(Color.clear)
            }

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
                        } else {
                            ForEach(history.versions) { row in
                                versionRow(row, history: history)
                            }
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
        }
        .navigationTitle(item.name)
        .navigationBarTitleDisplayMode(.inline)
        // QuickLook 预览走 .sheet(QuickLookSheet)（iOS 15 基线；不用 iOS 15.4+ 的 .quickLookPreview）。
        .sheet(isPresented: $showPreview) {
            QuickLookSheet(url: previewURL)
        }
        .alert(item: $confirmRollback) { row in
            Alert(
                title: Text("回滚到此版本？"),
                message: Text("云端存档与本地文件都会换成该版本内容；之后的修改将被覆盖，回滚不会新增版本记录。"),
                primaryButton: .destructive(Text("回滚")) {
                    Task { await rollback(row) }
                },
                secondaryButton: .cancel()
            )
        }
    }

    private func restore() async {
        guard let item = item else { return }
        let ok = await SyncEngine.shared.restoreObject(fileID: item.localID)
        restoreNotice = ok ? "已恢复。后续同步会自动处理。" : "该对象已不存在，列表已刷新。"
        await reload()
    }

    @ViewBuilder
    private func versionRow(_ row: SyncEngine.VersionRow, history: SyncEngine.VersionHistory) -> some View {
        let isCurrent = row.isCurrent || row.id == history.currentVersionID
        HStack(alignment: .center) {
            VStack(alignment: .leading, spacing: 3) {
                HStack(spacing: 6) {
                    Text(shortID(row.id))
                        .font(.system(.subheadline, design: .monospaced))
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
                Text("\(ByteFormatter.fileSize(row.size)) · \(versionTime(row.createdAt))")
                    .font(.footnote)
                    .foregroundColor(.secondary)
                if let device = row.deviceID, !device.isEmpty {
                    Text("设备 \(shortID(device))")
                        .font(.caption2)
                        .foregroundColor(.secondary)
                }
            }
            Spacer()
            if isCurrent {
                Text("当前版本")
                    .font(.footnote)
                    .foregroundColor(.secondary)
            } else {
                Button {
                    confirmRollback = row
                } label: {
                    if rollingBackVersionID == row.id {
                        ProgressView()
                    } else {
                        Text("回滚")
                    }
                }
                .disabled(rollingBackVersionID != nil)
            }
        }
    }

    private func rollback(_ row: SyncEngine.VersionRow) async {
        guard let item = item else { return }
        rollingBackVersionID = row.id
        let outcome = await SyncEngine.shared.rollbackVersion(fileID: item.localID, versionID: row.id)
        rollingBackVersionID = nil
        switch outcome {
        case .ok:
            restoreNotice = "已回滚到该版本，本地与云端已对齐。"
            await reload()
        case .versionMissing(let message), .failed(let message):
            restoreNotice = message
        }
    }

    private func shortID(_ id: String) -> String {
        String(id.prefix(12))
    }

    /// 徽标色调 → 颜色（逻辑在 VersionLabels，颜色属表现层）。
    private func badgeColor(_ tone: VersionLabels.Tone) -> Color {
        switch tone {
        case .green: return .green
        case .gray: return .gray
        }
    }

    private func versionTime(_ raw: String) -> String {
        let formatter = ISO8601DateFormatter()
        guard let date = formatter.date(from: raw) else { return raw }
        return DateFormatter.localizedString(from: date, dateStyle: .short, timeStyle: .short)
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
