// Package trust 管理"已知对端指纹"（相当于 SSH 的 known_hosts）。
//
// # 为什么需要
//
// 自签证书没有 CA 背书，"这个证书是不是对的那台机器"只能靠**第一次见过
// 之后记住它**。这就是 TOFU（trust on first use）：
//
//  1. 第一次连某个对端：拿到指纹，**问用户**（界面弹窗）是否信任
//  2. 用户确认后记进本文件
//  3. 以后连同一个对端：指纹一致就静默通过；**不一致就报错**
//     （要么对端换了证书，要么有人在中间冒充 —— 两种都必须让用户知道）
//
// # 为什么不自动更新指纹
//
// 自动更新等于没有校验：中间人第一次拦截时"新指纹"会被自动接受，
// 之后攻击者就一直是"合法"的。所以指纹变化必须由用户**手动确认**
// （界面上明确提示"和上次不一样了"）。
//
// # 文件格式
//
// 一行一条，制表符分隔，方便人眼查看和手工删除（与 known_hosts 同理）：
//
//	<角色>\t<地址>\t<sha256 指纹>\t<首次信任时间>
//
// 角色是 viewer / executor / relay —— 同一台机器可能既当执行端又被
// 别人当展示端，分开记录才不会互相覆盖。
//
// # 三种"地址列"的含义
//
// 同一个文件里第二列有三种写法，决定这条记录怎样被匹配：
//
//	192.168.1.5:8221   按「角色 + 地址(含端口)」—— relay 这类固定地址的对端
//	ip:192.168.1.5     按「角色 + IP」—— 执行端（端口可变，见 Entry.ByIP）
//	fp:<指纹>          按指纹 —— viewer（源端口每次连接都变，见 Entry.ByFingerprint）
package trust

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Role 是对端扮演的角色（同一地址可能有不同角色，指纹也不同）。
type Role string

const (
	RoleRelay    Role = "relay"
	RoleExecutor Role = "executor"
	RoleViewer   Role = "viewer"
)

// Entry 是一条信任记录。
type Entry struct {
	Role Role
	Addr string
	// Fingerprint 是规范化后的 SHA-256（小写十六进制、无冒号）。
	Fingerprint string
	// Since 是首次信任的时间（指纹变化后重新信任会更新它）。
	Since time.Time
	// ByFingerprint 表示这条记录按指纹识别，Addr 不参与匹配。
	//
	// viewer 就是这种：它的源端口每次连接都不同，地址毫无意义 ——
	// 用户确认的是"这台机器"，不是"这个临时端口"。
	// 落盘时用 "fp" 前缀标记，读回时据此还原。
	ByFingerprint bool
	// ByIP 表示这条记录按「角色 + IP」识别，**端口不参与匹配**。
	//
	// 执行端就是这种：它的身份是"某台机器上的那个执行端"，而监听端口
	// 每次启动都可能变（`--listen :0` 随机分配，见 cmd/simple-agent 的
	// main.go）。按含端口的地址记的话，执行端每重启一次就变成"陌生
	// 对端"，viewer 每次都要重新弹指纹确认框 —— 用户报告的真实症状。
	//
	// **为什么不能直接复用 ByFingerprint**：按指纹识别是"只看指纹"，
	// 于是同一台机器换了证书也命中不了任何记录，告警从"指纹变了，
	// 可能有人在冒充"降级成"首次连接"—— 防中间人的提示被削弱。
	// 按 IP 识别保留了这层告警：同 IP、不同指纹 → StatusChanged。
	//
	// Addr 存 IP 本身（不含端口）。落盘时用 "ip:" 前缀标记。
	ByIP bool
}

// Key 是条目的唯一标识。
//
// 按指纹识别的记录只用指纹（否则同一个 viewer 换次端口就多一条）；
// 按 IP 识别的记录用 IP（执行端重启换端口不会多一条）；
// 其余按"角色 + 地址"（同一地址换了证书要能报出来）。
func (e Entry) Key() string {
	if e.ByFingerprint {
		return string(e.Role) + "\tfp:" + e.Fingerprint
	}
	if e.ByIP {
		return string(e.Role) + "\tip:" + e.Addr
	}
	return string(e.Role) + "\t" + e.Addr
}

