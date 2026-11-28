// APIEndpoints.swift — 契约路径常量（与 server/docs/api-contract.md §0-§4 逐字一致；
// tech-spec §2.2 映射表与 §8 自查项 6）。
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16）。

import Foundation

enum APIEndpoints {
    /// 基础路径（契约 L8）。
    static let basePath = "/api/v1"

    /// 健康检查（server.go:200；不在 /api/v1 前缀内；无需令牌；200/503）。
    static let healthz = "/healthz"

    // MARK: 配对（契约 §0；仅这两个端点匿名）
    static let pairingRequest = "/api/v1/pairing/request"
    static let pairingVerify = "/api/v1/pairing/verify"

    // MARK: 设备（契约 §4）
    static let devices = "/api/v1/devices"
    static func device(_ id: String) -> String { "/api/v1/devices/\(id)" }

    // MARK: 文件夹（契约 §4）
    static let folders = "/api/v1/folders"
    static func folder(_ id: String) -> String { "/api/v1/folders/\(id)" }

    // MARK: 对象（契约 §3/§4）
    static let objects = "/api/v1/objects"
    static func object(_ id: String) -> String { "/api/v1/objects/\(id)" }
    /// 流式下载（GET+HEAD；无 Range，下载恢复=从头下载，tech-spec §3.4）。
    static func objectContent(_ id: String) -> String { "/api/v1/objects/\(id)/content" }
    /// 清墓碑恢复（200 恢复后对象 / 404 / 409 already_active）。
    static func objectRestore(_ id: String) -> String { "/api/v1/objects/\(id)/restore" }

    /// GET /api/v1/objects/{id}/versions — 历史版本列表。
    static func objectVersions(_ id: String) -> String { "/api/v1/objects/\(id)/versions" }

    /// POST /api/v1/objects/{id}/rollback — 把内容指回历史版本。
    static func objectRollback(_ id: String) -> String { "/api/v1/objects/\(id)/rollback" }

    // MARK: 变更日志（契约 §4；since 游标增量；limit 默认 100、上限 500）
    static let changelog = "/api/v1/changelog"

    // MARK: 服务端余量（契约 §4.6，P1-2.5；挂 requireAuth）
    /// GET /api/v1/server/storage — 余量与占用明细（只读统计；无新增错误码）。
    static let serverStorage = "/api/v1/server/storage"

    // MARK: 设备指令队列（契约 §4.5，P1-2.1；全部挂 requireAuth）
    /// POST /api/v1/commands 发起；GET /api/v1/commands?role=target|source&since=<seq>&limit=
    /// 按角色游标拉取（since 是非负整数 seq，不是指令 id）。
    static let commands = "/api/v1/commands"
    /// GET /api/v1/commands/{id} 指令详情（仅 source / target 可读）。
    static func command(_ id: String) -> String { "/api/v1/commands/\(id)" }

    // MARK: 上传三步（契约 §2；chunk_size 冻结 8388608 = 8 MiB）
    static let uploads = "/api/v1/uploads"
    static func uploadSession(_ id: String, offset: Int64) -> String {
        "/api/v1/uploads/\(id)?offset=\(offset)"
    }
    static func uploadComplete(_ id: String) -> String { "/api/v1/uploads/\(id)/complete" }

    // MARK: 冻结传输参数（tech-spec §2.2）
    /// 8 MiB 分块（契约冻结值 8388608 字节；以开会话响应 chunk_size 为准）。
    static let chunkSize: Int64 = 8_388_608
    /// 4 GiB 单文件上限（4294967296 字节）。
    static let maxFileSize: Int64 = 4_294_967_296
    /// 上传并发（设计文档 §14.7 初值；客户端调度侧约束）。
    static let maxConcurrentTransfers = 3
}
