<#
.SYNOPSIS
ArchiveSync 服务端一致性备份脚本。

.DESCRIPTION
用 SQLite 的 VACUUM INTO 对 archivesync.db 做在线一致性快照（不需要停服，
且不会把未 checkpoint 的 WAL 数据漏掉），写入带时间戳的备份子目录；
可选 -IncludeObjects 把对象目录 objects/ 一并归档（对象内容 VACUUM INTO 不含，
必须单独拷，恢复时 .db 与 objects/ 要成对）。

.PARAMETER DataDir
要备份的数据目录，即 archivesync -data-dir 指向的目录，里面应有 archivesync.db。

.PARAMETER Sqlite3
sqlite3 命令行工具。默认在 PATH 中找 sqlite3；找不到时用 -Sqlite3 指定绝对路径。
本机实测可用：E:\codeTools\miniconda3\Library\bin\sqlite3.exe（3.51.2，支持 VACUUM INTO）。

.PARAMETER BackupRoot
备份根目录，备份写到其下的 backup-yyyyMMdd-HHmmss/ 子目录。
默认是数据目录同级的 archivesync-backups 目录。

.PARAMETER IncludeObjects
连同对象目录 objects/ 一起归档（强烈建议开启，否则备份只有元数据）。

.PARAMETER Keep
保留最近 N 份备份，默认 5；更旧的备份目录会被删除。设为 0 表示不清理。

.EXAMPLE
.\backup.ps1 -DataDir C:\ArchiveSync\data -IncludeObjects -Keep 5
.\backup.ps1 -DataDir C:\ArchiveSync\data -Sqlite3 E:\codeTools\miniconda3\Library\bin\sqlite3.exe -IncludeObjects
#>
[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [string]$DataDir,
    [string]$Sqlite3 = 'sqlite3',
    [string]$BackupRoot = '',
    [switch]$IncludeObjects,
    [int]$Keep = 5
)

$ErrorActionPreference = 'Stop'

function Write-Fail([string]$Message) {
    Write-Error $Message
    exit 1
}

# --- 1. 解析与前置校验 ---
$resolvedData = Resolve-Path -LiteralPath $DataDir -ErrorAction SilentlyContinue
if (-not $resolvedData) { Write-Fail "数据目录不存在：$DataDir" }
$dataFull = $resolvedData.Path
$dbPath = Join-Path $dataFull 'archivesync.db'
if (-not (Test-Path -LiteralPath $dbPath -PathType Leaf)) { Write-Fail "元数据库不存在：$dbPath" }

$sqliteCmd = Get-Command $Sqlite3 -ErrorAction SilentlyContinue
if (-not $sqliteCmd) { Write-Fail "找不到 sqlite3 命令行工具（$Sqlite3），请用 -Sqlite3 指定绝对路径。" }
$sqliteExe = $sqliteCmd.Source

if ([string]::IsNullOrWhiteSpace($BackupRoot)) {
    $parent = Split-Path -Path $dataFull -Parent
    $BackupRoot = Join-Path $parent 'archivesync-backups'
}
if (-not (Test-Path -LiteralPath $BackupRoot)) {
    New-Item -ItemType Directory -Force -Path $BackupRoot | Out-Null
}
$backupRootFull = (Resolve-Path -LiteralPath $BackupRoot).Path

