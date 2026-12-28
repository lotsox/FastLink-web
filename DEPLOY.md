# Flapp Web — 部署交接文档

> 写给接手部署的人/agent。**先看第 3 节的命令，5 分钟就能起服务；再按第 5 节配节点。**
> 版本：代码提交 `452ba6f`（2026-12-15，适配 Fastlink 7.5.1）；本文件随文档提交入仓
> 交付包：`dist/flapp-web-deploy.zip`（12 个文件，见 §1）
> 细节与验收记录：`README.md`、`VERIFICATION.md`；逆向与 7.5.1 取证：`../分析/说明.md` §7

---

## 0. 一句话

Flapp Web = 一个 Go 单二进制 + 内嵌 Web 管理页 + mihomo 内核。它把机场订阅变成你 VPS 上的**带账号密码的 HTTP/SOCKS5 代理**：

```
客户端 ──► VPS:7890  (A 口 · 自动最低延迟节点)   ─┐
客户端 ──► VPS:7891  (B 口 · 链式代理：入口 → 自建落地) ─┴──► mihomo ──► 机场 / 自建节点 ──► 目标网站
管理端 ──► http://VPS:8080  (登录后配置/测速/开关/Clash 链接)
```

---

## 1. 交付物清单（`dist/flapp-web-deploy.zip`）

| 文件 | 说明 |
|---|---|
| `flapp-web-linux-amd64` | Linux x86_64 主程序（7.3 MB，静态） |
| `flapp-web-linux-arm64` | Linux arm64 主程序 |
| `flapp-web.exe` | Windows 版（本机用：`-import-client` 导客户端配置等） |
| `install.sh` | 一键安装脚本（systemd） |
| `flapp-web.service` | systemd 单元模板（install.sh 会用其内容） |
| `Dockerfile` / `docker-compose.yml` | 容器部署（**需要仓库源码**，见 §4） |
| `README.md` / `VERIFICATION.md` / `DEPLOY.md` | 文档（本文件） |
| `tools/dump_client_nodes.ps1` | 从运行中的 Fastlink 客户端内存导出节点 YAML |
| `tools/sync_to_vps.ps1` | 把本机导出的节点推到已部署的 VPS（不碰面板） |

离线内核（GitHub 拉不动时用）：`dist/vendor/mihomo-linux-amd64-compatible-v1.19.34.gz`（22 MB，不在 zip 里，单独拿）。
**包内不含任何节点凭据**；`data/`、`dist/`、`*.zip` 都不进 git。

---

## 2. 服务器要求

| 项 | 要求 |
|---|---|
| 系统 | Linux（Ubuntu 22.04+/Debian 12 等），systemd，bash，curl，`unzip` |
| 架构 | x86_64 或 arm64 |
| 资源 | 1 vCPU / 512 MB 内存足够；磁盘约 100 MB（加上日志） |
| 入站端口 | **8080**（Web 管理）、**7890**（A 口）、**7891**（B 口），TCP。云安全组 + 本机防火墙（ufw/firewalld）都要放行 |
| 出站 | 能访问机场节点域名/IP（必需）；能访问面板/订阅域名（可选，看节点来源） |
| 时间 | 建议设置时区 `Asia/Shanghai`，日志时间更好对 |

> 8080 是管理端，**不要把默认/弱口令暴露在公网**；最好是安全组只放行你的 IP。

---

## 3. 部署（systemd，推荐）

### 3.1 上传并安装

```bash
# 本地（PowerShell 或 bash）
scp dist/flapp-web-deploy.zip root@<VPS_IP>:/root/

# VPS 上
ssh root@<VPS_IP>
unzip -o /root/flapp-web-deploy.zip -d /root/flapp-pkg
cd /root/flapp-pkg
sudo bash install.sh 8080
```

`install.sh` 会：
1. 安装主程序到 `/opt/flapp/bin/flapp-web`；
2. 安装 mihomo 到 `/opt/flapp/data/core/mihomo`（已有则跳过；没有则从 GitHub 下载 v1.19.34，带两个镜像回退）；
3. 写 `/etc/systemd/system/flapp-web.service`（含 `Environment=FLAPP_AUTOSTART=1`）、`systemctl enable` 并 `restart`；
4. 首次安装（无 `/opt/flapp/data/config.json`）时生成 12 位随机管理密码并**打印一次**。

