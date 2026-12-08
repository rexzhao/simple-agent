package tools_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"simple-agent/internal/tools"
)

// 环境信息必须包含模型判断所需的事实，且**不含**项目内容。
func TestEnvironmentDescribesFactsOnly(t *testing.T) {
	dir := t.TempDir()
	env := tools.ProbeEnvironment(dir, dir)
	text := env.Describe()

	for _, want := range []string{"[environment]", "cwd: " + dir, "os: " + runtime.GOOS, "date: "} {
		if !strings.Contains(text, want) {
			t.Fatalf("环境描述缺少 %q：\n%s", want, text)
		}
	}
	// shell 必须写出来：模型据此决定写 POSIX 还是 cmd 语法
	if !strings.Contains(text, "shell: ") {
		t.Fatalf("环境描述应说明 shell：\n%s", text)
	}
	// cwd == workspace 时不重复写 workspace（省 token）
	if strings.Contains(text, "workspace: ") {
		t.Fatalf("cwd 与 workspace 相同时不该重复：\n%s", text)
	}
}

// workspace 与 cwd 不同时要分开写（模型据此知道权限边界）。
func TestEnvironmentSeparatesWorkspace(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	text := tools.ProbeEnvironment(sub, root).Describe()
	if !strings.Contains(text, "workspace: "+root) {
		t.Fatalf("cwd 与 workspace 不同时应写出 workspace：\n%s", text)
	}
}

// git 根目录要能探测出来（这是最容易被模型猜错的一项）。
func TestEnvironmentDetectsGitRoot(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("没有 git")
	}
	repo := t.TempDir()
	if err := exec.Command("git", "-C", repo, "init").Run(); err != nil {
		t.Skipf("git init 失败（可能受限环境）：%v", err)
	}
	sub := filepath.Join(repo, "nested", "deeper")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	env := tools.ProbeEnvironment(sub, sub)
	if env.GitRoot == "" {
		t.Fatalf("应探测到 git 根（从 %s 往上）：\n%s", sub, env.Describe())
	}
	if !strings.Contains(env.Describe(), "git_root: ") {
		t.Fatalf("环境描述应包含 git_root：\n%s", env.Describe())
	}
}

// 不在 git 仓库里时不能编一个假根，也不能把环境整段吃掉。
func TestEnvironmentWithoutGit(t *testing.T) {
	dir := t.TempDir()
	env := tools.ProbeEnvironment(dir, dir)
	if strings.Contains(env.Describe(), "git_root: ") {
		// 有可能 tmp 本身在某个 git 仓库里（罕见）：那也不算错，只跳过断言
		if env.GitRoot == "" {
			t.Fatalf("git_root 为空却写了这一行：\n%s", env.Describe())
		}
		t.Skip("临时目录恰好在某个 git 仓库内")
	}
	if env.Cwd != dir {
		t.Fatalf("cwd 应原样保留：%q", env.Cwd)
	}
}

// 环境描述里**不能**出现 skill / AGENTS.md 这类项目内容（用户明确要求）。
func TestEnvironmentExcludesProjectContent(t *testing.T) {
	dir := t.TempDir()
	text := tools.ProbeEnvironment(dir, dir).Describe()
	for _, banned := range []string{"SKILL", "skill", "AGENTS.md", "CLAUDE.md"} {
		if strings.Contains(text, banned) {
			t.Fatalf("环境描述不该包含项目内容（%q）：\n%s", banned, text)
		}
	}
}
