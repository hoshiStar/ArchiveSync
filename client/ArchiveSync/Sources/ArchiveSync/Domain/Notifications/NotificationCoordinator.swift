//
//  NotificationCoordinator.swift
//  ArchiveSync
//
//  P1-2.4：本地通知协调器（体验 14/16/17 收编卡）。
//  纯逻辑层（NotificationDecision）与实例调度层（NotificationCoordinator）。
//  单元测试见 Tests/NotificationTests.swift（swiftc harness 实跑）。
//
//  依据：P1 任务卡 §5 P1-2.4、P1 §2 术语表、ui-spec §9（E1/E5 设置章节回写）。
//  用户可见文案只用术语表词汇（恢复 / 撤销 / 已备份 / 检查点等），不出现
//  device_command / payload / restore_request / queued 等内部词。
//
//  ── 诚实边界（必须随卡与 ui-spec 一并声明）──────────────────────────────────
//  自建服务器无 APNs 推送通道，本卡全部为**本地通知**：仅 App 前台运行或
//  系统允许的后台刷新窗口内可触发；PC 侧发生的事件（PC 备份失败、PC 接力）
//  iOS 感知不到，不在通知范围。全部文案不暗示「实时推送」。
//  ─────────────────────────────────────────────────────────────────────────
//
//  分层约定（tech-spec §1）：
//  - 本文件不引用 SyncEngine / UI：引擎事件经 SyncEngineEvent 到达
//    handleEngineEvent（组合根 ArchiveSyncApp 把 SyncEngine.shared.eventSink
//    接到 NotificationCoordinator.shared）。
//  - 判定与文案全部在 NotificationDecision（纯函数、可注入 UserDefaults /
//    Calendar / 授权状态），harness 直接断言这一层。
//  - 「恢复到 PC」指令状态迁移的观察点在 FileDetailView 轮询循环
//    （P1-2.3 状态卡数据源，见 remoteCommandStatusChanged 注释）。
//

import Foundation
import UserNotifications

// MARK: - 引擎事件（SyncEngine → 通知协调器的最小出口）

/// 同步引擎事件。SyncEngine 只负责发射（最小回调），判定与文案都在本文件。
enum SyncEngineEvent {
    /// 一轮同步结束。仅引擎实际运行过才发射（未配置服务器 / 令牌缺失不发射——
    /// 那是连接问题不是备份失败，不进连续失败计数）。
    /// - uploadedObjects / downloadedObjects：本轮成功传输的对象数
    ///   （备份证明的「已验证」口径：传输经服务端 content_hash 校验 /
    ///   下载 X-Content-SHA256 校验，成功即通过）。
    case cycleFinished(successful: Bool, uploadedObjects: Int, downloadedObjects: Int, errorText: String?)
    /// 本机恢复 / 撤销结束（rollbackVersion / undoRollback 结果）。
    /// errorText = 三要素里「发生了什么 + 下一步」的人话摘要；nil = 成功。
    case restoreFinished(successful: Bool, isUndo: Bool, fileHint: String?, errorText: String?)
}

// MARK: - 纯逻辑层（判定 + 文案；harness 断言对象）

/// 通知判定与用户可见文案（纯函数：注入 UserDefaults 值 / 授权状态 / 日历，
/// 不触达 UNUserNotificationCenter）。
enum NotificationDecision {

    /// 一条待送达的本地通知（identifier 供 UNNotificationRequest 去重）。
    struct Content: Equatable {
        let identifier: String
        let title: String
        let body: String
    }

    // MARK: 三类通知开关（默认全开，可关）

    /// 开关键（UserDefaults rawValue）。默认全开是任务卡冻结口径。
    enum SwitchKey: String, CaseIterable {
        /// 恢复完成 / 恢复失败（P1-2.3 指令状态迁移 + 本机 rollback/undo 完成路径）。
        case restore = "archivesync.notify.restore"
        /// 备份失败（iOS 自身同步任务连续失败）。
        case backupFailure = "archivesync.notify.backupFailure"
        /// 首次备份成功（仅首次）。
        case firstBackup = "archivesync.notify.firstBackup"

