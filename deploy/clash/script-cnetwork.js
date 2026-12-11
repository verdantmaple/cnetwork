// Clash Verge Rev 扩展脚本（1.7 及以上适用）
//
// 用途与 merge-cnetwork.yaml 完全一致：把 cnetwork 的出口注入订阅，
// 并把「目标服务」的域名分流过去，其余流量照走订阅节点。
//
// 「目标服务」指你希望始终从同一个固定出口访问的服务。下面 DOMAINS /
// PROCESSES 里的 example-ai.com、target-app 等都是**占位示例**，
// 粘贴前请把这些示例域名和进程名换成你要走固定出口的服务的真实值。
//
// ── 为什么需要这个文件 ────────────────────────────────────
//
// Clash Verge Rev（Clash 的图形客户端，内核是 mihomo）从 1.7 起，
// 扩展配置（旧称 Merge）**只做配置项覆写/合并**，
// prepend-proxies / prepend-proxy-groups / prepend-rules 三个键被移除。
// 继续写在扩展配置里不会报错，但内核当作未知字段忽略 ——
// 规则压根没进 rules 列表，域名会落回订阅自己的规则。
//
// 典型症状：订阅里本身就带目标服务域名的规则集（如某个分类 RULE-SET）
// 抢先命中，目标服务走了订阅节点。内核日志会明确写出来：
//
//   example-ai.com:443 match RuleSet(AI) using AI[节点A]
//
// merge-cnetwork.yaml 仍适用于 1.6.x、Clash for Android 的覆写，
// 以及手动合并进订阅的场合。用 Verge 1.7+ 请用本文件。
//
// ── 导入步骤 ──────────────────────────────────────────────
//
//   1. Clash Verge → 「订阅」页 → 在要用的那条订阅上右键
//   2. 选「编辑扩展脚本」（Extended Script）
//   3. 把本文件全部内容粘进去，改掉下面四个常量，
//      并把 PROCESSES / DOMAINS 里的占位值换成目标服务的真实值
//   4. 保存 → 点订阅卡片**重新激活**（不激活不会重新生成配置）
//   5. 到「代理」页确认多出一个 CNETWORK 组，组里是 CNET-MOBILE
//
// 也可以放到「全局扩展脚本」里对所有订阅生效，代价是每条订阅都会多这个组。
//
// ── 换工作机地址只改 SERVER 一行 ──────────────────────────
//
// 更省事的做法是让它别变：在路由器上给工作机做 DHCP 静态绑定。
// 以后上 DDNS（公网 IP 变化时自动更新解析的动态域名）时，同样只改这一行。

var SERVER = '192.0.2.10'; // ← 工作机地址（示例值），换 IP 只改这里
var PORT = 29991;
var USERNAME = '改成你的用户名'; // 通道没配认证就把这两行改成空字符串
var PASSWORD = '改成强密码';

var NODE = 'CNET-MOBILE';
var GROUP = 'CNETWORK';

// 是否拦掉走本出口的 QUIC（基于 UDP 443 的 HTTP/3 传输）。
//
// 从 cnetwork 支持 SOCKS5 UDP 起，默认改成 false —— UDP 现在能正常
// 从手机网卡出去了，没有理由再拦。
//
// 什么时候改回 true：UDP 路径出问题时的**快速回退手段**。
// 症状是"网页打不开或极慢，但把节点换成 type: http 就好了"。
// 打开它，QUIC 立刻被拒、浏览器回落到 TCP，功能不受影响，
// 然后再慢慢排查 UDP。留着这个开关就是为了出问题时不用改架构。
var BLOCK_QUIC = false;

// 按进程绑定：这些进程的**全部**流量都走 cnetwork，不看域名。
//
// 这比域名清单强一个量级。域名清单是白名单，漏一个就从别的出口出去，
// 而且不报错不提示；进程规则是"这个程序的所有请求"，结构上不可能漏 ——
// 连它访问什么域名都不需要知道。
//
// 实测中漏网的支付备用顶级域、日志上报域名就是白名单模式的典型失败：
// 名字里看不出和目标服务有关系，光看清单永远想不到。
// 有了进程规则它们自动被覆盖。
//
// 进程名怎么确认：开 TUN 模式（系统级虚拟网卡，代理软件接管全部流量）
// 后看内核日志，格式是
//   198.18.0.1:39746(target-app, uid=1000) --> ...
// 括号里第一项就是。Linux 上通常是小写无后缀；
// Windows 上通常带 .exe 后缀，下面两种大小写都列上了，不匹配的不影响。
//
// 下面都是占位进程名，换成目标服务客户端的真实进程名。
//
// **代价**：该进程的所有流量都走手机出口，包括应用自动更新这类大文件。
// 只想管特定域名的话，把这个数组清空，退回纯域名清单模式。
var PROCESSES = [
  'target-app',         // Linux 桌面端（命令行工具可能与它同名）
  'target-app-desktop', // Linux 桌面端的另一个进程（有些客户端会拆成多个进程）
  'TargetApp.exe',      // Windows 桌面端
  'target-app.exe'      // Windows 上大小写可能不同，两种都写
];

