package main

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"log"
	"net"

	"simple-agent/internal/approval"
	"simple-agent/internal/peerverify"
	"simple-agent/internal/tools"
	"simple-agent/internal/trust"
	"simple-agent/internal/uiapp"
)

// 执行端验证进来的 viewer。
//
// 判定逻辑本身在 `internal/peerverify`（网络层，三端共用）；本文件只做
// 两件"执行端专属"的事：
//  1. 从已完成握手的连接上取对端证书
//  2. 把"等用户确认"接到通用审批队列（`approval.Queue`）
//
// # 为什么不自己弹窗
//
// "确认这个 viewer 的指纹吗"只是**一种**审批。执行端将来还可能问
// "现在能重启吗""这个工具允许跑吗"。把它们统一塞进 approval.Queue
// 之后：任意端（执行端本地窗口、任何已连接的展示端）都能看到并回答，
// 第一个发声的生效 —— 就像会话状态一样广播。
//
// 这里只负责"把连接信息翻译成一条审批事项，然后等结论"。
//
// # 不做"同一台机器默认信任"的特殊判断
//
// viewer 与执行端在同一台机器时共用 `<DataDir>/tls` 那一份证书，指纹天然
// 相同 —— 而"指纹相同"在信任列表里本来就是"已确认"，不需要额外规则。
// 少一条特例就少一处将来会失效的地方。

var (
	// executorApprovals 是执行端的待确认队列（main 创建后注入两处：
	// 这里给网络层用，host.Config 给广播/命令用）。
	executorApprovals *approval.Queue
	// viewerTrustStore 是信任列表。
	viewerTrustStore *trust.Store
	// viewerVerifier 是判定器（角色固定为 RoleViewer）。
	viewerVerifier *peerverify.Verifier
)

// setupViewerTrust 初始化执行端的信任体系。
//
// approvals 由 main 创建（同时注入 host.Config，好让 Approvals() 能读到）。
func setupViewerTrust(store *trust.Store, approvals *approval.Queue) {
	viewerTrustStore = store
	executorApprovals = approvals
	viewerVerifier = &peerverify.Verifier{
		Store: store,
		Role:  trust.RoleViewer,
		// **viewer 的身份就是它的证书指纹，地址没有意义**。
		//
		// 它每次连接用新的源端口（临时端口 + NAT），按"地址"记录的话
		// 每次都查不到已信任项 —— 表现是执行端每次启动都要重新问一遍
		// 同一个 viewer（真实踩到：known_hosts 里堆了四条同指纹、
		// 只有端口不同的 viewer 记录）。
		ByFingerprint: true,
		Ask:           askViewerFingerprint,
	}
}

// askViewerFingerprint 把一条待确认的 viewer 指纹塞进审批队列，等结论。
//
// 返回值语义与 peerverify 的约定一致：
//   - (true, nil)：用户允许
//   - (false, nil)：用户拒绝
//   - (false, ErrNotReady)：界面还没起来，调用方应当稍后重试
//
// **同指纹只问一次**：viewer 等不及重试时会产生多条连接，但用户回答的是
// "这台机器可信吗"，不是"这条连接要不要放行"。所以先查队列里有没有
// 同指纹的事项，有的话直接等它的结论（队列按 ID 去重，ID 就用指纹）。
func askViewerFingerprint(req peerverify.Request) (bool, error) {
	if executorApprovals == nil {
		return false, errors.New("审批队列没有初始化")
	}
	if !executorApprovals.Ready() {
		return false, peerverify.ErrNotReady
	}

	_, wait := executorApprovals.Add(approval.Item{
		// ID 用指纹：同指纹的多条连接共享一个决定（队列内部按 ID 去重）。
		ID:     "viewer:" + req.Fingerprint,
		Type:   approvalTypeViewerFingerprint,
		Header: viewerFingerprintHeader(req),
		Detail: viewerFingerprintDetail(req),
		Questions: []tools.QuestionSpec{{
			ID:       "decision",
			Question: "允许这台机器连接吗？",
			Options: []tools.QuestionOption{
				{Label: "允许"},
				{Label: "拒绝"},
			},
		}},
	})

	decision, ok := wait()
	if !ok {
		// 被 Remove 了（对端已断开）：当作"这次不用问了"。
		// 返回 ErrNotReady 让调用方重试而不是报"用户拒绝"——
		// 用户什么都没说。
		return false, peerverify.ErrNotReady
	}
	return decision.OptionIndex == 0, nil
}

