# cmd/ 目录说明：四个程序分别做什么

> 更新时间：北京(UTC+8) 2026-11-17 16:00
>
> 给刚接手这个项目的人看：`cmd/` 下每个子目录编译出一个独立程序，本文说明每个程序跑在哪台机器上、
> 干什么、怎么配置、相关文档在哪。文中 IP 均为示例值。术语以 `md/术语表.md` 为准。

## 一张图看清关系

```text
            使用端设备（Windows 电脑、Ubuntu 服务器）
            ├─ cnet-allow-client ── 每 3 秒上报「我是谁」──┐
            └─ cnet-receiver ───── 订阅 cnetwork 地址 ────┤
                                                        ▼
                                  固定公网服务器：cnet-addressd
                                  （地址发布 + 白名单汇总）
                                                        ▲
            工作机（家里的 Windows）                      │
            └─ cnetworkd（+ 界面 cnetwork-gui）── 上报公网入口 IP、订阅白名单
```

- 工作机：运行 cnetwork、插着手机网卡的那台 Windows 电脑。
- 使用端：要借用 cnetwork 代理出口的设备。
- 地址服务器：一台有固定公网 IP 的云服务器，家庭宽带换 IP 后靠它告诉大家新地址。

## 总览

| 目录 | 编译出的程序 | 跑在哪 | 一句话作用 | 部署文档 |
|---|---|---|---|---|
| `cmd/cnetworkd/` | `cnetworkd` / `cnetworkd.exe` | 工作机（Windows，也支持 Linux） | 核心后台服务：把每张网卡变成一个本地代理端口，并负责上报、白名单、MTProto 入口 | `README.md`、`DESIGN.md` |
| `cmd/cnet-addressd/` | `cnet-addressd` | 地址服务器（Linux，systemd 服务） | 接收 cnetwork 上报的公网入口 IP 并推送给订阅者；汇总各使用端设备的 IP 生成白名单 | `deploy/addresshub/README.md` |
| `cmd/cnet-allow-client/` | `cnet-allow-client` / `cnet-allow-client.exe` | 使用端（Windows 或 Ubuntu） | 定时向地址服务器报到，让本设备当前公网 IP 进入白名单 | `deploy/access/README.md` |
| `cmd/cnet-receiver/` | `cnet-receiver` | 使用端的 Ubuntu 服务器 | 实时获取 cnetwork 的新地址，提供固定的本机转发端口；可顺带做白名单上报 | `deploy/access/README.md` |

界面程序 `cnetwork-gui` 不在 `cmd/` 下，源码在 `gui/`（Wails（用 Go + 网页做 Windows 桌面程序的框架） + `gui/frontend/` 网页前端），
它启动时自动拉起旁边的 `cnetworkd.exe`，通过控制面操作它，所以两个 exe 必须放在同一目录。

## cmd/cnetworkd/ — 工作机上的核心服务

**作用**

- 通道（一张网卡 → 一个本地 HTTP + SOCKS5 代理端口，流量固定从这张网卡出去）的启动、停止、出口探测。
- 动态 IP 上报（每 5 秒向地址服务器报一次家庭宽带当前公网 IP）。
- MTProto 入口（内置的 Telegram 专用代理）。
- 访问白名单（只允许名单里的来源 IP 连进来，密码之外的第二层防护）。
- 控制面（本机 Unix socket 上的 HTTP 接口，界面通过它读写一切状态）。

**常用命令**

| 命令 | 作用 |
|---|---|
| `cnetworkd run [-config 路径]` | 守护进程模式，按配置启动全部通道（界面会自动用这个模式拉起它） |
| `cnetworkd config init` / `config check` | 生成示例配置 / 校验配置 |
| `cnetworkd doctor [-deep]` | 自检：配置、网卡、通道、端口、权限 |
| `cnetworkd list` | 列出所有网卡和各自的出口 IP |
| `cnetworkd probe -iface 网卡` | 只探测某张网卡的公网出口 |
| `cnetworkd serve -iface 网卡` | 不读配置，单独起一个通道，调试用 |
| `cnetworkd route list` / `route cleanup` | 查看 / 清理本程序建立的路由表 |

