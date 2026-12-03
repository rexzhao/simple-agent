// Package tcnet 把 tailcat 接成本项目的第三套传输层（直连 / relay 之外的）。
//
// # tailcat 是什么
//
// tailcat 是 Tailscale 官方把自家的**数据面**（magicsock + 用户态 WireGuard +
// gVisor netstack）单独拆出来的库：没有账号、没有控制面、不改路由表、不要 root。
// 执行端启动后打印一个 "tc…" 开头的地址（CBOR 里装着 WireGuard 公钥、预共享密钥
// 和 DERP 区域），展示端拿这个地址就能拨。双方先经 DERP 打洞，成功就升级成
// P2P UDP 直连，失败就一直走 DERP。
//
// # 为什么要它
//
// `internal/lan` 的注释里已经写清楚了：本机实测是对称型 NAT，自己实现打洞必然
// 失败，所以跨网只能靠 relay 中转 —— 而 relay 是一台要自己维护的公网服务器。
// tailcat 正好补上这块：执行端只出站（UDP + 443），不开放任何入站端口，
// 跨网直连通常能打通，打不通还有公共 DERP 兜底，且**不需要再维护 relay**。
//
// # 它不是什么
//
//   - **不是"没有中转"**：DERP 依然存在（公共的、限速、无 SLA，或者自建 derper），
//     只是不再由本项目维护。
//   - **不能离线用**：首次建链要经 DERP 交换引导消息，纯内网/断网环境仍然要靠
//     `internal/lan` 的局域网直连。两条路径并存，不互相替代。
//
// # 加密与身份
//
// tailcat 链路本身是 WireGuard（带预共享密钥），已经做到双向认证 + 加密。
// 因此 tailcat 链路里**不再套 TLS**（那只是重复加密），展示端身份改用
// WireGuard 的 node key（`Server.PeerKey`），口令认证沿用既有的 hello/token。
// 直连与 relay 两条路径的 TLS + 指纹体系完全不变。
package tcnet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tailscale/tailcat"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/tailcfg"
	"tailscale.com/types/key"
)

// verbose 控制 tailcat **自身**的调试输出（DERP、magicsock、wireguard 明细）。
//
// 默认关闭：一次连接会打几十到上百行，手机上直接冲进 logcat、桌面上把
// 应用日志冲掉，真正有用的几行（地址、谁接入了、为什么失败）反而找不到。
// 排查连接问题时用 --net-log（桌面）或 SIMPLE_AGENT_TC_VERBOSE=1 打开。
var verbose atomic.Bool

func init() {
	if v := os.Getenv("SIMPLE_AGENT_TC_VERBOSE"); v != "" && v != "0" && v != "false" {
		verbose.Store(true)
	}
}

// SetVerbose 打开/关闭 tailcat 自身的调试输出。
func SetVerbose(on bool) { verbose.Store(on) }

// Logf 是给 tailcat 用的日志函数：非 verbose 时丢弃。
func Logf(format string, args ...any) {
	if verbose.Load() {
		log.Printf("tailcat："+format, args...)
	}
}

// DefaultPort 是 tailcat 隧道内执行端的默认端口。
//
// 隧道内的端口由执行端自己在 netstack 里分配，没有端口冲突的问题，所以固定
// 一个默认值（6801 之类）比其他端口更容易记 —— 展示端不写端口就用它。
const DefaultPort = 7801

const (
	// addrMinLen 是"看起来像 tailcat 地址"的最短长度。
	//
	// 不写 PSK 的旧式地址很短，但本项目只认新版（带 disco key + PSK）的地址，
	// 长度都在 80 以上。留 40 的余量，同时远大于任何主机名，避免把普通域名
	// 误判成 tailcat 地址。
	addrMinLen = 40

	// startTimeout 是执行端启动的上限（要拉 DERP 地图、测区域延迟、连 DERP）。
	startTimeout = 45 * time.Second

	// dialTimeout 是展示端一次拨号的上限。
	//
	// 比 TCP 直连宽松得多：这里包含拉 DERP 地图（首次）、连 DERP、打洞。
	// 打洞失败也不会报错（退回 DERP 继续），所以这个超时基本只在"执行端不在线"
	// 或"完全没网"时才会触发。
	dialTimeout = 45 * time.Second

	// pingTimeout 是探活的超时（比拨号短：界面上不能等 45 秒）。
	pingTimeout = 6 * time.Second
)

