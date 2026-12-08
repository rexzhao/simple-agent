// Package config 加载配置文件与启动参数。
//
// 配置来源优先级（后者覆盖前者）：内置默认 → 配置文件 → 环境变量 → 命令行。
//
// 配置文件默认用 **YAML**（simple-agent.yaml / .yml）；为了兼容旧配置，
// 同目录下的 simple-agent.toml 仍然能读（按扩展名选择解析器）。
package config

import (
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
	"gopkg.in/yaml.v3"

	"simple-agent/internal/providers"
)

// Config 是应用配置。
type Config struct {
	// ActiveProvider / ActiveModel 是启动时的模型选择。
	ActiveProvider string `toml:"active_provider" yaml:"active_provider"`
	ActiveModel    string `toml:"active_model" yaml:"active_model"`
	// SystemPrompt 是追加在默认系统提示后的内容。
	SystemPrompt string `toml:"system_prompt" yaml:"system_prompt"`
	// AllowShell 是**遗留开关**，现在恒为 true（保留字段只为兼容旧配置）。
	//
	// 为什么取消它：工具表已经精简到只有 bash（MinimalTools），此时
	// allow_shell=false 的后果是"模型一个工具都没有"—— 它同时还是
	// "路径工具不限制工作区"的开关，而路径工具已经不在了。所以这个开关
	// 只剩一个自相矛盾的含义，配置它毫无意义。
	//
	// 保留字段（而不是彻底删除）的理由：旧配置文件里写着 allow_shell: true/false
	// 的会继续被接受，命令行 --allow-shell / --no-shell 也继续被吃掉 ——
	// 否则老脚本会因为"未知参数"直接启动失败。
	//
	// Deprecated: bash 现在始终可用；这个字段不再影响行为。
	AllowShell bool `toml:"allow_shell" yaml:"allow_shell"`
	// DisableWebFetch 关闭 web_fetch（联网抓取页面）。
	//
	// 默认**开启**（用户决定）：抓取不需要凭据、也不执行任何东西，与命令执行不是
	// 一个量级的风险；不想让模型联网时显式关掉。用"关闭开关"而不是"启用开关"，
	// 是为了让旧配置文件与手工构造的 Config 都保持可用。
	DisableWebFetch bool `toml:"disable_web_fetch" yaml:"disable_web_fetch"`
	// MaxToolRounds 是一次用户输入内最多几轮工具调用（0 = 不限，默认 12）。
	MaxToolRounds int `toml:"max_tool_rounds" yaml:"max_tool_rounds"`
	// MinimalTools 只给模型 **shell 一个工具**（默认开启 = 只有 bash）。
	//
	// 参照 FreeHand（microsoft/FreeHand）的取舍：工具越多，提示与 schema 越
	// 长，模型在"用哪个工具"上的开销也越大；能力强的模型用一个 shell 就能
	// 组合出读写、检索、跑测试。其它工具的代码没有删，改这一项就整套回来。
	MinimalTools bool `toml:"minimal_tools" yaml:"minimal_tools"`
	// StatusLine 在每次请求末尾给模型一行用量（上下文/缓存/耗时）。
	//
	// 默认开启：模型自己看得见"上下文还剩多少"，才会主动收敛而不是一直堆。
	// 关掉它 = 现状（用量只在界面上给用户看）。
	StatusLine bool `toml:"status_line" yaml:"status_line"`
	// Workspace 是工具的工作区根目录（默认当前目录）。
	Workspace string `toml:"workspace" yaml:"workspace"`
	// DataDir 是会话数据目录（默认按平台取值）。
	DataDir string `toml:"data_dir" yaml:"data_dir"`
	// Language 是界面语言：auto（默认，跟随系统）/ zh / en。
	Language string `toml:"language" yaml:"language"`
	// Providers 覆盖内置提供商（同 ID 覆盖，新 ID 新增）。
	Providers map[string]ProviderOverride `toml:"providers" yaml:"providers"`
	// TLS 是可选传输加密（默认关闭，走明文 TCP）。
	TLS TLSConfig `toml:"tls" yaml:"tls"`
	// Hosts 是"已知执行端"地址簿（tailcat 模式用）。
	//
	// 有了 tailcat，执行端的地址是稳定的一串 `tc…`，所以不再需要 relay 的
	// "注册 + 列表"那套：把地址记下来，展示端按名字选一台即可。
	Hosts []HostEntry `toml:"hosts" yaml:"hosts"`
}

