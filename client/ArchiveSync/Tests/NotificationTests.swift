//
//  NotificationTests.swift
//  ArchiveSync
//
//  P1-2.4 单元测试（swiftc harness，沿用 P0/P1 约定）：
//  三类通知开关的默认值与持久化、签名倒计时计算（跨天 / 23:59 边界 / 同日稳定）、
//  到期前 1 天通知只发一次、首次备份成功只发一次、备份失败连续判定、
//  恢复完成 / 失败的状态迁移判定、授权判定逻辑、备份证明行退化规则，
//  以及全部用户可见文案的术语表禁词断言（不出现内部词、不暗示实时推送）。
//
//  编译运行方式（Mac）：
//    cd client/ArchiveSync
//    mkdir -p ../../../.work/dd/p1-2-ios-notifications
//    swiftc Sources/ArchiveSync/Domain/Notifications/NotificationCoordinator.swift \
//           Sources/ArchiveSync/Networking/DTO/ErrorDTO.swift \
//           Sources/ArchiveSync/Features/Shared/ErrorBanner.swift \
//           Tests/NotificationTests.swift \
//           -o ../../../.work/dd/p1-2-ios-notifications/notification-tests
//    ../../../.work/dd/p1-2-ios-notifications/notification-tests
//    # 退出码 0 = 全部通过
//
//  说明：
//  - 只编译纯逻辑层（NotificationCoordinator.swift 不依赖 UI 与引擎；ErrorBanner.swift
//    提供指令失败原因的人话映射 ErrorText.forCommandFailure）。SyncEngine 的最小回调
//    挂接与各页面接线不在本 harness 编译范围，由 xcodebuild 模拟器编译验证。
//  - 通知授权请求、横幅显示等运行时行为无法在本环境验证：属待模拟器 / 真机项。
//  - 诚实边界（任务卡原文）：自建服务器无 APNs 推送通道，本卡全部为本地通知；
//    PC 侧事件 iOS 感知不到，文案不得暗示「实时推送」——本文件含对应禁词断言。
//

import Foundation

@main
struct NotificationTestsMain {

    static var failures = 0

    static func expectTrue(_ cond: Bool, _ name: String) {
        if cond {
            print("PASS \(name)")
        } else {
            failures += 1
            print("FAIL \(name)")
        }
    }

    static func expectFalse(_ cond: Bool, _ name: String) {
        expectTrue(!cond, name)
    }

    static func expectEqual<T: Equatable>(_ actual: T, _ expected: T, _ name: String) {
        if actual == expected {
            print("PASS \(name)")
        } else {
            failures += 1
            print("FAIL \(name): 期望 \(expected)，实际 \(actual)")
        }
    }

    static func expectNil<T>(_ value: T?, _ name: String) {
        if value == nil {
            print("PASS \(name)")
        } else {
            failures += 1
            print("FAIL \(name): 期望 nil，实际 \(String(describing: value))")
        }
    }

    static func expectContains(_ text: String?, _ needle: String, _ name: String) {
        if let text = text, text.contains(needle) {
            print("PASS \(name)")
        } else {
            failures += 1
            print("FAIL \(name): 文案「\(text ?? "nil")」应包含「\(needle)」")
        }
    }

    // MARK: - 测试基础设施

    /// 固定时区日历（跨天 / 23:59 边界断言需确定性）。
    static func makeCalendar() -> Calendar {
        var c = Calendar(identifier: .gregorian)
        c.timeZone = TimeZone(identifier: "Asia/Shanghai")!
        return c
    }

    static func date(_ y: Int, _ mo: Int, _ d: Int, _ h: Int = 12, _ mi: Int = 0,
                     calendar: Calendar) -> Date {
        calendar.date(from: DateComponents(year: y, month: mo, day: d, hour: h, minute: mi))!
    }

    /// 每次取干净的 UserDefaults suite（持久化读写断言用）。
    static func freshDefaults(_ name: String) -> UserDefaults {
        UserDefaults.standard.removePersistentDomain(forName: name)
        return UserDefaults(suiteName: name)!
    }

    /// 送达收集盒（引用类型：escaping 闭包可捕获）。
    final class DeliverBox {
        var contents: [NotificationDecision.Content] = []
    }

    /// 带注入出口的协调器实例（deliverHook / authorizationProvider 注入后
    /// 不会触达真实 UNUserNotificationCenter，可在命令行 harness 里实跑）。
    static func makeCoordinator(_ suite: String,
                                authStatus: Int,
                                box: DeliverBox) -> NotificationCoordinator {
        let coordinator = NotificationCoordinator(defaults: freshDefaults(suite))
        coordinator.authorizationProvider = { completion in completion(authStatus) }
        coordinator.deliverHook = { box.contents.append($0) }
        return coordinator
    }

    // MARK: - A. 三类通知开关：默认值与持久化读写

