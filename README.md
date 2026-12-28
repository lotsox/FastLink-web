# Flapp Web — 把「Fastlink-极速版」客户端变成 VPS 上的可远程使用的代理网关

对 `原包/flapp-speed.exe` 的逆向结论，以及据此重写出的 Web 端实现。

---

## 1. 逆向结论（原客户端是什么）

| 项 | 结论 | 证据 |
|---|---|---|
| 安装包 | Inno Setup 6.7.0（`Setup data version 6.7.0`，`JR.Inno.Setup` 修改版），安装目录 `C:\Program Files (x86)\Fastlink-极速版` | 安装包尾部头、`unins000.exe`、PE Manifest |
| 客户端框架 | **Flutter for Windows**（`flutter_windows.dll` + `data/app.so` AOT 快照） | 安装目录文件清单、`data/flutter_assets/*` |
| 业务 SDK | `boardsdk`：同时支持 **XBoard / V2Board** 面板（`panel_type: xboard`、`api_prefix: /api/v1`） | `assets/config/config.yaml`、`app.so` 字符串 `package:boardsdk/src/panels/xboard/...` |
| 代理内核 | **mihomo**（Clash.Meta）。`ApexCore.exe` 61.2 MB ≈ 官方 mihomo 61.1 MB，`strings` 含 Go 运行时与 `Meta*` 符号，进程以 `-d <dir> -f <config>` 拉起 | `ApexCore.exe`、`data/app.so` 中 `package:apex_client/core/mihomo/*`、`desktop_mihomo_process.dart` |
| 订阅接口 | `{domain}/api/v1/client/subscribe?token=...`（UA 按 mihomo/Clash 协商，返回 Clash YAML） | `app.so` 字符串 |
| 面板登录 | `POST {domain}/api/v1/passport/auth/login`（email + password） | `boardsdk` 路径串 |
| 域名获取 | 远程配置 `*/remote-config.json`（XOR+Base64），内含面板域名池；实测域名已脱敏 | `app.so` 字符串 + 运行客户端后的 DNS 缓存 |
| 本地数据 | `%APPDATA%\com.flapp.clients.apex\Fastlink-极速版\`：`shared_preferences.json`（账号/订阅/流量）、`proxy_chain.json`（链式代理，`APEX\x02` 加密）、`flutter_secure_storage.dat` | 逐文件解析 |
| 加密格式 | `APEX` + `0x02` + nonce(12) + **AES-GCM**；主密钥由 DPAPI 保护，可完整解密（见 §6） | 已实现并解出真实订阅地址/节点/链式 |
| **7.5.1 复核（2026-12-15）** | FileVersion `7.5.1+1796476839`；新增组件清单 `apex-windows-components.json`（core/helper/wintun 的 size+sha256）与 `ApexHelperService.exe`；内核改为 `-f -`（配置走 stdin，磁盘无运行时配置）；节点仍是 72 个 `anytls`，**只有 `server` 域名轮换**，SNI 与口令未变；面板/订阅域名已轮换（具体域名已脱敏） | 安装目录清单、`-import-client` 解密结果、内存导出逐字段 diff（`分析/说明.md` §7） |
| 链式代理 | 客户端有独立「链式代理」页（`proxy_chain_page.dart`、`chainExitInProvider`、`chainMissingEntry`），语义是 **入口线路 → 出口线路**，由 mihomo 的 `dialer-proxy` 逐级串联实现 | `app.so` 字符串、`proxy_chain.json` |

一句话：**它就是一个 XBoard 机场客户端 = 登录面板 → 拉 Clash 订阅 → 交给 mihomo 跑**。所以完全可以在 VPS 上用同名协议重造，并且把 mihomo 的对外入口做成带账号密码的 HTTP/SOCKS5 代理。

## 2. 本实现（flapp-web）

单个 Go 二进制 + 内嵌 Web UI + 官方 mihomo 内核。

```
浏览器 ──► flapp-web (:8080)
              │  面板登录 / 拉订阅 / 节点管理 / 链式编排
              ▼
         mihomo 内核 ──► mixed(:7890, 带鉴权)
              │
              └─ dialer-proxy: 入口1 → 入口2 → … → 出口 ──► 目标网站
