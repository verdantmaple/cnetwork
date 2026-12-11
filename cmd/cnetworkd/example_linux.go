//go:build linux

package main

const exampleConfig = `# cnetwork 配置
# 详见 DESIGN.md §5

probe:
  interval: 5m            # 移动流量计费，探测间隔取保守值
  timeout: 15s

# 网卡标注 —— 程序无法自动判断哪张是宽带、哪张限流量，人工标注一次长期有效。
# match 优先级 usb > mac > ifname。
# 移动设备务必用 usb：Android RNDIS 的 MAC 是随机的，插拔后 MAC 和接口名都会变。
interfaces:
  - match: { usb: "1234:5678" }
    label: 手机 USB 共享
    kind: metered
    quota:
      monthly: 50GB
      warnAt: 80
      billingDay: 1       # 账单起始日，多数套餐不是 1 号结算

  - match: { ifname: eth0 }
    label: 宽带
    kind: unlimited

channels:
  # bind = 流量从哪张网卡出去；listen = 谁能连进来。两者是不同的网卡。
  - id: phone
    bind: { usb: "1234:5678" }
    listen: 127.0.0.1
    port: 29990
    enabled: true
    # dns 留空则用该网卡 DHCP 下发的 DNS。
    # 绝不回落到系统 DNS —— 用别的网卡视角解析会连错 CDN 节点，
    # 在 IPv6-only 移动网络下还会拿到只在原网络有效的 NAT64 地址。

  - id: broadband
    bind: { ifname: eth0 }
    listen: 127.0.0.1
    port: 29989
    enabled: false

  # 中转场景：监听非回环地址时必须配置 auth，
  # 否则同网段任何人都能用你的手机流量和固定区域出口。
  # - id: phone-lan
  #   bind: { usb: "1234:5678" }
  #   listen: 192.168.1.10
  #   port: 29991
  #   auth:
  #     username: work
  #     passwordFile: /etc/cnetwork/secrets/phone.pass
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
