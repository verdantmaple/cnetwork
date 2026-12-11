# 访问白名单与 Ubuntu 接收端

> 更新时间：北京(UTC+8) 2026-11-17 16:00
>
> 术语解释以项目术语表 `md/术语表.md` 为准，本文末尾列出本文新引入的术语。

## 1. 这是什么

cnetwork 的代理入口已经有密码，但密码一旦被暴力破解，任何人都能用。访问白名单（只允许名单里的来源 IP 建立连接）
是在密码之外多加的一层：攻击者就算拿到密码，他的 IP 不在名单里也连不进来。

整套东西由四部分组成：

| 部分 | 跑在哪 | 做什么 | 源码 |
|---|---|---|---|
| cnet-addressd（地址服务器，已有，本次升级） | 198.51.100.10 | 原来只发布 cnetwork 的公网入口；现在还维护白名单：接收各使用端的 IP 上报、管理手动条目、把完整名单推给 cnetworkd | `cmd/cnet-addressd/`、`internal/addresshub/access.go` |
| cnetworkd（已有，本次升级） | 装 cnetwork 的机器 | 订阅白名单；新连接进来时检查来源 IP，不在名单里就直接关闭 | `internal/access/`、`cmd/cnetworkd/access_control.go` |
| cnet-allow-client（新） | 每台使用端（Windows / Ubuntu） | 每 3 秒向地址服务器上报一次，服务器把来源 IP 记为这台设备的当前 IP | `cmd/cnet-allow-client/`、`internal/clientreport/` |
| cnet-receiver（新） | 要使用 cnetwork 代理的 Ubuntu 服务器 | 实时接收 cnetwork 的新地址：本机固定转发端口 + 地址文件 + 可选命令；同时上报本机 IP | `cmd/cnet-receiver/` |

```
使用端 ──每 3 秒 client-report──▶ 地址服务器 ◀──每 5 秒 report── cnetworkd
                                     │  allowlist/events（SSE 推送白名单）
                                     └──────────────────────────────▶ cnetworkd：Accept 时查名单
Ubuntu 服务器 cnet-receiver ──events（订阅地址）──▶ 地址服务器
          程序 → 127.0.0.1:29991 → cnet-receiver 转发 → cnetwork 当前公网入口
```

SSE（Server-Sent Events，服务器推送事件，一条不断开的 HTTPS 长连接）用来推送白名单和地址变化，所以更新是即时的，不靠轮询。

## 2. IP 变化时会不会断开

- **白名单只在新连接建立时检查一次**，已经建立的连接不会因为名单变化被断开。
- 使用端的公网 IP 变了，它连在 cnetwork 上的旧连接**本来就会断**（TCP 连接靠来源 IP+端口识别），这跟白名单无关。
- 真正受影响的只有 IP 刚变后的几秒：Clash 用新 IP 重连，但新 IP 还没上报进名单，这几次连接会被拒绝。
  空窗大约等于一个上报间隔（默认 3 秒）加上推送延迟（不到 1 秒），客户端重试一两次就好了。
- 旧 IP 不会马上从名单里删掉，要等 12 小时没有再从它上报才移除（`clientIPTTLSeconds`，设备 IP 有效期）。
  Wi-Fi 和 4G 来回切换、或者切回原来的网络时，旧 IP 还在名单里，不用等上报。
  设备关机后，它最后的 IP 同样保留 12 小时。
- 保留 12 小时的代价：运营商把你的旧 IP 分给别人后，最长 12 小时内别人的这个 IP 也在名单里（他仍然要过密码这一关）。
  想马上收回某个旧 IP，在地址服务器上执行 `sudo cnet-addressd -device-ip-remove 旧IP`。

## 3. 部署步骤

### 3.1 升级地址服务器

用 `deploy/addresshub/build.sh` 打包，在 198.51.100.10 上照原来的方式执行 `sudo bash install.sh`。
已有的 `server.json`、密钥、证书都会保留。升级后：

- 新增的白名单状态文件 `/var/lib/cnet-addressd/access.json` 会在第一次添加设备或条目时自动创建；
- 设备 IP 有效期默认 43200 秒（12 小时）。要改的话在 `/etc/cnet-addressd/server.json` 里加 `"clientIPTTLSeconds": 3600`（取值 30–86400），再重启服务；
- 服务器重启时，已保存的设备 IP 的「最后上报时间」统一按重启时刻算（停机期间设备没法上报，不能因此全部判过期），所以重启后这些 IP 会再保留一个有效期。

