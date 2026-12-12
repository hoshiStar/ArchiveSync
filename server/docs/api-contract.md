# ArchiveSync 服务端 API 契约（v1）

> **本文档是 ArchiveSync API 契约的唯一权威来源。**
> 客户端实现、服务端实现、验收用例三者出现分歧时，以本文档为准；改动契约必须同时改本文档与对应代码，并在同一次提交里说明理由。

本文档覆盖里程碑 3（认证）、里程碑 4（单设备上传下载）与里程碑 5 的回收站／版本保留部分（恢复端点与两个后台清理动作）。字段名、错误码、状态码均与服务端代码逐条对应，对应文件与函数在每节末尾标出。

- 服务端版本：`0.1.0`
- 基础路径：`/api/v1`
- 传输：HTTPS（MVP 只做 HTTPS/TLS，由 Caddy 反代终结，见 `server/deploy/`）
- 请求/响应体：JSON，`Content-Type: application/json; charset=utf-8`；分块上传的请求体是**原始字节**，见 2.2

---

## 0. 认证

除下列两个端点外，`/api/v1` 下所有端点都要求：

```
Authorization: Bearer <session_token>
```

| 端点 | 是否需要令牌 |
|---|---|
| `POST /api/v1/pairing/request` | 否（匿名） |
| `POST /api/v1/pairing/verify` | 否（匿名） |
| 其余全部 `/api/v1` 端点 | 是 |

会话令牌由 `POST /api/v1/pairing/verify` 签发：43 字符 base64url（32 字节熵），服务端只存其 SHA-256 哈希。令牌失效（过期 / 不存在 / 所属设备已撤销）统一返回 `401 unauthorized`，并带响应头：

```
WWW-Authenticate: Bearer realm="archivesync", error="invalid_token"
```

**不区分失效原因**是刻意的：告诉客户端「你的令牌过期了」还是「你的设备被撤销了」，等于给攻击者一个探测设备是否存在的信息通道。三种情况客户端处置相同——重新配对。

对应：`internal/api/auth.go` 的 `requireAuth`、`LookupSessionToken`。

**配对端点限流**：`POST /api/v1/pairing/request` 与 `POST /api/v1/pairing/verify` 是仅有的两个匿名端点，也是拿到令牌之前唯一能暴力尝试的入口。两者按来源 IP 做滑动窗口限流（窗口 60 秒）：`verify` 每 IP 每 60 秒 10 次、`request` 每 IP 每 60 秒 5 次，超限返回 `429 too_many_requests` 并带 `Retry-After` 头，客户端按它等待重试即可。正常配对一次只花 1 次 request + 1 次 verify，远低于阈值，不会被误伤。计数只看连接来源（`RemoteAddr`），**不读 `X-Forwarded-For`**——该头可由请求方任意伪造，读了等于给绕过留门；代价是经 Caddy 反代部署后所有客户端共享同一个来源 IP 的配额，这是已知取舍。限流在 HTTP 方法检查之后执行（方法不对先 `405`），配对码本身的一次性与 10 分钟有效期语义不受限流影响。

对应：`internal/api/ratelimit.go` 的 `rateLimiter` / `limitedByRate`、`internal/api/server.go` 的 `WithPairingRateLimit`（仅测试注入用，`<= 0` 关闭；生产默认构造必须开启，没有「空配置绕过」的后门）。

**令牌有效期可配置**：会话令牌默认有效期 30 天（`auth.DefaultTokenTTL`），可用三种方式覆盖，优先级从高到低：命令行 `-token-ttl` > 环境变量 `ARCHIVESYNC_TOKEN_TTL` > 配置文件字段 `"token_ttl"` > 默认值。三种来源共用同一套解析规则（`cmd/archivesync/ttl.go` 的 `parseDurationSetting`）：带单位写法（如 `720h`）走 `time.ParseDuration`；纯数字按**秒**解释（如 `2592000` 即 30 天）。取值必须大于 0 且不超过 100 年，非法或越界一律拒绝启动并说明原因，不会带着危险配置跑起来。有效期在**签发时算定**（`internal/auth/auth.go` 的 `ExpiresAt: now.Add(tokenTTL)`），因此改配置只影响之后新签发的令牌，已在库里的令牌不会被延长或缩短。

对应：`cmd/archivesync/ttl.go`、`cmd/archivesync/main.go` 的 `loadConfig`、`internal/auth/auth.go` 的 `Options.TokenTTL`。

---

## 1. 错误响应格式

所有错误响应都是 JSON，固定两个字段：

```json
{ "error": "offset_gap", "message": "请求的 offset 超过了服务端已接收的字节数，请按响应里的 byte_offset 续传" }
```

- `error` — 机器可读的错误码，客户端按它分支。
- `message` — 中文人话，可直接展示给用户。

服务端**绝不**把内部错误原文、SQL 片段、磁盘路径、约束名放进响应。默认分支统一 `500 internal_error` + 「服务端内部错误」。这一点在 `writeUploadError`、`writeMetadataError`、`writeDownloadError` 的注释里都写明，并由测试反向断言（`internal/api/metadata_test.go:432`、`internal/api/download_test.go:310`）。

---

## 2. 上传

一次上传分三步：开会话 → 传分块 → 提交。三步全部受认证保护。

冻结参数（设计文档第 14 节第 7 条）：

| 参数 | 值 | 说明 |
|---|---|---|
| `chunk_size` | `8388608`（8 MiB） | 单个分块上限，开会话时由服务端返回 |
| 单文件上限 | `4294967296`（4 GiB） | 超过直接拒绝，不开始接收 |

### 2.1 开会话 `POST /api/v1/uploads`

请求体（八个字段，未知字段会被拒绝）：

```json
{
  "object_id": "",
  "folder_id": "fld_docs",
  "logical_path": "/Documents/report.bin",
  "name": "report.bin",
  "size": 300000,
  "content_hash": "b2aa5e3af4c585ab3845f438c284ba8b277ca8c13130a06435e7deaa3c5680d4",
  "idempotency_key": "e2e7-001",
  "base_version_id": "ver_7c1f0a4e9d2b6f8a3c5e1d0b9a8f7c6d",
  "checkpoint_kind": "session_end"
}
```

| 字段 | 必填 | 说明 |
|---|---|---|
| `object_id` | 否 | 给已有对象追加新版本时填它；留空表示创建新对象，服务端会生成一个并在响应里返回。填了但对象不存在（或属于别人）→ `404 not_found` |
| `folder_id` | 是 | 目标文件夹。不存在（或属于别人）→ `404 not_found` |
| `logical_path` | 是 | 逻辑路径，全局唯一 |
| `name` | 是 | 用户可见文件名（只进数据库，**不参与磁盘路径**） |
| `size` | 是 | 总字节数；`> 4 GiB` 直接 `413 object_too_large` |
| `content_hash` | 是 | 整份内容的 SHA-256，64 位十六进制（可带 `sha256:` 前缀，大小写不敏感） |
| `idempotency_key` | 是 | 幂等键。命中已有会话且参数一致 → 复用；参数不同 → `409 idempotency_conflict` |
| `base_version_id` | 否 | **基线版本**（里程碑 5 冲突检测）。填客户端改动时所依据的那个版本 ID；留空表示「没有基线」，提交时不比对，完全保持旧客户端行为。指向不存在的版本或属于别的对象 → `400 invalid_base_version`；提交那一刻它已经不是当前版本 → `409 base_version_conflict`（见 2.3） |
| `checkpoint_kind` | 否 | **版本检查点标记**（P2-A5）。仅接受空或 `session_end`（游戏退出后补传轮次的会话末档标记）；其余值 → `400 invalid_request`（白名单不静默回落）。空 = 既有行为，版本按 `recent` 落库。`session_end` 版本随版本行落库，iOS 时间线按「会话结束」类型渲染 |

响应 `200`：

```json
{
  "upload_id": "upl_7b52bb744f46a89dc5de4616",
  "object_id": "obj_b1e8e2c28718b1171e7cfe51",
  "chunk_size": 8388608,
  "byte_offset": 0,
  "total_size": 300000,
  "status": "open",
  "expires_at": "2026-11-19T06:18:58Z",
  "created": true
}
```

- `created: false` 表示幂等键命中了已有会话，返回的是那个会话的当前状态（`byte_offset` 可能是中间值，客户端应从它续传）。
- `expires_at` 是会话有效期（默认 24 小时），超期后所有操作返回 `410 upload_expired`。

**为什么先判 `size` 再收字节**：超限在写第一个字节之前就拒绝，客户端不会白传 4 GiB 才发现失败。

**为什么连 `folder_id` / `object_id` 也在开会话时就查库**：早先的实现只把这两个 ID 存进会话行，等到 `complete` 建对象时才由外键撞出来。结果是客户端拿到 `200` 和一个 `upload_id`，把内容全传完，最后只收到一个 `500 internal_error`（外键约束的原文不能回给客户端）——白费带宽，而且看不出「文件夹不存在」这个可以自己动手解决的原因。现在开会话时先查一次库，非法目标立刻 `404 not_found`，一个字节都不会收。

代价是开会话多一次索引查询（`folders.id` / `objects.id` 都是主键），相对随后的分块传输可以忽略。

**为什么 `logical_path` / `name` 也在开会话时就校验**：同理。早先的实现在 `complete` 时才发现这两列缺失，客户端已经把内容传完。现在开会话时先做非空检查（纯空白按缺失处理），缺列立刻 `400 invalid_request`，一个字节都不会收，也不会留下会话行。

本端点的错误：

| 情况 | 状态码 | `error` |
|---|---|---|
| 请求体不是合法 JSON、字段缺失或未知字段 | `400` | `invalid_request` |
| `logical_path` / `name` 缺失或纯空白（开会话时就拒绝，不等 `complete`） | `400` | `invalid_request` |
| `size` 超过 4 GiB | `413` | `object_too_large` |
| `content_hash` 不是合法 SHA-256 | `400` | `content_hash_mismatch` |
| `idempotency_key` 已用于参数不同的会话 | `409` | `idempotency_conflict` |
| `folder_id` 或 `object_id` 不存在 / 属于别人 | `404` | `not_found` |
| 逻辑路径已被占用 | `409` | `conflict` |
| `base_version_id` 指向的版本不存在或属于别的对象 | `400` | `invalid_base_version` |
| 未带令牌或令牌失效 | `401` | `unauthorized` |

对应：`internal/api/uploads.go` 的 `handleCreateUpload`、`uploadService.Create`；`internal/metadata/upload_store.go` 的 `CreateUploadSession`。

**基线在开会话时只做形状检查，真正的比对在提交那一刻**：开会话时服务端把 `base_version_id` 原样记进会话行（`upload_sessions.base_version_id`），不立刻比对——从此刻到提交之间，其它设备完全可能已经提交了新版本，那时再比才是准的。开会话时就查一次「这个版本存在吗、是不是这个对象的」只是为了早点发现客户端把 ID 传错了（`400 invalid_base_version`），真正的「还是不是当前版本」到 2.3 才判。

### 2.2 传分块 `PUT /api/v1/uploads/{id}?offset=<n>`

**请求体是原始字节，不是 JSON。** 分块最大 8 MiB，包一层 base64 要多传 33% 还要多一次编解码，没有必要。

