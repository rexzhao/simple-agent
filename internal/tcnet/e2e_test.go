package tcnet

import (
	"bufio"
	"os"
	"strings"
	"testing"
	"time"
)

// TestEndToEnd 真的建一条 tailcat 隧道：执行端监听 → 展示端拨号 → 收发一行。
//
// 默认 **skip**：它要连 tailscale 的公共 DERP 服务器（拉 DERP 地图 + 打洞），
// 没网/被墙的环境会失败，不该把 CI 一起拖下水。手动跑：
//
//	TC_E2E=1 go test ./internal/tcnet/ -run TestEndToEnd -v -timeout 3m
//
// 这一条测试覆盖的东西很多：密钥持久化、区域固定、Server.Listen、
// Client.DialTCPPort、WireGuard 握手（PSK）—— 任何一环坏了它都过不去。
func TestEndToEnd(t *testing.T) {
	if os.Getenv("TC_E2E") == "" {
		t.Skip("需要外网（公共 DERP）：设 TC_E2E=1 运行")
	}
	dir := t.TempDir()

	server, err := StartServer(ServerOptions{Dir: dir, Name: "e2e", Logf: t.Logf})
	if err != nil {
		t.Fatalf("启动执行端失败：%v", err)
	}
	defer server.Close()
	if !IsAddr(server.Address()) {
		t.Fatalf("地址不像 tailcat 地址：%q", server.Address())
	}
	t.Logf("执行端地址 %s", server.Address())

	listener, err := server.Listen(DefaultPort)
	if err != nil {
		t.Fatalf("监听失败：%v", err)
	}
	go func() {
		conn, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		line, _ := reader.ReadString('\n')
		_, _ = conn.Write([]byte("echo:" + line))
	}()

	dialer := NewDialer(t.Logf)
	defer dialer.Close()

	conn, err := dialer.Dial(server.Endpoint(DefaultPort))
	if err != nil {
		t.Fatalf("拨号失败：%v", err)
	}
	defer conn.Close()

	_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := conn.Write([]byte("ping\n")); err != nil {
		t.Fatalf("写入失败：%v", err)
	}
	reply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		t.Fatalf("读取失败：%v", err)
	}
	if !strings.HasPrefix(reply, "echo:ping") {
		t.Fatalf("回包 = %q，期望 echo:ping", reply)
	}

	// 第二次拨号应当复用同一条隧道（客户端缓存）而不是重新打洞。
	start := time.Now()
	conn2, err := dialer.Dial(server.Endpoint(DefaultPort))
	if err != nil {
		t.Fatalf("第二次拨号失败：%v", err)
	}
	_ = conn2.Close()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("第二次拨号用了 %v，隧道缓存可能没生效", elapsed)
	}

	// 地址来自密钥：同一份密钥再启动一次，地址必须完全一样。
	// 这是"记下执行端地址就行"的前提。
	addr := server.Address()
	_ = server.Close()
	again, err := StartServer(ServerOptions{Dir: dir, Name: "e2e", Logf: t.Logf})
	if err != nil {
		t.Fatalf("重启执行端失败：%v", err)
	}
	defer again.Close()
	if again.Address() != addr {
		t.Errorf("重启后地址变了：%q → %q", addr, again.Address())
	}
}
