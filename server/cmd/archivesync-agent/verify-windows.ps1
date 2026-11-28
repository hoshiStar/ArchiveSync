# ArchiveSync agent - Windows real-machine self check (diagnostic edition).
# Runs against http://127.0.0.1:8080, uses %TEMP%\archivesync-verify as work dir.

$ErrorActionPreference = "Continue"
try { [Console]::OutputEncoding = [Text.Encoding]::UTF8 } catch {}
$BaseUrl = "http://127.0.0.1:8080"
$ExeUrl  = "https://aka.doubaocdn.com/s/qULzYPjvdO"
# 本机 build 目录里的 exe 优先（验证刚编译出来的二进制，而不是 CDN 上的旧包）
$ExeLocal = "E:\project\AI\ArchiveSync\server\build\archivesync-agent.exe"

$Work      = Join-Path $env:TEMP "archivesync-verify"
$Saves     = Join-Path $Work "saves"
$Exe       = Join-Path $Work "archivesync-agent.exe"
$Cfg       = Join-Path $Work "config.json"
$TokenFile = Join-Path $Work "token"
# 设备指纹放在 APPDATA 持久目录（$Work 每次跑完会清空），保证重复跑脚本时
# 服务端复用同一台设备身份，不再堆出一串同名 windows-verify 条目（B3）。
$FpDir     = Join-Path $env:APPDATA "ArchiveSync"
$FpFile    = Join-Path $FpDir "device-fingerprint"

$script:Pass = 0
$script:Fail = 0
$script:Lines = @()

function Say($text) { Write-Host $text; $script:Lines += $text }

function Check($name, $cond, $detail) {
    if ($cond) { $script:Pass++; Say ("PASS  " + $name + "  " + $detail) }
    else { $script:Fail++; Say ("FAIL  " + $name + "  " + $detail) }
}

function ReadToken() {
    if (-not (Test-Path -LiteralPath $TokenFile)) { throw "token file missing: $TokenFile" }
    $t = (Get-Content -LiteralPath $TokenFile -Raw).Trim()
    if ($t.Length -lt 20) { throw "token file too short ($($t.Length)): $TokenFile" }
    return $t
}

function Get-Fingerprint() {
    if (Test-Path -LiteralPath $FpFile) {
        $saved = (Get-Content -LiteralPath $FpFile -Raw).Trim()
        if ($saved.Length -ge 16) { return $saved }
    }
    $fp = [guid]::NewGuid().ToString("N")
    New-Item -ItemType Directory -Path $FpDir -Force | Out-Null
    [IO.File]::WriteAllText($FpFile, $fp, (New-Object System.Text.UTF8Encoding($false)))
    return $fp
}

function Api($method, $path, $bodyObj, $rawBytes) {
    $token = ReadToken
    $headers = @{ Authorization = ("Bearer " + $token) }
    $uri = $BaseUrl + $path
    $lastErr = $null
    for ($i = 0; $i -lt 3; $i++) {
        try {
            if ($method -eq "GET") {
                return Invoke-RestMethod -Method Get -Uri $uri -Headers $headers -TimeoutSec 30
            } elseif ($null -ne $rawBytes) {
                return Invoke-RestMethod -Method $method -Uri $uri -Headers $headers -Body $rawBytes -ContentType "application/octet-stream" -TimeoutSec 60
            } else {
                $json = $bodyObj | ConvertTo-Json -Depth 6 -Compress
                return Invoke-RestMethod -Method $method -Uri $uri -Headers $headers -Body $json -ContentType "application/json" -TimeoutSec 60
            }
        } catch {
            $lastErr = $_
            $status = 0
            if ($null -ne $_.Exception.Response) { $status = [int]$_.Exception.Response.StatusCode.value__ }
            if ($status -ge 400 -and $status -lt 500) { throw }
            Start-Sleep -Seconds (1 + 2 * $i)
        }
    }
    throw $lastErr
}

