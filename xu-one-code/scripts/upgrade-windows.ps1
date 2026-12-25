#Requires -Version 5.1
<#
.SYNOPSIS
  Xu-One Windows one-click upgrade to the latest release (called by upgrade-windows.bat).

.DESCRIPTION
  - keeps the existing config.json / PSK / certificates (no bundle needed)
  - upgrades the primary node (C:\Program Files\XuOne) via install-client.ps1
  - discovers extra nodes from (in order): nodes.json, <node dir>\node.json,
    sibling directories C:\Program Files\XuOne-* with a config.json, and any
    extra proxies that were in the old xu-one-clash.yaml (matched to the
    listening process / node directory)
  - upgrades every discovered node (new exe + WinDivert, restart task, -check)
  - backs up the replaced exe as xuone-client.prev.exe in each install dir
  - persists the recovered node list to nodes.json + node.json
  - rebuilds the merged FlClash profile xu-one-clash.yaml with all nodes
#>
[CmdletBinding()]
param(
  [string]$Version = "latest",
  [switch]$SkipCheck
)

$ErrorActionPreference = "Stop"
$Repo = "ZhMim99/Xu-One"
$Branch = "main"
$PrimaryDir = "C:\Program Files\XuOne"
$PrimaryExe = Join-Path $PrimaryDir "xuone-client.exe"
$PrimaryCfg = Join-Path $PrimaryDir "config.json"
$YamlPath = Join-Path $PrimaryDir "xu-one-clash.yaml"
$RegPath = Join-Path $PrimaryDir "nodes.json"

function Write-Info([string]$m) { Write-Host "[xu-one] $m" }
function Fail([string]$m) { Write-Host "[xu-one] ERROR: $m" -ForegroundColor Red; exit 1 }

$me = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $me.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
  Fail "需要管理员权限：请右键 upgrade-windows.bat -> 以管理员身份运行。"
}
if (-not (Test-Path -LiteralPath $PrimaryExe) -or -not (Test-Path -LiteralPath $PrimaryCfg)) {
  Fail "没有找到已安装的 Xu-One 客户端 ($PrimaryCfg)。首次安装请用 onekey-windows.bat。"
}

function Get-SocksPort([string]$dir) {
  try {
    $c = Get-Content -LiteralPath (Join-Path $dir "config.json") -Raw -Encoding UTF8 | ConvertFrom-Json
    $s = [string]$c.socks_listen
    if ([string]::IsNullOrWhiteSpace($s)) { return 1080 }
    return [int](($s -split ":")[-1])
  } catch { return $null }
}

function Find-TaskForExe([string]$exePath) {
  try {
    $t = Get-ScheduledTask -ErrorAction SilentlyContinue | Where-Object {
      $_.Actions -and ($_.Actions | Where-Object { $_.Execute -and ($_.Execute -ieq $exePath) })
    } | Select-Object -First 1
    if ($t) { return [string]$t.TaskName }
  } catch { }
  return $null
}

# ---------------------------------------------------------------------------
# 0. snapshot the old Clash profile so extra nodes are never lost
# ---------------------------------------------------------------------------
$yamlBefore = @()
if (Test-Path -LiteralPath $YamlPath) {
  try {
    $inProxies = $false
    $cur = $null
    foreach ($ln in (Get-Content -LiteralPath $YamlPath -Encoding UTF8)) {
      if ($ln -match '^proxies:\s*$') { $inProxies = $true; continue }
      if ($inProxies -and ($ln -match '^\S')) { $inProxies = $false }
      if (-not $inProxies) { continue }
      if ($ln -match '^\s*-\s*name:\s*"?([^"]+?)"?\s*$') { $cur = $Matches[1] }
      elseif ($ln -match '^\s*port:\s*(\d+)') {
        if ($cur) { $yamlBefore += [pscustomobject]@{ name = $cur; port = [int]$Matches[1] }; $cur = $null }
      }
    }
  } catch { }
}

