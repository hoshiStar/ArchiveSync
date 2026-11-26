// PairingDTOs.swift — 配对与设备 DTO（契约 §0；JSON 键逐字对齐 server/internal/api/auth.go）。
// 奠基事实（tech-spec §2.1）：服务端 decodeJSON 用 DisallowUnknownFields（server.go:291-305），
// 请求体键名拼错/多余 → 400，因此全部请求 DTO 用显式 CodingKeys、键名逐字，不用自动转换策略。
// 时间字段一律 RFC3339 字符串原样解码（转换归 Domain 层，DTO 保持无损可 grep）。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16）。

import Foundation

/// POST /api/v1/pairing/request 响应（auth.go:141-146；该端点无请求体）。
struct PairingCodeResponse: Codable {
    let code: String
    let expiresAt: String
    let expiresInSeconds: Int
    let note: String

    enum CodingKeys: String, CodingKey {
        case code
        case expiresAt = "expires_at"
        case expiresInSeconds = "expires_in_seconds"
        case note
    }
}

/// POST /api/v1/pairing/verify 请求体（auth.go:235-239）。
/// 注意：JSON 键是 device_name（Go 结构体字段名 Device 与 JSON tag 不一致，按 tag 映射）。
struct PairingVerifyRequest: Codable {
    let code: String
    let deviceName: String
    let platform: String
    /// 本地持久化的匿名稳定指纹（B3）：重装/清会话后不变，服务端据此复用设备身份行。
    let deviceFingerprint: String

    enum CodingKeys: String, CodingKey {
        case code
        case deviceName = "device_name"
        case platform
        case deviceFingerprint = "device_fingerprint"
    }
}

/// POST /api/v1/pairing/verify 响应（auth.go:180-185）。
struct PairingVerifyResponse: Codable {
    let token: String
    let tokenType: String      // 固定 "Bearer"
    let expiresAt: String
    let device: DeviceView

    enum CodingKeys: String, CodingKey {
        case token
        case tokenType = "token_type"
        case expiresAt = "expires_at"
        case device
    }
}

/// 设备视图（auth.go:149-157）。
struct DeviceView: Codable {
    let id: String
    let displayName: String
    let platform: String
    let createdAt: String
    let lastSeenAt: String?
    let revokedAt: String?
    let revoked: Bool

    enum CodingKeys: String, CodingKey {
        case id
        case displayName = "display_name"
        case platform
        case createdAt = "created_at"
        case lastSeenAt = "last_seen_at"
        case revokedAt = "revoked_at"
        case revoked
    }
}

/// GET /api/v1/devices 响应（auth.go devicesResponse）。
struct DevicesResponse: Codable {
    let devices: [DeviceView]
}

/// DELETE /api/v1/devices/{id} 响应（auth.go:328-332）。
struct RevokeResponse: Codable {
    let deviceId: String
    let revoked: Bool
    let alreadyRevoked: Bool?   // 重复撤销时的幂等标记

    enum CodingKeys: String, CodingKey {
        case deviceId = "device_id"
        case revoked
        case alreadyRevoked = "already_revoked"
    }
}

/// GET /healthz 响应（server.go:236-267；不在 /api/v1 前缀内，无需令牌）。
/// ui-spec §3.0：预检只看状态码（200/503），不解析本 DTO 语义；结构保留备查。
struct HealthzResponse: Codable {
    let status: String
    let version: String?
    let dataDir: String?
    let database: String?
    let time: String?
    let uptime: Double?

    enum CodingKeys: String, CodingKey {
        case status, version
        case dataDir = "data_dir"
        case database
        case time
        case uptime
    }
}
