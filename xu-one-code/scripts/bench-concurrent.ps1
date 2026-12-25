param(
  [int]$Port = 1081,
  [string]$Url = "https://speed.cloudflare.com/__down?bytes=50000000",
  [long]$RangeBytes = 0,
  [int[]]$Levels = @(1, 4, 8),
  [int]$Runs = 5,
  [int]$MaxTime = 60,
  [double]$MinRatio = 0.9,
  [int]$PauseSec = 2
)

# Concurrency benchmark for a running Xu-One SOCKS5 port.
# Every run measures aggregate throughput for 1/4/8 concurrent downloads,
# records curl exit codes, and fails if any stream is interrupted or if a
# concurrent level is below MinRatio of the single-connection median.
$ErrorActionPreference = "Stop"

function Invoke-Level([int]$Level) {
  $jobs = @()
  for ($i = 1; $i -le $Level; $i++) {
    $sep = if ($Url.Contains("?")) { "&" } else { "?" }
    $u = $Url + $sep + "xu_bench=" + $i + "_" + [guid]::NewGuid().ToString("N")
    $jobs += Start-Job -ScriptBlock {
      param($u, $p, $rg, $mt)
      $curlArgs = @("-s", "-o", "NUL", "--max-time", "$mt", "-x", "socks5h://127.0.0.1:$p", "-w", "%{speed_download} %{size_download} %{http_code} %{time_total}")
      if ($rg -gt 0) { $curlArgs += @("-r", ("0-" + ($rg - 1))) }
      $curlArgs += $u
      $out = (& curl.exe @curlArgs 2>&1) -join " "
      "$out rc=$LASTEXITCODE"
    } -ArgumentList $u, $Port, $RangeBytes, $MaxTime
  }
  $results = $jobs | Wait-Job | Receive-Job
  $jobs | Remove-Job
  $totalMbps = 0.0
  $ok = 0
  $details = @()
  foreach ($line in $results) {
    $parts = ($line.Trim() -split "\s+")
    $mbps = 0.0
    if ($parts.Count -ge 5 -and $parts[0] -match "^\d") { $mbps = [double]$parts[0] * 8 / 1e6 }
    $good = ($line -match "rc=0") -and ($line -match " (200|206) ")
    if ($good) { $ok++ } else { $details += $line }
    $totalMbps += $mbps
  }
  [pscustomobject]@{ TotalMbps = [math]::Round($totalMbps, 2); Ok = $ok; Level = $Level; Bad = ($details -join "; ") }
}

$samples = @{}
foreach ($level in $Levels) { $samples[$level] = New-Object System.Collections.Generic.List[double] }
$anyFailure = $false

for ($run = 1; $run -le $Runs; $run++) {
  foreach ($level in $Levels) {
    $r = Invoke-Level $level
    $samples[$level].Add($r.TotalMbps)
    Write-Output ("BENCH run={0}/{1} level={2} total={3:N1} Mbps ok={4}/{2}" -f $run, $Runs, $level, $r.TotalMbps, $r.Ok)
    if ($r.Ok -ne $level) {
      $anyFailure = $true
      Write-Output ("  INTERRUPTED: {0}" -f $r.Bad)
    }
    Start-Sleep -Seconds $PauseSec
  }
}

function Get-Median($list) {
  $arr = @($list | Sort-Object)
  return $arr[[int]([math]::Floor($arr.Count / 2))]
}

$single = Get-Median $samples[1]
Write-Output ("SUMMARY single_median={0:N2} Mbps" -f $single)
foreach ($level in $Levels) {
  if ($level -eq 1) { continue }
  $m = Get-Median $samples[$level]
  $ratio = if ($single -gt 0) { $m / $single } else { 0 }
  Write-Output ("SUMMARY level={0} median={1:N2} Mbps ratio={2:P1}" -f $level, $m, $ratio)
  if ($ratio -lt $MinRatio) {
    $anyFailure = $true
    Write-Output ("FAIL: level={0} below {1:P0} of single" -f $level, $MinRatio)
  }
}
if ($anyFailure) { exit 1 }
Write-Output "PASS: all concurrency levels >= $([math]::Round($MinRatio*100))% of single and no interrupted downloads"