function PairDevice() {
    if (Test-Path -LiteralPath $TokenFile) { Remove-Item -LiteralPath $TokenFile -Force }
    $req = Invoke-RestMethod -Method Post -Uri ($BaseUrl + "/api/v1/pairing/request") -TimeoutSec 30
    $body = @{
        code             = $req.code
        device_name      = "windows-verify"
        platform         = "windows"
        device_fingerprint = (Get-Fingerprint)
    } | ConvertTo-Json -Compress
    $ver = Invoke-RestMethod -Method Post -Uri ($BaseUrl + "/api/v1/pairing/verify") -Body $body -ContentType "application/json" -TimeoutSec 30
    if ($null -eq $ver.token -or $ver.token.Length -lt 20) { throw "pairing returned no token" }
    [IO.File]::WriteAllText($TokenFile, $ver.token, (New-Object System.Text.UTF8Encoding($false)))
    return $ver.token
}

function WriteConfig($policy, $pauseList) {
    $folder = (Get-Content -LiteralPath (Join-Path $Work "folder_id") -Raw).Trim()
    $config = [ordered]@{
        server    = [ordered]@{ base_url = $BaseUrl; token_file = "token" }
        state_dir = "state"
        defaults  = [ordered]@{ poll_seconds = 1; debounce_seconds = 3; retry_seconds = 5 }
        targets   = @(
            [ordered]@{
                id                  = "win"
                local_path          = $Saves
                remote_folder_id    = $folder
                remote_logical_path = $RemotePath
                mode                = "mirror_dir"
                conflict_policy     = $policy
                pause_when_running  = $pauseList
            }
        )
    }
    [IO.File]::WriteAllText($Cfg, ($config | ConvertTo-Json -Depth 6), (New-Object System.Text.UTF8Encoding($false)))
}

function RunAgent($sub, $argsList, $show) {
    $all = @($sub, "-config", $Cfg) + $argsList
    # 故意在别的工作目录下启动：state_dir 是相对路径，必须按 config 所在目录解析
    Push-Location -LiteralPath $env:USERPROFILE
    try { $out = & $Exe @all 2>&1 | Out-String } finally { Pop-Location }
    if ($show) { Say ("$ " + $sub + " " + ($argsList -join " ")); Say ($out.TrimEnd()) }
    return $out
}

function GetObjects() {
    $folder = (Get-Content -LiteralPath (Join-Path $Work "folder_id") -Raw).Trim()
    $r = Api "GET" ("/api/v1/objects?folder=" + $folder) $null $null
    return ,@($r.objects)
}

function GetVersions($objectId) { return Api "GET" ("/api/v1/objects/" + $objectId + "/versions?limit=50") $null $null }
function VersionCount($objectId) { return @((GetVersions $objectId).versions).Count }

function WaitCurrentChange($objectId, $oldCurrent, $seconds) {
    $sw = [Diagnostics.Stopwatch]::StartNew()
    while ($sw.Elapsed.TotalSeconds -lt $seconds) {
        if ((GetVersions $objectId).current_version_id -ne $oldCurrent) { return $sw.Elapsed.TotalSeconds }
        Start-Sleep -Milliseconds 1000
    }
    return -1
}

function LocalHash($path) { return (Get-FileHash -LiteralPath $path -Algorithm SHA256).Hash.ToLower() }

function ExtUpload($content, $baseVersion, $objectId) {
    $folder = (Get-Content -LiteralPath (Join-Path $Work "folder_id") -Raw).Trim()
    $bytes = [Text.Encoding]::UTF8.GetBytes($content)
    $sha = [Security.Cryptography.SHA256]::Create()
    $hash = ([BitConverter]::ToString($sha.ComputeHash($bytes))).Replace("-", "").ToLower()
    $body = @{
        object_id = $objectId; folder_id = $folder
        logical_path = ($RemotePath + "/slot1.sav"); name = "slot1.sav"
        size = $bytes.Length; content_hash = $hash; base_version_id = $baseVersion
        idempotency_key = ("ext-" + [guid]::NewGuid().ToString("N"))
    }
    $session = Api "POST" "/api/v1/uploads" $body $null
    Api "PUT" ("/api/v1/uploads/" + $session.upload_id + "?offset=" + $session.byte_offset) $null $bytes | Out-Null
    $done = Api "POST" ("/api/v1/uploads/" + $session.upload_id + "/complete") @{} $null
    return $done.object.current_version_id
}

