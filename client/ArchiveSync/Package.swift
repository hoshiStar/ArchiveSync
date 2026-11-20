// swift-tools-version:5.9
// ArchiveSync — iOS 客户端 Swift Package。
// Mac 上使用方式（Xcode 13+）：File → Open → 选择本文件 → 顶部 Run destination 选
// iPhone/iPad（iOS 15+）→ Run。详情见 client/README.md。
//
// ⚠️ 本包在 Windows 侧编写，未经 Mac 编译验证（Task #16 交付声明，见 client/README.md 顶部）。
// 若 Xcode 报 swift-tools 版本不符，改为 5.7 及以上任一兼容值即可。

import PackageDescription

let package = Package(
    name: "ArchiveSync",
    platforms: [
        // 设计文档 §14.1 冻结：最低 iOS/iPadOS 15.0（iPad Air 2 上限 iPadOS 15.8.2）
        .iOS(.v15)
    ],
    products: [
        .executable(name: "ArchiveSync", targets: ["ArchiveSync"])
    ],
    targets: [
        // MVP 不引入第三方依赖（tech-spec §8 自查项 5）
        .executableTarget(
            name: "ArchiveSync",
            path: "Sources/ArchiveSync"
        )
    ]
)
