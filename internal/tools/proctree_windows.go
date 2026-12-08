//go:build windows

package tools

import (
	"context"
	"encoding/base64"
	"os/exec"
	"strconv"
	"syscall"
	"unicode/utf16"
)

// createNoWindow：不分配控制台窗口。GUI 程序（我们的应用没有控制台）调用
// cmd/taskkill 时，若不加这个标志会闪一下黑窗；HideWindow 只隐藏窗口，
// 控制台照样会被分配。
const createNoWindow = 0x08000000

// newShellCmd 构造执行命令的 *exec.Cmd。
//
// **不能用 exec.CommandContext(ctx, "cmd", "/C", command)**：Go 按
// CommandLineToArgvW 规则转义参数（把 `"` 变成 `\"`），而 cmd.exe 不认这套规则
// （golang/go#17149）。结果是 `echo "a b"` 变成 `echo \"a b\"`，输出里带反斜杠。
// 这会让带空格的路径、`git commit -m "msg"` 这类最常见用法全部出错。
// 所以直接给完整命令行（SysProcAttr.CmdLine），绕开 Go 的拼参数逻辑。
//
// Windows 下的 bash 走 **Git Bash**（见 gitBashShell），拿不到才退回 cmd.exe。
// 为什么优先 Git Bash：模型写出来的命令几乎都是 POSIX 语法（`grep`、`sed`、
// `find -name`、`$(...)`、管道），用同一个 shell 后 Windows 与 Linux 的行为
// 一致，模型不必为平台猜一套方言；而 cmd.exe 的方言（`dir`、`for /L`）恰恰
// 是模型最容易写错的地方。Git Bash 随 Git for Windows 一起装，开发机通常有。
func newShellCmd(ctx context.Context, kind shellKind, command string) *exec.Cmd {
	attr := &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: createNoWindow,
	}

	var cmd *exec.Cmd
	switch {
	case kind == shellPwsh:
		// 仅作兼容保留：工具表已不再注册 pwsh（Windows 上 bash 也走 Git Bash）。
		cmd = exec.CommandContext(ctx, "powershell")
		// -EncodedCommand 传 UTF-16LE base64：绕开所有引号与转义问题。
		// 同时把控制台输出编码强制成 UTF-8，否则中文输出是 GBK 字节。
		script := "[Console]::OutputEncoding = [Text.Encoding]::UTF8; " + command
		attr.CmdLine = "powershell -NoProfile -NonInteractive -EncodedCommand " + encodePowerShell(script)
	case gitBashShell() != "":
		bash := gitBashShell()
		cmd = exec.CommandContext(ctx, bash)
		// 与 POSIX 下的 `sh -c` 对齐，用 `-lc`：登录 shell 会把 Git Bash 自己的
		// PATH（/usr/bin、/mingw64/bin）带上，`grep`/`tar`/`ssh` 才找得到。
		//
		// 命令原样拼进 CmdLine（不经 Go 的转义）：Git Bash 的引号规则是 POSIX
		// 那套，Go 按 Windows 规则转义反而会破坏它。这里只把整条命令当作一个
		// 参数包起来（见 quoteWindowsArg）。
		attr.CmdLine = quoteWindowsArg(bash) + " -lc " + quoteWindowsArg(command)
	default:
		cmd = exec.CommandContext(ctx, "cmd")
		// /S 让 cmd 只剥掉最外层的一对引号，内部引号原样保留。
		//
		// 不拼 chcp 65001：它在没有控制台的 GUI 进程里不生效（实测），是死代码；
		// 而且会给模型发来的命令多叠一层 & 语义。编码问题交给 decodeConsole。
		attr.CmdLine = `cmd /S /C "` + command + `"`
	}
	cmd.SysProcAttr = attr
	return cmd
}

// encodePowerShell 把命令编码成 powershell -EncodedCommand 需要的 base64(UTF-16LE)。
func encodePowerShell(command string) string {
	units := utf16.Encode([]rune(command))
	buf := make([]byte, 0, len(units)*2)
	for _, unit := range units {
		buf = append(buf, byte(unit), byte(unit>>8))
	}
	return base64.StdEncoding.EncodeToString(buf)
}

// killProcessTree 用 taskkill /T /F 结束整棵进程树。
//
// 直接 Process.Kill() 只结束 cmd.exe，孙进程（编译器、ping 等）会变孤儿继续
// 运行，并继续持有输出临时文件。
func killProcessTree(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	taskkill := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid))
	// 同样不能闪窗：这是从 GUI 进程里启动的
	taskkill.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: createNoWindow}
	if err := taskkill.Run(); err != nil {
		// taskkill 失败（进程已退出/无权限）时退回单进程 kill
		return cmd.Process.Kill()
	}
	return nil
}
