// Command simple-agent 是桌面 AI 助手的入口。
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo"
	"github.com/egoist/mygo/ui"

	"simple-agent/internal/approval"
	"simple-agent/internal/config"
	"simple-agent/internal/host"
	"simple-agent/internal/lan"
	"simple-agent/internal/locale"
	"simple-agent/internal/peerverify"
	"simple-agent/internal/providers"
	"simple-agent/internal/relay"
	"simple-agent/internal/store"
	"simple-agent/internal/tcnet"
	"simple-agent/internal/tools"
	"simple-agent/internal/trust"
	"simple-agent/internal/uiapp"
	"simple-agent/internal/uistate"
	"simple-agent/internal/wire"
)

// version 由构建脚本通过 -ldflags "-X main.version=..." 注入。
var version = "dev"

// handleEarlyArgs 处理不需要启动界面的参数（打印后退出），返回是否已处理。
//
// 抽成函数是为了能单测：这两个参数的行为是"无论有没有别的实例在跑，
// 都应当立刻打印并退出"。
func handleEarlyArgs(args []string, out io.Writer) bool {
	// --tc-print-address：打印"这次会用的 tailcat 地址"然后退出。
	//
	// 必须在这里（拿单实例锁**之前**）处理：最常见的用法就是"执行端正在跑，
	// 我想看看它的地址是什么"—— 那时候锁一定拿不到。
	//
	// 也不启动隧道：地址由密钥文件决定，不联网就能算出来
	// （见 tcnet.PersistedAddress）。
	for _, arg := range args {
		if arg == "--tc-print-address" {
			printTailcatAddress(args, out)
			return true
		}
	}
	for _, arg := range args {
		switch arg {
		case "--version", "-v":
			fmt.Fprintf(out, "simple-agent %s\n", version)
			return true
		case "--help", "-h":
			fmt.Fprint(out, config.Help())
			return true
		}
	}
	return false
}

// printTailcatAddress 实现 --tc-print-address：只读配置与密钥文件，不启动任何东西。
func printTailcatAddress(args []string, out io.Writer) {
	configPath := ""
	keyName := ""
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--config", "-c":
			if i+1 < len(args) {
				configPath = args[i+1]
				i++
			}
		case "--tc-key":
			if i+1 < len(args) {
				keyName = args[i+1]
				i++
			}
		}
	}
	cfg, err := config.Load(configPath, []string{})
	if err != nil {
		fmt.Fprintf(out, "读取配置失败：%v\n", err)
		os.Exit(1)
	}
	if keyName == "" {
		keyName = "default"
	}
	keyFile := filepath.Join(cfg.DataDir, "tailcat", keyName+".private.json")
	addr, err := tcnet.PersistedAddress(filepath.Join(cfg.DataDir, "tailcat"), keyName)
	switch {
	case errors.Is(err, os.ErrNotExist):
		fmt.Fprintf(out, "还没有 tailcat 密钥（%s）：第一次用 --tailcat 启动时才会生成，地址随之固定\n", keyFile)
		os.Exit(1)
	case err != nil:
		fmt.Fprintf(out, "%v\n", err)
		os.Exit(1)
	}
	fmt.Fprintf(out, "%s\n", addr)
	fmt.Fprintf(os.Stderr, "# 地址来自密钥文件 %s（删掉它就会换新地址）\n", keyFile)
}

