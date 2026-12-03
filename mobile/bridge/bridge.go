// Package bridge 是 Android 客户端与 Go 内核之间的唯一接口。
//
// # 为什么用 JSON 字符串当边界
//
// gomobile 只能绑定有限的类型（基本类型、string、[]byte，以及本包定义的结构体），
// 不支持 interface / map / 泛型 / 复杂嵌套 / 泛型回调。所以这里**只暴露 string 与
// []byte**，Kotlin 侧用 kotlinx.serialization 解析。好处是协议演进不用重新生成
// 绑定，也不用担心 gomobile 对某个类型的限制。
//
// # 边界原则
//
//   - **语义留在 Go**：哪些 part 是正文、哪些进过程组、工具卡片的标题、
//     失败原因、markdown 解析、思考档位文案，全部由 Go 的
//     timeline / render / markdown 决定（与桌面共用同一份实现）。
//     Kotlin 只负责把结构画出来。
//   - **状态留在 Go**：会话镜像、续传游标、流式增量合并、blob 缓存都在
//     host.Remote 里。Kotlin 拿到的永远是"当前快照"，不自己拼状态。
//   - **线程**：所有回调都可能在 Go 的 goroutine 上触发（网络读循环、重连计时器），
//     Kotlin 侧必须自己切回主线程再碰 UI。
package bridge

import (
	"crypto/sha256"
	"encoding/hex"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"net"
	"runtime/debug"
	"sort"
	"sync"
	"time"

	"simple-agent/internal/driver"
	"simple-agent/internal/host"
	"simple-agent/internal/locale"
	"simple-agent/internal/markdown"
	"simple-agent/internal/peerverify"
	"simple-agent/internal/providers"
	"simple-agent/internal/relay"
	"simple-agent/internal/tcnet"
	"simple-agent/internal/timeline"
	"simple-agent/internal/tlsx"
	"simple-agent/internal/trust"
	"simple-agent/internal/wire"
)

// ChangeListener 接收"有东西变了"的通知。
//
// kind 与 host.Change 的 Kind 一致（conversation / runtime / sessions / cmdResult /
// connection / notice / models / providers）；sessionID 可能为空（例如会话列表变化）。
//
// **在 Go 的 goroutine 上调用**，Kotlin 侧必须 post 回主线程。
type ChangeListener interface {
	OnChange(kind string, sessionID string)
}

// Client 是一个 Android 展示端：连着某个执行端（直连或经 relay），持有只读镜像。
type Client struct {
	mu     sync.Mutex
	remote *host.Remote
	post   *poster

	listener ChangeListener
	// closed 让回调在 Close 之后不再触发。
	closed bool

	lang locale.Lang
	// blobDir 是图片缓存的落地目录（展示端只读缓存）。
	blobDir string
	// parser 解析 markdown（带内部缓存，长会话每帧都解析会很慢）。
	parser *markdown.Parser

	// allowShell 来自执行端握手（展示端不读本地配置）。
	allowShell bool
	// lastError 是最近一次失败原因（BlobPath 这类阻塞操作把错误留在这里给界面看）。
	lastError string
	// restoreDial 恢复连接前的全局拨号函数（TLS 是进程级开关，断开时还原）。
	restoreDial func()
	// executors 是 relay 上当前在线的执行端（连接后可以切换目标）。
	executors []relay.Executor
	// conn 记住这次连接用的参数，切换执行端时复用。
	conn connectParams
	// linkKind 是这次连接走的链路："tailcat" / "lan" / "relay"（空 = 没连）。
	//
	// 只为了界面能显示"这条连接是什么性质"——tailcat 还要再问一次
	// "是打洞成功还是经 DERP"，那是 NetPathJSON 的事（要发一次探测包）。
	linkKind string
	// pendingChange 是攒着还没发的高频变化（见 emit）。
	//
	// 流式输出时 "conversation" 每个 token 来一次，每一次都跨 JNI 回调 +
	// Kotlin 侧重建 timeline。这里把窗口内的同类事件合并成一次回调。
	pendingChange map[string]string // kind → sessionID
	// flushStop 关闭时通知 flushLoop 退出。
	flushStop chan struct{}
	// timelineCache 按会话缓存上次的时间线构建结果（见 buildTimelineWithRaw）。
	//
	// 流式输出时每 60ms 就会重建一次，但很多次 entries 根本没变——
	// 构建占 TimelineJSON 耗时的 61%，跳过它收益明确。
	timelineCache map[string]*timelineCacheEntry
	// exhausted 记录哪些会话已经翻到执行端日志的真正开头。
	//
	// has_more 不能只靠本地判断（镜像只有 attachTailEvents 条），
	// 所以默认按"还有"处理；补拉返回空或 HasMore=false 时记在这里，
	// 之后就不再谎报"还有更多"。
	exhausted map[string]bool

	// dataDir 存放 Android 侧的证书与信任列表（`<cacheDir>/tls`、
	// `<cacheDir>/known_hosts`）。
	//
	// 与桌面端同样的结构：自己的身份证书 + 记住确认过的对端指纹。
	// 首次连接时自动自签生成，用户不用配置任何东西。
	dataDir string
	// trustStore 是信任列表（可能为 nil —— 读失败时退化成"每次都问"）。
	trustStore *trust.Store
	// peerGate 管理"等待用户确认指纹"的请求（见 peerverify.Gate）。
	//
	// Android 上的弹窗是异步的：这里阻塞等 Kotlin 侧调 ResolvePeer。
	peerGate *peerverify.Gate
	// tcDialer 是 tailcat 拨号器（懒创建）。
	//
	// **按执行端地址缓存隧道**：手机切前后台、Wi-Fi 抖动导致重连时，
	// 复用同一条已打通的隧道，不必重新打洞（那是秒级的差别）。
	// 它不是 TLS 那条路径的替代品：--connect 给的地址以 tc 开头时走它，
	// 其余地址仍然走 TLS（见 ConnectTLS）。
	tcDialer *tcnet.Dialer
}

// connectParams 是"连到哪个 relay、带什么凭据"（切换执行端时复用）。
type connectParams struct {
	addr        string
	token       string
	fingerprint string
}

// NewClient 创建一个尚未连接的展示端。
//
// lang 取 "zh" / "en" / "auto"；cacheDir 是图片缓存目录（可为空）。
func NewClient(listener ChangeListener, lang string, cacheDir string) *Client {
	parsed, ok := locale.Parse(lang)
	if !ok {
		parsed = locale.Detect()
	}
	locale.SetCurrent(parsed)
	// 把 Go 侧日志与崩溃信息落到文件里：Android 上 stderr 不进 logcat，
	// 不这么做的话崩溃后拿不到任何 Go 侧原因（真机上已经吃过两次亏）。
	setupLogging(cacheDir)
	retainLogging()
	client := &Client{
		post:      newPoster(),
		listener:  listener,
		lang:      parsed,
		blobDir:   cacheDir,
		parser:    markdown.NewParser(),
		flushStop: make(chan struct{}),
		dataDir:   cacheDir,
	}
	// 信任列表：与桌面端同一个格式（known_hosts 风格），落在 cacheDir 下。
	//
	// 读失败不该阻止连接 —— 退化成"每次连接都问一次用户"，
	// 那仍然是安全的（只是烦），比直接连不上好。
	if store, err := trust.Open(trust.DefaultPath(cacheDir)); err == nil {
		client.trustStore = store
		// 清掉老式"按地址记录"的条目（与桌面端 main.go 里那两行同理）：
		// 那些记录带着当时的端口，端口一变就永远命中不了，留着只会让
		// 排查时产生"明明记过"的错觉。
		//   - viewer：现在按指纹记
		//   - executor：现在按 IP 记（端口可变）
		_ = store.CleanupLegacy(trust.RoleViewer)
		_ = store.CleanupLegacy(trust.RoleExecutor)
	} else {
		log.Printf("bridge：信任列表读取失败（将每次重新确认）：%v", err)
	}
	// 指纹确认队列。Notify 在下面 ConnectTLS 时接上界面回调。
	client.peerGate = &peerverify.Gate{}

	// **预生成自己的证书**（mTLS 的身份）。
	//
	// 这一步不能省：`tlsx.ClientConfig` 里的 ownCertificate() 只**加载**
	// 证书，不存在就跳过 —— 结果是一条"没有客户端证书"的 TLS 连接，
	// 执行端会以"没有出示客户端证书"拒绝。
	//
	// 桌面端在 setupTLS 里调 EnsureCert()，bridge 之前漏了这一步
	// （真机表现：连上了 relay，但直连执行端永远失败）。
	if _, err := (tlsx.Config{DataDir: cacheDir}).EnsureCert(); err != nil {
		log.Printf("bridge：本机证书准备失败（mTLS 将不可用）：%v", err)
	}
	// 高频事件合并器：见 emit 的说明
	go client.flushLoop()
	return client
}

// Connect 连上执行端或 relay。
//
// addr 是 host:port；route 非空表示经 relay 转发到某个 hostID（空则按 relay
// 上唯一的执行端自动选择）；token 是 relay 的固定口令（没配就传空）。
//
// 返回空字符串表示成功，否则是给用户看的错误原因。
func (c *Client) Connect(addr, route, token string) string {
	return c.ConnectTLS(addr, route, token, "")
}

