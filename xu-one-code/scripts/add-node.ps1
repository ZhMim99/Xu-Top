#Requires -Version 5.1
<#
.SYNOPSIS
  Xu-One multi-node helper (run in an Administrator PowerShell).

.DESCRIPTION
  Adds an extra Xu-One node on the same Windows PC, without touching the
  existing primary install (C:\Program Files\XuOne):
    - copies xuone-client.exe + WinDivert from the primary install dir
    - writes <InstallDir>\config.json from -Bundle with socks_listen=127.0.0.1:<SocksPort>
    - registers a boot-time SYSTEM scheduled task (-TaskName)
    - adds a persistent direct route to the new server IP (so TUN does not loop it)
    - merges every node into the primary FlClash profile <PrimaryDir>\xu-one-clash.yaml
      (proxies: "Xu-One" + added nodes; Proxy group lets you pick one)
    - starts the node and runs -check

.EXAMPLE
  powershell -NoProfile -ExecutionPolicy Bypass -File .\add-node.ps1 -Bundle '<new server bundle>' -Name 'Xu-One-2' -SocksPort 1081
#>
[CmdletBinding()]
param(
  [Parameter(Mandatory = $true)][string]$Bundle,
  [string]$Name = "Xu-One-2",
  [int]$SocksPort = 1081,
  [string]$InstallDir = "C:\Program Files\XuOne-2",
  [string]$PrimaryDir = "C:\Program Files\XuOne",
  [string]$TaskName = "XuOneClient2",
  [switch]$NoStart,
  [switch]$SkipCheck
)

$ErrorActionPreference = "Stop"

function Write-Info([string]$m) { Write-Host "[xu-one] $m" }
function Fail([string]$m) { Write-Host "[xu-one] ERROR: $m" -ForegroundColor Red; exit 1 }

