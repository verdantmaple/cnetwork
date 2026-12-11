# cnetwork 出口网卡代理工具 · 设计文档

> 版本：v1.0
> 日期：2026-08-03
> 状态：待确认，尚未安装任何依赖
> 取代：早期的 v0.2 策略网关设计（架构已推翻，未随仓库公开，见 §3）

---

## 1. 这个工具是什么

**一句话：把每一张网卡，变成一个本地代理端口。**

```text
lo               → 127.0.0.1:29988
ens33            → 127.0.0.1:29989
enx1a2b3c4d5e6f  → 127.0.0.1:29990   （手机 USB 共享网络）
```

任何程序连上 `29990`，流量就从手机出去。Clash 把这些端口当作普通节点使用，
所有规则、策略组、订阅节点（上游代理服务通过订阅链接下发的代理节点）组合、链式代理
**全部在 Clash Verge（Clash 的图形客户端，内核为 mihomo）里配置**，本工具不参与。

配一个可视化界面，托盘常驻，能看到每个出口的实时公网 IP。

## 2. 目标与非目标

### 2.1 目标

**首要约束（高于可用性）：出口 IP 的地理区域必须固定。**
工作系统按 IP 接入，出口 IP 区域一变就会被拒绝访问。
因此本工具**宁可断网也不静默换出口**，任何形式的自动降级都是缺陷而非特性。
详见 §6.4。

- 网卡自动发现，列出可用出口。
- 为指定网卡启动一个本地代理端口（HTTP CONNECT + SOCKS5 混合，SOCKS5 含 UDP）。
- 多通道并行：N 张网卡 → N 个端口，互不影响。
- 出口绑定稳定：网卡 IP 变化、重新插拔后仍然有效。
- 每个通道可独立指定 DNS，避免解析走错出口。
- 定时 + 手动刷新各通道的公网 IP / 国家 / ISP。
- **显示系统当前默认路由在哪张网卡** —— 回答"没绑定的程序（如 Clash Verge）流量走哪"。
- **网卡标注**：人工标记「宽带 / 限流量 / 备用」，程序无法自动判断，标注一次长期有效。
- **流量统计**：通道级 + 网卡级双维度，限流量网卡支持月度配额告警。
- 桌面 GUI（Wails v3），托盘常驻，界面小。
- 通道配置持久化，开机自动恢复。
- 一键复制对应的 Clash 节点配置片段。

### 2.2 非目标

以下**明确不做**，交给 Clash 或其他成熟工具：

- 不做域名分流规则、策略组、负载均衡 —— Clash 的事。
- 不做链式代理 —— Clash 的 `dialer-proxy` 已经支持。
- 不做节点订阅、规则订阅、订阅分发。
- 不做 TUN、透明代理、IP 转发。
- 不实现任何加密协议（VLESS / Shadowsocks / Trojan / Reality）。
- 不做 HTTPS 中间人解密。
- 不做多用户、权限体系、流量计费。

**协议实现的边界**：只做明文 HTTP CONNECT 和 SOCKS5（含 UDP ASSOCIATE）。
异地加密访问以后交给 Tailscale，不自己实现。

#### 关于 UDP：2026-09-06 推翻了原来的决定

原文写的是"只做 TCP，UDP ASSOCIATE 对本工具的用途没有意义"，协议代码
约 400 行。现在加上了 UDP ASSOCIATE，协议部分涨到约 800 行。

**为什么推翻**：实际用法是本机 Clash Verge 把通道当节点、对本机流量分流。
HTTP 代理协议里没有 UDP 的位置，节点是 `type: http` 时，Clash 会把
QUIC、游戏、语音、DNS 这些 UDP 流量**直接放弃且不报错** —— 表现只是
某些功能莫名其妙用不了。当时的缓解办法是在 Clash 脚本里 REJECT 掉
QUIC 强制回落 TCP（见 [deploy/clash/script-cnetwork.js](deploy/clash/script-cnetwork.js) 里的 `BLOCK_QUIC`），
那只对 HTTP/3 有效，对真正的 UDP 应用（游戏、语音）无解。

**为什么代价可以接受**：最难的部分（把 socket 钉在指定网卡上）本来就已
具备 —— `SO_BINDTODEVICE` 和 `IP_UNICAST_IF` 都是协议无关的，路由表的
`oif` 规则同样对 UDP 生效。新增的只是 SOCKS5 UDP 的搬运逻辑本身。

**边界没有变**：仍然不做 TUN、不做透明代理、不实现任何加密协议。
UDP 走的是标准 SOCKS5 UDP ASSOCIATE，不是自造机制。

时间：北京(UTC+8) 2026-09-06 17:14

## 3. 为什么推翻旧设计

早期设计（v0.2，文档未随仓库公开）是一个**策略网关**：独立 Mihomo 实例做数据平面 + Go 控制平面
渲染配置 + 订阅系统分发规则。22 章、5 个 Phase。

新架构把职责切开后，下面这些整块消失：

| 旧设计 | 新架构 |
|---|---|
| 第二个 Mihomo 实例 + 配置渲染 + 生命周期管理 | 不需要 |
| 订阅系统（4 端点、token、TLS 证书） | 不需要，规则本来就在 Clash 里 |
| 两级规则模型、双份域名表维护 | 只剩一级 |
| `dialer-proxy` 链式设计 | Clash 原生功能，白送 |
| `cnetworkctl mobile switch` + 路由表切换 | 在 Clash 里选节点即可 |
| 与 Clash Verge 的 TUN 冲突问题 | 消失，本工具不碰 TUN |
| `unreachable` 兜底路由实现失败关闭 | 天然 fail-closed（见 §6.4） |