// HostEntry 是地址簿里的一台执行端。
//
// 只用于 tailcat 地址：普通 `host:port`（局域网/端口映射）仍然用 `--connect`，
// 两者不混在一个列表里，免得看不出某一条到底是哪种连接方式。
type HostEntry struct {
	// Name 是界面/命令行里用的名字（`--host 书房`），必须唯一。
	Name string `toml:"name" yaml:"name"`
	// Tailcat 是执行端地址（`tc…`）。启动执行端时会打印，也写在
	// `<data_dir>/tailcat/address.txt`。
	Tailcat string `toml:"tailcat" yaml:"tailcat"`
	// Port 是隧道内端口（不填 = 7801）。只有执行端用 --listen 指定了别的
	// 端口时才需要填。
	Port int `toml:"port" yaml:"port"`
	// Token 是这台执行端的口令（执行端 --token）。
	//
	// 建议填：tailcat 地址本身就是"能连上的凭据"，口令是第二道锁。
	Token string `toml:"token" yaml:"token"`
}

// Endpoint 返回 "tc…:端口"（端口缺省 7801）。
func (h HostEntry) Endpoint() string {
	port := h.Port
	if port <= 0 {
		port = 7801
	}
	return net.JoinHostPort(strings.TrimSpace(h.Tailcat), strconv.Itoa(port))
}

// FindHost 按名字查地址簿（名字为空时返回 nil）。
func (c *Config) FindHost(name string) *HostEntry {
	for i := range c.Hosts {
		if c.Hosts[i].Name == name {
			return &c.Hosts[i]
		}
	}
	return nil
}

// TLSConfig 是传输加密配置。
//
// 默认全空 = 明文。启用后：
//   - 服务端（relay / 执行端监听）用 cert_file + key_file，首次会自动生成自签证书；
//   - 客户端（展示端 --connect）用 fingerprint 校验服务端证书。
//
// 客户端**不用 CA**：只认写死的 SHA-256 指纹，等价于"只信任这一台 relay"。
type TLSConfig struct {
	// Enable 打开服务端加密（`--tls`）。不给 cert_file/key_file 时自动在
	// `<data_dir>/tls/` 生成并复用自签证书，启动时打印指纹。
	Enable bool `toml:"enable" yaml:"enable"`
	// CertFile / KeyFile 是服务端证书与私钥路径（PEM）。
	CertFile string `toml:"cert_file" yaml:"cert_file"`
	KeyFile  string `toml:"key_file" yaml:"key_file"`
	// Fingerprint 是客户端要校验的服务端证书指纹（十六进制，可带冒号）。
	Fingerprint string `toml:"fingerprint" yaml:"fingerprint"`
}

// ServerEnabled 报告服务端是否需要启用 TLS（开关或显式路径任一即可）。
func (t TLSConfig) ServerEnabled() bool {
	return t.Enable || (t.CertFile != "" && t.KeyFile != "")
}

// ProviderOverride 覆盖某个提供商的字段。
type ProviderOverride struct {
	Label     string `toml:"label" yaml:"label"`
	Kind      string `toml:"kind" yaml:"kind"`
	BaseURL   string `toml:"base_url" yaml:"base_url"`
	APIKeyEnv string `toml:"api_key_env" yaml:"api_key_env"`
	// Models 是模型列表：每一项描述一个模型**自己的参数**。
	// 也接受旧的裸字符串写法（"deepseek-chat"），等价于只写 id。
	Models []ModelEntry `toml:"models" yaml:"models"`
	// ExtraBody 是这家厂商对所有模型共用的请求体参数（模型自身的同名参数优先）。
	ExtraBody map[string]any `toml:"extra_body" yaml:"extra_body"`
	// CacheControl 控制 Anthropic 的 prompt caching 断点（只对 kind=anthropic 生效）。
	//
	// 不写 = 全部打开（system + 最后一个 tool + 最后一条消息）。
	// 写成 cache_control: none 可整体关闭。
	CacheControl *CacheControlEntry `toml:"cache_control" yaml:"cache_control"`
	// IncludeUsage 控制是否发 stream_options.include_usage（只对 OpenAI 兼容协议）。
	//
	// **不写 = 开**（OpenAI 兼容协议默认开）：绝大多数网关支持它，而关掉就拿不到
	// usage —— 界面上既没有缓存命中率也没有 token 统计，还不报错，很难查。
	//
	// 只在"这个网关不认该字段、多一个就 400"时才需要显式关掉。
	IncludeUsage *bool `toml:"include_usage" yaml:"include_usage"`
}