Say "== ArchiveSync agent Windows verification =="
Say ("server: " + $BaseUrl)

if (Test-Path -LiteralPath $Work) { Remove-Item -LiteralPath $Work -Recurse -Force }
New-Item -ItemType Directory -Path $Saves -Force | Out-Null

# 旧版二进制会把相对 state_dir 落到进程 cwd；把历史残留挪开，避免污染断言
$stale = Join-Path $env:USERPROFILE "state"
if (Test-Path -LiteralPath (Join-Path $stale "state.json")) {
    Move-Item -LiteralPath $stale -Destination ($stale + ".stale-" + (Get-Date -Format "HHmmss")) -Force
}

Say "== preparing agent binary =="
try {
    if (Test-Path -LiteralPath $ExeLocal) {
        Copy-Item -LiteralPath $ExeLocal -Destination $Exe -Force
        Check "T0 exe from local build" (Test-Path -LiteralPath $Exe) ((Get-Item -LiteralPath $Exe).Length.ToString() + " bytes")
    } else {
        Invoke-WebRequest -Uri $ExeUrl -OutFile $Exe -TimeoutSec 180
        Check "T0 exe downloaded" (Test-Path -LiteralPath $Exe) ((Get-Item -LiteralPath $Exe).Length.ToString() + " bytes")
    }
} catch {
    Say ("FATAL prepare exe: " + $_.Exception.Message); exit 1
}

Say "== pairing =="
try {
    $tok = PairDevice
    Check "T0 paired" ($tok.Length -ge 20) ("token len=" + $tok.Length)
} catch {
    Say ("FATAL pairing: " + $_.Exception.Message); exit 1
}

$folderId = [guid]::NewGuid().ToString()
$RemotePath = "/GameSaves/WinVerify-" + (Get-Date -Format "MMddHHmmss")
$mk = Api "PUT" ("/api/v1/folders/" + $folderId) @{ logical_path = $RemotePath; name = ("WinVerify-" + (Get-Date -Format "MMddHHmmss")); sync_mode = "sync" } $null
Check "T0 folder created" ($null -ne $mk.folder.id) ("folder=" + $folderId + " " + $RemotePath)
[IO.File]::WriteAllText((Join-Path $Work "folder_id"), $folderId, (New-Object System.Text.UTF8Encoding($false)))

$save = Join-Path $Saves "slot1.sav"
[IO.File]::WriteAllText($save, ("win-save-v1-" + (Get-Date -Format "HHmmss") + "`r`n"), (New-Object System.Text.UTF8Encoding($false)))
WriteConfig "lww" @()

Say "== T1 first upload =="
RunAgent "once" @() $true | Out-Null
$objs = GetObjects
$obj = $null
if ($objs.Count -ge 1) { $obj = $objs[0] }
Check "T1 object created" ($objs.Count -eq 1) ("objects=" + $objs.Count)
if ($null -ne $obj) {
    Check "T1 logical_path" ($obj.logical_path -eq ($RemotePath + "/slot1.sav")) $obj.logical_path
    Check "T1 hash matches local" ($obj.content_hash -eq (LocalHash $save)) ("server=" + $obj.content_hash)
    $objId = $obj.id
    $v1 = $obj.current_version_id
    Say ("object=" + $objId + " v1=" + $v1)
    $stateInCfgDir = Test-Path -LiteralPath (Join-Path $Work "state\state.json")
    $stateInCwd = Test-Path -LiteralPath (Join-Path $env:USERPROFILE "state\state.json")
    Check "T1 state_dir 按配置目录解析" ($stateInCfgDir -and -not $stateInCwd) ("cfgdir=" + $stateInCfgDir + " cwd=" + $stateInCwd)
} else {
    Say "FATAL: no object created, abort"; exit 1
}

