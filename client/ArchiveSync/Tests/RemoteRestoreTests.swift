//
//  RemoteRestoreTests.swift
//  ArchiveSync
//
//  P1-2.3 单元测试（swiftc harness，沿用 P0 约定）：
//  「恢复到 PC」指令状态机、失败原因人话映射、设备目标过滤与「最近活跃」文案。
//
//  编译运行方式（Mac）：
//    cd client/ArchiveSync
//    mkdir -p ../../../.work/dd/p1-2-ios-remote
//    swiftc Sources/ArchiveSync/Networking/DTO/CommandDTOs.swift \
//           Sources/ArchiveSync/Networking/DTO/PairingDTOs.swift \
//           Sources/ArchiveSync/Networking/DTO/ErrorDTO.swift \
//           Sources/ArchiveSync/Features/Shared/ErrorBanner.swift \
//           Sources/ArchiveSync/Features/Files/VersionTimelineText.swift \
//           Sources/ArchiveSync/Features/Files/RemoteRestoreModel.swift \
//           Tests/RemoteRestoreTests.swift \
//           -o ../../../.work/dd/p1-2-ios-remote/remote-restore-tests
//    ../../../.work/dd/p1-2-ios-remote/remote-restore-tests
//    # 退出码 0 = 全部通过
//
//  覆盖（任务卡验收：swiftc harness 覆盖指令状态机与错误映射断言）：
//  - CommandDTOs：契约 §4.5 视图解码（含 omitempty 空值省略）与创建请求体 snake_case 键。
//  - 指令状态机：queued/running/done/failed/canceled/expired → 状态卡语义与轮询终止判定。
//  - 错误映射：指令失败原因（game_running 等 + unknown 兜底）与创建期错误码进 ErrorText 体系。
//  - 设备目标过滤：剔除已撤销 / iOS（遥控器不是执行者）/ 本机同名兜底；最近活跃倒序。
//  - 术语表纪律：全部用户可见文案不出现 command / payload / restore_request 等内部词。
//

import Foundation

@main
struct RemoteRestoreTestsMain {

    static var failures = 0

    static func expectTrue(_ cond: Bool, _ name: String) {
        if cond {
            print("PASS \(name)")
        } else {
            failures += 1
            print("FAIL \(name)")
        }
    }