// CacheControlEntry 是缓存断点的配置。
//
// 默认全开：Anthropic 不开缓存的话 cache_read 恒为 0（白花钱）。
// 留这些开关是为了排查"某个网关不认某个位置的 cache_control"——
// 那种情况会直接 400，只能逐个位置关掉试。
type CacheControlEntry struct {
	// Enabled 显式开关。**nil = 开**（不写就是默认开启）；
	// 显式写 false（或 `cache_control: none`）才关闭。
	Enabled *bool `toml:"enabled" yaml:"enabled"`
	// Tools 为 false 时不在 tools 上打点（nil = 打）。
	Tools *bool `toml:"tools" yaml:"tools"`
	// Messages 为 false 时不在消息上打点（nil = 打）。
	Messages *bool `toml:"messages" yaml:"messages"`
	// TTL 是缓存存活时间："5m"（默认）或 "1h"。
	TTL string `toml:"ttl" yaml:"ttl"`
}

// resolve 把配置转成 providers 侧的结构。
func (c *CacheControlEntry) resolve() providers.CacheControlConfig {
	if c == nil {
		return providers.CacheControlConfig{} // 默认全开
	}
	out := providers.CacheControlConfig{
		Disabled:   c.Enabled != nil && !*c.Enabled,
		NoTools:    c.Tools != nil && !*c.Tools,
		NoMessages: c.Messages != nil && !*c.Messages,
		TTL:        c.TTL,
	}
	return out
}

// ModelEntry 描述一个模型以及它自己的参数。
//
// 例：
//
//	models:
//	  - id: deepseek-v4.1-flash
//	    context_window: 128000
//	    reasoning_effort: medium
//	  - id: glm-5.3
//	    context_window: 200000      # 始终思考，不需要 reasoning_effort
type ModelEntry struct {
	ID    string `toml:"id" yaml:"id"`
	Label string `toml:"label" yaml:"label"`
	// ContextWindow 是上下文窗口（token），支持 128K / 1M / 2G 这样的写法；
	// 0 表示未知（按 32k 保守处理）。
	ContextWindow Tokens `toml:"context_window" yaml:"context_window"`
	// MaxOutput 是单次回复的最大输出 token 数，同样支持 8K / 128K 等写法。
	// 0 表示不限制（交给服务端默认值）。
	MaxOutput Tokens `toml:"max_output" yaml:"max_output"`
	// Vision 表示这个模型支持图片输入。
	//
	// **未配置 = 不支持**（用户决定）：宁可让用户显式打开，也不让图片请求打到
	// 不支持视觉的模型上（例如 glm-5.3 会直接返回 400）。
	Vision bool `toml:"vision" yaml:"vision"`
	// ReasoningEfforts 是这个模型支持的思考档位（如 [off, low, medium, high]）。
	// 界面按这个列表给出可选档位；空表示没有档位可选。
	ReasoningEfforts []string `toml:"reasoning_efforts" yaml:"reasoning_efforts"`
	// ExtraBody 是这个模型特有的请求体参数（额外的兜底入口）。
	ExtraBody map[string]any `toml:"extra_body" yaml:"extra_body"`
	// Cost 是这个模型的价格（美元/百万 token），用于在状态条与给模型的
	// 计量行里显示花费。**不写 = 不显示花费**（不编造数字）。
	//
	//	cost:
	//	  input: 0.3          # $/百万 输入 token
	//	  output: 1.2         # $/百万 输出 token
	//	  cache_read: 0.006   # 命中缓存的输入单价（可省）
	//	  cache_write: 0      # 写入缓存单价（Anthropic 独有，可省）
	Cost *ModelCostEntry `toml:"cost" yaml:"cost"`
	// params 收集「直接写在模型上的」请求体参数（如 reasoning_effort）。
	params map[string]any
}

// ModelCostEntry 是模型价格配置（美元/百万 token）。
//
// 单位与 pi（packages/ai 的 ModelCostRates）一致，方便直接抄厂商价目表：
// float64 用指针接收 nil，表示"没配这一项"（cacheRead 不写就等于 input 单价，
// 见 resolve）。
type ModelCostEntry struct {
	Input      float64  `toml:"input" yaml:"input"`
	Output     float64  `toml:"output" yaml:"output"`
	CacheRead  *float64 `toml:"cache_read" yaml:"cache_read"`
	CacheWrite *float64 `toml:"cache_write" yaml:"cache_write"`
}

// resolve 转成 providers.ModelCost；没配置返回零值（= 不显示花费）。
func (c *ModelCostEntry) resolve() providers.ModelCost {
	if c == nil {
		return providers.ModelCost{}
	}
	cost := providers.ModelCost{Input: c.Input, Output: c.Output}
	// cacheRead 不写时按 input 价：宁可高估花费，也不假装缓存免费。
	// （真正"缓存不要钱"的情形很少见，而漏算会让用户以为比实际便宜。）
	cost.CacheRead = c.Input
	if c.CacheRead != nil {
		cost.CacheRead = *c.CacheRead
	}
	if c.CacheWrite != nil {
		cost.CacheWrite = *c.CacheWrite
	}
	return cost
}

