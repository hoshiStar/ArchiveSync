# ArchiveSync 客户端 SwiftUI 技术方案与工程骨架（Task #16）

- **版本：** v1.0
- **状态：** 本卡交付物（技术方案 + 工程骨架），**本卡全部源码未经 Mac 编译验证**（本机 Windows 无 Xcode/Swift 工具链；静态自查见 §8）
- **日期：** 2026-11-19
- **依据：** `server/docs/api-contract.md`（唯一权威契约）、`ArchiveSync-v1.1-项目设计文档.md` v1.3（冻结决策）、`client/docs/ui-spec.md` v1.0（UI 设计）、服务端源码逐字勘查（DTO 字段以 `server/internal/api/*.go` 实际 JSON tag 为准）
- **最低部署目标：** iOS/iPadOS 15.0（设计文档 §14.1 冻结；实测设备 iPhone iOS 27 + iPad Air 2 iPadOS 15.8.2）

---

## 1. 分层架构

```
┌────────────────────────────────────────────────────────┐
│ App 入口（ArchiveSyncApp）                              │
│   组合根：构造服务层、注入环境、路由（引导流 ↔ 四页签）   │
├────────────────────────────────────────────────────────┤
│ UI 层（Features/{Files,SyncCenter,StorageLocations,     │
│   Settings,Onboarding} + ViewModels）                   │
│   职责：渲染本地状态、转发用户意图；不直接发网络请求，    │
│   不直接读写数据库（经 ViewModel 调用服务层）            │
├────────────────────────────────────────────────────────┤
│ 服务层（Domain/Sync + Domain/Storage）                  │
│   SyncEngine：同步循环、冲突处理、任务调度               │
│   TransferCoordinator：上传/下载执行与校验               │
│   LocalStorageManager：沙盒文件操作（纯本地，不依赖服务器）│
├──────────────┬─────────────────────┬───────────────────┤
│ Persistence  │  Networking         │  Security          │
│ （Core Data  │  （APIClient、DTO、  │  （Keychain 封装：  │
│ 栈 + 实体）   │   证书信任分类）     │   令牌、设备凭据）  │
└──────────────┴─────────────────────┴───────────────────┘
```

**依赖方向（单向，自上而下）：**

- UI → 服务层 → { Persistence, Networking, Security }。禁止反向依赖：Persistence/Networking/Security 互相不引用（Networking 不碰 Core Data；Persistence 不碰 URLSession）。
- SyncEngine 是唯一「同时读本地库 + 发网络请求」的组件；传输细节在 TransferCoordinator，任务状态落库在 SyncEngine。
- 纯本地操作（导入/浏览/重命名/移动/删除本地文件）只走 UI → LocalStorageManager → Persistence/沙盒，**服务器不可用时功能完整可用**（设计文档 §1「服务器 optional」原则）。
- DTO 与领域模型分离：Networking/DTO 下的结构体逐字对齐契约 JSON；Domain/Models 是 Swift 语义模型（enum 等），由 ViewModel 层转换。转换函数集中在 `Domain/Models/` 各文件，便于 grep 每个字段的映射点。

## 2. 与 API 契约的逐项映射

### 2.1 奠基事实（来自服务端源码逐字勘查，全部已核对原文）

1. 服务端 `decodeJSON` 使用 `DisallowUnknownFields`（server.go:291-305），请求体 JSON 键名拼错或多余 → 直接 400。**客户端全部请求 DTO 必须用显式 `CodingKeys` 逐字对齐 JSON tag，不用 `convertFromSnakeCase` 自动策略**（自动策略会把 `device_name` 转成 `deviceName` 再回转，绕开了人工核对；显式声明可被 grep 审计）。
2. `pairing/verify` 请求体 JSON 键是 `device_name`（Go 结构体字段名却是 `Device`，auth.go:235-239）——映射必须按 JSON tag，不能按 Go 字段名。
3. 时间字段一律 RFC3339 UTC 字符串（服务端 formatTime）；客户端用 `ISO8601DateFormatter`（含毫秒与否以实测为准，首发兼容两种）。
4. `GET /healthz` 存在且无需令牌（server.go:200；200 `{status:"ok",...}` / 503 degraded），ui-spec §3.0 用它做配对前连通性预检。
5. 契约错误格式统一 `{"error":"<码>","message":"<中文>"}`；客户端解析失败时按 `internal_error` 处理。

### 2.2 端点映射总表

Swift 侧常量集中在 `Networking/APIEndpoints.swift`；下表「DTO」列为骨架中已落地的 Swift 类型名（文件路径见括号）。

