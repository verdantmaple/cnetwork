# 用 sing-box 给 cnetwork 加一层加密

> 更新时间：北京(UTC+8) 2026-08-20 11:07

> ⚠️ **状态：规划中，尚未实施。**
>
> 这份方案已经论证清楚，但**没有在真实环境部署过**，
> 配置模板也**没有用 `sing-box check` 校验过** ——
> 只验证了 JSON 结构合法、outbound 指向回环、引用的 tag 存在。
>
> 真要部署时，先跑一遍 `sing-box check -c config.json`，
> 版本差异可能导致某些字段名对不上。
>
> 相关背景与取舍见 [ROADMAP.md](../../ROADMAP.md) 第 1 节。

cnetwork 提供的是 HTTP/SOCKS5 代理，**明文协议**。Basic 认证的用户名密码
以 base64 传输，抓包即明文 —— 局域网内可接受，公网上等于没有认证。

这份文档说明怎么在它前面放一层加密代理。分工是清楚的：

```text
  公网客户端
      │  加密（SS 2022 / VLESS+REALITY）
      ▼
  sing-box  :443            ← 只负责加密与认证
      │  明文 HTTP，但走的是 127.0.0.1，不出网卡
      ▼
  cnetworkd :29991          ← 只负责把流量钉在指定网卡上
      │
      ▼
  手机 USB → 固定出口（指定地区）
```

**加密层不改变出口 IP**。固定出口自始至终由 cnetwork 保证，
sing-box 只让公网这一段传输安全。两者叠加，不互相替代。

## 第一步：把 cnetwork 改成只监听回环

这是整套方案里安全收益最大的一步，却最容易被跳过。

加了 sing-box 之后，外部流量一律从它进来，cnetwork 不再需要对外可见：

```yaml
# ~/.config/cnetwork/config.yaml（Windows 在 %LOCALAPPDATA%\cnetwork\）
channels:
  - id: mobile-exit
    listen: 127.0.0.1      # ← 改这里，原来是 0.0.0.0
    port: 29991
    bind:
      usb: "1234:5678"     # 换成手机 USB 网卡的 VID:PID（USB 厂商号:产品号，lsusb 可查）
    enabled: true
```

改完攻击面从「整个局域网 + 公网」缩到「本机进程」。
端口扫不到，也就没有爆破的余地。

> cnetwork 的配置校验对回环监听不强制要求认证（非回环才强制）。
> 但**认证建议留着** —— 同一台机器上的其他程序仍然能连 127.0.0.1，
> 多一层没有坏处。

局域网内的机器怎么办？两个选择：

- 让它们也走 sing-box（客户端配置和公网一样，地址填内网 IP）
- 或者保留一个单独的通道监听 `0.0.0.0` 专供内网，公网那个只监听回环

## 第二步：选协议

| 协议 | 需要域名/证书 | 配置复杂度 | 适用 |
|---|---|---|---|
| **Shadowsocks 2022** | 不需要 | 最低 | **推荐起步** |
| VLESS + REALITY | 不需要 | 中 | 需要伪装成正常 HTTPS 流量时 |
| VLESS + TLS | 需要 | 中 | 已有域名和证书 |

这里的目的是「防止公网明文传输」，不是隐藏流量特征 —— **SS 2022 完全够用**。
它用 AEAD（同时保证保密和防篡改的加密方式）2022 系列加密，安全性没有短板，且只需要一个密钥，
不涉及证书申请和续期。

想要流量特征更像正常 HTTPS，再上 REALITY（借用真实网站 TLS 握手做伪装的协议，不需要自己的域名和证书）。两份配置模板都在本目录。

## 第三步：装 sing-box

Windows（运行 cnetwork 的电脑）：从 <https://github.com/SagerNet/sing-box/releases>
下载 `sing-box-*-windows-amd64.zip`，解压到 `C:\sing-box\`。

Linux：

```bash
curl -fsSL https://sing-box.app/install.sh | sh
```

## 第四步：生成密钥

**不要用文档里的示例值** —— 它们是公开的。

Shadowsocks 2022（`2022-blake3-aes-128-gcm` 需要 16 字节）：

```bash
sing-box generate rand 16 --base64
```

VLESS 需要 UUID，REALITY 还需要一对密钥和 short_id：

```bash
sing-box generate uuid
sing-box generate reality-keypair
sing-box generate rand 8 --hex
```

## 第五步：填配置

拿本目录的模板改。**所有标着「换成」的地方都必须换掉**：

- `server-ss2022.json` —— Shadowsocks 2022，推荐
- `server-reality.json` —— VLESS + REALITY

两份配置的 outbound 都指向 `127.0.0.1:29991`，
也就是 cnetwork 的通道。通道换端口时记得同步改。

试跑：

```bat
C:\sing-box\sing-box.exe run -c C:\sing-box\config.json
```

看到 `sing-box started` 且没有报错就是好的。Ctrl+C 停止。

## 第六步：装成开机自启的服务

Windows —— 用 NSSM 或内置的 sc：

```bat
sc create sing-box binPath= "C:\sing-box\sing-box.exe run -c C:\sing-box\config.json" start= auto
sc description sing-box "sing-box proxy"
sc start sing-box
```

Linux —— 安装脚本已经带了 systemd unit：

```bash
sudo systemctl enable --now sing-box
```

## 第七步：放行端口

```bat
netsh advfirewall firewall add rule name="sing-box" dir=in action=allow protocol=TCP localport=443
```

有公网 IP 的话在路由器上把外部端口转发到运行 cnetwork 的电脑的这个端口。
用内网穿透（frp / cloudflared 之类）的，把穿透的目标指向它即可 ——
**穿透的是 sing-box 的端口，不是 cnetwork 的**，
否则等于把明文代理直接送上公网。

## 第八步：客户端导入

sing-box 能直接生成分享链接：

```bash
# 在服务端跑，把输出的链接导入 v2rayN / NekoBox / Shadowrocket
sing-box generate ss-uri --method 2022-blake3-aes-128-gcm \
    --password '你的密钥' --host 你的公网IP --port 443 --name CNET-EXIT
```

v2rayN 里粘贴链接即可导入。也可以手填，参数就是配置里那几项。

## 验证确实生效

分两步查，别一次判断：

```bash
# 1. 通不通
curl -x socks5://127.0.0.1:本地端口 http://ip-api.com/json

# 2. 出口对不对 —— country 必须是通道预期的出口地区
```

出口地区不对，说明流量没走到 cnetwork 的通道上，
去查 sing-box 的 outbound 是否指对了端口。

抓包确认加密（可选）：在公网侧抓 443 端口，
看到的应该是密文，不该出现 `CONNECT` 或 `Proxy-Authorization` 这类明文。

## 几个容易踩的点

**默认路由别落在手机网卡上。** sing-box 接收公网连接、回包都走默认路由，
落在限流量的手机卡上会白烧套餐。cnetwork 界面顶部常驻显示默认路由在哪张网卡。

**端口别用默认值。** 443 是最常被扫的端口之一。
换成一个五位数的随机端口，能挡掉绝大多数无差别扫描。

**sing-box 不需要绑定出口网卡。** 它的 outbound 是到 `127.0.0.1` 的本地连接，
真正出网的是 cnetwork。给 sing-box 配 `bind_interface` 只会帮倒忙。

**这一层不影响分流规则。** 客户端那边的 Clash merge 配置照旧，
只是节点从「HTTP 指向 192.168.x.x:29991」换成「SS/VLESS 指向公网地址」。
