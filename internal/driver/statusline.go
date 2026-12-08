package driver

import (
	"fmt"
	"os"
	"strings"
	"time"

	"simple-agent/internal/providers"
)

// 上下文计量：每轮结束时把**当时的**用量固化进历史一行。
//
// 参照 FreeHand（microsoft/FreeHand）的 status_line，但关键区别在于**固化**：
//
//	[status] turn 3 · context 82,000 / 128,000 tokens (64%) · total in 312,000 (cached 96%) · out 18,400 · 2.1 min in that turn
//
// 为什么必须固化（而不是"每轮现算、只放进本次请求"）：
//
//  1. **缓存**。prompt cache 比的是请求字节的公共前缀。每轮现算意味着这一行
//     的数字每轮都不同；它一旦落在历史末尾，那个位置下一轮就被新内容顶掉，
//     前缀从那里断开。实测（deepseek-v4.1-flash / Anthropic 协议）：
//     现算版稳定 **0%** 命中，固化版 **77~97%**。
//  2. **信息更准**。"当时的"数字才是模型需要的历史事实：它想判断"刚才那轮
//     花了多少、涨了多少"时，看的是轨迹，不是此刻的一个瞬时值。
//  3. **不可变**。历史只追加、写进去就不再改 —— 这是缓存命中与重放一致的
//     共同前提（重放出来的历史与在线跑出来的一模一样）。
//
// 代价：每轮多一条消息留在历史里（约 100 字节）。相比省下的重算开销可以
// 忽略；压缩时它作为普通消息被折叠，不影响语义。

// StatusLineText 构造这一行文本（不含时间戳，测试因此可断言）。
//
// 格式对齐 FreeHand 的 status_line（agent.py:1590）：
//
//	[harness] turn 3 | context 82,000 / 200,000 tokens | total in 312,000 (cached 289,000) out 18,400 | $0.42 | 6.1 min elapsed
//
// 三处刻意的对齐（都实测过对模型行为有用）：
//   - **cached 给绝对 token 数，不是百分比**：上下文只有 2000 token 时百分比
//     毫无信息量，绝对数则永远可读；
//   - **cost 有就写，没配就整段省略**（不写 $0.00，那是"免费"的意思）；
//   - **elapsed 用会话总时长**：模型据此判断"这件事已经做了多久"，比单轮耗时
//     更能提示该收敛。
//
// 用量口径与界面状态条一致：上下文用 TokensInUse（有真实 usage 时以它为基线），
// 累计值用 totalUsage（压缩后由快照接续，不会归零）。
func (d *Driver) StatusLineText() string {
	return d.statusLineText(0)
}

// statusLineText 是 StatusLineText 的实现；elapsed 是本回合耗时（0 = 未知/不显示）。
func (d *Driver) statusLineText(elapsed time.Duration) string {
	window := d.effectiveWindow()
	context := d.TokensInUse()
	contextPart := fmt.Sprintf("context %s", thousands(context))
	if window > 0 {
		contextPart = fmt.Sprintf("context %s / %s tokens (%d%%)",
			thousands(context), thousands(window), context*100/window)
	} else {
		contextPart += " tokens"
	}

	// caller 见 totalInputOf：两家协议的 InputTokens 语义不同，统一在那一处处理。
	//
	// 不统一的后果很荒诞：`total in 74 (cached 2,560)` —— 命中数比总数还大。
	parts := []string{
		fmt.Sprintf("[status] turn %d · step %d", d.turns, d.steps),
		contextPart,
	}
	if usage := d.totalUsage; usage.InputTokens > 0 || usage.OutputTokens > 0 {
		parts = append(parts,
			fmt.Sprintf("total in %s (cached %s)",
				thousands(totalInputOf(usage)), thousands(usage.CacheReadTokens)),
			"out "+thousands(usage.OutputTokens))
	}
	// 本轮平均**每步净重算**多少 token（≈ 每多一次工具往返的代价）。
	//
	// 为什么要给模型看这个数字：prompt cache 只省掉"已命中"的部分，每次
	// 工具往返新增的那一段必然重算，而且**要再过一遍模型**。实测一个 125 步
	// 的回合每步约 800 token —— 模型自己看不见这笔账，就会一路拆成
	// "cat / ls / 再 cat" 的小步。给一个可读的数字，它才可能主动合并命令。
	//
	// 口径：本轮新增未命中输入 / 本轮的请求数（步数）。用"未命中"而不是
	// "总输入"：命中的那部分是缓存价、几乎不花钱，模型该省的是重算量。
	//
	// 只在 >0 时出现：第一轮只有一次请求时这个数字没有信息量。
	if perStep, steps := d.roundCostPerStep(); steps > 1 {
		parts = append(parts, fmt.Sprintf("~%s tok/step", thousands(perStep)))
	}
	// 花费：没配价格就整段不出现（见 Options.Cost）。
	// 与界面状态条用**同一个格式化函数**，两边数字必须对得上（曾经一边
	// $0.00、一边 $0.001 —— 同一份数据两个写法，用户只会以为算错了）。
	if cost, ok := d.TotalCostUSD(); ok {
		parts = append(parts, FormatCostUSD(cost))
	}
	// 本回合耗时：与 FreeHand 的 "min elapsed" 同义。
	//
	// elapsed 由调用方传入（见 appendStatusMessage：必须在本回合 reset 之前取，
	// 否则永远算成 0）。这里**不再**去看 d.busy —— 走这条路的计量行是在回合
	// 结束后才写的，那时 busy 必然已是 Idle，那个条件恒为假，执行时间从来没
	// 出现过。
	//
	// 不足 1 秒显示 "0.0 min" 没有意义，直接省略。
	if elapsed >= time.Minute {
		parts = append(parts, fmt.Sprintf("%.1f min elapsed", elapsed.Minutes()))
	} else if elapsed >= time.Second {
		parts = append(parts, fmt.Sprintf("%ds elapsed", int(elapsed.Seconds())))
	}
	return strings.Join(parts, " · ")
}

