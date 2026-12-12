# ArchiveSync 服务端部署说明

本文件是里程碑 3「私有服务器基础」的部署说明。当前仓库已具备：可编译可运行的服务端骨架、
健康检查、SQLite 初始化与迁移、设备认证闭环（配对码 / 会话令牌 / 设备撤销）、元数据落盘
（文件夹 / 对象 / 版本 / 增量变更），以及第 7 节的 TLS 部署步骤与脚本。
**上传下载的实际内容传输与双向同步还没有实现。**

## 1. 目录布局

```text
server/
├── cmd/archivesync/          入口（main.go 前台/服务双模式；service_windows.go 服务协议）
├── internal/
│   ├── api/                  HTTP 路由与处理器（healthz / 认证 / 元数据）
│   ├── auth/                 设备配对码换会话令牌
│   ├── device/               设备登记与撤销
│   ├── metadata/             元数据库打开、迁移、领域读写
│   ├── storage/              对象内容落盘（骨架）
│   ├── sync/                 同步决策与增量变更（骨架）
│   └── versioning/           版本与保留策略（骨架）
├── migrations/               SQL 迁移脚本（0001_init.sql）
└── deploy/                   本文件 + Caddyfile + install-service.ps1
```

## 2. 工具链

本机原本没有 Go。工作区内自带一份官方工具链，**不依赖 PATH**：

```powershell
# 工具链位置
E:\project\AI\ArchiveSync\.toolchain\go\bin\go.exe

# 核对版本（实测输出：go version go1.27.4 windows/amd64）
& "E:\project\AI\ArchiveSync\.toolchain\go\bin\go.exe" version
```

首次从零复现（换机器时）：

```powershell
$root = "E:\project\AI\ArchiveSync"
$tc   = Join-Path $root ".toolchain"
New-Item -ItemType Directory -Force -Path $tc | Out-Null
$zip = Join-Path $tc "go1.27.4.windows-amd64.zip"
Invoke-WebRequest "https://go.dev/dl/go1.27.4.windows-amd64.zip" -OutFile $zip
# 官方 sha256: 178ab98950ac69ab25069307dc6ade79f3816e414cce95b4da166a115cde1e7e
(Get-FileHash $zip -Algorithm SHA256).Hash.ToLower()
Expand-Archive -Path $zip -DestinationPath $tc -Force
```

构建/测试/运行都要先设这几个环境变量（工具链不会写系统环境）：

```powershell
$go = "E:\project\AI\ArchiveSync\.toolchain\go\bin\go.exe"
$env:GOPATH     = "E:\project\AI\ArchiveSync\.toolchain\gopath"
$env:GOCACHE    = "E:\project\AI\ArchiveSync\.toolchain\gocache"
$env:GOTOOLCHAIN = "local"          # 禁止自动下载别的 Go 版本
$env:GOPROXY    = "https://goproxy.cn,direct"
```

`GOPROXY` 用国内镜像的原因（实测）：`proxy.golang.org` 在本机直连超时
（`dial tcp 142.251.33.209:443 ... failed to respond`），换 `goproxy.cn` 后 41.4 秒
拉完全部依赖。

## 3. 依赖与驱动选型

`go.mod` 里唯一的直接依赖是 **`modernc.org/sqlite v1.62.0`**。

选它而不选 `mattn/go-sqlite3` 的理由：
- 纯 Go 实现，**不需要 CGO、不需要本机装 gcc/MinGW**。`mattn/go-sqlite3` 在 Windows
  上要有 C 编译器才能构建，会直接破坏「下载压缩包 + 跑 PowerShell 脚本就装好」的目标
  （设计文档第 14 节第 9 条）。
- 跨平台构建简单，后续出 amd64/arm64 二进制不需要交叉编译 C 代码。

代价：纯 Go 实现的性能略低于 C 版本。MVP 是单用户自建、并发 3 个传输任务
（第 172 行），这个量级下差异不可感知。

## 4. 配置

优先级：**命令行参数 > 环境变量 > 配置文件 > 内置默认值**。

| 项 | 命令行 | 环境变量 | 配置文件字段 | 默认值 |
| --- | --- | --- | --- | --- |
| 监听地址 | `-listen` | `ARCHIVESYNC_LISTEN_ADDR` | `listen_addr` | `127.0.0.1:8080` |
| 数据目录 | `-data-dir` | `ARCHIVESYNC_DATA_DIR` | `data_dir` | `data` |
| 配置文件 | `-config` | `ARCHIVESYNC_CONFIG` | — | `archivesync.json` |

配置文件示例（`archivesync.json`，不存在也能启动）：

```json
{
  "listen_addr": "127.0.0.1:8080",
  "data_dir": "data"
}
```

**默认只绑回环 `127.0.0.1` 是有意的**：设计文档第 3 节第 77 行冻结「Caddy 作为反代
终结 HTTPS 后转发到 Go 服务」。Go 服务本身不应该直接对局域网暴露明文 HTTP——
一旦暴露，局域网内任何人可以绕过 TLS 明文访问数据。需要对外时由 Caddy 反代，
不要让部署者改这个默认值。

