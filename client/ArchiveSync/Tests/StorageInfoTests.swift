//
//  StorageInfoTests.swift
//  ArchiveSync
//
//  P1-2.5 单元测试（swiftc harness，沿用 P0 约定）：
//  服务器余量 DTO 解码与字节人话化格式（GB/MB 换算与边界）。
//
//  编译运行方式（Mac）：
//    cd client/ArchiveSync
//    mkdir -p ../../../.work/dd/p1-2-storage-info
//    swiftc Sources/ArchiveSync/Networking/DTO/StorageDTOs.swift \
//           Sources/ArchiveSync/Features/StorageLocations/StorageUsageText.swift \
//           Tests/StorageInfoTests.swift \
//           -o ../../../.work/dd/p1-2-storage-info/storage-info-tests
//    ../../../.work/dd/p1-2-storage-info/storage-info-tests
//    # 退出码 0 = 全部通过
//
//  覆盖（任务卡验收：swiftc harness 覆盖字节人话化格式（GB/MB 换算与边界）
//  与 DTO 解码）：
//  - DTO 解码：契约 §4.6.1 完整响应（含 disk 嵌套、by_folder 降序）逐字段；
//    空库响应（by_folder 为 []，不是 null）；缺字段 / 未知形状按非可选解码违约处理。
//  - 字节人话化：B / KB / MB / GB 边界（1023 B、1 KB、1.5 KB、1023.999 KB 毛刺、
//    1 MB、12.3 GB、45.6 GB、负数与 0）；100 以上量值去小数。
//  - 卡片摘要行 / 回收站行 / 目录行 / 无目录差额；nil 不出虚假数字。
//  - 术语表纪律：全部用户可见文案不出现 endpoint / quota / storage 等内部词。
//

import Foundation

@main
struct StorageInfoTestsMain {

    static var failures = 0

    static func expectEqual<T: Equatable>(_ actual: T, _ expected: T, _ name: String) {
        if actual == expected {
            print("PASS \(name)")
        } else {
            failures += 1
            print("FAIL \(name): 期望 \(expected)，实际 \(actual)")
        }
    }

    static func expectTrue(_ cond: Bool, _ name: String) {
        if cond {
            print("PASS \(name)")
        } else {
            failures += 1
            print("FAIL \(name)")
        }
    }

    static func expectNil<T>(_ value: T?, _ name: String) {
        if value == nil {
            print("PASS \(name)")
        } else {
            failures += 1
            print("FAIL \(name): 期望 nil，实际 \(value!)")
        }
    }

    static func expectBannedWords(_ text: String, _ name: String) {
        let banned = ["endpoint", "quota", "storage/", "server/storage", "recycle_",
                      "total_bytes", "free_bytes", "folder_id", "statfs"]
        for word in banned where text.lowercased().contains(word) {
            failures += 1
            print("FAIL 术语表检查: 「\(name)」文案含内部词 \(word) → \(text)")
        }
    }

    // MARK: DTO 解码（契约 §4.6.1）

    static func decode(_ json: String) -> ServerStorageResponse? {
        let data = json.data(using: .utf8)!
        return try? JSONDecoder().decode(ServerStorageResponse.self, from: data)
    }