    static func testSwitches() {
        // 默认全开（未写入过 UserDefaults 时取默认值）。
        for key in NotificationDecision.SwitchKey.allCases {
            expectTrue(NotificationDecision.switchValue(stored: nil, key: key),
                       "开关 \(key.rawValue) 默认开")
        }
        expectEqual(NotificationDecision.SwitchKey.allCases.count, 3, "共三类通知开关")

        // 写入 false / true 后按写入值。
        expectFalse(NotificationDecision.switchValue(stored: false, key: .restore), "开关写入 false 读 false")
        expectTrue(NotificationDecision.switchValue(stored: true, key: .backupFailure), "开关写入 true 读 true")

        // 协调器实例：默认开 → 关 → 重新实例化仍为关（持久化生效）。
        let suite = "nt-switches"
        let coordinator = NotificationCoordinator(defaults: freshDefaults(suite))
        expectTrue(coordinator.isSwitchOn(.restore), "协调器开关默认开")
        coordinator.setSwitch(.restore, on: false)
        expectFalse(coordinator.isSwitchOn(.restore), "协调器开关关闭后读 false")
        let reopened = NotificationCoordinator(defaults: UserDefaults(suiteName: suite)!)
        expectFalse(reopened.isSwitchOn(.restore), "开关关闭跨实例持久化")
        expectTrue(reopened.isSwitchOn(.firstBackup), "未触碰的开关保持默认开")
    }

    // MARK: - B. 签名倒计时计算（含跨天 / 23:59 边界、同日重复计算稳定）

    static func testCountdownCalculation() {
        let calendar = makeCalendar()
        // 首次启动 2026-11-22 23:59；7 天周期估算到期日 = 11-29。
        let firstLaunch = date(2026, 11, 22, 23, 59, calendar: calendar)

        expectEqual(NotificationDecision.daysRemaining(firstLaunch: firstLaunch,
                                                       now: date(2026, 11, 22, 23, 59, calendar: calendar),
                                                       calendar: calendar),
                    7, "首启当天 23:59 仍算 7 天")
        // 跨天边界：23:59 → 次日 00:01，只减 1 天。
        expectEqual(NotificationDecision.daysRemaining(firstLaunch: firstLaunch,
                                                       now: date(2026, 11, 23, 0, 1, calendar: calendar),
                                                       calendar: calendar),
                    6, "跨天边界（23:59 → 次日 00:01）= 6 天")
        expectEqual(NotificationDecision.daysRemaining(firstLaunch: firstLaunch,
                                                       now: date(2026, 11, 27, 9, 0, calendar: calendar),
                                                       calendar: calendar),
                    2, "到期前 2 天 = 2")
        expectEqual(NotificationDecision.daysRemaining(firstLaunch: firstLaunch,
                                                       now: date(2026, 11, 28, 0, 0, calendar: calendar),
                                                       calendar: calendar),
                    1, "到期前 1 天 = 1")
        // 同日重复计算稳定：同一天 10:00 与 23:59 结果一致。
        let morning = NotificationDecision.daysRemaining(firstLaunch: firstLaunch,
                                                         now: date(2026, 11, 28, 10, 0, calendar: calendar),
                                                         calendar: calendar)
        let lateNight = NotificationDecision.daysRemaining(firstLaunch: firstLaunch,
                                                           now: date(2026, 11, 28, 23, 59, calendar: calendar),
                                                           calendar: calendar)
        expectEqual(morning, lateNight, "同日重复计算稳定（10:00 与 23:59 相同）")
        expectEqual(morning, 1, "同日两时刻均为 1 天")
        expectEqual(NotificationDecision.daysRemaining(firstLaunch: firstLaunch,
                                                       now: date(2026, 11, 29, 12, 0, calendar: calendar),
                                                       calendar: calendar),
                    0, "到期日当天 = 0")
        expectEqual(NotificationDecision.daysRemaining(firstLaunch: firstLaunch,
                                                       now: date(2026, 11, 30, 12, 0, calendar: calendar),
                                                       calendar: calendar),
                    -1, "过期一天 = -1（估算不隐藏过期）")
    }

    // MARK: - C. 首次启动时间：一次写入

    static func testFirstLaunchDate() {
        let suite = "nt-firstlaunch"
        let coordinator = NotificationCoordinator(defaults: freshDefaults(suite))
        let calendar = makeCalendar()
        let t1 = date(2026, 11, 22, 8, 0, calendar: calendar)
        let recorded = coordinator.firstLaunchDate(now: t1, calendar: calendar)
        expectEqual(recorded, t1, "首次调用写入并返回当前时间")
        let later = date(2026, 11, 25, 20, 0, calendar: calendar)
        let again = coordinator.firstLaunchDate(now: later, calendar: calendar)
        expectEqual(again, t1, "再次调用不覆盖（一次写入）")
        let reopened = NotificationCoordinator(defaults: UserDefaults(suiteName: suite)!)
        expectEqual(reopened.firstLaunchDate(now: later, calendar: calendar), t1,
                    "跨实例读取同一首次启动时间")
    }

