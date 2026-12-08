package contextarchive_test

import (
	"strings"
	"testing"

	"simple-agent/internal/contextarchive"
)

// 归档必须**无损**：写进去的原文能原样读回来（模型随时能查回被删的内容）。
func TestArchiveRoundTrip(t *testing.T) {
	archive, err := contextarchive.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	body := "line1\nline2\n中文内容不会坏"
	entry, err := archive.Put(contextarchive.KindPrunedToolOutput, "bash: ls", "m1", "call-1", body)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(entry.ID, "t-") {
		t.Fatalf("工具输出归档的 id 应以 t- 开头：%s", entry.ID)
	}
	if entry.Bytes != len(body) {
		t.Fatalf("记录的长度不对：%d vs %d", entry.Bytes, len(body))
	}
	got, err := archive.Body(entry.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got != body {
		t.Fatalf("原文被改动了：\n得到 %q\n期望 %q", got, body)
	}
}

// 重新打开后仍能读到（索引落盘生效）。
func TestArchivePersistsAcrossReopen(t *testing.T) {
	dir := t.TempDir()
	first, err := contextarchive.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := first.Put(contextarchive.KindDeletedMessage, "user: 你好", "m1", "", "原始内容")
	if err != nil {
		t.Fatal(err)
	}

	second, err := contextarchive.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := second.Body(entry.ID)
	if err != nil {
		t.Fatalf("重开后读不到归档：%v", err)
	}
	if got != "原始内容" {
		t.Fatalf("重开后内容不对：%q", got)
	}
}

// 检索：正则命中，且片段要带上上下文。
func TestArchiveSearchRegex(t *testing.T) {
	archive, _ := contextarchive.Open(t.TempDir())
	body := "prefix " + strings.Repeat("x", 100) + " NEEDLE " + strings.Repeat("y", 100) + " suffix"
	entry, err := archive.Put(contextarchive.KindPrunedToolOutput, "bash", "m1", "", body)
	if err != nil {
		t.Fatal(err)
	}

	matches, err := archive.Search("NEEDLE", "", 5, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		t.Fatalf("应有 1 条命中，实际 %d", len(matches))
	}
	if matches[0].ArchiveID != entry.ID {
		t.Fatalf("命中的 archive_id 不对：%s", matches[0].ArchiveID)
	}
	// 命中部分要被「」夹出来，模型一眼能看到
	if !strings.Contains(matches[0].Snippet, "「NEEDLE」") {
		t.Fatalf("片段应标出命中位置：%q", matches[0].Snippet)
	}
	// 片段长度受 context_chars 约束（前后各 50 + 命中 + 括号）
	if runes := len([]rune(matches[0].Snippet)); runes > 120 {
		t.Fatalf("片段过长（%d rune），context_chars 没生效：%q", runes, matches[0].Snippet)
	}
}

// 非法正则必须**降级为字面量匹配**，不能让会话中断。
func TestArchiveSearchInvalidRegexFallsBack(t *testing.T) {
	archive, _ := contextarchive.Open(t.TempDir())
	// 这串不是合法正则
	if _, err := archive.Put(contextarchive.KindPrunedToolOutput, "bash", "m1", "", "error: [unclosed"); err != nil {
		t.Fatal(err)
	}
	matches, err := archive.Search("[unclosed", "", 5, 50)
	if err != nil {
		t.Fatalf("非法正则不该报错（应降级为字面量）：%v", err)
	}
	if len(matches) != 1 {
		t.Fatalf("降级后应命中 1 条，实际 %d", len(matches))
	}
}

// 指定 archive_id 时只在那一条里检索。
func TestArchiveSearchScopedToID(t *testing.T) {
	archive, _ := contextarchive.Open(t.TempDir())
	first, _ := archive.Put(contextarchive.KindPrunedToolOutput, "a", "m1", "", "TOKEN here")
	second, _ := archive.Put(contextarchive.KindPrunedToolOutput, "b", "m2", "", "TOKEN there")

	all, err := archive.Search("TOKEN", "", 10, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 2 {
		t.Fatalf("应有 2 条命中，实际 %d", len(all))
	}

	scoped, err := archive.Search("TOKEN", second.ID, 10, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(scoped) != 1 || scoped[0].ArchiveID != second.ID {
		t.Fatalf("限定 id 后应只命中 %s，实际 %+v", second.ID, scoped)
	}
	_ = first
}

// max_matches 必须生效（防止检索结果反向撑爆上下文）。
func TestArchiveSearchRespectsMaxMatches(t *testing.T) {
	archive, _ := contextarchive.Open(t.TempDir())
	body := strings.Repeat("HIT ", 50)
	if _, err := archive.Put(contextarchive.KindPrunedToolOutput, "a", "m1", "", body); err != nil {
		t.Fatal(err)
	}
	matches, err := archive.Search("HIT", "", 3, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 3 {
		t.Fatalf("max_matches=3 应只返回 3 条，实际 %d", len(matches))
	}
}

// 查不存在的 id 要返回明确错误（而不是空结果，那会让模型以为"没内容"）。
func TestArchiveMissingIDErrors(t *testing.T) {
	archive, _ := contextarchive.Open(t.TempDir())
	if _, err := archive.Body("t-nope"); err == nil {
		t.Fatal("读不存在的归档应报错")
	}
	if _, err := archive.Search("x", "t-nope", 5, 50); err == nil {
		t.Fatal("在指定不存在 id 上检索应报错")
	}
}