```
PUT /api/v1/uploads/upl_7b52bb744f46a89dc5de4616?offset=0
Content-Type: application/octet-stream
Content-Length: 262144

<262144 个原始字节>
```

- `offset` 查询参数**必填**，缺省返回 `400 invalid_request`（服务端不会替你猜位置——猜错就是覆盖已有内容）。
- 请求体超过 `chunk_size` 返回 `413 chunk_too_large`。

响应 `200`：

```json
{
  "upload_id": "upl_7b52bb744f46a89dc5de4616",
  "byte_offset": 262144,
  "total_size": 300000,
  "chunk_size": 8388608
}
```

#### byte_offset 回退语义（冻结，不得改写）

设服务端对本次会话**已接收的字节数**为 `received`（即上一响应里的 `byte_offset`），本次请求的 `offset` 为 `n`：

| 情况 | 服务端行为 | 响应 |
|---|---|---|
| `n == received` | 正常追加 | `200`，返回新的 `byte_offset = received + len(本次分块)` |
| `n < received` | **先把临时文件截断到 `n`，再从 `n` 写入本次分块** | `200`，返回新的 `byte_offset = n + len(本次分块)` |
| `n > received` | 拒绝，中间有缺口 | `409 offset_gap`，响应里不带字节数，客户端应回到上一次成功的 `byte_offset` |

**为什么 `n < received` 是「截断重写」而不是报错**：这是「同一偏移重传幂等」的直接推论，也是断点续传的必要前提。网络中断后客户端只想重传出错的那一块，不必从头再传一遍整个文件。若改成「必须严格等于 `received`」，一次失败就要多两次往返（先问、再传）。

**客户端必须遵守的两条（协议要求，不是建议）**：

1. **以响应里的 `byte_offset` 为准**，不要自己累加本地变量。服务端可能因为截断重写而返回比请求时更小的值。
2. **严禁乱序并发发送分块**。同一会话的并发追加在服务端会被串行化（按会话加锁），但两个请求各自的 `offset` 都基于旧的 `received`，后到的那个会走「截断重写」把先到的字节抹掉。**同一会话同时只能有一个分块在传。**

对应：`internal/storage/upload.go` 的 `AppendChunk`（偏移三分支）、`internal/api/uploads.go` 的 `handleAppendUpload`。

### 2.3 提交 `POST /api/v1/uploads/{id}/complete`

无请求体（或空 JSON）。服务端做四件事：

1. 比对**已接收字节数**与开会话声明的 `size`，不符 → `400 incomplete_upload`。
2. 对已接收的完整字节流计算 SHA-256，与声明的 `content_hash` 比对，不符 → `400 content_hash_mismatch`。
3. 若会话带 `base_version_id`：先做一次**提交前预检**，基线已不是对象的当前版本 → `409 base_version_conflict`；基线指向的版本不存在或不属于该对象 → `400 invalid_base_version`。
4. 以上都通过，才把临时文件原子落位到正式存储键，并写 `objects` 当前版本 + `object_versions` 新增一行 + `changelog` 一条。

响应 `200`：

```json
{
  "object": { "id": "obj_...", "logical_path": "/Documents/report.bin", "size": 300000, "content_hash": "b2aa...", "tombstoned": false, ... },
  "version": { "id": "ver_...", "object_id": "obj_...", "storage_key": "objects/obj_.../ver_...", "content_hash": "b2aa...", "size": 300000, "created_at": "..." },
  "created": true,
  "retention_capped": false
}
```

- **`retention_capped`（P0-2.2）**：本次提交后的按目录策略裁剪中，保留集合总字节触达单对象上限（默认 2 GiB）时为 `true`。此时服务端已按「日检查点 → 小时检查点 → 10 分钟检查点 → recent」从最旧开始裁、`pin` 与当前版本不裁；客户端收到 `true` 时**不重试、不报错**，可提示「历史已到上限，已固定的版本仍保留」。旧客户端忽略该字段不受影响。

- **哈希不符时既不落库也不落盘**：正式 `objects/` 区不会出现这个文件，`objects` / `object_versions` / `changelog` 三张表也不会多一行。临时 `.part` 文件**保留**，客户端修正后重传出错的分块再 complete 即可。
- **重复 complete 是幂等的**：第二次调用返回 `created: false` 与第一次相同的版本 ID，不会追加第二个版本行。这是网络重试的必需行为。
- 已提交完成的会话再传分块 → `409 upload_closed`。

#### 冲突检测（基线比对，里程碑 5）

客户端改动一个文件时，把它所依据的那个版本 ID（基线）作为 `base_version_id` 传上来。服务端在**提交这一刻**与 `objects.current_version_id` 比：

| 情况 | 服务端行为 | 状态码与 `error` |
|---|---|---|
| 没带 `base_version_id`（空串） | **完全不比对**，行为与旧客户端一模一样 | 正常提交 `200` |
| 基线 == 当前版本 | 正常提交，追加一个新版本 | `200` |
| 基线 != 当前版本（别的设备先提交了） | **不写 `objects` / `object_versions` / `changelog` 三张表，不在正式 `objects/` 区留下内容文件** | `409` `base_version_conflict` |
| 基线指向的版本不存在，或属于别的对象 | 同上，什么都不写 | `400` `invalid_base_version` |

**冲突时不落库、不落盘**：服务端只回答「你改的那一版已经不是当前版本了」。两份内容都保留——服务端保留已提交的那一份，客户端那份由客户端生成**冲突副本**后另传（副本命名规则见设计文档第 14 节第 5 条：`原名（冲突-<设备>-<时间>）<扩展名>`）。

**为什么基线要在提交那一刻比，而不是开会话时比**：从客户端读到文件、生成改动、传完所有分块，中间可能过去很久；这段时间里别的设备完全可能提交了新版本。开会话时比的是「那一刻还没冲突」，提交时比才是「真正提交前还没冲突」——后者才能保证「先提交的赢，后提交的拿到冲突而不是把别人的改动顶掉」。

**为什么冲突时提交不落盘**：提交接口会先把临时文件挪到正式存储键再写数据库。若先把文件挪过去、然后才在事务里判出冲突，就会留下一个「磁盘上有文件、数据库里没有版本行」的孤儿文件——服务端没有版本行指向它，它会一直占着空间直到被回收。实现的做法是：提交前先在事务外预检一次基线（拦住绝大多数冲突，不动磁盘），事务内再判一次（挡住预检之后、提交之前新冒出来的并发提交）；两处都不通过时临时文件仍留在 `tmp/`，客户端可以带着正确基线重传。

**并发提交的结果是确定的**：两个设备同时基于同一基线提交，一个成功、另一个拿到 `409 base_version_conflict`——不是 `500`。`500` 是服务端内部错误（多半是数据库锁冲突），对客户端毫无意义。服务端为此把写事务改成「一开事务就取写锁」（`BEGIN IMMEDIATE`），避免两个事务都先读后写导致升级锁失败。

本端点的错误：

| 情况 | 状态码 | `error` |
|---|---|---|
| 会话不存在（含属于别人） | `404` | `not_found` |
| 已接收字节数与声明的 `size` 不符 | `400` | `incomplete_upload` |
| 已接收内容的 SHA-256 与声明不符 | `400` | `content_hash_mismatch` |
| 基线版本已被其它设备的新版本覆盖 | `409` | `base_version_conflict` |
| `base_version_id` 指向的版本不存在或不属于该对象 | `400` | `invalid_base_version` |
| 会话已提交完成（对此端点不算错误，但传分块会撞） | `409` | `upload_closed` |
| 会话超过有效期 | `410` | `upload_expired` |
| 会话已作废 | `410` | `upload_aborted` |
| 目标逻辑路径已被别的对象占用（开会话时还没有对象行，此约束到这一步才触发） | `409` | `conflict` |
| 未带令牌或令牌失效 | `401` | `unauthorized` |

**`folder_id` 不存在不会在这里失败**——开会话时已经挡掉了（见 2.1）。同理 `object_id` 不存在也在开会话时挡掉。这样本端点只剩「内容对不对」这一类失败，错误处置更简单。

对应：`internal/api/uploads.go` 的 `uploadService.Complete`、`internal/metadata/upload_store.go` 的 `CompleteUploadSession`（基线比对在 `checkBaseVersionTx` / `compareCurrentVersion`）、`internal/metadata/upload_store.go` 的 `CheckBaseVersion`（提交前预检）。

---

## 3. 下载

### 3.1 取内容 `GET /api/v1/objects/{id}/content`

支持 `GET` 与 `HEAD`（`HEAD` 只回头不返体，用于客户端先拿大小与哈希）。

成功响应 `200`，头如下，体是**流式返回的原始字节**（服务端 32 KB 缓冲循环读，4 GiB 文件也只占 32 KB 内存，不整份进内存）：

| 响应头 | 值 | 说明 |
|---|---|---|
| `Content-Type` | `application/octet-stream` | 一律按二进制流给，不猜 MIME |
| `Content-Length` | 磁盘文件的真实字节数 | 取磁盘 `Stat()`，**不是**元数据里的 `size`。两者不一致时以磁盘为准——客户端按这个头分配缓冲，给错会截断或挂死 |
| `X-Content-SHA256` | 上传时算出的 SHA-256 | **不是下载时现算的**，见下 |
| `Content-Disposition` | `attachment; filename*=UTF-8''<RFC 5987 编码>` | 中文与空格文件名不会被截断 |
| `Cache-Control` | `no-store` | 内容可能被新版本替换，不该被中间层缓存 |

**`X-Content-SHA256` 为什么用上传时的哈希而不是现算**：现算需要把流读两遍（一遍算哈希、一遍发字节）或整份缓存进内存，两者都和「流式不占内存」直接冲突。用上传时存下的值有一个额外好处：**若服务端磁盘文件在事后被篡改，客户端拿这个头一校验就会发现**——这正是想要的防篡改信号。

#### 边界四态（冻结）

| 情况 | 状态码 | 响应体 `error` |
|---|---|---|
| 对象存在、内容完好 | `200` | —（正常返回字节流） |
| 对象不存在（从没有过，或属于别的用户） | `404` | `not_found` |
| 对象已移入回收站（墓碑） | `410` | `object_tombstoned` |
| 数据库有记录但磁盘文件缺失 | `500` | `content_missing` |

**为什么墓碑用 `410 Gone` 而不是 `404`**：墓碑对象在数据库里查得到，只是内容不可下载。客户端据此能给出正确提示——「这个文件被移到回收站了，30 天内可以恢复」，而不是「文件不存在」让人以为被永久删除。`410` 的语义正是「曾经存在、现在不可用」。

**为什么越权返回 `404` 而不是 `403`**：`403` 等于告诉对方「这个对象 ID 是有效的，只是不归你」，可以被用来枚举他人对象。越权与不存在返回完全相同，不给探测通道。

**`500 content_missing` 不泄漏磁盘路径**：响应体是固定文案「该对象的内容文件在服务端缺失，请联系服务端维护者检查数据目录」，不含任何路径、`storage_key`、对象 ID 片段，长度也在 512 字节以内（测试有反向断言）。

对应：`internal/api/download.go` 的 `handleDownloadContent`、`downloadService.Open`、`writeDownloadError`。

---

