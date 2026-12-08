package timeline_test

import (
	"testing"

	"simple-agent/internal/conversation"
	"simple-agent/internal/message"
	"simple-agent/internal/render"
	"simple-agent/internal/timeline"
)

// 计量行（[status]）必须被识别成 KindStatus，**不能**当成用户消息。
//
// 为什么重要（两个真实后果）：
//   - 按 user 处理会 flushTurn(true)，把正在进行的回合判成"已结束"，
//     界面闪一下「已完成」又重新计时；
//   - userStart 被重置，下一轮耗时从计量行起算。
func TestStatusMessageHasOwnKind(t *testing.T) {
	conv := conversation.New("ctx")
	addUser(t, conv, "u1", "第一个问题")
	addStatus(t, conv, "s1", "[status] turn 1 · context 1,000 tokens")
	addUser(t, conv, "u2", "第二个问题")

	items := timeline.Build(conv.Entries(), true, false)

	var statuses, users int
	for _, item := range items {
		switch item.Kind {
		case timeline.KindStatus:
			statuses++
		case timeline.KindContent:
			// 正文里若出现计量行，说明没被识别出来
			for _, ref := range item.Refs {
				for _, part := range ref.Chat.Message.Parts {
					if text, ok := part.AsText(); ok && text == "[status] turn 1 · context 1,000 tokens" {
						t.Fatalf("计量行被当成用户正文渲染了：%v", items)
					}
				}
			}
			users++
		}
	}
	if statuses != 1 {
		t.Fatalf("应有 1 条 KindStatus，实际 %d", statuses)
	}
	if users != 2 {
		t.Fatalf("应只有 2 条用户正文，实际 %d", users)
	}
}

// 只有 Metadata 标记的老消息也要认（旧日志里没有这个标记时靠内容前缀兜底）。
func TestStatusDetectedByContentPrefix(t *testing.T) {
	conv := conversation.New("ctx")
	// 没有 Metadata，只有内容前缀
	if _, err := conv.AddMessage(message.Message{
		MessageID: "s1",
		Role:      message.RoleUser,
		Parts:     []message.Part{message.NewTextPart("[status] turn 2 · context 5,000 tokens")},
	}, conversation.StatusComplete); err != nil {
		t.Fatal(err)
	}

	items := timeline.Build(conv.Entries(), true, false)
	if len(items) != 1 || items[0].Kind != timeline.KindStatus {
		t.Fatalf("应识别为 KindStatus（靠 [status] 前缀兜底）：%v", items)
	}
}

// 普通用户消息不会被误判成计量行。
func TestNormalUserMessageIsNotStatus(t *testing.T) {
	conv := conversation.New("ctx")
	addUser(t, conv, "u1", "帮我看看 [status] 这行是什么")

	items := timeline.Build(conv.Entries(), true, false)
	if len(items) != 1 || items[0].Kind != timeline.KindContent {
		t.Fatalf("提到 [status] 的普通用户消息不该被误判：%v", items)
	}
}

func addStatus(t *testing.T, conv *conversation.Conversation, id, text string) {
	t.Helper()
	if _, err := conv.AddMessage(message.Message{
		MessageID: id,
		Role:      message.RoleUser,
		Parts:     []message.Part{message.NewTextPart(text)},
		Metadata:  message.Metadata{message.MetadataStatus: true},
	}, conversation.StatusComplete); err != nil {
		t.Fatal(err)
	}
}

// 计量行出现在一轮**末尾**时必须把这一轮收尾：回合结束行（会话信息 + 复制按钮
// 都挂在它上面）要生成，且过程段不能因为"补收尾"被画两遍。
//
// 这是真实回归：driver 在每轮结束后追加 `[status]`，而当时的写法只
// flushPartialTurn、不 flushTurn —— 最后一轮的「已完成」行整条消失，
// 用户看到最终输出后面既没有会话信息也没有复制按钮。
func TestStatusLineClosesTurn(t *testing.T) {
	conv := conversation.New("ctx")
	addUser(t, conv, "u1", "问题")
	addAgent(t, conv, "a1", "回答", conversation.Usage{})
	addStatus(t, conv, "s1", "[status] turn 1 · context 1,000 tokens")

	items := timeline.Build(conv.Entries(), true, false)

	var footers, statuses int
	for _, item := range items {
		switch item.Kind {
		case timeline.KindRoundFooter:
			footers++
			if item.Live {
				t.Fatalf("回合已结束（后面跟了计量行），结束行不该是 Live")
			}
		case timeline.KindStatus:
			statuses++
		}
	}
	if statuses != 1 {
		t.Fatalf("应有 1 条 KindStatus，实际 %d：%v", statuses, items)
	}
	if footers != 1 {
		t.Fatalf("计量行结尾时应生成 1 条回合结束行，实际 %d：%v", footers, items)
	}
	// 结束行必须能拿到最终输出那条消息（复制按钮与 token 汇总都依赖它）
	footer := items[len(items)-2] // 最后一条是计量行
	if footer.Kind != timeline.KindRoundFooter {
		t.Fatalf("结束行应在计量行之前，实际 %v", footer.Kind)
	}
	if tail := timeline.TailMessage(footer); tail == nil || tail.Message.MessageID != "a1" {
		t.Fatalf("结束行应指向本轮最后一条 agent 消息：%+v", tail)
	}
}

