//
//  SyncStatusBadge.swift
//  ArchiveSync
//
//  Task #19 共享组件：九态徽标（ui-spec §5.1 图标映射表逐字对齐）。
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）：验收口径为结构审查 + 契约一致性 + 静态自查，
//  Mac + Xcode 编译属后续真机收口，不在本卡范围。
//
//  依据（grep 权威源码留痕）：
//  - SyncStatus 枚举九值 = #16 冻结（Domain/Models/SyncStatus.swift），不新造。
//  - 图标/颜色映射 = ui-spec §5.1 九态映射表。
//  - inSync 辅助文案固定「已同步 · 本地可用」（ui-spec P2：已上传≠本地可删）。
//

import SwiftUI

/// 九态徽标（B1 文件行 / C4 回收站行共用）。
struct SyncStatusBadge: View {

    let status: String
    /// 是否展示辅助文案（inSync 的「已同步 · 本地可用」）。
    var showsCaption: Bool = false

    private var mapped: (icon: String, color: Color, label: String, caption: String?) {
        switch SyncStatus(rawValue: status) {
        case .localOnly:
            return ("doc", .gray, "仅本地", nil)
        case .queuedUpload:
            return ("arrow.up.circle", .blue, "本地待上传", nil)
        case .uploading:
            return ("arrow.up.circle.fill", .blue, "上传中", nil)
        case .queuedDownload:
            return ("arrow.down.circle", .blue, "云端待下载", nil)
        case .downloading:
            return ("arrow.down.circle.fill", .blue, "下载中", nil)
        case .inSync:
            return ("checkmark.circle.fill", .green, "已同步", "已同步 · 本地可用")
        case .conflict:
            return ("exclamationmark.triangle.fill", .orange, "冲突", nil)
        case .error:
            return ("exclamationmark.circle.fill", .red, "同步出错", nil)
        case .pendingDelete:
            return ("trash", .gray, "已移入回收站", nil)
        case nil:
            // 未知值兜底（本地库出现新枚举时 UI 不崩；P6 不泄漏内部细节）。
            return ("questionmark.circle", .gray, "未知状态", nil)
        }
    }

    var body: some View {
        HStack(spacing: 4) {
            Image(systemName: mapped.icon)
                .foregroundColor(mapped.color)
                .font(.footnote)
            Text(mapped.label)
                .font(.footnote)
                .foregroundColor(.secondary)
            if showsCaption, let caption = mapped.caption {
                Text(caption)
                    .font(.caption2)
                    .foregroundColor(.secondary)
            }
        }
    }
}

/// 字节进度行（uploading/downloading 行内；「第 n / N 块」分块口径见 ProgressText）。
struct ByteProgressRow: View {
    let byteOffset: Int64
    let totalSize: Int64

    var body: some View {
        VStack(alignment: .leading, spacing: 2) {
            ProgressView(value: totalSize > 0 ? Double(min(byteOffset, totalSize)) : 0,
                         total: totalSize > 0 ? Double(totalSize) : 1)
            Text(ProgressText.chunkInfo(offset: byteOffset, total: totalSize))
                .font(.caption2)
                .foregroundColor(.secondary)
        }
    }
}

/// 分块进度文案（「第 n / N 块 · 已传 X / Y MB」；分块 8 MiB = 契约冻结值，
/// chunkSize 引 APIEndpoints.chunkSize 不手填数字）。
enum ProgressText {
    static func chunkInfo(offset: Int64, total: Int64) -> String {
        let chunk = APIEndpoints.chunkSize
        let currentChunk = total > 0 ? min(offset / chunk + 1, (total + chunk - 1) / chunk) : 0
        let totalChunks = total > 0 ? (total + chunk - 1) / chunk : 0
        let mb = { (v: Int64) in String(format: "%.1f", Double(v) / 1_048_576.0) }
        return "第 \(currentChunk) / \(totalChunks) 块 · 已传 \(mb(offset)) / \(mb(total)) MB"
    }
}

/// 冲突副本文件名徽标（C3；命名模式推导的缺口在 fetchConflictItems 处披露）。
struct ConflictNameBadge: View {
    let name: String

    /// 是否为冲突副本名（与 SyncEngine.fetchConflictItems 同一判定，单一事实源在该处）。
    static func isConflictCopy(_ name: String) -> Bool {
        name.contains("（冲突-")
    }

    var body: some View {
        if Self.isConflictCopy(name) {
            HStack(spacing: 4) {
                Image(systemName: "exclamationmark.triangle.fill")
                    .foregroundColor(.orange)
                    .font(.caption)
                Text("冲突副本")
                    .font(.caption)
                    .foregroundColor(.orange)
            }
        }
    }
}