// ConnectTLS 与 Connect 相同，但可以额外校验 relay 的证书指纹（传输加密）。
//
// fingerprint 为空表示不启用 TLS（明文 TCP，与以前完全一样）；
// 非空时只接受**指纹完全一致**的服务端证书，不做 CA 校验（等价于"只信任这一台"）。
//
// 十六进制，可带冒号/空格，大小写不敏感。
// ProbeFingerprint 探测对端的 TLS 证书指纹（**不做校验**）。
//
// 手机端首次连接时的 TOFU 用：先拿到指纹展示给用户确认，确认后把
// 指纹存起来，下次直接用它严格校验（见 ConnectTLS 的 fingerprint 参数）。
//
// 返回 JSON（gomobile 只允许"一个值 + 可选 error"，所以打包成一个字符串）：
//
//		{"fingerprint":"…", "plain":true, "error":"…"}
//
//	  - fingerprint：成功时是规范化的小写十六进制（无冒号）
//	  - plain：对端是**明文服务**（不是 TLS）——调用方应直接明文连接，
//	    不弹确认框也不报错（明文 relay 是合法用法）
//	  - error：真的连不上（超时/拒绝）
//
// 为什么放在 bridge 而不是手机上自己算：TLS 握手在 Go 侧
// （gomobile 的连接逻辑在这里），手机端没有现成的 TLS 客户端栈可用。
// verifyPeer 是 viewer 侧的指纹确认（TLS 握手时调用）。
//
// 与桌面端共用 `internal/peerverify` 的判定逻辑，只是"问用户"这一步
// 接到 Android 的弹窗上：
//
//	已知（信任列表里有）  → 静默通过
//	首次 / 指纹变了       → 登记到 peerGate，界面弹窗，等用户点
//
// **在握手回调里阻塞是安全的**：阻塞的只是这一条连接自己的 goroutine，
// 不影响界面线程，也不会拖住别的连接。等待**不计入任何网络超时** ——
// 用户思考的时间不是网络时间。
func (c *Client) verifyPeer(addr string, certDER []byte) error {
	verifier := &peerverify.Verifier{
		Store: c.trustStore,
		Role:  trust.RoleRelay,
		Ask:   c.peerGate.Ask,
	}
	return verifier.Verify(addr, certDER)
}

// PendingPeers 返回等待用户确认的对端（Android 轮询此接口来弹窗）。
//
// 返回的每条格式是 `地址\n指纹\n是否变化\n旧指纹`（换行分隔）。
// 用字符串而不是结构体：gomobile 对复杂返回类型的支持有限，
// 拼串最稳，Kotlin 侧 split 一下就行。
func (c *Client) PendingPeers() string {
	if c.peerGate == nil {
		return ""
	}
	pending := c.peerGate.Pending()
	if len(pending) == 0 {
		return ""
	}
	// 一次只返回一条：同时弹好几个框会让人不知道在确认什么
	item := pending[0]
	changed := "0"
	if item.Changed() {
		changed = "1"
	}
	return item.Addr() + "\n" + item.Fingerprint() + "\n" + changed + "\n" + item.Known()
}

// ResolvePeer 由 Android 界面调用：回答"要不要信任 address 这个对端"。
//
// 按**地址**匹配待确认项（同一时刻同一地址只会有一条 —— Gate 已按
// 指纹去重）。
func (c *Client) ResolvePeer(addr string, allow bool) string {
	if c.peerGate == nil {
		return "没有待确认的对端"
	}
	for _, item := range c.peerGate.Pending() {
		if item.Addr() == addr {
			c.peerGate.Resolve(item, allow)
			return ""
		}
	}
	return "没有待确认的对端：" + addr
}

// ProbeFingerprint 探测对端的 TLS 证书指纹（**不做校验**）。
//
// 返回 JSON：
//
//   - fingerprint：对端证书的 SHA-256（小写十六进制）；空表示对端是明文服务
//   - plain：true 表示对端**不是** TLS（握手被拒）
//   - error：真的连不上（超时/拒绝）
//
// 为什么放在 bridge 而不是手机上自己算：TLS 握手在 Go 侧
// （gomobile 的连接逻辑在这里），手机端没有现成的 TLS 客户端栈可用。
func (c *Client) ProbeFingerprint(addr string) string {
	fingerprint, plain, err := tlsx.ProbeFingerprintOrPlain(addr, 3*time.Second)
	result := map[string]any{"fingerprint": fingerprint, "plain": plain}
	if err != nil {
		result["error"] = err.Error()
	}
	return encode(result)
}

// ConnectTLSAsync 与 [Client.ConnectTLS] 相同，但**立即返回**，拨号在后台跑。
//
// # 为什么 Android 必须用这个
//
// gomobile 的 JNI 调用会串行化：一次 `connectTLS()` 调用在 Go 里阻塞多久，
// 那条 JNI 线程就被占多久。而 TOFU 需要在握手期间**等用户点弹窗** ——
// 于是整个调用卡住，Kotlin 侧再想调 `pendingPeers()` 询问"要确认什么"
// 就排在后面永远进不来。
//
// 表现是：界面一直转圈、弹窗从不出现、Go 日志停在 verifyPeer 那一行。
//
// 所以 Android 走这个：拨号交给后台 goroutine，JNI 立刻返回，
// 结果仍然经 `OnChange("connection", …)` 事件送回去。
func (c *Client) ConnectTLSAsync(addr, route, token, fingerprint string) string {
	go func() {
		err := c.ConnectTLS(addr, route, token, fingerprint)
		c.mu.Lock()
		c.lastError = err
		c.mu.Unlock()
		if err != "" {
			log.Printf("bridge：连接失败：%s", err)
		}
		// **成功也要发事件**。
		//
		// 早先只在失败时 emit，成功了界面收不到任何通知，
		// `connecting` 永远停在 true —— 表现是"已经连上了但界面一直转圈"
		// （真机上踩到：日志显示"已直连执行端"，界面却在加载中）。
		c.emit("connection", "")
	}()
	return ""
}

func (c *Client) ConnectTLS(addr, route, token, fingerprint string) string {
	if addr == "" {
		return "请填写执行端或 relay 的地址（host:port）"
	}
	// 已经连着就直接重连：界面上点「连接」的意图很明确——用当前参数重新建立连接。
	//
	// 以前这里返回"已经连接过了，请先断开"，但连接页**没有断开按钮**
	// （断开在侧边抽屉里），用户会卡在一个点不动也退不出的状态。
	c.disconnectIfConnected()

	// tailcat 地址：整条链路是 WireGuard（加密 + 双向认证），不再套 TLS。
	//
	// 这里**不装** wire 的 TLS 拨号钩子、不走 TOFU 弹窗：隧道已经解决了
	// "对端是谁"和"有没有人偷听"，剩下的是既有的 hello/token 口令认证。
	if tcnet.IsAddr(addr) {
		return c.connectTailcat(addr, token)
	}

	// **始终走 TLS**，不再有"有指纹才加密"的分支。
	//
	// 加密与明文严格隔离（与桌面端一致）：明文的执行端只能被明文的
	// 展示端连，反之亦然。以前这里是"指纹为空就明文"，那是个降级漏洞
	// —— 攻击者只要让握手失败，客户端就退回无校验的明文连接。
	//
	// fingerprint 参数保留但语义变了：非空表示"用户已确认过这个指纹，
	// 严格校验"；空表示"还没确认，交给 TOFU 弹窗"。
	tlsConfig := tlsx.Config{
		ClientTLSEnabled: true,
		// 自己的证书：执行端要验证我们是谁（mTLS）。没有它，执行端会
		// 以"没有出示客户端证书"拒绝每一条连接。
		DataDir: c.dataDir,
	}
	if fingerprint != "" {
		tlsConfig.Fingerprint = fingerprint
		if _, err := tlsConfig.ClientConfig(); err != nil {
			return "指纹格式不对：" + err.Error()
		}
	}

	// **指纹确认（TOFU）**：跑在 net 层（internal/peerverify），与桌面端
	// 共用同一套信任列表逻辑 —— 只是这里的"界面"是 Android 的弹窗。
	//
	// 有已确认的指纹就严格校验，没见过去问用户；确认过的记进信任列表
	// （Android 上落盘到 cacheDir，重启后仍然有效）。
	tlsConfig.OnPeerFingerprint = c.verifyPeer
	// 有新的待确认对端时通知界面去拉 PendingPeers 并弹窗。
	c.peerGate.Notify = func() { c.emit("peerConfirm", "") }

	// 装到 wire 的拨号钩子上：relay.OpenViewerToken 内部用的是 wire.Dial。
	// 断开时恢复，避免污染后续连接。
	previousDial := wire.DialFunc()
	wire.SetDialFunc(tlsConfig.Dial)
	c.mu.Lock()
	c.restoreDial = func() { wire.SetDialFunc(previousDial) }
	c.mu.Unlock()

	var pinnedMu sync.Mutex
	pinnedRoute := route
	dial := func() (wire.Conn, error) {
		pinnedMu.Lock()
		target := pinnedRoute
		pinnedMu.Unlock()

		// 首选：经 relay 拿到执行端列表，然后**优先试局域网直连**。
		//
		// 顺序很重要：先问 relay 才知道执行端的内网地址（lan_addrs），
		// 而 relay 本来就会在首个响应里发这份列表 —— 以前解析完只取了
		// host_id 就把列表扔了，于是直连永远不生效（真机上表现为
		// "明明在同一局域网还是走中转、加载很慢"）。
		conn, chosen, lanList, err := relay.OpenViewerTokenList(addr, target, token)
		// 这条日志是排查"为什么没走直连"的第一手材料：它直接显示
		// 列表有没有拿到、每个执行端有几个局域网地址。
		//
		// 直连的失败模式**全都是静默回退 relay**（界面表现和"没有直连功能"
		// 一模一样），没有日志根本无从下手 —— 这个功能排查时正是靠它定位的。
		log.Printf("展示端：执行端列表 %d 个（选中 %q）", len(lanList), chosen)
		for _, e := range lanList {
			log.Printf("  %s：%d 个局域网地址", e.HostID, len(e.LANAddrs))
		}
		if len(lanList) > 0 {
			c.saveExecutors(lanList)
			// 目标已确定才试直连（不知道连谁就无法挑地址）
			if chosen != "" {
				if lanConn := c.dialLANFor(chosen, token); lanConn != nil {
					if conn != nil {
						_ = conn.Close()
					}
					pinnedMu.Lock()
					pinnedRoute = chosen
					pinnedMu.Unlock()
					return lanConn, nil
				}
			}
		}
		if err == nil && chosen != "" {
			pinnedMu.Lock()
			pinnedRoute = chosen
			pinnedMu.Unlock()
		}
		return conn, err
	}
	remote, err := host.NewRemoteWithToken(dial, c.post.submit, token)
	if err != nil {
		c.restoreDialNow()
		// relay 上有多个执行端、又没指定 route：把候选列表留给界面选
		var needsChoice *relay.NeedsChoice
		if errors.As(err, &needsChoice) {
			c.saveExecutors(needsChoice.Executors)
			return "" // 不算失败：界面会弹出选择
		}
		return err.Error()
	}

	c.mu.Lock()
	c.remote = remote
	c.conn = connectParams{addr: addr, token: token, fingerprint: fingerprint}
	c.linkKind = "relay"
	c.mu.Unlock()

	remote.Subscribe(func(change host.Change) { c.onHostChange(change) })
	// 握手拿到 allow_shell 之后才有值：主动刷一次，界面不用等下一次变化
	if info := remote.Info(); !info.Local {
		c.setAllowShell(info.AllowShell)
	}
	c.post.submit(func() { c.emit("sessions", "") })
	return ""
}

