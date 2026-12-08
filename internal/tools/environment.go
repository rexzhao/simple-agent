package tools

import (
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// Environment 是回灌给模型的**运行环境事实**（参照 FreeHand 的首条消息）。
//
// 为什么值得单独做：cwd、操作系统、shell 方言、日期、git 根目录这几件事，
// 模型看不见就只能猜 —— 猜错的代价很实在（在 Windows 上写 POSIX 命令、
// 用相对路径算错基准目录、把"今天"当成训练截止日、在子目录里反复往上找
// 仓库根）。它们又几乎不占 token，属于"给一点、省很多"的信息。
//
// **刻意不包含**：skill 内容、AGENTS.md 正文、任何仓库内容。环境是环境，
// 项目知识让模型自己去读 —— 那部分多到不适合一次性灌进上下文，而且会随
// 文件变化而失效。
type Environment struct {
	// Cwd 是会话工作目录（绝对路径）。
	Cwd string
	// Workspace 是工作区根（默认权限下的边界）。
	Workspace string
	// OS 是运行平台（windows / linux / darwin）。
	OS string
	// Shell 是 bash 工具实际使用的解释器描述。
	Shell string
	// Today 是当天日期（YYYY-MM-DD）。
	Today string
	// GitRoot 是 git 仓库根（不在仓库里时为空）。
	GitRoot string
}

// Describe 把环境渲染成一段给模型看的文本（多行，简短）。
//
// 用**键值对**而不是自然语言句子：模型读这种结构最快，也最不容易误解；
// 我们也不需要为不同的界面语言准备多套措辞。
func (e Environment) Describe() string {
	if e.Cwd == "" {
		return ""
	}
	lines := []string{"[environment]", "cwd: " + e.Cwd}
	if e.Workspace != "" && e.Workspace != e.Cwd {
		lines = append(lines, "workspace: "+e.Workspace)
	}
	if e.OS != "" {
		lines = append(lines, "os: "+e.OS)
	}
	if e.Shell != "" {
		lines = append(lines, "shell: "+e.Shell)
	}
	if e.Today != "" {
		lines = append(lines, "date: "+e.Today)
	}
	if e.GitRoot != "" {
		lines = append(lines, "git_root: "+e.GitRoot)
	}
	return strings.Join(lines, "\n")
}

// ProbeEnvironment 采集当前环境事实。
//
// 全部是**只读、快速**的操作：git 探测失败（没装 git、不在仓库里）就留空，
// 不让环境信息成为会话发不出去的理由。
func ProbeEnvironment(cwd, workspace string) Environment {
	env := Environment{
		Cwd:       cwd,
		Workspace: workspace,
		OS:        runtime.GOOS,
		Shell:     shellDescription(),
		Today:     time.Now().Format("2006-01-02"),
	}
	if cwd != "" {
		env.GitRoot = gitRoot(cwd)
	}
	return env
}

// shellDescription 描述 bash 工具实际会用的解释器（与 bashDescription 一致）。
func shellDescription() string {
	if !isWindows() {
		return "sh (-c)"
	}
	if path := gitBashShell(); path != "" {
		return "bash (Git Bash: " + filepath.ToSlash(path) + ")"
	}
	return "cmd.exe (/C); Git Bash was not found"
}

// gitRoot 返回 dir 所在的 git 仓库根（不是仓库返回空串）。
//
// 用 `git rev-parse --show-toplevel` 而不是自己往上找 `.git`：
// 后者在子模块、worktree、`.git` 是文件（worktree/submodule 的情形）下都会判错。
//
// 超时 2 秒：网络盘上的仓库可能很慢，环境探测不该拖住会话启动。
func gitRoot(dir string) string {
	if _, err := exec.LookPath("git"); err != nil {
		return ""
	}
	cmd := exec.Command("git", "rev-parse", "--show-toplevel")
	cmd.Dir = dir
	done := make(chan struct{})
	var out []byte
	var runErr error
	go func() {
		out, runErr = cmd.Output()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		return ""
	}
	if runErr != nil {
		return ""
	}
	root := strings.TrimSpace(string(out))
	if root == "" {
		return ""
	}
	// git 在 Windows 上返回 `/f/work/repo` 这种 MSYS 路径，转成原生形式
	if resolved, err := filepath.Abs(root); err == nil {
		return resolved
	}
	return root
}

// EnvironmentLine 采集并渲染环境（宿主调用：只在**首轮**注入）。
func EnvironmentLine(cwd, workspace string) string {
	return ProbeEnvironment(cwd, workspace).Describe()
}
