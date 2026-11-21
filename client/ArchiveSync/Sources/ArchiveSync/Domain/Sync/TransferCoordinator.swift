// TransferCoordinator.swift — 传输流水线（Task #18；tech-spec §3.3 上传 / §3.4 下载）。
// 职责边界：只做传输与传输级自愈，不读 Core Data（进度经回调上抛，落库归 SyncEngine），
// 保住「SyncEngine 是唯一同时读本地库+发网络请求的组件」的依赖方向（tech-spec §1）。
//
// 上传三步（契约 §2）：①POST /uploads 开会话（八字段）②PUT /uploads/{id}?offset=
// 原始字节（≤8 MiB/块，同一会话严禁乱序/并发分块——客户端串行发）③POST /uploads/{id}/complete。
// 传输级自愈：409 offset_gap 回上次成功 offset；410 upload_expired/upload_aborted
// 同幂等键重建会话一次（参数不变不会 409 idempotency_conflict）；响应 byte_offset 为准。
// 语义级错误上抛给 engine：409 base_version_conflict → 冲突流程；
// 400 content_hash_mismatch → 重算哈希换新幂等键重传（engine 决策）。
//
// 下载（契约 §3）：GET /objects/{id}/content 流式 → 临时文件逐段哈希 →
// X-Content-SHA256 比对（不符删临时文件）→ 原子替换。契约无 Range：恢复=从头下载。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #18；Task #19 增补 shouldContinue 协作式暂停/取消）。

import Foundation
import CryptoKit // SHA256（下载流式哈希，X-Content-SHA256 校验）

/// 上传计划（engine 从 PendingUpload 组装；TransferCoordinator 不认识 Core Data）。
struct UploadPlan {
    /// 已有远端对象则非空（带基线更新）；nil = 新对象。
    let objectId: String?
    let folderId: String
    let logicalPath: String
    let name: String
    let size: Int64
    /// 归一化后的 64 位十六进制（开会话前由 engine 流式算好）。
    let contentHash: String
    let idempotencyKey: String
    /// CAS 基线：本地 current_version_id；新对象为 nil（省略字段）。
    let baseVersionId: String?
}

enum TransferError: Error {
    /// 超过 4 GiB 上限（契约 413 object_too_large；本地先拦截，等价处理）。
    case sizeLimitExceeded
    /// 本地文件读不到/被删。
    case fileUnreadable
    /// offset_gap 自愈重试耗尽。
    case unrecoverableOffset
    /// 410 重建会话后仍然失败。
    case sessionRebuildExhausted
    /// complete 收到 400 content_hash_mismatch（engine 决定重算重传）。
    case hashMismatchAfterComplete
    /// complete 收到 409 base_version_conflict（engine 转冲突流程，不覆盖服务端）。
    case baseVersionConflict
    /// 下载校验失败（X-Content-SHA256 不符；临时文件已删）。
    case downloadHashMismatch
    /// UI 请求暂停/取消（Task #19）：分块间隙被 shouldContinue 拦下，落库处置归 SyncEngine。
    case cancelled
}

enum TransferCoordinator {

    /// offset_gap 自愈最大次数（每次回 lastKnownOffset；再失败上抛）。
    private static let maxGapRetries = 3

    // MARK: - 上传流水线（返回 complete 响应；engine 据此提交基线）