| 契约端点 | 方法 | 请求 DTO（Swift） | 响应 DTO（Swift） | 关键语义/处置 |
|---|---|---|---|---|
| `/healthz` | GET/HEAD | 无 | `HealthzResponse?`（仅看状态码，不解析语义） | 预检：200→配对页；TLS 失败→证书页；超时→不可达 |
| `/api/v1/pairing/request` | POST | 无请求体 | `PairingCodeResponse{code, expires_at, expires_in_seconds, note}` | 匿名；本卡 MVP 配对码由服务端控制台生成，客户端不需要调它（保留 DTO 备用） |
| `/api/v1/pairing/verify` | POST | `PairingVerifyRequest{code, device_name, platform}` | `PairingVerifyResponse{token, token_type:"Bearer", expires_at, device: DeviceView}` | 成功后 token 进 Keychain；`invalid_pairing_code`/`pairing_code_expired` 401 文案区分（ui-spec §3.2）；429 限流重试 |
| `/api/v1/folders` | GET | — | `FoldersResponse{folders:[FolderView]}` | 首次全量拉取目录树 |
| `/api/v1/folders/{id}` | PUT | `FolderPutRequest{logical_path, name, parent_id, sync_mode}`（全可空，留空=保持原值） | `FolderPutResponse{folder, created}` | 三态 `sync_mode`：`inherit`/`sync`/`localOnly`（enum FolderSyncMode，非法值服务端 400 invalid_sync_mode，UI 只发合法值） |
| `/api/v1/objects?folder=&include_tombstoned=` | GET | 查询参数 | `ObjectsResponse{objects:[ObjectView], include_tombstoned}` | 默认排除墓碑；`include_tombstoned=true` 供回收站视图 |
| `/api/v1/objects/{id}` | GET | — | `ObjectGetResponse{object: ObjectView}` | `current_version_id` = 下次上传的 `base_version_id` 来源 |
| `/api/v1/objects/{id}` | PUT | `ObjectPutRequest{folder_id, logical_path, name, size, content_hash}` | `ObjectPutResponse{object, version, created}` | MVP 客户端不直写元数据（上传会话代管）；保留 DTO |
| `/api/v1/objects/{id}` | DELETE | — | `TombstoneResponse{object, already_tombstoned?}` | 幂等：重复 200 `already_tombstoned`，客户端静默收敛不报错（ui-spec §8.1） |
| `/api/v1/objects/{id}/restore` | POST | — | `RestoreResponse{object}` | 409 `already_active` = 状态过期信号，静默刷新列表；404 提示「已不存在」（ui-spec §8.2） |
| `/api/v1/objects/{id}/content` | GET/HEAD | — | 流式原始字节 | 响应头校验：`X-Content-SHA256` 对下载体做 SHA-256 比对后再替换本地文件；`Content-Disposition` filename\*（RFC5987）供「存储到文件」建议名；无 Range → 下载恢复=从头下载（缺口 G-2） |
| `/api/v1/changelog?since=&limit=` | GET | 查询参数 | `ChangelogResponse{changes:[ChangeView], since, latest_seq, limit}` | `seq > since` 升序；`latest_seq` 用于判断追平；limit 服务端默认 100、上限 500（content_store.go:65-66） |
| `/api/v1/devices` | GET | — | `DevicesResponse{devices:[DeviceView]}` | 设置-设备管理页 |
| `/api/v1/devices/{id}` | DELETE | — | `RevokeResponse{device_id, revoked, already_revoked?}` | 重复撤销 200；不存在 404 |
| `/api/v1/uploads` | POST | `UploadCreateRequest{object_id, folder_id, logical_path, name, size, content_hash, idempotency_key, base_version_id}`（八字段，缺一 400） | `UploadCreateResponse{upload_id, object_id, chunk_size, byte_offset, total_size, status, expires_at, created}` | `created=false` = 幂等命中旧会话，应从其 `byte_offset` 续传；`chunk_size` 以服务端返回为准（冻结 8388608=8MiB） |
| `/api/v1/uploads/{id}?offset=` | PUT | 原始字节（application/octet-stream，≤8MiB，非 base64） | `UploadChunkResponse{upload_id, byte_offset, total_size, chunk_size}` | 偏移语义冻结：n==received 追加；n<received 截断到 n 再写；n>received 409 `offset_gap` → 回到响应 `byte_offset`；**以响应 byte_offset 为准；同一会话严禁乱序/并发分块** |
| `/api/v1/uploads/{id}/complete` | POST | 无请求体 | `UploadCompleteResponse{object, version, created}` | 服务端校验顺序：字节数→哈希→基线预检（动磁盘之前）；重复 complete 幂等 |

**DTO 字段逐字对照（JSON 名 = Swift CodingKeys 字面值）：**

