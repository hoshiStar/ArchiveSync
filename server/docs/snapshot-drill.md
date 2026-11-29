# ArchiveSync 恢复演练手册（snapshot-drill）

- **目的：** 落实路线图验收母题「删掉主存储后能从第二副本完整恢复」——每季度用 `restore-from-snapshot` 在临时目录把第二副本恢复成一台可用的服务端，并抽查哈希。手册即「每季度恢复演练」的操作定义。
- **频率：** 每季度一次；升级服务端版本、更换第二副本目标盘、或扩容/迁移数据目录后加跑一次。
- **原则：** 演练不动主存储、不动生产第二副本的写路径——恢复到临时目录，验证完即删。
- **设计依据：** `docs/P1-3-第二副本-设计-2026-11-29.md` §3.5–3.6、D8；工具用法见 `archivesync restore-from-snapshot --help`（与本手册口径一致）。

---

## 1. 恢复语义边界（先读这一节）

| 边界 | 含义 | 演练含义 |
|---|---|---|
| 版本级完整 | 恢复的是**快照时点的版本全集**：含当前版本指针、已固定版本、检查点，以及回收站里仍在保留期的对象 | 抽查的就是 manifest 里的这份全集 |
| 变更记录新起步 | 恢复实例的变更记录（changelog）回到快照时点：快照之后旧实例上发生的变更不在这里，新变更从恢复实例继续追加 | 演练实例里查不到快照之后的变更，属预期 |
| 设备重新配对 | 设备状态同样回到快照时点：快照之后新配对（或被撤销）的设备需要重新配对；快照前配对的设备令牌随 DB 快照保留（实测见 `.work/evidence/p1-3-restore/drill-record.md`「语义发现」），建议照样重新配对核对一遍再投入使用 | 演练的配对动作本身就是验收项之一 |
| 主副不能双跑 | 主存储与第二副本是同一台服务器的两次实例化，**不能同时运行** | 演练实例必须用独立端口，验证完立即关闭；不要把生产 agent / iOS 长期指向演练实例 |

---

## 2. 前置条件

### 2.1 目标盘格式

第二副本所在盘支持三种格式：**APFS（macOS）/ ext4（Linux）/ NTFS（Windows）**。快照与恢复都是「字节复制 + SHA-256 对账」，不解析文件内容，但依赖常规文件系统的长文件名与原子 rename；FAT32 / exFAT 这类没有可靠 rename 语义的格式不建议使用（且 FAT32 有 4 GB 单文件上限）。

### 2.2 容量口径（设计 §4.2）

对象文件**只增不减**：第二副本总量 ≈ 主存储「retention 保留中版本 + 已固定版本」的累计；`runs/` 与 `db/` 是元数据量级（KB–MB）。演练前确认两件事：

```bash
# 生产服务端报告的保留字节（需令牌）：
curl -sS -H "Authorization: Bearer $TOKEN" http://127.0.0.1:8080/api/v1/server/storage
# 或直接看第二副本实际占用：
du -sh "<第二副本目录>"
```

临时目录所在盘剩余空间需大于该值。

### 2.3 verify 前置检查（恢复前先对账）

```bash
archivesync snapshots verify "<第二副本目录>"
```

- 通过标准：0 缺失、0 哈希不符（退出码 0）。**不过对账不要开始恢复**，先重新快照补齐再演练。
- 该子命令由 P1-3.2 交付；若当前服务端版本还没有它，可以直接进入第 3 步——恢复工具第一阶段会做同样的逐文件对账，不通过会分列清单并拒绝恢复（目标目录零写入）。

---

## 3. 演练步骤

以下命令以 bash 为例（Windows 用 PowerShell 等价命令：路径拼接、`Get-FileHash -Algorithm SHA256` 替代 `shasum -a 256`）。`$BIN` 是服务端二进制（`go build -o archivesync ./cmd/archivesync` 产物，与生产同版本）。

### 步骤 0：建临时工作区

```bash
DRILL="$HOME/archivesync-drill-$(date +%Y%m%d)"
mkdir -p "$DRILL"
```

### 步骤 1：恢复到临时目录

```bash
"$BIN" restore-from-snapshot "<第二副本目录>" -data-dir "$DRILL/data"
```

预期输出（示例）：

```
恢复完成（已校验）
  第二副本: /Volumes/Backup/ArchiveSync
  快照时间: 2026-11-29T03:30:00Z
  对象数: 3，版本数: 4，总字节: 2429
  对象文件: 复制 4 个，跳过 0 个（已存在且哈希一致）
  元数据库: archivesync-20261129T033000.db → /tmp/drill/data/archivesync.db
启动服务端验证:
  archivesync -data-dir /tmp/drill/data -listen 127.0.0.1:8080
  ...
```

**判定点：** 出现「恢复完成（已校验）」；对象数/版本数与 manifest 一致。若列出了缺失/哈希不符清单并以非零码退出——第二副本有问题，回到 §2.3 重新快照后重试（此时临时目录零写入，可安全删除）。

若目标目录非空（例如上一轮演练残留），默认拒绝；确认目录确实可弃后加 `-force`。

### 步骤 2：启动演练实例 + `GET /healthz`

```bash
"$BIN" -data-dir "$DRILL/data" -listen 127.0.0.1:18099
# 另开一个终端：
curl -sS http://127.0.0.1:18099/healthz
```

**判定点：** 返回 `"status":"ok"`、`"database":"ok"`，`data_dir` 指向临时目录。

### 步骤 3：设备重新配对（同时拿到抽查用的令牌）

