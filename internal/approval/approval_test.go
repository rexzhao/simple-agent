package approval_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"simple-agent/internal/approval"
	"simple-agent/internal/tools"
)

// allowDeny 构造一道"允许/拒绝"的题（最常见的形状）。
func allowDeny(question string) []tools.QuestionSpec {
	return []tools.QuestionSpec{{
		ID:       "decision",
		Question: question,
		Options:  []tools.QuestionOption{{Label: "允许"}, {Label: "拒绝"}},
	}}
}

// **第一个给出决定的生效，后来的什么也不做**。
//
// 这是整套机制的核心语义：任意端（执行端本地、任何已连接展示端）都能回答，
// 但结果是唯一的。晚到的人不该覆盖、也不该影响已经做出的决定。
func TestFirstResolveWins(t *testing.T) {
	queue := approval.New(nil)
	id, wait := queue.Add(approval.Item{
		Type: "test", Header: "确认", Questions: allowDeny("允许吗？"),
	})

	got := make(chan approval.Decision, 1)
	go func() {
		decision, ok := wait()
		if ok {
			got <- decision
		}
	}()

	// 等登记完成
	waitForPending(t, queue, 1)

	if !queue.Resolve(id, approval.Decision{OptionIndex: 0}) {
		t.Fatal("第一次 Resolve 应当返回 true")
	}
	// 第二个晚到的人
	if queue.Resolve(id, approval.Decision{OptionIndex: 1}) {
		t.Fatal("第二次 Resolve 必须返回 false（第一个已生效）")
	}

	select {
	case decision := <-got:
		if decision.OptionIndex != 0 {
			t.Fatalf("结论应来自第一次调用（0），实际 %d", decision.OptionIndex)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("等待者没有被唤醒")
	}
}

// 多个并发 Resolve：只有一个返回 true。
//
// 场景：执行端本地和两个 Android 同时点了按钮。
func TestConcurrentResolveOnlyOneWins(t *testing.T) {
	queue := approval.New(nil)
	id, _ := queue.Add(approval.Item{Type: "test", Questions: allowDeny("允许吗？")})
	waitForPending(t, queue, 1)

	const n = 10
	var wg sync.WaitGroup
	results := make(chan bool, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(option int) {
			defer wg.Done()
			results <- queue.Resolve(id, approval.Decision{OptionIndex: option % 2})
		}(i)
	}
	wg.Wait()
	close(results)

	wins := 0
	for ok := range results {
		if ok {
			wins++
		}
	}
	if wins != 1 {
		t.Fatalf("%d 个并发 Resolve 应只有 1 个成功，实际 %d", n, wins)
	}
}

// 给出决定后，列表里就不再有这一条 —— 展示端据此让列表项消失。
func TestResolveRemovesFromPending(t *testing.T) {
	queue := approval.New(nil)
	id, _ := queue.Add(approval.Item{Type: "test", Questions: allowDeny("允许吗？")})
	waitForPending(t, queue, 1)

	queue.Resolve(id, approval.Decision{OptionIndex: 0})

	if got := len(queue.Pending()); got != 0 {
		t.Fatalf("给出决定后不该还在列表里，实际 %d 条", got)
	}
}

// Remove 撤销一条：等待者收到 ok=false（能区分"有人决定"和"这条没意义了"）。
func TestRemoveWakesWaiterWithFalse(t *testing.T) {
	queue := approval.New(nil)
	id, wait := queue.Add(approval.Item{Type: "test", Questions: allowDeny("允许吗？")})
	waitForPending(t, queue, 1)

	done := make(chan bool, 1)
	go func() {
		_, ok := wait()
		done <- ok
	}()

	queue.Remove(id)

	select {
	case ok := <-done:
		if ok {
			t.Fatal("Remove 应当让等待者收到 ok=false")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Remove 没有唤醒等待者")
	}
	if got := len(queue.Pending()); got != 0 {
		t.Fatalf("撤销后不该还在列表里，实际 %d 条", got)
	}
}

// 同一 ID 重复登记不该产生两条（否则用户会被问两遍同一个问题）。
//
// 典型场景：viewer 等不及又拨了一次，执行端于是收到两条同指纹的待确认。
func TestAddSameIDReusesEntry(t *testing.T) {
	queue := approval.New(nil)
	const id = "viewer-fingerprint-abc"
	queue.Add(approval.Item{ID: id, Type: "test", Questions: allowDeny("允许吗？")})
	queue.Add(approval.Item{ID: id, Type: "test", Questions: allowDeny("允许吗？")})

	if got := len(queue.Pending()); got != 1 {
		t.Fatalf("同 ID 只该有一条，实际 %d 条", got)
	}
}

// 两条同 ID 的等待者在同一次 Resolve 后都该被唤醒 —— 它们等的是同一个决定。
func TestAddSameIDSharesDecision(t *testing.T) {
	queue := approval.New(nil)
	const id = "same"
	_, waitA := queue.Add(approval.Item{ID: id, Questions: allowDeny("允许吗？")})
	_, waitB := queue.Add(approval.Item{ID: id, Questions: allowDeny("允许吗？")})

	got := make(chan int, 2)
	for _, wait := range []func() (approval.Decision, bool){waitA, waitB} {
		go func(w func() (approval.Decision, bool)) {
			decision, ok := w()
			if ok {
				got <- decision.OptionIndex
			}
		}(wait)
	}
	waitForPending(t, queue, 1)
	queue.Resolve(id, approval.Decision{OptionIndex: 1})

	for i := 0; i < 2; i++ {
		select {
		case option := <-got:
			if option != 1 {
				t.Fatalf("两个等待者都应收到 1，实际 %d", option)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("有等待者没被唤醒")
		}
	}
}

// Find 用于"同一指纹是不是已经在等了"，避免重复登记。
func TestFindLocatesByPredicate(t *testing.T) {
	queue := approval.New(nil)
	queue.Add(approval.Item{ID: "a", Type: "viewerFingerprint", Detail: "fp-1"})
	queue.Add(approval.Item{ID: "b", Type: "viewerFingerprint", Detail: "fp-2"})

	found, ok := queue.Find(func(item approval.Item) bool {
		return item.Type == "viewerFingerprint" && item.Detail == "fp-2"
	})
	if !ok {
		t.Fatal("应该找到 fp-2 那一条")
	}
	if found.ID != "b" {
		t.Fatalf("找到的 ID 不对：%s", found.ID)
	}
	if _, ok := queue.Find(func(item approval.Item) bool { return item.Detail == "fp-3" }); ok {
		t.Fatal("不存在的指纹不该被找到")
	}
}

// Ready 为 false 时，调用方应当知道"现在没人能问"（而不是傻等）。
func TestReadyReflectsUIAvailability(t *testing.T) {
	queue := approval.New(nil)
	if !queue.Ready() {
		t.Fatal("没设 ready 时应当视为随时可用")
	}
	uiReady := false
	queue.SetReady(func() bool { return uiReady })
	if queue.Ready() {
		t.Fatal("ready 返回 false 时 Ready() 应为 false")
	}
	uiReady = true
	if !queue.Ready() {
		t.Fatal("ready 返回 true 时 Ready() 应为 true")
	}
}

// onChange 在增/删/决定时都会调用 —— 各端靠它刷新列表。
func TestOnChangeFiresOnMutations(t *testing.T) {
	var mu sync.Mutex
	count := 0
	queue := approval.New(func() {
		mu.Lock()
		count++
		mu.Unlock()
	})

	id, _ := queue.Add(approval.Item{Questions: allowDeny("允许吗？")})
	waitForPending(t, queue, 1)
	queue.Resolve(id, approval.Decision{OptionIndex: 0})

	mu.Lock()
	defer mu.Unlock()
	// Add 一次 + Resolve 一次 = 至少 2 次
	if count < 2 {
		t.Fatalf("onChange 至少该被调用 2 次，实际 %d", count)
	}
}

// Item.Option 是给"按语义判断选项"的调用方用的（越界返回空串）。
func TestItemOptionLookup(t *testing.T) {
	item := approval.Item{Questions: allowDeny("允许吗？")}
	if got := item.Option(0, 0); got != "允许" {
		t.Fatalf("第一个选项应为「允许」，实际 %q", got)
	}
	if got := item.Option(0, 1); got != "拒绝" {
		t.Fatalf("第二个选项应为「拒绝」，实际 %q", got)
	}
	if got := item.Option(0, 9); got != "" {
		t.Fatalf("越界应返回空串，实际 %q", got)
	}
	if got := item.Option(5, 0); got != "" {
		t.Fatalf("问题越界应返回空串，实际 %q", got)
	}
}

// 自动生成的 ID 不该重复。
func TestGeneratedIDsAreUnique(t *testing.T) {
	queue := approval.New(nil)
	seen := map[string]bool{}
	for i := 0; i < 200; i++ {
		id, _ := queue.Add(approval.Item{Questions: allowDeny("允许吗？")})
		if seen[id] {
			t.Fatalf("ID 重复：%s", id)
		}
		seen[id] = true
	}
}

// waitForPending 等列表里出现 want 条（Add 之后立刻读可能还没轮到）。
func waitForPending(t *testing.T, queue *approval.Queue, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(queue.Pending()) >= want {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("等 %d 条待确认超时（实际 %d）", want, len(queue.Pending()))
}

var _ = fmt.Sprintf