// approvalTypeViewerFingerprint 是 viewer 指纹审批的类型标识。
//
// 展示端**不需要解析它**（只看 Header/Detail/Questions 就能渲染），
// 它的用途是让执行端自己知道这条决定意味着什么。
const approvalTypeViewerFingerprint = "viewerFingerprint"

// viewerFingerprintHeader 给出列表项标题。
func viewerFingerprintHeader(req peerverify.Request) string {
	if req.Changed {
		return "viewer 指纹变了"
	}
	return "确认 viewer 指纹"
}

// viewerFingerprintDetail 给出说明文字（指纹按可读格式分组）。
//
// 指纹变了的时候把新旧都给出来：那是判断"换证书"还是"被冒充"的唯一依据。
func viewerFingerprintDetail(req peerverify.Request) string {
	if req.Changed {
		return "旧：" + trust.Format(req.Known) + "\n新：" + trust.Format(req.Fingerprint)
	}
	return trust.Format(req.Fingerprint)
}

// admitViewer 决定这条进来的连接该不该被接受。
func admitViewer(conn net.Conn) bool {
	fingerprint := peerFingerprint(conn)
	if fingerprint == "" {
		// 没有证书 = 非 TLS 或单向 TLS → 拒绝（加密与明文严格隔离）
		log.Printf("执行端：拒绝 %s —— 没有出示客户端证书（加密与明文严格隔离）",
			conn.RemoteAddr())
		return false
	}
	if viewerVerifier == nil {
		return false
	}
	// verify 内部处理"已信任 / 需要问用户 / 指纹变了"的全部逻辑
	if err := viewerVerifier.VerifyFingerprint(conn.RemoteAddr().String(), fingerprint); err != nil {
		log.Printf("执行端：拒绝 %s（%v）", conn.RemoteAddr(), err)
		return false
	}
	return true
}

// peerFingerprint 从一条已完成握手的 TLS 连接上取对端证书指纹（十六进制）。
func peerFingerprint(conn net.Conn) string {
	tlsConn, ok := conn.(*tls.Conn)
	if !ok {
		return ""
	}
	// **必须先完成握手**，否则 ConnectionState() 里没有对端证书。
	//
	// accept 返回的 *tls.Conn 是"懒握手"的：证书要等第一次 Read/Write
	// 才会拿到。而我们在交给 host.Serve 之前就要判断"来的是谁"，
	// 那时还没读过任何字节 —— 直接查 ConnectionState 得到的是空，
	// 于是每个连接都被判成"没有出示客户端证书"而无条件拒绝
	// （真实踩到：viewer 用对了证书依然被拒）。
	if err := tlsConn.Handshake(); err != nil {
		log.Printf("执行端：TLS 握手失败（%s）：%v", conn.RemoteAddr(), err)
		return ""
	}
	state := tlsConn.ConnectionState()
	if len(state.PeerCertificates) == 0 {
		return ""
	}
	return certFingerprint(state.PeerCertificates[0].Raw)
}

// certFingerprint 计算证书 DER 的 SHA-256（小写十六进制）。
func certFingerprint(der []byte) string {
	sum := sha256.Sum256(der)
	return hex.EncodeToString(sum[:])
}

// gateAdapter 把 peerverify.Gate 适配成 uiapp.PeerConfirmer。
//
// **只服务 viewer 侧**（"我要连的对端可靠吗"）。执行端侧（"来连我的是谁"）
// 已经改走通用审批队列，不再用这里的 gate —— 那条路径要能被任意端回答，
// 而不是只在执行端本地弹窗。
type gateAdapter struct{ gate *peerverify.Gate }

// PendingPeers 返回等待确认的对端（实现 uiapp.PeerConfirmer）。
func (a gateAdapter) PendingPeers() []uiapp.PeerConfirm {
	pendings := a.gate.Pending()
	out := make([]uiapp.PeerConfirm, len(pendings))
	for i, pending := range pendings {
		out[i] = pending
	}
	return out
}

// ResolvePeer 给出结论（实现 uiapp.PeerConfirmer）。
func (a gateAdapter) ResolvePeer(peer uiapp.PeerConfirm, allow bool) {
	if pending, ok := peer.(*peerverify.Pending); ok {
		a.gate.Resolve(pending, allow)
	}
}
