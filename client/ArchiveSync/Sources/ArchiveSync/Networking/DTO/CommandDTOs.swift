// CommandDTOs.swift — 设备指令队列 DTO（契约 §4.5，P1-2.1 已随服务端实现合入；
// JSON 键逐字对齐 server/internal/api/commands.go 的 commandView / createCommandRequest）。
//
// 服务端 decodeJSON 带 DisallowUnknownFields，请求 DTO 用显式 CodingKeys、键名逐字，
// 不用自动转换策略（同 PairingDTOs 奠基事实）。
// 指令视图空值一律 omitempty（契约评审修订 2）：result / error_code / accepted_at /
// finished_at 为空时字段不出现，不输出 null——解码侧全部可选，不假设字段存在。
// expires_at / created_at / payload 恒出现，按非可选解码（缺字段即服务端违约）。
//
// 用户可见层不直接使用本文件的枚举字面量：状态与失败原因经 Features/Files/
// RemoteRestoreModel 与 ErrorText 映射为术语表文案（UI 不出现 command / payload /
// restore_request 等内部词——P1 任务卡 §2）。

import Foundation

/// 指令类型（契约 §4.5：v1 仅 restore_request 单值起步，CHECK 约束）。
/// 该字面量只用于请求体装配，不进 UI。
enum CommandType {
    static let restoreRequest = "restore_request"
}

/// 指令载荷（契约 §4.5.3：payload {object_id, version_id}；command_store.go CommandPayload）。
struct CommandPayload: Codable, Equatable {
    let objectID: String
    let versionID: String

    enum CodingKeys: String, CodingKey {
        case objectID = "object_id"
        case versionID = "version_id"
    }
}

/// POST /api/v1/commands 请求体（契约 §4.5.3；source 取令牌设备，不在请求体自报）。
struct CommandCreateRequest: Codable {
    let targetDeviceID: String
    let type: String
    let payload: CommandPayload

    enum CodingKeys: String, CodingKey {
        case targetDeviceID = "target_device_id"
        case type
        case payload
    }
}

/// complete 回执结果（契约 §4.5.7：result 原样保存，source 可读）。
/// v1 形状为 {previous_version_id}；服务端原样存储，后续字段向前兼容——解码全可选。
struct CommandResultView: Codable, Equatable {
    let previousVersionID: String?

    enum CodingKeys: String, CodingKey {
        case previousVersionID = "previous_version_id"
    }
}

/// 指令视图（契约 §4.5.4 第 2 条：同时是发起、详情与 accept/complete/fail/cancel
/// 的响应体；与 device_commands 列一一对应，user_id 不回显）。
/// status ∈ queued / running / done / failed / canceled / expired。
/// seq 是单调整数游标（changelog 同款，UUID 不可比较——游标一律用 seq）。
struct CommandView: Codable, Equatable, Identifiable {
    let seq: Int64
    let id: String
    let sourceDeviceID: String
    let targetDeviceID: String
    let type: String
    let status: String
    let payload: CommandPayload
    /// complete 回执（done 时出现；omitempty）。
    let result: CommandResultView?
    /// 失败原因（failed 时出现；omitempty）。取值为契约推荐集五码 + unknown，
    /// 或撤销联动写入的 target_revoked / source_revoked；不是 HTTP 错误码。
    let errorCode: String?
    let createdAt: String
    /// 首次 accept 之后出现（omitempty）。
    let acceptedAt: String?
    /// 四种终态（done/failed/canceled/expired）写入结束时刻（omitempty）。
    let finishedAt: String?
    /// created_at + 24h，只约束 queued。
    let expiresAt: String

    enum CodingKeys: String, CodingKey {
        case seq
        case id
        case sourceDeviceID = "source_device_id"
        case targetDeviceID = "target_device_id"
        case type
        case status
        case payload
        case result
        case errorCode = "error_code"
        case createdAt = "created_at"
        case acceptedAt = "accepted_at"
        case finishedAt = "finished_at"
        case expiresAt = "expires_at"
    }
}

/// GET /api/v1/commands 响应（契约 §4.5.4；与 changelog 响应同构）。
/// latest_seq 是按角色过滤后该角色的最新 seq，仅作参考；翻页以本批最后一条的
/// seq 作下一次 since。
struct CommandsResponse: Codable, Equatable {
    let since: Int64
    let latestSeq: Int64
    let limit: Int
    let commands: [CommandView]

    enum CodingKeys: String, CodingKey {
        case since
        case latestSeq = "latest_seq"
        case limit
        case commands
    }
}