## 5. 启动与验证

```powershell
$go = "E:\project\AI\ArchiveSync\.toolchain\go\bin\go.exe"
$env:GOPATH="E:\project\AI\ArchiveSync\.toolchain\gopath"
$env:GOCACHE="E:\project\AI\ArchiveSync\.toolchain\gocache"
$env:GOTOOLCHAIN="local"; $env:GOPROXY="https://goproxy.cn,direct"

cd E:\project\AI\ArchiveSync\server
& $go build ./...            # 期望退出码 0
& $go test ./...             # 期望退出码 0
& $go run ./cmd/archivesync  # 启动后监听 127.0.0.1:8080
```

验证健康检查：

```powershell
curl.exe -s -i http://127.0.0.1:8080/healthz
```

期望响应（字段含义见下文）：

```json
{"status":"ok","version":"0.1.0","data_dir":"...\\server\\data",
 "database":"ok","time":"2026-11-18T13:50:00+08:00","uptime":"2s"}
```

`/healthz` 的语义：
- `200` + `"status":"ok"`：进程活着，元数据库可 ping。
- `503` + `"status":"degraded"` + `"database":"unavailable"`：进程活着但存不了数据。
  这是「服务还在但不可用」的唯一外部可观测信号，监控要按 503 告警。
- 非 `GET`/`HEAD` 返回 `405` 并带 `Allow` 头。

验证建表：

```powershell
# 数据库文件落在数据目录下
Get-ChildItem E:\project\AI\ArchiveSync\server\data

# 八张业务表 + schema_migrations
& $go run ./cmd/archivesync -data-dir "$env:TEMP\asverify" # 观察启动日志里打印的表清单
```

启动日志会打印一行 `元数据库就绪: <路径>（8 张业务表: changelog, credentials, ...）`，
可直接用来核对表是否建全，不需要额外的 SQLite 客户端。

## 6. 数据布局与备份

```text
<data_dir>/
├── archivesync.db          元数据库（users/credentials/devices/folders/
│                           objects/object_versions/changelog/upload_sessions）
├── archivesync.db-wal      WAL 日志（SQLite 自动管理）
└── (后续) objects/         对象内容，按 objects/<objectID>/<versionID> 命名
```

**两条硬约束，写在这里是因为它们一旦违反就会静默丢数据：**

1. **磁盘上的对象文件名必须用对象 ID / 内容哈希，绝不能用用户的原始文件名。**
   实测证据（Windows NTFS）：`? * : " < > |` 是非法字符直接报错；结尾的点和空格会被
   静默吃掉（写 `trailingdot.txt.` 落成 `trailingdot.txt`，写 `endspace.txt ` 落成
   `endspace.txt`，**都不报错**）；`CON.txt` / `NUL.txt` / `AUX.log` / `COM1.txt` 这类
   设备名写入「成功」且目录里可见，但普通 Win32 路径读不回来。
2. **备份必须在停服或 `VACUUM INTO` 下做，不能直接拷 `.db` 文件。**
   WAL 模式下未 checkpoint 的数据只在 `-wal` 文件里，只拷 `.db` 会拿到不一致的快照。
   代码级依据：`server/internal/metadata/db.go:63-65` 的 DSN 显式开了
   `journal_mode(WAL)`，所以「拷运行中三件套」永远不可靠。备份与恢复演练已交付（见下）。

### 6.1 为什么不能直接拷运行中的 .db / -wal / -shm

SQLite 在 WAL 模式下，新写入先落到 `archivesync.db-wal`，只有在 checkpoint 时才合并回
`archivesync.db`，`archivesync.db-shm` 是共享内存索引。三者在运行中被 SQLite 持续改写，
直接 `Copy-Item` 会拷到「拷到一半」的字节，恢复出来可能是损坏库或缺失最近事务。
只有两条安全路径：**(a) 停服后文件级拷贝**，或 **(b) 不停服用 `VACUUM INTO` 出一致性快照**。

### 6.2 一致性备份（推荐，不需停服）

用现成脚本 `backup.ps1`（VACUUM INTO + 校验 + 时间戳目录 + 幂等 + 保留策略）：

```powershell
# 备份元数据库 + 对象目录（强烈建议带 -IncludeObjects：VACUUM INTO 不含对象内容）
& .\backup.ps1 -DataDir C:\ArchiveSync\data -IncludeObjects -Keep 5 `
    -Sqlite3 E:\codeTools\miniconda3\Library\bin\sqlite3.exe
# 产出：C:\ArchiveSync\archivesync-backups\backup-20261120-093000\{archivesync.db,objects\}
```

等价的底层命令（脚本内部就是这条，`VACUUM INTO` 生成独立、已 checkpoint 的完整副本）：

```powershell
# 注意目标路径用正斜杠，且单引号内两个单引号代表一个单引号
& E:\codeTools\miniconda3\Library\bin\sqlite3.exe C:\ArchiveSync\data\archivesync.db `
  "VACUUM INTO 'C:/ArchiveSync/archivesync-backups/manual/archivesync.db';"
```

