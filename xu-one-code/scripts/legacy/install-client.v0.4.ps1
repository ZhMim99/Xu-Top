#Requires -Version 5.1
<#
.SYNOPSIS
  Xu-One Windows client one-click installer (run in an Administrator PowerShell).

.DESCRIPTION
  Installs xuone-client.exe + WinDivert 2.2 into "C:\Program Files\XuOne",
  writes config.json from -Bundle, adds a persistent direct route for the
  server IP (so a FlClash/Clash TUN interface does not capture the tunnel),
  writes a ready-to-import FlClash/Mihomo profile (xu-one-clash.yaml),
  registers a boot-time SYSTEM scheduled task "XuOneClient", starts it and
  runs a connectivity check (xuone-client.exe -check).

.EXAMPLE
  powershell -NoProfile -ExecutionPolicy Bypass -File .\install-client.ps1 -Bundle '<base64url from the server installer>'

.EXAMPLE
  powershell -NoProfile -ExecutionPolicy Bypass -File .\install-client.ps1 -SourceDir .\XuOne-client-windows-amd64 -Bundle '<...>'

.EXAMPLE
  powershell -NoProfile -ExecutionPolicy Bypass -File .\install-client.ps1 -Uninstall
#>
[CmdletBinding()]
param(
  [string]$Bundle = "",
  [string]$Version = "latest",
  [string]$InstallDir = "",
  [string]$SourceDir = "",
  [switch]$Uninstall,
  [switch]$NoRoute,
  [switch]$NoStart,
  [switch]$SkipCheck,
  [switch]$Purge
)

$ErrorActionPreference = "Stop"
$Repo = "ZhMim99/Xu-One"
$TaskName = "XuOneClient"

function Write-Info([string]$m) { Write-Host "[xu-one] $m" }
function Fail([string]$m) { Write-Host "[xu-one] ERROR: $m" -ForegroundColor Red; exit 1 }

$me = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $me.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
  Fail "请右键 PowerShell -> 以管理员身份运行 (Run as Administrator) 后重试。"
}

if ([string]::IsNullOrWhiteSpace($InstallDir)) { $InstallDir = Join-Path $env:ProgramFiles "XuOne" }
$ConfigPath = Join-Path $InstallDir "config.json"
$ExePath = Join-Path $InstallDir "xuone-client.exe"

function Get-ServerHost([string]$cfgPath) {
  if (-not (Test-Path -LiteralPath $cfgPath)) { return $null }
  try { $cfg = Get-Content -LiteralPath $cfgPath -Raw -Encoding UTF8 | ConvertFrom-Json } catch { return $null }
  if (-not $cfg.server) { return $null }
  $s = [string]$cfg.server
  if ($s.StartsWith("[")) { return $s.Substring(1, $s.IndexOf("]") - 1) }
  return ($s -split ":")[0]
}

