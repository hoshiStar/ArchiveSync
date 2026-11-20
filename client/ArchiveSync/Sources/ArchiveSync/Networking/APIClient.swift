// APIClient.swift — 网络层核心（tech-spec §5：URLSession + async/await；请求组装/
// Bearer 注入/错误分类）。本卡交付骨架：请求组装与错误分类为完整实现，具体端点
// 封装方法按里程碑补齐（每个端点一个方法，全部走 requestJSON/requestBody 流程）。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16）。

import Foundation

/// 服务器连接配置（引导完成后持久化于 Keychain/本地，不含明文凭据）。
struct ServerConfig {
    /// 形如 https://192.168.1.10:8443（Caddy 终结 HTTPS；Go 服务不直接对局域网暴露）。
    var baseURL: URL
    /// Keychain 中会话令牌的引用键（令牌本体不进此处）。
    var tokenKeychainKey: String = "archivesync.session_token"
}

/// 契约客户端（tech-spec §5.1）。默认会话用于元数据与前台传输；
/// 后台会话（isDiscretionary）待里程碑 5 接入。
final class APIClient {
    static let shared = APIClient()

    private let session: URLSession
    /// 服务器配置与令牌存取由引导流写入；骨架期以可注入替代。
    var config: ServerConfig?
    /// 令牌提供者（KeychainStore 实现；返回 nil = 未配对）。
    var tokenProvider: (() -> String?)?

    init() {
        let cfg = URLSessionConfiguration.default
        cfg.timeoutIntervalForRequest = 60     // 分块请求粒度 60s 足够（tech-spec §5.1）
        cfg.timeoutIntervalForResource = 600
        cfg.waitsForConnectivity = true
        cfg.requestCachePolicy = .reloadIgnoringLocalCacheData
        self.session = URLSession(configuration: cfg)
    }

    // MARK: - 错误分类（tech-spec §5.1；驱动 ui-spec §3.0 预检分流）

    /// URLError → APIClientError（证书类单独分流到引导证书页）。
    static func classify(_ error: Error) -> APIClientError {
        let ue = error as NSError
        if ue.domain == NSURLErrorDomain {
            switch ue.code {
            case NSURLErrorServerCertificateUntrusted,
                 NSURLErrorSecureConnectionFailed:
                return .certificateUntrusted
            case NSURLErrorNotConnectedToInternet,
                 NSURLErrorNetworkConnectionLost,
                 NSURLErrorCannotFindHost,
                 NSURLErrorCannotConnectToHost,
                 NSURLErrorDNSLookupFailed:
                return .offline
            case NSURLErrorTimedOut:
                return .timeout
            default:
                return .offline
            }
        }
        return .decodeFailed
    }

    // MARK: - 请求组装

    /// 组装带可选 Bearer 的基础请求。
    func makeRequest(path: String, method: String, token: Bool) throws -> URLRequest {
        guard let base = config?.baseURL else {
            throw APIClientError.offline // 未配置服务器视同离线（本地功能不受影响）
        }
        var req = URLRequest(url: URL(string: base.absoluteString + path)!)
        req.httpMethod = method
        req.timeoutInterval = 60
        if token, let t = tokenProvider?() {
            req.setValue("Bearer \(t)", forHTTPHeaderField: "Authorization")
        }
        return req
    }
    // MARK: - JSON 往返（契约 §1）

    /// JSON 元数据请求：编码请求体（显式 CodingKeys DTO）、解码响应、按契约解析错误体。
    func requestJSON<Req: Encodable, Res: Decodable>(_ reqDTO: Req?,
                                                     expect: Res.Type,
                                                     path: String,
                                                     method: String,
                                                     token: Bool) async throws -> Res {
        var req = try makeRequest(path: path, method: method, token: token)
        if let dto = reqDTO {
            let encoder = JSONEncoder()
            encoder.outputFormatting = [] // 契约不要求格式化；字段名由 CodingKeys 决定
            req.httpBody = try encoder.encode(dto)
            req.setValue("application/json; charset=utf-8", forHTTPHeaderField: "Content-Type")
        }
        return try await run(req, expect: expect)
    }

    /// 无请求体的 JSON 请求。
    func requestJSON<Res: Decodable>(expect: Res.Type,
                                     path: String,
                                     method: String,
                                     token: Bool) async throws -> Res {
        let req = try makeRequest(path: path, method: method, token: token)
        return try await run(req, expect: expect)
    }

    private func run<Res: Decodable>(_ req: URLRequest, expect: Res.Type) async throws -> Res {
        let (data, response) = try await session.data(for: req)
        guard let http = response as? HTTPURLResponse else {
            throw APIClientError.decodeFailed
        }
        guard (200..<300).contains(http.statusCode) else {
            // 契约错误体 {"error","message"}；解析失败按 internal_error 兜底（tech-spec §2.1）。
            let apiError = (try? JSONDecoder().decode(APIError.self, from: data))
                ?? APIError(code: "internal_error", message: "无法解析服务端响应")
            throw APIClientError.http(apiError, statusCode: http.statusCode)
        }
        do {
            return try JSONDecoder().decode(Res.self, from: data)
        } catch {
            throw APIClientError.decodeFailed
        }
    }

    // MARK: - 二进制体（上传分块 / 下载流式；里程碑 5 接入 TransferCoordinator）

    /// 上传分块：原始字节 PUT（application/octet-stream，非 base64，契约 §2）。
    func uploadChunk(_ bytes: Data, uploadID: String, offset: Int64) async throws -> UploadChunkResponse {
        var req = try makeRequest(path: APIEndpoints.uploadSession(uploadID, offset: offset),
                                  method: "PUT", token: true)
        req.httpBody = bytes
        req.setValue("application/octet-stream", forHTTPHeaderField: "Content-Type")
        return try await run(req, expect: UploadChunkResponse.self)
    }

    /// 流式下载（iOS 15 URLSession.bytes(for:)；大文件不整读入内存）。
    /// 校验流程（X-Content-SHA256 比对 + 原子替换）归 TransferCoordinator（tech-spec §3.4）。
    func downloadStream(objectID: String) async throws -> (URLSession.AsyncBytes, HTTPURLResponse) {
        let req = try makeRequest(path: APIEndpoints.objectContent(objectID),
                                  method: "GET", token: true)
        let (bytes, response) = try await session.bytes(for: req)
        guard let http = response as? HTTPURLResponse else {
            throw APIClientError.decodeFailed
        }
        return (bytes, http)
    }
}
