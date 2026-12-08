package tools

import (
	"encoding/json"
	"strings"
	"testing"
)

// fakeContextHost 记录工具调了什么，并按预设返回结果。
type fakeContextHost struct {
	pruneCalls  []pruneCall
	pruneResult PruneResult
	pruneErr    error

	deleteCalls  [][]string
	deleteResult DeleteResult
	deleteErr    error

	searchCalls  []searchCall
	searchResult []ArchiveMatch
	searchErr    error

	view ContextView
}

type pruneCall struct{ CallID, Summary string }
type searchCall struct {
	Query, ArchiveID string
	MaxMatches       int
	ContextChars     int
}

func (f *fakeContextHost) PruneToolOutput(callID, summary string) (PruneResult, error) {
	f.pruneCalls = append(f.pruneCalls, pruneCall{callID, summary})
	return f.pruneResult, f.pruneErr
}

func (f *fakeContextHost) DeleteMessages(ids []string) (DeleteResult, error) {
	f.deleteCalls = append(f.deleteCalls, ids)
	return f.deleteResult, f.deleteErr
}

func (f *fakeContextHost) SearchArchive(query, archiveID string, maxMatches, contextChars int) ([]ArchiveMatch, error) {
	f.searchCalls = append(f.searchCalls, searchCall{query, archiveID, maxMatches, contextChars})
	return f.searchResult, f.searchErr
}

func (f *fakeContextHost) ContextSnapshot() ContextView { return f.view }

func contextEditingList() []*ToolDef {
	return BuiltinWith(Options{ContextEditing: true})
}

// 默认不注册上下文编辑工具（没有宿主时不该让模型看到用不了的接口）。
func TestContextToolsNotRegisteredByDefault(t *testing.T) {
	list := BuiltinWith(Options{})
	for _, tool := range list {
		switch tool.Name {
		case "prune_tool_output", "delete_messages", "context_list", "search_archive":
			t.Fatalf("默认不该注册 %s", tool.Name)
		}
	}
}

// 开关打开时四个工具都在。
func TestContextToolsRegisteredWhenEnabled(t *testing.T) {
	list := BuiltinWith(Options{ContextEditing: true})
	want := []string{"context_list", "prune_tool_output", "delete_messages", "search_archive"}
	for _, name := range want {
		if _, ok := Find(list, name); !ok {
			t.Fatalf("缺少工具 %s（实际 %v）", name, namesOf(list))
		}
	}
}

// 没有宿主时工具要**明确报错**，而不是静默成功。
func TestContextToolsWithoutHostError(t *testing.T) {
	list := contextEditingList()
	tool, _ := Find(list, "prune_tool_output")
	_, err := tool.Run(t.Context(), Args{"call_id": "t-1", "summary": "s"}, &ToolContext{})
	if err == nil {
		t.Fatal("没有宿主时应该报错")
	}
}

// call_id / summary 为空必须拒绝（规格：required）。
func TestPruneRejectsEmptyArgs(t *testing.T) {
	tool, _ := Find(contextEditingList(), "prune_tool_output")
	host := &fakeContextHost{}
	tc := &ToolContext{ContextEditor: host}

	cases := []Args{
		{"call_id": "", "summary": "s"},
		{"call_id": "t-1", "summary": ""},
		{"summary": "s"},
	}
	for _, args := range cases {
		if _, err := tool.Run(t.Context(), args, tc); err == nil {
			t.Fatalf("应拒绝空参数：%v", args)
		}
	}
	if len(host.pruneCalls) != 0 {
		t.Fatal("参数非法时不该调用宿主")
	}
}

// 幂等：已修剪过时返回提示，且**不覆盖**最初的归档。
func TestPruneIdempotentReportsAlreadyPruned(t *testing.T) {
	tool, _ := Find(contextEditingList(), "prune_tool_output")
	host := &fakeContextHost{
		pruneResult: PruneResult{AlreadyPruned: true, ArchiveID: "t-orig", OriginalBytes: 999},
	}
	tc := &ToolContext{ContextEditor: host}
	result, err := tool.Run(t.Context(), Args{"call_id": "t-1", "summary": "新摘要"}, tc)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Output, "already pruned") {
		t.Fatalf("应提示已修剪过：%q", result.Output)
	}
	// 不该提到新的归档 id（那会误导模型以为又存了一份）
	if strings.Contains(result.Output, "t-orig") && strings.Contains(result.Output, "Archive id") {
		t.Fatalf("已修剪时不该再报 archive id：%q", result.Output)
	}
}

