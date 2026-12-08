// Package host 是界面与"执行端"之间的唯一接口层。
//
// 为什么要有这一层：远程模式下，会话状态、日志、blob、工具执行、模型凭据都在
// **执行端**，展示端只是复现它的状态并发送命令。如果 uiapp 继续直接调用
// `driver`/`store`，那远端就必须再写一套界面逻辑，"完整复现"就不可能保证。
//
// 现在 uiapp 只依赖 `Host`：
//   - 本包提供 `Local`（进程内直接调用，单机模式与执行端都用它）；
//   - 远程实现（P2）会在同一个接口后面，把读请求转发给本地镜像、把命令塞进连接。
//
// 接口按"读 / 写"分开：
//   - 读：全部读本地状态，不产生任何网络等待；
//   - 写：一律 `Submit(Command)`，立即返回 CmdID，结果通过 `Subscribe` 的
//     `Change{Kind:"cmdResult"}` 回到界面线程（单机实现也遵循同样语义）。
package host

import (
	"context"
	"encoding/json"
	"sync"

	"simple-agent/internal/approval"
	"simple-agent/internal/conversation"
	"simple-agent/internal/message"
	"simple-agent/internal/providers"
	"simple-agent/internal/store"
	"simple-agent/internal/tools"
	"simple-agent/internal/web"
)

// Runtime 是执行端需要的外部能力：发流、跑工具。
//
// 与 uiapp 原来的 Runtime 同签名，因此测试里的假实现可以直接复用。
type Runtime interface {
	OpenStream(ctx context.Context, sel providers.Selection, req providers.ChatRequest) (<-chan providers.Event, error)
	RunTools(ctx context.Context, tc *tools.ToolContext, calls []tools.Call) []tools.ToolOutcome
}