    static func expectEqual<T: Equatable>(_ actual: T, _ expected: T, _ name: String) {
        if actual == expected {
            print("PASS \(name)")
        } else {
            failures += 1
            print("FAIL \(name): 期望 \(expected)，实际 \(actual)")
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

    static func expectBannedWords(_ text: String, _ name: String) {
        let banned = ["command", "payload", "restore_request", "device_command",
                      "queued", "pending", "ver_", "object_id", "version_id", "seq"]
        for word in banned where text.lowercased().contains(word) {
            failures += 1
            print("FAIL 术语表检查: 「\(name)」文案含内部词 \(word) → \(text)")
        }
    }

    // MARK: - 指令视图解码（契约 §4.5.4 数组元素 = 详情/动作端点响应体）

    static func testCommandViewDecoding() {
        // 完整视图：拉取响应里 done 指令（result / accepted_at / finished_at 全出现）。
        let full = """
        {"seq":41,"id":"cmd_0123456789abcdef01234567",
         "source_device_id":"dev_phone","target_device_id":"dev_pc",
         "type":"restore_request","status":"done",
         "payload":{"object_id":"obj_1","version_id":"ver_target"},
         "result":{"previous_version_id":"ver_prev"},
         "created_at":"2026-11-28T07:00:00Z",
         "accepted_at":"2026-11-28T07:00:20Z",
         "finished_at":"2026-11-28T07:00:21Z",
         "expires_at":"2026-11-29T07:00:00Z"}
        """
        if let v = try? JSONDecoder().decode(CommandView.self, from: Data(full.utf8)) {
            expectEqual(v.seq, Int64(41), "视图 seq 解码")
            expectEqual(v.id, "cmd_0123456789abcdef01234567", "视图 id 解码")
            expectEqual(v.targetDeviceID, "dev_pc", "视图 target_device_id 解码")
            expectEqual(v.status, "done", "视图 status 解码")
            expectEqual(v.payload.objectID, "obj_1", "视图 payload.object_id 解码")
            expectEqual(v.payload.versionID, "ver_target", "视图 payload.version_id 解码")
            expectEqual(v.result?.previousVersionID, "ver_prev", "视图 result.previous_version_id 解码（done 可撤销提示来源）")
            expectEqual(v.errorCode, nil, "done 视图无 error_code")
        } else {
            failures += 1
            print("FAIL 完整指令视图解码失败")
        }

        // 创建响应视图（契约 §4.5.3）：result / error_code / accepted_at / finished_at
        // omitempty 不出现——解码不得因此失败，也不得假设字段存在。
        let queued = """
        {"seq":42,"id":"cmd_ffffffffffffffffffffffff",
         "source_device_id":"dev_phone","target_device_id":"dev_pc",
         "type":"restore_request","status":"queued",
         "payload":{"object_id":"obj_1","version_id":"ver_2"},
         "created_at":"2026-11-28T07:00:00Z",
         "expires_at":"2026-11-29T07:00:00Z"}
        """
        if let v = try? JSONDecoder().decode(CommandView.self, from: Data(queued.utf8)) {
            expectEqual(v.status, "queued", "创建响应 status=queued")
            expectEqual(v.result, nil, "omitempty：result 缺省解码为 nil")
            expectEqual(v.errorCode, nil, "omitempty：error_code 缺省解码为 nil")
            expectEqual(v.acceptedAt, nil, "omitempty：accepted_at 缺省解码为 nil")
            expectEqual(v.finishedAt, nil, "omitempty：finished_at 缺省解码为 nil")
        } else {
            failures += 1
            print("FAIL omitempty 指令视图解码失败")
        }

        // 失败视图：error_code 出现、result 省略。
        let failed = """
        {"seq":43,"id":"cmd_aaaaaaaaaaaaaaaaaaaaaaaa",
         "source_device_id":"dev_phone","target_device_id":"dev_pc",
         "type":"restore_request","status":"failed",
         "payload":{"object_id":"obj_1","version_id":"ver_2"},
         "error_code":"game_running",
         "created_at":"2026-11-28T07:00:00Z",
         "expires_at":"2026-11-29T07:00:00Z"}
        """
        if let v = try? JSONDecoder().decode(CommandView.self, from: Data(failed.utf8)) {
            expectEqual(v.errorCode, "game_running", "失败视图 error_code 解码")
            expectEqual(v.result, nil, "失败视图无 result")
        } else {
            failures += 1
            print("FAIL 失败指令视图解码失败")
        }

        // 拉取响应（与 changelog 同构）。
        let list = """
        {"since":40,"latest_seq":43,"limit":100,
         "commands":[\(full),\(queued)]}
        """
        if let page = try? JSONDecoder().decode(CommandsResponse.self, from: Data(list.utf8)) {
            expectEqual(page.since, Int64(40), "拉取响应 since 回显")
            expectEqual(page.latestSeq, Int64(43), "拉取响应 latest_seq（按角色过滤）")
            expectEqual(page.limit, 100, "拉取响应 limit 回显")
            expectEqual(page.commands.count, 2, "拉取响应 commands 数组")
        } else {
            failures += 1
            print("FAIL 拉取响应解码失败")
        }
    }

    // MARK: - 创建请求体（契约 §4.5.3：snake_case 三字段）

    static func testCreateRequestEncoding() {
        let req = CommandCreateRequest(targetDeviceID: "dev_pc",
                                       type: CommandType.restoreRequest,
                                       payload: CommandPayload(objectID: "obj_1", versionID: "ver_2"))
        let data = (try? JSONEncoder().encode(req)) ?? Data()
        let json = String(data: data, encoding: .utf8) ?? ""
        expectTrue(json.contains("\"target_device_id\":\"dev_pc\""), "请求体键 target_device_id（snake_case）")
        expectTrue(json.contains("\"type\":\"restore_request\""), "请求体 type=restore_request")
        expectTrue(json.contains("\"object_id\":\"obj_1\""), "请求体 payload.object_id（snake_case）")
        expectTrue(json.contains("\"version_id\":\"ver_2\""), "请求体 payload.version_id（snake_case）")
        expectTrue(!json.contains("targetDeviceID") && !json.contains("objectID"),
                   "请求体不出现驼峰键（服务端 DisallowUnknownFields）")
    }

    // MARK: - 指令状态机（契约 §4.5.2 六状态 → 状态卡）

    static func testCardState() {
        if case .waiting = RemoteRestore.cardState(status: "queued", errorCode: nil) {
            print("PASS queued → 等待 PC 上线")
        } else {
            failures += 1
            print("FAIL queued 应映射 waiting")
        }
        if case .running = RemoteRestore.cardState(status: "running", errorCode: nil) {
            print("PASS running → PC 执行中")
        } else {
            failures += 1
            print("FAIL running 应映射 running")
        }
        if case .done = RemoteRestore.cardState(status: "done", errorCode: nil) {
            print("PASS done → 已恢复")
        } else {
            failures += 1
            print("FAIL done 应映射 done")
        }
        if case .canceled = RemoteRestore.cardState(status: "canceled", errorCode: nil) {
            print("PASS canceled → 已取消")
        } else {
            failures += 1
            print("FAIL canceled 应映射 canceled")
        }
        if case .expired = RemoteRestore.cardState(status: "expired", errorCode: nil) {
            print("PASS expired → 已过期")
        } else {
            failures += 1
            print("FAIL expired 应映射 expired")
        }
        // failed：失败原因进 reason（人话，非原始码）。
        if case .failed(let reason) = RemoteRestore.cardState(status: "failed", errorCode: "game_running") {
            expectContains(reason, "PC 正在运行游戏", "failed(game_running) 原因为人话文案")
        } else {
            failures += 1
            print("FAIL failed 应携带人话原因")
        }
        // 未知状态向前兼容：不崩溃、按未知兜底（卡片给「状态未知」而不是装作排队）。
        if case .unknown = RemoteRestore.cardState(status: "future_state", errorCode: nil) {
            print("PASS 未知 status → unknown 兜底")
        } else {
            failures += 1
            print("FAIL 未知 status 应映射 unknown")
        }
        if case .unknown = RemoteRestore.cardState(status: nil, errorCode: nil) {
            print("PASS status 缺失 → unknown 兜底")
        } else {
            failures += 1
            print("FAIL status 缺失应映射 unknown")
        }

        // 轮询终止判定：终态停轮询，非终态继续。
        expectTrue(RemoteRestore.isTerminal(.done), "done 为终态（停轮询）")
        expectTrue(RemoteRestore.isTerminal(.failed(reason: "x")), "failed 为终态（停轮询）")
        expectTrue(RemoteRestore.isTerminal(.canceled), "canceled 为终态（停轮询）")
        expectTrue(RemoteRestore.isTerminal(.expired), "expired 为终态（停轮询）")
        expectTrue(!RemoteRestore.isTerminal(.waiting), "waiting 非终态（继续轮询）")
        expectTrue(!RemoteRestore.isTerminal(.running), "running 非终态（继续轮询）")
        expectTrue(!RemoteRestore.isTerminal(.unknown), "unknown 非终态（继续轮询，下轮重试）")

        // 前台 5 秒轮询（任务卡冻结值；退后台即停由 UI 层保证）。
        expectEqual(RemoteRestore.pollIntervalSeconds, 5, "前台轮询间隔 5 秒")
    }

    // MARK: - 失败原因与错误码映射（ErrorText 体系）

    static func testErrorMapping() {
        // 推荐集五码 + unknown 全部有人话文案（契约 §4.5.8）。
        for code in ["game_running", "file_locked", "disk_full", "download_failed",
                     "version_pruned", "unknown"] {
            let text = ErrorText.forCommandFailure(code)
            expectTrue(!text.isEmpty, "失败原因 \(code) 有文案")
            expectContains(text, "未执行恢复", "失败原因 \(code) 说明未造成影响")
            expectBannedWords(text, "失败原因 \(code)")
        }

        // game_running 用任务卡冻结措辞。
        expectContains(ErrorText.forCommandFailure("game_running"), "PC 正在运行游戏，未执行恢复",
                       "game_running 冻结措辞")

        // 未知码走三要素兜底（发生了什么 / 影响 / 下一步），不透出原始码。
        let fallback = ErrorText.forCommandFailure("mystery_code_from_future")
        expectContains(fallback, "未执行恢复", "未知失败码兜底说明影响")
        expectContains(fallback, "请", "未知失败码兜底给出下一步")
        expectTrue(!fallback.contains("mystery_code_from_future"), "兜底文案不透出原始码")
        expectEqual(ErrorText.forCommandFailure(nil), ErrorText.forCommandFailure("unknown"),
                    "error_code 缺失按 unknown 兜底")

        // 创建期错误码进 ErrorText.forCode（ErrorBanner 既有体系）。
        for code in ["target_device_revoked", "target_not_capable", "invalid_payload",
                     "object_in_recycle_bin", "version_pruned",
                     "command_not_actionable", "forbidden_device"] {
            let text = ErrorText.forCode(code)
            expectTrue(!text.isEmpty, "创建错误 \(code) 有文案")
            expectBannedWords(text, "创建错误 \(code)")
        }
        // 新码不再是「未知码」兜底（与 internal_error 兜底文案区分开）。
        expectTrue(ErrorText.forCode("target_device_revoked") != ErrorText.forCode("totally_unknown"),
                   "target_device_revoked 不走未知码兜底")
        expectContains(ErrorText.forCode("version_pruned"), "保留范围", "创建期 version_pruned 指向保留范围")
        expectContains(ErrorText.forCode("object_in_recycle_bin"), "回收站", "object_in_recycle_bin 指向回收站")
    }

    // MARK: - 设备目标过滤（GET /devices → 可执行恢复的候选）

    static func device(_ id: String, _ name: String, platform: String,
                       lastSeen: String?, revoked: Bool) -> DeviceView {
        DeviceView(id: id, displayName: name, platform: platform,
                   createdAt: "2026-11-01T00:00:00Z", lastSeenAt: lastSeen,
                   revokedAt: revoked ? "2026-11-20T00:00:00Z" : nil, revoked: revoked)
    }

    static func testRestorableTargets() {
        let devices = [
            device("dev_pc_b", "旧电脑", platform: "windows", lastSeen: "2026-11-10T00:00:00Z", revoked: true),
            device("dev_phone", "我的 iPhone", platform: "iOS", lastSeen: "2026-11-28T08:00:00Z", revoked: false),
            device("dev_ipad", "iPad Air", platform: "ios", lastSeen: "2026-11-28T07:00:00Z", revoked: false),
            device("dev_pc_a", "游戏 PC", platform: "windows", lastSeen: "2026-11-28T06:00:00Z", revoked: false),
            device("dev_pc_c", "备用机", platform: "linux", lastSeen: nil, revoked: false),
            device("dev_darwin", "Mac 备份机", platform: "darwin", lastSeen: "2026-11-15T00:00:00Z", revoked: false),
            // 同名非 iOS 的兜底用例：本机识别以登记名兜底（服务端另有 target≠source 校验）。
            device("dev_same_name", "我的 iPhone", platform: "windows", lastSeen: "2026-11-28T08:00:00Z", revoked: false),
        ]
        let out = RemoteRestore.restorableTargets(from: devices, selfDeviceName: "我的 iPhone")
        let ids = out.map { $0.id }
        expectTrue(!ids.contains("dev_pc_b"), "已撤销设备不出现在目标列表")
        expectTrue(!ids.contains("dev_phone"), "本机（iOS 自己）不出现在目标列表")
        expectTrue(!ids.contains("dev_ipad"), "其他 iOS 设备不出现在目标列表（遥控器不是执行者）")
        expectTrue(!ids.contains("dev_same_name"), "与本机登记名相同的设备被兜底剔除")
        expectTrue(ids.contains("dev_pc_a") && ids.contains("dev_pc_c") && ids.contains("dev_darwin"),
                   "未撤销的电脑全部保留为候选")
        // 最近活跃倒序：最近活跃在前，无记录排最后。
        expectEqual(ids.first, "dev_pc_a", "最近活跃的电脑排最前")
        expectEqual(ids.last, "dev_pc_c", "无活跃记录的电脑排最后")
        expectEqual(out.count, 3, "候选数量正确")
    }

    // MARK: - 「最近活跃」文案（术语表：不承诺在线态）

    static func testLastSeenText() {
        let now = VersionTimelineText.parse("2026-11-28T08:00:00Z")!
        expectEqual(RemoteRestore.lastSeenText("2026-11-28T07:59:50Z", now: now),
                    "最近活跃：刚刚", "10 秒前 → 刚刚")
        expectEqual(RemoteRestore.lastSeenText("2026-11-28T07:55:00Z", now: now),
                    "最近活跃 5 分钟前", "5 分钟前")
        expectEqual(RemoteRestore.lastSeenText("2026-11-28T06:30:00Z", now: now),
                    "最近活跃 1 小时前", "90 分钟前 → 1 小时前")
        expectEqual(RemoteRestore.lastSeenText("2026-11-27T07:00:00Z", now: now),
                    "最近活跃 1 天前", "25 小时前 → 1 天前")
        expectEqual(RemoteRestore.lastSeenText("2026-10-25T08:00:00Z", now: now),
                    "最近活跃：超过 30 天", "34 天前 → 超过 30 天")
        expectEqual(RemoteRestore.lastSeenText(nil, now: now),
                    "最近活跃：暂无记录", "无记录")
        expectEqual(RemoteRestore.lastSeenText("not-a-time", now: now),
                    "最近活跃：暂无记录", "坏时间戳不崩溃、按无记录处理")
        // 不承诺在线：文案不得出现「在线」。
        for text in [RemoteRestore.lastSeenText("2026-11-28T07:59:50Z", now: now),
                     RemoteRestore.lastSeenText(nil, now: now)] {
            expectTrue(!text.contains("在线"), "最近活跃文案不承诺在线态：\(text)")
        }
    }

    // MARK: - 状态卡与确认页文案（术语表纪律）

    static func testCopy() {
        expectEqual(RemoteRestore.waitingTitle, "等待 PC 上线", "queued 卡片标题用术语表措辞")
        expectEqual(RemoteRestore.runningTitle, "PC 执行中", "running 卡片标题")
        expectEqual(RemoteRestore.doneTitle(targetName: "游戏 PC"), "已在 游戏 PC 恢复", "done 标题带目标设备名")
        expectEqual(RemoteRestore.doneTitle(targetName: nil), "已在目标 PC 恢复", "done 标题无设备名兜底")
        expectEqual(RemoteRestore.entryMenuTitle, "恢复到 PC…", "版本行入口措辞（术语表：恢复到 PC）")

        // done + previous_version_id → 可撤销提示（撤销在 PC 侧完成，手机只提示）。
        expectContains(RemoteRestore.undoHintText(hasPreviousVersion: true), "撤销",
                       "done 可撤销提示出现「撤销」")
        expectContains(RemoteRestore.undoHintText(hasPreviousVersion: true), "PC",
                       "done 可撤销提示指明在 PC 上操作")
        expectEqual(RemoteRestore.undoHintText(hasPreviousVersion: false), nil,
                       "无 previous_version_id 不给撤销提示")

        // 全部用户可见文案过术语表检查。
        let copies: [(String, String)] = [
            ("waitingNote", RemoteRestore.waitingNote),
            ("runningNote", RemoteRestore.runningNote),
            ("canceledTitle", RemoteRestore.canceledTitle),
            ("canceledNote", RemoteRestore.canceledNote),
            ("expiredTitle", RemoteRestore.expiredTitle),
            ("expiredNote", RemoteRestore.expiredNote),
            ("unknownTitle", RemoteRestore.unknownTitle),
            ("unknownNote", RemoteRestore.unknownNote),
            ("pollUnavailableNote", RemoteRestore.pollUnavailableNote),
            ("pickerFooter", RemoteRestore.pickerFooter),
            ("confirmGameNote", RemoteRestore.confirmGameNote),
            ("sectionHeader", RemoteRestore.sectionHeader),
            ("pickerTitle", RemoteRestore.pickerTitle),
            ("confirmTitle", RemoteRestore.confirmTitle),
        ]
        for (name, text) in copies {
            expectTrue(!text.isEmpty, "文案 \(name) 非空")
            expectBannedWords(text, name)
        }
    }

    // MARK: - 入口

    static func main() {
        testCommandViewDecoding()
        testCreateRequestEncoding()
        testCardState()
        testErrorMapping()
        testRestorableTargets()
        testLastSeenText()
        testCopy()

        if failures == 0 {
            print("ALL TESTS PASSED")
        } else {
            print("FAILED: \(failures) assertion(s)")
            exit(1)
        }
    }
}