    // MARK: - D. 倒计时文案与到期通知（只发一次、仅已授权）

    static func testCountdownCopyAndExpiryNotice() {
        expectEqual(NotificationDecision.signatureCountdownText(daysRemaining: 7),
                    "距签名到期约 7 天（7 天周期估算）", "7 天文案")
        expectEqual(NotificationDecision.signatureCountdownText(daysRemaining: 1),
                    "距签名到期约 1 天（7 天周期估算）", "1 天文案")
        expectContains(NotificationDecision.signatureCountdownText(daysRemaining: 0), "今天", "0 天提示今天到期")
        expectContains(NotificationDecision.signatureCountdownText(daysRemaining: -1), "重签", "过期文案指向重签")
        expectContains(NotificationDecision.signatureCountdownFooter, "估算", "倒计时 footer 注明估算语义")
        expectContains(NotificationDecision.signatureCountdownFooter, "提醒", "倒计时 footer 注明是提醒")

        // 触发窗口：到期前 1 天；当天没打开 App 则到期当天补发；只发一次。
        expectTrue(NotificationDecision.shouldSendExpiryNotice(daysRemaining: 1, alreadySent: false),
                   "到期前 1 天触发")
        expectFalse(NotificationDecision.shouldSendExpiryNotice(daysRemaining: 1, alreadySent: true),
                    "已发过不再触发")
        expectTrue(NotificationDecision.shouldSendExpiryNotice(daysRemaining: 0, alreadySent: false),
                   "错过前 1 天时到期当天补发")
        expectFalse(NotificationDecision.shouldSendExpiryNotice(daysRemaining: 0, alreadySent: true),
                    "补发也只发一次")
        expectFalse(NotificationDecision.shouldSendExpiryNotice(daysRemaining: 7, alreadySent: false),
                    "7 天不触发")
        expectFalse(NotificationDecision.shouldSendExpiryNotice(daysRemaining: 2, alreadySent: false),
                    "2 天不触发")
        expectFalse(NotificationDecision.shouldSendExpiryNotice(daysRemaining: -1, alreadySent: false),
                    "已过期不再补发")

        // 到期通知内容：估算语义 + 重签指引，不暗示精确值。
        let content = NotificationDecision.expiryNoticeContent(daysRemaining: 1)
        expectContains(content.body, "估算", "到期通知注明估算")
        expectContains(content.body, "重签", "到期通知给出重签指引")

        // 协调器实跑：仅已授权（2）时送达一次，已发标记持久化。
        let calendar = makeCalendar()
        let now = date(2026, 11, 28, 12, 0, calendar: calendar)

        do {
            let box = DeliverBox()
            let suite = "nt-expiry-authorized"
            let coordinator = makeCoordinator(suite, authStatus: 2, box: box)
            // 预置首启时间使 now 恰为「到期前 1 天」。
            let firstLaunch = date(2026, 11, 22, 12, 0, calendar: calendar)
            coordinator.defaults.set(firstLaunch, forKey: NotificationCoordinator.firstLaunchAtKey)
            coordinator.evaluateExpiryNotice(now: now, calendar: calendar)
            expectEqual(box.contents.count, 1, "到期前 1 天且已授权：送达 1 条")
            expectEqual(box.contents.first?.title, "签名即将到期", "到期通知标题")
            coordinator.evaluateExpiryNotice(now: now, calendar: calendar)
            expectEqual(box.contents.count, 1, "同窗口重复评估不重发")
            let reopened = NotificationCoordinator(defaults: UserDefaults(suiteName: suite)!)
            let box2 = DeliverBox()
            reopened.authorizationProvider = { completion in completion(2) }
            reopened.deliverHook = { box2.contents.append($0) }
            reopened.evaluateExpiryNotice(now: now, calendar: calendar)
            expectEqual(box2.contents.count, 0, "已发标记持久化：新实例不重发")
        }

        do {
            let box = DeliverBox()
            let coordinator = makeCoordinator("nt-expiry-denied", authStatus: 1, box: box)
            let firstLaunch = date(2026, 11, 22, 12, 0, calendar: calendar)
            coordinator.defaults.set(firstLaunch, forKey: NotificationCoordinator.firstLaunchAtKey)
            coordinator.evaluateExpiryNotice(now: now, calendar: calendar)
            expectEqual(box.contents.count, 0, "授权被拒绝（1）：不送达")
        }

        do {
            let box = DeliverBox()
            let coordinator = makeCoordinator("nt-expiry-undetermined", authStatus: 0, box: box)
            let firstLaunch = date(2026, 11, 22, 12, 0, calendar: calendar)
            coordinator.defaults.set(firstLaunch, forKey: NotificationCoordinator.firstLaunchAtKey)
            coordinator.evaluateExpiryNotice(now: now, calendar: calendar)
            expectEqual(box.contents.count, 0, "未询问授权（0）：不送达")
        }
    }