**`.db` 与 `objects/` 必须成对**：`VACUUM INTO` 只备元数据库，对象内容要单独拷
（`backup.ps1 -IncludeObjects` 已自动做）。只恢复一边会导致元数据指向不存在的对象文件，
或反过来留下一堆无主对象。

### 6.3 停服文件级拷贝（不用 sqlite3 时的退路）

先彻底停服（Windows 服务 `Stop-Service ArchiveSync`，或关掉前台进程），确认没有
`archivesync.exe` 在跑，再整个数据目录拷走：

```powershell
Stop-Service ArchiveSync
Get-Process archivesync -ErrorAction SilentlyContinue   # 应无输出
Copy-Item -LiteralPath C:\ArchiveSync\data -Destination C:\ArchiveSync\archivesync-backups\manual-full -Recurse -Force
Start-Service ArchiveSync
```

### 6.4 恢复演练（备份 → 破坏 → 恢复 → 验证）

在**独立临时数据目录**演练，绝不动生产数据。完整步骤与实测证据见任务 #20 交付帖。

```powershell
# 1. 备份（服务在跑也能做）
.\backup.ps1 -DataDir <演练data> -IncludeObjects -Sqlite3 <sqlite3.exe>
# 2. 停服
Stop-Service ArchiveSync   # 或停掉独立端口启动的演练进程
# 3. 破坏：删掉原库三件套与对象目录（模拟磁盘损坏）
Remove-Item <演练data>\archivesync.db* -Force
Remove-Item <演练data>\objects -Recurse -Force
# 4. 恢复：把备份里的 db 与 objects 拷回数据目录
Copy-Item <备份目录>\archivesync.db <演练data>\ -Force
Copy-Item <备份目录>\objects <演练data>\ -Recurse -Force
# 5. 重启并验证
#    curl http://127.0.0.1:18080/healthz  → 200
#    独立 sqlite3 probe 读表计数与备份前一致
#    GET /api/v1/objects/{id}/content 下载哈希与备份前一致
```

验证三件套齐全：`curl /healthz` 返回 200 + 独立 probe 读表计数一致 + 某对象下载哈希一致。

### 6.5 备份保留策略

`backup.ps1 -Keep N` 默认保留最近 5 份，按目录名 `backup-yyyyMMdd-HHmmss` 排序，
删除最旧的；`-Keep 0` 表示不清理。重复运行不会覆盖已有备份（同秒时间戳自动加 `-2` 后缀）。
磁盘紧张时可调小 N，但至少保留 2 份（防止最新一份损坏时无退路）。

## 7. 部署步骤（Caddy 反代 + Windows 服务）

目标形态：**Caddy 在外网/局域网侧终结 HTTPS，Go 服务只监听 `127.0.0.1:8080` 明文**（设计文档第 3 节冻结）。顺序不能颠倒：先把 Go 服务跑通，再套 Caddy，最后注册成服务。

### 7.1 准备程序与目录

```powershell
# 在仓库 server 目录下编译（工具链见第 2 节）
E:\project\AI\ArchiveSync\.toolchain\go\bin\go.exe build -o C:\ArchiveSync\archivesync.exe ./cmd/archivesync

# 建目录
New-Item -ItemType Directory -Force -Path C:\ArchiveSync\data, C:\ArchiveSync\logs | Out-Null
```

### 7.2 先手动跑一次，确认服务本身没问题

```powershell
C:\ArchiveSync\archivesync.exe -listen 127.0.0.1:8080 -data-dir C:\ArchiveSync\data `
    -config C:\ArchiveSync\archivesync.json -log-file C:\ArchiveSync\logs\archivesync.log
```

另开一个窗口验证：

```powershell
curl.exe -s -i http://127.0.0.1:8080/healthz
# 期望：HTTP/1.1 200 OK，body 里 "status":"ok"、"database":"ok"
```

看到 200 再继续。`Ctrl+C` 停掉这个前台进程。

### 7.3 配置并启动 Caddy

```powershell
# 1) 查本机局域网 IP，把 Caddyfile 里 172.20.10.3 换成它
Get-NetIPAddress -AddressFamily IPv4 | Where-Object { $_.IPAddress -notlike '127.*' -and $_.IPAddress -notlike '169.254.*' }

# 2) 校验配置（必须看到 Valid configuration 且退出码 0）
C:\ascaddy\caddy.exe validate --config server\deploy\Caddyfile --adapter caddyfile
echo $LASTEXITCODE

