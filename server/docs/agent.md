# archivesync-agent 使用说明（P0）

桌面端存档同步 agent。职责是把「游戏写的本地存档目录」按变化传到服务端，
并提供历史版本查询与回滚。方案见仓库根 `docs/游戏存档同步改造方案.md`。

## 1. 它解决什么

| 场景 | 之前 | 现在 |
|---|---|---|
| 打完一局游戏退出 | 手动找文件、拖拽上传 | 文件落盘 3–5 秒后自动上传 |
| 换台电脑继续玩 | 要记得哪份是最新 | 新机器跑同一配置，目录里的文件按哈希对齐 |
| 存档被覆盖坏了 | 无法恢复 | `history` 找到旧版本，`rollback` 一条命令回到当时 |
| 游戏正在写盘 | 可能传上半截文件 | 三道闸拦截，不会产生半成品版本 |

## 2. 构建

```bash
cd server
go build -o archivesync-agent ./cmd/archivesync-agent
```

Windows 交叉编译：`GOOS=windows GOARCH=amd64 go build -o archivesync-agent.exe ./cmd/archivesync-agent`。

## 3. 配置（config.json）

```json
{
  "server": {
    "base_url": "https://sync.example.com",
    "token_file": "device.token"
  },
  "state_dir": ".state",
  "defaults": { "poll_seconds": 1, "debounce_seconds": 3, "retry_seconds": 5 },
  "targets": [
    {
      "id": "eldenring",
      "local_path": "~/Library/Application Support/EldenRing/7656119...",
      "remote_folder_id": "31ef3d10-8c82-55bb-9e79-0a4726c265ac",
      "remote_logical_path": "/GameSaves/EldenRing/slot1",
      "mode": "mirror_dir",
      "kind": "doc",
      "retention": "count",
      "conflict_policy": "lww",
      "pause_when_running": ["eldenring.exe"],
      "ignore_globs": ["*.bak"]
    },
    {
      "id": "stardew",
      "local_path": "~/.local/share/StardewValley/Saves/Planet/Planet_123",
      "remote_folder_id": "a2e5...",
      "remote_logical_path": "/GameSaves/Stardew/Planet_123",
      "mode": "single_file",
      "kind": "save",
      "retention": "tiered"
    }
  ]
}
```

字段要点：

- `remote_folder_id`：服务端目录 UUID，自己生成一个（`uuidgen`），首次运行 agent 会用
  `PUT /api/v1/folders/{id}` 把它登记到 `remote_logical_path`。父目录（如 `/GameSaves`）需已存在。
- `mode`：`single_file`（一个固定存档文件 = 一个对象）或 `mirror_dir`（目录子树镜像，
  每个文件一个对象，logical_path 自动拼接相对路径）。
- `kind`（P0-2.3）：目标类型，`save`（游戏存档）或 `doc`（普通文档）。可省略，
  省略时按映射方式推导：`single_file`→`save`，`mirror_dir`→`doc`。向导对游戏模板
  统一显式写 `save`。
- `retention`（P0-2.3）：保留策略，`tiered`（分层保留：recent 环 + 10 分钟/小时/日
  检查点 + 单对象 2 GiB 上限，存档默认）或 `count`（固定最近 5 版，文档默认）。可省略，
  省略时按 `kind` 推导。首次运行 agent 会把推导值随 `PUT /api/v1/folders/{id}` 写到
  服务端 folder 行的 `version_retention` 字段。
- `conflict_policy`：`lww`（默认，冲突时取服务端最新版本作新基线重传一次，旧版本仍在历史里）、
  `keep_both`（冲突时不覆盖，本地记日志等人工处理）或 `handoff`（跨设备接力，分支行为
  在 P0-4.1 落地，此前按 lww 兑底）。首次运行 agent 也会把生效值下发到 folder 行的
  `conflict_policy` 字段：显式配置优先；配置里省略时存档下发 `handoff`、文档下发
  `keep_both`（与服务端契约默认一致；本地冲突行为仍按 lww 兑底，旧配置行为不变）。