func main() {
	// --version / --help 要在**拿单实例锁之前**处理：它们只是打印文本，
	// 不该因为已经有一个实例在跑就被拦住（更不能弹「已在运行」的对话框）。
	if handleEarlyArgs(os.Args[1:], os.Stdout) {
		return
	}

	args := os.Args[1:]

	// --listen / --connect 是本进程的"执行端/展示端"开关（远程模式，见
	// docs/remote-design.md）。它们与本地模式互斥；展示端不拿单实例锁、
	// 不建 session 目录锁，只连执行端。
	opts := parseRemoteOptions(&args)
	listenAddr, connectAddr := opts.listen, opts.connect
	// viewerMode：本进程是展示端。除了 --connect，tailcat 的地址簿
	// （--host NAME）也能让本进程成为展示端 —— 下面的单实例锁、数据目录锁、
	// 日志角色都依赖这个判断，所以集中一处算。
	viewerMode := connectAddr != "" || opts.host != ""

	// relay 子命令：只做转发，不需要配置/会话/单实例锁
	if opts.relayServer {
		// relay 也要能上 TLS（它就是那个需要被客户端验指纹的服务端）。
		// 它不走完整配置加载（那样会创建/锁定 data_dir），所以只取 TLS 这几项；
		// DataDir 用来放自动生成的证书（--tls 不给路径时）。
		relayTLSCfg := config.Config{TLS: config.TLSConfig{
			Enable:      opts.tlsEnabled,
			CertFile:    firstNonEmptyStr(opts.tlsCert, ""),
			KeyFile:     firstNonEmptyStr(opts.tlsKey, ""),
			Fingerprint: firstNonEmptyStr(opts.tlsFingerprint, ""),
		}}
		relayTLSCfg.DataDir = firstNonEmptyStr(os.Getenv("SIMPLE_AGENT_DATA"), config.DefaultDataDir())
		if !setupTLS(&relayTLSCfg, opts) {
			return
		}
		os.Exit(runRelayServer(listenAddr, opts.relayToken))
	}

	// 单实例锁必须**最先**获取：配置加载会创建 data_dir，M5 之后还会打开会话
	// 日志；锁要是排在后面，两个实例就会同时写同一个 JSONL。
	// 远程模式（监听/展示端）不参与本地单实例锁：一个进程可以既开执行端又开
	// 若干个展示端。
	if listenAddr == "" && !viewerMode && !opts.headless && !opts.tailcat {
		if !mygo.App.RequestSingleInstanceLock() {
			notifyAlreadyRunning()
			return
		}
	}

	configPath := ""
	for i := 0; i < len(args); i++ {
		if (args[i] == "--config" || args[i] == "-c") && i+1 < len(args) {
			configPath = args[i+1]
		}
	}

	cfg, err := config.Load(configPath, args)
	if errors.Is(err, config.ErrHelp) {
		fmt.Print(config.Help())
		return
	}
	if err != nil {
		showFatal(locale.Tr("dialog.config.title"), err.Error())
		return
	}

	// 界面语言：配置里的 language（auto 跟随系统），进程级默认也同步一份。
	// 环境变量 SIMPLE_AGENT_LANG 已在 config.applyEnv 里覆盖到 cfg.Language。
	lang, langRecognized := locale.Parse(cfg.Language)
	if !langRecognized {
		lang = locale.Detect()
	}
	locale.SetCurrent(lang)

	// 数据目录：证书、信任列表都在它下面。直连执行端时要用它带证书、
	// 查信任列表（见 lan_dial.go 的 dialRaw）。
	viewerDataDir = cfg.DataDir

	// 传输加密（默认关闭）。必须在**任何连接建立之前**装配：
	// 它要装 wire 的拨号钩子，晚了第一条连接就已经是明文了。
	// 返回 false 表示只打印了指纹、该退出。
	if !setupTLS(&cfg, opts) {
		return
	}

	// **审批队列：进程级，越早越好**。
	//
	// 两处都要用它，而它们的创建顺序不同：
	//   - 执行端的网络层（admitViewer）要在有连接进来前就绪
	//   - host.Local（广播与命令）在下面才建
	//
	// 所以在最前面建好、后面注入两处，而不是让任何一方自己 new。
	approvals := approval.New(nil)
	approvals.SetReady(func() bool { return uiReady.Load() })
	executorApprovals = approvals

	registry := cfg.Registry()
	selection, ok := registry.Initial()
	if !ok {
		// 没有任何凭据：走模拟提供商，界面里给出一条「请配置 API Key」的提示流
		selection = providers.SimulatedSelection()
	}
	provider, err := registry.Build(selection)
	if err != nil {
		log.Printf("构造提供商失败（回退到模拟）：%v", err)
		selection = providers.SimulatedSelection()
		provider, _ = registry.Build(selection)
	}

	// 数据目录独占锁：mygo 的单实例锁在建不了 socket 时会「当作唯一实例」放行，
	// 那会让两个进程写同一份 JSONL。这把锁负责护数据。展示端不写会话日志，不拿锁。
	var dirLock *store.DirLock
	var catalog *store.Catalog
	var blobs *store.Blobs
	if !viewerMode {
		lock, lockErr := store.AcquireDirLock(cfg.DataDir)
		if lockErr != nil {
			notifyLocked(lockErr)
			return
		}
		dirLock = lock
		defer dirLock.Release()
		catalog = store.NewCatalog(cfg.DataDir)
		opened, blobsErr := store.NewBlobs(cfg.DataDir)
		if blobsErr != nil {
			showFatal(locale.Tr("dialog.dataDir.title"), blobsErr.Error())
			return
		}
		blobs = opened
	}

	// 窗口在 WhenReady 里创建；Post 用它把回调投递到主线程并请求重绘。
	// 窗口出来之前到来的回调先排队，等窗口建好再统一投递。
	var window *mygo.Window
	var pending []func()
	post := func(f func()) {
		if window == nil {
			pending = append(pending, f)
			return
		}
		window.Update(f)
	}

	// 日志同时写文件：GUI / headless 都需要事后能查看断流等失败原因
	role := ""
	if viewerMode {
		role = "viewer"
	}
	closeLog, logFile := setupLogging(cfg.DataDir, role)
	defer closeLog()
	// 收发日志只写文件，不打到控制台
	host.SetNetLogOutput(logFile)
	host.EnableNetLog(opts.netLog)
	// tailcat 自身的调试输出与网络收发日志同一个开关（否则一次连接几十行，
	// 把真正有用的几行冲掉）。
	tcnet.SetVerbose(opts.netLog)

	// headless：不建窗口、不跑 mygo 事件循环，只做执行端
	if opts.headless {
		// 无界面时的提示写进会话即可；Remote 通知仍可经 relay 到达展示端
		// （工具开关由 executorConfig 写进 runtime，见 toolOptionsFor）
		os.Exit(runHeadless(&cfg, &appRuntime{registry: registry, provider: provider},
			selection, listenAddr, opts.relay, opts.name, opts.relayToken, opts.netLog, catalog, blobs, opts))
	}

	// 展示端：先连上执行端，拿到 Remote 之后把它注入 uiapp（界面代码不变）。
	var remoteHost host.Host
	var executors uiapp.ExecutorSource
	// tcViewer 非空表示这次是经 tailcat 连的（下面要挂"握手被拒"的提示）。
	var tcViewer *tailcatViewer
	// tailcatPathKind 缓存"当前是直连还是中转"（LinkMode 每帧都被调用，
	// 不能在里面发包；由后台轮询更新，见 pollTailcatPath）。
	var tailcatPathKind atomic.Value
	if opts.host != "" || tcnet.IsAddr(connectAddr) {
		// tailcat：地址就是路由，没有 relay 的注册/心跳/路由三件套。
		// 执行端列表改读配置里的 hosts: 地址簿（--host NAME 选一台）。
		viewer, viewerErr := newTailcatViewer(&cfg, connectAddr, opts)
		if viewerErr != nil {
			showFatal(locale.Tr("dialog.config.title"), viewerErr.Error())
			return
		}
		defer viewer.Close()
		if opts.relayToken == "" && opts.host == "" {
			log.Printf("展示端：没有给 --token —— 执行端若启动时带了 --token，这里必须给同一个" +
				"（否则隧道通了也会被拒绝，界面上只看到空会话列表）")
		}
		// 口令取"这台执行端的"（地址簿里的优先于 --token）：握手有两条路径
		// 会各自发一次 hello（我们的 Dial 一次、connManager 重连时一次），
		// 两边用的必须是同一个。
		remote, remoteErr := host.NewRemoteDeferredToken(viewer.Dial, post, viewer.Token())
		if remoteErr != nil {
			showFatal(locale.Tr("dialog.config.title"), remoteErr.Error())
			return
		}
		viewer.remote = remote
		tcViewer = viewer
		remoteHost = remote
		// 只有一台时不给界面列表：多一个“选择执行端”入口反而使人奇怪。
		if viewer.hasBook() {
			executors = viewer
		}
	} else if connectAddr != "" {
		// 一条连接、一次握手分辨执行端/relay；直连时没有额外探测超时。
		// 自动选中的执行端**固定下来**：重连只连它，绝不悄悄换成另一台机器。
		pinned := &pinnedHost{hostID: opts.route}
		// 局域网候选地址：首次连接后从 relay 拿到，重连时复用。
		//
		// 用变量而不是每次重查：重连是高频路径（网络抖动时会连着触发），
		// 每次都问 relay 反而增加延迟。地址变化由执行端定时上报 + 下次
		// 首连刷新覆盖。
		// 局域网候选地址：每次重连都重新拉一次。
		//
		// 为什么不缓存：执行端重启后监听端口会变（`--listen :0` 随机分配），
		// 缓存的地址会指向一个没人监听的端口 —— 每次直连都要等超时才回退，
		// 比不直连还慢。而拉一次列表只是问 relay 要个小 JSON，开销可以忽略。
		var lanList []relay.Executor
		var lanMu sync.Mutex
		dial := func() (wire.Conn, error) {
			pinned.Lock()
			target := pinned.hostID
			pinned.Unlock()
			if target == "" {
				return nil, errNoExecutorChosen
			}
			// 刷新候选地址（失败就用上次的，不阻断连接）
			if fetched, fetchErr := relay.ListExecutorsToken(connectAddr, opts.relayToken); fetchErr == nil && len(fetched) > 0 {
				lanMu.Lock()
				lanList = fetched
				lanMu.Unlock()
			}
			lanMu.Lock()
			list := lanList
			lanMu.Unlock()

			conn, chosen, dialErr := openViewer(connectAddr, target, opts.relayToken, "", list)
			if dialErr == nil && chosen != "" {
				pinned.Lock()
				pinned.hostID = chosen
				pinned.Unlock()
			}
			return conn, dialErr
		}
		// **连一次探测**，但只为两件事：
		//   - 需要用户选执行端（relay 上有多台）时弹选择列表
		//   - 连接参数有硬错误（没开 TLS、口令错、网络不通）时尽早报错
		//
		// **不用这条连接当最终连接**：连接要在界面就绪后重新建立。
		// 原因见下面的注释 —— 指纹确认需要界面，而界面还没建。
		probeConn, chosen, openList, openErr := relay.OpenViewerTokenList(connectAddr, pinned.hostID, opts.relayToken)
		if probeConn != nil {
			_ = probeConn.Close()
		}
		lanList = openList

		var needsChoice *relay.NeedsChoice
		switch {
		case openErr != nil && !errors.As(openErr, &needsChoice) && !errors.Is(openErr, peerverify.ErrNotReady):
			// 真失败（网络不通、口令错、没开 TLS 被严格隔离拒掉）：
			// 这会儿报错比等到界面上更清楚。
			showFatal(locale.Tr("dialog.config.title"), openErr.Error())
			return
		}

		// **统一走 deferred**：现在不连接，只把拨号函数交给 Remote。
		//
		// 这是本次修正的核心。之前是"先连接、再建界面"，于是连接时如果
		// 需要对端指纹确认，弹窗无处可弹 —— 表现为"直连失败，回退 relay"
		// 或者干脆报"用户拒绝了证书"（用户什么都没点）。
		//
		// 正确顺序是：**先准备界面，界面就绪后再发起连接**。deferred
		// Remote 正好支持这个：构造时不连接，界面起来后调 RetryNow()
		// 才真正拨号，那时指纹弹窗能正常出现。
		remote, remoteErr := host.NewRemoteDeferredToken(dial, post, opts.relayToken)
		if remoteErr != nil {
			showFatal(locale.Tr("dialog.config.title"), remoteErr.Error())
			return
		}
		remoteHost = remote
		source := &relayExecutors{addr: connectAddr, current: pinned, token: opts.relayToken}
		source.remote = remote
		executors = source
		if chosen != "" {
			pinned.Lock()
			pinned.hostID = chosen
			pinned.Unlock()
		}
		_ = needsChoice // 选择列表由界面从 executors 拉（见 relayExecutors）
	}

	runtime := &appRuntime{
		registry: registry,
		provider: provider,
	}

	// 执行端配置只组装一次：UI 模式与 headless 模式共用 executorConfig，
	// 界面侧不再手写一遍字段映射（漏一个字段 = 某个工具静默消失）。
	local := executorConfig(&cfg, runtime, selection, catalog, blobs, post, opts.relayToken, opts.name)

	app := uiapp.NewApp(runtime, uiapp.Options{
		Host:      remoteHost,
		Executors: executors,
		// 展示端模式（Host 非空）下执行端在对面，配置也在对面，不用 LocalConfig；
		// 单机模式直接用这份组装好的配置。
		LocalConfig: localConfigFor(remoteHost, local),
		Language:    lang,
		// 侧栏底部标出连接方式（直连=网线图标，经 relay=云图标）。
		//
		// 只在展示端模式下有意义（单机模式没有"连接方式"这回事），
		// 所以 remoteHost 为空时返回空串 —— 界面据此不显示标记。
		LinkMode: func() string {
			if remoteHost == nil {
				return ""
			}
			switch currentLinkMode() {
			case LinkDirect:
				return "direct"
			case LinkRelay:
				return "relay"
			case LinkTailcat:
				// 直连 / 中转分开显示：两者体感差别很大，别只写"经 tailcat"。
				if kind, _ := tailcatPathKind.Load().(string); kind != "" {
					return "tailcat-" + kind
				}
				return "tailcat"
			}
			return ""
		},
		// --token 同时用于"直连执行端的认证"与"注册 relay 的认证"。
		// 两个场景用同一个口令更方便（用户只记一个），语义上也一致：
		// 都是"能出示口令的人可以操作这个执行端"。
		Token:          opts.relayToken,
		PasteImages:    pasteImages,
		PickImageFiles: pickImageFiles,
		PickDirectory:  pickDirectory,
		Blobs:          blobs,
		Title:          locale.Tr("session.new"),
		Providers:      providerChoices(registry),
		Catalog:        catalog,
		// 界面偏好（正文宽度等）是**本机**的：存系统应用配置目录，
		// 不写执行端的 data_dir（远程模式下展示端也要有自己的偏好）。
		UIStatePath: uistate.Path(),
		// Window.Update 在 mygo 里等于「postMain + contentChanged」：
		// 回调在主线程执行，随后请求重建内容（流式 token 走这里）。
		Post: post,
	})

	var stopListener func()
	// 实际监听端口（--listen 不带地址时是 :0，必须从 listener 反查出来再上报）
	listenPort := 0
	// 执行端**自己**的证书指纹：直连时展示端校验的是它（不是 relay 的）。
	// 两者是不同的自签名证书，用 relay 的指纹去连执行端必然握手失败。
	listenFingerprint := ""
	// **监听只在用户显式给了 --listen 时才开**（不做"自动开启"）：
	// 监听端口等于对外暴露一个入口，这种事不该在用户没要求时发生。
	//
	// 想让手机在同一 WiFi 下直连时，用：
	//   simple-agent --relay HOST:PORT --token … --listen
	// （不带地址 = 随机端口，会经 relay 上报给展示端）
	// tailcat 与 --listen 是**两条独立入口**，可以同时开：
	//   --listen     局域网直连（同一 WiFi 最快，不依赖外网）
	//   --tailcat     跨网（不要公网 relay，通常 P2P，打不通走 DERP）
	// 两者端口互不影响（一个是本机 TCP，一个是 netstack 里的端口）。
	if opts.tailcat {
		// tailcat 链路本身就是 WireGuard：既加密也认证对端（地址里带预共享密钥），
		// 所以这条路径上**不装** TLS 信任体系与 viewerGate —— 再套一层 TLS 只是
		// 重复加密 + 多维护一套证书。认证靠「地址 + --token（+ 可选 --tc-allow）」两道锁。
		local, isLocal := app.Host().(*host.Local)
		if !isLocal {
			showFatal(locale.Tr("dialog.config.title"), "当前进程不是执行端，无法启动 tailcat")
			return
		}
		stop, endpoint, err := startTailcatListener(&cfg, local, post, opts)
		if err != nil {
			showFatal(locale.Tr("dialog.config.title"), err.Error())
			return
		}
		log.Printf("tailcat：展示端用 --connect %s 连接（手机上把这段地址填进连接框）", endpoint)
		// 地址要用户抄到另一台设备上，光在日志里（GUI 模式根本看不到控制台）
		// 等于没有。这里同时在会话里留一条显示型提示。
		app.NotifyDisplay(locale.Tr("notice.tailcatAddress", endpoint,
			filepath.Join(cfg.DataDir, "tailcat", "address.txt")))
		stopListener = stop
		defer stopListener()
	}
	if listenAddr != "" {
		// **先装信任体系再监听**：监听一开就可能有人连进来，
		// 那时 trustStore / viewerGate 必须已就绪，否则未信任的连接会被
		// 直接放行（admitViewer 里 nil 检查的分支）。
		//
		// 信任列表落在数据目录（与 relay.json 同级）：它是本机的
		// "认识谁"的记忆，换机器就该重新确认。
		store, trustErr := trust.Open(trust.DefaultPath(cfg.DataDir))
		if trustErr != nil {
			log.Printf("信任列表读取失败（将重新询问所有对端）：%v", trustErr)
		}
		// 清掉早期按地址记录的条目（同指纹、不同端口堆了好几条，
		// 而且按地址查永远命中不了 —— 结果就是每次重启都重新问一遍）。
		//
		// 两个角色都要清：
		//   - viewer：执行端验 viewer，现在按指纹记
		//   - executor：viewer 验执行端，现在按 IP 记（端口可变）
		_ = store.CleanupLegacy(trust.RoleViewer)
		_ = store.CleanupLegacy(trust.RoleExecutor)
		// 审批队列由上面创建（进程级），这里接线即可。
		// 不再需要"通知界面弹窗"的回调：队列变化会经 host 的广播通道
		// 发给所有端（执行端本地 + 每个已连接的展示端）。
		setupViewerTrust(store, approvals)

		stop, port, fingerprint, err := startListener(listenAddr, app, post)
		if err != nil {
			showFatal(locale.Tr("dialog.config.title"), err.Error())
			return
		}
		stopListener = stop
		listenPort = port
		listenFingerprint = fingerprint
		defer stopListener()
	}

	// **viewer 侧的指纹确认界面**：连对端时如果有未确认的证书，
	// TLS 握手会阻塞在 peerGate 上等用户决定（见 tls.go）。
	//
	// 这里才装通知回调：app 刚创建好，之前 setupTLS 时还拿不到它。
	if peerGate != nil {
		peerGate.Notify = func() { app.RequestRedraw() }
		app.SetPeerConfirmer(gateAdapter{gate: peerGate})
	}
	// **标记界面就绪**：从这一刻起，未确认的指纹才会真的弹窗
	// （在此之前 Gate.Ask 返回 ErrNotReady，让调用方稍后重试）。
	uiReady.Store(true)

	// tailcat：**握手被拒**要弹一次错误（口令不对、地址簿里 token 过期）。
	//
	// 隧道本身是通的，所以界面只会显示"正在重试"；不把原因说出来，用户
	// 看到的现象就是"连上了但没有会话列表"——完全猜不到是口令问题。
	if tcViewer != nil {
		if remote, ok := remoteHost.(*host.Remote); ok && remote != nil {
			go pollTailcatPath(tcViewer, remote, &tailcatPathKind)
		}
		tcViewer.SetOnRejected(func(err error) {
			mygo.App.WhenReady(func() {
				_, _ = mygo.Dialog.Message(mygo.MessageOptions{
					Type:    mygo.MessageError,
					Title:   locale.Tr("dialog.connect.title"),
					Message: locale.Tr("notice.tailcatRejected", err.Error()),
				})
			})
		})
	}

	// **界面已经准备好，现在才真正发起连接**。
	//
	// 这是本次修正的核心：以前是"先连接、再建界面"，连接时若需要对端
	// 指纹确认，弹窗无处可弹 —— 表现为"直连失败，回退 relay"，或者
	// 报"用户拒绝了证书"（用户什么都没点）。
	//
	// 现在 Remote 是 deferred 构造的（不连接），到这里才 RetryNow()。
	// 不依赖 peerGate 是否存在：即使没开 --tls，deferred remote 也需要
	// 这一次拨号才能连上。
	//
	// **必须放后台**：RetryNow 内部会同步拨号，而拨号可能要等用户确认
	// 指纹（最长到用户点为止）。在界面线程里做会把窗口冻住。
	if remote, ok := remoteHost.(*host.Remote); ok && remote != nil {
		go remote.RetryNow()
	}

	// 执行端注册到 relay（有界面也可以）：断线自动重连并重新注册。
	// tailcat 模式下不注册：地址本身就是路由，不需要中间人。
	stopRelay := make(chan struct{})
	if opts.relay != "" && !opts.tailcat {
		if local, ok := app.Host().(*host.Local); ok {
			// 局域网候选地址（relay 只当地址簿，展示端连上后仍要过
			// 同一套 token + TLS 指纹校验）。
			//
			// 用 RunExecutorRefresh 而不是 RunExecutor：地址会变
			// （换 WiFi、DHCP 续约），重连时和在线期间都要能更新，
			// 否则展示端会一直去连过期地址。
			initial := relay.Executor{
				HostID: hostID(opts.name), Token: opts.relayToken,
				LANAddrs: lan.Addresses(listenPort, listenFingerprint),
			}
			refresh := func(base relay.Executor) relay.Executor {
				base.LANAddrs = lan.Addresses(listenPort, listenFingerprint)
				return base
			}
			go relay.RunExecutorRefresh(opts.relay, initial, stopRelay,
				func(conn wire.Conn) {
					_ = host.Serve(conn, local, post)
				}, nil, refresh)
			defer close(stopRelay)
		}
	}

	// 配置里的 language 值无法识别：给一条显示型提示（不落盘），说明已跟随系统。
	if !langRecognized {
		app.NotifyDisplay(locale.Tr("notice.unknownLanguage", cfg.Language))
	}

	// 第二个实例被拦下时：把窗口拉到前台，并在当前会话里留一条提示。
	mygo.App.OnSecondInstance(func(_ []string, _ string) {
		app.NotifyDisplay(locale.Tr("app.switched"))
		app.RequestRedraw()
		if window != nil {
			window.Show()
			window.Focus()
		}
	})

	mygo.App.WhenReady(func() {
		window = mygo.NewWindow(mygo.WindowOptions{
			Title:   "simple-agent",
			Width:   1180,
			Height:  760,
			Content: ui.View(app.View),
		})
		// 窗口就绪：投递之前排队的回调
		queued := pending
		pending = nil
		for _, f := range queued {
			window.Update(f)
		}
	})

	sessionErr := app.StartupError()
	if err := mygo.App.Run(); err != nil {
		log.Fatal(err)
	}
	app.Close()
	if sessionErr != "" {
		log.Print(locale.Tr("startup.problem", sessionErr))
	}
}