## 4. 元数据与生命周期端点

### 4.1 文件夹与对象元数据（里程碑 4 已冻结）

| 方法与路径 | 用途 |
|---|---|
| `GET /api/v1/folders` | 列出文件夹 |
| `PUT /api/v1/folders/{id}` | 创建/更新文件夹；`sync_mode` 三态 `inherit` / `sync` / `localOnly`，非法值 `400 invalid_sync_mode`；`version_retention` 二态 `count` / `tiered`，非法值 `400 invalid_version_retention`；`conflict_policy` 三态 `keep_both` / `lww` / `handoff`，非法值 `400 invalid_conflict_policy`；对已软删的目录 PUT 会**复活**它（见 4.1.1） |
| `DELETE /api/v1/folders/{id}` | 软删文件夹（只写 `deleted_at`，不删行、不级联）；目录下还有未删文件或子目录时 `409 folder_not_empty`；幂等，重复删返回 `already_deleted`（见 4.1.1） |
| `GET /api/v1/objects?folder=<id>` | 列出对象；默认排除墓碑，`?include_tombstoned=true` 包含 |
| `GET /api/v1/objects/{id}` | 查单个对象的元数据；响应含 `current_version_id`（客户端下一次上传要带的基线版本就是它）与 `current_version_device_id`（当前版本的上传设备，P0-4.1 接力分级判定用） |
| `PUT /api/v1/objects/{id}` | 创建/更新对象（直接写元数据，不走分块上传时用） |
| `DELETE /api/v1/objects/{id}` | 置墓碑（不物理删除）；幂等，重复删返回 `already_tombstoned` |
| `GET /api/v1/changelog?since=<seq>` | 增量拉取变更，`seq > since` 升序，响应含 `latest_seq` |
| `GET /api/v1/devices` | 列出本账号设备 |
| `DELETE /api/v1/devices/{id}` | 撤销设备；该设备已签发的令牌立即失效 |

`GET /api/v1/objects/{id}` 响应 `200`：

```json
{
  "object": {
    "id": "obj_b1e8e2c28718b1171e7cfe51",
    "logical_path": "/Documents/report.bin",
    "name": "report.bin",
    "current_version_id": "ver_7c1f0a4e9d2b6f8a3c5e1d0b9a8f7c6d",
    "current_version_device_id": "dev_1a2b3c4d",
    "size": 300000,
    "content_hash": "b2aa...",
    "tombstoned": false,
    "created_at": "...",
    "updated_at": "..."
  }
}
```

**`current_version_device_id`（P0-4.1）**：当前版本的上传设备 ID（`object_versions.device_id`，
服务端在接收该版本时从令牌取得并落库，客户端无法伪造）。Agent 在上传收到
`409 base_version_conflict` 后读它做**接力分级判定**（设计文档 v1.4 第 14 节第 5 条）：
等于本机设备（本机 device_id 同样由服务端在下发的版本行里给出，不靠显示名比对）→
按现有逻辑以最新版本为新基线重试一次；不等于本机 → **不重试、不上传**，等用户在
「用云端的 / 保留本机并覆盖云端 / 两份都留」之间选择。该字段出现在单对象 `GET`
与本对象 `PUT` 的响应里；`GET /api/v1/objects` 列表不带它（列表逐对象回查版本行
是 N+1 查询，且列表场景用不到）。当前版本不存在、或该版本的设备记录为空（旧数据）
时字段省略，客户端按「无法判定」回退到原有 `lww` 行为。

| 情况 | 状态码 | 响应体 `error` |
|---|---|---|
| 对象存在 | `200` | — |
| 对象不存在，或属于别的用户 | `404` | `not_found` |
| 未带令牌或令牌失效 | `401` | `unauthorized` |

**为什么越权返回 `404` 而不是 `403`**：与 3.1 同一理由——`403` 等于告诉对方「这个对象 ID 是有效的，只是不归你」，可以被用来枚举他人对象。

**为什么这个端点只补字段、不改既有语义**：它返回的对象字段与 `GET /api/v1/objects` 列表里的是同一套（`objectView`），`current_version_id` 本来就在列表里，只是单对象查询此前没有端点。加这个端点只是把同一份数据换个取法，不引入新的字段语义。

对应：`internal/api/metadata.go`、`internal/api/auth.go`（`current_version_device_id` 由 `handleGetObject` 经 `metadata.DB.GetVersion` 回查当前版本行取得）。

**保留策略与冲突策略字段（P0-2.2）**：`GET /api/v1/folders` 与 `PUT /api/v1/folders/{id}`
的文件夹表示新增两个字段（schema 见 `migrations/0006_version_retention.sql`）：

| 字段 | 取值 | 默认 | 语义 |
|---|---|---|---|
| `version_retention` | `count` / `tiered` | `count` | `count` 按个数保留（文档类，最近 5 版）；`tiered` 按分层保留（存档类，recent 环 + 10 分钟/小时/日检查点 + `pin`，单对象 2 GiB 上限，参数见设计文档第 14 节第 6 条） |
| `conflict_policy` | `keep_both` / `lww` / `handoff` | `keep_both` | 冲突处置策略：文档类默认两份都留；存档类同设备 `lww` 静默重试、跨设备 `handoff` 等用户选择 |

- 两个字段都**可省略**：请求体省略即保持原值，新建时省略取默认值——旧客户端（不带新字段）调用不报错，行为与此前一致。
- 枚举非法时返回 `400` 且**不落库**，与 `sync_mode` 非法的处理一致：静默回落会让用户以为自己设了分层保留，实际还在按 5 版裁剪。
- 分层保留的参数（recent=20、10 分钟桶=6、小时桶=24、日桶=30、单对象 2 GiB）是冻结默认值，目录行只存模式，不存参数；`GET /api/v1/objects/{id}/versions` 的 `retention` 概要按模式回显生效参数。

#### 4.1.1 文件夹软删 `DELETE /api/v1/folders/{id}`（P2-S1）

删除一个**空目录**（可以是本地目录在云端的映射）。这是「从本机移除文件夹」的云端侧配套：
本端不再同步该目录时调它，让其它端在 changelog 里也看到这条目录消失，避免下一次对账把
本地已删的目录重新建回来。

**只写 `folders.deleted_at`，不删行、不级联、不碰任何对象。** 这点很重要：

- 库里 `folders.parent_id` 是 `ON DELETE CASCADE`、`objects.folder_id` 是 `ON DELETE SET NULL`，
  硬删一行会静默 cascade 掉整棵子树或让对象失去归属。软删完全绕开这两个外键行为。
- 目录里已有的对象行（含墓碑）**保留**：回收站里的对象恢复时要靠 `logical_path` 找原位，
  目录行没了就无处可回。
- 已软删的目录仍在 `GET /api/v1/folders` 里返回，带 `deleted: true`；客户端据此区分
  「云端明确删了这个目录」与「本地没这个目录、对账时该不该新建」。

**前置条件**：目录下不能还有**未墓碑的对象**或**未删的子目录**。否则 `409` 且不落库
（不会留下半删状态）。先清文件、再清子目录、最后删父目录，这是唯一合法顺序。

| 情况 | 状态码 | 响应体 |
|---|---|---|
| 空目录删除成功 | `200` | `{"folder": <folderView, deleted:true>}` |
| 已软删，重复删除 | `200` | `{"folder": ..., "already_deleted": true}`；**不写第二条 changelog** |
| 目录下还有未删文件/子目录 | `409` | `{"error":"folder_not_empty","message":"文件夹里还有未删除的文件或子文件夹，请先处理它们","blocking":{"objects":N,"child_folders":M}}` |
| 目录不存在，或属于别的用户 | `404` | `not_found`（与对象同口径，避免枚举他人目录 ID） |
| 未带令牌或令牌失效 | `401` | `unauthorized` |

`blocking.objects` / `blocking.child_folders` 是**未墓碑对象数**与**未删子目录数**，客户端用它
填冻结文案「这个文件夹里还有 {N} 个文件、{M} 个子文件夹。请先删除或清空它们。」

**复活语义**：对已软删的目录再发 `PUT /api/v1/folders/{id}` 会清掉 `deleted_at`，并写一条
`entity_type=folder / operation=restore` 的 changelog（不是 `update`）。即使 PUT 的字段与软删前
完全相同也走复活——否则客户端拿到「删除成功」后立刻 PUT 同样的字段，会出现服务端说
`deleted:true` 而客户端以为已恢复的错位。

**changelog**：成功删除写恰好一条 `entity_type=folder / operation=delete`；重复删除不写；
复活写一条 `restore`。这是客户端区分本次删除与历史删除的依据。

对应：`internal/api/metadata.go` 的 `handleFolderByID` / `handleDeleteFolder`、`internal/metadata/content_store.go` 的 `DeleteFolder`。

### 4.2 回收站恢复 `POST /api/v1/objects/{id}/restore`（里程碑 5）

把墓碑对象从回收站恢复为可见。只清 `tombstoned_at`，**不改** `current_version_id` / `size` / `content_hash`——恢复的意思是「重新可见」，不是「回滚内容」。

| 情况 | 状态码 | 响应体 `error` |
|---|---|---|
| 恢复成功 | `200` | —（响应体是恢复后的对象，`tombstoned=false`） |
| 对象不存在，或属于别的用户 | `404` | `not_found` |
| 对象当前不在回收站 | `409` | `already_active` |

**为什么不在回收站时返回 `409` 而不是静默 `200`**：客户端收到 `200` 会以为这次调用真的改变了什么，之后按「刚恢复」的逻辑走；而对象本来就在，真实状态与它的判断不同步。`409` 让它知道手里的状态过期了，重新拉一次即可。恢复本身没有副作用，重复调用除了多一次查询外无害。

恢复成功后写一条 `changelog.operation = restore`。之后该对象可正常下载（走 3.1）。

对应：`internal/api/lifecycle_handlers.go` 的 `handleRestoreObject`、`internal/api/lifecycle.go` 的 `Lifecycle.Restore`、`internal/metadata/lifecycle.go` 的 `RestoreObject`。

### 4.3 服务端自动执行的两件清理（非端点，无 HTTP 接口）

这两件事**没有 API**，由服务端自己按规则执行；写在这里是因为它们会产生客户端可见的 `changelog` 记录，客户端必须认识这两个 `operation`。

| 动作 | 触发 | 行为 | changelog `operation` |
|---|---|---|---|
| 版本裁剪 | 每次提交新版本后 | 每个对象保留最近 **5** 个版本；`objects.current_version_id` 指向的版本**永不删除**（恢复旧版本时它可能排在窗口外） | 每条 `prune`，`version_id` 指向被裁掉的那个版本（裁掉 N 个就写 N 条） |
| 回收站清理 | 启动跑一次 + 每小时一次 | 墓碑超过 **30** 天（`tombstoned_at` 严格早于截止时刻；正好等于边界时刻的留库）的对象被物理删除：`objects` 行 + 全部 `object_versions` 行 + 全部磁盘内容文件 | 每个被清掉的对象一条 `purge` |
| 目录软删行清理（P2-S1） | 同上，紧跟在回收站清理之后 | 已软删超过 **30** 天（`deleted_at` 严格早于截止时刻）、且**目录下没有任何对象行（含墓碑）**的目录被物理删行 | 每个被清掉的目录一条 `purge`（`entity_type=folder`） |