    // MARK: - E. 首次备份成功：仅首次

    static func testFirstBackupOnce() {
        // 纯判定：只在「开关开 + 本轮成功 + 有上传 + 未发过」时触发。
        expectTrue(NotificationDecision.firstBackupDecision(alreadyNotified: false, switchOn: true,
                                                            cycleSuccessful: true, uploadedObjects: 1),
                   "首次备份成功触发")
        expectFalse(NotificationDecision.firstBackupDecision(alreadyNotified: true, switchOn: true,
                                                             cycleSuccessful: true, uploadedObjects: 1),
                    "已发过不重复触发（只发一次）")
        expectFalse(NotificationDecision.firstBackupDecision(alreadyNotified: false, switchOn: false,
                                                             cycleSuccessful: true, uploadedObjects: 1),
                    "开关关闭不触发")
        expectFalse(NotificationDecision.firstBackupDecision(alreadyNotified: false, switchOn: true,
                                                             cycleSuccessful: false, uploadedObjects: 1),
                    "本轮失败不触发")
        expectFalse(NotificationDecision.firstBackupDecision(alreadyNotified: false, switchOn: true,
                                                             cycleSuccessful: true, uploadedObjects: 0),
                    "本轮无上传不算备份成功")

        // 协调器实跑：第一次成功轮送达，之后不再送达；标记持久化。
        let box = DeliverBox()
        let suite = "nt-firstbackup"
        let coordinator = makeCoordinator(suite, authStatus: 2, box: box)
        coordinator.handleEngineEvent(.cycleFinished(successful: false, uploadedObjects: 0,
                                                     downloadedObjects: 0, errorText: "网络不可用"))
        expectEqual(box.contents.count, 0, "失败轮不发首次备份通知")
        coordinator.handleEngineEvent(.cycleFinished(successful: true, uploadedObjects: 2,
                                                     downloadedObjects: 0, errorText: nil))
        expectEqual(box.contents.count, 1, "首个有上传的成功轮送达 1 条")
        expectEqual(box.contents.first?.title, "首次备份成功", "首次备份通知标题")
        coordinator.handleEngineEvent(.cycleFinished(successful: true, uploadedObjects: 3,
                                                     downloadedObjects: 0, errorText: nil))
        expectEqual(box.contents.count, 1, "后续成功轮不重复送达")
        let reopened = NotificationCoordinator(defaults: UserDefaults(suiteName: suite)!)
        let box2 = DeliverBox()
        reopened.authorizationProvider = { completion in completion(2) }
        reopened.deliverHook = { box2.contents.append($0) }
        reopened.handleEngineEvent(.cycleFinished(successful: true, uploadedObjects: 1,
                                                  downloadedObjects: 0, errorText: nil))
        expectEqual(box2.contents.count, 0, "首次备份标记持久化：新实例不重发")
    }

    // MARK: - F. 备份失败：连续失败判定（阈值 3，同段只发一次）

