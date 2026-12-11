# 把 cnetwork 接进 Clash

工作机的地址会变时（动态 IP），可以用外部脚本订阅地址服务器（运行 cnet-addressd、
负责发布 cnetwork 当前地址的公网服务器）的 SSE（服务器单向推送事件的 HTTP 长连接）
事件来自动更新节点（本仓库不包含该脚本）。本页下方是静态地址的示例。

> 更新时间：北京(UTC+8) 2026-08-20 12:34

让「目标服务」的域名固定从 cnetwork 的通道出网，其余流量照走订阅节点。
「目标服务」指你希望始终从同一个固定出口访问的服务；本目录文件里的
`example-ai.com` 等都是占位示例域名，使用前换成你自己的。

按 Clash Verge Rev（Clash 的图形客户端，内核是 mihomo）的版本选文件：

| Verge 版本 | 用哪个文件 | 贴到哪里 |
|---|---|---|
| **1.7 及以上**（含 2.x） | [script-cnetwork.js](script-cnetwork.js) | 「设置」→ 全局扩展脚本，**或**订阅右键 →「编辑扩展脚本」 |
| 1.6.x 及更早 | [merge-cnetwork.yaml](merge-cnetwork.yaml) | 订阅右键 →「编辑扩展配置」→ Merge |

两个文件内容等价：同样的一个节点、一个策略组、同样的域名与进程清单。

### 全局脚本 vs 订阅级脚本

| | 全局扩展脚本 | 订阅级扩展脚本 |
|---|---|---|
| 生效范围 | 所有订阅 | 挂它的那一条 |
| 换订阅 | 自动继承 | **要重新挂一次** |
| 代价 | 每条订阅都多出 CNETWORK 组 | 无 |

有多条订阅、或者经常换订阅，用全局的省事。只有一条主力订阅，
按订阅绑定更清晰。

> ⚠ **两处只能选一处。** 同时贴的话，第二次执行会发现
> `CNET-MOBILE` 已存在而抛错，**整条订阅加载失败**。
> 这是刻意设计的——撞名报错好过静默跳过（静默跳过会让分流整套消失
> 而你毫无察觉）。
>
> 脚本的 `main(config, profileName)` 收两个参数，两种场合通用；
> 订阅级调用时 `profileName` 是 `undefined`，不影响逻辑。
> 想让全局脚本只对某几条订阅生效，取消脚本里那行按名字过滤的注释。