**记下输出的 `密  码 : xxxxxxxxxxxx`**（用户名固定 `admin`，访问 `http://<VPS_IP>:8080`）。

### 3.2 验证

```bash
systemctl is-active flapp-web          # active
ss -lntp | grep -E ':(8080|7890|7891)' # 三个端口都在监听
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8080/   # 200
journalctl -u flapp-web -n 30 --no-pager
```

内核日志：`tail -f /opt/flapp/data/logs/core.log`。

> 端口 7890/7891 在**配置了节点并保存后**才会真正监听（没有节点时内核不启动是正常的）。

### 3.3 mihomo 下载失败时（离线装）

```bash
# 本地 scp vendor 包上去
scp dist/vendor/mihomo-linux-amd64-compatible-v1.19.34.gz root@<VPS_IP>:/root/
# VPS 上
gunzip -c /root/mihomo-linux-amd64-compatible-v1.19.34.gz > /opt/flapp/data/core/mihomo
chmod 0755 /opt/flapp/data/core/mihomo
sudo bash install.sh 8080          # 再跑一次，已存在会跳过下载
```

### 3.4 安全组 / 防火墙

在云控制台放行 TCP 8080/7890/7891（8080 尽量限来源 IP）；如本机开了 ufw：
```bash
ufw allow 8080/tcp && ufw allow 7890/tcp && ufw allow 7891/tcp
```

---

## 4. 部署（Docker，可选）

> compose 的 `build.context: ..` 指向仓库根，**需要源码目录**（release zip 里没有源码，不能直接 build）。

```bash
cd flapp-web
docker compose -f deploy/docker-compose.yml up -d --build
docker compose -f deploy/docker-compose.yml logs -f flapp-web
```

- 端口：`8080` Web、`7890` A、`7891` B；数据卷 `./data:/data`；
- 未用 `-admin-pass` 时，启动日志会打印 `已生成随机 Web 管理密码: xxxxxxxxxxxx`（全新安装及旧配置缺少 admin_hash 都会随机生成），从日志里取；
- 容器内 mihomo 在 `/usr/local/bin/mihomo`（由 `-core` 指定）。

---

## 5. 首次配置（浏览器 `http://<VPS_IP>:8080`）

登录（`admin` + 安装时打印的密码）后，按顺序做四件事：

### 5.1 代理入口（必做）

「**代理入口**」页：

| 字段 | 建议值 |
|---|---|
| 监听地址 | `0.0.0.0` |
| 对外地址（`public_host`） | 你的公网 IP 或域名（Clash 链接导出用它当 `server`；留空 = 用浏览器当前地址） |
| A 端口 | `7890`（自动最低延迟节点） |
| B 端口 | `7891`（链式代理） |
| 用户名 / 口令 | 自己设一组，**不要留空**（留空＝无鉴权开放代理） |

→ 「保存并应用」（会重启内核，连接瞬断约 2 秒）。
概览顶部会出现「对外入口」卡片，显示两口的当前节点/链路，并带复制/Clash 链接按钮。

### 5.2 节点来源（四选一，够用即可）

**A. Clash 订阅链接（推荐先用这个）**
「**节点**」页顶部 → **Clash 订阅**：
- 填订阅地址 → 「拉取并应用」；
- 地址保存在**本机浏览器 localStorage**（每浏览器一份），刷新自动回填；换浏览器会回退到服务端保存的地址；
- 可勾「打开页面时自动拉取」（6 小时节流）；「保留自建节点」默认勾选；
- 注意：拉取会重启内核；订阅服务端返 YAML 还是 base64 节点列表都能解析（失败会自动追加 `flag=clash` / `flag=mihomo` 重试）。
- 机场换域名导致旧订阅失效时，重新填新地址即可。

**B. 手动导入** ：「**节点**」页（或概览 →「登录面板与导入订阅」的折叠区）→ 手动导入：贴订阅 URL、整段 Clash YAML、或一行一个 `ss:// vmess:// trojan:// vless:// hysteria2:// tuic:// socks5:// http://` 链接。