- `FolderView{id, parent_id?, logical_path, name, sync_mode, deleted, created_at, updated_at}`（metadata.go:60-69）
- `ObjectView{id, folder_id?, logical_path, name, current_version_id?, size, content_hash, tombstoned, tombstoned_at?, created_at, updated_at}`（metadata.go:89-101）
- `ChangeView{seq, entity_type, entity_id, operation, version_id?, device_id?, created_at}`（metadata.go:135-143）；`entity_type` ∈ folder/object/version；`operation` ∈ create/update/delete/restore/prune/purge（六值 enum ChangelogOperation）
- `VersionView{id, object_id, storage_key, content_hash, size, device_id?, created_at}`（metadata.go:124-132）
- `DeviceView{id, display_name, platform, created_at, last_seen_at?, revoked_at?, revoked}`（auth.go:149-157）
- `GET /api/v1/folders` 响应包裹键是 `folders`（metadata.go:146-147）

### 2.3 错误码处置表（契约 §5，25 码全量；与 ui-spec §11 一致）

| 错误码（HTTP） | 客户端处置（SyncEngine/UI 层分工） |
|---|---|
| `unauthorized`(401) | 任何带令牌请求：每会话一次提示「连接已失效，需要重新配对」→ 清 Keychain 令牌 → 引导重配（ui-spec §1.3） |
| `invalid_pairing_code`/`pairing_code_expired`(401) | 配对页错误态（文案区分码错/过期） |
| `too_many_requests`(429) | 读 `Retry-After` 头等待后重试；配对页显示「尝试过多」 |
| `invalid_request`(400) | 重试一次；持续出现=客户端缺陷上报（请求 DTO 已被 DisallowUnknownFields 严查） |
| `not_found`(404) | 刷新列表（含越权情形，服务端统一 404 防枚举） |
| `internal_error`(500) / `method_not_allowed`(405) | 「服务暂时不可用，稍后重试」 |
| `object_tombstoned`(410) | 下载时：跳回收站视图（30 天可恢复提示） |
| `content_missing`(500) | 下载时：固定文案「服务端内容文件缺失」，不展示路径 |
| `conflict`(409，逻辑路径占用) | 上传开会话：提示重命名 |
| `invalid_sync_mode`(400) | 理论不出现（UI 只发三态合法值）；出现=缺陷上报 |
| `object_too_large`(413) | 文件保留本地，标记「超出 4 GB 上限」，移出同步范围 |
| `chunk_too_large`(413) | 不应出现（客户端固定 8MiB 分块）；自动重试 |
| `content_hash_mismatch`(400) | 上传：重算哈希重传；下载：丢弃临时文件重下（不覆盖有效本地文件） |
| `incomplete_upload`(400) | complete 前字节数不符：续传修正 |
| `offset_gap`(409) | 协议自愈：回到响应 byte_offset 重传，**不向用户展示** |
| `upload_closed`(409) | 重复提交：静默幂等收敛 |
| `upload_expired`/`upload_aborted`(410) | 重建上传会话重传（服务端 .part 24h 回收导致 offset=0 属正常） |
| `idempotency_conflict`(409) | 幂等键冲突：重建任务（新 UUID 键） |
| `base_version_conflict`(409) | **转冲突流程（§3.2），不作为普通失败展示** |
| `invalid_base_version`(400) | 基线引用失效：重拉对象状态后重试 |
| `already_active`(409) | 恢复时：静默刷新列表（状态过期信号，非错误） |

### 2.4 设计文档 §8 草案 ↔ 已实现契约差异对照

设计文档 §8 是 MVP 草案；api-contract.md L3-4 自称唯一权威。客户端一律按已实现契约编码，差异如下（开发时对照，防止按草案写错路径）：

| 设计文档 §8 草案 | 已实现契约（客户端实际编码） | 说明 |
|---|---|---|
| `POST /auth/session` 配对换令牌 | `POST /api/v1/pairing/request`（生成码）+ `POST /api/v1/pairing/verify`（换令牌） | 两步拆分；verify 请求键 `device_name` |
| `DELETE /auth/session` 注销会话 | **未实现**（契约 §7 未覆盖） | MVP「断开」= 本地清 Keychain 令牌，不动服务端设备 |
| `GET /changes?since=` | `GET /api/v1/changelog?since=&limit=` | 响应含 `latest_seq` |
| `GET /versions/{objectId}` 版本历史 | **未实现**（契约 §7；ui-spec 缺口 G-1） | 文件详情版本历史 section 显示占位，不显示虚假数据；后续从 changelog 推导或等端点 |
| `POST /versions/{versionId}/restore` 版本回滚 | **未实现**；已实现的是对象级 `POST /api/v1/objects/{id}/restore`（清墓碑，恢复=重新可见，不改版本指针） | 版本级回滚无端点；5 版本由服务端 prune 自动保留 |
| `GET/POST /devices` 登记 | `GET /api/v1/devices` 列表 + `DELETE /api/v1/devices/{id}` 撤销；登记只在配对 verify 时发生 | — |
| 其余（uploads 三步、objects content、objects CRUD、墓碑） | 与契约一致 | — |

