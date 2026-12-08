// Package contextarchive 保存"被模型主动裁掉的上下文原文"。
//
// 与 store 里的 archive-NNNN.jsonl 是**两件事**，不要混淆：
//
//	store/archive-*.jsonl  日志分页用的冷数据（事件流，按 seq 切）
//	contextarchive         模型主动删除/替换的内容原文（按 archive_id 检索）
//
// 为什么单独存：删除操作必须是**无损**的（用户要求"只用追加 jsonl 记录操作、
// 重放即可"），原文留在归档里，模型可以随时 search_archive 查回来。
// 塞进事件日志会把"日志只管事实、日志不可变"这条边界弄坏。
//
// 目录布局（在会话数据目录下）：
//
//	context/archive.jsonl     一行一条归档记录（只追加，永不修改）
//	context/archive/<id>.txt  原文正文（按需读，不进内存）
package contextarchive

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Kind 说明这条归档是怎么产生的（检索结果里显示给模型看）。
type Kind string

const (
	// KindPrunedToolOutput 是被 prune_tool_output 替换掉的工具输出。
	KindPrunedToolOutput Kind = "tool_output"
	// KindDeletedMessage 是被模型删除的整条消息。
	KindDeletedMessage Kind = "message"
)

// Entry 是一条归档记录的元信息（正文在单独的文件里）。
type Entry struct {
	ID      string    `json:"id"`
	Kind    Kind      `json:"kind"`
	Created time.Time `json:"created"`
	// Label 是给人看的一行说明（例如 "bash: go test ./..."）。
	Label string `json:"label,omitempty"`
	// Bytes 是原文长度，用于在占位里告诉模型"原来有多长"。
	Bytes int `json:"bytes"`
	// MessageID / CallID 指向原始位置，便于排查。
	MessageID string `json:"message_id,omitempty"`
	CallID    string `json:"call_id,omitempty"`
}

// Archive 是一个会话的归档区。并发安全（工具跑在后台 goroutine）。
type Archive struct {
	dir string
	mu  sync.Mutex
	// entries 是按写入顺序的记录（进程内缓存，避免每次检索都重读文件）。
	entries []Entry
	loaded  bool
}

// Open 打开（或创建）dir 下的归档区。
func Open(dir string) (*Archive, error) {
	if dir == "" {
		return nil, fmt.Errorf("归档目录为空")
	}
	contextDir := filepath.Join(dir, "context")
	if err := os.MkdirAll(filepath.Join(contextDir, "archive"), 0o755); err != nil {
		return nil, fmt.Errorf("创建归档目录失败：%w", err)
	}
	return &Archive{dir: contextDir}, nil
}

// Put 归档一段原文，返回它的 archive_id。
//
// **先写正文、再写索引**：反过来的话，索引里会出现一条指向不存在文件的记录，
// 而检索时会因此报错。这里的顺序保证"索引里的 id 一定能读到正文"。
func (a *Archive) Put(kind Kind, label, messageID, callID, body string) (Entry, error) {
	if a == nil {
		return Entry{}, fmt.Errorf("归档不可用")
	}
	id, err := newID(kind)
	if err != nil {
		return Entry{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	bodyPath := filepath.Join(a.dir, "archive", id+".txt")
	if err := os.WriteFile(bodyPath, []byte(body), 0o644); err != nil {
		return Entry{}, fmt.Errorf("写归档正文失败：%w", err)
	}
	entry := Entry{
		ID: id, Kind: kind, Created: time.Now().UTC(),
		Label: truncateLabel(label), Bytes: len(body),
		MessageID: messageID, CallID: callID,
	}
	if err := a.appendLocked(entry); err != nil {
		// 索引没写成功：把正文删掉，别留孤儿文件
		_ = os.Remove(bodyPath)
		return Entry{}, err
	}
	a.entries = append(a.entries, entry)
	// **标记已加载**：否则下次 EnsureLoaded 会把同一条记录从文件里再读一遍，
	// 内存里就有两份 —— 检索会返回重复命中（真踩过：命中数翻倍）。
	a.loaded = true
	return entry, nil
}

// appendLocked 把一条记录追加进索引文件（调用方已持锁）。
func (a *Archive) appendLocked(entry Entry) error {
	line, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("编码归档记录失败：%w", err)
	}
	file, err := os.OpenFile(filepath.Join(a.dir, "archive.jsonl"),
		os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("打开归档索引失败：%w", err)
	}
	defer file.Close()
	if _, err := file.Write(append(line, '\n')); err != nil {
		return fmt.Errorf("写归档索引失败：%w", err)
	}
	return file.Sync()
}

// EnsureLoaded 读入索引（只读一次）。
func (a *Archive) EnsureLoaded() error {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.loaded {
		return nil
	}
	a.loaded = true
	file, err := os.Open(filepath.Join(a.dir, "archive.jsonl"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer file.Close()
	scanner := bufio.NewScanner(file)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var entry Entry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			// 坏行跳过：一行坏了不该让整个会话的归档都读不出来
			continue
		}
		a.entries = append(a.entries, entry)
	}
	return scanner.Err()
}

// Entries 返回全部归档记录的副本（新→旧）。
func (a *Archive) Entries() []Entry {
	if a == nil {
		return nil
	}
	if err := a.EnsureLoaded(); err != nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]Entry, len(a.entries))
	for index := range a.entries {
		out[index] = a.entries[len(a.entries)-1-index]
	}
	return out
}