### 3.2 登记设备、添加手动条目（在地址服务器上）

所有管理命令都通过服务器本机的管理 socket 执行，需要 sudo，不经过公网：

```bash
# 登记一台使用端，打印它的 deviceToken（只显示这一次，立刻抄进那台设备的配置）
sudo cnet-addressd -device-add laptop

# 删除设备：令牌立即失效，它的 IP 立即移出名单
sudo cnet-addressd -device-remove laptop

# 手动加固定 IP 或网段（不需要装上报程序的地方，例如办公室固定出口）
sudo cnet-addressd -allow-add 203.0.113.7 -note 办公室
sudo cnet-addressd -allow-add 198.51.100.0/24 -note 公司网段

# 删除手动条目
sudo cnet-addressd -allow-remove 203.0.113.7

# 查看总览（推荐）：cnetwork 当前公网地址是否在线、每台设备的 IP 及剩余保留时间、手动条目、生效名单
sudo cnet-addressd -show

# 设备换网络后，立即删掉它的某个旧 IP（不等 12 小时到期）
sudo cnet-addressd -device-ip-remove 198.51.100.30

# 手动设置 cnetwork 地址（cnetwork 下次上报会覆盖，一般用不到）
sudo cnet-addressd -set-ip 203.0.113.202

# 原始 JSON（给脚本用）：-status 是 cnetwork 地址，-access 是白名单，-history 是 IP 变更记录
sudo cnet-addressd -access
```

`-show` 的输出示例（时间是北京时间）：

```text
■ cnetwork 公网入口（地址入口 home）
  当前地址：203.0.113.202:29991   在线
  最后上报：2026-11-17 10:21:45（3 秒前）
■ 使用端设备（1 台；某个 IP 超过 12 小时没再上报就移出白名单）
  laptop（登记于 2026-11-16 17:46:30）
      203.0.113.20     当前   最后上报 2026-11-17 10:21:47（1 秒前），还剩 12.0 小时
      198.51.100.30    旧 IP  最后上报 2026-11-17 08:02:11（2.3 小时前），还剩 9.7 小时
■ 手动条目（1 条，永久有效，直到手动删除）
  203.0.113.0/24      办公室  添加于 2026-11-16 17:46:30
```

`-device-ip-remove` 只删 IP 不删设备：设备如果此刻还在从这个 IP 上报，几秒后会被重新加回来。
要彻底禁止一台设备，用 `-device-remove`。

规则：

- 设备名只能用小写字母、数字、`-`、`_`，最长 32 个字符，最多 64 台设备；
- 手动条目最多 256 条；IPv4 网段至少 `/8`，IPv6 网段至少 `/32`（拒绝 `0.0.0.0/0` 这类等于关掉白名单的输入）；
- 每台设备同时最多保留 8 个 IP，超过时丢弃最久没上报的那个。

### 3.3 在 cnetworkd 上启用白名单

**推荐在界面里操作**：打开 cnetwork 界面左侧的「访问白名单」页（盾牌图标），或者「设置」页里的「访问白名单」一节（两处是同一套管理界面，改动立即生效，不用点「保存设置」），可以：

- 启用 / 关闭白名单、订阅 / 停止订阅地址服务器的动态名单、切换局域网是否放行；
- 添加、删除本机固定条目（IP 或网段，可带备注）；
- 查看「最近被拒绝的来源」，确认是自己的设备后一键「加入白名单」；
- 查看地址服务器推送过来的动态名单（只读，要改去地址服务器上用 `cnet-addressd`）。

界面里的修改**立即生效、不用重启**，同时写回 `config.yaml`。界面本身通过本机连接 cnetworkd，不会被白名单挡住。

也可以直接改配置文件（`config.yaml`），改完需要重启 cnetworkd：

```yaml
accessControl:
  enabled: true
  dynamic: true        # 订阅地址服务器上的白名单
  # denyLAN: false     # 默认放行本机和局域网，一般不用改
  # static:            # 只在本机生效的固定条目（可选）
  #   - 203.0.113.7                # 只写地址
  #   - cidr: 198.51.100.0/24      # 带备注的写法
  #     note: 公司网段
```

