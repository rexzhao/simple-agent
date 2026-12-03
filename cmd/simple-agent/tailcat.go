package main

import (
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"simple-agent/internal/config"
	"simple-agent/internal/host"
	"simple-agent/internal/tcnet"
	"simple-agent/internal/wire"
)

// 本文件是"执行端跑在 tailcat 隧道里"的那条路径：
//
//	展示端 --WireGuard(打洞/兜底 DERP)--> 执行端进程内的 netstack --> host.Serve
//
// 它和 `startListener`（TLS over TCP）是**平级**的两条入口，不是替代关系：
// 局域网直连和 relay 仍然走 startListener，一字未改。tailcat 加进来解决的是
// "没有公网 relay，双方又不在同一局域网"这个原来无解的场景。

// tailcatPortOf 从 --listen 的地址里取端口（隧道内端口）。
//
// 约定：
//   - `--listen :7801` → 7801
//   - `--listen`（地址为空）或 `--tailcat` 不带 --listen → tcnet.DefaultPort
//
// 隧道内的端口是执行端自己在 netstack 里分配的，不存在"端口被别的程序占用"
// 的问题，所以固定默认值比随机端口更合适（展示端不用再问端口）。
func tailcatPortOf(listenAddr string) int {
	if listenAddr == "" {
		return tcnet.DefaultPort
	}
	if _, portStr, err := net.SplitHostPort(listenAddr); err == nil {
		if port, err := strconv.Atoi(portStr); err == nil && port > 0 && port <= 65535 {
			return port
		}
		// ":0" 或非法值都退回默认端口。
	}
	return tcnet.DefaultPort
}

// startTailcatListener 让当前进程在 tailcat 隧道内监听。
//
// 返回停止函数与**给用户抄的完整连接串**（"tc…:7801"）。
//
// # 这条路径上没有 TLS
//
// tailcat 隧道本身是 WireGuard（带预共享密钥）：既加密，也用密钥证明对端身份。
// 隧道里再套一层 TLS 只是重复加密、重复维护一套证书，所以这里直接
// `host.Serve(wire.NewTCPConn(conn))`，认证靠：
//
//  1. tailcat 的预共享密钥（地址即凭据，含在 tc 地址里）
//  2. 既有的 hello/token 口令（`--token`）
//  3. 可选的展示端 node key 白名单（`--tc-allow`）
//
// 1 和 2 都要过 —— 地址泄露了还有口令兜着，口令泄露了还有地址兜着。
func startTailcatListener(cfg *config.Config, local *host.Local, post func(func()), opts remoteOptions) (func(), string, error) {
	if local == nil {
		return nil, "", fmt.Errorf("当前进程不是执行端，无法监听")
	}

	server, err := tcnet.StartServer(tcnet.ServerOptions{
		Dir:  filepath.Join(cfg.DataDir, "tailcat"),
		Name: opts.tailcatKey,
		// 默认安静：tailcat 的 DERP/magicsock 明细只在 --net-log 时输出
		// （见 main 里的 tcnet.SetVerbose(opts.netLog)）。
		Allow: opts.tailcatAllow,
	})
	if err != nil {
		return nil, "", err
	}

	port := tailcatPortOf(opts.listen)
	listener, err := server.Listen(port)
	if err != nil {
		_ = server.Close()
		return nil, "", err
	}

	endpoint := server.Endpoint(port)
	// 地址是给用户抄的，落一份到数据目录，省得在滚动的日志里翻。
	if path := filepath.Join(cfg.DataDir, "tailcat", "address.txt"); path != "" {
		if err := os.WriteFile(path, []byte(endpoint+"\n"), 0o600); err == nil {
			log.Printf("tailcat：执行端地址 %s（已写入 %s，在展示端填这个）", endpoint, path)
		} else {
			log.Printf("tailcat：执行端地址 %s", endpoint)
		}
	}
	if opts.relayToken == "" {
		log.Printf("tailcat：警告：没有设置 --token —— 知道上面这个地址的人都能完全操作本机")
	}

	var mu sync.Mutex
	open := map[net.Conn]bool{}
	stopped := false

	go func() {
		for {
			conn, acceptErr := listener.Accept()
			if acceptErr != nil {
				return
			}
			mu.Lock()
			open[conn] = true
			mu.Unlock()
			go func(conn net.Conn) {
				peer := server.PeerKey(conn)
				if peer == "" {
					peer = "未知"
				}
				log.Printf("tailcat：展示端已接入（%s）", peer)
				defer func() {
					mu.Lock()
					delete(open, conn)
					mu.Unlock()
					_ = conn.Close()
					log.Printf("tailcat：展示端已断开（%s）", peer)
				}()
				_ = host.Serve(wire.NewTCPConn(conn), local, post)
			}(conn)
		}
	}()

	stop := func() {
		mu.Lock()
		if stopped {
			mu.Unlock()
			return
		}
		stopped = true
		mu.Unlock()
		_ = listener.Close()
		_ = server.Close()
		mu.Lock()
		for conn := range open {
			_ = conn.Close()
		}
		mu.Unlock()
	}
	return stop, endpoint, nil
}
