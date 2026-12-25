#Requires -Version 5.1
<#
.SYNOPSIS
  Xu-One Windows one-click installer worker (called by onekey-windows.bat).

.DESCRIPTION
  Gets the BUNDLE from: -Bundle argument, bundle.txt next to the .bat
  (XUONE_BUNDLE_FILE), the clipboard, or an interactive prompt.
  Then:
    - first install / same server: downloads scripts/install-client.ps1 from
      the repo and runs it (installs latest release, writes config.json,
      FlClash profile, persistent route, SYSTEM task XuOneClient, -check).
    - primary node already points to ANOTHER server: asks whether to add this
      server as an extra node; runs scripts/add-node.ps1 with the next free
      SOCKS port (1081, 1082, ...), install dir C:\Program Files\XuOne-N and
      task XuOneClientN, and merges it into the FlClash profile.
#>
[CmdletBinding()]
param(
  [string]$Bundle = "",
  [string]$Version = "latest",
  [switch]$ForceMain
)

$ErrorActionPreference = "Stop"
$Repo = "ZhMim99/Xu-One"
$Branch = "main"
$PrimaryDir = "C:\Program Files\XuOne"

function Write-Info([string]$m) { Write-Host "[xu-one] $m" }
function Fail([string]$m) { Write-Host "[xu-one] ERROR: $m" -ForegroundColor Red; exit 1 }

$me = New-Object Security.Principal.WindowsPrincipal([Security.Principal.WindowsIdentity]::GetCurrent())
if (-not $me.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)) {
  Fail "需要管理员权限：请右键 onekey-windows.bat -> 以管理员身份运行。"
}

function ConvertFrom-BundleToken([string]$token) {
  if ([string]::IsNullOrWhiteSpace($token)) { return $null }
  $t = $token.Trim().Trim('"').Trim("'")
  $b = $t.Replace("-", "+").Replace("_", "/")
  switch ($b.Length % 4) { 2 { $b += "==" } 3 { $b += "=" } }
  try {
    $json = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($b))
    $o = $json | ConvertFrom-Json
  } catch { return $null }
  foreach ($k in @("server", "cert_pin", "client_cert", "client_key", "psk")) {
    if (-not $o.$k) { return $null }
  }
  return [pscustomobject]@{ Token = $t; Config = $o }
}

function Find-Bundle([string]$text) {
  if ([string]::IsNullOrWhiteSpace($text)) { return $null }
  $direct = ConvertFrom-BundleToken $text
  if ($direct) { return $direct }
  $matches = [regex]::Matches($text, '[A-Za-z0-9_-]{150,}={0,2}')
  foreach ($m in $matches) {
    $r = ConvertFrom-BundleToken $m.Value
    if ($r) { return $r }
  }
  return $null
}

# ---------------------------------------------------------------------------
# 1. get the bundle
# ---------------------------------------------------------------------------
$found = Find-Bundle $Bundle
if (-not $found -and $env:XUONE_BUNDLE_FILE -and (Test-Path -LiteralPath $env:XUONE_BUNDLE_FILE)) {
  $found = Find-Bundle (Get-Content -LiteralPath $env:XUONE_BUNDLE_FILE -Raw -Encoding UTF8)
  if ($found) { Write-Info "已从 $($env:XUONE_BUNDLE_FILE) 读取 BUNDLE" }
}
if (-not $found) {
  try { $clip = Get-Clipboard -Raw -ErrorAction SilentlyContinue } catch { $clip = $null }
  $found = Find-Bundle $clip
  if ($found) { Write-Info "已从剪贴板读取到 BUNDLE" }
}
if (-not $found) {
  Write-Host ""
  Write-Host "请粘贴 Debian 服务器输出的 BUNDLE（整段或只粘 base64 长串），然后按回车：" -ForegroundColor Yellow
  $line = Read-Host
  $found = Find-Bundle $line
}
if (-not $found) {
  Fail "没有找到合法的 BUNDLE。请先在服务器运行: bash install-server.sh --bundle （或 sudo bash install-server.sh --bundle），复制输出的长字符串后再运行本脚本。"
}
$bundleToken = $found.Token
$newCfg = $found.Config
Write-Info "BUNDLE 解析成功: server=$($newCfg.server)"

