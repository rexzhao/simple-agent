package tools

import (
	"context"
	"fmt"
	"strings"
)

// 上下文管理工具：让模型**自己**收拾自己的上下文。
//
// 为什么值得给模型这个能力：上下文快满时，现在的做法是系统自动压缩（摘要化
// 全部旧历史）—— 那会把"还需要的细节"和"早该扔掉的噪声"一起抹平。模型自己
// 知道哪段工具输出已经没用了（比如 3000 行的构建日志），让它精确地删掉那一段，
// 比系统一刀切更好。
//
// 三个工具的共同约束（来自用户定的规格）：
//   - **无损**：删/替换的内容先进归档，可随时 search_archive 查回来；
//   - **失败安全**：任何一步校验失败都不改动上下文；
//   - **协议完整**：工具调用与结果必须成对，绝不拆开。

func pruneToolOutputTool() *ToolDef {
	return &ToolDef{
		Name: "prune_tool_output",
		Description: "Replace the output of a previous tool call in the active context with a short summary. " +
			"The original output is archived and can be retrieved later with search_archive. " +
			"Use this when a large tool result is no longer needed in full but its conclusion still matters.",
		Guidance: "Pruning rewrites history, which invalidates the prompt cache from that point on — " +
			"prefer pruning the biggest, least useful outputs. Pruning an already-pruned call is a no-op " +
			"(it will not overwrite the original archive).",
		Parameters: objectSchema(map[string]any{
			"call_id": map[string]any{
				"type":        "string",
				"description": "Identifier of the tool call whose output should be pruned, as listed in your context.",
			},
			"summary": map[string]any{
				"type":        "string",
				"description": "Concise factual summary retaining the key information needed for later turns.",
			},
		}, "call_id", "summary"),
		Run: func(ctx context.Context, args Args, tc *ToolContext) (ToolReturn, error) {
			callID := strings.TrimSpace(args.OptStr("call_id"))
			summary := strings.TrimSpace(args.OptStr("summary"))
			if callID == "" {
				return ToolReturn{}, fmt.Errorf("call_id is required and must not be empty")
			}
			if summary == "" {
				return ToolReturn{}, fmt.Errorf("summary is required and must not be empty")
			}
			host := tc.ContextEditor
			if host == nil {
				return ToolReturn{}, fmt.Errorf("context editing is not available in this session")
			}
			result, err := host.PruneToolOutput(callID, summary)
			if err != nil {
				// 失败安全：宿主保证出错时上下文未改动，这里只把原因交给模型
				return ToolReturn{}, err
			}
			if result.AlreadyPruned {
				return ToolReturn{Output: fmt.Sprintf(
					"Tool call %s was already pruned; the original archive is unchanged.", callID)}, nil
			}
			return ToolReturn{Output: fmt.Sprintf(
				"Pruned output of %s (%d bytes → %d bytes summary). Archive id: %s "+
					"(retrieve it with search_archive if needed).",
				callID, result.OriginalBytes, len(summary), result.ArchiveID)}, nil
		},
	}
}

func deleteMessagesTool() *ToolDef {
	return &ToolDef{
		Name: "delete_messages",
		Description: "Remove messages from the active context. Deleted content is archived and stays " +
			"searchable with search_archive. Use context_list first to see the message ids. " +
			"Tool calls and their results are always removed together.",
		Guidance: "This rewrites history and invalidates the prompt cache from the earliest deleted message. " +
			"Deleting a message that carries tool calls also deletes the matching results (and vice versa) — " +
			"you cannot break the call/result pairing.",
		Parameters: objectSchema(map[string]any{
			"message_ids": map[string]any{
				"type":        "array",
				"items":       map[string]any{"type": "string"},
				"description": "Message identifiers to delete, as listed by context_list.",
			},
		}, "message_ids"),
		Run: func(ctx context.Context, args Args, tc *ToolContext) (ToolReturn, error) {
			ids := argStrings(args, "message_ids")
			if len(ids) == 0 {
				return ToolReturn{}, fmt.Errorf("message_ids is required and must not be empty")
			}
			host := tc.ContextEditor
			if host == nil {
				return ToolReturn{}, fmt.Errorf("context editing is not available in this session")
			}
			result, err := host.DeleteMessages(ids)
			if err != nil {
				return ToolReturn{}, err
			}
			message := fmt.Sprintf("Deleted %d message(s).", result.Deleted)
			if result.PairedCalls > 0 {
				message += fmt.Sprintf(
					" Also removed %d tool result(s) to keep every call paired with its result.",
					result.PairedCalls)
			}
			return ToolReturn{Output: message}, nil
		},
	}
}

