# ArchiveSync agent - Windows real-machine self check.
#
# Usage (on the Windows host running ArchiveSync server):
#   powershell -ExecutionPolicy Bypass -File .\verify-windows.ps1
#
# It downloads archivesync-agent.exe, pairs a device against http://127.0.0.1:8080,
# then exercises upload / history / rollback / conflict / file-lock / pause / daemon.
# Output is ASCII on purpose (PowerShell 5.1 reads non-BOM scripts as ANSI).

$ErrorActionPreference = "Continue"
$BaseUrl = "http://127.0.0.1:8080"
$ExeUrl  = "https://aka.doubaocdn.com/s/GjBEEMHYZZ"

$Work   = Join-Path $env:TEMP "archivesync-verify"
$Saves  = Join-Path $Work "saves"
$Exe    = Join-Path $Work "archivesync-agent.exe"
$Cfg    = Join-Path $Work "config.json"
$TokenFile = Join-Path $Work "token"

$script:Pass = 0
$script:Fail = 0
$script:Lines = @()

function Say($text) {
    Write-Host $text
    $script:Lines += $text
}

function Check($name, $cond, $detail) {
    if ($cond) {
        $script:Pass++
        Say ("PASS  " + $name + "  " + $detail)
    } else {
        $script:Fail++
        Say ("FAIL  " + $name + "  " + $detail)
    }
}

function Api($method, $path, $bodyObj, $rawBytes) {
    $headers = @{ Authorization = "Bearer " + (Get-Content $TokenFile -Raw).Trim() }
    $uri = $BaseUrl + $path
    $lastErr = $null
    for ($i = 0; $i -lt 3; $i++) {
        try {
            if ($method -eq "GET") {
                return Invoke-RestMethod -Method Get -Uri $uri -Headers $headers -TimeoutSec 30
            } elseif ($rawBytes -ne $null) {
                return Invoke-RestMethod -Method $method -Uri $uri -Headers $headers -Body $rawBytes -ContentType "application/octet-stream" -TimeoutSec 60
            } else {
                $json = $bodyObj | ConvertTo-Json -Depth 6 -Compress
                return Invoke-RestMethod -Method $method -Uri $uri -Headers $headers -Body $json -ContentType "application/json" -TimeoutSec 60
            }
        } catch {
            $lastErr = $_
            $status = 0
            if ($_.Exception.Response -ne $null) { $status = [int]$_.Exception.Response.StatusCode.value__ }
            if ($status -ge 400 -and $status -lt 500) { throw }
            Start-Sleep -Seconds (1 + 2 * $i)
        }
    }
    throw $lastErr
}

function PairDevice() {
    $req = Invoke-RestMethod -Method Post -Uri ($BaseUrl + "/api/v1/pairing/request") -TimeoutSec 30
    $body = @{ code = $req.code; device_name = "windows-verify"; platform = "windows" } | ConvertTo-Json -Compress
    $ver = Invoke-RestMethod -Method Post -Uri ($BaseUrl + "/api/v1/pairing/verify") -Body $body -ContentType "application/json" -TimeoutSec 30
    [IO.File]::WriteAllText($TokenFile, $ver.token, (New-Object System.Text.UTF8Encoding($false)))
}

function WriteConfig($policy, $pauseList) {
    $cfg = [ordered]@{
        server     = [ordered]@{ base_url = $BaseUrl; token_file = "token" }
        state_dir  = "state"
        defaults   = [ordered]@{ poll_seconds = 1; debounce_seconds = 3; retry_seconds = 5 }
        targets    = @(
            [ordered]@{
                id                  = "win"
                local_path          = $Saves
                remote_folder_id    = (Get-Content (Join-Path $Work "folder_id") -Raw).Trim()
                remote_logical_path = "/GameSaves/WinVerify"
                mode                = "mirror_dir"
                conflict_policy     = $policy
                pause_when_running  = $pauseList
            }
        )
    }
    [IO.File]::WriteAllText($Cfg, ($cfg | ConvertTo-Json -Depth 6), (New-Object System.Text.UTF8Encoding($false)))
}