// 成功时返回占位信息：archive_id + 原始长度。
func TestPruneReportsArchiveAndSize(t *testing.T) {
	tool, _ := Find(contextEditingList(), "prune_tool_output")
	host := &fakeContextHost{pruneResult: PruneResult{ArchiveID: "t-abc", OriginalBytes: 4200}}
	tc := &ToolContext{ContextEditor: host}
	result, err := tool.Run(t.Context(), Args{"call_id": "call-1", "summary": "构建通过"}, tc)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"4200", "t-abc"} {
		if !strings.Contains(result.Output, want) {
			t.Fatalf("结果里缺 %q：%q", want, result.Output)
		}
	}
}

// 宿主报错时原样交给模型（失败安全：上下文未改动由宿主保证）。
func TestPrunePropagatesHostError(t *testing.T) {
	tool, _ := Find(contextEditingList(), "prune_tool_output")
	host := &fakeContextHost{pruneErr: errString("call_id 不存在")}
	tc := &ToolContext{ContextEditor: host}
	if _, err := tool.Run(t.Context(), Args{"call_id": "nope", "summary": "s"}, tc); err == nil {
		t.Fatal("宿主报错应向上传递")
	}
}

// 删除：空列表要拒绝。
func TestDeleteRejectsEmptyList(t *testing.T) {
	tool, _ := Find(contextEditingList(), "delete_messages")
	host := &fakeContextHost{}
	tc := &ToolContext{ContextEditor: host}
	if _, err := tool.Run(t.Context(), Args{"message_ids": []any{}}, tc); err == nil {
		t.Fatal("空列表应被拒绝")
	}
	if len(host.deleteCalls) != 0 {
		t.Fatal("参数非法时不该调用宿主")
	}
}

// 删除：成对删除的数量要告诉模型（规格：不得拆开调用与结果）。
func TestDeleteReportsPairedRemovals(t *testing.T) {
	tool, _ := Find(contextEditingList(), "delete_messages")
	host := &fakeContextHost{deleteResult: DeleteResult{Deleted: 2, PairedCalls: 3}}
	tc := &ToolContext{ContextEditor: host}
	result, err := tool.Run(t.Context(), Args{"message_ids": []any{"m1", "m2"}}, tc)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Output, "2") || !strings.Contains(result.Output, "3") {
		t.Fatalf("应报告删除数与成对删除数：%q", result.Output)
	}
	if len(host.deleteCalls) != 1 || len(host.deleteCalls[0]) != 2 {
		t.Fatalf("应把两个 id 一次交给宿主：%v", host.deleteCalls)
	}
}

// 检索：max_matches / context_chars 必须**钳制后**传给宿主（防止撑爆上下文）。
func TestSearchClampsLimits(t *testing.T) {
	tool, _ := Find(contextEditingList(), "search_archive")
	host := &fakeContextHost{}
	tc := &ToolContext{ContextEditor: host}

	cases := []struct {
		args      Args
		wantMax   int
		wantChars int
	}{
		{Args{"query": "x"}, 5, 200}, // 用默认值
		{Args{"query": "x", "max_matches": 999.0, "context_chars": 99999.0}, 20, 1000}, // 上界
		{Args{"query": "x", "max_matches": -5.0, "context_chars": 1.0}, 1, 50},         // 下界
	}
	for _, c := range cases {
		if _, err := tool.Run(t.Context(), c.args, tc); err != nil {
			t.Fatal(err)
		}
	}
	for index, c := range cases {
		got := host.searchCalls[index]
		if got.MaxMatches != c.wantMax || got.ContextChars != c.wantChars {
			t.Fatalf("第 %d 组钳制不对：max=%d chars=%d，期望 max=%d chars=%d",
				index, got.MaxMatches, got.ContextChars, c.wantMax, c.wantChars)
		}
	}
}

// 检索：query 为空要拒绝；无命中返回空结果提示（不是错误）。
func TestSearchQueryRequiredAndEmptyResult(t *testing.T) {
	tool, _ := Find(contextEditingList(), "search_archive")
	host := &fakeContextHost{}
	tc := &ToolContext{ContextEditor: host}
	if _, err := tool.Run(t.Context(), Args{"query": "  "}, tc); err == nil {
		t.Fatal("空 query 应被拒绝")
	}

	result, err := tool.Run(t.Context(), Args{"query": "x"}, tc)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.ToLower(result.Output), "no matches") {
		t.Fatalf("无命中应给空结果提示：%q", result.Output)
	}
}