// Config 是执行端的配置（模型、工具权限、工作区、存储、文案）。
type Config struct {
	Runtime Runtime

	Selection    providers.Selection
	SystemPrompt string
	AllowShell   bool
	// WebFetch 决定是否注册 web_fetch（默认开启，配置里可以关掉）。
	//
	// 与 AllowShell 分开：抓网页不执行任何东西、也不要凭据，风险量级与跑命令
	// 不同，不该绑在同一个开关上。
	WebFetch bool
	// Searcher 是 web_search 的后端。nil 或没配凭据时不注册那个工具
	// （抓取不需要凭据，搜索要走 DeepSeek Search API 才需要）。
	Searcher *web.Searcher
	// Token 是执行端自己的访问口令（`--listen` 模式下由 `--token` 指定）。
	//
	// 与 relay 的 token 是两套：relay 保护"经过 relay 这一跳"，这里保护
	// "直连执行端这一跳"。为空表示不校验（保持原来的开放行为）。
	Token string
	// Name 是本机作为执行端对外显示的名字（握手时告诉展示端）。
	//
	// 为空时用操作系统的机器名：界面上"当前连的是哪台"就靠它，
	// 以前写死成 "local" 会让展示端完全分不清连的是谁。
	Name          string
	Workspace     string
	MaxToolRounds int
	ContextWindow int

	// MinimalTools 只注册 shell 工具（见 tools.Options.Minimal）。
	//
	// 与 driver 侧同源：driver 拿它生成给模型的清单，执行端拿它构造执行表，
	// 两边不一致就会出现"清单里有、调用说未知工具"。
	MinimalTools bool
	// ContextEditing 注册上下文编辑工具（删消息 / 修剪工具输出 / 检索归档）。
	//
	// 由执行端按"有没有数据目录"决定：没有数据目录就无处归档，
	// 而"无损"是硬约束 —— 那种情况下宁可不给这些工具。
	ContextEditing bool
	// StatusLine 在每次请求末尾追加一行用量（见 driver.Options.StatusLine）。
	StatusLine bool

	WindowFor    func(providers.Selection) int
	MaxOutputFor func(providers.Selection) int
	// CostFor 返回选中模型的价格（美元/百万 token）。
	//
	// nil 或返回零值 = 没配价格 → 不显示花费、也不在计量行里注入 cost。
	CostFor func(providers.Selection) providers.ModelCost
	// ProtocolFor 返回选中模型的**协议**（providers.KindOpenAI / KindAnthropic）。
	//
	// 为什么要传到 driver：缓存命中的分母在两家协议下不同（OpenAI 的
	// prompt_tokens 已含命中，Anthropic 的 input_tokens 不含）。这个口径
	// 必须跟着 selection.changed 一起落盘，否则重放旧会话时无从判断 ——
	// 实测一个 OpenAI 会话重放后命中率从 99.01% 显示成 49.75%。
	//
	// nil 表示未知（测试、老配置）：那时退回按数字推断（见 driver.InputExcludesCache）。
	ProtocolFor func(providers.Selection) providers.Kind
	EffortFor   func(providers.Selection) string
	VisionFor   func(providers.Selection) bool

	DisableAutoCompact bool

	Blobs   *store.Blobs
	Catalog *store.Catalog

	// NewID 生成会话 id（测试可注入；不能用"列表长度 + 1"）。
	NewID func() string
	// Post 把函数投递到执行端主线程（生产是 win.Update；测试直接执行）。
	Post func(func())
	// Tr 查文案（通知、错误原因要跟界面同一种语言）。
	Tr func(key string, args ...any) string
	// Title 是新会话的默认标题（空则用 Tr("session.defaultTitle")）。
	Title string

	// Approvals 是「等待用户确认」队列（可空）。
	//
	// 由 main 创建后注入：执行端网络层（`admitViewer`）往里塞事项，
	// 本层负责把它变成下发结构（Approvals()）并广播变更。
	//
	// **注入而不是本地 new**：网络层也要用同一个实例 —— 它早于 Local
	// 创建（要装 TLS 拨号钩子），所以在 main 里先建好再分发。
	Approvals *approval.Queue

	// RingLimit 是断线续传 ring 的条数上限（0 = 默认 2000；测试可注入很小的值）。
	RingLimit int

	// Deferred 为真时，Submit 只把命令排进 Post 队列，到下一次主线程 drain 才执行。
	//
	// 单机默认同步执行（没有网络往返，也便于现有测试"发送后立刻断言"）；
	// 测试用 Deferred 跑一组用例来守住**异步语义**——命令返回不代表已经生效，
	// 失败原因只能经 cmdResult 回来。远程实现天然是 deferred 的。
	Deferred bool

	// Efforts 按模型返回可选思考档位（切换模型时判断当前档位是否还合法）。
	// nil 表示"不校验"。**必须在 NewLocal 之前给**：恢复会话时就要用它判断
	// 重放出来的档位在新模型下是否仍合法。
	Efforts func(providers.Selection) []string

	// Models 是本执行端对外公布的模型/档位列表（展示端的选择器照它显示）。
	// 由入口按配置生成（生产在 main.go 的 providerChoices）。
	Models []ProviderChoice
}

// HostInfo 描述一个执行端。
type HostInfo struct {
	// ID 是执行端实例 id（重启会变）。
	ID string
	// Name 是显示名（机器名/自定义名）。
	Name string
	// Local 表示这是进程内的执行端。
	Local bool
	// AllowShell 是**执行端**的 allow_shell 设置。
	//
	// 展示端不能用自己进程的配置来显示权限：执行端开了命令执行、展示端没开
	// （或反之，--connect 模式根本不读本地配置），标签就会骗人。远程模式下这个
	// 值来自握手（wire.Welcome.Capability），连上之前为 false（保守显示"不能"）。
	AllowShell bool
}

// Command 是一次操作请求。Payload 的具体类型由 Kind 决定（见 payloads.go）。
type Command struct {
	CmdID     string          `json:"cmd_id"`
	SessionID string          `json:"session_id,omitempty"`
	Kind      string          `json:"kind"`
	Payload   json.RawMessage `json:"payload,omitempty"`
}

// CmdResult 是命令的执行结果。
type CmdResult struct {
	CmdID string
	// Kind 是原命令的种类：Data 是 any，跨进程走 JSON 后要靠它还原成具体类型。
	Kind   string `json:"kind,omitempty"`
	OK     bool
	Error  string
	Notice string
	Data   any
	// Unknown 表示"命令已经发出去，但连接断了、结果未知"。
	//
	// 界面**不能**据此还原草稿：执行端可能已经执行了（再发一次会重复）。
	Unknown bool
}