**目录清理为什么要求「连墓碑对象行也不能有」**：回收站对象恢复靠 `logical_path` 定位原位，
目录行没了就回不去。所以对象墓碑超期被物理清掉之后，下一轮清理才会把空掉的目录行删掉——
这是把目录清理排在对象清理之后的原因，客户端看到目录 `purge` 时该目录一定已经没有任何对象了。
子目录各自独立判定（软删超期且无对象行），天然满足「子先于父」的删除顺序。

**为什么 `prune` / `purge` 不复用 `delete`**：`delete` 表示「刚进回收站、还能恢复」，`prune` 是「旧版本被丢弃（对象还在）」，`purge` 是「物理删除、不可恢复」。三者客户端处置完全不同：看到 `delete` 去回收站找，看到 `prune` 只把那个版本从本地版本列表移除，看到 `purge` 要彻底从本地删掉。

`changelog.operation` 的取值全集是 6 个：`create` / `update` / `delete` / `restore` / `prune` / `purge`。数据库层由 `migrations/0003_changelog_prune_purge.sql` 的 CHECK 约束限定。

保留天数与版本数都可配置（`-retention-days` / `ARCHIVESYNC_RETENTION_DAYS`，默认 30；版本数固定 5，改它等于改产品规则）。配置为 `<= 0` 时服务启动直接失败，不会带着危险配置跑起来。

对应：`internal/versioning/versioning.go` 的 `Plan`、`internal/metadata/lifecycle.go` 的 `PruneVersions` / `PurgeExpiredTombstones` / `PurgeExpiredFolders`、`internal/api/lifecycle.go` 的 `Prune` / `PurgeExpired`。

### 4.4 历史版本与回滚（游戏存档同步 P0）

存档同步需要「能看见历史、能指回历史」两件事，所以补两个端点。**不改任何既有语义**：
版本行本来就只增不改（3.1 / 2.3 的版本模型不变），这里只是把已有的历史读出来、把
`objects.current_version_id` 指回去。

#### 4.4.1 列出历史版本 `GET /api/v1/objects/{id}/versions`

查询参数：`limit` 可选，默认 20，上限 200；非正整数返回 `400 invalid_request`。
按 `created_at` 倒序（最新在前），同毫秒用版本 ID 兜底排序，保证顺序稳定。

```json
{
  "object_id": "obj_...",
  "current_version_id": "ver_...",
  "retained_limit": 5,
  "retention": {
    "mode": "tiered",
    "conflict_policy": "handoff",
    "recent": 20,
    "ten_minute": 6,
    "hourly": 24,
    "daily": 30,
    "max_bytes": 2147483648
  },
  "versions": [
    { "id": "ver_...", "size": 30319, "content_hash": "sha256:...",
      "device_id": "dev_...", "created_at": "2026-11-24T07:00:00Z", "is_current": true,
      "pinned": false, "checkpoint_kind": "recent" }
  ]
}
```

- `retained_limit` 告诉客户端「比这更早的版本已经取不回来」，避免用户点了回滚才拿到 `404`。
  `count` 模式下是 5（4.3 节的裁剪规则）；`tiered` 模式下同样是 5，但仅作下界提示——分层保留的实际可恢复窗口由 `retention` 概要描述。
- `retention` 是对象所属目录的保留策略概要（P0-2.2）：`mode` 为 `count` 时只回
  `max_versions`（5）与 `conflict_policy`；`tiered` 时回分层参数与单对象字节上限。
  对象不属于任何目录时按默认值 `count` / `keep_both` 回显。
- 每个版本新增 `pinned`（是否被固定，固定版本不参与分层裁剪）与
  `checkpoint_kind`（`recent` / `ten_minute` / `hourly` / `daily` / `manual` / `pre_restore` / `session_end`；
  写入时默认 `recent`，裁剪计划回填它被哪条规则选中，手动 pin 为 `manual`，恢复前快照为 `pre_restore`）。
  客户端不应把枚举字面量直接展示给用户，按术语表映射为「最近 / 检查点 / 已固定 / 恢复前」。
- 不返回 `storage_key`：磁盘布局是服务端内部实现，客户端不该依赖。
- 越权（对象属于别的用户）按 `404 not_found` 处理，理由同 4.1。

#### 4.4.2 回滚到历史版本 `POST /api/v1/objects/{id}/rollback`

请求体：

```json
{ "version_id": "ver_..." }
```

响应 `200`：

```json
{
  "object": { "id": "obj_...", "current_version_id": "ver_...", "size": 30319,
              "content_hash": "sha256:..." },
  "restored_from": "ver_...",
  "previous_version_id": "ver_prev"
}
```

语义与约束：

1. **只移动指针**：不新增 `object_versions` 行、不动磁盘内容文件，`objects` 的
   `current_version_id` / `size` / `content_hash` 改成目标版本的值。因此回滚零传输。
2. **写一条 changelog** `operation=restore`、`entity_type=object`、`version_id` 指向目标版本，
   客户端靠增量拉取感知「某对象被回滚了」。
3. **幂等**：目标版本已经是当前版本时直接返回成功，不写第二条 changelog。
4. **恢复前自动固定（P0-3.1）**：移动 `current_version_id` 前，恢复前的当前版本（即
   `previous_version_id` 指向的版本）在同一事务内被标记为恢复前检查点——`pinned=1`、
   `pin_expires_at=now+7天`、`checkpoint_kind=pre_restore`。它因此不参与裁剪，
   「撤销」在 7 天内总是可用（见第 7 条）。
5. **`previous_version_id`** 是恢复前的 `current_version_id`：客户端拿它做「撤销」——
   再调一次本端点、`version_id` 传 `previous_version_id` 即可，无需新端点。恢复前的
   检查点 7 天内不会被裁剪；超过 7 天后它失去 `pre_restore` 身份，按分层策略
   （或 `count` 的保留个数）决定去留，不立即删除。目标版本已是当前版本（幂等命中）时，
   `previous_version_id` 与 `restored_from` 相同。
6. **重复恢复不重复固定**：恢复前检查点已存在且未到期时，再次恢复不刷新它的到期时间、
   不改写它的身份；已被用户手动固定（`manual`）的版本被移出当前位时，保留其手动固定
   身份与到期时间，不降级成 7 天。
7. **撤销 = 再回滚到 `previous_version_id`**：服务端保证该版本在 pin 有效期内未被裁剪；
   pin 过期后撤销可能返回 `404 version_pruned`，客户端按「已超出保护窗口」处理。
8. **失败无副作用**：版本不存在、对象在回收站等失败路径下，恢复前固定同样不入库
   （整个操作在一个事务里，失败即回滚）。
9. **版本必须属于该对象**：跨对象借用版本 ID 按「版本不存在」处理，防止把 A 的内容指成 B 的。
10. **墓碑对象拒绝回滚**：回滚内容不承担「顺便复活对象」的职责，那是 4.2 的事。
11. **旧客户端兼容**：`previous_version_id` 是新增字段；`restored_from` 语义不变（回显
    实际生效的版本 ID），忽略新字段的旧客户端照常工作。

| 情况 | 状态码 | 响应体 `error` |
|---|---|---|
| 回滚成功（含幂等命中） | `200` | —（响应体见上） |
| `version_id` 为空或全空白 | `400` | `invalid_version_id` |
| 版本不存在、属于别的对象、或已被裁剪 | `404` | `version_pruned` |
| 对象在回收站里 | `409` | `object_in_recycle_bin` |
| 对象不存在或属于别的用户 | `404` | `not_found` |

**为什么「已裁剪」和「从未存在」用同一个码**：对客户端是同一个结论——这个版本已经取不回来，
两种成因没有必要暴露（也避免据此推断别人的版本 ID 是否存在）。

**为什么回滚是 `409 object_in_recycle_bin` 而不是复用下载的 `410 object_tombstoned`**：
本仓库的口径是「一个错误码只对应一个状态码」。`object_tombstoned` 已被下载端点占用（`410`），
回滚是「状态冲突、可解决」，所以用独立码 + `409`，客户端先调 4.2 恢复对象再回滚即可。

回滚后内容可直接按 3.1 下载，`content_hash` 与 `size` 与目标版本一致；
`GET /versions` 的 `is_current` 会跟着指到被回滚的版本。

对应：`internal/api/versions.go` 的 `handleListObjectVersions` / `handleRollbackObject`、
`internal/metadata/versions.go` 的 `RestoreVersion`、`internal/metadata/lifecycle.go` 的 `ListVersions`。

#### 4.4.3 固定 / 取消固定版本 `POST /api/v1/versions/{version_id}/pin`（P0-2.2）

手动把某个版本固定（不参与分层裁剪），或取消固定。请求体：

```json
{ "pinned": true, "expires_at": "2026-12-27T00:00:00Z" }
```

- `pinned` 必填布尔：`true` 固定，`false` 取消固定。
- `expires_at` 可选，RFC 3339：到期后 pin 自动失去保护、退回普通检查点参与分层判定；
  省略表示永久固定。传非 RFC 3339 字符串 → `400 invalid_pin_request`。
- 固定时版本的 `checkpoint_kind` 置为 `manual`（`pre_restore` 版本除外，保留其恢复前身份）；
  取消固定时若是 `manual` 则回退为 `recent`，其余 kind 不动。
- **记录设备与时间**：pin / 取消 pin 各写一条 `changelog`（`entity_type=version`、
  `operation=update`），`device_id` 取自令牌、时间为服务端当前时刻。

响应 `200`：

```json
{
  "version": { "id": "ver_...", "object_id": "obj_...", "size": 30319,
               "pinned": true, "pin_expires_at": "2026-12-27T00:00:00Z",
               "checkpoint_kind": "manual", "created_at": "..." }
}
```

- `pin_expires_at` 永久固定时省略。
- 固定版本的保护在 `tiered` 目录由分层裁剪保证（永不裁 pin）；P0-3.1 起，`count` 目录的
  裁剪同样不裁**未过期**的固定版本（含恢复前检查点），到期后按普通旧版本参与裁剪——
  对应路线图验收「『恢复前』版本 7 天内不可被裁剪（即使已超版本数）」。

| 情况 | 状态码 | 响应体 `error` |
|---|---|---|
| 固定 / 取消固定成功 | `200` | —（响应体见上） |
| 请求体缺 `pinned`、`expires_at` 非法、或请求体不是 JSON | `400` | `invalid_pin_request` |
| 版本不存在、属于别的用户、或已被裁剪 | `404` | `version_pruned` |
| 未带令牌或令牌失效 | `401` | `unauthorized` |
| 非 POST 方法 | `405` | `method_not_allowed` |

**为什么版本不存在和已被裁剪用同一个码**：与 4.4.2 回滚同一理由——对客户端是同一个结论「这个版本已经取不回来」，不暴露成因。

---

### 4.5 设备指令队列（P1-2.1）

手机端「保险箱遥控器」的服务端地基：手机（下称 **source**，发起方）对某台 PC（下称 **target**，执行方）
发起一条指令，目标 PC 拉取、执行并回执；**target 离线时指令排队，上线后执行**。v1 只有一种
指令类型 `restore_request`（远程恢复到历史版本），执行动作本身等价于 4.4.2 的回滚。

