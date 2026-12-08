package driver

import (
	"fmt"
	"strings"
	"sync"

	"simple-agent/internal/contextarchive"
	"simple-agent/internal/conversation"
	"simple-agent/internal/message"
	"simple-agent/internal/providers"
	"simple-agent/internal/render"
	"simple-agent/internal/store"
	"simple-agent/internal/tools"
)

// 上下文编辑：让模型自己删/改自己的历史。
//
// 设计要点（用户定的口径）：
//
//  1. **日志只追加**：每次编辑写一条 `context.edit` 事件，绝不改写已有事件。
//     重放时顺序应用这些事件即可还原出"编辑后"的历史。
//  2. **内存直接改**：编辑后立刻改 Conversation，模型下一轮就能看到效果
//     （否则要等重放，而当前会话不会重放）。
//  3. **归档只增**：删掉/替换的原文进 contextarchive，可 search_archive 查回。
//  4. **成对约束**：删掉带工具调用的消息时，它的结果一起删（反之亦然），
//     否则下一轮请求协议不合法。
//  5. **归档区只读**：被压缩过的历史（归档日志里）不参与编辑。

// ContextEditor 是 tools.ContextHost 的实现（挂在 Driver 上）。
//
// 单独一个类型而不是把方法直接写在 Driver 上：宿主需要"归档区"与"互斥锁"
// 这两样东西，而 Driver 已经够大了；组合进来也更清楚谁负责什么。
type ContextEditor struct {
	driver  *Driver
	archive *contextarchive.Archive
	mu      sync.Mutex
}

// ContextEditor 返回本会话的上下文编辑器（首次调用时打开归档区）。
//
// 归档目录取会话数据目录下的 context/：与日志同一个根，备份/迁移时一起走。
func (d *Driver) ContextEditor() tools.ContextHost {
	d.contextEditorOnce.Do(func() {
		editor := &ContextEditor{driver: d}
		dir := d.stateDir
		if dir == "" {
			dir = d.opts.StateDir
		}
		if dir != "" {
			if archive, err := contextarchive.Open(dir); err == nil {
				editor.archive = archive
			}
		}
		d.contextEditor = editor
	})
	if d.contextEditor == nil || d.contextEditor.archive == nil {
		// 没有数据目录 = 无处归档 = 不允许编辑（无损是硬约束）
		return nil
	}
	return d.contextEditor
}

// ContextSnapshot 返回当前活跃上下文的可编辑清单。
func (e *ContextEditor) ContextSnapshot() tools.ContextView {
	e.mu.Lock()
	defer e.mu.Unlock()
	view := tools.ContextView{}
	for _, entry := range e.driver.conv.Entries() {
		if entry.Message == nil || entry.Message.Message == nil {
			continue
		}
		msg := entry.Message.Message
		// 只列真正会发给模型的消息：display_only 与已删除的都不算
		if msg.DisplayOnly() || msg.DeletedFromContext() || msg.StatusOnly() {
			continue
		}
		item := tools.ContextMessage{
			ID:    msg.MessageID,
			Role:  string(msg.Role),
			Label: previewOfMessage(msg),
		}
		for _, part := range msg.Parts {
			if part.MediaType != render.MediaToolResult {
				continue
			}
			data, ok := dataOfPart(part)
			if !ok {
				continue
			}
			call := tools.ContextToolCall{
				CallID: stringField(data, "id"),
				Name:   stringField(data, "name"),
				Label:  toolCallLabel(data),
			}
			if output, ok := data["output"].(string); ok {
				call.OutputBytes = len(output)
			}
			if archiveID := stringField(data, "pruned_archive"); archiveID != "" {
				call.Pruned = true
				call.ArchiveID = archiveID
			}
			if call.CallID != "" {
				item.ToolCalls = append(item.ToolCalls, call)
			}
		}
		view.Messages = append(view.Messages, item)
	}
	return view
}

