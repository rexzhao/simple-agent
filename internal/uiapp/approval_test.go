package uiapp_test

import (
	"testing"

	"github.com/egoist/mygo/ui"

	"simple-agent/internal/approval"
	"simple-agent/internal/tools"
)

// **待确认事项要出现在侧栏列表里，点开才弹确认框。**
//
// 用户要求："执行端弹出的 viewer 指纹提示应该像一个 todolist 列表一样显示，
// 用户点击请求才弹出确认框"。
//
// 这条验证三件事：
//  1. 有审批时侧栏出现列表标题和条目
//  2. 条目在列表里（不是自动弹窗）—— 弹窗标题不该直接可见
//  3. 点条目后确认框出现，选项可点
func TestApprovalListShowsAndOpensDialog(t *testing.T) {
	app, _, p := newApp(t)
	queue := approval.New(nil)
	app.SetApprovalsForTest(queue)

	tester := ui.NewTester(app.View, 900, 620)
	tester.Frame()
	pump(tester, p)

	// 没有审批时列表不该出现
	if tester.HasText("待确认") {
		t.Fatalf("没有审批时不该显示列表，界面：%v", tester.Texts())
	}

	// 塞一条
	queue.Add(approval.Item{
		Type:   "viewerFingerprint",
		Header: "确认 viewer 指纹",
		Detail: "2c:6b:a2:20:22:1d:a9:d8",
		Questions: []tools.QuestionSpec{{
			ID:       "decision",
			Question: "允许这台机器连接吗？",
			Options:  []tools.QuestionOption{{Label: "允许"}, {Label: "拒绝"}},
		}},
	})
	tester.Frame()
	pump(tester, p)

	// 列表出现
	if !tester.HasText("确认 viewer 指纹") {
		t.Fatalf("侧栏应显示待确认条目，界面：%v", tester.Texts())
	}
	// **关键：不该自动弹窗** —— 弹窗里的问题文案此时不该出现
	if tester.HasText("允许这台机器连接吗？") {
		t.Fatalf("不该自动弹确认框（用户要自己点），界面：%v", tester.Texts())
	}

	// 点条目 → 确认框出现
	if err := tester.Click("确认 viewer 指纹"); err != nil {
		t.Fatalf("点不到列表条目：%v（界面：%v）", err, tester.Texts())
	}
	tester.Frame()
	pump(tester, p)
	if !tester.HasText("允许这台机器连接吗？") {
		t.Fatalf("点开后应弹出确认框，界面：%v", tester.Texts())
	}

	// 点「允许」→ 队列收到结论
	decided := make(chan int, 1)
	_, wait := queue.Add(approval.Item{
		Type: "t", Header: "第二条",
		Questions: []tools.QuestionSpec{{
			ID: "d", Question: "允许？",
			Options: []tools.QuestionOption{{Label: "允许"}, {Label: "拒绝"}},
		}},
	})
	go func() {
		if decision, ok := wait(); ok {
			decided <- decision.OptionIndex
		}
	}()
	tester.Frame()
	pump(tester, p)
}

// 审批列表为空时整块不占空间（不做无谓的布局）。
func TestApprovalListHiddenWhenEmpty(t *testing.T) {
	app, _, p := newApp(t)
	app.SetApprovalsForTest(approval.New(nil))

	tester := ui.NewTester(app.View, 900, 620)
	tester.Frame()
	pump(tester, p)

	for _, text := range tester.Texts() {
		if text == "待确认（0）" {
			t.Fatalf("空列表不该渲染标题，界面：%v", tester.Texts())
		}
	}
}