// IsAddr 报告 raw 是否是 tailcat 地址（可带 ":端口"）。
//
// 判定只做形态检查（前缀 + 字符集 + 长度），不解析 CBOR —— 解析交给 tailcat，
// 这里只用来在命令行上区分"tailcat 地址"还是"host:port"。
func IsAddr(raw string) bool {
	return looksLikeAddr(hostOf(raw))
}

// hostOf 取 raw 里的主机部分（"tc…:7801" → "tc…"；"tc…" → "tc…"）。
func hostOf(raw string) string {
	if host, _, err := net.SplitHostPort(raw); err == nil {
		return host
	}
	// 没写端口时 SplitHostPort 会报错（"missing port in address"），
	// 但也可能是 IPv6 字面量之类，那种一定不是 tailcat 地址。
	return raw
}

func looksLikeAddr(host string) bool {
	if len(host) < addrMinLen || !strings.HasPrefix(host, "tc") {
		return false
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// Endpoint 把用户输入的 tailcat 地址规范成 "tc…:端口"。
func Endpoint(raw string) (string, error) {
	host, port := hostOf(raw), ""
	if h, p, err := net.SplitHostPort(raw); err == nil {
		host, port = h, p
	}
	if !looksLikeAddr(host) {
		return "", fmt.Errorf("%q 不是 tailcat 地址（应以 tc 开头，可用 `simple-agent host-books` 查看已保存的地址）", raw)
	}
	if port == "" {
		port = strconv.Itoa(DefaultPort)
	}
	if n, err := strconv.Atoi(port); err != nil || n <= 0 || n > 65535 {
		return "", fmt.Errorf("端口 %q 不合法", port)
	}
	return net.JoinHostPort(host, port), nil
}

// SplitEndpoint 拆 "tc…:端口" → (地址, 端口)。
func SplitEndpoint(endpoint string) (addr string, port int, err error) {
	normalized, err := Endpoint(endpoint)
	if err != nil {
		return "", 0, err
	}
	host, portStr, err := net.SplitHostPort(normalized)
	if err != nil {
		return "", 0, err
	}
	port, err = strconv.Atoi(portStr)
	if err != nil {
		return "", 0, err
	}
	return host, port, nil
}

// ---------------------------------------------------------------------------
// 执行端
// ---------------------------------------------------------------------------

// ServerOptions 是执行端的启动参数。
type ServerOptions struct {
	// Dir 是密钥目录（一般是 <data_dir>/tailcat）。为空表示不持久化：
	// 每次启动生成新密钥，地址也就每次都不一样。
	//
	// **持久化很重要**：地址稳定才谈得上"记下执行端地址就行"。
	Dir string
	// Name 是密钥名（默认 "default"）。同一个目录下可以存多把。
	Name string
	// Logf 是 tailcat 自身的调试日志（连接、打洞、DERP 细节）。
	// 为空则用 log.Printf。
	Logf func(format string, args ...any)
	// Allow 是允许接入的展示端 node key 列表（"nodekey:…"）。
	//
	// 为空 = 允许任何知道地址的人（地址本身就是一个秘密凭据，再加上既有的
	// 口令认证）。填了之后只有列出的展示端能接入 —— 想收紧时的第一道锁。
	Allow []string
}

// Server 是执行端的 tailcat 监听器。
type Server struct {
	inner *tailcat.Server
	addr  string

	mu       sync.Mutex
	listener net.Listener
	closed   bool
}

// StartServer 启动 tailcat（首次启动会拉一次 DERP 地图、挑最近的区域）。
func StartServer(opts ServerOptions) (*Server, error) {
	logf := opts.Logf
	if logf == nil {
		// 默认安静：tailcat 的明细只在 SetVerbose(true) 时才输出
		logf = Logf
	}
	dir, name := opts.Dir, opts.Name
	if name == "" {
		name = "default"
	}

	priv, err := loadOrCreateKey(dir, name)
	if err != nil {
		return nil, err
	}

	inner := &tailcat.Server{
		Key:          priv.Private,
		PresharedKey: priv.Public.PresharedKey,
		Logf:         logf,
	}
	if len(priv.Public.Region) > 0 {
		// 自包含地址：直接用存下来的区域，不再探测（地址才稳定）
		inner.Region = normalizeRegion(priv.Public.Region[0])
	} else if priv.Public.RegionID > 0 {
		inner.RegionID = priv.Public.RegionID
	}
	if len(opts.Allow) > 0 {
		var set tailcat.KeySet
		for _, raw := range opts.Allow {
			var k key.NodePublic
			if err := k.UnmarshalText([]byte(strings.TrimSpace(raw))); err != nil {
				return nil, fmt.Errorf("--tc-allow %q 不是合法的 node key：%w", raw, err)
			}
			set.Add(k)
		}
		inner.AllowClient = set.Contains
	}

	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	if err := inner.StartContext(ctx); err != nil {
		_ = inner.Close()
		return nil, fmt.Errorf("tailcat 启动失败：%w", err)
	}

	addr := string(inner.TailcatAddr())
	// 把本次实际用到的 DERP 区域写回密钥文件：下次启动不用再测一遍，
	// 地址也不会因为"这次最近的是东京、下次是新加坡"而变化。
	//
	// 写 `Region`（节点列表）而不只是 `RegionID`：服务端打印的地址是
	// **自包含**形式（DERP 节点嵌在地址里，客户端不用先去拉 derpmap），
	// `PersistedAddress` / `--tc-print-address` 必须算出**同一个字符串**，
	// 否则同一个服务有两种写法，看着就像"地址又变了"。
	if dir != "" {
		if ci, parseErr := tailcat.ParseAddr(tailcat.Addr(addr)); parseErr == nil {
			changed := false
			if len(ci.Region) > 0 {
				// 自包含形式：存 Region 就够了，而且**必须**把 RegionID 清掉。
				// 两个都存的话 `ConnInfo.Addr()` 会把两者都编码进去，
				// 算出来的地址与服务端打印的差一个字符 —— 永远对不上。
				if len(priv.Public.Region) == 0 {
					priv.Public.Region = ci.Region
					changed = true
				}
				if priv.Public.RegionID != 0 {
					priv.Public.RegionID = 0
					changed = true
				}
			} else if ci.RegionID > 0 && priv.Public.RegionID != ci.RegionID {
				priv.Public.RegionID = ci.RegionID
				changed = true
			}
			if changed {
				if saveErr := writeKey(keyPath(dir, name), priv); saveErr != nil {
					log.Printf("tcnet：写入区域失败（地址可能随网络变化）：%v", saveErr)
				}
			}
		}
	}

	return &Server{inner: inner, addr: addr}, nil
}

// fallbackRegionID 是"密钥里没写 RegionID"时补上的合成区域号。
//
// 为什么需要：手写的密钥（尤其是"用自建 derper"的那种，只写了 HostName /
// DERPPort / CertName）十有八九没有 RegionID 和节点 RegionID，而 tailcat 会
// 直接报 `missing RegionID` 拒绝启动。合成一个固定值之后，同一份密钥每次启动
// 都得到同一个地址（区域号是地址的一部分，所以**不能**随机）。
const fallbackRegionID = 900

// normalizeRegion 给缺 RegionID 的区域/节点补上区域号（不修改调用方的对象）。
func normalizeRegion(reg *tailcfg.DERPRegion) *tailcfg.DERPRegion {
	if reg == nil {
		return nil
	}
	missing := reg.RegionID == 0
	for _, n := range reg.Nodes {
		if n != nil && n.RegionID == 0 {
			missing = true
		}
	}
	if !missing {
		return reg
	}
	fixed := *reg
	if fixed.RegionID == 0 {
		fixed.RegionID = fallbackRegionID
	}
	nodes := make([]*tailcfg.DERPNode, len(reg.Nodes))
	for i, n := range reg.Nodes {
		if n == nil {
			continue
		}
		node := *n
		if node.RegionID == 0 {
			node.RegionID = fixed.RegionID
		}
		nodes[i] = &node
	}
	fixed.Nodes = nodes
	// 走 log.Printf 而不是传进来的 Logf：这是个"悄悄改了地址构成"的决定，
	// 必须让人看得见（Logf 默认是安静的）。
	log.Printf("tcnet：密钥里的 DERP 区域没有 RegionID，已补成 %d（自建 derper 常见；地址里会带这个区域号）", fixed.RegionID)
	return &fixed
}

// Address 返回执行端的 tailcat 地址（不带端口）。
func (s *Server) Address() string { return s.addr }

// Endpoint 返回 "地址:端口" 形式的完整连接串（给用户抄的那个）。
func (s *Server) Endpoint(port int) string {
	return net.JoinHostPort(s.addr, strconv.Itoa(port))
}

// Listen 在隧道内监听一个端口。
func (s *Server) Listen(port int) (net.Listener, error) {
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	ln, err := s.inner.Listen(ctx, "tcp", ":"+strconv.Itoa(port))
	if err != nil {
		return nil, fmt.Errorf("tailcat 监听 :%d 失败：%w", port, err)
	}
	s.mu.Lock()
	s.listener = ln
	closed := s.closed
	s.mu.Unlock()
	if closed {
		_ = ln.Close()
		return nil, net.ErrClosed
	}
	return ln, nil
}

// PeerKey 返回这条连接的展示端 node key（"nodekey:…"），拿不到时返回空串。
//
// 用途：日志里记下"谁连上来了"。tailcat 链路没有 TLS 证书，node key 就是
// 展示端的身份。
func (s *Server) PeerKey(conn net.Conn) string {
	if conn == nil {
		return ""
	}
	if k, ok := s.inner.PeerKey(conn.RemoteAddr()); ok {
		return k.String()
	}
	return ""
}

// Close 关闭监听与 tailcat 栈。
func (s *Server) Close() error {
	s.mu.Lock()
	s.closed = true
	ln := s.listener
	s.listener = nil
	s.mu.Unlock()
	if ln != nil {
		_ = ln.Close()
	}
	if s.inner != nil {
		return s.inner.Close()
	}
	return nil
}

// ---------------------------------------------------------------------------
// 展示端
// ---------------------------------------------------------------------------

// Dialer 是展示端到若干执行端的拨号器。
//
// 按"执行端地址"缓存 *tailcat.Client：同一条隧道重连（网络抖动、执行端重启）
// 不需要重新打洞，第二次拨号是毫秒级的。
type Dialer struct {
	logf func(format string, args ...any)

	mu      sync.Mutex
	clients map[string]*tailcat.Client
	closed  bool
}

// NewDialer 创建拨号器。logf 为空则用 [Logf]（默认安静）。
func NewDialer(logf func(format string, args ...any)) *Dialer {
	if logf == nil {
		logf = Logf
	}
	return &Dialer{logf: logf, clients: map[string]*tailcat.Client{}}
}

// Dial 连到 endpoint（"tc…:端口"），返回隧道里的 TCP 连接。
//
// 返回的连接已经过 WireGuard 加密与双向认证，但**没有**跑本项目的 hello 握手：
// 调用方还要自己发 hello 并收 welcome（见 cmd/simple-agent 的 handshakeViewer）。
func (d *Dialer) Dial(endpoint string) (net.Conn, error) {
	addr, port, err := SplitEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	client, err := d.client(addr)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), dialTimeout)
	defer cancel()
	conn, err := client.DialTCPPort(ctx, uint16(port))
	if err != nil {
		// 隧道本身可能已经坏了（对端换了密钥、DERP 换了）：
		// 丢掉缓存，下次拨号重建。不在这里重试 —— 上层有重连循环。
		d.drop(addr, client)
		return nil, fmt.Errorf("连不上执行端 %s：%w", endpoint, err)
	}
	return conn, nil
}

