package peerverify_test

import (
	"testing"

	"simple-agent/internal/peerverify"
	"simple-agent/internal/trust"
)

// **ByIP：执行端重启换端口后不再询问用户**。
//
// 这是用户报告的症状：每次执行端重启，viewer 就弹一次指纹确认框。
// 根因是执行端用 `--listen :0` 随机端口，而信任记录按含端口的地址存。
// ByIP 让端口不参与判断 —— 同一个 IP、同一个证书就是同一台机器。
func TestByIPSecondPortDoesNotAsk(t *testing.T) {
	store := newStore(t)
	asked := 0
	verifier := &peerverify.Verifier{
		Store: store,
		Role:  trust.RoleExecutor,
		ByIP:  true,
		Ask: func(peerverify.Request) (bool, error) {
			asked++
			return true, nil
		},
	}

	// 第一次：陌生 IP → 问一次
	if err := verifier.VerifyFingerprint("10.0.0.5:8221", fingerprintA); err != nil {
		t.Fatalf("首次应通过（用户同意）：%v", err)
	}
	if asked != 1 {
		t.Fatalf("首次应问一次，实际 %d 次", asked)
	}

	// 执行端重启，端口变了 → **不该再问**
	if err := verifier.VerifyFingerprint("10.0.0.5:55902", fingerprintA); err != nil {
		t.Fatalf("换端口应静默通过：%v", err)
	}
	if asked != 1 {
		t.Fatalf("换端口不该再问用户，实际共问 %d 次", asked)
	}
}

// ByIP 仍然保留"同 IP 换了证书"的告警：必须提示"变了"，而不是当成首次。
//
// 这正是不能简单复用 ByFingerprint 的原因 —— 那种做法会让攻击者换了
// 证书之后只看到"首次连接"，防中间人的提示被削弱。
func TestByIPChangedCertReportsChanged(t *testing.T) {
	store := newStore(t)
	if err := store.TrustByIP(trust.RoleExecutor, "10.0.0.5:8221", fingerprintA); err != nil {
		t.Fatal(err)
	}

	var got peerverify.Request
	verifier := &peerverify.Verifier{
		Store: store,
		Role:  trust.RoleExecutor,
		ByIP:  true,
		Ask: func(req peerverify.Request) (bool, error) {
			got = req
			return true, nil
		},
	}
	// 同 IP、换端口、**换证书**
	if err := verifier.VerifyFingerprint("10.0.0.5:60123", fingerprintB); err != nil {
		t.Fatalf("用户同意后应通过：%v", err)
	}
	if !got.Changed {
		t.Fatal("同 IP 换证书必须标记为「变了」，否则告警会降级成「首次连接」")
	}
	if got.Known != fingerprintA {
		t.Fatalf("应带上旧指纹，实际 %q", got.Known)
	}
}

// 不设 ByIP 时（relay 那种固定地址对端）行为保持不变：
// 地址变了就是陌生对端，要重新问。
func TestWithoutByIPAddrStillMatters(t *testing.T) {
	store := newStore(t)
	if err := store.Trust(trust.RoleRelay, "1.2.3.4:7900", fingerprintA); err != nil {
		t.Fatal(err)
	}
	asked := 0
	verifier := &peerverify.Verifier{
		Store: store,
		Role:  trust.RoleRelay,
		Ask: func(peerverify.Request) (bool, error) {
			asked++
			return true, nil
		},
	}
	// 同指纹、不同地址 → 对 relay 而言是另一个对端，仍要问
	if err := verifier.VerifyFingerprint("1.2.3.4:7901", fingerprintA); err != nil {
		t.Fatalf("应通过：%v", err)
	}
	if asked != 1 {
		t.Fatalf("relay 换地址应重新询问，实际问 %d 次", asked)
	}
}