> **契约先行 → 已落地**：本节已随 P1-2.1 实现合入——迁移 `server/migrations/0007_device_commands.sql`、
> `internal/metadata` 指令 store、`internal/api/commands.go` handler + 路由、`internal/api/auth.go` 的撤销设备联动。
> 本节全部是**新增端点与新增表**，不改既有路由的任何语义，旧客户端无感知。
>
> **2026-11-28 契约评审修订 2 已对齐**（起草时标出的待拍板项按仓内既有口径收口）：墓碑对象统一
> `409 object_in_recycle_bin`（`410` 只属下载端点）；创建成功一律 `200`（仓内 POST 无 `201`）；请求体
> `target_device_id` / `type` / `payload` 用 `snake_case`；视图空值 `omitempty`；`latest_seq` 按角色过滤；
> 租约由服务端在 accept 时判定；`fail` 的 `error_code` 按五码 + `unknown` 做枚举校验；`role` / `since` /
> `limit` 非法 → `400 invalid_request`、指令 `id` 不存在 → `404 not_found`。

**不在本节**：Agent 如何执行指令并回执（P1-2.2）、iOS 发起界面（P1-2.3）、`restore_request`
之外的指令类型（`type` 的 CHECK 约束单值起步，后续类型随需求加）。

**前提：服务端不做推送。** 没有长连接、没有服务端通知，一切靠客户端轮询拉取——iOS 前台轮询、
agent 随 tick 拉取。客户端不应期待指令被「实时」送达。

#### 4.5.1 数据模型：表 `device_commands`

| 列 | 约束 | 语义 |
|---|---|---|
| `seq` | `INTEGER PRIMARY KEY AUTOINCREMENT` | 单调整数游标（changelog 同款）。`id` 是随机串、不可比较，**游标一律用 `seq`** |
| `id` | `TEXT NOT NULL UNIQUE` | 指令 ID：`cmd_` + 24 位十六进制（`newID` 风格） |
| `user_id` | — | 所属用户 |
| `source_device_id` | — | 发起设备（发起时取自令牌） |
| `target_device_id` | — | 执行设备 |
| `type` | CHECK，单值起步 | 指令类型，v1 仅 `restore_request` |
| `status` | CHECK | `queued` / `running` / `done` / `failed` / `canceled` / `expired` |
| `payload` | JSON | 指令参数，v1 为 `{object_id, version_id}` |
| `result` | JSON | 回执结果（`complete` 的 body 原样保存） |
| `error_code` | — | 失败原因（`fail` 的 body，或服务端联动取消时写入） |
| `created_at` | — | 发起时刻 |
| `accepted_at` | — | 最近一次 `accept` 的时刻，同时是 running 租约的起点 |
| `finished_at` | — | 结束时刻 |
| `expires_at` | — | `created_at + 24h`，只约束 `queued`（见 4.5.2） |

索引：`(target_device_id, status)`（执行方按状态拉取）、`(source_device_id, created_at)`（发起方按时间查看）。
契约只冻结列名与语义；各列的 SQL 类型、可空性与索引写法以迁移 `0007` 为准。

#### 4.5.2 状态与迁移

| 状态 | 含义 |
|---|---|
| `queued` | 已受理，等待 target 拉取 |
| `running` | target 已 `accept`，执行中（受 10 分钟租约约束） |
| `done` | 执行成功，`result` 可读 |
| `failed` | 执行失败，`error_code` 可读 |
| `canceled` | source 主动取消，或服务端因设备撤销联动取消 |
| `expired` | `queued` 超过 `expires_at` 被惰性置为过期 |

| 迁移 | 触发 | 触发方 |
|---|---|---|
| — → `queued` | `POST /commands` 校验全部通过 | source |
| `queued` → `running` | `accept` | target |
| `queued` → `canceled` | `cancel` | source |
| `queued` → `canceled` | 撤销设备联动（见下） | 服务端 |
| `queued` → `expired` | 读取 / 拉取时发现已过 `expires_at`（惰性，无后台任务） | 服务端 |
| `running` → `done` | `complete` | target |
| `running` → `failed` | `fail` | target |
| `running` → `running` | 租约超时后重新 `accept` | target |

上表之外的任何操作（对终态 `done` / `failed` / `canceled` / `expired` 的 accept / complete / fail / cancel，
对 `running` 的 cancel，对 `queued` 的 complete / fail）一律 `409 command_not_actionable`。

**running 租约（10 分钟）**：租约 = `accepted_at + 10 分钟`。超时视为 target 失联，允许 target 重新
`accept` 并**重新执行**——覆盖「agent 执行中崩溃、回执没发出」的情况。因此本章的执行语义是
**「至少一次」**：同一条指令可能被执行多于一次。重执行安全的前提是回滚本身幂等、且恢复前固定
不重复（4.4.2 第 3、6 条）。`running` 不受过期约束，只由租约管。

**过期（`expires_at = created_at + 24h`，只约束 `queued`）**：读取或拉取时，服务端把已过
`expires_at` 的 `queued` 指令惰性置为 `expired`；没有定时任务，也正因为如此一条过期指令可能直到
下次被读到才变成 `expired`。

**撤销设备联动**：`DELETE /api/v1/devices/{id}` 在同一事务里，把该设备**作为 target** 的 `queued`
指令置 `canceled`（`error_code=target_revoked`），把该设备**作为 source** 的 `queued` 指令置
`canceled`（`error_code=source_revoked`）。联动只动 `queued`。被撤销设备的令牌已失效（第 0 节），
所以取消结果由**对端**在轮询 / 读详情时看到。

#### 4.5.3 发起指令 `POST /api/v1/commands`

source 发起一条指令。source 就是令牌所属设备，不接受在请求里指定。请求体：

```json
{
  "target_device_id": "dev_...",
  "type": "restore_request",
  "payload": { "object_id": "obj_...", "version_id": "ver_..." }
}
```

响应 `200`，body 是这条指令的视图（字段见 4.5.4，`status` 为 `queued`）：

```json
{
  "seq": 42,
  "id": "cmd_0123456789abcdef01234567",
  "source_device_id": "dev_...",
  "target_device_id": "dev_...",
  "type": "restore_request",
  "status": "queued",
  "payload": { "object_id": "obj_...", "version_id": "ver_..." },
  "created_at": "2026-11-28T07:00:00Z",
  "expires_at": "2026-11-29T07:00:00Z"
}
```

校验**按下列顺序**执行：

1. target 属于同一用户且存在，否则 `404 not_found`。
2. target 未被撤销，否则 `400 target_device_revoked`。
3. target 不是 source 自己，否则 `400 invalid_payload`。
4. target 具备执行能力——v1 口径：`platform` 不是 iOS（iOS 是遥控器，不是执行者），否则
   `400 target_not_capable`。
5. payload 结构正确（`object_id` 与 `version_id` 齐全），否则 `400 invalid_payload`。
6. payload 指向的对象存在，否则 `404 not_found`。
7. 对象不在回收站。墓碑是同一状态（仓内只有 `metadata.ErrObjectTombstoned` 一个回收站状态），否则
   `409 object_in_recycle_bin`（与元数据端点一致）；`410 object_tombstoned` 只属于下载端点，指令不使用。
8. `version_id` 指向的版本存在且未被裁剪，否则 `404 version_pruned`（沿用既有状态码）。

全部通过后才写入 `queued` 行并分配 `seq`。

| 情况 | 状态码 | 响应体 `error` |
|---|---|---|
| 受理成功 | `200` | —（响应体见上） |
| target 不存在，或属于别的用户 | `404` | `not_found` |
| target 已被撤销 | `400` | `target_device_revoked` |
| target 就是 source 自己 | `400` | `invalid_payload` |
| target 不具备执行能力（`platform` 为 iOS） | `400` | `target_not_capable` |
| payload 结构错误 | `400` | `invalid_payload` |
| 对象不存在 | `404` | `not_found` |
| 对象在回收站（墓碑是同一状态） | `409` | `object_in_recycle_bin` |
| 版本不存在或已裁剪 | `404` | `version_pruned` |

**为什么 `version_pruned` 是 `404` 而不是 `409`**：沿用 `metadata.go` 既有语义（4.4.2 / 4.4.3 已是
`404`）；本章的 `409` 只留给 `command_not_actionable`，一个错误码只对应一个状态码。

**冻结边界**：校验顺序、每一步的错误码与状态码、`target ≠ source`、iOS 一律不可作为 target，
均不得在实现时调整。

#### 4.5.4 拉取指令 `GET /api/v1/commands?role=target|source&since=<seq>&limit=`

按角色游标拉取，与 `GET /api/v1/changelog` 同构：令牌设备作为发起方（source）的指令用
`role=source` 拉，作为执行方（target）的指令用 `role=target` 拉。

- `since`：非负整数 **seq**（不是指令 `id`），返回 `seq > since` 的指令，按 `seq` 升序。
- 返回该角色下**全部状态**的指令；执行方自己按 `status=queued` 过滤出待执行的。
- `limit`：默认 **100**，上限 **500**（`internal/metadata` 的 `DefaultChangeLimit` / `MaxChangeLimit`，
  与 `GET /changelog` 同一组常量）；超上限截到上限。

响应 `200`：

```json
{
  "since": 40,
  "latest_seq": 42,
  "limit": 100,
  "commands": [
    {
      "seq": 41,
      "id": "cmd_0123456789abcdef01234567",
      "source_device_id": "dev_...",
      "target_device_id": "dev_...",
      "type": "restore_request",
      "status": "done",
      "payload": { "object_id": "obj_...", "version_id": "ver_..." },
      "result": { "previous_version_id": "ver_prev" },
      "created_at": "2026-11-28T07:00:00Z",
      "accepted_at": "2026-11-28T07:00:20Z",
      "finished_at": "2026-11-28T07:00:21Z",
      "expires_at": "2026-11-29T07:00:00Z"
    }
  ]
}
```

1. 响应结构 `{since, latest_seq, limit, commands[]}` 与 changelog 的 `{since, latest_seq, limit, changes[]}`
   同构，`since` 回显请求值，`limit` 回显实际生效值。
2. `commands` 是指令视图数组，字段与 `device_commands` 的列一一对应（`user_id` 不回显，同用户）；
   视图同时是 4.5.3、4.5.5 及四个动作端点的响应体。
3. **空值一律 `omitempty`**：`result` / `error_code` / `accepted_at` / `finished_at` 为空时字段**不出现**，
   不输出显式 `null`；未发生的时刻（未 accept / 未结束）同样省略。
4. `latest_seq` 是**按角色过滤后**该角色当前最新的 `seq`（该角色的 `MAX(seq)`，该角色无指令时为 0），
   仅作参考，不参与翻页判定；翻页用**本批最后一条**的 `seq` 作下一次 `since`（与 changelog 同约定）。
5. 时间字段沿用 §4.4 版本视图口径：RFC 3339、UTC（如 `2026-11-28T07:00:00Z`）。
6. 拉取是 4.5.2 惰性过期的触发时机之一。
7. `since` / `limit` 不是合法的非负 / 正整数，或 `role` 不是 `target` / `source` → `400 invalid_request`
   （与 changelog 的参数校验一致）。

**冻结边界**：游标是 `seq` 而非 `id`；响应字段名；limit 的默认值与上限。

