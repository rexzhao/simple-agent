# tailcat 传输层：不用 relay，直接记执行端地址

> 实现：`internal/tcnet`（tailcat 接入层）、`cmd/simple-agent/tailcat.go`（执行端监听）、
> `cmd/simple-agent/tailcat_viewer.go`（展示端拨号 + 地址簿）、`mobile/bridge`（手机端）。
>
> 背景与取舍调研：`docs/relay-alternatives.md`

---

## 0. 一句话

执行端启动时打印一串 `tc…` 地址（写在 `<data_dir>/tailcat/address.txt`），展示端
（桌面或手机）填这一段就能连 —— 不用公网 relay、不用开端口、不用记 IP。

底层是 [tailcat](https://github.com/tailscale/tailcat)：Tailscale 把它自家的数据面
（magicsock + 用户态 WireGuard + gVisor netstack）拆出来单独用，**没有账号、没有控制面、
不改路由表、不要 root、不要 VPN 权限**。双方先经 DERP 交换引导消息并尝试 UDP 打洞，
打通就直连，打不通就一直走 DERP。

## 1. 为什么加它（而不是继续用 relay）

`internal/lan/lan.go` 的注释里已经记着结论：本机实测是**对称型 NAT**（三次 STUN 拿到
三个不同的公网端口），自己实现打洞必然失败，所以"跨网"只能靠 relay 中转。而 relay 是
一台要自己维护的公网服务器：证书、口令、限流、在线检测，全都要人管。

tailcat 把这件事换成：

| | relay | tailcat |
| --- | --- | --- |
| 公网服务器 | 必需（自己维护） | 不需要 |
| 执行端入站端口 | 需要（或经 relay 反连） | 一个都不开，只出站 |
| 地址 | `relay:7900` + `--route hostID` | 一串 `tc…`（由密钥决定，重启不变） |
| 传输加密 | 可选 `--tls` + 指纹 TOFU | 内置 WireGuard（含预共享密钥） |
| 打洞失败 | 无（一直中转） | 退回 DERP（tailscale 公共 / 自建 derper） |
| 自动发现执行端 | 有（`relay.list`） | **没有**，改用配置里的 `hosts:` 地址簿 |
| 完全离线（纯内网） | 可用（LAN 直连） | **不可用**（首次建链要经 DERP） |

**所以三者并存，不是替换关系**：

```
       ┌──────── LAN 直连（同一 WiFi，最快，不依赖外网）
展示端 ├──────── tailcat（跨网，不要公网服务器，通常 P2P）
       └──────── relay（有公网服务器/需要"列出所有执行端"时）
```

## 2. 用法

### 2.1 执行端

```powershell
# 带界面：本地照常用，同时对外提供 tailcat 入口
simple-agent --tailcat --token 口令

# 无界面，只做执行端
simple-agent --headless --tailcat --token 口令

# 三条入口一起开（推荐）：同一 WiFi 走局域网直连，跨网走 tailcat
simple-agent --tailcat --listen --tls --token 口令
```

`--tailcat` 与 `--listen` **互不排斥**：前者在 netstack 里监听（不占本机端口），
后者是本机 TCP。两个端口号各自独立，同开时展示端按可用性各取一条。

启动日志（GUI 模式还会在会话里留一条显示型提示，因为 GUI 看不到控制台）：

```
tailcat：执行端地址 tcabcdef…xyz:7801（已写入 C:\Users\me\.simple-agent\tailcat\address.txt）
tailcat：展示端用 --connect tcabcdef…xyz:7801 连接
```

要换地址就删掉密钥文件：`<data_dir>/tailcat/default.private.json`（下一节）。

### 2.2 展示端（桌面）

```powershell
# 直接填地址
simple-agent --connect tcabcdef…xyz:7801 --token 口令

# 或者走地址簿（推荐：地址太长，手抄容易错）
simple-agent --host 书房
```

### 2.3 展示端（Android）

连接页的地址框直接粘贴 `tc…:7801`，口令框填执行端的 `--token`。地址会记在
SharedPreferences 里，下次不用再输；也可以用「导入配置」传一份
`{"addr":"tc…:7801","token":"口令"}` 的 JSON 过去。

tailcat 链路**没有**指纹确认弹窗：隧道已经由 WireGuard 双向认证，不需要 TOFU。
（LAN 直连与 relay 仍然是原来的 TLS + 指纹确认，一切照旧。）

## 3. 配置：地址簿（`hosts:`）

`relay.list` 那套"注册 → 列表 → 按 hostID 路由"在 tailcat 里不存在 —— **地址就是路由**。
取而代之的是配置文件里的地址簿：

```yaml
hosts:
  - name: 书房          # 界面/命令行里用的名字，必须唯一
    tailcat: tcabcdef…xyz
    port: 7801           # 不填就是 7801
    token: 口令          # 执行端的 --token（不填则用命令行的 --token）
```

- `--host 书房` 连接其中一台；只有一个条目时可以不写 `--host`。
- 有两台以上时，侧栏出现「选择执行端」入口（与 relay 模式下的交互一致，
  草稿按执行端分开存）。
- `Online` 恒为在线：tailcat 没有注册中心，"通不通"只能等真的连一次。
  连不上会在连接状态里报错，不会静默。

## 4. 密钥、地址与安全

### 4.1 地址是怎么来的

`<data_dir>/tailcat/<name>.private.json`（格式与 tailcat CLI 的 `genkey` 一致，
两边可以互相读）。地址由三样东西决定：WireGuard 公钥、预共享密钥、DERP 区域编号。
文件删掉 → 新密钥 → **新地址**（旧地址立刻作废，这正是换地址的方法）。

首次生成时会拉一次 DERP 地图、按延迟挑一个**最近的区域并写进文件**：区域固定下来，
地址才稳定。（`--tc-key NAME` 可以在同一个数据目录下存多把密钥。）

### 4.1.1 地址是固定的（可以抄下来长期用）

地址完全由三样东西决定：WireGuard 公钥 + 预共享密钥 + DERP 区域。这三样都存在
密钥文件里，所以**同一个密钥文件在任何时候、任何进程算出来的都是同一串** ——
跟进程、端口、当前网络、最近一次连的是哪个 DERP 都无关。

想随时确认"这次会用的地址是什么"（执行端正在跑也能查，不联网、不建隧道）：

```powershell
simple-agent --tc-print-address        # 只读密钥文件；--tc-key 可以看别的密钥
```

`scripts/start-agent.ps1` 每次启动也会打一行「tailcat 地址（固定）：…」，
dev 循环里一眼就能看出地址有没有变。

**区域会被写死。** 首次启动时按延迟挑最近的 DERP 区域，并把该区域的节点一起写回
密钥文件（自包含形式：客户端不必先拉 derpmap）。之后每次启动都用这个区域，
地址因此稳定。代价是：那个 DERP 区域真的挂了的时候不会自动换 —— 删掉密钥文件
（地址会变）或手工把 `Public.Region` 清掉即可重新挑。

**会变地址的只有三种操作**：删掉密钥文件、换 `--tc-key` 名字、换数据目录。
所以"固定"这件事本质上是"别删那个 json 文件"。

#### 4.1.2 用自建 derper（不用公共中继）

地址里嵌的 DERP 完全由密钥的 `Public.Region` 决定 —— 换 DERP 就是换密钥文件，
没有额外的开关。

1. 用官方 CLI 生成带区域的密钥，或手写一份（格式与 CLI 完全一致）：

   ```jsonc
   "Region": [{
     "RegionID": 900,                       // ← 必须有；区域号会进地址
     "RegionCode": "vps",
     "Nodes": [{
       "Name": "vps1", "RegionID": 900,     // ← 节点也要有
       "HostName": "derp.example.com", "DERPPort": 8443, "STUNPort": 3478,
       "CertName": "sha256-raw:23dabc…"     // 自签证书就用它钉住，别用 InsecureForTests
     }]
   }]
   ```
2. 放到 `<data_dir>/tailcat/default.private.json`（可用 `--tc-key` 换名字）。
3. 重启执行端。**地址会变**（区域在地址里），展示端要换新地址。

**回退**：把 `<data_dir>/tailcat/` 下的备份密钥换回来即可（本项目在执行端数据目录里
保留一份 `default.official-derp304.json`，是官方 DERP 那版；换回来重启就回公共中继）。

缺 `RegionID` 时本项目会补成固定值 `900` 并在日志里说明（`tcnet：…已补成 900`）：
tailcat 自己遇到 `RegionID=0` 会直接报 `missing RegionID` 拒绝启动，手写密钥很容易踩。
补的值必须是固定的 —— 区域号在地址里，随机就等于每次重启换地址。

## 4.2 地址要当密码对待

地址里含着预共享密钥，**知道地址的人就能接入**。因此：

1. `--token` 一定要配。`startTailcatListener` 在没配 token 时会打警告 ——
   那时"知道地址 = 完全控制这台机器"。
2. 想再收紧，用 `--tc-allow nodekey:…`（可写多次）只允许指定的展示端公钥接入。
3. 地址会出现在日志与 `address.txt` 里，别把它提交进仓库、别发到群里。

### 4.3 这条链路上没有 TLS（是故意的）

tailcat 隧道是 WireGuard：加密 + 双向认证都已经有了，再套一层 TLS 只是重复加密、
多维护一套证书。所以：

- 执行端 tailcat 入口**不装** viewer 信任列表与 `viewerGate`；
- 展示端 tailcat 路径**不弹**指纹确认，也不装 wire 的 TLS 拨号钩子；
- 展示端的身份是 WireGuard 的 node key（日志里会打 `展示端已接入（nodekey:…）`）；
- 认证靠 `地址（含 PSK） + hello/token（+ 可选 tc-allow）`，两道锁互不替代。

LAN 直连与 relay 的 TLS 体系一字未改 —— 它们仍然需要证书指纹确认。

> **决策（2026-12-03，用户拍板）：保留两处的 TLS，不删。**
>
> 有人会问"tailcat 都 WireGuard 了，自己的 TLS 是不是可以去掉"。结论是：
> tailcat 链路**本来就没有** TLS（见上），而 LAN / relay 那两处的 TLS 不只是加密，
> 它还是身份系统 —— viewer 身份 = 客户端证书指纹、执行端身份 = 服务端指纹、
> `known_hosts` 是"记住谁"的记忆、指纹变了要告警（防冒充）。
> LAN 是明文可达的，除了证书没有别的"你是谁"来源（token 是共享口令，谁拿到都能出示）。
>
> 所以只留删除顺序上的结论：**要减代码先删 relay（约 1100 行 + 一台公网服务器），
> 不是删 TLS。** 只有"永远有外网、不需要离线内网"时才值得把 LAN 也去掉。

## 4.5 界面上的"直连 / 中转"

用户最关心的是"快不快、要不要担心绕一圈公网"，所以两处都显示：

- **桌面**：侧栏底部标记从"经 tailcat"细化为"tailcat 直连 / tailcat 中转"
  （后台每 10 秒问一次，`LinkMode` 只读缓存 —— 渲染路径上不能发包）。
- **Android**：会话抽屉顶部一行，`● 打洞成功 · 直连` 或 `● 经 DERP 中转`；
  打开抽屉时现问一次（不做轮询）。

探测用 tailcat 的 disco ping（`internal/tcnet` 的 `Dialer.Path`）：它顺带会触发
call-me-maybe，**可能促成从 DERP 升级到直连**。两点注意：

1. 刚连上时显示"中转"是正常的 —— tailcat 要等有流量之后才升级路径，过几秒再问就变了。
2. **故意不显示 RTT**：disco ping 内部会重试，实测能报出 800ms / 3.4s 这种被放大的
   数值，而界面操作是流畅的。显示一个不准的数字比不显示更糟。

## 5. 边界与已知代价

| 项 | 说明 |
| --- | --- |
| 依赖体积 | tailcat 带来 tailscale.com + gvisor + wireguard-go，`go.sum` 从几十行涨到上千行，二进制与 Android AAR 都会明显变大（APK 约 +15~30MB/ABI） |
| 无 API 稳定性承诺 | tailcat 明说 API/CLI/wire 格式都可能变；这里 pin 了 `v0.8.0`，relay 代码保留，随时可退回 |
| 公共 DERP 限速 | 打洞失败时走 tailscale 公共 DERP（无 SLA、可能被撤销）。要稳定吞吐就自建 derper，或用 relay |
| 纯内网/断网 | 不可用（首次建链要经 DERP）。这种场景继续用 LAN 直连 |
| 首连延迟 | 首次拉 DERP 地图 + 打洞约 1~3 秒；之后同一条隧道复用，重连是毫秒级 |
| 自动发现 | 没有。地址簿要手工维护（这是"不想要注册中心"的直接代价） |

## 5.1 日志与体积（实测）

tailcat 自己会打非常多的调试行（DERP、magicsock、wireguard 握手）。默认**关掉**，
否则一次连接几十上百行会把真正有用的几行冲掉（手机上直接冲进 logcat）。
排查连接问题时打开：

```powershell
simple-agent --tailcat --net-log          # 桌面：与网络收发日志同一个开关
$env:SIMPLE_AGENT_TC_VERBOSE=1            # 或者只开 tailcat 的明细（手机同样认这个变量）
```

体积（本机实测，tailcat 引入前后）：

| 产物 | 之前 | 之后 |
| --- | --- | --- |
| 桌面 `simple-agent.exe` | 约 30 MB | 39.4 MB |
| Android AAR（4 个 ABI） | 7.6 MB | 36.9 MB（带 `-s -w`；不带是 64.8 MB） |
| Android debug APK | — | 115 MB（带 `-s -w`；不带是 198 MB） |

AAR/APK 的差别全部来自 `libgojni.so`（一个 ABI 约 25 MB，带符号 46 MB）。三个
gomobile 入口都必须带 `-s -w`：`scripts/build-android.ps1`、`scripts/build-android.sh`、
`android/app/build.gradle.kts` 的 `bindGoKernel` 任务（Gradle 那个是第三个入口，
漏了它会在打包时把 AAR 悄悄换回未 strip 的版本）。

## 6. 排查

```powershell
# 官方 CLI：输出 WireGuard 公钥与 DERP 区域（只解析，不连接）
tailcat parse "tc…"

tailcat ping --until-direct "tc…"   # 看能不能打通直连（打不通会走 DERP）
```

- **连不上**：先确认执行端日志里有"展示端已接入"。没有的话看 `--net-log` 或
  tailcat 自己的日志（`internal/tcnet` 会把 tailcat 的调试输出转发到 `tailcat：…` 前缀）。
- **地址变了**：密钥文件被删过，或者首次生成时没拿到区域（网络不通），此时区域留空，
  每次启动会重新挑最近的 —— 稳定连一台机器前先确认 `address.txt` 地址不变。
- **能连但很慢**：多半在走 DERP（公共 DERP 限速）。用官方 CLI 的
  `tailcat ping --until-direct <地址>` 看能不能打通直连。
- **口令错了**：隧道会连上（WireGuard 通了），hello 阶段被拒，界面显示执行端返回的错误。

## 7. 实现位置

| 文件 | 作用 |
| --- | --- |
| `internal/tcnet/tcnet.go` | 地址解析（`IsAddr`/`Endpoint`）、执行端（密钥持久化、DERP 区域固定、`Listen`）、展示端（按地址缓存隧道、`Dial`、`Ping`） |
| `cmd/simple-agent/tailcat.go` | `--tailcat` 的执行端入口：隧道内监听 → `host.Serve`（与 LAN/relay 用同一份协议与 `host` 实现） |
| `cmd/simple-agent/tailcat_viewer.go` | 展示端拨号闭包 + 地址簿（`hosts:`，实现 `uiapp.ExecutorSource`） |
| `cmd/simple-agent/lan_dial.go` | `handshakeViewer`（LAN 与 tailcat 共用的 hello/welcome）、`LinkTailcat` |
| `mobile/bridge/bridge.go` | 手机端：`Connect` 收到 `tc…` 时走 `connectTailcat` |
| `internal/config/config.go` | `hosts:` 地址簿与校验 |

握手、镜像、分块、续传、blob 全都没有第二套实现：tailcat 只是给
`wire.NewTCPConn` 换了一条下层连接。