// notifyLocked 提示数据目录已被占用后退出。
func notifyLocked(err error) {
	log.Printf("无法打开数据目录：%v", err)
	mygo.App.WhenReady(func() {
		_, _ = mygo.Dialog.Message(mygo.MessageOptions{
			Type:    mygo.MessageWarning,
			Title:   "simple-agent",
			Message: locale.Tr("dialog.locked.message"),
			Detail:  err.Error(),
		})
		mygo.App.Exit(0)
	})
	_ = mygo.App.Run()
}

// notifyAlreadyRunning 提示「已有实例在运行」后退出。
//
// 用对话框而不是日志：发布版没有控制台，日志没人看得见。
// 对话框必须在事件循环起来之后才能用（mygo 的对话框走主线程），
// 所以走 WhenReady + Run，弹出后立即退出。
func notifyAlreadyRunning() {
	mygo.App.WhenReady(func() {
		_, _ = mygo.Dialog.Message(mygo.MessageOptions{
			Type:    mygo.MessageInfo,
			Title:   "simple-agent",
			Message: locale.Tr("dialog.running.title"),
			Detail:  locale.Tr("dialog.running.message"),
		})
		mygo.App.Exit(0)
	})
	if err := mygo.App.Run(); err != nil {
		log.Printf("提示窗口未能显示：%v", err)
	}
}

