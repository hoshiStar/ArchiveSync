//
//  VersionTimelineTextTests.swift
//  ArchiveSync
//
//  P0-3.2 单元测试：版本时间线时间格式化与分组、类型文案、恢复/撤销文案。
//  覆盖任务卡验收项：跨年、昨天 23:59、今天 00:01 用例正确。
//
//  本工程无 XCTest target（模拟器 runtime 未安装，xcodebuild test 无法运行），
//  沿用 P0-2.4 的 swiftc harness 口径实跑断言（本文件用 @main 入口，不依赖
//  Tests/main.swift，两个 harness 各自单独编译）：
//   cd client/ArchiveSync
//   swiftc Sources/ArchiveSync/Features/Files/VersionTimelineText.swift \
//          Tests/VersionTimelineTextTests.swift \
//          -o ../../../.work/dd/p0-3-ios-timeline/version-timeline-tests
//   <输出二进制路径>   # 退出码 0 = 全部通过
//
//  断言失败时打印 FAIL 与期望/实际值并以非 0 退出；全部通过打印 ALL TESTS PASSED。
//

import Foundation

@main
struct VersionTimelineTextTests {
    static var failures = 0

    static func expectEqual<T: Equatable>(_ actual: T, _ expected: T, _ name: String) {
        if actual == expected {
            print("PASS \(name)")
        } else {
            failures += 1
            print("FAIL \(name): 期望 \(expected)，实际 \(actual)")
        }
    }

    static func expectNil(_ actual: Any?, _ name: String) {
        if actual == nil {
            print("PASS \(name)")
        } else {
            failures += 1
            print("FAIL \(name): 期望 nil，实际 \(String(describing: actual))")
        }
    }

    // 固定日历（东八区，无夏令时），保证用例确定性；同时验证按「本地日历日」分组。
    static func cnCalendar() -> Calendar {
        var c = Calendar(identifier: .gregorian)
        c.timeZone = TimeZone(identifier: "Asia/Shanghai")!
        return c
    }

    static func date(_ y: Int, _ mo: Int, _ d: Int, _ h: Int, _ mi: Int, _ s: Int = 0) -> Date {
        var comps = DateComponents()
        comps.year = y; comps.month = mo; comps.day = d
        comps.hour = h; comps.minute = mi; comps.second = s
        return cnCalendar().date(from: comps)!
    }