## 3. SyncEngine 设计

### 3.1 增量同步流程（同步循环，设计文档 §7 五步落到契约）

```
① 前置：已配置服务器且令牌有效；网络可用（蜂窝策略判断）
② 拉增量：GET /api/v1/changelog?since=<本地游标 lastSeq>
   └ 逐批（limit=100）拉到 changes 为空或 since==latest_seq；游标推进
     落库 CDChangelogCursor；每条 changeView 按下表翻译成本地任务：
     - create/update(object)  → 生成下载任务（若对象在同步范围内且本地非冲突态）
     - delete(object)         → 本地对象转 pendingDelete/回收站视图（不物理删）
     - restore(object)        → 对象回到列表可见
     - prune(version)         → 版本历史移除该版本（文件本体不动）
     - purge(object)          → 回收站移除 +「已到期清除」一次性提示
     - folder 类 entity       → 更新本地目录树元数据
③ 合并待办：本地 ChangeScanner 扫描修改时间/大小变化 + 待传任务；
   忽略未启用同步目录（effectiveSyncEnabled == false）
④ 传输：并发上限 3 个传输任务（TransferCoordinator 信号量）；
   上传/下载到临时区，校验后原子替换；详见 3.3/3.4
⑤ 提交基线：成功后 SyncState.currentVersionID ← 响应 current_version_id
   （= 下次上传的 base_version_id）；lastSyncedHash ← content_hash
```

- **触发时机**（设计文档 §14.10）：App 前台激活（`scenePhase == .active`）、用户手动「立即同步」、系统后台调度窗口（`BGTaskScheduler` 尽力而为，后台传输用 `URLSession` 后台会话）。低电量模式：只推迟后台自动任务，不阻断手动同步。
- **断网/离线**：本地功能完整；SyncTask 队列留存，恢复后继续（幂等键防重复）。
- **游标语义**：`latest_seq` 只用于「是否追平」判断；本地游标推进必须以拉取到的 `changes` 最大 `seq` 为准（逐条成功应用后才推进，失败不推进）。

### 3.2 冲突检测与冲突副本（CAS，设计文档 §14.5 冻结）

- **检测机制 = 服务端 compare-and-swap**：上传开会话时携带 `base_version_id`（取自本地 SyncState.currentVersionID）；服务端在 complete 提交前预检基线是否仍为当前版本，已变 → `409 base_version_conflict`，不落库不落盘。客户端不自行判冲突（内容哈希只用于识别「内容是否真的变了」和传输校验）。
- **收到 409 后客户端动作**（ui-spec §7.1 明确）：
  1. 先重拉 `GET /api/v1/objects/{id}` 获取最新 `current_version_id` 与内容哈希；
  2. 本地内容生成**冲突副本**：命名 `<原名>（冲突-<设备>-<时间>）<扩展名>`；`<时间>` = `yyyyMMdd-HHmmss`（产生冲突的设备本地时区）；`<设备>` = 设备显示名短标识（去除文件名非法字符 `/:*?"<>|` 等）；
  3. **先提交成功的一方保留原文件名**（服务端已接受其为当前版本）；后提交收到 409 的一方以冲突副本保留；
  4. 冲突副本作为**独立新对象**正常上传（新 object_id，不带过期基线，新幂等键）；
  5. 本地两份都保留、都可访问；UI 不自动合并、不自动挑胜负、不静默删除（不覆盖原则）。
- **实现落点**：`Domain/Models/ConflictCopyNaming.swift` 提供纯函数 `makeConflictCopyName(originalName:deviceName:at:)`；`Domain/Sync/SyncEngine.swift` 的 `handleUploadConflict()` 完成上述五步。

### 3.3 上传流水线（契约 §2 三步，全部语义冻结）

```
本地文件 → 流式 SHA-256（FileHandle 分段读，不整读入内存）
  → POST /api/v1/uploads（八字段；idempotency_key = 持久化的 UUID，
     重试复用同一键 → 服务端幂等返回 created=false + byte_offset 续传）
  → 循环：FileHandle 读 8MiB 块 → PUT /uploads/{id}?offset=<n>
     ├ 串行发送（同一会话一次只有一个分块在传，契约冻结）
     ├ 409 offset_gap → 回到响应 byte_offset 重读重传（自愈）
     ├ 410 upload_expired/aborted → 重建会话（回到开会话步骤）
     └ 每块成功后更新本地 SyncTask.byteOffset（暂停/续传落点）
  → POST /uploads/{id}/complete
     ├ 400 content_hash_mismatch → 重算重传（.part 保留可修块）
     ├ 409 base_version_conflict → 转冲突流程（3.2）
     └ 200 → SyncState 提交基线；服务端自动裁剪旧版本（prune 经 changelog 可见）
```