function RunAgent($sub, $argsList) {
    $all = @($sub, "-config", $Cfg) + $argsList
    $out = & $Exe @all 2>&1 | Out-String
    return $out
}

function GetObjects() {
    $folder = (Get-Content (Join-Path $Work "folder_id") -Raw).Trim()
    $r = Api "GET" ("/api/v1/objects?folder=" + $folder) $null $null
    return @($r.objects)
}

function GetVersions($objectId) {
    $r = Api "GET" ("/api/v1/objects/" + $objectId + "/versions?limit=50") $null $null
    return $r
}

function VersionCount($objectId) {
    return @((GetVersions $objectId).versions).Count
}

function WaitVersionCount($objectId, $min, $seconds) {
    $sw = [Diagnostics.Stopwatch]::StartNew()
    while ($sw.Elapsed.TotalSeconds -lt $seconds) {
        if ((VersionCount $objectId) -ge $min) { return $sw.Elapsed.TotalSeconds }
        Start-Sleep -Milliseconds 1000
    }
    return -1
}

function LocalHash($path) {
    return (Get-FileHash -Path $path -Algorithm SHA256).Hash.ToLower()
}

function ExtUpload($content, $baseVersion, $objectId) {
    $folder = (Get-Content (Join-Path $Work "folder_id") -Raw).Trim()
    $bytes = [Text.Encoding]::UTF8.GetBytes($content)
    $sha = [Security.Cryptography.SHA256]::Create()
    $hashBytes = $sha.ComputeHash($bytes)
    $hash = ([BitConverter]::ToString($hashBytes)).Replace("-", "").ToLower()

    $body = @{
        object_id = $objectId; folder_id = $folder
        logical_path = "/GameSaves/WinVerify/slot1.sav"; name = "slot1.sav"
        size = $bytes.Length; content_hash = $hash; base_version_id = $baseVersion
        idempotency_key = ("ext-" + [guid]::NewGuid().ToString("N"))
    }
    $session = Api "POST" "/api/v1/uploads" $body $null
    Api "PUT" ("/api/v1/uploads/" + $session.upload_id + "?offset=" + $session.byte_offset) $null $bytes | Out-Null
    $done = Api "POST" ("/api/v1/uploads/" + $session.upload_id + "/complete") @{} $null
    return $done.object.current_version_id
}

# ---------------------------------------------------------------- setup
Say "== ArchiveSync agent Windows verification =="
Say ("server: " + $BaseUrl)

if (Test-Path $Work) { Remove-Item $Work -Recurse -Force }
New-Item -ItemType Directory -Path $Saves -Force | Out-Null

Say "== downloading agent =="
Invoke-WebRequest -Uri $ExeUrl -OutFile $Exe -TimeoutSec 120
Check "T0 exe downloaded" (Test-Path $Exe) ((Get-Item $Exe).Length.ToString() + " bytes")

Say "== pairing =="
PairDevice
Check "T0 paired" (Test-Path $TokenFile) "device windows-verify"

$folderId = [guid]::NewGuid().ToString()
[IO.File]::WriteAllText((Join-Path $Work "folder_id"), $folderId, (New-Object System.Text.UTF8Encoding($false)))

$save = Join-Path $Saves "slot1.sav"
[IO.File]::WriteAllText($save, ("win-save-v1-" + (Get-Date -Format "HHmmss") + "`r`n"), (New-Object System.Text.UTF8Encoding($false)))
WriteConfig "lww" @()

# ---------------------------------------------------------------- T1 first upload
Say "== T1 first upload =="
$out = RunAgent "once" @()
$objs = GetObjects
$obj = $null
if ($objs.Count -ge 1) { $obj = $objs[0] }
Check "T1 object created" ($objs.Count -eq 1) ("objects=" + $objs.Count)
Check "T1 logical_path" ($obj.logical_path -eq "/GameSaves/WinVerify/slot1.sav") $obj.logical_path
Check "T1 hash matches local" ($obj.content_hash -eq (LocalHash $save)) ("server=" + $obj.content_hash)
$objId = $obj.id
$v1 = $obj.current_version_id
Say ("object=" + $objId + " v1=" + $v1)

