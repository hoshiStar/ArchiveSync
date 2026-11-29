//
//  VersionLabelsTests.swift
//  ArchiveSync
//
//  P0-2.4 单元测试：版本徽标与保留策略文案的中文映射。
//
//  本工程暂无 XCTest target（模拟器 runtime 未安装，xcodebuild test 无法运行），
//  这里用 swiftc 直接编译被测文件与本文件为 macOS 可执行 harness 实跑断言：
//   cd client/ArchiveSync
//   swiftc Sources/ArchiveSync/Features/Files/VersionLabels.swift \
//          Tests/VersionLabelsTests.swift \
//          -o ../../../.work/dd/p0-2-ios-labels/version-labels-tests
//   <输出二进制路径>   # 退出码 0 = 全部通过
//
//  断言失败时打印 FAIL 与期望/实际值并以非 0 退出；全部通过打印 ALL TESTS PASSED。
//

import Foundation

var failures = 0

func expectEqual(_ actual: String?, _ expected: String, _ name: String) {
    if actual == expected {
        print("PASS \(name)")
    } else {
        failures += 1
        print("FAIL \(name): 期望 \(expected)，实际 \(actual ?? "nil")")
    }
}

func expectNil(_ actual: VersionLabels.Badge?, _ name: String) {
    if actual == nil {
        print("PASS \(name)")
    } else {
        failures += 1
        print("FAIL \(name): 期望无徽标，实际 \(String(describing: actual?.text))")
    }
}

func expectTone(_ badge: VersionLabels.Badge?, _ tone: VersionLabels.Tone, _ name: String) {
    if badge?.tone == tone {
        print("PASS \(name)")
    } else {
        failures += 1
        print("FAIL \(name): 期望 tone \(tone)，实际 \(String(describing: badge?.tone))")
    }
}

// MARK: - 徽标映射（版本行）

// 已固定：pinned=true 时显示「已固定」（绿），VoiceOver 读「已固定版本」；
// 例外：pre_restore（服务端恢复保护同样置 pinned，验收发现①）→「恢复前」优先。
expectEqual(VersionLabels.badge(pinned: true, checkpointKind: "daily", isCurrent: false)?.text, "已固定", "pinned=true 显示已固定")
expectEqual(VersionLabels.badge(pinned: true, checkpointKind: "daily", isCurrent: false)?.accessibilityLabel, "已固定版本", "已固定徽标 VoiceOver 读完整文案")
expectTone(VersionLabels.badge(pinned: true, checkpointKind: "recent", isCurrent: false), .green, "已固定徽标为绿色")
expectEqual(VersionLabels.badge(pinned: true, checkpointKind: "pre_restore", isCurrent: false)?.text, "恢复前", "pre_restore+pinned 显示恢复前而非已固定")
expectTone(VersionLabels.badge(pinned: true, checkpointKind: "pre_restore", isCurrent: false), .gray, "恢复前徽标为灰色")

// 检查点：ten_minute / hourly / daily → 「检查点」（灰），VoiceOver 读「检查点版本」。
expectEqual(VersionLabels.badge(pinned: false, checkpointKind: "ten_minute", isCurrent: false)?.text, "检查点", "ten_minute 显示检查点")
expectEqual(VersionLabels.badge(pinned: false, checkpointKind: "hourly", isCurrent: false)?.text, "检查点", "hourly 显示检查点")
expectEqual(VersionLabels.badge(pinned: false, checkpointKind: "daily", isCurrent: false)?.text, "检查点", "daily 显示检查点")
expectEqual(VersionLabels.badge(pinned: false, checkpointKind: "daily", isCurrent: false)?.accessibilityLabel, "检查点版本", "检查点徽标 VoiceOver 读完整文案")
expectTone(VersionLabels.badge(pinned: false, checkpointKind: "hourly", isCurrent: false), .gray, "检查点徽标为灰色")

// recent → 「最近」；当前版本不再重复 kind 徽标（保留「当前」）。
expectEqual(VersionLabels.badge(pinned: false, checkpointKind: "recent", isCurrent: false)?.text, "最近", "recent 显示最近")
expectNil(VersionLabels.badge(pinned: false, checkpointKind: "recent", isCurrent: true), "当前版本的 recent 不重复显示徽标")

// manual = 用户手动固定（术语表「已固定」）。
expectEqual(VersionLabels.badge(pinned: false, checkpointKind: "manual", isCurrent: false)?.text, "已固定", "manual 显示已固定")
expectTone(VersionLabels.badge(pinned: false, checkpointKind: "manual", isCurrent: false), .green, "manual 徽标为绿色")