**C. 从原客户端导入（Windows）**：在装了 Fastlink 客户端的 Windows 机器上运行
`flapp-web.exe -import-client`（读 `%APPDATA%\com.flapp.clients.apex\Fastlink-极速版\`，DPAPI+AES-GCM 解密），把输出 JSON 粘到 Web「从本机客户端导入」。7.5.1 起客户端可有多个 profile，程序已按 `currentProfileId` 选当前那个。

**D. 从运行中的客户端内存导节点（7.5.1 当前最可靠）**：
```powershell
# 客户端在运行且已加载节点时（Windows，普通权限）
powershell -NoProfile -ExecutionPolicy Bypass -File tools\dump_client_nodes.ps1 -Out nodes.yaml
```
得到 `nodes.yaml`（Clash YAML，含 72 个节点）→ 粘到 Web 的「手动导入」→ 应用。

> ⚠️ 面板风控：**别反复点「登录面板」**（30 分钟冷却已做）也别批量探测面板域名。
> 面板直连不通时不要强求；用 C/D 拿节点，或等拿到有效订阅链接后用 A。

### 5.3 链式代理（有自建落地节点时）

自建节点（如 `clean`）通常必须经机场中转，**不能单独当出口**。做法：

1. 确保节点列表里有 `clean`（客户端导入或手动导入）；
2. 「**链式代理**」页：出口选 `clean`，勾选「**入口自动选最低延迟节点（动态）**」（第一跳跟随测速结果）；
3. 「保存并应用」。

没有自建节点可跳过这步：B 口即走你在「节点」里选定的节点。

### 5.4 测速与健康

- 「节点」页 → 「全部测速」（12 并发，约 5 秒）；「延迟」列点击可排序（升序/降序/原序）；
- 「自动测速每 __ 小时」可改（单位小时；0=关闭；默认 10 分钟）。改完点「保存间隔」；
- 「概览」→「当前出口与健康」：A/B 当前节点/链路与延迟；`重新检查` 立即测；
- 健康巡检每 10 分钟一次，连续 2 轮都失败会自动重建内核（见 §8 故障）。

---

## 6. 客户端怎么用

### 6.1 通用代理（任何浏览器/系统）

| 项 | 值 |
|---|---|
| 类型 | HTTP 或 SOCKS5（同一端口都支持，mixed） |
| 地址 | `<VPS_IP>` |
| 端口 | `7890`（A 口，自动最快节点）或 `7891`（B 口，链式） |
| 用户名/口令 | §5.1 设的那组 |

```bash
curl -x http://<PROXY_USER>:<PROXY_PASS>@<VPS_IP>:7890 https://www.cloudflare.com/cdn-cgi/trace | grep -E '^(ip|loc)='
```

### 6.2 Clash 客户端（Verge / Mihomo Party / Stash / 手机 Clash…）

概览「对外入口」→ **「复制 A 口 Clash 链接」**（或 B 口）→ 在 Clash 客户端「从 URL 导入」。

- 链接形如 `http://<VPS_IP>:8080/sub/a/<token>`，返回一份 Clash YAML：一个 `SOCKS5`（`udp: true`，默认选中）+ 一个 `HTTP`，都指向 A 口（B 口链接指向 B 口）；
- token 由「端口+代理账号+口令」派生，**改口令后旧链接全部失效**；每口可单独「撤销」；
- 链接含代理口令，等于口令本身：别外发；不想用了点撤销；
- 备注名可在卡片里改（只影响新下载的配置，不影响已分发链接）；
- 若把链接当 Clash 的 **proxy-provider** 用（而不是当配置文件导入）：首次拉取会被还没有节点的空 `select` 组卡住，给 provider 加 `proxy: DIRECT` 即可（README §5.6 有记）；
- 节点页还有「导出 Clash」按钮（全字段导出，抓节点配置用）。

### 6.3 让别的机器自动同步节点（可选）

在有客户端的 Windows 机器上：
```powershell
powershell -File tools\sync_to_vps.ps1 -Vps <VPS_IP> -AdminPass '<ADMIN_PASS>'
```
它从客户端内存导节点 → scp → 调 `/api/sub/manual` 导入（先做 DNS 预检，不碰面板）。

