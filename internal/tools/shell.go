package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	defaultTimeoutMs = 120_000
	maxTimeoutMs     = 600_000
	// maxOutputBytes 是**进模型上下文**的输出上限。
	//
	// 参照 FreeHand 的 tool_output_max_chars（40000 字符）：超出的部分不能简单
	// 掉尾巴，因为最关键的往往在末尾（编译错误、测试失败的汇总），所以按
	// "头 + 尾" 中间截断，完整输出落盘并把路径告诉模型（见 outputTail）。
	maxOutputBytes = 40_000
	// spillDirName 是完整输出的落盘目录名（在工具上下文的数据目录下）。
	spillDirName = "tool-output"
)

// shellKind 决定解释器。
//
// 只保留**一个**对模型可见的 shell 工具（bash）：Windows 上有 Git Bash 就用
// Git Bash，没有则退回 cmd.exe（见 proctree_windows.go）。pwsh 不再注册 ——
// 多一个同义工具只会让模型多一次"选哪个"的犹豫，还多一段常驻描述。
//
// shellPwsh 常量保留给 runCommand 的兼容路径与测试（执行实现仍在），
// 但工具表里已经没有它的入口。
type shellKind int

const (
	shellBash shellKind = iota
	shellPwsh
)

func bashTool() *ToolDef {
	return bashToolWithGuide(true)
}

// bashToolWithGuide 构造 bash 工具；dedicatedTools 决定指导里提不提
// "优先用专用的文件/搜索工具"。
//
// 为什么需要这个参数：最小工具表（Options.Minimal）下**只有 bash**，
// 那句"优先用 read/grep 而不是 cat/grep"会把模型引向不存在的工具 ——
// 它要么报"未知工具"，要么反复试错。指导必须与实际工具表一致。
func bashToolWithGuide(dedicatedTools bool) *ToolDef {
	// 核心是**第一个**要点：一次做完多件事。
	//
	// 为什么值得放在最前面：每次工具往返都要把整段上下文重发一遍（prompt
	// cache 只省掉"已命中"的部分，每步新增的那一小段必然重算）。实测一个
	// 125 步的回合，每步净重算 ~800 token —— 100 步就是 8 万 token 的纯开销。
	// 把"三次 cat 合并成一次"省下的不是模型时间，是**真金白银的输入费**。
	//
	// 写法上刻意给"具体动作"而不是抽象要求（"尽量合并命令"模型记不住）：
	// 用 && 串起来、用 for/glob 代替重复调用、cd 和查询放同一句里。
	guidance := "Prefer ONE compound command over several round-trips: chain with &&, " +
		"use globs and for-loops instead of repeating the same command, and do the " +
		"inspect-then-act in a single call. Every extra round-trip re-sends the whole " +
		"context, and a failed retry is the most expensive outcome of all."
	if dedicatedTools {
		guidance += " Prefer the dedicated file and search tools over shell commands such as cat, find or grep." +
			" When a command may print a lot, narrow it first (grep -c / head) instead of dumping" +
			" everything and then reading the file again."
	} else {
		guidance += " This is your only tool: use it for everything — reading and writing files, " +
			"searching, running tests. Prefer the system's own utilities (cat, sed, grep, find, rg) " +
			"over improvising, and show enough output to verify what you did." +
			" When a command may print a lot, narrow it first (grep -c / head) instead of dumping" +
			" everything and then reading the file again."
	}
	guidance += " Check the [exit code: N] marker on every bash result; " +
		"investigate failures before moving on."
	return &ToolDef{
		Name:        "bash",
		Description: bashDescription(),
		Guidance:    guidance,
		Parameters:  shellParams(),
		Run: func(ctx context.Context, args Args, tc *ToolContext) (ToolReturn, error) {
			return runCommand(ctx, args, tc, shellBash)
		},
	}
}

// bashDescription 按**实际解释器**描述这个工具。
//
// 描述必须与实现一致：说"sh 语法"却跑 cmd.exe，模型会写一堆 POSIX 命令然后
// 收到一堆语法错误；反过来（说 cmd、实际是 bash）它会避开 `grep` 这类真正
// 能用的东西。所以这里查一次 shell 判定（结果有缓存，见 gitBashShell）。
func bashDescription() string {
	if !isWindows() {
		return "Run a shell command (sh -c) and return its combined output and exit code."
	}
	if gitBashShell() != "" {
		return "Run a bash command (Git Bash, bash -lc) on Windows and return its combined output and exit code. " +
			"Use POSIX syntax: pipes, $(...), grep/sed/find all work; Windows paths are passed through as given."
	}
	return "Run a shell command on Windows via cmd /C (use cmd syntax; Git Bash was not found) " +
		"and return its combined output and exit code."
}

func pwshTool() *ToolDef {
	return &ToolDef{
		Name: "pwsh",
		Description: "Run a PowerShell command via powershell.exe (Windows PowerShell 5.1) and return " +
			"its combined output and exit code.",
		Guidance: "Non-zero exits are reported as [exit code: N] markers; investigate failures before moving on. " +
			"On Windows a killed process settles as [exit code: 1] without a signal marker; " +
			"treat a bare exit 1 after an interruption as a termination, not a command failure.",
		Parameters: shellParams(),
		Run: func(ctx context.Context, args Args, tc *ToolContext) (ToolReturn, error) {
			return runCommand(ctx, args, tc, shellPwsh)
		},
	}
}

