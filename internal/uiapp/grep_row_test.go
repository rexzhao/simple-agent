package uiapp_test

import (
	"strings"
	"testing"

	"github.com/egoist/mygo/ui"

	"simple-agent/internal/conversation"
	"simple-agent/internal/message"
	"simple-agent/internal/render"
	"simple-agent/internal/tools"
)

// grep 行要显示**搜索路径**，不能只显示搜索内容。
//
// 用户反馈："grep 的命令在界面上显示没有显示搜索路径，只显示了搜索内容"。
// 只看 pattern 时，分不出这次是搜了整个工作区还是某个子目录。
func TestGrepRowShowsSearchPath(t *testing.T) {
	cases := []struct {
		name  string
		args  map[string]any
		root  string
		want  string
		avoid string
	}{
		{
			name: "显式 path（+ include）",
			args: map[string]any{
				"pattern": "func main", "path": "internal/tools", "include": "*.go",
			},
			want: "func main · internal/tools · *.go",
		},
		{
			name: "只传 pattern：用结果里的实际根目录",
			args: map[string]any{"pattern": "func main"},
			root: "整个工作区",
			want: "func main · 整个工作区",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			app, _, p := newApp(t)
			parts := []message.Part{
				{Content: message.DataPart{Data: map[string]any{
					"id": "c1", "name": "grep", "args": c.args,
				}}, MediaType: render.MediaToolUse},
			}
			// 没显式 path 时界面只能从结果里拿到根目录
			if c.root != "" {
				parts = append(parts, message.Part{Content: message.DataPart{Data: map[string]any{
					"id": "c1", "name": "grep", "is_error": false,
					"output": "shell.go\n    12: func main() {}",
					"search": &tools.SearchInfo{
						Pattern: "func main", Root: c.root,
						FileCount: 1, HitCount: 1,
						Files: []tools.SearchFile{{
							Path: "shell.go",
							Hits: []tools.SearchHit{{Line: 12, Text: "func main() {}"}},
						}},
					},
				}}, MediaType: render.MediaToolResult})
			}
			if _, err := app.Current().Conversation().AddMessage(message.Message{
				MessageID: "a1", Role: message.RoleAgent, Parts: parts,
			}, conversation.StatusComplete); err != nil {
				t.Fatal(err)
			}

			tester := ui.NewTester(app.View, 1000, 700)
			pump(tester, p)
			// 只有一个 part 时内联显示；有结果时会归进过程组，先展开
			if c.root != "" {
				clickProcessGroup(t, tester)
				pump(tester, p)
			}

			summary := toolRowSummaryText(t, tester)
			if !strings.Contains(summary, c.want) {
				t.Fatalf("折叠行应显示 %q，实际 %v", c.want, tester.Texts())
			}
		})
	}
}

// 折叠行里的摘要文本（工具名胶囊后面那一段）。
func toolRowSummaryText(t *testing.T, tester *ui.Tester) string {
	t.Helper()
	texts := tester.Texts()
	for index, text := range texts {
		if text == "grep" || text == "glob" {
			// 摘要紧跟在工具名后面
			if index+1 < len(texts) {
				return texts[index+1]
			}
		}
	}
	t.Fatalf("界面上找不到 grep 行：%v", texts)
	return ""
}