- 上传提交响应带 `retention_capped=true` 时（历史触达单对象 2 GiB 上限，契约见
  `api-contract.md`）：agent 不重试、不报错，只记一条日志「历史已到 2 GB 上限，
  已固定版本仍保留」，本轮照常结束。
- `pause_when_running`：命中进程名时暂停该目标；用系统 `ps` / `tasklist` 判断，检测失败按「不暂停」处理。
- 令牌优先级：`server.token` → `server.token_file`（相对配置文件目录）→ 环境变量 `ARCHIVESYNC_TOKEN`。
- 路径解析：`state_dir` 与 `local_path` 的相对路径都按 **`config.json` 所在目录**解析，
  不看进程当前目录。否则同一份配置从不同目录启动会落到不同的 state.json，agent 认不出
  「这个存档我同步过」，把同一份存档当新对象重传。

## 4. 命令

```bash
archivesync-agent run       -config config.json                       # 常驻
archivesync-agent once      -config config.json                       # 跑一轮（计划任务/排障）
archivesync-agent history   -config config.json -target eldenring -path slot1.sav
archivesync-agent rollback  -config config.json -target eldenring -path slot1.sav -version ver_xxx [--force]
archivesync-agent conflicts -config config.json
archivesync-agent resolve   -config config.json -target eldenring -path slot1.sav -keep local|remote|both
archivesync-agent commands  -config config.json [-limit 20]           # 发给本机的恢复指令
```

`history` 输出（P0-3.3 人话化：列顺序为时间（本地 + 相对）、类型、设备、大小、
版本 ID（最后一列），`ver_` 不再第一列；整表按终端显示宽度对齐，80 列终端不折行）：

```
对象 obj_acb5a2b2c949d9f1d222cfd3
当前 ver_6b2d236c51a124388ec7724b · 保留上限 5 个

时间                  类型      设备        大小       版本ID
11-28 20:14·3分钟前   当前      dev_012345  41 B      ver_6b2d236c51a124388ec7724b
11-28 19:02·1小时前   已固定    dev_012345  41 B      ver_5b2d236c51a124388ec7724b
11-28 10:31·9小时前   检查点    dev_012345  41 B      ver_4b2d236c51a124388ec7724b
11-27 09:00·更早      恢复前    -           40 B      ver_3b2d236c51a124388ec7724b
```

列说明：

- **时间**：本地时间（`MM-dd HH:mm`）+ 相对时间（刚刚 / N分钟前 / N小时前 / N天前 / 更早）。
- **类型**：按术语表映射，不亮内部枚举——`当前`、`最近`、`检查点`（10 分钟/小时/日桶）、
  `已固定`（手动 pin 或固定未过期）、`恢复前`（pre_restore）；不认识的 kind 显示
  `历史`，不崩溃。
- **设备**：产生该版本的设备短 ID（`dev_` + 6 位）；旧数据无设备信息时显示 `-`。
- **版本 ID**：完整 `ver_...` 在最后一列，直接复制给 `rollback -version` 用。

`rollback` 是四件事，缺一不可：

0. **运行中守卫（P0-3.3）**：先检查目标配置的 `pause_when_running` 进程。命中时
   默认拒绝，输出单行原因并以非 0 退出码结束，**本地文件一个字节都不动**：
   `FAILED 游戏进程 eldenring.exe 正在运行，已取消回滚（本地文件未改动；确认游戏已退出后重试，或加 --force 继续）`。
   确认游戏已退出再跑；确实要带游戏回滚时加 `--force`，输出会显式提示
   `警告：检测到游戏进程 ... 正在运行，已按 --force 继续回滚`。
1. `POST /objects/{id}/rollback` 把服务端指针移回旧版本（零传输）；
2. 下载该版本内容，先写 `.archivesync-part` 再 rename 覆盖本地（原子替换）；
3. 用 SHA-256 校验落盘内容，并把本地状态更新成该版本——**不更新状态的话，
   下一轮 agent 会把旧内容当成「本地新变化」再传一遍，把刚回滚的版本顶回去**；
4. **打印撤销命令（P0-3.3）**：服务端在回滚前已把恢复前版本自动固定 7 天
   （P0-3.1，契约 `previous_version_id`），成功输出最后会给出可直接复制执行的
   撤销命令：

