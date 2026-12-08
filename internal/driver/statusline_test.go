package driver_test

import (
	"strings"
	"testing"
	"time"

	"simple-agent/internal/conversation"
	"simple-agent/internal/driver"
	"simple-agent/internal/message"
	"simple-agent/internal/providers"
	"simple-agent/internal/tools"
)

// 计量行要**固化进历史**：每轮结束写一条，之后永不改动。
//
// 这是本项目的核心取舍（见 statusline.go 的注释）：固化 ⇒ 历史只追加 ⇒
// 请求字节前缀稳定 ⇒ prompt cache 命中。实测固化版 77~97%，现算版 0%。
func TestStatusLineIsPersistedOncePerTurn(t *testing.T) {
	d, conv := newStatusDriver(t, driver.Options{StatusLine: true})

	// 第一轮
	runOneTurn(t, d, "第一个问题", "第一个回答")
	statuses := statusMessages(conv)
	if len(statuses) != 1 {
		t.Fatalf("一轮结束后应固化 1 条计量行，实际 %d 条", len(statuses))
	}
	if !strings.Contains(textOf(statuses[0]), "[status]") {
		t.Fatalf("内容应带 [status] 前缀：%q", textOf(statuses[0]))
	}
	if statuses[0].Role != message.RoleUser {
		t.Fatalf("计量行用 user 角色（两家协议都接受）：%q", statuses[0].Role)
	}

	// 第二轮：再加一条，**且第一条不变**
	first := statuses[0]
	runOneTurn(t, d, "第二个问题", "第二个回答")
	statuses = statusMessages(conv)
	if len(statuses) != 2 {
		t.Fatalf("两轮结束后应有 2 条计量行，实际 %d 条", len(statuses))
	}
	if textOf(statuses[0]) != textOf(first) {
		t.Fatalf("已固化的计量行不能变（否则缓存前缀失效）：\n前：%q\n后：%q",
			textOf(first), textOf(statuses[0]))
	}
	// 两条内容应不同：数字确实在推进
	if textOf(statuses[0]) == textOf(statuses[1]) {
		t.Fatalf("两轮的计量行不该相同（说明数字没更新）：%q", textOf(statuses[0]))
	}
}

// 关掉开关时一条都不写（旧行为可完全恢复）。
func TestStatusLineDisabledWritesNothing(t *testing.T) {
	d, conv := newStatusDriver(t, driver.Options{StatusLine: false})
	runOneTurn(t, d, "问题", "回答")
	if got := statusMessages(conv); len(got) != 0 {
		t.Fatalf("关掉后不该写计量行：%+v", got)
	}
}

// **核心**：多轮之间，历史里的消息字节必须逐轮向前追加、前缀不变。
//
// 这是 prompt cache 的充要条件（Anthropic 靠断点、OpenAI 靠最长公共前缀，
// 两者都只看字节前缀）。现算版在这里会红：每轮的计量行数字都不同。
func TestHistoryPrefixStableAcrossTurns(t *testing.T) {
	d, _ := newStatusDriver(t, driver.Options{StatusLine: true})

	var previous []message.Message
	var statuses []string
	for turn := 0; turn < 4; turn++ {
		req := startStream(t, mustSend(t, d)).Request
		current := req.Messages

		if len(current) < len(previous) {
			t.Fatalf("第 %d 轮：历史长度缩短了（%d → %d）", turn, len(previous), len(current))
		}
		for index, prev := range previous {
			if got := textOf(current[index]); got != textOf(prev) {
				t.Fatalf("第 %d 轮：第 %d 条消息变了，缓存前缀会失效：\n前：%q\n后：%q",
					turn, index, textOf(prev), got)
			}
		}
		previous = current

		applyEvents(t, d, currentStream(t, d),
			providers.Event{Kind: providers.EventUsage,
				InputTokens: 1000 * (turn + 1), OutputTokens: 100 * (turn + 1),
				CacheReadTokens: 500 * (turn + 1), CacheReported: true},
			providers.Event{Kind: providers.EventText, Text: "ok"},
			providers.Event{Kind: providers.EventDone, StopReason: "stop"},
		)
		for _, status := range statusMessages(d.Conversation()) {
			if !containsString(statuses, textOf(status)) {
				statuses = append(statuses, textOf(status))
			}
		}
	}
	// 前提：计量行确实每轮不同 —— 否则这条测试没在验证任何东西
	if len(statuses) < 3 {
		t.Fatalf("应有至少 3 条不同的计量行，实际 %d：%v", len(statuses), statuses)
	}
}

