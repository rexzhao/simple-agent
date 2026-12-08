package driver_test

import (
	"strings"
	"testing"

	"simple-agent/internal/conversation"
	"simple-agent/internal/driver"
	"simple-agent/internal/providers"
	"simple-agent/internal/tools"
)

// 价格口径：美元/百万 token，与 pi 的 ModelCostRates 一致。
//
// 用 deepseek-v4.1-flash 的真实价目（pi catalog: providers/deepseek.ts）：
//
//	input 0.3 / output 1.2 / cacheRead 0.006 / cacheWrite 0
var deepseekFlashCost = providers.ModelCost{
	Input: 0.3, Output: 1.2, CacheRead: 0.006, CacheWrite: 0,
}

// 花费要从**累计用量 × 单价**算出来，缓存命中按 cache_read 单价计价。
//
// 这里用 **Anthropic 口径**（InclusiveInput=false）：input_tokens 是未命中部分。
func TestCostCalculatedFromUsage(t *testing.T) {
	d, _ := newCostDriver(t, deepseekFlashCost)

	// Anthropic 口径：未命中 1,000 + 命中 9,000，输出 2,000
	runCostTurn(t, d, 1_000, 2_000, 9_000, false)

	cost, configured := d.TotalCostUSD()
	if !configured {
		t.Fatal("配了价格就该 configured=true")
	}
	want := (1000*0.3 + 9000*0.006 + 2000*1.2) / 1_000_000
	if diff := cost - want; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("花费不对：得到 %.12f，期望 %.12f", cost, want)
	}
}

// OpenAI 口径（InclusiveInput=true）：InputTokens **已含**命中部分。
//
// 同样的 10,000 输入里 9,000 命中，未命中只有 1,000 —— 花费必须与
// Anthropic 口径的等价输入算出同一个数（口径不同、事实相同）。
func TestCostHandlesInclusiveInput(t *testing.T) {
	anthropicSide, _ := newCostDriver(t, deepseekFlashCost)
	runCostTurn(t, anthropicSide, 1_000, 2_000, 9_000, false) // 未命中 1000 + 命中 9000

	openaiSide, _ := newCostDriver(t, deepseekFlashCost)
	runCostTurn(t, openaiSide, 10_000, 2_000, 9_000, true) // 总 10000，其中命中 9000

	left, _ := anthropicSide.TotalCostUSD()
	right, _ := openaiSide.TotalCostUSD()
	if diff := left - right; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("两种口径描述同一事实，花费应相同：Anthropic %.12f vs OpenAI %.12f", left, right)
	}
}

// **回归**：Anthropic 口径下不能把 InputTokens 当"已含命中"再减一次。
//
// 真实 bug：那样算 freshInput = 74 - 2560 < 0 → 截断成 0，未命中的输入
// 被当成免费，花费凭空偏低；计量行还会打出 `total in 74 (cached 2,560)`
// 这种"命中比总数还大"的数字。
func TestAnthropicUsageNotDoubleSubtracted(t *testing.T) {
	d, _ := newCostDriver(t, deepseekFlashCost)
	runCostTurn(t, d, 1_000, 0, 9_000, false)

	// 未命中 1000 要按 0.3 计价：1000 × 0.3 / 1e6 = 0.0003
	cost, _ := d.TotalCostUSD()
	if cost < 0.0003 {
		t.Fatalf("未命中的输入被当成免费了：%.12f（应 ≥ 0.0003）", cost)
	}
}

// 计量行里的"总输入"必须 ≥ 命中数（口径统一的直接体现）。
func TestStatusLineTotalInputCoversCached(t *testing.T) {
	d, _ := newCostDriver(t, deepseekFlashCost)
	runCostTurn(t, d, 74, 0, 2_560, false) // 极端：未命中很少、命中很多

	text := d.StatusLineText()
	// 解析出 total in 与 cached 两个数，断言前者不小于后者
	total := numberAfter(t, text, "total in ")
	cached := numberAfter(t, text, "cached ")
	if total < cached {
		t.Fatalf("总输入 (%d) 小于命中数 (%d)，口径没统一：%q", total, cached, text)
	}
}

// **没配价格就不显示**：configured=false，计量行里也不出现 $。
func TestCostHiddenWhenNotConfigured(t *testing.T) {
	d, _ := newCostDriver(t, providers.ModelCost{})
	runCostTurn(t, d, 10_000, 2_000, 0, true)

	if _, configured := d.TotalCostUSD(); configured {
		t.Fatal("没配价格时不该 configured")
	}
	text := d.StatusLineText()
	if strings.Contains(text, "$") {
		t.Fatalf("没配价格时计量行不能出现花费：%q", text)
	}
}