// dialLANFor 尝试直连指定执行端的局域网地址，成功返回连接，失败返回 nil。
//
// 候选地址来自 c.executors（由 relay 的列表填充，见 dial 里调用的
// OpenViewerTokenList）。
//
// 为什么逐个试而不是并行：候选通常只有 1~2 个（执行端已经过滤掉虚拟网卡），
// 并行反而要处理"多个连上了关哪个"的问题。
//
// 单次超时 800ms：局域网内 RST/不可达通常几十毫秒就返回；800ms 覆盖慢速
// WiFi，又不至于让"不在同一网络"卡太久（那种情况会走到超时才回退 relay，
// 用户等的就是这个时间）。
func (c *Client) dialLANFor(hostID, token string) wire.Conn {
	if hostID == "" {
		return nil
	}
	// **不看 plaintext()**：直连校验的是**执行端自己的**证书指纹
	// （来自 lan_addrs 里的 tls_fingerprint），与"连 relay 时配没配指纹"
	// 完全无关。以前这里用 plaintext() 做门禁，导致没给 viewer 配
	// relay 指纹时直连永远不生效（实测踩到）。
	c.mu.Lock()
	list := append([]relay.Executor(nil), c.executors...)
	c.mu.Unlock()

	for _, executor := range list {
		if executor.HostID != hostID {
			continue
		}
		for _, addr := range executor.LANAddrs {
			if !addr.Dialable() {
				continue
			}
			// **用执行端自己的证书指纹拨号**，不是 relay 的。
			//
			// 两者是不同的自签名证书：拿 relay 的指纹去校验执行端，
			// 结果一定是"证书指纹不匹配"（实测就是这个），直连永远失败。
			conn, err := c.dialLANWith(addr.String(), addr.TLSFingerprint, token, lanDialTimeout)
			if err != nil {
				log.Printf("展示端：直连 %s 失败（%v），回退 relay", addr.String(), err)
				continue
			}
			log.Printf("展示端：已直连执行端 %s 的局域网地址 %s", hostID, addr.String())
			c.mu.Lock()
			c.linkKind = "lan"
			c.mu.Unlock()
			return conn
		}
	}
	return nil
}

// dialLANWith 拨一条到局域网地址的连接**并完成执行端握手**。
//
// 两件事都要做，缺一个都连不上：
//
//  1. 建连（明文 TCP 或 TLS，取决于执行端监听方式）
//  2. **发 hello、收 welcome** —— 执行端的握手协议与 relay 完全不同：
//     relay 用 MsgRoute 路由，执行端用 hello/welcome 认证。
//     以前这里只建连不握手，host.NewRemoteWithToken 拿到一条没握手的连接，
//     必然失败并回退 relay（真机上表现为"直连永远不生效"）。
func (c *Client) dialLANWith(addr, fingerprint, token string, timeout time.Duration) (wire.Conn, error) {
	raw, err := c.dialLANRaw(addr, fingerprint, timeout)
	if err != nil {
		return nil, err
	}
	return handshakeViewerConn(raw, token)
}

// handshakeViewerConn 在一条**已建立**的连接上完成展示端握手（hello/welcome）。
//
// 局域网直连与 tailcat 链路共用这一份：两条路径的区别只在"连接怎么建"，
// 握手、错误文案、welcome 垫回的处理完全一样。
func handshakeViewerConn(raw net.Conn, token string) (wire.Conn, error) {
	conn := wire.NewTCPConn(raw)
	hello, _ := wire.Encode(wire.Hello{
		Protocol: wire.Protocol, Role: "viewer", Purpose: "control",
		// **执行端的 token**，不是 relay 的。它们是两套独立的认证：
		// relay 保护"经过 relay 这一跳"，执行端保护"直连这一跳"。
		Credentials: wire.Credentials{Kind: "none", Token: token},
	})
	if err := conn.Send(wire.Packet{Kind: "hello", Body: hello}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	first, err := conn.Recv()
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if first.Kind != "welcome" {
		_ = conn.Close()
		return nil, fmt.Errorf("对端不是执行端（收到 %s）", first.Kind)
	}
	var welcome wire.Welcome
	_ = wire.Decode(first.Body, &welcome)
	if welcome.Error != "" {
		_ = conn.Close()
		return nil, errors.New(welcome.Error)
	}
	// welcome 垫回去：连接已握手，上层不再重复 hello
	return wire.Prefetch(conn, first), nil
}

// dialLANRaw 只负责建连（**只走 TLS**，不含握手）。
//
// 与桌面端 cmd/simple-agent/lan_dial.go 的逻辑保持一致 —— 那边踩过的坑
// 这里一个都不能少：
//
//  1. **ClientTLSEnabled 必须显式开**：只设 DataDir 的话 ClientTLS() 为
//     false，Dial 会退化成明文 TCP，对端只能看到"没有出示客户端证书"。
//  2. **带自己的证书**（DataDir）：mTLS 下执行端要验证我们是谁。
//  3. **走 TOFU**（OnPeerFingerprint）：lan_addrs 里的指纹是执行端
//     **自己报的**，不能直接当"已信任"，仍要经信任列表/用户确认。
//  4. **超时只管 TCP 建连**：等用户看弹窗的时间不是网络时间，
//     套在整个 Dial 上会把弹窗"超时吃掉"（表现是直连总失败、回退 relay）。
func (c *Client) dialLANRaw(addr, fingerprint string, timeout time.Duration) (net.Conn, error) {
	if fingerprint == "" {
		return nil, fmt.Errorf("%s 没有证书指纹，拒绝明文连接", addr)
	}
	cfg := tlsx.Config{
		ClientTLSEnabled: true,
		DataDir:          c.dataDir,
		DialTimeout:      timeout,
		OnPeerFingerprint: func(peerAddr string, certDER []byte) error {
			// 直连执行端：角色按 executor 记账（与 relay 分开）。
			//
			// **ByIP**：执行端用 `--listen :0` 随机端口，每次重启都会换
			// 一个。按"地址（含端口）"记的话，执行端重启一次就变成陌生
			// 对端 —— 用户每次重启执行端都要在手机上重新确认一次指纹
			// （与桌面端同一个症状，见 cmd/simple-agent/lan_dial.go）。
			//
			// 按 IP 记而不是按指纹记（ByFingerprint）：那会连"同一台机器
			// 换了证书"也命中不了记录，告警从"指纹变了，可能冒充"降级成
			// "首次连接"。按 IP 记保留这层告警。
			verifier := &peerverify.Verifier{
				Store: c.trustStore,
				Role:  trust.RoleExecutor,
				ByIP:  true,
				Ask:   c.peerGate.Ask,
			}
			return verifier.Verify(peerAddr, certDER)
		},
	}
	return cfg.Dial(addr)
}

// connectTailcat 连一个 tailcat 执行端（地址形如 tc… 或 tc…:7801）。
//
// 与 TLS 路径的差别只有两处：建连方式（隧道 vs TCP+TLS）、没有 TOFU 弹窗。
// 之后的 Remote/镜像/事件流一字不差 —— 界面因此完全不用改。
func (c *Client) connectTailcat(addr, token string) string {
	// 上一轮如果是 TLS 连接（或 TLS 连接失败后留下了钩子），这里要先还原：
	// 否则 wire.Dial 会继续按上一次的证书配置拨号，把 tailcat 地址当成 host:port。
	c.restoreDialNow()
	endpoint, err := tcnet.Endpoint(addr)
	if err != nil {
		return err.Error()
	}
	dialer := c.tailcatDialer()
	dial := func() (wire.Conn, error) {
		raw, err := dialer.Dial(endpoint)
		if err != nil {
			return nil, err
		}
		return handshakeViewerConn(raw, token)
	}
	remote, err := host.NewRemoteWithToken(dial, c.post.submit, token)
	if err != nil {
		return err.Error()
	}

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = remote.Close()
		return "已关闭"
	}
	c.remote = remote
	c.conn = connectParams{addr: addr, token: token}
	c.linkKind = "tailcat"
	c.mu.Unlock()

	remote.Subscribe(func(change host.Change) { c.onHostChange(change) })
	if info := remote.Info(); !info.Local {
		c.setAllowShell(info.AllowShell)
	}
	c.post.submit(func() { c.emit("sessions", "") })
	return ""
}

