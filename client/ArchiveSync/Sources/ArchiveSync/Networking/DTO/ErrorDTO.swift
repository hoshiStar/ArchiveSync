// ErrorDTO.swift — 契约错误响应解析（§1：{"error":"<码>","message":"<中文>"}）。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16）。

import Foundation

/// 服务端错误体（契约 §1 固定形状；服务端绝不泄漏内部原文）。
/// 同时遵循 Error：catch 模式绑定后可直接作为 Error 传入 describe 等摘要函数。
struct APIError: Codable, Error {
    let code: String
    let message: String

    enum CodingKeys: String, CodingKey {
        case code = "error"    // 契约 JSON 键是 "error"
        case message = "message"
    }
}

/// 客户端网络层顶层错误分类（tech-spec §5.1；驱动 ui-spec §3.0 预检分流）。
enum APIClientError: Error {
    /// 服务端返回契约错误体（含 HTTP 状态码）。
    case http(APIError, statusCode: Int)
    /// TLS 证书不受信任（NSURLErrorServerCertificateUntrusted 等）→ 引导证书信任页。
    case certificateUntrusted
    /// 网络不可达 / DNS 失败。
    case offline
    /// 请求超时。
    case timeout
    /// 响应体不符合契约形状（DTO 解码失败）——客户端缺陷或服务端违约。
    case decodeFailed
}