// Store 是信任列表（内存 + 落盘）。
//
// 零值不可用，用 [Open] 构造。并发安全由调用方保证（本项目的用法是
// 单一界面线程 + 拨号前查询，没有并发写）。
type Store struct {
	path string
	// mu 保护 entries 与文件写入。
	//
	// **必须加锁**：执行端会并发处理多条 viewer 连接，每条连接都在
	// Verify 里查/写信任列表。不加锁就是 map 并发读写 —— Go 会直接
	// fatal（"concurrent map writes"），整个进程挂掉。
	//
	// 早期注释写的是"并发安全由调用方保证"，那是错的：调用方是
	// accept 循环里起的 goroutine，天然并发。
	//
	// 用 RWMutex：读（每次连接都要查）远多于写（只在用户确认时）。
	mu      sync.RWMutex
	entries map[string]Entry
}

// Open 读取信任列表（文件不存在时返回空列表，不报错）。
//
// path 为空时返回一个"不落盘"的内存 Store：用于测试和"用户明确禁用
// 指纹记忆"的场景。
func Open(path string) (*Store, error) {
	store := &Store{path: path, entries: map[string]Entry{}}
	if path == "" {
		return store, nil
	}
	file, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return store, nil
		}
		return nil, err
	}
	defer file.Close()

	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, "\t")
		if len(fields) < 3 {
			// 坏行直接跳过：信任列表损坏不该让程序起不来
			// （最坏情况是重新问一遍用户）
			continue
		}
		// **空指纹或长度不对的也要跳过**：一条"指纹为空"的记录会让
		// Check 在比对时永远不匹配（对端给的是真实指纹），等于这条
		// 记录没用；更糟的是它看起来"已信任"，排查时会误导。
		fingerprint := normalize(fields[2])
		if len(fingerprint) != sha256HexLen {
			continue
		}
		entry := Entry{
			Role:        Role(fields[0]),
			Fingerprint: fingerprint,
		}
		// 地址列带 "fp:" 前缀表示"这条按指纹识别，地址不参与匹配"
		// （viewer 用）。见 Entry.ByFingerprint。
		//
		// 带 "ip:" 前缀表示"按 IP 识别，端口不参与匹配"（执行端用）。
		// 见 Entry.ByIP —— 老版本把执行端按含端口的地址记，那些记录
		// 在重启换端口后永远命中不了，由 CleanupLegacy 清掉。
		switch {
		case strings.HasPrefix(fields[1], "fp:"):
			entry.ByFingerprint = true
		case strings.HasPrefix(fields[1], "ip:"):
			entry.ByIP = true
			entry.Addr = strings.TrimPrefix(fields[1], "ip:")
		default:
			entry.Addr = fields[1]
		}
		if len(fields) >= 4 {
			if at, err := time.Parse(time.RFC3339, fields[3]); err == nil {
				entry.Since = at
			}
		}
		store.entries[entry.Key()] = entry
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return store, nil
}

// Lookup 查一条信任记录。
func (s *Store) Lookup(role Role, addr string) (Entry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	entry, ok := s.entries[string(role)+"\t"+addr]
	return entry, ok
}

// Check 判断对端指纹是否可信（按"角色 + 地址"查）。
//
// 适用于**地址稳定的对端**（relay、执行端）：它们监听固定端口，
// 同一地址换了证书必须报"变了"。
//
// viewer 这类"身份即指纹"的对端不要用这个 —— 见 [Store.CheckByFingerprint]。
func (s *Store) Check(role Role, addr, fingerprint string) (Status, error) {
	want := normalize(fingerprint)
	// 直接用内部查表（不调 Lookup）：那样会重复加锁，自己锁自己
	s.mu.RLock()
	entry, ok := s.entries[string(role)+"\t"+addr]
	s.mu.RUnlock()
	if !ok {
		return StatusUnknown, nil
	}
	if entry.Fingerprint == want {
		return StatusKnown, nil
	}
	return StatusChanged, &ChangedError{
		Role: role, Addr: addr,
		Known: entry.Fingerprint, Got: want, Since: entry.Since,
	}
}

// CheckByFingerprint 判断对端指纹是否可信（**只按指纹，不看地址**）。
//
// 用于身份就是指纹的对端，典型是 viewer：它的源端口每次连接都不同，
// 按地址查永远查不到已信任记录 —— 表现为执行端每次启动都要重新问
// 一遍同一个 viewer（真实踩到：known_hosts 里堆了四条同指纹、
// 只有端口不同的记录）。
func (s *Store) CheckByFingerprint(role Role, fingerprint string) Status {
	want := normalize(fingerprint)
	s.mu.RLock()
	entry, ok := s.entries[string(role)+"\tfp:"+want]
	s.mu.RUnlock()
	if ok && entry.Fingerprint == want {
		return StatusKnown
	}
	return StatusUnknown
}

