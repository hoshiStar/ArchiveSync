//
//  ScannedAddressTests.swift
//  ArchiveSync
//
//  P1-1.2 单元测试（swiftc harness，沿用 P0 约定）：
//  A1 扫码入口只接受 https:// 的服务器地址二维码。
//
//  编译运行方式（Mac）：
//    cd client/ArchiveSync
//    mkdir -p ../../../.work/dd/p1-1-remote-wizard
//    swiftc Sources/ArchiveSync/Features/Onboarding/ScannedAddress.swift \
//           Tests/ScannedAddressTests.swift \
//           -o ../../../.work/dd/p1-1-remote-wizard/scanned-address-tests
//    ../../../.work/dd/p1-1-remote-wizard/scanned-address-tests
//    # 退出码 0 = 全部通过
//
//  本文件用 @main 入口（不依赖 Tests/main.swift，与 VersionTimelineTextTests
//  同口径各自单独编译）；断言失败打印 FAIL 与期望/实际值并以非 0 退出；
//  全部通过打印 ALL TESTS PASSED。

import Foundation

@main
struct ScannedAddressTestsMain {

    static var failures = 0

    static func expectHost(_ input: String, _ expected: String?, _ name: String) {
        let got = ScannedAddress.hostFromQRCode(input)
        if got == expected {
            print("PASS \(name)")
        } else {
            failures += 1
            print("FAIL \(name): 期望 \(expected ?? "nil")，实际 \(got ?? "nil")")
        }
    }

    static func main() {
        // MARK: 合法 https 地址（远程向导二维码的内容形状）

        // 带端口：魔术域名 + 端口，返回 host:port 填入 addressHost。
        expectHost("https://game-pc.tail4567.ts.net:9443", "game-pc.tail4567.ts.net:9443", "魔术域名带端口")
        expectHost("https://192.168.1.10:8443", "192.168.1.10:8443", "IP 带端口")

        // 不带端口：只返回 host。
        expectHost("https://sync.example.com", "sync.example.com", "无端口")

        // 带路径 / 查询串：扫码内容可能带尾巴，取 host[:port]。
        expectHost("https://game-pc.example.com:8443/", "game-pc.example.com:8443", "尾斜杠忽略")
        expectHost("https://game-pc.example.com:8443/healthz?x=1", "game-pc.example.com:8443", "路径与查询忽略")

        // 大写 scheme 也算 https（URL 解析不区分大小写）。
        expectHost("HTTPS://game-pc.example.com:8443", "game-pc.example.com:8443", "大写 scheme")

        // 前后空白容忍（扫码结果可能带换行）。
        expectHost("  https://game-pc.example.com:8443\n", "game-pc.example.com:8443", "首尾空白剥除")

        // MARK: 拒绝项

        // http 明文拒绝（不静默降级为明文，红线沿用向导）。
        expectHost("http://192.168.1.10:8443", nil, "http 拒绝")

        // 非 URL 文本拒绝。
        expectHost("随便一段文字", nil, "非 URL 拒绝")
        expectHost("", nil, "空串拒绝")
        expectHost("192.168.1.10:8443", nil, "无 scheme 拒绝")
        expectHost("ftp://game-pc.example.com", nil, "ftp 拒绝")
        expectHost("https://", nil, "只有 scheme 无主机拒绝")

        // MARK: 汇总

        if failures == 0 {
            print("ALL TESTS PASSED")
        } else {
            print("FAILED: \(failures) case(s)")
            exit(1)
        }
    }
}