| 字段 | 默认 | 含义 |
|---|---|---|
| `enabled` | false | 是否启用白名单。不写这一段等于不启用，行为和以前完全一样 |
| `dynamic` | false | 是否订阅地址服务器上的动态白名单。需要程序旁有已启用的 `address-report.json`（服务器地址、证书、上报密钥都取自那里） |
| `denyLAN` | false | 为 true 时不再默认放行本机和局域网地址（127/8、10/8、172.16/12、192.168/16、169.254/16、::1、fc00::/7、fe80::/10） |
| `static` | 空 | 只在本机生效的固定 IP 或网段，可带备注（`cidr` + `note`，备注最长 64 字） |

生效范围：所有通道入口（HTTP 和 SOCKS5 共用端口）和 MTProto 入口。
SOCKS5 的 UDP 不用单独检查：UDP 只接受和已认证的 TCP 控制连接同一来源 IP 的数据报。

**先装好使用端再启用**：启用的那一刻，没有上报的使用端就连不进来了。建议顺序是 3.1 → 3.2 → 3.4（装好各使用端并确认上报成功）→ 最后 3.3。

查看运行状态：界面「访问白名单」页，或控制面接口 `GET /v1/access`（是否启用、名单条目、被拒次数、最近被拒绝的来源、与地址服务器的连接是否正常）。

### 3.4 安装使用端上报程序 cnet-allow-client

**先准备两个文件**，和程序放在同一目录：

- `server.crt`：地址服务器证书，从服务器 `/etc/cnet-addressd/server.crt` 拷过来（公开文件，不是密钥）；
- `allow-client.json`：照 `allow-client.example.json` 改，填入 3.2 登记时拿到的 `deviceToken`。

先检查一次：

```bash
./cnet-allow-client -once
```

看到「上报成功：设备 laptop，服务器看到的出口 IP 是 …」就说明配置正确。
**核对一下这个 IP 是不是你访问 cnetwork 时的出口 IP**：如果本机开着 Clash 的 TUN 模式（系统级接管全部流量），
上报请求可能被 Clash 转发出去，服务器看到的就是代理节点的 IP。这种情况要在 Clash 规则里给地址服务器的 IP（示例中是 `198.51.100.10`）
加一条 DIRECT（直连）规则，例如 `IP-CIDR,198.51.100.10/32,DIRECT,no-resolve`。

**Windows**：把 `cnet-allow-client.exe`、`allow-client.json`、`server.crt` 放进同一个目录（例如 `C:\cnet-allow-client\`），
用管理员身份打开 PowerShell，创建一个开机自动运行的计划任务：

```powershell
$dir = 'C:\cnet-allow-client'
$action  = New-ScheduledTaskAction -Execute "$dir\cnet-allow-client.exe" -Argument "-log `"$dir\allow-client.log`"" -WorkingDirectory $dir
$trigger = New-ScheduledTaskTrigger -AtStartup
$settings = New-ScheduledTaskSettingsSet -RestartCount 999 -RestartInterval (New-TimeSpan -Minutes 1) -ExecutionTimeLimit 0
Register-ScheduledTask -TaskName 'cnet-allow-client' -Action $action -Trigger $trigger -Settings $settings -User 'SYSTEM' -RunLevel Highest
Start-ScheduledTask -TaskName 'cnet-allow-client'
```

日志在 `allow-client.log`，超过 2MB 时自动清空重写。停用：`Unregister-ScheduledTask -TaskName cnet-allow-client`。

**Ubuntu**：

```bash
sudo install -m 0755 cnet-allow-client-linux-amd64 /usr/local/bin/cnet-allow-client
sudo install -d -m 0755 /etc/cnet-allow-client
sudo install -m 0644 allow-client.json server.crt /etc/cnet-allow-client/
sudo install -m 0644 cnet-allow-client.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now cnet-allow-client
journalctl -u cnet-allow-client -f
```

`allow-client.json` 里有设备令牌。服务以 systemd 临时分配的用户运行，需要文件可读（0644）。
如果这台机器还有别人登录，改成 `0640` 并把文件属组设成单独的组，再在服务里指定该组。

### 3.5 安装 Ubuntu 接收端 cnet-receiver

