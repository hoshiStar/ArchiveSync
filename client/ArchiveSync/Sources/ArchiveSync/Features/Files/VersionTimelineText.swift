//
//  VersionTimelineText.swift
//  ArchiveSync
//
//  P0-3.2：版本时间线的纯逻辑层（仅 Foundation，无 UI 依赖）。
//  时间格式化（今天 HH:mm / 昨天 HH:mm / MM-dd HH:mm，按本地日历日分组）、
//  版本类型文案、恢复 / 撤销流程的用户可见文案。
//  单元测试见 Tests/VersionTimelineTextTests.swift（swiftc harness 实跑）。
//
//  依据：P0 任务卡 §5 P0-3.2、术语表（§2）、产品路线图 §版本行主信息、
//  契约 §4.4.2（previous_version_id 撤销语义：30 分钟窗口为客户端约定，
//  服务端恢复前检查点保护期 7 天，均取更严的客户端窗口展示撤销入口）。
//  用户可见文案只用术语表词汇，不出现 ver_ / queuedUpload / object_id 等内部名。
//

import Foundation

/// 版本时间线的文案与分组（P0-3.2）。
enum VersionTimelineText {
    /// 本地日历日分组（今天 / 昨天 / 更早；更早默认折叠是 UI 行为）。
    enum Group: Equatable {
        case today
        case yesterday
        case earlier

        var title: String {
            switch self {
            case .today: return "今天"
            case .yesterday: return "昨天"
            case .earlier: return "更早"
            }
        }
    }

    // MARK: - 时间解析与格式化

    // 服务端时间戳是 RFC3339；Go time.Time 可能带小数秒，两种格式都试。
    private static let fractionalFormatter: ISO8601DateFormatter = {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return f
    }()
    private static let plainFormatter = ISO8601DateFormatter()

    static func parse(_ raw: String) -> Date? {
        fractionalFormatter.date(from: raw) ?? plainFormatter.date(from: raw)
    }

    /// 时钟格式化器；时区取传入日历的时区（测试注入固定日历，运行时取本机）。
    private static func formatter(_ format: String, calendar: Calendar) -> DateFormatter {
        let f = DateFormatter()
        f.dateFormat = format
        f.locale = Locale(identifier: "en_US_POSIX") // MM-dd / HH:mm 数字格式，不随系统语言变化
        f.timeZone = calendar.timeZone
        return f
    }

    /// 相对时间文本：今天 HH:mm / 昨天 HH:mm / 更早 MM-dd HH:mm。
    /// 解析失败原样返回（不猜时间），由 UI 决定占位。
    static func timeText(_ raw: String, now: Date, calendar: Calendar = .current) -> String {
        guard let date = parse(raw) else { return raw }
        return timeText(date: date, now: now, calendar: calendar)
    }

    static func timeText(date: Date, now: Date, calendar: Calendar) -> String {
        let clock = formatter("HH:mm", calendar: calendar)
        if calendar.isDate(date, inSameDayAs: now) {
            return "今天 \(clock.string(from: date))"
        }
        if let yesterday = calendar.date(byAdding: .day, value: -1, to: now),
           calendar.isDate(date, inSameDayAs: yesterday) {
            return "昨天 \(clock.string(from: date))"
        }
        return formatter("MM-dd HH:mm", calendar: calendar).string(from: date)
    }

    /// 按本地日历日分组；解析失败返回 nil（UI 不把坏数据归进任何组）。
    static func group(_ raw: String, now: Date, calendar: Calendar = .current) -> Group? {
        guard let date = parse(raw) else { return nil }
        return group(date: date, now: now, calendar: calendar)
    }

    static func group(date: Date, now: Date, calendar: Calendar) -> Group {
        if calendar.isDate(date, inSameDayAs: now) { return .today }
        if let yesterday = calendar.date(byAdding: .day, value: -1, to: now),
           calendar.isDate(date, inSameDayAs: yesterday) { return .yesterday }
        return .earlier
    }

    // MARK: - 版本类型与来源设备

    /// 版本行的类型文案（任务卡：自动 / 手动 / 会话结束 / 恢复前 / 来自设备名）。
    /// - 恢复前：恢复时自动固定的检查点；服务端恢复保护也置 pinned（P0-3.1），
    ///   先判 kind 再判 pinned，否则恢复产生的版本会误显示「手动」（验收发现①，2026-11-29）。
    /// - 手动：用户手动固定（pinned 或 kind=manual）。
    /// - 会话结束：kind=session_end（服务端尚未产生该取值，前瞻映射，见本卡 notes）。
    /// - 其余（recent / ten_minute / hourly / daily / 未知 / 缺失）→ 自动
    ///   （写入时服务端默认 recent，未知取值按自动处理，不展示内部字面量）。
    static func kindText(checkpointKind: String?, pinned: Bool) -> String {
        if checkpointKind == "pre_restore" { return "恢复前" }
        if pinned || checkpointKind == "manual" { return "手动" }
        switch checkpointKind {
        case "session_end": return "会话结束"
        default: return "自动"
        }
    }

    /// 来自其他设备的版本：类型显示「来自 设备名」；本设备或解析不出 → nil（回退 kindText）。
    static func deviceText(deviceID: String?, deviceName: String?, localDeviceName: String?) -> String? {
        guard let deviceID = deviceID, !deviceID.isEmpty,
              let deviceName = deviceName, !deviceName.isEmpty else { return nil }
        if let local = localDeviceName, !local.isEmpty, deviceName == local { return nil }
        return "来自 \(deviceName)"
    }

    // MARK: - 撤销窗口

    /// 撤销窗口：恢复成功后 30 分钟内可点（任务卡冻结值）。
    static let undoWindowMinutes = 30

    static func undoDeadline(after date: Date) -> Date {
        date.addingTimeInterval(TimeInterval(undoWindowMinutes) * 60)
    }

    // MARK: - 恢复 / 撤销流程文案（任务卡冻结措辞）

    static let restoreConfirmTitle = "恢复到该时间点？"
    static let restoreConfirmMessage = "云端与本机会恢复到该时间点；当前版本会保留，可撤销。"
    static let restoreSuccessBanner = "已恢复；当前版本已保留"
    static let undoButtonTitle = "撤销"
    static let undoNewWritesTitle = "确认撤销？"
    static let undoNewWritesConfirm = "之后有新存档，撤销会覆盖它们。"
    static let undoWindowExpiredNote = "已超过可撤销时限，如需回退请在版本历史中重新恢复。"

    /// 「更早」组的折叠开关标题（默认折叠）。
    static func earlierToggleTitle(count: Int, expanded: Bool) -> String {
        expanded ? "收起更早版本" : "展开更早版本（\(count)）"
    }
}
