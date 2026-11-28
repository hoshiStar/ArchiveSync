//
//  RemoteRestoreModel.swift
//  ArchiveSync
//
//  P1-2.3：「恢复到 PC」（远程恢复）的纯逻辑层（仅 Foundation，无 UI 依赖）。
//  指令状态卡状态机（契约 §4.5.2 六状态）、目标设备过滤、「最近活跃」文案、
//  确认页与状态卡的用户可见文案。
//  单元测试见 Tests/RemoteRestoreTests.swift（swiftc harness 实跑）。
//
//  依据：P1 任务卡 §5 P1-2.3、P1 §2 术语表（恢复到 PC / 等待 PC 上线 / 最近活跃，
//  不要写成 remote restore / queued / online）、契约 §4.5（指令视图字段、失败原因
//  推荐集五码 + unknown）、§4.4.2 第 4 条（恢复前检查点固定 7 天 → 撤销提示口径）。
//  用户可见文案只用术语表词汇，不出现 command / payload / restore_request /
//  queued / expired 等内部词与枚举字面量。
//
//  失败原因的文案落点：ErrorText.forCommandFailure（ErrorBanner.swift，错误文案
//  字典的唯一落点）——本层状态机调用它，harness 同时编译两文件做断言。
//

import Foundation

/// 「恢复到 PC」的状态机与文案（P1-2.3）。
enum RemoteRestore {

    // MARK: - 轮询（诚实边界：服务端不做推送，App 前台 5 秒轮询，退后台即停）

    /// 前台轮询间隔（任务卡冻结值：App 前台期间 5 秒轮询 GET /commands/{id}）。
    static let pollIntervalSeconds = 5

    // MARK: - 状态卡状态机（契约 §4.5.2 六状态 → 页面卡片语义）

    /// 状态卡展示状态。failed 携带人话原因（经 ErrorText.forCommandFailure 映射，
    /// 不透出原始错误码——P6 不泄漏内部细节）。
    enum CardState: Equatable {
        /// 指令已排队，等待目标 PC 上线拉取。
        case waiting
        /// 目标 PC 已接手、执行中。
        case running
        /// 已在目标 PC 恢复完成。
        case done
        /// 执行失败（reason = 人话原因，卡片提供重试入口）。
        case failed(reason: String)
        /// 已取消（source 主动取消，或设备撤销联动取消）。
        case canceled
        /// 已过期（排队超过 24 小时未被拉取，服务端惰性置为过期）。
        case expired
        /// 服务端出现未知状态：向前兼容，按「状态未知」展示并继续轮询，不装作排队。
        case unknown
    }

    /// 指令状态字面量 → 卡片状态。未知/缺失状态按 unknown 兜底（不崩溃）。
    static func cardState(status: String?, errorCode: String?) -> CardState {
        switch status {
        case "queued": return .waiting
        case "running": return .running
        case "done": return .done
        case "failed": return .failed(reason: ErrorText.forCommandFailure(errorCode))
        case "canceled": return .canceled
        case "expired": return .expired
        default: return .unknown
        }
    }

    /// 是否终态：轮询到终态即停（waiting / running / unknown 继续轮询）。
    static func isTerminal(_ state: CardState) -> Bool {
        switch state {
        case .done, .failed, .canceled, .expired: return true
        case .waiting, .running, .unknown: return false
        }
    }

    // MARK: - 状态卡文案

    static let sectionHeader = "恢复到 PC"
    static let entryMenuTitle = "恢复到 PC…"
    static let waitingTitle = "等待 PC 上线"
    static let waitingNote = "恢复已排队，目标 PC 上线后会自动执行。"
    static let runningTitle = "PC 执行中"
    static let runningNote = "目标 PC 正在执行恢复。"
    static let canceledTitle = "恢复已取消"
    static let canceledNote = "排队中的恢复已取消（PC 被撤销或发起方取消）。"
    static let expiredTitle = "恢复已过期"
    static let expiredNote = "排队超过 24 小时未被 PC 拉取，已自动过期。请重新发起。"
    static let unknownTitle = "状态未知"
    static let unknownNote = "服务器返回了未识别的状态。App 在前台时会继续自动查询。"
    static let pollUnavailableNote = "暂无法获取最新状态；App 在前台时会自动重试。"
    static let retryTitle = "重试"