function Add-ServerRoute([string]$hostIp) {
  try {
    $isV6 = $hostIp.Contains(":")
    if ($isV6) { $af = "IPv6"; $pfx = "$hostIp/128"; $defPrefix = "::/0"; $ns = "ipv6" } else { $af = "IPv4"; $pfx = "$hostIp/32"; $defPrefix = "0.0.0.0/0"; $ns = "ipv4" }
    $persist = $false
    try { $persist = [bool](Get-NetRoute -AddressFamily $af -DestinationPrefix $pfx -PolicyStore PersistentStore -ErrorAction SilentlyContinue) } catch { }
    $active = Get-NetRoute -AddressFamily $af -DestinationPrefix $pfx -ErrorAction SilentlyContinue
    if ($active -and $persist) { Write-Info "$af 直连路由已存在: $pfx (已持久化)"; return }
    $def = Get-NetRoute -AddressFamily $af -DestinationPrefix $defPrefix -ErrorAction SilentlyContinue | Sort-Object RouteMetric | Select-Object -First 1
    if (-not $def) { Write-Info "警告: 未找到 $af 默认路由，跳过直连路由 (如果 FlClash 开了 TUN 接管该协议，请手动为服务器地址加直连路由)"; return }
    # netsh refuses to add a persistent route while a non-persistent one exists: drop the duplicate first
    if ($active -and -not $persist) { $active | Remove-NetRoute -Confirm:$false -ErrorAction SilentlyContinue }
    # Use the same next hop as the default route: "::"/"0.0.0.0" means the destination is on-link,
    # otherwise the gateway must be given explicitly (an on-link /128 broke connectivity on 2026-12-23).
    $nh = [string]$def.NextHop
    $onLink = (-not $nh) -or $nh -eq "::" -or $nh -eq "0.0.0.0"
    $nsArgs = @("interface", $ns, "add", "route", "prefix=$pfx", "interface=$($def.ifIndex)")
    if (-not $onLink) { $nsArgs += "nexthop=$nh" }
    $nsArgs += "metric=1"
    $nsArgs += "store=persistent"
    & netsh.exe @nsArgs | Out-Null
    if ($LASTEXITCODE -eq 0) { Write-Info "已添加 $af 直连路由(持久化): $pfx (ifIndex $($def.ifIndex), via $nh)"; return }
    Write-Info "netsh 添加持久化路由失败 (exit $LASTEXITCODE)，改为添加临时路由"
    if ($onLink) { $nh = if ($isV6) { "::" } else { "0.0.0.0" } }
    if ($isV6) { New-NetRoute -AddressFamily IPv6 -DestinationPrefix $pfx -InterfaceIndex $def.ifIndex -NextHop $nh -RouteMetric 1 | Out-Null }
    else { New-NetRoute -AddressFamily IPv4 -DestinationPrefix $pfx -InterfaceIndex $def.ifIndex -NextHop $nh -RouteMetric 1 | Out-Null }
    Write-Info "已添加 $af 直连路由(临时，重启后失效): $pfx"
  } catch { Write-Info "警告: 添加直连路由失败: $($_.Exception.Message)" }
}

function Remove-ServerRoute([string]$hostIp) {
  if (-not $hostIp) { return }
  try {
    if ($hostIp.Contains(":")) { $af = "IPv6"; $pfx = "$hostIp/128"; $ns = "ipv6" } else { $af = "IPv4"; $pfx = "$hostIp/32"; $ns = "ipv4" }
    Get-NetRoute -AddressFamily $af -DestinationPrefix $pfx -ErrorAction SilentlyContinue | Remove-NetRoute -Confirm:$false -ErrorAction SilentlyContinue
    & netsh.exe interface $ns delete route "prefix=$pfx" "store=persistent" 2>$null | Out-Null
    Write-Info "已删除直连路由 $pfx (如果存在)"
  } catch { Write-Info "警告: 删除直连路由失败: $($_.Exception.Message)" }
}

# ---------------------------------------------------------------------------
# uninstall
# ---------------------------------------------------------------------------
if ($Uninstall) {
  $hostIp = Get-ServerHost $ConfigPath
  try { Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue } catch { }
  try { Unregister-ScheduledTask -TaskName $TaskName -Confirm:$false -ErrorAction SilentlyContinue } catch { }
  Write-Info "已删除计划任务 $TaskName (如果存在)"
  Remove-ServerRoute $hostIp
  if ($Purge) {
    if (Test-Path -LiteralPath $InstallDir) { Remove-Item -LiteralPath $InstallDir -Recurse -Force }
    Write-Info "已删除 $InstallDir"
  } else {
    Write-Info "保留 $InstallDir (含 config.json 与 FlClash 配置)；加 -Purge 可一并删除"
  }
  Write-Info "卸载完成。如果你已把 xu-one-clash.yaml 导入 FlClash，请在 FlClash 中移除该配置。"
  exit 0
}