// showFatal 报告致命错误并退出。
//
// 配置错误发生在事件循环之前，对话框还不能用（mygo 要求 WhenReady 之后），
// 所以这里走 WhenReady + Run，弹完就退。
func showFatal(title, text string) {
	log.Printf("%s：%s", title, text)
	mygo.App.WhenReady(func() {
		_, _ = mygo.Dialog.Message(mygo.MessageOptions{
			Type:    mygo.MessageError,
			Title:   title,
			Message: text,
		})
		mygo.App.Exit(1)
	})
	_ = mygo.App.Run()
}

// pollTailcatPath 每 10 秒问一次 tailcat"现在走直连还是中转"，结果缓存起来给界面。
//
// 为什么轮询而不是等事件：tailcat 没有"路径变了"的回调，而它会在有流量之后
// 把 DERP 升级成直连 —— 不主动问就永远显示刚连上那一刻的状态。
// 每次探测只是一个 UDP 往返，代价可以忽略；它顺带还会促成升级。
func pollTailcatPath(viewer *tailcatViewer, remote *host.Remote, store *atomic.Value) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for range ticker.C {
		if remote == nil || !remote.Connected() {
			continue
		}
		path, err := viewer.Path()
		if err != nil {
			continue
		}
		if path.Kind != "" {
			store.Store(path.Kind)
		}
	}
}