---

## 7. 运维

| 要做的事 | 命令 / 位置 |
|---|---|
| 服务状态 | `systemctl status flapp-web` · `is-active` · `is-enabled` |
| 启停 | `systemctl start/stop/restart flapp-web` |
| 日志 | `journalctl -u flapp-web -f`；内核日志 `/opt/flapp/data/logs/core.log` |
| 配置 | `/opt/flapp/data/config.json`（0600，含所有凭据） |
| 内核 | `/opt/flapp/data/core/mihomo`（可执行）；生成的配置 `/opt/flapp/data/core/config.yaml` |
| 改 Web 端口 | 改 `/etc/systemd/system/flapp-web.service` 里 `-addr 0.0.0.0:8080` → `daemon-reload` → `restart` |
| 改代理端口/账号 | Web「代理入口」→ 保存并应用（会自动重启内核） |
| 改 Web 管理密码 | Web 登录后「修改 Web 登录密码」；或停服务后：`/opt/flapp/bin/flapp-web -data /opt/flapp/data -admin-pass '新口令' -set-only` 再 `start` |
| 备份 | 打包 `/opt/flapp/data/config.json`（+ 需要的话 `data/core/config.yaml`）。**含凭据，备份要限权**；`data/` 不含则无需备份 |
| 升级 | 传新二进制到 `/opt/flapp/bin/flapp-web.new` → `install -m 0755` → `systemctl restart flapp-web`；先 `cp -a` 旧文件留回滚 |
| 回滚 | 用旧二进制替换 → `restart`（配置向下兼容） |
| 重新安装 | 停服务，删 `/opt/flapp/data/config.json` 会连管理密码、节点、口令一起丢——先备份 |

### 7.1 辅助 systemd 服务（`deploy/`，按需安装）

主程序之外的两个独立看护脚本，来自 3.89 实机（2026-12-21 手工部署），默认**不随 `install.sh` 安装**，需要时手工装：

| 服务 | 作用 | 状态（3.89 实测） |
|---|---|---|
| `flapp-a-exit-sync` | 每 2s 比对 `config.json` 的 `chain_auto_entry` / `exit_node` / `entry_nodes` 与内核配置里 `proxy-a` 监听的 `proxy:` 字段；手动出口变更后自动改写 `config.yaml` 并经 mihomo API 热重载 | enabled，活跃 |
| `flapp-noauth-sync` | 检测生成的 `config.yaml` 中的入站 `authentication:` 段并移除后热重载（免认证模式兜底） | 已停用（`d5c690a` 后主程序原生支持空凭据，此脚本不再需要） |

安装方式（目标机）：

```bash
install -m 0755 flapp-a-exit-sync /usr/local/sbin/
install -m 0644 flapp-a-exit-sync.service /etc/systemd/system/
systemctl daemon-reload && systemctl enable --now flapp-a-exit-sync
```

两脚本均依赖 `jq`、`python3`、`curl`；A 口同步脚本可用环境变量 `FLAPP_APP_CONFIG` / `FLAPP_CORE_CONFIG` / `FLAPP_CTRL` / `FLAPP_SYNC_DRY_RUN` 覆盖路径与 dry-run。

### 7.2 客户端节点自动同步（Windows 兜底，补齐发现源）

**为什么需要**：机场节点域名会周期性轮换，旧域名在公共 DNS 变成 NXDOMAIN；订阅 token 又常是一次性/短时效的。
此时引擎的 DoH 兄弟池发现也无从下手（老域名没 CNAME）。唯一稳定源头是 Windows 上能正常联网的
Fastlink 客户端——它刷新订阅后会把最新节点（含新域名）留在进程内存里。

**工具**：`tools/sync_client_nodes.ps1`（复用 `tools/dump_client_nodes.ps1` 扫内存导出 YAML），运行在装有
Fastlink 客户端的 Windows 机器上，每 10 分钟由计划任务执行一次：

