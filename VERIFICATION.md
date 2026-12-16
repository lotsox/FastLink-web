# 本机验证记录（Windows 11 / Go 1.23 / mihomo v1.19.34）
> 注：后续安全修复已移除源码中硬编码的测试凭据、第三方域名、远程配置源、XOR 候选密钥，并对历史实测记录中的域名/公网 IP/用户名脱敏；相关端点改为在 data/config.json 中配置。


时间：2026-11-18 01:20–01:45（UTC+8）
程序：`flapp-web.exe -addr 127.0.0.1:18080 -data ./data`
说明：本机用两个「替身节点」验证链路机制——
`HOP-A2 = socks5://127.0.0.1:17891`（本地第二个 mihomo，模拟入口线路）、
`HOP-B2 = socks5://127.0.0.1:7890`（本机既有境外出口，模拟落地线路）。

## 1. Web 与会话

```
GET /                      -> 200
GET /api/state (未登录)     -> 401
POST /api/login 正确口令    -> {"ok":true} + Set-Cookie: flapp_sess
```

## 2. 节点导入与链式配置

```
POST /api/sub/manual  {"text":"socks5://127.0.0.1:17891#HOP-A2\nsocks5://127.0.0.1:7890#HOP-B2"}
  -> {"ok":true,"nodes":2,"source":"manual"}

POST /api/chain {"exit":"HOP-B2","entries":["HOP-A2"]}
  -> {"ok":true,"chain":"CHAIN HOP-A2 → HOP-B2","message":"已保存并重启内核"}
```

生成的 `data/core/config.yaml` 片段（链式由 `dialer-proxy` 逐级串起）：

```yaml
proxies:
    - {name: HOP-A2, type: socks5, server: 127.0.0.1, port: 17891, udp: true}
    - {name: HOP-B2, type: socks5, server: 127.0.0.1, port: 7890,  udp: true}
    - {name: CHAIN HOP-A2 → HOP-B2-hop1, type: socks5, server: 127.0.0.1, port: 17891}
    - {name: CHAIN HOP-A2 → HOP-B2, type: socks5, server: 127.0.0.1, port: 7890,
       dialer-proxy: CHAIN HOP-A2 → HOP-B2-hop1}
mixed-port: 17890
authentication: ["demo-user:***"]
allow-lan: true
external-controller: 127.0.0.1:19090
rules: [..., "MATCH,PROXY"]
```

## 3. 代理入口鉴权

```
curl -x http://127.0.0.1:17890 https://ipinfo.io/json
  -> curl: (56) CONNECT tunnel failed, response 407      # 未带凭据被拒

curl -x http://demo-user:***@127.0.0.1:17890 https://ipinfo.io/json
  -> HTTP 200 {"ip":"…","country":"US","org":"AS55201 SkyQuantum Internet Service",
                "city":"Houston","timezone":"America/Chicago"}
```

## 4. 链式真实走通（正面）

```
POST /api/node/delay {"name":"CHAIN HOP-A2 → HOP-B2"} -> {"ok":true,"delay":391}
POST /api/node/delay {"name":"HOP-B2"}                -> {"ok":true,"delay":814}

GET /api/runtime
  PROXY [Selector] now=CHAIN HOP-A2 → HOP-B2
  AUTO  [URLTest]  now=HOP-B2
```

mihomo `/connections` 抓到的连接链（请求 `https://www.gstatic.com/generate_204`）：

```
host=www.gstatic.com  chains=[CHAIN HOP-A2 → HOP-B2 | PROXY]  rule=Match
host=(跳点拨号)        chains=[CHAIN HOP-A2 → HOP-B2-hop1]
```

## 5. 链式反向证明（停掉跳点 A）

停掉 17891 后再访问，内核日志点名跳点，证明落地的拨号确实经过跳点：

```
[TCP] dial PROXY (match Match/) 127.0.0.1:60069 --> ipinfo.io:443 error:
  127.0.0.1:7890 connect error: 127.0.0.1:17891 connect error:
  dial tcp 127.0.0.1:17891: connectex: No connection could be made because the target machine actively refused it.
```

恢复跳点后立刻恢复 200（见 §3）。

## 6. 内核管理

```
启动：端口未就绪不返回成功（就绪探测，最多 45s），失败回传内核日志
配置错误示例：ProxyGroup 自环 -> "内核启动失败：… loop is detected in ProxyGroup"
端口冲突示例：-> {"error":"端口 17890 已被占用（可能是上次残留的内核进程），请先结束进程或换端口"}
GET /api/config.yaml -> 200，导出完整 mihomo 配置（2.2 KB）
```

## 6.1 内核接管（进程自愈）

只杀 Web 进程、保留内核，再启动 Web：

```
start  -> running=True pid=17556   （写入 data/core/core.pid = 17556）
kill flapp-web（mihomo 仍在）
重启   -> app.err: "已接管上次运行的内核进程"
GET /api/state -> running=True pid=17556
stop   -> running=False，mihomo 进程数 0，pid 文件已删除
```

## 6.2 自愈拉取（面板被墙时经节点回环）

把订阅地址换成一个"直连被墙、经节点可达"的 URL（`https://www.youtube.com/robots.txt`）：

```json
{"ok":true,"nodes":2,"source":"url","via":"via-node",
 "warn":"订阅解析失败: …（内容不是订阅，符合预期）"}
```

说明：直连失败（`An attempt was made to access a socket in a way forbidden by its access permissions`）
后，程序自动改走 `socks5://用户名:密码@127.0.0.1:17890`（即经已选节点），成功拿到内容。
`via=via-node` 即证明走的是回环路径。

## 6.3 环境自检

```
GET /api/selfcheck
OK   内核可执行 :: Mihomo Meta v1.19.34 windows amd64 with go1.26.11 …
OK   代理端口监听 :: 127.0.0.1:17890
OK   内核运行 :: pid=…
OK   DNS panel-sub.example.com :: <6 个 IP>
FAIL 面板[direct] panel-sub.example.com :: context deadline exceeded
```

## 7. 面板可达性（为什么没用真实节点）

```
GET /api/panel/diagnose
  https://panel-sub.example.com  -> context deadline exceeded
  https://panel.example.com  -> context deadline exceeded
  https://panel-b.example.com   -> context deadline exceeded

curl 直连：全部 timeout
curl 经境外代理（US 出口）：全部 timeout
check-host 5 个海外节点：DE/FR/IN/US timeout，仅 IR 返回 404
```

结论：面板服务端当前对外不可达，账号订阅无法刷新，因此本机验证使用替身节点。
软件侧到真实订阅只差「面板能连通」这一步。

## 8. 客户端加密配置的解密（`APEX\x02`）

原客户端把订阅地址、链式选择加密落盘。逆向出完整链路并实现（`internal/clientimport`）：

```
flutter_secure_storage.dat  --DPAPI(当前用户)-->  JSON:
  {"apex_profile_file_key_v3":"<base64 24B>", "xboard_token":"...", "xboard_saved_password_v2":"..."}

payload = "APEX" | 0x02 | nonce[12] | AES-GCM(plaintext + tag)
key     = base64_decode(apex_profile_file_key_v3)   # 24 字节 → AES-192-GCM
```

实测解出（`flapp-web.exe -import-client`）：

```json
{
  "email": "<账号邮箱>",
  "subscribe_url": "https://api.example.com/api/v1/client/subscribe?token=T_…",
  "panel_token": "xmJbh…（209 字符）",
  "nodes": [{"name":"clean","type":"http","server":"<自有服务器>","port":5001,
             "username":"<自建节点用户名>","password":"<自建节点密码>","tls":false,"udp":true}],
  "chain": {"entry":"香港-01","exit":"clean"},
  "account": {"plan_name":"特价小流量年付","transfer_limit":53687091200,
              "expire_at":"2026-12-03T22:46:04.000"}
}
```

