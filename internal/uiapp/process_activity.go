package uiapp

import (
	"simple-agent/internal/timeline"
)

// 过程组的分类与标题逻辑已经搬到 `internal/timeline`（Android 展示端要用同一份）。
// 这里只保留界面自己的映射：分类 → 图标。

// processActivity 是过程组的活动分类（与 timeline.Activity 对应）。
type processActivity = timeline.Activity

// toolArgSummary 生成工具调用的一行参数摘要（实现在 timeline）。
func toolArgSummary(data map[string]any) string { return timeline.ToolArgSummary(data) }

// toolRowSummary 是折叠行里紧跟工具名的那段摘要。
//
// grep/glob 要多带一维**搜索路径**：只显示 pattern 时看不出这次是全工作区
// 还是某个子目录（用户反馈的原话："grep 的命令在界面上显示没有显示搜索路径，
// 只显示了搜索内容"）。别的工具没有这一维，仍走通用摘要。
//
// 没显式传 path 时范围取自**结果里的实际根目录**（tools.SearchInfo.Root）：
// 那是工具真正扫过的目录，比自己猜"工作区"准。结果还没回来（工具正在跑）
// 时 resultData 为 nil，这时只有参数可看。
func toolRowSummary(name string, data, resultData map[string]any) string {
	if !timeline.IsSearchTool(name) {
		return timeline.ToolArgSummary(data)
	}
	content := timeline.ToolArgSummary(data)
	if content == "" {
		return ""
	}
	scope := timeline.SearchScopeText(data)
	if scope == "" {
		scope = searchRootOf(resultData)
	}
	if scope == "" {
		return content
	}
	return content + " · " + scope
}

// searchRootOf 从工具结果的结构化数据里取实际的搜索根目录。
//
// 没有结果（工具还在跑）时 resultData 为 nil，散布 map 的零值读也是安全的。
func searchRootOf(resultData map[string]any) string {
	if resultData == nil {
		return ""
	}
	info := searchInfoOfPart(resultData)
	if info == nil {
		return ""
	}
	return info.Root
}

// processGroupTitle 生成过程组标题（实现在 timeline）。
func (a *App) processGroupTitle(refs []partRef, streaming bool) string {
	return timeline.GroupTitle(refs, streaming, a.lang)
}

// groupActivity 返回这一组当前（或最后一次）活动的分类，供标题前的图标使用。
func groupActivity(refs []partRef, streaming bool) processActivity {
	return timeline.GroupActivity(refs, streaming)
}
