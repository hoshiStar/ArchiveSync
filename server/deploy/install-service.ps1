<#
.SYNOPSIS
    把 ArchiveSync 服务端注册成 Windows 服务（或计划任务），并做查询 / 启动 / 停止 / 卸载。

.DESCRIPTION
    两种托管方式，按当前权限选：

      -Mode sc       标准做法，用系统自带的 sc.exe 注册成真正的 Windows 服务。
                     需要「以管理员身份运行」的 PowerShell，否则 sc create 会失败并
                     返回 Access is denied（错误码 5）。开机即启动，不等人登录。

      -Mode schtasks 用系统自带的 schtasks.exe 注册计划任务，作为非提权兜底。
                     用 -Trigger 选触发方式：
                       onlogon  登录时启动。实测非提权会被拒绝（错误: 拒绝访问），
                                实际上也要管理员权限；
                       daily    每天定时启动。非提权可用（实测通过），但不是「登录即起」，
                                且崩溃后要等到下一个触发点才会重新拉起。

    一句话选法：有管理员权限就用 -Mode sc；没有就用 -Mode schtasks -Trigger daily。

    为什么程序必须自己实现服务协议（不能靠脚本补救）：
      sc.exe 只能托管实现了服务协议的进程（进程启动后要主动调用
      StartServiceCtrlDispatcher 向 SCM 报到）。普通控制台程序被 SCM 拉起后不报到，
      SCM 等 30 秒判失败并报「错误 1053: 服务没有及时响应启动或控制请求」。
      本仓库的 server/cmd/archivesync/service_windows.go 已经补上了这段协议，
      所以 sc 模式能真正跑起来。若换成没有服务协议的第三方 exe，sc 模式必然 1053。

    为什么绝对不能把日志用 cmd /c 包一层重定向：
      程序判断「自己是不是被 SCM 拉起的」靠的是父进程是不是 services.exe。
      一旦外面套了 cmd.exe，父进程变成 cmd.exe，程序会认为自己是前台运行，
      于是不向 SCM 报到 → 又是 1053。所以日志必须走程序自己的 -log-file 参数，
      命令行里不能出现 cmd /c。

    为什么需要这个脚本而不是一行 sc create：
      SCM 拉起进程时的工作目录是 C:\Windows\System32，不是程序所在目录。所以
      -data-dir 与 -config 必须写绝对路径，否则数据库会落在 System32 下面。
      脚本内部一律把路径转成绝对路径再拼命令行。

    关于日志：
      SCM 不捕获被托管进程的 stdout/stderr，Go 服务自己的启动日志在服务模式下看不到。
      给 -LogFile 时脚本把它作为 -log-file 参数传给程序（程序内部同时写 stderr 和文件）；
      不给就交给 Caddy 的访问日志 + 手动前台运行排查。用 -Action binpath 可以打印出
      真正注册的命令行，先自己跑一遍确认没问题再装。

.EXAMPLE
    # 先看会注册成什么（不需要管理员，建议每次都先看）
    .\install-service.ps1 -Action binpath

.EXAMPLE
    # 管理员 PowerShell 里正式注册 + 启动 + 验证
    .\install-service.ps1 -Action install
    .\install-service.ps1 -Action status

.EXAMPLE
    # 没有管理员权限时用计划任务兜底
    .\install-service.ps1 -Mode schtasks -Action install

.EXAMPLE
    # 卸载（两种模式都要能把现场清干净）
    .\install-service.ps1 -Action uninstall
    .\install-service.ps1 -Mode schtasks -Action uninstall
