# cnetwork

**把电脑上的每一张网卡，变成一个独立的本地代理端口。**

> **English summary** — cnetwork turns every network interface on a machine (a phone's USB tethering
> adapter, a second broadband line, a USB 4G/5G modem…) into its own local HTTP/SOCKS5 proxy port.
> Traffic sent to a port is guaranteed to leave through that interface, with per-interface routing
> tables and DNS. Use the ports as ordinary nodes in Clash (or any proxy client) and do the traffic
> routing there. Linux and Windows, CLI daemon + desktop GUI. Documentation is in Chinese.

```text
手机 USB 共享网卡   →  127.0.0.1:29990   出口 203.0.113.41  (移动网络)
有线宽带 eth0      →  127.0.0.1:29989   出口 198.51.100.51 (家庭宽带)
```

任何程序连上 `29990`，流量就一定从手机网卡出去；连 `29989` 就一定走宽带。
cnetwork 只负责「端口 → 网卡」这一层**流量入口**。哪些流量走哪个端口，
交给 Clash 这类代理客户端的分流规则决定。

<p align="center">
  <img src="docs/images/channels.png" alt="通道页：每个通道显示绑定网卡、出口 IP、流量配额和实时速率" width="720">
</p>

> 本文所有截图使用示例数据（文档保留 IP 段、Example 占位的地区和运营商），不代表真实网络环境。

---

## 目录