func shellParams() map[string]any {
	syntax := "sh syntax"
	if isWindows() {
		if gitBashShell() != "" {
			syntax = "POSIX shell (bash) syntax"
		} else {
			syntax = "cmd syntax (Git Bash not found)"
		}
	}
	return schema(map[string]any{
		"command": map[string]any{"type": "string",
			"description": "The shell command to execute (" + syntax + ")."},
		"timeoutMs": map[string]any{"type": "number",
			"description": fmt.Sprintf("Timeout in milliseconds. Defaults to %d.", defaultTimeoutMs)},
		"workdir": map[string]any{"type": "string",
			"description": "Working directory for this command. Defaults to the session working directory; " +
				"a relative path is resolved against it (shell tools are only available in full access mode, " +
				"so absolute paths outside the workspace are allowed)."},
		"description": map[string]any{"type": "string",
			"description": "Clear, concise description of what this command does in active voice."},
	}, "command")
}

// ErrShellDisabled 表示命令执行被配置关闭。
//
// 文案里的文件名用**当前默认格式**（YAML）：写 simple-agent.toml 会让照着做的
// 用户新建一份旧格式文件，虽然还能读，但配置优先级和文档口径都会对不上。
var ErrShellDisabled = errors.New(
	"命令执行已禁用。启用方式（任选其一）：① 启动参数 --allow-shell；" +
		"② 环境变量 SIMPLE_AGENT_ALLOW_SHELL=1；③ 配置文件 simple-agent.yaml 中写 allow_shell: true")

func runCommand(ctx context.Context, args Args, tc *ToolContext, shell shellKind) (ToolReturn, error) {
	if !tc.AllowShell {
		return ToolReturn{}, ErrShellDisabled
	}
	command, err := args.Str("command")
	if err != nil {
		return ToolReturn{}, err
	}
	if command == "" {
		return ToolReturn{}, fmt.Errorf("command 不能为空")
	}

	workdir := tc.Cwd()
	if raw := args.OptStr("workdir"); raw != "" {
		if workdir, err = Resolve(tc, raw); err != nil {
			return ToolReturn{}, err
		}
	}
	info, statErr := os.Stat(workdir)
	if statErr != nil || !info.IsDir() {
		return ToolReturn{}, fmt.Errorf("workdir 不是目录：%s", workdir)
	}

	timeoutMs := int64(defaultTimeoutMs)
	if v, ok := args.Int("timeoutMs"); ok {
		timeoutMs = int64(v)
	}
	if timeoutMs < 1000 {
		timeoutMs = 1000
	}
	if timeoutMs > maxTimeoutMs {
		timeoutMs = maxTimeoutMs
	}
	timeout := time.Duration(timeoutMs) * time.Millisecond

	// 输出重定向到临时文件：管道缓冲区写满会让子进程阻塞在写操作上（经典死锁）。
	outFile, err := os.CreateTemp("", "simple-agent-cmd-*.out")
	if err != nil {
		return ToolReturn{}, fmt.Errorf("创建临时文件失败：%w", err)
	}
	defer os.Remove(outFile.Name())
	defer outFile.Close()

	errFile, err := os.CreateTemp("", "simple-agent-cmd-*.err")
	if err != nil {
		return ToolReturn{}, fmt.Errorf("创建临时文件失败：%w", err)
	}
	defer os.Remove(errFile.Name())
	defer errFile.Close()

	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cmd := newShellCmd(runCtx, shell, command)
	cmd.Dir = workdir
	cmd.Stdout = outFile
	cmd.Stderr = errFile
	cmd.Stdin = nil // 交互式命令读到 EOF 直接退出，而不是挂住

	var killed atomic.Bool
	// CommandContext 的默认 Cancel 只杀直接子进程：cmd /C 起的孙进程（编译、ping）
	// 会变孤儿继续跑，并继续持有输出临时文件。这里改为杀整棵进程树。
	cmd.Cancel = func() error {
		killed.Store(true)
		if err := killProcessTree(cmd); err != nil {
			return err
		}
		return nil
	}
	cmd.WaitDelay = 5 * time.Second

	started := time.Now()
	runErr := cmd.Run()
	elapsed := time.Since(started)

	// 输出不在这里一次性读进内存：先拼接成完整文本（stdout + stderr），
	// 再由 outputTail 决定"进上下文的部分"与"落盘的全量"。
	output := readAll(outFile.Name())
	stderr := readAll(errFile.Name())
	if stderr != "" {
		if output != "" && !hasSuffixNewline(output) {
			output += "\n"
		}
		output += stderr
	}
	// 全量落盘 + 中间截断：失控的命令能写出几个 GB，所以**落盘也要限流**
	// （见 spillOutput），但限额远高于进上下文的那一份。
	output = spillOutput(tc, output)

	if ctx.Err() != nil {
		// 用户停止：不是工具本身的失败，但要给出可读原因
		return ToolReturn{}, context.Canceled
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		return ToolReturn{}, fmt.Errorf("命令超时（%d ms，cwd=%s）：%s\n--- 已产生输出 ---\n%s",
			timeoutMs, workdir, command, output)
	}
	if runErr != nil && !killed.Load() {
		if _, ok := runErr.(*exec.ExitError); !ok {
			return ToolReturn{}, fmt.Errorf("无法启动进程：%w", runErr)
		}
	}

	exitCode := 0
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}
	// 元信息走结构化字段，不再拼进 Output 第一行。
	//
	// 但 **Output 里仍要保留一行摘要**给模型：模型看不到 Exec 字段，
	// 它需要知道命令成没成功、跑了多久（尤其 "exit_code=0 但没有输出"
	// 和 "命令失败" 是两种完全不同的情况）。
	//
	// 区别在于：给模型的是一句人话，给界面的是可排版的结构。
	exec := &ExecInfo{ExitCode: exitCode, ElapsedMS: elapsed.Milliseconds(), Cwd: workdir}
	header := fmt.Sprintf("exit_code=%d elapsed=%dms cwd=%s\n", exitCode, elapsed.Milliseconds(), workdir)
	body := header + output
	if exitCode != 0 {
		// 非零退出码当错误：is_error=true 让模型知道要纠正，但输出要完整保留
		ret := ToolReturn{Output: body, Exec: exec}
		return ret, errors.New(body)
	}
	ret := OutputOf(body)
	ret.Exec = exec
	return ret, nil
}