// TrustByFingerprint 按指纹记录信任（**不记地址**）。
func (s *Store) TrustByFingerprint(role Role, fingerprint string) error {
	want := normalize(fingerprint)
	entry := Entry{
		Role:          role,
		Fingerprint:   want,
		Since:         time.Now(),
		ByFingerprint: true,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[entry.Key()] = entry
	return s.saveLocked()
}

// CheckByIP 判断对端指纹是否可信（按「角色 + IP」查，**端口不参与**）。
//
// 用于"机器身份稳定、但监听端口会变"的对端，典型是执行端：它用
// `--listen :0` 随机端口，每次重启都换一个。按含端口的地址查的话，
// 每次重启都落到 StatusUnknown，viewer 于是每次都重新弹指纹确认框
// （用户报告的真实症状：「每次执行端重启，viewer 就弹指纹弹窗」）。
//
// **与 [Store.CheckByFingerprint] 的关键区别**：这里保留"指纹变了"的
// 判断。同一个 IP 换了证书 → StatusChanged（可能是换证书，也可能是
// 冒充），用户会看到明确的警告；按指纹识别那种做法会让它悄悄退化成
// "首次连接"。
//
// addr 可以是 "IP:端口" 或纯 "IP"，端口会被丢掉。
func (s *Store) CheckByIP(role Role, addr, fingerprint string) (Status, error) {
	ip := hostOf(addr)
	if ip == "" {
		return StatusUnknown, nil
	}
	want := normalize(fingerprint)
	s.mu.RLock()
	entry, ok := s.entries[string(role)+"\tip:"+ip]
	s.mu.RUnlock()
	if !ok {
		return StatusUnknown, nil
	}
	if entry.Fingerprint == want {
		return StatusKnown, nil
	}
	return StatusChanged, &ChangedError{
		Role: role, Addr: ip,
		Known: entry.Fingerprint, Got: want, Since: entry.Since,
	}
}

// TrustByIP 按 IP 记录信任（**丢掉端口**）。
//
// 同一个 IP 反复信任（执行端重启换端口）只会更新同一条记录，
// 不会让 known_hosts 堆积一串"只有端口不同"的垃圾条目。
func (s *Store) TrustByIP(role Role, addr, fingerprint string) error {
	// 拿不到 IP 时**仍然按 IP 记**，只是原样存 addr：这条记录必须保持
	// "按 IP 记"的身份，否则会被 CleanupLegacy 当旧格式清掉，下次
	// 又弹一遍窗 —— 那就把"偶尔解析失败"变成了"每次都问"。
	// 相关的 CheckByIP 用同一套 hostOf，两边对得上就行。
	ip := hostOf(addr)
	if ip == "" {
		ip = addr
	}
	entry := Entry{
		Role:        role,
		Addr:        ip,
		Fingerprint: normalize(fingerprint),
		Since:       time.Now(),
		ByIP:        true,
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[entry.Key()] = entry
	return s.saveLocked()
}

// hostOf 从 "IP:端口" 或 "IP" 里取出 IP 部分。
//
// 用 net.SplitHostPort 而不是手切冒号：IPv6 地址写成 "[::1]:8080"，
// 手切会得到 "[::1]" 这种带方括号的结果，和存进去的形式对不上。
// 解析失败时**原样返回**（可能本来就是纯 IP，或者格式奇特）。
func hostOf(addr string) string {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		// 没有端口（或解析不了）：去掉可能存在的方括号后直接用
		return strings.Trim(addr, "[]")
	}
	return strings.Trim(host, "[]")
}

// CleanupLegacy 删除"老式按地址记录"的条目（保留按指纹/按 IP 记的）。
//
// 早期版本给 viewer 也按地址记，于是每次重连都多一条（同指纹、
// 不同端口）；执行端在引入按 IP 记账之前同样按含端口的地址记，
// 执行端每重启一次也留一条。那些记录没有意义，读到就顺手清掉。
//
// 只清理 `role` 这一个角色的**按地址**条目：按指纹（fp:）与按 IP（ip:）
// 的都是当前格式，不动。
func (s *Store) CleanupLegacy(role Role) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := false
	for key, entry := range s.entries {
		if entry.Role == role && !entry.ByFingerprint && !entry.ByIP {
			delete(s.entries, key)
			removed = true
		}
	}
	if !removed {
		return nil
	}
	return s.saveLocked()
}

// Status 是 [Store.Check] 的结论。
type Status int

const (
	// StatusUnknown：首次见到这个对端。
	StatusUnknown Status = iota
	// StatusKnown：指纹与已记录的一致。
	StatusKnown
	// StatusChanged：见过，但指纹变了。
	StatusChanged
)