# 防呆：备份根目录不能落在数据目录内部，否则 objects 拷贝会递归、备份也会被算进数据。
$dbRootPrefix = $dataFull.TrimEnd('\') + '\'
if ($backupRootFull.Equals($dataFull, [StringComparison]::OrdinalIgnoreCase) -or
    $backupRootFull.StartsWith($dbRootPrefix, [StringComparison]::OrdinalIgnoreCase)) {
    Write-Fail "备份根目录不能等于或位于数据目录内部：$backupRootFull"
}

# --- 2. 选一个不存在的目标目录（幂等：绝不覆盖已有备份）---
$stamp = Get-Date -Format 'yyyyMMdd-HHmmss'
$target = Join-Path $backupRootFull ("backup-" + $stamp)
$suffix = 2
while (Test-Path -LiteralPath $target) {
    $target = Join-Path $backupRootFull ("backup-" + $stamp + "-" + $suffix)
    $suffix++
}
$destDb = Join-Path $target 'archivesync.db'
$objSrc = Join-Path $dataFull 'objects'
$destObj = Join-Path $target 'objects'

# --- 3. 先打印将执行的动作 ---
Write-Host "===== ArchiveSync 备份计划 ====="
Write-Host ("数据目录   : " + $dataFull)
Write-Host ("元数据库   : " + $dbPath)
Write-Host ("备份目标   : " + $target)
Write-Host ("方式       : VACUUM INTO 一致性快照（元数据库）+ 可选对象目录文件拷贝")
Write-Host ("对象目录   : " + $(if ($IncludeObjects) { $objSrc + "  ->  " + $destObj } else { "不备份（未指定 -IncludeObjects）" }))
Write-Host ("保留份数   : " + $(if ($Keep -gt 0) { "最近 " + $Keep + " 份" } else { "不清理" }))
Write-Host "================================"

# --- 4. 执行备份 ---
New-Item -ItemType Directory -Force -Path $target | Out-Null

$destDbSql = $destDb.Replace('\', '/').Replace("'", "''")
$sql = "VACUUM INTO '" + $destDbSql + "';"
Write-Host ("[1/3] VACUUM INTO -> " + $destDb)
& $sqliteExe $dbPath $sql 2>&1 | ForEach-Object { Write-Host ("  sqlite3: " + $_) }
if ($LASTEXITCODE -ne 0) { Write-Fail "VACUUM INTO 失败（sqlite3 退出码 $LASTEXITCODE）。" }
if (-not (Test-Path -LiteralPath $destDb -PathType Leaf)) { Write-Fail "VACUUM INTO 未生成目标文件：$destDb" }

# 校验备份库完整性，避免留下一份坏备份却当作成功。
Write-Host "[2/3] 校验备份库完整性（PRAGMA integrity_check）"
$check = (& $sqliteExe $destDb "PRAGMA integrity_check;" 2>&1 | Out-String).Trim()
if ($LASTEXITCODE -ne 0 -or $check -ne 'ok') {
    Write-Fail "备份库完整性校验失败：退出码 $LASTEXITCODE，结果：$check"
}
Write-Host ("  完整性: " + $check)

if ($IncludeObjects) {
    Write-Host ("[3/3] 拷贝对象目录 -> " + $destObj)
    if (Test-Path -LiteralPath $objSrc -PathType Container) {
        Copy-Item -LiteralPath $objSrc -Destination $destObj -Recurse -Force
        $objCount = (Get-ChildItem -LiteralPath $destObj -Recurse -File -ErrorAction SilentlyContinue | Measure-Object).Count
        Write-Host ("  对象文件数: " + $objCount)
    } else {
        Write-Host "  数据目录下没有 objects/，跳过（当前服务可能尚未上传任何对象）。"
    }
} else {
    Write-Host "[3/3] 跳过对象目录（如需恢复文件内容，请加 -IncludeObjects 重跑）"
}

# --- 5. 保留策略：只按目录名（时间戳前缀）排序，删除最旧的 ---
if ($Keep -gt 0) {
    $allBackups = Get-ChildItem -LiteralPath $backupRootFull -Directory -Filter 'backup-*' |
        Sort-Object -Property Name -Descending
    $toRemove = $allBackups | Select-Object -Skip $Keep
    foreach ($old in $toRemove) {
        Write-Host ("[清理] 删除旧备份: " + $old.FullName)
        Remove-Item -LiteralPath $old.FullName -Recurse -Force
    }
}

$dbSize = (Get-Item -LiteralPath $destDb).Length
Write-Host "===== 备份完成 ====="
Write-Host ("备份目录: " + $target)
Write-Host ("数据库大小: " + $dbSize + " 字节")
Write-Host "恢复时把 archivesync.db（及 objects/）拷回数据目录即可，详见 README.md §6。"
exit 0
