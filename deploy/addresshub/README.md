# cnet-addressd：公网地址发布服务

适用 Ubuntu 24.04，独立 Go 二进制，不需要安装 Go、数据库或 Nginx。
API 地址为 `https://<服务器公网IP>:58119`（58119 是默认端口；下文示例中服务器公网 IP 用 `198.51.100.10`），
发布的家庭代理端口为 `29991`。
只发布地址信息，不承载代理业务流量，不改变手机 USB 出口。

## 安装

下载并解压发布包，在解压目录执行（把 `<public-ip>` 换成这台服务器自己的公网 IPv4，`[api-port]` 可省略，默认 58119）：

```bash
sudo bash install.sh <public-ip> [api-port]
# 例如：sudo bash install.sh 198.51.100.10 58119
```

**首次安装必须传入 public-ip**，它没有默认值：这个 IP 会写进 HTTPS 证书，客户端靠它校验服务器身份，
缺省时安装器直接报错退出。底层的 `cnet-addressd -init` 的 `-public-ip` 参数同样没有默认值，手动初始化时也必须显式给出。
已经安装过（`/etc/cnet-addressd/server.json` 已存在）时可以不带参数直接 `sudo bash install.sh`，传了也只在首次安装时生效。

安装器选择 amd64/arm64 二进制，校验包内 SHA-256，创建独立系统用户、证书与随机密钥，
并通过 systemd 启动、设置开机自启。重复安装保留原配置、证书和密钥。
已安装旧版时，重复安装会保留原端口，需要显式修改后重启：

```bash
sudo python3 - <<'PYCONFIG'
import json
from pathlib import Path
p = Path('/etc/cnet-addressd/server.json')
c = json.loads(p.read_text())
c['listen'] = '0.0.0.0:58119'
p.write_text(json.dumps(c, indent=2) + '\n')
PYCONFIG
sudo systemctl restart cnet-addressd
```

安装器不修改防火墙。需要在云服务商控制台的安全组/防火墙里放行 **TCP 58119**；如主机已启用 UFW（Ubuntu 自带的防火墙前端）：

```bash
sudo ufw allow 58119/tcp
sudo systemctl status cnet-addressd --no-pager
sudo journalctl -u cnet-addressd -n 30 --no-pager
```

不需要放行 UDP 58119，也不需要在固定服务器开放 29991。
家中路由器原有 TCP+UDP 29991 映射保持不变。
不要为了本服务直接启用或重置已有防火墙，以免影响 SSH。

配置文件 `/etc/cnet-addressd/server.json`：

| 字段 | 含义 |
|---|---|
| listen | API 监听地址，默认 0.0.0.0:58119 |
| certFile / keyFile | HTTPS 证书和私钥 |
| stateFile | 地址状态，默认 /var/lib/cnet-addressd/state.json |
| endpoint | 当前第一版单入口 home |
| proxyPort | 家中路由器对外映射端口，默认 29991 |
| reportToken | 仅上报权限，随机 256 位密钥 |
| readToken | 查询和 SSE（服务器单向推送事件流，一条不断开的 HTTPS 长连接）通知权限，另一份随机 256 位密钥 |
| historyFile | 可选。IP 变更历史文件，留空时为 stateFile 同目录下的 `history.json` |

修改配置后 `sudo systemctl restart cnet-addressd`。修改 endpoint 前需为它设置新的 stateFile；
同一 endpoint 修改 proxyPort 后，下一次有效上报会发布新端口并增加版本号。
配置中密钥只交给需要的客户端，不放入 URL、截图、聊天或日志。

## 服务器上手动修改 IP

本地上报机离线时，SSH 登录服务器后执行（将 `实际公网IPv4` 替换为家庭宽带的新公网地址）：

```bash
sudo /usr/local/bin/cnet-addressd -set-ip 实际公网IPv4
sudo /usr/local/bin/cnet-addressd -status
```

命令通过 `/var/lib/cnet-addressd/admin.sock` 通知正在运行的服务，立即保存地址、增加版本号、
记录变更历史并向 SSE 客户端推送，无需重启。只接受有效公网 IPv4，端口仍来自 `proxyPort`。
socket 权限为 `0600`，仅 root 和服务账户可访问，管理功能不开放公网端口，也不使用客户端密钥。
自定义配置路径时在命令中加 `-config /实际路径/server.json`，socket 位于 `stateFile` 同目录。
服务必须处于运行状态；连接失败先检查 `sudo systemctl status cnet-addressd`。