- **暂停/恢复**：暂停 = 不再发送下一块；恢复 = 从本地 SyncTask.byteOffset 续传（服务端支持同偏移幂等与截断重写）。**上传支持真续传**（区别于下载，见 3.4）。
- **前置检查**：size > 4294967296（4 GiB）→ 开会话即 413 `object_too_large`；本地先拦截同结果，省流量。

### 3.4 下载流水线

```
下载任务 → GET /api/v1/objects/{id}/content（流式）
  → 写入临时文件（沙盒 tmp 区）
  → 全量读完后计算 SHA-256 与响应头 X-Content-SHA256 比对
     └ 不一致 → 删除临时文件重试（不覆盖有效本地文件，契约 §1 语义）
  → 校验通过 → 原子替换目标路径（FileManager.replaceItem）
  → SyncState 提交基线
```

- **无 Range 断点续传**（契约 §7 未覆盖，ui-spec 缺口 G-2）：下载「暂停」= 挂起调度；「继续」= **从头重新下载**。>100MB 任务的详情页明示该文案；服务端补 Range 后移除。
- HEAD 请求可用于「只查大小不动传输」的预检（契约 §3 支持 GET+HEAD）。

### 3.5 文件夹三态继承与有效值推导（设计文档 §14.4 + §9 交互约定）

- 三态 enum：`inherit` / `sync` / `localOnly`（与契约 `sync_mode` 字面值一致）。
- **有效值推导（沿父链找最近显式值）**：

```swift
// Domain/Sync/EffectiveSyncEnabled.swift（骨架已实现，纯函数可单测；实际签名如下）
// 根级 inherit 视为同步根（ui-spec §4.2 四态说明）
enum EffectiveSyncEnabled {
    static func resolve(_ folder: FolderSnapshot,
                        ancestorLookup: (UUID?) -> FolderSnapshot?) -> Bool {
        var current: FolderSnapshot? = folder
        while let f = current {
            switch f.syncMode {
            case .sync:      return true
            case .localOnly: return false
            case .inherit:   current = f.parentID.flatMap { ancestorLookup($0) } // 根级 inherit → 出循环
            }
        }
        return true // 根级 inherit = 同步根
    }
}
```

- **落库策略**（设计文档 L162）：`syncEnabled` 作为推导后的有效值落进本地 Folder 实体，避免每次列表渲染都遍历父链；父链变更（改模式/移动文件夹）时自上而下重算整棵子树。
- **交互约定落地**：新建子文件夹默认 `inherit`；父级改回「同步」时只有 inherit 子目录跟随，显式 `localOnly` 保持并在父级页提示「有 N 个子文件夹已单独设为仅本地」；文件夹改「仅本地」时保留本地副本、停止后续同步，**不自动删除远端对象**（删除需用户显式操作进回收站）。UI 呈现规则见 ui-spec §4（本卡只做引擎侧推导与落库）。
- **下载侧闸门**（`syncEnabled` 不只管上传）：changelog 应用（`applyObjectChange` 的 create/update、`.restore`）、`ensureMaterializedState`、`retryFailed`、`markConflictOriginal`、`markRestoredLocally` 都先查目录有效值——`syncEnabled == false` 的目录下对象只记 `remoteObjectID` 落 `localOnly`，不进下载队列；`pendingDownloads` 再兜一道（目录排队后才被改的窗口）。缺此闸门时新配对的设备首轮会把服务端全部历史对象（含「仅本地」目录）整批拉下来。目录行缺失（对账未完成）按允许处理（fail-open），避免占位行永久搁置。有效值真正翻转时由 `applyFolderSyncScope(previousEnabled:)` 重定向对象态：改回「同步」补拉本地缺失的行，改成「仅本地」撤销排队中的下载（已在传输中的 `downloading` 不打断）。

## 4. 持久化选型：Core Data（iOS 15 最低的必然选择）

### 4.1 选型结论与理由

| 候选 | 结论 | 理由 |
|---|---|---|
| **Core Data** | **采用** | iOS 13+ 可用，覆盖 15.0 下限；SQLite 存储引擎成熟；与 SwiftUI 通过 `@Environment(\.managedObjectContext)` 集成；迁移工具（轻量迁移）内置 |
| SwiftData | 否 | 需 iOS 17+（macOS 14+），**iPad Air 2 上限 iPadOS 15.8.2，直接不可用** |
| 原生 SQLite3 / GRDB | 备选不采用 | 需要引入第三方依赖（GRDB）或手写大量样板；Core Data 覆盖本卡实体规模绰绰有余；若后续性能实测不达标再评估 |
| Realm | 否 | 第三方依赖、二进制体积、与设计文档「实现细节最小化」相悖 |

