package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"

	"simple-agent/internal/config"
	"simple-agent/internal/tcnet"
	"simple-agent/internal/uiapp"
	"simple-agent/internal/wire"
)

// tailcatViewer 是"展示端经 tailcat 连执行端"的那条路径，同时也充当界面的
// 执行端列表（地址簿）实现。
//
// # 它取代了 relay 的什么
//
// relay 之前提供两件事：注册/心跳（谁在线）和按 hostID 路由。tailcat 里
// **地址就是路由**：执行端的 `tc…` 地址由密钥决定，重启也不变，所以
// "谁在线"这个问题变成了"这个地址现在通不通"—— 界面上不再有自动发现，
// 改为读配置文件里的 `hosts:` 地址簿（`--host NAME` 选一台）。
//
// 切换执行端语义与 relay 时完全一致（DropConn → ResetForNewHost → RetryNow），
// 草稿按执行端名分开存，会话状态不会串台。
type tailcatViewer struct {
	dialer *tcnet.Dialer
	cfg    *config.Config
	// connect 是 --connect 给的原样地址（可能为空：此时只靠地址簿）。
	connect string
	// token 是 --token 给的口令（地址簿里没写 token 时用它）。
	token string

	// remote 在 main 里接上（切换执行端时要打断旧连接）。
	remote hostRemote

	mu      sync.Mutex
	current string // 当前执行端的名字；空 = 用 --connect 的临时地址
	// reported 是"已经报过的拒绝原因"（同一个原因只弹一次，避免重连时刷屏）。
	reported string

	// onRejected 在"隧道通了、但执行端拒绝握手"时回调（界面用它弹一次错误）。
	// 主流程在 app 建好之后才接上（见 main）。
	onRejected func(error)
}

// hostRemote 是本文件需要的那一小部分 *host.Remote 能力。
//
// 用接口而不是直接依赖 *host.Remote：单测里可以塞一个假的，
// 也明确说明了"切换时到底用了哪三个方法"。
type hostRemote interface {
	DropConn()
	ResetForNewHost()
	RetryNow()
	// SetToken 是必需的：connManager 在**每次（重）连**时自己发 hello，
	// 用的是它自己的 token。地址簿里每台执行端的口令可能不同，
	// 切换时不更新它就会用上一台的口令去握手（表现：切换后一直重连）。
	SetToken(token string)
}

// newTailcatViewer 创建展示端。当前执行端的选择顺序：
//  1. --host NAME（地址簿里的一台）
//  2. --connect 给的 tc 地址（临时，不进地址簿）
//  3. 地址簿里唯一的那台（"只配了一台"时不必再写 --host）
func newTailcatViewer(cfg *config.Config, connect string, opts remoteOptions) (*tailcatViewer, error) {
	v := &tailcatViewer{
		// 传 nil：tcnet 内部默认"安静"，只输出关键几行
		// （tailcat 的明细由 --net-log / SIMPLE_AGENT_TC_VERBOSE 打开）。
		dialer:  tcnet.NewDialer(nil),
		cfg:     cfg,
		connect: strings.TrimSpace(connect),
		token:   opts.relayToken,
	}
	switch {
	case opts.host != "":
		host := cfg.FindHost(opts.host)
		if host == nil {
			if len(cfg.Hosts) == 0 {
				return nil, fmt.Errorf("找不到执行端 %q：配置里还没有 hosts 地址簿（在配置文件里加一条，或用 --connect tc… 直连）", opts.host)
			}
			names := make([]string, 0, len(cfg.Hosts))
			for _, h := range cfg.Hosts {
				names = append(names, h.Name)
			}
			return nil, fmt.Errorf("找不到执行端 %q（地址簿里只有：%s）", opts.host, strings.Join(names, "、"))
		}
		v.current = host.Name
	case v.connect != "":
		if !tcnet.IsAddr(v.connect) {
			return nil, fmt.Errorf("%q 不是 tailcat 地址（应以 tc 开头；普通 host:port 请直接 --connect 走 TCP）", v.connect)
		}
	case len(cfg.Hosts) == 1:
		v.current = cfg.Hosts[0].Name
	default:
		return nil, fmt.Errorf("没有指定执行端：用 --host NAME 选一台，或 --connect tc…:7801 直连")
	}
	return v, nil
}

// Dial 连当前选中的执行端（实现 host 的拨号闭包）。
func (v *tailcatViewer) Dial() (wire.Conn, error) {
	endpoint, token, err := v.target()
	if err != nil {
		return nil, err
	}
	log.Printf("展示端：经 tailcat 连 %s", describeEndpoint(endpoint))
	raw, err := v.dialer.Dial(endpoint)
	if err != nil {
		setLinkMode(LinkUnknown)
		// 写日志：重连失败时界面只说"正在重试"，具体原因（地址过期、
		// 对端不在线、没有外网）只能从这里看到。
		log.Printf("展示端：tailcat 连接失败：%v", err)
		return nil, err
	}
	conn, err := handshakeViewer(raw, token)
	if err != nil {
		setLinkMode(LinkUnknown)
		log.Printf("展示端：tailcat 握手失败：%v", err)
		var rejected *handshakeRejected
		if errors.As(err, &rejected) {
			v.reportRejected(rejected)
		}
		return nil, err
	}
	v.mu.Lock()
	v.reported = ""
	v.mu.Unlock()
	setLinkMode(LinkTailcat)
	return conn, nil
}