```

### 功能对照

| 原客户端功能 | 本实现 |
|---|---|
| 邮箱 + 密码登录 XBoard/V2Board | ✅ 自动遍历域名池；支持只给订阅地址 |
| 拉取 Clash 订阅（节点列表） | ✅ 透传全部 mihomo 字段（ss/vmess/trojan/vless/hysteria2/tuic/socks5/http） |
| 节点选择 | ✅ Web 列表 + 搜索 + 逐个/全部测速 |
| **自动测速** | ✅ 全量并发测速（12 并发），标出最快节点；后台按设定间隔自动跑（节点页可改，单位小时） |
| **延迟排序** | ✅ 点节点表「延迟」表头循环切换：升序 → 降序 → 原序；未测/失败节点始终排最后 |
| **链式自动入口** | ✅ 勾选后第一跳不再写死，而是走 BEST 组（当前最低延迟节点），出口仍是你选的（如 clean）；自建 http/socks5 节点不会被选为第一跳 |
| **Clash 订阅** | ✅ 节点页顶部直接填 Clash 订阅地址拉取；地址存在浏览器 localStorage，刷新自动恢复；可勾选「打开页面自动拉取」（6 小时节流）；支持 flag=clash 回退 |
| **故障自愈** | ✅ 两口连续 2 轮失败自动重新探测节点 IP 并重建内核（20 分钟冷却）；导入订阅时保留被链式引用的自建节点；导入即重启生效 |
| **节点域名自愈** | ✅ 生成配置前并发探测节点域名的所有候选 IP，只把可达的写进 hosts:；可用 IP 自动缓存（host_cache），可手动 host_pins 覆盖。**域名 NXDOMAIN / 只给出死 IP 时，自动用 DoH 拿 CNAME 并枚举后端池兄弟名**（如 abappls-a01..a15）探测可达 IP，全在本机完成 |
| **双口延迟** | ✅ 「当前出口」卡同时显示 A 口（节点 + 端口 + 延迟）与 B 口（链路 + 端口 + 延迟）；每 10 分钟自动巡检，也可点「重新检查两口延迟」立即测 |
| **入口可见** | ✅ 概览顶部「对外入口」卡片直接展示 A/B 两个口：当前节点/链路、完整代理地址、一键复制、密码默认打码 |
| **Clash 链接（A/B）** | ✅ 一次生成两条 `/sub/<端口>/<token>`：A 口（自动最低延迟）与 B 口（链式）各自一个组，组内同时给 SOCKS5（带 UDP）与 HTTP 两个节点；可改备注名、可单独撤销；改代理口令后所有旧链接立即失效 |
| **双出口** | ✅ A 口 = 自动最低延迟节点（内核 url-test 持续切换）；B 口 = 链式代理（你自定义入口/出口）；两口都带账号密码 |
| **链式代理（中转→落地）** | ✅ 任选 N 个入口节点按序串联到出口，生成 `dialer-proxy` 链，支持 UDP |
| 流量/到期显示 | ✅ 解析 `subscription-userinfo` 与 `user/info` |
| 系统代理 / TUN | 由 VPS 侧入口代理替代（更适合远程使用） |
| 订阅自动更新 | ✅ Web 一键刷新（可配 cron 调 `/api/sub/refresh`）；订阅地址是占位主机（`api.example.com`）时**自动换成面板域名并逐个尝试**；面板不通时自动**经已选节点回环**拉取；内置**定时刷新**（默认 12h，可调 0-720h） |
| 手动导入 | ✅ 贴订阅 URL / Clash YAML / `ss:// vmess:// trojan:// vless:// hysteria2:// tuic:// socks5://` |
| 从原客户端导入 | ✅ `flapp-web -import-client`：DPAPI → AES-256-GCM 解密客户端配置，还原账号、订阅地址、自建节点与链式选择 |
| 进程自愈 | ✅ PID 文件 + 控制接口 secret 双重校验，重启 Web 后自动**接管**未退出的内核 |

