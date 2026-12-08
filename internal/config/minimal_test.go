package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"simple-agent/internal/config"
)

// 默认只给模型 shell 一个工具（对齐 FreeHand）。
//
// 这条守住的是"默认值别被悄悄改回去"：曾经默认是 false，用户重新编译后
// 发现还是 16 个工具，得自己翻配置项才改得动。
func TestMinimalToolsDefaultsOn(t *testing.T) {
	cfg, err := config.Load(filepath.Join(t.TempDir(), "missing.yaml"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.MinimalTools {
		t.Fatal("minimal_tools 应默认开启（只留 bash）")
	}
}

// 配置文件里显式写 false 要能关掉（完整工具表回来）。
func TestMinimalToolsCanBeDisabled(t *testing.T) {
	path := filepath.Join(t.TempDir(), "simple-agent.yaml")
	if err := os.WriteFile(path, []byte("minimal_tools: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinimalTools {
		t.Fatal("显式写 false 应关闭 minimal_tools")
	}
}

// allow_shell 已取消：恒为 true，与 minimal_tools 无关。
func TestMinimalToolsIsIndependentOfAllowShell(t *testing.T) {
	cfg, err := config.Load(filepath.Join(t.TempDir(), "missing.yaml"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AllowShell {
		t.Fatal("allow_shell 应恒为 true（bash 始终可用）")
	}
	if !cfg.MinimalTools {
		t.Fatal("minimal_tools 默认开启")
	}
	// 即使旧配置里写着 allow_shell: false，Minimal 也照样生效
	path := filepath.Join(t.TempDir(), "legacy.yaml")
	if err := os.WriteFile(path, []byte("allow_shell: false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	legacy, err := config.Load(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !legacy.MinimalTools {
		t.Fatal("旧配置里的 allow_shell:false 不该影响 minimal_tools")
	}
}