        var defaultValue: Bool { true }
    }

    /// 开关值解析：未写入过 → 默认开；写入过 → 写入值。
    static func switchValue(stored: Bool?, key: SwitchKey) -> Bool {
        stored ?? key.defaultValue
    }

    // MARK: 授权判定（拒绝路径：不崩溃、不重复请求、功能静默降级）

    /// UNAuthorizationStatus.rawValue → 是否可发本地通知。
    /// 0 notDetermined / 1 denied / 2 authorized / 3 provisional / 4 ephemeral。
    static func isAuthorized(_ rawStatus: Int) -> Bool {
        switch rawStatus {
        case 2, 3, 4: return true
        default: return false
        }
    }

    /// 授权请求只发一次的判定：已请求过（含被拒绝）不再请求。
    /// 双保险：系统对已拒绝的 App 也不会再弹（requestAuthorization 直接返回 false）。
    static func shouldRequestAuthorization(hasRequestedBefore: Bool) -> Bool {
        !hasRequestedBefore
    }

    // MARK: 首次备份成功（仅首次）

    /// 触发条件：开关开 + 本轮成功 + 本轮有上传（服务端校验过新备份的内容）
    /// + 从未发过。只发一次由调用方持久化 alreadyNotified 标记保证。
    static func firstBackupDecision(alreadyNotified: Bool,
                                    switchOn: Bool,
                                    cycleSuccessful: Bool,
                                    uploadedObjects: Int) -> Bool {
        guard switchOn, cycleSuccessful, uploadedObjects > 0, !alreadyNotified else { return false }
        return true
    }

    static func firstBackupContent() -> Content {
        Content(identifier: "archivesync.notify.first-backup",
                title: "首次备份成功",
                body: "所选内容已备份到服务器并通过校验。之后的新内容会随同步自动继续备份。")
    }

    // MARK: 备份失败（iOS 自身同步任务连续失败）

    /// 连续失败段状态：count = 连续失败轮数；notified = 本段是否已通知过。
    struct FailureStreak: Equatable {
        var count: Int = 0
        var notified: Bool = false
    }

    /// 连续失败阈值（冻结口径：连续 3 轮失败才算「备份失败」，单轮网络抖动不吵用户）。
    static let backupFailureThreshold = 3

    /// 连续失败判定：成功 → 清零重置；失败 → 计数 +1，达到阈值且本段未发过时通知一次。
    static func nextFailureStreak(_ streak: FailureStreak, cycleSuccessful: Bool) -> (streak: FailureStreak, notify: Bool) {
        if cycleSuccessful {
            return (FailureStreak(), false)
        }
        var next = streak
        next.count += 1
        if next.count >= backupFailureThreshold, !next.notified {
            next.notified = true
            return (next, true)
        }
        return (next, false)
    }

    static func backupFailureContent(count: Int) -> Content {
        Content(identifier: "archivesync.notify.backup-failure",
                title: "备份失败",
                body: "最近 \(count) 轮自动同步都没有成功。本地文件不受影响；打开 App 或联网后会自动重试，失败原因可在「同步」页查看。")
    }

    // MARK: 恢复完成 / 恢复失败

    /// 指令状态字面量：进行中（服务端契约 §4.5.2；内部字面量不出现在用户文案）。
    private static let inFlightStatuses: Set<String> = ["queued", "running"]

