package main

import (
	"os"
	"path/filepath"
	"testing"

	"simple-agent/internal/config"
	"simple-agent/internal/providers"
)

// deepseek-v4.1-flash 的实际价目能落进配置（示例里用的就是这一组）。
func TestDeepSeekFlashCostParses(t *testing.T) {
	const yamlBody = `
active_model: deepseek-v4.1-flash
providers:
  paperhub:
    base_url: https://tc-paperhub.diezhi.net/v1
    api_key_env: PAPERHUB_API_KEY
    models:
      - id: deepseek-v4.1-flash
        context_window: 1M
        cost:
          input: 0.3
          output: 1.2
          cache_read: 0.006
          cache_write: 0
`
	dir := t.TempDir()
	path := filepath.Join(dir, "simple-agent.yaml")
	if err := os.WriteFile(path, []byte(yamlBody), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := cfg.Providers["paperhub"]
	if !ok {
		t.Fatal("没有解析出 paperhub")
	}
	if len(entry.Models) != 1 {
		t.Fatalf("模型数量不对：%d", len(entry.Models))
	}
	model := entry.Models[0]
	if model.Cost == nil {
		t.Fatal("cost 没被解析出来")
	}
	if model.Cost.Input != 0.3 || model.Cost.Output != 1.2 {
		t.Fatalf("单价不对：%+v", model.Cost)
	}
	if model.Cost.CacheRead == nil || *model.Cost.CacheRead != 0.006 {
		t.Fatalf("cache_read 不对：%v", model.Cost.CacheRead)
	}
	if int(model.ContextWindow) != 1_000_000 {
		t.Fatalf("context_window 解析不对：%d", model.ContextWindow)
	}
}

// 价格要能一路传到 provider 层（ModelSpec → ModelConfig），否则界面取不到。
func TestCostReachesModelConfig(t *testing.T) {
	env := "PAPERHUB_API_KEY"
	registry := providers.NewRegistry()
	registry.ApplyOverrides([]providers.Override{{
		ID: "paperhub", Kind: providers.KindOpenAI,
		BaseURL:   "https://example.invalid/v1",
		APIKeyEnv: &env,
		Models: []providers.ModelSpec{{
			ID:   "deepseek-v4.1-flash",
			Cost: providers.ModelCost{Input: 0.3, Output: 1.2, CacheRead: 0.006},
		}},
	}})
	entry, ok := registry.Get("paperhub")
	if !ok {
		t.Fatal("没有注册成功")
	}
	model, found := entry.Config.Model("deepseek-v4.1-flash")
	if !found {
		t.Fatal("找不到模型")
	}
	if !model.Cost.Configured() || model.Cost.CacheRead != 0.006 {
		t.Fatalf("价格没传到 ModelConfig：%+v", model.Cost)
	}
}

// 没写 cost 的模型：Configured() 为假，调用方据此**整段隐藏**花费。
func TestModelWithoutCostIsNotConfigured(t *testing.T) {
	var empty providers.ModelCost
	if empty.Configured() {
		t.Fatalf("零值不该 Configured：%+v", empty)
	}
	// 只有 output 也算配了（有些模型输入免费）
	if !(providers.ModelCost{Output: 1.2}).Configured() {
		t.Fatal("只配 output 也应算配置了")
	}
}
