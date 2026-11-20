// EffectiveSyncEnabled.swift — 文件夹三态继承的有效值推导（tech-spec §3.5）。
// 规则（设计文档 §14.4 + §9 交互约定 + ui-spec §4.2）：
//   沿父链找最近的显式设置（sync / localOnly）；inherit 一路向上；
//   根级 inherit 视为同步根（有效值 = 同步）。
// 纯函数： ancestorLookup 由调用方注入（Core Data 取数或测试桩），便于单测。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16）。

import Foundation

/// 推导所需的最小文件夹快照（与 CDFolder 实体字段对应）。
struct FolderSnapshot {
    let id: UUID
    let parentID: UUID?
    let syncMode: FolderSyncMode
}

enum EffectiveSyncEnabled {
    /// 返回该文件夹的有效同步开关。
    /// - Parameters:
    ///   - folder: 待判定文件夹。
    ///   - ancestorLookup: 按 parentID 取祖先快照（找不到返回 nil；根级 parentID 为 nil）。
    /// - Returns: true = 参与同步；false = 仅本地。
    static func resolve(_ folder: FolderSnapshot,
                        ancestorLookup: (UUID?) -> FolderSnapshot?) -> Bool {
        var current: FolderSnapshot? = folder
        while let f = current {
            switch f.syncMode {
            case .sync:
                return true
            case .localOnly:
                return false
            case .inherit:
                // inherit：继续向上；根级（parentID == nil 且查不到祖先）出循环。
                current = f.parentID.flatMap { ancestorLookup($0) }
            }
        }
        return true // 根级 inherit = 同步根（ui-spec §4.2 四态说明）
    }
}