    /// 「恢复到 PC」状态迁移 → 通知。只有「进行中 → done / failed」触发：
    /// 终态重复轮询、中间态、取消 / 过期（状态卡自行解释）都不重复打扰。
    /// 失败原因经 ErrorText.forCommandFailure 人话映射，不透出错误码。
    static func restoreTransitionContent(commandID: String,
                                         previousStatus: String?,
                                         newStatus: String?,
                                         targetName: String?,
                                         fileName: String?,
                                         errorCode: String?) -> Content? {
        guard inFlightStatuses.contains(previousStatus ?? "queued") else { return nil }
        switch newStatus {
        case "done":
            let target = (targetName?.isEmpty == false) ? targetName! : "目标 PC"
            let subject: String
            if let name = fileName, !name.isEmpty {
                subject = "已在 \(target) 恢复「\(name)」。"
            } else {
                subject = "已在 \(target) 恢复。"
            }
            return Content(identifier: "archivesync.notify.restore.\(commandID)",
                           title: "恢复完成",
                           body: subject)
        case "failed":
            return Content(identifier: "archivesync.notify.restore.\(commandID)",
                           title: "恢复未完成",
                           body: ErrorText.forCommandFailure(errorCode))
        default:
            return nil
        }
    }

    /// 本机恢复 / 撤销（rollback / undo 完成 banner 的数据源）→ 通知。
    /// reason 为引擎三要素的「发生了什么 + 下一步」摘要；nil = 成功。
    static func localRestoreContent(isUndo: Bool,
                                    successful: Bool,
                                    fileName: String?,
                                    reason: String?) -> Content? {
        let subject: String
        if let name = fileName, !name.isEmpty {
            subject = "「\(name)」"
        } else {
            subject = ""
        }
        switch (isUndo, successful) {
        case (false, true):
            return Content(identifier: "archivesync.notify.local-restore",
                           title: "已恢复",
                           body: "\(subject)已恢复到所选时间点；当前版本已保留，可撤销。")
        case (true, true):
            return Content(identifier: "archivesync.notify.local-restore",
                           title: "已撤销",
                           body: "\(subject)已恢复到恢复前的版本。")
        case (_, false):
            let detail = (reason?.isEmpty == false) ? reason! : "恢复没有完成。"
            return Content(identifier: "archivesync.notify.local-restore",
                           title: "恢复未完成",
                           body: detail)
        }
    }

    // MARK: 签名倒计时（体验 17）

    /// 免费个人签名周期（冻结口径：7 天）。**估算语义**：距到期天数按「首次启动
    /// 日期 + 7 个自然日」估算，是到期提醒不是精确值——重签后周期按重签当天
    /// 重新计算；App 被重签后本 App 无法感知，已到期文案如实指引（见下）。
    static let signaturePeriodDays = 7

    static let signatureCountdownLabel = "签名到期估算"

    static let signatureCountdownFooter = "倒计时按首次启动时间与 7 天周期估算，是提醒不是精确值；重签后周期按重签当天重新计算。到期前 1 天会尝试发一条本地通知（已开启通知权限时）。"

    /// 距签名到期天数（自然日差，按传入日历的本地日计算）：
    /// 到期日 = 首启日（startOfDay）+ 7 天；当天 = 7，前一天 = 1，到期当天 = 0，
    /// 之后为负。同一天内任意时刻重复计算结果稳定（含 23:59）。
    static func daysRemaining(firstLaunch: Date, now: Date, calendar: Calendar) -> Int {
        let launchDay = calendar.startOfDay(for: firstLaunch)
        guard let expiryDay = calendar.date(byAdding: .day,
                                            value: signaturePeriodDays,
                                            to: launchDay) else { return 0 }
        return calendar.dateComponents([.day],
                                       from: calendar.startOfDay(for: now),
                                       to: expiryDay).day ?? 0
    }

    static func signatureCountdownText(daysRemaining: Int) -> String {
        if daysRemaining > 0 {
            return "距签名到期约 \(daysRemaining) 天（7 天周期估算）"
        }
        if daysRemaining == 0 {
            return "签名估算今天到期（7 天周期估算）"
        }
        // App 无法感知重签：已过估算到期日但 App 仍能打开，即说明已重签（UserDefaults
        // 保留了旧首启时间）。文案如实说明估算语义，不假装精确。
        return "已过估算到期日；重签后以重签当天为周期起点（估算仅供参考）"
    }

