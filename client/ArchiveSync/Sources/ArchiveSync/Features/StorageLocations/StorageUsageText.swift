// StorageUsageText.swift — 余量数字的人话化（P1-2.5；ui-spec §13 G-4 闭合）。
//
// 只依赖 Foundation：swiftc harness 可与 StorageDTOs.swift 一起独立编译断言
// （项目无 XCTest target，沿用 P0 约定）。用户可见文案只用术语表词汇
// （已用 / 剩余 / 回收站），不出现 storage endpoint / quota 等内部词。
//
// 单位口径：1 KB = 1024 B（二进制换算、KB/MB/GB 标签，移动端常用口径）。
//   - 不足 1 KB 显示整数 B（"1023 B"）；
//   - KB 及以上按实际量级取单位，保留一位小数、去掉尾部 .0（"1 KB"、"1.5 KB"、
//     "12.3 GB"——任务卡 P1-2.5 给的样式）；
//   - 恰好 100 及以上的量值取整（"512 GB" 不写成 "512.0 GB"）。
// 服务端只发非负字节数（契约 §4.6.1）；负数按 0 B 处理，不崩溃。

import Foundation

enum StorageUsageText {

    private static let unitNames = ["B", "KB", "MB", "GB", "TB"]
    private static let step: Double = 1024

    /// 字节数 → 人话（"0 B"、"1023 B"、"1 KB"、"1.5 KB"、"12.3 GB"、"1 MB"）。
    static func formatBytes(_ bytes: Int64) -> String {
        var value = Double(max(0, bytes))
        var unit = 0 // 0 = B
        while value >= step, unit < unitNames.count - 1 {
            value /= step
            unit += 1
        }
        if unit == 0 {
            return "\(Int(value)) B"
        }
        // 舍入毛刺处理：1023.999 KB 经一位小数舍入会显示成 "1024.0 KB"，
        // 那一刻它已经是下一个单位了——向上进位（"1 MB"）。
        if value >= step - 0.05, unit < unitNames.count - 1 {
            value /= step
            unit += 1
        }
        let text = value >= 100 ? String(format: "%.0f", value) : String(format: "%.1f", value)
        let trimmed = text.hasSuffix(".0") ? String(text.dropLast(2)) : text
        return "\(trimmed) \(unitNames[unit])"
    }

    /// D1 云卡片的一行摘要：「已用 12.3 GB · 剩余 45.6 GB」。
    /// storage 为 nil（未连接 / 拉取失败）时返回 nil——卡片退回原有「已连接」态，
    /// 不做虚假展示（ui-spec G-4 的收口口径：拿不到就不显示）。
    static func usedRemainingLine(_ storage: ServerStorageResponse?) -> String? {
        guard let storage = storage else { return nil }
        return "已用 \(formatBytes(storage.totalBytes)) · 剩余 \(formatBytes(storage.disk.freeBytes))"
    }

    /// 占用明细页回收站行：「回收站 2 项 · 3 KB」；0 项给「回收站是空的」。
    static func recycleLine(_ storage: ServerStorageResponse) -> String {
        if storage.recycleObjects == 0 {
            return "回收站是空的"
        }
        return "回收站 \(storage.recycleObjects) 项 · \(formatBytes(storage.recycleBytes))"
    }

    /// 占用明细页目录行的数量说明：「2 个文件 · 650 B」。
    static func folderLine(_ row: FolderStorageView) -> String {
        return "\(row.objects) 个文件 · \(formatBytes(row.bytes))"
    }

    /// 未归入任何文件夹的占用差额（契约 §4.6.1：total ≥ Σby_folder + recycle，
    /// 差额即无目录对象）。明细页用它如实说明「已用」里还有这部分。
    static func unfiledBytes(_ storage: ServerStorageResponse) -> Int64 {
        var grouped: Int64 = 0
        for row in storage.byFolder {
            grouped += row.bytes
        }
        let rest = storage.totalBytes - grouped - storage.recycleBytes
        return max(0, rest)
    }
}
