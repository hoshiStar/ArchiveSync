//
//  VersionLabels.swift
//  ArchiveSync
//
//  P0-2.4：版本徽标与保留策略文案的统一中文映射。
//  纯逻辑（仅 Foundation，无 UI 依赖），表现层（颜色/字体）在 FileDetailView 映射；
//  单元测试见 Tests/VersionLabelsTests.swift。
//
//  依据：P0 任务卡 §4 P0-2.4、术语表（§2）、服务端契约
//  GET /api/v1/objects/{id}/versions 的 pinned / checkpoint_kind / retention 字段。
//  用户可见文案只用术语表词汇，不出现内部枚举字面量（recent / ten_minute /
//  hourly / daily / manual / pre_restore / count / tiered 等）。
//

import Foundation

/// 版本徽标与保留策略 footer 的统一映射（P0-2.4）。
enum VersionLabels {
    /// 徽标色调；View 层映射为 SwiftUI Color。
    enum Tone: Equatable {
        case green
        case gray
    }

    /// 版本行上的一个徽标。
    struct Badge: Equatable {
        let text: String
        let tone: Tone
        /// VoiceOver 朗读的完整说法（如「已固定版本」，不读内部名）。
        let accessibilityLabel: String
    }

    /// 单个版本行的徽标。规则：
    /// - pre_restore → 「恢复前」（灰）；服务端恢复保护也置 pinned（P0-3.1），但术语上
    ///   它是「恢复前」而非用户手动「已固定」，先判 kind 再判 pinned（验收发现①，2026-11-29）。
    /// - pinned=true → 「已固定」（绿），无论其余 checkpoint_kind；VoiceOver「已固定版本」。
    /// - manual = 用户手动固定 → 同「已固定」（术语表：用户手动 pin 即「已固定」）。
    /// - ten_minute / hourly / daily → 「检查点」（灰）；VoiceOver「检查点版本」。
    /// - recent → 「最近」；当前版本不再重复 kind 徽标（「当前」已足够）。
    /// - 其余未知 kind / 缺失 → 「历史」，不崩溃；VoiceOver「历史版本」。
    static func badge(pinned: Bool, checkpointKind: String?, isCurrent: Bool) -> Badge? {
        if checkpointKind == "pre_restore" {
            return Badge(text: "恢复前", tone: .gray, accessibilityLabel: "恢复前版本")
        }
        if pinned || checkpointKind == "manual" {
            return Badge(text: "已固定", tone: .green, accessibilityLabel: "已固定版本")
        }
        switch checkpointKind {
        case "recent":
            return isCurrent
                ? nil
                : Badge(text: "最近", tone: .gray, accessibilityLabel: "最近版本")
        case "ten_minute", "hourly", "daily":
            return Badge(text: "检查点", tone: .gray, accessibilityLabel: "检查点版本")
        default:
            return Badge(text: "历史", tone: .gray, accessibilityLabel: "历史版本")
        }
    }

    /// 版本历史 section footer 的保留策略说明。
    /// - tiered → 分层文案（任务卡 §4 原文）。
    /// - count / 未知 / 缺失 → 5 版文案；版本数优先用服务端下发的 max_versions，
    ///   缺失时回退 retainedLimit（契约：count 模式两者一致）。
    static func retentionFooter(mode: String?, maxVersions: Int?, retainedLimit: Int) -> String {
        if mode == "tiered" {
            return "近 1 小时每 10 分钟、近 24 小时每小时、近 30 天每天各留 1 个。"
        }
        let limit = maxVersions ?? (retainedLimit > 0 ? retainedLimit : 5)
        return "服务端仅保留最近 \(limit) 个版本，更早的修改已取不回。"
    }
}
