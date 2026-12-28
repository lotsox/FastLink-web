<#
从 Fastlink 客户端同步最新节点到 flapp-web（发现源兜底脚本）。

背景：机场节点域名会周期性轮换（旧域名在公网 DNS 变成 NXDOMAIN），订阅
token 又多为一次性/短时效；flapp-web 自己拿不到新域名时，会随旧域名一起
失效。本脚本在 Fastlink 客户端运行（或按需自动拉起）时，从客户端进程内存
导出最新节点 YAML，仅在目标节点的节点域名发生变化时同步：

  - 本地 WSL 部署点：Web API（POST /api/sub/manual，需要管理口令）
  - 远程 3.89 部署点：SSH 停服务 → `flapp-web -import-nodes` → 起服务
    （不需要 Web 管理口令，命令在远端本机执行，不暴露端口）

定时任务下（每 10 分钟）：本地 flapp-web 不健康且客户端未运行时，会在冷却
时间后自动拉起 Fastlink 客户端（仅当前用户登录会话内有效）。

用法：
  powershell -NoProfile -ExecutionPolicy Bypass -File tools\sync_client_nodes.ps1
  可加 -Force（强制同步）/ -DryRun / -NoLaunchClient

配置文件（机器本地，不要入库）默认：%APPDATA%\flapp-sync\config.json
{
  "local":  { "url": "http://localhost:8080", "user": "admin", "pass": "..." },
  "remote": { "ssh": "192.168.3.89", "dataDir": "/opt/flapp/data",
              "bin": "/opt/flapp/bin/flapp-web", "service": "flapp-web" },
  "clientExe": "C:\\Program Files (x86)\\Fastlink-极速版\\Fastlink.exe",
  "wslDistro": "kali-linux",
  "autoLaunchClient": true,
  "launchCooldownMinutes": 30
}
#>
param(
    [string]$ConfigPath = (Join-Path $env:APPDATA 'flapp-sync\config.json'),
    [switch]$Force,
    [switch]$DryRun,
    [switch]$NoLaunchClient,
    [int]$WaitSeconds = 60
)

$ErrorActionPreference = 'Stop'

$script:DataDir = Join-Path $env:LOCALAPPDATA 'flapp-sync'
$script:LogPath = Join-Path $script:DataDir 'sync.log'
$script:StatePath = Join-Path $script:DataDir 'state.json'
if (-not (Test-Path -LiteralPath $script:DataDir)) {
    New-Item -ItemType Directory -Path $script:DataDir -Force | Out-Null
}
try {
    if ((Test-Path -LiteralPath $script:LogPath) -and ((Get-Item -LiteralPath $script:LogPath).Length -gt 2MB)) {
        Move-Item -LiteralPath $script:LogPath -Destination ($script:LogPath + '.old') -Force
    }
} catch {}

function Write-Log {
    param([string]$Message)
    $line = '{0} {1}' -f (Get-Date -Format 'yyyy-MM-dd HH:mm:ss'), $Message
    Write-Host $line
    try { Add-Content -LiteralPath $script:LogPath -Value $line -Encoding UTF8 } catch {}
}

# 静默退出（正常无事可做）：不写日志，避免每 10 分钟刷一行
function Exit-Quiet { exit 0 }

if (-not (Test-Path -LiteralPath $ConfigPath)) {
    Write-Log "缺少配置文件: $ConfigPath（跳过同步）"
    exit 1
}
$script:Cfg = Get-Content -LiteralPath $ConfigPath -Raw -Encoding UTF8 | ConvertFrom-Json
$script:LocalCfg = $script:Cfg.local
$script:RemoteCfg = $script:Cfg.remote
$script:Session = $null

function Assert-SafeValue {
    param([string]$Value, [string]$Name)
    if ($Value -notmatch '^[A-Za-z0-9_.:/-]+$') { throw "配置 $Name 含非法字符: $Value" }
}
if ($script:RemoteCfg) {
    Assert-SafeValue $script:RemoteCfg.ssh 'remote.ssh'
    Assert-SafeValue $script:RemoteCfg.dataDir 'remote.dataDir'
    Assert-SafeValue $script:RemoteCfg.bin 'remote.bin'
    Assert-SafeValue $script:RemoteCfg.service 'remote.service'
}
if ($script:Cfg.wslDistro) { Assert-SafeValue $script:Cfg.wslDistro 'wslDistro' }

