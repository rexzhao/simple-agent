package providers

import (
	"strings"
	"testing"

	"simple-agent/internal/message"
)

// 带 Trailing 时，OpenAI 请求体必须仍然带 stream_options.include_usage。
//
// 真实事故：带 Trailing 的那几轮拿不到 usage（input/cache_read 全是 0），
// 而不带 Trailing 的对照轮正常 —— 界面上表现为"用了计量行之后命中率不见了"。
func TestOpenAIIncludeUsageSurvivesTrailing(t *testing.T) {
	base := ChatRequest{
		Model:  "m",
		System: "s",
		Messages: []message.Message{
			{MessageID: "u1", Role: message.RoleUser, Parts: []message.Part{message.NewTextPart("hi")}},
		},
	}
	withTrailing := base
	withTrailing.Trailing = []message.Message{
		{Role: message.RoleUser, Parts: []message.Part{message.NewTextPart("[status] x")}},
	}

	for name, req := range map[string]ChatRequest{"无 Trailing": base, "带 Trailing": withTrailing} {
		body, err := buildOpenAIBody(req, true, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(body), "include_usage") {
			t.Fatalf("%s：请求体缺少 stream_options.include_usage，服务端不会返回 usage：%s", name, body)
		}
	}
}