恢复出的实例没有任何设备——这一步既验证「设备需要重新配对」的语义，也为步骤 4 签发令牌：

```bash
# ① 生成一次性配对码
CODE=$(curl -sS -X POST http://127.0.0.1:18099/api/v1/pairing/request | sed -n 's/.*"code":"\([0-9]*\)".*/\1/p')
# ② 用配对码换令牌（设备名随意，演练实例的设备表在验证后即弃）
TOKEN=$(curl -sS -X POST http://127.0.0.1:18099/api/v1/pairing/verify \
  -H 'Content-Type: application/json' \
  -d "{\"code\":\"$CODE\",\"device_name\":\"drill\",\"platform\":\"cli\"}" | sed -n 's/.*"token":"\([^"]*\)".*/\1/p')
# ③ 设备出现在设备列表
curl -sS -H "Authorization: Bearer $TOKEN" http://127.0.0.1:18099/api/v1/devices
```

**判定点：** ② 返回令牌；③ 设备列表里有 `drill`。

**iOS / agent 抽查（二选一）：**

- **方式 A（本机即可，推荐）：** 上面 ①–③ 就是 agent 配对的等价动作，配对成功 + 步骤 4 能浏览/下载即视为通过。
- **方式 B（有 iOS 或托盘 agent 时）：** 把设备的服务端地址临时指向 `http://<本机IP>:18099`，重新配对，浏览任一目录并下载一个文件；结束后立即把设备配置改回生产地址，并关闭演练实例。不要让生产 agent 长期连演练实例（主副不能双跑，避免反向同步生产文件）。

### 步骤 4：抽查 3 个版本（含 1 个已固定版本）哈希比对

从第二副本的 `manifest.json` 挑 3 个版本：**2 个当前版本**（`version_id` == 所在对象的 `current_version_id`）+ **1 个已固定版本**（`pinned` 为 `true`，通常不是当前版本）。下面的命令把候选连 storage_key 与哈希一起列出来（python3 系统自带；也可直接打开 `manifest.json` 人工挑）：

```bash
python3 - "<第二副本目录>/manifest.json" <<'PYEOF'
import json, sys
m = json.load(open(sys.argv[1]))
for o in m['objects']:
    for v in o['versions']:
        current = v['version_id'] == o['current_version_id']
        if current or v['pinned']:
            print(v['storage_key'], v['content_hash'],
                  'pinned=%s' % v['pinned'], 'current=%s' % current)
PYEOF
```

**两个当前版本——走下载 API 比对**（对账对象 = 客户端真正会下载到的字节）：

```bash
OID=obj_…; WANT=manifest里的content_hash
GOT=$(curl -sS -D headers.txt -H "Authorization: Bearer $TOKEN" \
      "http://127.0.0.1:18099/api/v1/objects/$OID/content" -o body.bin \
      && shasum -a 256 body.bin | awk '{print $1}')
echo "$WANT == $GOT"   # 必须相等；响应头 X-Content-SHA256 也应等于 WANT
```

**一个已固定版本——按落盘文件比对**（v1 没有按历史版本下载的端点；恢复工具逐字节复制了同一批文件，对账对象就是新数据目录里 `<storage_key>` 那份）：

```bash
KEY=objects/<object_id>/<version_id>   # 选步器输出的 storage_key
GOT=$(shasum -a 256 "$DRILL/data/$KEY" | awk '{print $1}')
echo "$WANT == $GOT"   # 必须相等
```

**判定点：** 3 个哈希逐一相等（2 个来自 API 下载，1 个来自已固定版本的落盘文件）。

### 步骤 5：收尾

```bash
# 关闭演练实例（Ctrl+C），确认退出后删除临时目录
rm -rf "$DRILL"
```

---

## 4. 通过标准（逐项打勾）

- [ ] `snapshots verify`（或恢复第一阶段对账）0 缺失、0 哈希不符
- [ ] `restore-from-snapshot` 输出「恢复完成（已校验）」，计数与 manifest 一致
- [ ] 演练实例 `GET /healthz` 返回 `"status":"ok"`
- [ ] 重新配对成功，设备出现在设备列表
- [ ] 3 个版本哈希比对逐一相等（含 1 个已固定版本）
- [ ] 演练实例已关闭，临时目录已删除

## 5. 失败处置

| 现象 | 处置 |
|---|---|
| 恢复列出缺失/哈希不符清单 | 第二副本文件缺失或静默损坏：在生产服务端重新跑一轮快照补齐，verify 通过后重演 |
| `quick_check` 未通过（恢复器直接报错） | 第二副本里的元数据库快照损坏：重跑快照；若反复出现，检查目标盘健康状态 |
| 目标目录非空被拒绝 | 上轮演练残留或选错目录：换全新目录；确认可弃后 `-force` |
| 目标目录有内容不一致的版本文件报错退出 | 目标目录多半选错（撞上另一份数据）：换全新目录，不要 `-force` |
| `GET /healthz` 非 ok | 看演练实例日志；`database":"unavailable"` 说明恢复库有问题，先重跑恢复再排查盘 |

## 6. 演练记录归档

每次演练把以下内容归档到 `.work/evidence/p1-3-restore/`（或团队约定的存档位置）：恢复摘要输出、3 个版本的哈希比对记录、`/healthz` 响应、日期与执行人、服务端版本。模板：

```
日期: YYYY-MM-DD  执行人: ___
服务端版本: ___   快照时间: ___（manifest.last_snapshot_at）
verify / 恢复: 通过/失败   healthz: ok/其他
抽查: <key1> 相等；<key2> 相等；<key3, pinned> 相等
备注: ___
```