适用于：Ubuntu 服务器上的程序要通过 cnetwork 代理上网，并且需要在 cnetwork 换 IP 后自动切过去。

**推荐用法：本机固定转发端口。** 程序的代理固定写成 `127.0.0.1:29991`（用户名、密码照旧写 cnetwork 的），
cnet-receiver 把连接原样转发到 cnetwork 当前地址。cnetwork 换 IP 时：

1. 接收端几乎同时收到推送，后续新连接都转到新地址；
2. 连在旧地址上的转发连接被**主动关闭**，程序马上收到连接断开并重连，不会卡在死连接上等几分钟的超时。

程序完全不用改。转发端口只允许监听回环地址（127.0.0.1 或 ::1）：转发出去的连接在 cnetwork 看来来自这台服务器的公网 IP，
如果对外监听，别人就能借它绕过白名单。

**可选：把代理账号写进配置，程序不用填账号密码。** 在 `forward` 里加上 cnetwork 通道的用户名和密码：

```json
"forward": {
  "listen": "127.0.0.1:29991",
  "username": "通道用户名",
  "password": "通道密码"
}
```

这时程序的代理直接写 `http://127.0.0.1:29991` 或 `socks5://127.0.0.1:29991`，不带账号密码，接收端替它向 cnetwork 认证：

| 协议 | 接收端怎么做 |
|---|---|
| HTTP 代理 | 每个请求都补上 Proxy-Authorization（代理认证头）再发给 cnetwork；HTTPS 的 CONNECT 隧道建立后原样转发 |
| SOCKS5 | 接收端用账号和 cnetwork 完成用户名密码认证；对程序回答「不需要认证」（程序自己带了账号也接受，内容不检查） |

- 程序自己带了账号密码也没关系，会被替换成配置里的这一组。
- 账号配错时：HTTP 程序收到 407，SOCKS5 程序收到「认证方式不被接受」，接收端日志写明原因。
- **代价**：这台机器上任何程序、任何用户连 `127.0.0.1:29991` 都不用密码就能用 cnetwork。只在自己独占的机器上这样配；
  机器上还有别人的程序或容器时，不要填账号，让程序自己带密码。
- 不填 `username` / `password` 时是纯转发，行为和以前完全一样。

**需要真实 IP 的程序：读地址文件。** 每次地址或在线状态变化时，接收端原子写入（先写临时文件再改名，读不到写了一半的内容）
`/var/lib/cnet-receiver/current.json`：

```json
{
  "ip": "203.0.113.202",
  "port": 29991,
  "address": "203.0.113.202:29991",
  "version": 42,
  "online": true,
  "updatedAt": "2026-11-16T17:43:00+08:00",
  "writtenAt": "2026-11-16T17:43:01+08:00"
}
```

| 字段 | 含义 |
|---|---|
| `ip` / `port` / `address` | cnetwork 当前公网入口 |
| `version` | 地址版本号，每次地址变化加一。程序比较它即可判断是否变了 |
| `online` | cnetwork 此刻是否在线（地址服务器 30 秒内收到过它的上报）。离线时 `ip` 仍是最后一次的地址 |
| `updatedAt` | 地址服务器记录的「这个 IP 开始生效」的时间，北京时间 |
| `writtenAt` | 接收端写这个文件的时间，北京时间 |

建议程序每 1 秒检查一次文件修改时间，变了再读，然后比较 `version`。不建议用 inotify（Linux 文件变化通知）直接监听这个文件：
原子替换会换掉整个文件，监听文件本身会丢事件，必须改成监听目录，容易出错。

**还要做别的事：onChange 命令。** 在配置里加 `"onChange": ["/usr/local/bin/你的脚本.sh"]`，地址变化时执行它（不经过 shell，
第一项必须是绝对路径），新地址通过环境变量传入：

| 环境变量 | 含义 |
|---|---|
| `CNET_IP` | 新 IP |
| `CNET_PORT` | 端口 |
| `CNET_ADDRESS` | IP:端口 |
| `CNET_VERSION` | 地址版本号 |
| `CNET_ONLINE` | true / false |

同一时刻只跑一个命令，跑的过程中地址又变了会在跑完后用最新地址再跑一次；每次最多 60 秒。
要往 Redis 写或重启别的程序，都可以在这个脚本里做。