# 3) 前台启动试跑
C:\ascaddy\caddy.exe run --config server\deploy\Caddyfile --adapter caddyfile
```

注意：caddy 的 info 日志走 **stderr**，PowerShell 会把这些 JSON 显示成红色 `NativeCommandError`，那不是失败；只认 `$LASTEXITCODE`。

验证 HTTPS 反代通了：

```powershell
curl.exe -s -i -k https://172.20.10.3:8443/healthz
# 期望：HTTP/1.1 200 OK，且有 Via: 1.1 Caddy 头，body 与直连时一致
```

`-k` 是跳过证书校验（内部 CA 未装到系统信任区时 curl 会报 `CRYPT_E_NO_REVOCATION_CHECK`，加 `--ssl-no-revoke` 也可以）。真实设备上必须装根证书，见 7.5。

### 7.4 注册成 Windows 服务

脚本：`server\deploy\install-service.ps1`。先用 `-Action binpath` 看清楚会注册什么，不做任何改动：

```powershell
.\install-service.ps1 -Action binpath -ExePath C:\ArchiveSync\archivesync.exe -DataDir C:\ArchiveSync\data -LogFile C:\ArchiveSync\logs\archivesync.log
```

#### 路径 A：有管理员权限 → sc.exe（推荐）

**打开「以管理员身份运行」的 PowerShell**，然后：

```powershell
cd E:\project\AI\ArchiveSync\server\deploy
.\install-service.ps1 -Action install -ExePath C:\ArchiveSync\archivesync.exe -DataDir C:\ArchiveSync\data -LogFile C:\ArchiveSync\logs\archivesync.log
.\install-service.ps1 -Action start   -ExePath C:\ArchiveSync\archivesync.exe -DataDir C:\ArchiveSync\data
.\install-service.ps1 -Action status  -ExePath C:\ArchiveSync\archivesync.exe -DataDir C:\ArchiveSync\data
```

卸载（同样要管理员）：

```powershell
.\install-service.ps1 -Action stop    -ExePath C:\ArchiveSync\archivesync.exe -DataDir C:\ArchiveSync\data
.\install-service.ps1 -Action uninstall -ExePath C:\ArchiveSync\archivesync.exe -DataDir C:\ArchiveSync\data
```

**为什么普通 exe 不能直接 sc create**：`sc.exe` 只能托管实现了服务协议的进程——进程启动后要主动调用 `StartServiceCtrlDispatcher` 向 SCM 报到。普通控制台程序不报到，SCM 等 30 秒判失败，报
`错误 1053: 服务没有及时响应启动或控制请求`。
本仓库已通过 `server/cmd/archivesync/service_windows.go` 实现了这段协议（`svc.Handler` + Stop/Shutdown 走既有优雅关闭），所以 sc 模式能真正跑起来。换成任何没有服务协议的第三方 exe，sc 模式必然 1053。

**为什么日志必须用 `-log-file` 而不能用 `cmd /c >> 文件` 重定向**：程序判断「自己是不是服务模式」靠父进程是不是 `services.exe`。外面套一层 `cmd.exe` 后父进程变成 `cmd.exe`，程序会误判为前台模式、不向 SCM 报到，结果又是 1053。所以脚本一律把日志路径作为 `-log-file` 参数传给程序，命令行里不出现 `cmd /c`。

#### 路径 B：没有管理员权限 → schtasks（兜底）

```powershell
# 非提权可用（实测通过）：每天定时拉起
.\install-service.ps1 -Mode schtasks -Trigger daily -DailyStartTime 08:00 -Action install `
    -ExePath C:\ArchiveSync\archivesync.exe -DataDir C:\ArchiveSync\data -LogFile C:\ArchiveSync\logs\archivesync.log
.\install-service.ps1 -Mode schtasks -Trigger daily -Action status -ExePath C:\ArchiveSync\archivesync.exe -DataDir C:\ArchiveSync\data
.\install-service.ps1 -Mode schtasks -Trigger daily -Action uninstall -ExePath C:\ArchiveSync\archivesync.exe -DataDir C:\ArchiveSync\data
```

两种触发的差别（都已实测）：

| 触发方式 | 是否需要管理员 | 语义 | 实测结果 |
|---|---|---|---|
| `-Trigger onlogon` | **是**（非提权报 `错误: 拒绝访问`，退出码 1） | 登录时启动 | 需提权才可创建 |
| `-Trigger daily` | 否 | 每天定时拉起 | 非提权可创建/查询/删除，无残留 |

兜底方案的已知代价：崩溃后不会即时重启，要等下一个触发点；登录用户没登录时也不会跑。自建单机场景够用，但语义上不如真正的 Windows 服务。

### 7.5 让 iOS 设备信任内部 CA（两步，缺一不可）

局域网 IP 拿不到公网受信任证书，只能用 Caddy 内部 CA。设备上必须**先装、再信任**：

1. **装描述文件**：在设备的 Safari 里打开 `https://<服务器地址>:8443/root.crt`（客户端引导页 A3 的「在 Safari 中打开安装页」就是打开这个地址），或者在服务器上把根证书文件拷到设备（AirDrop、邮件附件、或局域网文件共享都行）后点开安装。装完在「设置 → 通用 → VPN 与设备管理」里能看到这份描述文件。

   > **根证书的真实路径（2026-12-09 实测纠正）**：Caddy 用的是它自己的默认存储目录
   > `%APPDATA%\Caddy`，即 `C:\Users\<用户名>\AppData\Roaming\Caddy\pki\authorities\local\root.crt`。
   > 早先本文写的 `C:\ascaddy\data\caddy\pki\authorities\local\root.crt` 是**另一套、当前没被使用的**
   > CA（`C:\ascaddy\data` 只有在给 Caddy 加 `--config` 之外的 storage 配置时才会用到），
   > 拿它去装描述文件会得到一个与服务器不匹配的根，连接照样失败。
   >
   > `/root.crt` 这个分发端点由 Caddyfile 里的 `handle /root.crt` 提供（Go 服务本身没有这个路由），
   > 部署时别漏掉那一段。
