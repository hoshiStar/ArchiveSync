// ConflictCopyNaming.swift — 冲突副本命名纯函数（设计文档 §14.5 冻结规则；ui-spec §7.1）。
//
// 命名规则：<原名>（冲突-<设备>-<时间>）<扩展名>
//   <时间> = yyyyMMdd-HHmmss（产生冲突的设备本地时区）
//   <设备> = 设备显示名短标识（去除文件名非法字符）
//
// ⚠️ 本源码未经 Mac 编译验证（Task #16）。

import Foundation

enum ConflictCopyNaming {
    /// 文件名非法字符（iOS/服务端共同保守集合；服务端磁盘文件名不用用户原名，
    /// 但冲突副本最终要以文件形式存在于本地与远端 logical_path 命名空间）。
    private static let illegalCharacters = CharacterSet(charactersIn: "/\\:*?\"<>|")

    /// 生成冲突副本文件名。
    /// - Parameters:
    ///   - originalName: 原文件名（含扩展名），如 "报告.pdf"
    ///   - deviceName: 设备显示名（会先做短标识清洗）
    ///   - at: 冲突产生时刻（用设备本地时区表达）
    /// - Returns: 如 "报告（冲突-玄策的iPhone-20261119-214500）.pdf"
    static func makeConflictCopyName(originalName: String,
                                     deviceName: String,
                                     at date: Date = Date()) -> String {
        let sanitizedDevice = sanitizeDeviceName(deviceName)
        let time = formatter.string(from: date)

        let (stem, ext) = splitName(originalName)
        return "\(stem)（冲突-\(sanitizedDevice)-\(time)）\(ext)"
    }

    /// 设备显示名 → 短标识：去除文件名非法字符；去首尾空白；空则回退「设备」。
    static func sanitizeDeviceName(_ name: String) -> String {
        let cleaned = name
            .map { $0.unicodeScalars.contains { illegalCharacters.contains($0) } ? "-" : String($0) }
            .joined()
            .trimmingCharacters(in: .whitespacesAndNewlines)
        return cleaned.isEmpty ? "设备" : cleaned
    }

    /// 拆分「主名 + 扩展名」（保留最后一个点为扩展名分隔；无扩展名返回空串）。
    private static func splitName(_ name: String) -> (stem: String, ext: String) {
        guard let dot = name.lastIndex(of: "."), dot != name.startIndex else {
            return (name, "")
        }
        let stem = String(name[name.startIndex..<dot])
        let ext = String(name[dot...]) // 含点，如 ".pdf"
        return (stem, ext)
    }

    /// yyyyMMdd-HHmmss（设备本地时区；DateFormatter 按系统本地时区渲染）。
    private static let formatter: DateFormatter = {
        let f = DateFormatter()
        f.dateFormat = "yyyyMMdd-HHmmss"
        f.locale = Locale(identifier: "en_US_POSIX") // 数字格式不受用户地区影响
        return f
    }()
}