    static func testResponseDecoding() {
        // 完整响应：有目录、有回收站（字段名逐字对齐契约）。
        let full = """
        {"total_bytes":9634112,"recycle_bytes":3072,"recycle_objects":1,
         "disk":{"total_bytes":494384712704,"free_bytes":123456789012},
         "by_folder":[
           {"folder_id":"fld_saves","logical_path":"/Saves","objects":2,"bytes":9631040},
           {"folder_id":"fld_docs","logical_path":"/Docs","objects":1,"bytes":0}
         ]}
        """
        guard let s = decode(full) else {
            failures += 1
            print("FAIL 完整响应解码失败: \(full)")
            return
        }
        expectEqual(s.totalBytes, Int64(9_634_112), "total_bytes 逐字段")
        expectEqual(s.recycleBytes, Int64(3_072), "recycle_bytes 逐字段")
        expectEqual(s.recycleObjects, Int64(1), "recycle_objects 逐字段")
        expectEqual(s.disk.totalBytes, Int64(494_384_712_704), "disk.total_bytes 嵌套解码")
        expectEqual(s.disk.freeBytes, Int64(123_456_789_012), "disk.free_bytes 嵌套解码")
        expectEqual(s.byFolder.count, 2, "by_folder 行数")
        expectEqual(s.byFolder[0].folderId, "fld_saves", "by_folder[0].folder_id")
        expectEqual(s.byFolder[0].logicalPath, "/Saves", "by_folder[0].logical_path")
        expectEqual(s.byFolder[0].objects, Int64(2), "by_folder[0].objects")
        expectEqual(s.byFolder[0].bytes, Int64(9_631_040), "by_folder[0].bytes")
        expectEqual(s.byFolder[1].bytes, Int64(0), "by_folder[1].bytes 可为 0")

        // 空库响应：by_folder 是 []（不是 null），数字全零。
        let empty = """
        {"total_bytes":0,"recycle_bytes":0,"recycle_objects":0,
         "disk":{"total_bytes":494384712704,"free_bytes":123456789012},
         "by_folder":[]}
        """
        guard let e = decode(empty) else {
            failures += 1
            print("FAIL 空库响应解码失败: \(empty)")
            return
        }
        expectEqual(e.byFolder.count, 0, "空库 by_folder 为空数组")
        expectEqual(e.totalBytes, Int64(0), "空库 total_bytes = 0")
    }

    static func testDecodingRejectsMissingFields() {
        // 缺 total_bytes（服务端无 omitempty、字段恒出现）→ 解码失败，缺字段即违约。
        let missing = """
        {"recycle_bytes":0,"recycle_objects":0,
         "disk":{"total_bytes":1,"free_bytes":2},"by_folder":[]}
        """
        expectNil(decode(missing), "缺 total_bytes 解码失败")

        // 缺嵌套 disk → 解码失败。
        let noDisk = """
        {"total_bytes":0,"recycle_bytes":0,"recycle_objects":0,"by_folder":[]}
        """
        expectNil(decode(noDisk), "缺 disk 解码失败")
    }

    // MARK: 字节人话化（GB/MB 换算与边界）

    static func testFormatBytes() {
        expectEqual(StorageUsageText.formatBytes(0), "0 B", "0 字节")
        expectEqual(StorageUsageText.formatBytes(-5), "0 B", "负数按 0 处理（服务端不发负数）")
        expectEqual(StorageUsageText.formatBytes(1), "1 B", "1 B")
        expectEqual(StorageUsageText.formatBytes(1023), "1023 B", "KB 以下整数 B")
        expectEqual(StorageUsageText.formatBytes(1024), "1 KB", "恰好 1 KB（去 .0）")
        expectEqual(StorageUsageText.formatBytes(1536), "1.5 KB", "1.5 KB 一位小数")
        expectEqual(StorageUsageText.formatBytes(1023 * 1024), "1023 KB", "KB 上界内一位小数可整")
        // 1023.999 KB 舍入会显示 1024.0 KB——那一刻已是 1 MB（毛刺进位）。
        expectEqual(StorageUsageText.formatBytes(1024 * 1024 - 1), "1 MB", "1 MB 差一字节进位")
        expectEqual(StorageUsageText.formatBytes(1024 * 1024), "1 MB", "恰好 1 MB")
        expectEqual(StorageUsageText.formatBytes(100 * 1024 * 1024), "100 MB", "100 以上取整")
        expectEqual(StorageUsageText.formatBytes(1024 * 1024 * 1024), "1 GB", "恰好 1 GB")
        // 任务卡 P1-2.5 给的样式：已用 12.3 GB · 剩余 45.6 GB。
        expectEqual(StorageUsageText.formatBytes(13207024435), "12.3 GB", "12.3 GB 样式")
        expectEqual(StorageUsageText.formatBytes(48962627215), "45.6 GB", "45.6 GB 样式")
        expectEqual(StorageUsageText.formatBytes(1024 * 1024 * 1024 * 1024), "1 TB", "1 TB 封顶单位")
    }

    // MARK: 卡片与明细页文案

