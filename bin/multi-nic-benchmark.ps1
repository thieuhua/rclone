# Run from the repository root with a separate test configuration; output stays in scratch storage.
[CmdletBinding()]
param(
    [string]$Rclone = '.\_junk\multi-nic\rclone.exe',
    [string[]]$Interfaces = @('Wi-Fi', 'Wi-Fi 2'),
    [string]$URLTemplate = 'https://speed.cloudflare.com/__down?bytes={bytes}',
    [long]$SmallBytes = 2MB,
    [int]$SmallFiles = 4,
    [long]$LargeBytes = 10000000,
    [int]$Repeats = 1,
    [int]$TimeoutSeconds = 180,
    [string]$Config = '',
    [string]$SmallSource = '',
    [string]$LargeSource = '',
    [string]$MultiThreadChunkSize = '16M',
    [ValidateSet('multiple-files', 'large-file')]
    [string[]]$Workloads = @('multiple-files', 'large-file'),
    [ValidateSet('wifi-only', 'wifi2-only', 'both-rr', 'both-weighted')]
    [string[]]$CaseNames = @('wifi-only', 'wifi2-only', 'both-rr', 'both-weighted')
)
$ErrorActionPreference = 'Stop'
if ($Interfaces.Count -ne 2 -or $SmallFiles -lt 2 -or $Repeats -lt 1 -or $SmallBytes -lt 1 -or $LargeBytes -lt 1) {
    throw 'Specify two interfaces, at least two small files, positive sizes and at least one repeat.'
}
$useRemote = $SmallSource -ne '' -or $LargeSource -ne ''
if ($useRemote -and (!$SmallSource -or !$LargeSource -or !$Config)) {
    throw 'Remote benchmarks require Config, SmallSource and LargeSource.'
}
if (!$useRemote -and (!$URLTemplate.Contains('{bytes}') -or !($URLTemplate -match '^https://'))) {
    throw 'URLTemplate must be an HTTPS URL containing {bytes}.'
}
$exe = (Resolve-Path -LiteralPath $Rclone).Path
if ($Config) { $Config = (Resolve-Path -LiteralPath $Config).Path }
$repo = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$runRoot = Join-Path $repo ('_junk\multi-nic\benchmark-' + (Get-Date -Format 'yyyyMMdd-HHmmss') + '-' + [guid]::NewGuid().ToString('N').Substring(0, 6))
if ([IO.Path]::GetPathRoot($runRoot) -eq 'G:\') { throw 'Scratch output must not be on G:.' }
$null = New-Item -ItemType Directory -Path $runRoot
$privateAcl = New-Object Security.AccessControl.DirectorySecurity
$privateAcl.SetAccessRuleProtection($true, $false)
foreach ($sid in @([Security.Principal.WindowsIdentity]::GetCurrent().User, [Security.Principal.SecurityIdentifier]::new('S-1-5-18'))) {
    $privateAcl.AddAccessRule([Security.AccessControl.FileSystemAccessRule]::new($sid, 'FullControl', 'ContainerInherit,ObjectInherit', 'None', 'Allow'))
}
Set-Acl -LiteralPath $runRoot -AclObject $privateAcl
$adapters = @($Interfaces | ForEach-Object { Get-NetAdapter -Name $_ -ErrorAction Stop })
if (@($adapters | Where-Object { !$_.HardwareInterface -or $_.Status -ne 'Up' }).Count) {
    throw 'Both selected adapters must be physical and up.'
}
$selectors = @($adapters | ForEach-Object { $_.InterfaceGuid.ToString() })

function Quote-NativeArgument([string]$Value) {
    $escaped = [regex]::Replace($Value, '(\\*)"', '$1$1\"')
    $escaped = [regex]::Replace($escaped, '(\\+)$', '$1$1')
    return '"' + $escaped + '"'
}
function Invoke-BenchRC([string]$Path, [hashtable]$Body = @{}) {
    Invoke-RestMethod -Method Post -Uri ($script:rcURL + $Path) -Headers $script:rcHeaders -ContentType 'application/json' -Body (ConvertTo-Json -InputObject $Body -Depth 8) -TimeoutSec 10
}
function Read-PhysicalCounters {
    @($adapters | ForEach-Object {
        $stats = Get-NetAdapterStatistics -Name $_.Name
        [pscustomobject]@{ Name = $_.Name; ID = $_.InterfaceGuid.ToString(); Rx = [long]$stats.ReceivedBytes; Tx = [long]$stats.SentBytes }
    })
}

$cases = @(
    @{ Name = 'wifi-only'; Selectors = @($selectors[0]); Policy = 'round-robin'; Weights = '' },
    @{ Name = 'wifi2-only'; Selectors = @($selectors[1]); Policy = 'round-robin'; Weights = '' },
    @{ Name = 'both-rr'; Selectors = $selectors; Policy = 'round-robin'; Weights = '' },
    @{ Name = 'both-weighted'; Selectors = $selectors; Policy = 'weighted-round-robin'; Weights = '3,1' }
)
$cases = @($cases | Where-Object { $_.Name -in $CaseNames })
$reports = @()
for ($repeat = 1; $repeat -le $Repeats; $repeat++) {
    # Rotate case order between repetitions to reduce ordering bias.
    for ($offset = 0; $offset -lt $cases.Count; $offset++) {
        $case = $cases[($offset + $repeat - 1) % $cases.Count]
        foreach ($workload in $Workloads) {
            $label = "$repeat-$($case.Name)-$workload"
            Write-Host "Running $label"
            $dir = Join-Path $runRoot $label
            $null = New-Item -ItemType Directory -Path $dir
            $listener = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback, 0)
            $listener.Start()
            $port = $listener.LocalEndpoint.Port
            $listener.Stop()
            $password = [guid]::NewGuid().ToString('N')
            $script:rcURL = "http://127.0.0.1:$port/"
            $script:rcHeaders = @{ Authorization = 'Basic ' + [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes('benchmark:' + $password)) }
            $configPath = if ($Config) { $Config } else { Join-Path $dir 'no-config.conf' }
            $rcloneArgs = @('rcd', '--config', $configPath, '--cache-dir', (Join-Path $dir 'cache'), '--rc-addr', "127.0.0.1:$port", '--rc-user', 'benchmark', '--rc-pass', $password, '--multi-nic', '--multi-nic-interfaces', ($case.Selectors -join ','), '--multi-nic-policy', $case.Policy, '--log-level', 'DEBUG', '--dump', 'trace', '--log-file', (Join-Path $dir 'rclone.log'), '--stats', '0', '--retries', '2', '--low-level-retries', '2', '--transfers', '8', '--multi-thread-streams', '4', '--multi-thread-cutoff', '32M')
            $rcloneArgs += @('--multi-thread-chunk-size', $MultiThreadChunkSize)
            if ($case.Weights) { $rcloneArgs += @('--multi-nic-weights', $case.Weights) }
            $quotedArgs = ($rcloneArgs | ForEach-Object { Quote-NativeArgument $_ }) -join ' '
            $process = Start-Process -FilePath $exe -ArgumentList $quotedArgs -WindowStyle Hidden -PassThru -RedirectStandardOutput (Join-Path $dir 'stdout.log') -RedirectStandardError (Join-Path $dir 'stderr.log')
            try {
                $ready = $false
                for ($i = 0; $i -lt 50; $i++) {
                    if ($process.HasExited) { throw "Benchmark process exited: see $dir" }
                    try { $null = Invoke-BenchRC 'rc/noopauth'; $ready = $true; break } catch { Start-Sleep -Milliseconds 100 }
                }
                if (!$ready) { throw 'Benchmark rc server did not become ready.' }
                $null = Invoke-BenchRC 'multi-nic/stats'
                $before = Read-PhysicalCounters
                $process.Refresh()
                $cpuBefore = $process.TotalProcessorTime.TotalSeconds
                $clock = [Diagnostics.Stopwatch]::StartNew()
                $count = if ($workload -eq 'multiple-files') { $SmallFiles } else { 1 }
                $size = if ($workload -eq 'multiple-files') { $SmallBytes } else { $LargeBytes }
                $jobs = @()
                $expectedBytes = $count * $size
                $source = $URLTemplate
                $downloadDir = $dir
                if ($useRemote) {
                    $source = if ($workload -eq 'multiple-files') { $SmallSource } else { $LargeSource }
                    $sourceSize = Invoke-BenchRC 'operations/size' @{ fs = $source }
                    $expectedBytes = [long]$sourceSize.bytes
                    if ($expectedBytes -le 0) { throw 'The selected remote source is empty.' }
                    $downloadDir = Join-Path $dir 'downloads'
                    $jobs += (Invoke-BenchRC 'sync/copy' @{ srcFs = $source; dstFs = $downloadDir; _async = $true }).jobid
                } else {
                    for ($i = 0; $i -lt $count; $i++) {
                        $jobs += (Invoke-BenchRC 'operations/copyurl' @{ fs = $dir; remote = "download-$i.bin"; url = $URLTemplate.Replace('{bytes}', [string]$size); _async = $true }).jobid
                    }
                }
                $timedOut = $false
                do {
                    Start-Sleep -Milliseconds 100
                    $statuses = @($jobs | ForEach-Object { Invoke-BenchRC 'job/status' @{ jobid = $_ } })
                    if ($clock.Elapsed.TotalSeconds -gt $TimeoutSeconds) {
                        $timedOut = $true
                        foreach ($job in $jobs) { $null = Invoke-BenchRC 'job/stop' @{ jobid = $job } }
                        Start-Sleep -Seconds 1
                        $statuses = @($jobs | ForEach-Object { Invoke-BenchRC 'job/status' @{ jobid = $_ } })
                        break
                    }
                } while (@($statuses | Where-Object { !$_.finished }).Count)
                $clock.Stop()
                $process.Refresh()
                $cpuSeconds = $process.TotalProcessorTime.TotalSeconds - $cpuBefore
                $peakMemory = $process.PeakWorkingSet64
                $nic = Invoke-BenchRC 'multi-nic/stats'
                $core = Invoke-BenchRC 'core/stats'
                $after = Read-PhysicalCounters
                $downloadedFiles = if ($useRemote) { @(Get-ChildItem -LiteralPath $downloadDir -File -Recurse | Where-Object { !$_.Name.EndsWith('.partial') }) } else { @(Get-ChildItem -LiteralPath $dir -Filter 'download-*.bin') }
                $bytes = [long]($downloadedFiles | Measure-Object -Property Length -Sum).Sum
                $physical = @(for ($i = 0; $i -lt $before.Count; $i++) {
                    [pscustomobject]@{ Name = $before[$i].Name; RxBytes = $after[$i].Rx - $before[$i].Rx; TxBytes = $after[$i].Tx - $before[$i].Tx; RxMiBps = ($after[$i].Rx - $before[$i].Rx) / 1MB / $clock.Elapsed.TotalSeconds }
                })
                $retryEvents = @(Select-String -LiteralPath (Join-Path $dir 'rclone.log') -Pattern 'low level retry [0-9]+/|Attempt [0-9]+/[0-9]+ failed')
                $jobErrors = @($statuses | Where-Object { !$_.success } | ForEach-Object { $_.error })
                if ($timedOut) { $jobErrors += "Workload exceeded ${TimeoutSeconds}s" }
                $report = [pscustomobject]@{
                    Case = $case.Name; Workload = $workload; Repeat = $repeat; Seconds = $clock.Elapsed.TotalSeconds
                    Source = $source; Files = $downloadedFiles.Count
                    MultiThreadChunkSize = $MultiThreadChunkSize
                    Bytes = $bytes; ExpectedBytes = $expectedBytes; MiBps = $bytes / 1MB / $clock.Elapsed.TotalSeconds
                    CPUSeconds = $cpuSeconds; MeanCPUCores = $cpuSeconds / $clock.Elapsed.TotalSeconds; PeakWorkingSetBytes = $peakMemory
                    JobErrors = $jobErrors; TimedOut = $timedOut
                    RetryLogEvents = $retryEvents.Count
                    CoreStats = $core; Interfaces = $nic.interfaces; Physical = $physical
                }
                $reports += $report
                $report | ConvertTo-Json -Depth 12 | Set-Content -LiteralPath (Join-Path $dir 'result.json') -Encoding UTF8
                $reports | ConvertTo-Json -Depth 12 | Set-Content -LiteralPath (Join-Path $runRoot 'results.json') -Encoding UTF8
                if ($report.JobErrors.Count -or $bytes -ne $expectedBytes) { Write-Warning "Incomplete workload: $label; see result.json" }
            } finally {
                if (!$process.HasExited) {
                    try { $null = Invoke-BenchRC 'core/quit' } catch { }
                    if (!$process.WaitForExit(5000)) { $process.Kill(); $process.WaitForExit() }
                }
                $process.Dispose()
            }
        }
    }
}
$reports | Select-Object Case,Workload,Repeat,MiBps,CPUSeconds,PeakWorkingSetBytes | Format-Table -AutoSize
Write-Host "Results: $runRoot"
if (@($reports | Where-Object { $_.JobErrors.Count -or $_.Bytes -ne $_.ExpectedBytes }).Count) { exit 1 }