$script:State = @{ last_launch = 0; last_sync = 0 }
try {
    if (Test-Path -LiteralPath $script:StatePath) {
        $rawState = Get-Content -LiteralPath $script:StatePath -Raw -Encoding UTF8 | ConvertFrom-Json
        if ($rawState.last_launch) { $script:State.last_launch = [int64]$rawState.last_launch }
        if ($rawState.last_sync) { $script:State.last_sync = [int64]$rawState.last_sync }
    }
} catch {}
function Save-State {
    try { ($script:State | ConvertTo-Json) | Set-Content -LiteralPath $script:StatePath -Encoding UTF8 } catch {}
}

function Resolve-OpenSsh {
    param([string]$Name)
    $p = Join-Path $env:SystemRoot ("System32\OpenSSH\" + $Name)
    if (Test-Path -LiteralPath $p) { return $p }
    $c = Get-Command $Name -ErrorAction SilentlyContinue | Select-Object -First 1
    if ($c) { return $c.Source }
    throw "找不到 $Name"
}

function Invoke-LocalApi {
    param([string]$Method, [string]$Path, $Body)
    if (-not $script:LocalCfg) { throw '未配置本地目标' }
    $uri = $script:LocalCfg.url.TrimEnd('/') + $Path
    $p = @{ Uri = $uri; Method = $Method; WebSession = $script:Session; TimeoutSec = 180; ErrorAction = 'Stop' }
    if ($null -ne $Body) {
        $json = $Body | ConvertTo-Json -Depth 6 -Compress
        $p['ContentType'] = 'application/json; charset=utf-8'
        $p['Body'] = [Text.Encoding]::UTF8.GetBytes($json)
    }
    return Invoke-RestMethod @p
}

function Connect-Local {
    if (-not $script:LocalCfg) { return $false }
    try {
        $script:Session = New-Object Microsoft.PowerShell.Commands.WebRequestSession
        $user = 'admin'
        if ($script:LocalCfg.user) { $user = [string]$script:LocalCfg.user }
        $body = @{ username = $user; 'password' = [string]$script:LocalCfg.pass }
        $json = $body | ConvertTo-Json -Compress
        $uri = $script:LocalCfg.url.TrimEnd('/') + '/api/login'
        $r = Invoke-RestMethod -Uri $uri -Method Post -ContentType 'application/json; charset=utf-8' `
            -Body ([Text.Encoding]::UTF8.GetBytes($json)) -WebSession $script:Session -TimeoutSec 15 -ErrorAction Stop
        if (-not $r.ok) { throw '登录返回失败' }
        return $true
    } catch {
        Write-Log ("本地 flapp-web 不可达/登录失败: {0}" -f $_.Exception.Message)
        return $false
    }
}

function Get-LocalState {
    try {
        $st = Invoke-LocalApi -Method Get -Path '/api/state'
        $servers = @($st.nodes | Where-Object { (-not $_.custom) -and $_.server } | ForEach-Object { [string]$_.server } | Sort-Object -Unique)
        return [pscustomobject]@{
            Ok        = $true
            Servers   = $servers
            Running   = [bool]$st.engine.status.running
            HATcp     = [bool]$st.health_a.tcp
            HBTcp     = [bool]$st.health_b.tcp
            CheckedAt = [int64]$st.health_a.checked_at
        }
    } catch {
        Write-Log ("读取本地状态失败: {0}" -f $_.Exception.Message)
        return [pscustomobject]@{ Ok = $false }
    }
}

function Test-LocalHealthy {
    param($State)
    if (-not $State.Ok) { return $false }
    if (-not $State.Running) { return $false }
    if ($State.HATcp -and $State.HBTcp) { return $true }
    $now = [DateTimeOffset]::UtcNow.ToUnixTimeSeconds()
    if (($now - [int64]$State.CheckedAt) -gt 600) {
        try {
            $h = Invoke-LocalApi -Method Post -Path '/api/health'
            return [bool]($h.health_a.tcp -and $h.health_b.tcp)
        } catch {
            Write-Log ("本地健康检查失败: {0}" -f $_.Exception.Message)
        }
    }
    return $false
}

function Test-WslHasRoute {
    if (-not $script:Cfg.wslDistro) { return $true }
    try {
        $out = & wsl.exe -d $script:Cfg.wslDistro -u root sh -c 'ip route 2>/dev/null | grep -q default && echo ok || echo noroute' 2>$null
        return (($out -join ' ') -match 'ok')
    } catch { return $true }
}

function Get-DumpScriptPath {
    $p = Join-Path $PSScriptRoot 'dump_client_nodes.ps1'
    if (Test-Path -LiteralPath $p) { return $p }
    $p2 = Join-Path $script:DataDir 'dump_client_nodes.ps1'
    if (Test-Path -LiteralPath $p2) { return $p2 }
    return $null
}

# 从 Fastlink 进程内存导出节点 YAML（轮询直到成功或超时）
function Get-ClientNodesYaml {
    param([int]$MaxWaitSeconds = 15)
    $dump = Get-DumpScriptPath
    if (-not $dump) { Write-Log '找不到 dump_client_nodes.ps1'; return $null }
    $tmp = Join-Path $env:TEMP ('flapp_nodes_sync_' + [Guid]::NewGuid().ToString('N') + '.yaml')
    $deadline = (Get-Date).AddSeconds($MaxWaitSeconds)
    while ($true) {
        if (Get-Process -Name 'Fastlink' -ErrorAction SilentlyContinue) {
            & powershell.exe -NoProfile -ExecutionPolicy Bypass -File $dump -Out $tmp 2>$null | Out-Null
            if ((Test-Path -LiteralPath $tmp) -and ((Get-Item -LiteralPath $tmp).Length -gt 100)) {
                $txt = [IO.File]::ReadAllText($tmp, [Text.Encoding]::UTF8)
                Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue
                return $txt
            }
        }
        if ((Get-Date) -ge $deadline) { break }
        Start-Sleep -Seconds 3
    }
    Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue
    return $null
}

function Get-ServersFromYaml {
    param([string]$Yaml)
    $set = @{}
    foreach ($m in [regex]::Matches($Yaml, '"server"\s*:\s*"([^"]+)"')) {
        $v = $m.Groups[1].Value
        if ($v) { $set[$v] = $true }
    }
    return @($set.Keys | Sort-Object -Unique)
}

function Join-ServerKey {
    param($Servers)
    return ((@($Servers | Where-Object { $_ } | ForEach-Object { ([string]$_).ToLowerInvariant() } | Sort-Object -Unique)) -join ',')
}

function Get-RemoteSnapshot {
    param($R)
    if (-not $script:SshExe) { $script:SshExe = Resolve-OpenSsh 'ssh.exe' }
    $py = 'import json,subprocess;c=json.load(open("' + $R.dataDir + '/config.json"));ns=c.get("nodes",[]);' +
          'st=subprocess.run(["systemctl","is-active","' + $R.service + '"],capture_output=True,text=True).stdout.strip();' +
          'print(json.dumps({"servers":sorted({n.get("server") for n in ns if (not n.get("custom")) and n.get("server")}),"total":len(ns),"active":st}))'
    $b64 = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($py))
    $out = & $script:SshExe -o BatchMode=yes -o ConnectTimeout=8 $R.ssh ('echo ' + $b64 + ' | base64 -d | sudo -n python3 -') 2>&1
    $lines = @($out | ForEach-Object { [string]$_ } | Where-Object { $_.Trim() -ne '' })
    if ($LASTEXITCODE -ne 0) { throw ('ssh 读取远端配置失败: ' + ($lines -join ' | ')) }
    if ($lines.Count -eq 0) { throw 'ssh 读取远端配置失败: 无输出' }
    return ($lines[$lines.Count - 1] | ConvertFrom-Json)
}

# ---------- 1. 取客户端节点（必要时拉起客户端） ----------

$yaml = $null
$launched = $false
$fastlinkRunning = [bool](Get-Process -Name 'Fastlink' -ErrorAction SilentlyContinue)

if ($fastlinkRunning) {
    $yaml = Get-ClientNodesYaml -MaxWaitSeconds 15
    if (-not $yaml) { Write-Log 'Fastlink 正在运行，但未能从进程内存导出节点（可能刚启动/正在退出）' }
} else {
    if ($NoLaunchClient -or (-not $script:Cfg.autoLaunchClient) -or (-not $script:LocalCfg)) { Exit-Quiet }
    if (-not (Connect-Local)) { Exit-Quiet }
    $st0 = Get-LocalState
    if (-not $st0.Ok) { Exit-Quiet }
    if (Test-LocalHealthy $st0) { Exit-Quiet }

    $now = [DateTimeOffset]::UtcNow.ToUnixTimeSeconds()
    $cooldown = 1800
    if ($script:Cfg.launchCooldownMinutes) { $cooldown = [int64]$script:Cfg.launchCooldownMinutes * 60 }
    if (($now - [int64]$script:State.last_launch) -lt $cooldown) { Exit-Quiet }

    if (-not (Test-WslHasRoute)) {
        Write-Log 'flapp-web 不健康，但 WSL 无默认路由（虚拟网络故障），跳过拉起客户端'
        exit 0
    }
    $clientExe = [string]$script:Cfg.clientExe
    if (-not $clientExe -or (-not (Test-Path -LiteralPath $clientExe))) {
        Write-Log "找不到 Fastlink 客户端: $clientExe"
        exit 0
    }
    if ($DryRun) {
        Write-Log "DRY-RUN 将拉起 Fastlink 客户端并同步节点"
        exit 0
    }
    try {
        Start-Process -FilePath $clientExe | Out-Null
    } catch {
        Write-Log ("拉起 Fastlink 客户端失败: {0}" -f $_.Exception.Message)
        exit 0
    }
    $script:State.last_launch = $now
    Save-State
    $launched = $true
    Write-Log 'flapp-web 不健康且客户端未运行，已拉起 Fastlink 客户端，等待其加载节点'
    $yaml = Get-ClientNodesYaml -MaxWaitSeconds $WaitSeconds
    if (-not $yaml) {
        Write-Log ("等待客户端加载节点超时（{0}s）" -f $WaitSeconds)
        exit 0
    }
}

if (-not $yaml) { Exit-Quiet }
$clientServers = Get-ServersFromYaml $yaml
if ($clientServers.Count -eq 0) {
    Write-Log '导出的节点 YAML 中没有 server 字段，放弃同步'
    exit 0
}
$clientKey = Join-ServerKey $clientServers

$syncedAny = $false

# ---------- 2. 本地 WSL（Web API） ----------

if ($script:LocalCfg) {
    try {
        if (-not $script:Session) {
            if (-not (Connect-Local)) { throw '本地登录失败' }
        }
        $st = Get-LocalState
        if (-not $st.Ok) { throw '读取本地状态失败' }
        $curKey = Join-ServerKey $st.Servers
        $missing = @($clientServers | Where-Object { -not ($st.Servers -contains $_) })
        if ($Force -or ($missing.Count -gt 0)) {
            if ($DryRun) {
                Write-Log ("DRY-RUN 本地需要同步: 当前=[{0}] 客户端=[{1}]" -f $curKey, $clientKey)
            } else {
                Write-Log ("本地节点域名变化，开始同步: 当前=[{0}] 客户端=[{1}]" -f $curKey, $clientKey)
                $resp = Invoke-LocalApi -Method Post -Path '/api/sub/manual' -Body @{ text = $yaml }
                if ($resp.ok) {
                    $syncedAny = $true
                    $st2 = Get-LocalState
                    $key2 = Join-ServerKey $st2.Servers
                    $miss2 = @($clientServers | Where-Object { -not ($st2.Servers -contains $_) })
                    Write-Log ("本地同步完成: nodes={0} applied={1} servers_match={2}" -f $resp.nodes, $resp.applied, ($miss2.Count -eq 0))
                } else {
                    Write-Log ("本地同步失败: {0}" -f (($resp | ConvertTo-Json -Compress)))
                }
            }
        }
    } catch {
        Write-Log ("本地同步异常: {0}" -f $_.Exception.Message)
    }
}

# ---------- 3. 远程 3.89（SSH + CLI 离线导入） ----------

if ($script:RemoteCfg) {
    try {
        $snap = Get-RemoteSnapshot $script:RemoteCfg
        $curServers = @($snap.servers)
        $curKey = Join-ServerKey $curServers
        $missing = @($clientServers | Where-Object { -not ($curServers -contains $_) })
        if ($Force -or ($missing.Count -gt 0)) {
            if ($DryRun) {
                Write-Log ("DRY-RUN 远程 3.89 需要同步: 当前=[{0}] 客户端=[{1}]" -f $curKey, $clientKey)
            } else {
                Write-Log ("远程 3.89 节点域名变化，开始同步: 当前=[{0}] 客户端=[{1}]" -f $curKey, $clientKey)
                if (-not $script:SshExe) { $script:SshExe = Resolve-OpenSsh 'ssh.exe' }
                if (-not $script:ScpExe) { $script:ScpExe = Resolve-OpenSsh 'scp.exe' }
                $tmp = Join-Path $env:TEMP ('flapp_nodes_remote_' + [Guid]::NewGuid().ToString('N') + '.yaml')
                try {
                    [IO.File]::WriteAllText($tmp, $yaml, (New-Object Text.UTF8Encoding($false)))
                    & $script:ScpExe -o BatchMode=yes -o ConnectTimeout=8 $tmp ($script:RemoteCfg.ssh + ':/tmp/flapp_nodes_sync.yaml') 2>$null | Out-Null
                    if ($LASTEXITCODE -ne 0) { throw 'scp 上传节点文件失败' }
                } finally {
                    Remove-Item -LiteralPath $tmp -Force -ErrorAction SilentlyContinue
                }
                $svc = $script:RemoteCfg.service
                $bin = $script:RemoteCfg.bin
                $dd = $script:RemoteCfg.dataDir
                $cmd = "sudo -n systemctl stop $svc; sudo -n $bin -data $dd -import-nodes /tmp/flapp_nodes_sync.yaml; rc=`$?; sudo -n systemctl start $svc; rm -f /tmp/flapp_nodes_sync.yaml; exit `$rc"
                $out = & $script:SshExe -o BatchMode=yes -o ConnectTimeout=8 $script:RemoteCfg.ssh $cmd 2>&1
                $code = $LASTEXITCODE
                $outLine = (($out | Out-String).Trim() -replace "`r?`n", ' | ')
                Write-Log ("远程同步命令结束: exit={0} {1}" -f $code, $outLine)
                if ($code -ne 0) { throw "远程导入返回非零（$code）" }
                $ok = $false
                for ($i = 0; $i -lt 24; $i++) {
                    Start-Sleep -Seconds 5
                    try {
                        $snap2 = Get-RemoteSnapshot $script:RemoteCfg
                        $miss2 = @($clientServers | Where-Object { -not (@($snap2.servers) -contains $_) })
                        if (($snap2.active -eq 'active') -and ($miss2.Count -eq 0)) { $ok = $true; break }
                    } catch {}
                }
                if ($ok) {
                    $syncedAny = $true
                    Write-Log '远程同步完成（service=active，节点域名已对齐）'
                } else {
                    Write-Log '远程同步后等待验证超时（服务可能在探测可用 IP，请稍后检查 3.89 日志）'
                }
            }
        }
    } catch {
        Write-Log ("远程同步异常: {0}" -f $_.Exception.Message)
    }
}

if ($syncedAny) {
    $script:State.last_sync = [DateTimeOffset]::UtcNow.ToUnixTimeSeconds()
    Save-State
}
exit 0