# ---------------------------------------------------------------------------
# 1. resolve target version
# ---------------------------------------------------------------------------
if ($Version -eq "latest") {
  try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    $req = [Net.HttpWebRequest]::Create("https://github.com/$Repo/releases/latest")
    $req.AllowAutoRedirect = $false
    $req.UserAgent = "xu-one-upgrader"
    $resp = $null
    try { $resp = $req.GetResponse() } catch [Net.WebException] { if ($_.Exception.Response) { $resp = $_.Exception.Response } }
    if ($resp -and $resp.Headers["Location"]) {
      $loc = [string]$resp.Headers["Location"]
      if ($loc -match '/tag/([^/]+)$') { $Version = $Matches[1] }
    }
    if ($resp) { $resp.Close() }
  } catch { }
  if ($Version -eq "latest") {
    try {
      $rel = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/latest" -UseBasicParsing -Headers @{ "User-Agent" = "xu-one-upgrader" }
      $Version = [string]$rel.tag_name
    } catch { Fail "无法查询最新版本: $($_.Exception.Message)  (可加参数 -Version v0.3.0)" }
  }
}

$before = "unknown"
try { $before = (& $PrimaryExe -version 2>&1 | Out-String).Trim() } catch { }
Write-Info "当前版本: $before  ->  目标版本: $Version"

$tmp = Join-Path $env:TEMP "xuone-upgrade"
if (-not (Test-Path -LiteralPath $tmp)) { New-Item -ItemType Directory -Force -Path $tmp | Out-Null }
function Get-RepoScript([string]$name) {
  $dest = Join-Path $tmp $name
  $apiUrl = "https://api.github.com/repos/$Repo/contents/scripts/$name`?ref=$Branch&ts=$([DateTimeOffset]::UtcNow.ToUnixTimeSeconds())"
  $rawUrl = "https://raw.githubusercontent.com/$Repo/$Branch/scripts/$name"
  try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    # GitHub API raw first (raw CDN can be a few minutes stale after a push); fall back to raw CDN.
    Invoke-WebRequest -UseBasicParsing -Uri $apiUrl -Headers @{ "Accept" = "application/vnd.github.raw"; "User-Agent" = "xu-one-upgrader"; "Cache-Control" = "no-cache" } -OutFile $dest -ErrorAction Stop
    if ((Get-Item -LiteralPath $dest).Length -gt 100) { return $dest }
  } catch { }
  try { Invoke-WebRequest -UseBasicParsing -Uri $rawUrl -OutFile $dest -ErrorAction Stop } catch { Fail "下载 $rawUrl 失败: $($_.Exception.Message)" }
  return $dest
}

# ---------------------------------------------------------------------------
# 2. primary node (keeps existing config, no -Bundle)
# ---------------------------------------------------------------------------
try { Copy-Item -LiteralPath $PrimaryExe -Destination (Join-Path $PrimaryDir "xuone-client.prev.exe") -Force } catch { }
$installClient = Get-RepoScript "install-client.ps1"
Write-Info "升级主节点 (C:\Program Files\XuOne) ..."
& powershell -NoProfile -ExecutionPolicy Bypass -File $installClient -Version $Version
if ($LASTEXITCODE -ne 0) { Fail "主节点升级失败 (exit $LASTEXITCODE)" }
$newExe = Join-Path $PrimaryDir "xuone-client.exe"

# ---------------------------------------------------------------------------
# 3. discover all extra nodes (registry + per-node metadata + sibling dirs + old yaml)
# ---------------------------------------------------------------------------
$allNodes = New-Object System.Collections.ArrayList

function Add-OrMergeNode([string]$name, [int]$port, [string]$dir, [string]$task) {
  if ($name -eq "Xu-One" -or $port -eq $primaryPort) { return }
  foreach ($e in $allNodes) {
    if (($e.name -ieq $name) -or ($port -gt 0 -and $e.socks_port -eq $port) -or ($dir -and $e.install_dir -and ($e.install_dir -ieq $dir))) {
      if (-not $e.install_dir -and $dir) { $e.install_dir = $dir }
      if (-not $e.task_name -and $task) { $e.task_name = $task }
      if ((-not $e.name -or $e.name -like 'Xu-One-*') -and $name) { $e.name = $name }
      if ($e.socks_port -le 0 -and $port -gt 0) { $e.socks_port = $port }
      return
    }
  }
  [void]$allNodes.Add([pscustomobject]@{ name = $name; socks_port = $port; install_dir = $dir; task_name = $task })
}