### 关键实现点

- `internal/panel`：XBoard/V2Board API 客户端（登录、取订阅地址、拉订阅、探测域名、远程配置 XOR 解码）。
- `internal/subparse`：Clash YAML → 节点；分享链接 → mihomo 节点字段。
- `internal/engine`：
  - 生成 `proxies / proxy-groups / rules`，入口 `mixed-port + authentication`，`allow-lan`；
  - 链式：把出口节点复制一份并写入 `dialer-proxy: <上一跳名>`，多跳时逐级串联；
  - 进程管理带**就绪探测**（等端口真的 listen 才返回成功），失败回传内核日志。
- `internal/webui`：会话 Cookie 鉴权 + 全部管理 API + 单页 UI（内嵌 `embed`）。

## 3. 本地验证结果（Windows，本机）

环境：Windows 11 + Go 1.23 + mihomo v1.19.34；本机另有一个可用的境外出口 `127.0.0.1:7890`（用作"落地节点"替身，因为 Fastlink 面板域名在本机被网络层拦截，见 §6）。

| 验证项 | 结果 |
|---|---|
| Web UI / 静态资源 | `GET /` → 200 |
| 登录鉴权 | 错误密码 401；正确密码下发会话 Cookie；未登录访问 `/api/*` → 401 |
| 节点导入（分享链接解析） | 2 个 socks5 节点导入成功 |
| 链式配置生成 | `CHAIN HOP-A2 → HOP-B2`，配置内生成 `dialer-proxy` 串联 |
| 内核启动自检 | 端口就绪后才返回 success；配置错误时返回内核日志（此前 `ProxyGroup` 自环被正确拒绝） |
| 代理入口鉴权 | 无凭据 → `CONNECT tunnel failed, response 407` |
| **带凭据 + 链式出口访问国外站点** | `curl -x http://demo-user:***@127.0.0.1:17890 https://ipinfo.io/json` → **HTTP 200**，出口 `country: US` |
| **真实机场节点单跳** | 出口=香港-01（anytls）→ **HTTP 200**，`country=HK`，`city=Hong Kong` |
| **真实机场节点双跳链式** | 香港-01 → 美国-01 → **HTTP 200**，`country=US`，`city=Draper`；`/api/runtime` 显示 `CHAIN 香港-01 → 美国-01` |
| 链路真实性 | mihomo `/connections`：`host=www.gstatic.com chains=[CHAIN HOP-A2 → HOP-B2 | PROXY]`；拨号日志 `127.0.0.1:7890 connect error: 127.0.0.1:17891 connect error: ...`（证明先经跳点再拨落地） |

> 本机验证用的是"替身节点"（一个本地 socks5 跳点 + 一个真实境外出口），因为 Fastlink 面板域名与节点在本机网络下不可达（见 §6）。软件链路、鉴权、链式编排、内核管理都已实测通过；换成真实订阅后链路完全一致。
>
> **面板可达性实测（2026-11-18 01:40）**：三个面板候选域名（已脱敏）在本机直连、经境外代理（US 出口）、以及 check-host 的 DE/FR/IN/US 节点全部超时，仅伊朗节点拿到一次 404。即**面板当前对外不可达**（与社区"FASTLINK 疑似跑路"的反馈时间线吻合），因此真实节点未能拉取。程序内的「面板诊断」接口 `/api/panel/diagnose` 可随时复测。

## 4. VPS 部署

> 完整的上线交接步骤（含验收清单、运维、排错、安全）见 [DEPLOY.md](DEPLOY.md)。

### 方式 A：一键脚本（推荐）

```bash
# 上传 flapp-web/deploy 整个目录 + 编译好的 flapp-web-linux-amd64
cd deploy
sudo bash install.sh 8080
```

脚本会：装 `/opt/flapp`、下载 mihomo、写 systemd、开机自启、生成随机管理密码并打印访问地址。