1. 客户端在运行 → 导出节点 YAML（服务器没开客户端时，若本地 flapp-web 不健康且过了冷却，会按配置自动拉起客户端）；
2. 读取各部署点当前的机场节点域名，**只在客户端域名未被覆盖时同步**：
   - `local`（WSL 部署点）：Web API `POST /api/sub/manual`；
   - `remote`（如 3.89）：经 SSH 执行 `systemctl stop` → `flapp-web -data <data> -import-nodes <file>` →
     `systemctl start`（不需要 Web 管理口令；导入前自动备份 `config.json.bak-client-*`，合并规则与 Web 手动导入一致：
     保留自建节点与链式引用）；
3. 脚本自身无输出即“无需同步”，动作与错误写入 `%LOCALAPPDATA%\flapp-sync\sync.log`。

**本机配置**（机器本地、**不要入库**）：`%APPDATA%\flapp-sync\config.json`

```json
{
  "local":  { "url": "http://<WSL 的 flapp-web 地址>:8080", "user": "admin", "pass": "<Web 管理口令>" },
  "remote": { "ssh": "192.168.3.89", "dataDir": "/opt/flapp/data",
              "bin": "/opt/flapp/bin/flapp-web", "service": "flapp-web" },
  "clientExe": "C:\\Program Files (x86)\\Fastlink-极速版\\Fastlink.exe",
  "wslDistro": "kali-linux",
  "autoLaunchClient": true,
  "launchCooldownMinutes": 30
}
```

`local` / `remote` / `wslDistro` 均可省略；`autoLaunchClient=false` 或参数 `-NoLaunchClient` 可禁用自动拉起客户端。
部署副本放到 `%LOCALAPPDATA%\flapp-sync\`（连同 `dump_client_nodes.ps1`），注册当前用户计划任务（登录会话内运行，每 10 分钟）：

```powershell
schtasks /Create /F /TN "FlappClientNodeSync" /SC MINUTE /MO 10 /IT /TR "powershell.exe -NoProfile -ExecutionPolicy Bypass -WindowStyle Hidden -File \"$env:LOCALAPPDATA\flapp-sync\sync_client_nodes.ps1\""
```

手动验证：`powershell -NoProfile -ExecutionPolicy Bypass -File tools\sync_client_nodes.ps1 -DryRun`（只打印将要同步的目标）。

> `flapp-web -import-nodes <file>` 是离线导入入口：读 Clash YAML 或分享链接 → 合并到 `data/config.json` 后退出。
> **必须先停服务再执行**（运行中的进程会用内存配置回写覆盖）。

---

## 8. 故障排查

| 现象 | 先查 | 处置 |
|---|---|---|
| 8080 打不开 | `systemctl is-active`；`ss -lntp`；云安全组 | 启动服务/放行端口；外部用 check-host 看 IP 是否全端口黑洞 |
| 登录后全部节点失败 / `API 503/504` | `tail /opt/flapp/data/logs/core.log`；`routes`/`health` | 多为节点域名/IP 轮换：程序会自动探测可达 IP 写 `hosts:`；**7.5.1 的节点域名在公共 DNS 是 NXDOMAIN**，需从客户端取可用边缘 IP → 写进 `config.json` 的 `host_pins`（见 `分析/说明.md` §7）→ 重启 |
| 内核日志 `dns resolve failed: couldn't find ip` | 同上 | 同上；重拉订阅 |
| 更新订阅后链式失效 | 「链式代理」页看出口是否还在 | 导入时勾了「保留自建节点」；自建节点要在列表里且被链式引用 |
| 代理返回 `407` / `403` | 有没有带用户名口令；口令对不对 | 407=无凭据、403=口令错（mihomo authentication） |
| 面板登录失败/超时 | 别连点（30 分钟冷却） | 用 Clash 订阅链接或客户端导出节点 |
| 内核起不来 / 缺 mihomo | `/opt/flapp/data/logs/core.log`；文件是否可执行 | 按 §3.3 离线放 mihomo；`journalctl` 看报错 |
| 改了「对外地址」连接没断 | 正常 | 只改对外地址不会重启内核；改端口/账号才会 |
| 两个口延迟数字不可比 | — | A 口是节点延迟，B 口是整条链延迟，别直接比 |

---

## 9. 安全须知