**核心洞察**：旧设计想在网关侧再做一层规则兜底，代价是整套规则要维护两份、
发布两份、两边语义还要对齐。而实际需求只是"选网卡出去"，
把这一件事做好、其余全部交给 Clash，复杂度下降一个数量级。

## 4. 架构

### 4.1 进程拆分

**GUI 不能是跑代理的那个进程。** 两个原因：

1. **权限**。代理需要 `CAP_NET_RAW`（`SO_BINDTODEVICE`）和 `CAP_NET_ADMIN`（路由表）。
   给一个带 WebView 的 GUI 二进制配这些 capability，等于把 WebKit 渲染进程
   和高权限放进同一个进程树，攻击面无谓放大。
2. **常驻语义**。真正该常驻的是**代理通道**，不是窗口。如果两者同进程，
   关掉窗口 = 断掉所有出口，Clash 那边立刻全挂。

```text
┌──────────────────────────────────────────────┐
│ cnetworkd                                    │
│   systemd 管理                                │
│   AmbientCapabilities=CAP_NET_ADMIN CAP_NET_RAW │
│                                              │
│   ├─ 网卡发现 (netlink)                       │
│   ├─ 通道监听 (HTTP CONNECT + SOCKS5 mixed)   │
│   ├─ 出口绑定 (SO_BINDTODEVICE)               │
│   ├─ per-nic 路由表 + oif 规则                │
│   ├─ per-channel DNS resolver                │
│   └─ 公网 IP 探测                             │
└────────────────────┬─────────────────────────┘
                     │ HTTP over Unix socket
                     │ /run/cnetwork/cnetworkd.sock
┌────────────────────┴─────────────────────────┐
│ cnetwork-gui  (Wails v3, 普通用户权限)         │
│   ├─ 网卡列表 / 通道开关                       │
│   ├─ 实时公网 IP / 国家 / ISP                  │
│   ├─ 托盘常驻 + 快捷切换                       │
│   └─ 复制 Clash 节点片段                       │
└──────────────────────────────────────────────┘
```

### 4.2 为什么 API 用普通 HTTP 而不是 Wails binding

daemon 暴露标准 HTTP（走 Unix socket），GUI 只是这套 API 的一个消费者。

好处是**风险对冲**：Wails v3 若 API 变动、或者你想从别的机器看状态，
直接开个浏览器页面消费同一套 API 即可，业务逻辑一行不用改。
代价接近于零 —— 只要别把逻辑写进 Wails 的 binding 层。

### 4.3 API

```text
GET    /v1/interfaces                网卡发现：名称/MAC/IP/状态/USB VID:PID/驱动
GET    /v1/channels                  通道列表 + 运行状态
POST   /v1/channels                  创建通道
PATCH  /v1/channels/{id}             修改
DELETE /v1/channels/{id}             删除
POST   /v1/channels/{id}/enable      启用（建监听 + 建路由表）
POST   /v1/channels/{id}/disable     停用
GET    /v1/channels/{id}/status      含公网 IP / 国家 / ISP / 探测时间
POST   /v1/channels/{id}/probe       立即探测
GET    /v1/events                    SSE，网卡增删和状态变化推送
```

Unix socket 权限 `0660`，属组 `cnetwork`，GUI 用户加入该组。

**PATCH 的 auth 语义**：除 `auth` 外所有字段都是全量覆盖，只有 `auth` 按三种意图区分 ——

| 请求体 | 含义 |
|---|---|
| 不含 `auth` 键 | 保持原有认证不变 |
| `"auth": null` 或用户名为空 | 取消认证 |
| 带用户名、密码留空 | 用户名未变时沿用原密码，变了则以新值为准 |

必须这么设计的原因：密码从不出控制面，前端无从回填。若把「没提 auth」当成「没有认证」，
编辑一个 `listen: 0.0.0.0` 的通道时只要没碰认证栏，就会被校验拦下报「必须配置 auth」。
实现见 `internal/channel/edit.go` 的 `mergeAuth`。

**错误与警告的区别**：写操作失败分两种，控制面必须报得不一样 ——
校验没过（配置一点没动）返回 `400 + error`；配置已落盘、只是通道没起来
返回 `200 + channel + warning`。混为一谈会让界面显示「已保存但启动失败」，
而配置文件其实从未被写过。判定用 `channel.IsNotSaved(err)`。

## 5. 配置