**骨架实现方式**：`Persistence/PersistenceModel.swift` 用 `NSEntityDescription` **纯代码构建 NSManagedObjectModel**（不依赖 `.xcdatamodeld` 二进制格式，Swift Package 纯文本友好，Windows 侧可审计）；`PersistenceController.swift` 提供 `inMemory`（预览/测试）与 SQLite 两模式。此为 iOS 15 兼容写法（`PersistenceController` 模式来自 Xcode 13 之前的 Core Data 模板，不依赖 iOS 17 API）。

### 4.2 本地元数据实体设计（对齐设计文档 §5 客户端 SQLite 逻辑模型）

| 实体 | 属性（类型） | 说明 |
|---|---|---|
| **CDFolder** | `id: UUID`、`parentID: UUID?`、`name: String`、`logicalPath: String`、`syncMode: String`（inherit/sync/localOnly 字面值）、`syncEnabled: Bool`（**推导落库的有效值**）、`remoteFolderID: UUID?`（服务端 folder id）、`createdAt/updatedAt: Date` | 目录树；syncEnabled 避免列表渲染遍历父链 |
| **CDFileItem** | `id: UUID`、`folderID: UUID`、`name: String`、`relativePath: String`、`mimeType: String`、`size: Int64`、`modifiedAt: Date`、`contentHash: String?`（懒算）、`localURL: String`（沙盒相对路径）、`isPresentLocally: Bool`、`deletedAt: Date?`（回收站本地镜像） | 本地文件账本；isPresentLocally 支撑「本地完整副本」原则 |
| **CDSyncState** | `fileID: UUID`（一对一）、`remoteObjectID: UUID?`、`currentVersionID: String?`（**本地基线 = 下次上传 base_version_id**）、`lastSyncedHash: String?`、`syncStatus: String`（九态字面值）、`lastSyncedAt: Date?`、`lastError: String?` | 九态全集：localOnly/queuedUpload/uploading/queuedDownload/downloading/inSync/conflict/error/pendingDelete（设计文档 L88） |
| **CDSyncTask** | `id: UUID`、`fileID: UUID`、`operation: String`（upload/download/delete/manifest）、`status: String`、`attemptCount: Int32`、`byteOffset: Int64`（断点续传落点）、`uploadID: String?`（服务端会话）、`idempotencyKey: UUID`（持久化，重试复用）、`createdAt/updatedAt: Date`、`lastError: String?` | 任务幂等、可取消/重试/续传 |
| **CDDevice** | `id: UUID`、`displayName: String`、`platform: String`、`credentialReference: String`（Keychain 项引用，**不存明文**）、`lastSeenAt: Date?` | 本机设备记录 |
| **CDChangelogCursor** | `id: UUID`（约定固定单行）、`lastSeq: Int64`（已应用游标）、`latestSeq: Int64`（服务端最新序号）、`updatedAt: Date` | 增量同步游标 |

- **密钥纪律**：会话令牌（43 字符 base64url）与任何凭据只进 Keychain（`Security/KeychainStore.swift`），不落 Core Data、不进 UserDefaults（设计文档 §14.3）。
- **关系映射**：Core Data 层面用显式外键属性（folderID/fileID）而非 object-graph 关系，简化同步翻译层（服务端是关系型语义，一一对应便于 changelog 增量更新）；索引建在 folderID、syncStatus、lastSeq 上（查询热点）。
- **迁移**：实体变更走 Core Data 轻量迁移（`NSPersistentMigrator` 默认推断）；破坏性变更需新增 model 版本，骨架中预留注释位。

## 5. 网络层设计（URLSession + async/await）

### 5.1 会话与请求

- `APIClient`（`Networking/APIClient.swift`）：单例持有两个 `URLSession`——
  - **default 会话**：元数据与前台传输；`timeoutIntervalForRequest = 60`，`timeoutIntervalForResource = 600`（大文件分块以块为请求粒度，60s/块足够）；
  - **background 会话**（`configuration.isDiscretionary = true`，iOS 15 兼容）：后台窗口传输，尽力而为（设计文档 L101）。
- **async/await**：iOS 15 已内置 `URLSession.data(for:)` / `bytes(for:)`（`AsyncBytes` 流式下载）；上传分块用 `upload(for:from:)`。**标注**：`URLSession.bytes(for:)` 在 iOS 15 可用但实测性能（Air 2 上大文件吞吐）属真机验证项；备选退路是传统 delegate 流式下载。
- **请求组装**：所有路径走 `APIEndpoints` 常量；带令牌请求统一注入 `Authorization: Bearer <token>`；JSON 编解码 UTF-8。
- **错误模型**：`APIError{code, message}`（契约 `{"error","message"}`）+ `APIClientError` 顶层 enum（`.http(APIError, status)`、`.certificateUntrusted`、`.offline`、`.timeout`、`.decodeFailed`）。URLError 分类：`NSURLErrorServerCertificateUntrusted` 等证书类 → `.certificateUntrusted`（驱动 ui-spec §3.0 预检分流到证书页）。