- `/opt/flapp/data/config.json` 里有：面板 token/账号口令、节点密钥、代理口令、管理密码的哈希。**0600，别进 git，别外发**。
- 管理端 8080 尽量只给固定 IP 访问（安全组白名单）；需要公网时套 HTTPS 反代并改强口令。
- 代理鉴权**不要留空**（空 = 无鉴权开放代理，会被扫）。
- 发出去的 Clash 链接 = 代理口令；泄露就「撤销」，或改口令（全部链接失效）。
- 面板不是必须的：能拿到订阅链接/节点 YAML 就够；面板风控很严时不要反复登录。
- 节点/订阅读到的 JSON/YAML 都可能含凭据，贴到工单/聊天前先脱敏。
- 源码不内置第三方面板域名、远程配置源或 XOR 密钥，也不保留固定管理密码回退值；相关端点按需在 `data/config.json` 配置。

---

## 10. 本版本相对已上线版本的变化（部署时请按 §11 验收）

已部署过的旧 VPS 跑的是 **2026-11-26** 的二进制（`/opt/flapp/bin/flapp-web`，7,069,848 B）。
本次交付包由仓库 `HEAD 452ba6f` 构建，包含 4 个此前未上线的提交：

- WebUI 重做（新的标签/布局/交互）、自定义节点 CRUD、节点全字段 Clash 导出；
- 入站用户名/口令可为空（无鉴权模式，**默认仍要求**，不建议开）；
- A/B 口独立选节点（A 口是 `A_PORT` 组，可单独指定/切换）、B 口校准、真实入口 TCP/UDP 探测；
- `enter/exit` 冷启动与并发安全、`-core`/`-addr` 等部署加固、WSL 内核定位；
- 7.5.1 适配：多 profile 选当前（`currentProfileId`）；面板域名/配置源不再内置，改由 config.json 的 `panel_base` / `panel_extra_domains` / `panel_config_sources` 配置；
- 内置 mihomo 仍是 **v1.19.34**。

**验证过的**：`go vet ./...`、`go test ./...` 全绿（本机）；本地 Windows 用临时目录起过新二进制（登录/state/UI 200）。
**没验证的**：这套新前端/新接口在 Linux VPS 上的端到端。部署后按 §11 走一遍。

---

## 11. 部署后验收清单

- [ ] `systemctl is-enabled flapp-web` = enabled；`is-active` = active
- [ ] `ss -lntp` 见 `:8080`（有节点后 `:7890` `:7891` 也在）
- [ ] `http://<VPS_IP>:8080/` 200，`admin` + 安装时打印的密码能登录
- [ ] 「代理入口」保存后：概览「对外入口」显示 A 口节点与 B 口链路
- [ ] 节点列表 >0（订阅拉取/导入成功），`全部测速` 有 ok 结果
- [ ] `curl -x http://<user>:<pass>@<VPS_IP>:7890 https://www.cloudflare.com/cdn-cgi/trace` → 有 `loc=`；`7891` 同理
- [ ] （可选）Clash 链接复制 → 客户端「从 URL 导入」→ 探测出网
- [ ] （可选）`POST /api/health` 返回 A/B `ok:true`
- [ ] 云安全组只放行了必要的来源（8080 限 IP）

---

## 12. 背景资料

| 想了解 | 看 |
|---|---|
| 客户端逆向结论、功能对照、长期运行模式 | `README.md` §1/§2/§8/§12 |
| 逐项实测与故障复盘（§16 双口、§18 链式自动入口、§21–22 域名轮换与自愈、§26–27 Clash 链接与 7.5.1） | `VERIFICATION.md` |
| 7.5.1 取证（构建身份、节点域名轮换、未解的 DNS 现象） | `../分析/说明.md` §7 |
| 之前一轮的总体交接（含未完成事项与「踩过的坑」） | `C:\Users\zwqje\AppData\Local\Temp\handoff-flapp-web-20261201.md`（仅本机） |

**已知未决（不影响本次部署）**：7.5.1 节点域名在公共 DNS 是 NXDOMAIN 但客户端可连，客户端内部的解析途径没定位；
UDP 只在配置里声明/有探测代码，未做 App 级实链验证；`app.so` 没有旧版基线未做 diff。