// tailcatDialer 取（必要时创建）tailcat 拨号器。
func (c *Client) tailcatDialer() *tcnet.Dialer {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.tcDialer == nil {
		c.tcDialer = tcnet.NewDialer(nil)
	}
	return c.tcDialer
}

// NetPathJSON 返回当前连接的"路线"：走的是哪条链路、有没有打洞成功、RTT。
//
//	{"link":"tailcat","kind":"direct","region":"","rtt_ms":12,"endpoint":"1.2.3.4:5"}
//	{"link":"tailcat","kind":"derp","region":"tok","rtt_ms":45}
//	{"link":"lan"}   或 {"link":"relay"}   或 {"link":""}（没连）
//
// **会发一个探测包**（tailcat 的 disco ping），最多等几秒，所以调用方必须在
// 后台线程调（Kotlin 侧走 CoreClient 的 io 线程池）。
//
// 为什么不用"连接时算一次然后缓存"：tailcat 会在有流量之后才把 DERP 升级成
// 直连，刚连上那一刻多半还在中转；用户想看的时候现问一次最准。
func (c *Client) NetPathJSON() string {
	c.mu.Lock()
	link := c.linkKind
	addr := c.conn.addr
	c.mu.Unlock()

	out := netPath{Link: link}
	if link == "" {
		return encode(out)
	}
	if link != "tailcat" {
		return encode(out)
	}
	endpoint, err := tcnet.Endpoint(addr)
	if err != nil {
		out.Error = err.Error()
		return encode(out)
	}
	path, err := c.tailcatDialer().Path(endpoint)
	if err != nil {
		out.Error = err.Error()
		return encode(out)
	}
	out.Kind = path.Kind
	out.Region = path.Region
	out.Endpoint = path.Endpoint
	out.RTTMs = path.RTT.Milliseconds()
	return encode(out)
}