# ---------------------------------------------------------------------------
# stop a previous instance before replacing files (re-install / upgrade)
# ---------------------------------------------------------------------------
try { Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue } catch { }
Get-Process -Name "xuone-client" -ErrorAction SilentlyContinue | Where-Object { $_.Path -and ($_.Path -ieq $ExePath) } | Stop-Process -Force -ErrorAction SilentlyContinue
Start-Sleep -Milliseconds 800

# ---------------------------------------------------------------------------
# acquire files
# ---------------------------------------------------------------------------
if ([string]::IsNullOrWhiteSpace($SourceDir)) {
  if ($Version -eq "latest") {
    # Resolve the latest tag from the github.com redirect first (no API rate limit),
    # and only fall back to the REST API if that fails.
    try {
      [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
      $req = [Net.HttpWebRequest]::Create("https://github.com/$Repo/releases/latest")
      $req.AllowAutoRedirect = $false
      $req.UserAgent = "xu-one-installer"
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
        $rel = Invoke-RestMethod -Uri "https://api.github.com/repos/$Repo/releases/latest" -UseBasicParsing -Headers @{ "User-Agent" = "xu-one-installer" }
        $Version = [string]$rel.tag_name
      } catch {
        Fail "无法查询最新版本: $($_.Exception.Message)  (可以用 -Version v0.1.0 指定版本，或用 -SourceDir 指定本地目录)"
      }
    }
  }
  Write-Info "版本: $Version"
}
if (-not (Test-Path -LiteralPath $InstallDir)) { New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null }
$stage = Join-Path $env:TEMP ("xuone-stage-" + [Guid]::NewGuid().ToString("N"))
if ([string]::IsNullOrWhiteSpace($SourceDir)) {
  $zip = Join-Path $env:TEMP "XuOne-client-windows-amd64.zip"
  if (Test-Path -LiteralPath $zip) { Remove-Item -LiteralPath $zip -Force }
  $url = "https://github.com/$Repo/releases/download/$Version/XuOne-client-windows-amd64.zip"
  Write-Info "下载 $url"
  try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    Invoke-WebRequest -Uri $url -OutFile $zip -UseBasicParsing
  } catch { Fail "下载失败: $($_.Exception.Message)" }
  New-Item -ItemType Directory -Force -Path $stage | Out-Null
  Expand-Archive -LiteralPath $zip -DestinationPath $stage -Force
  $src = $stage
} else {
  if (-not (Test-Path -LiteralPath $SourceDir)) { Fail "SourceDir 不存在: $SourceDir" }
  $src = (Resolve-Path -LiteralPath $SourceDir).Path
}
foreach ($f in @("xuone-client.exe", "WinDivert.dll", "WinDivert64.sys")) {
  $p = Join-Path $src $f
  if (-not (Test-Path -LiteralPath $p)) { Fail "缺少文件: $p" }
  Copy-Item -LiteralPath $p -Destination (Join-Path $InstallDir $f) -Force
}
foreach ($f in @("LICENSE", "LICENSE-WinDivert.txt", "README-client.txt")) {
  $p = Join-Path $src $f
  if (Test-Path -LiteralPath $p) { Copy-Item -LiteralPath $p -Destination (Join-Path $InstallDir $f) -Force }
}
if (Test-Path -LiteralPath $stage) { Remove-Item -LiteralPath $stage -Recurse -Force -ErrorAction SilentlyContinue }
Write-Info "程序文件已安装到 $InstallDir"

