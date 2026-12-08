package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"simple-agent/internal/config"
)

// **兼容性**：升级前的老启动脚本 / 老配置 / 老环境变量都不能让进程起不来。
//
// 这条是"防止无法启动"的守门测试。allow_shell 取消后，以下三种情况
// 都必须被正常接受（不报"未知参数"、不因配置项而失败）：
//
//	① 命令行还在传 --allow-shell / --no-shell
//	② 配置文件里还写着 allow_shell: true / false
//	③ 环境变量还在设 SIMPLE_AGENT_ALLOW_SHELL
func TestLegacyAllowShellDoesNotBlockStartup(t *testing.T) {
	dir := t.TempDir()

	for _, value := range []string{"true", "false"} {
		path := filepath.Join(dir, "legacy-"+value+".yaml")
		if err := os.WriteFile(path, []byte("allow_shell: "+value+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(path, nil)
		if err != nil {
			t.Fatalf("配置文件 allow_shell: %s 不该导致启动失败：%v", value, err)
		}
		// 无论配的是什么，bash 都可用
		if !cfg.AllowShell {
			t.Fatalf("allow_shell: %s 生效了（应恒为 true）", value)
		}
	}

	for _, flag := range []string{"--allow-shell", "--no-shell"} {
		cfg, err := config.Load(filepath.Join(dir, "missing.yaml"), []string{flag})
		if err != nil {
			t.Fatalf("命令行 %s 不该导致启动失败：%v", flag, err)
		}
		if !cfg.AllowShell {
			t.Fatalf("命令行 %s 改变了 AllowShell（应恒为 true）", flag)
		}
	}

	// 环境变量同样：设了任何值都不该让 AllowShell 变成 false
	for _, value := range []string{"1", "0", "true", "false", "瞎写的"} {
		t.Setenv("SIMPLE_AGENT_ALLOW_SHELL", value)
		cfg, err := config.Load(filepath.Join(dir, "missing.yaml"), nil)
		if err != nil {
			t.Fatalf("SIMPLE_AGENT_ALLOW_SHELL=%s 不该导致启动失败：%v", value, err)
		}
		if !cfg.AllowShell {
			t.Fatalf("SIMPLE_AGENT_ALLOW_SHELL=%s 把 AllowShell 改成了 false", value)
		}
	}
}