// Change 是"有东西变了，请重绘"的通知；Kind 为 "cmdResult" 时带命令结果。
type Change struct {
	SessionID string
	Kind      string
	CmdID     string
	Result    CmdResult
	// Connected 用于 "connection" 类变化：true=已（重新）连上。
	Connected bool
	// Notice 是非命令类的一次性提示（例如"已被其他端停止"），显示用。
	Notice *Notice
}

// Notice 是一条只用于显示的提示（不写日志）。
type Notice struct {
	ID    string
	Level string // info / warn
	Text  string
	// After 是这条提示发生时 Conversation 里最后一个条目的 id（空表示在最前面）。
	// 展示端合并快照时按它插回原来的位置，保证"后连上来的端看到的顺序也一样"。
	After string `json:",omitempty"`
}

// Host 是 uiapp 眼里的"一个执行端"。
type Host interface {
	Info() HostInfo

	// 会话（读）
	Sessions() []SessionRef
	Session(id string) *Session
	// Active/SetActive 是"用户正在看哪个会话"（执行端也要知道：命令要落到它上面）。
	Active() *Session
	SetActive(id string)
	// StartupError 是启动时遇到的问题（空表示正常）。
	StartupError() string
	Subscribe(fn func(Change)) (cancel func())

	// Providers 是执行端的模型/档位列表（空表示还没同步到）。
	//
	// 展示端**必须**用这份列表：API Key 与模型配置只在执行端，按本机配置显示
	// 会让切模型的菜单指向执行端根本不存在的模型。
	Providers() []ProviderChoice

	// Approvals 返回执行端当前所有「等待用户确认」的事项。
	//
	// 与视图状态不同，这份数据**与会话无关**：审批是执行端级别的事
	// （对端指纹可信吗、现在能重启吗），viewer 刚连上还没有会话时也可能有。
	// 所以它不挂在 ViewState 上，而是独立的拉取方法。
	//
	// 变化通知走 `Change{Kind: "approvals"}` —— 收到后重新调一次本方法
	// 拉全量即可（与 refreshSessions / refreshTimeline 同一套模式）。
	Approvals() []ApprovalView

	// 会话（写）：异步提交，结果经 Subscribe 回来。
	Submit(cmd Command) (string, error)

	// blob 存取（远端按需拉取 + 本地缓存）。
	Blobs() BlobService

	Close() error
}

// ProviderChoice 是模型选择器里的一项提供商。
//
// 定义在 host 而不是 uiapp，是因为它现在要跨进程同步：执行端按自己的配置生成，
// 展示端只是照着显示（不能自己再算一遍）。
type ProviderChoice struct {
	ProviderID string   `json:"provider_id"`
	Label      string   `json:"label,omitempty"`
	Models     []string `json:"models,omitempty"`
	// Labels 是模型的显示名（key 是模型 id；没配就用 id）。
	Labels map[string]string `json:"labels,omitempty"`
	// Efforts 是每个模型支持的思考档位（key 是模型 id）。
	Efforts map[string][]string `json:"efforts,omitempty"`
}

// ProviderChoices 把注册表转成选择器要用的列表。
//
// 放在这里而不是 cmd 里，是为了能测：这段"配置里写了什么，界面上就该
// 显示什么"的判断曾经错过一次 —— Anthropic 的档位被无条件排除，
// 表现是"配了 reasoning_efforts，界面上却没有 effort 选项"。
//
// registry 为 nil 时返回空（headless 单测会用 nil 构造配置，
// 模型列表是可选信息，不该把启动路径搞崩）。
func ProviderChoices(registry *providers.Registry) []ProviderChoice {
	if registry == nil {
		return nil
	}
	choices := make([]ProviderChoice, 0, len(registry.All()))
	for _, entry := range registry.Configured() {
		efforts := map[string][]string{}
		labels := map[string]string{}
		// 两个协议都支持思考档位，只是字段位置不同：
		//   OpenAI 兼容 → 顶层 reasoning_effort
		//   Anthropic   → output_config.effort
		// 配置层已经按 kind 搬过位置（见 ModelEntry.requestParams），
		// 所以这里**不按协议过滤**：配了档位就显示。
		for _, model := range entry.Config.Models {
			if len(model.ReasoningEfforts) > 0 {
				efforts[model.ID] = model.ReasoningEfforts
			}
			if model.Label != "" {
				labels[model.ID] = model.Label
			}
		}
		choices = append(choices, ProviderChoice{
			ProviderID: entry.Config.ID,
			Label:      entry.Config.Label,
			Models:     entry.Config.ModelIDs(),
			Labels:     labels,
			Efforts:    efforts,
		})
	}
	return choices
}

