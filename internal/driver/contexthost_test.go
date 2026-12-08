package driver_test

import (
	"strings"
	"testing"

	"simple-agent/internal/conversation"
	"simple-agent/internal/driver"
	"simple-agent/internal/message"
	"simple-agent/internal/providers"
	"simple-agent/internal/render"
	"simple-agent/internal/tools"
)

// newEditDriver 造一个带归档目录、带一组历史消息的 driver。
func newEditDriver(t *testing.T) (*driver.Driver, *conversation.Conversation) {
	t.Helper()
	conv := conversation.New("ctx-edit")
	d := driver.New(conv, driver.Options{
		Selection:     providers.Selection{ProviderID: "fake", Model: "m"},
		SystemPrompt:  "你是助手",
		Tools:         tools.Builtin(false),
		ContextWindow: 200_000,
	})
	d.SetStateDir(t.TempDir())
	return d, conv
}

// addUserAndTool 造一轮：user 提问 + assistant 带一个工具结果。
func addUserAndTool(t *testing.T, conv *conversation.Conversation, callID, output string) {
	t.Helper()
	if _, err := conv.AddMessage(message.Message{
		MessageID: "u-" + callID, Role: message.RoleUser,
		Parts: []message.Part{message.NewTextPart("跑一下测试")},
	}, conversation.StatusComplete); err != nil {
		t.Fatal(err)
	}
	entry, err := conv.AddMessage(message.Message{
		MessageID: "a-" + callID, Role: message.RoleAgent,
		Parts: []message.Part{message.NewTextPart("好的")},
	}, conversation.StatusComplete)
	if err != nil {
		t.Fatal(err)
	}
	entry.AddPart(message.Part{
		Content: message.DataPart{Data: map[string]any{
			"id": callID, "name": "bash", "arguments": `{"command":"go test ./..."}`,
			"output": output,
		}},
		MediaType: render.MediaToolResult,
	})
}

// 修剪：原文进归档、上下文只剩摘要、清单能看到 archive_id。
func TestPruneToolOutputArchivesAndReplaces(t *testing.T) {
	d, conv := newEditDriver(t)
	addUserAndTool(t, conv, "call-1", strings.Repeat("build log line\n", 50))

	editor := d.ContextEditor()
	if editor == nil {
		t.Fatal("应有上下文编辑器")
	}
	result, err := editor.PruneToolOutput("call-1", "构建通过，无警告")
	if err != nil {
		t.Fatal(err)
	}
	if result.OriginalBytes == 0 {
		t.Fatal("应报告原始长度")
	}
	if result.ArchiveID == "" {
		t.Fatal("应返回 archive_id")
	}

	// 上下文里只剩摘要
	entry, ok := conv.Message("a-call-1")
	if !ok {
		t.Fatal("消息不见了")
	}
	found := false
	for _, part := range entry.Message.Parts {
		data, ok := part.Content.(message.DataPart)
		if !ok {
			continue
		}
		fields, _ := data.Data.(map[string]any)
		if fields["id"] != "call-1" {
			continue
		}
		found = true
		if fields["output"] != "构建通过，无警告" {
			t.Fatalf("output 应被替换：%v", fields["output"])
		}
		if fields["pruned_archive"] != result.ArchiveID {
			t.Fatalf("应记下 archive_id：%v", fields["pruned_archive"])
		}
	}
	if !found {
		t.Fatal("工具结果 part 不见了（不该删掉整条 part）")
	}

	// 归档里能查回原文
	matches, err := editor.SearchArchive("build log line", result.ArchiveID, 3, 80)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) == 0 {
		t.Fatal("归档里应能查到原文")
	}
}

// 修剪幂等：第二次调用不覆盖最初归档，也不改上下文。
func TestPruneIsIdempotent(t *testing.T) {
	d, conv := newEditDriver(t)
	addUserAndTool(t, conv, "call-2", "原始输出")
	editor := d.ContextEditor()

	first, err := editor.PruneToolOutput("call-2", "第一次摘要")
	if err != nil {
		t.Fatal(err)
	}
	second, err := editor.PruneToolOutput("call-2", "第二次摘要")
	if err != nil {
		t.Fatal(err)
	}
	if !second.AlreadyPruned {
		t.Fatal("第二次应报告已修剪")
	}
	if second.ArchiveID != first.ArchiveID {
		t.Fatalf("不该换归档 id：%s → %s", first.ArchiveID, second.ArchiveID)
	}
	// 原文仍是最初那份
	body, err := editor.SearchArchive("原始输出", first.ArchiveID, 1, 50)
	if err != nil || len(body) == 0 {
		t.Fatalf("最初归档的原文不该丢失：%v", err)
	}
}