// roundCostPerStep 返回本轮"平均每步净重算的输入 token"与本轮的请求数。
//
// 净重算量 = 本轮新增的总输入 − 新增的命中量（见 Usage.UnhitInputTokens）。
// 用 UnhitInputTokens 而不是自己减：两家协议口径不同，那里已经处理过。
//
// 为 0 或无法计算时返回 (0, 0)，调用方据此不显示。
func (d *Driver) roundCostPerStep() (int, int) {
	steps := d.steps - d.roundStepsAtStart
	if steps <= 1 {
		return 0, steps
	}
	delta := Usage{
		InputTokens:      d.totalUsage.InputTokens - d.roundUsageAtStart.InputTokens,
		CacheReadTokens:  d.totalUsage.CacheReadTokens - d.roundUsageAtStart.CacheReadTokens,
		CacheWriteTokens: d.totalUsage.CacheWriteTokens - d.roundUsageAtStart.CacheWriteTokens,
		// 口径跟着当前累计值走（同一个会话不会中途换协议）
		InclusiveInput: d.totalUsage.InclusiveInput,
	}
	unhit := delta.UnhitInputTokens()
	if unhit <= 0 {
		return 0, steps
	}
	return unhit / steps, steps
}

// statusLine 返回本轮要固化进历史的那一行（StatusLine 关闭时为空）。
//
// 保留这个名字是为了与 buildRequest 的调用点一致；它现在**不**参与请求组装，
// 而是在回合结束时被写成一条消息（见 appendStatusMessage）。
func (d *Driver) statusLine(elapsed time.Duration) string {
	if !d.opts.StatusLine {
		return ""
	}
	return d.statusLineText(elapsed)
}

// totalInputOf 返回"喂进模型的全部输入 token"。
//
// 两家协议口径不同，靠 Usage.InclusiveInput 明确区分（**不要靠猜字段**：
// Anthropic 在"整段命中、没有新写入"那一轮 cache_creation 恰好是 0，
// 猜错就会算出 `total in 74 (cached 2,560)` —— 命中比总数还大）：
//
//	OpenAI     prompt_tokens **已经包含**命中部分
//	           → 总量就是 InputTokens，不能再加
//	Anthropic  input_tokens 是**未命中**部分，命中与写入另计
//	           → 总量 = InputTokens + CacheReadTokens + CacheWriteTokens
func totalInputOf(usage Usage) int {
	if usage.InclusiveInput {
		return usage.InputTokens
	}
	return usage.InputTokens + usage.CacheReadTokens + usage.CacheWriteTokens
}