func contextListTool() *ToolDef {
	return &ToolDef{
		Name: "context_list",
		Description: "List the messages currently in the active context, with their ids and tool calls. " +
			"Use it before delete_messages or prune_tool_output to find what to target.",
		Parameters: objectSchema(map[string]any{}, "message_ids"),
		Run: func(ctx context.Context, args Args, tc *ToolContext) (ToolReturn, error) {
			host := tc.ContextEditor
			if host == nil {
				return ToolReturn{}, fmt.Errorf("context editing is not available in this session")
			}
			view := host.ContextSnapshot()
			if len(view.Messages) == 0 {
				return ToolReturn{Output: "The active context has no editable messages."}, nil
			}
			var out strings.Builder
			for _, msg := range view.Messages {
				fmt.Fprintf(&out, "- [%s] %s: %s\n", msg.ID, msg.Role, msg.Label)
				for _, call := range msg.ToolCalls {
					state := "not pruned"
					if call.Pruned {
						state = "pruned → " + call.ArchiveID
					}
					fmt.Fprintf(&out, "    · call %s (%s) %s, %d bytes, %s\n",
						call.CallID, call.Name, call.Label, call.OutputBytes, state)
				}
			}
			return ToolReturn{Output: strings.TrimRight(out.String(), "\n")}, nil
		},
	}
}

func searchArchiveTool() *ToolDef {
	return &ToolDef{
		Name: "search_archive",
		Description: "Search previously pruned tool outputs and deleted messages without restoring them " +
			"into the active context. Returns short snippets only.",
		Guidance: "The query is used as a regular expression; if it does not compile it falls back to a " +
			"literal match. Results are capped — raise max_matches only when you really need more hits.",
		Parameters: objectSchema(map[string]any{
			"query": map[string]any{
				"type":        "string",
				"description": "Keyword or regular expression pattern to match.",
			},
			"archive_id": map[string]any{
				"type":        "string",
				"description": "Optional archive id to restrict the search to a single archived entry.",
			},
			"max_matches": map[string]any{
				"type": "integer", "minimum": 1, "maximum": 20, "default": 5,
				"description": "Maximum number of matched snippets to return.",
			},
			"context_chars": map[string]any{
				"type": "integer", "minimum": 50, "maximum": 1000, "default": 200,
				"description": "Number of characters of context before and after each match.",
			},
		}, "query"),
		Run: func(ctx context.Context, args Args, tc *ToolContext) (ToolReturn, error) {
			query := strings.TrimSpace(args.OptStr("query"))
			if query == "" {
				return ToolReturn{}, fmt.Errorf("query is required and must not be empty")
			}
			host := tc.ContextEditor
			if host == nil {
				return ToolReturn{}, fmt.Errorf("archive search is not available in this session")
			}
			maxMatches := clampInt(argInt(args, "max_matches"), 1, 20, 5)
			contextChars := clampInt(argInt(args, "context_chars"), 50, 1000, 200)
			matches, err := host.SearchArchive(query, strings.TrimSpace(args.OptStr("archive_id")),
				maxMatches, contextChars)
			if err != nil {
				return ToolReturn{}, err
			}
			if len(matches) == 0 {
				return ToolReturn{Output: "No matches in the archive."}, nil
			}
			var out strings.Builder
			for _, match := range matches {
				fmt.Fprintf(&out, "[%s] %s\n  %s\n", match.ArchiveID, match.Label,
					strings.ReplaceAll(match.Snippet, "\n", " "))
			}
			return ToolReturn{Output: strings.TrimRight(out.String(), "\n")}, nil
		},
	}
}

// clampInt 把值钳制到 [low, high]；零值（未传）用 fallback。
func clampInt(value, low, high, fallback int) int {
	if value == 0 {
		return fallback
	}
	if value < low {
		return low
	}
	if value > high {
		return high
	}
	return value
}

// objectSchema 组装 JSON Schema 参数。
//
// required 里列出必填项；不存在的名字会被过滤掉（context_list 没有必填项，
// 调用方传占位值过来）。
func objectSchema(properties map[string]any, required ...string) map[string]any {
	schema := map[string]any{
		"type":                 "object",
		"properties":           properties,
		"additionalProperties": false,
	}
	filtered := make([]string, 0, len(required))
	for _, name := range required {
		if _, exists := properties[name]; exists {
			filtered = append(filtered, name)
		}
	}
	if len(filtered) > 0 {
		schema["required"] = filtered
	}
	return schema
}

// argStrings 取字符串数组参数（兼容 []any 与 []string）。
//
// Args 里 JSON 解出来的数组是 []any，但测试里常直接给 []string；
// 两种都接受，工具才能在测试里方便地构造参数。
func argStrings(args Args, key string) []string {
	switch value := args[key].(type) {
	case []string:
		return value
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			if text, ok := item.(string); ok && strings.TrimSpace(text) != "" {
				out = append(out, text)
			}
		}
		return out
	}
	return nil
}

// argInt 取整数参数（Args.Int 返回 (int, bool)，这里只要值）。
func argInt(args Args, key string) int {
	value, _ := args.Int(key)
	return value
}
