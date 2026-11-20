// ChangelogOperation.swift — changelog.operation 六值全集。
// 依据：服务端 0003 迁移 CHECK 约束（migrations/0003*.sql）+ 契约 §4.3；
// entity_type 三值 folder/object/version 与 server/internal/sync/sync.go L33 注释一致。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16）。

import Foundation

/// changelog.operation 六值（tech-spec §8 自查项 3）。
enum ChangelogOperation: String, Codable, CaseIterable {
    case create
    case update
    case delete
    case restore
    case prune
    case purge
}

/// changelog.entity_type 三值。
enum ChangelogEntityType: String, Codable, CaseIterable {
    case folder
    case object
    case version
}