    /// 到期通知触发窗口：到期前 1 天；当天没打开 App 时到期当天补发；只发一次
    /// （alreadySent 由调用方持久化）。已过期不再补发。
    static func shouldSendExpiryNotice(daysRemaining: Int, alreadySent: Bool) -> Bool {
        guard !alreadySent else { return false }
        return daysRemaining == 1 || daysRemaining == 0
    }

    static func expiryNoticeContent(daysRemaining: Int) -> Content {
        let when = (daysRemaining == 1) ? "约 1 天后到期" : "今天到期"
        return Content(identifier: "archivesync.notify.expiry",
                       title: "签名即将到期",
                       body: "按 7 天周期估算，签名\(when)。如 App 无法打开，请用 Xcode 重新运行重签（重签后周期按重签当天重新计算）。")
    }

    // MARK: 备份证明（体验 14）

    static let backupProofSectionHeader = "备份与签名"

    /// 备份证明数据口径：一轮同步成功 = 该轮全部传输通过了哈希校验
    /// （上传：服务端 content_hash 校验，不符返回 400 自动重传；下载：
    /// X-Content-SHA256 比对）。verifiedAt = 最近一次有传输的成功轮时间；
    /// lastSuccessAt = 最近一次成功轮时间（可能无传输，不能声称「已验证」）。
    static let backupProofFooterNote = "「已验证」= 该轮备份内容通过了传输哈希校验；没有通过校验的备份记录时，只显示上次同步时间，不虚构验证结果。"

    /// 取不到任何数据返回 nil：调用方显示占位（完成首次同步后显示），不虚假展示。
    static func backupProofLine(verifiedAt: Date?, lastSuccessAt: Date?, now: Date, calendar: Calendar) -> String? {
        if let verified = verifiedAt {
            return "上次成功备份 · 已验证 · \(proofTimeText(verified, now: now, calendar: calendar))"
        }
        if let succeeded = lastSuccessAt {
            return "上次同步 \(proofTimeText(succeeded, now: now, calendar: calendar))（暂无已验证的备份记录）"
        }
        return nil
    }

    static let backupProofPlaceholder = "上次成功备份：完成首次同步后显示"

    /// 证明行时间格式（MM-dd HH:mm，本地时区）。
    private static func proofTimeText(_ date: Date, now: Date, calendar: Calendar) -> String {
        let formatter = DateFormatter()
        formatter.dateFormat = "MM-dd HH:mm"
        formatter.locale = Locale(identifier: "en_US_POSIX")
        formatter.timeZone = calendar.timeZone
        return formatter.string(from: date)
    }

    // MARK: 设置页文案常量（E1 通知组 / 指引）

    static let notifySectionHeader = "通知"
    /// 诚实边界措辞（任务卡原文收编）：本地通知 + 触发窗口 + PC 侧事件不在范围。
    static let notifySectionFooter = "本地通知：只在 App 打开期间或系统允许的后台刷新窗口内可能弹出；电脑一侧的事件（如电脑上的备份失败）不在通知范围。关闭的开关立即生效。"
    static let switchRestoreRowTitle = "恢复完成 / 恢复失败"
    static let switchBackupFailureRowTitle = "备份失败"
    static let switchFirstBackupRowTitle = "首次备份成功"
    /// 授权被拒绝后的指引（iOS 15 无法从 App 内直达通知设置页，如实给路径）。
    static let deniedGuidanceText = "通知权限未开启：不会弹出提醒，同步与其他功能不受影响。如需开启，请在 iOS「设置 → 通知 → ArchiveSync」打开「允许通知」；iOS 15 无法从本 App 直达该页。"
    static let openSystemSettingsButtonTitle = "打开系统设置"
}

// MARK: - 实例层（持久化 + 系统通道 + 引擎事件入口）