# ---------------------------------------------------------------------------
# 2. download workers from the repo
# ---------------------------------------------------------------------------
$tmp = Join-Path $env:TEMP "xuone-onekey"
if (-not (Test-Path -LiteralPath $tmp)) { New-Item -ItemType Directory -Force -Path $tmp | Out-Null }
function Get-RepoScript([string]$name) {
  $dest = Join-Path $tmp $name
  $url = "https://raw.githubusercontent.com/$Repo/$Branch/scripts/$name"
  try {
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    Invoke-WebRequest -UseBasicParsing -Uri $url -OutFile $dest -ErrorAction Stop
  } catch {
    Fail "下载 $url 失败: $($_.Exception.Message)"
  }
  return $dest
}

# ---------------------------------------------------------------------------
# 3. route: first/same server -> install-client.ps1 ; other server -> add-node.ps1
# ---------------------------------------------------------------------------
$primaryCfgPath = Join-Path $PrimaryDir "config.json"
$isExtraNode = $false
$existingServer = $null
if ((Test-Path -LiteralPath $primaryCfgPath) -and (-not $ForceMain)) {
  try {
    $curCfg = Get-Content -LiteralPath $primaryCfgPath -Raw -Encoding UTF8 | ConvertFrom-Json
    $existingServer = [string]$curCfg.server
  } catch { $existingServer = $null }

  if ($existingServer -and ($existingServer.Trim() -ne ([string]$newCfg.server).Trim())) {
    Write-Host ""
    Write-Host "检测到本机已安装主节点 Xu-One，指向 $existingServer" -ForegroundColor Yellow
    Write-Host "本次 BUNDLE 指向另一台服务器: $($newCfg.server)" -ForegroundColor Yellow
    $ans = Read-Host "是否把它作为附加节点安装？(Y/n，默认 Y；选 n 则取消)"
    if ($ans -match '^(n|no)$') {
      Write-Info "已取消。如需覆盖主节点，请加参数 -ForceMain。"
      exit 0
    }
    $isExtraNode = $true
  }
}

if ($isExtraNode) {
  # work out next free name / port / install dir / task name
  $primarySocks = [string]$curCfg.socks_listen
  if ([string]::IsNullOrWhiteSpace($primarySocks)) { $primarySocks = "127.0.0.1:1080" }
  $usedPorts = @([int](($primarySocks -split ":")[-1]))
  $usedNames = @("Xu-One")
  $regPath = Join-Path $PrimaryDir "nodes.json"
  if (Test-Path -LiteralPath $regPath) {
    try {
      $reg = @(Get-Content -LiteralPath $regPath -Raw -Encoding UTF8 | ConvertFrom-Json)
      foreach ($n in $reg) {
        if ($n -and $n.name) { $usedNames += [string]$n.name }
        if ($n -and $n.socks_port) { $usedPorts += [int]$n.socks_port }
      }
    } catch { }
  }
  $idx = 2
  while (($usedNames -contains "Xu-One-$idx") -or (Test-Path -LiteralPath "C:\Program Files\XuOne-$idx")) { $idx++ }
  $port = 1081
  while ($usedPorts -contains $port) { $port++ }
  $nodeName = "Xu-One-$idx"
  $nodeDir = "C:\Program Files\XuOne-$idx"
  $nodeTask = "XuOneClient$idx"

  $addNode = Get-RepoScript "add-node.ps1"
  Write-Info "作为附加节点安装: $nodeName (127.0.0.1:$port, $nodeDir, 任务 $nodeTask)"
  & powershell -NoProfile -ExecutionPolicy Bypass -File $addNode -Bundle $bundleToken -Name $nodeName -SocksPort $port -InstallDir $nodeDir -TaskName $nodeTask
  exit $LASTEXITCODE
}

$installClient = Get-RepoScript "install-client.ps1"
Write-Info "安装/更新主客户端 (Version=$Version)"
& powershell -NoProfile -ExecutionPolicy Bypass -File $installClient -Version $Version -Bundle $bundleToken
exit $LASTEXITCODE