// readAll 读取输出文件的**全部**内容（受 spillLimit 保护）。
//
// 不能先 os.ReadFile 再截断：失控的命令（yes、死循环打印、cat 大文件）在 120 秒
// 内能写出好几个 GB，整个读进内存会 OOM。这里只读到 spillLimit，超出的部分
// 由 spillOutput 用"文件截断"的方式记账（模型知道总大小，但拿不到中间那段）。
func readAll(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()

	data, err := io.ReadAll(io.LimitReader(file, spillLimit))
	if err != nil && len(data) == 0 {
		return ""
	}
	return decodeConsole(data)
}

// spillLimit 是单个工具**最多读进内存**的输出字节数（远超进上下文的那一份）。
const spillLimit = 4 << 20 // 4 MiB

// spillOutput 把超长输出落盘，并返回**适合进上下文**的版本（头 + 尾）。
//
// 参照 FreeHand 的 truncate_middle + log/outputs/：中间截断而不是砍尾巴。
// 理由很实在：编译错误、`go test` 的失败汇总、panic 栈尾都在**末尾**，
// 只留前 40KB 恰好把它们全部丢掉，模型只能猜。
//
// 落盘位置在会话的数据目录（tc.StateDir）下；拿不到目录（测试、没接存储）
// 时只做截断，不写文件 —— 截断本身就是安全兜底，落盘只是锦上添花。
func spillOutput(tc *ToolContext, text string) string {
	if len(text) <= maxOutputBytes {
		return text
	}
	fullPath := ""
	if tc != nil {
		fullPath = writeSpill(tc, text)
	}
	head := maxOutputBytes / 3
	tail := maxOutputBytes - head
	// 都退回完整 UTF-8 字符边界：中文被切成半个会变成替换字符。
	//
	// 必须**从头/尾各自扫描**：decoded 的每个 rune 都是完整的，
	// 所以从 head 往后找第一个 RuneStart 一定落在字符边界上；
	// 尾部同理从后往前找。用"单点检查"会漏掉 4 字节字符。
	for head > 0 && !utf8.RuneStart(text[head]) {
		head--
	}
	for tail > 0 && isContinuation(text[len(text)-tail]) {
		tail--
	}
	removed := len(text) - head - tail
	where := ""
	if fullPath != "" {
		where = fmt.Sprintf("；完整输出：%s（可用 read/grep 查看）", fullPath)
	}
	return text[:head] +
		fmt.Sprintf("\n…（中间 %d 字节已省略%s）…\n", removed, where) +
		text[len(text)-tail:]
}

// writeSpill 把完整输出写进数据目录，返回给模型看的路径（失败返回空串）。
//
// 文件名带纳秒时间戳：同一个会话里连续跑失败的命令不会互相覆盖，
// 模型回头 `read` 也总能找到"刚才那一次"的输出。
func writeSpill(tc *ToolContext, text string) string {
	base := tc.StateDir()
	if base == "" {
		return ""
	}
	dir := filepath.Join(base, spillDirName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return ""
	}
	name := fmt.Sprintf("out-%d.log", time.Now().UnixNano())
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		return ""
	}
	return path
}

func hasSuffixNewline(s string) bool {
	return len(s) > 0 && s[len(s)-1] == '\n'
}

// isContinuation 报告这个字节是不是 UTF-8 的续字节（10xxxxxx）。
func isContinuation(b byte) bool { return b&0xC0 == 0x80 }