/// 本地通知协调器（P1-2.4）。组合根 ArchiveSyncApp 把
/// `SyncEngine.shared.eventSink` 接到 `shared.handleEngineEvent`；
/// 引导流在首次配对成功后调用 `requestAuthorizationIfNeededAfterPairing`；
/// 设置页 / 位置页读取开关、授权状态、备份证明与签名倒计时。
///
/// 测试注入口：`deliverHook` / `authorizationProvider` 非 nil 时不触达真实
/// UNUserNotificationCenter（swiftc harness 用；运行时保持 nil）。
final class NotificationCoordinator: ObservableObject {

    static let shared = NotificationCoordinator()

    // MARK: UserDefaults 键（测试预置 / 排查用）

    static let firstLaunchAtKey = "archivesync.app.firstLaunchAt"
    static let expiryNoticeSentKey = "archivesync.notify.expiryNoticeSent"
    static let firstBackupNotifiedKey = "archivesync.notify.firstBackupNotified"
    static let authorizationRequestedKey = "archivesync.notify.authorizationRequested"
    static let verifiedAtKey = "archivesync.backup.verifiedAt"
    static let lastSuccessAtKey = "archivesync.backup.lastSuccessAt"

    /// 授权被拒绝（设置页据此显示「去开启」指引；主线程更新）。
    @Published var authorizationDenied = false

    /// 注入的持久化（harness 用独立 suite；运行时 .standard）。
    let defaults: UserDefaults

    /// 送达出口（测试注入；nil = 真实系统通道）。
    var deliverHook: ((NotificationDecision.Content) -> Void)?

    /// 授权状态读取出口（测试注入；nil = 真实系统通道）。
    var authorizationProvider: ((@escaping (Int) -> Void) -> Void)?

    /// 连续失败段（引擎事件在同步 Task 上下文到达，加锁保护）。
    private let stateLock = NSLock()
    private var failureStreak = NotificationDecision.FailureStreak()

    init(defaults: UserDefaults = .standard) {
        self.defaults = defaults
    }

    // MARK: 授权

    /// 首次配对成功后请求授权（引导流 performVerify 成功路径调用）。
    /// 不在冷启动弹；已请求过（含被拒绝）不再请求——拒绝路径不崩溃、不重复弹，
    /// 功能静默降级（设置页给「去开启」指引）。
    func requestAuthorizationIfNeededAfterPairing() {
        guard NotificationDecision.shouldRequestAuthorization(
            hasRequestedBefore: hasRequestedAuthorization()) else { return }
        markAuthorizationRequested()
        UNUserNotificationCenter.current().requestAuthorization(options: [.alert, .sound, .badge]) { [weak self] granted, _ in
            DispatchQueue.main.async {
                guard let self else { return }
                // 拒绝授权：只更新设置页指引状态，不崩溃、不再弹（系统对已拒绝的
                // App 也不会再弹；「已请求」标记是第二重保险）。
                self.authorizationDenied = !granted
            }
        }
    }

    /// 是否已请求过授权（含被拒绝）。
    func hasRequestedAuthorization() -> Bool {
        defaults.bool(forKey: Self.authorizationRequestedKey)
    }

    /// 落「已请求」标记（首次请求即落，拒绝路径也落）。
    func markAuthorizationRequested() {
        defaults.set(true, forKey: Self.authorizationRequestedKey)
    }

    /// 读取当前授权状态（设置页出现时刷新指引显示；主线程回调）。
    func refreshAuthorizationState() {
        currentAuthorizationStatus { [weak self] raw in
            guard let self else { return }
            self.authorizationDenied = (raw == 1) // denied
        }
    }

    // MARK: 三类开关（设置页读写）

    func isSwitchOn(_ key: NotificationDecision.SwitchKey) -> Bool {
        if defaults.object(forKey: key.rawValue) == nil {
            return key.defaultValue
        }
        return defaults.bool(forKey: key.rawValue)
    }

    func setSwitch(_ key: NotificationDecision.SwitchKey, on: Bool) {
        defaults.set(on, forKey: key.rawValue)
    }

