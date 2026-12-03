package uiapp

import (
	"github.com/egoist/mygo/ui"

	"simple-agent/internal/approval"
	"simple-agent/internal/host"
)

// 「等待用户确认」的界面部分。
//
// # 与会话提问（ask）的关系
//
//	ask（ask_user_question）  对话流的一部分：模型问，用户答，答案回到模型
//	approval                  执行端级别的审批：不属于任何会话
//
// 两者**数据结构相同**（Header + 一组问题 + 选项），所以渲染思路一致：
// 侧栏列表 → 点击展开 → 选项行。区别在于 approval 是"点击即生效"，
// 不需要再点提交（审批的语义是"批准/拒绝"，不是"编辑一份答案"）。
//
// # 为什么列表放侧栏而不是自动弹窗
//
// 审批随时可能来（别人要连进来、执行端要重启）。自动弹窗会在用户
// 打字/看内容时抢走焦点，而且一次来三条就要弹三次。改成列表之后：
// 用户看到"有 2 条待确认"，自己决定什么时候处理。
//
// # 谁能操作
//
// **任意端**：执行端本地窗口、任何已连接的展示端。第一个点下去的生效
// （队列内部保证），其余端会看到列表项消失。

// approvalItem 是一条待确认事项（界面用）。
//
// 直接用 host.ApprovalView：执行端本地和远端拿到的是同一个结构，
// 渲染代码不必分两套。
type approvalItem = host.ApprovalView

// approvalList 渲染侧栏的待确认列表（没有时整块不占空间）。
//
// 位置：会话树之后、底部用户区之前。
func (a *App) approvalList(c *ui.Context) {
	theme := c.Theme()
	items := a.host.Approvals()
	if len(items) == 0 {
		return
	}

	ui.Box(c).Height(1).FillWidth().Background(dsh.BorderL1)
	ui.Column(c).FillWidth().Gap(2).Padding(2, 0).Children(func() {
		// 标题行：条数一眼可见，用户知道"还有事没处理"
		ui.Row(c).FillWidth().Padding(2, 6).Children(func() {
			ui.Text(c, a.tr("approval.pending", len(items))).FontSize(11).
				TextColor(theme.TextMuted)
		})
		for _, item := range items {
			a.approvalRow(c, item, theme)
		}
	})
}

// approvalRow 渲染列表里的一行。
//
// 显示 Header（一句话说清是什么事）+ Detail（指纹之类）。
// **不解析 Type**：新增审批类型时这里一行都不用改（旧版本也能正确显示）。
func (a *App) approvalRow(c *ui.Context, item approvalItem, theme *ui.Theme) {
	selected := a.approvalSelected == item.ID
	row := ui.Row(c).FillWidth().Gap(8).Padding(4, 6).Radius(6).Cursor(ui.CursorPointer)
	if selected || row.Hovered() {
		row.Background(theme.SurfaceHover)
	}
	row.Children(func() {
		ui.Icon(c, iconChevronDownSVG).Size(12, 12).TextColor(theme.Accent)
		ui.Column(c).Grow(1).Gap(1).Children(func() {
			ui.Text(c, item.Header).FontSize(12).TextColor(theme.Text)
			if item.Detail != "" {
				ui.Text(c, firstLine(item.Detail)).FontSize(11).TextColor(theme.TextMuted)
			}
		})
	})
	if row.Clicked() {
		a.approvalSelected = item.ID
	}
}

// approvalDialog 渲染选中项的确认框。
//
// 只在用户点开某一条时出现 —— 这是与旧实现（有待确认就自动弹）的关键区别。
//
// 用户做出选择后清空 selected：那条会从列表消失（其他端的决定也是一样），
// 保持选中态没有意义。
func (a *App) approvalDialog(c *ui.Context) {
	if a.approvalSelected == "" {
		return
	}
	// 按 ID 找回那一条：列表可能已经变了（别人先决定了）
	var item *approvalItem
	items := a.host.Approvals()
	for i := range items {
		if items[i].ID == a.approvalSelected {
			item = &items[i]
			break
		}
	}
	if item == nil {
		// 已经被处理掉了（或对端走了）：关掉弹窗
		a.approvalSelected = ""
		return
	}

	// 目前所有审批都是"一道单选题"，选项行直接铺在弹窗里。
	// 将来若是多问题，这里可以展开成一个面板（数据结构已经支持）。
	question := ""
	var options []string
	if len(item.Questions) > 0 {
		question = item.Questions[0].Question
		options = item.Questions[0].Options
	}

	// 没有选项时给一个"知道了"：避免出现无法关闭的空弹窗。
	if len(options) == 0 {
		options = []string{a.tr("common.close")}
	}

	title := item.Header
	message := item.Detail
	if question != "" {
		if message != "" {
			message += "\n\n" + question
		} else {
			message = question
		}
	}

	var open = true
	choice := ui.AlertDialog(c, &open, title, message, options...)
	if !open {
		// 用户关掉了对话框：**不清 selected**，他还能再点同一行打开。
		// （清掉的话下次点要重新找那条，体验上没差别但状态更零碎。）
		return
	}
	if choice < 0 || choice >= len(options) {
		return
	}
	a.approvalSelected = ""
	a.resolveApproval(*item, choice)
}

// resolveApproval 把用户的选择发下去。
//
// 走 host.Submit 而不是直接调队列：**执行端本地和远端走同一条路**
// （远端是网络命令，本地是进程内命令，Host 接口把差异藏起来了）。
// 这样"第一个生效"的语义只有一处实现（队列），不会出现两边行为不一致。
func (a *App) resolveApproval(item approvalItem, optionIndex int) {
	payload, err := host.EncodePayload(host.ResolveApprovalPayload{
		ID:          item.ID,
		OptionIndex: optionIndex,
	})
	if err != nil {
		a.NotifyDisplay(a.tr("approval.failed", err.Error()))
		return
	}
	if _, err := a.host.Submit(host.Command{Kind: "resolveApproval", Payload: payload}); err != nil {
		a.NotifyDisplay(a.tr("approval.failed", err.Error()))
	}
}

// firstLine 取多行文本的第一行（列表里只显示摘要）。
func firstLine(text string) string {
	for i := 0; i < len(text); i++ {
		if text[i] == '\n' {
			return text[:i]
		}
	}
	return text
}

// SetApprovalsForTest 让界面读一份独立的审批队列（测试用）。
//
// 生产路径是 host.Approvals()（执行端读本地队列、远端读镜像）；
// 测试里没有完整的 Host，用这个注入最小实现。
func (a *App) SetApprovalsForTest(queue *approval.Queue) {
	a.host = &approvalTestHost{Host: a.host, queue: queue}
}

// approvalTestHost 把 approval.Queue 包装成 Host 的 Approvals 来源。
//
// 其余方法全部透传给真实的 Host —— 测试只想改"审批从哪来"这一件事。
type approvalTestHost struct {
	host.Host
	queue *approval.Queue
}

func (h *approvalTestHost) Approvals() []host.ApprovalView {
	items := h.queue.Pending()
	out := make([]host.ApprovalView, 0, len(items))
	for _, item := range items {
		// 复用执行端那份转换：各写一遍迟早会漂移
		out = append(out, host.ApprovalViewFromItem(item))
	}
	return out
}
