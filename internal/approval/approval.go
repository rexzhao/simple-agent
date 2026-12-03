// Package approval 是「等待用户确认」的通用队列。
//
// # 它解决什么问题
//
// 有些操作在执行前必须有人点头：来访的 viewer 指纹可信吗、执行端要重启
// 现在可以吗、这个工具调用允许跑吗。这类"等人确认"的共性很强：
//
//   - 谁都可以回答（执行端本地窗口、任何已连接的展示端）
//   - **第一个回答的生效**，其余人看到列表项消失即可
//   - 问题内容各不相同，但形状相同（一个标题 + 若干选项）
//
// 所以抽出一层队列：执行端往里塞 Item，各端渲染成列表，谁先点谁生效。
//
// # 与「模型提问」（ask_user_question）的区别
//
//	ask_user_question  对话流的一部分：结果要作为 tool_result 回到模型，
//	                   跟会话、消息、重放绑在一起
//	approval           **执行端级别**的审批：不属于任何会话，
//	                   执行端启动期间一直有效
//
// 两者刻意不复用同一套结构（虽然 QuestionSpec 的形状相同、界面可以复用
// 渲染组件）—— 把 ask 塞进这里会让"对话里的一问一答"和"执行端审批"
// 两套生命周期纠缠在一起。
//
// # 为什么复用 tools.QuestionSpec
//
// 界面不必为每种审批写一套渲染：ask 的提问面板已经能画"标题 + 选项"，
// 那 approval 就用同样的数据结构。这样**新加一种审批类型时，
// 展示端一行代码都不用改**（旧版本也能正确显示，只是多一个它不认识的
// Type 字符串而已）。
package approval

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"strconv"
	"sync"

	"simple-agent/internal/tools"
)

// Item 是一条等待用户确认的事项。
type Item struct {
	// ID 是这条事项的唯一标识（Add 时若为空会自动生成）。
	ID string
	// Type 说明这是什么审批（"viewerFingerprint" 等）。
	//
	// **界面不需要解析它** —— 渲染只看 Header/Detail/Questions。
	// Type 的用途是让执行端（和被授权的展示端）知道"这个决定意味着什么"，
	// 以及在协议里区分不同来源。
	Type string
	// Header 是一句话标题（"确认 viewer 指纹"）。
	Header string
	// Detail 是次要说明，可为空（指纹、参数摘要之类）。
	Detail string
	// Questions 与 ask_user_question 的结构完全相同。
	//
	// 大多数审批只有一道单选题（允许/拒绝），但用通用结构意味着：
	// 将来"何时重启"这类多选项审批不需要改任何展示端代码。
	Questions []tools.QuestionSpec
}

// Option 返回第一道题的第 index 个选项（越界返回空串）。
//
// 队列内部的 Resolve 只按 index 走，展示端也不需要关心选项文案 ——
// 这个方法是给"调用方要按选项语义判断"的场景用的。
func (i Item) Option(questionIndex, optionIndex int) string {
	if questionIndex < 0 || questionIndex >= len(i.Questions) {
		return ""
	}
	options := i.Questions[questionIndex].Options
	if optionIndex < 0 || optionIndex >= len(options) {
		return ""
	}
	return options[optionIndex].Label
}

// Decision 是一条审批的结论。
type Decision struct {
	// OptionIndex 是选中项的下标（对应 Item.Questions[questionIndex]）。
	OptionIndex int
	// QuestionIndex 是问题下标（目前都是 0；留作将来多问题的扩展）。
	QuestionIndex int
}

// Queue 是待确认队列。
//
// 实现在 [New]；零值不可用。
type Queue struct {
	mu       sync.Mutex
	entries  []*entry
	seq      int
	onChange func()
	// ready 报告"现在有没有界面能弹出确认"（nil 表示随时可以）。
	//
	// 为什么需要：执行端启动时**先装配网络层、后建窗口**，那时如果有
	// 连接进来需要确认，弹窗无处可弹。没有这个检查的话，那条连接会一直
	// 挂在队列里等一个不会出现的弹窗。
	ready func() bool
}

// entry 是队列里的一条（对外不可见）。
type entry struct {
	item Item
	// settled 标记是否已有结论（受 Queue.mu 保护）。
	settled bool
	// done 在结论产生后关闭 —— **关闭是广播**，所有等待者都会被唤醒。
	//
	// 早先这里是一个容量 1 的 channel：同 ID 登记两条连接时，
	// 只有一条能收到值，另一条永远挂着（测试抓到的真 bug）。
	done chan struct{}
	// decision 是结论内容（done 关闭后才有意义）。
	decision Decision
	// canceled 表示这条被 Remove 撤销了（而不是有人给出结论）。
	//
	// 两者都会关闭 done，但语义完全不同：撤销意味着"不用问了"，
	// 调用方应当把它当作"没发生"而不是"用户拒绝了"。
	canceled bool
}

// ErrNotReady 表示当前没有界面可以询问用户。
//
// 与"用户拒绝"必须区分：前者应该**稍后重试**，后者是明确的否定。
// 混成一个错误会让启动期的首次连接被误判成"用户拒绝"（真实踩过）。
var ErrNotReady = errors.New("界面尚未就绪，无法询问用户")

// New 创建队列。
//
// onChange 在待确认列表发生变化（增/删/结论）时调用，用来通知各端刷新；
// 可以为 nil。它**在锁外调用**，所以内部再加锁也不会死锁。
func New(onChange func()) *Queue {
	return &Queue{onChange: onChange}
}

// SetReady 设置"界面是否就绪"的检查函数（nil 表示随时可用）。
//
// 见 Queue.ready 的注释：执行端先装网络层、后建窗口，需要这个区分。
func (q *Queue) SetReady(ready func() bool) {
	q.mu.Lock()
	q.ready = ready
	q.mu.Unlock()
}

