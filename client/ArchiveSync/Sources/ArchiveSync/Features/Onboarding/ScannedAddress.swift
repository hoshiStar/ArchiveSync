//
//  ScannedAddress.swift
//  ArchiveSync
//
//  P1-1.2：服务器地址二维码的解析（纯 Foundation，可被 swiftc harness 单测）。
//
//  规则（与远程向导的红线一致）：
//  - 只接受 https:// 的 URL（http 明文拒绝，不静默降级）；
//  - 取 host[:port] 填入 A1 的 addressHost（scheme 由页面固定补「https://」前缀）；
//  - 路径 / 查询串忽略（二维码内容只可能是服务器地址，尾巴属于防御性容忍）；
//  - scheme 大小写不敏感（URL 解析口径）；首尾空白剥除（扫码结果可能带换行）。
//  - 配对码不进二维码（一次性 10 分钟 TTL），App 扫到地址后自行请求新配对码。
//

import Foundation

enum ScannedAddress {

    /// 把二维码内容解析成「主机[:端口]」；不合法返回 nil。
    ///
    /// 合法形状：`https://game-pc.tail4567.ts.net:9443`（魔术域名 + 端口）、
    /// `https://192.168.1.10:8443`、`https://sync.example.com`（无端口）。
    static func hostFromQRCode(_ raw: String) -> String? {
        let text = raw.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !text.isEmpty, let u = URL(string: text) else {
            return nil
        }
        // 只接受 https：http / ftp / 无 scheme（裸 host:port）一律拒绝。
        guard u.scheme?.lowercased() == "https" else {
            return nil
        }
        guard let host = u.host, !host.isEmpty else {
            return nil
        }
        if let port = u.port {
            return "\(host):\(port)"
        }
        return host
    }
}