    /// 服务端时间戳是 UTC RFC3339；转成字符串以同时验证时区换算。
    static func isoUTC(_ date: Date) -> String {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime]
        f.timeZone = TimeZone(identifier: "UTC")!
        return f.string(from: date)
    }

    static func main() {
        runTimeText()
        runGrouping()
        runKindAndDevice()
        runCopy()
        if failures > 0 {
            print("\(failures) 个断言失败")
            exit(1)
        }
        print("ALL TESTS PASSED")
    }

    // MARK: - 时间文本（今天 HH:mm / 昨天 HH:mm / MM-dd HH:mm）

    static func runTimeText() {
        let cal = cnCalendar()

        // 今天 23:59（边界：同一天但接近零点）。
        let nowA = date(2025, 12, 31, 23, 59)
        expectEqual(VersionTimelineText.timeText(date: nowA, now: nowA, calendar: cal), "今天 23:59", "今天 23:59 边界")
        expectEqual(VersionTimelineText.group(date: nowA, now: nowA, calendar: cal), .today, "同日分组为今天")

        // 今天 00:01（任务卡指定用例）。
        let nowB = date(2026, 1, 1, 8, 0)
        let targetB = date(2026, 1, 1, 0, 1)
        expectEqual(VersionTimelineText.timeText(date: targetB, now: nowB, calendar: cal), "今天 00:01", "今天 00:01")
        expectEqual(VersionTimelineText.group(date: targetB, now: nowB, calendar: cal), .today, "今天 00:01 分组")

        // 昨天 23:59，跨年（任务卡指定用例：now 2026-01-01 00:01 ← target 2025-12-31 23:59）。
        let nowC = date(2026, 1, 1, 0, 1)
        let targetC = date(2025, 12, 31, 23, 59)
        expectEqual(VersionTimelineText.timeText(date: targetC, now: nowC, calendar: cal), "昨天 23:59", "跨年昨天 23:59")
        expectEqual(VersionTimelineText.group(date: targetC, now: nowC, calendar: cal), .yesterday, "跨年昨天分组")

        // 跨年「更早」：不显示年份，MM-dd HH:mm（任务卡格式冻结）。
        let nowD = date(2026, 3, 1, 12, 0)
        expectEqual(VersionTimelineText.timeText(date: targetC, now: nowD, calendar: cal), "12-31 23:59", "跨年更早显示 MM-dd HH:mm")
        expectEqual(VersionTimelineText.group(date: targetC, now: nowD, calendar: cal), .earlier, "跨年更早分组")

        // 同年更早。
        let targetE = date(2026, 11, 20, 15, 5)
        let nowE = date(2026, 11, 28, 9, 0)
        expectEqual(VersionTimelineText.timeText(date: targetE, now: nowE, calendar: cal), "11-20 15:05", "同年更早显示 MM-dd HH:mm")
        expectEqual(VersionTimelineText.group(date: targetE, now: nowE, calendar: cal), .earlier, "同年更早分组")

        // UTC 时间字符串（服务端口径）：2025-12-31T15:59:00Z = 东八区 23:59。
        let raw = isoUTC(targetC)
        expectEqual(VersionTimelineText.timeText(raw, now: nowC, calendar: cal), "昨天 23:59", "UTC 字符串按本地日历换算")
        expectEqual(VersionTimelineText.group(raw, now: nowC, calendar: cal), .yesterday, "UTC 字符串分组")

        // 带小数秒的 RFC3339（Go time.Time 常见输出）。
        expectEqual(VersionTimelineText.timeText("2025-12-31T15:59:00.123456Z", now: nowC, calendar: cal),
                    "昨天 23:59", "带小数秒的时间戳可解析")

        // 解析失败：原样返回、分组为 nil（UI 回退占位）。
        expectEqual(VersionTimelineText.timeText("not-a-date", now: nowC, calendar: cal), "not-a-date", "解析失败原样返回")
        expectNil(VersionTimelineText.group("not-a-date", now: nowC, calendar: cal), "解析失败分组为 nil")
        expectEqual(VersionTimelineText.timeText("", now: nowC, calendar: cal), "", "空串原样返回")
    }

    // MARK: - 分组序（今天 → 昨天 → 更早）与折叠标题

    static func runGrouping() {
        let cal = cnCalendar()
        let now = date(2026, 11, 28, 9, 0)
        let rows = [
            isoUTC(date(2026, 11, 28, 8, 30)),
            isoUTC(date(2026, 11, 28, 0, 1)),
            isoUTC(date(2026, 11, 27, 23, 59)),
            isoUTC(date(2026, 11, 20, 10, 0)),
            isoUTC(date(2025, 12, 31, 23, 59)),
        ]
        var today = 0, yesterday = 0, earlier = 0
        for raw in rows {
            switch VersionTimelineText.group(raw, now: now, calendar: cal) {
            case .today: today += 1
            case .yesterday: yesterday += 1
            case .earlier: earlier += 1
            case nil: failures += 1; print("FAIL 分组序: 行 \(raw) 分组为 nil")
            }
        }
        expectEqual(today, 2, "今天组行数")
        expectEqual(yesterday, 1, "昨天组行数")
        expectEqual(earlier, 2, "更早组行数")

        expectEqual(VersionTimelineText.Group.today.title, "今天", "今天组标题")
        expectEqual(VersionTimelineText.Group.yesterday.title, "昨天", "昨天组标题")
        expectEqual(VersionTimelineText.Group.earlier.title, "更早", "更早组标题")

        expectEqual(VersionTimelineText.earlierToggleTitle(count: 3, expanded: false), "展开更早版本（3）", "更早折叠标题带数量")
        expectEqual(VersionTimelineText.earlierToggleTitle(count: 3, expanded: true), "收起更早版本", "更早展开标题")
    }

    // MARK: - 类型与来源设备文案

    static func runKindAndDevice() {
        // 类型：自动 / 手动 / 会话结束 / 恢复前（术语表词汇）。
        expectEqual(VersionTimelineText.kindText(checkpointKind: "recent", pinned: false), "自动", "recent 显示自动")
        expectEqual(VersionTimelineText.kindText(checkpointKind: "ten_minute", pinned: false), "自动", "ten_minute 显示自动")
        expectEqual(VersionTimelineText.kindText(checkpointKind: "hourly", pinned: false), "自动", "hourly 显示自动")
        expectEqual(VersionTimelineText.kindText(checkpointKind: "daily", pinned: false), "自动", "daily 显示自动")
        expectEqual(VersionTimelineText.kindText(checkpointKind: "manual", pinned: false), "手动", "manual 显示手动")
        expectEqual(VersionTimelineText.kindText(checkpointKind: nil, pinned: true), "手动", "pinned 显示手动")
        expectEqual(VersionTimelineText.kindText(checkpointKind: "pre_restore", pinned: false), "恢复前", "pre_restore 显示恢复前")
        expectEqual(VersionTimelineText.kindText(checkpointKind: "pre_restore", pinned: true), "恢复前", "pre_restore+pinned 显示恢复前而非手动（验收发现①）")
        expectEqual(VersionTimelineText.kindText(checkpointKind: "session_end", pinned: false), "会话结束", "session_end 显示会话结束")
        expectEqual(VersionTimelineText.kindText(checkpointKind: nil, pinned: false), "自动", "kind 缺失显示自动")
        expectEqual(VersionTimelineText.kindText(checkpointKind: "future_kind", pinned: false), "自动", "未知 kind 显示自动")

        // 来自其他设备 → 「来自 设备名」；本设备 / 解析不出 → nil（回退类型文案）。
        expectEqual(VersionTimelineText.deviceText(deviceID: "dev_2", deviceName: "PC-B", localDeviceName: "iPhone"),
                    "来自 PC-B", "其他设备显示来自设备名")
        expectNil(VersionTimelineText.deviceText(deviceID: "dev_1", deviceName: "iPhone", localDeviceName: "iPhone"),
                  "本设备不显示来自")
        expectNil(VersionTimelineText.deviceText(deviceID: nil, deviceName: "PC-B", localDeviceName: "iPhone"),
                  "无设备 ID 不显示来自")
        expectNil(VersionTimelineText.deviceText(deviceID: "dev_2", deviceName: nil, localDeviceName: "iPhone"),
                  "设备名缺失不显示来自")
        expectEqual(VersionTimelineText.deviceText(deviceID: "dev_2", deviceName: "PC-B", localDeviceName: nil),
                    "来自 PC-B", "本机名未知时仍显示来自设备名")
    }

    // MARK: - 恢复 / 撤销文案与撤销窗口

    static func runCopy() {
        // 任务卡冻结文案。
        expectEqual(VersionTimelineText.restoreConfirmMessage,
                    "云端与本机会恢复到该时间点；当前版本会保留，可撤销。", "恢复确认文案")
        expectEqual(VersionTimelineText.restoreSuccessBanner,
                    "已恢复；当前版本已保留", "恢复成功 banner 文案")
        expectEqual(VersionTimelineText.undoNewWritesConfirm,
                    "之后有新存档，撤销会覆盖它们。", "撤销二次确认文案")

        // 撤销窗口 30 分钟。
        expectEqual(VersionTimelineText.undoWindowMinutes, 30, "撤销窗口 30 分钟")
        let base = date(2026, 11, 28, 9, 0)
        expectEqual(VersionTimelineText.undoDeadline(after: base), base.addingTimeInterval(30 * 60), "撤销截止时间")

        // 术语表检查：用户可见文案不出现内部名，也不出现任务卡禁止的「不会新增版本记录」。
        let copies = [
            VersionTimelineText.restoreConfirmTitle,
            VersionTimelineText.restoreConfirmMessage,
            VersionTimelineText.restoreSuccessBanner,
            VersionTimelineText.undoNewWritesTitle,
            VersionTimelineText.undoNewWritesConfirm,
            VersionTimelineText.undoWindowExpiredNote,
            VersionTimelineText.earlierToggleTitle(count: 2, expanded: false),
            VersionTimelineText.earlierToggleTitle(count: 2, expanded: true),
        ]
        for text in copies {
            for banned in ["ver_", "queuedUpload", "object_id", "rollback", "snapshot", "checkpoint",
                           "不会新增版本记录"] {
                if text.contains(banned) {
                    failures += 1
                    print("FAIL 术语表检查: 文案「\(text)」含禁用词 \(banned)")
                }
            }
        }
        print("PASS 术语表检查：恢复/撤销文案无内部名")
    }
}
