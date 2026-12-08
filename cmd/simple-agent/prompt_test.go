package main

import (
	"strings"
	"testing"

	"simple-agent/internal/config"
)

// 系统提示词参照 FreeHand 的 prompt.md：只描述运行时 + 少量硬约束，不写工作流。
//
// 这条测试守两件事：
//  1. **别又长回去** —— 主流的 harness 提示词会随需求一点点长大，几个月后又
//     变成几百行规则。这里用字符预算把它钉住。
//  2. **别又变回中文** —— 原项目那份是英文，且每句都在做减法；翻译过程最容易
//     不自觉地加回「应该先…」这类拐杖。
func TestDefaultSystemPromptStaysSmall(t *testing.T) {
	cfg := config.Config{Workspace: t.TempDir(), AllowShell: true, MinimalTools: true}
	prompt := systemPrompt(cfg)

	// 正文（第一段）必须与 FreeHand 的开头一致：这是"你是什么"的定义。
	if !strings.HasPrefix(prompt, "You are a coding agent.") {
		t.Fatalf("提示词开头应与 FreeHand 一致：\n%s", prompt)
	}
	if !strings.Contains(prompt, "Nothing else is decided for you") {
		t.Fatalf("prompt should keep the decision to the model: %s", prompt)
	}

	// 字符预算：最小工具表下应当很短（约 1100 字符）。
	// 超了就得先想清楚这条规则是不是真的必须有。
	const budget = 1600
	if runes := len([]rune(prompt)); runes > budget {
		t.Fatalf("提示词过长（%d 字符 > %d）：\n%s", runes, budget, prompt)
	}

	// 不该有工作流式指令（中文与英文都查）
	for _, banned := range []string{"第一步", "然后调用", "First,", "Then call", "Step 1"} {
		if strings.Contains(prompt, banned) {
			t.Fatalf("提示词里不该有工作流式指令（%q）：\n%s", banned, prompt)
		}
	}
}

// **还没有会话编辑工具**，所以不能提 transcript_path。
//
// FreeHand 的 prompt.md 里那段（"Your editable context is stored in
// {transcript_path}…"）依赖"模型直接改 transcript 删/缩短/重排上下文"的能力。
// 我们还没有那批工具，写进去等于承诺一个做不到的事 —— 模型会去试，然后失败。
//
// 等会话编辑工具就位后，把这条测试改成断言"必须出现"。
func TestPromptOmitsTranscriptUntilToolsExist(t *testing.T) {
	prompt := systemPrompt(config.Config{Workspace: t.TempDir(), AllowShell: true, MinimalTools: true})
	for _, banned := range []string{"transcript", "image_part", "editable context"} {
		if strings.Contains(prompt, banned) {
			t.Fatalf("还没有会话编辑能力，不该提 %q：\n%s", banned, prompt)
		}
	}
}

// 最小工具表下，Tool: 那段只能写 bash。
//
// 提示与工具表必须同源：模型看不到 read/write，提示词就不该宣称有。
func TestMinimalToolsPromptListsOnlyBash(t *testing.T) {
	cfg := config.Config{Workspace: t.TempDir(), AllowShell: true, MinimalTools: true}
	prompt := systemPrompt(cfg)
	if !strings.Contains(prompt, "Tool: bash, read_image.") {
		t.Fatalf("应声明 bash 与 read_image：\n%s", prompt)
	}
	// 只检查 **Tool: 那一行**：正文里出现 "overwrite" 之类的词是正常的，
	// 整篇 Contains 会误报（真踩过）。
	//
	// 注意用**工具名精确匹配**而不是子串：read_image 里含 "read"，
	// 用 Contains 会把它误判成 "read 工具还在"。
	toolLine := toolLineOf(t, prompt)
	names := parseToolLine(toolLine)
	for _, banned := range []string{"read", "write", "edit", "glob", "grep", "display_image"} {
		if names[banned] {
			t.Fatalf("最小工具表下 Tool 行不该出现 %q：%q", banned, toolLine)
		}
	}
	for _, wantName := range []string{"bash", "read_image"} {
		if !names[wantName] {
			t.Fatalf("Tool 行应含 %q：%q", wantName, toolLine)
		}
	}

	// 关掉最小工具表 → 工具清单变长（代码保留，不是删功能）
	cfg.MinimalTools = false
	full := systemPrompt(cfg)
	fullLine := toolLineOf(t, full)
	if !strings.Contains(fullLine, "read") || !strings.Contains(fullLine, "bash") {
		t.Fatalf("完整工具表下 Tool 行应列出多个工具：%q", fullLine)
	}
}

// parseToolLine 把 "Tool: a, b." 解析成工具名集合（用于精确断言）。
func parseToolLine(line string) map[string]bool {
	names := map[string]bool{}
	rest := strings.TrimPrefix(line, "Tool: ")
	rest = strings.TrimSuffix(rest, ".")
	for _, name := range strings.Split(rest, ",") {
		name = strings.TrimSpace(name)
		if name != "" {
			names[name] = true
		}
	}
	return names
}

// toolLineOf 取出 "Tool: …" 那一行。
func toolLineOf(t *testing.T, prompt string) string {
	t.Helper()
	for _, line := range strings.Split(prompt, "\n") {
		if strings.HasPrefix(line, "Tool: ") {
			return line
		}
	}
	t.Fatalf("没有 Tool 行：\n%s", prompt)
	return ""
}

// 计量行说明要写进提示词：模型不知道有那行数字就白给。
func TestSystemPromptMentionsStatusLine(t *testing.T) {
	prompt := systemPrompt(config.Config{Workspace: t.TempDir(), AllowShell: true, MinimalTools: true})
	if !strings.Contains(prompt, "appends one line") {
		t.Fatalf("提示词应说明每轮末尾的计量行：\n%s", prompt)
	}
}

// 关掉 shell 时必须说清楚"命令不可用"。
//
// 注意工具表会**退回完整表**（tools.BuiltinWith 的兜底：只关 shell 又开
// Minimal 会让模型一个工具都没有），所以这里不断言"没有 Tool 行"。
// 关掉 shell 时必须说清楚"命令不可用"。
//
// allow_shell 已取消（bash 恒可用），所以这里构造的是"手工传 AllowShell=false
// 的 Config"——它仍可能出现于旧配置文件或测试里。此时路径工具不注册 bash，
// 提示词要给明确说明，避免模型反复试错。
func TestPromptReflectsDisabledShell(t *testing.T) {
	prompt := systemPrompt(config.Config{Workspace: t.TempDir(), MinimalTools: true})
	// Minimal 下只有 bash（与 AllowShell 无关），这是取消开关后的预期行为
	if !strings.Contains(prompt, "Tool: bash, read_image.") {
		t.Fatalf("Minimal 下应只有 bash：\n%s", prompt)
	}
	// 路径约定：关掉后不应再宣称"可以访问工作区外"
	if strings.Contains(prompt, "reach outside it") {
		t.Fatalf("AllowShell=false 时不该说可访问工作区外：\n%s", prompt)
	}
}