# ---------------------------------------------------------------- T2 idempotent
Say "== T2 no-change rerun =="
RunAgent "once" @() | Out-Null
Check "T2 version count unchanged" ((VersionCount $objId) -eq 1) ("versions=" + (VersionCount $objId))

# ---------------------------------------------------------------- T3 second version
Say "== T3 modify -> new version =="
[IO.File]::WriteAllText($save, ("win-save-v2-" + (Get-Date -Format "HHmmss") + "-more`r`n"), (New-Object System.Text.UTF8Encoding($false)))
$out = RunAgent "once" @()
$vl = GetVersions $objId
Check "T3 two versions" (@($vl.versions).Count -eq 2) ("versions=" + @($vl.versions).Count)
Check "T3 current moved" ($vl.current_version_id -ne $v1) ("current=" + $vl.current_version_id)
Check "T3 server hash current" (((@($vl.versions)[0]).content_hash) -eq (LocalHash $save)) (@($vl.versions)[0]).content_hash

Say "== T3 history cli =="
$hist = RunAgent "history" @("-target", "win", "-path", "slot1.sav")
Check "T3 history lists v1" ($hist.Contains($v1)) "history contains v1"
Check "T3 history marks current" ($hist.Contains([char]0x2190) -or $hist.Contains("current")) "current marker"

# ---------------------------------------------------------------- T4 rollback
Say "== T4 rollback to v1 =="
$before = VersionCount $objId
$out = RunAgent "rollback" @("-target", "win", "-path", "slot1.sav", "-version", $v1)
Check "T4 exit code 0" ($LASTEXITCODE -eq 0) ("exit=" + $LASTEXITCODE)
Check "T4 local content restored" ((LocalHash $save) -eq (((GetVersions $objId).versions | Where-Object { $_.id -eq $v1 }).content_hash)) (LocalHash $save)
Check "T4 version count unchanged" ((VersionCount $objId) -eq $before) ("versions=" + (VersionCount $objId))

Say "== T4 no rebound after rollback =="
RunAgent "once" @() | Out-Null
Check "T4 still no new version" ((VersionCount $objId) -eq $before) ("versions=" + (VersionCount $objId))

# ---------------------------------------------------------------- T5 unknown version
Say "== T5 unknown version rejected =="
$curBefore = (GetVersions $objId).current_version_id
$hashBefore = LocalHash $save
$out = RunAgent "rollback" @("-target", "win", "-path", "slot1.sav", "-version", "ver_not_exist")
Check "T5 non-zero exit" ($LASTEXITCODE -ne 0) ("exit=" + $LASTEXITCODE)
Check "T5 current unchanged" ((GetVersions $objId).current_version_id -eq $curBefore) "current still " + $curBefore
Check "T5 local file untouched" ((LocalHash $save) -eq $hashBefore) "local hash unchanged"

# ---------------------------------------------------------------- T6 locked file
Say "== T6 file held open exclusively (simulates game writing) =="
$beforeCount = VersionCount $objId
$fs = [IO.File]::Open($save, [IO.FileMode]::Open, [IO.FileAccess]::ReadWrite, [IO.FileShare]::None)
$bytes = [Text.Encoding]::UTF8.GetBytes("locked-in-game-write-" + (Get-Date -Format "HHmmss") + "`r`n")
$fs.Write($bytes, 0, $bytes.Length)
$fs.Flush($true)
$out = RunAgent "once" @()
Check "T6 no half version while locked" ((VersionCount $objId) -eq $beforeCount) ("versions=" + (VersionCount $objId))
Check "T6 failure is visible" ($out.Contains("FAILED") -or $out.Contains("失败")) "agent reported failure"
$fs.Dispose()
Start-Sleep -Milliseconds 500
$out = RunAgent "once" @()
Check "T6 uploads after release" ((VersionCount $objId) -gt $beforeCount) ("versions=" + (VersionCount $objId))
Check "T6 uploaded content is complete" (((GetVersions $objId).versions[0].content_hash) -eq (LocalHash $save)) "hash"