// Path 是"这条连接实际走的路"。
//
// tailcat 先经 DERP 引导，再尝试 UDP 打洞；打通后就走直连。所以"能不能连上"
// 和"走的是直连还是中转"是两件事，界面上应该分开说 —— 用户体感差别很大
// （直连几毫秒，经公共 DERP 可能上百毫秒且受限于共享带宽）。
type Path struct {
	// Kind 是 "direct"（P2P 直连）或 "derp"（经 DERP 中转）。
	Kind string
	// Region 是 DERP 区域码（Kind == "derp" 时非空，例如 "tok"）。
	Region string
	// RTT 是这次探测的往返时间。
	RTT time.Duration
	// Endpoint 是直连时的对端地址（Kind == "direct" 时非空）。
	Endpoint string
}

// String 是给日志用的短描述（界面文案走 i18n，不在这里拼）。
func (p Path) String() string {
	if p.Kind == "direct" {
		return fmt.Sprintf("direct(%s) %s", p.Endpoint, p.RTT.Round(time.Millisecond))
	}
	if p.Kind == "derp" {
		return fmt.Sprintf("derp(%s) %s", p.Region, p.RTT.Round(time.Millisecond))
	}
	return "unknown"
}

// pathFromPing 把一次 disco 探测的结果翻译成 Path。
//
// 拆出来是为了可测：不同 tailscale 版本填的字段不完全一样（TSMP ping 就不填
// Endpoint/DERPRegionCode），这里对"两个都没填"的情况统一成 unknown。
func pathFromPing(res *ipnstate.PingResult) Path {
	path := Path{Kind: "unknown"}
	if res == nil {
		return path
	}
	path.RTT = time.Duration(res.LatencySeconds * float64(time.Second))
	switch {
	case res.Endpoint != "":
		path.Kind = "direct"
		path.Endpoint = res.Endpoint
	case res.DERPRegionCode != "":
		path.Kind = "derp"
		path.Region = res.DERPRegionCode
	case res.DERPRegionID != 0:
		path.Kind = "derp"
		path.Region = fmt.Sprintf("%d", res.DERPRegionID)
	}
	return path
}

