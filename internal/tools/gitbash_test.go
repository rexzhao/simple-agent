package tools

import (
	"strings"
	"testing"
)

// quoteWindowsArg 是给 CreateProcess 拼参数用的转义（见 gitbash.go）。
//
// 它跨平台编译，所以在 Linux/macOS 上也能被验证 —— 这些规则写错的表现是
// "命令跑到一半变形"，而那种 bug 只在真机上才暴露。
func TestQuoteWindowsArg(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  string
	}{
		{name: "普通路径", value: `C:\Program Files\Git\bin\bash.exe`, want: `"C:\Program Files\Git\bin\bash.exe"`},
		{name: "行尾反斜杠", value: `C:\dir\`, want: `"C:\dir\\"`},
		{name: "引号", value: `echo "hi"`, want: `"echo \"hi\""`},
		{name: "引号前的反斜杠", value: `a\"b`, want: `"a\\\"b"`},
		{name: "美元与管道原样保留", value: `echo $(pwd) | grep x`, want: `"echo $(pwd) | grep x"`},
		{name: "中文", value: `echo 中文`, want: `"echo 中文"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := quoteWindowsArg(c.value); got != c.want {
				t.Fatalf("quoteWindowsArg(%q) = %q，期望 %q", c.value, got, c.want)
			}
		})
	}
}

// 非 Windows 平台上 gitBashShell 一律不可用（不能误报成"有 bash"）。
func TestGitBashOnlyOnWindows(t *testing.T) {
	if isWindows() {
		t.Skip("Windows 上看实际安装情况")
	}
	if got := gitBashShell(); got != "" {
		t.Fatalf("非 Windows 平台不该返回 Git Bash：%q", got)
	}
}

// 工具表里只有一个 shell 工具：不再注册 pwsh。
func TestOnlyOneShellTool(t *testing.T) {
	list := Builtin(true)
	var shells []string
	for _, tool := range list {
		if tool.Name == "bash" || tool.Name == "pwsh" {
			shells = append(shells, tool.Name)
		}
	}
	if len(shells) != 1 || shells[0] != "bash" {
		t.Fatalf("工具表里应只有 bash 一个 shell 工具，实际 %v", shells)
	}
}

// 最小工具表：bash + read_image（参照 FreeHand 的形态，但保留看图）。
//
// read_image 不能用 bash 替代：要让模型“看”一张图，得让图片本身
// 进入下一轮请求；shell 只能输出文本。
func TestMinimalToolsOnlyShell(t *testing.T) {
	list := BuiltinWith(Options{Minimal: true})
	names := namesOf(list)
	if len(names) != 2 || names[0] != "bash" || names[1] != "read_image" {
		t.Fatalf("最小工具表应是 [bash read_image]，实际 %v", names)
	}
	// Minimal 不再依赖 AllowShell：Options 零值（AllowShell=false）也照样生效。
	// 以前这里断言"没有 shell 权限就退回完整表"，那是在 allow_shell 还存在时的
	// 兜底；现在 bash 恒可用，那条分支已经不存在了。
}

func namesOf(list []*ToolDef) []string {
	out := make([]string, 0, len(list))
	for _, tool := range list {
		out = append(out, tool.Name)
	}
	return out
}

// 最小工具表下，bash 的指导不能提"优先用专用的文件/搜索工具"。
//
// 真实问题：指导与工具表不一致会把模型引向不存在的工具（它要么报
// "未知工具"，要么反复试错）。指导必须来自**实际注册**的工具。
func TestMinimalBashGuidanceHasNoPhantomTools(t *testing.T) {
	minimal := BuiltinWith(Options{AllowShell: true, Minimal: true})
	bash, ok := Find(minimal, "bash")
	if !ok {
		t.Fatalf("最小工具表里应有 bash，实际 %v", namesOf(minimal))
	}
	guidance := bash.Guidance
	for _, phantom := range []string{"dedicated file", "search tools", "read tool", "grep tool"} {
		if strings.Contains(guidance, phantom) {
			t.Fatalf("最小工具表下不该提到 %q（模型没有这个工具）：%q", phantom, guidance)
		}
	}
	// 反过来：完整工具表下应当保留那句（那里确实有专用工具）
	full := BuiltinWith(Options{AllowShell: true})
	fullBash, _ := Find(full, "bash")
	if fullBash == nil {
		t.Fatal("完整表里应有 bash")
	}
	if !strings.Contains(fullBash.Guidance, "dedicated file") {
		t.Fatalf("完整工具表下应提示优先用专用工具：%q", fullBash.Guidance)
	}
}

// bash 的指导必须把"一次做完多件事"放在最前面。
//
// 每次工具往返都要把整段上下文重发一遍，prompt cache 只省掉已命中的部分，
// 每步新增的那一小段必然重算（实测一个 125 步的回合，每步约 800 token）。
// 模型看不见这笔账就会把"cat、ls、再 cat"拆成好几步 —— 指导里点明
// "用 && 串起来、用 for/glob 代替重复调用"是成本最低的干预点。
func TestBashGuidanceLeadsWithFewerRoundTrips(t *testing.T) {
	for name, list := range map[string][]*ToolDef{
		"完整工具表": BuiltinWith(Options{AllowShell: true}),
		"最小工具表": BuiltinWith(Options{AllowShell: true, Minimal: true}),
	} {
		bash, ok := Find(list, "bash")
		if !ok {
			t.Fatalf("%s：应有 bash", name)
		}
		guidance := bash.Guidance
		// 必须是**第一句**：这段话排在系统提示里，位置越靠前模型越当回事
		if !strings.HasPrefix(guidance, "Prefer ONE compound command") {
			t.Fatalf("%s：指导应以「一次复合命令」开头：%q", name, guidance)
		}
		for _, want := range []string{"&&", "glob", "round-trip"} {
			if !strings.Contains(guidance, want) {
				t.Fatalf("%s：指导里应提到 %q：%q", name, want, guidance)
			}
		}
		// 退出码那条仍然要在（不能因为改写把它丢了）
		if !strings.Contains(guidance, "[exit code: N]") {
			t.Fatalf("%s：退出码提示不能丢：%q", name, guidance)
		}
	}
}