    static func makeStorage(total: Int64, recycle: Int64, recycleObjects: Int64,
                            diskTotal: Int64, diskFree: Int64,
                            folders: [FolderStorageView]) -> ServerStorageResponse {
        ServerStorageResponse(totalBytes: total,
                              recycleBytes: recycle,
                              recycleObjects: recycleObjects,
                              disk: ServerDiskView(totalBytes: diskTotal, freeBytes: diskFree),
                              byFolder: folders)
    }

    static func testUserVisibleLines() {
        // 卡片摘要行（任务卡样式）。
        let s = makeStorage(total: 13207024435, recycle: 0, recycleObjects: 0,
                            diskTotal: 494384712704, diskFree: 48962627215,
                            folders: [])
        expectEqual(StorageUsageText.usedRemainingLine(s), "已用 12.3 GB · 剩余 45.6 GB",
                    "卡片摘要行样式")

        // 无数据不出虚假数字。
        expectNil(StorageUsageText.usedRemainingLine(nil), "无余量数据返回 nil")

        // 回收站行。
        let withRecycle = makeStorage(total: 4096, recycle: 3072, recycleObjects: 2,
                                      diskTotal: 100, diskFree: 50, folders: [])
        expectEqual(StorageUsageText.recycleLine(withRecycle), "回收站 2 项 · 3 KB", "回收站占用行")
        expectEqual(StorageUsageText.recycleLine(s), "回收站是空的", "空回收站文案")

        // 目录行。
        let row = FolderStorageView(folderId: "fld_a", logicalPath: "/A", objects: 2, bytes: 650)
        expectEqual(StorageUsageText.folderLine(row), "2 个文件 · 650 B", "目录行数量说明")

        // 无目录差额：total 5217 = by 2200 + recycle 3007 + 无目录 10。
        let mixed = makeStorage(total: 5217, recycle: 3007, recycleObjects: 2,
                                diskTotal: 100, diskFree: 50,
                                folders: [
                                    FolderStorageView(folderId: "fld_b", logicalPath: "/B", objects: 1, bytes: 900),
                                    FolderStorageView(folderId: "fld_a", logicalPath: "/A", objects: 2, bytes: 650),
                                    FolderStorageView(folderId: "fld_c", logicalPath: "/C", objects: 1, bytes: 650),
                                ])
        expectEqual(StorageUsageText.unfiledBytes(mixed), Int64(10), "无目录差额")
        // s 全部占用都未归入文件夹（无目录行、无回收站）：差额 = total。
        expectEqual(StorageUsageText.unfiledBytes(s), Int64(13207024435), "全无目录时差额 = total")
        // 对账恰好闭合（total == Σby_folder + recycle）时差额为 0。
        let balanced = makeStorage(total: 1550, recycle: 0, recycleObjects: 0,
                                   diskTotal: 100, diskFree: 50,
                                   folders: [FolderStorageView(folderId: "fld_b", logicalPath: "/B", objects: 1, bytes: 900),
                                             FolderStorageView(folderId: "fld_a", logicalPath: "/A", objects: 1, bytes: 650)])
        expectEqual(StorageUsageText.unfiledBytes(balanced), Int64(0), "对账闭合时差额为 0")
    }

    static func testTerminology() {
        // 用户可见文案术语表纪律（P1 任务卡 §2：不出现内部词）。
        let s = makeStorage(total: 13207024435, recycle: 2, recycleObjects: 1,
                            diskTotal: 100, diskFree: 50,
                            folders: [FolderStorageView(folderId: "f", logicalPath: "/S", objects: 1, bytes: 9)])
        for (text, name) in [
            (StorageUsageText.usedRemainingLine(s) ?? "", "usedRemainingLine"),
            (StorageUsageText.recycleLine(s), "recycleLine"),
            (StorageUsageText.folderLine(s.byFolder[0]), "folderLine"),
        ] {
            expectBannedWords(text, name)
        }
    }

    static func main() {
        testResponseDecoding()
        testDecodingRejectsMissingFields()
        testFormatBytes()
        testUserVisibleLines()
        testTerminology()

        if failures == 0 {
            print("ALL TESTS PASSED")
        } else {
            print("\(failures) FAILURE(S)")
            exit(1)
        }
    }
}