```yaml
# /etc/cnetwork/config.yaml

probe:
  interval: 300s              # 移动流量计费，默认保守
  endpoints:
    - http://ip-api.com/json  # 返回 IP + 国家 + ISP
  timeout: 8s

# 网卡标注 —— 程序无法自动判断哪张是宽带、哪张限流量，人工标注一次长期有效
interfaces:
  - match: { usb: "1234:5678" }     # 主键选择见 §6.5
    label: 手机 USB
    kind: metered                    # metered | unlimited
    quota:
      monthly: 50GB
      warn_at: 80%

  - match: { ifname: ens33 }
    label: 宽带
    kind: unlimited

channels:
  - id: phone
    bind:   { usb: "1234:5678" }     # 出站网卡
    listen: 0.0.0.0                  # 入站地址，中转场景需 LAN 可达
    port:   29990
    auth:                            # 非回环监听时强制要求
      username: work
      password_file: /etc/cnetwork/secrets/phone.pass
    dns: ""                          # 空 = 用该网卡 DHCP 下发的 DNS
    enabled: true

  - id: broadband
    bind:   { ifname: ens33 }
    listen: 127.0.0.1                # 仅本机使用则绑回环，无需认证
    port:   29989
    enabled: false
```

**`bind` 与 `listen` 是两张不同的网卡，不要混淆**（见 §7.2）：
`bind` 决定流量**从哪出去**，`listen` 决定**谁能连进来**。
中转场景下入站走 LAN 网卡、出站走手机网卡，两者必然不同。

- 运行状态（已分配的路由表号、最近探测结果）存 `/var/lib/cnetwork/state.json`，
  不与用户配置混写。
- 若某通道开启 LAN 监听（`listen` 非回环），**必须同时设置用户名密码**，
  daemon 在校验阶段拒绝无认证的非回环监听。

## 6. 关键技术点

### 6.1 绑定网卡不等于能出去 —— 最容易踩的坑

`SO_BINDTODEVICE` 限制包从指定设备发出，但**路由查找仍然要找到通往目标的路由**。
如果该网卡在路由表里没有可用的默认路由，绑上去也是 `ENETUNREACH`。

尤其当多网卡并存时，为了不让移动网卡抢占系统默认出口，
通常会给它设 `ipv4.never-default yes` —— 这样它在 main 表里就没有默认路由了。

**解法：每个启用的通道分配一张独立路由表 + `oif` 规则。**

```bash
# 通道启用时，daemon 执行（表号自动分配，从 100 起）
ip route replace default via <网卡网关> dev <网卡> table 100
ip rule add oif <网卡> lookup 100 priority 1000
```

`SO_BINDTODEVICE` 之后内核已知 `oif`，规则直接命中，**不需要 fwmark**，
程序也不用给 socket 设 mark。这比旧设计的 fwmark 方案更贴合。

网关地址按优先级多来源获取，因为不能假设它在 main 表里：

1. **`nmcli -f DHCP4 device show <dev>` 解析 `routers` 选项** ← 主来源
2. `ip route show dev <dev>` 里的 default
3. `nmcli -g IP4.GATEWAY device show <dev>`
4. 不猜测 `.1` / `.254`，取不到就报错并在 UI 提示手工填写

> **实测修正（2026-08-03）**：原本把 `IP4.GATEWAY` 列为首选是错的。
> 配置 `never-default yes` 后 NM 不再安装默认路由，
> **`nmcli -g IP4.GATEWAY device show ens33` 返回空字符串**，
> 而 `DHCP4.OPTION[27]: routers = 192.168.140.2` 里信息完整。
> 由于 `never-default` 正是本工具的标准前置配置（§6.7），
> DHCP 选项是唯一可靠来源。同一结论适用于 DNS（见 §6.2）。

#### 手工验证记录（2026-08-03，已通过）

在写代码前用 `ip` 命令验证整条路径，确认设计假设成立：

```bash
ip route replace default via 192.168.140.2 dev ens33 table 100
ip rule add oif ens33 lookup 100 priority 1000
```

结果：

```text
ip rule:      1000: from all oif ens33 lookup 100
table 100:    default via 192.168.140.2 dev ens33
内核决策:      1.1.1.1 via 192.168.140.2 dev ens33 table 100 src 192.168.140.129
              ↑ 命中 table 100

绑定 ens33 出口:   198.51.100.51   （配置前：No route to host）
默认路由出口:      203.0.113.41      （未受影响，仍为手机）
未绑定时的决策:    via 10.201.123.102 dev enx1a2b3c4d5e6f（仍走 main 表）
```

**三点结论**：

1. `oif` 规则 + 独立路由表方案成立，绑定网卡可正常出公网。
2. **对系统默认路由零影响** —— 未绑定的流量仍查 main 表走手机网卡。
3. daemon 要做的就是把上面两条命令自动化（取网关 → 建表 → 加规则 → 停用时清理）。

#### daemon 自动化验证（2026-08-03，已通过）

route 包实现后重跑同一场景，全程由程序完成：

```text
清理手工规则         已清理 1 条
清理后 ens33         curl 退出码 7；内核决策 "1.1.1.1 dev ens33"（无 via = 当成直连）
API 启用 broadband   自动建 table 100 priority 1000 via 192.168.140.2
出口分离             手机 203.0.113.41 / ens33 198.51.100.146 / 默认路由 203.0.113.41
默认路由             全程未变
daemon 停止后        路由表与规则清理干净，无残留
```

**实现改用 netlink 而非 exec `ip` 命令**，原因不是性能：
capability 不会传递给 exec 出的子进程，`setcap` 给了 cnetworkd 也没用，
`ip` 进程照样拿不到 `CAP_NET_ADMIN`。必须在本进程内发起系统调用。

另有一处易错点：写入路由用 `Dst=nil` 表示默认路由，
但内核读回来的是展开后的 `0.0.0.0/0` IPNet，两种表示都要认。