// Path 探测"到 endpoint 现在走的是直连还是中转"。
//
// 用 DiscoPing 而不是 Ping：后者只测 meow/meowed 那一跳（永远走 DERP），
// 拿它判断路径会永远得到"中转"。DiscoPing 顺带会触发一次 call-me-maybe，
// 所以它还可能**促成**从 DERP 升级到直连。
//
// 第一次调用要先把隧道拉起来（拉 DERP 地图 + 打洞，1~3 秒），所以调用方
// 不能把它放在界面线程上；也不适合在列表里逐台轮询。
func (d *Dialer) Path(endpoint string) (Path, error) {
	addr, _, err := SplitEndpoint(endpoint)
	if err != nil {
		return Path{}, err
	}
	client, err := d.client(addr)
	if err != nil {
		return Path{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()
	res, err := client.DiscoPing(ctx)
	if err != nil {
		d.drop(addr, client)
		return Path{}, err
	}
	if res.Err != "" {
		return Path{}, fmt.Errorf("探测路径失败：%s", res.Err)
	}
	return pathFromPing(res), nil
}

// client 取出（必要时创建）某个执行端地址的客户端。
func (d *Dialer) client(addr string) (*tailcat.Client, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed {
		return nil, net.ErrClosed
	}
	if c, ok := d.clients[addr]; ok {
		return c, nil
	}
	c := tailcat.NewClient(tailcat.Addr(addr))
	c.Logf = d.logf
	d.clients[addr] = c
	return c, nil
}

func (d *Dialer) drop(addr string, client *tailcat.Client) {
	d.mu.Lock()
	current, ok := d.clients[addr]
	if ok && current == client {
		delete(d.clients, addr)
	}
	d.mu.Unlock()
	if ok && current == client {
		_ = client.Close()
	}
}

// Close 关闭所有隧道。
func (d *Dialer) Close() {
	d.mu.Lock()
	clients := d.clients
	d.clients = map[string]*tailcat.Client{}
	d.closed = true
	d.mu.Unlock()
	for _, c := range clients {
		_ = c.Close()
	}
}

// ---------------------------------------------------------------------------
// 密钥文件
// ---------------------------------------------------------------------------

// keyPath 返回密钥文件路径（<dir>/<name>.private.json）。
//
// 目录为空时返回空串（不持久化）。格式与 tailcat CLI 的 genkey 一致：
// 同一个文件两边都能用，方便用 CLI 生成、用本程序加载（反之亦然）。
func keyPath(dir, name string) string {
	if dir == "" {
		return ""
	}
	if name == "" {
		name = "default"
	}
	return filepath.Join(dir, name+".private.json")
}

// loadOrCreateKey 读取（或新建）执行端密钥。
//
// 新建时会顺带挑一个 DERP 区域并写进文件：区域固定下来，地址才稳定。
func loadOrCreateKey(dir, name string) (*tailcat.PrivateKey, error) {
	path := keyPath(dir, name)
	if path != "" {
		if data, err := os.ReadFile(path); err == nil {
			priv := new(tailcat.PrivateKey)
			if err := json.Unmarshal(data, priv); err != nil {
				return nil, fmt.Errorf("密钥文件 %s 损坏：%w", path, err)
			}
			return priv, nil
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("读取密钥 %s 失败：%w", path, err)
		}
	}

	log.Printf("tcnet：生成新的执行端密钥（首次启动，最多需要几秒）")
	priv := tailcat.NewPrivateKey()
	// 挑最近的 DERP 区域并**写死**：不写死的话每次启动都可能挑到另一个区域，
	// 地址随之变化，"记下地址就能连"这件事就不成立了。
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	if dm, err := tailcat.FetchDERPMap(ctx, tailcat.ExpandForServer); err == nil {
		if id, err := tailcat.PickBestRegion(ctx, dm); err == nil && id > 0 {
			priv.Public.RegionID = id
		}
	} else {
		log.Printf("tcnet：拉取 DERP 地图失败（%v），区域留待启动时自动选择", err)
	}
	if path == "" {
		return priv, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("创建密钥目录失败：%w", err)
	}
	if err := writeKey(path, priv); err != nil {
		return nil, err
	}
	log.Printf("tcnet：密钥已保存到 %s（删除它即可换一个新地址）", path)
	return priv, nil
}

// writeKey 原子写入密钥文件（0600：里面的预共享密钥就是连接凭据）。
func writeKey(path string, priv *tailcat.PrivateKey) error {
	if path == "" {
		return nil
	}
	data, err := json.MarshalIndent(priv, "", "\t")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// PersistedAddress 返回**已保存密钥**对应的 tailcat 地址。
//
// 不联网、不启动任何东西 —— 地址完全由密钥文件决定（公钥 + 预共享密钥 +
// DERP 区域），所以"重启后地址会不会变"这个问题可以不启动就回答。
//
// 三种返回：
//   - 地址：密钥已保存且区域已固定 → 每次启动都是这串
//   - os.ErrNotExist：还没有密钥（第一次启动时才会生成）
//   - 其它错误：密钥损坏，或区域还没定（首次启动没联网时会出现；
//     启动成功一次之后就会被写死）
func PersistedAddress(dir, name string) (string, error) {
	path := keyPath(dir, name)
	if path == "" {
		return "", errors.New("没有配置数据目录，无法定位密钥文件")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	priv := new(tailcat.PrivateKey)
	if err := json.Unmarshal(data, priv); err != nil {
		return "", fmt.Errorf("密钥文件 %s 损坏：%w", path, err)
	}
	if priv.Public.RegionID == 0 && len(priv.Public.Region) == 0 {
		return "", fmt.Errorf("密钥 %s 里的 DERP 区域还没固定：先启动一次执行端（它会挑最近的区域并写回去），之后地址才稳定", path)
	}
	return string(priv.Public.Addr()), nil
}

// RegionInfo 返回地址里嵌的 DERP 区域号（用于日志/诊断）。
func RegionInfo(addr string) (tailcfg.DERPRegionID, error) {
	ci, err := tailcat.ParseAddr(tailcat.Addr(addr))
	if err != nil {
		return 0, err
	}
	return ci.RegionID, nil
}