```
撤销本次恢复（回到恢复前版本）:
  archivesync-agent rollback -config <config.json> -target eldenring -path slot1.sav -version ver_<恢复前>
```

失败约定：`rollback` 的任何失败都输出**单行** `FAILED <原因>`（换行压成空格）、
退出码非 0，错误细节不吞、不截断——把完整输出贴出来就能定位（同 `once` 的
FAILED 约定，`Out-Null` 掉输出就只能看到二手现象）。

### 4.1 冲突分级与接力（P0-4.1）

上传收到 `409 base_version_conflict` 后，agent 不再一律用新基线重试，而是先分级
（判定依据是服务端下发的 device_id，不靠设备显示名，见契约 §4.1）：

| 情况 | 行为 |
|---|---|
| 服务端当前版本的 device_id = 本机（服务端在下发的版本行里告知） | 按旧逻辑以最新版本为新基线重试一次（同设备连续写盘无感） |
| 不等于本机，且目标 `conflict_policy=handoff`（存档默认） | **不重试、不上传**：本地文件不动、云端不被覆盖，state.json 写入 `pending`（远端版本/设备/时间/大小/发现时间），等用户处置 |
| 不等于本机，且策略是 `lww` | 维持旧行为：直接覆盖（供需要时强制旧语义） |
| 服务端没给出 device_id（旧数据）或本机 device 未知 | 回退到旧 lww 行为，不做静默拦截 |

本机 device_id 由服务端在下发的版本行里给出，agent 记在 state.json 的 `device_id`；
首次为空时用「本机上次上传的版本在服务端记录的 device_id」兑底，之后每次上传自动校准。

已知边界：新机首跑若以**与云端完全相同的内容**接入，秒传去重返回的是别台设备
创建的版本，本机没有任何成功上传记录，`device_id` 保持未知——这种情况下第一
次跨设备冲突按上表回退 lww，不写 pending。真实场景（新机存档内容通常不同，
首传成功即校准）不受影响；向导/手动接入相同内容后立刻被别台覆盖属此角落。

接力出现后（用户看到的说法是「接力：另一台设备有更新的存档，等待选择」）：

- `conflicts` 列出全部待处置目标（远端设备/时间/大小/发现时间），纯本地状态，不打网络；
- `resolve -target <id> -path <相对路径> -keep …` 三种处置：
  - `remote` 用云端的：下载 + SHA-256 校验 + 原子替换本地文件，状态对齐到远端版本；
  - `local` 保留本机并覆盖云端：以云端当前版本为基线重传，被覆盖的版本留在历史里可回滚；
  - `both` 两份都留：先把本地旧档原子复制为 `<原名>.local-backup-<yyyyMMdd-HHmmss>`，
    原名文件保持可用，再按 `local` 上传（`.local-backup-` 文件不进同步扫描）；
- 失败不动 pending、不动本地文件，下次可重新 resolve；成功才清 pending 并落盘；
- 同一条 pending 24 小时内只提示一次（日志），`conflicts` 手动查看不受限制；
- 游戏退出后 10 秒内完成一轮「上传 + changelog 拉取」（退出检测 2 秒轮询 + 立即唤醒）；
  游戏未运行时每 5 分钟预取一次 changelog，游标存在 state.json 的 `changelog_seq`。

### 4.2 恢复指令（P1-2.2）

手机发起「恢复到 PC」后，指令在服务端排队；常驻 `run` 的每一轮轮询顺带拉取一次发给本机的
指令（默认 1 秒轮询，在线 PC 上 60 秒内执行完成），只执行排队中的指令，逐条回执。
`commands` 子命令列出最近的指令（时间 / 来源设备 / 状态 / 结果），实机调试入口：

```
共 2 条恢复指令：

时间                  来源设备    状态         结果
11-28 15:04·56分钟前  dev_012345  已完成       已恢复 · 可撤销 ver_5b2d236c51a1
11-28 14:59·1小时前   dev_012345  等待 PC 上线  -
```