手动地址显示 `manual: true`、`online: true`，在本地离线期间持续有效，重启服务器也保留。
这里 `online` 表示地址可用于同步，手动模式不代表已检测到家庭代理在线，`lastSeen` 为零值。
现有 Clash 同步客户端因此也能在本地上报机离线时接收新地址。
**下一次有效的自动上报会退出手动模式，以实际连接来源 IP 为准**；若上报机仍在线，手动值可能在几秒内被覆盖。
重复设置相同手动 IP 不追加历史；模式切换会增加版本号，同 IP 的模式切换不追加 IP 变更记录。
手动修改只能修正发布地址，不能代替本地代理进程、路由器端口映射或实际网络连接。

## 在服务器查询 IP 变动和运行日志

本说明安装在服务器 `/usr/local/share/doc/cnet-addressd/README.md`，可用
`less /usr/local/share/doc/cnet-addressd/README.md` 随时查看。

直接查询当前地址和完整 IP 变更历史，无需手动填写认证密钥：

```bash
sudo /usr/local/bin/cnet-addressd -status
sudo /usr/local/bin/cnet-addressd -history
```

输出为 JSON；历史包含 `ip`、`previousIP`、`at`、`version` 和 `source`。
`source: report` 表示自动上报，`source: manual` 表示手动修改，旧记录没有来源字段。
历史时间为 UTC（`Z` 结尾），Windows 页面会转换为北京时间。
历史默认保存在 `/var/lib/cnet-addressd/history.json`，最多 1000 条；
可以用 `sudo python3 -m json.tool /var/lib/cnet-addressd/history.json` 离线查看。
旧版没有保存完整历史，升级只能从已有状态补入当前 IP，无法找回升级前全部变动。

服务启动、失败和地址变更的运行日志通过 systemd journal 查询：

```bash
# 最近 100 条日志
sudo journalctl -u cnet-addressd -n 100 --no-pager
# 实时跟踪（Ctrl+C 退出查看，不停止服务）
sudo journalctl -u cnet-addressd -f
# 最近七天的地址变更；时间显示为 UTC
sudo journalctl -u cnet-addressd --since '7 days ago' --utc --no-pager --grep 'address updated:'
```

每次地址或手动模式改变会记录 `source`、`previous`、`ip`、`port`、`version`，
同 IP 的重复自动上报不刷日志。journal 的保留期限由系统设置决定；IP 历史文件独立于 journal 保存。

## 无域名的 HTTPS

初始化生成自签名证书，有效期两年。证书的 IP SAN（证书里登记的服务器 IP，客户端据此校验连的是不是这台服务器）
就是安装时传入的 public-ip，例如 `198.51.100.10`。
通过可信的 SSH/SCP 将 **server.crt** 复制给客户端并显式信任；私钥 server.key 留在服务器。
客户端必须验证证书和服务器 IP，不能使用 curl -k 或 InsecureSkipVerify。
固定服务器使用自签名证书，不需要域名或外部 CA。初始化输出证书 SHA-256 指纹用于核对。
证书到期前需要更新并重新分发信任证书；初始化不会覆盖已有文件。

## API

所有接口要求 `Authorization: Bearer <token>`，响应均带 `Cache-Control: no-store`。
不支持查询参数，不提供匿名健康接口，不记录认证请求头。
服务应直接监听公网；第一版不支持放在 Nginx/CDN 后面。
它只读取真实 TCP 对端地址，忽略 Forwarded / X-Forwarded-For。

### POST /v1/endpoints/home/report

使用 reportToken。请求体为空或 `{}`，不能提交 ip、port 或其他字段。
服务器从连接来源识别公网 IPv4，端口来自服务端配置。
**只能从家庭宽带发起上报。不要在固定服务器或通过手机 USB、订阅节点（上游代理服务）运行上报测试，
否则会将它们的 IP 注册为家庭入口。**

建议每 5 秒请求一次，并在网络恢复时立即请求；服务端响应要求关闭连接，
确保下一次检测使用新 TCP 连接。上报程序应禁用代理环境变量，并确保路由不经 TUN（代理软件接管全部流量用的虚拟网卡）或上游代理。
家中多 WAN 场景还需将到固定服务器的流量固定到承担端口映射的 WAN。

