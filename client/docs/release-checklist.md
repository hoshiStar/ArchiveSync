# ArchiveSync 客户端真机收口清单

> ⚠️ **编译已验证，运行验收未开始。** 2026-11-21 已在本 Mac 用 Xcode 15.2 (15C500b) 工具链对全部源码做 iOS 15 模拟器目标全量类型检查：**零错误**（遗留 2 个警告见下）；同日正式工程 `ArchiveSync.xcodeproj` 已迁入仓库并完整构建通过。模拟器启动与真机走查仍属待办；真机收口前不要在真机装载真实数据或做同步验收。

依据：设计文档第 14 节第 9 条（免费 Apple ID 个人签名，§14.9）、第 13 节支持矩阵（§13，文档 L337）与验收断言 #9（L308）、验证环境清单交付物（L338）。技术方案见 [`tech-spec.md`](tech-spec.md) §5.2（内部 CA 证书信任 / ATS 论证），UI 走查见 [`ui-spec.md`](ui-spec.md)。

本清单分四段：**编译 → 签名 → 侧载 → 验收走查**，最后附**验证环境清单**（交付物，填写位待补）。

---

## 一、编译（Mac + Xcode）

- [x] 取代码：把整个 `client/ArchiveSync/` 目录同步到 Mac（保持目录结构）。
- [x] Xcode → File → Open… → 选中 `ArchiveSync/Package.swift`（不是目录）→ Open as Package。本项目零第三方依赖，无需网络拉包。
- [x] 若报 swift-tools 版本不符：按 `client/README.md` 第 3 步把 `Package.swift` 首行 `// swift-tools-version:5.9` 改为本机 Xcode 支持的版本（5.7 及以上均可），其余不动。
- [x] ⌘B 编译零错误（**2026-11-21 Mac 实测**：Xcode 15.2 工具链 `swiftc -typecheck -target x86_64-apple-ios15.0-simulator` 全量源码零错误；同日正式工程 `ArchiveSync.xcodeproj` 对 app target 完整 `xcodebuild -sdk iphonesimulator` 构建（编译+链接）**BUILD SUCCEEDED**，产物 `ArchiveSync.app` Info.plist 合并验证通过）。遗留 2 个非阻断警告，属后续独立卡：①`SyncEngine.swift:55` `NSLock.try()` 异步上下文告警（Swift 6 将变错误，涉及引擎锁策略）；②`FileDetailView.swift:189` QuickLook 强转桥接告警（数据源契约下安全）。
- [ ] 模拟器启动到 RootView（四页签可见）。**前置**：本机 Xcode 15.2 尚未安装 iOS 模拟器 Runtime（`xcrun simctl list devices available` 为空），需先在 Xcode → Settings → Platforms 下载。
- [x] 正式 xcodeproj 已入库（**2026-11-21 完成**）：`ArchiveSync/ArchiveSync.xcodeproj`——单 target `ArchiveSync`、38 个源码全量挂载、部署目标 iOS 15.0、bundle id 占位 `com.archivesync.app`、`INFOPLIST_FILE` 挂接仓库模板；`xcodebuild -sdk iphonesimulator` 构建实测通过。后续真机签名与归档以该工程承载（Package 形态仅作 CLI 类型检查基线）。

## 二、签名（免费 Apple ID 个人签名）

对齐设计文档第 14 节第 9 条：**Human 已答复没有付费开发者账号**，采用免费 Apple ID 个人签名真机侧载，不做 TestFlight / App Store。

- [x] Xcode → Settings → Accounts → 登录 Apple ID（**2026-11-21 已完成**：Apple ID `8617328337102` 已登录，Team 显示「兴磊 陈 (Personal Team)」，Role: User——免费个人签名前提就绪，无需付费会员）。
- [ ] Signing & Capabilities → Team 选 **兴磊 陈 (Personal Team)**。
- [ ] Bundle Identifier：工程当前为占位值 `com.archivesync.app`，签名前在 Xcode → Signing & Capabilities 改为全设备唯一值（如 `com.<你的名字>.archivesync`），避免与真机上其他 App 冲突。
- [ ] 确认未启用需要付费资格的能力（Push Notifications、App Groups、iCloud 等 MVP 均不需要）。
- [ ] **7 天重签提醒**：免费个人签名 7 天过期，到期后 App 无法启动；每 7 天需用数据线连 Mac 重新 ⌘R 签名安装一次（数据不丢，签名只影响启动）。在日历设一个 7 天周期提醒。
- [ ] 后续可选升级（不在 MVP）：购买 $99/年付费会员可换 1 年有效期签名并启用 TestFlight / Ad Hoc，免去每 7 天重签。

## 三、侧载（装到两台自有真机）

