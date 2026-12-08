package config

import "testing"

// 价格配置的两种写法与默认值。
func TestCostConfigResolve(t *testing.T) {
	// 不写 = 零值 = 不显示花费
	if cost := (*ModelCostEntry)(nil).resolve(); cost.Configured() {
		t.Fatalf("没配置时不该 Configured：%+v", cost)
	}

	// 只写 input/output：cache_read 默认按 input 价（宁可高估，也不假装缓存免费）
	entry := &ModelCostEntry{Input: 0.3, Output: 1.2}
	cost := entry.resolve()
	if cost.Input != 0.3 || cost.Output != 1.2 {
		t.Fatalf("基本单价没透传：%+v", cost)
	}
	if cost.CacheRead != 0.3 {
		t.Fatalf("cache_read 不写时应沿用 input 价：%+v", cost)
	}

	// 显式写 0 表示"缓存不要钱"（与"没写"是两件事）
	zero := 0.0
	entry = &ModelCostEntry{Input: 0.3, Output: 1.2, CacheRead: &zero}
	if got := entry.resolve().CacheRead; got != 0 {
		t.Fatalf("显式写 0 应生效：%v", got)
	}
}