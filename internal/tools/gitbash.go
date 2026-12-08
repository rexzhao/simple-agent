package tools

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

// Git Bash 的定位与命令行转义。
//
// 这两个函数**不分平台编译**：quoteWindowsArg 只在 Windows 下被调用，但它
// 是纯字符串处理，放在共享文件里可以让 Linux/macOS 上的 CI 也跑到它的测试；
// gitBashShell 在非 Windows 上一律返回空串。

var (
	gitBashOnce sync.Once
	gitBashPath string
)

// gitBashShell 返回可用的 Git Bash 路径（不可用返回空串）。
//
// 查找顺序（都来自 Git for Windows 的标准安装位置）：
//
//	1. 环境变量 SIMPLE_AGENT_GIT_BASH（显式指定，便于非常规安装）
//	2. PATH 上的 bash.exe / git.exe（`git --exec-path` 反推安装根）
//	3. 默认安装目录（Program Files / Program Files (x86) / LocalAppData）
//
// **结果缓存**：每次跑命令都做一遍文件查找与子进程调用太浪费；而 Git 装完
// 不重启应用的场景很少见（真遇到了重启一次即可）。
func gitBashShell() string {
	gitBashOnce.Do(func() { gitBashPath = findGitBash() })
	return gitBashPath
}

// resetGitBashCache 清掉缓存（测试用：同一个进程里模拟"装/没装 Git Bash"）。
func resetGitBashCache() {
	gitBashOnce = sync.Once{}
	gitBashPath = ""
}

func findGitBash() string {
	if !isWindows() {
		return ""
	}
	if custom := strings.TrimSpace(os.Getenv("SIMPLE_AGENT_GIT_BASH")); custom != "" {
		if isFile(custom) {
			return custom
		}
	}
	// **先**从 git.exe 反推安装根：<root>/cmd/git.exe → <root>/bin/bash.exe。
	//
	// 必须先试这个，不能直接信 PATH 上的 `bash.exe`：Windows 自带的
	// C:\Windows\system32\bash.exe 是 **WSL 的入口**，在这台机器上看起来
	// "存在"，实际跑起来要么报"没有已安装的发行版"，要么把参数交给 WSL 的
	// 另一套解析（实测：`bash -lc "for ...; do ...; done"` 会被拆错，
	// 报 `syntax error near unexpected token`）。Git Bash 才是我们要的那个。
	if gitPath, err := exec.LookPath("git.exe"); err == nil {
		root := filepath.Dir(filepath.Dir(gitPath))
		if candidate := filepath.Join(root, "bin", "bash.exe"); isFile(candidate) {
			return candidate
		}
	}
	// PATH 上的 bash.exe：**排除 system32 下的 WSL 入口**
	if path, err := exec.LookPath("bash.exe"); err == nil && isFile(path) && !isWSLBash(path) {
		return path
	}
	// 默认安装位置
	var roots []string
	for _, env := range []string{"ProgramFiles", "ProgramFiles(x86)", "LocalAppData"} {
		if base := os.Getenv(env); base != "" {
			roots = append(roots, filepath.Join(base, "Git"))
		}
	}
	for _, root := range roots {
		candidate := filepath.Join(root, "bin", "bash.exe")
		if isFile(candidate) {
			return candidate
		}
	}
	return ""
}

// isWSLBash 判断这个 bash.exe 是不是 Windows 自带的 WSL 入口。
//
// 判据是路径（system32 / Sysnative 下），而不是跑一次探测：探 WSL 会拉起
// 虚拟机，慢且可能有副作用；而 Git Bash 从不装在 system32 里。
func isWSLBash(path string) bool {
	lower := strings.ToLower(filepath.ToSlash(path))
	return strings.HasSuffix(lower, "/windows/system32/bash.exe") ||
		strings.HasSuffix(lower, "/windows/sysnative/bash.exe")
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// quoteWindowsArg 把一个值包成 CreateProcess 命令行里的单个参数。
//
// 规则来自 Windows 的 CommandLineToArgvW（也是 MSVC 运行时与 Git Bash 的
// `msys` 启动器共同遵循的那一套）：
//   - 整个值用双引号包起来；
//   - 值里的 `"` 写成 `\"`，并且它前面的反斜杠数量要翻倍；
//   - 值末尾的反斜杠要翻倍，否则它会去转义我们补上的收尾引号。
//
// 为什么不用 Go 的 `exec.Command(name, args...)`：它对 cmd.exe 的转义是错的
// （golang/go#17149 那类问题），而我们要么走 cmd /C、要么走 bash -lc，
// 两者都要求"命令是原样的一段文本"，只能自己拼 CmdLine。
func quoteWindowsArg(value string) string {
	var out strings.Builder
	out.WriteByte('"')
	backslashes := 0
	for _, r := range value {
		switch r {
		case '\\':
			backslashes++
			continue
		case '"':
			// 引号前的反斜杠翻倍，再补一个转义用的反斜杠
			out.WriteString(strings.Repeat(`\`, backslashes*2+1))
			out.WriteByte('"')
			backslashes = 0
		default:
			if backslashes > 0 {
				out.WriteString(strings.Repeat(`\`, backslashes))
				backslashes = 0
			}
			out.WriteRune(r)
		}
	}
	if backslashes > 0 {
		out.WriteString(strings.Repeat(`\`, backslashes*2))
	}
	out.WriteByte('"')
	return out.String()
}