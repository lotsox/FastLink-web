# 从"正在运行"的 Fastlink 客户端内存中导出节点列表（Windows）
#
# 背景：客户端的面板接口路径是混淆的（/api-v2/<随机串>、/v2/feed/access-token），
# 且订阅链接是一次性的，重放会 404。但客户端连接成功后会把完整节点列表
# （mihomo Clash 配置）留在进程内存里，直接从内存取即可。
#
# 用法（PowerShell，普通权限即可，需客户端已登录并显示节点）：
#   powershell -NoProfile -ExecutionPolicy Bypass -File dump_client_nodes.ps1 -Out nodes.yaml
#
# 输出可直接粘进 flapp-web 的「手动导入」文本框，或保存为订阅文件。

param(
    [string]$Out = "nodes.yaml",
    [string]$ProcessName = "Fastlink"
)

$ErrorActionPreference = "Stop"

Add-Type @"
using System;
using System.Runtime.InteropServices;
public class MemScan {
    [DllImport("kernel32.dll")] public static extern IntPtr OpenProcess(int access, bool inherit, int pid);
    [DllImport("kernel32.dll")] public static extern bool ReadProcessMemory(IntPtr h, IntPtr addr, byte[] buf, int size, out int read);
    [DllImport("kernel32.dll")] public static extern int VirtualQueryEx(IntPtr h, IntPtr addr, out MEMINFO mi, int len);
    [DllImport("kernel32.dll")] public static extern bool CloseHandle(IntPtr h);
    [StructLayout(LayoutKind.Sequential)]
    public struct MEMINFO {
        public IntPtr BaseAddress; public IntPtr AllocationBase; public uint AllocationProtect;
        public IntPtr RegionSize; public uint State; public uint Protect; public uint Type;
    }
}
"@

$proc = Get-Process -Name $ProcessName -ErrorAction SilentlyContinue
if (-not $proc) { Write-Error "未找到进程 $ProcessName，请先启动客户端并登录"; exit 1 }

$h = [MemScan]::OpenProcess(0x0410, $false, $proc.Id)   # QUERY_INFORMATION | VM_READ
if ($h -eq [IntPtr]::Zero) { Write-Error "无法打开进程（权限不足）"; exit 1 }

$addr = [IntPtr]::Zero
$candidates = New-Object System.Collections.Generic.List[string]

while ($true) {
    $mi = New-Object MemScan+MEMINFO
    if ([MemScan]::VirtualQueryEx($h, $addr, [ref]$mi, [Runtime.InteropServices.Marshal]::SizeOf($mi)) -eq 0) { break }
    $size = [int64]$mi.RegionSize
    if ($mi.State -eq 0x1000 -and $size -le 134217728 -and
        (($mi.Protect -band 0xFF) -in 0x04, 0x02, 0x20, 0x40)) {
        $buf = New-Object byte[] $size
        $read = 0
        if ([MemScan]::ReadProcessMemory($h, $mi.BaseAddress, $buf, $size, [ref]$read) -and $read -gt 256) {
            $txt = [Text.Encoding]::UTF8.GetString($buf, 0, $read)
            $idx = $txt.IndexOf("proxies:")
            if ($idx -ge 0) {
                $seg = $txt.Substring($idx, [Math]::Min(400000, $txt.Length - $idx))
                $lines = $seg -split "`n"
                if ($lines.Count -gt 2 -and $lines[1].TrimStart().StartsWith("- {")) {
                    $candidates.Add($seg)
                }
            }
        }
    }
    $next = [IntPtr]([int64]$mi.BaseAddress + $size)
    if ([int64]$next -le [int64]$addr) { break }
    $addr = $next
}
[MemScan]::CloseHandle($h) | Out-Null

if ($candidates.Count -eq 0) { Write-Error "内存中未找到节点列表：请确认客户端已连接、节点页面已加载"; exit 1 }

# 取最长的候选块（通常是最完整的一份）
$best = $candidates | Sort-Object Length -Descending | Select-Object -First 1
$lines = $best -split "`n"
$nodes = New-Object System.Collections.Generic.List[string]
$seen = New-Object System.Collections.Generic.HashSet[string]

foreach ($ln in ($lines | Select-Object -Skip 1)) {
    $s = $ln.Trim()
    if (-not $s.StartsWith("- {")) { break }
    $json = $s.Substring(2)
    try {
        $o = $json | ConvertFrom-Json
    } catch { continue }
    if (-not $o.name) { continue }
    if (-not $seen.Add([string]$o.name)) { continue }
    $nodes.Add("  - " + $json)
}

if ($nodes.Count -eq 0) { Write-Error "解析到 0 个节点"; exit 1 }

$yaml = "proxies:`n" + ($nodes -join "`n") + "`n"
[IO.File]::WriteAllText((Resolve-Path -LiteralPath (Split-Path -Parent $Out)).Path + "\" + (Split-Path -Leaf $Out), $yaml, (New-Object Text.UTF8Encoding($false)))

Write-Host "已导出 $($nodes.Count) 个节点 -> $Out"
Write-Host "下一步：在 flapp-web 的「概览 → 手动导入」里粘贴该文件内容，或把 YAML 保存为订阅后填订阅地址。"
