package com.simpleagent.viewer.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import com.simpleagent.viewer.data.ApprovalView
import com.simpleagent.viewer.data.options
import com.simpleagent.viewer.data.question

/**
 * 「等待用户确认」列表。
 *
 * # 为什么是列表而不是自动弹窗
 *
 * 审批随时可能来（别的设备要连进来、执行端要重启），自动弹窗会在用户
 * 看内容时抢焦点；一次来两条还要弹两次。改成列表后用户看到"有 2 条待确认"，
 * 自己决定什么时候处理。
 *
 * # 为什么不需要为新审批类型改代码
 *
 * [ApprovalView] 用的是与提问面板**完全相同**的结构（header + detail +
 * questions/options）。所以执行端将来新增一种审批时，这个文件一行都不用改 ——
 * 它从不解析 `type`。
 */
@Composable
fun ApprovalList(
    approvals: List<ApprovalView>,
    onOpen: (String) -> Unit,
    modifier: Modifier = Modifier,
) {
    if (approvals.isEmpty()) return
    Column(
        modifier = modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 6.dp),
        verticalArrangement = Arrangement.spacedBy(6.dp),
    ) {
        Text(
            text = "待确认（${approvals.size}）",
            fontSize = 11.sp,
            color = ViewerColors.muted,
        )
        approvals.forEach { item ->
            ApprovalRow(item = item, onOpen = onOpen)
        }
    }
}

@Composable
private fun ApprovalRow(item: ApprovalView, onOpen: (String) -> Unit) {
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .clip(RoundedCornerShape(8.dp))
            .background(ViewerColors.surfaceHigh)
            .clickable { onOpen(item.id) }
            .padding(horizontal = 10.dp, vertical = 8.dp),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        // 用一个小圆点表示"待处理"：不引入图标依赖
        Column(
            modifier = Modifier.size(8.dp).clip(RoundedCornerShape(4.dp))
                .background(ViewerColors.accent),
        ) {}
        Column(modifier = Modifier.fillMaxWidth(), verticalArrangement = Arrangement.spacedBy(2.dp)) {
            Text(item.header, fontSize = 13.sp, fontWeight = FontWeight.Medium)
            if (item.detail.isNotEmpty()) {
                // 详情可能多行（指纹变了时是新旧对比），列表里只显示第一行
                Text(
                    text = item.detail.lines().firstOrNull().orEmpty(),
                    fontSize = 11.sp,
                    color = ViewerColors.muted,
                )
            }
        }
    }
}

/**
 * 点开某一条后的确认框。
 *
 * 选项直接是按钮：**点一下即生效**，没有"提交"这一步 ——
 * 审批的语义是批准/拒绝，不是编辑一份答案。
 */
@Composable
fun ApprovalDialog(
    item: ApprovalView,
    onResolve: (optionIndex: Int) -> Unit,
    onDismiss: () -> Unit,
) {
    val options = item.options()
    AlertDialog(
        onDismissRequest = onDismiss,
        title = { Text(item.header) },
        text = {
            Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                if (item.detail.isNotEmpty()) {
                    Text(item.detail, fontSize = 13.sp)
                }
                val question = item.question()
                if (question.isNotEmpty()) {
                    Text(question, fontSize = 13.sp, color = ViewerColors.muted)
                }
            }
        },
        confirmButton = {
            // 第一个选项放确认位（通常是「允许」），其余作为附加按钮。
            // 这样即便将来选项变多，也能全部显示出来。
            if (options.isNotEmpty()) {
                TextButton(onClick = { onResolve(0) }) {
                    Text(options[0])
                }
            }
        },
        dismissButton = {
            Row(horizontalArrangement = Arrangement.spacedBy(4.dp)) {
                options.drop(1).forEachIndexed { index, label ->
                    TextButton(onClick = { onResolve(index + 1) }) {
                        Text(label)
                    }
                }
                // 没有任何附加选项时也要能关掉（不做决定，列表项还在）
                TextButton(onClick = onDismiss) {
                    Text("关闭")
                }
            }
        },
    )
}
