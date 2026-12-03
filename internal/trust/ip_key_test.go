package trust_test

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"simple-agent/internal/trust"
)

// **执行端按 IP 识别，端口不参与判断**。
//
// 真实踩到：viewer 每次执行端重启都弹指纹确认框。原因是执行端用
// `--listen :0` 随机端口，每次重启都换一个，而信任记录按"角色+地址
// （含端口）"存 —— 新的端口查不到旧记录，于是每次都当成首次连接。
//
// 身份是"某个 IP 上的那个执行端"：同一个 IP、同一个证书，端口变了
// 还是同一台机器。
func TestExecutorTrustedByIPIgnoringPort(t *testing.T) {
	store, err := trust.Open(filepath.Join(t.TempDir(), "known_hosts"))
	if err != nil {
		t.Fatal(err)
	}
	// 先信任 10.0.0.5:8221
	if err := store.TrustByIP(trust.RoleExecutor, "10.0.0.5:8221", fingerprintA); err != nil {
		t.Fatal(err)
	}

	// 同一个 IP，换了个端口（执行端重启后的正常情况）→ 仍然可信
	status, err := store.CheckByIP(trust.RoleExecutor, "10.0.0.5:55902", fingerprintA)
	if err != nil {
		t.Fatal(err)
	}
	if status != trust.StatusKnown {
		t.Fatalf("换端口不该重新确认，实际 %v", status)
	}

	// 换成纯 IP 写法也该命中
	status, err = store.CheckByIP(trust.RoleExecutor, "10.0.0.5", fingerprintA)
	if err != nil {
		t.Fatal(err)
	}
	if status != trust.StatusKnown {
		t.Fatalf("纯 IP 写法应命中，实际 %v", status)
	}
}