Say "== T2 no-change rerun =="
RunAgent "once" @() $false | Out-Null
Check "T2 version count unchanged" ((VersionCount $objId) -eq 1) ("versions=" + (VersionCount $objId))

Say "== T3 modify -> new version =="
[IO.File]::WriteAllText($save, ("win-save-v2-" + (Get-Date -Format "HHmmss") + "-more`r`n"), (New-Object System.Text.UTF8Encoding($false)))
RunAgent "once" @() $true | Out-Null
$vl = GetVersions $objId
Check "T3 two versions" (@($vl.versions).Count -eq 2) ("versions=" + @($vl.versions).Count)
Check "T3 current moved" ($vl.current_version_id -ne $v1) ("current=" + $vl.current_version_id)
Check "T3 server hash current" ((@($vl.versions)[0].content_hash) -eq (LocalHash $save)) (@($vl.versions)[0].content_hash)

Say "== T3 history cli =="
$hist = RunAgent "history" @("-target", "win", "-path", "slot1.sav") $false
Check "T3 history lists v1" ($hist.Contains($v1)) "history contains v1"
Check "T3 history marks current" ($hist.Contains("当前")) "current marker(当前)"

Say "== T4 rollback to v1 =="
$before = VersionCount $objId
RunAgent "rollback" @("-target", "win", "-path", "slot1.sav", "-version", $v1) $true | Out-Null
Check "T4 exit code 0" ($LASTEXITCODE -eq 0) ("exit=" + $LASTEXITCODE)
$v1hash = (@((GetVersions $objId).versions) | Where-Object { $_.id -eq $v1 }).content_hash
Check "T4 local content restored" ((LocalHash $save) -eq $v1hash) ("local=" + (LocalHash $save))
Check "T4 version count unchanged" ((VersionCount $objId) -eq $before) ("versions=" + (VersionCount $objId))

Say "== T4 no rebound =="
RunAgent "once" @() $false | Out-Null
Check "T4 still no new version" ((VersionCount $objId) -eq $before) ("versions=" + (VersionCount $objId))

Say "== T5 unknown version rejected =="
$curBefore = (GetVersions $objId).current_version_id
$hashBefore = LocalHash $save
RunAgent "rollback" @("-target", "win", "-path", "slot1.sav", "-version", "ver_not_exist") $false | Out-Null
Check "T5 non-zero exit" ($LASTEXITCODE -ne 0) ("exit=" + $LASTEXITCODE)
Check "T5 current unchanged" ((GetVersions $objId).current_version_id -eq $curBefore) ("current=" + $curBefore)
Check "T5 local file untouched" ((LocalHash $save) -eq $hashBefore) "local hash unchanged"

Say "== T6 file held open exclusively =="
$beforeCount = VersionCount $objId
$fs = [IO.File]::Open($save, [IO.FileMode]::Open, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None)
$bytes = [Text.Encoding]::UTF8.GetBytes("locked-in-game-write-" + (Get-Date -Format "HHmmss") + "`r`n")
$fs.Write($bytes, 0, $bytes.Length)
$fs.Flush($true)
$out = RunAgent "once" @() $true
Check "T6 no half version while locked" ((VersionCount $objId) -eq $beforeCount) ("versions=" + (VersionCount $objId))
Check "T6 failure is visible" ($out.Contains("FAILED") -or $out.Contains("failed") -or $out.Contains("denied")) "agent reported failure"
$fs.Dispose()
Start-Sleep -Milliseconds 600
RunAgent "once" @() $true | Out-Null
Check "T6 uploads after release" ((VersionCount $objId) -gt $beforeCount) ("versions=" + (VersionCount $objId))
Check "T6 uploaded content is complete" ((@((GetVersions $objId).versions)[0].content_hash) -eq (LocalHash $save)) "hash"