// errNoExecutorChosen 表示还没选执行端（界面在选择列表里）。
var errNoExecutorChosen = errors.New("尚未选择执行端")

// pinnedHost 是"当前选中的执行端"（dial 闭包与界面共享，加锁访问）。
type pinnedHost struct {
	sync.Mutex
	hostID string
}

// appRuntime 把 providers 与 tools 接到 uiapp.Runtime 上。
type appRuntime struct {
	registry *providers.Registry
	provider providers.Provider
	// toolOptions 是**执行**这一侧的工具开关。
	//
	// 必须与 driver 拿到的那份（host.Config → driverOptionsFor 里的 BuiltinWith）
	// 完全一致，否则就会"清单里有、执行时说未知工具"——web_search 正是这样翻的车：
	// RunTools 自己另拼了一遍 Options，漏了 Searcher。现在两个入口都从
	// executorConfig 里取同一份 toolOptions，见 executorConfig。
	toolOptions tools.Options
}

// OpenStream 发起一次流式请求。
func (r *appRuntime) OpenStream(ctx context.Context, sel providers.Selection, req providers.ChatRequest) (<-chan providers.Event, error) {
	provider := r.provider
	if sel.ProviderID != provider.Config().ID {
		built, err := r.registry.Build(sel)
		if err != nil {
			return nil, err
		}
		provider = built
	}
	return provider.Stream(ctx, req)
}