// SetEfforts 注入"按模型返回思考档位"的查询函数（构造后替换也支持）。
func (l *Local) SetEfforts(fn func(providers.Selection) []string) {
	if fn == nil {
		fn = func(providers.Selection) []string { return nil }
	}
	l.cfg.Efforts = fn
}

// SessionRef 是会话列表里的一项。
type SessionRef struct {
	ID        string
	Title     string
	Workspace string
	UpdatedAt int64
	// ProjectID/ProjectName 是会话所属的项目（来自项目档案）。
	//
	// 界面按它分组，不再自己拿 Workspace 反推 —— 项目顺序由
	// projects.json 决定，反推只能猜出名字，排不出顺序。
	// 空表示没有项目档案（内存后端、或还没登记）。
	ProjectID   string
	ProjectName string
	// Archived 表示会话已归档（不能再运行，恢复后才能继续）。
	Archived bool
	// MailUnread 是未读邮件数（0 表示没有）。
	//
	// 放在 SessionRef 而不是 RuntimeView：侧栏要在**没有打开会话**时也显示
	// 徽标，而 RuntimeView 只有当前会话有。展示端（Android）靠这个字段
	// 在会话列表上画未读标记。
	MailUnread int
	// ParentID 非空表示这个会话由另一个会话派生（侧栏折叠在父会话下）。
	//
	// 指向一个不存在的会话时（父会话被删了），界面按顶层显示。
	ParentID string
}

// OlderEntry 是归档里的一条消息（只用于显示）。
type OlderEntry struct {
	Message   message.Message
	Status    conversation.EntryStatus
	Reason    string
	CreatedAt int64
}

// OlderPage 是一页归档。
type OlderPage struct {
	Entries []OlderEntry
	// More 表示还有更早的页。
	More bool
	// Next 是下一页的游标（归档文件名）；More=false 时为空。
	//
	// 游标必须由**展示端**带回：执行端的会话是共享的，两个展示端各自翻页时
	// 不能共用一个"读到哪了"。
	Next string
}

// BlobService 是内容寻址存储的读写口（远端实现会带缓存）。
type BlobService interface {
	Put(data []byte) (string, error)
	Open(hash string) ([]byte, error)
	Has(hash string) bool
}

// LocalBlobs 把 *store.Blobs 适配成 BlobService。
type LocalBlobs struct{ Store *store.Blobs }

func (b LocalBlobs) Put(data []byte) (string, error)  { return b.Store.Put(data) }
func (b LocalBlobs) Open(hash string) ([]byte, error) { return b.Store.Open(hash) }
func (b LocalBlobs) Has(hash string) bool             { return b.Store.Has(hash) }

// subscribers 是"变化通知"的注册表（合并成一次重绘即可）。
type subscribers struct {
	mu    sync.Mutex
	next  int
	funcs map[int]func(Change)
}

func newSubscribers() *subscribers {
	return &subscribers{funcs: map[int]func(Change){}}
}

func (s *subscribers) add(fn func(Change)) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := s.next
	s.next++
	s.funcs[id] = fn
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		delete(s.funcs, id)
	}
}

func (s *subscribers) emit(change Change) {
	s.mu.Lock()
	list := make([]func(Change), 0, len(s.funcs))
	for _, fn := range s.funcs {
		list = append(list, fn)
	}
	s.mu.Unlock()
	for _, fn := range list {
		fn(change)
	}
}

// containsString 报告列表中是否包含某个值。
func containsString(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}