// pre_restore = 恢复前版本（P0-3.1 服务端字段，客户端提前映射中文）。
expectEqual(VersionLabels.badge(pinned: false, checkpointKind: "pre_restore", isCurrent: false)?.text, "恢复前", "pre_restore 显示恢复前")

// 未知 kind 不崩溃、显示「历史」。
expectEqual(VersionLabels.badge(pinned: false, checkpointKind: "mystery_kind", isCurrent: false)?.text, "历史", "未知 kind 显示历史")
expectEqual(VersionLabels.badge(pinned: false, checkpointKind: nil, isCurrent: false)?.text, "历史", "kind 缺失显示历史")
expectEqual(VersionLabels.badge(pinned: false, checkpointKind: "", isCurrent: false)?.text, "历史", "kind 空串显示历史")
expectEqual(VersionLabels.badge(pinned: false, checkpointKind: "mystery_kind", isCurrent: false)?.accessibilityLabel, "历史版本", "历史徽标 VoiceOver 读完整文案")

// 当前版本 + 未知 kind 仍显示「历史」（不崩溃）。
expectEqual(VersionLabels.badge(pinned: false, checkpointKind: "mystery_kind", isCurrent: true)?.text, "历史", "当前版本未知 kind 仍显示历史")

// 所有徽标文案不出现内部名（术语表约定）。
for kind in ["recent", "ten_minute", "hourly", "daily", "manual", "pre_restore", "", nil, "mystery"] {
    let badge = VersionLabels.badge(pinned: false, checkpointKind: kind, isCurrent: false)
    let pinnedBadge = VersionLabels.badge(pinned: true, checkpointKind: kind, isCurrent: false)
    for text in [badge?.text, badge?.accessibilityLabel, pinnedBadge?.text, pinnedBadge?.accessibilityLabel] {
        if let text = text {
            for banned in ["ver_", "queuedUpload", "object_id", "pin", "snapshot", "backup"] {
                if text.contains(banned) {
                    failures += 1
                    print("FAIL 术语表检查: 文案「\(text)」含内部名 \(banned)")
                }
            }
        }
    }
}
print("PASS 术语表检查：徽标文案无内部名")

// MARK: - 保留策略 footer 文案

// tiered → 分层文案（任务卡原文）。
expectEqual(VersionLabels.retentionFooter(mode: "tiered", maxVersions: nil, retainedLimit: 5),
            "近 1 小时每 10 分钟、近 24 小时每小时、近 30 天每天各留 1 个。", "tiered 显示分层文案")

// count → 5 版文案（沿用旧口径）。
expectEqual(VersionLabels.retentionFooter(mode: "count", maxVersions: 5, retainedLimit: 5),
            "服务端仅保留最近 5 个版本，更早的修改已取不回。", "count 显示 5 版文案")

// 旧服务端（无 retention 字段）回退 count 口径，用 retainedLimit。
expectEqual(VersionLabels.retentionFooter(mode: nil, maxVersions: nil, retainedLimit: 5),
            "服务端仅保留最近 5 个版本，更早的修改已取不回。", "retention 缺失回退 count 文案")

// 未知 mode 一律回退 count 口径（不崩溃、不展示内部字面量）。
expectEqual(VersionLabels.retentionFooter(mode: "future_mode", maxVersions: nil, retainedLimit: 5),
            "服务端仅保留最近 5 个版本，更早的修改已取不回。", "未知 mode 回退 count 文案")
expectEqual(VersionLabels.retentionFooter(mode: "", maxVersions: nil, retainedLimit: 5),
            "服务端仅保留最近 5 个版本，更早的修改已取不回。", "mode 空串回退 count 文案")

// count 时优先用服务端下发的 max_versions。
expectEqual(VersionLabels.retentionFooter(mode: "count", maxVersions: 3, retainedLimit: 5),
            "服务端仅保留最近 3 个版本，更早的修改已取不回。", "count 使用 max_versions")

// footer 文案不出现内部名。
for text in [
    VersionLabels.retentionFooter(mode: "tiered", maxVersions: nil, retainedLimit: 5),
    VersionLabels.retentionFooter(mode: "count", maxVersions: 5, retainedLimit: 5),
    VersionLabels.retentionFooter(mode: nil, maxVersions: nil, retainedLimit: 5),
] {
    for banned in ["ver_", "queuedUpload", "object_id", "tiered", "count", "checkpoint"] {
        if text.contains(banned) {
            failures += 1
            print("FAIL 术语表检查: footer「\(text)」含内部名 \(banned)")
        }
    }
}
print("PASS 术语表检查：footer 文案无内部名")

if failures > 0 {
    print("\(failures) 个断言失败")
    exit(1)
}
print("ALL TESTS PASSED")