// UnmarshalYAML 支持两种写法：裸字符串（旧格式）与对象。
func (m *ModelEntry) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		m.ID = node.Value
		return nil
	}
	type plain ModelEntry
	var decoded plain
	if err := node.Decode(&decoded); err != nil {
		return err
	}
	*m = ModelEntry(decoded)
	return m.collectParams(node)
}

// UnmarshalTOML 支持裸字符串（旧格式）与表。
func (m *ModelEntry) UnmarshalTOML(value any) error {
	switch typed := value.(type) {
	case string:
		m.ID = typed
		return nil
	case map[string]any:
		for key, raw := range typed {
			switch key {
			case "id":
				m.ID, _ = raw.(string)
			case "label":
				m.Label, _ = raw.(string)
			case "context_window":
				if parsed, err := parseTokensValue(raw); err == nil {
					m.ContextWindow = parsed
				}
			case "max_output":
				if parsed, err := parseTokensValue(raw); err == nil {
					m.MaxOutput = parsed
				}
			case "reasoning_efforts":
				if list, ok := raw.([]any); ok {
					for _, item := range list {
						if text, ok := item.(string); ok {
							m.ReasoningEfforts = append(m.ReasoningEfforts, text)
						}
					}
				}
			case "vision":
				// 必须显式认领：落进 default 就会被当成请求体参数发出去，
				// 严格的网关会因未知顶层字段直接 400。
				if flag, ok := raw.(bool); ok {
					m.Vision = flag
				}
			case "extra_body":
				if body, ok := raw.(map[string]any); ok {
					m.ExtraBody = body
				}
			default:
				if m.params == nil {
					m.params = map[string]any{}
				}
				m.params[key] = raw
			}
		}
		return nil
	}
	return fmt.Errorf("models 里的每一项应是字符串或对象，实际 %T", value)
}

// collectParams 把对象里「不认识的键」当成请求体参数（如 reasoning_effort）。
//
// **已知键必须列全**：漏一个（历史上漏过 `vision`）就会把它当请求体参数发出去。
// 这里是白名单，不是黑名单——新增字段务必同步加进来。
func (m *ModelEntry) collectParams(node *yaml.Node) error {
	known := map[string]bool{
		"id": true, "label": true, "context_window": true, "max_output": true,
		"reasoning_efforts": true, "vision": true, "extra_body": true,
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key := node.Content[i].Value
		if known[key] {
			continue
		}
		var value any
		if err := node.Content[i+1].Decode(&value); err != nil {
			return fmt.Errorf("解析模型参数 %s 失败：%w", key, err)
		}
		if m.params == nil {
			m.params = map[string]any{}
		}
		m.params[key] = value
	}
	return nil
}

// Tokens 是 token 数量，配置里可以写整数，也可以写 128K / 1M / 2G（不区分大小写，
// 允许小数，如 1.5K；K/M/G 按 1000/1000²/1000³ 计算，与厂商文档口径一致）。
type Tokens int

// String 便于日志与报错。
func (t Tokens) String() string { return strconv.Itoa(int(t)) }

// UnmarshalYAML 接受整数或带单位的字符串。
func (t *Tokens) UnmarshalYAML(node *yaml.Node) error {
	value, err := parseTokens(node.Value)
	if err != nil {
		return err
	}
	*t = value
	return nil
}

// UnmarshalTOML 接受整数或带单位的字符串。
func (t *Tokens) UnmarshalTOML(value any) error {
	parsed, err := parseTokensValue(value)
	if err != nil {
		return err
	}
	*t = parsed
	return nil
}

// parseTokensValue 处理 TOML/YAML 解出来的原始值。
func parseTokensValue(value any) (Tokens, error) {
	switch typed := value.(type) {
	case int64:
		return Tokens(typed), nil
	case int:
		return Tokens(typed), nil
	case float64:
		return Tokens(typed), nil
	case string:
		return parseTokens(typed)
	}
	return 0, fmt.Errorf("token 数应该是整数或形如 128K 的字符串，实际 %T", value)
}