**结论**：该账号的真实用法是「机场节点 `香港-01`（入口）→ 自建 `clean`（落地）」。
客户端缓存的订阅域名是 `api.example.com` 占位值，面板侧数据已失效。

> 过程中修掉一个真实 bug：DPAPI 解密后 `LocalFree` 早于拷贝，导致读到已释放内存
> （症状：解出的 JSON 前 16 字节是堆指针）。改为先 `copy` 再 `LocalFree`。

## 9. Web 端导入与自动刷新

```
POST /api/import/client  <- -import-client 的 JSON
  -> {"added":0,"skipped":1,"chain":{"entry":null,"exit":"clean"},"ok":true}
GET  /api/state -> account: plan=特价小流量年付 total=53687091200 expire=1796337964 src=client-import

POST /api/sub/auto {"hours":6} -> {"ok":true,"hours":6}
GET  /api/state -> auto_refresh: {"hours":6,"message":""}
```

导入不会覆盖用户已有的链式选择（仅在原本为空时吸收）。

## 10. 关于 404 的更正（2026-11-18 13:5x）

先前把 `/api/v1/guest/comm/config` 等路径的 404 判为"面板下线"，**这是错的**。复核结论：

- 客户端进程当时**保持 4 条到面板 IP 的 443 长连接**，服务是活的；
- 客户端内存里的真实接口是 `/api-v2/<随机串>`、`/v2/feed/access-token`、`fldv1.*` 系列域名，
  并不是 `/api/v1/*`；
- 这类订阅链接是**一次性/短时效**的，重放旧 token 只会得到 nginx 404（默认 vhost 兜底）；
- 客户端缓存的 `subscribeUrl` 是 `api.example.com` 占位值，直接拿来请求必然 404。

结论：404 是**路径与一次性 token** 的问题，不是服务下线。

## 11. 真实账号的端到端验证（本轮补上）

从**运行中的客户端内存**导出节点列表（`tools/dump_client_nodes.ps1`）：

```
已导出 72 个节点 -> nodes_from_client.yaml
类型：anytls × 72（香港 / 台湾 / 新加坡 / 日本 / 美国 / 英国 / 马来西亚 / 土耳其）
服务器：node-a.example.net:141xx
```

导入本系统后，经**带账号密码的代理入口**访问外网：

| 场景 | 结果 |
|---|---|
| 单跳 出口=香港-01 | `http=200`，`country=HK`，`city=Hong Kong`，IP `REDACTED_IP` |
| **双跳 香港-01 → 美国-01** | `http=200`，`country=US`，`city=Draper`，IP `REDACTED_IP` |
| `/api/runtime` | `PROXY now=CHAIN 香港-01 → 美国-01` |
| 节点测速 | 香港-01 `273ms`、新加坡-01 `289ms` |

即：**真实机场节点 + 真实两跳链式 + 带鉴权的对外代理入口，全链路已在本机实测通过。**

## 12. 本轮补证（2026-11-18 20:30–21:25）

### 12.1 面板 API 的真实域名与端点（运行中客户端内存取证）

工具：`分析/脚本/memscan_api.ps1`（只读 `OpenProcess`，不改动目标进程）。在客户端运行状态下命中：

```
/api/v1/client/subscribe?token=…
https://panel.example.com/api/v1/user/getSubscribe
https://panel.example.com/v2/feed/access-token
https://panel-b.example.com/api/v1/user/info
/passport/auth/login、/passport/auth/token2Login、/passport/auth/register …
远程配置源（带 ?t= 缓存戳）：cdn-config-1.example.com/remote-config.json、
  cdn-config-4.example.com:59991/remote-config.json、以及一个 IPv6 字面量源
```

结论：**API 前缀就是 `/api/v1`**，客户端并没有使用混淆前缀；此前「前缀未探明」的判断作废。
DNS 侧 `panel.example.com` 还有 CNAME `panel-cname.example.com`（6 个 A 记录）。

### 12.2 面板可达性矩阵（本轮全部失败）

| 路径 | 结果 |
|---|---|
| 本机直连 `panel.example.com` | `context deadline exceeded` |
| 经 香港-01 / 台湾-01 / 日本-01 / 新加坡-01 / 美国-01 / 英国-01 | 全部超时 |
| 经 `CHAIN 香港-01 → clean`（美国出口） | 超时 |
| `http://panel.example.com`（80 端口） | mihomo 回 `502`（隧道建立失败） |
| `panel-b.example.com` 同上 | 超时 |
| 远程配置 CDN `cdno01/apisa/tcdn` 的 `/remote-config.json` | `404`（文件已撤） |
| 客户端自身 | 启动后 `lastUpdateDate` 仍为 13:54:53，未能刷新 ← 与"面板不可达"一致 |

即：**面板服务侧当前不可达，与代码路径无关**。订阅 token 与面板同域，订阅直链刷新同样无从验证。

### 12.3 订阅地址占位主机改写（新功能实测）

```
POST /api/sub/manual {"url":"https://api.example.com/api/v1/client/subscribe?token=T_deadbeef"}
-> 502，errors 里依次尝试 4 个候选：
   api.example.com / panel.example.com / panel-b.example.com / panel-sub.example.com
```

旧版本只会请求 `api.example.com` 直接失败；现在会把客户端缓存的占位主机换成面板域名逐个试，
成功时把可用地址回写到 `subscribe_url`，供定时任务复用。

### 12.4 自建 `clean` 节点的链式验证（用户诉求 2）

```
导入 clean（http，:5001）           -> nodes=73
POST /api/chain {exit:clean, entries:[香港-01]} -> CHAIN 香港-01 → clean，"已保存并重启内核"
POST /api/node/delay {name:"clean"}             -> API 503（单独直连不可用）
POST /api/node/delay {name:"CHAIN 香港-01 → clean"} -> delay=2655ms
经代理入口 GET https://ipinfo.io/json            -> 200
   ip=clean 服务器公网 IP，country=US，city=Houston，org=AS55201 SkyQuantum
自愈拉取（经该链）                               -> via=via-node 成功
```

结论：`clean` 单独当出口不通、以机场线路为入口的链式可用，与用户描述一致；
程序侧无需改代码，只需保留入口节点（README §5 已写明规则）。

### 12.5 本轮代码改动

| 文件 | 改动 |
|---|---|
| `internal/panel/panel.go` | 面板候选域名改由 config.json（panel_base / panel_extra_domains / panel_config_sources）注入；新增 `IsPlaceholderHost` / `ReplaceHost`（非占位地址原样返回） |
| `internal/panel/panel_test.go` | 新增单元测试：`go test ./internal/panel` 通过 |
| `internal/webui/server.go` | 订阅刷新 / 手动导入 / 定时刷新 / 面板登录统一走「候选地址」：占位主机按 面板地址→额外域名/配置候选 逐个替换，成功即回写 `subscribe_url`；`/api/chain` 对「自建出口但没选入口」给出提示 |
| `dist/package/` | Windows、linux-amd64、linux-arm64 三个产物重建；`go vet ./...` 干净 |


## 13. VPS 实机部署与 UI 修正（2026-11-18 22:20–22:50）

目标机：`REDACTED_IP`，Ubuntu 26.04 LTS / x86_64 / 1.7G 内存，`8080` 与 `7890` 空闲，无 docker，ufw 未启用。

### 13.1 部署

```
scp flapp-web-deploy.zip -> /root ; unzip -> /root/flapp-pkg ; bash install.sh 8080
```

