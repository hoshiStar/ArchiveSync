// CertificateTrust.swift — TLS 错误分类 + 配对前预检（tech-spec §5.2；ui-spec §3.0）。
//
// 策略：不实现 certificate pinning、不做 challenge 覆写（MVP 自建局域网 + 系统级信任
// 已满足威胁模型，设计文档 §14.8 只做 HTTPS/TLS）。ATS 默认策略满足内部 CA 完全信任
// 后的连接（论证见 tech-spec §5.2；Info.plist 不配置 NSAppTransportSecurity 例外）。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16）。

import Foundation

enum CertificateTrust {
    enum PrecheckOutcome {
        /// 200/503 都算「TLS 与 HTTP 通」——健康语义由页面按状态码区分（ui-spec §3.0 只看状态码）。
        case reachable
        /// TLS 握手失败/证书不受信任 → 引导证书信任页（A3）。
        case certificateUntrusted
        /// 网络不可达 / 超时 → 「无法连接服务器」。
        case unreachable
    }

    /// 配对前连通性预检：GET /healthz（无需令牌；只看状态码，不解析响应体语义）。
    static func precheck(baseURL: URL) async -> PrecheckOutcome {
        var req = URLRequest(url: baseURL.appendingPathComponent(APIEndpoints.healthz))
        req.httpMethod = "GET"
        req.timeoutInterval = 10
        do {
            let (_, response) = try await URLSession.shared.data(for: req)
            _ = (response as? HTTPURLResponse)?.statusCode
            return .reachable
        } catch {
            // APIClientError 未实现 Equatable，用模式匹配判定（保持错误枚举冻结，#16）。
            if case APIClientError.certificateUntrusted = APIClient.classify(error) {
                return .certificateUntrusted
            }
            return .unreachable
        }
    }
}