通道停用时删除对应的 `ip rule` 和路由表，保持幂等。

### 6.2 DNS —— 本工具里最需要认真做的一块

daemon 收到 `CONNECT api.example-ai.com:443`（示例域名，代表目标服务）后要自己解析域名。
**如果用系统 resolver，查询从默认网卡出去，拿到的是就近 CDN 的 IP ——
连接确实从手机出去了，但连的是错误的节点。** Google OAuth 对此尤其敏感。

每个通道持有独立的 `net.Resolver`：

```go
&net.Resolver{
    PreferGo: true,
    Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
        // 1. SO_BINDTODEVICE 到本通道网卡
        // 2. 连到本通道指定的 DNS 服务器
    },
}
```

DNS 服务器来源：通道配置 `dns` 字段 → 空则取该网卡 **DHCP 选项里的
`domain_name_servers`**（与 §6.1 同理，`ignore-auto-dns yes` 时
`nmcli -g IP4.DNS` 同样返回空）→ 再空则报错，不静默回落到系统 DNS。

**静默回落是最坏的失败模式**，因为一切看起来都正常，只有 CDN 选路是错的。

#### NAT64 / DNS64：比 CDN 选路更硬的失败

实测（2026-08-03），用手机 DNS（`10.201.123.102`）解析 `ip-api.com`：

```text
208.95.112.1            ← A 记录
64:ff9b::d05f:7001      ← DNS64 合成的 AAAA（64:ff9b::/96 是 RFC 6052 规定的通用前缀）
```

部分移动网络（实测所用的就是）是 IPv6-only 网络 + 464XLAT（让 IPv4 程序在纯 IPv6 网络上照常工作的转换机制），
其 DNS 会做 **DNS64 合成**（把只有 IPv4 的域名合成出一个 IPv6 地址，再由运营商的
NAT64 网关转回 IPv4）。
`d05f:7001` 正是 `208.95.112.1` 的十六进制编码。

**这类地址只在手机网络内部有效。** 如果拿手机的 DNS 解析、却从别的网卡出去，
得到的 IPv6 地址在那条链路上根本不可路由 —— 不是选错 CDN，是直接连不上。
实测 `curl --interface ens33` 的第一行错误就是：

```text
* Immediate connect fail for 64:ff9b::d05f:7001: Network is unreachable
```

因此 per-channel DNS 不是优化，是**正确性要求**。此外 daemon 应：

- 通道所在网卡没有可用 IPv6 时**丢弃 AAAA 结果**，通道的 DNS 服务器与出口网卡
  必须成对配置，不允许交叉。

**关于失败开销的实测修正**：当出口网卡完全没有 IPv6 路由时，内核对 NAT64 地址
返回的是 `Immediate connect fail ... Network is unreachable`，
**立即失败而非超时等待**——实测带/不带 `-4` 的耗时分别为 0.49s / 0.51s，无差异。
所以丢弃 AAAA 属于正确性和整洁性改进，不是性能优化，不要为它牺牲实现复杂度。

⚠ 但这个结论**依赖"该网卡完全没有 IPv6"**。若某网卡有全局 IPv6 地址、
却到不了 NAT64 前缀，失败方式会变成 SYN 超时（数秒到数十秒），
届时丢弃 AAAA 就成了必需。判断依据应是"该网卡有无可用 IPv6 默认路由"，
而不是硬编码。

### 6.3 公网 IP 探测

**通过通道自己的代理端口发起**，而不是直接绑网卡发。
这样验证的是用户实际会走的完整路径。失败时再退到"直接绑网卡"重试一次，
用于区分"网卡不通"和"代理逻辑有问题"，两种结果在 UI 上分别显示。

**探测端点显式指定字段**，其中 `mobile` 字段可用于自动预标注：

```text
http://ip-api.com/json?fields=status,country,countryCode,city,isp,org,as,mobile,proxy,hosting,query
```

实测返回（手机 USB 出口，地区与运营商已替换为示例值）：

```json
{"country":"Example Country","countryCode":"XX","city":"Example City",
 "isp":"Example Telecom","org":"Example Mobile","as":"AS64500",
 "mobile":true,"proxy":false,"hosting":false,"query":"203.0.113.41"}
```

`mobile: true` **部分回答了"程序不知道哪张是宽带"这个问题** ——
可以据此把网卡自动预标注为 `metered`，用户只需确认而非从零判断。
但仍是预标注而非最终判定：字段准确性依赖第三方数据库，
且"移动网络"不等于"限流量"（也可能是不限量套餐）。§5 的人工标注仍是权威。

`proxy` / `hosting` 字段另有用处：出口若被识别为代理或机房 IP，
目标服务（需要固定出口 IP 的服务）、Google 等服务的风控判定会不同，值得在 UI 上显示。

注意事项：

- 移动流量计费，默认间隔 300s，且提供手动刷新按钮。
- 探测服务有限流（ip-api.com 免费版 45 req/min），端点可配置。
- 结果缓存，网卡状态未变化时不重复探测。

### 6.4 失败关闭 —— 绝不自动降级

**首要约束：出口 IP 的地理区域必须固定。**

手机 USB 出口的目的不是"多一条线路"，而是**锁定出口 IP 的区域**，即固定出口。
工作系统按 IP 接入，出口 IP 一变就会被拒绝访问甚至触发风控。
因此**宁可断网，也不能静默换 IP** —— 连不通时由人工排查，不由程序决定。