- `install.sh` 的 GitHub 下载 mihomo 卡住（`objects.githubusercontent.com` 慢），
  改用包自带的 `dist/vendor/mihomo-linux-amd64-compatible-v1.19.34.gz` 预置到
  `/opt/flapp/data/core/mihomo` 后重跑脚本，跳过下载步骤。
- 结果：`systemctl status flapp-web` active，`*:8080` / `*:7890` 已监听。

### 13.2 端到端实测（VPS 侧 + 外网侧）

| 项 | 结果 |
|---|---|
| 节点导入 | `nodes_from_client.yaml` → 72 个；再导入 client JSON → +`clean`，共 73 |
| 链式 | `CHAIN 香港-01 → clean`，`/api/health` 321ms |
| 代理 HTTP + 正确凭据 | `200`，出口 `US / Houston`（clean 服务器） |
| 代理 HTTP 无凭据 | `407` |
| 代理 HTTP 错密码 | `403` |
| 代理 SOCKS5 + 正确凭据 | `200` |
| 从我方机器经 `VPS:7890` 访问 `ipinfo.io` | `200`，`country=US` |
| 公网端口连通性 | `7890` / `8080` 均可从外部 TCP 建连 |

### 13.3 面板在 VPS 上的可达性（再次确认）

```
GET /api/v1/guest/comm/config            -> 404  nginx/1.30.5   0.11s
GET /api/v1/passport/auth/login          -> 404
GET /api/v1/user/getSubscribe            -> 404
GET /v2/feed/access-token                -> 404
GET /api/v1/client/subscribe?token=…     -> CN 边缘超时 / 海外边缘 404 nginx/1.31.6
DNS：@1.1.1.1 -> panel-overseas（1 IP）；@8.8.8.8 / @223.5.5.5 / @119.29.29.29 -> panel-cn（6 IP）
逐个 IP --resolve 探测：全部 nginx 默认站 404
```

即：**面板 vhost 在 CDN 上已不存在**，与出口位置无关。节点链路不受影响。

### 13.4 本轮 UI / 后端修正

| 问题 | 修正 |
|---|---|
| 「尚未配置订阅地址，请先登录面板」与 Web 管理登录混淆 | 返回值拆成 `error` + `hint`，明确“面板登录 ≠ Web 登录，面板不可达时请粘贴订阅链接” |
| 点「登录面板」一直转圈 | 面板登录改 fail-fast：每域名 10s、总上限 45s，实测 30s 返回；错误带上 `hint` |
| 已用 / 总量 显示为 0 | `clientimport` 增读 `flutter.config → profiles[0].subscriptionInfo`（upload/download/total/expire），重新导入后显示 `7.40 GiB / 50 GiB`，到期 `2026-12-03 22:46` |
| 登录失败原因不可读 | 前端 `#panelMsg` 改为多行展示（`white-space: pre-line`），逐条列出每个域名/路径的失败原因 |

## 14. 复核逆向产物：面板域名到底在不在客户端里（2026-11-18 22:55）

用户质疑「链接是不是你写错了」，于是把逆向产物重新逐项核了一遍：

| 位置 | 检索方式 | 结果 |
|---|---|---|
| `data/app.so` | 全文搜面板域名/配置源关键字（已脱敏） | **0 命中**；仅有 3 个远程配置源域名（已脱敏），没有面板域名 |
| `shared_preferences.json` → `flutter.config.profiles[0].url` | `APEX` 解密 | `https://api.example.com/api/v1/client/subscribe?token=T_…`（host 是占位值） |
| 同上 → `xboard_domain_subscription.subscribeUrl` | `APEX` 解密 | 同上形态，**另一个 token** |
| `proxy_chain.json` | `APEX` 解密 | 只有 `clean` 节点与「香港-01 → clean」，无 URL |
| 三个远程配置源（含 `?t=` 时间戳、Dart UA、`:59991` 变体） | 实请求 | `reset by peer` / `404`，全部失败 |
| 客户端自身 | 运行 2 分钟后读取 `lastUpdateDate` | 仍停在 13:54:53，**它自己也刷不动** |

结论：**面板域名只存在于「一次成功的 `remote-config.json` 下发」中，客户端不落盘**。
`api.example.com` 是面板下发的占位 host，运行时由客户端用域名池替换——域名池现在拿不到。

### 14.1 新增：按客户端方式发现域名

`internal/panel` 新增 `DiscoverDomains`：对 3 个配置源附 `?t=<毫秒时间戳>`、UA 用 `Dart/3.9 (dart:io)`，
按 `XOR + Base64` 解码（内置候选密钥表），返回 `domains / api_prefix / panel_type`。
Web 侧新增 `POST /api/panel/discover` 与「自动发现域名」按钮；「登录面板」在地址留空时也会先走这一步。

实测（VPS，耗时 1s）：

```
{"ok":false,"error":"远程配置源全部不可达，拿不到面板域名",
 "errors":[
   {"source":"https://cdn-config-1.example.com/remote-config.json","error":"read: connection reset by peer"},
   {"source":"https://cdn-config-2.example.com/remote-config.json","error":"HTTP 404 (153 字节)"},
   {"source":"https://cdn-config-3.example.com/remote-config.json","error":"HTTP 404 (153 字节)"}]}
```

即：实现已与客户端同构，失败点是配置源本身不可用，不是路径/参数写错。

## 15. 长期运行三种入口与今晚的实测结论（2026-11-18 23:20–00:10）

### 15.1 面板风控现状（重要）

- 官方客户端 23:39:11 **刷新成功**（`lastUpdateDate` 前移，流量计数上涨）；
- 同样的账号密码，用本程序（Go）从**本机**与**VPS**各登录一次，候选域名全部 `404` / `timeout`；
- 结论：面板对「非客户端指纹 + 机房/被探测过的 IP」会直接回默认 404 或超时。
  **不要用程序反复重试面板**，那正是触发风控的动作。

### 15.2 新增 CLI（不需要 Web 控制台）

```
# 1) 从本机客户端读出邮箱+密码，写进 data/config.json（密码不打印、不落日志）
flapp-web -data ./data -import-creds

# 2) 用账号密码登录面板 → 取订阅地址 → 拉节点 → 落盘
flapp-web -data ./data -panel-login
```

守护进程另有保守重登：订阅刷新失败且已保存账号密码时，**冷却 6 小时**才重登一次，
避免把面板打到风控（`internal/webui/maybeRelogin`）。

### 15.3 零面板依赖的同步（推荐在能连面板的机器上跑）

```
powershell -NoProfile -ExecutionPolicy Bypass -File tools\sync_to_vps.ps1 `
  -Vps <VPS> -AdminPass <Web 管理密码> -ImportJson <含 clean 节点的 JSON>
```

流程：本机读客户端内存导出节点 → 上传 → VPS 覆写节点 → 补回 `clean` 与链式 → 重启内核 → 健康检查。
**全程不访问面板**，因此不触发风控。

### 15.4 今晚踩到的两个真实故障

| 现象 | 原因 | 处理 |
|---|---|---|
| 同步后代理全挂，日志 `dns resolve failed: couldn't find ip` | 机场 23:39 轮换了节点域名，新域名 `node-b.example.net` CNAME 到 `node-c.example.net`，**该目标既无 A 也无 AAAA** | 回滚到可用的旧节点清单；`sync_to_vps.ps1` 增加 DNS 预检，解析失败默认中止（`-Force` 可强制） |
| VPS 重启后内核不自启 | systemd 单元没设 `FLAPP_AUTOSTART` | 单元加 `Environment=FLAPP_AUTOSTART=1`；`install.sh` 同步修改 |