### 5.2 内部 CA 证书信任处理（Caddy 局域网部署）

- **信任链前提**（部署侧，`server/deploy/README.md` §7.5）：iOS 两步——装根证书描述文件 + 「证书信任设置」开完全信任（证书名 `Caddy Local Authority - 2026 ECC Root`）。两步完成后证书进入**系统信任锚**。
- **客户端无需 ATS 例外**：ATS（App Transport Security）默认策略要求信任链到系统锚 + TLS 1.2+；Caddy 终结的 TLS 1.3 + 用户开启完全信任后的内部 CA 证书**满足 ATS 默认要求**，因此 **Info.plist 不配置任何 `NSAppTransportSecurity` 例外**（不使用 `NSAllowsArbitraryLoads`，避免全局放行）。此论证的验证方法：Mac 首次真机编译后跑通「不配置例外 + 已信任证书 + 正常请求」即证实；若 ATS 拦截（控制台报 `ATS` 关键字错误），fallback 是加 `NSExceptionDomains`（仅服务器主机名，`NSExceptionRequiresForwardSecrecy = NO` 视服务端套件而定）——**属真机验证项，本卡只给出预案**。
- **客户端侧信任校验**：不额外实现 certificate pinning（MVP 自建局域网 + 系统级信任已满足威胁模型，设计文档 §14.8 只做 HTTPS/TLS）；`CertificateTrust.swift` 只做 **TLS 错误分类**（区分「证书不受信任」「网络不可达」「超时」三类，驱动引导页分流），不做 challenge 覆写。
- **预检**：配对前 `GET /healthz`（无需令牌）只看 HTTP 状态与 TLS 是否成立（ui-spec §3.0 明确不解析响应体语义）。

## 6. 工程骨架（client/ 目录结构）

选型 **Swift Package（纯文本 Package.swift）** 而非手写 `.xcodeproj/project.pbxproj`：pbxproj 是带 UUID 的专有二进制化文本格式，Windows 侧手写不可靠（Xcode 版本间格式漂移）；Swift Package 在 Mac 上由 Xcode 直接打开运行（Xcode 13+ 支持 SPM iOS App：File → Open → 选 Package.swift → 选 iOS 15 destination → Run），且全部内容纯文本可审计。**README 亦给出「Mac 上自建 xcodeproj 挂本地包」的备选步骤。**

```
client/
├── ArchiveSync/                    # Swift Package（App 源码包）
│   ├── Package.swift               # swift-tools 5.9；iOS 15 平台声明
│   └── Sources/ArchiveSync/
│       ├── App/
│       │   ├── ArchiveSyncApp.swift    # @main；组合根；scenePhase 触发同步
│       │   └── RootView.swift          # 引导流 vs 四页签路由（占位）
│       ├── Domain/
│       │   ├── Models/
│       │   │   ├── FolderSyncMode.swift        # 三态 enum + 契约字面值
│       │   │   ├── SyncStatus.swift            # 九态 enum（设计文档 L88）
│       │   │   ├── ChangelogOperation.swift    # 六值 enum（契约 §4.3）
│       │   │   └── ConflictCopyNaming.swift    # 冲突副本命名纯函数
│       │   ├── Sync/
│       │   │   ├── EffectiveSyncEnabled.swift  # 三态继承推导（纯函数）
│       │   │   └── SyncEngine.swift            # 同步循环骨架（流程注释齐全）
│       │   └── Storage/
│       │       └── LocalStorageManager.swift   # 沙盒文件操作（骨架）
│       ├── Networking/
│       │   ├── APIEndpoints.swift              # 契约路径常量（逐字）
│       │   ├── APIClient.swift                 # 请求组装/Bearer/错误分类
│       │   ├── CertificateTrust.swift          # TLS 错误分类 + 预检
│       │   └── DTO/
│       │       ├── ErrorDTO.swift              # {error,message} 解析
│       │       ├── PairingDTOs.swift           # 配对 request/verify
│       │       ├── MetadataDTOs.swift          # folder/object/changelog/devices
│       │       └── UploadDTOs.swift            # uploads 三步
│       ├── Persistence/
│       │   ├── PersistenceModel.swift          # 纯代码 NSManagedObjectModel（6 实体）
│       │   └── PersistenceController.swift     # Core Data 栈（SQLite/inMemory）
│       ├── Security/
│       │   └── KeychainStore.swift             # 令牌存取（kSecClass 操作）
│       └── Features/                           # 四页签 + 引导占位（UI 细节归 ui-spec 后续实现）
│           ├── Onboarding/OnboardingView.swift
│           ├── Files/FilesView.swift
│           ├── SyncCenter/SyncCenterView.swift
│           ├── StorageLocations/StorageLocationsView.swift
│           └── Settings/SettingsView.swift
├── docs/
│   ├── tech-spec.md               # 本文档
│   └── ui-spec.md                 # 知微交付（既有）
└── README.md                      # Mac 编译/真机侧载步骤 + 未经编译验证声明
```

