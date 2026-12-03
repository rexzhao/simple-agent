package host_test

import (
	"testing"
	"time"

	"simple-agent/internal/approval"
	"simple-agent/internal/host"
	"simple-agent/internal/providers"
	"simple-agent/internal/tools"
	"simple-agent/internal/wire"
)

// 审批列表要能下发给展示端，且任意一端给出结论后列表项消失。
//
// 这是"像会话状态一样广播"的核心：执行端往队列里塞一条，
// 展示端拿到列表；展示端发命令同意，执行端那边的等待者被唤醒。
func TestApprovalsBroadcastAndResolve(t *testing.T) {
	queue := approval.New(nil)
	rt := &askRuntime{newP2Runtime()}
	p := &poster{}
	local := host.NewLocal(host.Config{
		Runtime: rt, Selection: providers.Selection{ProviderID: "fake", Model: "m"},
		SystemPrompt: "你是助手", Workspace: t.TempDir(), MaxToolRounds: 3,
		ContextWindow: 200_000, Post: p.Post,
		Approvals: queue,
	})
	t.Cleanup(func() { _ = local.Close() })

	// 展示端连上来
	viewerConn, execConn := wire.PipePair()
	go func() { _ = host.Serve(execConn, local, p.Post) }()
	remote, err := host.NewRemote(viewerConn, p.Post)
	if err != nil {
		t.Fatal(err)
	}
	defer remote.Close()

	// 等握手 + catalog（Approvals 在 catalog 之后随首包下发）
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(remote.Approvals()) != 0 {
		p.pump()
		time.Sleep(5 * time.Millisecond)
	}

	// 执行端塞一条待确认
	id, wait := queue.Add(approval.Item{
		Type: "viewerFingerprint", Header: "确认 viewer 指纹", Detail: "2c:6b:a2:20",
		Questions: []tools.QuestionSpec{{
			ID: "decision", Question: "允许吗？",
			Options: []tools.QuestionOption{{Label: "允许"}, {Label: "拒绝"}},
		}},
	})

	// 等待者
	decided := make(chan approval.Decision, 1)
	go func() {
		if decision, ok := wait(); ok {
			decided <- decision
		}
	}()

	// 展示端应当收到列表
	var got []host.ApprovalView
	for time.Now().Before(deadline) {
		p.pump()
		got = remote.Approvals()
		if len(got) > 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(got) != 1 {
		t.Fatalf("展示端应收到 1 条待确认，实际 %d 条", len(got))
	}
	if got[0].ID != id || got[0].Type != "viewerFingerprint" {
		t.Fatalf("下发内容不对：%+v", got[0])
	}
	if len(got[0].Questions) != 1 || len(got[0].Questions[0].Options) != 2 {
		t.Fatalf("问题与选项应完整下发：%+v", got[0].Questions)
	}
	if got[0].Questions[0].Options[0] != "允许" {
		t.Fatalf("选项文案不对：%v", got[0].Questions[0].Options)
	}

	// 展示端发命令同意
	payload, _ := host.EncodePayload(host.ResolveApprovalPayload{ID: id, OptionIndex: 0})
	results := make(chan host.CmdResult, 4)
	remote.Subscribe(func(change host.Change) {
		if change.Kind == "cmdResult" {
			results <- change.Result
		}
	})
	if _, err := remote.Submit(host.Command{Kind: "resolveApproval", Payload: payload}); err != nil {
		t.Fatal(err)
	}

	// 先看命令结果：失败原因比"等待者没醒"更有信息量
	resultDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(resultDeadline) {
		p.pump()
		select {
		case result := <-results:
			if !result.OK {
				t.Fatalf("resolveApproval 失败：%+v", result)
			}
		default:
		}
		select {
		case decision := <-decided:
			if decision.OptionIndex != 0 {
				t.Fatalf("结论应为 0（允许），实际 %d", decision.OptionIndex)
			}
			// 命令成功且等待者已醒，检查列表清空
			for time.Now().Before(deadline) {
				p.pump()
				if len(remote.Approvals()) == 0 {
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			t.Fatalf("结论给出后展示端的列表应清空，实际还有 %d 条", len(remote.Approvals()))
		default:
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("执行端的等待者没有被唤醒")
}

// 第二个给出结论的端应当收到"已被其他端处理"的提示，而不是静默成功。
func TestSecondResolveGetsNotice(t *testing.T) {
	queue := approval.New(nil)
	rt := &askRuntime{newP2Runtime()}
	p := &poster{}
	local := host.NewLocal(host.Config{
		Runtime: rt, Selection: providers.Selection{ProviderID: "fake", Model: "m"},
		SystemPrompt: "你是助手", Workspace: t.TempDir(), MaxToolRounds: 3,
		ContextWindow: 200_000, Post: p.Post, Approvals: queue,
	})
	t.Cleanup(func() { _ = local.Close() })

	id, _ := queue.Add(approval.Item{
		Type: "t", Header: "确认",
		Questions: []tools.QuestionSpec{{
			ID: "d", Question: "允许？",
			Options: []tools.QuestionOption{{Label: "允许"}, {Label: "拒绝"}},
		}},
	})

	results := make(chan host.CmdResult, 4)
	local.Subscribe(func(change host.Change) {
		if change.Kind == "cmdResult" {
			results <- change.Result
		}
	})

	submit := func(option int) host.CmdResult {
		payload, _ := host.EncodePayload(host.ResolveApprovalPayload{ID: id, OptionIndex: option})
		cmdID, err := local.Submit(host.Command{Kind: "resolveApproval", Payload: payload})
		if err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			p.pump()
			select {
			case result := <-results:
				if result.CmdID == cmdID {
					return result
				}
			default:
			}
			time.Sleep(2 * time.Millisecond)
		}
		t.Fatal("命令没有返回结果")
		return host.CmdResult{}
	}

	if result := submit(0); !result.OK {
		t.Fatalf("第一次应当成功：%+v", result)
	}
	second := submit(1)
	if second.OK {
		t.Fatal("第二次不该报告成功")
	}
	if second.Notice == "" {
		t.Fatalf("第二次应当给出提示，实际 %+v", second)
	}
}
