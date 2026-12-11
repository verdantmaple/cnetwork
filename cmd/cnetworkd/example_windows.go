//go:build windows

package main

// Windows 上拿不到 USB vid:pid，因此 match 只能用 ifname（网卡的"友好名称"）。
// 好在 Windows 给 USB 网卡分配的名称相对稳定，
// 且 cnetworkd list 会依据网段标出 "Android USB 共享" 之类的性质，便于辨认。
const exampleConfig = `# cnetwork 配置
# 详见 DESIGN.md §5
#
# 先运行 cnetworkd list 查看实际网卡名称，再照着改下面的 ifname。

probe:
  interval: 5m            # 移动流量计费，探测间隔取保守值
  timeout: 15s

# 网卡标注 —— 程序无法自动判断哪张是宽带、哪张限流量，人工标注一次长期有效。
# Windows 上 match 用 ifname（网卡友好名称，如 "以太网 2"）。
interfaces:
  - match: { ifname: "以太网 2" }
    label: 手机 USB 共享
    kind: metered
    quota:
      monthly: 50GB
      warnAt: 80
      billingDay: 1       # 账单起始日，多数套餐不是 1 号结算

  - match: { ifname: "以太网" }
    label: 宽带
    kind: unlimited

channels:
  # bind = 流量从哪张网卡出去；listen = 谁能连进来。两者是不同的网卡。
  - id: phone
    bind: { ifname: "以太网 2" }
    listen: 127.0.0.1
    port: 29990           # 同时监听 29990/TCP 和 29990/UDP
    enabled: true
    # dns 留空则用该网卡下发的 DNS。
    # 绝不回落到系统 DNS —— 装了 Clash TUN 时系统 DNS 会返回
    # 198.18.x.x 这类只在隧道内有效的 Fake-IP，绑定物理网卡后必然连不上。

  - id: broadband
    bind: { ifname: "以太网" }
    listen: 127.0.0.1
    port: 29989
    enabled: false

  # 中转场景：监听非回环地址时必须配置 auth，
  # 否则同网段任何人都能用你的手机流量和固定区域出口。
  # - id: phone-lan
  #   bind: { ifname: "以太网 2" }
  #   listen: 192.168.1.10
  #   port: 29991
  #   udpAdvertiseIP: proxy.example.com # 映射 IP 或 DDNS 域名；每 30 秒解析，端口不变
  #   auth:
  #     username: work
  #     password: 改成你自己的密码
  #   enabled: false

# 来源 IP 白名单（访问控制），可选，默认不启用。
# 启用后所有通道入口和 MTProto 入口只接受白名单里的来源 IP，其他连接直接关闭。
# 名单 = 本机和局域网（默认放行）+ static + 地址服务器推送的动态名单（dynamic: true，
# 需要程序旁有已启用的 address-report.json）。推荐在界面「访问白名单」页修改，立即生效；
# 直接改这个文件则需重启 cnetworkd。
# 详见 deploy/access/README.md。
# accessControl:
#   enabled: true
#   dynamic: true
#   static:
#     - 203.0.113.7
`