    static func testBackupFailureStreak() {
        var streak = NotificationDecision.FailureStreak()
        var result = NotificationDecision.nextFailureStreak(streak, cycleSuccessful: false)
        expectFalse(result.notify, "连续第 1 轮失败不通知")
        streak = result.streak
        result = NotificationDecision.nextFailureStreak(streak, cycleSuccessful: false)
        expectFalse(result.notify, "连续第 2 轮失败不通知")
        streak = result.streak
        expectEqual(streak.count, 2, "失败计数累计")
        result = NotificationDecision.nextFailureStreak(streak, cycleSuccessful: false)
        expectTrue(result.notify, "连续第 3 轮失败通知")
        expectEqual(result.streak.count, 3, "阈值 = 3（连续失败口径）")
        streak = result.streak
        result = NotificationDecision.nextFailureStreak(streak, cycleSuccessful: false)
        expectFalse(result.notify, "同一段连续失败只通知一次")
        result = NotificationDecision.nextFailureStreak(result.streak, cycleSuccessful: true)
        expectFalse(result.notify, "成功轮不通知")
        expectEqual(result.streak.count, 0, "成功后计数清零")
        expectFalse(result.streak.notified, "成功后重置已发标记")
        var again = NotificationDecision.nextFailureStreak(result.streak, cycleSuccessful: false)
        again = NotificationDecision.nextFailureStreak(again.streak, cycleSuccessful: false)
        let third = NotificationDecision.nextFailureStreak(again.streak, cycleSuccessful: false)
        expectTrue(third.notify, "重新连续失败达到阈值再次通知")

        let content = NotificationDecision.backupFailureContent(count: 3)
        expectEqual(content.title, "备份失败", "备份失败通知标题")
        expectContains(content.body, "3", "通知内容含连续轮数")
        expectContains(content.body, "本地文件不受影响", "通知内容含影响说明")

        // 协调器实跑：开关关闭期间不触发；开启后若仍连续失败则在下轮触发。
        let boxOff = DeliverBox()
        let suite = "nt-backupfail-off"
        let offCoordinator = makeCoordinator(suite, authStatus: 2, box: boxOff)
        offCoordinator.setSwitch(.backupFailure, on: false)
        for _ in 0..<3 {
            offCoordinator.handleEngineEvent(.cycleFinished(successful: false, uploadedObjects: 0,
                                                            downloadedObjects: 0, errorText: "连接超时"))
        }
        expectEqual(boxOff.contents.count, 0, "备份失败开关关闭：连续失败不通知")
        offCoordinator.setSwitch(.backupFailure, on: true)
        offCoordinator.handleEngineEvent(.cycleFinished(successful: false, uploadedObjects: 0,
                                                        downloadedObjects: 0, errorText: "连接超时"))
        expectEqual(boxOff.contents.count, 1, "开关重新开启后仍在连续失败：下一轮触发 1 条")
        offCoordinator.handleEngineEvent(.cycleFinished(successful: false, uploadedObjects: 0,
                                                        downloadedObjects: 0, errorText: "连接超时"))
        expectEqual(boxOff.contents.count, 1, "同一段连续失败不重复通知")

        // 开关常开：恰在第 3 轮送达 1 条。
        let boxOn = DeliverBox()
        let onCoordinator = makeCoordinator("nt-backupfail-on", authStatus: 2, box: boxOn)
        for _ in 0..<3 {
            onCoordinator.handleEngineEvent(.cycleFinished(successful: false, uploadedObjects: 0,
                                                           downloadedObjects: 0, errorText: nil))
        }
        expectEqual(boxOn.contents.count, 1, "开关常开：第 3 轮连续失败送达 1 条")
        onCoordinator.handleEngineEvent(.cycleFinished(successful: true, uploadedObjects: 0,
                                                       downloadedObjects: 0, errorText: nil))
        for _ in 0..<3 {
            onCoordinator.handleEngineEvent(.cycleFinished(successful: false, uploadedObjects: 0,
                                                           downloadedObjects: 0, errorText: nil))
        }
        expectEqual(boxOn.contents.count, 2, "成功清零后再次连续失败可再次通知")
    }

    // MARK: - G. 恢复完成 / 恢复失败