**顺便上报本机 IP。** 这台服务器要用 cnetwork，它的 IP 也得在白名单里。给它登记一个设备
（`sudo cnet-addressd -device-add ubuntu-server`），把令牌填进 `report.deviceToken`，就不用再装 cnet-allow-client。
不需要的话删掉 `report` 整段。

安装：

```bash
sudo install -m 0755 cnet-receiver-linux-amd64 /usr/local/bin/cnet-receiver
sudo install -d -m 0755 /etc/cnet-receiver
sudo install -m 0644 receiver.json server.crt /etc/cnet-receiver/
sudo /usr/local/bin/cnet-receiver -config /etc/cnet-receiver/receiver.json -check   # 检查订阅和上报
sudo install -m 0644 cnet-receiver.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now cnet-receiver
journalctl -u cnet-receiver -f
cat /var/lib/cnet-receiver/current.json
```

`-check` 只订阅一次、上报一次，打印当前地址和本机出口 IP 后退出，不写地址文件。

`receiver.json` 里有只读密钥和设备令牌，权限说明同 3.4 节的 `allow-client.json`。

`receiver.json` 字段：

| 字段 | 必填 | 含义 |
|---|---|---|
| `server` | 是 | 地址服务器，`https://IPv4:端口` |
| `endpoint` | 否 | 地址入口名，默认 `home` |
| `readToken` | 是 | 只读密钥，在服务器 `/etc/cnet-addressd/server.json` 里 |
| `certificateFile` | 是 | 服务器证书；相对路径按配置文件目录展开 |
| `proxyPort` | 否 | cnetwork 对外端口，默认 29991，用来核对推送的地址 |
| `stateFile` | 否 | 地址文件，默认 `/var/lib/cnet-receiver/current.json`，必须是绝对路径 |
| `forward.listen` | 否 | 本机转发端口，只能是回环地址；不写 `forward` 段就不开 |
| `forward.username` / `forward.password` | 否 | cnetwork 通道的代理账号，要么都填要么都不填。填了由接收端代为认证，程序不用带账号密码；用户名不能含冒号，各自最长 255 字节 |
| `onChange` | 否 | 地址变化时执行的命令（数组：程序绝对路径 + 参数） |
| `report.deviceToken` | 否 | 本机设备令牌；不写 `report` 段就不上报 |
| `report.intervalSeconds` | 否 | 上报间隔，2–60 秒，默认 3 |

接收端重启时先从地址文件恢复上次的地址，地址服务器暂时连不上时转发端口照样能用。

## 4. 出错时的行为

白名单是安全功能，原则是**拿不到名单时宁可挡人，也不能变成全部放行**：

| 情况 | cnetworkd 的行为 |
|---|---|
| 地址服务器连不上 | 继续用最后一份名单（内存里或磁盘缓存 `access-allowlist.json`），每 3 秒重连 |
| 启动时还没连上服务器 | 先用磁盘缓存；连缓存都没有时只有固定部分（本机、局域网、`static`）生效 |
| 收到格式不对的名单 | 整份丢弃，断开重连 |
| 配了 `dynamic` 但没有可用的 `address-report.json` | 只有固定部分生效，日志说明原因 |
| 地址服务器重启 | 设备最近 IP 已写盘，重启后不会推一份空名单；这些 IP 从启动时刻重新计算有效期 |
| 白名单状态文件 `access.json` 损坏 | 地址服务器**拒绝启动**并报错，不会悄悄从空名单开始（那会让所有使用端突然被拒） |

| 情况 | cnet-receiver 的行为 |
|---|---|
| 地址服务器连不上 | 保留最后的地址，转发端口照常工作，每 3 秒重连 |
| cnetwork 离线 | 保留最后的地址，地址文件里 `online` 变成 false，不执行 onChange |
| 收到不合法的地址（非公网 IPv4、端口不符、入口不符） | 丢弃并重连，不切换 |

## 5. 日志

cnetworkd 里与白名单相关的日志（都以「访问控制：」开头）：

