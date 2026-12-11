# Telegram 专用入口：MTProto

> 更新时间：北京(UTC+8) 2026-10-26 13:13
>
> 状态：**已实现**。已在 Linux 上用真实 Telegram 客户端库（gotd）经
> 「MTProto 入口 → 本机 Clash Verge 的 SOCKS5 端口 → Telegram」跑通，
> Clash 连接列表中确认流量从 SOCKS5 端口进入并命中 Telegram 规则。
> 尚未在 Windows 上实际部署验证。
>
> 术语首次出现时括号内有简短解释，文末有术语表；其余术语见 [项目术语表](../../md/术语表.md)。

## 它解决什么问题

手机上的 Telegram 想走家里的网络出去，但不想一直开 Shadowrocket（iOS 上的代理客户端）这类 VPN。
Telegram 自带三种代理：SOCKS5、HTTP 和 MTProto（Telegram 自己的代理协议）。
前两种是明文的，代理密码在公网上可以被截获；MTProto 自带加密，适合直接对公网开放。

cnetwork 内置了一个 MTProto 入口，收到 Telegram 的连接后转给上游代理（通常是运行 cnetwork 的电脑上
Clash Verge 的端口），由 Clash 按规则决定从哪里出去：

```text
手机 Telegram ──MTProto 加密──> 路由器端口映射 ──> cnetwork MTProto 入口
                                                       │ SOCKS5（本机回环，不出网卡）
                                                       ▼
                                            Clash Verge 端口(7897) ──按规则──> Telegram 服务器
```

和代理通道不同，这个入口**不绑定网卡**，出口完全由上游（Clash）决定。

## 安全性

| 项目 | 说明 |
|---|---|
| 加密 | 手机到入口这一段用 MTProto 加密，并用 FakeTLS（把流量伪装成访问某个正常网站的 TLS 连接）包装 |
| 凭据 | 只有一个密钥（secret），没有用户名。密钥写在 tg:// 链接里 |
| 被探测时 | 密钥不对的连接（扫描器、探测）会被原样转给伪装域名的真实网站，探测者看到的是一个普通 HTTPS 站点 |
| 防重放 | 记住见过的握手包，被截获重发的握手会被拒绝 |
| 密钥泄露的后果 | 别人只能拿它连 Telegram，不能把你的网络当通用代理。点「更换密钥」后旧链接立即失效 |

协议实现完全来自开源库 mtg（github.com/9seconds/mtg，MIT 许可，v2.2.8），cnetwork 没有自己写加密代码。

## 第一步：确认 Clash Verge 的端口

在运行 cnetwork 的电脑上的 Clash Verge 里查看「设置 → 端口设置」，混合端口（同时支持 HTTP 和 SOCKS5 的端口）默认是 `7897`。

- cnetwork 和 Clash Verge 在**同一台电脑**上：上游填 `socks5://127.0.0.1:7897`，
  Clash 的「局域网连接」**不需要打开**。
- 不在同一台电脑上：Clash 要打开「局域网连接」，上游填那台电脑的局域网 IP，
  并建议用防火墙只允许 cnetwork 那台电脑访问这个端口。

Clash 里要有让 Telegram 走代理的规则。mtg 按 **IP 地址** 连接 Telegram 数据中心（Telegram 的服务器集群），
不经过域名，所以规则里要有 Telegram 的 IP 段（常见规则集都带，形如 `IP-CIDR,91.108.0.0/16,...,no-resolve`）。

## 第二步：在 cnetwork 里启用

打开 cnetwork 界面，左侧栏的纸飞机图标就是 MTProto 页。

1. 点「修改设置」：
   - **端口**：默认 `29992`，不能和代理通道的端口相同。
   - **监听地址**：默认 `0.0.0.0`（所有网卡）。
   - **上游代理**：填第一步确认的地址，例如 `socks5://127.0.0.1:7897`。
   - **对外地址**：填家里路由器上配置的 DDNS（动态域名，公网 IP 变化时自动更新解析）域名，例如 `home.example.com`。
     留空时用顶部「公网入口 IP」，但 IP 一变链接就失效。
2. 点「测试上游」：cnetwork 会经上游请求一次 Telegram 官方接口，提示「上游可用」才说明 Clash 端口和规则都通。
3. 点「启用」：首次启用会自动生成密钥。

配置写在 cnetwork 的 `config.yaml` 里（位置见界面「设置 → 文件位置」）：

```yaml
mtproto:
    enabled: true
    listen: 0.0.0.0
    port: 29992
    secret: ee...（由界面生成，不要手填）
    upstream: socks5://127.0.0.1:7897
    publicHost: home.example.com
```

## 第三步：路由器端口映射

在路由器管理界面的端口映射（也可能叫「端口转发」「虚拟服务器」）里添加一条：

| 项 | 值 |
|---|---|
| 协议 | **TCP**（MTProto 只用 TCP） |
| 外网端口 | 29992（与 cnetwork 里设置的端口一致） |
| 内网地址 | 运行 cnetwork 的电脑的局域网 IP |
| 内网端口 | 29992 |