// RunTools 执行工具调用。
//
// 用 r.toolOptions 构造工具表，**不要在这里临时拼**：它必须和 driver 那份同源。
//
// 角色是**按会话**的（子会话没有 new_session / subagent_list），拼不进全局
// toolOptions，所以从上下文里取：宿主挂工具时已经把它写进 tc。
// 漏掉这一步的表现是"模型看到 subagent_notify_parent，调用却报未知工具"
// —— 真实踩过（子会话自检时发现的）。
func (r *appRuntime) RunTools(ctx context.Context, tc *tools.ToolContext, calls []tools.Call) []tools.ToolOutcome {
	options := r.toolOptions
	options.Role = tc.RoleOf()
	return tools.ExecuteAll(ctx, tools.BuiltinWith(options), tc, calls)
}

// windowFor 返回某模型配置的上下文窗口（0 表示未知，driver 会按 32k 处理）。
func windowFor(registry *providers.Registry, sel providers.Selection) int {
	if registry == nil {
		return 0
	}
	entry, ok := registry.Get(sel.ProviderID)
	if !ok {
		return 0
	}
	return entry.Config.ContextWindow(sel.Model)
}

// maxOutputFor 返回某模型配置的最大输出 token 数（0 表示不限制）。
func maxOutputFor(registry *providers.Registry, sel providers.Selection) int {
	if registry == nil {
		return 0
	}
	entry, ok := registry.Get(sel.ProviderID)
	if !ok {
		return 0
	}
	return entry.Config.MaxOutputOf(sel.Model)
}

