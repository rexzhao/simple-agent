package main

import (
	"os"
	"testing"
	"time"

	"simple-agent/internal/config"
	"simple-agent/internal/driver"
	"simple-agent/internal/host"
	"simple-agent/internal/providers"
	"simple-agent/internal/store"
	"simple-agent/internal/tcnet"
)

// TestTailcatServeAndViewer 是 tailcat 这条链路的**端到端**验证：
//
//	startTailcatListener（真实 accept 循环 + host.Serve）
//	  → 隧道 WireGuard
//	  → handshakeViewer（真实 hello/welcome + 口令）
//	  → host.NewRemote（真实镜像）
//	  → 发一条消息 → 假 runtime 回一句
//
// 与 TestHeadlessLifecycle 的差别只有"连接怎么建"：那条走 TLS+TCP，这条走隧道。
// 如果 tailcat 只换了连接而协议有半点走样，这条测试就过不去。
//
// 默认 skip：要连公共 DERP（协议层以外唯一的依赖）。手动跑：
//
//	TC_E2E=1 go test ./cmd/simple-agent/ -run TestTailcatServeAndViewer -v -timeout 3m
func TestTailcatServeAndViewer(t *testing.T) {
	if os.Getenv("TC_E2E") == "" {
		t.Skip("需要外网（公共 DERP）：设 TC_E2E=1 运行")
	}
	dataDir := t.TempDir()
	catalog := store.NewCatalog(dataDir)
	blobs, err := store.NewBlobs(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	post := serialPost()

	local := host.NewLocal(host.Config{
		Catalog: catalog, Blobs: blobs, Runtime: &headlessRuntime{},
		Selection:    providers.Selection{ProviderID: "fake", Model: "m"},
		SystemPrompt: "你是助手", Workspace: t.TempDir(), MaxToolRounds: 3,
		ContextWindow: 200_000, Post: post,
	})
	// 会话日志要在测试结束前关掉：不关的话 Windows 上 TempDir 清理会失败
	// （"file is being used by another process"），测试明明通过了却报 FAIL。
	defer local.Close()
	if local.Active() == nil {
		local.NewSession("")
	}
	sess := local.Active().ID

	cfg := &config.Config{DataDir: dataDir}
	const token = "端到端口令"
	stop, endpoint, err := startTailcatListener(cfg, local, post, remoteOptions{
		tailcat: true, relayToken: token,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	t.Logf("执行端地址 %s", endpoint)

	dialer := tcnet.NewDialer(t.Logf)
	defer dialer.Close()
	raw, err := dialer.Dial(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := handshakeViewer(raw, token)
	if err != nil {
		t.Fatalf("握手失败：%v", err)
	}
	viewer, err := host.NewRemote(conn, post)
	if err != nil {
		t.Fatal(err)
	}
	defer viewer.Close()
	waitFor(t, "展示端连上", func() bool { return viewer.Connected() })

	payload, _ := host.EncodePayload(host.SendPayload{Text: "在吗"})
	if _, err := viewer.Submit(host.Command{SessionID: sess, Kind: "send", Payload: payload}); err != nil {
		t.Fatal(err)
	}
	// 会话状态只在该会话自己的线程（serialPost 队列）上读
	done := make(chan bool, 1)
	for i := 0; i < 500; i++ {
		post(func() {
			session := local.Session(sess)
			done <- session != nil && len(session.Conversation().Entries()) > 0 &&
				session.Busy() == driver.BusyIdle
		})
		if <-done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	post(func() {
		session := local.Session(sess)
		done <- session != nil && len(session.Conversation().Entries()) > 0
	})
	if !<-done {
		t.Fatal("执行端没有产出回答（隧道通了但协议没跑起来？）")
	}
}

// 口令错了必须被拒：隧道本身会通（WireGuard 只管链路），
// 拒绝要发生在 hello/welcome 这一步。
func TestTailcatWrongTokenRejected(t *testing.T) {
	if os.Getenv("TC_E2E") == "" {
		t.Skip("需要外网（公共 DERP）：设 TC_E2E=1 运行")
	}
	dataDir := t.TempDir()
	catalog := store.NewCatalog(dataDir)
	blobs, err := store.NewBlobs(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	post := serialPost()
	local := host.NewLocal(host.Config{
		Catalog: catalog, Blobs: blobs, Runtime: &headlessRuntime{},
		Selection:    providers.Selection{ProviderID: "fake", Model: "m"},
		SystemPrompt: "你是助手", Workspace: t.TempDir(), MaxToolRounds: 3,
		ContextWindow: 200_000, Post: post, Token: "正确口令",
	})
	// 会话日志要在测试结束前关掉：不关的话 Windows 上 TempDir 清理会失败
	// （"file is being used by another process"），测试明明通过了却报 FAIL。
	defer local.Close()
	if local.Active() == nil {
		local.NewSession("")
	}
	cfg := &config.Config{DataDir: dataDir}
	stop, endpoint, err := startTailcatListener(cfg, local, post, remoteOptions{
		tailcat: true, relayToken: "正确口令",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	dialer := tcnet.NewDialer(t.Logf)
	defer dialer.Close()
	raw, err := dialer.Dial(endpoint)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := handshakeViewer(raw, "错的口令"); err == nil {
		t.Fatal("错口令竟然握手成功了")
	}
}
