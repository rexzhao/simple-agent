package driver_test

import (
	"testing"

	"simple-agent/internal/conversation"
	"simple-agent/internal/driver"
	"simple-agent/internal/message"
	"simple-agent/internal/render"
	"simple-agent/internal/store"
)

// **重放一致性**：把"编辑"记成 context.edit 事件之后，重放出来的历史必须
// 与在线编辑后的状态一致 —— 否则重启后模型会看到自己删掉的内容又回来了。
//
// 这是 event sourcing 的核心不变量，也是用户要求"日志追加、重放操作"的全部意义。
func TestContextEditReplaysIdentically(t *testing.T) {
	events := []store.Event{}
	// seq 必须连续，否则重放会在断点处截断（见 driver.Replay）
	add := func(kind string, data any) {
		event := store.MustEvent(kind, data)
		event.Seq = uint64(len(events) + 1)
		events = append(events, event)
	}

	// 1) 一条带工具结果的 agent 消息
	add(store.TypeMessageOutput, driver.MessageEventData{
		Round: 1, Turn: 1, Role: "agent",
		Message: message.Message{
			MessageID: "a1", Role: message.RoleAgent,
			Parts: []message.Part{
				message.NewTextPart("好的"),
				{Content: message.DataPart{Data: map[string]any{
					"id": "call-1", "name": "bash", "output": "原始输出",
				}}, MediaType: render.MediaToolResult},
			},
		},
		Status: conversation.StatusComplete,
	})
	// 2) 修剪它
	add(store.TypeContextEdit, driver.ContextEditData{
		Action: driver.ContextEditPrune, CallID: "call-1", Summary: "摘要内容",
		ArchiveID: "t-abc", OriginalBytes: 12, MessageID: "a1", PartIndex: 1,
	})
	// 3) 再删掉整条
	add(store.TypeContextEdit, driver.ContextEditData{
		Action: driver.ContextEditDelete, MessageID: "a1", ArchiveID: "m-def",
	})

	replayed, err := driver.Replay(events)
	if err != nil {
		t.Fatal(err)
	}
	for _, warning := range replayed.Warnings {
		t.Logf("重放警告：%s", warning)
	}
	entry, ok := replayed.Conversation.Message("a1")
	if !ok {
		t.Fatal("重放后消息不见了")
	}
	if !entry.Message.DeletedFromContext() {
		t.Fatal("重放后应保留删除标记（否则删掉的内容会回来）")
	}
	// 修剪的结果也应在
	var pruned bool
	for _, part := range entry.Message.Parts {
		data, ok := part.Content.(message.DataPart)
		if !ok {
			continue
		}
		fields, _ := data.Data.(map[string]any)
		if fields["id"] == "call-1" {
			if fields["output"] != "摘要内容" {
				t.Fatalf("重放后 output 应已被替换：%v", fields["output"])
			}
			if fields["pruned_archive"] != "t-abc" {
				t.Fatalf("重放后应保留 archive_id：%v", fields["pruned_archive"])
			}
			pruned = true
		}
	}
	if !pruned {
		t.Fatal("重放后工具结果 part 不见了")
	}
}

// withSeq1 给事件补一个 seq（单事件测试用）。
func withSeq1(event store.Event) store.Event {
	event.Seq = 1
	return event
}

// 目标消息不存在时，重放要**跳过并继续**（一条失效的编辑不该让会话读不出来）。
func TestContextEditReplayToleratesMissingTarget(t *testing.T) {
	events := []store.Event{
		withSeq1(store.MustEvent(store.TypeContextEdit, driver.ContextEditData{
			Action: driver.ContextEditDelete, MessageID: "不存在的消息", ArchiveID: "m-1",
		})),
	}
	replayed, err := driver.Replay(events)
	if err != nil {
		t.Fatalf("一条失效的编辑不该让重放失败：%v", err)
	}
	if len(replayed.Warnings) != 0 {
		t.Logf("（可接受）警告：%v", replayed.Warnings)
	}
}