#>
[CmdletBinding()]
param(
    [ValidateSet('install', 'uninstall', 'start', 'stop', 'status', 'binpath')]
    [string]$Action = 'status',

    [ValidateSet('sc', 'schtasks')]
    [string]$Mode = 'sc',

    # 仅 -Mode schtasks 使用：onlogon 需要管理员；daily 非提权可用
    [ValidateSet('onlogon', 'daily')]
    [string]$Trigger = 'onlogon',

    # 仅 -Mode schtasks -Trigger daily 使用：每天几点拉起（24 小时制 HH:mm）
    [ValidatePattern('^([01]\d|2[0-3]):[0-5]\d$')]
    [string]$DailyStartTime = '08:00',

    # 服务名 / 计划任务名，两者共用
    [string]$ServiceName = 'ArchiveSync',

    # 服务程序路径
    [string]$ExePath = 'C:\ArchiveSync\archivesync.exe',

    # 数据目录（数据库与对象存储都放这里），必须可写
    [string]$DataDir = 'C:\ArchiveSync\data',

    # 配置文件路径。文件不存在时程序用默认值与环境变量，不会报错
    [string]$ConfigFile = 'C:\ArchiveSync\archivesync.json',

    # 监听地址。只监听回环，对外由 Caddy 终结 HTTPS 后反代过来
    [string]$ListenAddr = '127.0.0.1:8080',

    # 可选：把服务进程的 stdout/stderr 重定向到这个文件。不给则不重定向
    [string]$LogFile = '',

    # 健康检查地址，-Action status 用它确认服务真的能应答
    [string]$HealthUrl = 'http://127.0.0.1:8080/healthz'
)

$ErrorActionPreference = 'Stop'

# ─────────────────────────────────────────────────────────────────────────────
# 小工具
# ─────────────────────────────────────────────────────────────────────────────