// costFor 返回某模型的价格（未配置 = 零值 = 不显示花费）。
func costFor(registry *providers.Registry, sel providers.Selection) providers.ModelCost {
	if registry == nil {
		return providers.ModelCost{}
	}
	entry, ok := registry.Get(sel.ProviderID)
	if !ok {
		return providers.ModelCost{}
	}
	if model, found := entry.Config.Model(sel.Model); found {
		return model.Cost
	}
	return providers.ModelCost{}
}

// protocolFor 返回这家 provider 的协议族（openai-compatible / anthropic）。
//
// 用途见 host.Config.ProtocolFor：缓存命中率的分母在两家协议下不同，
// 这个口径要跟着 selection.changed 落盘，重放旧会话才判得准。
//
// 查不到时返回空串 = 未知，调用方（driver）会退回按数字推断。
func protocolFor(registry *providers.Registry, sel providers.Selection) providers.Kind {
	if registry == nil {
		return ""
	}
	entry, ok := registry.Get(sel.ProviderID)
	if !ok {
		return ""
	}
	return entry.Config.Kind
}

// visionFor 返回某模型是否支持图片（未配置 = 不支持）。
func visionFor(registry *providers.Registry, sel providers.Selection) bool {
	if registry == nil {
		return false
	}
	entry, ok := registry.Get(sel.ProviderID)
	if !ok {
		return false
	}
	return entry.Config.SupportsVision(sel.Model)
}

// effortFor 返回某模型配置的默认思考档位（"" 表示沿用服务端默认）。
//
// 配置里写 reasoning_effort: off 时，registry 已经把这个键从请求参数里去掉，
// 这里返回 "off" 让界面显示「关闭」。
func effortFor(registry *providers.Registry, sel providers.Selection) string {
	if registry == nil {
		return ""
	}
	entry, ok := registry.Get(sel.ProviderID)
	if !ok {
		return ""
	}
	efforts := entry.Config.Efforts(sel.Model)
	if len(efforts) == 0 {
		return ""
	}
	if effort, ok := entry.Config.ModelExtra(sel.Model)["reasoning_effort"].(string); ok {
		return effort
	}
	for _, effort := range efforts {
		if effort != "off" { // 优先选第一个非「关闭」档位
			return effort
		}
	}
	return efforts[0]
}

// localConfigFor 在单机模式下返回执行端配置；展示端模式（Host 非空）返回 nil——
// 那时执行端在对面，配置也在对面，uiapp 不该自己再造一个 Local。
func localConfigFor(injected host.Host, local host.Config) *host.Config {
	if injected != nil {
		return nil
	}
	return &local
}