// SetOnRejected 接上"握手被拒"的回调（同一个原因只回调一次）。
func (v *tailcatViewer) SetOnRejected(fn func(error)) {
	v.mu.Lock()
	v.onRejected = fn
	v.mu.Unlock()
}

func (v *tailcatViewer) reportRejected(err error) {
	v.mu.Lock()
	text := err.Error()
	if v.reported == text || v.onRejected == nil {
		v.mu.Unlock()
		return
	}
	v.reported = text
	fn := v.onRejected
	v.mu.Unlock()
	fn(err)
}

// Path 问一次"现在走的是打洞直连还是经 DERP 中转"（会发包，别在界面线程调）。
func (v *tailcatViewer) Path() (tcnet.Path, error) {
	endpoint, _, err := v.target()
	if err != nil {
		return tcnet.Path{}, err
	}
	return v.dialer.Path(endpoint)
}

// Token 返回当前选中执行端的口令（地址簿优先，其次命令行的 --token）。
//
// 给 NewRemoteDeferredToken / SetToken 用：握手是 connManager 发的，
// 它必须拿到同一份口令，否则我们这边握手成功、它那条 hello 却被拒。
func (v *tailcatViewer) Token() string {
	_, token, err := v.target()
	if err != nil {
		return v.token
	}
	return token
}

// target 解析出要连的 (地址, 口令)。
func (v *tailcatViewer) target() (endpoint, token string, err error) {
	v.mu.Lock()
	name := v.current
	v.mu.Unlock()
	if name == "" {
		endpoint, err = tcnet.Endpoint(v.connect)
		return endpoint, v.token, err
	}
	host := v.cfg.FindHost(name)
	if host == nil {
		return "", "", fmt.Errorf("地址簿里没有 %q 了（配置文件改过？）", name)
	}
	endpoint, err = tcnet.Endpoint(host.Endpoint())
	if err != nil {
		return "", "", fmt.Errorf("地址簿里的 %q 地址不对：%w", name, err)
	}
	token = host.Token
	if token == "" {
		// 地址簿没写口令时退回 --token：只手写一台执行端时不用两处都填。
		token = v.token
	}
	return endpoint, token, nil
}

// describeEndpoint 把地址截短，日志里不至于刷满一行。
func describeEndpoint(endpoint string) string {
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil {
		return endpoint
	}
	short := host
	if len(short) > 16 {
		short = short[:8] + "…" + short[len(short)-4:]
	}
	return short + ":" + port
}

// Executors 列出地址簿里的执行端（实现 uiapp.ExecutorSource）。
//
// Online 恒为 true：tailcat 没有注册中心，"在不在线"只能靠实际拨一次。
// 在这里逐台探活会把界面拖住（每次探活都要建隧道），所以列表只负责
// "有哪些"，通不通由选它之后的连接结果说话 —— 连不上时界面会报错。
func (v *tailcatViewer) Executors() ([]uiapp.ExecutorRef, error) {
	refs := make([]uiapp.ExecutorRef, 0, len(v.cfg.Hosts))
	for _, host := range v.cfg.Hosts {
		refs = append(refs, uiapp.ExecutorRef{
			HostID: host.Name, Name: host.Name, Online: true,
		})
	}
	return refs, nil
}

// Current 返回当前执行端的名字（实现 uiapp.ExecutorSource）。
func (v *tailcatViewer) Current() string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.current
}

// Switch 切到地址簿里的另一台（实现 uiapp.ExecutorSource）。
func (v *tailcatViewer) Switch(name string) error {
	if v.cfg.FindHost(name) == nil {
		return fmt.Errorf("地址簿里没有 %q", name)
	}
	v.mu.Lock()
	v.current = name
	v.mu.Unlock()
	if v.remote == nil {
		return nil
	}
	// 口令要在断开之前换掉：重连时 connManager 自己发的那条 hello 用它。
	v.remote.SetToken(v.Token())
	// 顺序与 relay 那边一致：先断旧连接 → 清旧主机的状态 → 再重连。
	// 否则旧机器排队中的流会把内容画到新机器的会话上。
	v.remote.DropConn()
	v.remote.ResetForNewHost()
	v.remote.RetryNow()
	return nil
}

// hasBook 报告是否值得给界面一个执行端列表（只有一台时没必要）。
func (v *tailcatViewer) hasBook() bool {
	return len(v.cfg.Hosts) > 1
}

// Close 关掉所有隧道。
func (v *tailcatViewer) Close() { v.dialer.Close() }