# ---------------------------------------------------------------------------
# config.json from -Bundle
# ---------------------------------------------------------------------------
if (-not [string]::IsNullOrWhiteSpace($Bundle)) {
  $b = $Bundle.Trim()
  $b = $b.Replace("-", "+").Replace("_", "/")
  switch ($b.Length % 4) { 2 { $b += "==" } 3 { $b += "=" } }
  try { $json = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($b)) } catch { Fail "Bundle 不是合法的 base64url 字符串" }
  try { $cfg = $json | ConvertFrom-Json } catch { Fail "Bundle 解码后不是合法 JSON" }
  foreach ($k in @("server", "cert_pin", "client_cert", "client_key", "psk")) {
    if (-not $cfg.$k) { Fail "Bundle 缺少字段: $k" }
  }
  [IO.File]::WriteAllText($ConfigPath, $json, (New-Object Text.UTF8Encoding($false)))
  Write-Info "已写入 $ConfigPath (server=$($cfg.server))"
} elseif (Test-Path -LiteralPath $ConfigPath) {
  $existing = Get-Content -LiteralPath $ConfigPath -Raw -Encoding UTF8 | ConvertFrom-Json
  if (-not $existing.psk) { Fail "已有 config.json 缺少 psk 字段（v0.3.0 起必填）。请用服务器上的 client-bundle.txt 重新运行安装脚本并传入 -Bundle。" }
  Write-Info "未提供 -Bundle，继续使用已有 $ConfigPath"
} else {
  Fail "首次安装必须提供 -Bundle '<服务器安装脚本输出的 BUNDLE 字符串>'"
}
# config.json contains the client private key: only SYSTEM and Administrators may read it
& icacls.exe $ConfigPath /inheritance:r /grant:r "SYSTEM:F" "Administrators:F" | Out-Null