// SetOnChange 替换变化回调（nil 表示不关心）。
//
// 为什么需要单独设：队列在 main 里创建时，`host.Local` 还没建好
// （它要用这个队列），所以回调只能事后注入。
func (q *Queue) SetOnChange(onChange func()) {
	q.mu.Lock()
	q.onChange = onChange
	q.mu.Unlock()
}

// Add 登记一条待确认事项，返回 (id, 等待结果的函数)。
//
// wait 会**阻塞**到有人给出决定，或者这条被 [Queue.Remove] 撤销
// （那时 ok 为 false）。调用方通常在自己的 goroutine 里 wait。
//
// **同一 ID 可以登记多次**：它们等的是同一个决定，一次 Resolve 会
// 唤醒所有等待者。这正是"viewer 重试了一次、两条连接都在等"的场景。
//
// 注意 wait 没有超时：等用户是人类速度，不是网络速度（见包注释）。
// 需要超时由调用方自己用 select + time.After 包一层。
func (q *Queue) Add(item Item) (string, func() (Decision, bool)) {
	q.mu.Lock()
	if item.ID == "" {
		q.seq++
		item.ID = newID(q.seq)
	}
	// **ID 不能重复**：Resolve 按 ID 寻址，重了会答错人。
	// 自动生成的 ID 带随机后缀，手工传的多半是业务标识（如指纹），
	// 前者不会撞，后者撞了说明确实是同一条 —— 此时复用已有条目，
	// 让两个等待者共享同一个结论。
	for _, existing := range q.entries {
		if existing.item.ID == item.ID {
			shared := existing
			done := existing.done
			q.mu.Unlock()
			return item.ID, func() (Decision, bool) {
				<-done
				return shared.decision, !shared.canceled
			}
		}
	}
	e := &entry{item: item, done: make(chan struct{})}
	q.entries = append(q.entries, e)
	q.mu.Unlock()

	q.notify()

	id := item.ID
	return id, func() (Decision, bool) {
		// **不持锁读 e.decision/e.canceled**：<-e.done 保证通道关闭前的
		// 写入对这里是可见的（Go 内存模型的 happens-before），
		// 而且 done 只关闭一次，关闭后字段不再被修改。
		// 这里再加锁反而会与 Resolve 的 close 抢锁，没有必要。
		<-e.done
		return e.decision, !e.canceled
	}
}

// Pending 返回当前所有待确认事项（副本，调用方随便改）。
func (q *Queue) Pending() []Item {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := make([]Item, 0, len(q.entries))
	for _, e := range q.entries {
		out = append(out, e.item)
	}
	return out
}

// Find 按条件查找一条待确认事项。
//
// 典型用途：viewer 连接进来时先看"同一个指纹是不是已经在等着确认了" ——
// 是的话就不要再登记一条（否则用户会被问两遍同一个问题）。
func (q *Queue) Find(match func(Item) bool) (Item, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, e := range q.entries {
		if match(e.item) {
			return e.item, true
		}
	}
	return Item{}, false
}

// Resolve 给出结论。返回 true 表示这次调用是第一个（决定了结果）。
//
// 后来的调用返回 false，**什么也不做** —— 这就是"第一个发声的生效"。
func (q *Queue) Resolve(id string, decision Decision) bool {
	q.mu.Lock()
	var target *entry
	for _, e := range q.entries {
		if e.item.ID == id {
			target = e
			break
		}
	}
	if target == nil || target.settled {
		q.mu.Unlock()
		return false
	}
	target.settled = true
	target.decision = decision
	// 从列表移除：其他端刷新时看到列表项消失，就知道"已经被别人决定了"
	q.removeLocked(target)
	// 关闭 done = 广播给所有等待者（同 ID 可能有好几条连接在等）
	close(target.done)
	q.mu.Unlock()

	q.notify()
	return true
}

// Remove 撤销一条待确认事项（调用方退出时用）。
//
// 等待者会收到 ok=false，据此知道"这事儿不用问了"（对端已经走了）。
func (q *Queue) Remove(id string) {
	q.mu.Lock()
	var target *entry
	for _, e := range q.entries {
		if e.item.ID == id {
			target = e
			break
		}
	}
	if target == nil || target.settled {
		q.mu.Unlock()
		return
	}
	target.settled = true
	target.canceled = true
	q.removeLocked(target)
	close(target.done)
	q.mu.Unlock()

	q.notify()
}

// Ready 报告当前是否有界面可以询问用户。
func (q *Queue) Ready() bool {
	q.mu.Lock()
	ready := q.ready
	q.mu.Unlock()
	return ready == nil || ready()
}

// removeLocked 从 entries 里摘掉一条（调用方须持锁）。
func (q *Queue) removeLocked(target *entry) {
	for i, e := range q.entries {
		if e == target {
			q.entries = append(q.entries[:i], q.entries[i+1:]...)
			return
		}
	}
}

// notify 在锁外调用 onChange。
func (q *Queue) notify() {
	q.mu.Lock()
	onChange := q.onChange
	q.mu.Unlock()
	if onChange != nil {
		onChange()
	}
}

// newID 生成一个短 ID。
//
// 用随机后缀而不是纯序号：序号在进程重启后重复，而展示端可能缓存了
// 旧的列表（比如重连时对比），重复 ID 会让"这条是不是同一条"判断出错。
func newID(seq int) string {
	buf := make([]byte, 4)
	if _, err := rand.Read(buf); err != nil {
		// 随机源不可用时退回序号 —— 同进程内仍然唯一
		return "ap-" + strconv.Itoa(seq)
	}
	return "ap-" + hex.EncodeToString(buf)
}