**目录里的文件**

| 文件 | 内容 |
|---|---|
| `main.go` | 子命令分发 |
| `run.go` | `run` 模式：加载配置、启动通道、上报器、白名单、MTProto 和控制面 |
| `access_control.go` | 访问白名单运行时管理：界面改了名单立即生效，不用重启 |
| `address_report.go` | 读取程序旁的 `address-report.json`，启动动态 IP 上报 |
| `doctor.go` | `doctor` 自检 |
| `portable.go`、`paths_linux.go`、`paths_windows.go` | 配置、数据、socket 放在哪（Windows 便携模式：都放在 exe 旁边） |
| `example_linux.go`、`example_windows.go` | `config init` 生成的示例配置 |
| `rsrc_windows_amd64.syso` | Windows 图标和版本信息资源，编译时自动链接 |

**配置**：`config.yaml`（通道、网卡标注、MTProto、`accessControl` 白名单），界面上改会自动写回；
`address-report.json`（上报地址服务器用的地址、证书和 reportToken，含密钥，不要外传）。

**编译**：`./build-windows.sh bin` 在 Linux 上交叉编译出 `bin/cnetworkd.exe` 和 `bin/cnetwork-gui.exe`。

## cmd/cnet-addressd/ — 地址服务器

**作用**：一个独立的地址发布服务，对外走 HTTPS（客户端用随包分发的证书校验服务器），每个接口都要密钥。

1. 接收 cnetworkd 的上报，记住 cnetwork 当前的公网入口 IP，变化时用 SSE（服务器单向推送的 HTTP 长连接）推给订阅者
   （cnet-receiver、cnetwork 界面，以及使用者自己的外部同步脚本，本仓库不包含）。
2. 访问白名单汇总：各使用端设备用自己的设备令牌（每台设备一份的上报凭据）报到，服务器记下它们的来源 IP；
   再加上管理员手动加的条目，合成一份白名单推给 cnetworkd。设备换 IP 后旧 IP 保留 12 小时再自动删除。
3. 记录公网入口 IP 的变更历史。

**常用命令**（在服务器上执行，都要 sudo，通过本机 `admin.sock` 管理接口操作运行中的服务）

| 命令 | 作用 |
|---|---|
| `cnet-addressd -show` | 中文总览：cnetwork 当前地址、在线状态、各设备 IP 和剩余时间、手动条目 |
| `cnet-addressd -status` / `-access` / `-history` | 同样的信息，输出原始 JSON（给脚本用） |
| `cnet-addressd -set-ip 203.0.113.10` | 手动设置 cnetwork 地址（cnetwork 下次上报会覆盖） |
| `cnet-addressd -device-add 名字` / `-device-remove 名字` | 登记设备（只打印一次令牌） / 删除设备 |
| `cnet-addressd -device-ip-remove 198.51.100.9` | 立即删掉某个设备 IP，不等 12 小时过期 |
| `cnet-addressd -allow-add 198.51.100.0/24 -note 备注` / `-allow-remove ...` | 增删手动条目 |
| `cnet-addressd -init 目录` | 首次安装时生成证书和配置（`install.sh` 会自动调用） |

**目录里的文件**：`main.go`（参数和服务启动）、`admin.go`（调用本机管理接口）、`show.go`（`-show` 总览）。
业务逻辑在 `internal/addresshub/`。

**配置和数据**：`/etc/cnet-addressd/server.json`（监听地址、证书、reportToken / readToken，含密钥）；
`/var/lib/cnet-addressd/`（当前地址、历史、白名单设备）。

**打包与安装**：`deploy/addresshub/build.sh` 打出 `bin/cnet-addressd-linux-<日期>.tar.gz`；
在服务器上解压后 `sudo bash install.sh`，升级时保留原配置、证书和密钥，只换程序并重启。

