// FolderSyncMode.swift — 文件夹同步三态（契约 §4：PUT /api/v1/folders/{id} 的
// sync_mode 仅接受这三个字面值，非法值 400 invalid_sync_mode）。
// 设计文档 §14.4：父级开关默认向下继承，子目录可显式覆盖。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16）。

import Foundation

/// 契约 sync_mode 三态；rawValue 与契约字面值逐字一致（tech-spec §8 自查项 3）。
enum FolderSyncMode: String, Codable, CaseIterable {
    /// 「跟随父文件夹」——有效值由最近一个显式设置的祖先决定（根级视为同步根）。
    case inherit
    /// 「同步」——此文件夹及其继承的子文件夹参与同步。
    case sync
    /// 「仅本地」——不同步；远端已有对象保留，停止后续同步。
    case localOnly
}

extension FolderSyncMode {
    /// UI 措辞（ui-spec §4.1 固定措辞）。
    var displayText: String {
        switch self {
        case .inherit: return "跟随父文件夹"
        case .sync: return "同步"
        case .localOnly: return "仅本地"
        }
    }
}