- [它能做什么](#它能做什么)
- [工作原理](#工作原理)
- [快速开始：Windows](#快速开始windows)
- [快速开始：Linux](#快速开始linux)
- [配置文件](#配置文件)
- [在 Clash 里使用](#在-clash-里使用)
- [让局域网里的其他电脑使用](#让局域网里的其他电脑使用)
- [从公网访问](#从公网访问)
- [可选组件：动态 IP 上报与访问白名单](#可选组件动态-ip-上报与访问白名单)
- [图形界面](#图形界面)
- [命令参考](#命令参考)
- [排查：局域网连不上](#排查局域网连不上)
- [从源码构建](#从源码构建)
- [代码结构与文档索引](#代码结构与文档索引)
- [术语表](#术语表)
- [许可证](#许可证)

---

## 它能做什么

- **一张网卡一个端口**：每个「通道」（一张网卡 + 一个监听端口）同时提供 HTTP 代理和 SOCKS5 代理，
  两种客户端可以连同一个端口。
- **出口有保证**：在 Linux 上为每张网卡建立独立路由表；在 Windows 上用 `IP_UNICAST_IF`
  （Windows 指定出站网卡的 socket 选项）显式绑定。即使这张网卡没有默认路由，也能正常出网。
- **每个通道使用自己的 DNS**：域名用这张网卡自己的 DNS 解析，避免拿到其他网络的 CDN 节点，
  也避免在 IPv6-only 移动网络下拿到只在原网络有效的 NAT64（IPv6 网络访问 IPv4 时的地址转换）地址。
- **网卡识别稳定**：可以按 USB 设备 ID、MAC 地址或网卡名匹配。手机 USB 共享每次插拔，网卡名和 MAC
  都可能变；按 USB ID 匹配就不受影响。
- **支持 UDP**：SOCKS5 的 UDP ASSOCIATE（SOCKS5 协议里转发 UDP 的命令）与 TCP 共用同一个端口。
- **自动恢复**：每 20 秒检查一次网卡。网卡拔掉时关闭通道，插回或者地址、网关、DNS 变化时自动重建。
- **流量统计与配额**：按网卡统计今日和月度用量，可设置月流量配额和账单日，快用完时提醒。
- **防止手机网卡被系统抢用**：限流量网卡持有系统默认路由时会告警，Windows 上可以一键降低它的优先级。
- **桌面图形界面**：通道管理、出口 IP 探测、实时速率与连接明细、流量统计、日志，修改后立即生效。
- **可选扩展**：Telegram 专用的 MTProto 入口、家庭宽带动态 IP 上报服务器、来源 IP 访问白名单。

典型用途：

- 让某些服务始终使用固定的出口 IP（比如手机卡所在网络），其他流量照常走宽带；
- 一台电脑插着多张网卡（双宽带、多台手机、4G/5G 上网卡），想按程序或按域名指定走哪一张；
- 用一台常开的电脑做中转，局域网里的其他电脑和手机都通过它的某张网卡出网。

> **cnetwork 不做的事**：它不做分流规则，不做 TUN（虚拟网卡全局接管）或透明代理，
> 也不提供加密传输。分流交给 Clash 等客户端，加密交给 sing-box 等工具，见[从公网访问](#从公网访问)。

### 为什么不直接用 gost 或 mihomo 的 `interface-name`

它们也能「绑定网卡」，区别在于**绑定之后能不能真的出去**。

`SO_BINDTODEVICE`（Linux 把 socket 绑到指定网卡的选项）只限制数据包从哪张网卡发出，不改变路由查找结果。
如果这张网卡没有默认路由（例如配置了 `never-default`，即不让它成为系统默认出口），
内核会把公网地址当成同一链路上的邻居去做 ARP（局域网内查询 MAC 地址的协议），必然失败：

```text
$ curl --interface eth1 http://example.com
connect to 93.184.216.34 failed: No route to host

$ ip neigh show dev eth1
93.184.216.34   FAILED          ← 内核在给公网 IP 发 ARP
```

cnetwork 为每张网卡建立独立路由表，并用 `oif` 规则（按出站网卡匹配的策略路由规则）命中它，
纯用户态程序做不到这一点。另外，它还会从 DHCP 租约里找出网关（`never-default` 时系统不显示网关），
并为每个通道配置独立的 DNS。

---

## 工作原理

```text
 使用端（同一台电脑，或局域网里的其他设备）          运行 cnetwork 的电脑
┌──────────────────────────┐                ┌─────────────────────────────────┐
│ Clash / 浏览器 / 任意程序 │  HTTP/SOCKS5   │ cnetworkd                       │
│                          ├──────────────> │  :29990 ──绑定──> 手机 USB 网卡  ├──> 出口 A
│ 按规则决定走哪个端口      │                │  :29989 ──绑定──> 有线宽带       ├──> 出口 B
└──────────────────────────┘                └─────────────────────────────────┘
```

项目由两个程序组成：

| 程序 | 作用 |
|---|---|
| `cnetworkd` | 守护进程（daemon，后台常驻程序），真正负责转发流量，同时也是命令行工具（`list`、`doctor` 等） |
| `cnetwork-gui` | 桌面界面。它只是 `cnetworkd` 控制接口的前端，不含业务逻辑；关掉界面不影响代理 |

使用端和 cnetwork 可以在同一台电脑上，也可以是两台电脑。
**通道配置（网卡 → 端口）在 cnetwork 里改，分流规则在 Clash 里改**，两者互不干涉。

---

## 快速开始：Windows

### 1. 准备文件

从 [Releases](../../releases) 页面下载，或者按[从源码构建](#从源码构建)自己编译，得到两个文件，
**放在同一个目录**里（建议 `C:\cnetwork\`，不要放在 `Program Files` 下）：

```text
cnetworkd.exe        守护进程，真正干活的程序
cnetwork-gui.exe     图形界面，会在自己旁边找到 cnetworkd.exe 并自动启动它
```

界面需要 WebView2 运行时（Windows 11 和较新的 Windows 10 都自带）。如果界面打不开、`cnetworkd.exe` 却正常，
到微软官网安装 WebView2 Runtime 即可。

### 2. 先做一次自检

```bat
cnetworkd.exe doctor
```

它会列出配置文件位置、网卡情况和缺少的东西。

### 3. 打开界面，新建通道

1. 双击 `cnetwork-gui.exe`；
2. 插上手机，打开手机的「USB 网络共享」；
3. 在「网络环境」页可以看到新出现的网卡，点「测试出口」，确认它能上网；
4. 在「通道」页点「新建」，选择这张网卡，填一个端口（例如 `29990`），保存；
5. 通道卡片上会显示出口 IP 和所属网络。

不需要管理员权限：Windows 上通过 `IP_UNICAST_IF` 绑定网卡，不改路由表；开机自启动也只注册在当前用户下。
只有「降低网卡优先级」这个按钮需要以管理员身份运行。

### 4. 验证

```bat
curl -x http://127.0.0.1:29990 http://ip-api.com/json
```

返回的 IP 应该是手机网络的出口，而不是宽带的。

---

## 快速开始：Linux

### 1. 编译

需要 Go 1.26 或更新版本：

```bash
git clone https://github.com/verdantmaple/cnetwork.git ~/cnetwork
cd ~/cnetwork
go build -o bin/cnetworkd ./cmd/cnetworkd
```

### 2. 查看有哪些网卡

```bash
./bin/cnetworkd list
```

会列出每张网卡的名字、USB ID、MAC、网关、DNS，以及它能不能用。

### 3. 生成并修改配置

```bash
./bin/cnetworkd config init              # 生成示例配置到 ~/.config/cnetwork/config.yaml
$EDITOR ~/.config/cnetwork/config.yaml   # 按 list 的结果修改 match 条件
./bin/cnetworkd config check             # 校验配置
```

### 4. 授权并运行

建立路由表需要 `CAP_NET_ADMIN` 权限（Linux 的网络管理权限）。推荐用 systemd 用户服务来授予：

```bash
mkdir -p ~/.config/systemd/user
cp deploy/systemd/cnetworkd.service ~/.config/systemd/user/
# unit 里默认程序在 ~/cnetwork/bin/cnetworkd，放在别处时改成实际路径
systemctl --user daemon-reload
systemctl --user enable --now cnetworkd
```

临时调试也可以用 `setcap`，但**它绑定在文件上，每次重新编译都会失效**：

```bash
sudo setcap cap_net_admin,cap_net_raw+ep bin/cnetworkd
./bin/cnetworkd run
```

要作为系统服务运行时，参考 `deploy/systemd/cnetworkd-system.service`。

### 5. 验证出口确实分开了

```bash
curl -x http://127.0.0.1:29990 http://ip-api.com/json    # 手机出口
curl -x http://127.0.0.1:29989 http://ip-api.com/json    # 宽带出口
curl http://ip-api.com/json                              # 系统默认路由
```

### 别让手机网卡成为系统默认出口（Linux）

手机一插上，NetworkManager 往往会给它一条默认路由，浏览器、系统更新都可能开始消耗手机流量。
让它只给 cnetwork 用：

```bash
nmcli connection modify <连接名> ipv4.never-default yes ipv6.never-default yes
```

cnetwork 会自己从 DHCP 租约里找到网关，不受这个设置影响。

---

## 配置文件

默认位置：

| 平台 | 配置 | 数据（流量统计等） |
|---|---|---|
| Windows | `%APPDATA%\cnetwork\config.yaml` | `%LOCALAPPDATA%\cnetwork\` |
| Linux | `~/.config/cnetwork/config.yaml` | `~/.local/share/cnetwork/` |

不用记这些路径：界面「设置」页顶部的「文件位置」会显示实际路径，旁边有「打开」按钮；
`cnetworkd doctor` 也会打印出来。

一个最小配置：

```yaml
probe:
  interval: 5m              # 多久探测一次出口 IP；移动网络按流量计费，取保守值
  timeout: 15s

# 网卡标注：程序无法自动判断哪张网卡限流量，标注一次长期有效
interfaces:
  - match: { usb: "1234:5678" }   # 手机的 USB 厂商:产品 ID，用 cnetworkd list 查看
    label: 手机 USB 共享
    kind: metered                 # metered = 限流量，unlimited = 不限流量
    quota:
      monthly: 50GB
      warnAt: 80                  # 用到 80% 时提醒
      billingDay: 1               # 账单起始日

channels:
  # bind = 流量从哪张网卡出去；listen = 谁能连进来。两者说的是不同的网卡
  - id: phone
    bind: { usb: "1234:5678" }
    listen: 127.0.0.1             # 只允许本机连接
    port: 29990
    enabled: true
```

要点：

- **`match` / `bind` 的优先级是 `usb > mac > ifname`**。手机一定要用 `usb`：
  Android 的 RNDIS（手机 USB 网络共享使用的协议）每次插拔，MAC 和网卡名都可能变。
  指定的设备不在时，**不会**退回按网卡名匹配，以免误用了别的设备。
- **`dns` 留空就使用这张网卡 DHCP 下发的 DNS**，不会退回系统 DNS。
- **监听非回环地址（如 `0.0.0.0` 或局域网 IP）时必须配置 `auth`**，否则配置校验会直接报错。
- 其他字段（UDP 对外地址、访问白名单、MTProto 等）见 `cnetworkd config init` 生成的示例中的注释，
  以及 [DESIGN.md](DESIGN.md)。

### 便携模式

想把整个文件夹拷走、连同全部状态一起带走时使用：

```bat
cnetworkd.exe config portable          :: 开启（会自动把现有配置复制过来）
cnetworkd.exe config portable off      :: 关闭
```

开启后，配置、流量数据和控制接口的 socket 都放在程序所在目录，原理是目录下的 `cnetwork.portable`
标记文件。改完要重启 `cnetworkd` 才生效。

注意三点：程序不要放在 `Program Files` 下（没有写权限）；目录路径不要太深（控制接口使用的 Unix socket
路径有约 108 字节的上限）；升级时只替换两个 exe，不要整个覆盖目录。

---

## 在 Clash 里使用

cnetwork 的每个通道就是一个普通代理节点。

**只用 TCP（网页、大部分 App）**：用 HTTP 节点即可。

```yaml
proxies:
  - name: CNET-PHONE
    type: http
    server: 127.0.0.1          # cnetwork 在另一台电脑上时，填那台电脑的局域网 IP
    port: 29990
```

**需要 UDP（语音、游戏、QUIC 等）**：用 SOCKS5 节点，并打开 `udp`。

```yaml
proxies:
  - name: CNET-PHONE
    type: socks5
    server: 192.168.1.10
    port: 29991
    username: 通道的用户名
    password: 通道的密码
    udp: true                  # 没有这一行就不会转发 UDP
```

界面通道卡片上的「复制 Clash 节点」可以直接生成这段配置。

两条重要规则：

1. **规则要插在订阅规则之前。** 订阅通常以 `MATCH` 兜底，而且自带的规则集里可能已经包含你想指定的域名，
   追加到末尾的规则永远轮不到。
2. **不要把这个节点放进 `fallback` / `url-test` 组。** 出口出问题时，这类策略组会自动切换到别的节点，
   出口 IP 随之改变，而保持出口固定正是 cnetwork 的目的。

[deploy/clash/](deploy/clash/) 里有完整的规则模板（Clash Verge 扩展脚本和覆写文件），
以及踩坑记录 [LESSONS.md](deploy/clash/LESSONS.md)。

---

## 让局域网里的其他电脑使用

一台常开的电脑运行 cnetwork，局域网里的其他电脑和手机通过它的端口出网：

```text
运行 cnetwork 的电脑（192.168.1.10）
  cnetworkd :29991 → 手机 USB 网卡 → 固定出口
      ↑ 局域网
  其他电脑 / 手机：Clash 节点填 192.168.1.10:29991
```

1. **把通道的 `listen` 改成 `0.0.0.0` 或这台电脑的局域网 IP，并配置用户名和密码。**
   否则同一网段的任何人都能使用你的手机流量。
2. **在防火墙里放行端口。** Windows（管理员命令行）：

   ```bat
   netsh advfirewall firewall add rule name="cnetwork" dir=in action=allow protocol=TCP localport=29990-29999
   ```

   需要 UDP 时，还要放行 `cnetworkd.exe` 的 UDP 入站，例如（管理员 PowerShell）：

   ```powershell
   New-NetFirewallRule -DisplayName "cnetwork UDP LAN" -Direction Inbound -Action Allow `
     -Program "C:\cnetwork\cnetworkd.exe" -Protocol UDP -LocalPort 29990-29999 `
     -Profile Private -RemoteAddress LocalSubnet
   ```

3. **这台电脑上的其他代理程序也要绑定出口网卡。** 比如同一台电脑上的 Clash 连接订阅节点时，
   如果系统默认路由正好落在手机网卡上，这些流量也会消耗手机套餐：

   ```yaml
   proxy-providers:
     my-subscription:
       override:
         interface-name: eth0   # 宽带网卡的名字
   ```

---

## 从公网访问

cnetwork 提供的 HTTP / SOCKS5 是**明文协议**，用户名和密码只做了 base64 编码，抓包就能看到。
**不要把通道端口直接映射到公网。**

正确做法是在 cnetwork 前面加一层加密代理（例如 sing-box），让 cnetwork 只监听 `127.0.0.1`：

```text
公网客户端 ──加密──> sing-box ──本机回环──> cnetworkd ──> 指定网卡
```

加密层不改变出口 IP，固定出口仍由 cnetwork 保证。配置模板见 [deploy/singbox/](deploy/singbox/)
（目前是模板，尚未经过完整的实际部署验证）。

**只给 Telegram 用的话**：cnetwork 内置了 MTProto（Telegram 自带加密的代理协议）入口，
可以直接对公网开放，见 [deploy/mtproto/](deploy/mtproto/)。

### 用家庭宽带做入口时的 UDP 与动态 IP

通过路由器端口映射从外部访问 SOCKS5 UDP 时：

- 端口映射要**同时转发 TCP 和 UDP**，并且内外端口号保持一致；
- 在通道里填写「对外访问地址」（配置字段 `udpAdvertiseIP`，可以填 IP 或 DDNS 域名）。
  服务端会把这个地址告诉 SOCKS5 客户端，客户端按这个地址发送 UDP；
- 填域名时，cnetwork 每 30 秒重新解析一次。公网 IP 变化后，新建的 UDP 会话会使用新地址，
  已有连接不会被主动断开。cnetwork 只负责解析域名，DDNS（动态域名，自动把域名指向当前公网 IP）
  的更新由路由器或其他工具完成。

---

## 可选组件：动态 IP 上报与访问白名单

这部分是**可选的**，只在「家庭宽带的公网 IP 经常变，又要从外部访问」时才需要。

| 组件 | 运行在哪 | 作用 | 文档 |
|---|---|---|---|
| `cnet-addressd` | 一台有固定公网 IP 的服务器 | 接收家庭宽带当前的公网 IP，提供查询接口和 SSE（服务器单向推送事件流）变更通知 | [deploy/addresshub/](deploy/addresshub/) |
| `cnetworkd` 内置上报 | 运行 cnetwork 的电脑 | 定时把家庭宽带当前的公网 IP 报给 `cnet-addressd`，并自动更新 UDP 对外地址 | 同上 |
| `cnet-receiver` / `cnet-allow-client` | 使用端设备 | 上报使用端自己的 IP，让 cnetwork 只接受这些来源的连接（访问白名单） | [deploy/access/](deploy/access/) |

启用动态 IP 上报：在 `cnetworkd` 所在目录放一份 `address-report.json` 和服务器证书：

```json
{
  "enabled": true,
  "server": "https://198.51.100.10:58119",
  "endpoint": "home",
  "reportToken": "填写服务器分配的 64 位十六进制上报密钥",
  "certificateFile": "address-server.crt",
  "proxyPort": 29991,
  "intervalSeconds": 5
}
```

**`address-report.json` 里有上报密钥，不要提交到代码仓库，也不要公开分享。**

---

## 图形界面

| 页面 | 内容 |
|---|---|
| 通道 | 新建、编辑、删除、启停通道；出口 IP 与网络类型；实时速率曲线；连接明细；复制 Clash 节点 |
| 网络环境 | 所有网卡的 IP / 网关 / DNS / MAC / 流量；系统默认路由在哪张网卡上；可直接测试任意网卡的出口 |
| 流量统计 | 按网卡的累计和月度用量，与配额对比 |
| 公网 IP | 家庭宽带公网 IP 的变更记录（需要启用动态 IP 上报） |
| MTProto | Telegram 代理入口的启停、设置，复制 `tg://` 链接 |
| 访问白名单 | 允许连接的来源 IP |
| 日志与诊断 | 最近 1000 条日志，按级别筛选 |
| 设置 | 探测间隔、网卡标注与配额、文件位置；修改后立即生效 |

| 实时连接监控 | 网络环境 |
|---|---|
| ![通道的实时连接明细：协议、来源、目标、传输量](docs/images/monitor.png) | ![网络环境页：每张网卡的地址、网关、DNS、流量](docs/images/network.png) |
| **流量统计** | **公网 IP 变更日志** |
| ![流量统计页：按日和按账单周期的用量](docs/images/traffic.png) | ![公网 IP 变更日志：每个 IP 的生效时间和持续时长](docs/images/ip-history.png) |

几个行为说明：

- **关闭窗口只是隐藏到托盘**，代理照常运行；
- 托盘菜单里的「退出（不影响代理通道）」只退出界面；「退出并停止代理」会同时停掉 `cnetworkd`（会二次确认）。
  默认不停止代理是有意为之：局域网里可能还有其他设备在用这些端口；
- **连接明细**只保存在内存里，不记录请求内容、URL 路径和认证信息，也不解密 HTTPS。每个通道可以单独关闭。

---

## 命令参考

```text
cnetworkd run    [-config <路径>]      守护进程：按配置启动全部通道
cnetworkd config init|check           生成示例配置 / 校验现有配置
cnetworkd config portable [off]       开启 / 关闭便携模式
cnetworkd list                        列出网卡、网关、DNS、流量、可用性
cnetworkd doctor                      自检：文件位置、权限、网卡、默认路由
cnetworkd probe  -iface <网卡>         直接绑定网卡探测公网出口
cnetworkd serve  -iface <网卡> [选项]   启动单个通道（不读配置，调试用）
cnetworkd route  list|cleanup         查看 / 清理本程序建立的路由表（Linux）
```

`cnetworkd` 的控制接口是跑在 Unix socket 上的 HTTP API，图形界面就是通过它工作的。
例如 `GET /v1/monitor` 返回实时速率，`POST /v1/shutdown` 让 daemon 先保存流量数据再退出。

---

## 排查：局域网连不上

按顺序查，每一步都注明了在哪台机器上做。

**1. 监听地址**〔运行 cnetwork 的电脑〕，最常见的原因

```bash
netstat -ano | findstr <端口>      # Windows
ss -tlnp | grep <端口>             # Linux
```

如果显示的是 `127.0.0.1:<端口>`，问题就在这里：回环地址只接受本机连接。改成 `0.0.0.0` 或局域网 IP。

**2. 防火墙**〔运行 cnetwork 的电脑〕：见[上文](#让局域网里的其他电脑使用)。

**3. 使用端自己的代理**〔使用端〕

```bash
nc -vz <运行 cnetwork 的电脑的 IP> <端口>
```

| 结果 | 含义 |
|---|---|
| succeeded | 网络是通的，问题在更上层 |
| Connection refused | 有东西主动拒绝，通常是使用端开了 TUN 模式，把局域网地址也接管了 |
| 超时 | 防火墙拦截 |

使用端开了 TUN 模式时，要给它的 Clash 加上局域网直连规则：

```yaml
rules:
  - GEOIP,LAN,DIRECT
  - IP-CIDR,192.168.0.0/16,DIRECT
  - IP-CIDR,10.0.0.0/8,DIRECT
```

**4. 测试目标本身**〔使用端〕：在开了 TUN 的机器上，直接访问 `http://example.com` 可能因为 Fake-IP
（Clash 用假 IP 应答 DNS 查询的模式）而失败，这和 cnetwork 无关。用 `curl -x` 经过代理测试就不会有这个问题，
因为域名是在 cnetwork 那边、用绑定网卡的 DNS 解析的。

---

## 从源码构建

需要 Go 1.26 或更新版本；构建界面还需要 Node.js（用于打包前端）。

**Linux：**

```bash
go build -o bin/cnetworkd ./cmd/cnetworkd
cd gui/frontend && npm install && npm run build
cd .. && go build -o ../bin/cnetwork-gui .
```

**在 Linux 上交叉编译 Windows 版**（推荐，不用在 Windows 上安装 Go）：

```bash
./build-windows.sh                  # 输出到 bin/
./build-windows.sh /path/to/output  # 或者指定输出目录
```

Windows 版不依赖 CGO（Go 调用 C 代码的机制），所以可以直接交叉编译。

**在 Windows 上编译：** 运行 `build-windows.bat`，或者手动执行：

```bat
go build -o bin\cnetworkd.exe .\cmd\cnetworkd
cd gui && go build -ldflags "-H windowsgui" -o ..\bin\cnetwork-gui.exe .
```

`-H windowsgui` 不能省，否则打开界面时会多出一个控制台窗口。界面的日志写在 `%LOCALAPPDATA%\cnetwork\gui.log`。

**服务器组件：**

```bash
bash deploy/addresshub/build.sh     # 打包 cnet-addressd
bash deploy/access/build.sh         # 打包 cnet-receiver / cnet-allow-client
```

**运行测试：**

```bash
go test ./...
```

### 更换图标

图标嵌在 exe 的资源里（`.syso` 文件已经提交到仓库，平时构建不用管）。要换图标时：

```bash
python3 gui/build/make-icon.py
go run ./tools/mksyso -ico gui/build/windows/icon.ico \
    -out gui/rsrc_windows_amd64.syso \
    -out cmd/cnetworkd/rsrc_windows_amd64.syso
```

---

## 代码结构与文档索引

```text
cmd/cnetworkd/          守护进程与命令行入口
cmd/cnet-addressd/      动态 IP 上报服务器
cmd/cnet-receiver/      访问白名单：接收端
cmd/cnet-allow-client/  访问白名单：使用端的上报程序
internal/netif/         网卡发现、DHCP 信息、默认路由识别
internal/route/         Linux 独立路由表管理
internal/proxy/         绑定网卡的拨号器、每通道 DNS、HTTP/SOCKS5 监听、UDP 转发
internal/channel/       通道生命周期管理
internal/probe/         公网出口探测
internal/traffic/       流量统计与持久化
internal/api/           控制接口（Unix socket 上的 HTTP）
internal/mtproto/       MTProto 入口
internal/addresshub/    cnet-addressd 的核心逻辑
internal/addressreport/ 动态 IP 上报客户端
gui/                    Wails v3 桌面界面
ui-prototype/           界面原型
deploy/                 部署模板与说明（systemd、Clash、sing-box、MTProto、服务器组件）
tools/                  开发工具（图标资源生成等）
```

| 文档 | 内容 |
|---|---|
| [DESIGN.md](DESIGN.md) | 设计与取舍 |
| [ROADMAP.md](ROADMAP.md) | 讨论过但暂未实施的方向，以及为什么现在不做 |
| [deploy/clash/](deploy/clash/) | Clash 规则模板与踩坑记录 |
| [deploy/singbox/](deploy/singbox/) | 公网加密层模板 |
| [deploy/mtproto/](deploy/mtproto/) | Telegram 代理入口 |
| [deploy/addresshub/](deploy/addresshub/) | 动态 IP 上报服务器 |
| [deploy/access/](deploy/access/) | 访问白名单 |
| [md/术语表.md](md/术语表.md) | 项目术语表 |

---

## 术语表

本文用到的主要术语。完整列表见 [md/术语表.md](md/术语表.md)。

| 术语 | 含义 |
|---|---|
| 通道（channel） | 一张网卡 + 一个监听端口，cnetwork 的基本单位 |
| 出口 / 出口 IP | 流量离开这张网卡后，外部网站看到的公网 IP |
| cnetworkd | cnetwork 的守护进程 |
| RNDIS | Android 手机 USB 网络共享使用的协议 |
| `never-default` | NetworkManager 的选项，让这张网卡不成为系统默认出口 |
| `IP_UNICAST_IF` | Windows 指定出站网卡的 socket 选项 |
| SOCKS5 UDP ASSOCIATE | SOCKS5 协议里转发 UDP 的命令 |
| NAT64 | IPv6-only 网络访问 IPv4 地址时使用的地址转换 |
| TUN 模式 | 代理客户端创建虚拟网卡，接管系统的全部流量 |
| Fake-IP | Clash 用假 IP 应答 DNS 查询的模式 |
| DDNS | 动态域名，自动把域名更新为当前的公网 IP |
| SSE | 服务器单向推送事件流，这里用于 IP 变化通知 |
| MTProto | Telegram 自带加密的代理协议 |
| Wails | 用 Go 编写桌面界面的框架 |

---

## 许可证

[MIT](LICENSE)