// costOf 按价格算累计花费（美元）。
//
// 单位约定与配置层一致：ModelCost 是**美元/百万 token**。
// 未配置价格（零值）返回 0，调用方据此**不显示**花费。
//
// 三档输入单价必须分开算（缓存命中比原价便宜一个数量级，混算会差好几倍）：
//
//	未命中输入 × Input + 命中缓存 × CacheRead + 写入缓存 × CacheWrite + 输出 × Output
//
// "未命中输入"两家口径不同，见 Usage.InclusiveInput：
//
//	OpenAI     InputTokens 含命中部分 → 要减掉
//	Anthropic  InputTokens 就是未命中部分 → 直接用
func costOf(usage Usage, cost providers.ModelCost) float64 {
	if !cost.Configured() {
		return 0
	}
	// 分母是 1e6：价格按百万 token 报价。
	const perMillion = 1_000_000.0
	freshInput := usage.InputTokens
	if usage.InclusiveInput {
		freshInput -= usage.CacheReadTokens
	}
	if freshInput < 0 {
		freshInput = 0
	}
	total := float64(freshInput)*cost.Input +
		float64(usage.CacheReadTokens)*cost.CacheRead +
		float64(usage.CacheWriteTokens)*cost.CacheWrite +
		float64(usage.OutputTokens)*cost.Output
	return total / perMillion
}

// TotalCostUSD 返回会话累计花费（美元）。未配置价格时返回 0 与 false。
func (d *Driver) TotalCostUSD() (float64, bool) {
	if !d.opts.Cost.Configured() {
		return 0, false
	}
	return d.totalCostUSD, true
}

// FormatCostUSD 格式化美元金额（界面与计量行**共用**，避免两处不一致）。
//
// 小额（<$1）给三位小数：一次请求可能只有 $0.004，按两位显示就恒等于 $0.00，
// 用户会以为没在花钱。大额按两位（$12.34）—— 那时第三位已经没有意义。
func FormatCostUSD(value float64) string {
	if value < 0 {
		value = 0
	}
	if value < 1 {
		return fmt.Sprintf("$%.3f", value)
	}
	return fmt.Sprintf("$%.2f", value)
}

// calcCostForTest 暴露纯函数给测试用。
func CalcCostForTest(usage Usage, cost providers.ModelCost) float64 { return costOf(usage, cost) }

// TotalInputForTest 暴露 totalInputOf 给测试用。
func TotalInputForTest(usage Usage) int { return totalInputOf(usage) }

// cacheHitPercent 返回累计缓存命中率（百分数；没有可算的数据时返回 -1 = 不显示）。
//
// **口径只有一份**：直接转发 Usage.CacheHitBasisPoints（万分比 → 百分数）。
//
// 这里以前自己写成 `read * 100 / input`，与界面那份（三档相加）**并不相同** ——
// 注释却写着"与界面同一口径"。对 Anthropic 就是错的：input_tokens 不含缓存
// 读写，用分母 = input 会把命中率算得虚高（read 远大于 input）。
// 同一份数据两个算法，必然出现"同一个会话，状态条和计量行两个数字"。
func cacheHitPercent(usage Usage) int {
	points := usage.CacheHitBasisPoints()
	if points < 0 {
		return -1
	}
	return points / 100
}

// thousands 给整数加千分位（纯为可读性：128000 → "128,000"）。
func thousands(value int) string {
	text := fmt.Sprintf("%d", value)
	sign := ""
	if strings.HasPrefix(text, "-") {
		sign, text = "-", text[1:]
	}
	var out strings.Builder
	out.WriteString(sign)
	for index, digit := range text {
		if index > 0 && (len(text)-index)%3 == 0 {
			out.WriteByte(',')
		}
		out.WriteRune(digit)
	}
	return out.String()
}

// ThousandsForTest / CacheHitPercentForTest 暴露纯函数给测试用
// （与 EstimateTokensForTest 同一惯例：只读、无副作用）。
func ThousandsForTest(value int) string { return thousands(value) }

// CacheHitPercentForTest 见 cacheHitPercent。
func CacheHitPercentForTest(usage Usage) int { return cacheHitPercent(usage) }

// StreamMessageIDForTest 返回当前进行中的流所属消息 id（测试投喂事件用）。
func StreamMessageIDForTest(d *Driver) string {
	if d == nil || d.round == nil {
		return ""
	}
	return d.round.messageID
}

// cacheKeyOrEmpty 返回缓存粘性键；设置 SIMPLE_AGENT_NO_CACHE_KEY 时返回空串。
//
// 存在的意义只有排查：某些网关对不认识/多余字段的处理方式是"退化成不缓存"，
// 那样表现为命中率恒 0，而请求本身完全成功。留一个开关，出问题时一条命令
// 就能排除掉这个变量。
func cacheKeyOrEmpty(id string) string {
	if os.Getenv("SIMPLE_AGENT_NO_CACHE_KEY") != "" {
		return ""
	}
	return id
}