    static func testRestoreNotifications() {
        // 「恢复到 PC」状态迁移：只有非终态 → done / failed 才通知。
        let done = NotificationDecision.restoreTransitionContent(commandID: "c1",
                                                                 previousStatus: "queued",
                                                                 newStatus: "done",
                                                                 targetName: "书房电脑",
                                                                 fileName: "存档.bin",
                                                                 errorCode: nil)
        expectEqual(done?.title, "恢复完成", "恢复完成通知标题")
        expectContains(done?.body, "书房电脑", "完成通知含目标设备名")
        expectContains(done?.body, "存档.bin", "完成通知含文件名")

        let doneRunning = NotificationDecision.restoreTransitionContent(commandID: "c1",
                                                                        previousStatus: "running",
                                                                        newStatus: "done",
                                                                        targetName: nil,
                                                                        fileName: nil,
                                                                        errorCode: nil)
        expectTrue(doneRunning != nil, "running → done 也触发")
        expectContains(doneRunning?.body, "目标", "设备名缺失时兜底目标电脑")

        let doneRepeat = NotificationDecision.restoreTransitionContent(commandID: "c1",
                                                                       previousStatus: "done",
                                                                       newStatus: "done",
                                                                       targetName: nil,
                                                                       fileName: nil,
                                                                       errorCode: nil)
        expectNil(doneRepeat, "终态重复轮询不重复通知")

        let failed = NotificationDecision.restoreTransitionContent(commandID: "c1",
                                                                   previousStatus: "queued",
                                                                   newStatus: "failed",
                                                                   targetName: "书房电脑",
                                                                   fileName: "存档.bin",
                                                                   errorCode: "game_running")
        expectEqual(failed?.title, "恢复未完成", "恢复失败通知标题")
        expectEqual(failed?.body, ErrorText.forCommandFailure("game_running"),
                    "失败通知原因经人话映射（错误码不透出）")

        expectNil(NotificationDecision.restoreTransitionContent(commandID: "c1",
                                                                previousStatus: "queued",
                                                                newStatus: "running",
                                                                targetName: nil, fileName: nil, errorCode: nil),
                  "中间态（执行中）不通知")
        expectNil(NotificationDecision.restoreTransitionContent(commandID: "c1",
                                                                previousStatus: "queued",
                                                                newStatus: "canceled",
                                                                targetName: nil, fileName: nil, errorCode: nil),
                  "取消不通知（状态卡自行解释）")
        expectNil(NotificationDecision.restoreTransitionContent(commandID: "c1",
                                                                previousStatus: "queued",
                                                                newStatus: "expired",
                                                                targetName: nil, fileName: nil, errorCode: nil),
                  "过期不通知（状态卡自行解释）")
        expectNil(NotificationDecision.restoreTransitionContent(commandID: "c1",
                                                                previousStatus: "failed",
                                                                newStatus: "failed",
                                                                targetName: nil, fileName: nil, errorCode: nil),
                  "失败终态重复轮询不重复通知")

        // 本机恢复 / 撤销（rollback / undo 完成路径）。
        let localDone = NotificationDecision.localRestoreContent(isUndo: false, successful: true,
                                                                 fileName: "存档.bin", reason: nil)
        expectEqual(localDone?.title, "已恢复", "本机恢复完成标题")
        expectContains(localDone?.body, "存档.bin", "本机恢复完成含文件名")
        expectContains(localDone?.body, "可撤销", "本机恢复完成提示可撤销")

        let undoDone = NotificationDecision.localRestoreContent(isUndo: true, successful: true,
                                                                fileName: "存档.bin", reason: nil)
        expectEqual(undoDone?.title, "已撤销", "撤销完成标题")

        let localFailed = NotificationDecision.localRestoreContent(isUndo: false, successful: false,
                                                                   fileName: "存档.bin",
                                                                   reason: "服务器暂时不可用，稍后重试。本地功能不受影响。")
        expectEqual(localFailed?.title, "恢复未完成", "本机恢复失败标题")
        expectContains(localFailed?.body, "服务器暂时不可用", "失败通知含人话原因")

        // 协调器实跑：恢复开关关闭 → 恢复类通知一律不触发。
        let box = DeliverBox()
        let coordinator = makeCoordinator("nt-restore-off", authStatus: 2, box: box)
        coordinator.setSwitch(.restore, on: false)
        coordinator.remoteCommandStatusChanged(commandID: "c1", previousStatus: "queued",
                                               newStatus: "done", targetName: "书房电脑",
                                               fileName: "存档.bin", errorCode: nil)
        coordinator.handleEngineEvent(.restoreFinished(successful: true, isUndo: false,
                                                       fileHint: "存档.bin", errorText: nil))
        expectEqual(box.contents.count, 0, "恢复开关关闭：状态迁移与本机恢复均不通知")

        coordinator.setSwitch(.restore, on: true)
        coordinator.remoteCommandStatusChanged(commandID: "c1", previousStatus: "queued",
                                               newStatus: "done", targetName: "书房电脑",
                                               fileName: "存档.bin", errorCode: nil)
        expectEqual(box.contents.count, 1, "恢复开关开启：状态迁移触发通知")
        coordinator.remoteCommandStatusChanged(commandID: "c1", previousStatus: "done",
                                               newStatus: "done", targetName: "书房电脑",
                                               fileName: "存档.bin", errorCode: nil)
        expectEqual(box.contents.count, 1, "同一终态不重复通知")
        coordinator.handleEngineEvent(.restoreFinished(successful: false, isUndo: true,
                                                       fileHint: "存档.bin",
                                                       errorText: "该时间点已超出保留范围。"))
        expectEqual(box.contents.count, 2, "撤销失败也走恢复失败通知")
        expectEqual(box.contents.last?.title, "恢复未完成", "撤销失败通知标题")
    }

    // MARK: - H. 授权判定逻辑（拒绝路径：不崩溃、不重复请求）

    static func testAuthorizationDecision() {
        // UNAuthorizationStatus raw：0 notDetermined / 1 denied / 2 authorized / 3 provisional / 4 ephemeral。
        expectFalse(NotificationDecision.isAuthorized(0), "未询问授权不发送")
        expectFalse(NotificationDecision.isAuthorized(1), "拒绝授权不发送")
        expectTrue(NotificationDecision.isAuthorized(2), "已授权发送")
        expectTrue(NotificationDecision.isAuthorized(3), "临时授权发送")
        expectTrue(NotificationDecision.isAuthorized(4), "短时授权发送")

        // 授权请求只发一次：配对成功后首次请求；已请求过不再请求（不重复弹）。
        expectTrue(NotificationDecision.shouldRequestAuthorization(hasRequestedBefore: false),
                   "未请求过：首次配对成功后请求")
        expectFalse(NotificationDecision.shouldRequestAuthorization(hasRequestedBefore: true),
                    "已请求过：不重复请求（拒绝后靠系统不重弹 + 此标记双保险）")

        // 标记持久化：第一次请求即落「已请求」标记（拒绝路径也落）。
        let suite = "nt-auth"
        let coordinator = NotificationCoordinator(defaults: freshDefaults(suite))
        expectTrue(NotificationDecision.shouldRequestAuthorization(
            hasRequestedBefore: coordinator.hasRequestedAuthorization()), "新实例未请求过")
        coordinator.markAuthorizationRequested()
        expectFalse(NotificationDecision.shouldRequestAuthorization(
            hasRequestedBefore: coordinator.hasRequestedAuthorization()), "标记后判定为已请求")
        let reopened = NotificationCoordinator(defaults: UserDefaults(suiteName: suite)!)
        expectTrue(reopened.hasRequestedAuthorization(), "已请求标记持久化")
    }