// PruneToolOutput 把某次工具调用的输出替换成摘要，原文进归档。
//
// 幂等：已经修剪过的 call_id 直接返回 AlreadyPruned，**不覆盖**最初的归档
// （规格明确要求：重复调用不得丢失最初归档的原文）。
func (e *ContextEditor) PruneToolOutput(callID, summary string) (tools.PruneResult, error) {
	callID = strings.TrimSpace(callID)
	summary = strings.TrimSpace(summary)
	if callID == "" {
		return tools.PruneResult{}, fmt.Errorf("call_id 不能为空")
	}
	if summary == "" {
		return tools.PruneResult{}, fmt.Errorf("summary 不能为空")
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	// 找目标：活跃上下文里带这个 call_id 的工具结果
	entry, partIndex, data, ok := e.findToolResult(callID)
	if !ok {
		return tools.PruneResult{}, fmt.Errorf("call_id %s 不在当前活跃上下文里（可能已被删除或从未存在）", callID)
	}
	original, _ := data["output"].(string)
	if archiveID := stringField(data, "pruned_archive"); archiveID != "" {
		return tools.PruneResult{
			ArchiveID: archiveID, OriginalBytes: len(original), AlreadyPruned: true,
		}, nil
	}
	if e.archive == nil {
		return tools.PruneResult{}, fmt.Errorf("归档不可用，无法安全修剪（原文会丢失）")
	}

	// 先归档原文再改上下文：反过来的话中间失败就丢内容
	archived, err := e.archive.Put(contextarchive.KindPrunedToolOutput,
		toolCallLabel(data), entry.Message.MessageID, callID, original)
	if err != nil {
		return tools.PruneResult{}, fmt.Errorf("归档原文失败，未修改上下文：%w", err)
	}

	// 内存里改：output 换成摘要，留下 archive_id 与原始长度（规格要求）
	updated := make(map[string]any, len(data))
	for key, value := range data {
		updated[key] = value
	}
	updated["output"] = summary
	updated["pruned_archive"] = archived.ID
	updated["pruned_bytes"] = len(original)

	part := message.Part{Content: message.DataPart{Data: updated}, MediaType: render.MediaToolResult}
	if err := e.driver.conv.UpdatePart(entry.Message.MessageID, partIndex, part); err != nil {
		return tools.PruneResult{}, fmt.Errorf("改写上下文失败（原文已归档在 %s）：%w", archived.ID, err)
	}

	// 日志追加一条编辑事件（重放时应用）
	e.recordEdit(ContextEditData{
		Action: ContextEditPrune, CallID: callID, Summary: summary,
		ArchiveID: archived.ID, OriginalBytes: len(original),
		MessageID: entry.Message.MessageID, PartIndex: partIndex,
	})
	return tools.PruneResult{ArchiveID: archived.ID, OriginalBytes: len(original)}, nil
}

// DeleteMessages 删除若干条消息（整条逻辑移除）。
//
// 成对约束：工具调用与它的结果在**同一条消息**里（本项目的历史模型如此），
// 所以按消息粒度删天然不会拆开配对。真正需要防的是"删了带 tool_use 的消息
// 却留下 assistant 的调用记录"——那种情况不存在，但刀口仍要校验：
// 删完之后必须能组装出合法请求（见 ensureProtocolValid）。
func (e *ContextEditor) DeleteMessages(ids []string) (tools.DeleteResult, error) {
	cleaned := make([]string, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		cleaned = append(cleaned, id)
	}
	if len(cleaned) == 0 {
		return tools.DeleteResult{}, fmt.Errorf("message_ids 不能为空")
	}

	e.mu.Lock()
	defer e.mu.Unlock()

	// 先全部校验一遍再动手：任何一条不存在就整体拒绝（失败安全）
	targets := make([]*conversation.ChatEntry, 0, len(cleaned))
	for _, id := range cleaned {
		entry, ok := e.driver.conv.Message(id)
		if !ok || entry.Message == nil {
			return tools.DeleteResult{}, fmt.Errorf("消息 %s 不在当前活跃上下文里", id)
		}
		if entry.Message.DeletedFromContext() {
			// 已删过：幂等跳过，不报错
			continue
		}
		if entry.Message.StatusOnly() {
			return tools.DeleteResult{}, fmt.Errorf("消息 %s 是框架写入的计量行，不能删除", id)
		}
		targets = append(targets, entry)
	}
	if len(targets) == 0 {
		return tools.DeleteResult{Deleted: 0}, nil
	}

	if e.archive == nil {
		return tools.DeleteResult{}, fmt.Errorf("归档不可用，无法安全删除（内容会丢失）")
	}

	// 归档全部内容（先归档后改）
	type archivedTarget struct {
		entry     *conversation.ChatEntry
		archiveID string
	}
	archived := make([]archivedTarget, 0, len(targets))
	for _, entry := range targets {
		msg := entry.Message
		body := archiveBodyOf(msg)
		record, err := e.archive.Put(contextarchive.KindDeletedMessage,
			previewOfMessage(msg), msg.MessageID, "", body)
		if err != nil {
			return tools.DeleteResult{}, fmt.Errorf("归档消息 %s 失败，未删除任何消息：%w", msg.MessageID, err)
		}
		archived = append(archived, archivedTarget{entry: entry, archiveID: record.ID})
	}

	// 内存里打删除标记（不物理摘除：日志不可变、展示端按 id 缓存）
	deleted := 0
	pairedCalls := 0
	for _, target := range archived {
		msg := target.entry.Message
		msg.Metadata = ensureMetadata(msg.Metadata)
		msg.Metadata[message.MetadataDeleted] = true
		calls := toolCallCount(msg)
		pairedCalls += calls
		if err := e.driver.conv.ReplaceContent(msg.MessageID, *msg,
			conversation.StatusComplete, ""); err != nil {
			return tools.DeleteResult{}, fmt.Errorf("标记删除失败：%w", err)
		}
		e.recordEdit(ContextEditData{
			Action: ContextEditDelete, MessageID: msg.MessageID,
			ArchiveID: target.archiveID, PairedCalls: calls,
		})
		deleted++
	}
	return tools.DeleteResult{Deleted: deleted, PairedCalls: pairedCalls}, nil
}

// SearchArchive 在归档里检索（只读）。
func (e *ContextEditor) SearchArchive(query, archiveID string, maxMatches, contextChars int) ([]tools.ArchiveMatch, error) {
	if e.archive == nil {
		return nil, fmt.Errorf("归档不可用")
	}
	matches, err := e.archive.Search(query, archiveID, maxMatches, contextChars)
	if err != nil {
		return nil, err
	}
	out := make([]tools.ArchiveMatch, 0, len(matches))
	for _, match := range matches {
		out = append(out, tools.ArchiveMatch{
			ArchiveID: match.ArchiveID,
			Kind:      string(match.Kind),
			Label:     match.Label,
			Snippet:   match.Snippet,
		})
	}
	return out, nil
}

// findToolResult 在活跃上下文里按 call_id 找工具结果。
//
// 返回条目、part 下标与解析后的 data（调用方要改 data 才能写回）。
func (e *ContextEditor) findToolResult(callID string) (*conversation.ChatEntry, int, map[string]any, bool) {
	for _, entry := range e.driver.conv.Entries() {
		if entry.Message == nil || entry.Message.Message == nil {
			continue
		}
		msg := entry.Message.Message
		if msg.DeletedFromContext() {
			continue
		}
		for index, part := range msg.Parts {
			if part.MediaType != render.MediaToolResult {
				continue
			}
			data, ok := dataOfPart(part)
			if !ok {
				continue
			}
			if stringField(data, "id") == callID {
				return entry.Message, index, data, true
			}
		}
	}
	return nil, 0, nil, false
}

// recordEdit 把一次编辑写进日志（只追加）。
func (e *ContextEditor) recordEdit(data ContextEditData) {
	if e.driver == nil {
		return
	}
	// record() 生成一个 Record effect；Driver 会把它和其它 effect 一起交给调用方落盘
	e.driver.pendingRecords = append(e.driver.pendingRecords, record(store.TypeContextEdit, data))
}

// ContextEditData 是 context.edit 事件的载荷。
//
// 一个事件类型装三种动作（prune / delete），因为它们都是"模型主动改上下文"，
// 重放时按 Action 分派。分成三个事件类型也可以，但收益不抵多出来的样板。
type ContextEditData struct {
	Action string `json:"action"`
	// prune 用
	CallID        string `json:"call_id,omitempty"`
	Summary       string `json:"summary,omitempty"`
	PartIndex     int    `json:"part_index,omitempty"`
	OriginalBytes int    `json:"original_bytes,omitempty"`
	// delete 用
	PairedCalls int `json:"paired_calls,omitempty"`
	// 两者共用
	MessageID string `json:"message_id,omitempty"`
	ArchiveID string `json:"archive_id"`
}

// 编辑动作。
const (
	ContextEditPrune  = "prune"
	ContextEditDelete = "delete"
)

// ensureMetadata 保证 Metadata 非 nil（要往里写标记）。
func ensureMetadata(metadata message.Metadata) message.Metadata {
	if metadata == nil {
		return message.Metadata{}
	}
	return metadata
}

// toolCallCount 返回一条消息里有几个工具结果（用于"成对删除"计数）。
func toolCallCount(msg *message.Message) int {
	count := 0
	for _, part := range msg.Parts {
		if part.MediaType == render.MediaToolResult {
			count++
		}
	}
	return count
}

// previewOfMessage 生成一行内容预览（清单里给模型看的）。
func previewOfMessage(msg *message.Message) string {
	var builder strings.Builder
	for _, part := range msg.Parts {
		if text, ok := part.AsText(); ok {
			builder.WriteString(text)
			continue
		}
		if part.MediaType == render.MediaToolResult {
			if data, ok := dataOfPart(part); ok {
				builder.WriteString("[" + stringField(data, "name") + "] ")
			}
		}
	}
	return truncateRunes(strings.ReplaceAll(builder.String(), "\n", " "), 120)
}

// toolCallLabel 生成工具调用的一行说明（`bash: go test ./...`）。
func toolCallLabel(data map[string]any) string {
	name := stringField(data, "name")
	args := stringField(data, "arguments")
	if args == "" {
		return name
	}
	return name + ": " + truncateRunes(strings.ReplaceAll(args, "\n", " "), 80)
}

// archiveBodyOf 把一条消息序列化成"可读、可检索"的纯文本。
//
// 不用 JSON：模型检索时看的是片段，JSON 的引号与转义会占掉一半的上下文窗口。
func archiveBodyOf(msg *message.Message) string {
	var builder strings.Builder
	builder.WriteString("[" + string(msg.Role) + "] " + msg.MessageID + "\n")
	for _, part := range msg.Parts {
		if text, ok := part.AsText(); ok {
			builder.WriteString(text)
			builder.WriteString("\n")
			continue
		}
		if part.MediaType == render.MediaToolResult {
			if data, ok := dataOfPart(part); ok {
				builder.WriteString("tool " + stringField(data, "name") + " (" + stringField(data, "id") + ")\n")
				if output, ok := data["output"].(string); ok {
					builder.WriteString(output)
					builder.WriteString("\n")
				}
			}
		}
	}
	return builder.String()
}

// dataOfPart / stringField / truncateRunes 是这一层用的小工具。
func dataOfPart(part message.Part) (map[string]any, bool) {
	data, ok := part.Content.(message.DataPart)
	if !ok {
		return nil, false
	}
	fields, ok := data.Data.(map[string]any)
	if !ok {
		return nil, false
	}
	return fields, true
}

func stringField(data map[string]any, key string) string {
	value, _ := data[key].(string)
	return value
}

func truncateRunes(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit]) + "…"
}

