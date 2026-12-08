package driver_test

import (
	"strings"
	"testing"

	"simple-agent/internal/conversation"
	"simple-agent/internal/driver"
	"simple-agent/internal/providers"
	"simple-agent/internal/tools"
)

// 环境信息**只在首轮**注入，且走 Trailing（不进历史、不破坏缓存前缀）。
func TestEnvironmentOnlyOnFirstTurn(t *testing.T) {
	conv := conversation.New("ctx-env")
	calls := 0
	d := driver.New(conv, driver.Options{
		Selection:    providers.Selection{ProviderID: "fake", Model: "m"},
		SystemPrompt: "你是助手",
		Tools:        tools.Builtin(false),
		Environment: func() string {
			calls++
			return "[environment]\ncwd: /work\nos: linux"
		},
	})

	first := startStream(t, mustSend(t, d)).Request
	if !hasTrailing(first, "[environment]") {
		t.Fatalf("首轮应注入环境：%+v", first.Trailing)
	}
	for _, msg := range first.Messages {
		if strings.Contains(textOf(msg), "[environment]") {
			t.Fatalf("环境不能进历史（会让每轮前缀都不一样）：%q", textOf(msg))
		}
	}

	applyEvents(t, d, currentStream(t, d),
		providers.Event{Kind: providers.EventText, Text: "ok"},
		providers.Event{Kind: providers.EventDone, StopReason: "stop"},
	)

	second := startStream(t, mustSend(t, d)).Request
	if hasTrailing(second, "[environment]") {
		t.Fatalf("第二轮不该再注入环境（白花钱）：%+v", second.Trailing)
	}
	if calls != 1 {
		t.Fatalf("首轮之后不该再调用环境探测（%d 次）", calls)
	}
}

// 没接环境探测时不注入（展示端镜像、测试）。
func TestEnvironmentOptional(t *testing.T) {
	d, _ := newStatusDriver(t, driver.Options{})
	req := startStream(t, mustSend(t, d)).Request
	if hasTrailing(req, "[environment]") {
		t.Fatalf("没有 Environment 函数时不该注入：%+v", req.Trailing)
	}
}

func hasTrailing(req providers.ChatRequest, want string) bool {
	for _, msg := range req.Trailing {
		if strings.Contains(textOf(msg), want) {
			return true
		}
	}
	return false
}