    /// done 卡片标题（已在 PC-X 恢复；设备名解析不出时兜底）。
    static func doneTitle(targetName: String?) -> String {
        if let targetName = targetName, !targetName.isEmpty {
            return "已在 \(targetName) 恢复"
        }
        return "已在目标 PC 恢复"
    }

    /// done 且携带恢复前版本（previous_version_id）时的可撤销提示。
    /// 撤销仍在 PC 侧完成，手机只提示（任务卡 ③）；无恢复前版本不给提示。
    static func undoHintText(hasPreviousVersion: Bool) -> String? {
        guard hasPreviousVersion else { return nil }
        return "恢复前的内容已在 PC 上保留 7 天；如需撤销，请在 PC 上操作。"
    }

    // MARK: - 设备选择（GET /devices 过滤；契约 §4.5.3 能力口径）

    /// 可执行「恢复到 PC」的目标候选：
    /// - 剔除已撤销设备（revoked）；
    /// - 剔除 iOS 设备（iOS 是遥控器不是执行者，契约 §4.5.3 校验 4 的客户端预过滤）；
    /// - 兜底剔除与本机登记名相同的设备（服务端另有 target≠source 校验，这里是
    ///   防御性预过滤——服务端按 display_name 无法识别哪台是本机）。
    /// 排序：最近活跃倒序（无记录排最后），同批按名称稳定排序。
    static func restorableTargets(from devices: [DeviceView], selfDeviceName: String?) -> [DeviceView] {
        let eligible = devices.filter { d in
            if d.revoked { return false }
            if d.platform.lowercased() == "ios" { return false }
            if let selfName = selfDeviceName, !selfName.isEmpty, d.displayName == selfName {
                return false
            }
            return true
        }
        return eligible.sorted { a, b in
            let aSeen = a.lastSeenAt.flatMap { VersionTimelineText.parse($0) }
            let bSeen = b.lastSeenAt.flatMap { VersionTimelineText.parse($0) }
            switch (aSeen, bSeen) {
            case let (aDate?, bDate?): return aDate > bDate
            case (.some, .none): return true      // 有记录在前
            case (.none, .some): return false     // 无记录在后
            case (.none, .none): return a.displayName < b.displayName
            }
        }
    }

    /// 「最近活跃 X 分钟前」（术语表：用 last_seen_at 表达在线近似态，不承诺在线）。
    /// 解析失败按无记录处理，不猜时间。
    static func lastSeenText(_ lastSeenAt: String?, now: Date) -> String {
        guard let raw = lastSeenAt, let date = VersionTimelineText.parse(raw) else {
            return "最近活跃：暂无记录"
        }
        let minutes = Int(now.timeIntervalSince(date) / 60)
        if minutes < 1 { return "最近活跃：刚刚" }
        if minutes < 60 { return "最近活跃 \(minutes) 分钟前" }
        let hours = minutes / 60
        if hours < 24 { return "最近活跃 \(hours) 小时前" }
        let days = hours / 24
        if days < 30 { return "最近活跃 \(days) 天前" }
        return "最近活跃：超过 30 天"
    }

    // MARK: - 设备选择页与确认页文案

    static let pickerTitle = "选择电脑"
    static let pickerLoading = "正在获取设备列表…"
    static let pickerEmpty = "没有可用的电脑。先在 PC 上完成配对登记，再回到这里发起恢复。"
    static let pickerRetry = "重新加载"
    static let pickerFooter = "恢复由目标 PC 执行；PC 离线时恢复会排队，上线后自动执行。这里不承诺在线状态。"
    static let confirmTitle = "确认恢复到 PC"
    static let confirmGameNote = "PC 执行恢复时游戏需处于关闭状态；游戏运行中 PC 会拒绝执行并说明原因。"
    static let confirmSubmitTitle = "恢复到 PC"
    static let confirmCancelTitle = "取消"
    static let backTitle = "返回"
    static let confirmRowVersionTime = "恢复到的时间点"
    static let confirmRowVersionSize = "该时间点的大小"
    static let confirmRowTargetDevice = "执行恢复的设备"
}