这条约束否决了一切自动降级机制：

- 系统层：手机断线后**不回落**到其他网卡（见 §6.7）。
- 通道层：网卡消失 → `SO_BINDTODEVICE` 失败 → 连接立即报错。
- daemon 内部：**不实现任何通道间自动切换或重试到其他出口的逻辑。**

daemon 通过 netlink 订阅网卡变化，网卡消失时把通道标记为 `unavailable`
并推送 SSE 事件，UI 立即变灰。监听端口**保持打开**但所有连接直接失败 ——
这样 Clash 侧得到的是明确的连接错误，而不是端口消失导致的行为不确定。

**Clash 侧必须配合**，否则前面全白做：

```yaml
# ✅ 直接指向节点，或用 select 组（只在手动选择时才换节点）
rules:
  - RULE-SET,target-service,MOBILE

# ❌ 绝不能用 fallback / url-test / load-balance（按可用性或测速自动换节点的策略组）
#    手机一断会自动切到订阅节点，IP 照样变，且完全不可见
```

系统层的 `never-default` 和 Clash 层的 `select` 是同一个要求的两半，缺一个就漏。

### 6.5 网卡匹配主键

实测数据（Android 手机 USB 共享网络）：

```text
USB:    1234:5678  <手机厂商型号> (RNDIS)
驱动:   rndis_host
接口:   enx1a2b3c4d5e6f
MAC:    1a:2b:3c:4d:5e:6f   ← 首字节 0x1a 置了本地管理位 = 随机 MAC
```

**MAC 不能做主键** —— Android RNDIS 的 MAC 是随机生成的，重新插拔很可能变，
接口名 `enx<mac>` 也跟着变。**USB VID:PID 才是稳定主键。**

匹配优先级：`usb`(VID:PID) > `mac` > `ifname`，任一命中即可。
`ifname` 只适合固定的物理网卡（如 `ens33`）。

**发现逻辑不自动判定"这应该是移动出口"** —— UI 列出所有候选及其属性，
由用户勾选并保存，避免猜错。

### 6.6 部署与权限：systemd 的两条路

只有路由表操作需要 `CAP_NET_ADMIN`（`SO_BINDTODEVICE` 实测在 Linux 7.0 上
不需要 `CAP_NET_RAW`，但不能假设所有内核都如此）。

**用户级服务不能有任何 namespace 沙箱** —— 2026-08-03 实测踩了三个坑：

| 指令 | 后果 |
|---|---|
| `AmbientCapabilities` | `218/CAPABILITIES`，用户会话的 systemd 无法提权 |
| `ProtectKernelTunables` / `ProtectKernelModules` | `218/CAPABILITIES`，隐式修改 capability bounding set 需要 `CAP_SETPCAP` |
| `NoNewPrivileges=yes` | 让文件 capability 在 exec 时失效 |
| `PrivateTmp` / `ProtectSystem` | **最隐蔽的一个**，见下 |

`PrivateTmp=yes` 的失败方式很有迷惑性：服务能正常启动，
`/proc/PID/status` 里 `CapEff` 确实含 `CAP_NET_ADMIN`，
但建路由表照样返回 EPERM。

原因是用户会话的 systemd 自身没有特权，实现 mount namespace 只能借助
**unprivileged user namespace**，而 user namespace 内的 capability
只对该 namespace 内的资源有效，对宿主的全局路由表无权限。
逐项排除的实测结果：

```text
裸配置（无沙箱）              broadband=running   ✅
+ PrivateTmp=yes             broadband=error     ❌
+ ProtectSystem=strict       broadband=error     ❌
```

因此提供两个 unit：

- `cnetworkd.service`（用户级）：零沙箱，依赖 `setcap`。
  简单，但 setcap 绑定 inode，**每次重新编译都会丢失**。
- `cnetworkd-system.service`（系统级，推荐长期部署）：
  root 的 systemd 有特权创建 mount namespace，不必退化到 user namespace，
  因此 `AmbientCapabilities` 与完整沙箱加固可以兼得，且不受重新编译影响。

### 6.6.1 安全

- 默认监听 `127.0.0.1`。要 LAN 访问必须在 UI 显式勾选**并设置密码**，
  daemon 校验阶段强制。
- Unix socket `0660` + `cnetwork` 组，不开 TCP 控制端口。
- daemon 只要 `CAP_NET_ADMIN` + `CAP_NET_RAW`，**不以 root 运行**。
- 日志不打印代理认证凭据。

### 6.7 默认路由：工具只观测，不修改

**边界**：本工具**不修改系统默认路由**。默认走哪张网卡由用户自己决定，
工具只做两件事 —— 把它**显示出来**，以及保证**绑定通道不受它影响**。

#### 为什么必须显示默认路由

未绑定网卡的程序全部走系统默认路由，在中转场景下这一项常被忽略：

| 流量 | 量级 |
|---|---|
| Clash Verge 连接订阅节点（所有中转数据） | **最大头，无上限** |
| Clash Verge 拉取订阅更新 | 每小时几百 KB |
| 节点健康检查（url-test 定期探测全部节点） | 50 节点 ≈ 10+ MB/天，持续 |
| 命中 DIRECT 的流量、apt、浏览器 | 不定 |