$me = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $me.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
  Fail "请右键 PowerShell -> 以管理员身份运行 (Run as Administrator) 后重试。"
}
if ($SocksPort -lt 1 -or $SocksPort -gt 65535) { Fail "SocksPort 不合法: $SocksPort" }
if ($Name -notmatch '^[A-Za-z0-9._-]+$') { Fail "Name 只能包含字母、数字、点、下划线、横线: $Name" }
if ($InstallDir.TrimEnd('\') -ieq $PrimaryDir.TrimEnd('\')) { Fail "InstallDir 不能和 PrimaryDir 相同" }

$PrimaryExe = Join-Path $PrimaryDir "xuone-client.exe"
foreach ($f in @("xuone-client.exe", "WinDivert.dll", "WinDivert64.sys")) {
  if (-not (Test-Path -LiteralPath (Join-Path $PrimaryDir $f))) {
    Fail "主安装目录 $PrimaryDir 缺少 $f，请先安装主客户端 (install-client.ps1)"
  }
}

# decode bundle and override socks_listen so this node listens on its own port
$b = $Bundle.Trim()
$b = $b.Replace("-", "+").Replace("_", "/")
switch ($b.Length % 4) { 2 { $b += "==" } 3 { $b += "=" } }
try { $json = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($b)) } catch { Fail "Bundle 不是合法的 base64url 字符串" }
try { $cfg = $json | ConvertFrom-Json } catch { Fail "Bundle 解码后不是合法 JSON" }
foreach ($k in @("server", "cert_pin", "client_cert", "client_key", "psk")) {
  if (-not $cfg.$k) { Fail "Bundle 缺少字段: $k" }
}
if ($cfg.PSObject.Properties.Name -contains "socks_listen") { $cfg.socks_listen = "127.0.0.1:$SocksPort" }
else { $cfg | Add-Member -NotePropertyName socks_listen -NotePropertyValue "127.0.0.1:$SocksPort" }

if (-not (Test-Path -LiteralPath $InstallDir)) { New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null }
$ConfigPath = Join-Path $InstallDir "config.json"
$ExePath = Join-Path $InstallDir "xuone-client.exe"
foreach ($f in @("xuone-client.exe", "WinDivert.dll", "WinDivert64.sys")) {
  Copy-Item -LiteralPath (Join-Path $PrimaryDir $f) -Destination (Join-Path $InstallDir $f) -Force
}
$cfgJson = $cfg | ConvertTo-Json -Depth 4
[IO.File]::WriteAllText($ConfigPath, $cfgJson, (New-Object Text.UTF8Encoding($false)))
& icacls.exe $ConfigPath /inheritance:r /grant:r "SYSTEM:F" "Administrators:F" | Out-Null
Write-Info "已写入节点配置 $ConfigPath (server=$($cfg.server), socks=127.0.0.1:$SocksPort)"

function Get-ServerHost([string]$cfgPath) {
  try { $c = Get-Content -LiteralPath $cfgPath -Raw -Encoding UTF8 | ConvertFrom-Json } catch { return $null }
  if (-not $c.server) { return $null }
  $s = [string]$c.server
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
    if (-not $def) { Write-Info "警告: 未找到 $af 默认路由，跳过直连路由"; return }
    if ($active -and -not $persist) { $active | Remove-NetRoute -Confirm:$false -ErrorAction SilentlyContinue }
    $nh = [string]$def.NextHop
    $onLink = (-not $nh) -or $nh -eq "::" -or $nh -eq "0.0.0.0"
    $nsArgs = @("interface", $ns, "add", "route", "prefix=$pfx", "interface=$($def.ifIndex)")
    if (-not $onLink) { $nsArgs += "nexthop=$nh" }
    $nsArgs += "metric=1"
    $nsArgs += "store=persistent"
    & netsh.exe @nsArgs | Out-Null
    if ($LASTEXITCODE -eq 0) { Write-Info "已添加 $af 直连路由(持久化): $pfx (ifIndex $($def.ifIndex), via $nh)"; return }
    if ($onLink) { $nh = if ($isV6) { "::" } else { "0.0.0.0" } }
    if ($isV6) { New-NetRoute -AddressFamily IPv6 -DestinationPrefix $pfx -InterfaceIndex $def.ifIndex -NextHop $nh -RouteMetric 1 | Out-Null }
    else { New-NetRoute -AddressFamily IPv4 -DestinationPrefix $pfx -InterfaceIndex $def.ifIndex -NextHop $nh -RouteMetric 1 | Out-Null }
    Write-Info "已添加 $af 直连路由(临时): $pfx"
  } catch { Write-Info "警告: 添加直连路由失败: $($_.Exception.Message)" }
}

$hostIp = Get-ServerHost $ConfigPath
if ($hostIp) { Add-ServerRoute $hostIp }