// 与 merge-cnetwork.yaml 里的清单一致，逐条说明见那个文件。
// 以下全是占位示例域名，按目标服务实际情况替换、增删。
//
// 影响面最大的是公共 CDN 那一类（通用 CDN 被大量无关网站使用）：
// 整机开 TUN 时，别的网站的静态资源也会走这个出口。
// 手机流量异常时优先检查那一条，注释掉通常不影响目标服务的功能。
var DOMAINS = [
  // 目标服务自身的域名。后缀规则天然覆盖子域，
  // 例如 example-ai.com 一条就管住了 api.example-ai.com 等全部子域。
  'DOMAIN-SUFFIX,example-ai.com',
  // 不在主域名名下、只需要其中一个主机名时，用 DOMAIN 精确匹配
  'DOMAIN,cdn.example-ai.net',

  // ── 目标服务依赖的第三方域名（按实际情况补充）──
  //
  // 第三方域名也要一起走固定出口：页面/客户端会调用人机验证、登录、支付、
  // 客服、遥测等第三方服务，这些请求若从另一个出口发出，
  // 服务方看到的就是"同一个会话的请求来自两个 IP"。

  // 人机验证：**必须包含**。
  // 实测中它不在最初整理的域名清单里，是看内核日志才发现的漏网 ——
  // 打开目标服务页面后几秒内就会命中验证服务的一批子域，
  // 以及一批随机前缀的子域。
  //
  // 漏掉它的后果不是打不开，而是**验证从另一个 IP 完成**：
  // 会话来自你的固定出口，过验证却来自订阅节点，
  // 这正是"部分请求来自另一个 IP"里最敏感的一类。
  'DOMAIN-SUFFIX,example-captcha.com',

  // 登录 / OAuth（第三方授权登录协议）依赖。
  // 缺这类规则会出现"页面能开但登不上"。
  'DOMAIN-SUFFIX,example-auth.com',

  // 客服聊天组件（往往有主站、CDN、静态资源等好几个域名，都要列上）
  'DOMAIN-SUFFIX,example-support.io',

  // 支付。**同一个服务可能用多个顶级域**，这是实测抓到的漏洞：
  // 桌面端付款链路会访问支付服务的另一个顶级域（形如 example-pay.network），
  // 它不在 example-pay.com 名下，只写 .com 的话那一半请求会从另一个出口发出。
  'DOMAIN-SUFFIX,example-pay.com',
  'DOMAIN-SUFFIX,example-pay.network',

  // 网站分析
  'DOMAIN-SUFFIX,example-analytics.com',

  // 公共 CDN（如 jsDelivr 这类通用前端资源 CDN），影响面见上
  'DOMAIN-SUFFIX,example-public-cdn.net',

  // 桌面端的遥测与错误上报。
  // 这类域名是实测日志里抓到的 —— 进程名明确是目标服务的客户端：
  //   errors.example-telemetry.io         错误上报
  //   logs.example-telemetry.io           日志上报
  //
  // 它们不参与登录和身份判定，漏掉不会导致功能异常，
  // 但既然目标是"目标服务的每个请求都同源"，就该收进来。
  // 目标服务官方文档若列出了客户端需要放行的域名，优先以官方清单为准。
  //
  // 影响面：这类遥测服务多是通用 SaaS，别的应用若也用它们会一并走手机出口。
  // 量通常极小（几 KB 的上报）。
  'DOMAIN-SUFFIX,example-telemetry.io'

  // 按需启用：其余遥测。未在日志中出现过，先不开。
  // 'DOMAIN-SUFFIX,example-feature-flags.net',

  // 按需启用：Google 账号登录（通常只开 accounts.google.com 一条就够）
  // 'DOMAIN,accounts.google.com',
  // 'DOMAIN-SUFFIX,googleapis.com',
  // 'DOMAIN-SUFFIX,gstatic.com',

  // 按需启用：其他也需要固定出口的服务，照同样格式追加
  // 'DOMAIN-SUFFIX,example-other.com'
];