如果默认路由恰好在限流量的手机网卡上，以上全部在烧套餐，而且**完全看不见**。
所以 UI 必须常驻显示：

```text
系统默认路由 → enx1a2b3c4d5e6f  [手机 · 限流量]
⚠ 未绑定的程序流量都走这里
```

当默认路由落在标记为「限流量」的网卡上时，UI 给出显式告警。

#### 启用新网卡时的抢占风险

NM 给以太网连接的默认 metric 都是 100，而 RNDIS 手机共享在系统看来**也是以太网**
—— 新启用一张网卡会拿到相同的 metric 100，选哪条取决于安装顺序，
**每次重启结果都可能不同**。

若希望"接上网卡但完全不承载流量，只在被显式绑定时使用"，需要三条配置：

| 目标 | 配置 |
|---|---|
| 不参与 IPv4 默认路由 | `ipv4.never-default yes` |
| 不提供 DNS | `ipv4.ignore-auto-dns yes` |
| 禁用 IPv6 | `ipv6.method disabled` |

**第三条最容易漏**。`never-default` 只管 IPv4，若该网卡拿到全局 IPv6 地址和
IPv6 默认路由，而原默认网卡只有 link-local（实测环境中的手机网卡即是），
访问双栈网站时系统会**优先走 IPv6，直接从新网卡出去**。
路由表看起来完全正常，但出口 IP 已经变了。

第二条的后果是：连接从原网卡出去、域名却由新网卡的 DNS 解析，
拿到就近 CDN 地址 —— 出口对了，连的节点错了。

**必须在启用网卡之前配好**，否则会出现一段两条 metric 100 打架的窗口期。

#### `never-default` 的连带后果

该网卡因此在路由表中没有默认路由，`SO_BINDTODEVICE` 绑定它会返回 `ENETUNREACH`。
**这使 §6.1 的独立路由表成为必需功能，而非可选兜底** ——
工具正是靠它让"不承载任何自动流量"的网卡仍然可以被显式绑定使用。

#### MAC 随机化

手机连接由 NM 自动创建（`Wired connection 1`，`autoconnect-priority: -999`），
而 Android RNDIS 的 MAC 是随机的（见 §6.5）。重新插拔后 MAC 一变，
NM 会认为是新设备并新建连接配置，之前设的 metric / DNS 全部丢失。

需要固定配置时用通配连接 `match.interface-name "enx*"`。
若手机是唯一默认路由且无竞争者，此项非必需，可推迟到接入第二个移动设备时再加。

### 6.8 流量统计

手机套餐有上限，必须能看到用了多少。**两个维度都要，缺一不可**：

| 维度 | 来源 | 覆盖范围 |
|---|---|---|
| 通道级 | 转发时累加字节数 | 只有经过 cnetwork 端口的流量 |
| 网卡级 | `/sys/class/net/<dev>/statistics/{rx,tx}_bytes` | **全量**，含 Clash Verge 和其他所有程序 |

**网卡级是关键**。通道级只能告诉你"我这个端口用了多少"，
而网卡级能抓到"有程序在没经过 cnetwork 的情况下偷跑手机流量"
—— 正是 §7.3 那个场景的检测手段。两者差值本身就是有用的信号。

实现只是读两个文件，成本极低。

**必须处理计数器归零**：网卡统计是内核自设备出现起的累计值，
手机重新插拔、系统重启后**归零重来**。而手机会频繁插拔，
直接读当前值做月度统计必然严重偏低。

daemon 需要：

- 周期性采样并持久化到 `/var/lib/cnetwork/traffic.db`。
- 检测到当前读数**小于**上次采样值时，判定为计数器重置，
  把上次的值累加进历史总量，从 0 重新累计。
- 按自然月归档，支持配置账单起始日（多数套餐不是 1 号结算）。

配额告警在 UI 上按 §5 的 `quota` 配置显示，达到 `warn_at` 变色提示。
**只告警，不自动断开** —— 与 §6.4 一致，是否停用由人决定。

## 7. 与 Clash 对接

### 7.1 基本用法

UI 提供"复制 Clash 节点配置"，生成：

```yaml
proxies:
  - name: MOBILE
    type: http
    server: 127.0.0.1
    port: 29990
```

粘进 Clash Verge 配置即可。之后所有玩法都是 Clash 的原生能力：

```yaml
# 规则分流：目标服务的域名规则集走手机出口
rules:
  - RULE-SET,target-service,MOBILE

# 链式（dialer-proxy：先经 MOBILE 再连这个节点）：从手机出口连订阅节点
proxies:
  - name: UPSTREAM-VIA-PHONE
    type: vless
    # ...
    dialer-proxy: MOBILE
```

如果已有一份 Clash Verge JS 合并脚本（Clash Verge 在加载订阅时执行的改写脚本）
把目标服务的流量指向某个策略组，它**几乎不用改**，只需要把目标换掉：

```javascript
const PROXY_GROUP = "SOME-UPSTREAM-NODE";   // → 改成 "MOBILE"
```

脚本其余部分一个字不动，桌面体验不变，出口从原来的订阅节点变成手机。
旧设计里那套"规则数据化迁移 + 双份发布"在新架构下**不再必要**。

### 7.2 工作机中转拓扑