另修：`/api/import/client` 现在只在**出口为空**时补出口、入口为空时补入口，避免同步后链式被清空；
mihomo 的 `proxy-server-nameserver` 增加 `1.1.1.1` / `8.8.8.8`，否则海外 VPS 上节点域名解析失败。

### 15.5 当前 VPS 状态（00:05）

```
nodes 73            链式 香港-01 → clean
/api/health         307ms ok
出口                经 7890 访问 ipinfo -> US / Houston（clean 服务器）
内核                自动启动（Environment=FLAPP_AUTOSTART=1）
```

### 15.6 前端「节点/链式看不到」的根因（次日 00:15）

`index.html` 里缺少 `#healthLine` 元素，而 `renderOverview()` 直接写 `$("#healthLine").textContent`，
一次 `TypeError` 就让 `refreshState()` 中断，后面的 `renderNodes()` / `renderChain()` 再也不执行 ——
接口其实一直返回 73 个节点与 `香港-01 → clean`，是页面渲染挂了。

修复：补回 `#healthLine`（当前出口卡片下方），并给 `refreshState()` 加逐块 try/catch，
单个渲染块出错不再拖垮整页。已部署到 VPS 并核验：served HTML/JS 中 60 个 `$("#id")` 全部存在。

## 16. 双出口（A/B）+ 自动测速（2026-11-19 00:30）

### 16.1 实现

mihomo 用 `listeners` 绑定两个入口，各自 `proxy:` 到不同组：

```yaml
mixed-port: 0
authentication: ["demo-user:****"]
listeners:
  - {name: proxy-a, type: mixed, listen: 0.0.0.0, port: 7890, proxy: BEST}
  - {name: proxy-b, type: mixed, listen: 0.0.0.0, port: 7891, proxy: PROXY}
proxy-groups:
  - {name: BEST, type: url-test, url: "http://cp.cloudflare.com/generate_204", interval: 300, tolerance: 50, proxies: [全部节点]}
  - {name: PROXY, type: select, proxies: [CHAIN …, 全部节点]}
```

- **A 口 7890** → `BEST`（url-test 持续测速，自动停在最低延迟节点）；
- **B 口 7891** → `PROXY`（你选的链式：入口 → 出口）；
- `authentication` 对两个 listener 同时生效（无凭据 407、错密码 403）。

自动测速：

- `POST /api/nodes/speedtest`：12 并发全量测速，按延迟升序返回，标记最快节点；
- 后台每 `speed_minutes`（默认 10 分钟）自动跑一次；
- 结果进 `/api/state` 的 `delays / best_node / speed_at`，节点表显示延迟与「最快」标签。

### 16.2 实测（VPS）

```
inbound:  A=7890  B=7891  user=demo-user
speedtest: ok=70/73  best=香港-11 99ms   （5 秒）
           香港-11 99 / 日本-07 135 / 日本-02 135 / 日本-06 137 / 日本-01 138
runtime:   BEST=香港-11        PROXY=CHAIN 香港-01 → clean
A 口 7890: 200  country=HK  city=Hong Kong
B 口 7891: 200  country=US  city=Houston（clean 服务器）
鉴权:      A/B 无凭据均 407；A/B 错密码均 403
```

`/api/state`：`delays` 73 项、`best_node=香港-11`、`speed_minutes=10`。
UI：`inPortB` 与「全部测速」按钮已上线，served HTML/JS 的 60 个 `$("#id")` 全部存在（无缺失）。

### 16.3 A/B 独立性验证（Cloudflare trace，避开 ipinfo 限流）

| 场景 | A 口 7890 | B 口 7891 |
|---|---|---|
| 默认（B = 香港-01 → clean） | `loc=HK` | `loc=US` |
| B 切成 台湾-01（单出口） | `loc=JP` | `loc=TW` |
| B 切回 香港-01 → clean | `loc=SG` | `loc=US` |

即：B 口严格跟随「链式代理」页的自定义选择；A 口始终走 url-test 选出的最快节点，
两者互不影响。切换链式会重启内核，A 口的最快节点会随测速重新收敛。

另外补了**启动即测速**：服务起来后内核就绪即跑一次全量测速，
无需等 10 分钟周期（实测重启后 20 秒内 `best_node` 已就绪，`delays` 73 项）。

### 16.4 自动测速间隔（2026-11-19 00:55）

- 新增 `POST /api/speed/auto {"hours":N}`（0=关闭，上限 168 小时），节点页有「自动测速每 __ 小时」输入框 + 保存按钮；
- 内部仍以分钟存储（`speed_minutes`），负数表示关闭；`/api/state` 同时返回 `speed_minutes` 与 `speed_hours`；
- VPS 已设为 **4 小时**：`speed_minutes=240`、`speed_hours=4`，配置已落盘（重启保持）；
- 启动即测速仍然保留：服务起来后内核就绪即跑一次，`best_node`/`delays` 立即有值。

## 17. 入口可见化 + 延迟排序（2026-11-19 08:40）

### 17.1 新增

| 能力 | 实现 |
|---|---|
| 「对外入口」卡片 | 概览顶部整行卡片，A/B 两行：当前节点/链路 + ms、完整代理串、复制按钮、密码打码/显示切换 |
| 数据来源 | `/api/state` 新增 `routes`（`a.group/now/delay`、`b.group/now`）与 `inbound.host`；`host` 留空时前端用浏览器地址 |
| 对外地址 | 配置新增 `public_host`，「代理入口」页可填域名/IP；**只改这一项不会重启内核** |
| 延迟排序 | 点「延迟」表头循环：升序 → 降序 → 原序（↑/↓ 指示）；未测/失败永远排最后 |

### 17.2 二阶影响与处理（改动前推演，均已落地）

| 影响 | 处理 |
|---|---|
| 15 秒轮询会把正在输入的表单冲掉 | 新增 `setVal()`：`document.activeElement` 是目标输入框时跳过赋值 |
| 只改「对外地址」却重启内核，两个口瞬断 | `handleInbound` 比较新旧配置，仅监听/端口/鉴权变化才 `restart()`（实测 pid 不变） |
| 排序结果被刷新重置 | 排序方向存 `SORT_DIR`（模块级），`renderNodes` 重新排序；每次全量重排只影响展示 |
| 未测节点排序错乱 | 延迟为 `undefined/<=0` 一律排最后，两段内按名称稳定排序 |
| 表格重排导致滚动跳回顶部 | 重绘前记录 `.table-wrap.scrollTop`，重绘后还原 |
| 明文 HTTP 下 `navigator.clipboard` 不可用 | 复制失败自动降级到 `textarea + execCommand` |
| 卡片暴露密码 | 默认打码（`••••••`），「显示密码」显式切换；复制始终给真实串 |
| 两个入口两套配置来源 | 卡片只读展示，编辑仍集中在「代理入口」页，避免双写冲突 |
| 每 15 秒 state 轮询多一次内核查询 | `routeInfo()` 用 2 秒超时，内核不在时直接返回空，不阻塞页面 |
| 新增第二个对外端口 | 防火墙/安全组需要同时放行 7890 与 7891；共用同一组账号密码 |

### 17.3 实测（VPS）

```
state.inbound: host=''  A=7890  B=7891
state.routes:  a={group:BEST,  now:新加坡-08, delay:71}
               b={group:PROXY, now:CHAIN 香港-01 → clean}
state.delays:  73 项；best=新加坡-08
host-only 保存: {"message":"已保存"}，内核 pid 前后一致（342554）
UI 静态检查:    73 个 $("#id") 全部存在（entryAAddr / thDelay / inHost / data-copy 均在）
```

