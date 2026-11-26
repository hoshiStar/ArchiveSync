//
//  ConflictDetailView.swift — B4 冲突详情（ui-spec §7）
//  Task #19 客户端 SwiftUI 界面落地。
//
//  依据（写码时逐条对照）：
//  - ui-spec §7.1：CAS 409 后本地内容生成冲突副本 `<原名>（冲突-<设备>-<时间>）<扩展名>`；
//    先提交成功方保留原文件名，后提交方内容以冲突副本保留；两份都可访问。
//  - ui-spec §7.3：两份并排卡（文件名/大小/修改时间/来源设备名/预览）；操作三选——
//    默认「完成」（保留两份是合法终态）、「用此份覆盖」（另一份仍保留独立文件）、
//    「删除冲突副本」（走回收站不物理删除）；四态（另一份已删显示单份+说明）。
//  - 数据来源：SyncEngine.fetchConflictItems()（name.contains("（冲突-") 推导，#18 缺口披露）
//    + fetchItems(folderID:includeDeleted:)。
//  - P3：UI 不自动合并、不挑胜负、不静默删除。
//
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）。
//

import SwiftUI

struct ConflictDetailView: View {
    /// 冲突副本（B4 从 C3/文件列表跳入时携带）。
    let copyItem: SyncEngine.ItemSnapshot

    @StateObject private var vm = ConflictDetailViewModel()
    @Environment(\.presentationMode) private var presentationMode

    var body: some View {
        content
            .navigationTitle("冲突详情")
            .navigationBarTitleDisplayMode(.inline)
            .task { await vm.load(copyItem: copyItem) }
    }

    @ViewBuilder
    private var content: some View {
        if let original = vm.original {
            twoUp(original: original, copy: vm.copy)
        } else if vm.loaded {
            // 四态之一：原文件（保留原名的先提交方）已不在本地——只显示副本。
            VStack(spacing: 12) {
                Image(systemName: "tray")
                    .font(.system(size: 36))
                    .foregroundColor(.secondary)
                Text("与它冲突的原文件已不在本地（可能已被删除或移入回收站）。")
                    .font(.footnote)
                    .foregroundColor(.secondary)
                    .multilineTextAlignment(.center)
                singleCard(vm.copy)
                Spacer()
            }
            .padding()
        } else {
            ProgressView("正在加载冲突内容…")
        }
    }

    private func twoUp(original: SyncEngine.ItemSnapshot,
                       copy: SyncEngine.ItemSnapshot) -> some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 16) {
                InfoBanner(text: ConflictDetailText.overview(originalName: original.name,
                                                             copyName: copy.name))
                // 并排两卡：左=保留原名的先提交方；右=冲突副本（后提交方）。
                HStack(alignment: .top, spacing: 12) {
                    sideCard(original, title: "保留原名（先同步成功的）")
                    sideCard(copy, title: "冲突副本（后同步的）")
                }

                Section(header: Text("处理")) {
                    // 默认：保留两份就是合法终态（ui-spec §7.3）。
                    Button("完成，保留两份") { presentationMode.wrappedValue.dismiss() }

                    Button {
                        vm.confirmOverwriteTarget = .original
                    } label: {
                        Text("用「保留原名」这份为准继续同步")
                    }
                    .foregroundColor(.orange)

                    Button {
                        vm.confirmOverwriteTarget = .copy
                    } label: {
                        Text("用「冲突副本」这份为准继续同步")
                    }
                    .foregroundColor(.orange)

                    // 删除冲突副本=走回收站（不物理删除；P3）。
                    Button(role: .destructive) {
                        vm.deleteRequested = true
                    } label: {
                        Text("删除冲突副本（进回收站）")
                    }
                }
                .font(.callout)
            }
            .padding()
        }
        // 「用此份覆盖」确认卡：被覆盖一方的当前版本将进入版本历史（5 个版本内可回退）——§7.3。
        .alert("确认以此份为准？", isPresented: .init(get: { vm.confirmOverwriteTarget != nil },
                                                    set: { if !$0 { vm.confirmOverwriteTarget = nil } })) {
            Button("取消", role: .cancel) { vm.confirmOverwriteTarget = nil }
            Button("以此为准", role: .destructive) {
                if let t = vm.confirmOverwriteTarget { vm.overwrite(target: t) }
            }
        } message: {
            Text("另一份仍会作为独立文件保留；被覆盖一方当前的服务端版本将进入版本历史（最近 5 个版本内可回退）。")
        }
        .alert("删除冲突副本？", isPresented: $vm.deleteRequested) {
            Button("取消", role: .cancel) {}
            Button("移入回收站", role: .destructive) {
                Task {
                    await vm.deleteCopy()
                    presentationMode.wrappedValue.dismiss()
                }
            }
        } message: {
            Text("冲突副本将移入回收站，30 天内可恢复；保留原名的那份不受影响。")
        }
    }

    private func sideCard(_ item: SyncEngine.ItemSnapshot, title: String) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            Text(title)
                .font(.caption)
                .foregroundColor(.secondary)
            Text(item.name)
                .font(.callout.weight(.semibold))
                .lineLimit(3)
            Text(ByteFormatter.fileSize(item.size))
                .font(.footnote)
            if let m = item.modifiedAt {
                Text(DateFormatter.localizedString(from: m, dateStyle: .short, timeStyle: .short))
                    .font(.caption2)
                    .foregroundColor(.secondary)
            }
            SyncStatusBadge(status: item.status, showsCaption: false)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(10)
        .background(RoundedRectangle(cornerRadius: 10).fill(Color(.secondarySystemBackground)))
    }

    private func singleCard(_ item: SyncEngine.ItemSnapshot) -> some View {
        sideCard(item, title: "冲突副本")
    }
}