$primaryPort = Get-SocksPort $PrimaryDir
if (-not $primaryPort) { $primaryPort = 1080 }

# 3a. nodes.json registry
if (Test-Path -LiteralPath $RegPath) {
  try {
    $regNodes = @(Get-Content -LiteralPath $RegPath -Raw -Encoding UTF8 | ConvertFrom-Json | Where-Object { $_ -and $_.name })
    foreach ($rn in $regNodes) {
      Add-OrMergeNode ([string]$rn.name) ([int]$rn.socks_port) ([string]$rn.install_dir) ([string]$rn.task_name)
    }
  } catch { }
}

# 3b. sibling install dirs (C:\Program Files\XuOne-*) with node.json or config.json
try {
  $dirs = @(Get-ChildItem -LiteralPath "C:\Program Files" -Directory -ErrorAction SilentlyContinue | Where-Object { $_.Name -like "XuOne-*" -and ($_.FullName -ine $PrimaryDir) })
  foreach ($d in $dirs) {
    $cfgFile = Join-Path $d.FullName "config.json"
    if (-not (Test-Path -LiteralPath $cfgFile)) { continue }
    $port = Get-SocksPort $d.FullName
    $name = $null
    $task = $null
    $metaFile = Join-Path $d.FullName "node.json"
    if (Test-Path -LiteralPath $metaFile) {
      try {
        $m = Get-Content -LiteralPath $metaFile -Raw -Encoding UTF8 | ConvertFrom-Json
        if ($m.name) { $name = [string]$m.name }
        if ($m.socks_port) { $port = [int]$m.socks_port }
        if ($m.task_name) { $task = [string]$m.task_name }
      } catch { }
    }
    $suffix = $d.Name -replace '^XuOne-', ''
    if (-not $name) {
      $match = $yamlBefore | Where-Object { ($_.port -eq $port) -and ($_.name -ne "Xu-One") } | Select-Object -First 1
      if ($match) { $name = [string]$match.name } else { $name = "Xu-One-$suffix" }
    }
    if (-not $task) {
      $cand = "XuOneClient$suffix"
      if (Get-ScheduledTask -TaskName $cand -ErrorAction SilentlyContinue) { $task = $cand }
      else { $task = Find-TaskForExe (Join-Path $d.FullName "xuone-client.exe") }
      if (-not $task) { $task = $cand }
    }
    Add-OrMergeNode $name $port $d.FullName $task
  }
} catch { Write-Info "警告: 扫描附加节点目录失败: $($_.Exception.Message)" }

# 3c. proxies in old yaml not covered yet: match by listening port -> process -> install dir
foreach ($yp in $yamlBefore) {
  if ($yp.name -eq "Xu-One" -or $yp.port -eq $primaryPort) { continue }
  $known = $allNodes | Where-Object { ($_.name -ieq $yp.name) -or ($_.socks_port -eq $yp.port) } | Select-Object -First 1
  if ($known) { continue }
  $dir = ""; $task = ""
  try {
    $conn = Get-NetTCPConnection -LocalPort $yp.port -State Listen -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($conn) {
      $proc = Get-Process -Id $conn.OwningProcess -ErrorAction SilentlyContinue
      if ($proc -and $proc.Path) {
        $dir = Split-Path -Path $proc.Path -Parent
        $task = Find-TaskForExe $proc.Path
        if (-not $task) { $task = "" }
      }
    }
  } catch { }
  Add-OrMergeNode ([string]$yp.name) ([int]$yp.port) $dir $task
}

