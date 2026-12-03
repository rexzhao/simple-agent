package host

import (
	"simple-agent/internal/approval"
)

// Approvals 返回执行端当前所有「等待用户确认」的事项。
//
// 与 [Local.Snapshot] 的区别：那份是按会话的视图状态，这份**与会话无关**。
// viewer 刚连上、还没有任何会话时也可能有审批要处理（比如它自己的指纹
// 待确认），所以不能挂在会话上看。
func (l *Local) Approvals() []ApprovalView {
	if l.cfg.Approvals == nil {
		return nil
	}
	items := l.cfg.Approvals.Pending()
	if len(items) == 0 {
		return nil
	}
	out := make([]ApprovalView, 0, len(items))
	for _, item := range items {
		out = append(out, ApprovalViewFromItem(item))
	}
	return out
}

// resolveApproval 处理「给出确认结论」命令。
//
// 任意端（执行端本地窗口、任何已连接的展示端）都可以发这条命令，
// **第一个到达的生效** —— 队列内部保证（见 approval.Queue.Resolve）。
func (l *Local) resolveApproval(payload ResolveApprovalPayload) CmdResult {
	if l.cfg.Approvals == nil {
		return CmdResult{Error: "没有待确认队列"}
	}
	decision := approval.Decision{
		OptionIndex:   payload.OptionIndex,
		QuestionIndex: payload.QuestionIndex,
	}
	if !l.cfg.Approvals.Resolve(payload.ID, decision) {
		// 别人先到了：不是错误，但要告诉调用方"你的点击没生效"，
		// 否则界面会以为自己成功了（而实际是别人做的决定）。
		return CmdResult{Notice: l.cfg.Tr("approval.alreadyResolved")}
	}
	return CmdResult{OK: true}
}

// ApprovalViewFromItem 把队列里的事项转成下发结构。
//
// 导出是为了让测试与展示端能复用同一份转换（各写一遍迟早会漂移）。
// 转换本身很薄（字段一一对应），但仍然单独一层：以后要在下发前做
// 脱敏、截断、或者给旧版本补默认值时，改这里一处就够。
func ApprovalViewFromItem(item approval.Item) ApprovalView {
	view := ApprovalView{
		ID:     item.ID,
		Type:   item.Type,
		Header: item.Header,
		Detail: item.Detail,
	}
	if len(item.Questions) > 0 {
		view.Questions = make([]toolsQuestionView, 0, len(item.Questions))
		for _, question := range item.Questions {
			out := toolsQuestionView{
				ID:          question.ID,
				Question:    question.Question,
				Header:      question.Header,
				MultiSelect: question.MultiSelect,
			}
			if len(question.Options) > 0 {
				out.Options = make([]string, 0, len(question.Options))
				for _, option := range question.Options {
					out.Options = append(out.Options, option.Label)
				}
			}
			view.Questions = append(view.Questions, out)
		}
	}
	return view
}

// ResolveApprovalPayload 是「给出确认结论」命令的载荷。
type ResolveApprovalPayload struct {
	// ID 是哪一条审批（ApprovalView.ID）。
	ID string `json:"id"`
	// OptionIndex 是选中项的下标（选项文案在 ApprovalView.Questions 里）。
	OptionIndex int `json:"option_index"`
	// QuestionIndex 是问题下标（目前都是 0；留作多问题扩展）。
	QuestionIndex int `json:"question_index,omitempty"`
}