function Test-IsElevated {
    $id = [Security.Principal.WindowsIdentity]::GetCurrent()
    $principal = New-Object Security.Principal.WindowsPrincipal($id)
    return $principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

function Resolve-AbsolutePath {
    param([string]$Path, [string]$What)

    if ([string]::IsNullOrWhiteSpace($Path)) {
        throw "$What 不能为空"
    }
    # 只用 [System.IO.Path]::GetFullPath 会按当前工作目录解析，这里显式要求绝对路径，
    # 免得在不同目录下执行脚本得到不同的服务配置。
    if (-not [System.IO.Path]::IsPathRooted($Path)) {
        throw "$What 必须是绝对路径（当前值: $Path）。SCM 拉起进程时的工作目录是 C:\Windows\System32，相对路径会指错地方。"
    }
    return [System.IO.Path]::GetFullPath($Path)
}

function Get-ScExe {
    $p = Join-Path $env:SystemRoot 'System32\sc.exe'
    if (-not (Test-Path -LiteralPath $p)) {
        throw "找不到 sc.exe（期望位置: $p）"
    }
    return $p
}

function Get-SchtasksExe {
    $p = Join-Path $env:SystemRoot 'System32\schtasks.exe'
    if (-not (Test-Path -LiteralPath $p)) {
        throw "找不到 schtasks.exe（期望位置: $p）"
    }
    return $p
}

# 调 sc.exe / schtasks.exe。为什么不用 `& sc.exe create $name binPath= $binPath`：
# PowerShell 5.1 把变量参数传给原生 exe 时会按空格重新切分，内嵌引号会被吞掉，
# 含空格的路径会在空格处断成两截（实测 argv 变成 "C:\Program" + "Files\..."）。
# 所以这里把整条命令行作为原始字符串交给 CreateProcess，由 sc.exe 自己去解析。
function Invoke-NativeRaw {
    param(
        [string]$FilePath,
        [string]$RawArguments
    )

    $psi = New-Object System.Diagnostics.ProcessStartInfo
    $psi.FileName = $FilePath
    $psi.Arguments = $RawArguments
    $psi.UseShellExecute = $false
    $psi.RedirectStandardOutput = $true
    $psi.RedirectStandardError = $true
    $psi.CreateNoWindow = $true

    $proc = [System.Diagnostics.Process]::Start($psi)
    $stdout = $proc.StandardOutput.ReadToEnd()
    $stderr = $proc.StandardError.ReadToEnd()
    $proc.WaitForExit()

    return [pscustomobject]@{
        ExitCode = $proc.ExitCode
        StdOut   = $stdout
        StdErr   = $stderr
    }
}

# 把一段命令行里的双引号转义成 \" ，这样它能作为单个 argv 元素穿过 CRT 解析器，
# 到达 sc.exe 时引号还在（sc.exe 会把 binPath= 后面的参数用空格拼回一条命令行）。
function ConvertTo-ScQuotedValue {
    param([string]$CommandLine)
    return $CommandLine -replace '"', '\"'
}

# ─────────────────────────────────────────────────────────────────────────────
# 组装要注册的命令行
# ─────────────────────────────────────────────────────────────────────────────

function Get-ServiceCommandLine {
    $exe = Resolve-AbsolutePath $ExePath 'ExePath'
    $data = Resolve-AbsolutePath $DataDir 'DataDir'
    $conf = Resolve-AbsolutePath $ConfigFile 'ConfigFile'

    if (-not (Test-Path -LiteralPath $exe)) {
        throw "找不到服务程序: $exe 。先跑 go build -o `"$exe`" ./cmd/archivesync"
    }

    # 参数顺序固定，便于人工复读。全部路径加引号，容忍空格与中文目录。
    $inner = '"{0}" -listen {1} -data-dir "{2}" -config "{3}"' -f $exe, $ListenAddr, $data, $conf

    if ([string]::IsNullOrWhiteSpace($LogFile)) {
        return $inner
    }

    $log = Resolve-AbsolutePath $LogFile 'LogFile'
    $logDir = Split-Path -Parent $log
    if (-not (Test-Path -LiteralPath $logDir)) {
        New-Item -ItemType Directory -Path $logDir -Force | Out-Null
    }

    # 日志必须由程序自己写（-log-file），不能用 cmd /c 重定向。
    # 原因：程序靠「父进程是不是 services.exe」判断自己是不是服务模式，
    # 外面套一层 cmd.exe 会让它误判成前台模式、不向 SCM 报到，结果又是 1053。
    return '{0} -log-file "{1}"' -f $inner, $log
}

function Show-BinPath {
    $cmd = Get-ServiceCommandLine
    $data = Resolve-AbsolutePath $DataDir 'DataDir'
    $conf = Resolve-AbsolutePath $ConfigFile 'ConfigFile'

    Write-Output "模式        : $Mode"
    Write-Output "服务名      : $ServiceName"
    Write-Output "注册命令行  : $cmd"
    Write-Output "工作目录    : 由 SCM 决定（C:\Windows\System32），所以上面的 -data-dir / -config 都是绝对路径"
    Write-Output "数据目录    : $data"
    Write-Output "配置文件    : $conf"
    if ([string]::IsNullOrWhiteSpace($LogFile)) {
        Write-Output "进程日志    : 未指定 -log-file（SCM 不捕获 stdout/stderr）。要看启动日志请前台跑一次同样的命令行"
    } else {
        Write-Output ("进程日志    : " + (Resolve-AbsolutePath $LogFile 'LogFile'))
    }

    if ($Mode -eq 'sc') {
        $raw = 'create {0} binPath= {1} start= auto DisplayName= "ArchiveSync 私有同步服务"' -f `
            $ServiceName, (ConvertTo-ScQuotedValue $cmd)
        Write-Output "等价 sc 命令: sc.exe $raw"
        Write-Output '（sc create / sc delete 需要管理员 PowerShell；本脚本只做静态展示）'
    } elseif ($Mode -eq 'schtasks') {
        if ($Trigger -eq 'daily') {
            Write-Output ("等价 schtasks: schtasks.exe /Create /TN {0} /TR `"{1}`" /SC DAILY /ST {2} /F" -f `
                $ServiceName, $cmd, $DailyStartTime)
            Write-Output '（/SC DAILY 非提权可用，已实测）'
        } else {
            Write-Output ("等价 schtasks: schtasks.exe /Create /TN {0} /TR `"{1}`" /SC ONLOGON /F" -f $ServiceName, $cmd)
            Write-Output '（/SC ONLOGON 实测非提权被拒绝：错误: 拒绝访问；需要管理员，或改用 -Trigger daily）'
        }
    } else {
        if ($Trigger -eq 'daily') {
            Write-Output ("等价 schtasks: schtasks.exe /Create /TN {0} /TR `"{1}`" /SC DAILY /ST {2} /F" -f `
                $ServiceName, $cmd, $DailyStartTime)
            Write-Output '（/SC DAILY 非提权可用，已实测）'
        } else {
            Write-Output ("等价 schtasks: schtasks.exe /Create /TN {0} /TR `"{1}`" /SC ONLOGON /F" -f $ServiceName, $cmd)
            Write-Output '（/SC ONLOGON 实测非提权被拒绝：错误: 拒绝访问；需要管理员，或改用 -Trigger daily）'
        }
    }
}

# ─────────────────────────────────────────────────────────────────────────────
# sc 模式
# ─────────────────────────────────────────────────────────────────────────────

function Invoke-Sc {
    param([string]$RawArguments)
    return Invoke-NativeRaw -FilePath (Get-ScExe) -RawArguments $RawArguments
}

function Get-ScState {
    $r = Invoke-Sc ('query {0}' -f $ServiceName)
    if ($r.ExitCode -ne 0) {
        # 1060 = ERROR_SERVICE_DOES_NOT_EXIST
        return [pscustomobject]@{ Installed = $false; State = 'NotInstalled'; Raw = $r.StdOut + $r.StdErr }
    }
    $state = 'Unknown'
    if ($r.StdOut -match 'STATE\s*:\s*\d+\s+(\w+)') {
        $state = $Matches[1]
    }
    return [pscustomobject]@{ Installed = $true; State = $state; Raw = $r.StdOut + $r.StdErr }
}

function Install-Sc {
    if (-not (Test-IsElevated)) {
        Write-Output '失败：sc 模式需要管理员权限。'
        Write-Output '  当前 PowerShell 不是以管理员身份运行的，sc.exe create 会被拒绝'
        Write-Output '  （实测报 [SC] OpenSCManager FAILED 5: Access is denied.，退出码 5）。'
        Write-Output '  两个选择：'
        Write-Output '    1. 右键 PowerShell → 以管理员身份运行，再执行同一条命令；'
        Write-Output ('    2. 不改权限，改用计划任务兜底：.\install-service.ps1 -Mode schtasks -Action install')
        $script:ExitCode = 5
        return
    }

    $existing = Get-ScState
    if ($existing.Installed) {
        Write-Output "服务 $ServiceName 已存在（状态 $($existing.State)），先卸载再装，避免参数不一致。"
        $script:ExitCode = 1
        return
    }

    $cmd = Get-ServiceCommandLine
    $raw = 'create {0} binPath= {1} start= auto DisplayName= "ArchiveSync 私有同步服务"' -f `
        $ServiceName, (ConvertTo-ScQuotedValue $cmd)
    Write-Output "执行: sc.exe $raw"

    $r = Invoke-Sc $raw
    Write-Output $r.StdOut.TrimEnd()
    if ($r.StdErr.Trim().Length -gt 0) { Write-Output $r.StdErr.TrimEnd() }
    if ($r.ExitCode -ne 0) {
        Write-Output "sc create 失败，退出码 $($r.ExitCode)"
        $script:ExitCode = $r.ExitCode
        return
    }

    # sc create 默认失败恢复动作是「不动作」，进程崩了就永远躺着，这里补上自动重启。
    # 需要管理员权限，与 create 一起在同一个分支里做。
    $failRaw = 'failure {0} reset= 86400 actions= restart/5000/restart/10000/restart/30000' -f $ServiceName
    $fr = Invoke-Sc $failRaw
    Write-Output "配置失败自动重启: 退出码 $($fr.ExitCode)"

    Write-Output '注册完成。接着执行: .\install-service.ps1 -Action start'
    $script:ExitCode = 0
    return
}

function Start-ScService {
    $r = Invoke-Sc ('start {0}' -f $ServiceName)
    Write-Output $r.StdOut.TrimEnd()
    if ($r.StdErr.Trim().Length -gt 0) { Write-Output $r.StdErr.TrimEnd() }
    $script:ExitCode = $r.ExitCode
    return
}

function Stop-ScService {
    $r = Invoke-Sc ('stop {0}' -f $ServiceName)
    Write-Output $r.StdOut.TrimEnd()
    if ($r.StdErr.Trim().Length -gt 0) { Write-Output $r.StdErr.TrimEnd() }
    $script:ExitCode = $r.ExitCode
    return
}

function Uninstall-Sc {
    if (-not (Test-IsElevated)) {
        Write-Output '失败：sc 模式卸载需要管理员权限（sc delete 同样要 Administration）。'
        Write-Output '  改用管理员 PowerShell 再执行一次。'
        $script:ExitCode = 5
        return
    }
    $r = Invoke-Sc ('delete {0}' -f $ServiceName)
    Write-Output $r.StdOut.TrimEnd()
    if ($r.StdErr.Trim().Length -gt 0) { Write-Output $r.StdErr.TrimEnd() }
    if ($r.ExitCode -ne 0) { return $r.ExitCode }

    # SCM 标记删除后进程可能还要几秒才真正退出，轮询确认现场干净
    for ($i = 0; $i -lt 10; $i++) {
        Start-Sleep -Milliseconds 500
        if (-not (Get-ScState).Installed) {
            Write-Output "确认服务 $ServiceName 已移除。"
            $script:ExitCode = 0
            return
        }
    }
    Write-Output '警告：sc delete 已返回成功，但服务仍未消失，请稍后用 sc query 复查。'
    $script:ExitCode = 0
    return
}

# ─────────────────────────────────────────────────────────────────────────────
# schtasks 模式（非提权兜底）
# ─────────────────────────────────────────────────────────────────────────────

function Invoke-Schtasks {
    param([string]$RawArguments)
    return Invoke-NativeRaw -FilePath (Get-SchtasksExe) -RawArguments $RawArguments
}

function Get-TaskState {
    $r = Invoke-Schtasks ('/Query /TN {0} /FO LIST' -f $ServiceName)
    if ($r.ExitCode -ne 0) {
        return [pscustomobject]@{ Installed = $false; State = 'NotInstalled'; Raw = $r.StdOut + $r.StdErr }
    }
    $state = 'Ready'
    if ($r.StdOut -match 'Status:\s*(\S+)') { $state = $Matches[1] }
    elseif ($r.StdOut -match '状态:\s*(\S+)') { $state = $Matches[1] }
    return [pscustomobject]@{ Installed = $true; State = $state; Raw = $r.StdOut }
}

function Install-Task {
    $cmd = Get-ServiceCommandLine

    if ($Trigger -eq 'daily') {
        $raw = '/Create /TN {0} /TR "{1}" /SC DAILY /ST {2} /F' -f $ServiceName, (ConvertTo-ScQuotedValue $cmd), $DailyStartTime
        $note = "注册完成。每天 $DailyStartTime 自动拉起一次（/SC DAILY 非提权可用，已实测）。"
        $note2 = '注意：这不是「登录即启动」，也不是「开机即启动」，崩溃后要等到下一个触发点才会重新拉起。要在登录时启动，用管理员权限跑 -Trigger onlogon。'
    } else {
        $raw = '/Create /TN {0} /TR "{1}" /SC ONLOGON /F' -f $ServiceName, (ConvertTo-ScQuotedValue $cmd)
        $note = '注册完成。这个任务在用户登录时启动。'
        $note2 = '若上面报「错误: 拒绝访问」，说明当前不是管理员：改用 -Trigger daily。'
    }

    Write-Output "执行: schtasks.exe $raw"
    $r = Invoke-Schtasks $raw
    Write-Output $r.StdOut.TrimEnd()
    if ($r.StdErr.Trim().Length -gt 0) { Write-Output $r.StdErr.TrimEnd() }
    if ($r.ExitCode -ne 0) {
        Write-Output "schtasks create 失败，退出码 $($r.ExitCode)"
        Write-Output '  实测：/SC ONLOGON 与 /SC ONSTART 在非提权下会被拒绝（错误: 拒绝访问，退出码 1），'
        Write-Output '        /SC ONCE 与 /SC DAILY 非提权可以成功（已实测建/查/删闭环无残留）。'
        Write-Output '  可选：-Trigger daily（非提权定时拉起），或用管理员 PowerShell 跑 -Trigger onlogon。'
        $script:ExitCode = $r.ExitCode
        return
    }
    Write-Output $note
    Write-Output $note2
    $script:ExitCode = 0
    return
}

function Start-TaskService {
    $r = Invoke-Schtasks ('/Run /TN {0}' -f $ServiceName)
    Write-Output $r.StdOut.TrimEnd()
    if ($r.StdErr.Trim().Length -gt 0) { Write-Output $r.StdErr.TrimEnd() }
    $script:ExitCode = $r.ExitCode
    return
}

function Stop-TaskService {
    $r = Invoke-Schtasks ('/End /TN {0}' -f $ServiceName)
    Write-Output $r.StdOut.TrimEnd()
    if ($r.StdErr.Trim().Length -gt 0) { Write-Output $r.StdErr.TrimEnd() }
    $script:ExitCode = $r.ExitCode
    return
}

function Uninstall-Task {
    $r = Invoke-Schtasks ('/Delete /TN {0} /F' -f $ServiceName)
    Write-Output $r.StdOut.TrimEnd()
    if ($r.StdErr.Trim().Length -gt 0) { Write-Output $r.StdErr.TrimEnd() }
    if ($r.ExitCode -ne 0) { return $r.ExitCode }

    $left = Get-TaskState
    if ($left.Installed) {
        Write-Output '警告：计划任务仍存在，请手动复查。'
        $script:ExitCode = 1
        return
    }
    Write-Output "确认计划任务 $ServiceName 已移除。"
    $script:ExitCode = 0
    return
}

# ─────────────────────────────────────────────────────────────────────────────
# 状态查询（两种模式共用）
# ─────────────────────────────────────────────────────────────────────────────

function Show-Status {
    if ($Mode -eq 'sc') {
        $st = Get-ScState
        Write-Output "查询方式: sc.exe query $ServiceName"
        Write-Output $st.Raw.TrimEnd()
        if (-not $st.Installed) {
            Write-Output ''
            Write-Output "服务未安装。安装需要管理员 PowerShell：.\install-service.ps1 -Action install"
        } else {
            Write-Output "服务状态: $($st.State)"
        }
    } elseif ($Mode -eq 'schtasks') {
        $st = Get-TaskState
        Write-Output "查询方式: schtasks.exe /Query /TN $ServiceName"
        Write-Output $st.Raw.TrimEnd()
        if (-not $st.Installed) {
            Write-Output ''
            Write-Output "计划任务不存在。安装：.\install-service.ps1 -Mode schtasks -Trigger daily -Action install"
        } else {
            Write-Output "计划任务状态: $($st.State)"
        }
    } else {
        $st = Get-TaskState
        Write-Output "查询方式: schtasks.exe /Query /TN $ServiceName"
        Write-Output $st.Raw.TrimEnd()
        if (-not $st.Installed) {
            Write-Output ''
            Write-Output "计划任务不存在。安装：.\install-service.ps1 -Mode schtasks -Trigger daily -Action install"
        } else {
            Write-Output "计划任务状态: $($st.State)"
        }
    }

    # 不管有没有托管成功，健康检查都能独立说明「服务到底通不通」，两者要分开看。
    Write-Output ''
    Write-Output "健康检查: $HealthUrl"
    try {
        $resp = Invoke-WebRequest -Uri $HealthUrl -UseBasicParsing -TimeoutSec 5
        Write-Output ("  HTTP {0}" -f [int]$resp.StatusCode)
        Write-Output ("  " + $resp.Content)
    } catch {
        Write-Output ("  失败: " + $_.Exception.Message)
        Write-Output '  如果服务显示 RUNNING 但仍连不上，先确认监听地址是否与 -ListenAddr 一致。'
    }
    $script:ExitCode = 0
    return
}

# ─────────────────────────────────────────────────────────────────────────────
# 主流程
#
# 注意：这里不能用 exit (SomeFunction)。PowerShell 会把函数往管道里写的所有字符串
# 当作返回值捕获，于是控制台一行都不显示、退出码也变成 0（实测踩过）。
# 所以各步骤只负责把内容打到控制台，退出码统一放进 $script:ExitCode。
# ─────────────────────────────────────────────────────────────────────────────

$script:ExitCode = 0

try {
    switch ($Action) {
        'binpath' {
            Show-BinPath
        }
        'status' {
            Show-Status
        }
        'install' {
            if ($Mode -eq 'sc') { Install-Sc } else { Install-Task }
        }
        'uninstall' {
            if ($Mode -eq 'sc') { Uninstall-Sc } else { Uninstall-Task }
        }
        'start' {
            if ($Mode -eq 'sc') { Start-ScService } else { Start-TaskService }
        }
        'stop' {
            if ($Mode -eq 'sc') { Stop-ScService } else { Stop-TaskService }
        }
    }
} catch {
    Write-Output ("脚本出错: " + $_.Exception.Message)
    $script:ExitCode = 1
}

exit $script:ExitCode