// **同一个 IP 换了证书必须报"变了"**（这是不能简单复用按指纹识别的理由）。
//
// 按指纹识别会让这种情况命中不了任何记录，于是告警从"和上次不一样了，
// 可能有人在冒充"降级成"首次连接" —— 防中间人的提示被削弱。
func TestChangedFingerprintOnSameIPIsChanged(t *testing.T) {
	store, err := trust.Open(filepath.Join(t.TempDir(), "known_hosts"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.TrustByIP(trust.RoleExecutor, "10.0.0.5:8221", fingerprintA); err != nil {
		t.Fatal(err)
	}

	// 同 IP、不同端口、不同指纹 → 必须报"变了"
	status, err := store.CheckByIP(trust.RoleExecutor, "10.0.0.5:60000", fingerprintB)
	if status != trust.StatusChanged {
		t.Fatalf("同 IP 换证书应报「变了」，实际 %v", status)
	}
	changed, ok := err.(*trust.ChangedError)
	if !ok {
		t.Fatalf("应返回 ChangedError，实际 %T", err)
	}
	if changed.Known != fingerprintA || changed.Got != fingerprintB {
		t.Fatalf("错误里应同时带旧指纹和新指纹：%+v", changed)
	}
}

// 陌生的 IP 仍然是"未知"（要问用户）。
func TestUnknownIPNeedsConfirmation(t *testing.T) {
	store, err := trust.Open(filepath.Join(t.TempDir(), "known_hosts"))
	if err != nil {
		t.Fatal(err)
	}
	status, err := store.CheckByIP(trust.RoleExecutor, "10.0.0.99:8221", fingerprintA)
	if err != nil {
		t.Fatalf("未知对端不该报错：%v", err)
	}
	if status != trust.StatusUnknown {
		t.Fatalf("陌生 IP 应报未知，实际 %v", status)
	}
}

// 执行端重启多次不该让 known_hosts 堆积"只有端口不同"的垃圾条目。
func TestTrustByIPIsIdempotentAcrossPorts(t *testing.T) {
	store, err := trust.Open(filepath.Join(t.TempDir(), "known_hosts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, port := range []string{"8221", "55902", "60123", "61000"} {
		if err := store.TrustByIP(trust.RoleExecutor, "10.0.0.5:"+port, fingerprintA); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(store.Entries()); got != 1 {
		t.Fatalf("同 IP 只该有一条记录，实际 %d 条：%+v", got, store.Entries())
	}
	entry := store.Entries()[0]
	if entry.Addr != "10.0.0.5" {
		t.Fatalf("记录里不该带端口，实际 %q", entry.Addr)
	}
	if !entry.ByIP {
		t.Fatalf("应标记为按 IP 识别：%+v", entry)
	}
}

// 落盘用 ip: 前缀，重新打开后仍然生效（这是"重启后不弹窗"的关键）。
func TestIPKeyedEntryRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts")
	store, err := trust.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.TrustByIP(trust.RoleExecutor, "10.0.0.5:8221", fingerprintA); err != nil {
		t.Fatal(err)
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(content), "ip:10.0.0.5") {
		t.Fatalf("落盘应带 ip: 前缀，实际内容：\n%s", content)
	}

	reopened, err := trust.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	// 换端口后（模拟执行端重启）仍然可信
	status, err := reopened.CheckByIP(trust.RoleExecutor, "10.0.0.5:59999", fingerprintA)
	if err != nil {
		t.Fatal(err)
	}
	if status != trust.StatusKnown {
		t.Fatalf("重新打开后换端口仍应可信，实际 %v", status)
	}
}

// IPv6 地址要能被正确按 IP 匹配（不能因为手切冒号而错位）。
func TestIPv6TrustedByIP(t *testing.T) {
	store, err := trust.Open(filepath.Join(t.TempDir(), "known_hosts"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.TrustByIP(trust.RoleExecutor, "[fd00::5]:8221", fingerprintA); err != nil {
		t.Fatal(err)
	}
	status, err := store.CheckByIP(trust.RoleExecutor, "[fd00::5]:60123", fingerprintA)
	if err != nil {
		t.Fatal(err)
	}
	if status != trust.StatusKnown {
		t.Fatalf("IPv6 换端口应命中，实际 %v", status)
	}
}

// 按 IP 记的条目不会被 CleanupLegacy 当旧格式清掉（否则又会开始弹窗）。
func TestCleanupLegacyKeepsIPEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts")
	store, err := trust.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.TrustByIP(trust.RoleExecutor, "10.0.0.5:8221", fingerprintA); err != nil {
		t.Fatal(err)
	}
	if err := store.CleanupLegacy(trust.RoleExecutor); err != nil {
		t.Fatal(err)
	}
	if got := len(store.Entries()); got != 1 {
		t.Fatalf("按 IP 记的条目不该被清掉，实际剩 %d 条", got)
	}
}

// 老格式（执行端按含端口的地址记）应被清掉 —— 那些记录端口一变就失效。
func TestCleanupLegacyRemovesAddrKeyedExecutor(t *testing.T) {
	path := filepath.Join(t.TempDir(), "known_hosts")
	legacy := "# header\n" +
		"executor\t10.0.0.5:8221\t" + fingerprintA + "\t2026-11-25T16:47:45+08:00\n" +
		"executor\t10.0.0.5:55902\t" + fingerprintA + "\t2026-11-25T16:47:46+08:00\n" +
		"relay\t1.2.3.4:7900\t" + fingerprintB + "\t2026-11-25T15:58:46+08:00\n"
	if err := os.WriteFile(path, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := trust.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.CleanupLegacy(trust.RoleExecutor); err != nil {
		t.Fatal(err)
	}

	for _, entry := range store.Entries() {
		if entry.Role == trust.RoleExecutor && !entry.ByIP && !entry.ByFingerprint {
			t.Fatalf("旧格式 executor 记录没被清掉：%+v", entry)
		}
	}
	// relay 记录不受影响
	if got := len(store.Entries()); got != 1 {
		t.Fatalf("只该剩下 relay 一条，实际 %d 条", got)
	}
}

// hostOf 的行为通过公开 API 间接验证：各种 addr 写法都应落到同一个 IP 键。
func TestHostOfVariants(t *testing.T) {
	cases := []struct{ dial, check string }{
		{"10.0.0.5:8221", "10.0.0.5:9999"},
		{"10.0.0.5:8221", "10.0.0.5"},
		{"[fd00::5]:8221", "[fd00::5]:9999"},
	}
	for _, c := range cases {
		store, err := trust.Open(filepath.Join(t.TempDir(), "known_hosts"))
		if err != nil {
			t.Fatal(err)
		}
		if err := store.TrustByIP(trust.RoleExecutor, c.dial, fingerprintA); err != nil {
			t.Fatal(err)
		}
		status, _ := store.CheckByIP(trust.RoleExecutor, c.check, fingerprintA)
		if status != trust.StatusKnown {
			t.Fatalf("%q 信任后，%q 应命中，实际 %v", c.dial, c.check, status)
		}
	}
}

// 确保 hostOf 用的 net.SplitHostPort 在 "host:port" 上是预期的 —— 顺便
// 固定一下我们对标准库行为的假设（写成纯 IP 时不带方括号）。
func TestSplitHostPortAssumption(t *testing.T) {
	host, port, err := net.SplitHostPort("10.0.0.5:8221")
	if err != nil || host != "10.0.0.5" || port != "8221" {
		t.Fatalf("标准库行为与假设不符：%q %q %v", host, port, err)
	}
	host, _, err = net.SplitHostPort("[fd00::5]:8221")
	if err != nil || host != "fd00::5" {
		t.Fatalf("IPv6 解析与假设不符：%q %v", host, err)
	}
}
