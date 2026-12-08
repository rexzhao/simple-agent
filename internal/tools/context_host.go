package tools

// ContextHost 是"编辑当前会话上下文"的宿主能力（由 host 实现，注入进来）。
//
// 与 SessionHost / SubagentHost 同一套做法：tools 包不能依赖 host（会成环），
// 所以这里只声明工具需要的**最小能力**，实现放在宿主侧。
//
// 为什么这些能力不能直接放在工具里：它们要改的是**会话历史**（内存 + 日志），
// 而会话归 driver/host 管。工具只负责参数校验与呈现，真正的编辑动作交给宿主。
type ContextHost interface {
	// PruneToolOutput 把某次工具调用的输出替换成 summary，原文进归档。
	//
	// 返回归档 id 与原始字节数（工具要拿它们拼占位文本）。
	// 出错时必须**不改动上下文**（失败安全），并把原因返回给模型。
	PruneToolOutput(callID, summary string) (PruneResult, error)
	// DeleteMessages 删除若干条消息（整条移除）。
	//
	// ids 里若含带工具调用的消息，宿主必须保证**成对删除**：删掉 tool_use
	// 就要一起删掉它的 tool_result，否则协议不合法（下一轮请求会 400）。
	DeleteMessages(ids []string) (DeleteResult, error)
	// SearchArchive 在归档里检索（只读，绝不影响活跃上下文）。
	SearchArchive(query, archiveID string, maxMatches, contextChars int) ([]ArchiveMatch, error)
	// ContextSnapshot 返回当前活跃上下文的**可编辑视图**（给模型看的清单）。
	ContextSnapshot() ContextView
}

// PruneResult 是一次修剪的结果。
type PruneResult struct {
	ArchiveID string
	// OriginalBytes 是原文长度（占位里告诉模型"原来有多长"）。
	OriginalBytes int
	// AlreadyPruned 表示这个 call_id 之前已经修剪过（幂等：不覆盖最初的归档）。
	AlreadyPruned bool
}

// DeleteResult 是一次删除的结果。
type DeleteResult struct {
	Deleted int
	// PairedCalls 是"因为成对约束而一起删掉的工具结果数"（告诉模型实际删了多少）。
	PairedCalls int
}

// ArchiveMatch 是一条检索命中。
type ArchiveMatch struct {
	ArchiveID string
	Kind      string
	Label     string
	Snippet   string
}

// ContextView 是给模型看的上下文清单。
type ContextView struct {
	// Messages 按时间顺序，只含可编辑的（归档区不在其中）。
	Messages []ContextMessage
}

// ContextMessage 是一条可编辑消息的摘要。
type ContextMessage struct {
	ID string
	// Role 是 user / assistant。
	Role string
	// Label 是一行说明（截断后的内容预览）。
	Label string
	// ToolCalls 是这条消息里的工具调用（空 = 没有）。
	ToolCalls []ContextToolCall
}

// ContextToolCall 是一次工具调用在清单里的表示。
type ContextToolCall struct {
	// CallID 是模型用来指定目标的那串编号（见 prune_tool_output 的 call_id）。
	CallID string
	Name   string
	// Label 是参数摘要（例如 `bash: go test ./...`）。
	Label string
	// OutputBytes 是输出长度（0 = 还没结果）。
	OutputBytes int
	// Pruned 表示这条输出已经被修剪过（幂等判断与"别再删一遍"）。
	Pruned bool
	// ArchiveID 是修剪后的归档 id（未修剪时为空）。
	ArchiveID string
}