2. **打开完全信任**：设置 → 通用 → 关于本机 → 证书信任设置 → 找到 `Caddy Local Authority - 2026 ECC Root`，把开关打开。

**只做第 1 步不生效**——不打开信任开关，Safari 仍然报证书无效。这是最常踩的坑。

两个额外事实：

- 内部 CA 签发的**叶子证书默认只有 12 小时**有效期（Caddy 默认行为，不是配置错误；实测 `NotBefore 2026-11-18 17:41:34` / `NotAfter 2026-11-19 05:41:34`）。服务重启或证书轮换后设备会重新握手，通常无感；但服务器时间跳变、或根证书被重新生成（删掉 `pki` 目录就会重新生成）时，设备得重新做一遍上面的两步。
- 叶子证书的 SAN 只包含 **单个 IP**。换 IP 或在另一台机器上跑，客户端会报主机名不匹配。

iPad Air 2（iPadOS 15.8.2）已在设计文档里写明为最低目标设备，上述两步在 15.x 与 16.x/17.x 的菜单路径一致。

### 7.6 部署后的自检清单

```powershell
# 1) 服务状态（sc 模式）
sc.exe query ArchiveSync

# 2) Go 服务直连
curl.exe -s -o NUL -w "%{http_code}" http://127.0.0.1:8080/healthz

# 3) 经 Caddy 的 HTTPS
curl.exe -s -o NUL -w "%{http_code}" -k https://<服务器IP>:8443/healthz

# 4) 进程日志有没有报错
Get-Content C:\ArchiveSync\logs\archivesync.log -Tail 20 -Encoding UTF8

# 5) Caddy 访问日志
Get-Content C:\ArchiveSync\logs\caddy-access.log -Tail 20 -Encoding UTF8
```

五项依次应是：`STATE: 4 RUNNING` / `200` / `200` / 无 error / 有对应时间的访问记录。

### 7.7 实测环境与限制（供复现时对照）

- 本机：Windows 11，Caddy `v2.10.2`（`C:\ascaddy\caddy.exe`，不在 PATH 里），Go `go1.27.4 windows/amd64`。
- 本机 `:80` 被 http.sys / IIS（W3SVC）占用，所以 Caddyfile 必须写 `auto_https disable_redirects`，否则启动直接失败：
  `http app module: start: listening on :80: ... An attempt was made to access a socket in a way that is forbidden by its access permissions.`
- 站点地址**不能只写 `https://:8443`**（只给端口不给主机名）：实测 TLS 握手失败，curl 报 `schannel: next InitializeSecurityContext failed: SEC_E_INTERNAL_ERROR`，Node 报 `tlsv1 alert internal error`。必须写显式主机名或 IP。
- **`sc.exe create` / `sc.exe delete` 需要管理员权限**，本机当前会话非提权（`BUILTIN\Administrators` 为 deny-only，Mandatory Level = Medium），实测报
  `[SC] OpenSCManager FAILED 5: Access is denied.`（退出码 5）。
  因此本卡交付时：`sc query` 实跑通过、非提权时的拒绝提示实跑通过、**`sc create` / `sc delete` 两行只做静态复核**——用 Windows 自己的 `CommandLineToArgvW`（SCM 内部解析同一套规则）验证了含空格与中文的路径（如 `...\Program Files\ArchiveSync 服务\数据 目录`）反解后 exe、`-data-dir`、`-log-file` 三个值都完整未被切断（9 个 argv 全部正确）。**这两条命令请在管理员 PowerShell 里自行实跑一次确认。**
- `caddy validate` 会**真的创建**日志目录与文件（实测生成了 `C:\ArchiveSync\logs\caddy-access.log`，0 字节）。校验完记得清掉，别误以为是运行产物。
- Caddy 在 Windows 上没有原生 SCM 支持，服务化只有 `sc.exe create ... binPath= "caddy.exe run"` 或 WinSW 两种。**Caddy 服务注册不在本卡范围**（本卡只做 ArchiveSync 服务 + Caddyfile 模板），需要时按同样思路用 `install-service.ps1` 的 sc 模式或另写一个 Caddy 专用脚本。

### 7.8 当前未覆盖

- Caddy 自身注册成 Windows 服务（只交付 Caddyfile 模板与手工启动步骤）。
- 公网域名情形的端到端实测（模板里情形 B 已写好并 `caddy validate` 通过，但没有真实域名可验 ACME 全流程）。
- 证书自动分发到客户端（仍需人工装描述文件 + 开信任）。
- 防火墙规则自动配置（需管理员，未写进脚本；局域网访问要放行 8443/TCP）。