// context_list：空上下文要有明确说明。
func TestContextListEmpty(t *testing.T) {
	tool, _ := Find(contextEditingList(), "context_list")
	tc := &ToolContext{ContextEditor: &fakeContextHost{}}
	result, err := tool.Run(t.Context(), Args{}, tc)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(result.Output, "no editable messages") {
		t.Fatalf("空上下文应明确说明：%q", result.Output)
	}
}

// context_list：列出消息与工具调用状态（含"已修剪"标记）。
func TestContextListShowsCallsAndPruneState(t *testing.T) {
	tool, _ := Find(contextEditingList(), "context_list")
	host := &fakeContextHost{view: ContextView{Messages: []ContextMessage{{
		ID: "m1", Role: "assistant", Label: "跑测试",
		ToolCalls: []ContextToolCall{
			{CallID: "c1", Name: "bash", Label: "go test", OutputBytes: 120, Pruned: true, ArchiveID: "t-1"},
			{CallID: "c2", Name: "bash", Label: "go build", OutputBytes: 40},
		},
	}}}}
	tc := &ToolContext{ContextEditor: host}
	result, err := tool.Run(t.Context(), Args{}, tc)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"m1", "c1", "c2", "t-1", "not pruned"} {
		if !strings.Contains(result.Output, want) {
			t.Fatalf("context_list 结果缺 %q：\n%s", want, result.Output)
		}
	}
}

// 参数 schema 必须是合法 JSON，且 required 与规格一致。
func TestContextToolSchemasAreValid(t *testing.T) {
	wantRequired := map[string][]string{
		"prune_tool_output": {"call_id", "summary"},
		"delete_messages":   {"message_ids"},
		"search_archive":    {"query"},
		"context_list":      nil, // 无必填项
	}
	for _, tool := range contextEditingList() {
		expected, ok := wantRequired[tool.Name]
		if !ok {
			continue
		}
		raw, err := json.Marshal(tool.Parameters)
		if err != nil {
			t.Fatalf("%s 的 schema 不能序列化：%v", tool.Name, err)
		}
		var schema struct {
			Type       string   `json:"type"`
			Required   []string `json:"required"`
			Properties map[string]struct {
				Type    string `json:"type"`
				Minimum *int   `json:"minimum"`
				Maximum *int   `json:"maximum"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatalf("%s 的 schema 不是合法 JSON：%v", tool.Name, err)
		}
		if schema.Type != "object" {
			t.Fatalf("%s 的 schema 应为 object：%s", tool.Name, raw)
		}
		if len(schema.Required) != len(expected) {
			t.Fatalf("%s 的 required 不对：%v，期望 %v", tool.Name, schema.Required, expected)
		}
		for index, name := range expected {
			if schema.Required[index] != name {
				t.Fatalf("%s 的 required[%d] 应为 %s，实际 %s", tool.Name, index, name, schema.Required[index])
			}
		}
		// 数值参数必须带上下界（规格里给了范围）
		for name, prop := range schema.Properties {
			if prop.Type == "integer" && (prop.Minimum == nil || prop.Maximum == nil) {
				t.Fatalf("%s.%s 是整数参数，必须声明 minimum/maximum", tool.Name, name)
			}
		}
	}
}

// errString 是一个可直接构造的 error（测试里造宿主错误用）。
type errString string

func (e errString) Error() string { return string(e) }

// **Minimal 模式下也要保留上下文编辑工具**。
//
// 这条守住一个容易走偏的决定：Minimal 的初衷是"少给模型选哪个工具的负担"，
// 而上下文编辑不是"又一个文件操作工具"，是模型管理自己上下文的手段。
// 去掉它等于取消这项能力本身。
func TestMinimalKeepsContextEditingTools(t *testing.T) {
	list := BuiltinWith(Options{Minimal: true, ContextEditing: true})
	names := namesOf(list)
	// read_image 也在：模型要“看”图就得让图片本身进入下一轮请求，
	// shell 只能输出文本。
	want := []string{"bash", "read_image", "context_list", "prune_tool_output", "delete_messages", "search_archive"}
	if len(names) != len(want) {
		t.Fatalf("工具表应是 %v，实际 %v", want, names)
	}
	for _, name := range want {
		if _, ok := Find(list, name); !ok {
			t.Fatalf("缺少 %s（实际 %v）", name, names)
		}
	}
	// 但不该出现文件工具（那才是 Minimal 要砍掉的）
	for _, banned := range []string{"read", "write", "edit", "glob", "grep"} {
		if _, ok := Find(list, banned); ok {
			t.Fatalf("Minimal 下不该有 %s", banned)
		}
	}
}