// systemPrompt 组合系统提示。
//
// 结构（参照 FreeHand 的 `prompt.md`，它整份只有 7 行、约 200 词）：
//
//   - **运行时描述**：框架做什么、不做什么。**不写工作流、不写"先做什么再
//     做什么"** —— 主流 harness 把这些塞进提示词，对强模型是拐杖变笼子；
//   - **少量硬约束**：语言、路径约定、危险操作要问。这些不是"策略"，是
//     宿主环境的事实与安全边界，模型无从自行推断（FreeHand 跑在一次性容器
//     里所以不需要，我们跑在用户自己的机器上，必须有）；
//   - **工具指导**：从实际注册的工具里取（`tools.GuidanceSection`），所以工具
//     被关掉时对应段落自动消失；
//   - 用户自己追加的 `system_prompt` 放在最后。
//
// 工具指导用英文：这些句子直接取自上游的原文，保持逐字一致便于对照。
func systemPrompt(cfg config.Config) string {
	// 正文**逐字对齐** FreeHand 的 prompt.md（microsoft/FreeHand，7 行约 200 词）。
	//
	// 为什么照抄而不"改写成中文"：那份提示词的每一句都在做减法 ——
	// 不写工作流、不列规则、不教模型怎么想，只陈述"你是什么、有什么工具、
	// 上下文归你管"。翻译的过程最容易不自觉地加回「应该先…」这类拐杖，
	// 而对强模型来说，拐杖就是笼子。
	//
	// transcript_path 那段**暂时不写**：它依赖"会话编辑"工具（模型直接改
	// transcript 来删/缩短/重排上下文），那批工具还没做。现在写等于承诺一个
	// 做不到的能力。等工具就位后再补。
	lines := []string{
		"You are a coding agent. You run inside a minimal framework: one loop that sends " +
			"this conversation to you, executes the tools you call, and appends their results. " +
			"Nothing else is decided for you. How you approach the task, how you use your context, " +
			"and so on are all yours to manage. We do not restrict how you complete the task; " +
			"your goal is to complete it as efficiently and accurately as possible, giving it your best effort.",
	}

	// Tool: 段落按**实际注册**的工具生成 —— 工具表变了这里跟着变，
	// 不会出现"提示词说有 read 工具、实际没有"的错位。
	options := tools.Options{
		AllowShell: cfg.AllowShell,
		WebFetch:   !cfg.DisableWebFetch,
		Searcher:   searchBackend(),
		Minimal:    cfg.MinimalTools,
	}
	if names := toolNames(tools.BuiltinWith(options)); len(names) > 0 {
		lines = append(lines, "Tool: "+strings.Join(names, ", ")+".")
	}

	// 下面几段是**我们加**的：原项目跑在一次性容器里，不需要；
	// 我们跑在用户自己的机器上，这些是宿主环境的事实与安全边界，
	// 模型无从自行推断。用英文与正文保持一致。
	if cfg.AllowShell {
		lines = append(lines,
			"You run on the user's own machine. Prefer paths relative to the session working "+
				"directory; when you must reach outside it (absolute paths are fine), say in your "+
				"reply what you accessed and why. Before running a command, state its purpose; for "+
				"destructive operations (delete, overwrite, install) get the user's consent first.")
	} else {
		lines = append(lines,
			"You run on the user's own machine. Use paths relative to the session working directory "+
				"only (outside it is not accessible). Command execution is currently unavailable: "+
				"do not call bash.")
	}
	if cfg.DisableWebFetch {
		lines = append(lines,
			"Network fetching is currently unavailable: do not call web_fetch; answer from the "+
				"user's input and local files.")
	}
	// 回合终止规则：原项目靠"不带工具调用就退出进程"隐式表达；我们是长驻会话，
	// 必须显式说清楚，否则模型说完一句话就停下来等人。
	lines = append(lines,
		"When the task is done, reply without calling a tool: that reply ends the turn, so say "+
			"what was produced and where. If the task is not done, put your next action in the "+
			"same reply as the tool call.")
	// 计量行：不说明的话，模型不知道那行数字是给它看的。
	lines = append(lines,
		"After each turn the framework appends one line with the turn number, the current "+
			"context size, tokens and cost so far, and elapsed time.")
	// 回复语言跟着用户走（提示词本身保持英文）。
	lines = append(lines, "Reply in the language the user writes in.")

	base := strings.Join(lines, "\n\n")
	if prompt := cfg.SystemPrompt; prompt != "" {
		base += "\n\n" + prompt
	}
	return base
}

// toolNames 返回注册工具的名字（按注册顺序，去重）。
//
// 提示词里的 "Tool: bash." 由它生成：**不要在这里写死工具名**，
// 否则关掉某个工具后提示词仍会宣称它存在。
func toolNames(list []*tools.ToolDef) []string {
	seen := make(map[string]bool, len(list))
	names := make([]string, 0, len(list))
	for _, tool := range list {
		if seen[tool.Name] {
			continue
		}
		seen[tool.Name] = true
		names = append(names, tool.Name)
	}
	return names
}

// providerChoices 构造界面上可选的提供商与模型（只含已配置的，外加模拟）。
//
// registry 为 nil 时返回空（headless 的单测会以 nil 构造配置，模型列表是可选信息，
// 不该让它把整条启动路径搞崩）。
func providerChoices(registry *providers.Registry) []uiapp.ProviderChoice {
	// 逻辑在 host.ProviderChoices（那里能测）：它负责"配置里配了档位就
	// 把它暴露给界面"，两个协议只是字段位置不同，不按 kind 过滤。
	choices := host.ProviderChoices(registry)
	simulated := providers.SimulatedConfig()
	choices = append(choices, uiapp.ProviderChoice{
		ProviderID: simulated.ID,
		Label:      simulated.Label,
		Models:     simulated.ModelIDs(),
	})
	return choices
}