# 3d. persist recovered registry + per-node metadata
if ($allNodes.Count -gt 0) {
  try {
    $export = @($allNodes | ForEach-Object { [pscustomobject]@{ name = $_.name; socks_port = $_.socks_port; install_dir = $_.install_dir; task_name = $_.task_name } })
    [IO.File]::WriteAllText($RegPath, ($export | ConvertTo-Json -Depth 4), (New-Object Text.UTF8Encoding($false)))
    foreach ($n in $allNodes) {
      if ($n.install_dir -and (Test-Path -LiteralPath $n.install_dir)) {
        [IO.File]::WriteAllText((Join-Path $n.install_dir "node.json"), ($n | ConvertTo-Json -Depth 4), (New-Object Text.UTF8Encoding($false)))
      }
    }
  } catch { Write-Info "警告: 写回 nodes.json 失败: $($_.Exception.Message)" }
}

# ---------------------------------------------------------------------------
# 4. upgrade every node that has an install dir
# ---------------------------------------------------------------------------
$failed = @()
foreach ($n in $allNodes) {
  $dir = [string]$n.install_dir
  if ([string]::IsNullOrWhiteSpace($dir) -or -not (Test-Path -LiteralPath $dir)) {
    Write-Info "警告: 节点 $($n.name) (端口 $($n.socks_port)) 没找到安装目录，保留在配置中但无法升级二进制"
    continue
  }
  $nExe = Join-Path $dir "xuone-client.exe"
  Write-Info "升级附加节点 $($n.name) ($dir, SOCKS 127.0.0.1:$($n.socks_port)) ..."
  try {
    if ($n.task_name) { try { Stop-ScheduledTask -TaskName $n.task_name -ErrorAction SilentlyContinue } catch { } }
    for ($i = 0; $i -lt 30; $i++) {
      $procs = @(Get-Process -Name "xuone-client" -ErrorAction SilentlyContinue | Where-Object { $_.Path -and ($_.Path -ieq $nExe) })
      if ($procs.Count -eq 0) { break }
      if ($i -ge 10) { $procs | Stop-Process -Force -ErrorAction SilentlyContinue }
      Start-Sleep -Milliseconds 200
    }
    if (Test-Path -LiteralPath $nExe) { Copy-Item -LiteralPath $nExe -Destination (Join-Path $dir "xuone-client.prev.exe") -Force }
    foreach ($f in @("xuone-client.exe", "WinDivert.dll", "WinDivert64.sys")) {
      $src = Join-Path $PrimaryDir $f
      if (-not (Test-Path -LiteralPath $src)) { continue }
      $dst = Join-Path $dir $f
      $copied = $false
      for ($try = 0; $try -lt 10 -and -not $copied; $try++) {
        try { Copy-Item -LiteralPath $src -Destination $dst -Force -ErrorAction Stop; $copied = $true }
        catch { Start-Sleep -Milliseconds 300 }
      }
      if (-not $copied) { throw "无法覆盖 $dst (文件被占用)" }
    }
    if ($n.task_name) {
      try { Start-ScheduledTask -TaskName $n.task_name } catch { Write-Info "警告: 启动任务 $($n.task_name) 失败: $($_.Exception.Message)"; $failed += $n.name }
    }
  } catch {
    Write-Info "警告: 升级节点 $($n.name) 出错: $($_.Exception.Message)"
    $failed += $n.name
  }
}
if ($allNodes.Count -gt 0) { Start-Sleep -Seconds 1 }