// 修剪不存在的 call_id：明确报错且**不改动上下文**。
func TestPruneUnknownCallIDFailsSafely(t *testing.T) {
	d, conv := newEditDriver(t)
	addUserAndTool(t, conv, "call-3", "输出")
	editor := d.ContextEditor()

	before := len(conv.Entries())
	if _, err := editor.PruneToolOutput("nope", "摘要"); err == nil {
		t.Fatal("不存在的 call_id 应报错")
	}
	if len(conv.Entries()) != before {
		t.Fatal("失败时不该改动上下文")
	}
}

// 空参数要被拒绝。
func TestPruneRejectsEmptyArgs(t *testing.T) {
	d, conv := newEditDriver(t)
	addUserAndTool(t, conv, "call-4", "输出")
	editor := d.ContextEditor()

	if _, err := editor.PruneToolOutput("", "摘要"); err == nil {
		t.Fatal("空 call_id 应报错")
	}
	if _, err := editor.PruneToolOutput("call-4", ""); err == nil {
		t.Fatal("空 summary 应报错")
	}
}

// 删除：消息被标记为已删除、不再进入请求、原文可检索。
func TestDeleteMessagesExcludesFromRequest(t *testing.T) {
	d, conv := newEditDriver(t)
	addUserAndTool(t, conv, "call-5", "工具输出内容")

	editor := d.ContextEditor()
	result, err := editor.DeleteMessages([]string{"a-call-5"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Deleted != 1 {
		t.Fatalf("应删除 1 条，实际 %d", result.Deleted)
	}
	// 成对：那条消息里有 1 个工具结果
	if result.PairedCalls != 1 {
		t.Fatalf("应报告 1 个成对删除的工具结果，实际 %d", result.PairedCalls)
	}

	// 组装请求时不应再出现
	history := providers.HistoryForRequest(conv.History())
	for _, msg := range history {
		if msg.MessageID == "a-call-5" {
			t.Fatal("已删除的消息不该进入请求历史")
		}
	}
	// 原文能查回
	matches, err := editor.SearchArchive("工具输出内容", "", 3, 80)
	if err != nil || len(matches) == 0 {
		t.Fatalf("删除的内容应可检索：%v", err)
	}
}

// 删除不存在的消息：整体拒绝（失败安全），一条都不删。
func TestDeleteUnknownMessageFailsSafely(t *testing.T) {
	d, conv := newEditDriver(t)
	addUserAndTool(t, conv, "call-6", "输出")
	editor := d.ContextEditor()

	if _, err := editor.DeleteMessages([]string{"a-call-6", "nope"}); err == nil {
		t.Fatal("含不存在的 id 应整体拒绝")
	}
	entry, _ := conv.Message("a-call-6")
	if entry.Message.DeletedFromContext() {
		t.Fatal("拒绝时不该删掉任何消息")
	}
}

// 计量行不能删（它不是模型能控制的东西）。
func TestDeleteRejectsStatusLine(t *testing.T) {
	d, conv := newEditDriver(t)
	addUserAndTool(t, conv, "call-7", "输出")
	if _, err := conv.AddMessage(message.Message{
		MessageID: "status-1", Role: message.RoleUser,
		Parts:    []message.Part{message.NewTextPart("[status] turn 1")},
		Metadata: message.Metadata{message.MetadataStatus: true},
	}, conversation.StatusComplete); err != nil {
		t.Fatal(err)
	}

	editor := d.ContextEditor()
	if _, err := editor.DeleteMessages([]string{"status-1"}); err == nil {
		t.Fatal("计量行不该允许删除")
	}
}

// 清单：列出可编辑消息与工具调用，计量行不出现。
func TestContextSnapshotListsEditableMessages(t *testing.T) {
	d, conv := newEditDriver(t)
	addUserAndTool(t, conv, "call-8", "输出内容")
	if _, err := conv.AddMessage(message.Message{
		MessageID: "status-1", Role: message.RoleUser,
		Parts:    []message.Part{message.NewTextPart("[status] turn 1")},
		Metadata: message.Metadata{message.MetadataStatus: true},
	}, conversation.StatusComplete); err != nil {
		t.Fatal(err)
	}

	editor := d.ContextEditor()
	view := editor.ContextSnapshot()

	var sawCall, sawStatus bool
	for _, msg := range view.Messages {
		if msg.ID == "status-1" {
			sawStatus = true
		}
		for _, call := range msg.ToolCalls {
			if call.CallID == "call-8" {
				sawCall = true
				if call.OutputBytes == 0 {
					t.Fatal("应报告输出长度")
				}
			}
		}
	}
	if !sawCall {
		t.Fatal("清单里应有工具调用")
	}
	if sawStatus {
		t.Fatal("计量行不该出现在可编辑清单里")
	}
}

// 没有数据目录时不给编辑器（无处归档 ⇒ 不允许编辑）。
func TestContextEditorRequiresStateDir(t *testing.T) {
	conv := conversation.New("no-dir")
	d := driver.New(conv, driver.Options{
		Selection: providers.Selection{ProviderID: "fake", Model: "m"},
	})
	if editor := d.ContextEditor(); editor != nil {
		t.Fatal("没有数据目录时不该给编辑器（无损是硬约束）")
	}
}
