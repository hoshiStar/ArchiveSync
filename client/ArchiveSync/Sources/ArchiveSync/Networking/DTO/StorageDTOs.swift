// StorageDTOs.swift — 服务端余量与占用明细 DTO（契约 §4.6，P1-2.5；
// JSON 键逐字对齐 server/internal/api/storage_info.go 的 storageResponse）。
//
// 该端点是只读 GET，无请求体 DTO。响应字段口径（契约 §4.6.1）：
//   - total_bytes：该账号全部版本行（活跃对象 + 回收站对象）字节合计，
//     与服务器磁盘逐文件求和同口径（「已用」对得上盘，不只对得上库）；
//   - recycle_bytes / recycle_objects：回收站（墓碑）对象，是 total 的子集；
//   - disk：数据目录所在文件系统总容量 / 剩余可用字节（只给数字不给路径）；
//   - by_folder：活跃对象按目录分组；空文件夹不出现；bytes 降序；空库为 []。
// 隐私口径（契约 §4.6）：响应不含任何文件名与对象 ID；logical_path 是目录的
// 逻辑路径（文件夹列表端点本就公开同一信息），不是文件名。
// 全部字段恒出现（服务端无 omitempty），按非可选解码；缺字段即服务端违约。

import Foundation

/// GET /api/v1/server/storage 响应（契约 §4.6.1）。
struct ServerStorageResponse: Codable, Equatable {
    /// 内容占用：全部版本字节合计（含回收站对象）。
    let totalBytes: Int64
    /// 回收站对象版本字节合计（totalBytes 的子集）。
    let recycleBytes: Int64
    /// 回收站对象个数（不是版本数）。
    let recycleObjects: Int64
    /// 数据目录所在文件系统余量。
    let disk: ServerDiskView
    /// 活跃对象按目录分组的占用（bytes 降序；空数组 = 没有可展示的目录）。
    let byFolder: [FolderStorageView]

    enum CodingKeys: String, CodingKey {
        case totalBytes = "total_bytes"
        case recycleBytes = "recycle_bytes"
        case recycleObjects = "recycle_objects"
        case disk
        case byFolder = "by_folder"
    }
}

/// 磁盘余量（契约 §4.6.1 disk 字段；服务端只返回数字，不泄漏目录布局）。
struct ServerDiskView: Codable, Equatable {
    /// 所在文件系统总容量。
    let totalBytes: Int64
    /// 剩余可用字节（服务进程还能写多少）。
    let freeBytes: Int64

    enum CodingKeys: String, CodingKey {
        case totalBytes = "total_bytes"
        case freeBytes = "free_bytes"
    }
}

/// 一个目录的占用行（契约 §4.6.1 by_folder 元素）。
/// objects 是该目录下活跃对象个数（去重），bytes 是这些对象的全部版本字节合计。
struct FolderStorageView: Codable, Equatable {
    let folderId: String
    let logicalPath: String
    let objects: Int64
    let bytes: Int64

    enum CodingKeys: String, CodingKey {
        case folderId = "folder_id"
        case logicalPath = "logical_path"
        case objects
        case bytes
    }
}