/// 覆盖目标（哪一份为准）。
enum ConflictOverwriteTarget {
    case original
    case copy
}

/// §7.3 固定文案（不拼服务端 message）。
enum ConflictDetailText {
    static func overview(originalName: String, copyName: String) -> String {
        "检测到冲突：两份内容都已保留。一份保留原文件名（先同步成功的），另一份以「（冲突-设备-时间）」命名。你可以只保留两份、选择以哪一份为准继续同步，或把冲突副本移入回收站。"
    }
}

// MARK: - ViewModel（只依赖服务层，不碰网络/持久化）

@MainActor
final class ConflictDetailViewModel: ObservableObject {
    @Published var original: SyncEngine.ItemSnapshot?
    @Published var copy: SyncEngine.ItemSnapshot
    @Published var loaded = false
    @Published var confirmOverwriteTarget: ConflictOverwriteTarget?
    @Published var deleteRequested = false
    @Published var notice: String?

    private let engine = SyncEngine.shared

    init(copy: SyncEngine.ItemSnapshot? = nil) {
        // 占位初始化；真实副本由 load(copyItem:) 覆盖。
        self.copy = copy ?? SyncEngine.ItemSnapshot(
            localID: UUID(), name: "", folderLocalID: UUID(), size: 0,
            modifiedAt: nil, relativePath: "", isPresentLocally: false,
            remoteObjectID: nil, currentVersionID: nil, status: SyncStatus.conflict.rawValue,
            deletedAt: nil, lastError: nil, byteOffset: 0)
    }

    /// 找回与副本同目录、同名但非冲突副本的那份作为「保留原名」方。
    func load(copyItem: SyncEngine.ItemSnapshot) async {
        copy = copyItem
        let tree = await engine.fetchFolderTree()
        if let folder = tree.first(where: { $0.localID == copyItem.folderLocalID }) {
            let siblings = await engine.fetchItems(folderID: folder.localID, includeDeleted: false)
            original = siblings.first(where: {
                $0.localID != copyItem.localID
                    && !$0.deleted
                    && !ConflictNameBadge.isConflictCopy($0.name)
                    && stemMatches(original: $0.name, copyName: copyItem.name)
            })
        }
        loaded = true
    }

    /// 副本名 = <stem>（冲突-…）<ext>；同名判定按主干（保留最后一点）。
    private func stemMatches(original: String, copyName: String) -> Bool {
        // iOS 15 兼容：split(separator: String) 重载是 iOS 16+，用 Foundation 的 components。
        let stem = copyName.components(separatedBy: "（冲突-").first ?? copyName
        return original.hasPrefix(stem)
    }

    /// 「用此份覆盖」：目前引擎/契约没有「以本地内容覆盖远端」的直接端点组合里最接近的路径是
    /// 把所选份当作新的上传（新幂等键 + 最新基线）。该操作由用户在 UI 明确发起；
    /// 引擎侧 uploadOne 会带当前 current_version_id 基线提交，409 时按冲突流程处理（不静默覆盖）。
    /// 这里触发一轮同步让所选份进入上传队列；标注为 G-8 简化：不做自动哈希校验的强制覆盖。
    func overwrite(target: ConflictOverwriteTarget) {
        Task {
            _ = await engine.restoreObject(fileID: target == .original
                                           ? (original?.localID ?? UUID())
                                           : copy.localID)
            await engine.syncIfNeeded()
        }
    }

    /// 删除冲突副本=移入回收站（engine 内部走 SyncStore.markLocalDeleted+trashItem）。
    func deleteCopy() async {
        _ = await engine.moveItemToTrash(fileID: copy.localID)
    }
}

extension SyncEngine.ItemSnapshot {
    /// UI 侧便捷判读（deletedAt != nil）。
    var deleted: Bool { deletedAt != nil }
}
