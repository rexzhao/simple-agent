package driver_test

import (
	"strings"
	"testing"

	"simple-agent/internal/driver"
	"simple-agent/internal/providers"
	"simple-agent/internal/tools"
)

// 计量行里的 "~N tok/step" 必须等于**本轮**平均每步净重算量。
//
// 用用户的真实数字校验：一个 OpenAI 口径的回合里，每次请求 input=100000、
// cached=99186（净重算 814），跑 12 步 → 应显示 ~814 tok/step。
//
// 为什么这个字段重要：模型看不见"每多一次工具往返要重算多少"，就会把
// "cat、ls、再 cat" 拆成好几步。把成本摆在它眼前，是让它合并命令最直接
// 的手段（另一处是 bash 的 guidance）。
func TestStatusLineShowsPerStepCost(t *testing.T) {
	d, _ := newStatusDriver(t, driver.Options{StatusLine: true, Tools: tools.Builtin(true)})

	// 第一步：用户提问
	start := startStream(t, mustSend(t, d))
	messageID := start.MessageID

	// 每步都发一次真实 usage（OpenAI 口径：input 已含命中）
	feed := func() {
		applyEvents(t, d, messageID, providers.Event{
			Kind: providers.EventUsage, InputTokens: 100_000, CacheReadTokens: 99_186,
			CacheReported: true, InclusiveInput: true,
		})
	}
	// 用工具轮推动"步"：每轮回填一个工具结果就会开下一轮流
	for step := 0; step < 11; step++ {
		feed()
		applyEvents(t, d, messageID,
			providers.Event{Kind: providers.EventToolStart, Index: 0, ID: "c1", Name: "read"},
			providers.Event{Kind: providers.EventToolArgs, Index: 0, Delta: `{"file_path":"a.txt"}`},
			providers.Event{Kind: providers.EventToolEnd, Index: 0},
			providers.Event{Kind: providers.EventDone, StopReason: "tool_use"},
		)
		effects, err := d.ToolResults(messageID, []tools.ToolOutcome{
			{ID: "c1", Name: "read", Output: "内容"},
		})
		if err != nil {
			t.Fatal(err)
		}
		messageID = startStream(t, effects).MessageID
	}
	// 最后一步正常收尾
	feed()
	applyEvents(t, d, messageID,
		providers.Event{Kind: providers.EventText, Text: "完成"},
		providers.Event{Kind: providers.EventDone, StopReason: "stop"},
	)

	conv := d.Conversation()
	statuses := statusMessages(conv)
	if len(statuses) == 0 {
		t.Fatal("应写一条计量行")
	}
	line := textOf(statuses[len(statuses)-1])
	t.Logf("计量行：%s", line)
	if !strings.Contains(line, "~814 tok/step") {
		t.Fatalf("每步成本应为 ~814 tok/step：%s", line)
	}
}

// 只有 1 步时不显示（没有可比的平均值，只会是噪声）。
func TestNoPerStepCostOnSingleStep(t *testing.T) {
	d, _ := newStatusDriver(t, driver.Options{StatusLine: true})
	runOneTurn(t, d, "问题", "回答")
	statuses := statusMessages(d.Conversation())
	if len(statuses) == 0 {
		t.Fatal("应写一条计量行")
	}
	if line := textOf(statuses[len(statuses)-1]); strings.Contains(line, "tok/step") {
		t.Fatalf("单步不该显示每步成本：%s", line)
	}
}