## cmd/cnet-allow-client/ — 使用端白名单上报

**作用**：每隔几秒（默认 3 秒）用本设备的令牌请求一次地址服务器。服务器把这次连接的来源 IP
记为该设备当前公网 IP，放进 cnetwork 白名单。设备换网络（换宽带、开热点）后几秒内新 IP 就能连上。

**用法**

| 命令 | 作用 |
|---|---|
| `cnet-allow-client` | 使用程序旁的 `allow-client.json` 持续运行 |
| `cnet-allow-client -config 路径` | 指定配置文件 |
| `cnet-allow-client -once` | 只上报一次并打印服务器看到的 IP，用来检查配置 |
| `cnet-allow-client -log 路径` | 日志写到文件（Windows 计划任务后台运行时用） |

**配置**：`allow-client.json`（地址服务器地址、证书、设备令牌）。Ubuntu 上配 `cnet-allow-client.service`
作为 systemd 服务；Windows 上用计划任务开机运行。上报逻辑在 `internal/clientreport/`。

## cmd/cnet-receiver/ — Ubuntu 服务器上的接收端

**作用**：让服务器上的程序在 cnetwork 换 IP 后自动切过去。

1. 订阅地址服务器推送的 cnetwork 地址，变化时写地址文件（默认 `/var/lib/cnet-receiver/current.json`）。
2. forward（可选）：本机开一个固定转发端口（如 `127.0.0.1:29991`），原样转到 cnetwork 当前地址。
   服务器上的程序把代理写死成这个端口，cnetwork 换 IP 时什么都不用改。
   `forward` 里还可以填 cnetwork 通道的 `username` / `password`，这时接收端代为认证，程序连这个端口不用带账号密码
   （只适合自己独占的机器，因为本机任何程序都能直接用）。
3. report（可选）：顺便把本服务器的公网 IP 上报进白名单（和 cnet-allow-client 做的一样），
   这样一台服务器只需要装这一个程序。
4. onChange（可选）：地址变化时执行一个命令。

**用法**：`cnet-receiver -config /etc/cnet-receiver/receiver.json` 持续运行；加 `-check` 只订阅、上报各一次并打印结果。

**目录里的文件**：`main.go`（启动和 `-check`）、`config.go`（配置读取与校验）、`sync.go`（订阅与写地址文件）、
`forward.go`（固定转发端口）、`receiver_test.go`（测试）。

**打包**：`deploy/access/build.sh` 把 cnet-allow-client 和 cnet-receiver 一起打成
`bin/cnet-access-<日期>.tar.gz`，内含 Linux amd64/arm64、Windows 版本、示例配置和 systemd 单元文件。

## 术语表（本文新出现的，其余见 `md/术语表.md`）

| 术语 | 含义 | 在本项目中的出处 |
|---|---|---|
| 工作机 | 运行 cnetwork、插着手机网卡的 Windows 电脑 | 本文、README.md |
| 使用端 | 借用 cnetwork 代理出口的设备（电脑或服务器） | `cmd/cnet-allow-client/`、`cmd/cnet-receiver/` |
| 地址服务器 | 运行 cnet-addressd 的固定公网云服务器 | `deploy/addresshub/` |
| admin.sock | cnet-addressd 在服务器本机开的管理接口（Unix socket），只有 root 能用 | `/var/lib/cnet-addressd/admin.sock` |
| forward | cnet-receiver 的固定转发端口功能 | `receiver.json` 的 `forward` 段 |
| onChange | cnet-receiver 在地址变化时执行的命令 | `receiver.json` 的 `onChange` 字段 |
| 便携模式 | Windows 上配置、数据都放在 exe 旁边，整个目录拷走就能用 | `cmd/cnetworkd/portable.go` |
| systemd | Linux 的服务管理器，负责开机启动和崩溃重启 | `deploy/*/*.service` |