状态按术语表展示（`等待 PC 上线` / `PC 执行中` / `已完成` / `失败` / `已取消` / `已过期`）；
失败原因人话化（游戏运行中 / 本地文件被占用 / 磁盘空间不足 / 云端下载失败 /
版本已超出保留范围），未知原因不亮内部码。

执行约定（手机可见的结果由这些约定决定）：

- **执行序列**：接手（accept）→ 检查目标 `pause_when_running`：游戏在跑时直接回执失败
  `game_running`、不弹窗不阻塞（确认游戏退出后由手机重新发起，或改在 PC 上用 `rollback`）→
  服务端回滚到指令指定的版本 → 下载 + SHA-256 校验 + 原子替换本地文件 → 回执恢复前版本 ID
  （撤销仍在 PC 侧完成，手机只做提示）。
- **失败不重试**：回执失败即终态，agent 不会自动重试，由手机重新发起。失败不影响本地文件——
  下载先落临时文件、校验通过才改名，任何一步失败本地都保持原内容。
- **手动暂停期间不接新指令**：托盘暂停生效时本轮不拉取，指令保持排队（手机看到「等待 PC 上线」），
  解除后下一轮自然执行。
- **执行恢复期间该目标停传**：大档恢复可能持续数分钟，期间该目标的同步轮跳过，避免与本地上传
  交错；其余目标照常同步。
- **不重复执行**：同一条指令在执行期间不会被重复接手；agent 执行中崩溃时，指令停在执行中状态，
  服务端 10 分钟租约超时后本机会重新接手并重新执行（恢复本身幂等，「至少一次」）。
- 指令与本地上传并发的前提与 changelog 相同：游标（`commands_seq`）落在 state.json，重启后
  从上次位置继续（见 §6）。

## 5. 为什么不会传上半截文件（三道闸）

1. **过滤**：`*.tmp / *.part / *.partial / *.crdownload / ~` 等临时后缀直接跳过，
   外加用户 `ignore_globs`；
2. **静默期**：最后一次观测到变化后必须安静满 `debounce_seconds`（默认 3 秒）；
3. **双采样**：连续两轮轮询（默认 1 秒一轮）里 `(size, mtime)` 完全一致才放行。

Windows 上文件被游戏独占打开时，`openForRead` 会失败，这一轮自然跳过；下一轮再试。
轮询（而非 fsnotify）是 v1 的有意选择：不引依赖、不依赖平台通知语义（网络盘/被占用文件的
通知经常丢），而上面的闸门语义在轮询下完全等价。换 fsnotify 只需替换候选来源。

## 6. 本地状态（state.json）

```json
{
  "targets": {
    "eldenring": {
      "folder_ready": true,
      "applied_retention": "tiered",
      "applied_conflict_policy": "handoff",
      "files": {
        "slot1.sav": {
          "object_id": "obj_...", "version_id": "ver_...",
          "hash": "3dc7...", "size": 24, "mtime_ms": 1795524522326
        }
      }
    }
  },
  "device_id": "dev_...",
  "changelog_seq": 42,
  "commands_seq": 7
}
```

- `(hash, size, mtime)` 都一致 → 连文件都不读，直接跳过；
- 内容哈希一致但 mtime 变了（被 touch）→ 只刷新 mtime，不产生新版本；
- `version_id` 是下一次上传的 `base_version_id`，服务端用它做冲突检测；
- `applied_retention` / `applied_conflict_policy`（P0-2.3）记录上次下发给服务端
  folder 行的策略：与当前配置的推导值一致就不打 PUT；不一致（改 `kind` 或改配置）
  下一轮只更新 folder 行，不重传文件。旧 state.json 没有这两个字段视为未下发，
  下一轮补一次 PUT。
- `changelog_seq`（P0-4.1）是变更拉取游标；`commands_seq`（P1-2.2）是恢复指令的
  已处置游标：下次拉取 seq 大于它的指令。**只越过已到终态的指令**（已完成 / 失败 /
  已取消 / 已过期）——排队中或执行中的指令挡住游标，agent 重启后才能重新拉取接手
  （服务端 10 分钟租约超时后允许重新执行）。旧 state.json 没有该字段按 0 处理，
  行为不变。