### 方式 B：Docker

```bash
cd flapp-web/deploy
docker compose up -d --build
```

端口：`8080`（Web）、`7890`（代理入口）。

### 方式 C：手动

```bash
mkdir -p /opt/flapp/{bin,data/core,data/logs}
cp flapp-web-linux-amd64 /opt/flapp/bin/flapp-web
curl -fL -o /tmp/m.gz https://github.com/MetaCubeX/mihomo/releases/download/v1.19.34/mihomo-linux-amd64-compatible-v1.19.34.gz
gunzip -c /tmp/m.gz > /opt/flapp/data/core/mihomo && chmod +x /opt/flapp/data/core/mihomo
/opt/flapp/bin/flapp-web -addr 0.0.0.0:8080 -data /opt/flapp/data -admin-pass '你的管理密码'
```

## 5. 使用步骤

1. 打开 `http://VPS_IP:8080`，用 `admin` + 管理密码登录。
2. **概览** → 填面板地址（必填，或先在 data/config.json 配置候选地址）、邮箱、密码 → 「登录并获取订阅」。
   若 VPS 直连面板不通，可在「拉取用上游代理」里填一个能出网的代理，例如 `socks5://127.0.0.1:7890`。
3. **链式代理** → 勾选「入口自动选最低延迟节点」则第一跳跟随测速结果（推荐：自动 → clean）；不勾选则左栏按顺序多选入口节点。右栏选出口 → 「保存并应用」。
   - 只选出口 = 直连落地。
   - 入口 + 出口 = 中转 → 落地（客户端同款语义）。
   - **自建节点（如 `clean`）必须走链式**：它一般只放行机场中转 IP 或对境内直连不通，
     单独当出口用会测速失败（实测返回 503）；必须以机场线路为入口、自建节点为出口。
4. **代理入口** → 设置 A 口（自动最低延迟）、B 口（链式）两个端口与账号密码 → 「保存并应用」。
   概览顶部会自动出现「对外入口」卡片：A 口显示当前延迟最低的节点与 ms，B 口显示你配的链路（如 香港-01 → clean），右侧可直接复制 http://账号:口令@VPS:端口。
   - 例：A=7890、B=7891；curl 的 `-x` 填 `http://<账号>:<口令>@<VPS_IP>:7890` 走最快节点，端口换 `7891` 走你配的链式。
   - 两个口都同时支持 HTTP 与 SOCKS5，共用同一组账号密码。
5. 本地验证：

```bash
curl -x http://用户名:密码@VPS_IP:7890 https://ipinfo.io/json
# 期望看到 country 为落地节点所在国家
```

6. **在 Clash 客户端里直接用 A 口**：概览「对外入口」→「复制 A 口 Clash 链接」，
   在 Clash Verge / ClashX / Mihomo Party 等客户端里「从 URL 导入」该链接即可，
   会得到一个名为「A 口 · 自动选线」的节点（始终由内核选最低延迟线路）。
   - 链接形如 `http://VPS:8080/sub/<token>`，**不校验后台登录**，拿到即可下载配置；
   - 配置里含代理口令，等同口令本身，别外发；口令或账号一改，旧链接立刻失效；
   - 不想用了点「撤销链接」，已下载的配置也会在下一次加载时失效。

浏览器/系统代理：类型 HTTP 或 SOCKS5，地址 `VPS_IP`，端口 `7890`，填同样的用户名密码。

> **面板接口配置（可选）**：源码不内置任何第三方面板域名、远程配置源或 XOR 密钥。需要自动发现或域名回退时，在 `data/config.json` 中配置（或仅在 Web 界面手填 `panel_base`）：
>
> | 字段 | 说明 |
> |---|---|
> | `panel_base` / `panel_extra_domains` | 手动指定的面板地址及额外候选地址列表 |
> | `panel_config_sources` | 远程配置源 URL 列表（按客户端协议拉取域名池，可选） |
> | `panel_xor_keys` | 远程配置为 XOR+Base64 时的候选密钥列表（可选） |
>
> 敏感端点只应放在本机 `data/`（不入库）。