#### 4.5.5 指令详情 `GET /api/v1/commands/{id}`

读单条指令的视图（结构同 4.5.4 的数组元素）。**仅该指令的 source 与 target 可读**；
同用户的其他设备读 → `403 forbidden_device`。

| 情况 | 状态码 | 响应体 `error` |
|---|---|---|
| 调用方是该指令的 source 或 target | `200` | —（指令视图） |
| 同一用户的其他设备 | `403` | `forbidden_device` |

#### 4.5.6 接受指令 `POST /api/v1/commands/{id}/accept`

仅 target 可调；把 `queued` 置为 `running`，并记 `accepted_at`。响应 `200` + 指令视图。

1. **幂等**：对 `running` 重复 `accept` 同样回 `200` + 当前视图，不报错；租约内的重复 accept 不构成重新执行。
2. **租约由服务端判定**：accept 时若 `status=running` 且 `accepted_at + 10 分钟 < now`，视为 target
   失联后重新接手，允许重新 accept 并**刷新 `accepted_at`**，target 可重新执行（4.5.2 的「至少一次」）；
   未超时则幂等返回当前视图、不刷新。客户端不需要、也不应自行按 `accepted_at` 判断租约。
3. `queued` / `running` 之外的状态 → `409 command_not_actionable`。

#### 4.5.7 完成指令 `POST /api/v1/commands/{id}/complete`

仅 target 可调；`running → done`。请求体：

```json
{ "result": { "previous_version_id": "ver_prev" } }
```

响应 `200` + 指令视图（`status=done`、`result` 回显）。`result` 原样保存，source 通过拉取或
读详情即可读到 `previous_version_id`。非 `running` → `409 command_not_actionable`。

#### 4.5.8 失败指令 `POST /api/v1/commands/{id}/fail`

仅 target 可调；`running → failed`。请求体：

```json
{ "error_code": "file_locked" }
```

`error_code` 推荐集：`game_running` / `file_locked` / `disk_full` / `download_failed` /
`version_pruned`，另有 `unknown` 兜底。**服务端按这六个值做枚举校验**：其他值一律 `400 invalid_request`
（前向兼容新增码时先改本契约，客户端不必猜）。它是**指令的失败原因**（写入 `device_commands.error_code`），
不是 HTTP 错误码，不进第 5 节的表。响应 `200` + 指令视图（`status=failed`）。非 `running` → `409 command_not_actionable`。

#### 4.5.9 取消指令 `POST /api/v1/commands/{id}/cancel`

仅 source 可调；**只有 `queued` 可取消**，`queued → canceled`。响应 `200` + 指令视图。
其他状态（含 `running`）→ `409 command_not_actionable`。

#### 4.5.10 角色越权与错误码汇总

**角色越权**：非 target 调 accept / complete / fail、非 source 调 cancel → `403 forbidden_device`；
同用户其他设备读详情同码（4.5.5）。`409 command_not_actionable` 只覆盖「角色对、状态不对」的
非法迁移。

| 情况 | 状态码 | 响应体 `error` | 出现于 |
|---|---|---|---|
| 令牌缺失或失效 | `401` | `unauthorized` | 全部 7 个端点（均挂 `requireAuth`） |
| 方法不对 | `405` | `method_not_allowed` | 全部 7 个端点 |
| 请求体不是合法 JSON、含未知字段、超过 1 MiB | `400` | `invalid_request` | `POST /commands` 及四个动作端点 |
| `role` / `since` / `limit` 非法 | `400` | `invalid_request` | `GET /commands` |
| 指令 `id` 不存在（既有 `404` 口径） | `404` | `not_found` | 详情与四个动作端点 |
| 同一用户的其他设备调用 | `403` | `forbidden_device` | 详情与四个动作端点 |
| 状态不允许该动作 | `409` | `command_not_actionable` | accept / complete / fail / cancel |

4.5.3 的创建期错误（`target_device_revoked` / `target_not_capable` / `invalid_payload` /
`version_pruned` / `object_in_recycle_bin` / `object_tombstoned`）见该节表格；全部新码已登记进第 5 节。

**评审修订 2 已收口的实现细节**（原「需回到评审确认」清单，2026-11-28 定稿）：

- 视图空值用 `omitempty`：`result` / `error_code` / `accepted_at` / `finished_at` 为空时字段不出现，不输出 null。
- `finished_at` 在全部四种终态（`done` / `failed` / `canceled` / `expired`）都写入结束时刻；`accepted_at`
  只在首次 accept 之后出现。
- `latest_seq` 按角色过滤（见 4.5.4 第 4 条）。
- 不存在或跨用户的指令 `id`（读详情、调动作）按既有 `404 not_found` 口径；跨用户的对象 / target 沿用 `404`。
- 租约过期的判定方：服务端在 accept 时判定（见 4.5.6 第 2 条）。
- `fail` 的 `error_code` 由服务端做枚举校验：五码 + `unknown`，其他值 `400 invalid_request`。
- `POST /commands` 请求体字段 `target_device_id` / `type` / `payload` 按表列名 snake_case 映射；受理成功回 `200`。
- `GET /commands` 的 `role` 缺失或非 `target` / `source`、`since` / `limit` 非法 → `400 invalid_request`。

**已知取舍**：指令表 v1 不做清理任务；`done` / `failed` / `expired` 行保留 90 天后清理列入 P2 backlog，
在此之前客户端不应假设它们永远可查。

对应：已随 P1-2.1 实现合入（迁移 `server/migrations/0007_device_commands.sql`、`internal/metadata` 指令 store
（`command_store.go`）、`internal/api` 指令 handler（`commands.go`）+ `routes()`、`internal/api/auth.go` 的
`handleRevokeDevice` 同事务联动 `RevokeDeviceAndCancelCommands`）。

### 4.6 服务端余量与占用明细（P1-2.5）

手机位置页的 D1 私有云卡片要回答两个数：服务器上这份存档「已用多少」、服务器磁盘
「还剩多少」。本节补齐设计文档 §8 预留的端点：一个只读端点，返回纯数字汇总与按目录
的占用明细。**响应不含任何文件名与对象 ID**（隐私约定同路线图 §6：占用明细只到目录
粒度，明细里的 `logical_path` 是目录的逻辑路径，不是文件名）。

#### 4.6.1 `GET /api/v1/server/storage`

挂 `requireAuth`；只接受 GET，其他方法 `405 method_not_allowed`。无请求体、无查询参数。

响应 `200`：

```json
{
  "total_bytes": 9634112,
  "recycle_bytes": 3072,
  "recycle_objects": 1,
  "disk": { "total_bytes": 494384712704, "free_bytes": 123456789012 },
  "by_folder": [
    { "folder_id": "fld_saves", "logical_path": "/Saves", "objects": 2, "bytes": 9631040 }
  ]
}
```

字段口径（全部以本表为准）：

| 字段 | 口径 |
|---|---|
| `total_bytes` | 该用户**全部版本行**（活跃对象 + 回收站对象）的 `SUM(object_versions.size)`。选全部版本而不是当前版本，是因为磁盘上每个历史版本都是一个真实文件，这个口径才能与 `objects/` 区磁盘文件逐个求和对账（版本裁剪同时去掉版本行与文件，两侧同步变小，口径始终一致） |
| `recycle_bytes` | 其中回收站（墓碑）对象版本行的字节合计；是 `total_bytes` 的子集 |
| `recycle_objects` | 墓碑对象的个数（不是版本数） |
| `disk.total_bytes` / `disk.free_bytes` | 数据目录所在文件系统的总容量与剩余可用字节（unix `statfs` / Windows `GetDiskFreeSpaceEx`，`free_bytes` 取调用方可用量）。只读统计，服务端不据此做任何清理动作 |
| `by_folder[]` | 活跃（非墓碑）对象按目录分组的占用：`objects` 是该目录下活跃对象个数（去重），`bytes` 是这些对象的**全部版本**字节合计；按 `bytes` 降序、同字节按 `logical_path` 升序，顺序稳定 |

边界口径（有测试锁定）：

- 空库（没有任何对象）：`total_bytes` / `recycle_bytes` / `recycle_objects` 为 0，
  `by_folder` 是空数组 `[]`（不是 null），`disk` 照常返回。
- 空文件夹（有目录行、没有活跃对象）**不出现**在 `by_folder`。
- 回收站对象计入 `recycle_bytes` / `recycle_objects`，**不计入** `by_folder`。
- `folder_id` 为空（不属于任何已登记目录）的对象计入 `total_bytes`（若已墓碑则计入
  `recycle_bytes`），**不出现**在 `by_folder`；`folder_id` 指向**他人目录**的对象同理
  （外键只约束目录 ID 存在，跨用户引用能落库，聚合时按「目录行缺失」口径排除）。
  因此恒有 `total_bytes ≥ Σ by_folder.bytes + recycle_bytes`，差额即「无目录对象」——
  客户端明细页不单独展示它，对账按上式理解。

本端点的错误（**无新增错误码**，全部复用既有码）：

| 情况 | 状态码 | 响应体 `error` |
|---|---|---|
| 返回成功 | `200` | —（响应体见上） |
| 未带令牌或令牌失效 | `401` | `unauthorized` |
| 非 GET 方法 | `405` | `method_not_allowed` |
| 磁盘余量不可得（数据目录所在卷不可 stat，正常部署不会发生） | `500` | `internal_error` |

**为什么磁盘余量只给数字不给路径**：剩余空间是服务器整盘的属性，与用户数据无关；
返回路径会泄漏服务端目录布局，违反第 1 节「不把磁盘路径放进响应」。

**已知取舍**：聚合是每次请求实时 `SUM` / `GROUP BY`，不物化。当前量级（个人自建、
版本行有 `object_id` 索引可走）无虞；若将来超过十万版本行再议物化汇总（列入 P2
backlog，见任务卡 P1-2.5 风险注记）。回滚：端点与卡片独立可下线，不影响既有端点。

对应：`internal/api/storage_info.go`（handler + 路由）、`internal/api/diskusage_unix.go` /
`diskusage_windows.go`（磁盘余量平台隔离，仿 `ioerr_unix.go` / `ioerr_windows.go` 先例）、
`internal/metadata/storage_summary.go` 的 `SummarizeStorage`（聚合查询）。

---

### 4.7 第二副本快照（P1-3.2）

第二副本（快照）功能在服务端 API 的可见面：一个手动触发端点 + 一个状态端点，共用路径
`/api/v1/server/snapshots`。执行本体是 P1-3.1 的快照引擎（`internal/snapshot`），每日后台
调度（`schedule`）与启动补跑（`startup`）不经过端点；端点只做「受理 / 查询」两件事。
两个端点均挂 `requireAuth`。状态端点是设置页 / 位置页呈现（P1-2.5 延伸项）的数据源，
也是「外接盘未挂载 / 写失败」（设计 §4.3）的失败可见性出口。

配置语义：快照由服务端配置文件的 `snapshot` 段承载（`enabled` + `dest_dir`，设计 §4.1）。
两条路由在装配了快照服务的部署形态常驻注册；**快照未配置**（`enabled=false` 或引擎未就绪）
时两个端点都返回 `400 snapshot_not_configured`——客户端能明确区分「功能未开启」与「旧版本
服务端」（后者 404）。后台调度与 `dest_dir` 目录创建仍只由 `enabled=true` 触发：关闭时
不建目录、不起后台任务、主存储零接触；既有客户端的既有路径零行为变化。