# ---------------------------------------------------------------- T7 pause_when_running
Say "== T7 pause_when_running =="
WriteConfig "lww" @("notepad.exe")
Start-Process notepad.exe
Start-Sleep -Seconds 2
$beforeCount = VersionCount $objId
[IO.File]::WriteAllText($save, ("win-save-v3-" + (Get-Date -Format "HHmmss") + "`r`n"), (New-Object System.Text.UTF8Encoding($false)))
$out = RunAgent "once" @()
Check "T7 paused while notepad runs" ((VersionCount $objId) -eq $beforeCount) ("versions=" + (VersionCount $objId))
Check "T7 pause is logged" ($out.Contains("pause") -or $out.Contains("跳过")) "log"
Get-Process notepad -ErrorAction SilentlyContinue | Stop-Process -Force
Start-Sleep -Seconds 1
WriteConfig "lww" @()
$out = RunAgent "once" @()
Check "T7 uploads after process exit" ((VersionCount $objId) -gt $beforeCount) ("versions=" + (VersionCount $objId))

# ---------------------------------------------------------------- T8 temp file filter
Say "== T8 temp suffix filtered =="
[IO.File]::WriteAllText((Join-Path $Saves "slot1.sav.tmp"), "in-progress", (New-Object System.Text.UTF8Encoding($false)))
WriteConfig "lww" @()
RunAgent "once" @() | Out-Null
$objs = GetObjects
$hasTmp = $false
foreach ($o in $objs) { if ($o.name -eq "slot1.sav.tmp") { $hasTmp = $true } }
Check "T8 no object for .tmp" (-not $hasTmp) ("objects=" + $objs.Count)

# ---------------------------------------------------------------- T9 conflict (lww)
Say "== T9 external device writes, agent retries with lww =="
$cur = (GetVersions $objId).current_version_id
$ext = ExtUpload ("external-v4-" + (Get-Date -Format "HHmmss") + "`r`n") $cur $objId
Check "T9 external version accepted" ($ext -ne $cur) ("external=" + $ext)

[IO.File]::WriteAllText($save, ("win-save-v5-" + (Get-Date -Format "HHmmss") + "`r`n"), (New-Object System.Text.UTF8Encoding($false)))
$out = RunAgent "once" @()
$vl = GetVersions $objId
Check "T9 lww retry uploaded" ($vl.current_version_id -ne $ext) ("current=" + $vl.current_version_id)
Check "T9 external version kept in history" ((@($vl.versions) | Where-Object { $_.id -eq $ext }).Count -eq 1) "history keeps ext"

# ---------------------------------------------------------------- T10 daemon latency
Say "== T10 resident run picks change up automatically =="
$beforeCount = VersionCount $objId
$log = Join-Path $Work "run.log"
$proc = Start-Process -FilePath $Exe -ArgumentList @("run", "-config", $Cfg) -RedirectStandardOutput $log -RedirectStandardError (Join-Path $Work "run.err") -NoNewWindow -PassThru
Start-Sleep -Seconds 2
$writeTime = Get-Date
[IO.File]::WriteAllText($save, ("win-save-daemon-" + (Get-Date -Format "HHmmss") + "`r`n"), (New-Object System.Text.UTF8Encoding($false)))
$secs = WaitVersionCount $objId ($beforeCount + 1) 25
Check "T10 daemon uploaded" ($secs -ge 0) ("latency=" + [math]::Round($secs, 1) + "s")
Stop-Process -Id $proc.Id -Force -ErrorAction SilentlyContinue

# ---------------------------------------------------------------- summary
Say ""
Say ("RESULT: " + $script:Pass + " passed, " + $script:Fail + " failed")
$script:Lines | Set-Content (Join-Path $Work "result.txt") -Encoding UTF8
Say ("artifacts: " + $Work)
if ($script:Fail -gt 0) { exit 1 } else { exit 0 }