// parseTokens 解析 "128000" / "128K" / "1M" / "2G" / "1.5K"。
func parseTokens(text string) (Tokens, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return 0, nil
	}
	multiplier := 1.0
	switch {
	case strings.HasSuffix(strings.ToLower(trimmed), "k"):
		multiplier, trimmed = 1_000, trimmed[:len(trimmed)-1]
	case strings.HasSuffix(strings.ToLower(trimmed), "m"):
		multiplier, trimmed = 1_000_000, trimmed[:len(trimmed)-1]
	case strings.HasSuffix(strings.ToLower(trimmed), "g"):
		multiplier, trimmed = 1_000_000_000, trimmed[:len(trimmed)-1]
	}
	number, err := strconv.ParseFloat(strings.TrimSpace(trimmed), 64)
	if err != nil {
		return 0, fmt.Errorf("%q 不是合法的 token 数（可用 128K / 1M / 2G）：%w", text, err)
	}
	value := number * multiplier
	if value < 0 {
		return 0, fmt.Errorf("token 数不能为负：%q", text)
	}
	return Tokens(value), nil
}

// requestParams 返回这个模型要合并进请求体的参数。
//
// "reasoning_effort: off" 表示默认关闭思考：不把这个键发出去。
func (m ModelEntry) requestParams(kind string) map[string]any {
	if len(m.params) == 0 && len(m.ExtraBody) == 0 {
		return nil
	}
	out := map[string]any{}
	for key, value := range m.params {
		out[key] = value
	}
	for key, value := range m.ExtraBody {
		out[key] = value
	}
	if effort, ok := out["reasoning_effort"].(string); ok && effort == "off" {
		delete(out, "reasoning_effort")
	}
	// Anthropic 不认 reasoning_effort（顶层未知字段会 400）。
	//
	// 各家的思考参数位置不同：OpenAI 兼容协议用顶层的 reasoning_effort，
	// Anthropic 用 output_config.effort。配置里统一写 reasoning_effort
	// （最直观），在这里按协议搬到正确的位置 —— 不然用户得为每个协议
	// 记一套写法，写错了还只看到 400。
	if kind == string(providers.KindAnthropic) {
		if effort, ok := out["reasoning_effort"].(string); ok && effort != "" {
			delete(out, "reasoning_effort")
			config, _ := out["output_config"].(map[string]any)
			if config == nil {
				config = map[string]any{}
			}
			if _, set := config["effort"]; !set {
				config["effort"] = effort
			}
			out["output_config"] = config
		}
	}
	return out
}

// Defaults 返回内置默认值。
func Defaults() Config {
	return Config{
		MaxToolRounds: 12,
		// bash 始终可用（allow_shell 已取消，见字段注释）。
		//
		// 在 Defaults 里显式置 true 而不是依赖零值：好几处下游代码仍在读
		// 这个字段（路径工具的工作区限制等），零值 false 会让它们走到
		// "工作区内修改"那条分支 —— 而那条分支已经没有对应的工具了。
		AllowShell: true,
		// 默认给模型看用量：这是**只增不减**的信息量（一轮一行），
		// 而它能明显减少"上下文快满了还在堆输出"的情况。
		StatusLine: true,
		// 默认只给模型 shell 一个工具（对齐 FreeHand 的形态）。
		//
		// 这个默认值是**刻意选的**，不是"顺手"：工具越多，系统提示与 schema
		// 越长、模型在"该用哪个工具"上的开销越大，而能力强的模型用一个 shell
		// 就能组合出读写、检索、跑测试。
		//
		// 其它工具的代码都还在：配置里写 `minimal_tools: false` 就整套回来。
		MinimalTools: true,
	}
}