## 8. 远程访问（Tailscale）

出门在外用手机连回家里的 ArchiveSync：PC 与手机加入同一个 Tailscale 虚拟网络（tailnet），
同步地址从「局域网 IP」换成「魔术域名」（Tailscale MagicDNS 名称，如
`game-pc.tail4567.ts.net`），流量走 Tailscale 加密覆盖层，**公网侧不开任何入口**。
托盘设置页的「远程访问」页负责检测与一键切换（见 8.5）；本章负责把前置条件配好。

前置顺序不能颠倒：**装 Tailscale → 登录 → 开 MagicDNS → 证书覆盖魔术域名（8.4，最常卡住的一步）→ 托盘验证**。

### 8.0 安全红线（先读这段再动手）

**不要把 8080 / 服务端口做端口映射、DDNS 或防火墙映射直接暴露公网；远程访问只走 Tailscale / ZeroTier 覆盖层。**

理由（与路线图 P1-1 风险一致）：

1. **明文攻击面**：Go 服务只监听 `127.0.0.1:8080` 明文 HTTP（§4 的有意设计，TLS 一律由
   Caddy 终结）。把 8080 映射公网等于无 TLS 裸奔；即使是 Caddy 的 8443，把它映射公网
   也等于绕过覆盖层，把整套接口直接交给全网扫描。
2. **无推送鉴权边界**：服务端不做推送，一切靠客户端轮询拉取；接口按「覆盖层内单用户
   自建」设计，没有针对公网滥用的防护边界（限流只覆盖配对端点）。

这条红线同样适用于 ZeroTier 备选（8.6）。任何卡不得引入端口映射类配置。

### 8.1 安装 Tailscale（服务器 + 手机）

服务器（PC）与手机**都要装**，并且登录**同一个账号**（同一个 tailnet）：

- **Windows**：从 <https://tailscale.com/download> 下载安装包安装。安装后 CLI
  `tailscale.exe` 在 PATH 上即可——远程访问页按 PATH 查找它，不需要额外配置。
- **macOS**：装 Tailscale.app（Mac App Store 或官网下载）。CLI 固定在
  `/Applications/Tailscale.app/Contents/MacOS/Tailscale`，不在 PATH 上；
  远程访问页会先查这个路径、再查 PATH 上的 `tailscale`，两处任一命中即可。
- **手机**：iOS 在 App Store 装 Tailscale，登录同一账号，并允许 VPN 配置。

检测要求 Tailscale 版本不低于 1.34（依赖 `tailscale status --json`）。

### 8.2 登录

在服务器上打开 Tailscale 并登录（Windows 系统托盘 / macOS 菜单栏图标 → Log in），
浏览器完成认证后节点接入 tailnet。手机端同样登录完成。

### 8.3 开启 MagicDNS（魔术域名）

