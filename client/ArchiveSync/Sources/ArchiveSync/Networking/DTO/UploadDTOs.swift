// UploadDTOs.swift — 上传三步 DTO（契约 §2；JSON 键逐字对齐 server/internal/api/uploads.go）。
// 上传请求体三步形状：①开会话 JSON ②PUT 原始字节（application/octet-stream，非 base64）
// ③complete 无请求体。分块 ≤ 8 MiB（chunkSize 冻结值 8388608，以开会话响应为准）。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16）。

import Foundation

/// POST /api/v1/uploads 开会话请求体（uploads.go:292-303，八字段，缺一 400）。
struct UploadCreateRequest: Codable {
    /// 空/省略 = 新对象；填了不存在 → 404 not_found。
    let objectId: String?
    let folderId: String
    /// 全局唯一（冲突 → 409 conflict，提示重命名）。
    let logicalPath: String
    /// 只进库不进磁盘路径（服务端落盘用 objects/<object_id>/<version_id>）。
    let name: String
    /// > 4294967296（4 GiB）→ 413 object_too_large（本地先拦截同结果）。
    let size: Int64
    /// 64 位十六进制 SHA-256（可带 "sha256:" 前缀，大小写不敏感）。
    let contentHash: String
    /// 幂等键：持久化 UUID，重试复用同一键（参数不同 → 409 idempotency_conflict）。
    let idempotencyKey: String
    /// CAS 基线：本地 currentVersionID；新对象无基线时省略。
    /// 服务端在 complete 提交前预检，已非当前 → 409 base_version_conflict（不落库）。
    let baseVersionId: String?

    enum CodingKeys: String, CodingKey {
        case objectId = "object_id"
        case folderId = "folder_id"
        case logicalPath = "logical_path"
        case name
        case size
        case contentHash = "content_hash"
        case idempotencyKey = "idempotency_key"
        case baseVersionId = "base_version_id"
    }
}

/// 开会话响应（uploads.go:306-315）。
/// created=false = 幂等命中旧会话，应从其 byte_offset 续传；chunkSize 以响应为准。
struct UploadCreateResponse: Codable {
    let uploadId: String
    let objectId: String
    let chunkSize: Int64
    let byteOffset: Int64
    let totalSize: Int64
    let status: String
    let expiresAt: String
    let created: Bool

    enum CodingKeys: String, CodingKey {
        case uploadId = "upload_id"
        case objectId = "object_id"
        case chunkSize = "chunk_size"
        case byteOffset = "byte_offset"
        case totalSize = "total_size"
        case status
        case expiresAt = "expires_at"
        case created
    }
}

/// PUT /api/v1/uploads/{id}?offset= 响应（uploads.go:363-368）。
/// 偏移语义冻结：n==received 追加；n<received 截断到 n 再写；n>received → 409 offset_gap。
/// 客户端必须以响应 byte_offset 为准（截断重写后可能变小）；同一会话严禁乱序/并发分块。
struct UploadChunkResponse: Codable {
    let uploadId: String
    let byteOffset: Int64
    let totalSize: Int64
    let chunkSize: Int64

    enum CodingKeys: String, CodingKey {
        case uploadId = "upload_id"
        case byteOffset = "byte_offset"
        case totalSize = "total_size"
        case chunkSize = "chunk_size"
    }
}

/// POST /api/v1/uploads/{id}/complete 响应（uploads.go:428-432）。
/// 服务端校验顺序：字节数 → SHA-256 → 基线预检（动磁盘之前）；重复 complete 幂等。
struct UploadCompleteResponse: Codable {
    let object: ObjectView
    let version: VersionView
    let created: Bool
}