## 18. 链式自动入口（2026-11-19 10:15）

### 18.1 实现

`dialer-proxy` 指向 **组名** 而不是固定节点：

```yaml
proxies:
  - name: "CHAIN 自动最快 → clean"
    type: http
    server: <clean>
    port: 5001
    username: <...>
    password: <...>
    dialer-proxy: BEST        # BEST = url-test 组，每 300s 重测
proxy-groups:
  - {name: BEST, type: url-test, url: ".../generate_204", interval: 300, tolerance: 50, proxies: [72 个机场节点]}
```

- mihomo 实测接受组名作为 `dialer-proxy`，内核正常启动；
- 每次新连接拨号时取 BEST 当前节点，已建立的连接不迁移；
- **BEST 组排除 http/socks5 类型节点**：`clean` 这类自建落地必须经中转，放进 BEST 会自环或全失败（实测 BEST 成员 72，`hasClean=False`）；
- 配置新增 `chain_auto_entry`；`/api/chain` 接受 `auto_entry`；`/api/state.chain.auto_entry`；
- `routes.b` 在自动模式下额外给 `entry_now`（= BEST 当前节点），首页卡片显示「自动最快 X → clean」。

### 18.2 实测（VPS）

| 模式 | chain | A 当前节点 | B 第一跳 | A 出口 | B 出口 |
|---|---|---|---|---|---|
| 自动 | `CHAIN 自动最快 → clean` | 日本-01 (100ms) | 日本-01 | JP | US |
| 固定 | `CHAIN 香港-01 → clean` | — | 香港-01 | — | US |
| 再切自动 | `CHAIN 自动最快 → clean` | — | 日本-07（重启后 BEST 重选） | — | US |

B 口在 `clean` 单独不可用（503）的前提下持续返回 200，证明流量确实经过了自动选出的第一跳。

### 18.3 二阶影响

| 影响 | 处理 |
|---|---|
| 自建节点被选为第一跳 → 自环 | BEST 组按类型排除 http/socks5（实测 72/73） |
| 切换自动/固定会重启内核，两口中瞬断 | 属预期（配置变化）；仅切链式时发生，改地址不会 |
| 已建连接不跟随 BEST 变化 | 文档写明：新连接生效；需要立即切换可点「保存并应用」重启 |
| 自动入口时仍提示「自建出口需选入口」 | 提示条件加上 `!auto_entry`，已修 |
| 出口节点若本身是 http 类型 | 不进 BEST，只作为出口使用，符合预期 |

## 19. 双口延迟可见与巡检（2026-11-19 10:40）

### 19.1 问题

「当前出口」卡只描述了一个出口（路径 clean、监听 7890、健康 237ms），
A 口（正常节点）与 B 口（链式）混在一起，且只有链路的延迟。

### 19.2 改动

- `checkHealth` 同时测两个目标：
  - **A**：`BEST` 组当前节点（`eng.Delay(BEST.now)`）
  - **B**：`PROXY` 组当前条目（链名，如 `CHAIN 自动最快 → clean`）
- 状态拆成 `health_a` / `health_b`（`health` 保留为 B 的兼容副本）；
- `routes.a.delay` / `routes.b.delay` 直接取巡检值；**若节点/链路已切换则不套用旧值**（防止把 195ms 盖到刚切过去的节点头上）；
- 「当前出口」卡改为两段：A 口（节点、监听、延迟）、B 口（链路、监听、延迟），并加「重新检查两口延迟」按钮；
- 首页卡片 B 行也显示链路的实测延迟。

### 19.3 实测

```
POST /api/health ->
  health_a: {ok:true, target:"台湾-01", delay:195}
  health_b: {ok:true, target:"CHAIN 自动最快 → clean", delay:334}
routes:
  a: {group:BEST,  now:台湾-01, delay:195}
  b: {group:PROXY, now:"CHAIN 自动最快 → clean", entry_now:台湾-01, delay:334}
UI: 76 个 $("#id") 全部存在，含 #recheck
```

### 19.4 影响

| 点 | 说明 |
|---|---|
| 巡检成本 | 每次巡检两次 `Delay`（各 10s 上限），默认 10 分钟一次，可忽略 |
| 接口变更 | `/api/health` 返回 `health_a` / `health_b`，不再返回单个 `health`（UI 已同步） |
| 数值语义 | A 口是"当前节点"的延迟；B 口是"整条链"的延迟（含中转），两者不可直接比较 |
| 切换后 | 节点切换后旧延迟不再沿用，显示回落到测速快照或"尚未检查" |

## 20. 风控止损：默认不再主动打面板（2026-11-19 14:10）

用户反馈「又触发风控」。复核我方在 13:30–14:05 的动作：启动了官方客户端（它自身向面板发 6 条 SYN_SENT）、
从本机与 VPS 各发了 2 次 curl 探测、1 次 DoH 查询。这些请求实际都停在 TCP 层，但**来源是我们**，不再重复。

三道闸（默认生效，无需配置）：

| 闸 | 行为 | 实测 |
|---|---|---|
| 手动登录冷却 | 30 分钟内只允许一次 `/api/panel/login`，其余直接 429 | 429，耗时 1.6ms，**零**面板请求 |
| 后台自动重登 | `panel_auto_relogin` 默认 false，订阅刷新失败也不再重登 | 配置缺失即视为关闭 |
| 自检探测 | 面板探测与远程配置探测默认跳过（`FLAPP_PANEL_PROBE=1` 才开） | 自检 0 秒，只剩 DNS/内核/端口检查 |
| 前端连点 | 登录按钮点击后禁用 30 秒 | — |

后续约定：除用户明确要求，不再向面板/远程配置域名发起任何请求；验证一律基于本地配置、节点与内核状态。

## 21. 重启后全部节点失败的根因与修复（2026-11-23 18:25）

### 21.1 现象

VPS 重启后 `systemctl restart flapp-web` 成功，端口全在监听，但：

```
全量测速 ok=0/73     两口出口 7890/7891 均失败
health_a/b: API 504 Timeout
内核日志: dial tcp <edge-ip>:14121: i/o timeout
```

### 21.2 根因：节点域名的多 A 轮询给出了「不该用」的边缘

73 个节点全部挂在同一个域名 `node-a.example.net` 的不同端口上（14101–14198）。
该域名对不同解析器返回不同边缘 IP，实测：

| 边缘 IP | TCP 14101 | 说明 |
|---|---|---|
| `REDACTED_IP` | **OK** | 唯一可达的边缘 |
| `REDACTED_IP` | refused | 端口未开放 |
| `REDACTED_IP` | timeout | 不可达 |
| `REDACTED_IP` | timeout | 不可达 |
| `2406:da1e:263:3300:85ac:74bc:719c:1aca` | timeout | 不可达 |

内核 `proxy-server-nameserver` 走公共 DNS，拿到的正好是死边缘 → 所有节点一起超时。
DNS 本身、VPS 出网（baidu 200 / cloudflare 200）、节点 TCP 端口都正常，
所以这不是墙、不是账号、不是订阅过期。

### 21.3 修复

新增 `internal/engine/nodehosts.go`：生成配置前并发做两件事。

1. **收集候选 IP**：系统解析器连问 3 次 + 1.1.1.1 / 8.8.8.8 / 223.5.5.5 / 119.29.29.29 各问一次（并发，单个 3 秒上限）；
2. **TCP 探测**：对每个候选 IP 试该域名的前 3 个端口（并发，单个 4 秒上限），只把连通的 IP 写进 mihomo `hosts:`。

配套：