#### 4.7.1 手动触发 `POST /api/v1/server/snapshots`

挂 `requireAuth`；与状态端点共用路径，只接受 POST（其余方法 `405 method_not_allowed`，
带 `Allow: GET, POST` 头）。无请求体（送来的请求体一律忽略，不解析）。

响应 `202`：

```json
{ "accepted": true }
```

语义：**受理即返回**，快照在后台执行；执行结果通过 4.7.2 查询（或服务端日志 `[snapshot]`）。
同一时刻只有一轮快照在执行（进程内互斥，设计 §3.3 第 6 步）：已有快照在执行中
（含每日调度轮正在执行）时返回 `409 snapshot_in_progress`，**不排队、不重复执行**——
下一轮定时任务或稍后的手动触发自然补上。

受理与实际开始执行之间没有握手：202 只表示「已受理」；极端情况下受理瞬间另一轮调度恰好
开始，后台这一轮会因互斥自动放弃并记日志，以 GET 状态为准（`last_run.trigger` 只会
出现 `schedule` / `startup`，不会出现空跑的 `manual` 记录）。

#### 4.7.2 状态 `GET /api/v1/server/snapshots`

挂 `requireAuth`；只接受 GET。无请求体、无查询参数。

响应 `200`（最近一轮**成功或失败都算**「最近一次」）：

```json
{
  "dest_dir": "/Volumes/Backup/ArchiveSync",
  "in_progress": false,
  "last_run": {
    "status": "success",
    "trigger": "schedule",
    "started_at": "2026-11-29T03:30:00Z",
    "finished_at": "2026-11-29T03:30:04Z",
    "duration_ms": 4210,
    "copied_files": 2,
    "verified_files": 2,
    "failed_files": 0,
    "object_count": 2,
    "version_count": 5,
    "total_bytes": 2429,
    "error": ""
  }
}
```

字段口径（全部以本表为准）：

| 字段 | 口径 |
|---|---|
| `dest_dir` | 第二副本根目录（服务端配置解析出的绝对路径，即 `snapshot.dest_dir`） |
| `in_progress` | 查询时刻是否有快照正在执行（调度轮与手动轮都算）。从受理（202）到后台真正开跑之间有极短空窗，此字段是**尽力而为的状态提示**，不是互斥原语 |
| `last_run` | 最近一次运行记录的摘要；**从未执行过 → `null`**（空态，非错误） |
| `last_run.status` | `success` / `failed` |
| `last_run.trigger` | `schedule`（每日定时）/ `startup`（进程启动补跑）/ `manual`（本端点手动触发） |
| `last_run.started_at` / `finished_at` | RFC3339（UTC） |
| `last_run.duration_ms` | 起止毫秒差 |
| `last_run.copied_files` / `verified_files` | 本轮实际复制、且逐个 SHA-256 与 `content_hash` 对账通过的文件数（对账通过才算复制成功，两值恒相等） |
| `last_run.failed_files` | 本轮复制对账失败的文件个数；> 0 时 `status` 必为 `failed`，逐文件明细在副本目录 `runs/<ts>.json`（端点只给计数，避免响应体随失败规模膨胀） |
| `last_run.object_count` / `version_count` / `total_bytes` | 本轮快照覆盖的对象数 / 版本数 / 字节总数 |
| `last_run.error` | 失败原因的单行人话摘要；成功轮为空串 |

边界口径（有测试锁定）：

- **从未执行过**：`200`，`last_run` 为 `null`，`dest_dir` / `in_progress` 照常返回。
- **最近一轮失败**：`last_run.status` = `failed` 且 `error` 非空。失败轮不写 manifest，
  第二副本保持上一个完整全集（设计 §3.3 第 5 步），下一轮自动补齐——这正是端点要
  暴露给用户的信息，而不是故障。
- 端点只读 `runs/` 运行记录，不读 `manifest.json`、不遍历 `objects/`、不碰主存储。
- `in_progress` 在调度轮执行期间同样为 `true`（引擎级状态，不只覆盖手动触发）。

两个端点的错误（新增两个 `snapshot_` 前缀码，其余复用既有码）：

| 情况 | 状态码 | 响应体 `error` |
|---|---|---|
| 手动触发受理成功 | `202` | —（响应体见 4.7.1） |
| 状态查询成功 | `200` | —（响应体见上） |
| 未带令牌或令牌失效 | `401` | `unauthorized` |
| 非 GET / 非 POST 方法 | `405` | `method_not_allowed` |
| 快照未配置（`enabled=false` 或引擎未就绪） | `400` | `snapshot_not_configured` |
| 已有快照在执行中时重复手动触发（仅 POST） | `409` | `snapshot_in_progress` |
| 运行记录不可读（副本目录元数据级故障，正常部署不会发生） | `500` | `internal_error` |

**为什么未配置返回 400 而不是 404**：v1.1 起服务端二进制固定具备快照能力，「路由不存在」
只可能是旧版本服务端；「配置了但没开」是部署选择，客户端（设置页）需要靠错误码区分
两者并给出不同引导。设计 §5.7 的「`enabled=false` 零行为变化」由三件事承载：不创建
`dest_dir`、不起后台调度任务、主存储零接触——新路径被探测到时给出的是明确可诊断的
`400 snapshot_not_configured`，对既有客户端的既有路径没有任何改变。

回滚：两条路由独立装配，摘掉 `WithSnapshots` 即整体下线，不影响既有端点。

对应：`internal/api/snapshot_handlers.go`（service 接口 + handler + 路由）、
`internal/snapshot`（引擎：`Run` / `InProgress` / 运行记录）、
`cmd/archivesync`（装配 + `snapshots` / `snapshots verify` 子命令）。

---

### 4.8 遥测：本地统计上报与聚合（P2-A1）

拍板口径：**服务端本地聚合，客户端默认关**（关 = 完全不上报，无网络行为变化）。
红线：不上传文件名、路径、内容哈希；大小用桶、target 用哈希（客户端侧保证，服务端只存 `fields_json`）。

#### POST /api/v1/telemetry/events（受保护）

请求体：

```json
{
  "events": [
    { "name": "backup_result", "platform": "windows", "app_version": "dev",
      "fields": { "ok": true, "duration_ms": 120 } }
  ]
}
```

| 字段 | 必填 | 说明 |
|---|---|---|
| `events` | 是 | 事件数组，1–100 条；超限 `400 invalid_request` |
| `events[].name` | 是 | 事件名，白名单 = 路线图 §6 全集（`app_launch` / `pair_qr_scanned` / `cert_trust_completed` / `target_suggested` / `target_added` / `first_backup_success` / `backup_result` / `version_pruned` / `restore_started` / `restore_result` / `restore_undo` / `handoff_prompt` / `handoff_resolution` / `sync_error_shown` / `sync_error_action`）；越名**整批** `400 invalid_request` |
| `events[].platform` / `app_version` | 否 | 客户端环境信息 |
| `events[].fields` | 否 | 事件字段 JSON（≤4KB，超限整批 400）；`ok`（bool）与 `duration_ms`（number）为看板保留键 |

响应 `202`：

```json
{ "accepted": 3 }
```

#### GET /api/v1/telemetry/summary?days=30（受保护）

按事件名聚合窗口内事件：`count` / `success`（fields.ok=true 计数）/ `failure` /
`p50_ms` / `p95_ms`（fields.duration_ms 分位，最近邻秩）/ `last_seen_at`。
`days` 取值 1–365，缺省 30，越界 `400 invalid_request`。响应 `200`：

```json
{ "days": 30, "summary": [ { "name": "backup_result", "count": 42, "success": 41,
  "failure": 1, "p50_ms": 180, "p95_ms": 2400, "last_seen_at": "2026-11-30T14:00:00Z" } ] }
```

服务端存储：`telemetry_events` 表（迁移 0009），90 天外行由周期任务清理
（与 P2-A2 指令清理同款调度）。未装配遥测服务时两端点 `404 not_found`。

## 5. 错误码与 HTTP 状态码对照表

本表由脚本扫描 `internal/api/*.go` 中全部 `errCode` 常量与 `writeJSON` 调用生成，与代码逐条对应。改代码必须同步改本表。

> **扫描时间：** 2026-11-24（新增 4.4 节的两个端点后重扫）。
> **2026-11-28 回填：** 末尾 5 个码（4.5 设备指令队列）随 P1-2.1 实现落代码，
> 已逐条核对 `internal/api/commands.go` 中的常量定义与 `writeJSON` 调用。

**范围说明**：第 1–4 节描述已冻结的端点（认证、上传、下载、元数据、回收站恢复、历史版本与回滚）；
4.5 已随 P1-2.1 实现合入，4.6 已随 P1-2.5 实现合入，4.7 已随 P1-3.2 实现合入，
4.1.1 已随 P2-S1 实现合入。第 4.3 节的三个清理动作没有 HTTP 端点，因此不产生错误码。