IP/端口改变时，持久化成功后才发布新版本；未改变时只刷新内存中的 lastSeen，避免每五秒写盘。
持久化失败返回 503，保留原状态，不发送变更通知。

### GET /v1/endpoints/home

使用 readToken，示例响应（时间/IP 仅为示例）：

```json
{
  "endpoint": "home",
  "ip": "203.0.113.202",
  "port": 29991,
  "version": 1,
  "updatedAt": "2026-09-23T10:00:00Z",
  "lastSeen": "2026-09-23T10:00:05Z",
  "online": true
}
```

首次上报或手动设置前 ip 为空、version 为 0、online 为 false；客户端不能将空值写入代理配置。
自动模式下，30 秒无有效上报后 online 为 false；仍保留最后已知 IP。
重启恢复 IP/版本，但自动模式的 lastSeen 清零，直到重新收到上报才标记在线。
手动模式下额外返回 `manual: true`，online 持续为 true，直到下一次自动上报接管；lastSeen 为零值。
online 表示近期收到上报或存在有效手动地址，不证明 29991 端口映射或代理出口可用。

### GET /v1/endpoints/home/events

使用 readToken，SSE：

```text
id: 1
event: snapshot
data: {"endpoint":"home","ip":"203.0.113.202",...}

```

连接建立后立刻发送完整状态，地址改变时立即推送，每 15 秒发送状态作为心跳。
每次重连都给最新快照（包括 Last-Event-ID 大于或等于当前版本的情况），不提供历史回放。
慢客户端的待发送通知合并成最新状态，不无限积压。写入超过 5 秒断开。
客户端每次连接都应核对快照，不能仅依赖版本大于上次值（例如服务器备份恢复）。手动/自动模式切换也会增加版本号。
断线指数退避重连，建议 1/2/4/8/15 秒并加随机抖动；遇 429 遵守 Retry-After。
心跳版本可以重复；只有 IP/端口实际变化时才更新代理，避免频繁刷新 Clash。

### GET /v1/endpoints/home/history

> 新增于 北京(UTC+8) 2026-10-26 13:13。

IP 变更历史。**同时接受 readToken 和 reportToken**：运行 cnetwork 的电脑上只保存了上报密钥，
cnetwork 界面「公网 IP 变更日志」页用它来查服务器记录；查询不改变任何状态，放宽到上报密钥没有额外风险。
示例响应（IP/时间仅为示例）：

```json
{
  "endpoint": "home",
  "entries": [
    {"ip": "203.0.113.10", "at": "2026-10-01T02:13:00Z", "version": 1},
    {"ip": "203.0.113.25", "previousIP": "203.0.113.10", "at": "2026-10-06T19:40:00Z", "version": 2}
  ]
}
```

- 只有 IP 真正变化时追加一条，同一 IP 的重复上报不记录；`at` 是服务器收到上报或手动修改的时间（UTC）。
- 新记录的 `source` 为 `report`（自动上报）或 `manual`（本机命令手动修改），旧记录可能没有该字段。
- 按时间从旧到新，最多保留 1000 条，超出丢弃最旧的。
- 写盘失败只记日志，不影响地址发布（上报照常返回 200）；文件损坏时服务照常启动，从空历史开始。
- 从旧版升级时历史文件还不存在，服务启动后会把 state 里的当前 IP 补成第一条，
  它的时间是那个 IP 的生效时间，不是真实的分配时间。
- 旧版服务器没有这个接口（返回 404），cnetwork 界面会提示「服务器版本过旧」。

升级方法：在服务器上用新发布包重新执行 `sudo bash install.sh`（已有配置时可以不带参数），
安装器保留原配置、证书和密钥，只替换二进制并重启服务。历史文件写在
`/var/lib/cnet-addressd/`，systemd 单元已放行这个目录，不需要改单元文件。

### 手工查询

将 readToken 保存到本机权限受限的 `read.headers` 文件，内容一行：

```text
Authorization: Bearer 实际的readToken
```

证书放在同目录，然后执行（不会把密钥放入命令行参数）：

```bash
chmod 600 read.headers
curl --noproxy '*' --cacert server.crt --header @read.headers \
  https://198.51.100.10:58119/v1/endpoints/home
curl --noproxy '*' --cacert server.crt --header @read.headers --no-buffer \
  https://198.51.100.10:58119/v1/endpoints/home/events
```

