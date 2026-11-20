// ContentHasher.swift — 内容哈希工具（Task #18；tech-spec §3.3 上传前算内容哈希）。
// CryptoKit SHA-256（设计文档 §3 内容校验方案）；流式读取（FileHandle 分段 1 MiB），
// 禁止把整个大文件读进内存（设计文档 §6 大文件纪律）。
//
// 服务端 content_hash 形态：64 位十六进制（可带 "sha256:" 前缀，大小写不敏感，
// 契约 §2）。本地统一归一化后比较。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #18）。

import Foundation
import CryptoKit

enum ContentHasher {

    /// 分块读取大小（1 MiB；与 8 MiB 上传分块解耦，哈希只求省内存）。
    private static let readChunkSize = 1_048_576

    /// 流式计算文件 SHA-256，返回 64 位小写十六进制。
    static func sha256Hex(of fileURL: URL) throws -> String {
        let handle = try FileHandle(forReadingFrom: fileURL)
        defer { try? handle.close() }
        var hasher = SHA256()
        while true {
            let chunk = try handle.read(upToCount: readChunkSize)
            guard let data = chunk, !data.isEmpty else { break }
            hasher.update(data: data)
        }
        return hex(hasher.finalize())
    }

    /// Digest → 64 位小写十六进制字符串。
    static func hex(_ digest: SHA256.Digest) -> String {
        digest.map { String(format: "%02x", $0) }.joined()
    }

    /// 归一化服务端/本地哈希为可比较形态：去 "sha256:" 前缀 + 小写。
    /// （服务端 HashPart 用 EqualFold 比较；客户端两侧都归一化后 == 比较等价。）
    static func normalized(_ hash: String) -> String {
        var h = hash.trimmingCharacters(in: .whitespacesAndNewlines)
        if h.hasPrefix("sha256:") {
            h = String(h.dropFirst("sha256:".count))
        }
        return h.lowercased()
    }
}
