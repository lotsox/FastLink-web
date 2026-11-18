# 把本机 Fastlink 客户端内存里的节点同步到 VPS（不访问机场面板，零风控风险）。
# 用法：
#   powershell -NoProfile -ExecutionPolicy Bypass -File tools\sync_to_vps.ps1 `
#       -Vps <VPS 地址> -AdminPass <Web 管理密码> [-WebPort 8080] [-ImportJson <含 clean 节点的 JSON>]
# 说明：
#   - 节点从运行中的客户端进程内存读取（客户端需已连上、节点页已加载）；
#   - 上传后调用 /api/sub/manual 覆写节点，再用 /api/import/client 补回自建节点与链式选择；
#   - 全程不请求面板，因此不会触发订阅风控。
param(
    [Parameter(Mandatory = $true)][string]$Vps,
    [Parameter(Mandatory = $true)][string]$AdminPass,
    [int]$WebPort = 8080,
    [string]$AdminUser = 'admin',
    [string]$ImportJson = '',
    [switch]$Force,
    [string]$SshOpts = '-o BatchMode=yes -o StrictHostKeyChecking=accept-new'
)
$ErrorActionPreference = 'Stop'

$dump = Join-Path $PSScriptRoot 'dump_client_nodes.ps1'
$out = Join-Path $env:TEMP 'flapp_nodes_sync.yaml'
$scpArgs = $SshOpts -split '\s+', 0
$sshArgs = $SshOpts -split '\s+', 0

Write-Host '==> 从客户端内存导出节点'
& powershell -NoProfile -ExecutionPolicy Bypass -File $dump -Out $out | Out-Host
if (-not (Test-Path $out)) { throw "导出失败：$out 不存在" }

Write-Host "==> 上传到 $Vps"
& scp @scpArgs $out "${Vps}:/root/flapp_nodes_sync.yaml"
if ($LASTEXITCODE -ne 0) { throw "scp 失败（退出码 $LASTEXITCODE）" }
if ($ImportJson -and (Test-Path $ImportJson)) {
    & scp @scpArgs $ImportJson "${Vps}:/root/flapp_import_client.json"
    if ($LASTEXITCODE -ne 0) { throw "scp import json 失败" }
}

$script = @'
set -e
B=http://127.0.0.1:__PORT__
# 先验证节点域名能解析：机场轮换域名后常出现 CNAME 无 A 记录，直接覆盖会把线上打断
python3 - <<'PY'
import json, socket, sys, re
t = open('/root/flapp_nodes_sync.yaml', encoding='utf-8').read()
servers = re.findall(r'"server":"([^"]+)"', t)
bad = []
for s in servers[:8]:
    if re.match(r'^[0-9.]+$', s):
        continue
    try:
        socket.getaddrinfo(s, 443)
    except Exception:
        bad.append(s)
print('dns-check: sample=%d bad=%d' % (min(len(servers), 8), len(bad)))
if bad:
    print('  unresolvable: ' + ', '.join(sorted(set(bad))[:3]))
    if '__FORCE__' != '1':
        print('  中止：新节点域名无法解析，加 -Force 可强制覆盖')
        sys.exit(2)
PY
curl -sS -c /tmp/c.txt -H 'Content-Type: application/json' \
  -d '{"username":"__ADMIN_USER__","password":"__ADMIN_PASS__"}' $B/api/login >/dev/null
python3 -c "import json;t=open('/root/flapp_nodes_sync.yaml',encoding='utf-8').read();json.dump({'text':t},open('/tmp/nodes.json','w'),ensure_ascii=False)"
echo -n 'nodes -> '
curl -sS -b /tmp/c.txt -H 'Content-Type: application/json' --data-binary @/tmp/nodes.json $B/api/sub/manual
echo
if [ -f /root/flapp_import_client.json ]; then
  echo -n 'clean+chain -> '
  curl -sS -b /tmp/c.txt -H 'Content-Type: application/json' --data-binary @/root/flapp_import_client.json $B/api/import/client
  echo
fi
curl -sS -b /tmp/c.txt $B/api/state | python3 -c "import sys,json;d=json.load(sys.stdin);print('state: nodes',len(d['nodes']),'chain',d['chain']['entry'],'->',d['chain']['exit'])"
curl -sS -b /tmp/c.txt -X POST "$B/api/engine?action=restart" >/dev/null; sleep 4
curl -sS -b /tmp/c.txt -X POST $B/api/health; echo
'@

$script = $script.Replace('__PORT__', "$WebPort").Replace('__ADMIN_USER__', $AdminUser).Replace('__ADMIN_PASS__', $AdminPass).Replace('__FORCE__', $(if ($Force) { '1' } else { '0' }))

Write-Host '==> 远端导入'
$script | & ssh @sshArgs $Vps 'bash -s'
if ($LASTEXITCODE -ne 0) { throw "远端导入失败（退出码 $LASTEXITCODE）" }
Write-Host '==> 完成'