    // MARK: - I. 备份证明行（取不到数据不做虚假展示）

    static func testBackupProof() {
        let calendar = makeCalendar()
        let verified = date(2026, 11, 28, 14, 30, calendar: calendar)
        let succeeded = date(2026, 11, 29, 9, 0, calendar: calendar)

        let verifiedLine = NotificationDecision.backupProofLine(verifiedAt: verified,
                                                                lastSuccessAt: nil,
                                                                now: succeeded, calendar: calendar)
        expectContains(verifiedLine, "上次成功备份", "已验证行含「上次成功备份」")
        expectContains(verifiedLine, "已验证", "已验证行含「已验证」")
        expectContains(verifiedLine, "11-28 14:30", "已验证行含时间")

        let degradedLine = NotificationDecision.backupProofLine(verifiedAt: nil,
                                                                lastSuccessAt: succeeded,
                                                                now: succeeded, calendar: calendar)
        expectContains(degradedLine, "上次同步", "退化行显示上次同步时间")
        expectContains(degradedLine, "暂无已验证", "退化行注明暂无已验证记录（不虚假展示）")

        expectNil(NotificationDecision.backupProofLine(verifiedAt: nil, lastSuccessAt: nil,
                                                       now: succeeded, calendar: calendar),
                  "全无数据返回 nil（由占位文案承担）")
        expectContains(NotificationDecision.backupProofPlaceholder, "首次同步", "占位文案指向首次同步")

        // 协调器实跑：成功轮落「已验证」时间；失败轮不清空；无传输成功轮只更新成功时间。
        let suite = "nt-proof"
        let coordinator = makeCoordinator(suite, authStatus: 2, box: DeliverBox())
        let now1 = date(2026, 11, 28, 10, 0, calendar: calendar)
        coordinator.handleEngineEvent(.cycleFinished(successful: true, uploadedObjects: 1,
                                                     downloadedObjects: 0, errorText: nil))
        let line1 = coordinator.backupProofLine(now: now1, calendar: calendar)
        expectContains(line1, "已验证", "有上传的成功轮 → 已验证")

        let offCoordinator = NotificationCoordinator(defaults: freshDefaults("nt-proof-off"))
        offCoordinator.handleEngineEvent(.cycleFinished(successful: false, uploadedObjects: 0,
                                                        downloadedObjects: 0, errorText: "x"))
        expectNil(offCoordinator.backupProofLine(now: now1, calendar: calendar),
                  "失败轮不写备份证明")

        let degradedCoordinator = NotificationCoordinator(defaults: freshDefaults("nt-proof-degraded"))
        degradedCoordinator.handleEngineEvent(.cycleFinished(successful: true, uploadedObjects: 0,
                                                             downloadedObjects: 0, errorText: nil))
        let degraded = degradedCoordinator.backupProofLine(now: now1, calendar: calendar)
        expectContains(degraded, "暂无已验证", "无传输的成功轮退化为上次同步时间并注明")
    }

    // MARK: - J. 术语表禁词断言（用户可见文案）