| 错误码 | HTTP 状态 | 触发场景 | 定义位置 |
|---|---|---|---|
| `invalid_request` | `400` | 请求体不是合法 JSON、字段缺失或越界、路径缺 ID、`offset` 缺失或为负 | `auth.go:26` |
| `invalid_pairing_code` | `401` | 配对码错误或已被使用（一次性） | `auth.go:27` |
| `pairing_code_expired` | `401` | 配对码超过 TTL（默认 10 分钟） | `auth.go:28` |
| `unauthorized` | `401` | 缺 Bearer 令牌、令牌无效/过期/所属设备已撤销 | `auth.go:29` |
| `not_found` | `404` | 对象、会话、文件夹、设备不存在；越权访问他人对象也返回此码 | `auth.go:30` |
| `internal_error` | `500` | 服务端内部错误（不泄漏原文） | `auth.go:31` |
| `object_tombstoned` | `410` | 下载墓碑对象（已移入回收站） | `download.go:34` |
| `content_missing` | `500` | 数据库有对象记录但磁盘内容文件缺失 | `download.go:38` |
| `conflict` | `409` | 逻辑路径已被占用 | `metadata.go:32` |
| `folder_not_empty` | `409` | 软删文件夹时目录下还有未墓碑对象或未删子目录；响应带 `blocking.objects` / `blocking.child_folders` | `metadata.go`（`errCodeFolderNotEmpty`） |
| `invalid_sync_mode` | `400` | `sync_mode` 不是 `inherit` / `sync` / `localOnly` | `metadata.go:33` |
| `object_too_large` | `413` | 声明 `size` 超过 4 GiB | `uploads.go:27` |
| `content_hash_mismatch` | `400` | 已接收字节流的 SHA-256 与声明不符 | `uploads.go:28` |
| `offset_gap` | `409` | 请求 `offset` 大于服务端已接收字节数（中间有缺口） | `uploads.go:29` |
| `chunk_too_large` | `413` | 单个分块超过 8 MiB | `uploads.go:30` |
| `upload_closed` | `409` | 会话已提交完成，不能再传分块 | `uploads.go:31` |
| `upload_expired` | `410` | 会话超过有效期（默认 24 小时） | `uploads.go:32` |
| `incomplete_upload` | `400` | 已接收字节数与声明的 `size` 不符 | `uploads.go:33` |
| `upload_aborted` | `410` | 会话已作废 | `uploads.go:34` |
| `idempotency_conflict` | `409` | `idempotency_key` 已用于参数不同的会话 | `uploads.go:35` |
| `base_version_conflict` | `409` | 基线版本已被其它设备的新版本覆盖（客户端手里的状态过期了） | `uploads.go:38` |
| `invalid_base_version` | `400` | `base_version_id` 指向的版本不存在或不属于该对象 | `uploads.go:41` |
| `already_active` | `409` | 恢复一个当前不在回收站的对象（客户端手里的状态过期了） | `lifecycle.go:27` |
| `invalid_version_id` | `400` | 回滚请求缺少 `version_id`（空或全空白） | `versions.go`（`errCodeInvalidVersionID`） |
| `version_pruned` | `404` | 回滚或固定目标版本不存在、属于别的对象、或已被版本裁剪 | `metadata.go`（`errCodeVersionPruned`） |
| `object_in_recycle_bin` | `409` | 对回收站里的对象执行回滚内容 | `metadata.go`（`errCodeObjectInRecycleBin`） |
| `invalid_version_retention` | `400` | `version_retention` 不是 `count` / `tiered` | `metadata.go`（`errCodeInvalidVersionRetention`） |
| `invalid_conflict_policy` | `400` | `conflict_policy` 不是 `keep_both` / `lww` / `handoff` | `metadata.go`（`errCodeInvalidConflictPolicy`） |
| `invalid_pin_request` | `400` | pin 请求缺 `pinned`、或 `expires_at` 不是 RFC 3339 | `versions.go`（`errCodeInvalidPinRequest`） |
| `method_not_allowed` | `405` | 该端点不接受此 HTTP 方法；响应带 `Allow` 头 | `auth.go:199`（字面量，非常量） |
| `too_many_requests` | `429` | 配对端点每 IP 60 秒滑动窗口超限（`verify` 10 次 / `request` 5 次）；响应带 `Retry-After` 头 | `ratelimit.go:40` |
| `target_device_revoked` | `400` | 发起指令时 target 设备已被撤销 | `commands.go:34` |
| `target_not_capable` | `400` | 发起指令时 target 不具备执行能力（v1：`platform` 为 iOS） | `commands.go:35` |
| `invalid_payload` | `400` | 发起指令时 target 就是 source 自己，或 payload 结构错误 | `commands.go:36` |
| `forbidden_device` | `403` | 同用户的其他设备读指令详情；非 target 调 accept / complete / fail；非 source 调 cancel | `commands.go:37` |
| `command_not_actionable` | `409` | 角色正确但状态不允许该动作：cancel 非 `queued`、accept 非 `queued` / `running`、complete / fail 非 `running` | `commands.go:38` |
| `snapshot_not_configured` | `400` | 第二副本快照未配置（`enabled=false` 或引擎未就绪）时访问两个快照端点（4.7） | `snapshot_handlers.go`（`errCodeSnapshotNotConfigured`） |
| `snapshot_in_progress` | `409` | 已有快照在执行中（含调度轮）时重复手动触发（4.7） | `snapshot_handlers.go`（`errCodeSnapshotInProgress`） |

补充说明：

- `401` 的两种细分（`invalid_pairing_code` / `pairing_code_expired`）只在 `pairing/verify` 出现；令牌失效一律是笼统的 `unauthorized`，不泄露原因。
- `410` 有三个码（`object_tombstoned` / `upload_expired` / `upload_aborted`），语义都是「资源曾经存在、现在不可用」，但客户端处置不同：前者去回收站恢复，后两者重新创建上传会话。
- `413` 有两个码（`object_too_large` / `chunk_too_large`），区别是整份文件超限还是单块超限。
- 「客户端手里的状态过期了」这类语义有两个码：`base_version_conflict`（上传时基线版本被顶掉）和 `already_active`（恢复时对象已不在回收站）。两者都是 `409`，但处置不同：前者要重新拉最新版本再以冲突副本另传，后者重新拉一次对象状态即可。
- `429` 只有一个码（`too_many_requests`），只出现在两个匿名配对端点，限流细节见第 0 节。
- 4.5 的指令端点复用既有码、不重复登记：`401 unauthorized`、`405 method_not_allowed`、`400 invalid_request`、
  `404 not_found`、`404 version_pruned`（沿用 `404`，不另设 `409`）、`409 object_in_recycle_bin`（4.5 只用
  该码，`410 object_tombstoned` 只属下载端点，指令不使用）。`fail` 请求体里的 `error_code`（`game_running` / `file_locked` /
  `disk_full` / `download_failed` / `version_pruned`）与联动取消写入的 `target_revoked` / `source_revoked`
  是**指令的失败原因**，存在 `device_commands.error_code` 列里，不是 HTTP 错误码，不在本表。
- 4.6 的余量端点同样复用既有码、不重复登记：`401 unauthorized`、`405 method_not_allowed`、
  `500 internal_error`（磁盘余量不可得）。端点不产生任何新错误码。
- 4.7 的快照端点新增两个 `snapshot_` 前缀码（`snapshot_not_configured` / `snapshot_in_progress`），
  其余复用既有码：`401 unauthorized`、`405 method_not_allowed`、`500 internal_error`
  （运行记录不可读）。两个新码只在 `/api/v1/server/snapshots` 出现。

---

## 6. 孤儿临时文件回收与会话状态的关系

服务端在 `tmp/` 目录下存放未提交的分块临时文件（`<uploadID>.part`）。进程被强杀或用户中途放弃时它们会残留，服务端会按以下规则回收：

| 项 | 值 / 行为 |
|---|---|
| 回收阈值 | 最后修改时间超过 **24 小时**（`DefaultPartTTL`，与上传会话有效期 `metadata.DefaultUploadTTL` 对齐，测试交叉断言两者相等） |
| 触发时机 | ① 进程启动时扫一次 ② 运行期间定时扫（间隔默认阈值的 1/4，即 6 小时） |
| 扫描范围 | **仅 `tmp/` 目录，且仅 `.part` 后缀文件**。正式 `objects/` 区完全不在遍历范围内，非 `.part` 文件也不碰 |
| 与 DB 的关系 | **只删磁盘文件，不动 `upload_sessions` 表任何一行** |

**为什么回收不动数据库行**：会话状态由会话过期语义管理（超期 complete 返回 `410 upload_expired`，作废返回 `410 upload_aborted`）。若回收顺手删掉会话行，客户端拿着会话 ID 来续传会拿到 `404 not_found`——而正确语义是 `410 gone`。两者对客户端的处置完全不同：`404` 意味着「这个会话从未存在，确认一下是不是传错服务器了」，`410` 意味着「重新建一个会话再传」。

由此产生一个**可接受的状态**：会话 `status=open`，但磁盘上对应的 `.part` 已被回收。客户端此时的行为：

- 用 `offset=0` 重传 → 服务端重建临时文件正常接收。
- 用中间的 `offset` 续传 → 服务端 `received` 为 0，返回 `409 offset_gap`，客户端按契约回到 `offset=0` 重传即可。

服务端会在回收后报告计数（`Scanned` / `Removed` / `Skipped` / `BytesFreed`），运维据此确认回收真的在跑。

对应：`internal/storage/reclaim.go`。

---

## 7. 未覆盖

- **Range / `206 Partial Content` / `Accept-Ranges`**：断点续传下载未实现。iOS 端若要做断点下载需另开卡。
- **`ETag` / `If-None-Match` / `304`**：条件请求未实现。
- **带宽限速**：未实现。
- **客户端侧的冲突解决**：服务端只负责回答「这次改动有没有冲突」（2.3）。**客户端**怎么把冲突副本造出来、怎么命名、怎么提示用户，属客户端工程，本文档不含。服务端侧的动作只有一件：冲突时不落库、不落盘，让客户端重传。
- **同步调度（什么时候拉变更、什么时候推）**：属里程碑 5 的剩余部分，本文档不含。
- **客户端主动触发的版本裁剪 / 回收站清理**：当前两者都只由服务端自动执行（见 4.3），没有「立即清理」的 HTTP 端点。
- **版本列表查询端点**：`object_versions` 目前只能通过 `GET /api/v1/changelog` 间接看到；独立的「列出某对象的全部版本」端点尚未定义。
- **指令的服务端推送**（4.5）：不做。没有长连接 / 通知，全靠客户端轮询（iOS 前台轮询、agent 随 tick 拉取）。
- **指令行的清理**（4.5）：v1 没有清理任务；`done` / `failed` / `expired` 行保留 90 天后清理列入 P2 backlog。
- **指令的执行与发起界面**（4.5）：Agent 执行器与回执属 P1-2.2，iOS 遥控器界面属 P1-2.3；`restore_request`
  之外的指令类型尚未定义。

---

## 附：本文档与实现的对应关系

| 本文档章节 | 实现文件 |
|---|---|
| 0 认证（含配对限流、令牌 TTL 配置） | `internal/api/auth.go`、`internal/api/ratelimit.go`、`internal/auth/auth.go`、`internal/metadata/auth_store.go`、`cmd/archivesync/ttl.go` |
| 1 错误格式 | `internal/api/auth.go` 的 `errorBody`、各 `writeXxxError` |
| 2.1 开会话 | `internal/api/uploads.go` 的 `handleCreateUpload`、`uploadService.Create` |
| 2.2 传分块 | `internal/api/uploads.go` 的 `handleAppendUpload`、`internal/storage/upload.go` 的 `AppendChunk` |
| 2.3 提交（含冲突检测） | `internal/api/uploads.go` 的 `uploadService.Complete`、`internal/metadata/upload_store.go` 的 `CompleteUploadSession` / `CheckBaseVersion` / `checkBaseVersionTx` / `compareCurrentVersion` |
| 3 下载 | `internal/api/download.go` |
| 4.1 元数据（含 `GET /objects/{id}`） | `internal/api/metadata.go` |
| 4.2 回收站恢复 | `internal/api/lifecycle_handlers.go`、`internal/api/lifecycle.go`、`internal/metadata/lifecycle.go` |
| 4.3 自动清理 | `internal/versioning/versioning.go`、`internal/metadata/lifecycle.go`、`internal/api/lifecycle.go` |
| 4.5 设备指令队列 | `internal/api/commands.go`（handler + 路由）、`internal/metadata/command_store.go`（store）、`server/migrations/0007_device_commands.sql`（表）、`internal/api/auth.go`（撤销联动） |
| 4.6 服务端余量与占用明细 | `internal/api/storage_info.go`（handler + 路由）、`internal/api/diskusage_unix.go` / `diskusage_windows.go`（磁盘余量）、`internal/metadata/storage_summary.go`（聚合查询） |
| 4.7 第二副本快照 | `internal/api/snapshot_handlers.go`（service 接口 + handler + 路由）、`internal/snapshot`（引擎与运行记录）、`cmd/archivesync`（装配与 `snapshots` 子命令） |
| 5 错误码表 | `internal/api/{auth,metadata,uploads,download,lifecycle,ratelimit,commands}.go` |
| 6 临时文件回收 | `internal/storage/reclaim.go` |