    // MARK: 引擎事件入口

    /// SyncEngine 事件处理（组合根接线；同步 Task 上下文调用，内部自加锁）。
    func handleEngineEvent(_ event: SyncEngineEvent) {
        switch event {
        case let .cycleFinished(successful, uploadedObjects, downloadedObjects, _):
            stateLock.lock()
            let (streak, notifyFailure) = NotificationDecision.nextFailureStreak(
                failureStreak, cycleSuccessful: successful)
            failureStreak = streak
            stateLock.unlock()

            if successful {
                // 备份证明：成功轮时间；有传输的轮才可声称「已验证」（哈希校验通过）。
                let stamp = Date().timeIntervalSince1970
                defaults.set(stamp, forKey: Self.lastSuccessAtKey)
                if uploadedObjects + downloadedObjects > 0 {
                    defaults.set(stamp, forKey: Self.verifiedAtKey)
                }
            }

            if NotificationDecision.firstBackupDecision(
                alreadyNotified: defaults.bool(forKey: Self.firstBackupNotifiedKey),
                switchOn: isSwitchOn(.firstBackup),
                cycleSuccessful: successful,
                uploadedObjects: uploadedObjects) {
                // 先落标记再送达：只发一次（送达通道异常也不重发——宁缺勿滥）。
                defaults.set(true, forKey: Self.firstBackupNotifiedKey)
                deliver(NotificationDecision.firstBackupContent())
            }

            if notifyFailure {
                if isSwitchOn(.backupFailure) {
                    deliver(NotificationDecision.backupFailureContent(count: streak.count))
                } else {
                    // 开关关闭：不送达，但保留「本段未通知」状态——开启后若仍连续
                    // 失败，下一轮触发（关闭期间不触发，开关立即生效）。
                    stateLock.lock()
                    failureStreak.notified = false
                    stateLock.unlock()
                }
            }
            // 顺带评估签名到期提醒（本轮意味着 App 正在前台 / 后台窗口运行）。
            evaluateExpiryNotice()
        case let .restoreFinished(successful, isUndo, fileHint, errorText):
            guard isSwitchOn(.restore) else { return }
            if let content = NotificationDecision.localRestoreContent(isUndo: isUndo,
                                                                      successful: successful,
                                                                      fileName: fileHint,
                                                                      reason: errorText) {
                deliver(content)
            }
        }
    }

    /// 「恢复到 PC」指令状态迁移入口。观察点在 FileDetailView 的前台 5 秒轮询
    /// （P1-2.3 状态卡数据源；同步中心列表只收 queued / running，看不到终态迁移）。
    /// 只有「进行中 → 终态」才可能送达（重复轮询同一终态由判定层挡住）。
    func remoteCommandStatusChanged(commandID: String,
                                    previousStatus: String?,
                                    newStatus: String?,
                                    targetName: String?,
                                    fileName: String?,
                                    errorCode: String?) {
        guard isSwitchOn(.restore) else { return }
        guard let content = NotificationDecision.restoreTransitionContent(
            commandID: commandID,
            previousStatus: previousStatus,
            newStatus: newStatus,
            targetName: targetName,
            fileName: fileName,
            errorCode: errorCode) else { return }
        deliver(content)
    }

    // MARK: 签名倒计时（体验 17）

    /// 首次启动时间：一次写入（首次调用写当前时间，后续只读）。
    /// **估算语义**：App 被重签后本值不会自动更新（重签周期按重签当天重新计算
    /// 是展示口径），已到期文案如实说明，见 NotificationDecision.signatureCountdownText。
    func firstLaunchDate(now: Date = Date(), calendar: Calendar = .current) -> Date {
        if let stored = defaults.object(forKey: Self.firstLaunchAtKey) as? Date {
            return stored
        }
        defaults.set(now, forKey: Self.firstLaunchAtKey)
        return now
    }

