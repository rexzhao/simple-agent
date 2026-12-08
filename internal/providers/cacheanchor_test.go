package providers

import (
	"strings"
	"testing"

	json "encoding/json/v2"

	"simple-agent/internal/message"
)

// Anthropic 缓存断点必须落在**最后一条消息**上。
//
// 这是实测出来的（gateway = paperhub /anthropic，模型 deepseek-v4.1-flash）：
//
//	断点位置            命中率
//	只有 system/tools    0%
//	第一条消息（锚点）    0%
//	最后一条消息         91~97%
//
// 原因：这个网关只认"末尾断点"，而"末尾"必然每轮移动 —— 除非最后一条
// 消息本身内容不可变。计量行固化进历史之后正好满足：每轮写进去就不再改，
// 下一轮它变成历史中间的内容，整段前缀全部命中。
func TestAnthropicCacheBreakpointIsLastMessage(t *testing.T) {
	req := ChatRequest{
		Model:  "m",
		System: "你是助手",
		Messages: []message.Message{
			{MessageID: "u1", Role: message.RoleUser, Parts: []message.Part{message.NewTextPart("第一问")}},
			{MessageID: "a1", Role: message.RoleAgent, Parts: []message.Part{message.NewTextPart("第一答")}},
			{MessageID: "u2", Role: message.RoleUser, Parts: []message.Part{message.NewTextPart("第二问")}},
		},
	}
	body, err := buildAnthropicBody(req, nil, nil, CacheControlConfig{})
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Messages []struct {
			Content []struct {
				Text         string `json:"text"`
				CacheControl any    `json:"cache_control"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	last := decoded.Messages[len(decoded.Messages)-1]
	if last.Content[len(last.Content)-1].CacheControl == nil {
		t.Fatalf("最后一条消息应带 cache_control：%s", body)
	}
}

// 断点只打一处：多个断点会让"标记集合"随轮次变化，反而破坏前缀。
func TestAnthropicCacheBreakpointIsSingle(t *testing.T) {
	req := ChatRequest{
		Model:  "m",
		System: "s",
		Messages: []message.Message{
			{MessageID: "u1", Role: message.RoleUser, Parts: []message.Part{message.NewTextPart("一")}},
			{MessageID: "a1", Role: message.RoleAgent, Parts: []message.Part{message.NewTextPart("二")}},
			{MessageID: "u2", Role: message.RoleUser, Parts: []message.Part{message.NewTextPart("三")}},
		},
	}
	body, err := buildAnthropicBody(req, nil, nil, CacheControlConfig{})
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Messages []struct {
			Content []struct {
				CacheControl any `json:"cache_control"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	count := 0
	for _, message := range decoded.Messages {
		for _, block := range message.Content {
			if block.CacheControl != nil {
				count++
			}
		}
	}
	if count != 1 {
		t.Fatalf("messages 里应只有 1 个 cache_control，实际 %d：%s", count, body)
	}
}

// 临时注入（计量行以外的临时内容）必须在断点**之后**。
func TestAnthropicTrailingAfterBreakpoint(t *testing.T) {
	req := ChatRequest{
		Model:  "m",
		System: "s",
		Messages: []message.Message{
			{MessageID: "u1", Role: message.RoleUser, Parts: []message.Part{message.NewTextPart("问题")}},
		},
		Trailing: []message.Message{
			{Role: message.RoleUser, Parts: []message.Part{message.NewTextPart("[environment] cwd: /x")}},
		},
	}
	body, err := buildAnthropicBody(req, nil, nil, CacheControlConfig{})
	if err != nil {
		t.Fatal(err)
	}
	var decoded struct {
		Messages []struct {
			Content []struct {
				Text         string `json:"text"`
				CacheControl any    `json:"cache_control"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatal(err)
	}
	if len(decoded.Messages) != 2 {
		t.Fatalf("应有 1 条历史 + 1 条临时：%s", body)
	}
	// 断点在历史最后一条（第一条）上，临时消息不带断点
	if decoded.Messages[0].Content[0].CacheControl == nil {
		t.Fatalf("历史最后一条应带断点：%s", body)
	}
	if decoded.Messages[1].Content[0].CacheControl != nil {
		t.Fatalf("临时消息不能带断点：%s", body)
	}
	if !strings.Contains(decoded.Messages[1].Content[0].Text, "[environment]") {
		t.Fatalf("临时消息应在最后：%s", body)
	}
}

// **Anthropic 侧不能发 prompt_cache_key**。
//
// 实测这个网关对未知字段的处理不是"忽略"，而是整份请求不建缓存：
// 带上它 cache_read 恒为 0，去掉立刻回到 91~97%。请求本身成功，看不出异常。
func TestAnthropicBodyHasNoPromptCacheKey(t *testing.T) {
	req := ChatRequest{
		Model: "m", System: "s", CacheKey: "ctx-123",
		Messages: []message.Message{
			{MessageID: "u1", Role: message.RoleUser, Parts: []message.Part{message.NewTextPart("hi")}},
		},
	}
	body, err := buildAnthropicBody(req, nil, nil, CacheControlConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "prompt_cache_key") {
		t.Fatalf("Anthropic 请求不该带 prompt_cache_key（会让网关完全不缓存）：%s", body)
	}
}

// OpenAI 侧则要带（它是官方支持的字段）。
func TestOpenAIBodyHasPromptCacheKey(t *testing.T) {
	req := ChatRequest{
		Model: "m", System: "s", CacheKey: "ctx-123",
		Messages: []message.Message{
			{MessageID: "u1", Role: message.RoleUser, Parts: []message.Part{message.NewTextPart("hi")}},
		},
	}
	body, err := buildOpenAIBody(req, true, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"prompt_cache_key":"ctx-123"`) {
		t.Fatalf("OpenAI 请求应带 prompt_cache_key：%s", body)
	}
}