- `host_pins`：手动指定 IP，优先级最高；
- `host_cache`：探测到的可用 IP 自动落盘，**DNS 以后不再返回它也能继续用**（自愈）；
- 配置提示进日志（`配置提示: …：3 个候选 IP 中 2 个不可达，已固定到 1 个可用 IP`）。

生成的配置：

```yaml
hosts:
  node-a.example.net:
    - REDACTED_IP
```

### 21.4 实测（修复后）

```
测速     ok=72/73  best=日本-03 130ms
A 口     日本-07 128ms   出口 JP
B 口     CHAIN 自动最快 → clean 237ms   出口 US
health   a=ok 128ms  b=ok 237ms
host_cache 已记录可用 IP；公网 :8080 200
```

### 21.5 影响

| 点 | 说明 |
|---|---|
| 启动耗时 | 最多增加约 7 秒（3s 解析 + 4s 探测，均并发） |
| 死边缘 | 被自动排除，不再「一个域名拖垮全部节点」 |
| 机场换线路 | `host_cache` 保留旧可用 IP 兜底；全部失效时会给出明确提示（请刷新订阅） |
| 手动干预 | `host_pins` 可强行指定，适合已知正确边缘的场景 |

## 22. 机场轮换域名导致的两口 504 与自愈（2026-11-23 19:30）

### 22.1 现象

UI 报 `A 口异常：API 504 Timeout · B 口异常：API 504 Timeout`。
`routes.a.delay` 还挂着旧的 220ms（测速快照），实际已全部不通。

### 22.2 根因：机场把节点域名换掉了

| 项 | 旧（18:23 可用） | 新（客户端内存里的当前值） |
|---|---|---|
| 节点域名 | `node-a.example.net` | `node-b.example.net` |
| 旧域名 A 记录 | 有 | **无**（仅 SOA，1.1.1.1/8.8.8.8/223.5.5.5/119.29.29.29 全部空答案） |
| 旧边缘 IP | 仅 1 个可达 | 全部 timeout |
| SNI / 端口 / 密码 | — | 未变 |

即：`host_pins` 把流量钉在了一个**已死边缘**上，而配置只在重启时重建，
于是 IP 一死就全盘不通，直到有人手动重启。

### 22.3 修复三项

1. **自愈**：后台每轮健康检查后若 A/B 都失败，连续 2 轮（约 20 分钟）触发
   `restart()` → 重新探测节点域名 → 重建配置；冷却 20 分钟，状态写入 `state.self_heal`。
2. **导入保留自建节点**：`mergeCustomNodes()`——订阅里没有、但被链式引用的节点
   （如 `clean`）在导入时保留，不再被整体替换删掉（此前导入后 `exit` 变空、B 口静默退回单节点）。
3. **导入即生效**：`/api/sub/manual` 保存后重启内核（此前只写盘，运行中的内核仍是旧配置）。

### 22.4 实测

```
导入（不含 clean 的 72 节点订阅）
  -> {"nodes":73,"message":"已保存并重启内核"}   # clean 被保留
  -> chain {'auto_entry': True, 'exit': 'clean'}
测速     ok=72/73  best=新加坡-06
健康     A 82ms  B 310ms
出口     7890 -> TW/SG（最快节点）   7891 -> US（链式到 clean）
host_cache 已缓存新域名的 10 个可用 IP
```

### 22.5 影响与边界

| 点 | 说明 |
|---|---|
| 自愈代价 | 触发时重启内核，两口瞬断约 2 秒；20 分钟内最多一次 |
| 域名彻底换新 | 自愈只能修复「IP 变了」；若机场把**域名**也换了，仍需重新导入订阅（本次即如此） |
| 自建节点 | 只有在被链式引用时才会保留；孤立的自建节点仍会被订阅替换 |
| 建议 | 机场换域名时，用客户端内存导出（`tools/dump_client_nodes.ps1`）再导入，比重新登录面板稳 |

## 23. Clash 订阅地址拉取（2026-11-26 12:15）

### 23.1 需求

节点页能直接填 Clash 订阅地址并拉取；地址存在本机浏览器，刷新后自动恢复节点列表。

### 23.2 实现

后端：

| 接口 | 作用 |
|---|---|
| `POST /api/sub/pull {url, keep_custom}` | 拉取并应用。依次尝试 `原地址`、`+&flag=clash`、`+&flag=mihomo`（地址已含 flag 时跳过）；成功后 `fixChain` + 重启内核 |
| `GET /api/sub/url` | 返回服务端保存的订阅地址（换浏览器时恢复用） |

- 校验：必须 `http://` 或 `https://`；错误信息按「主机+路径（截断）」展示，**不回显 token**；
- `keep_custom=true` 时保留被链式引用的自建节点（如 `clean`）；`false` 时清空链式引用，避免指向不存在的节点；
- 失败返回 502，带 `details`（每个候选的失败原因）与 `hint`。

前端（节点页顶部「Clash 订阅」卡片）：

- URL 输入默认 `type=password`，可点「显示」切换；
- localStorage：`flapp.clash.url` / `.auto` / `.last` / `.keep`；
- 首次渲染时 `initClash()` 只跑一次（`CLASH_INITED` 闸门），避免 15 秒轮询触发重复拉取；
- 「打开页面时自动拉取」仅在**节点为空**或**距上次拉取超过 6 小时**时触发；
- 换浏览器时 localStorage 为空，回退到服务端 `state.sub_url`，仍能一键拉取；
- 「忘记地址」只清浏览器，不动服务端配置。

### 23.3 实测

用本地 HTTP 服务托管一份 Clash YAML，走完整链路（不碰机场面板）：

```
POST /api/sub/pull {"url":"http://127.0.0.1:8099/sub.yaml","keep_custom":true}
  -> {"ok":true,"nodes":2,"total":3,"via":"direct","message":"已应用并重启内核"}
  -> 节点变为 TEST-01 / TEST-02 / clean   （自建节点被保留）
错误地址 -> 502，details 列出「直连失败 … 经节点回环也失败」
ftp://x   -> 400「订阅地址必须以 http:// 或 https:// 开头」
```

测试后已恢复原配置：`nodes=73`、`chain exit=clean`、A 口 SG 72ms、B 口 US 256ms。

UI 静态检查：83 个 `$("#id")` 全部存在；`clashUrl` / `clashAuto` / `clashKeep` / localStorage 均在。

### 23.4 影响

| 点 | 说明 |
|---|---|
| 订阅地址含 token | 只存本机 localStorage 与服务端 config.json；接口不回显完整地址，错误信息截断且不带 token |
| 自动拉取 | 有 6 小时节流 + 只在节点为空时立即触发，避免刷新页面就重复打机场 |
| 与「面板登录」的关系 | 完全独立：不需要账号口令，只要一条可用的 Clash 订阅地址 |
| 与自建节点 | `keep_custom` 默认勾选，链式出口（clean）不会被订阅覆盖掉 |
| 拉取后 | 会重启内核，两口瞬断约 2 秒 |

## 24. 503 「delay test」告警的定位与降噪（2026-11-26 12:22）

### 24.1 现象

UI 报 `A 口异常：API 503: {"message":"An error occurred in the delay test"}`，B 口同样。

### 24.2 定位

503 来自内核 `/proxies/{name}/delay`：**拨号失败**（504 才是超时）。
本地复现时全绿，说明是瞬时/窗口性问题。时间线对得上：

```
12:12:20  部署新版本，内核按真实节点启动
12:13:29  验证 Clash 订阅功能时应用了测试订阅（TEST-01/02 指向 127.0.0.1 死端口）
          → 这段时间内核里只有这两个坏节点，任何 delay 测试都会 503
12:14    测试结束，还原 config.json 并重启
```