Say "== T7 pause_when_running =="
WriteConfig "lww" @("notepad.exe")
Start-Process notepad.exe
Start-Sleep -Seconds 2
$beforeCount = VersionCount $objId
[IO.File]::WriteAllText($save, ("win-save-v3-" + (Get-Date -Format "HHmmss") + "`r`n"), (New-Object System.Text.UTF8Encoding($false)))
$out = RunAgent "once" @() $true
Check "T7 paused while notepad runs" ((VersionCount $objId) -eq $beforeCount) ("versions=" + (VersionCount $objId))
Check "T7 pause is logged" ($out.Contains("pause_when_running")) "log contains pause_when_running"
Get-Process notepad -ErrorAction SilentlyContinue | Stop-Process -Force
Start-Sleep -Seconds 1
WriteConfig "lww" @()
RunAgent "once" @() $true | Out-Null
Check "T7 uploads after process exit" ((VersionCount $objId) -gt $beforeCount) ("versions=" + (VersionCount $objId))

Say "== T8 temp suffix filtered =="
[IO.File]::WriteAllText((Join-Path $Saves "slot1.sav.tmp"), "in-progress", (New-Object System.Text.UTF8Encoding($false)))
RunAgent "once" @() $false | Out-Null
$objs = GetObjects
$hasTmp = $false
foreach ($o in $objs) { if ($o.name -eq "slot1.sav.tmp") { $hasTmp = $true } }
Check "T8 no object for .tmp" (-not $hasTmp) ("objects=" + $objs.Count)

Say "== T9 external write then lww =="
$cur = (GetVersions $objId).current_version_id
$ext = ExtUpload ("external-v4-" + (Get-Date -Format "HHmmss") + "`r`n") $cur $objId
Check "T9 external version accepted" ($ext -ne $cur) ("external=" + $ext)
[IO.File]::WriteAllText($save, ("win-save-v5-" + (Get-Date -Format "HHmmss") + "`r`n"), (New-Object System.Text.UTF8Encoding($false)))
RunAgent "once" @() $true | Out-Null
$vl = GetVersions $objId
Check "T9 lww retry uploaded" ($vl.current_version_id -ne $ext) ("current=" + $vl.current_version_id)
$stillThere = @(@($vl.versions) | Where-Object { $_.id -eq $ext }).Count
Check "T9 external version kept in history" ($stillThere -eq 1) "history keeps external version"

Say "== T10 resident run =="
$oldCur = (GetVersions $objId).current_version_id
$log = Join-Path $Work "run.log"
$proc = Start-Process -FilePath $Exe -ArgumentList @("run", "-config", $Cfg) -WorkingDirectory $env:USERPROFILE -RedirectStandardOutput $log -RedirectStandardError (Join-Path $Work "run.err") -NoNewWindow -PassThru
Start-Sleep -Seconds 2
[IO.File]::WriteAllText($save, ("win-save-daemon-" + (Get-Date -Format "HHmmss") + "`r`n"), (New-Object System.Text.UTF8Encoding($false)))
$secs = WaitCurrentChange $objId $oldCur 25
Check "T10 daemon uploaded" ($secs -ge 0) ("latency=" + [math]::Round($secs, 1) + "s")
Stop-Process -Id $proc.Id -Force -ErrorAction SilentlyContinue
Say ("--- run.log ---")
Say ((Get-Content -LiteralPath $log -Tail 12 -ErrorAction SilentlyContinue) -join "`n")

Say ""
Say ("RESULT: " + $script:Pass + " passed, " + $script:Fail + " failed")
$script:Lines | Set-Content (Join-Path $Work "result.txt") -Encoding UTF8
Say ("artifacts: " + $Work)
if ($script:Fail -gt 0) { exit 1 } else { exit 0 }