| 日志 | 何时出现 |
|---|---|
| 已启用，固定白名单 N 条 | 启动时 |
| 已加载上次缓存的动态白名单 N 条 | 启动时读到缓存 |
| 还没有动态白名单缓存 | 第一次启用、还没连上过服务器 |
| 已连上地址服务器，开始接收白名单 | 订阅建立（断开重连后也会出现） |
| 白名单新增 … / 白名单移除 … | 名单内容变化，括号里是来源和设备名或备注 |
| 订阅白名单失败（保留最后一份名单…） | 连接出错，同一原因只记一次 |
| 拒绝不在白名单内的来源 x.x.x.x | 有连接被拒；同一来源 10 分钟内只记一次，括号里有累计拒绝次数 |

地址服务器里的日志以 `access:` 开头：设备登记/删除、设备上报了新 IP、设备 IP 过期、手动条目增删。

## 6. 接口（地址服务器）

| 方法与路径 | 密钥 | 用途 |
|---|---|---|
| `POST /v1/endpoints/home/client-report` | 设备令牌 | 使用端上报；服务器只认 TCP 连接的来源地址，不接受请求体里的 IP。返回 `{"device","ip","ttlSeconds"}`，并要求下次用新连接 |
| `GET /v1/endpoints/home/allowlist` | reportToken | 读取一次完整白名单 |
| `GET /v1/endpoints/home/allowlist/events` | reportToken | SSE 订阅白名单：连上先推一份，变化时推，每 15 秒心跳推一份 |

白名单只开放给 cnetwork 机器（reportToken，上报密钥），不开放给 readToken（只读密钥）：
只读密钥会分发到各个 Clash 接收端，没必要让它们看到所有使用端的 IP。

每台设备上报限速每秒 1 次、突发 5 次；SSE 订阅数与地址订阅合计，全局 32 个、同一来源 IP 4 个。

## 7. 源码构建与测试

在项目根目录：

```bash
TZ=Asia/Shanghai go test -race ./internal/addresshub ./internal/access ./internal/hubclient ./cmd/cnet-receiver ./cmd/cnet-addressd
bash deploy/access/build.sh        # 打包 cnet-allow-client（Windows/Linux）和 cnet-receiver（Linux）
bash deploy/addresshub/build.sh    # 打包服务器端 cnet-addressd
```

## 术语表（本文新引入）

其余术语见项目术语表 `md/术语表.md`。

| 术语 | 含义 | 在本项目中的出处 |
|---|---|---|
| 访问白名单 | 只允许名单里的来源 IP 连接 cnetwork 代理入口 | `internal/access/`、`accessControl` 配置段 |
| 设备令牌（deviceToken） | 每台使用端独立的上报凭据，服务器只存摘要 | `cnet-addressd -device-add` |
| 手动条目 | 管理员在地址服务器上手动加的固定 IP 或网段 | `cnet-addressd -allow-add` |
| 设备 IP 有效期（clientIPTTLSeconds） | 某个设备 IP 多久没再上报就移出名单，默认 43200 秒（12 小时） | `server.json` |
| 最近被拒绝的来源 | cnetworkd 记下的最近 20 个被白名单拒绝的来源 IP | 界面「访问白名单」页 |
| cnet-allow-client | 使用端 IP 上报程序 | `cmd/cnet-allow-client/` |
| cnet-receiver | Ubuntu 服务器接收端：转发端口、地址文件、onChange | `cmd/cnet-receiver/` |
| 本机转发端口 | 接收端在 127.0.0.1 上开的固定端口，原样转发到 cnetwork 当前地址 | `receiver.json` 的 `forward` |
| 代为认证 | 转发端口填了代理账号后，由接收端替本机程序向 cnetwork 认证，程序不用填账号密码 | `receiver.json` 的 `forward.username` / `forward.password` |
| 地址文件 | 接收端写出的 cnetwork 当前地址 JSON | `/var/lib/cnet-receiver/current.json` |
| onChange | 地址变化时执行的命令 | `receiver.json` |
| 原子写入 | 先写临时文件再改名替换，读的一方不会读到写了一半的内容 | 地址文件、白名单缓存 |
| SSE | 服务器推送事件，一条不断开的 HTTPS 长连接 | `allowlist/events`、`events` |
| TUN 模式 | 代理软件用虚拟网卡接管全部流量的模式 | 3.4 节上报出口核对 |
| DIRECT 规则 | Clash 里让指定目标直连、不走代理的规则 | 3.4 节 |
| inotify | Linux 的文件变化通知机制 | 3.5 节 |