典型使用场景：把一台固定的工作机当中转，**让上游代理服务只看到 1 个在线设备**，
多台电脑共用工作机上的这一个连接，以适应订阅对同时在线设备数的限制。

```text
┌──────────────────────────────────────────────────────────┐
│ 工作机 (Ubuntu，固定常开)                                  │
│                                                          │
│  cnetworkd                                               │
│    :29990  ──bind──> USB 网卡 ──> 手机 ──> 固定出口        │
│    :29989  ──bind──> ens33   ──> 宽带                     │
│                                                          │
│  Clash Verge                                             │
│    :7897   ──> 订阅节点     ← 上游只看到这 1 个设备         │
│                                                          │
│  入站：以上端口监听在 LAN 网卡地址上                        │
└────────────────────────▲─────────────────────────────────┘
                         │ LAN
              ┌──────────┴──────────┐
         电脑B (Clash)         电脑C (Clash)
         自维护订阅模板，按 URL 规则决定走哪个端口
```

客户端自己维护订阅模板、自己按 URL 分流，**工作机不参与分流决策**，
只负责暴露若干出口端口。这让工作机侧保持简单。

**三点必须注意**：

1. **`listen` 与 `bind` 是不同网卡**。入站从 LAN 网卡进来，出站从绑定网卡出去。
   手机 USB 网段（如 `10.201.123.x`）是手机分配的私网，**其他电脑根本访问不到**，
   监听地址必须是 LAN 网卡的 IP。

2. **认证强制**。局域网上一个无认证的 HTTP 代理，同网段任何人都能白嫖你的
   手机流量和固定出口。cnetwork 的非回环监听强制要求认证；
   Clash Verge 的 `:7897` 同样要开 `authentication`，否则一样裸奔。

3. **工作机是单点**。它关机、休眠、USB 掉线，所有客户端的对应流量全断。
   按 §6.4 这是预期行为（人工排查，不自动降级），但需要：禁止自动休眠、
   daemon 配 `Restart=always`、客户端 Clash 里指向工作机的节点
   **不能放进 fallback 组**。

### 7.3 Clash Verge 自身的出口必须显式绑定

**这是中转场景里最容易被忽略、代价最大的一点。**

Clash Verge 是独立程序，它连接订阅节点的流量走**系统默认路由**。
若默认路由在限流量的手机网卡上（实测环境即是如此），
则所有中转数据、订阅更新、节点健康检查全部在烧手机套餐 —— 而且完全看不见。

Mihomo 原生支持绑定出站网卡，在 proxy-provider 上覆盖即可：

```yaml
proxy-providers:
  upstream:
    type: http
    url: ${SUBSCRIPTION_URL}
    override:
      interface-name: ens33      # 订阅节点强制走宽带，不碰手机流量
```

比让订阅节点 `dialer-proxy` 到 cnetwork 的宽带端口更好 —— 少一跳本地转发，
订阅节点的流量是大头，能省则省。

**当默认路由被刻意保持在手机网卡上时，这不是"双保险"，而是唯一的保护。**
配置遗漏的直接后果就是手机套餐被中转流量跑光。
cnetwork 的默认路由显示（§6.7）和流量统计（§6.8）正是为了让这类问题可见。

## 8. 开发阶段

### Phase 1 · daemon 单通道跑通（先做这个）

不写 UI，用 curl 验证：

- 网卡发现，输出 VID:PID / 驱动 / IP / 状态。
- 创建一个通道绑到指定网卡，起 HTTP CONNECT 监听。
- 路由表 + `oif` 规则的建立与清理。
- per-channel DNS resolver。
- 公网 IP 探测。

验收：`curl -x http://127.0.0.1:29990 http://ip-api.com/json` 返回手机出口的 IP 和国家。

**前面所有技术风险都集中在这个阶段**，UI 只是展示层。

### Phase 2 · SOCKS5 + 多通道

- SOCKS5 混合监听（与 HTTP 同端口自动识别）。
- 多通道并存，路由表号分配与回收。
- 配置持久化 + 开机恢复。
- netlink 感知网卡增删。

### Phase 3 · Wails v3 GUI

- 网卡列表 + 通道开关。
- 实时状态（SSE）。
- 托盘常驻。
- 复制 Clash 片段。

### Phase 4 · 打磨（按需）

- LAN 监听 + 认证。
- 探测端点可配 / 多端点。
- 日志与诊断视图。

**不预先设计插件系统。** "以后加小工具"等真加到第二个时再抽象，
现在 UI 上留一个侧边栏位置就够了。

## 9. 环境

### 9.1 已探测（2026-08-03，当前虚拟机）

| 项目 | 状态 |
|---|---|
| Ubuntu 24.04.4 / kernel 7.0.0-28 / systemd 255 | ✅ |
| 虚拟化 | VMware 虚拟机 |
| gcc 13.3 / make 4.3 / pkg-config 1.8.1 | ✅ 已装 |
| `libwebkit2gtk-4.1-0` 运行时 | ✅ 已装 |
| `ubuntu-appindicators` GNOME 扩展 | ✅ 已启用，托盘可用 |
| `rp_filter = 2`（全局及各接口） | ✅ 无需修改 |
| 桌面 | GNOME / **Wayland** |
| Go | ❌ 未安装 |
| Node.js / npm | ❌ 未安装 |
| `libwebkit2gtk-4.1-dev` / `libgtk-3-dev` | ❌ 缺开发包 |
| Wails CLI | ❌ 未安装 |