1. 登录 [Tailscale 管理后台](https://login.tailscale.com) → **DNS** 页 → 打开
   **MagicDNS** 开关。
2. 开启后等待 10–30 秒生效。服务器节点的魔术域名即机器名 + tailnet 后缀
   （如 `game-pc.tail4567.ts.net`），在管理后台 Machines 列表可以看到。
3. 验证（Windows PowerShell）：`tailscale status --json` 输出里 `BackendState` 应为
   `Running`，`Self.DNSName` 应为魔术域名（带一个尾点，属正常格式）。

远程访问页检测到「Tailscale 已运行，但 MagicDNS 名尚未生效」时，做的就是这一步。

### 8.4 关键前提：证书 SAN 必须覆盖魔术域名

**这是远程访问最容易卡住的一步。** Caddy 内部 CA 只给「Caddyfile 站点地址里写过的
主机名/IP」签证书：局域网部署的站点地址是 `https://<局域网IP>:8443`（情形 A），
签出的叶子证书 SAN 只含那一个 IP（§7.5 的已知事实）——魔术域名不在里面，
Tailscale 场景下手机连 `https://<魔术域名>:8443` 会直接 TLS 握手失败，远程访问页
报「证书错误：服务端证书未覆盖 MagicDNS 名，或自建 CA 未被本机信任」。

做法：在 Caddyfile 情形 A 的站点地址**把魔术域名加进去**（多个地址逗号分隔，端口不变）：

```caddyfile
https://172.20.10.3:8443, https://game-pc.tail4567.ts.net:8443 {
	tls internal
	encode zstd gzip
	reverse_proxy 127.0.0.1:8080
	# log { ... } 段原样保留
}
```

把 `game-pc.tail4567.ts.net` 换成 8.3 里查到的本机魔术域名。然后照 §7.3 校验并重启
Caddy（`caddy validate ... && caddy run ...`，或重启服务）。Caddy 会用同一个内部 CA
给魔术域名签发叶子证书，**根证书不变**——已在 §7.5 做过两步信任的设备不需要重做
（根证书被重新生成时才要重做，见 §7.5）。

**已知坑（2026-11-29 实测）：重部署复用旧 data 目录时叶子证书会被钳到过期。**
旧 intermediate 过期后重用同一 data 目录启动，Caddy 2.10.2 给新站点名签出的叶子证书
`notAfter` 被钳到旧 intermediate 的过期时刻（早于自身 `notBefore`），现象为客户端一律
报证书无效/「不安全」（openssl 链校验 code 10），与信任无关。处理：停 Caddy → 备份并
清空 `data/caddy/pki` 与 `data/caddy/certificates` → 重启重新生成全套，然后按 §7.5
重装新根（根变了，所有已信任设备都要重做两步信任）。

**客户端信任（沿 §7.5 两步，缺一不可）**：手机上在 Safari 打开
`https://<魔术域名>:8443/root.crt` 安装描述文件 + 打开完全信任。
叶子证书 12 小时有效期的说明对魔术域名证书同样适用（§7.5）。

### 8.5 在托盘设置页验证与切换

前置配好后，剩下的都在托盘里完成：托盘菜单「打开设置」→ 设置首页
「出门在外想连回来？**设置远程访问**」进入远程访问页（`GET /remote`，与设置页同一套
会话，只监听本机回环）。

**第 1 步 · 检测**（进页自动跑一次，可点「重新检测」）。页面按四态展示，每态给下一步
动作；四态来自 `internal/tailscale` 的检测：定位 CLI → `tailscale status --json`
（3 秒超时）→ 解析 `BackendState` 与 `Self.DNSName`（去尾点得魔术域名）→ 就绪时对
`https://<魔术域名>:<端口>/healthz` 探活一次。

| 页面显示 | 检测含义 | 下一步 |
|---|---|---|
| 未安装 | 没找到 Tailscale CLI | 按 8.1 安装 |
| 未登录 | `BackendState` 为 `NeedsLogin` / `NeedsMachineAuth` | 按 8.2 登录（后者还需在管理后台批准机器） |
| 节点离线 | 节点未接入 tailnet（`Stopped` / `Starting` 等） | 打开 Tailscale 并连接（Connect） |
| 就绪中 | 已运行但魔术域名还没生效 | 按 8.3 开启 MagicDNS，等 10–30 秒 |
| 已就绪 | 拿到魔术域名且探活通过 | 进入第 2 步 |

就绪但探活失败时，页面在「已就绪」下细分两种原因并给出下一步：**证书**（SAN 未覆盖
魔术域名或 CA 未信任 → 回 8.4）与**防火墙/解析**（服务未监听、MagicDNS 解析未生效 →
确认服务端已启动、不要把端口映射公网）。

**第 2 步 · 一键切换**：探活通过后「切换到远程地址」按钮可用。点击后（
`POST /api/remote/apply`）：旧 `base_url` 存入 config.json 的
`server.previous_base_url` 字段 → `base_url` 覆写为 `https://<魔术域名>:<端口>`
（端口沿用当前地址的端口）→ 原子写盘 → 同步循环自动重载。任一步失败配置不动；
探活不通过（含证书 SAN 不匹配）一律拒绝切换，不会降级为明文 http。

**手机扫码连接**：切换完成后页面给出「手机扫码连接」二维码（`GET /api/remote/qr`），
内容就是远程地址 `https://<魔术域名>:<端口>`；iPhone 在连接引导的服务器地址页点
「扫码」即可填入（见 `client/docs/ui-spec.md` §3.1）。**二维码只含服务器地址，
配对码不进二维码**（一次性、10 分钟过期，App 扫到地址后自行请求新码）。

**切回局域网地址**：远程访问页底部「切回局域网地址」（`POST /api/remote/revert`），
把 `previous_base_url` 还原为 `base_url` 后清空该字段；不需要 Tailscale 检测，随时可逆。
agent 侧的 `server.previous_base_url` 字段说明见 `server/docs/agent.md` §8。

相关路由：`GET /remote`（页面）、`GET /api/remote/status`（检测）、
`GET /api/remote/qr`（二维码 PNG）、`POST /api/remote/apply`（切换）、
`POST /api/remote/revert`（切回）。

### 8.6 ZeroTier 备选

Tailscale 不可用时的备选方案。**注明：ZeroTier 不进向导**——远程访问页只检测
Tailscale，「一键切换 / 切回」不适用于 ZeroTier 场景，地址需要手动处理
（首次配对在向导地址框直接粘贴 ZeroTier 地址；已配对的机器手改 config.json 的
`server.base_url`，改前把原值记下来）。组网后的接入方式与 Tailscale 完全同构：

1. **组网**：注册 ZeroTier（my.zerotier.com）→ Create A Network，记下 16 位
   Network ID。
2. **两端加入**：服务器与手机都装 ZeroTier 并加入该网络（Windows 客户端
   `zerotier-cli join <Network ID>`；iOS 装 ZeroTier One 输入 Network ID）；
   管理台 Members 列表勾选授权两台设备。
3. **拿到服务器的受管 IP**：管理台给服务器节点分配的受管 IP（网段由你的网络配置
   决定，本文不写死）。
4. **证书 SAN 覆盖受管 IP**：Caddyfile 情形 A 的站点地址把该受管 IP 加进去
   （做法同 8.4，只是主机名换成 ZeroTier 受管 IP），校验并重启 Caddy。
5. **手机接入**：手机连上 ZeroTier 后，连接引导服务器地址页**手动输入**
   `https://<zerotier-ip>:<端口>`（不扫码）；证书信任沿 §7.5 两步（同一个内部 CA
   根证书）。
6. **agent 地址**：config.json 的 `server.base_url` 改为
   `https://<zerotier-ip>:<端口>`。注意配置只在 agent/托盘启动或设置页写盘时加载
   （设置页写盘才会触发同步循环重载），手改后重启 agent 生效。

红线照旧（8.0）：ZeroTier 也只是覆盖层，**同样不要把服务端口映射到公网**。
自建公网中继（ngrok 长期化、frp 等）不在 v1 范围（路线图列 P2），本文档不提供任何
端口映射类指导；ngrok 仅作为临时调试手段见 `server/docs/agent.md` §8。

### 8.7 待实机验证项

本章安装 / 管理台 / 组网步骤按 Tailscale 与 ZeroTier 官方流程编写，以下项需要实机
回写（路线图 P1-1 验收：异网设备按向导 5 分钟内连通）：

- [ ] Windows / macOS 服务器实机按 8.1–8.5 走通，异网（蜂窝）手机 5 分钟内连通。
- [ ] 真机扫码：iPhone 扫远程访问页二维码 → A1 填入 → 预检 → 配对成功。
- [ ] 证书 SAN 增补魔术域名后，已信任根证书的设备无需重做两步信任。
- [ ] ZeroTier 备选在至少一台真机上走通 8.6 全步骤。

## 9. 第二副本快照与恢复（P1-3）

第二副本是「主存储（整个数据目录）损坏后能完整恢复」的保险：快照引擎对主存储
**只读**（`VACUUM INTO` 取 DB 一致性快照 + 逐文件复制并 SHA-256 对账），写入全部
落在第二副本目录。设计节见 `docs/P1-3-第二副本-设计-2026-11-29.md`，季度恢复
演练手册见 `docs/snapshot-drill.md`（已按手册实跑一遍留证）。

### 9.1 配置（archivesync.json 的 snapshot 段）

```json
"snapshot": {
  "enabled": true,
  "dest_dir": "E:\\ArchiveSync\\backup",
  "interval_hours": 24,
  "keep_runs": 30,
  "keep_db": 3
}
```

- `enabled` 默认 **false**：不构造引擎、不起后台任务、不创建 dest_dir、不读 runs、
  不碰主存储——对既有部署零行为变化；这也是回滚预案（关掉即停）。
- `enabled=true` 时 `dest_dir` 必填，缺失拒绝启动；建议放在另一块物理盘。
- 间隔/保留缺省取 24 小时、runs 记录 30 份、DB 快照 3 份（设计 §4.1）。

### 9.2 第二副本目录布局

```text
<dest_dir>/
├── manifest.json   冻结的清单（版本全集 + storage_key + SHA-256 + 计数）
├── db/             元数据库一致性快照（VACUUM INTO，quick_check 门禁）
├── objects/        逐版本内容文件（与主存储 storage_key 同布局）
└── runs/           每轮运行记录（状态/计数/最近成功时间）
```

### 9.3 日常运维

```powershell
# 快照状态 / 历史运行（80 列人话表）
archivesync-server.exe snapshots -config archivesync.json

# 全量对账：缺失 / 哈希不符 / 孤儿 分列；有异常时非零退出
archivesync-server.exe snapshots verify -config archivesync.json
```

服务端运维可用 `POST /api/v1/server/snapshots`（202 受理异步执行；进行中重复
触发 409）与 `GET /api/v1/server/snapshots`（状态与 runs 记录一致），契约 §4.7。

### 9.4 恢复（主存储被毁时）

```powershell
# 恢复到全新数据目录；恢复完成即可直接启动服务端验证
archivesync-server.exe restore-from-snapshot E:\ArchiveSync\backup -data-dir E:\ArchiveSync\data
```

语义边界（按实测校准）：

1. 三阶段：完整性校验（缺失/哈希不符分列清单、非零退出、目标目录零写入）→
   逐文件恢复（已存在且哈希一致跳过；不一致报错退出，`-force` 也不覆盖）→ DB 放回。
2. 目标目录非空默认拒绝，`-force` 才覆盖三件套。
3. 回到的是**快照时点**：快照之后新上传的版本与新配对的设备不在库中，需重新配对。

## 10. 当前未覆盖（整体）

- 上传下载内容传输、分块续传、双向同步、版本清理、回收站：只有接口骨架。
- 配额与存储告警：MVP 不设配额（第 134 行），磁盘写满时任务失败并给可读错误。
- 备份与恢复演练：已交付（脚本 `backup.ps1` + 恢复演练实测），见 §6 与任务 #20 交付帖；
  第二副本快照与恢复见 §9（P1-3，`docs/snapshot-drill.md` 手册实跑留证）。
- Caddy 自身注册成 Windows 服务（见 7.8）。