即：**这条告警是我在验证上一功能时短暂污染了运行配置造成的**，不是机场或服务故障。
12:14 之后连续 30+ 次 delay 测试全部 200（A 71–82ms，B 244–257ms）。

### 24.3 改进

1. **单次失败重试**：健康检查失败后 700ms 重试一次再判定，瞬时抖动不再直接判红；
2. **错误翻译**：503 → 「节点拨不通，稍后自动切换；持续失败说明机场边缘 IP 已轮换，需重新拉取订阅」；
   504 → 「测速超时，线路可达但太慢」；timeout → 「连接超时，多为边缘 IP 失效」。

### 24.4 流程纠正

验证类改动不再直接打在线上配置上：先在副本/本地验证，再切线上；确需线上验证时先备份
`config.json` 并在同一脚本内还原（本次已是这样，但污染窗口约 40 秒仍可被 UI 捕捉）。

### 24.5 实测

```
health_a  ok 71ms   新加坡-05
health_b  ok 255ms  CHAIN 自动最快 → clean
nodes=73  chain exit=clean
7890 -> SG      7891 -> US
```

## 25. A 口 Clash 订阅链接（2026-11-26 12:45）

### 25.1 需求

在 Clash 客户端里直接导入使用 A 口（自动最低延迟），而不是手动填 `IP:端口` 和口令。

### 25.2 实现

| 接口 | 方法 | 作用 |
|---|---|---|
| `/api/sub/export-a` | POST | 开启导出，返回下载路径 `/sub/<token>`（复用已有密钥；无密钥时生成 32 字节随机密钥） |
| `/api/sub/export-a` | DELETE | 撤销：清空密钥，所有旧链接立即 404 |
| `/sub/{token}` | GET | 返回 Clash YAML（单个节点 + 一个 select 组 + `MATCH` 规则） |

关键设计：

- **token 由代理账号/口令做 HMAC**（`flapp-clash-a:<user>:<pass>` + 32 字节密钥，见 config.json）。
  因此改口令后旧链接自动失效，不必额外维护映射表；
- **不校验后台会话**：Clash 客户端无法带登录 Cookie。凭据安全由高熵 token 承担（同订阅链接模型）；
- **节点内容即对外地址 + A 口端口 + 账号口令**，`PublicHost` 留空时回退请求的 Host（去掉端口）；
- 拒绝不可用配置：`0.0.0.0`、非法域名、端口越界、账号或口令为空都返回 400；
- POST 强制 `application/json`，避免被跨站表单直接触发（415）；
- 响应 `Cache-Control: no-store` + `X-Content-Type-Options: nosniff`。

### 25.3 单元测试

`internal/webui/clash_export_test.go`（9 个用例，全部通过）：对外地址优先/回退请求 Host、
拒绝不可用配置、token 稳定且随密钥/口令变化、下载内容与 Content-Type、
错误 token/空 token/已撤销均 404、改口令后旧链接失效、方法约束（415/405/DELETE 生效）。

### 25.4 实测（真实 Clash 引擎导入）

用 mihomo 自身当 Clash 客户端，配置 `proxy-providers` 指向该链接：

```
proxy-providers:
  flapp: {type: http, url: "http://<VPS>:8080/sub/<token>", path: ./provider.yaml}
proxy-groups:
  - {name: SEL, type: select, use: [flapp]}
```

```
provider.yaml 下载成功 -> name: A 口 · 自动选线  server: <VPS>  port: 7890
客户端日志     --> www.cloudflare.com:443 match Match using SEL[A 口 · 自动选线]
出口           ip=REDACTED_IP  loc=SG     （与 VPS 的 A 口一致）
错误 token     404        POST 非 JSON  415
撤销后再取     404        clash_a_enabled  false
```

验证后已撤销测试链接（token 曾出现在终端输出里，不再保留在线）。

### 25.5 影响与边界

| 点 | 说明 |
|---|---|
| 谁都能用 | 拿到链接即可下载含口令的配置，等于口令外泄；只在受控范围内分发，泄露就点「撤销」 |
| 改口令 | 旧链接立刻失效，需要重新复制新链接给使用者 |
| 改「对外地址」 | 会改变配置里的 server，token 不变（token 只绑定账号/口令），已下载的旧配置仍能用旧地址 |
| 只导出 A 口 | B 口（链式）不导出：链式是给你自己编排的，随节点变化，不适合当稳定入口分发 |
| 与「Clash 订阅拉取」的区别 | 前者是**拉进来**的节点源，本功能是**发出去**的入口，两者互不影响 |

## 26. Clash 链接 v2：双端口 + SOCKS5(UDP) + 备注名（2026-11-26 13:50）

### 26.1 为什么改

v1 只导 A 口，且节点类型是 `http`。HTTP 代理**不能承载 UDP**（无 CONNECT-UDP），
在 Clash 里用会表现为 QUIC/游戏/语音类流量异常。改为：

- 每个端口导出**两个节点**：`SOCKS5`（`udp: true`，默认选中）+ `HTTP`（兼容性兜底）；
- A/B 两个端口都能导出，各自一个 `select` 组；
- 备注名可改（只影响新下载的配置，不影响 token）。

### 26.2 接口

| 接口 | 方法 | 说明 |
|---|---|---|
| `/api/sub/export` | POST `{port:"a"\|"b", name?}` | 开启该端口导出，返回 `/sub/<port>/<token>` |
| `/api/sub/export` | DELETE `{port}` | 撤销该端口；两个都撤销后签名密钥清空 |
| `/sub/{port}/{token}` | GET | 返回 Clash YAML |

token = `HMAC-SHA256(密钥, "v2:<port>:<user>:<pass>:<listenPort>")`，见 config.json。
因此**端口不同 token 不同**（A 的 token 不能取 B），改口令后全部失效。

### 26.3 实测

**下载 + 当配置文件运行（等价于 Clash 客户端「导入订阅」后的行为）**

```
A 链接（23 行 YAML）-> mihomo 运行 -> 出口 ip=REDACTED_IP loc=SG   （A 口 = 最低延迟）
B 链接（23 行 YAML）-> mihomo 运行 -> 出口 loc=US                     （B 口 = 链式 → clean）
导出的 A 配置片段：
  - name: <备注> · SOCKS5   type: socks5  port: 7890  udp: true
  - name: <备注> · HTTP     type: http    port: 7890
  proxy-groups: [{name: <备注> A口, type: select, proxies: [SOCKS5, HTTP]}]
  rules: [MATCH,<备注> A口]
```

**接口行为**

```
POST a -> 200 {"path":"/sub/a/<44>"}      POST b -> 200 {"path":"/sub/b/<44>"}
A 的 token 去取 /sub/b/... -> 404         错误 token -> 404
非 JSON POST -> 415                       GET /api/sub/export -> 405
DELETE a -> 200，A 链接 404，B 仍可用      两个都撤销 -> 密钥清空、state.export 全 false
```

**测试中发现的一个客户端限制（已写进 README）**

把链接当 `proxy-providers`（而非当配置文件）时，mihomo 的首次拉取会走规则；
若目标 `select` 组此时还没有任何可用节点，拉取会卡住、组一直是 `COMPATIBLE`。
给 provider 加 `proxy: DIRECT` 或组里先放 `DIRECT` 即可。
本项不是导出端的问题：同一链接用 curl / 当配置文件都正常。

### 26.4 单元测试

`internal/webui/clash_export_test.go`（11 个用例）覆盖：A/B 端口映射与标签、
对外地址回退与非法的拒绝、token 与端口/口令绑定、YAML 内含 SOCKS5(udp)+HTTP 两节点、
备注名生效、撤销后失效、非 JSON 与非法端口与错误方法。

