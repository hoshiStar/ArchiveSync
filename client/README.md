# ArchiveSync 客户端（iOS/iPadOS · SwiftUI）

> 编译状态（2026-11-21 更新）：已在本 Mac 用 Xcode 15.2 工具链完成全量源码类型检查（iOS 15 模拟器目标，**零错误**）；首轮 Xcode 构建报出的全部编译错误已在修复集中清零，遗留 2 个非阻断警告见 [`docs/release-checklist.md`](docs/release-checklist.md)。模拟器 Runtime 尚未安装，启动运行与真机走查仍属待办。

- 技术方案：[`docs/tech-spec.md`](docs/tech-spec.md)（分层架构、契约逐项映射、SyncEngine、Core Data 实体、网络层）
- UI 设计：[`docs/ui-spec.md`](docs/ui-spec.md)（知微交付；本卡只做工程骨架，页面实现按其分卡推进）
- 契约依据：[`../server/docs/api-contract.md`](../server/docs/api-contract.md)（唯一权威）
- 真机收口清单：[`docs/release-checklist.md`](docs/release-checklist.md)（编译 → 签名 → 侧载 → 验收走查 + 验证环境清单）
- Info.plist 模板：[`ArchiveSync/Info.plist`](ArchiveSync/Info.plist)（局域网用途声明；挂接方法见下节）
- 最低部署目标：**iOS/iPadOS 15.0**（实测设备 iPhone + iPad Air 2 iPadOS 15.8.2）

## 工程形态：Swift Package（非 .xcodeproj）

源码组织为 **Swift Package**（`ArchiveSync/Package.swift`，纯文本、可审计）：
Xcode 13+ 可直接打开 Package 运行 iOS App，因此不需要在 Windows 侧手写 `.xcodeproj/project.pbxproj`（该格式带 UUID，跨 Xcode 版本手工维护不可靠）。

```
ArchiveSync/Package.swift        # swift-tools 5.9；platforms: iOS 15
ArchiveSync/Sources/ArchiveSync/ # App 入口 / Domain / Networking / Persistence / Security / Features
```

## 在 Mac 上编译运行（首次收口步骤）

1. **取代码**：把整个 `client/ArchiveSync/` 目录同步到 Mac（保持目录结构）。
2. **打开**：Xcode → File → Open… → 选中 `ArchiveSync/Package.swift`（不是目录）→ Open as Package。Xcode 会自动解析 SPM 依赖（本项目**零第三方依赖**，无需网络拉包）。
3. **选目标**：顶部 destination 选任一 iOS 15+ 模拟器（如 iPhone 15 / iOS 17）→ ⌘R 运行。
   - 若报 swift-tools 版本不符：把 `Package.swift` 首行 `// swift-tools-version:5.9` 改成你本机 Xcode 支持的版本（5.7 及以上任意值均可），其余不动（tech-spec §9 风险标注）。
4. **（推荐）改挂正式 xcodeproj**：首次编译通过后，建议在 Mac 上 File → New → Project → iOS App（Interface: SwiftUI）创建 `ArchiveSync.xcodeproj`，然后把 `Sources/ArchiveSync/**` 全部拖入并添加为本地 Swift Package 依赖——这样后续真机签名/归档用标准工程承载。本卡不预置 pbxproj（理由见 tech-spec §6）。

### 挂接 Info.plist（`ArchiveSync/Info.plist`）

Swift Package 形态由 SPM 自动生成 Info.plist，不需要本模板；**仅在 Mac 上改用正式 xcodeproj 时需要挂接**本仓库提供的模板：

1. 在 Xcode 里选中 Target → **Build Settings** → 搜索 `Info.plist File`，把路径指向 `ArchiveSync/Info.plist`（或从 Finder 把该文件拖进工程并勾选「Copy items if needed」后在 Build Settings 指向它）。
2. 或走图形界面：Target → **Info** → **Custom iOS Target Properties**，把模板里的 `NSLocalNetworkUsageDescription` 一项加进去（键名照抄、文案可按需微调，但须说明用途）。
3. 两种方式**二选一**，不要两边都加，避免键重复定义。
4. 模板已写明为何**不配** `NSAppTransportSecurity` 例外与 `NSBonjourServices`（论证见 `docs/tech-spec.md` §5.2）：信任内部 CA 后走系统信任链，且本 App 手动输入 IP 直连、无 Bonjour 发现；真机若被 ATS 拦截再按 §5.2 预案处理。

## 真机侧载（免费 Apple ID 个人签名，设计文档 §14.9）

1. Xcode → Settings → Accounts → 登录 Apple ID（免费即可，Personal Team）。
2. 真机用数据线连接 Mac；首次连接时在手机上点「信任」。
3. Xcode → Signing & Capabilities → Team 选 Personal Team；Bundle Identifier 改为唯一值（如 `com.<你的名字>.archivesync`）。
4. 选择真机 destination → ⌘R 安装运行；手机上需在 设置 → 通用 → VPN与设备管理 信任该开发者证书。
5. **免费签名 7 天过期**：到期后需重新 ⌘R（数据不丢，签名只影响启动）。

## 首次收口验证清单（Mac 侧）

- [ ] Package.swift 在 Xcode 打开无解析错误（版本不匹配时按上节第 3 步调整）
- [ ] ⌘B 编译零错误（本卡静态自查已过，但 Swift 类型检查以编译器为准）
- [ ] 模拟器启动到 RootView 占位页（四页签可见）
- [ ] ATS 论证实测：连接已信任内部 CA 的服务器成功发起 `/healthz` 预检（tech-spec §5.2；若被 ATS 拦截按其预案加 NSExceptionDomains）
- [ ] iPad Air 2（iPadOS 15.8.2）安装启动冒烟（设计文档 §11 里程碑 2 前置项）

## 本卡范围声明（不越界）

- 已交付：分层骨架、契约 DTO 全量字段（逐字对齐 JSON tag）、错误码处置表、SyncEngine 流程骨架、Core Data 六实体纯代码模型、Keychain 接口、冲突副本命名与三态推导**纯函数**、五页签/引导占位 View。
- 未实现（后续里程碑）：同步引擎传输流水线、21 页 UI、后台会话接入（`BGTaskScheduler`/discretionary session）、实际 Keychain 读写接线（接口已冻结）、`TransferCoordinator`。
- 客户端依赖的服务端能力缺口（ui-spec G-1/G-2 等）：版本历史端点未实现、下载无 Range 断点续传——客户端按 tech-spec §2.3 处置表降级。