    /// 主入口：fileURL 由 engine 用 SyncStore.resolveLocalURL 解析（store 存相对路径，
    /// engine 解析后传入；TransferCoordinator 不读库、不猜路径）。
    /// shouldContinue（Task #19 增补，默认恒真）：每个分块间隙询问一次，返回 false 抛
    /// TransferError.cancelled——已有调用点不传该参数，行为不变（已验收语义不破坏）。
    static func upload(_ plan: UploadPlan,
                       at fileURL: URL,
                       api: APIClient,
                       shouldContinue: @escaping () -> Bool = { true },
                       onProgress: @escaping (Int64) -> Void) async throws -> UploadCompleteResponse {
        guard FileManager.default.fileExists(atPath: fileURL.path) else {
            throw TransferError.fileUnreadable
        }
        let attrs = try FileManager.default.attributesOfItem(atPath: fileURL.path)
        let size = (attrs[.size] as? NSNumber)?.int64Value ?? plan.size
        guard size <= APIEndpoints.maxFileSize else { throw TransferError.sizeLimitExceeded }

        // ① 开会话（八字段；created=false=幂等命中旧会话，从其 byte_offset 续传）。
        let create = UploadCreateRequest(objectId: plan.objectId,
                                         folderId: plan.folderId,
                                         logicalPath: plan.logicalPath,
                                         name: plan.name,
                                         size: size,
                                         contentHash: plan.contentHash,
                                         idempotencyKey: plan.idempotencyKey,
                                         baseVersionId: plan.baseVersionId)
        let session = try await api.requestJSON(create,
                                                expect: UploadCreateResponse.self,
                                                path: APIEndpoints.uploads,
                                                method: "POST",
                                                token: true)
        // chunk_size 以开会话响应为准（契约冻结值 8388608；服务端下发可调）。
        let chunkSize = session.chunkSize

        // ② 串行分块（同一会话严禁并发/乱序；offset 以响应 byte_offset 为准）。
        var offset = min(session.byteOffset, size) // 幂等命中旧会话时从其 offset 续传
        var gapRetries = 0
        var rebuilt = false // 410 重建会话只允许一次（防死循环）
        let handle = try FileHandle(forReadingFrom: fileURL)
        defer { try? handle.close() }

        while offset < size {
            // 暂停/取消检查点（Task #19）：分块间隙协作式退出，已传字节保留在服务端
            // 会话里（恢复=同幂等键从 byte_offset 续传；取消=.part 由服务端 24h 回收）。
            guard shouldContinue() else { throw TransferError.cancelled }
            try handle.seek(toOffset: UInt64(offset))
            guard let chunk = try handle.read(upToCount: Int(chunkSize)), !chunk.isEmpty else {
                throw TransferError.fileUnreadable
            }
            do {
                let resp = try await api.uploadChunk(chunk,
                                                     uploadID: session.uploadId,
                                                     offset: offset)
                offset = resp.byteOffset // 响应为准（截断重写后可能变小）
                gapRetries = 0
                onProgress(offset)
            } catch let APIClientError.http(err, code) {
                switch (code, err.code) {
                case (409, "offset_gap"):
                    // 服务端实际收到的字节比我们以为的少（如 .part 已被回收，契约 §6）。
                    // 截断重写语义（n<received 先截断到 n 再写）保证从 0 重传可重建；
                    // .part 丢失时整段内容必须重传，回退一 chunk 反而不收敛，故直接回 0。
                    gapRetries += 1
                    if gapRetries > maxGapRetries { throw TransferError.unrecoverableOffset }
                    offset = 0
                    continue
                case (410, "upload_expired"), (410, "upload_aborted"):
                    // 会话过期/中止：同幂等键重建会话一次（参数相同不会 409 idempotency_conflict）。
                    guard !rebuilt else { throw TransferError.sessionRebuildExhausted }
                    rebuilt = true
                    let fresh = try await api.requestJSON(create,
                                                          expect: UploadCreateResponse.self,
                                                          path: APIEndpoints.uploads,
                                                          method: "POST",
                                                          token: true)
                    offset = min(fresh.byteOffset, size)
                    continue
                default:
                    throw APIClientError.http(err, statusCode: code)
                }
            }
        }
        onProgress(offset)

        // ③ complete（服务端校验顺序：字节数 → SHA-256 → 基线预检）。
        do {
            return try await api.requestJSON(expect: UploadCompleteResponse.self,
                                             path: APIEndpoints.uploadComplete(session.uploadId),
                                             method: "POST",
                                             token: true)
        } catch let APIClientError.http(err, code) {
            switch (code, err.code) {
            case (409, "base_version_conflict"):
                throw TransferError.baseVersionConflict // engine 转冲突流程
            case (400, "content_hash_mismatch"):
                throw TransferError.hashMismatchAfterComplete // engine 重算换键重传
            default:
                throw APIClientError.http(err, statusCode: code)
            }
        }
    }

    // MARK: - 下载流水线（校验 + 原子替换；返回服务端哈希供基线提交）

    static func download(objectID: String,
                         to destination: URL,
                         api: APIClient,
                         onProgress: @escaping (Int64) -> Void) async throws -> (hash: String, size: Int64) {
        let (bytes, response) = try await api.downloadStream(objectID: objectID)
        guard (200..<300).contains(response.statusCode) else {
            // 非 200：错误体是小 JSON，收集后按契约上抛（transfer 级不做分流）。
            var body = Data()
            for try await b in bytes { body.append(b); if body.count > 65536 { break } }
            if let err = try? JSONDecoder().decode(APIError.self, from: body) {
                throw APIClientError.http(err, statusCode: response.statusCode)
            }
            throw APIClientError.decodeFailed
        }

        // 流式写临时文件 + 逐段哈希（X-Content-SHA256 防篡改校验，契约 §3）。
        let tempDir = FileManager.default.temporaryDirectory
        let tempURL = tempDir.appendingPathComponent("download-\(UUID().uuidString).part")
        FileManager.default.createFile(atPath: tempURL.path, contents: nil)
        let out = try FileHandle(forWritingTo: tempURL)
        defer { try? out.close() }

        let expected = response.value(forHTTPHeaderField: "X-Content-SHA256").map { ContentHasher.normalized($0) }
        var hasher = SHA256()
        var received: Int64 = 0
        // URLSession.AsyncBytes 逐字节产出（UInt8）——逐字节 write 系统调用代价过高，
        // 按 256 KiB 缓冲聚合后再落盘（iOS 15 安全：ByteBuffer 归 iOS 16，不用）。
        var buffer = [UInt8]()
        buffer.reserveCapacity(262_144)
        for try await byte in bytes {
            buffer.append(byte)
            if buffer.count >= 262_144 {
                let data = Data(buffer)
                hasher.update(data: data)
                try out.write(contentsOf: data)
                received += Int64(data.count)
                onProgress(received)
                buffer.removeAll(keepingCapacity: true)
            }
        }
        if !buffer.isEmpty {
            let data = Data(buffer)
            hasher.update(data: data)
            try out.write(contentsOf: data)
            received += Int64(data.count)
            onProgress(received)
        }
        let actual = ContentHasher.hex(hasher.finalize())

        // 校验失败：删临时文件，绝不落盘半截内容（tech-spec §3.4）。
        if let expected = expected, expected != actual {
            try? FileManager.default.removeItem(at: tempURL)
            throw TransferError.downloadHashMismatch
        }

        // 原子落位：目标已存在 → 原子替换；新位置 → 移动（父目录先建齐）。
        try LocalStorageManager.ensureParentDirectory(of: destination)
        if FileManager.default.fileExists(atPath: destination.path) {
            try LocalStorageManager.atomicallyReplace(tempURL: tempURL, target: destination)
        } else {
            try FileManager.default.moveItem(at: tempURL, to: destination)
        }
        return (hash: actual, size: received)
    }
}