Windows 防火墙第一次弹窗时允许 `cnetworkd.exe` 访问网络；没弹窗的话手动放行这个 TCP 端口：

```bat
netsh advfirewall firewall add rule name="cnetwork MTProto" dir=in action=allow protocol=TCP localport=29992
```

## 第四步：导入到手机

在 MTProto 页点「复制 tg:// 链接」或「复制 t.me 链接」，发到手机上（比如发给 Telegram 的
「收藏夹 / Saved Messages」），在手机上点开即可添加代理。

页面上显示的密钥和链接中间部分是遮住的，复制按钮复制的是完整内容。
截图给别人看问题时不会泄露密钥。

## 排查

按顺序查：

1. **MTProto 页状态是不是「运行中」**。「启动失败」时卡片上有原因，最常见的是端口被占用。
2. **「测试上游」是否通过**。不通说明 Clash 端口没开、地址填错，或 Clash 规则没放行 Telegram。
3. **手机连接时「被拒连接」数字有没有涨**：
   - 涨了：连接到达了入口，但密钥不对，或手机时间和运行 cnetwork 的电脑时间相差超过 30 秒。重新导入链接、校准时间。
   - 没涨，「当前连接」也一直是 0：连接没到达入口，查路由器端口映射、Windows 防火墙、动态域名解析是否是当前 IP。
4. **「最近警告」**：显示 mtg 最近一条警告，例如连不上 Telegram 服务器时会写在这里，日志页也有（每类警告一分钟最多记一次）。

## 已知行为

- **探测连接直连**：mtg 把密钥不对的连接转给伪装域名时固定用直连（系统默认路由），不经过上游。
  这些只是扫描器的探测，流量很小。如果系统默认路由落在限流量的手机网卡上，这部分会消耗手机流量。
- **改设置会断开现有连接**：保存设置、启用 / 停用、更换密钥都会重启入口，正在用的 Telegram 会自动重连。
- **统计不保存**：「使用情况」是本次 daemon 启动以来的累计，重启后清零。
- **只支持 SOCKS5 上游**：mtg 的上游只支持 SOCKS5（可带用户名密码）。

## 控制面接口

供界面使用，均在本机控制面上（Unix socket，GUI 令牌保护），不对网络开放：

| 接口 | 作用 |
|---|---|
| `GET /v1/mtproto` | 状态、链接、统计。**返回完整密钥**，因为界面要复制它 |
| `PATCH /v1/mtproto` | 修改 `enabled` / `listen` / `port` / `upstream` / `publicHost`，立即重启入口。首次启用自动补默认端口和密钥 |
| `POST /v1/mtproto/secret` | 生成新密钥，可选 `{"domain":"伪装域名"}`，留空沿用原域名 |
| `POST /v1/mtproto/test-upstream` | 经上游请求 `https://core.telegram.org/getProxyConfig`，返回往返耗时；可选 `{"upstream":"..."}` 测试未保存的地址 |

代码在 `internal/mtproto/`，配置校验在 `internal/config/config.go` 的 `MTProto` 段。

## 本文术语

| 术语 | 含义 | 在本项目中的出处 |
|---|---|---|
| MTProto | Telegram 自己的通信协议；这里指它的代理模式 | `internal/mtproto/` |
| FakeTLS | 把代理流量伪装成访问伪装域名的 TLS 连接；密钥以 `ee` 开头表示 FakeTLS | 密钥格式 |
| 伪装域名 | 写在密钥里的网站域名，FakeTLS 握手和探测转发都用它，默认 `www.microsoft.com` | 「更换密钥」对话框 |
| 域名前置（domain fronting） | 把密钥不对的连接原样转给伪装域名的真实网站，让探测者看到普通网站 | 「被拒连接」计数 |
| 防重放 | 记住见过的握手包，拒绝被截获后重发的同一个握手 | 「重放」计数 |
| mtg | 开源的 MTProto 代理实现（Go 语言），cnetwork 把它当库用 | `go.mod` |
| 上游代理 | 入口把 Telegram 流量转交出去的代理，通常是 Clash Verge 的端口 | `mtproto.upstream` |
| 数据中心（DC） | Telegram 的服务器集群，按编号区分，地址是写死在 mtg 里的 IP | 「测试上游」 |
| tg:// 链接 | Telegram 的代理导入链接，包含服务器、端口、密钥 | 「复制 tg:// 链接」 |
| DDNS（动态域名） | 公网 IP 变化时自动更新解析的域名，这里由家里的路由器维护 | `mtproto.publicHost` |
| 端口映射 | 路由器把外网某端口的连接转给内网某台电脑 | 第三步 |
| Shadowrocket | iOS 上的代理客户端，以 VPN 方式接管手机流量 | 背景说明 |
| gotd | Go 语言的 Telegram 客户端库，只用于本功能的端到端验证，不进入项目依赖 | 状态说明 |