在家庭宽带电脑另建 `report.headers`，使用 reportToken：

```bash
curl --noproxy '*' --cacert server.crt --header @report.headers \
  --request POST https://198.51.100.10:58119/v1/endpoints/home/report
```

`--noproxy` 只绕过应用层代理，不能绕过操作系统 TUN；有 TUN 时需为 API 服务器配置直连。
私网或 IPv6 来源上报返回 422。认证失败 401，未知路径/方法 404，请求格式 400，
超限请求体 413，限频/订阅超额 429，状态写盘失败 503。

## 基础限频和资源防护

- 全局请求：20 次/秒，突发 80；单 IP：120 次/分钟，突发 30，未认证请求也计入。
- 有效上报额外限制：30 次/分钟，突发 6，不能靠切换来源 IP 绕过。
- 限频来源表最多 4096 项；5 分钟未活动的项定期清理，表满时拒绝新来源。
- TCP 同时最多 128 条，TLS 握手前生效；仅 HTTP/1.1，不接受 HTTP/2 多路流绕过连接上限。
- SSE 全局最多 32 条、同 IP 最多 4 条；通知队列容量 1。
- TLS 最低 1.2；请求头配置上限 8 KiB（Go HTTP 解析器有少量额外读取余量）；请求体 1 KiB。
- 请求头超时 5 秒，读取总超时 10 秒，普通写入超时 10 秒，空闲连接 20 秒。
- 拒绝私网、回环、链路本地、CGNAT、文档示例网段等非公网 IPv4 上报。
- systemd 使用非 root 用户，限制写入目录，内存上限 128 MiB、文件句柄 512。
- 不按每次攻击或 TLS 错误写日志，避免无效请求造成日志刷盘放大。

这些是应用层滥用防护，不是大流量 DDoS 清洗。带宽打满或分布式连接占满仍需要云服务商提供的防护。

## 与 cnetwork / Clash 的衔接

这份交付是**固定服务器端**。Windows cnetwork 已支持程序旁的 address-report.json 自动上报配置、
动态 UDP 对外地址和顶部 IP 显示。Linux 上的 Clash 节点可以用外部脚本订阅 SSE 事件自动更新（本仓库不包含该脚本）；
部署服务器本身不会自动修改现有节点。
客户端按以下接口契约接入，无须改变服务器协议：

1. 家中 Windows 默认出口经宽带，每 5 秒 POST report，禁用应用代理并保证 API 服务器直连。
2. 使用返回 IP 热更新 cnetwork 的 UDP 对外地址，不调用会重启通道的普通编辑接口。
3. 电脑更新程序用 readToken 订阅 events，按最新 IP 更新单独的 CNET provider（Clash 的节点提供者，一组可单独刷新的节点），
   再调用 Mihomo（Clash Meta 内核，提供刷新节点的控制接口）刷新。
4. API 服务不可达时保留最后地址并显示过期；恢复时获取快照。
5. 手机继续使用原 DDNS（动态域名，公网 IP 变化时自动更新解析）域名；HTTP/SOCKS、监听端口和 USB 业务出口保持原配置。

## 访问白名单

> 更新时间：北京(UTC+8) 2026-11-17 10:22

本服务还维护 cnetwork 的访问白名单（只允许名单里的来源 IP 连接 cnetwork 代理入口）：
各使用端用自己的设备令牌上报 IP（`POST .../client-report`），管理员在本机用
`-device-add`、`-device-remove`、`-device-ip-remove`、`-allow-add`、`-allow-remove`、`-access` 管理设备和手动条目，
`sudo cnet-addressd -show` 一页看完 cnetwork 当前地址、各设备 IP（旧 IP 默认保留 12 小时）和手动条目，
cnetworkd 用 reportToken 订阅 `GET .../allowlist/events` 拿到完整名单。
白名单状态保存在 `/var/lib/cnet-addressd/access.json`；该文件损坏时服务拒绝启动。
完整说明、部署顺序和接收端（cnet-receiver）见 [deploy/access/README.md](../access/README.md)。

## 源码构建与测试

在 cnetwork 项目根目录：

```bash
go test -race ./internal/addresshub ./cmd/cnet-addressd
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o cnet-addressd ./cmd/cnet-addressd
```

标准库实现，无新增 Go 依赖。源码在 cmd/cnet-addressd 与 internal/addresshub。