## 6. 从原客户端导入（`-import-client`）

客户端把敏感数据存在两处，均已被逆向并实现：

| 数据 | 位置 | 保护方式 |
|---|---|---|
| 邮箱、面板 token、订阅地址缓存、链式选择 | `%APPDATA%\com.flapp.clients.apex\<AppName>\` 下的 `shared_preferences.json` + `proxy_chain.json` | DPAPI + AES-256-GCM（`APEX\x02` 封装） |
| 主密钥 `apex_profile_file_key_v3`、`xboard_token` | 同目录 `flutter_secure_storage.dat` | Windows DPAPI（当前用户） |

`APEX\x02` 载荷结构：`"APEX" | 0x02 | nonce[12] | AES-GCM(明文+tag)`；
密钥为 `flutter_secure_storage.dat` 中 `apex_profile_file_key_v3` 的 base64 解码（24 字节，即 AES-192-GCM）。

在装有客户端、且客户端能正常工作的机器上执行：

```powershell
flapp-web.exe -import-client
```

输出 JSON（账号、订阅地址、自建节点、链式选择），整段粘到 Web「概览 → 从本机客户端导入」即可。
订阅地址里的 `api.example.com` 是客户端存的占位主机，本程序会自动替换成面板域名
（面板地址 → 额外域名/配置的候选地址逐个尝试），也可以手动改成你确认可达的面板域名。

## 7. 面板拉不到订阅时怎么办

> **两次更正后的结论（2026-11-18 21:20，从运行中客户端内存取证）**：
> 面板 API 前缀就是 **`/api/v1`**，不是混淆路径。客户端实际拼出的请求是
> `https://panel.example.com/api/v1/user/getSubscribe`、
> `/api/v1/client/subscribe?token=…`，另有 `/v2/feed/access-token`；备域 `panel-b.example.com`。
> 也就是此前「前缀未探明」的判断是错的：缺的从来不是路径，而是**面板服务本身可达**。
>
> 同一时段的实测：上列域名本机直连、经香港/台湾/日本/新加坡/美国/英国单节点、
> 经「香港-01 → clean」双跳，**全部超时**（个别路径偶发 nginx 404，随后立刻转超时）。
> 因此面板 API 自动刷新当前无法端到端验证；订阅 token 与面板同域，所以「订阅直链刷新」
> 同样受限。代码路径已在位，面板恢复或换用可达的面板/订阅地址即可直接生效。

面板域名会漂移，也可能只对部分网络放通。程序已内置**自愈拉取**：直连失败且内核在运行时，自动改走「经已选节点回环」（`socks5://用户名:密码@127.0.0.1:<监听端口>`）再试一次，返回里的 `via` 字段会标记 `direct` / `via-node`。

「登录面板」旁边有 **自动发现域名**：需先在 `data/config.json` 配置 `panel_config_sources`（可选 `panel_xor_keys`），按客户端同样的方式（`?t=` 时间戳 + Dart UA + XOR/Base64 解码）拉取域名池，
拿到就填进「面板地址」。找不到说明配置源本身挂了——这时只能手填地址或粘贴订阅链接。

三种兜底（按推荐顺序）：

1. **让内核先跑起来**：只要有一个节点可用，刷新订阅就会自动经该节点拉取（即自愈路径），无需额外配置。
2. **上游代理拉取**：在「概览 → 登录面板」最右侧填「拉取用上游代理」（如 `http://127.0.0.1:7890`、`socks5://...`），面板登录与订阅拉取都会走这个代理。
3. **从运行中的客户端导出节点（最稳）**：在客户端正常显示节点、能连通的 Windows 机器上执行

   ```powershell
   powershell -NoProfile -ExecutionPolicy Bypass -File tools\dump_client_nodes.ps1 -Out nodes.yaml
   ```

   它从客户端进程内存里取出完整节点列表（实测导出 72 个 `anytls` 节点），
   把生成的 YAML 粘进「手动导入」即可。适合订阅链接一次性、无法重放的场景。