# ---------------------------------------------------------------------------
# FlClash / Mihomo profile
# ---------------------------------------------------------------------------
$cfgNow = Get-Content -LiteralPath $ConfigPath -Raw -Encoding UTF8 | ConvertFrom-Json
$socks = [string]$cfgNow.socks_listen
if ([string]::IsNullOrWhiteSpace($socks)) { $socks = "127.0.0.1:1080" }
$socksHost = ($socks -split ":")[0]
$socksPort = [int](($socks -split ":")[-1])
$clashPath = Join-Path $InstallDir "xu-one-clash.yaml"
# keep extra nodes registered in nodes.json when regenerating the profile
$profileNodes = New-Object System.Collections.ArrayList
[void]$profileNodes.Add([pscustomobject]@{ name = "Xu-One"; host = $socksHost; port = $socksPort })
$nodesReg = Join-Path $InstallDir "nodes.json"
if (Test-Path -LiteralPath $nodesReg) {
  try {
    $regList = @(Get-Content -LiteralPath $nodesReg -Raw -Encoding UTF8 | ConvertFrom-Json | Where-Object { $_ -and $_.name -and $_.socks_port })
    foreach ($rn in $regList) {
      $rnName = [string]$rn.name
      if ($rnName -eq "Xu-One") { continue }
      if ($profileNodes | Where-Object { $_.name -eq $rnName }) { continue }
      [void]$profileNodes.Add([pscustomobject]@{ name = $rnName; host = "127.0.0.1"; port = [int]$rn.socks_port })
    }
  } catch { }
}
$sb = New-Object Text.StringBuilder
[void]$sb.AppendLine("# Xu-One local SOCKS5 nodes for FlClash / Mihomo / Clash.Meta")
[void]$sb.AppendLine("# FlClash: 配置(Profiles) -> 添加/导入 -> 从本地文件导入 -> 选 xu-one-clash.yaml -> 启用")
[void]$sb.AppendLine("mixed-port: 7890")
[void]$sb.AppendLine("allow-lan: false")
[void]$sb.AppendLine("mode: rule")
[void]$sb.AppendLine("log-level: info")
[void]$sb.AppendLine("ipv6: true")
[void]$sb.AppendLine("proxies:")
foreach ($pn in $profileNodes) {
  [void]$sb.AppendLine("  - name: `"$($pn.name)`"")
  [void]$sb.AppendLine("    type: socks5")
  [void]$sb.AppendLine("    server: $($pn.host)")
  [void]$sb.AppendLine("    port: $($pn.port)")
  [void]$sb.AppendLine("    udp: false")
}
[void]$sb.AppendLine("proxy-groups:")
[void]$sb.AppendLine("  - name: `"Proxy`"")
[void]$sb.AppendLine("    type: select")
[void]$sb.AppendLine("    proxies:")
foreach ($pn in $profileNodes) { [void]$sb.AppendLine("      - `"$($pn.name)`"") }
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
[IO.File]::WriteAllText($clashPath, ($sb.ToString() -replace "`r`n", "`n"), (New-Object Text.UTF8Encoding($false)))
Write-Info "已生成 FlClash 配置: $clashPath (节点: $(($profileNodes | ForEach-Object { $_.name }) -join ', '))"

# ---------------------------------------------------------------------------
# direct route to the server (so TUN proxies do not loop the tunnel)
# ---------------------------------------------------------------------------
$hostIp = Get-ServerHost $ConfigPath
if (-not $NoRoute -and $hostIp) { Add-ServerRoute $hostIp }

# ---------------------------------------------------------------------------
# boot-time SYSTEM task + start + check
# ---------------------------------------------------------------------------
$action = New-ScheduledTaskAction -Execute $ExePath -Argument "-config `"$ConfigPath`""
$trigger = New-ScheduledTaskTrigger -AtStartup
$principal = New-ScheduledTaskPrincipal -UserId "SYSTEM" -LogonType ServiceAccount -RunLevel Highest
$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable -ExecutionTimeLimit ([TimeSpan]::Zero)
Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Description "Xu-One SOCKS5 tunnel client" -Force | Out-Null
Write-Info "已注册开机自启任务: $TaskName (SYSTEM, 最高权限)"

if (-not $NoStart) {
  Start-ScheduledTask -TaskName $TaskName
  Start-Sleep -Seconds 1
  Write-Info "已启动后台隧道客户端 (SOCKS5 监听: $socks)"
}

if (-not $SkipCheck) {
  Write-Info "连通性检查: xuone-client.exe -check ..."
  & $ExePath -check -config $ConfigPath
  if ($LASTEXITCODE -eq 0) {
    Write-Info "连通性检查通过: FakeTCP 握手 + TLS 1.3 双向证书固定 + smux 会话建立成功"
  } else {
    Write-Info "警告: 连通性检查失败 (exit $LASTEXITCODE)。请确认云防火墙/安全组已放行 TCP 与 UDP 的服务端端口，并查看下方排查说明。"
  }
}

Write-Host ""
Write-Host "==================== Xu-One 客户端已安装 ===================="
Write-Host "安装目录      : $InstallDir"
Write-Host "配置文件      : $ConfigPath"
Write-Host "本地 SOCKS5   : $socks (仅本机 127.0.0.1，无 UDP ASSOCIATE)"
Write-Host "开机任务      : $TaskName  (查询: schtasks /Query /TN $TaskName /V /FO LIST)"
Write-Host "FlClash 配置  : $clashPath"
Write-Host ""
Write-Host "下一步 - 在 FlClash 中使用："
Write-Host "  1) FlClash -> 配置 -> 添加/导入 -> 从本地文件导入 -> 选择 $clashPath"
Write-Host "  2) 启用该配置，并选择节点组 Proxy 里的 Xu-One"
Write-Host "  3) 需要 TUN 模式时直接开启即可（已为服务器地址添加 /128 直连路由，隧道流量不会被 TUN 回环捕获）"
Write-Host ""
Write-Host "常用命令："
Write-Host "  手动前台运行 : `"$ExePath`" -config `"$ConfigPath`""
Write-Host "  连通性检查   : `"$ExePath`" -check -config `"$ConfigPath`""
Write-Host "  立即测试代理 : curl.exe -x socks5h://$socks -m 15 https://api.ipify.org"
Write-Host "  重启任务     : schtasks /End /TN $TaskName ; schtasks /Run /TN $TaskName"
Write-Host "  卸载         : powershell -NoProfile -ExecutionPolicy Bypass -File install-client.ps1 -Uninstall [-Purge]"
Write-Host "============================================================"