// netPath 是 NetPathJSON 的结构（字段名沿用 Go 习惯，Kotlin 侧按同名解码）。
type netPath struct {
	Link     string `json:"link"`
	Kind     string `json:"kind,omitempty"`
	Region   string `json:"region,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
	RTTMs    int64  `json:"rtt_ms,omitempty"`
	Error    string `json:"error,omitempty"`
}

// plaintext 报告当前是否明连接（没有配置 TLS 指纹）。
func (c *Client) plaintext() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.conn.fingerprint == ""
}

// lanDialTimeout 是单次局域网直连尝试的超时（见 tryLAN 的注释）。
const lanDialTimeout = 800 * time.Millisecond

// AttachForTest 直接挂一个已经建好的展示端（测试用：跳过 TCP 拨号，
// 用进程内管道验证视图模型与回调）。
func AttachForTest(client *Client, remote *host.Remote) {
	client.mu.Lock()
	client.remote = remote
	client.mu.Unlock()
	remote.Subscribe(func(change host.Change) { client.onHostChange(change) })
}

// Disconnect 断开展示端（保留界面上的内容，用户可以继续看）。
// restoreDialNow 恢复连接前的拨号函数（幂等）。
func (c *Client) restoreDialNow() {
	c.mu.Lock()
	restore := c.restoreDial
	c.restoreDial = nil
	c.mu.Unlock()
	if restore != nil {
		restore()
	}
}

// disconnectIfConnected 如果当前连着，先干净地断开（供"重连"用）。
//
// 与 Disconnect 的区别：它不关闭 Client（closed 保持 false），
// 调用方紧接着会重新 Connect。
func (c *Client) disconnectIfConnected() {
	c.mu.Lock()
	remote := c.remote
	c.remote = nil
	c.linkKind = ""
	c.mu.Unlock()
	if remote == nil {
		return
	}
	// 先还原拨号函数再关连接：关连接时 Remote 可能会尝试最后几次重连，
	// 保持原来的拨号函数更安全（避免它用到即将被替换的 TLS 配置）。
	c.restoreDialNow()
	_ = remote.Close()
}

// ---- 执行端选择 / 切换 ----

// executorInfo 是"relay 上有哪些执行端"的一项（给界面渲染用）。
type executorInfo struct {
	HostID string `json:"host_id"`
	Name   string `json:"name,omitempty"`
}

// ExecutorsJSON 返回 relay 上在线的执行端列表：[{"host_id","name"}]。
//
// 连上 relay 后界面用它渲染"切换执行端"；直连执行端时为空。
func (c *Client) ExecutorsJSON() string {
	c.mu.Lock()
	list := make([]executorInfo, 0, len(c.executors))
	for _, executor := range c.executors {
		list = append(list, executorInfo{HostID: executor.HostID, Name: executor.Name})
	}
	c.mu.Unlock()
	return encode(list)
}

// CurrentHostID 返回当前连着的执行端 id（直连或未连接时为空）。
func (c *Client) CurrentHostID() string {
	c.mu.Lock()
	remote := c.remote
	c.mu.Unlock()
	if remote == nil {
		return ""
	}
	return remote.Info().ID
}

// SwitchHost 在当前 relay 上切到另一个执行端。
//
// hostID 是被选中的执行端；内部用**上次连接时记下的**地址与凭据重连，
// 所以界面上不需要让用户重填。返回空字符串表示成功。
func (c *Client) SwitchHost(hostID string) string {
	if hostID == "" {
		return "没有选择执行端"
	}
	c.mu.Lock()
	params := c.conn
	c.mu.Unlock()
	if params.addr == "" {
		return "还没连接过，无法切换执行端"
	}
	// ConnectTLS 内部会先断开旧连接，再按同一个 relay 连到指定执行端
	return c.ConnectTLS(params.addr, hostID, params.token, params.fingerprint)
}

// saveExecutors 记录候选执行端列表。
func (c *Client) saveExecutors(list []relay.Executor) {
	c.mu.Lock()
	c.executors = append([]relay.Executor(nil), list...)
	c.mu.Unlock()
}

func (c *Client) Disconnect() {
	c.restoreDialNow()
	c.mu.Lock()
	remote := c.remote
	c.remote = nil
	c.mu.Unlock()
	if remote != nil {
		_ = remote.Close()
	}
}

// Close 释放资源（回调之后不会再触发）。
func (c *Client) Close() {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	remote := c.remote
	c.remote = nil
	flushStop := c.flushStop
	c.mu.Unlock()
	if flushStop != nil {
		close(flushStop)
	}
	c.restoreDialNow()
	c.mu.Lock()
	tcDialer := c.tcDialer
	c.tcDialer = nil
	c.mu.Unlock()
	if tcDialer != nil {
		tcDialer.Close()
	}
	if remote != nil {
		_ = remote.Close()
	}
	c.post.close()
	// 关掉日志句柄：不关的话 Windows 上临时目录删不掉（测试里很常见）
	releaseLogging()
}

// ---- 读（全部返回 JSON，不阻塞）----

// SessionsJSON 返回侧栏的会话列表：
// [{"id","title","workspace","updated_at","project_id","project_name","archived"}]
//
// 项目字段是手机端分组和"在指定项目下新建会话"的依据 —— 少传的话
// Android 只能按 workspace 猜，且没法把新会话建到某个项目里。
func (c *Client) SessionsJSON() string {
	sessions := c.sessions()
	summaries := make([]SessionSummary, 0, len(sessions))
	for _, ref := range sessions {
		summaries = append(summaries, SessionSummary{
			ID: ref.ID, Title: ref.Title, Workspace: ref.Workspace, UpdatedAt: ref.UpdatedAt,
			ProjectID: ref.ProjectID, ProjectName: ref.ProjectName, Archived: ref.Archived,
			MailUnread: ref.MailUnread,
		})
	}
	return encode(summaries)
}

// TimelineJSON 返回一个会话的完整可渲染内容（见 TimelineView）。
func (c *Client) TimelineJSON(sessionID string) string {
	return encode(c.buildTimeline(sessionID))
}

// SyncCursorJSON 返回某个会话当前的同步游标（手机端判断缓存是否有效用）。
//
// 单独一个入口而不是塞进 TimelinePage：手机端常态是**分页拉**（长会话全量
// 有几百 KB），分页结果里带游标会让每页都多背一份；而校验缓存只需要
// 一次调用，单独问最省。
func (c *Client) SyncCursorJSON(sessionID string) string {
	session := c.currentSession(sessionID)
	if session == nil {
		return encode(SyncCursor{})
	}
	return encode(c.syncCursorOf(session))
}

// itemSeqRange 返回一个渲染条目覆盖的事件序号区间。
//
// 条目可能引用多条消息（过程组把同一轮的多个 part 合在一起），
// 取所有引用里最小的 first 与最大的 last——这样整条 item 的区间是完整的，
// 分页切在它前后都不会把内容切成两半。
func itemSeqRange(item timeline.Item) (uint64, uint64, bool) {
	var first, last uint64
	for _, ref := range item.Refs {
		if ref.Chat == nil {
			continue
		}
		refFirst, refLast := ref.Chat.SeqRange()
		if refLast == 0 {
			continue // 这条消息还没有 seq（内存里新建、尚未落盘）
		}
		if refFirst == 0 {
			refFirst = refLast
		}
		if first == 0 || refFirst < first {
			first = refFirst
		}
		if refLast > last {
			last = refLast
		}
	}
	if last == 0 {
		// 回合结束行之类没有 refs 的条目：靠 TurnEntries 判断
		for _, entry := range item.TurnEntries {
			if entry == nil {
				continue
			}
			entryFirst, entryLast := entry.SeqRange()
			if entryLast == 0 {
				continue
			}
			if entryFirst == 0 {
				entryFirst = entryLast
			}
			if first == 0 || entryFirst < first {
				first = entryFirst
			}
			if entryLast > last {
				last = entryLast
			}
		}
	}
	if last == 0 {
		return 0, 0, false
	}
	return first, last, true
}

// backfillPageLimit 是每次向执行端补拉的历史事件条数。
//
// 太小会让长会话需要滚很多次才到顶；太大则单次回包变重（每条事件都带
// 完整消息内容）。300 条大约相当于几十轮对话，滚一次能翻挺久。
const backfillPageLimit = 300

// ensureEarlierAvailable 在"已经翻到本地镜像最早"时，向执行端要更早的一批事件
// 并注入。
//
// 返回值的三种含义（调用方必须区别对待，否则会把"临时失败"当成"到底了"，
// 用户表现为"还没翻到第一条就说没有更多内容了"）：
//
//	backfillGot   拿到了新内容，调用方应重切一次这一页
//	backfillEnd   执行端明确说没有了 —— 真的到最早
//	backfillRetry 断线 / 请求失败 —— **不能**判定为到底，下次还能再试
type backfillResult int

const (
	backfillRetry backfillResult = iota
	backfillGot
	backfillEnd
)

func (c *Client) ensureEarlierAvailable(sessionID string, before uint64) backfillResult {
	session := c.currentSession(sessionID)
	remote := c.host()
	if session == nil || remote == nil {
		// 断线：不是"没有更早内容"，只是现在问不到。保持可重试。
		log.Printf("bridge：补拉跳过（session=%s before=%d）：会话或连接不可用", sessionID, before)
		return backfillRetry
	}
	data, err := remote.Backfill(sessionID, before, backfillPageLimit)
	if err != nil {
		// 补拉失败不该让翻页整体失败，但也**不能**当成到底了。
		// 以前这里返回 false，调用方一律报 has_more=false，于是网络抖一下
		// 界面就永久显示"已经是最早的内容了"。
		log.Printf("bridge：补拉更早内容失败（session=%s before=%d）：%v", sessionID, before, err)
		return backfillRetry
	}
	if len(data.Events) == 0 {
		// 执行端说没有了：记住这个会话已经到底，别再让界面反复请求。
		c.markExhausted(sessionID)
		log.Printf("bridge：执行端确认已到最早（session=%s before=%d）", sessionID, before)
		return backfillEnd
	}

	applied := session.ApplyHistory(data.Events)
	if applied == 0 {
		// 事件都拿到了但一条也没注入成功（全是重复的）：说明这批事件
		// 本地已经有了，游标可能没推进。不判定到底，让调用方重切一次
		// 看看能否切出新页。
		log.Printf("bridge：补拉 %d 条事件但注入 0 条（session=%s before=%d，可能重复）",
			len(data.Events), sessionID, before)
		return backfillRetry
	}
	// 注入改变 entries 结构：让缓存指纹失效，下次 build 会重建
	c.invalidateTimeline(sessionID)
	log.Printf("bridge：补拉了 %d 条更早事件（session=%s before=%d）",
		applied, sessionID, before)

	// 执行端明确说没有更多了（即使这次给了内容）
	if !data.HasMore {
		c.markExhausted(sessionID)
	}
	return backfillGot
}

// markExhausted 记录某个会话已经翻到执行端日志的真正开头。
func (c *Client) markExhausted(sessionID string) {
	c.mu.Lock()
	if c.exhausted == nil {
		c.exhausted = map[string]bool{}
	}
	c.exhausted[sessionID] = true
	c.mu.Unlock()
}

// isExhausted 报告某个会话是否已确认翻到最早。
func (c *Client) isExhausted(sessionID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.exhausted[sessionID]
}

// invalidateTimeline 丢掉某个会话的时间线缓存（注入历史后必须失效）。
func (c *Client) invalidateTimeline(sessionID string) {
	c.mu.Lock()
	delete(c.timelineCache, sessionID)
	c.mu.Unlock()
}

// resetExhausted 清掉"已翻到最早"的标记（会话有大量新内容时用）。
func (c *Client) resetExhausted(sessionID string) {
	c.mu.Lock()
	delete(c.exhausted, sessionID)
	c.mu.Unlock()
}

// TimelinePageJSON 返回时间线的一页（**按事件 seq 分页**）。
//
// 为什么不用 item key：item 是渲染产物，key 里含 part 索引，流式输出期间会变
// （proc:xxx#1 ↔ xxx#0），游标因此不稳定——真机上表现为"翻到某处就再也翻不动"。
// 日志的 seq 一旦写入永不变，是唯一可靠的游标。
//
// **参数用 int64 而不是 uint64**：gomobile 不支持 uint64，那样导出的方法
// 会整个被跳过（Kotlin 侧编译报"找不到 timelinePageJSON"）。
//
// 分页保证**不切断一条消息**：页边界按 item 的 seq 区间对齐，
// 一页里不会出现"某条消息一半在这页、一半在下页"。
//
// 返回 {session_id, items, has_more, seq_from, seq_to, title, runtime, todos, asks}。
// 只有最后一页带 runtime/todos/asks：它们是"当前状态"，翻历史页时不该覆盖。
func (c *Client) TimelinePageJSON(sessionID string, beforeSeq int64, limit int) string {
	if limit <= 0 || limit > 500 {
		limit = 60
	}
	before := uint64(0)
	if beforeSeq > 0 {
		before = uint64(beforeSeq)
	}
	// **先按现有数据切页**，切不出来（游标之前什么都没有）才去补拉。
	//
	// 顺序很重要：以前是"先补拉再切"，补拉往里塞 300 条更早事件后 total
	// 变大，start/end 跟着平移，返回的就不是用户要的那一页了 ——
	// 界面表现为"加载完之后内容跳了，也不知道跳到哪"。
	//
	// 现在先切：能切出来就直接返回，完全不碰网络；只有当游标之前**确实
	// 本地没有内容**时才补拉，补拉后再切一次 —— 这次切出来的仍是
	// "seq < before 的最后 limit 条"，位置稳定。
	page, ok := c.pageOf(sessionID, before, limit)
	if !ok && before > 0 {
		// 本地切不出来：向执行端要更早的事件，然后重切同一游标
		switch c.ensureEarlierAvailable(sessionID, before) {
		case backfillGot:
			page, ok = c.pageOf(sessionID, before, limit)
		case backfillEnd:
			// 执行端确认到底了：has_more=false 是准确的
		case backfillRetry:
			// **断线/失败：不能说"没有更多内容了"**。
			//
			// 以前这里一律返回 has_more=false，于是网络抖一下、或者执行端
			// 一时不可用，界面就永久显示"已经是最早的内容了" —— 用户明明
			// 还没翻到第一条。现在保持 has_more=true，让界面可以重试。
			return encode(map[string]any{
				"session_id": sessionID,
				"items":      []ItemView{},
				"has_more":   true,
				"seq_from":   before,
				"seq_to":     before,
				"retry":      true,
			})
		}
	}
	if !ok {
		// 切不出页。两种完全不同的情况，**不能都报"到底了"**：
		//
		//   - before > 0：用户往上翻，确实翻到最早了
		//   - before == 0：要最后一页却什么都没有 —— 这不是"内容为空"，
		//     而是**这个会话还没同步过来**（展示端刚切过去，镜像里还没有它，
		//     或者 attach 还没完成）
		//
		// 以前两种情况都返回 has_more=false 的空页，于是切换到一个长会话时
		// 界面一直是空的，直到某次刷新恰好赶上数据到达 —— 真机上表现就是
		// "切过去很久都没内容"（桌面端正常，因为它是本地执行端）。
		//
		// 现在 before==0 时带 retry，界面据此继续轮询而不是停止刷新。
		retry := before == 0
		return encode(map[string]any{
			"session_id": sessionID,
			"items":      []ItemView{},
			"has_more":   retry,
			"seq_from":   before,
			"seq_to":     before,
			"retry":      retry,
		})
	}
	return page
}

// pageOf 按 seq 游标切出一页；ok=false 表示游标之前本地没有任何内容。
//
// 纯本地操作，不发网络请求。补拉在调用方按需触发后重试一次。
func (c *Client) pageOf(sessionID string, before uint64, limit int) (string, bool) {
	view, raw := c.buildTimelineWithRaw(sessionID)
	total := len(view.Items)
	if total == 0 || len(raw) != total {
		return "", false
	}

	// 预计算每条 item 的 seq 区间（无 seq 的条目返回 ok=false，向前继承）
	type span struct {
		first, last uint64
		valid       bool
	}
	spans := make([]span, total)
	var carried uint64
	for index := 0; index < total; index++ {
		first, last, ok := itemSeqRange(raw[index])
		if !ok {
			// 没有 seq 的条目（例如还没落盘的回合结束行）沿用前一条的下界，
			// 避免它变成一个"永远切不开"的孤岛
			spans[index] = span{first: carried, last: carried, valid: carried > 0}
			continue
		}
		spans[index] = span{first: first, last: last, valid: true}
		carried = last
	}

	// 定位这一页的结束下标：默认末尾；有游标时取"最后一个 last < before"的下一位置
	end := total
	if before > 0 {
		end = 0
		for index := 0; index < total; index++ {
			if spans[index].valid && spans[index].last < before {
				end = index + 1
			}
		}
		if end == 0 {
			// 游标之前没有任何条目。这里有两种完全不同的情况：
			//
			//   A. 本地最早就等于 before（before <= 本地最早 seq）——
			//      这是**边界差一**：before=X 表示"要 X 之前的内容"，而本地
			//      最早那条的 first 恰好是 X，它自己不算"X 之前"。真机上
			//      游标就是从这里推出来的，于是每次都切不出、每次又去补拉
			//      同一个游标，形成"补拉了但内容不增长"的循环
			//      （日志：切不出页 before=6768 本地 seq 6768..6966）。
			//
			//      **降一格**：用 first-1 作为真正的"更早"边界，就能切出
			//      本地已有的内容，不必每次都走网络。
			//
			//   B. 本地最早已明显晚于 before —— 那才是真的没有更早的内容。
			var oldest uint64
			for index := 0; index < total; index++ {
				if !spans[index].valid {
					continue
				}
				if oldest == 0 || spans[index].first < oldest {
					oldest = spans[index].first
				}
			}
			if oldest > 1 && before >= oldest {
				// 情况 A：降一格重切。只在还没降过时才递归（避免栈溢出）。
				return c.pageOf(sessionID, oldest-1, limit)
			}
			log.Printf("bridge：切不出页（session=%s before=%d 本地最早 seq=%d，共 %d 条）",
				sessionID, before, oldest, total)
			return "", false
		}
	}

	// 从 end 往前数 limit 条，但**不切在一条消息中间**
	start := end - limit
	if start < 0 {
		start = 0
	}
	if start > 0 {
		// 若 start 落在某条消息的区间内部，往前退到它之前
		for start > 0 && spans[start].valid && spans[start].first == spans[start-1].last {
			start--
		}
	}

	// 本页最早的 seq（用来判断执行端还有没有更早的）
	var pageFirst uint64
	if start < total && spans[start].valid {
		pageFirst = spans[start].first
	}

	// has_more 表示「**还有更早的内容可以拿**」，不是「本地这一页前面还有」。
	//
	// 两者差别很关键：首次 attach 只下发最近 attachTailEvents 条事件，
	// 本地镜像里就只有几十条。如果只看本地，翻到镜像开头就会报
	// has_more=false，界面于是认为到底了 —— 而执行端磁盘上还有几百条。
	// 真机表现就是「加载一部分就说已经是最早的内容了」。
	//
	// **判据是 start == 0（本地这一页已到镜像开头），与 before 无关**：
	// 以前这里写 `before == 0`，于是用户翻页（before>0）翻到镜像开头时
	// 永远拿不到 has_more=true，界面就停在那里 —— 这正是"加载一部分
	// 就说到最早了"的直接原因。
	hasMore := start > 0
	if !hasMore {
		hasMore = c.hasEarlierOnHost(sessionID, pageFirst)
	}

	page := map[string]any{
		"session_id": view.SessionID,
		"items":      view.Items[start:end],
		"has_more":   hasMore,
	}
	if start < total && spans[start].valid {
		page["seq_from"] = spans[start].first
	}
	if end > 0 && spans[end-1].valid {
		page["seq_to"] = spans[end-1].last
	}
	// 当前状态只跟最后一页走：翻历史页时不能用旧状态覆盖界面
	if before == 0 {
		page["title"] = view.Title
		page["runtime"] = view.Runtime
		page["todos"] = view.Todos
		page["asks"] = view.Asks
	}
	return encode(page), true
}

// hasEarlierOnHost 判断执行端那边是否还有比 from 更早的内容。
//
// **不做网络往返**：这个函数在构建页面的路径上，阻塞会直接卡住界面
// （旧版执行端不认识 backfill 命令，甚至要等到超时）。
//
// 判断方式：看本地是否"只装了镜像的尾巴"。首次 attach 只下发最近
// attachTailEvents 条事件，如果本地条目数明显少于典型会话长度、
// 且本页已经翻到镜像开头，就保守地认为执行端还有更多。
// 真正的边界由补拉返回空来确认（那次是异步的，不阻塞界面）。
func (c *Client) hasEarlierOnHost(sessionID string, from uint64) bool {
	if from == 0 {
		return false
	}
	// 已经确认过翻到最早就别再报"还有"
	if c.isExhausted(sessionID) {
		return false
	}
	// 执行端那边必然有 seq < from 的内容 —— 除非 from 就是日志第一条。
	// 日志的 seq 从 1 开始且不重置，所以 from > 1 就意味着前面还有。
	// 这是个纯本地判断，不需要问执行端。
	return from > 1
}

// ProcessDetailJSON 返回一个过程组的完整步骤（用户展开时才调）。
//
// 懒加载的另一半：timeline 里折叠的过程组只带 StepCount，点开时到这里
// 单独取那一个组。返回 {"key","steps":[...]}；找不到返回 {"error":...}。
func (c *Client) ProcessDetailJSON(sessionID, key string) string {
	session := c.currentSession(sessionID)
	if session == nil {
		return encode(map[string]any{"error": "会话不存在"})
	}
	busy := session.Busy()
	idle := busy == driver.BusyIdle
	// 同样要带补拉的历史：否则点开"更早那段"里的过程组会找不到
	// 这里只用过程组（不涉及回合结束行），用量与 running 都传零值即可。
	for _, item := range timeline.Build(session.EntriesWithHistory(), idle, false) {
		if item.Key != key || item.Kind != timeline.KindProcess {
			continue
		}
		return encode(map[string]any{
			"key": key,
			// streaming 传 item.Live（这一组自己是否还在流式），
			// idle/busy 给 processSteps 判断"还没结果的工具是不是还在跑"。
			// 以前这里传 !idle（会话级），会让历史组也当成在流式。
			"steps": c.processSteps(item, item.Live, idle, busy),
		})
	}
	return encode(map[string]any{"error": "过程组不存在（可能已被新内容顶掉）"})
}

// ProvidersJSON 返回执行端公布的模型列表：[{"provider_id","label","models":[…]}]
//
// 展示端**必须**用这份：API Key 与模型配置只在执行端。
func (c *Client) ProvidersJSON() string { return encode(c.providers()) }

// ApprovalsJSON 返回执行端当前「等待用户确认」的事项。
//
// # 与会话状态的区别
//
// 会话状态按 session 拉（timelineJSON 之类），而审批**与会话无关**：
// 手机刚连上、还没有任何会话时也可能要确认它自己的指纹。
//
// # 为什么结构里带了 questions
//
// 与 ask_user_question 用**完全相同**的形状。好处是 Android 不必为每种
// 审批写一套界面：现有的提问面板就能渲染"标题 + 选项"。
// 将来执行端新增一种审批（比如"现在能重启吗"），手机端旧版本也能正确显示。
func (c *Client) ApprovalsJSON() string { return encode(c.approvals()) }

// ResolveApproval 回答某条审批：optionIndex 是选中项的下标。
//
// 返回空串表示已提交；非空是给用户看的原因。
//
// **不需要重新拉连接**：执行端会广播变化，界面据此刷新列表
// （见 onChange 里的 "approvals"）。
func (c *Client) ResolveApproval(id string, optionIndex int) string {
	remote := c.host()
	if remote == nil {
		return "还没有连接"
	}
	payload, err := host.EncodePayload(host.ResolveApprovalPayload{
		ID:          id,
		OptionIndex: optionIndex,
	})
	if err != nil {
		return err.Error()
	}
	if _, err := remote.Submit(host.Command{Kind: "resolveApproval", Payload: payload}); err != nil {
		return err.Error()
	}
	return ""
}

// InfoJSON 返回执行端信息与连接状态。
func (c *Client) InfoJSON() string {
	info := host.HostInfo{}
	if remote := c.host(); remote != nil {
		info = remote.Info()
	}
	return encode(map[string]any{
		"name":        info.Name,
		"connected":   c.connected(),
		"allow_shell": c.isAllowShell(),
	})
}

// BlobPath 取一张图片的本地缓存路径（没有就现拉）。
//
// **会阻塞**（等执行端回包），必须在后台线程调用。返回空字符串表示失败，
// 原因见 LastError。
func (c *Client) BlobPath(hash string) string {
	remote := c.host()
	if remote == nil || hash == "" {
		c.setError("未连接执行端")
		return ""
	}
	data, err := remote.Blobs().Open(hash)
	if err != nil {
		c.setError(err.Error())
		return ""
	}
	// 校验：执行端回的必须是**这个 hash 的内容**。空数据/错内容一律当失败，
	// 否则界面会显示一张坏图，比"图片丢失"更难排查。
	sum := sha256.Sum256(data)
	if got := hex.EncodeToString(sum[:]); got != hash {
		c.setError(fmt.Sprintf("图片校验失败：收到 %d 字节，与 hash 不符", len(data)))
		return ""
	}
	path, err := c.saveBlob(hash, data)
	if err != nil {
		c.setError(err.Error())
		return ""
	}
	return path
}

// LastError 返回最近一次操作失败的原因（供界面提示）。
func (c *Client) LastError() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lastError
}

// ---- 写（命令）----

// SendText 发送一条消息。返回空字符串表示已经交给连接（结果经变更通知回来）。
func (c *Client) SendText(sessionID, text string) string {
	payload, err := host.EncodePayload(host.SendPayload{Text: text})
	if err != nil {
		return err.Error()
	}
	return c.submit(sessionID, "send", payload)
}

// PutBlob 把一段字节上传到执行端的 blob 存储，返回内容 hash。
//
// **阻塞**（要等执行端确认落盘），调用方在后台线程用。attachments 参数是
// JSON：[{"hash":"..","media_type":"image/png","name":"a.png"}]，可空。
//
// 为什么要把附件跟文字一起发：执行端的 `send` 在忙时会把**纯文字**自动转成
// 插话，但**带附件时不能转**（插话队列只存文字，图片无处可放），所以这一点
// 必须在发送时就由执行端判断，客户端不能自己拆成两步。
func (c *Client) SendWithAttachments(sessionID, text, attachments string) string {
	var refs []host.AttachmentRef
	if attachments != "" && attachments != "[]" {
		if errText := decodeJSON(attachments, &refs); errText != "" {
			return errText
		}
	}
	payload, err := host.EncodePayload(host.SendPayload{Text: text, Attachments: refs})
	if err != nil {
		return err.Error()
	}
	return c.submit(sessionID, "send", payload)
}

// PutBlob 上传字节到执行端，返回内容 hash（失败返回空，原因见 LastError）。
//
// 展示端不本地存会话数据，但图片必须落在**执行端**：模型要读它、
// 其它展示端也要按 hash 拉到同一张图。
func (c *Client) PutBlob(data []byte) string {
	remote := c.host()
	if remote == nil {
		c.setError("未连接执行端")
		return ""
	}
	hash, err := remote.Blobs().Put(data)
	if err != nil {
		c.setError(err.Error())
		return ""
	}
	return hash
}

// Enqueue 在忙时插话。
func (c *Client) Enqueue(sessionID, text string) string {
	payload, err := host.EncodePayload(host.TextPayload{Text: text})
	if err != nil {
		return err.Error()
	}
	return c.submit(sessionID, "enqueue", payload)
}

// Stop 停止当前回合（对所有端生效）。
func (c *Client) Stop(sessionID string) string {
	return c.submit(sessionID, "stop", nil)
}

// DropQueued 删除队列里的一项。
func (c *Client) DropQueued(sessionID string, index int) string {
	payload, err := host.EncodePayload(host.IndexPayload{Index: index})
	if err != nil {
		return err.Error()
	}
	return c.submit(sessionID, "dropQueued", payload)
}

// Answer 回答提问。selected 是 JSON：{"questionID": [选项下标…]}；
// custom 是 JSON：{"questionID": "手写答案"}。两者都可以传 "{}" 或空串。
//
// 一般用不着直接调它：界面用 ToggleOption / SetAskCustom 操作本地选择，
// 再调 SubmitAsks。保留 Answer 是为了"一次提交，答案由调用方全权决定"的场景。
func (c *Client) Answer(sessionID, callID, selected, custom string) string {
	answer := host.AskAnswer{CallID: callID}
	if selected != "" && selected != "{}" {
		if errText := decodeJSON(selected, &answer.Selected); errText != "" {
			return errText
		}
	}
	if custom != "" && custom != "{}" {
		if errText := decodeJSON(custom, &answer.Custom); errText != "" {
			return errText
		}
	}
	payload, err := host.EncodePayload(host.AnswerPayload{Answers: []host.AskAnswer{answer}})
	if err != nil {
		return err.Error()
	}
	return c.submit(sessionID, "answer", payload)
}

// ToggleAskOption 切换某个选项（**只改本地选择**，不提交）。
//
// 单选互斥、多选叠加、写文字时取消选项……这些规则都在 driver.AskGroup 里，
// 桌面与 Android 共用同一份实现，客户端不重新实现一遍。
//
// 返回新的提问列表 JSON（界面直接用它重绘，不用再等一次快照）。
func (c *Client) ToggleAskOption(sessionID, callID string, questionIndex, optionIndex int) string {
	group := findAskGroup(c, sessionID, callID)
	if group == nil {
		return ""
	}
	group.Toggle(questionIndex, optionIndex)
	return c.AsksJSON(sessionID)
}

// SetAskCustom 记录某题的手写答案（同样只改本地选择）。
func (c *Client) SetAskCustom(sessionID, callID string, questionIndex int, text string) string {
	group := findAskGroup(c, sessionID, callID)
	if group == nil {
		return ""
	}
	group.SetCustom(questionIndex, text)
	return c.AsksJSON(sessionID)
}

// AsksJSON 返回当前会话待回答的提问（含选中态）。
func (c *Client) AsksJSON(sessionID string) string {
	return encode(c.buildAsks(sessionID))
}

// SubmitAsks 提交当前选择（结果为异步命令）。
//
// 选择已经写进本地 AskGroup（展示端的 driver 副本），这里把它展开成
// host.AskAnswer 一起发给执行端——不依赖"两端 AskGroup 恰好同步"这个前提。
func (c *Client) SubmitAsks(sessionID string) string {
	remote := c.host()
	if remote == nil {
		return "未连接执行端"
	}
	session := remote.Session(sessionID)
	if session == nil {
		return "会话不存在"
	}
	groups := session.AskGroups()
	if len(groups) == 0 {
		return "提问已经不在了"
	}
	answers := make([]host.AskAnswer, 0, len(groups))
	for _, group := range groups {
		answer := host.AskAnswer{
			CallID:   group.CallID,
			Selected: map[string][]int{},
			Custom:   map[string]string{},
		}
		for index, question := range group.Questions {
			if picked := selectedOf(group, index); len(picked) > 0 {
				answer.Selected[question.ID] = picked
			}
			if group.CustomActive(index) {
				answer.Custom[question.ID] = group.Custom(index)
			}
		}
		answers = append(answers, answer)
	}
	payload, err := host.EncodePayload(host.AnswerPayload{Answers: answers})
	if err != nil {
		return err.Error()
	}
	return c.submit(sessionID, "answer", payload)
}

// DismissAsks 跳过（关闭）这次提问。
func (c *Client) DismissAsks(sessionID string) string {
	return c.submit(sessionID, "dismissAsk", nil)
}

// LoadOlder 取一页更早的历史（**阻塞**：等执行端回包，调用方用后台线程）。
//
// cursor 为空表示从最近一份归档开始；返回的 JSON 里 `next` 是下一页游标，
// 空表示没有更早的了。归档是"压缩前的整份日志"，只用于显示、不改会话状态。
func (c *Client) LoadOlder(sessionID, cursor string) string {
	remote := c.host()
	if remote == nil {
		return encode(ArchiveView{Error: "未连接执行端"})
	}
	page, err := remote.LoadOlder(sessionID, cursor)
	if err != nil {
		return encode(ArchiveView{Error: err.Error()})
	}
	view := ArchiveView{Next: page.Next, More: page.More}
	for _, entry := range page.Entries {
		archived := ArchivedMessage{
			ID:     entry.Message.MessageID,
			Role:   roleOf(entry.Message.Role),
			Status: string(entry.Status),
			Reason: entry.Reason,
			At:     entry.CreatedAt,
		}
		for _, part := range entry.Message.Parts {
			if partView, ok := c.partView(part); ok {
				archived.Parts = append(archived.Parts, partView)
			}
		}
		view.Entries = append(view.Entries, archived)
	}
	return encode(view)
}

// SelectModel 切换提供商/模型（执行端校验是否可行）。
func (c *Client) SelectModel(sessionID, providerID, model, effort string) string {
	payload, err := host.EncodePayload(host.SelectPayload{
		Selection: providers.Selection{ProviderID: providerID, Model: model},
		Effort:    effort,
	})
	if err != nil {
		return err.Error()
	}
	return c.submit(sessionID, "selectModel", payload)
}

// NewSession 新建会话（结果里的 id 经 cmdResult 回来）。
func (c *Client) NewSession(workspace, title string) string {
	payload, err := host.EncodePayload(host.NewSessionPayload{Workspace: workspace, Title: title})
	if err != nil {
		return err.Error()
	}
	return c.submit("", "newSession", payload)
}

// Rename 重命名会话。
func (c *Client) Rename(sessionID, title string) string {
	payload, err := host.EncodePayload(host.TextPayload{Text: title})
	if err != nil {
		return err.Error()
	}
	return c.submit(sessionID, "rename", payload)
}

// DeleteSession 删除会话。
func (c *Client) DeleteSession(sessionID string) string {
	return c.submit(sessionID, "deleteSession", nil)
}

// ---- 内部 ----

// submit 提交一条命令：立即返回（结果经 cmdResult 通知回来）。
func (c *Client) submit(sessionID, kind string, payload []byte) string {
	remote := c.host()
	if remote == nil {
		return "未连接执行端"
	}
	_, err := remote.Submit(host.Command{SessionID: sessionID, Kind: kind, Payload: payload})
	if err != nil {
		return err.Error()
	}
	return ""
}

// onHostChange 把 host 的变化转成一次粗粒度通知。
//
// 只告诉界面"哪一类东西变了"，界面自己去拉最新快照（与桌面"Changed 只是提示
// 重绘"的做法一致）：这样不用为每种变化定义增量协议。
func (c *Client) onHostChange(change host.Change) {
	switch change.Kind {
	case "connection":
		// 连接状态变化：把 allow_shell 也刷一遍（握手拿到了）。
		//
		// 不再在这里缓存连接状态：界面要判断"连没连着"时会通过
		// Connected() 直接问 remote（见那里的注释）。
		if remote := c.host(); remote != nil {
			c.setAllowShell(remote.Info().AllowShell)
		}
	case "models":
		c.emit("providers", "")
	}
	c.emit(change.Kind, change.SessionID)
}

// emit 触发一次回调（在 Go 的串行投递器上执行）。
//
// **高频事件要合并**：流式输出时 "conversation" 每个 token 来一次。每次回调
// 都会让 Kotlin 侧重建整条 timeline（长会话序列化上百 KB），不合并会把界面压垮。
//
// 策略：按 kind 合并——同一 kind 在 [changeFlushInterval] 窗口内只回调一次；
// 不同 kind 各自独立（保留语义：runtime 变化不会被当成 conversation）。
// 其余低频事件（sessions / models / connection / cmdResult）立即发，
// 它们关系到界面结构，延迟会让用户觉得"点了没反应"。
func (c *Client) emit(kind, sessionID string) {
	if !isHighFrequencyChange(kind) {
		c.emitNow(kind, sessionID)
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if c.pendingChange == nil {
		c.pendingChange = map[string]string{}
	}
	// 同一 kind 只保留最后一次的 sessionID：合并窗口内的中间状态不需要重放
	c.pendingChange[kind] = sessionID
	c.mu.Unlock()
}

// isHighFrequencyChange 判断这个变化是否会被流式输出高频触发。
func isHighFrequencyChange(kind string) bool {
	switch kind {
	case "conversation", "runtime", "notice":
		return true
	}
	return false
}

// changeFlushInterval 是高频事件的最小回调间隔。
//
// 60ms ≈ 16 帧：比一帧略长，避免每帧都重建；又短到肉眼察觉不出延迟。
const changeFlushInterval = 60 * time.Millisecond

// flushLoop 定期把攒下的高频事件发出去（每个 Client 一条）。
//
// 用 ticker 而不是"攒够 N 个再发"：流式输出的节奏不稳定，按时间合并才能
// 保证"最多每 changeFlushInterval 一次"这个上限。
func (c *Client) flushLoop() {
	ticker := time.NewTicker(changeFlushInterval)
	defer ticker.Stop()
	for {
		select {
		case <-c.flushStop:
			return
		case <-ticker.C:
			c.flushPendingSafely()
		}
	}
}

// flushPendingSafely 调 flushPending，并兜住 panic。
//
// 这条 goroutine 会穿过 JNI 调用 Kotlin 的变更回调。那里抛出的异常、
// 或者本身逻辑的越界，都会让整个 Go 运行时 abort —— Android 上表现为
// 进程直接消失。以前这里没有 recover，日志里只能看到一行
// "panic: runtime error: index out of range"，拿不到栈，也分不清是哪个回调。
//
// 现在 panic 只影响这一轮刷新：记一条带完整栈的日志，ticker 继续跑。
func (c *Client) flushPendingSafely() {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("bridge：高频事件刷新 panic（已忽略，循环继续）：%v\n%s",
				recovered, debug.Stack())
		}
	}()
	c.flushPending()
}

// flushPending 把当前攒下的高频事件各发一次。
func (c *Client) flushPending() {
	c.mu.Lock()
	if len(c.pendingChange) == 0 {
		c.mu.Unlock()
		return
	}
	batch := c.pendingChange
	c.pendingChange = nil
	c.mu.Unlock()

	for kind, sessionID := range batch {
		c.emitNow(kind, sessionID)
	}
}

// emitNow 立即触发一次回调。
func (c *Client) emitNow(kind, sessionID string) {
	c.mu.Lock()
	listener := c.listener
	closed := c.closed
	c.mu.Unlock()
	if closed || listener == nil {
		return
	}
	c.post.submit(func() {
		c.mu.Lock()
		closed := c.closed
		c.mu.Unlock()
		if closed {
			return
		}
		listener.OnChange(kind, sessionID)
	})
}

// host 返回当前的展示端（可能为 nil）。
func (c *Client) host() *host.Remote {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.remote
}

func (c *Client) sessions() []host.SessionRef {
	remote := c.host()
	if remote == nil {
		return nil
	}
	return remote.Sessions()
}

func (c *Client) providers() []host.ProviderChoice {
	remote := c.host()
	if remote == nil {
		return nil
	}
	return remote.Providers()
}

// approvals 取执行端当前的待确认事项（没连接时为空）。
func (c *Client) approvals() []host.ApprovalView {
	remote := c.host()
	if remote == nil {
		return nil
	}
	return remote.Approvals()
}

// currentSession 取一个会话：优先用界面指定的，其次执行端的当前会话。
func (c *Client) currentSession(sessionID string) *host.Session {
	remote := c.host()
	if remote == nil {
		return nil
	}
	if sessionID != "" {
		if session := remote.Session(sessionID); session != nil {
			return session
		}
		// **指定了会话但找不到 —— 返回 nil，不要回退到 Active()**。
		//
		// 以前这里 `return remote.Active()`，想法是"没指定就用当前的"，
		// 但那把"这个会话还不存在（切过去还没 attach 上）"和"没指定会话"
		// 混成了一件事：调用方要 A 的内容，拿到的却是 B 的 ——
		// 界面上表现为"切过去显示的是上一个会话的内容"或者莫名其妙空着
		// （真机上切到长会话时"很久都没内容"就是这个）。
		//
		// 空串才是"用当前活动会话"的合法请求，那种情况走下面的 Active()。
		return nil
	}
	return remote.Active()
}

func (c *Client) connected() bool {
	remote := c.host()
	return remote != nil && remote.Connected()
}

// Connected 报告当前是否连着（断线重连期间为 false）。
//
// 界面每收到一次 "connection" 事件就来问一次；回到前台时也会主动问。
//
// **必须直接问 remote，不能读缓存的 lastConnected**：
// lastConnected 只在 onHostChange 收到 connection 事件时更新，而首次连接
// 成功时那条事件并不总是发（Remote 构造里 connectedState.Store(true) 是
// 静默的，connManager 里的 "connected" 消息类型至今没有人发）。于是
// lastConnected 会一直停在初始值 false —— 界面据此判断"没连上、正在重连"，
// 顶部横幅永远不消失。
//
// 和内部 connected() 保持一致：两者都问 remote.Connected()（原子读，
// 由连接管理器维护），不引入第二份可能失真的状态。
func (c *Client) Connected() bool {
	return c.connected()
}

func (c *Client) isAllowShell() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.allowShell
}

func (c *Client) setAllowShell(value bool) {
	c.mu.Lock()
	c.allowShell = value
	c.mu.Unlock()
}

func (c *Client) setError(text string) {
	c.mu.Lock()
	c.lastError = text
	c.mu.Unlock()
}

// tr 查界面语言对应的文案（Go 侧生成的提示要跟界面同一种语言）。
func (c *Client) tr(key string, args ...any) string {
	return c.lang.Tr(key, args...)
}

// encode 把视图模型编成 JSON（失败时返回一个带 error 字段的对象，界面能显示原因）。
func encode(value any) string {
	body, err := json.Marshal(value)
	if err != nil {
		fallback, _ := json.Marshal(map[string]any{"error": err.Error()})
		return string(fallback)
	}
	return string(body)
}

func decodeJSON(text string, target any) string {
	if err := json.Unmarshal([]byte(text), target); err != nil {
		return err.Error()
	}
	return ""
}

// sortedKeys 返回 map 的键（字母序，输出稳定便于测试与阅读）。
func sortedKeys(data map[string]any) []string {
	keys := make([]string, 0, len(data))
	for key := range data {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}