// Load 读取配置文件（不存在时不报错），然后应用环境变量与命令行覆盖。
func Load(path string, args []string) (Config, error) {
	cfg := Defaults()
	if path == "" {
		path = DefaultPath()
	}
	if data, err := os.ReadFile(path); err == nil {
		if err := decode(path, data, &cfg); err != nil {
			return cfg, err
		}
	} else if !os.IsNotExist(err) {
		return cfg, fmt.Errorf("读取配置文件 %s 失败：%w", path, err)
	}
	// allow_shell 已取消：**强制**为 true，忽略配置文件里的旧值。
	//
	// 为什么要在解码后显式覆盖而不是只改 Defaults：旧配置文件里写着
	// allow_shell: false，解码会把它盖掉，下游的路径逻辑就会走"限制在
	// 工作区内"的分支 —— 而那些工具其实已经不在表里，纯属死代码里的陷阱。
	cfg.AllowShell = true

	applyEnv(&cfg)
	if err := applyArgs(&cfg, args); err != nil {
		return cfg, err
	}
	if cfg.Workspace == "" {
		if wd, err := os.Getwd(); err == nil {
			cfg.Workspace = wd
		}
	}
	if cfg.DataDir == "" {
		cfg.DataDir = DefaultDataDir()
	}
	if err := cfg.validateHosts(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// validateHosts 检查地址簿：名字唯一、地址不为空。
//
// 不在这里校验 tailcat 地址的具体形态（那属于 tcnet 的事，而且地址格式
// 是 tailcat 自己定的）；这里只拦“根本不可能可用”的配置错误，让错误在
// 启动时就报出来，而不是等到用户点连接才失败。
func (c *Config) validateHosts() error {
	seen := make(map[string]bool, len(c.Hosts))
	for i, host := range c.Hosts {
		name := strings.TrimSpace(host.Name)
		if name == "" {
			return fmt.Errorf("hosts 第 %d 条没有 name", i+1)
		}
		if seen[name] {
			return fmt.Errorf("hosts 里名字 %q 重复了（名字就是 --host 的取值，必须唯一）", name)
		}
		seen[name] = true
		if strings.TrimSpace(host.Tailcat) == "" {
			return fmt.Errorf("hosts 里的 %q 没有 tailcat 地址（执行端启动时会打印 tc… 开头的那串）", name)
		}
	}
	return nil
}

// decode 按扩展名解析配置：.yaml/.yml 用 YAML，其它（默认 .toml）用 TOML。
func decode(path string, data []byte, cfg *Config) error {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".yaml", ".yml":
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return fmt.Errorf("解析配置文件 %s 失败：%w", path, err)
		}
	default:
		if err := toml.Unmarshal(data, cfg); err != nil {
			return fmt.Errorf("解析配置文件 %s 失败：%w", path, err)
		}
	}
	return nil
}

// applyEnv 应用环境变量覆盖。
func applyEnv(cfg *Config) {
	// SIMPLE_AGENT_ALLOW_SHELL 已被忽略（allow_shell 取消，bash 恒可用）。
	//
	// 保留对它的**识别**（不报错、不警告）是为了兼容老脚本 —— 但不再写回
	// cfg.AllowShell：那个字段现在恒为 true，被环境变量改成 false 会让
	// 下游的路径逻辑走到"限制在工作区内"的分支（那些工具其实已经不在表里了）。
	if v, ok := os.LookupEnv("SIMPLE_AGENT_ALLOW_SHELL"); ok {
		if _, recognized := parseBool(v); !recognized {
			log.Printf("提示：SIMPLE_AGENT_ALLOW_SHELL=%q 无法识别；该开关已取消，bash 始终可用", v)
		}
	}
	if v, ok := os.LookupEnv("SIMPLE_AGENT_DATA"); ok && v != "" {
		cfg.DataDir = v
	}
	// 界面语言：环境变量覆盖配置文件（优先级：环境变量 > 配置 > auto）
	if v, ok := os.LookupEnv("SIMPLE_AGENT_LANG"); ok && strings.TrimSpace(v) != "" {
		cfg.Language = v
	}
	if v, ok := os.LookupEnv("SIMPLE_AGENT_MAX_TOOL_ROUNDS"); ok {
		if n, err := parsePositive(v); err == nil {
			cfg.MaxToolRounds = n
		}
	}
}

// applyArgs 解析命令行参数。
func applyArgs(cfg *Config, args []string) error {
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--allow-shell", "--no-shell":
			// **静默吞掉**（不再影响行为）：bash 现在始终可用，见 AllowShell 的注释。
			//
			// 为什么不直接删掉这两个 case：删了会掉进下面的 default 分支，直接
			// 返回「未知参数」错误 —— 任何还在传 --allow-shell 的老启动脚本会
			// 立刻起不来。静默接受既兼容老脚本，也不误导人以为它还有用
			// （--help 里已经移除这两行）。
		case "--no-web":
			cfg.DisableWebFetch = true
		case "--workspace", "-w":
			if i+1 >= len(args) {
				return fmt.Errorf("%s 需要一个路径参数", args[i])
			}
			i++
			cfg.Workspace = args[i]
		case "--config", "-c":
			// 配置文件路径由调用方处理，这里只吃掉参数
			if i+1 >= len(args) {
				return fmt.Errorf("%s 需要一个路径参数", args[i])
			}
			i++
		case "--help", "-h":
			return ErrHelp
		default:
			if strings.HasPrefix(args[i], "-") {
				return fmt.Errorf("未知参数：%s", args[i])
			}
		}
	}
	return nil
}

// ErrHelp 表示用户请求帮助。
var ErrHelp = fmt.Errorf("help")