// 带工具轮（过程段）时同理：过程段只出现一次，结束行照常生成。
func TestStatusLineClosesTurnWithoutDuplicatingProcess(t *testing.T) {
	conv := conversation.New("ctx")
	addUser(t, conv, "u1", "问题")
	if _, err := conv.AddMessage(message.Message{
		MessageID: "a1", Role: message.RoleAgent,
		Parts: []message.Part{
			message.NewTextPart(`{"command":"ls"}`).WithMediaType(render.MediaToolUse),
			message.NewTextPart("a.txt").WithMediaType(render.MediaToolResult),
		},
	}, conversation.StatusComplete); err != nil {
		t.Fatal(err)
	}
	addAgent(t, conv, "a2", "回答", conversation.Usage{})
	addStatus(t, conv, "s1", "[status] turn 1 · step 2 · context 1,000 tokens")

	items := timeline.Build(conv.Entries(), true, false)
	var processes, footers int
	for _, item := range items {
		switch item.Kind {
		case timeline.KindProcess:
			processes++
		case timeline.KindRoundFooter:
			footers++
		}
	}
	if processes != 1 {
		t.Fatalf("过程组应只出现一次（不能被收尾逻辑重复画），实际 %d：%v", processes, items)
	}
	if footers != 1 {
		t.Fatalf("应有 1 条回合结束行，实际 %d：%v", footers, items)
	}
}

// 中途的计量行也要正确收尾：第 1 轮的过程段不重复，两轮各一条结束行。
func TestStatusLineMidConversation(t *testing.T) {
	conv := conversation.New("ctx")
	addUser(t, conv, "u1", "第一个问题")
	addAgent(t, conv, "a1", "第一段回答", conversation.Usage{})
	addStatus(t, conv, "s1", "[status] turn 1 · context 1,000 tokens")
	addUser(t, conv, "u2", "第二个问题")
	addAgent(t, conv, "a2", "第二段回答", conversation.Usage{})

	items := timeline.Build(conv.Entries(), true, false)
	var footers, contents int
	for _, item := range items {
		switch item.Kind {
		case timeline.KindRoundFooter:
			footers++
		case timeline.KindContent:
			contents++
		}
	}
	if footers != 2 {
		t.Fatalf("两轮应各有一条结束行（共 2 条），实际 %d：%v", footers, items)
	}
	// 2 条用户 + 2 条助手正文；计量行不能混进正文
	if contents != 4 {
		t.Fatalf("正文应为 4 条，实际 %d：%v", contents, items)
	}
}

// 用户消息**以 [status] 开头**时不能被当成计量行吞掉。
//
// 这是真实事故：用户在讨论这个功能，自然会打一句
//
//	「[status] 里面有什么内容？有没有执行时间？」
//
// 而兜底判据当时只比 "[status]" 前缀，于是这条消息被当成框架写的状态行 ——
// 界面上**整条消失**，用户以为自己的话没发出去。
//
// 判据必须看结构：框架写的是 `[status] turn <数字> · step <数字> …`。
func TestUserMessageStartingWithStatusTagIsNotSwallowed(t *testing.T) {
	conv := conversation.New("ctx")
	addUser(t, conv, "u1", "[status] 里面有什么内容？有没有执行时间？")
	addUser(t, conv, "u2", "[status] turnabout is fair play") // 有 turn 但不是数字
	addUser(t, conv, "u3", "[STATUS] uppercase is just text")

	items := timeline.Build(conv.Entries(), true, false)
	var contents, statuses int
	for _, item := range items {
		switch item.Kind {
		case timeline.KindContent:
			contents++
		case timeline.KindStatus:
			statuses++
		}
	}
	if statuses != 0 {
		t.Fatalf("这三条都是用户消息，不该有条目被判成计量行：%v", items)
	}
	if contents != 3 {
		t.Fatalf("三条用户消息都该显示，实际只有 %d 条：%v", contents, items)
	}
}

// 反过来：真正的计量行（含没有 Metadata 的旧日志）仍要认出来，
// 否则回合边界会一直错。
func TestStatusLineStructuralFallbackStillWorks(t *testing.T) {
	conv := conversation.New("ctx")
	addUser(t, conv, "u1", "问题")
	addAgent(t, conv, "a1", "回答", conversation.Usage{})
	// 没有 Metadata，只有内容 —— 模拟升级前写下的旧日志
	if _, err := conv.AddMessage(message.Message{
		MessageID: "s1",
		Role:      message.RoleUser,
		Parts:     []message.Part{message.NewTextPart("[status] turn 1 · step 3 · context 1,000 tokens")},
	}, conversation.StatusComplete); err != nil {
		t.Fatal(err)
	}

	items := timeline.Build(conv.Entries(), true, false)
	var statuses, footers int
	for _, item := range items {
		switch item.Kind {
		case timeline.KindStatus:
			statuses++
		case timeline.KindRoundFooter:
			footers++
		}
	}
	if statuses != 1 {
		t.Fatalf("旧日志里的计量行应被认出来：%v", items)
	}
	if footers != 1 {
		t.Fatalf("计量行结尾仍应生成回合结束行：%v", items)
	}
}