### 26.5 影响与边界

| 点 | 说明 |
|---|---|
| UDP | 已声明 `udp: true` 且入口是 mixed（同时接受 SOCKS5 与 HTTP）；未做 UDP 实链验证（本机无合适 UDP 测试面） |
| 安全 | 链接含代理口令，等同口令外泄；撤销会立刻断开所有已分发链接的下一次刷新 |
| 备注名 | 只改新配置里的显示名；已分发的配置仍是旧名，但 token 不变、仍可用 |
| B 口语义 | B 口是链式（可能是「自动最快 → 自建落地」），链一改，B 链接的效果跟着变 |

## 27. Fastlink 7.5.1 复核与节点恢复（2026-12-15）

### 27.1 结论先行

“订阅节点变了”= **机场又轮换了一次节点域名**，节点凭据与 SNI 没变。
证据见 `分析/说明.md` §7（构建身份、逐字段 diff、未解的 DNS 现象）。

### 27.2 观察到的变化（与网关相关）

| 项 | 旧（11-18 取证） | 新（7.5.1） | 影响 |
|---|---|---|---|
| 节点 `server` | `axals-45wo783752.z68ipgqaxq7.…` | `axbtapp-4fe9jai3g.31s6txdtzf.…` | 网关里固定 IP 全部失效，必须换 |
| 节点名/端口/SNI/口令 | 72 个 anytls | 同名节点完全一致，端口集微调 | 无需重配链式 |
| 订阅主机 | <旧面板域名> | <新面板域名> | 域名改由 config.json 配置，不再内置 |
| 客户端 profile | 1 个 | 2 个，当前为第 2 个 | `-import-client` 原先读 `profiles[0]` 会取空 → 已修 |
| 内核配置 | 磁盘配置 | `-f -`（stdin） | 运行时只能从内存导出节点 |

### 27.3 代码改动

1. `internal/clientimport/profile.go`（新增）：按 `currentProfileId` 选当前 profile，
   否则取第一个 `url` 非空的；`parseClientProfiles` 统一解析。
   `import.go` 的流量与 `profile_url` 都改用它（原来硬编码 `profiles[0]`）。
   配 6 个单元测试（多 profile/单 profile/未知 id/空与非法 JSON）。
2. `internal/panel/panel.go`：移除内置 `DefaultDomains` / 远程配置源 / XOR 候选密钥，改由 config.json 注入。
3. `internal/webui/clash_export_test.go`：`TestHandleChainCalibratesPROXY…` 用 `#!/bin/sh`
   包装测试二进制充当内核，Windows 不支持 shebang → 加 `runtime.GOOS == "windows"` 时 `t.Skip`。
   该失败**在我改动之前就存在**（已在未修改的 HEAD 上复现），不是本次引入。

### 27.4 节点恢复与验证

```
config.json  nodes=73（72 新 + clean）  host_pins=9 个可用边缘
测速         ok=72/73   best=新加坡-04 71ms
A 口 7890    -> SG（最低延迟节点）
B 口 7891    -> US（CHAIN 自动最快 → clean）
go test ./... 全绿（clientimport / engine / panel / subparse / webui）
```

### 27.5 明确的未知项

- **客户端如何解析这个 NXDOMAIN 的节点域名**：公共 DNS 全部无记录，但客户端能出网。
  未定位其解析途径（已排除 hosts、nameserver-policy、公共 DNS）。因此采取“采集实际连到的 IP + pin”的做法，而不是假设 DNS 可用。
- **`app.so` 是否改了业务逻辑**：没有旧版 `app.so` 基线，未做二进制 diff，仅从行为与数据层取证。
- **订阅链接是否一次性**：未重放验证（避免烧掉客户端正在用的 token）。
- **`ApexCore` 进程内存**：非提权无法读取，节点是从 GUI 进程内存导出的；两者可能存在版本差（当前未见差异）。

### 27.6 部署状态

VPS 当前运行的仍是 2026-11-26 的构建（`/opt/flapp/bin/flapp-web`，7,069,848 B）。
仓库 HEAD `1e34603` 含 4 个尚未部署的提交（WebUI 重构、自定义节点 CRUD、A/B 独立切换等），
本次只改了导入器与域名默认值，**未重新部署**——是否上线这批提交需单独决定与验证。

## 28. 节点后端池自动发现（2026-12-16 22:25）

### 28.1 问题

12-16 晚 3.89 再次全挂：`A/B 自愈` 跑完仍找不到活 IP ——
机场节点域名 `dmfjqkw-…llguanglisf.com` 的 CNAME 指向 `abappls-a02.llguanglisf.com`，
该名 NXDOMAIN；DNS 只给出一个不可达 IP；旧 pins 9 个全超时。
活 IP 只在官方客户端的连接里出现过。

### 28.2 发现：后端池是「兄弟名」

DoH（alidns / doh.pub）查节点域名的 A 记录，即使 Status=3，Answer 里仍带 CNAME：

```
axbtapp-4fe9jai3g.31s6txdtzf.llguanglisf.com  CNAME  abappls-a02.llguanglisf.com  (NXDOMAIN)
```

把 CNAME 目标的数字后缀枚举一遍（同前缀 a01..a15）逐个解析：

| 名字 | 结果 | IP 14101 探测 |
|---|---|---|
| abappls-a01 | A 记录 | OK |
| abappls-a02 | NXDOMAIN | — |
| abappls-a03 … a06 | A 记录 | 全部 OK（14101/14121/14170/14198 都通） |
| a07..a15 | NXDOMAIN | — |

即 **a02 死了，a01/a03-a06 还活着**，且都是同一节点后端（端口一致）。
所以 web 端自己就能找到活边缘，不需要客户端喂 IP。

### 28.3 实现（`internal/engine/backend.go` 新增）

- `queryDOH`：JSON DoH（223.5.5.5 / dns.alidns.com / doh.pub 依次尝试），解析 A(1) 与 CNAME(5)；
- `backendSiblings`：CNAME 目标形如 `<prefix><digits><.zone>` → 枚举 1..15 同宽兄弟名；
- `discoverBackendIPs`：节点域名正常解析拿不到 A 时，问 DoH 拿 CNAME → 枚举兄弟 → 并发解析每个兄弟的 A；
- `nodehosts.go` 候选收集阶段为每个节点域名额外起一个 DoH 发现协程（12s 上限，与系统/公共 DNS 并发）；
- 新增 5 个单测（httptest 模拟 CNAME/A、兄弟枚举与「有 A 就不枚举」）。

### 28.4 实测（3.89，Kali）

部署新二进制（备份 `flapp-web.bak-rea-20261216-222314`）后：

1. **清空 `host_pins` + `host_cache`**，重启服务 → 自动发现 7 个可达 IP 写入 `hosts:`；
   7890 → 301、7891 → 301；`host_cache` 自动记录 7 个；
2. **仅留 cache 再重启** → 再次发现（含新出现的 IP），`hosts:` 9 个，7890/7891 正常；
3. 外部（本机经 7890）出口 `loc=US`；7891 同。

### 28.5 边界

- 只在**机场后端名遵循 `<前缀><数字>` 兄弟命名**时有效（本次 `abappls-aNN` 符合）；
  若机场后端池改成毫无规律的名字，仍需外部喂 IP 或订阅刷新；
- DoH 发现走了 3 个国内 DoH 端点（223.5.5.5 / alidns / doh.pub），若这些也不通则无效；
- 发现成功后把可用 IP 写入 `host_cache`（自愈下次仍会重新探测）；
- 自愈触发条件未变（A/B 连续 2 轮失败、20 分钟冷却）。
