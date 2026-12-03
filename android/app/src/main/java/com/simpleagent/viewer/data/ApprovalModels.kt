package com.simpleagent.viewer.data

import kotlinx.serialization.SerialName
import kotlinx.serialization.Serializable

/**
 * 一条「等待用户确认」的事项。
 *
 * 由执行端下发（[com.simpleagent.viewer.data.CoreClient.approvals]）。
 *
 * # 为什么用 questions 而不是自定义结构
 *
 * 与 [AskView] **完全相同**的形状。好处是这里不必为每种审批写一套界面：
 * 现有的提问面板能直接渲染"标题 + 选项"。
 *
 * 将来执行端新增一种审批（比如"现在能重启吗"），**这个文件一行都不用改** ——
 * 它只看 header/detail/questions，从不解析 [type]。
 *
 * # 与会话提问的区别
 *
 *  approval 是**执行端级别**的：不属于任何会话，手机刚连上还没有会话时
 * 也可能有（比如要确认手机自己的指纹）。
 *
 *  另外审批是"点击即生效"：选一个选项就送出决定，没有"提交"这一步。
 */
@Serializable
data class ApprovalView(
    val id: String = "",
    /**
     * 审批的类型（"viewerFingerprint" 等）。
     *
     * **界面不需要解析它** —— 只用于调试和日志。渲染只看下面三个字段。
     */
    val type: String = "",
    val header: String = "",
    val detail: String = "",
    val questions: List<QuestionView> = emptyList(),
)

/** 列表项第一道题的选项文案（没有时为空）。 */
fun ApprovalView.options(): List<String> =
    questions.firstOrNull()?.options ?: emptyList()

/** 列表项第一道题的提问文案（没有时为空）。 */
fun ApprovalView.question(): String =
    questions.firstOrNull()?.question ?: ""