// Help 返回用法说明。
func Help() string {
	return `simple-agent — 本地桌面 AI 助手

用法：simple-agent [选项]

选项：
  --listen ADDR      作为执行端监听，**与本地界面并存**：本地照常使用（会话、
                     数据目录锁都在），同时允许远端展示端连进来。
                     默认建议只监听回环（127.0.0.1:7801），对外访问用隧道
                     注意：不带 --token 时直连没有认证——监听非回环地址时，
                     任何能连上的人都能操作这个执行端（执行命令、修改文件）
  --connect ADDR     作为展示端连接执行端（与本地模式互斥：不写会话日志、不拿单实例锁）
                     与 --listen 不同：它让本进程**变成**展示端，而不是"额外提供服务"
  --relay ADDR       把本进程作为执行端注册到 relay（断线会自动重连并重新注册）
  --route HOSTID     展示端经 relay 转发（与 --connect 一起用：--connect RELAY --route ID）
  --token TOKEN      访问口令，同时用于两处（写同一个值即可）：
                     ① relay 这一段：relay / 执行端 / 展示端三处必须一致；
                     ② 直连执行端（--listen）：展示端 --connect 时也要带同一个口令。
                     不带 --token 时 --listen 仍是无认证的（只建议在回环/隧道里用）。
                     注意：它不加密流量，只做口令校验
  --headless         不创建窗口，只作为执行端运行（配合 --listen / --relay）
  --tailcat          执行端额外开一条 tailcat 入口（**与 --listen 并存**）：
                     不占本机端口、不要公网 relay，
                     启动时打印一个 tc… 地址（写进 <data_dir>/tailcat/address.txt），
                     展示端用 --connect tc… 填这个地址就能跨网连（WireGuard 加密，
                     先尝试 P2P 直连，打不通退回 DERP）。隧道内端口默认 7801，
                     可用 --listen :PORT 改。链路已由 WireGuard 加密，不套 TLS
  --tc-key NAME      tailcat 执行端密钥名（默认 default，存在 <data_dir>/tailcat/
                     NAME.private.json）。**地址由密钥决定**：删掉密钥就换新地址
  --tc-allow KEY     只允许指定的展示端接入（nodekey:…，可写多次；不写 = 知道
                     地址的都能连，此时一定要配 --token）
  --tc-print-address 打印当前密钥对应的 tailcat 地址然后退出（不联网、不建隧道）。
                     地址由密钥决定：执行端正在跑也能查，用来确认"地址固定了没"
  --host NAME        展示端连接 hosts 地址簿里的某台执行端（见配置文件 hosts:）
                     （也可直接 --connect tc…:7801；两者都走 tailcat）
  --name NAME        执行端在 relay 上的名字（默认主机名；同名会被 relay 拒绝）
  --net-log          打印网络收发日志（每个包的 kind/字节数，排查连接用）
  --tls              开启传输加密（服务端）：证书自动生成到 <data_dir>/tls/ 并复用，
                     启动时打印指纹；客户端用 --tls-fingerprint 校验
  --tls-cert FILE    显式指定证书 PEM（不用自动生成的）
  --tls-key FILE     显式指定私钥 PEM
  --tls-fingerprint FP  开启传输加密（客户端）：只接受证书指纹完全一致的 relay
                     （十六进制，可带冒号）。不做 CA 校验，等于"只信任这一台"
  --tls-print-fingerprint  生成/读取证书并打印指纹后退出，方便填到客户端
                     注意：默认不启用加密；加密与 --token 互不替代，建议同时用
  relay              子命令：simple-agent relay --listen 0.0.0.0:7900 --token 口令，只做帧转发
  --no-web             关闭 web_fetch（联网抓取网页；默认开启）
  --workspace, -w DIR  工作区根目录（默认当前目录；相对路径与默认搜索目录的基准）
  --config, -c FILE    配置文件路径（默认见下）
  --help, -h           显示本说明

配置文件：` + DefaultPath() + `
  （YAML 格式；旧版 simple-agent.toml 仍然能读）

地址簿（tailcat 模式下的"执行端列表"，取代 relay 的自动发现）：
  hosts:
    - name: 书房
      tailcat: tcXXXXXXXXXXXXXXXXXXXX          # 执行端启动时打印的地址
      token: 同一个口令                         # 执行端的 --token

环境变量：
  DEEPSEEK_API_KEY / OPENAI_API_KEY / ANTHROPIC_API_KEY / MOONSHOT_API_KEY
  ZHIPU_API_KEY / DASHSCOPE_API_KEY     提供商凭据
  DEEPSEEK_API_KEY                      web_search 用（没配就不注册该工具；web_fetch 不需要）
  SIMPLE_AGENT_MAX_TOOL_ROUNDS=N        工具轮数上限
  SIMPLE_AGENT_DATA=DIR                 数据目录
  SIMPLE_AGENT_LANG=auto|zh|en          界面语言（默认 auto，跟随系统）
  SIMPLE_AGENT_TC_VERBOSE=1            打开 tailcat 自身的调试输出（DERP/打洞明细；
                                       桌面上 --net-log 也会打开它）
`
}