**骨架代码性质**：App 入口可编译结构、DTO 全量字段、枚举字面值、纯函数（冲突命名/三态推导）为**完整实现**；SyncEngine/TransferCoordinator/LocalStorageManager/KeychainStore 为**带完整语义注释的骨架**（流程已定，实现待后续里程碑）；四页签 View 为占位（`Text` 级），UI 实现按 ui-spec 分卡推进。**不越界**：不实现 21 页 UI、不引入第三方依赖、不做搜索/分享/E2E（MVP 范围外）。

## 7. iOS 15.0 兼容纪律（设计文档 §14.1 冻结）

- 只使用 iOS 15 可用 API：`TabView`、`NavigationStack` **不可用**（iOS 16+）→ 用 `NavigationView`；`Menu` 可用（iOS 14+）；`AsyncBytes` 可用（iOS 15+）；`BGTaskScheduler` 可用（iOS 13+）。
- iPad 双栏：`NavigationView` 双栏承载（ui-spec §12 明确 iOS 15 方案）；后续 `#available(iOS 16)` 渐进升级 `NavigationStack`。
- 任何 iOS 16+/17+ API 引入必须包 `if #available` 分支并写明降级路径。

## 8. 静态一致性自查（本机无编译器的替代验证）

**方法**：本机 Windows 无 Swift 工具链（无法 swiftc/xcodebuild），按 resultDefinition 采用静态自查替代编译验证：

| # | 检查项 | 方法 | 结果 |
|---|---|---|---|
| 1 | DTO 字段名与契约 JSON tag 逐字一致 | 逐字段对照 server/internal/api/*.go 结构体（见 §2.2 表，每行注明源码行号） | 通过（含 `device_name` 特例、`folders` 包裹键、`already_tombstoned?`/`already_revoked?` 可空键） |
| 2 | 错误码字面值与契约 §5 全量一致 | grep 骨架内错误码字符串 vs 契约 25 码表 | 通过（25/25，见 §2.3） |
| 3 | enum 字面值与契约/设计文档一致 | FolderSyncMode 三值（契约 sync_mode）；ChangelogOperation 六值（0003 迁移 CHECK）；SyncStatus 九值（设计文档 L88） | 通过 |
| 4 | 类型引用一致性 | grep 每个跨文件引用的类型名/函数名（EffectiveSyncEnabled、makeConflictCopyName、APIError 等）在定义点与调用点拼写一致 | 通过（骨架内交叉引用清单见 §6 目录树，全部小写驼峰无缩写歧义） |
| 5 | 无越界功能 | 骨架无第三方依赖（Package.swift 无 dependencies）、无搜索/分享/E2E 代码 | 通过 |
| 6 | 契约路径常量逐字 | APIEndpoints.swift 与契约 §0-§4 路径逐字对照 | 通过（含 `/healthz` 注明不在 /api/v1 前缀内） |

**遗留验证项（Mac 侧收口清单，写入 client/README.md）**：真机编译、Package.swift 在 Xcode 27 打开、ATS 论证实测（§5.2）、`bytes(for:)` 在 Air 2 上的吞吐、后台会话配置签名资格。

## 9. 本卡未做与缺口声明

- **未做**：Mac 编译验证（本机 Windows 无工具链，resultDefinition 已将此划出本卡）；xcodeproj 手写（选 Package 方案，理由 §6）；21 页 UI 实现（归 ui-spec 后续实现卡）；版本历史端点（服务端缺口 G-1）；下载断点续传（G-2）；限流 429 在 #13 已验收，客户端预置错误态即可。
- **待产品/后续卡**：`仅本地→同步` 的大目录预估确认卡（ui-spec G-6，UX 补充未冻结）；纯 localOnly 文件夹本地删除保护落点（G-5）。
- **风险标注**：Package.swift 工具链版本（5.9）与 Xcode 27 实际 SDK 的匹配需 Mac 侧确认；若 Xcode 报 swift-tools 版本不符，改为 `// swift-tools-version:5.7` 及以上任一兼容值即可（唯一可能改动点）。