// 配了价格时，计量行要带金额（模型据此判断花了多少）。
func TestStatusLineShowsCost(t *testing.T) {
	d, _ := newCostDriver(t, deepseekFlashCost)
	runCostTurn(t, d, 100_000, 10_000, 0, true)

	text := d.StatusLineText()
	if !strings.Contains(text, "$") {
		t.Fatalf("配了价格时计量行应带花费：%q", text)
	}
}

// 计量行对齐 FreeHand：cached 给**绝对 token 数**（不是百分比）。
func TestStatusLineUsesAbsoluteCachedTokens(t *testing.T) {
	d, _ := newCostDriver(t, deepseekFlashCost)
	runCostTurn(t, d, 1_000, 2_000, 9_000, false)

	text := d.StatusLineText()
	if !strings.Contains(text, "cached 9,000") {
		t.Fatalf("应给缓存命中的绝对 token 数：%q", text)
	}
	if strings.Contains(text, "cached 90%") {
		t.Fatalf("不该再给百分比（上下文小时没信息量）：%q", text)
	}
}

// 金额格式化：小额三位小数（否则一次请求永远显示 $0.00）。
func TestFormatCostUSD(t *testing.T) {
	cases := map[float64]string{
		0:      "$0.000",
		0.0012: "$0.001",
		0.5:    "$0.500",
		1:      "$1.00",
		12.345: "$12.35",
	}
	for value, want := range cases {
		if got := driver.FormatCostUSD(value); got != want {
			t.Fatalf("FormatCostUSD(%v) = %q，期望 %q", value, got, want)
		}
	}
}

// 花费按累计重算，不是累加浮点：多轮之后总量必须精确。
func TestCostIsRecomputedNotAccumulated(t *testing.T) {
	d, _ := newCostDriver(t, deepseekFlashCost)
	const turns = 5
	for turn := 0; turn < turns; turn++ {
		runCostTurn(t, d, 5_000, 1_000, 5_000, false) // 未命中 5000 + 命中 5000
	}
	cost, _ := d.TotalCostUSD()
	fresh := float64(turns * 5_000)
	cached := float64(turns * 5_000)
	output := float64(turns * 1_000)
	want := (fresh*deepseekFlashCost.Input +
		cached*deepseekFlashCost.CacheRead +
		output*deepseekFlashCost.Output) / 1_000_000
	if diff := cost - want; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("多轮累计花费不对：得到 %.12f，期望 %.12f", cost, want)
	}
}

func newCostDriver(t *testing.T, cost providers.ModelCost) (*driver.Driver, *conversation.Conversation) {
	t.Helper()
	conv := conversation.New("ctx-cost")
	d := driver.New(conv, driver.Options{
		Selection:     providers.Selection{ProviderID: "fake", Model: "m"},
		SystemPrompt:  "你是助手",
		Tools:         tools.Builtin(false),
		ContextWindow: 200_000,
		StatusLine:    true,
		Cost:          cost,
	})
	return d, conv
}

// runCostTurn 跑完一轮，灌入指定用量。
//
// inclusive 决定口径：true = OpenAI（InputTokens 含命中），
// false = Anthropic（InputTokens 是未命中部分）。
func runCostTurn(t *testing.T, d *driver.Driver, input, output, cached int, inclusive bool) {
	t.Helper()
	effects, err := d.Send("你好")
	if err != nil {
		t.Fatal(err)
	}
	messageID := ""
	for _, effect := range effects {
		if start, ok := effect.(driver.StartStream); ok {
			messageID = start.MessageID
		}
	}
	if messageID == "" {
		t.Fatal("没有 StartStream")
	}
	applyEvents(t, d, messageID,
		providers.Event{Kind: providers.EventUsage,
			InputTokens: input, OutputTokens: output, CacheReadTokens: cached,
			CacheReported: true, InclusiveInput: inclusive},
		providers.Event{Kind: providers.EventText, Text: "ok"},
		providers.Event{Kind: providers.EventDone, StopReason: "stop"},
	)
}

// numberAfter 从文本里取 "prefix" 后面那个带千分位的整数。
func numberAfter(t *testing.T, text, marker string) int {
	t.Helper()
	index := strings.Index(text, marker)
	if index < 0 {
		t.Fatalf("文本里找不到 %q：%q", marker, text)
	}
	rest := text[index+len(marker):]
	digits := 0
	for _, r := range rest {
		if r >= '0' && r <= '9' {
			digits = digits*10 + int(r-'0')
			continue
		}
		if digits > 0 {
			break
		}
	}
	return digits
}