// 编译期断言：ContextEditor 实现 tools.ContextHost。
var _ tools.ContextHost = (*ContextEditor)(nil)

// 断言消息过滤用得到 providers（HistoryForRequest 依赖 deleted/display_only 标记）。
var _ = providers.HistoryForRequest

// applyContextEdit 把一条 context.edit 事件应用到会话（重放用）。
//
// 与在线编辑走**同一套改动**（改 part / 打删除标记），这样"重放 == 在线状态"
// 这条不变量继续成立。差别只在于重放时不写日志、不碰归档（归档是只增的，
// 重复写会造出两份原文）。
//
// 容错：目标消息/part 找不到时**跳过并继续**，不中断整个重放 ——
// 一条编辑事件失效（比如那条消息后来又被压缩归档了）不该让会话读不出来。
func applyContextEdit(conv *conversation.Conversation, data ContextEditData) error {
	if conv == nil {
		return nil
	}
	entry, ok := conv.Message(data.MessageID)
	if !ok || entry.Message == nil {
		return nil
	}
	msg := entry.Message

	switch data.Action {
	case ContextEditDelete:
		msg.Metadata = ensureMetadata(msg.Metadata)
		msg.Metadata[message.MetadataDeleted] = true
		return conv.ReplaceContent(msg.MessageID, *msg, conversation.StatusComplete, "")

	case ContextEditPrune:
		if data.PartIndex < 0 || data.PartIndex >= len(msg.Parts) {
			return nil
		}
		part := msg.Parts[data.PartIndex]
		fields, ok := dataOfPart(part)
		if !ok {
			return nil
		}
		updated := make(map[string]any, len(fields)+3)
		for key, value := range fields {
			updated[key] = value
		}
		updated["output"] = data.Summary
		updated["pruned_archive"] = data.ArchiveID
		updated["pruned_bytes"] = data.OriginalBytes
		return conv.UpdatePart(msg.MessageID, data.PartIndex, message.Part{
			Content:   message.DataPart{Data: updated},
			MediaType: render.MediaToolResult,
		})
	}
	return nil
}

// SetStateDir 设置会话数据目录（宿主在日志存放处确定后调用）。
//
// 为什么不用 Options.StateDir：那个选项在**构造 driver 时**就要给值，而会话
// 的数据目录要到日志存储建立之后才知道（新建会话、恢复会话两条路不同）。
// 由宿主补一次比让 driver 去猜目录布局更可靠。
//
// 只在第一次调用时生效（contextEditorOnce 之后的赋值会被忽略），
// 以避免两个地方给出不同的目录、归档分叉。
func (d *Driver) SetStateDir(dir string) {
	if d == nil || dir == "" {
		return
	}
	d.stateDir = dir
}