    /// E1 / E5 的倒计时行文案（首次读取时落首次启动时间）。
    func signatureCountdownLine(now: Date = Date(), calendar: Calendar = .current) -> String {
        let firstLaunch = firstLaunchDate(now: now, calendar: calendar)
        let days = NotificationDecision.daysRemaining(firstLaunch: firstLaunch,
                                                      now: now, calendar: calendar)
        return NotificationDecision.signatureCountdownText(daysRemaining: days)
    }

    /// 到期前 1 天（错过则到期当天补发）的本地通知，只发一次、仅已授权时。
    /// 触发时机：App 前台激活（scenePhase）与每轮同步结束（本地通知边界内）。
    func evaluateExpiryNotice(now: Date = Date(), calendar: Calendar = .current) {
        let firstLaunch = firstLaunchDate(now: now, calendar: calendar)
        let days = NotificationDecision.daysRemaining(firstLaunch: firstLaunch,
                                                      now: now, calendar: calendar)
        guard NotificationDecision.shouldSendExpiryNotice(
            daysRemaining: days,
            alreadySent: defaults.bool(forKey: Self.expiryNoticeSentKey)) else { return }
        currentAuthorizationStatus { [weak self] raw in
            guard let self else { return }
            guard NotificationDecision.isAuthorized(raw) else { return } // 仅已授权时
            // 先落已发标记再送达：只发一次（标记持久化，跨启动有效）。
            self.defaults.set(true, forKey: Self.expiryNoticeSentKey)
            self.deliver(NotificationDecision.expiryNoticeContent(daysRemaining: days))
        }
    }

    // MARK: 备份证明（体验 14；设置页 / 位置页读取）

    /// 当前备份证明行（无数据返回 nil → 调用方显示占位，不虚假展示）。
    func backupProofLine(now: Date = Date(), calendar: Calendar = .current) -> String? {
        NotificationDecision.backupProofLine(
            verifiedAt: Self.storedDate(defaults, key: Self.verifiedAtKey),
            lastSuccessAt: Self.storedDate(defaults, key: Self.lastSuccessAtKey),
            now: now, calendar: calendar)
    }

    /// 视图便捷入口（static：页面无需持有实例）。
    static func currentBackupProofLine(now: Date = Date(), calendar: Calendar = .current) -> String? {
        shared.backupProofLine(now: now, calendar: calendar)
    }

    private static func storedDate(_ defaults: UserDefaults, key: String) -> Date? {
        (defaults.object(forKey: key) as? NSNumber).map { Date(timeIntervalSince1970: $0.doubleValue) }
    }

    // MARK: 系统通道（运行时；harness 经 hook 注入不触达这里）

    /// 授权状态读取（rawValue；注入优先，否则走系统）。
    private func currentAuthorizationStatus(_ completion: @escaping (Int) -> Void) {
        if let provider = authorizationProvider {
            provider(completion)
            return
        }
        UNUserNotificationCenter.current().getNotificationSettings { settings in
            DispatchQueue.main.async {
                completion(settings.authorizationStatus.rawValue)
            }
        }
    }

    /// 送达：注入优先（harness）；否则先确认已授权再投递系统通道
    /// （未授权时静默跳过——拒绝路径功能降级，不崩溃）。
    private func deliver(_ content: NotificationDecision.Content) {
        if let hook = deliverHook {
            hook(content)
            return
        }
        currentAuthorizationStatus { [weak self] raw in
            guard let self else { return }
            guard NotificationDecision.isAuthorized(raw) else { return }
            self.scheduleViaSystem(content)
        }
    }

    private func scheduleViaSystem(_ content: NotificationDecision.Content) {
        let payload = UNMutableNotificationContent()
        payload.title = content.title
        payload.body = content.body
        let request = UNNotificationRequest(identifier: content.identifier,
                                            content: payload,
                                            trigger: nil) // 立即投递（前台 / 后台窗口内）
        UNUserNotificationCenter.current().add(request)
    }
}