// 计量行必须说明上下文用量与累计值（数字来自真实 usage）。
func TestStatusLineShowsUsage(t *testing.T) {
	d, conv := newStatusDriver(t, driver.Options{StatusLine: true})
	runOneTurn(t, d, "问题", "回答") // 内部灌入 input=1000/cache=500 的 usage

	statuses := statusMessages(conv)
	if len(statuses) == 0 {
		t.Fatal("应写一条计量行")
	}
	text := textOf(statuses[0])
	for _, want := range []string{"[status]", "context", "total in", "cached"} {
		if !strings.Contains(text, want) {
			t.Fatalf("计量行缺少 %q：%q", want, text)
		}
	}
}

// 千分位与命中率是纯函数：单独守住（零不能除零）。
func TestStatusFormattingHelpers(t *testing.T) {
	if got := driver.ThousandsForTest(128_000); got != "128,000" {
		t.Fatalf("千分位错误：%q", got)
	}
	if got := driver.ThousandsForTest(999); got != "999" {
		t.Fatalf("不足四位不该加分隔符：%q", got)
	}
	if got := driver.CacheHitPercentForTest(driver.Usage{}); got != -1 {
		t.Fatalf("没有输入 token 时应返回 -1（不显示）：%d", got)
	}
	// OpenAI 口径（input 已含命中部分）：25/100 = 25%
	if got := driver.CacheHitPercentForTest(driver.Usage{
		InputTokens: 100, CacheReadTokens: 25, InclusiveInput: true}); got != 25 {
		t.Fatalf("命中率应为 25%%：%d", got)
	}
	// Anthropic 口径（input 不含缓存）：25/(25+10+65) = 25%
	//
	// 必须带上 CacheWriteTokens>0：会话累计值上"走过 Anthropic 却 write 恒为 0"
	// 几乎不可能（首次请求必然写缓存）。只有 write=0 的会被判成 OpenAI 口径 ——
	// 那正是我们想要的兜底（见 Usage.InputExcludesCache 的真实事故说明）。
	if got := driver.CacheHitPercentForTest(driver.Usage{
		InputTokens: 65, CacheReadTokens: 25, CacheWriteTokens: 10}); got != 25 {
		t.Fatalf("Anthropic 口径命中率应为 25%%：%d", got)
	}
}

// 缓存粘性键：会话 id 要随请求发出，且多轮之间不变。
func TestCacheKeyIsSessionID(t *testing.T) {
	d, conv := newStatusDriver(t, driver.Options{StatusLine: true})
	first := startStream(t, mustSend(t, d)).Request
	if first.CacheKey != conv.ContextID() {
		t.Fatalf("CacheKey 应是会话 id：%q vs %q", first.CacheKey, conv.ContextID())
	}
	applyEvents(t, d, currentStream(t, d),
		providers.Event{Kind: providers.EventText, Text: "ok"},
		providers.Event{Kind: providers.EventDone, StopReason: "stop"},
	)
	second := startStream(t, mustSend(t, d)).Request
	if second.CacheKey != first.CacheKey {
		t.Fatalf("CacheKey 多轮之间必须不变：%q → %q", first.CacheKey, second.CacheKey)
	}
}

func newStatusDriver(t *testing.T, opts driver.Options) (*driver.Driver, *conversation.Conversation) {
	t.Helper()
	conv := conversation.New("ctx-status")
	opts.Selection = providers.Selection{ProviderID: "fake", Model: "m"}
	opts.SystemPrompt = "你是助手"
	if opts.Tools == nil {
		opts.Tools = tools.Builtin(false)
	}
	opts.ContextWindow = 200_000
	return driver.New(conv, opts), conv
}