网卡现状（`ens33` 已按 §6.7 配置并启用）：

```text
lo                UNKNOWN   127.0.0.1/8
ens33             UP        192.168.140.129/24   宽带，VMware NAT
                            网关 192.168.140.2（仅 DHCP 选项可见）
                            never-default / IPv6 disabled / 无 DNS
                            → 不承载任何自动流量
enx1a2b3c4d5e6f   UP        10.201.123.54/24     手机，持有默认路由
                            出口 203.0.113.41 · 目标地区
                            Example Mobile (AS64500) · mobile=true
```

**手机持有系统默认路由**，未绑定网卡的程序（含 Clash Verge）流量都走它。
这是用户明确要求的配置（工作接入 IP 必须固定），工具不修改它，只显示和告警。

Step 0 验收结果（2026-08-03，全部通过）：

| 检查项 | 结果 |
|---|---|
| `ens33` 启用后默认路由未被抢占 | ✅ 仍在手机网卡 |
| `ens33` 无默认路由，仅链路路由 | ✅ `192.168.140.0/24 metric 101` |
| `ens33` 无全局 IPv6、无 IPv6 默认路由 | ✅ |
| `ens33` 未提供 DNS | ✅ `resolvectl` 该行为空 |
| 手机出口可用且位于目标地区 | ✅ `203.0.113.41`，国家与预期一致 |
| 绑定 `ens33` 出公网失败 | ✅ `No route to host`（**符合设计预期**，见 §6.1） |

实测环境中**没有** Clash Verge / mihomo 进程 —— 旧设计里担心的
"7897 allow-lan 无认证开放"在这台机器上不成立。

### 9.2 工具链（2026-08-03 已安装）

装在用户目录，**不需要 sudo，删目录即可完全卸载**：

```text
~/.local/go     go1.26.5    269 MB
~/.local/node   v24.18.1    203 MB   (npm 11.16.0)
```

PATH 由 `~/.bashrc` 中 `# >>> cnetwork toolchain >>>` 段落维护（幂等写法）。

**全部经 `curl --interface ens33` 下载，手机流量消耗为 0**：

| 文件 | 大小 | 耗时 |
|---|---|---|
| `go1.26.5.linux-amd64.tar.gz` | 63.8 MB | 12.6s @ 5.3 MB/s |
| `node-v24.18.1-linux-x64.tar.xz` | 30.1 MB | 7.8s @ 4.0 MB/s |

两者 SHA256 均已比对官方校验值通过。

**离线编译能力已验证**：纯标准库程序可正常 `go build`，
`syscall.SO_BINDTODEVICE` 常量可用（值 25），`net.Interfaces()` 正确枚举出
`lo` / `ens33` / `enx1a2b3c4d5e6f`。按 §8 Phase 1 保持零外部依赖即可全程离线开发。

尚未安装（Phase 3 GUI 阶段才需要）：

- **`libgtk-4-dev`、`libwebkitgtk-6.0-dev`** —— apt 93 个包约 26.9 MB。
  运行时库 `libgtk-4-1` / `libwebkitgtk-6.0-4` 开发机已装，只缺开发包。
- Wails v3 CLI —— `go install github.com/wailsapp/wails/v3/cmd/wails3`

> **依赖修正（2026-08-03）**：早前记的 `libwebkit2gtk-4.1-dev` + `libgtk-3-dev`
> 是按 Wails v2 推断的，**错了**。Wails v3 用 GTK4 + WebKitGTK 6.0，
> 编译 CLI 时 pkg-config 会明确报 `gtk4` 和 `webkitgtk-6.0` 缺失。
>
> 另外 Wails v3 当前最新版是 **v3.0.0-beta.2，仍处于 beta**。
> 这印证了 §4.2 的判断：业务逻辑全部放在 daemon，GUI 只是 API 的消费者，
> 万一 beta 期间 API 变动，替换前端的成本可控。

apt 不支持绑定网卡，但届时 cnetwork 已可用，直接
`http_proxy=http://127.0.0.1:29989 apt-get install ...` 走 `ens33` 通道即可
—— 工具做出来的第一个用途就是帮自己省流量装剩下的东西。

## 10. 已知风险

**Wails v3 版本状态**。若仍在 beta，API 可能变动。缓解措施见 §4.2 ——
逻辑全在 daemon，GUI 可替换。

**Wayland + WebKitGTK**。偶有渲染问题，遇到时用 `GDK_BACKEND=x11` 回退。

**移动 IP 不是固定 IP**。USB 连接固定的是**出口路径**，运营商仍可能更换公网 IP、
使用 CGNAT。手机适合提供稳定的国家/运营商路径，不适合承诺固定地址。
需要固定 IP 时最终要用静态代理 —— 那属于 Clash 侧的节点配置，不是本工具的事。

**虚拟机限制**。当前环境只有一个可用网卡（`ens33` 是 DOWN 的），
"多网卡切换"无法完整验证。需要连上 `ens33`，或到物理机上测。
但工具本身与环境解耦，开发可以在虚拟机进行。

**Android RNDIS 重连行为**。MAC 和接口名会变（见 §6.5），
需要实测重新插拔后 daemon 能否靠 VID:PID 正确重新绑定。
这是 Phase 2 netlink 部分的主要验收点。