4. **自动同步兜底（`tools/sync_client_nodes.ps1`）**：把上面一步做成可定时运行的脚本——
   Fastlink 客户端运行/按需拉起时，从进程内存导出节点 YAML，只在节点域名变化时同步：
   本地 WSL 走 `POST /api/sub/manual`；无 Web 管理口令的部署点（如 3.89）经 SSH
   停服务 → `flapp-web -data <data> -import-nodes <file>` → 起服务（使用与 Web 手动导入
   相同的合并规则，自动保留自建节点与链式引用）。配置与 Windows 计划任务见 `DEPLOY.md` §7.2。
5. **粘贴订阅地址 / 节点文本**：在能连通的机器上复制订阅链接，粘到「手动导入」；或直接贴 `ss:// vmess:// trojan:// vless:// hysteria2:// tuic://` 与整段 Clash YAML。

> 面板是否可达，用「环境自检」按钮或 `GET /api/selfcheck` 查看：内核版本、端口、DNS、以及**直连 / 经节点**两条路径下每个域名的探测结果。

## 8. Token 生命周期与长期运行

### 三种凭据

| 凭据 | 有效期 | 说明 |
|---|---|---|
| API token（`xboard_token`，JWT/HS256） | **3 天**（实测 `exp - iat = 259200s`） | 面板登录返回，客户端用 DPAPI 存；过期后客户端用保存的密码自动重新登录 |
| 订阅 token（`?token=`） | 未知（通常长期，重置订阅才变） | 由 `/user/subscribe` 下发，存在 `subscribeUrl` 里（AES-GCM 加密） |
| 节点密钥（每个节点的 `password`） | 长期（机场换节点/重发订阅才变） | 订阅 YAML 里逐节点携带，**不依赖任何 token** |

### 两种长期运行模式

**A. 节点清单模式（推荐，零 token 维护）**

VPS 只保存节点 YAML（自己导出的文件或手动导入；该文件含节点密钥，不要随部署包分发），运行时不碰面板、不需要任何 token。
节点失效的唯一表现是**全部节点超时**，程序会通过「出口健康」告警：

- 默认每 10 分钟巡检一次当前出口；
- 概览页「出口健康」显示 `正常 121ms（香港-01）` 或 `异常：…`；
- 也可 `POST /api/health` 手动触发。

看到红色时，再回 PC 跑一次 `tools/dump_client_nodes.ps1` 重新导入即可（一条命令，不需要碰 token）；
装好 `tools/sync_client_nodes.ps1` + Windows 计划任务后，这一步也会在检测到不健康时自动完成（见 `DEPLOY.md` §7.2）。

**B. 面板自动刷新模式（需要能打通面板 API）**

Web「概览 → 登录面板」里填：面板地址（填写可达面板域名，或在 data/config.json 配置 panel_extra_domains）、邮箱、密码、API 前缀（默认 `/api/v1`，已实测确认）。
程序会用邮箱+密码重新登录换新 JWT（3 天一次），再取订阅地址、拉取节点，全程不需要人工。
注意：该机场面板服务当前从本机与所有已测出口均不可达（见 §7），此模式要等面板恢复后才能跑通；
若面板下发的订阅地址带占位主机 `api.example.com`，程序会自动替换成登录时用的面板域名。

> 结论：日常用 A 模式即可，B 模式是板面可达时的加分项。

## 9. 已知问题与排查