换机器时把 config.json 带过去、把 `state_dir` 置空即可：agent 会按 `logical_path`
在服务端反查已有对象，第一次上传走「无 object_id」的新建路径，内容相同则由服务端秒传去重
（当前实现仍会走一遍上传，秒传端点 `commit_content` 属 P2 backlog——P2 评审 2026-11-29 统一口径）。

## 7. 已验证（2026-11-24，真实服务端 127.0.0.1:8080）

| 用例 | 结果 |
|---|---|
| 首轮上传新存档 | 24 B，服务端对象 logical_path 正确 |
| 无变化再跑 | `SKIP`，版本数不变 |
| 改存档 | 生成第二版，`base_version_id` 指向 v1 |
| `history` | 两版倒序、`is_current` 正确 |
| `rollback` 到 v1 | 本地内容恢复且 SHA-256 一致；再跑一轮不回弹 |
| 外部设备先写了新版本 | agent 上传收到 409 → lww 重试成功，外部版本保留在历史 |
| `keep_both` 策略 | 冲突时不覆盖服务端、不产生新版本 |
| 常驻 `run` | 改文件后 4–5 秒内自动上传，两次改动均捕获 |

### 7.1 Windows 实机（2026-11-25，`verify-windows.ps1`，32 项断言全过）

| 用例 | 结果 |
|---|---|
| 首传 / 无变化重跑 / 改档生成新版 | 对象、logical_path、content_hash 全对；重跑版本数不变 |
| `history` / `rollback` / 未知版本被拒 | 回滚后本地 SHA-256 一致且再跑不回弹；`ver_not_exist` 退出码 1、本地文件不动 |
| 文件被独占打开（`FileShare::None`） | 报 `FAILED`、0 个版本，不留半截档；释放后补传，哈希完整 |
| `pause_when_running`（notepad 在跑） | 整轮跳过并落日志；进程退出后恢复上传 |
| `.tmp` 后缀 | 不产生对象 |
| 外部写入 → lww | 覆盖成功，外部版本仍在历史里 |
| 常驻 `run` | 写入后 4.2 秒上传 |
| 相对 `state_dir`，从 `%USERPROFILE%` 启动 | state.json 落在 config 同目录，cwd 下无残留（`TestPathsResolveAgainstConfigDirNotCwd` 同源） |

Windows 侧要注意两点（都踩过）：

- 判定「有没有新版本」不能用版本**数量**：每对象保留 5 版，新上传会裁掉最旧一版，数量恒为 5。要比 `current_version_id`。
- 验证脚本必须打印 agent 的真实输出。`once` 失败时会以 `FAILED ...` 单行说明原因（例如 `The process cannot access the file ...`），把输出 `Out-Null` 掉就只能看到「对象数 = 0」这种二手现象。

## 8. 公网 / 隧道场景（ngrok 实测）

2026-11-24 用 `https://sloping-unselfish-comfort.ngrok-free.dev`（隧道指向 Windows 上的
ArchiveSync）跑通：健康检查、配对、首轮上传、第二版、`history`、`rollback`（本地哈希校验 + 不回弹）、
外部客户端制造冲突后 `lww` 重试成功、常驻 `run` 自动触发。

但 ngrok 免费隧道有两个稳定性问题，agent 已针对性处理，私有部署若遇到同类现象也可参考：

| 现象 | 原因 | agent 的处理 |
|---|---|---|
| `Error in the HTTP2 framing layer` | 隧道边缘 h2 帧异常 | Transport 设 `TLSNextProto` 空 map，强制 HTTP/1.1 |
| `POST ... EOF` / `connection reset` | IPv6 边缘不稳 + 复用被回收的长连接 | `DialContext` 固定 `tcp4`；`DisableKeepAlives: true` |
| 单次上传偶发失败 | 上述抖动叠加 | 上传 4 次尝试（1/3/5 秒退避）；幂等键确定性生成，重试复用同一会话与已推进的 `byte_offset` |
| GET / rollback 偶发 EOF | 同上 | `doRetry` 对幂等请求做 2 次退避重试（业务错误不重试） |