// ChangedError 描述"指纹变了"。
//
// 单独一个错误类型而不是一句字符串：调用方要靠它区分"变了"和"连不上"，
// 前者需要弹"这可能是冒充"的警告，后者只是网络问题 —— 提示语气完全不同。
type ChangedError struct {
	Role        Role
	Addr        string
	Known       string
	Got         string
	Since       time.Time
}

func (e *ChangedError) Error() string {
	return fmt.Sprintf(
		"%s %s 的证书指纹和上次不一样了（可能是换了证书，也可能是有人在冒充）：\n"+
			"  之前：%s\n  现在：%s",
		e.Role, e.Addr, Format(e.Known), Format(e.Got))
}

// Trust 记录（或更新）一条信任。
//
// 调用方必须**先让用户确认**再调用这里 —— 这样"自动信任"在代码结构上
// 就是不可能的，而不是靠纪律保证。
func (s *Store) Trust(role Role, addr, fingerprint string) error {
	entry := Entry{
		Role:        role,
		Addr:        addr,
		Fingerprint: normalize(fingerprint),
		Since:       time.Now(),
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries[entry.Key()] = entry
	return s.saveLocked()
}

// Forget 删除一条信任（用户手动清理用）。
func (s *Store) Forget(role Role, addr string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.entries, string(role)+"\t"+addr)
	return s.saveLocked()
}

// Entries 返回全部记录（按角色/地址排序，供界面展示）。
func (s *Store) Entries() []Entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.entriesLocked()
}

// entriesLocked 是无锁版本的 [Store.Entries]（调用方须持锁）。
func (s *Store) entriesLocked() []Entry {
	out := make([]Entry, 0, len(s.entries))
	for _, entry := range s.entries {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Role != out[j].Role {
			return out[i].Role < out[j].Role
		}
		return out[i].Addr < out[j].Addr
	})
	return out
}

// saveLocked 全量重写文件（条目很少，增量写没必要且容易写坏）。
//
// **调用方必须持有 s.mu 写锁**（名字里的 Locked 就是这个意思）：
// 写文件要把当前 entries 序列化出去，期间不能有并发修改。
func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	var builder strings.Builder
	builder.WriteString("# simple-agent 信任的对端指纹（首次连接时由用户确认）\n")
	builder.WriteString("# 角色\t地址\tSHA-256\t首次信任时间\n")
	builder.WriteString("# 地址为 fp:<指纹> 表示「按指纹识别、不看地址」（viewer 这类\n")
	builder.WriteString("# 每次连接源端口都变的对端，按地址记没有意义）\n")
	builder.WriteString("# 地址为 ip:<IP> 表示「按 IP 识别、不看端口」（执行端这类\n")
	builder.WriteString("# 每次重启监听端口都会变的对端；同 IP 换证书仍会报「变了」）\n")
	// 用无锁版本：调用方已经持有写锁，这里再调 Entries()（加读锁）
	// 会死锁 —— 写锁没释放时不可能拿到读锁。
	for _, entry := range s.entriesLocked() {
		builder.WriteString(string(entry.Role))
		builder.WriteByte('\t')
		switch {
		case entry.ByFingerprint:
			builder.WriteString("fp:")
			builder.WriteString(entry.Fingerprint)
		case entry.ByIP:
			builder.WriteString("ip:")
			builder.WriteString(entry.Addr)
		default:
			builder.WriteString(entry.Addr)
		}
		builder.WriteByte('\t')
		builder.WriteString(entry.Fingerprint)
		builder.WriteByte('\t')
		builder.WriteString(entry.Since.Format(time.RFC3339))
		builder.WriteByte('\n')
	}
	// 0600：指纹本身不是秘密，但这份文件决定"信任谁"，
	// 被别人改写就等于被冒充 —— 按凭据对待。
	return os.WriteFile(s.path, []byte(builder.String()), 0o600)
}

// sha256HexLen 是 SHA-256 十六进制表示的长度。
const sha256HexLen = 64

// normalize 规范化指纹（去冒号/空格、转小写）。
func normalize(value string) string {
	return strings.ToLower(strings.NewReplacer(":", "", " ", "", "-", "").Replace(strings.TrimSpace(value)))
}

// Format 把指纹按 32 字节分组加冒号（人眼核对用）。
func Format(fingerprint string) string {
	clean := normalize(fingerprint)
	if len(clean) != 64 {
		return clean
	}
	parts := make([]string, 0, 32)
	for i := 0; i < 64; i += 2 {
		parts = append(parts, clean[i:i+2])
	}
	return strings.Join(parts, ":")
}

// DefaultPath 返回信任列表的默认位置（数据目录下）。
func DefaultPath(dataDir string) string {
	if dataDir == "" {
		return ""
	}
	return filepath.Join(dataDir, "known_hosts")
}