// Get 按 id 取元信息。
func (a *Archive) Get(id string) (Entry, bool) {
	if a == nil {
		return Entry{}, false
	}
	if err := a.EnsureLoaded(); err != nil {
		return Entry{}, false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, entry := range a.entries {
		if entry.ID == id {
			return entry, true
		}
	}
	return Entry{}, false
}

// Body 读回原文。
func (a *Archive) Body(id string) (string, error) {
	if a == nil {
		return "", fmt.Errorf("归档不可用")
	}
	if _, ok := a.Get(id); !ok {
		return "", fmt.Errorf("没有这个归档条目：%s", id)
	}
	data, err := os.ReadFile(filepath.Join(a.dir, "archive", id+".txt"))
	if err != nil {
		return "", fmt.Errorf("读归档正文失败：%w", err)
	}
	return string(data), nil
}

// Match 是一条检索命中。
type Match struct {
	ArchiveID string
	Kind      Kind
	Label     string
	Snippet   string
	// Position 是命中位置在原文里的字节偏移（排查用）。
	Position int
}

// Search 在归档里做检索（只读，绝不把原文塞回上下文）。
//
// 语义按规格：
//   - query 先按正则编译，失败则**降级为字面量匹配**（不能因为一个写错的正则
//     让会话中断）；
//   - archiveID 非空时只查那一条；
//   - maxMatches / contextChars 由调用方钳制好再传进来。
func (a *Archive) Search(query, archiveID string, maxMatches, contextChars int) ([]Match, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("query 不能为空")
	}
	if maxMatches <= 0 {
		maxMatches = 5
	}
	if contextChars < 50 {
		contextChars = 50
	}

	matcher, err := regexp.Compile(query)
	if err != nil {
		// 降级：当成普通字面量。规格要求这里"安全降级或返回明确错误"，
		// 选降级是因为模型写给它的正则经常差一点点，报错只是浪费一轮。
		matcher = regexp.MustCompile(regexp.QuoteMeta(query))
	}

	var targets []Entry
	if archiveID != "" {
		entry, ok := a.Get(archiveID)
		if !ok {
			return nil, fmt.Errorf("没有这个归档条目：%s", archiveID)
		}
		targets = []Entry{entry}
	} else {
		targets = a.Entries()
	}

	var matches []Match
	for _, entry := range targets {
		body, err := a.Body(entry.ID)
		if err != nil {
			continue
		}
		for _, loc := range matcher.FindAllStringIndex(body, -1) {
			if len(matches) >= maxMatches {
				return matches, nil
			}
			matches = append(matches, Match{
				ArchiveID: entry.ID,
				Kind:      entry.Kind,
				Label:     entry.Label,
				Snippet:   snippet(body, loc[0], loc[1], contextChars),
				Position:  loc[0],
			})
		}
	}
	return matches, nil
}

// snippet 截取命中位置前后各 contextChars 个字符，并把命中部分用「」夹出来。
//
// 全部按 **rune** 边界处理：中文一个字 3 字节，按字节切会把字切坏，
// 返回给模型的就是乱码。
func snippet(body string, start, end, contextChars int) string {
	runes := []rune(body)
	// 字节偏移 → rune 下标
	matchFrom := len([]rune(body[:start]))
	matchTo := len([]rune(body[:end]))

	from := matchFrom - contextChars
	if from < 0 {
		from = 0
	}
	to := matchTo + contextChars
	if to > len(runes) {
		to = len(runes)
	}
	if matchFrom > len(runes) {
		matchFrom = len(runes)
	}
	if matchTo > len(runes) {
		matchTo = len(runes)
	}
	return string(runes[from:matchFrom]) + "「" + string(runes[matchFrom:matchTo]) +
		"」" + string(runes[matchTo:to])
}

func truncateLabel(label string) string {
	label = strings.ReplaceAll(strings.TrimSpace(label), "\n", " ")
	runes := []rune(label)
	if len(runes) > 80 {
		return string(runes[:80]) + "…"
	}
	return label
}

// newID 生成可读的 archive_id：前缀 + 8 位随机十六进制。
//
// 用可读前缀（t = tool output，m = message）而不是纯 UUID：模型在检索结果里
// 一眼能看出这是哪类归档，也不用抄一长串。
func newID(kind Kind) (string, error) {
	prefix := "m"
	if kind == KindPrunedToolOutput {
		prefix = "t"
	}
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("生成归档 id 失败：%w", err)
	}
	return prefix + "-" + hex.EncodeToString(buf), nil
}