延迟数据（公网 + 免费隧道）：正常轮次 4–6 秒完成上传；隧道抖动时会因退避重试拉长到 10–15 秒。
局域网或付费隧道应回到 4–6 秒区间。**注意：`ngrok http 80` 会转发到 IIS/http.sys，
表现为 `404 + server: Microsoft-HTTPAPI/2.0`，务必确认 `Forwarding` 指向 `127.0.0.1:8080`。**

ngrok 免费隧道适合「临时把服务借给公网调试」；长期出门在外请走覆盖层方案（下一小节），
不要用端口映射 / DDNS 把服务端口直接暴露公网（红线见 `server/deploy/README.md` §8.0）。

### 8.1 Tailscale 远程访问（魔术域名，P1-1 起推荐）

出门在外长期使用，推荐把 `base_url` 从局域网地址切到 Tailscale 魔术域名（MagicDNS 名）：
PC 与手机加入同一 tailnet 后，手机在哪个网络都能连回家。服务端侧的安装 / 登录 /
开启 MagicDNS / 证书 SAN 前置步骤见 `server/deploy/README.md` §8「远程访问（Tailscale）」；
agent 侧不需要任何新配置——§3 的 config.json 只有 `server` 段两处变化：

```json
{
  "server": {
    "base_url": "https://game-pc.tail4567.ts.net:8443",
    "previous_base_url": "https://192.168.1.10:8443",
    "token_file": "device.token"
  }
}
```

字段说明：

- `base_url`：切换后为 `https://<魔术域名>:<端口>`（端口沿用原地址端口）。切换只改
  连接地址：令牌、设备身份、已备份内容都不变，不重新配对、不会重新上传。
- `server.previous_base_url`：切换前的局域网地址，由托盘「打开设置 → 远程访问」页在
  切换时写入，供「切回局域网地址」一键还原；还原后清空（落盘省略）。旧配置没有该字段
  按空处理，agent 行为不变——该字段仅向导读写，同步循环不消费。
- 手动编辑时可以不写该字段（省略安全）；不要把它指向不存在的地址。

切换入口（推荐走托盘页，不要手改）：

- 托盘菜单「打开设置」→ 设置首页「出门在外想连回来？设置远程访问」→ 远程访问页：
  四态检测（未安装 / 未登录 / 节点离线 / 就绪，外加「就绪中」（DNS 未生效）与探活失败
  的证书 / 防火墙细分）→ 就绪且探活通过 → 一键「切换到远程地址」；
  「切回局域网地址」一键还原，不需要 Tailscale 检测。
- 托盘页切换 / 切回会自动重载同步循环；手改 config.json 则要重启 agent
  （配置只在启动或设置页写盘时加载）。

行为注意：

- Transport 加固（HTTP/1.1、固定 tcp4、禁长连接）是无条件行为，覆盖层场景同样生效、
  无副作用，也不需要任何开关；§8 上表的处理只在隧道抖动时派上用场。
- 节点离线或手机不在 tailnet 时，魔术域名解析 / 连接失败：agent 按既有退避
  （`retry_seconds`）重试，本地文件不受影响，网络恢复后下一轮自动继续。
- 探活失败时托盘页区分「证书」（SAN 未覆盖魔术域名或 CA 未信任）与「防火墙 / 解析」
  两类原因并给出下一步；证书处理见 deploy README §8.4。
- 红线：不要为绕开 Tailscale 把 8080 / 服务端口映射公网（deploy README §8.0）；
  ZeroTier 备选同样只走覆盖层（deploy README §8.6）。

（本小节为文档先行：异网轮次延迟、断连恢复等实测数据待 P1-1 实机验收后回写。）

## 9. 已知边界（P1 及以后）

- 本地删除不同步（服务端版本保留，日志提示）；
- 无秒传（`commit_content` 未实现，P2 backlog），换机重跑会实际传一遍；
- 保留/冲突策略已随首次 PUT /folders 下发（P0-2.3），但策略变化只更新 folder 行、
  不重传文件；`handoff` 的停住等用户选择行为在 P0-4.1 落地；
- 单文件上限 4 GiB、分块 8 MB，与服务端契约一致。