// main 收两个参数，这样同一份脚本既能贴在**订阅级**「编辑扩展脚本」，
// 也能贴进**全局扩展脚本**（对所有订阅生效）——
// 订阅级调用时 profileName 是 undefined，不影响任何逻辑。
//
// ⚠ **两处只能选一处**。同时贴的话第二次执行会发现节点已存在而抛错，
// 整条订阅加载失败。这是刻意的：撞名报错好过静默跳过（见下面的检查）。
//
// 想让全局脚本只对某几条订阅生效，取消下面那行注释按名字过滤。
//
// 脚本跑在 quickjs 上，没有文件系统访问，用词保守些以免踩版本差异。
function main(config, profileName) {
  // 只对特定订阅生效（全局脚本时有用），'MyProfile' 换成订阅名里的关键字：
  // if (profileName && profileName.indexOf('MyProfile') === -1) return config;

  var proxies = config.proxies || [];
  var groups = config['proxy-groups'] || [];
  var rules = config.rules || [];

  var i;

  // 撞名时**报错**，不是静默跳过。
  //
  // 静默跳过会让整套分流消失、目标服务的全部流量落回订阅节点，而且毫无提示 ——
  // 对"只能走指定出口"这个要求来说，静默失败比直接失败危险得多。
  // 真撞上了改 NODE / GROUP 常量即可。
  for (i = 0; i < proxies.length; i++) {
    if (proxies[i] && proxies[i].name === NODE) {
      throw new Error('[cnetwork] 订阅里已存在名为 ' + NODE + ' 的节点，请改 NODE 常量');
    }
  }
  for (i = 0; i < groups.length; i++) {
    if (groups[i] && groups[i].name === GROUP) {
      throw new Error('[cnetwork] 订阅里已存在名为 ' + GROUP + ' 的策略组，请改 GROUP 常量');
    }
  }

  // 用 socks5 而不是 http：**只有 SOCKS5 能带 UDP**。
  //
  // cnetwork 的同一个端口上 HTTP 和 SOCKS5 都在监听（按首字节自动分派），
  // 所以这里换协议不需要动服务端任何配置。
  //
  // 写成 type: 'http' 的后果是 QUIC、游戏、语音这些 UDP 流量被直接放弃，
  // 而且不报错 —— 只是某些功能莫名其妙用不了。
  var node = {
    name: NODE,
    type: 'socks5',
    server: SERVER,
    port: PORT,
    // 这一行是 UDP 的总开关，删掉就退回原来"UDP 全丢"的状态。
    udp: true
  };
  // SOCKS5 和 HTTP 一样是明文协议：认证凭据不加密传输。
  // 局域网内可接受，公网暴露前先看 merge-cnetwork.yaml 末尾的说明。
  if (USERNAME) {
    node.username = USERNAME;
    node.password = PASSWORD;
  }

  // 用 select 而不是 url-test / fallback：后两者会在节点不可用时自动切走，
  // 出口 IP 随之改变 —— 那正是这套东西要避免的。
  // 组里也不放 DIRECT，工作机挂了就是连不上，由人去排查。
  var group = {
    name: GROUP,
    type: 'select',
    proxies: [NODE]
  };

  // QUIC（UDP 443）的处理，由 BLOCK_QUIC 决定。
  //
  // 历史背景：节点是 http 类型时不支持 UDP，这些域名的 QUIC 永远走不通，
  // 浏览器每次都要先等一次超时才回落到 TCP，日志里会刷一片
  //   [UDP] ... example-ai.com:443 error: can't resolve ip: couldn't find ip
  // 所以当时直接 REJECT，让它立刻改用 TCP。
  //
  // 现在节点是 socks5 且服务端支持 UDP ASSOCIATE（SOCKS5 里转发 UDP 的命令），
  // UDP 能正常从手机网卡出去，这些 REJECT 就没必要了 —— 默认不再生成。
  // BLOCK_QUIC 置 true 可以随时退回旧行为，见常量处的说明。
  var quic = [];
  var injected = [];
  for (i = 0; i < DOMAINS.length; i++) {
    if (BLOCK_QUIC) {
      quic.push('AND,((NETWORK,udp),(DST-PORT,443),(' + DOMAINS[i] + ')),REJECT');
    }
    injected.push(DOMAINS[i] + ',' + GROUP);
  }

  var procRules = [];
  for (i = 0; i < PROCESSES.length; i++) {
    if (BLOCK_QUIC) {
      quic.push('AND,((NETWORK,udp),(DST-PORT,443),(PROCESS-NAME,' + PROCESSES[i] + ')),REJECT');
    }
    procRules.push('PROCESS-NAME,' + PROCESSES[i] + ',' + GROUP);
  }

  // 规则必须插到最前面。订阅的规则以 MATCH 兜底结尾，
  // 且常带几十个 RULE-SET，追加到后面永远轮不到。
  config.proxies = [node].concat(proxies);
  config['proxy-groups'] = [group].concat(groups);
  // 顺序：QUIC 拒绝（若启用）→ 进程规则 → 域名规则 → 订阅原有规则。
  //
  // QUIC 必须最前，否则 UDP 会先被 CNETWORK 那条接走。
  // BLOCK_QUIC 为 false 时 quic 是空数组，这一段自然消失，
  // UDP 由后面的进程/域名规则接走，正常走 CNETWORK 出口。
  // 进程规则排在域名之前只是为了日志好读（能看出是按进程命中的），
  // 两者对同一条流量的结果一样，都是 CNETWORK。
  //
  // 两套规则是互补的，不是二选一：
  //   进程规则  管住桌面端/命令行工具的全部流量，包括没列进清单的域名
  //   域名规则  管住**浏览器**访问目标服务 —— 那时进程是 chrome，
  //             进程规则匹配不到，只能靠域名
  config.rules = quic.concat(procRules).concat(injected).concat(rules);

  return config;
}