| 现象 | 原因 / 处理 |
|---|---|
| 拉订阅 404 / 超时 | 面板域名可能漂移；先用原客户端联网一次，再从 `app.so` 或 DNS 缓存取新域名填进「面板地址」。若域名被网络层拦截（多国探测：DE/FR/IN/US 超时，仅个别边缘 404），可换网络或更新候选域名；VPS 在机房网络中通常可达 |
| 面板整体不可达 | 打开 `/api/panel/diagnose`（需登录）或用 `curl -b cookie http://127.0.0.1:8080/api/panel/diagnose` 逐个排查；仍全灭说明机场服务端已下线，只能换机场或等其恢复 |
| 内核启动慢 ~30s | 仅 Windows 本机现象：`allow-lan: true` 绑定 `0.0.0.0` 时被防火墙策略拖住；Linux 上瞬时。程序已做就绪探测，不影响判断 |
| 链式不生效 | 入口节点必须能被**当前机器直连**（它是链路第一跳）；若入口在境内不可直连，换一个入口 |
| 点「登录面板」一直转圈 | 面板不可达。现在最多 30–45 秒返回并列出每个域名的失败原因，不会无限等待；此时改用「手动导入」粘贴订阅链接或节点 YAML |
| 已用/总量为 0、到期时间偏 8 小时 | 用 `flapp-web -import-client` 重新导入；新版从 `flutter.config → profiles[0].subscriptionInfo` 取真实的上传/下载/总量/到期 |
| 打开 Web 空白 | 确认端口放通：`ufw allow 8080/tcp` |
| 日志 | Web「日志」页；或 `tail -f /opt/flapp/data/logs/core.log` |

## 10. 安全建议

- 首次部署后立即在「代理入口」页改掉默认管理密码。
- 代理入口务必保留用户名/密码（默认已开启）。
- 建议只对可信 IP 开放 `8080`，或前面套 Nginx + HTTPS。
- `data/config.json` 内含面板凭据与订阅地址，权限 600，勿外传。

## 11. 目录结构

```
flapp-web/
├── main.go                     入口（-addr -data -core -admin-pass -set-only）
├── internal/
│   ├── store/                  配置持久化 + PBKDF2 口令
│   ├── panel/                  XBoard/V2Board API + 订阅抓取 + 远程配置解码
│   ├── clientimport/           原客户端配置解密（DPAPI + AES-GCM）
│   ├── subparse/               Clash YAML / 分享链接 解析
│   ├── engine/                 mihomo 配置生成（含链式）+ 进程管理 + API
│   └── webui/                  路由、会话、内嵌前端（assets/）
├── tools/                      dump_client_nodes.ps1（从运行中客户端内存导出节点）
└── deploy/                     install.sh / Dockerfile / compose / systemd
```

## 12. 长期运行（不用 Web 控制台）

三种入口按「风险从低到高」排列：

| 方式 | 命令 | 说明 |
|---|---|---|
| **节点同步（推荐）** | `tools\sync_to_vps.ps1 -Vps <IP> -AdminPass <密码>` | 在能连面板的机器上，从官方客户端内存导出节点推到 VPS。**不访问面板**，零风控风险 |
| **CLI 登录** | `flapp-web -data ./data -import-creds` 然后 `-panel-login` | 账号密码从客户端读出、落进 config.json；登录成功即写入订阅地址与节点 |
| Web 控制台 | 浏览器 8080 | 只在排障时用；面板登录按钮不要反复点 |

命令细节：

```bash
# 1) 从本机客户端读出邮箱+密码（密码不打印）
flapp-web -data /opt/flapp/data -import-creds

# 2) 用账号密码登录面板并拉节点（不需要 Web）
flapp-web -data /opt/flapp/data -panel-login
```

守护进程在订阅刷新失败、且已保存账号密码时，会**冷却 6 小时**才重登一次面板，避免触发风控。

> 现实约束：面板按客户端指纹 + 来源 IP 做风控。实测官方客户端能刷新，而本程序从本机/机房 IP 登录一律 404 或超时。
> 因此「长期自动刷新」最稳的做法是把刷新放在官方客户端所在的那台机器上，用 `sync_to_vps.ps1` 推节点到 VPS。
>
> 另一个坑：机场轮换节点域名后可能出现 CNAME 指向无 A 记录的目标，直接同步会把线上打断；
> `sync_to_vps.ps1` 会先做 DNS 预检，解析失败默认中止（确认要覆盖再加 `-Force`）。
