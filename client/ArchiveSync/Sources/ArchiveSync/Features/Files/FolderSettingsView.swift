//
//  FolderSettingsView.swift
//  ArchiveSync
//
//  Task #19：B3 文件夹设置（三态 Menu + 有效值 + 覆盖高亮 + 一键恢复 + 新建默认 inherit）。
//  ⚠️ 本源码未经 Mac 编译验证（Task #19）：验收口径为结构审查 + 契约一致性 + 静态自查，
//  Mac + Xcode 编译属后续真机收口，不在本卡范围。
//
//  依据（grep 权威源码留痕）：
//  - 三态措辞 = ui-spec §4（inherit=跟随父文件夹 / sync=同步 / localOnly=仅本地；UI 只发这三个值）。
//  - 覆盖行高亮「已覆盖（父级：…）」+ 一键恢复 = §4 冻结；显示「已覆盖（父级：同步/仅本地）」。
//  - 有效值括注最近显式祖先名 = §4（「同步（继承自：我的存档）」）。
//  - 改「仅本地」提示条 = ui-spec §4 冻结（L246）；
//    父级改回同步提示「有 N 个子文件夹已单独设为仅本地」= §4 冻结（L245）。
//  - B3 选择器用 Menu（iOS 15 兼容，不用 iOS 17 控件——ui-spec §4）。
//  - 三态推导只调 EffectiveSyncEnabled.resolve（白砚预审口径③）。
//

import SwiftUI

/// B3 文件夹设置（sheet；从 B1 行滑动进入）。
struct FolderSettingsView: View {
    let folder: SyncEngine.FolderSnapshot

    @Environment(\.dismiss) private var dismiss
    @State private var selectedMode: FolderSyncMode = .inherit
    @State private var effectiveEnabled = false
    @State private var inheritedFromName: String?
    @State private var localOnlyChildCount = 0
    @State private var saveNotice: String?

    var body: some View {
        Form {
            Section {
                Picker("同步方式", selection: $selectedMode) {
                    Text(FolderSyncMode.inherit.displayText).tag(FolderSyncMode.inherit)
                    Text(FolderSyncMode.sync.displayText).tag(FolderSyncMode.sync)
                    Text(FolderSyncMode.localOnly.displayText).tag(FolderSyncMode.localOnly)
                }
                .pickerStyle(.menu)

                Text(modeExplanation)
                    .font(.footnote)
                    .foregroundColor(.secondary)

                // 覆盖态（sync/localOnly 都是显式覆盖）。
                if selectedMode != .inherit {
                    HStack(spacing: 6) {
                        Image(systemName: "paintbrush.fill")
                            .font(.caption)
                            .foregroundColor(.orange)
                        Text("已覆盖（父级：\(parentModeText)）")
                            .font(.footnote)
                            .foregroundColor(.orange)
                        Spacer()
                        Button("恢复为跟随父文件夹") {
                            selectedMode = .inherit
                            Task { await save(.inherit) }
                        }
                        .font(.footnote)
                    }
                }
            } header: {
                Text("同步到私有云")
            } footer: {
                Text("「跟随父文件夹」表示实际状态由父文件夹决定；父级改变时这里跟着变。")
            }

            // 当前有效值（§4：显示有效值如「同步（继承自：我的存档）」）。
            Section {
                HStack {
                    Text("当前实际状态")
                    Spacer()
                    Text(effectiveText)
                        .foregroundColor(.secondary)
                }
                SyncStatusBadge(status: effectiveEnabled ? "inSync" : "localOnly", showsCaption: true)
            } header: {
                Text("有效值")
            }

            // 改「仅本地」提示条（§4 冻结：保留本地副本、停止后续同步、不自动删远端）。
            if selectedMode == .localOnly {
                Section {
                    InfoBanner(text: "改为「仅本地」后：本地文件全部保留，服务器上已有的对象不会被自动删除，后续修改不再同步。删除远端内容需要你显式操作（进入回收站）。")
                }
                .listRowBackground(Color.clear)
            }

            // 父级视角：有 N 个子文件夹已单独设为仅本地（§4 冻结提示）。
            if localOnlyChildCount > 0 {
                Section {
                    Text("有 \(localOnlyChildCount) 个子文件夹已单独设为仅本地。")
                        .font(.footnote)
                        .foregroundColor(.orange)
                }
                .listRowBackground(Color.clear)
            }

            if let notice = saveNotice {
                Section {
                    ErrorBanner(text: notice)
                }
                .listRowBackground(Color.clear)
            }

            Section {
                Button("保存") {
                    Task { await save(selectedMode) }
                }
            }
        }
        .navigationTitle("文件夹设置")
        .navigationBarTitleDisplayMode(.inline)
        .toolbar {
            ToolbarItem(placement: .navigationBarTrailing) {
                Button("完成") { dismiss() }
            }
        }
        .task {
            await loadState()
        }
    }

    // MARK: 状态

    private func loadState() async {
        let tree = await SyncEngine.shared.fetchFolderTree()
        selectedMode = FolderSyncMode(rawValue: folder.syncMode) ?? .inherit
        // 有效值与最近显式祖先（推导只调 resolve——白砚口径③）。
        effectiveEnabled = EffectiveSyncEnabled.resolve(
            EffectiveSyncEnabled.FolderSnapshot(id: folder.localID,
                                                parentID: folder.parentLocalID,
                                                syncMode: folder.syncMode)
        ) { parentID in
            guard let parentID = parentID,
                  let parent = tree.first(where: { $0.localID == parentID }) else { return nil }
            return EffectiveSyncEnabled.FolderSnapshot(id: parent.localID,
                                                       parentID: parent.parentLocalID,
                                                       syncMode: parent.syncMode)
        }
        inheritedFromName = nil
        if folder.syncMode == FolderSyncMode.inherit.rawValue {
            var cursor = folder.parentLocalID
            while let pid = cursor, let parent = tree.first(where: { $0.localID == pid }) {
                if parent.syncMode != FolderSyncMode.inherit.rawValue {
                    inheritedFromName = parent.name
                    break
                }
                cursor = parent.parentLocalID
            }
        }
        // 父级视角统计（仅当本文件夹存在子级时展示）。
        localOnlyChildCount = tree.filter { $0.parentLocalID == folder.localID }
            .filter { $0.syncMode == FolderSyncMode.localOnly.rawValue }
            .count
    }

    private var parentModeText: String {
        // 父级有效值的措辞（同步/仅本地）。
        effectiveEnabled ? FolderSyncMode.sync.displayText : FolderSyncMode.localOnly.displayText
    }

    private var effectiveText: String {
        if folder.syncMode == FolderSyncMode.inherit.rawValue {
            let base = effectiveEnabled ? FolderSyncMode.sync.displayText : FolderSyncMode.localOnly.displayText
            if let name = inheritedFromName {
                return "\(base)（继承自：\(name)）"
            }
            return base
        }
        return effectiveEnabled ? FolderSyncMode.sync.displayText : FolderSyncMode.localOnly.displayText
    }

    private var modeExplanation: String {
        switch selectedMode {
        case .inherit:
            return "实际状态由父文件夹决定。"
        case .sync:
            return "此文件夹（含其下继承项）会同步到私有云。"
        case .localOnly:
            return "此文件夹只在设备本地保留。"
        }
    }

    // MARK: 保存

    private func save(_ mode: FolderSyncMode) async {
        let ok = await SyncEngine.shared.saveFolderSyncMode(folderLocalID: folder.localID, mode: mode)
        if ok {
            saveNotice = nil
            await loadState()
        } else {
            saveNotice = ErrorText.forCode("invalid_sync_mode")
        }
    }
}