# stop previous instance of this node (if any) and register task
try { Stop-ScheduledTask -TaskName $TaskName -ErrorAction SilentlyContinue } catch { }
Get-Process -Name "xuone-client" -ErrorAction SilentlyContinue | Where-Object { $_.Path -and ($_.Path -ieq $ExePath) } | Stop-Process -Force -ErrorAction SilentlyContinue
Start-Sleep -Milliseconds 500
$action = New-ScheduledTaskAction -Execute $ExePath -Argument "-config `"$ConfigPath`""
$trigger = New-ScheduledTaskTrigger -AtStartup
$principal = New-ScheduledTaskPrincipal -UserId "SYSTEM" -LogonType ServiceAccount -RunLevel Highest
$settings = New-ScheduledTaskSettingsSet -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries -StartWhenAvailable -ExecutionTimeLimit ([TimeSpan]::Zero)
Register-ScheduledTask -TaskName $TaskName -Action $action -Trigger $trigger -Principal $principal -Settings $settings -Description "Xu-One SOCKS5 tunnel client ($Name)" -Force | Out-Null
Write-Info "已注册开机自启任务: $TaskName"

if (-not $NoStart) {
  Start-ScheduledTask -TaskName $TaskName
  Start-Sleep -Seconds 1
  Write-Info "已启动节点 $Name (SOCKS5 127.0.0.1:$SocksPort)"
}

# node registry lives next to the primary install
$regPath = Join-Path $PrimaryDir "nodes.json"
$nodes = @()
if (Test-Path -LiteralPath $regPath) {
  try { $nodes = @(Get-Content -LiteralPath $regPath -Raw -Encoding UTF8 | ConvertFrom-Json) } catch { $nodes = @() }
}
$nodes = @($nodes | Where-Object { $_ -and $_.name -ne $Name })
$nodes += [pscustomobject]@{ name = $Name; socks_port = $SocksPort; install_dir = $InstallDir; task_name = $TaskName; server = [string]$cfg.server }
[IO.File]::WriteAllText($regPath, ($nodes | ConvertTo-Json -Depth 4), (New-Object Text.UTF8Encoding($false)))
# per-node metadata so upgrade/repair can discover this node even if nodes.json is lost
$nodeMeta = [pscustomobject]@{ name = $Name; socks_port = $SocksPort; install_dir = $InstallDir; task_name = $TaskName; server = [string]$cfg.server }
[IO.File]::WriteAllText((Join-Path $InstallDir "node.json"), ($nodeMeta | ConvertTo-Json -Depth 4), (New-Object Text.UTF8Encoding($false)))

# rebuild the FlClash profile with every node: primary "Xu-One" + registered nodes
$primaryCfgPath = Join-Path $PrimaryDir "config.json"
$primaryCfg = Get-Content -LiteralPath $primaryCfgPath -Raw -Encoding UTF8 | ConvertFrom-Json
$primarySocks = [string]$primaryCfg.socks_listen
if ([string]::IsNullOrWhiteSpace($primarySocks)) { $primarySocks = "127.0.0.1:1080" }
$primaryPort = [int](($primarySocks -split ":")[-1])
$proxies = New-Object System.Collections.ArrayList
[void]$proxies.Add([pscustomobject]@{ name = "Xu-One"; port = $primaryPort })
foreach ($n in $nodes) { [void]$proxies.Add([pscustomobject]@{ name = $n.name; port = [int]$n.socks_port }) }
$sb = New-Object Text.StringBuilder
[void]$sb.AppendLine("# Xu-One local SOCKS5 nodes for FlClash / Mihomo / Clash.Meta (auto-generated by add-node.ps1)")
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
$yamlPath = Join-Path $PrimaryDir "xu-one-clash.yaml"
[IO.File]::WriteAllText($yamlPath, ($sb.ToString() -replace "`r`n", "`n"), (New-Object Text.UTF8Encoding($false)))
Write-Info "已更新 FlClash 配置: $yamlPath (节点: $(($proxies | ForEach-Object { $_.name }) -join ', '))"

if (-not $SkipCheck) {
  Write-Info "连通性检查: $ExePath -check ..."
  & $ExePath -check -config $ConfigPath
  if ($LASTEXITCODE -eq 0) { Write-Info "连通性检查通过" } else { Write-Info "警告: 连通性检查失败 (exit $LASTEXITCODE)" }
}

Write-Host ""
Write-Host "==================== Xu-One 节点已添加 ===================="
Write-Host "节点名称      : $Name"
Write-Host "安装目录      : $InstallDir"
Write-Host "本地 SOCKS5   : 127.0.0.1:$SocksPort"
Write-Host "开机任务      : $TaskName"
Write-Host "FlClash 配置  : $yamlPath"
Write-Host ""
Write-Host "在 FlClash 中重新导入/更新 $yamlPath（或重载配置），在 Proxy 组里选择 $Name。"
Write-Host "测试代理      : curl.exe -x socks5h://127.0.0.1:$SocksPort -m 15 https://api.ipify.org"
Write-Host "删除该节点（手动）: schtasks /End /TN $TaskName ; schtasks /Delete /TN $TaskName /F ; Remove-Item '$InstallDir' -Recurse -Force"
Write-Host "============================================================"