// DefaultPath 返回默认配置文件路径（当前目录优先，其次是配置目录）。
func DefaultPath() string {
	// 先看当前目录，再看用户配置目录；每一处按 yaml → yml → toml（旧格式）找
	names := []string{"simple-agent.yaml", "simple-agent.yml", "simple-agent.toml"}
	for _, base := range configDirs() {
		for _, name := range names {
			candidate := filepath.Join(base, name)
			if _, err := os.Stat(candidate); err == nil {
				return candidate
			}
		}
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "simple-agent", "simple-agent.yaml")
	}
	return "simple-agent.yaml"
}

// configDirs 返回查找配置文件的目录（当前目录优先）。
func configDirs() []string {
	var dirs []string
	if wd, err := os.Getwd(); err == nil {
		dirs = append(dirs, wd)
	}
	if dir, err := os.UserConfigDir(); err == nil {
		dirs = append(dirs, filepath.Join(dir, "simple-agent"))
	}
	return dirs
}

// DefaultDataDir 返回默认数据目录。
func DefaultDataDir() string {
	if v, ok := os.LookupEnv("SIMPLE_AGENT_DATA"); ok && v != "" {
		return v
	}
	if runtime.GOOS == "linux" {
		if xdg, ok := os.LookupEnv("XDG_DATA_HOME"); ok && xdg != "" {
			return filepath.Join(xdg, "simple-agent")
		}
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, ".local", "share", "simple-agent")
		}
	}
	if dir, err := os.UserConfigDir(); err == nil {
		return filepath.Join(dir, "simple-agent")
	}
	return "simple-agent-data"
}

// Registry 把配置（含 providers 覆盖）转成提供商注册表。
//
// 覆盖按 ID 排序后应用：TOML 的 map 遍历顺序随机，排序让结果可复现。
func (c Config) Registry() *providers.Registry {
	registry := providers.NewRegistry()
	registry.ActiveProvider = c.ActiveProvider
	registry.ActiveModel = c.ActiveModel
	registry.SystemPrompt = c.SystemPrompt
	registry.AllowShell = c.AllowShell

	ids := make([]string, 0, len(c.Providers))
	for id := range c.Providers {
		ids = append(ids, id)
	}
	sort.Strings(ids)

	overrides := make([]providers.Override, 0, len(ids))
	for _, id := range ids {
		item := c.Providers[id]
		specs := make([]providers.ModelSpec, 0, len(item.Models))
		for _, model := range item.Models {
			specs = append(specs, providers.ModelSpec{
				ID:               model.ID,
				Label:            model.Label,
				ContextWindow:    int(model.ContextWindow),
				MaxOutput:        int(model.MaxOutput),
				ReasoningEfforts: model.ReasoningEfforts,
				Vision:           model.Vision,
				ExtraBody:        model.requestParams(item.Kind),
				Cost:             model.Cost.resolve(),
			})
		}
		override := providers.Override{
			ID:           id,
			Label:        item.Label,
			Kind:         providers.Kind(item.Kind),
			BaseURL:      item.BaseURL,
			Models:       specs,
			ExtraBody:    item.ExtraBody,
			CacheControl: item.CacheControl.resolve(),
			IncludeUsage: item.IncludeUsage,
		}
		if item.APIKeyEnv != "" {
			env := item.APIKeyEnv
			override.APIKeyEnv = &env
		}
		overrides = append(overrides, override)
	}
	registry.ApplyOverrides(overrides)
	return registry
}

// parseBool 解析布尔环境变量；第二个返回值表示是否识别成功。
//
// 无法识别的值按 false 处理（默认拒绝，安全），但调用方会给出警告。
func parseBool(v string) (value bool, recognized bool) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off", "":
		return false, true
	}
	return false, false
}

// parsePositive 解析非负整数。用 strconv.Atoi 而不是 Sscanf：
// 后者会把 "12abc" 解析成 12，用户写错了也看不出来。
func parsePositive(v string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return 0, fmt.Errorf("需要非负整数：%w", err)
	}
	if n < 0 {
		return 0, fmt.Errorf("需要非负整数，实际 %d", n)
	}
	return n, nil
}