    static func testBannedWords() {
        // 禁词：内部词（术语表约定）+ 暗示实时推送的词（诚实边界）。
        let banned = ["payload", "device_command", "restore_request", "queued", "running",
                      "canceled", "expired", "ver_", "object_id", "rollback", "push",
                      "推送", "实时", "APNs", "notification", "endpoint"]
        let bannedReasons = "禁词（内部词 / 暗示实时推送）"

        // 通知内容：覆盖各场景的生成文案。
        var samples: [(String, String?)] = []
        samples.append(("首次备份通知", NotificationDecision.firstBackupContent().body))
        samples.append(("备份失败通知", NotificationDecision.backupFailureContent(count: 3).body))
        samples.append(("到期通知", NotificationDecision.expiryNoticeContent(daysRemaining: 1).body))
        samples.append(("到期通知(当天)", NotificationDecision.expiryNoticeContent(daysRemaining: 0).body))
        samples.append(("恢复完成(远程)", NotificationDecision.restoreTransitionContent(commandID: "c", previousStatus: "queued", newStatus: "done", targetName: "PC-X", fileName: "f", errorCode: nil)?.body))
        samples.append(("恢复完成(无文件名)", NotificationDecision.restoreTransitionContent(commandID: "c", previousStatus: nil, newStatus: "done", targetName: nil, fileName: nil, errorCode: nil)?.body))
        for code in ["game_running", "file_locked", "disk_full", "download_failed", "version_pruned", "mystery"] {
            samples.append(("恢复失败(\(code))", NotificationDecision.restoreTransitionContent(commandID: "c", previousStatus: "queued", newStatus: "failed", targetName: nil, fileName: nil, errorCode: code)?.body))
        }
        samples.append(("本机恢复完成", NotificationDecision.localRestoreContent(isUndo: false, successful: true, fileName: "f", reason: nil)?.body))
        samples.append(("本机恢复完成(无文件名)", NotificationDecision.localRestoreContent(isUndo: false, successful: true, fileName: nil, reason: nil)?.body))
        samples.append(("撤销完成", NotificationDecision.localRestoreContent(isUndo: true, successful: true, fileName: "f", reason: nil)?.body))
        samples.append(("本机恢复失败", NotificationDecision.localRestoreContent(isUndo: false, successful: false, fileName: "f", reason: "连接超时，稍后自动重试")?.body))
        samples.append(("本机恢复失败(无原因)", NotificationDecision.localRestoreContent(isUndo: false, successful: false, fileName: nil, reason: nil)?.body))
        samples.append(("倒计时(7)", NotificationDecision.signatureCountdownText(daysRemaining: 7)))
        samples.append(("倒计时(1)", NotificationDecision.signatureCountdownText(daysRemaining: 1)))
        samples.append(("倒计时(0)", NotificationDecision.signatureCountdownText(daysRemaining: 0)))
        samples.append(("倒计时(-1)", NotificationDecision.signatureCountdownText(daysRemaining: -1)))
        samples.append(("倒计时footer", NotificationDecision.signatureCountdownFooter))
        samples.append(("备份证明(已验证)", NotificationDecision.backupProofLine(verifiedAt: date(2026, 11, 28, 14, 30, calendar: makeCalendar()), lastSuccessAt: nil, now: date(2026, 11, 29, 9, 0, calendar: makeCalendar()), calendar: makeCalendar())))
        samples.append(("备份证明(退化)", NotificationDecision.backupProofLine(verifiedAt: nil, lastSuccessAt: date(2026, 11, 29, 9, 0, calendar: makeCalendar()), now: date(2026, 11, 29, 9, 0, calendar: makeCalendar()), calendar: makeCalendar())))
        samples.append(("备份证明占位", NotificationDecision.backupProofPlaceholder))

        // 设置页静态文案常量。
        samples.append(("通知组标题", NotificationDecision.notifySectionHeader))
        samples.append(("通知组footer", NotificationDecision.notifySectionFooter))
        samples.append(("恢复开关行", NotificationDecision.switchRestoreRowTitle))
        samples.append(("备份失败开关行", NotificationDecision.switchBackupFailureRowTitle))
        samples.append(("首次备份开关行", NotificationDecision.switchFirstBackupRowTitle))
        samples.append(("拒绝指引", NotificationDecision.deniedGuidanceText))
        samples.append(("去开启按钮", NotificationDecision.openSystemSettingsButtonTitle))
        samples.append(("备份与签名组标题", NotificationDecision.backupProofSectionHeader))
        samples.append(("签名行标签", NotificationDecision.signatureCountdownLabel))
        samples.append(("备份证明说明", NotificationDecision.backupProofFooterNote))

        for (name, text) in samples {
            guard let text = text else {
                failures += 1
                print("FAIL 术语表检查: \(name) 文案为 nil")
                continue
            }
            for word in banned where text.lowercased().contains(word.lowercased()) {
                failures += 1
                print("FAIL \(bannedReasons): 「\(name)」文案含「\(word)」→ \(text)")
            }
        }
        expectTrue(samples.count >= 25, "禁词断言覆盖 \(samples.count) 段文案")

        // 诚实边界正向断言：通知组 footer 明确「本地通知」边界，不承诺实时推送。
        expectContains(NotificationDecision.notifySectionFooter, "本地通知", "通知组 footer 说明本地通知")
        expectContains(NotificationDecision.notifySectionFooter, "App", "通知组 footer 说明触发窗口")
        expectContains(NotificationDecision.deniedGuidanceText, "设置 → 通知", "拒绝指引给系统设置路径")
        expectContains(NotificationDecision.deniedGuidanceText, "无法", "拒绝指引如实说明 iOS 15 无法直达")
    }

    // MARK: - 入口

    static func main() {
        testSwitches()
        testCountdownCalculation()
        testFirstLaunchDate()
        testCountdownCopyAndExpiryNotice()
        testFirstBackupOnce()
        testBackupFailureStreak()
        testRestoreNotifications()
        testAuthorizationDecision()
        testBackupProof()
        testBannedWords()

        if failures > 0 {
            print("\(failures) 个断言失败")
            exit(1)
        }
        print("ALL TESTS PASSED")
    }
}