func mustSend(t *testing.T, d *driver.Driver) []driver.Effect {
	t.Helper()
	effects, err := d.Send("你好")
	if err != nil {
		t.Fatal(err)
	}
	return effects
}

// runOneTurn 走完一轮：发问、回正文、结束（用量固定，便于断言数字）。
func runOneTurn(t *testing.T, d *driver.Driver, question, answer string) {
	t.Helper()
	effects, err := d.Send(question)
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
			InputTokens: 1000, OutputTokens: 200, CacheReadTokens: 500, CacheReported: true},
		providers.Event{Kind: providers.EventText, Text: answer},
		providers.Event{Kind: providers.EventDone, StopReason: "stop"},
	)
}

// currentStream 返回 driver 当前这一轮的消息 id（用于投喂事件）。
func currentStream(t *testing.T, d *driver.Driver) string {
	t.Helper()
	if id := driver.StreamMessageIDForTest(d); id != "" {
		return id
	}
	t.Fatal("当前没有进行中的流")
	return ""
}

func applyEvents(t *testing.T, d *driver.Driver, messageID string, events ...providers.Event) {
	t.Helper()
	for _, ev := range events {
		if _, err := d.ApplyEvent(messageID, ev); err != nil {
			t.Fatal(err)
		}
	}
}

// statusMessages 取出会话里已固化的计量行。
func statusMessages(conv *conversation.Conversation) []message.Message {
	var out []message.Message
	for _, entry := range conv.Entries() {
		if entry.Message == nil || entry.Message.Message == nil {
			continue
		}
		msg := entry.Message.Message
		if msg.Metadata != nil && msg.Metadata[message.MetadataStatus] == true {
			out = append(out, *msg)
		}
	}
	return out
}

func containsString(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

// textOf 取消息里的纯文本。
func textOf(msg message.Message) string {
	var out strings.Builder
	for _, part := range msg.Parts {
		if text, ok := part.AsText(); ok {
			out.WriteString(text)
		}
	}
	return out.String()
}

// 落盘的计量行里必须真的有执行时间。
//
// 这条曾经是**死代码**：它写在 statusLineText 里，条件 `d.busy != BusyIdle`，
// 而计量行是在 d.reset() 之后才写的 —— busy 早已是 Idle，那个分支从来没进去过。
// 模型因此看不到"这件事已经花了多久"，缺少收敛的依据。
func TestStatusLineCarriesElapsed(t *testing.T) {
	d, conv := newStatusDriver(t, driver.Options{StatusLine: true})
	runOneTurn(t, d, "问题", "回答")

	statuses := statusMessages(conv)
	if len(statuses) == 0 {
		t.Fatal("应写一条计量行")
	}
	line := textOf(statuses[len(statuses)-1])
	// runOneTurn 是瞬间完成的，耗时不足 1 秒 → 按设计省略
	if strings.Contains(line, "elapsed") {
		t.Fatalf("不足 1 秒不该显示耗时：%s", line)
	}

	// 直接验证带耗时的形态（真实回合都会超过 1 秒）
	d2, conv2 := newStatusDriver(t, driver.Options{StatusLine: true})
	startStream(t, mustSend(t, d2))
	time.Sleep(1100 * time.Millisecond)
	applyEvents(t, d2, currentStream(t, d2),
		providers.Event{Kind: providers.EventText, Text: "答"},
		providers.Event{Kind: providers.EventDone, StopReason: "stop"},
	)
	statuses2 := statusMessages(conv2)
	line2 := textOf(statuses2[len(statuses2)-1])
	t.Logf("计量行：%s", line2)
	if !strings.Contains(line2, "elapsed") {
		t.Fatalf("跑满 1 秒的回合，计量行应带执行时间：%s", line2)
	}
}
