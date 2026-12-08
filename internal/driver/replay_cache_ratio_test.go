package driver_test

import (
	"testing"

	"simple-agent/internal/conversation"
	"simple-agent/internal/driver"
	"simple-agent/internal/message"
	"simple-agent/internal/providers"
	"simple-agent/internal/store"
)

// buildReplayEvents 造一份最小可重放日志：会话 → 选型 → 一轮带用量的 turn。
// protocol 为空模拟"加字段之前的旧日志"。
func buildReplayEvents(providerID, protocol string, usage driver.UsageData) []store.Event {
	events := []store.Event{
		store.MustEvent(store.TypeSessionCreated, driver.SessionCreatedData{ContextID: "ctx-cache"}),
		store.MustEvent(store.TypeSelectionChange, driver.SelectionChangedData{
			ProviderID: providerID, Model: "m", Protocol: protocol,
		}),
		store.MustEvent(store.TypeMessageInput, driver.MessageEventData{
			Message: message.Message{MessageID: "u1", Role: message.RoleUser,
				Parts: []message.Part{message.NewTextPart("问")}},
			Status: conversation.StatusComplete,
		}),
		store.MustEvent(store.TypeMessageOutput, driver.MessageEventData{
			Message: message.Message{MessageID: "a1", Role: message.RoleAgent,
				Parts: []message.Part{message.NewTextPart("答")}},
			Status: conversation.StatusComplete,
		}),
		store.MustEvent(store.TypeTurnStarted, driver.TurnEventData{Round: 1, Turn: 0}),
		store.MustEvent(store.TypeTurnFinished, driver.TurnEventData{
			Round: 1, Turn: 0, Usage: &usage,
		}),
	}
	for i := range events {
		events[i].Seq = uint64(i)
		events[i].Version = store.Version
	}
	return events
}

// 旧会话重放后，OpenAI 口径的命中率不能被算成一半。
//
// 真实事故：一个 OpenAI 会话累计 input=373,579,451 / cached=369,912,064，
// 打开旧会话时显示 **49.75%**，跑一轮新请求后"自己好起来"（因为实时路径的
// 解析器把 InclusiveInput 重新设上了）。
//
// 原因：UsageData 里的 inclusive_input 是后加的字段，旧日志没有它，重放出来
// 是零值 false —— 而 false 的含义是"input 不含命中"（Anthropic 口径），
// 于是分母变成 input+read，命中部分被算了两遍。
//
// 所以判据必须按可靠性排序（见 Usage.InputExcludesCache）：
// cache_write>0 → input<read → 最后才看 InclusiveInput 标志。
func TestReplayKeepsOpenAICacheRatio(t *testing.T) {
	events := buildReplayEvents("paperhub", "", driver.UsageData{
		Input: 373_579_451, CacheRead: 369_912_064, Output: 359_565,
	})
	rp, err := driver.Replay(events)
	if err != nil {
		t.Fatal(err)
	}
	if got := rp.TotalUsage.CacheHitBasisPoints(); got < 9900 {
		t.Fatalf("OpenAI 旧会话命中率应约 99.01%%，实际 %.2f%%（被当成 Anthropic 口径，分母重复计入命中）",
			float64(got)/100)
	}
}

// 反过来：真正的 Anthropic 旧会话（cache_write > 0）仍按 input 不含命中算。
func TestReplayKeepsAnthropicCacheRatio(t *testing.T) {
	events := buildReplayEvents("paperhub-anthropic", "", driver.UsageData{
		Input: 64_093, CacheRead: 310_173_477, CacheWrite: 12_978_582,
	})
	rp, err := driver.Replay(events)
	if err != nil {
		t.Fatal(err)
	}
	// 310173477/(310173477+12978582+64093) = 95.96%
	if got := rp.TotalUsage.CacheHitBasisPoints(); got < 9500 || got > 9700 {
		t.Fatalf("Anthropic 旧会话命中率应约 95.96%%，实际 %.2f%%", float64(got)/100)
	}
}

// 带 protocol 字段的新日志：口径直接按会话协议还原。
func TestReplayUsesRecordedProtocol(t *testing.T) {
	events := buildReplayEvents("p", string(providers.KindOpenAI), driver.UsageData{
		Input: 1_000_000, CacheRead: 950_000,
	})
	rp, err := driver.Replay(events)
	if err != nil {
		t.Fatal(err)
	}
	if rp.Protocol != providers.KindOpenAI {
		t.Fatalf("应重放出协议 openai，实际 %q", rp.Protocol)
	}
	if got := rp.TotalUsage.CacheHitBasisPoints(); got != 9500 {
		t.Fatalf("按会话协议应算 95.00%%，实际 %.2f%%", float64(got)/100)
	}
}

// 落盘的 inclusive_input 要能往返（新日志不依赖任何推断）。
func TestUsageInclusiveInputRoundTrip(t *testing.T) {
	events := buildReplayEvents("p", "", driver.UsageData{
		Input: 1_000_000, CacheRead: 950_000, InclusiveInput: true,
	})
	rp, err := driver.Replay(events)
	if err != nil {
		t.Fatal(err)
	}
	if !rp.TotalUsage.InclusiveInput {
		t.Fatal("inclusive_input 应从日志还原")
	}
	if got := rp.TotalUsage.CacheHitBasisPoints(); got != 9500 {
		t.Fatalf("应为 95.00%%，实际 %.2f%%", float64(got)/100)
	}
}