> **1.7 起 `prepend-*` 已失效。** 扩展配置只做配置项覆写/合并，
> `prepend-proxies` / `prepend-proxy-groups` / `prepend-rules` 三个键被移除。
> 贴进去不报错，但内核当作未知字段忽略，规则压根不进 `rules` 列表 ——
> 域名落回订阅自己的规则，看起来就像"配置好了但没生效"。
> 详见下面的[排查](#常见问题)。

文件自身带完整注释，这里补充的是导入方式、兼容性和排查。
踩过的坑与实测结论另见 [LESSONS.md](LESSONS.md) —— 那份讲**为什么这么配**，包括白名单为何不等于零泄漏。

## 它做了什么

```text
目标服务的域名规则    →  CNETWORK 组  →  CNET-MOBILE  →  工作机:29991
                                                          └ cnetwork 绑定手机网卡
其余境外流量          →  订阅自己的规则  →  订阅节点
国内流量              →  订阅自己的规则  →  直连
```

三段互不干扰。**在 Verge 里切换订阅节点不会影响目标服务那条**——
它在第一条规则就被 `CNETWORK` 接走了，走不到订阅的兜底组。

## 支持任意订阅吗

**对订阅没有要求，任何 Clash 订阅都能用。**

配置只往最前面插入自己的节点、策略组和规则，不读取也不修改订阅内容，
不依赖订阅里存在某个特定的节点或组。订阅更新、上游代理服务换节点、加规则，
都影响不到这份清单。

两个例外：

- **重名冲突**：订阅里已有叫 `CNETWORK` 的组或 `CNET-MOBILE` 的节点。
  概率极低，且真冲突时 Clash 会**报错拒绝加载**，不会静默出错，改名即可。
- **换订阅要重配**：Verge 的扩展配置是绑定到**具体某条订阅**的，
  不是全局的。换了订阅或重新导入订阅链接生成了新配置，需要再贴一次。

## 为什么必须前置（prepend）而不是追加

订阅的规则以兜底结尾：

```text
RULE-SET,LAN,DIRECT
GEOIP,CN,Domestic
MATCH,Others          ← 什么都没匹配上的全归它
```

Clash 是**首次命中即停止**。追加到末尾的规则永远轮不到，会被 `MATCH` 吃掉。

而且订阅常带大量规则集（实测某订阅有 59 个 `rule-providers`（订阅引用的远程规则集），
首条就是 `RULE-SET,Special,DIRECT`）。这不只是理论风险 —— 实测的订阅里
有一个分类规则集（形如 `RULE-SET,AI,AI`）本身就包含目标服务的域名，
不前置的话会被它抢先送去订阅里对应的那个组。

脚本里 `config.rules = injected.concat(rules)`（旧版的 `prepend-rules`）
保证插在所有规则之前。

## 客户端支持情况

| 客户端 | 支持 | 做法 |
|---|---|---|
| **Clash Verge Rev 1.7+** | ✅ | 订阅右键 →「编辑扩展脚本」，贴 `script-cnetwork.js` |
| Clash Verge Rev 1.6.x 及更早 | ✅ | 订阅右键 →「编辑扩展配置」→ Merge，贴 `merge-cnetwork.yaml` |
| Clash for Android | ✅ | 「配置」→ 编辑 → 覆写（Override），Merge 语法一致 |
| OpenClash（路由器） | ⚠️ | 有「自定义规则」但语法不同，需手工改写 |
| ClashX / ClashX Pro | ❌ | 没有扩展配置功能，只能手动合并（见下） |
| sing-box | ❌ | 配置格式完全不同，参考 `deploy/singbox/` |

### 不支持扩展配置时怎么办

手动把三部分合并进订阅配置文件，**注意去掉 `prepend-` 前缀**：

```yaml
proxies:
  - name: CNET-MOBILE      # ← 加在 proxies 列表最前
    type: socks5           # 不是 http：只有 SOCKS5 能带 UDP
    server: 192.0.2.10     # 工作机地址（示例值）
    port: 29991
    username: 你的用户名
    password: 你的密码
    udp: true
  # ... 订阅原有的节点

proxy-groups:
  - name: CNETWORK         # ← 加在 proxy-groups 列表最前
    type: select
    proxies:
      - CNET-MOBILE
  # ... 订阅原有的策略组

rules:
  - DOMAIN-SUFFIX,example-ai.com,CNETWORK   # ← 必须加在 rules 最前面
  # ... 其余注入规则，然后才是订阅原有的规则
```

**代价是订阅一更新就全没了**，得重新合并一次。这正是有扩展配置的客户端
应该用扩展配置的原因。

## 验证生效

三步，从粗到细：

1. **「代理」页**：能看到 `CNETWORK` 组，组里只有 `CNET-MOBILE`
2. **打开目标服务**，然后看 Verge 的**「连接」页**：
   那些连接的代理链应显示 `CNETWORK`，而不是订阅节点
3. **切换订阅节点再看一次**：目标服务的连接应当**不受影响**，
   仍走 `CNETWORK` —— 这验证了两条路径确实隔离

## 域名清单是白名单，不等于零泄漏

这一点必须说清楚：上面的清单是**白名单**。没列进去的域名会落回订阅规则，
走订阅节点 —— 不报错、不提示，只是那个请求来自另一个 IP。

实测中人机验证服务的域名就是这么漏掉的：它不在最初整理的域名清单里，
直到翻内核日志才发现。所以**别假设清单是完整的**，要定期审计。

### 审计方法

把目标服务完整用一遍（登录、正常使用、过验证），然后看内核日志里这段时间的域名，
挑出该走 `CNETWORK` 却走了别处的：

```bash
# Linux，日志在 logs/service/ 下
rg 'match .* using' service_latest.log | rg -v 'CNETWORK'
```

判断标准不是"域名里有没有目标服务的名字"，而是**这个请求是不是目标服务的页面发起的**。
人机验证、登录、支付这类第三方服务的域名，名字里通常看不出和目标服务有关系，
但都是目标服务使用流程的一部分。

反过来也要会排除：打开目标服务时浏览器**自己**也会发一批请求，
它们和目标服务的服务器无关，不必收进来。实测在页面加载期间夹杂出现的：

```text
content-autofill.googleapis.com     Chrome 表单自动填充
optimizationguide-pa.googleapis.com Chrome 优化提示
oauthaccountmanager.googleapis.com  Chrome 自己的 Google 账号
mtalk.google.com:5228               Chrome 推送通道
```

`accounts.google.com` 要看情况：如果**用 Google 账号登录目标服务**，
它就是登录链路的一部分，应该收进来（脚本里有注释开关，
只开 `DOMAIN,accounts.google.com` 这一条即可，别开 `googleapis.com`
和 `gstatic.com` —— 那会把搜索、Gmail 的流量一起送上手机出口）。
如果只是浏览器在同步自己的账号，就不用管。

### TUN 模式下有更强的审计手段

TUN 模式（系统级虚拟网卡，代理软件用它接管全部流量）的内核日志会带上
**发起进程名**，比按域名猜可靠得多：

```text
198.18.0.1:39746(target-app, uid=1000) --> logs.example-telemetry.io:443
match Match using Others[节点A]
```

`(target-app, uid=1000)` 直接说明这是目标服务客户端发的，而 `using Others`
说明它走了订阅节点。不用判断"这域名看着像不像目标服务的"：

```bash
# 列出 target-app 进程发起、却没走 CNETWORK 的全部请求（进程名换成实际的）
rg '\(target-app' service_latest.log | rg -v 'CNETWORK'
```

桌面端的漏网靠域名清单很难想到 —— 支付服务的另一个顶级域、日志上报服务，
名字里都看不出和目标服务有关系，是这条命令直接抓出来的。

### 审计覆盖情况

一次审计只能覆盖你当时实际走过的流程。下面是一份示例清单，
建议按目标服务的实际流程逐项打勾：

- [x] 打开目标服务、加载页面资源
- [x] 人机验证
- [x] 桌面客户端遥测（2026-08-20 实测抓到 3 个漏网，见下）
- [ ] 邮箱 / OAuth（第三方授权登录协议）登录（规则已就位，未实测）
- [ ] 订阅付费完整流程（规则已就位，未走完整付款）
- [ ] 客服聊天（未实测）
- [ ] 命令行客户端（未实测）

**2026-08-20 实测补入的 4 个域名**，都是最初整理的域名清单里没有的
（域名用占位示例表示）：

| 域名 | 怎么发现的 | 为什么必须收 |
|---|---|---|
| `example-captcha.com` | 浏览器打开目标服务后几秒 | 人机验证从另一 IP 完成，最敏感 |
| `example-pay.network` | 桌面客户端进程 | **清单缺陷**：支付服务有两个顶级域，只写 `example-pay.com` 会漏掉一半付款请求 |
| `errors.example-telemetry.io` | 桌面客户端进程 | 错误上报，目标服务官方文档也可能列出 |
| `logs.example-telemetry.io` | 命令行/桌面客户端进程 | 日志上报 |

支付服务那条最值得记：**同一个服务用了两个不同的顶级域名**，
后缀规则再怎么写也覆盖不到另一个。这类问题只能靠实测发现，
光看域名清单推导不出来。

走过一个新流程后就重跑一次上面的命令，别假设清单已经完整。

按影响程度排序，值得优先补的是参与**身份判定**的那些：

| 类别 | 例子 | 漏掉的后果 |
|---|---|---|
| 人机验证 | `example-captcha.com` | 验证从另一个 IP 完成，最敏感 |
| 登录 / OAuth | `example-auth.com` | 会话来源与登录来源不一致 |
| 支付 | `example-pay.com` + `example-pay.network` | 付款 IP 与账号地区不符，易触发风控 |
| 遥测 / 错误上报 | `example-telemetry.io` | 不参与身份判定，可以不管 |

### 按进程绑定：结构上不可能漏

配置里已经带了这几条（进程名是占位示例，换成目标服务客户端的实际进程名）：

```yaml
- PROCESS-NAME,target-app,CNETWORK
- PROCESS-NAME,target-app-desktop,CNETWORK
- PROCESS-NAME,TargetApp.exe,CNETWORK
- PROCESS-NAME,target-app.exe,CNETWORK
```

**这些进程的全部流量都走 cnetwork，不看域名。** 与白名单的区别是本质的：

| | 域名清单 | 进程规则 |
|---|---|---|
| 覆盖方式 | 列出来的才走 | 该进程的**每个**请求都走 |
| 漏了会怎样 | 静默从别的出口出去 | 不存在"漏"这回事 |
| 发现新域名 | 要手工加 | 自动覆盖 |

支付备用顶级域、日志上报域名就是白名单模式的典型失败——名字里
看不出和目标服务的关系，光看清单永远想不到。有了进程规则它们自动被接住。

**两者互补，不是二选一。** 浏览器访问目标服务时进程是 `chrome`，
进程规则匹配不到，只能靠域名规则。所以两套都要留着。

#### 会不会冲突

不会。两类规则**都指向同一个 `CNETWORK` 组**，所以无论哪条先命中，
结果都一样。Clash 首次命中即停止，日志里能看出是哪条起的作用：

```text
match Process(target-app-desktop) using CNETWORK   ← 按进程命中
match DomainSuffix(example-ai.com) using CNETWORK  ← 按域名命中
```

真要有"冲突"，得是两条规则指向不同出站——那种情况下先命中的赢。
配置里所有注入规则的目标都是 `CNETWORK`，不存在这种可能。

#### 想给某些流量开例外

进程规则会把该程序的**所有**流量送上手机出口，包括应用自动更新这类
大文件下载。想排除的话，把例外规则放在进程规则**之前**：

```yaml
- DOMAIN-SUFFIX,某个更新域名,DIRECT    # ← 先命中，走直连
- PROCESS-NAME,target-app-desktop,CNETWORK
```

#### 确认进程名

TUN 模式的日志里，括号第一项就是：

```text
198.18.0.1:39746(target-app, uid=1000) --> ...
```

Linux 上通常是小写无后缀，有的客户端会拆成多个进程（如主进程与 `-desktop`
进程）。Windows 通常带 `.exe`，配置里两种大小写都列了，不匹配的不影响。
**没开 TUN 模式时拿不到进程信息，进程规则不会命中**——那种情况下只有域名清单生效。

#### 更彻底的做法

让程序**直接**用 cnetwork 的代理，完全不经过 Clash：

```bash
chromium --user-data-dir=/tmp/target-profile \
         --proxy-server="http://192.0.2.10:29991"
```

由构造决定不可能泄漏，缺点是要手工输一次代理认证，
且这个窗口的流量不再受 Clash 的规则和日志管辖。

## 常见问题

**规则没生效，目标服务还是走订阅节点**

先看内核日志（Verge「日志」页），一行就能定性：

```text
example-ai.com:443 match RuleSet(AI) using AI[节点A]          ← 规则没进内核
example-ai.com:443 match DomainSuffix(example-ai.com) using CNETWORK   ← 正常
```

出现前者时按顺序查：

- **Verge 是 1.7+ 却把 `prepend-*` 写在扩展配置里**。最常见的原因。
  1.7 起这三个键被移除，内核当未知字段忽略，规则不会进 `rules`。
  改用 `script-cnetwork.js` 贴到「编辑扩展脚本」。
- 保存后**有没有重新激活订阅**？不激活不会重新生成配置
- 「代理」页有没有 `CNETWORK` 组？没有说明扩展压根没套上
- 是不是换过订阅？扩展绑定到具体订阅，换了要重配

想直接确认，可以翻生成后的配置：`rules:` 的**第一条**应当是
你注入的第一条规则（按默认脚本是第一条 `PROCESS-NAME,...,CNETWORK`）。
若文件里还留着独立的 `prepend-rules:` 段，说明它没被合并，只是原样写了进去。

```bash
# Linux
~/.local/share/io.github.clash-verge-rev.clash-verge-rev/clash-verge.yaml
```

**日志里一堆 `[UDP] ... can't resolve ip` 警告**

是浏览器的 QUIC（基于 UDP 的 HTTP/3 传输）尝试，特征是 `[UDP]` 加目标端口 `443`。

**节点已经是 `type: socks5` + `udp: true` 时不该再出现这类警告** ——
cnetwork 从 2026-09-06 起支持 SOCKS5 UDP ASSOCIATE（SOCKS5 里转发 UDP 的命令），
UDP 能正常从指定网卡出去。还在刷的话按这个顺序查：

1. 节点是不是还写着 `type: http`？HTTP 代理协议里没有 UDP，改成 socks5。
2. `udp: true` 那行是不是漏了？漏了等于没开。
3. `script-cnetwork.js` 里的 `BLOCK_QUIC` 是不是还是 `true`？
   那会主动 REJECT 掉 QUIC，日志表现和"不支持 UDP"很像。
4. cnetwork 是不是旧版本？`cnetworkd` 启动日志里会打印监听协议。

历史背景：过去 `CNET-MOBILE` 是 HTTP 代理，不支持 UDP，这些域名的 QUIC
必然走不通，所以脚本里主动生成了 QUIC 拒绝规则让浏览器立刻回落 TCP。
现在这段默认关闭，由 `BLOCK_QUIC` 控制。

另外一个原因与 cnetwork 无关：UDP 会话需要先解析出真实 IP（TCP 是把域名
直接交给节点，本地不解析），订阅的 `fallback` DNS 若连不上，境外域名会
解析超时。这类警告在订阅节点的组上也会出现 —— 看到它不必怀疑 cnetwork。

**节点显示不可用 / 目标服务打不开**

这是**预期行为**，不是故障。`CNETWORK` 组里只有一个成员且没有兜底，
工作机连不上时这些域名就是访问失败 —— 宁可失败也不悄悄换出口，
因为固定出口 IP 正是用它的全部理由。

查工作机那边：

```bat
netstat -ano | findstr 29991     :: 端口在不在
cnetworkd.exe doctor             :: 通道状态
```

以及客户端到工作机通不通：`nc -vz 192.0.2.10 29991`

**想临时让目标服务走普通线路**

在 Verge 里把这份扩展配置**停用**（或注释掉 `prepend-rules` 那一段），
这些域名就落回订阅自己的规则。

需要动一次配置是刻意的——出口身份的改变应当是明确的操作，
而不是点错一个下拉框就发生了。所以策略组里也没有放 `DIRECT`。

## 安全提示

`CNET-MOBILE` 走的 HTTP / SOCKS5 都是**明文协议**。Basic 认证的用户名密码
以 base64 传输，抓包即明文。

- **局域网内**：可接受，但认证必须配，否则同网段任何人都能用你的手机流量
- **公网**：不要直接把 29991 映射出去。加密方案见 [`deploy/singbox/`](../singbox/)

## 术语表

| 术语 | 含义 | 在本项目中的出处 |
|---|---|---|
| 目标服务 | 需要始终从同一个固定出口访问的服务，本目录用 `example-ai.com` 等占位 | 本页、两份规则模板 |
| 固定出口 | 流量始终从同一张网卡、同一个公网 IP 出去 | cnetwork 的核心用途 |
| 订阅 / 订阅节点 | 上游代理服务提供的 Clash 配置及其中的节点 | Clash Verge「订阅」页 |
| Clash Verge Rev | Clash 的图形客户端，内核是 mihomo，负责分流规则 | 使用机 |
| mihomo | Clash Verge 使用的代理内核 | 内核日志 |
| 扩展配置 / 扩展脚本 | Verge 在订阅之外叠加的配置（Merge）或 JS 脚本（Script） | `merge-cnetwork.yaml`、`script-cnetwork.js` |
| CNETWORK / CNET-MOBILE | 本模板注入的策略组 / 节点名 | 两份规则模板 |
| rule-providers / RULE-SET | 订阅引用的远程规则集及引用它的规则 | 订阅配置 |
| TUN 模式 | 系统级虚拟网卡模式，代理软件用它接管全部流量，日志可带进程名 | 进程规则、审计 |
| QUIC | 基于 UDP 的 HTTP/3 传输 | `BLOCK_QUIC` |
| UDP ASSOCIATE | SOCKS5 里转发 UDP 的命令 | cnetwork SOCKS5 入口 |
| SSE | 服务器单向推送事件的 HTTP 长连接 | 地址服务器的变更通知 |
| 地址服务器 | 运行 cnet-addressd、发布 cnetwork 当前地址的公网服务器 | `deploy/addresshub/` |
| OAuth | 第三方授权登录协议 | 登录类依赖域名 |

其余见项目术语表 `md/术语表.md`。
