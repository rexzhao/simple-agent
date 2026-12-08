package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"simple-agent/internal/config"
	"simple-agent/internal/tools"
)

// 用**用户当前的真实配置**验证最终生效的工具表。
//
// 读的是 %APPDATA%\simple-agent\simple-agent.yaml（存在才测）：
// 这条不是单元测试，而是"我重新编译之后到底会看到什么"的核对入口。
//
//	go test ./cmd/simple-agent/ -run TestEffectiveToolsWithUserConfig -v
func TestEffectiveToolsWithUserConfig(t *testing.T) {
	path := filepath.Join(os.Getenv("APPDATA"), "simple-agent", "simple-agent.yaml")
	if _, err := os.Stat(path); err != nil {
		t.Skipf("没有用户配置文件：%v", err)
	}
	cfg, err := config.Load(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("配置：allow_shell=%v minimal_tools=%v status_line=%v",
		cfg.AllowShell, cfg.MinimalTools, cfg.StatusLine)

	options := tools.Options{
		AllowShell: cfg.AllowShell,
		WebFetch:   !cfg.DisableWebFetch,
		Minimal:    cfg.MinimalTools,
	}
	list := tools.BuiltinWith(options)
	t.Logf("最终工具表：%d 个", len(list))
	for _, tool := range list {
		t.Logf("  - %s", tool.Name)
	}

	// 期望：minimal 默认开 → bash + read_image（见 tools.BuiltinWith）
	if cfg.MinimalTools {
		names := make([]string, 0, len(list))
		for _, tool := range list {
			names = append(names, tool.Name)
		}
		if len(names) == 0 || names[0] != "bash" {
			t.Fatalf("最小工具表应以 bash 开头，实际 %v", names)
		}
	}
	fmt.Println()
}