> **iPhone（iOS 27）安装通道实测记录（2026-11-21）**：本 Mac（Ventura 13.6.9，MBP 2017 系统上限）最高 Xcode 15.2，其 DDI 不含 iOS 27 个性化变体（`0xe800010f PersonalizedBundleMissingVariant`），Xcode ⌘R 与 `devicectl device install` **均被 DDI 挂载拦截**（iOS 27 已把开发者通道安装统一收口到个性化 DDI）。可行替代：Xcode 正常签名构建（destination 选 Any iOS Device，⌘B 不触发 DDI）→ 产物打包 `.ipa`（已存 `~/Downloads/ArchiveSync.ipa`，Personal Team 签名、描述文件含 iPhone UDID、有效期至 2026-11-28）→ **Apple Configurator 侧载**。注意：最新 Configurator 要求 macOS 14+，本机装不上——需在更高 macOS 的 Mac 上装，或改用其他免 DDI 安装工具；iPad（iPadOS 15.8.2）不受此限，Xcode ⌘R 直装。

- [ ] 真机用数据线连接 Mac；首次连接时在手机上点「信任此电脑」。
- [ ] iPhone（iOS 27）：用 `~/Downloads/ArchiveSync.ipa` 经免 DDI 通道侧载（见上方实测记录）；iPad Air 2：选真机 destination → ⌘R 安装运行。
- [ ] 手机上：设置 → 通用 → VPN与设备管理（旧系统为「描述文件与设备管理」）→ 信任该开发者证书。
- [ ] 首次连接服务器时按引导页两步信任内部 CA：①安装 Caddy Local Authority 根证书描述文件；②在「证书信任设置」里开启对该根证书的完全信任（两步缺一不可，见 `server/deploy/README.md` §7.5 与 tech-spec §5.2）。
- [ ] ATS 论证实测：不配置 `NSAppTransportSecurity` 例外的前提下，能向已信任内部 CA 的服务器成功发起 `/healthz` 预检（tech-spec §5.2；若被 ATS 拦截，再按其预案加 `NSExceptionDomains`，属真机验证项）。
- [ ] 分别对 **iPhone（iOS 27）** 与 **iPad Air 2（iPadOS 15.8.2）** 各完成一次安装与信任。

## 四、验收走查（对齐设计文档 L337 支持矩阵）

在 **iPhone（iOS 27）** 与 **iPad Air 2（iPadOS 15.8.2）** 两台实测设备上，逐项确认下列四步全部走通（App 最低部署目标 iOS/iPadOS 15.0）：

| # | 走查项 | iPhone（iOS 27） | iPad Air 2（iPadOS 15.8.2） |
| --- | --- | --- | --- |
| 1 | 本地文件操作（导入 / 浏览 / 打开 / 删除 / 恢复） | [ ] | [ ] |
| 2 | 配对连接（服务器地址 + 8 位配对码 + 证书信任两步后连上） | [ ] | [ ] |
| 3 | 上传下载（选中文件上传、从服务端下载，内容一致） | [ ] | [ ] |
| 4 | 冲突保留（同一基线两设备并发改同名文件，冲突副本保留、两份不丢） | [ ] | [ ] |

**iPad Air 2 真机安装冒烟**（设计文档 L337 列为里程碑 2 前置项，分发改免费签名后不再受 TestFlight iOS 16+ 限制）：

- [ ] 安装成功（能装上并出现在主屏幕）
- [ ] 启动成功（能打开、不闪退）
- [ ] 浏览文件列表成功（进入文件页能看到列表 / 空态）

**旧设备专项**（设计文档 §13 风险项）：iPad Air 2 硬件较老，额外确认大文件传输与长列表滚动可用，不承诺与新机型同等的后台调度频率。

---

## 五、验证环境清单（交付物，对齐 L308 / L338）

> 填写位待 Human / 真机收口执行人补齐；补齐后本清单即为设计文档 L338 所述「里程碑交付物」。

| 项 | 要求 | 填写位 |
| --- | --- | --- |
| Mac | 能运行下列 Xcode 并用数据线连接两台真机 | 待填（机型 / macOS 版本） |
| Xcode | 需支持 iOS 15 部署目标并能打开 swift-tools 5.9 的 Swift Package（5.7+ 均可）；实测参考环境 Xcode 27（支持 iOS 15–27 部署目标区间） | 待填（本机 Xcode 版本） |
| 开发者账号 | **无付费账号**（Human 已答复）→ 免费 Apple ID 个人签名（Personal Team），7 天重签；不走 TestFlight / App Store | 已用 Apple ID：8617328337102（手机号）；Team：兴磊 陈 (Personal Team) |
| 真机 1 | iPhone，iOS 27 | UDID：待填 ｜ 实际系统版本：待填 |
| 真机 2 | iPad Air 2，iPadOS 15.8.2（该机型系统上限） | UDID：待填 ｜ 实际系统版本：待填 |
| 重签提醒 | 免费签名 7 天过期，每 7 天重签重装一次 | 已设日历提醒：[ ] |

> UDID 获取：Xcode → Window → Devices and Simulators → 选中设备 → Identifier 字段；真机需在「信任此电脑」后可见。