# ---------------------------------------------------------------------------
# 5. rebuild merged FlClash profile with all nodes
# ---------------------------------------------------------------------------
try {
  $proxies = New-Object System.Collections.ArrayList
  [void]$proxies.Add([pscustomobject]@{ name = "Xu-One"; port = $primaryPort })
  foreach ($n in $allNodes) {
    if ($proxies | Where-Object { $_.name -eq $n.name }) { continue }
    [void]$proxies.Add([pscustomobject]@{ name = [string]$n.name; port = [int]$n.socks_port })
  }
  $sb = New-Object Text.StringBuilder
  [void]$sb.AppendLine("# Xu-One local SOCKS5 nodes for FlClash / Mihomo / Clash.Meta (auto-generated by upgrade-windows.ps1)")
  [void]$sb.AppendLine("mixed-port: 7890")
  [void]$sb.AppendLine("allow-lan: false")
  [void]$sb.AppendLine("mode: rule")
  [void]$sb.AppendLine("log-level: info")
  [void]$sb.AppendLine("ipv6: true")
  [void]$sb.AppendLine("proxies:")
  foreach ($p in $proxies) {
    [void]$sb.AppendLine("  - name: `"$($p.name)`"")
    [void]$sb.AppendLine("    type: socks5")
    [void]$sb.AppendLine("    server: 127.0.0.1")
    [void]$sb.AppendLine("    port: $($p.port)")
    [void]$sb.AppendLine("    udp: false")
  }
  [void]$sb.AppendLine("proxy-groups:")
  [void]$sb.AppendLine("  - name: `"Proxy`"")
  [void]$sb.AppendLine("    type: select")
  [void]$sb.AppendLine("    proxies:")
  foreach ($p in $proxies) { [void]$sb.AppendLine("      - `"$($p.name)`"") }
  [void]$sb.AppendLine("      - `"DIRECT`"")
  [void]$sb.AppendLine("rules:")
  [void]$sb.AppendLine("  - `"IP-CIDR,127.0.0.0/8,DIRECT,no-resolve`"")
  [void]$sb.AppendLine("  - `"IP-CIDR,10.0.0.0/8,DIRECT,no-resolve`"")
  [void]$sb.AppendLine("  - `"IP-CIDR,172.16.0.0/12,DIRECT,no-resolve`"")
  [void]$sb.AppendLine("  - `"IP-CIDR,192.168.0.0/16,DIRECT,no-resolve`"")
  [void]$sb.AppendLine("  - `"IP-CIDR6,::1/128,DIRECT,no-resolve`"")
  [void]$sb.AppendLine("  - `"IP-CIDR6,fc00::/7,DIRECT,no-resolve`"")
  [void]$sb.AppendLine("  - `"IP-CIDR6,fe80::/10,DIRECT,no-resolve`"")
  [void]$sb.AppendLine("  - `"MATCH,Proxy`"")
  [IO.File]::WriteAllText($YamlPath, ($sb.ToString() -replace "`r`n", "`n"), (New-Object Text.UTF8Encoding($false)))
  Write-Info "已更新 FlClash 配置: $YamlPath (节点: $(($proxies | ForEach-Object { $_.name }) -join ', '))"
} catch { Write-Info "警告: 重建 FlClash 配置失败: $($_.Exception.Message)" }

# ---------------------------------------------------------------------------
# 6. report
# ---------------------------------------------------------------------------
$after = "unknown"
try { $after = (& $newExe -version 2>&1 | Out-String).Trim() } catch { }
Write-Host ""
Write-Host "==================== Xu-One 升级完成 ===================="
Write-Host "升级前        : $before"
Write-Host "升级后主节点  : $after"
foreach ($n in $allNodes) {
  $nExe = Join-Path ([string]$n.install_dir) "xuone-client.exe"
  $nv = "unknown"
  if ($n.install_dir -and (Test-Path -LiteralPath $nExe)) { try { $nv = (& $nExe -version 2>&1 | Out-String).Trim() } catch { } }
  Write-Host "附加节点 $($n.name) : $nv (SOCKS 127.0.0.1:$($n.socks_port))"
}
if (-not $SkipCheck) {
  $ports = @($primaryPort)
  foreach ($n in $allNodes) { $ports += [int]$n.socks_port }
  foreach ($p in ($ports | Select-Object -Unique)) {
    $code = & curl.exe -s -o NUL -x "socks5h://127.0.0.1:$p" -m 15 -w "%{http_code}" https://www.google.com/generate_204 2>$null
    if ($code -eq "204") { Write-Host "代理测试 127.0.0.1:$p : OK (204)" }
    else { Write-Host "代理测试 127.0.0.1:$p : 未通过 ($code) —— 刚重启可能需等 2-40 秒重连" -ForegroundColor Yellow }
  }
}
Write-Host "回退单个节点: 把同目录的 xuone-client.prev.exe 改回 xuone-client.exe 并重启对应计划任务"
Write-Host "========================================================="
if ($failed.Count -gt 0) { exit 2 }
exit 0