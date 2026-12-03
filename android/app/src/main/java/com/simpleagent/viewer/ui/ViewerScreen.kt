package com.simpleagent.viewer.ui

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.gestures.awaitEachGesture
import androidx.compose.foundation.gestures.awaitFirstDown
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.automirrored.filled.Send
import androidx.compose.material.icons.filled.BugReport
import androidx.compose.material.icons.filled.Menu
import androidx.compose.material.icons.filled.Stop
import com.simpleagent.viewer.BuildConfig
import com.simpleagent.viewer.data.NetPathInfo
import com.simpleagent.viewer.ui.chat.ChatScrollController
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.DropdownMenu
import androidx.compose.material3.DropdownMenuItem
import androidx.compose.material3.ExperimentalMaterial3Api
import androidx.compose.material3.HorizontalDivider
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.ModalDrawerSheet
import androidx.compose.material3.ModalNavigationDrawer
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Scaffold
import androidx.compose.material3.SnackbarHost
import androidx.compose.material3.SnackbarHostState
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.material3.TopAppBar
import androidx.compose.material3.TopAppBarDefaults
import androidx.compose.runtime.Composable
import androidx.compose.runtime.DisposableEffect
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.SideEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableIntStateOf
import androidx.compose.runtime.mutableStateMapOf
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.rememberUpdatedState
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.input.pointer.PointerEventPass
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.PasswordVisualTransformation
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.lifecycle.compose.collectAsStateWithLifecycle
import com.simpleagent.viewer.data.ProviderChoice
import com.simpleagent.viewer.data.ExecutorChoice
import com.simpleagent.viewer.data.SessionSummary
import kotlinx.coroutines.launch
import android.net.Uri
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.result.contract.ActivityResultContracts
import androidx.compose.material.icons.filled.Add
import androidx.compose.runtime.snapshotFlow
import androidx.compose.runtime.withFrameNanos
import androidx.compose.ui.platform.LocalContext
import com.simpleagent.viewer.data.ArchivedMessage
import com.simpleagent.viewer.data.PartView

@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun ViewerScreen(viewModel: ViewerViewModel) {
    val state by viewModel.uiState.collectAsStateWithLifecycle()
    val snackbar = remember { SnackbarHostState() }
    val drawerState = androidx.compose.material3.rememberDrawerState(
        androidx.compose.material3.DrawerValue.Closed,
    )
    val scope = rememberCoroutineScope()

    LaunchedEffect(state.toast) {
        if (state.toast.isNotEmpty()) {
            snackbar.showSnackbar(state.toast)
            viewModel.consumeToast()
        }
    }

    // 回到前台时主动对一次连接状态。
    //
    // App 在后台期间 Go 侧可能已经重连成功了，但 "connection" 事件在后台
    // 被合并/丢弃，界面会一直挂着"连接已断开，正在重连…"的横幅不消失。
    // 这里不依赖事件，直接问一次 Go 侧，最稳。
    val lifecycleOwner = androidx.lifecycle.compose.LocalLifecycleOwner.current
    DisposableEffect(lifecycleOwner) {
        val observer = androidx.lifecycle.LifecycleEventObserver { _, event ->
            if (event == androidx.lifecycle.Lifecycle.Event.ON_RESUME) {
                viewModel.syncConnection()
            }
        }
        lifecycleOwner.lifecycle.addObserver(observer)
        onDispose { lifecycleOwner.lifecycle.removeObserver(observer) }
    }

    // 断线重连期间留在聊天页（显示"重连中"横幅），只有真正没连过/连接失败
    // 才回到连接页。以前一断线就直接踢回连接页，用户不得不手动重连。
    if (!state.connected && !state.reconnecting) {
        ConnectScreen(
            state = state,
            onAddr = viewModel::updateAddr,
            onToken = viewModel::updateToken,
            onConnect = viewModel::connect,
            onDisconnect = viewModel::disconnect,
            onConfirmPeer = viewModel::confirmPeer,
            onDismissPeer = viewModel::dismissPeer,
            onImportConfig = viewModel::importRelayConfig,
            onImportError = viewModel::reportImportError,
        )
        return
    }
    // 断线重连中：顶部显示一条不可关闭的横幅，内容区保持原样（可继续阅读）。
    // 必须包一层 Column：Compose 的 setContent 里只能有一个根节点。
    Column(modifier = Modifier.fillMaxSize()) {
        if (state.reconnecting) {
            ReconnectingBanner()
        }
        // **待用户确认的事项**：有才显示（空时整块不占空间）。
        //
        // 放在顶部而不是抽屉里：手机上抽屉藏得深，而"有人在等授权"
        // 是有时效的 —— 用户没看到，对面就一直连不上。
        ApprovalList(
            approvals = state.approvals,
            onOpen = viewModel::openApproval,
        )
        ModalNavigationDrawer(
        drawerState = drawerState,
        drawerContent = {
            ModalDrawerSheet(drawerContainerColor = androidx.compose.material3.MaterialTheme.colorScheme.surface) {
                // 抽屉一打开就问一次"现在走的是直连还是中转"：
                // 不做轮询（每个探测都要发一个包），用户想看的时候现问最准。
                LaunchedEffect(drawerState.isOpen) {
                    if (drawerState.isOpen) viewModel.refreshNetPath()
                }
                SessionDrawer(
                    sessions = state.sessions,
                    activeId = state.activeSessionId,
                    executors = state.executors,
                    currentHostId = state.currentHostId,
                    netPath = state.netPath,
                    onSelect = {
                        viewModel.selectSession(it)
                        scope.launch { drawerState.close() }
                    },
                    onNew = {
                        viewModel.newSession()
                        scope.launch { drawerState.close() }
                    },
                    onNewProject = { workspace ->
                        viewModel.newSession(workspace)
                        scope.launch { drawerState.close() }
                    },
                    onSwitchHost = {
                        viewModel.switchHost(it)
                        scope.launch { drawerState.close() }
                    },
                    onDisconnect = viewModel::disconnect,
                )
            }
        },
    ) {
        Scaffold(
            snackbarHost = { SnackbarHost(snackbar) },
            topBar = {
                TopAppBar(
                    colors = TopAppBarDefaults.topAppBarColors(
                        containerColor = androidx.compose.material3.MaterialTheme.colorScheme.surface,
                    ),
                    navigationIcon = {
                        IconButton(onClick = { scope.launch { drawerState.open() } }) {
                            Icon(Icons.Filled.Menu, contentDescription = "会话列表")
                        }
                    },
                    title = {
                        Column {
                            Text(
                                text = state.timeline.title.ifEmpty { "simple-agent" },
                                fontSize = 15.sp,
                                fontWeight = FontWeight.Medium,
                                maxLines = 1,
                            )
                            StatusLine(state.timeline.runtime.modelLabel, state.timeline.runtime.allowShell)
                        }
                    },
                    actions = {
                        // 调试入口（只在 Debug 构建出现）：一键新建会话并发一条消息。
                        // 手机上输入法经常把自动化的 input text 吞掉，"点一下自动发"最省事；
                        // 同时也是整条链路（App → relay → 执行端 → 模型）的最快自检。
                        if (BuildConfig.DEBUG) {
                            IconButton(onClick = viewModel::debugSend) {
                                Icon(Icons.Filled.BugReport, contentDescription = "调试：自动发一条消息")
                            }
                        }
                    },
                )
            },
            bottomBar = {
                // imePadding 加在输入卡上（而不是内容区）：键盘弹出时整条输入栏
                // 要**整体抬起**，否则输入框会被键盘盖住，用户看不到自己打什么。
                Column(modifier = Modifier.imePadding()) {
                    // 提问面板在输入卡上方：模型在等回答时，输入框仍可用（可以插话）
                    if (state.asks.isNotEmpty()) {
                        AskPanel(
                            asks = state.asks,
                            tab = state.askTab,
                            onSelectTab = viewModel::selectAskTab,
                            onToggleOption = viewModel::toggleAskOption,
                            onCustom = viewModel::setAskCustom,
                            onSubmit = viewModel::submitAsks,
                            onDismiss = viewModel::dismissAsks,
                        )
                    }
                    Composer(
                        runtime = state.timeline.runtime,
                        syncing = state.syncing,
                        onSend = viewModel::send,
                        onStop = viewModel::stop,
                        onDropQueued = viewModel::dropQueued,
                        providers = state.providers,
                        onSelectModel = viewModel::selectModel,
                        uploading = state.uploading,
                        attachments = state.pendingAttachments,
                        onAttach = viewModel::attachImage,
                        onRemoveAttachment = viewModel::removeAttachment,
                    )
                }
            },
        ) { padding ->
            TimelinePane(
                state = state,
                viewModel = viewModel,
                modifier = Modifier
                    .fillMaxSize()
                    .padding(padding),
            )
        }
        // **审批确认框**：只在用户点了列表项时出现（不自动弹）。
        //
        // 按 id 找回那一条：列表可能已经变了（别的端先回答了），
        // 那时 openId 会被 refreshApprovals 清掉，这里自然不会渲染。
        val open = state.approvals.firstOrNull { it.id == state.approvalOpenId }
        if (open != null) {
            ApprovalDialog(
                item = open,
                onResolve = { optionIndex -> viewModel.resolveApproval(open.id, optionIndex) },
                onDismiss = viewModel::closeApproval,
            )
        }
        }
    }
}

/** 断线重连中的顶部横幅（不可关闭：它表达的是当前状态，不是可忽略的提示）。 */
@Composable
private fun ReconnectingBanner() {
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .background(ViewerColors.warn.copy(alpha = 0.15f))
            .padding(horizontal = 14.dp, vertical = 7.dp),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        CircularProgressIndicator(modifier = Modifier.size(12.dp), strokeWidth = 2.dp)
        Text("连接已断开，正在重连…", fontSize = 12.sp, color = ViewerColors.warn)
    }
}

@Composable
private fun StatusLine(model: String, allowShell: Boolean) {
    val text = buildString {
        if (model.isNotEmpty()) append(model)
        if (allowShell) {
            if (isNotEmpty()) append(" · ")
            append("可执行命令")
        }
    }
    if (text.isNotEmpty()) {
        Text(text = text, fontSize = 11.sp, color = ViewerColors.muted, maxLines = 1)
    }
}

@Composable
private fun TimelinePane(state: ViewerState, viewModel: ViewerViewModel, modifier: Modifier) {
    // 列表状态按**会话**区分：换会话时必须从头开始，否则会沿用上一个会话的滚动位置
    // （表现是打开新会话停在中段，而不是末尾）。
    val listState = rememberLazyListState()
    val itemCount = state.timeline.items.size

    // 用户一拖动列表就让输入框失焦（收起键盘）。
    // 手机上读长回答时键盘一直占着半屏很碍事；这是几乎所有聊天 App 的行为。
    //
    // 为什么不用 detectDragGestures：那套在 **Main pass** 上等事件，
    // 而 LazyColumn 是子层级、会先拿到并消费掉拖拽 → 外层永远等不到，
    // onDragStart 不触发（之前"滚动正常但键盘不收起"就是这个原因）。
    // 这里在 **Initial pass**（父节点先看到）只做"检测"，不消费事件，
    // 让 LazyColumn 照常滚动。
    val focusManager = LocalFocusManager.current
    val dragDetector = Modifier.pointerInput(Unit) {
        awaitEachGesture {
            val down = awaitFirstDown(requireUnconsumed = false, pass = PointerEventPass.Initial)
            var cleared = false
            while (true) {
                val event = awaitPointerEvent(PointerEventPass.Initial)
                val change = event.changes.firstOrNull { it.id == down.id } ?: break
                if (!change.pressed) break
                // 超过触摸阈值才算"在拖动"，避免把点击链接/选中文本也当成滚动
                if (!cleared &&
                    (change.position - down.position).getDistance() > viewConfiguration.touchSlop
                ) {
                    cleared = true
                    focusManager.clearFocus()
                }
            }
        }
    }

    // **滚动位置全部交给 controller 托管**。
    //
    // 以前这里有三组 effect（跳末尾、贴底跟随、锚点补偿）各自调
    // scrollToItem，谁后执行看运气 —— 用户看到的是"内容跳了，也不知道
    // 跳到哪"。现在只有 controller 一处能动滚动位置，其余地方
    // （包括下面的加载触发）只做判断，不碰滚动。
    val scrollController = remember(listState) {
        ChatScrollController(listState, ArchiveHeaderKey, TimelineFooterKey)
    }
    // 把与 LazyColumn **逐项对应**的 key 序列喂给控制器（含顶部提示行、归档、尾部占位），
    // 下标才和 LazyColumn 一致。放在 SideEffect：组合提交后、新数据测量前执行，
    // 控制器能拿到"旧数据的布局"作基准，并让修正在同一帧生效（不闪）。
    val listKeys = remember(state.timeline.items, state.archive) {
        buildList<Any> {
            if (state.timeline.items.isNotEmpty()) add(ArchiveHeaderKey)
            state.archive.forEach { add("arch:" + it.id) }
            state.timeline.items.forEach { add(it.key) }
            add(TimelineFooterKey)
        }
    }
    SideEffect { scrollController.onKeysChanged(listKeys) }

    // 打开/切换会话时跳到末尾：用户期望看到"最新说了什么"。
    // 只在这个会话第一次有内容时做一次。
    var jumpedSession by remember { mutableStateOf("") }
    LaunchedEffect(state.activeSessionId, itemCount) {
        if (itemCount == 0) return@LaunchedEffect
        if (jumpedSession == state.activeSessionId) return@LaunchedEffect
        jumpedSession = state.activeSessionId
        scrollController.jumpToBottom()
    }
    // 时间线翻到最早之后，再往上就是**归档**（压缩之前的对话）。
    //
    // **必须等时间线翻完（!hasMoreItems）才拉**：归档排在时间线上方，
    // 提前拉会把压缩前的内容接在一个还有缺口的时间线上。以前这里只看
    // firstVisibleItemIndex == 0 —— 打开会话那一帧（还没跳到末尾）就是 0，
    // 于是一打开就拉归档。
    //
    // 监听 (在顶部, 时间线已到头) 这一对：用户停在顶部时时间线刚好翻完，
    // 也能接着触发，不必再滑一次。失败后这对值不变，不会自动重试成死循环 ——
    // 用户离开顶部再回来就是重试。
    val latestForArchive = rememberUpdatedState(state)
    LaunchedEffect(listState, state.activeSessionId) {
        snapshotFlow {
            val now = latestForArchive.value
            (listState.firstVisibleItemIndex == 0) to
                (now.timeline.items.isNotEmpty() && !now.hasMoreItems)
        }
            .collect { (atTop, timelineDone) ->
                val now = latestForArchive.value
                if (atTop && timelineDone && now.hasMoreHistory && !now.loadingOlder) {
                    viewModel.loadOlder()
                }
            }
    }
    // 滚到顶部时加载**同一段会话里更早的 items**（分页尚未加载的部分）。
    // 与上面的归档加载是两件事：归档是压缩后的旧消息，这里是同一段会话的历史。
    //
    // 这里监听的是"第一条可见项是不是 0"，并且**只在状态真的变化时**才处理。
    //
    // **不再有"加载完自动继续拉"的第二个 effect**：那个逻辑会在用户停在顶部
    // 时一页接一页地拉，一旦某次返回的内容和已有内容重复（items 不增长但
    // has_more 仍是 true），就变成无限循环 —— 真机日志里 pages 涨到 1048
    // 就是这么来的。现在的规则简单明确：
    //   - 用户滑到顶部 → 拉一页
    //   - 想再拉 → 用户必须再滑一下（离开顶部再回来）
    // 这才是"下拉加载更多"的正常交互，也天然避免了自激循环。
    val latestState = rememberUpdatedState(state)
    LaunchedEffect(listState, state.activeSessionId) {
        snapshotFlow { listState.firstVisibleItemIndex == 0 }
            .collect { atTop ->
                val now = latestState.value
                if (!atTop) return@collect
                // **请求还在飞就不再发**：这条是用户明确要求的 ——
                // fetch 期间重复触发只会堆出多个相同请求。
                if (now.loadingEarlier) return@collect
                if (!now.hasMoreItems) return@collect
                viewModel.loadEarlierItems()
            }
    }
    // 滚动位置由 scrollController 统一托管（见上面的说明），
    // 这里不再有任何锚点补偿逻辑 —— 以前那三组 effect 就是跳跃的来源。
    // 把回调提到列表外并记住：否则 items 的 lambda 每帧都是新实例，
    // 会拖累 Compose 对每个条目的重组跳过判断（滚动时尤其明显）。
    val imagePath: (String, (String) -> Unit) -> Unit = remember(viewModel) {
        { hash, ready -> viewModel.imagePath(hash, ready) }
    }
    val toggleExpanded: (String) -> Unit = remember(viewModel) { viewModel::toggleExpanded }
    val toggleExpandedFull: (String) -> Unit = remember(viewModel) { viewModel::toggleExpandedFull }
    LazyColumn(state = listState, modifier = modifier.then(dragDetector)) {
        // 顶部状态行：正在加载 / 还有更多 / 已到最早。
        //
        // **只要有内容就一直显示**：之前只在"还有更多"时才渲染，
        // 于是翻到最早那一刻整行消失——用户看不到"已经是最早的内容了"，
        // 只看到滑不动，会以为卡死。
        if (state.timeline.items.isNotEmpty()) {
            item(key = ArchiveHeaderKey) {
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .padding(vertical = 10.dp),
                    horizontalArrangement = Arrangement.Center,
                ) {
                    when {
                        state.loadingEarlier || state.loadingOlder -> {
                            Row(
                                horizontalArrangement = Arrangement.spacedBy(8.dp),
                                verticalAlignment = Alignment.CenterVertically,
                            ) {
                                CircularProgressIndicator(
                                    modifier = Modifier.size(14.dp),
                                    strokeWidth = 2.dp,
                                )
                                Text("正在加载更早的内容…", fontSize = 11.sp, color = ViewerColors.muted)
                            }
                        }
                        // 还有更多但不正在加载：给个静态提示，用户知道"往上滑还能看"
                        state.hasMoreItems || state.hasMoreHistory -> {
                            Text("↑ 继续下拉加载更早的内容", fontSize = 11.sp, color = ViewerColors.muted)
                        }
                        else -> {
                            Text("已经是最早的内容了", fontSize = 11.sp, color = ViewerColors.muted)
                        }
                    }
                }
            }
        }
        items(state.archive, key = { "arch:" + it.id }) { archived ->
            ArchivedRow(archived, onImagePath = imagePath)
        }
        items(state.timeline.items, key = { it.key }) { item ->
            // 直接渲染单个条目：不再对每个 item 复制整个 TimelineView。
            // 之前是 `Timeline(timeline.copy(items = listOf(item)))` ——
            // 每帧为每个可见条目新建一个 TimelineView 对象，Compose 的
            // 重组跳过完全失效，滚动时反复重组（真机卡顿的主因）。
            TimelineItem(
                item = item,
                expanded = state.expanded,
                expandedFull = state.expandedFull,
                onToggle = toggleExpanded,
                onToggleFull = toggleExpandedFull,
                onImagePath = imagePath,
            )
        }
        item(key = TimelineFooterKey) { Box(Modifier.size(1.dp)) }
    }
}

/** 归档里的一条消息（只读显示，样式比当前会话淡一些以示区分）。 */
@Composable
private fun ArchivedRow(
    archived: com.simpleagent.viewer.data.ArchivedMessage,
    onImagePath: (String, (String) -> Unit) -> Unit,
) {
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 12.dp, vertical = 4.dp)
            .background(ViewerColors.surfaceHigh.copy(alpha = 0.35f), RoundedCornerShape(8.dp))
            .padding(10.dp),
        verticalArrangement = Arrangement.spacedBy(6.dp),
    ) {
        Text(
            text = if (archived.role == "user") "你（历史）" else "助手（历史）",
            fontSize = 10.sp,
            color = ViewerColors.muted,
        )
        archived.parts.forEach { part ->
            when (part.kind) {
                "markdown" -> MarkdownBlocks(part.blocks)
                "code" -> CodeBlock(part.text, part.lang)
                "image" -> ZoomableImageOrPlaceholder(part, onImagePath)
                "file" -> Text("📎 ${part.name}", fontSize = 12.sp, color = ViewerColors.muted)
                else -> Text(part.text, fontSize = 13.sp, color = ViewerColors.muted)
            }
        }
        if (archived.status == "failed" && archived.reason.isNotEmpty()) {
            Text("当时失败：${archived.reason}", fontSize = 11.sp, color = ViewerColors.danger)
        }
    }
}

/** 归档里的图片（与当前会话同一套加载路径：按 hash 从执行端拉）。 */
@Composable
private fun ZoomableImageOrPlaceholder(
    part: com.simpleagent.viewer.data.PartView,
    onImagePath: (String, (String) -> Unit) -> Unit,
) {
    val hash = part.image?.blob.orEmpty()
    if (hash.isEmpty()) {
        Text("[图片]", fontSize = 12.sp, color = ViewerColors.muted)
        return
    }
    var path by remember(hash) { mutableStateOf<String?>(null) }
    remember(hash) {
        onImagePath(hash) { result -> if (result.isNotEmpty()) path = result }
        true
    }
    val current = path
    if (current != null) {
        ZoomableImage(path = current)
    } else {
        Text("正在加载图片…", fontSize = 11.sp, color = ViewerColors.muted)
    }
}

// ---- 连接页 ----

/** formatFingerprint 把 64 位十六进制分成 32 组、每 2 位加冒号。 */
private fun formatFingerprint(value: String): String {
    val clean = value.replace(":", "").replace(" ", "").lowercase()
    return clean.chunked(2).joinToString(":")
}

@Composable
private fun ConnectScreen(
    state: ViewerState,
    onAddr: (String) -> Unit,
    onToken: (String) -> Unit,
    onConnect: () -> Unit,
    onDisconnect: () -> Unit,
    onConfirmPeer: () -> Unit,
    onDismissPeer: () -> Unit,
    onImportConfig: (String) -> Unit,
    onImportError: (String) -> Unit,
) {
    val context = LocalContext.current
    // 从文件导入 relay 配置：省掉在手机上逐字输入地址/token/64 位指纹。
    //
    // 为什么用文件而不是二维码/剪贴板：relay 那边本来就有一份 relay.json
    // （执行端的 /connect 保存的），直接把它传到手机上一选就行，不需要
    // 手机有任何额外能力。
    //
    // 用 OpenDocument（而不是 GetContent）：配置文件是 .json，
    // GetContent 的 MIME 过滤在部分机型上会把它藏起来。
    val importConfig = rememberLauncherForActivityResult(
        contract = ActivityResultContracts.OpenDocument(),
    ) { uri: Uri? ->
        if (uri == null) return@rememberLauncherForActivityResult
        val text = try {
            context.contentResolver.openInputStream(uri)?.bufferedReader()?.use { it.readText() }
        } catch (e: Throwable) {
            null
        }
        if (text.isNullOrBlank()) {
            onImportError("读不了这个文件")
            return@rememberLauncherForActivityResult
        }
        onImportConfig(text)
    }
    // 指纹确认框（TOFU）：第一次连某台 relay 时弹出来，确认过的会记住。
    state.pendingPeer?.let { pending ->
        androidx.compose.material3.AlertDialog(
            onDismissRequest = onDismissPeer,
            title = {
                Text(
                    if (pending.changed) "证书指纹变了" else "信任这台 relay？",
                )
            },
            text = {
                Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
                    Text(
                        if (pending.changed) {
                            "${pending.addr} 的证书指纹和上次不一样了："
                        } else {
                            "首次连接 ${pending.addr}。它的证书指纹是："
                        },
                        fontSize = 13.sp,
                    )
                    // 指纹分组显示（每 2 位加冒号）：64 个连续十六进制字符
                    // 人眼根本对不上，与 relay 打印的格式也一致
                    Text(
                        text = formatFingerprint(pending.fingerprint),
                        fontSize = 12.sp,
                        color = ViewerColors.muted,
                    )
                    Text(
                        if (pending.changed) {
                            "可能是换了证书，也可能是有人在冒充。确认无误再继续。"
                        } else {
                            "确认这是你要连的那台机器后再继续。确认后会记住，以后不再询问。"
                        },
                        fontSize = 12.sp,
                        color = ViewerColors.muted,
                    )
                }
            },
            confirmButton = {
                androidx.compose.material3.TextButton(onClick = onConfirmPeer) {
                    Text("信任并连接")
                }
            },
            dismissButton = {
                androidx.compose.material3.TextButton(onClick = onDismissPeer) {
                    Text("取消")
                }
            },
        )
    }
    Column(
        modifier = Modifier
            .fillMaxSize()
            .background(androidx.compose.material3.MaterialTheme.colorScheme.background)
            .padding(24.dp),
        verticalArrangement = Arrangement.spacedBy(14.dp),
    ) {
        Text("simple-agent", fontSize = 24.sp, fontWeight = FontWeight.SemiBold)
        Text(
            "连接执行端：跨网直连用 --headless --tailcat --token 口令（把打印出来的 tc… 地址填到下面）；" +
                "局域网或经 relay 用 --headless --listen --relay HOST:PORT --token 口令。",
            fontSize = 13.sp,
            color = ViewerColors.muted,
        )
        OutlinedTextField(
            value = state.addr,
            onValueChange = onAddr,
            label = { Text("执行端地址（tc… 或 host:port）") },
            singleLine = true,
            modifier = Modifier.fillMaxWidth(),
        )
        OutlinedTextField(
            value = state.token,
            onValueChange = onToken,
            label = { Text("口令 token（没有就留空）") },
            singleLine = true,
            visualTransformation = PasswordVisualTransformation(),
            modifier = Modifier.fillMaxWidth(),
        )
        // **不再有"证书指纹"输入框**。
        //
        // 指纹由程序自己确认（TOFU）：首次连接时弹窗给用户看，确认后记进
        // 信任列表，之后自动严格校验。让人手抄 64 位十六进制既痛苦又容易
        // 错一位 —— 而错了的表现是"连不上"，完全看不出是输错了。
        //
        // 也不再让用户填执行端 host_id：relay 上有几台执行端时，连接后
        // 直接进选择列表，比让人记住 ID 去填更直接。
        if (state.connectError.isNotEmpty()) {
            Text(state.connectError, fontSize = 13.sp, color = ViewerColors.danger)
        }
        Row(horizontalArrangement = Arrangement.spacedBy(10.dp)) {
            androidx.compose.material3.Button(onClick = onConnect, enabled = !state.connecting) {
                if (state.connecting) {
                    CircularProgressIndicator(modifier = Modifier.size(14.dp), strokeWidth = 2.dp)
                } else {
                    Text("连接")
                }
            }
            // 从文件导入配置：手机上手输地址 + token + 64 位指纹太痛苦，
            // 直接把执行端那份 relay.json 传过来选一下就行。
            androidx.compose.material3.OutlinedButton(
                onClick = { importConfig.launch(arrayOf("*/*")) },
            ) {
                Text("导入配置")
            }
            // 兜底：连接页也要能断开。
            // 正常情况下"点连接"就会先断开再重连（bridge 层已处理），
            // 但用户可能想停在连接页改参数，这时需要一个显式的断开入口
            // （以前只有侧边抽屉里有，返回连接页后就找不到了）。
            if (state.connected) {
                androidx.compose.material3.OutlinedButton(onClick = onDisconnect) {
                    Text("断开")
                }
            }
        }
    }
}

/**
 * 抽屉顶部的连接路线行。
 *
 * 文案刻意不用"直连/DERP"这种术语堆砌，而是"打洞成功 / 经中转"——
 * 用户关心的是"快不快、要不要担心绕一圈公网"。
 *
 * **故意不显示 RTT**：这个数字来自 tailcat 的 disco ping，它内部会重试若干轮
 * （刚连上、或路径正在从 DERP 升级时），实测能报出 800ms / 3.4s 这种被放大的
 * 值 —— 而实际上界面操作是流畅的。显示一个不准的数字比不显示更糟。
 */
@Composable
private fun NetPathRow(path: NetPathInfo) {
    val (text, color) = when {
        path.link == "tailcat" && path.kind == "direct" ->
            "打洞成功 · 直连" to ViewerColors.accent
        path.link == "tailcat" && path.kind == "derp" -> {
            // 只显示像"tok"这样的区域码：自建 derper 的密钥里常常没有 RegionCode，
            // 那时 tailscale 会填一个纯数字，显示出来只是噪音。
            val region = if (path.region.any { it.isLetter() }) "（${path.region}）" else ""
            "经 DERP 中转$region" to ViewerColors.muted
        }
        path.link == "tailcat" -> "tailcat 隧道（路径未知）" to ViewerColors.muted
        path.link == "lan" -> "局域网直连" to ViewerColors.accent
        path.link == "relay" -> "经 relay 中转" to ViewerColors.muted
        path.error.isNotBlank() -> "路径未知：${path.error}" to ViewerColors.muted
        else -> return
    }
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .padding(horizontal = 20.dp, vertical = 8.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Box(
            modifier = Modifier
                .size(6.dp)
                .background(color, shape = androidx.compose.foundation.shape.CircleShape),
        )
        Text(
            text = text,
            fontSize = 12.sp,
            color = color,
            modifier = Modifier.padding(start = 8.dp),
        )
    }
}

// ---- 会话抽屉 ----

@Composable
private fun SessionDrawer(
    sessions: List<SessionSummary>,
    activeId: String,
    executors: List<ExecutorChoice>,
    currentHostId: String,
    /** 当前连接路线（直连 / 中转）；null = 还没探测出来。 */
    netPath: NetPathInfo?,
    onSelect: (String) -> Unit,
    onNew: () -> Unit,
    /** 在指定项目里新建会话（参数是 workspace 路径）。 */
    onNewProject: (String) -> Unit,
    onSwitchHost: (String) -> Unit,
    onDisconnect: () -> Unit,
) {
    Column(modifier = Modifier.fillMaxSize()) {
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .padding(horizontal = 20.dp, vertical = 16.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Text("会话", fontSize = 16.sp, fontWeight = FontWeight.SemiBold, modifier = Modifier.weight(1f))
            // 执行端在"一个会话都没有"时是空态（用户决定：不自动新建），
            // 所以这里必须有新建入口，否则手机端没法开始第一轮对话。
            TextButton(onClick = onNew) { Text("新建", fontSize = 13.sp) }
        }
        // **连接路线**：tailcat 打洞成功 vs 经 DERP 中转，体验差别很大
        // （直连几毫秒；经中转可能上百毫秒且受共享带宽限制），所以要让用户看得到。
        netPath?.let { path -> NetPathRow(path) }
        HorizontalDivider(color = ViewerColors.muted.copy(alpha = 0.2f))
        // 执行端切换：经 relay 连且有多台时才出现。
        // 一台时也显示当前是哪台（让用户知道连的是哪个 host），但不给切换按钮。
        if (executors.size > 1) {
            Text(
                text = "执行端",
                fontSize = 12.sp,
                color = ViewerColors.muted,
                modifier = Modifier.padding(start = 20.dp, top = 12.dp, bottom = 4.dp),
            )
            executors.forEach { executor ->
                val active = executor.hostId == currentHostId
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable { onSwitchHost(executor.hostId) }
                        .padding(horizontal = 20.dp, vertical = 10.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(
                        text = if (executor.name.isNotBlank()) executor.name else executor.hostId,
                        fontSize = 14.sp,
                        color = if (active) ViewerColors.accent
                        else androidx.compose.material3.MaterialTheme.colorScheme.onSurface,
                        modifier = Modifier.weight(1f),
                    )
                    if (active) {
                        Text("当前", fontSize = 11.sp, color = ViewerColors.accent)
                    }
                }
            }
            HorizontalDivider(color = ViewerColors.muted.copy(alpha = 0.2f))
        }
        if (sessions.isEmpty()) {
            Text(
                text = "还没有会话，点右上角「新建」开始。",
                fontSize = 13.sp,
                color = ViewerColors.muted,
                modifier = Modifier.padding(20.dp),
            )
        }
        // 按项目分组（与桌面侧栏一致）：项目顺序 = 会话出现的先后，
        // 会话在组内保持执行端给的顺序（用户可调整，不重排）。
        val groups = remember(sessions) {
            val order = LinkedHashMap<String, MutableList<SessionSummary>>()
            sessions.forEach { order.getOrPut(it.groupKey) { mutableListOf() }.add(it) }
            order
        }
        // 折叠状态：项目默认展开，「已归档」小节默认折叠。
        // key 加前缀区分两种分组，避免项目 id 与归档小节撞上。
        val collapsed = remember { mutableStateMapOf<String, Boolean>() }
        LazyColumn(modifier = Modifier.weight(1f)) {
            groups.forEach { (key, members) ->
                val active = members.filter { !it.archived }
                val archived = members.filter { it.archived }
                val name = members.firstOrNull()?.let {
                    it.projectName.ifEmpty { workspaceLabel(it.workspace) }
                } ?: key
                item(key = "group:$key") {
                    ProjectRow(
                        name = name,
                        expanded = collapsed["group:$key"] != true,
                        onToggle = {
                            collapsed["group:$key"] = collapsed["group:$key"] != true
                        },
                        onNewHere = onNewProject,
                        workspace = members.firstOrNull()?.workspace ?: "",
                    )
                }
                if (collapsed["group:$key"] != true) {
                    items(active, key = { it.id }) { session ->
                        SessionRow(session, session.id == activeId) { onSelect(session.id) }
                    }
                    // 已归档的会话挂在这个项目下，单独一个**默认折叠**的小节：
                    // 归档的意图就是"别占地方"，但也不能全藏掉（要能恢复）。
                    if (archived.isNotEmpty()) {
                        val archiveKey = "archive:$key"
                        item(key = archiveKey) {
                            ProjectRow(
                                name = "已归档（${archived.size}）",
                                expanded = collapsed[archiveKey] == true,
                                onToggle = { collapsed[archiveKey] = collapsed[archiveKey] != true },
                                onNewHere = null,
                                muted = true,
                            )
                        }
                        if (collapsed[archiveKey] == true) {
                            items(archived, key = { it.id }) { session ->
                                SessionRow(session, session.id == activeId, muted = true) {
                                    onSelect(session.id)
                                }
                            }
                        }
                    }
                }
            }
        }
        HorizontalDivider(color = ViewerColors.muted.copy(alpha = 0.2f))
        TextButton(
            onClick = onDisconnect,
            modifier = Modifier.padding(12.dp),
        ) { Text("断开连接") }
    }
}

// ---- 输入卡 ----

/**
 * 项目行：三角 + 项目名 + 右侧「在此项目新建会话」。
 *
 * 与桌面一致：新建按钮放在项目行里，这样新会话天然归到这个项目，
 * 不需要用户先"切过去"再新建。
 *
 * onNewHere 为 null 时不显示新建按钮（「已归档」小节用它 —— 那里不是项目）。
 */
@Composable
private fun ProjectRow(
    name: String,
    expanded: Boolean,
    onToggle: () -> Unit,
    onNewHere: ((String) -> Unit)?,
    workspace: String = "",
    muted: Boolean = false,
) {
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .clickable { onToggle() }
            .padding(horizontal = 14.dp, vertical = 8.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Text(
            text = if (expanded) "▾" else "▸",
            fontSize = 11.sp,
            color = ViewerColors.muted,
        )
        Text(
            text = name,
            fontSize = if (muted) 12.sp else 13.sp,
            fontWeight = FontWeight.SemiBold,
            color = if (muted) ViewerColors.muted else MaterialTheme.colorScheme.onSurface,
            maxLines = 1,
            modifier = Modifier
                .weight(1f)
                .padding(start = 6.dp),
        )
        if (onNewHere != null && workspace.isNotEmpty()) {
            Text(
                text = "＋",
                fontSize = 16.sp,
                color = ViewerColors.accent,
                modifier = Modifier
                    .clickable { onNewHere(workspace) }
                    .padding(horizontal = 8.dp, vertical = 2.dp),
            )
        }
    }
}

/** 会话行：标题 + （可选）workspace 路径。 */
@Composable
private fun SessionRow(
    session: SessionSummary,
    active: Boolean,
    muted: Boolean = false,
    onClick: () -> Unit,
) {
    Column(
        modifier = Modifier
            .fillMaxWidth()
            .clickable { onClick() }
            .background(
                if (active) ViewerColors.surfaceHigh else androidx.compose.ui.graphics.Color.Transparent,
            )
            .padding(start = 30.dp, end = 20.dp, top = 10.dp, bottom = 10.dp),
        verticalArrangement = Arrangement.spacedBy(3.dp),
    ) {
        Row(verticalAlignment = Alignment.CenterVertically) {
            Text(
                text = session.title.ifEmpty { session.id.take(8) },
                fontSize = 14.sp,
                fontWeight = if (active) FontWeight.Medium else FontWeight.Normal,
                color = if (muted) ViewerColors.muted else MaterialTheme.colorScheme.onSurface,
                maxLines = 2,
                modifier = Modifier.weight(1f, fill = false),
            )
            // 未读邮件徽标：别的会话发来的消息，不看这个数就不知道谁在等它。
            // 只在有未读时出现（不占位），与桌面端的侧栏行为一致。
            if (session.mailUnread > 0) {
                Spacer(Modifier.width(6.dp))
                Text(
                    text = if (session.mailUnread > 1) "✉${session.mailUnread}" else "✉",
                    fontSize = 11.sp,
                    color = ViewerColors.accent,
                )
            }
        }
        if (!muted && session.workspace.isNotEmpty()) {
            Text(session.workspace, fontSize = 11.sp, color = ViewerColors.muted, maxLines = 1)
        }
    }
}

/** workspaceLabel 取路径末级作为项目名（没有项目档案时的降级显示）。 */
private fun workspaceLabel(workspace: String): String {
    val cleaned = workspace.trimEnd('/', '\\')
    if (cleaned.isEmpty()) return "默认"
    val idx = maxOf(cleaned.lastIndexOf('/'), cleaned.lastIndexOf('\\'))
    return if (idx >= 0 && idx + 1 < cleaned.length) cleaned.substring(idx + 1) else cleaned
}

@Composable
private fun Composer(
    runtime: com.simpleagent.viewer.data.RuntimeView,
    /**
     * 正在同步：禁用发送并显示提示。
     *
     * 同步期间界面可能还是缓存内容，此时发消息等于对着旧状态说话，
     * 所以直接拦住（而不是排队）—— 排队会让用户以为已经发出去了。
     */
    syncing: Boolean,
    onSend: (String) -> Unit,
    onStop: () -> Unit,
    onDropQueued: (Int) -> Unit,
    providers: List<ProviderChoice>,
    onSelectModel: (String, String, String) -> Unit,
    uploading: Int,
    attachments: List<PendingAttachment>,
    onAttach: (ByteArray, String, String) -> Unit,
    onRemoveAttachment: (String) -> Unit,
) {
    var text by remember { mutableStateOf("") }
    val context = LocalContext.current

    // 相册选图：用系统选择器（ACTION_GET_CONTENT），不申请存储权限
    val pickImage = rememberLauncherForActivityResult(
        contract = ActivityResultContracts.GetContent(),
    ) { uri: Uri? ->
        if (uri == null) return@rememberLauncherForActivityResult
        // 读图 + 压缩要 IO，放后台；结果回主线程
        Thread {
            val loaded = Attachments.load(context, uri)
            if (loaded != null) {
                onAttach(loaded.bytes, loaded.name, loaded.mediaType)
            }
        }.start()
    }

    // 拍照：系统相机（ActivityResultContracts.TakePicturePreview 免文件权限）
    val takePhoto = rememberLauncherForActivityResult(
        contract = ActivityResultContracts.TakePicturePreview(),
    ) { bitmap: android.graphics.Bitmap? ->
        if (bitmap == null) return@rememberLauncherForActivityResult
        Thread {
            val out = java.io.ByteArrayOutputStream()
            bitmap.compress(android.graphics.Bitmap.CompressFormat.PNG, 100, out)
            onAttach(out.toByteArray(), "photo.png", "image/png")
        }.start()
    }

    Column(
        modifier = Modifier
            .fillMaxWidth()
            .background(androidx.compose.material3.MaterialTheme.colorScheme.surface)
            .padding(horizontal = 12.dp, vertical = 8.dp),
        verticalArrangement = Arrangement.spacedBy(6.dp),
    ) {
        if (runtime.queued.isNotEmpty()) {
            Text("插话队列（${runtime.queued.size}）", fontSize = 11.sp, color = ViewerColors.muted)
            runtime.queued.forEachIndexed { index, queued ->
                Row(
                    modifier = Modifier.fillMaxWidth(),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    Text(
                        text = queued,
                        fontSize = 12.sp,
                        color = ViewerColors.muted,
                        maxLines = 1,
                        modifier = Modifier.weight(1f),
                    )
                    Text(
                        text = "移除",
                        fontSize = 11.sp,
                        color = ViewerColors.accent,
                        modifier = Modifier.clickable { onDropQueued(index) },
                    )
                }
            }
        }

        // 待发附件：显示文件名 + 可移除
        if (attachments.isNotEmpty() || uploading > 0) {
            Row(horizontalArrangement = Arrangement.spacedBy(6.dp)) {
                attachments.forEach { item ->
                    Row(
                        modifier = Modifier
                            .background(ViewerColors.surfaceHigh, RoundedCornerShape(6.dp))
                            .padding(start = 8.dp, end = 4.dp, top = 3.dp, bottom = 3.dp),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text("🖼 ${item.name.take(18)}", fontSize = 11.sp, color = ViewerColors.muted)
                        Text(
                            " ✕",
                            fontSize = 11.sp,
                            color = ViewerColors.danger,
                            modifier = Modifier.clickable { onRemoveAttachment(item.hash) },
                        )
                    }
                }
                if (uploading > 0) {
                    Row(
                        modifier = Modifier
                            .background(ViewerColors.surfaceHigh, RoundedCornerShape(6.dp))
                            .padding(horizontal = 8.dp, vertical = 4.dp),
                        verticalAlignment = Alignment.CenterVertically,
                        horizontalArrangement = Arrangement.spacedBy(6.dp),
                    ) {
                        CircularProgressIndicator(modifier = Modifier.size(11.dp), strokeWidth = 2.dp)
                        Text("正在上传 $uploading 张…", fontSize = 11.sp, color = ViewerColors.muted)
                    }
                }
            }
        }

        Row(
            verticalAlignment = Alignment.Bottom,
            horizontalArrangement = Arrangement.spacedBy(4.dp),
        ) {
            // 附件菜单：相册 / 拍照
            var attachMenu by remember { mutableStateOf(false) }
            Box {
                IconButton(onClick = { attachMenu = true }, enabled = uploading == 0) {
                    Icon(
                        imageVector = Icons.Filled.Add,
                        contentDescription = "添加图片",
                        tint = if (uploading == 0) ViewerColors.muted else ViewerColors.muted.copy(alpha = 0.4f),
                    )
                }
                DropdownMenu(expanded = attachMenu, onDismissRequest = { attachMenu = false }) {
                    DropdownMenuItem(
                        text = { Text("从相册选择", fontSize = 13.sp) },
                        onClick = {
                            attachMenu = false
                            pickImage.launch("image/*")
                        },
                    )
                    DropdownMenuItem(
                        text = { Text("拍照", fontSize = 13.sp) },
                        onClick = {
                            attachMenu = false
                            takePhoto.launch(null)
                        },
                    )
                }
            }

            OutlinedTextField(
                value = text,
                onValueChange = { text = it },
                modifier = Modifier.weight(1f),
                placeholder = {
                    Text(
                        if (runtime.isIdle) "发送消息…" else "插话（会在安全点投递）…",
                        fontSize = 14.sp,
                    )
                },
                maxLines = 5,
                // 回车=发送（手机上比"去够右上角的按钮"自然得多）。
                // 插话态也走同一个键：忙时提交的本来就是 enqueue。
                keyboardOptions = KeyboardOptions(imeAction = ImeAction.Send),
                keyboardActions = KeyboardActions(
                    onSend = {
                        if (text.isNotBlank() || attachments.isNotEmpty()) {
                            onSend(text)
                            text = ""
                        }
                    },
                ),
            )
            if (runtime.isIdle) {
                IconButton(
                    enabled = !syncing,
                    onClick = {
                        if (text.isNotBlank() || attachments.isNotEmpty()) {
                            onSend(text)
                            text = ""
                        }
                    },
                ) { Icon(Icons.AutoMirrored.Filled.Send, contentDescription = "发送") }
            } else {
                IconButton(onClick = onStop) { Icon(Icons.Filled.Stop, contentDescription = "停止") }
            }
        }
        // 同步中明确提示原因：只把按钮置灰而不说话，用户会以为是卡住了
        if (syncing) {
            Text(
                text = "正在同步…",
                fontSize = 11.sp,
                color = ViewerColors.muted,
                modifier = Modifier.padding(start = 4.dp),
            )
        }
        ModelChip(runtime = runtime, providers = providers, onSelect = onSelectModel)
    }
}

@Composable
private fun ModelChip(
    runtime: com.simpleagent.viewer.data.RuntimeView,
    providers: List<ProviderChoice>,
    onSelect: (String, String, String) -> Unit,
) {
    var expanded by remember { mutableStateOf(false) }
    val label = buildString {
        append(runtime.modelLabel.ifEmpty { runtime.model })
        if (runtime.effortLabel.isNotEmpty()) append(" · ").append(runtime.effortLabel)
    }
    Box {
        Row(
            modifier = Modifier
                .clickable(enabled = runtime.isIdle) { expanded = true }
                .background(ViewerColors.surfaceHigh, RoundedCornerShape(6.dp))
                .padding(horizontal = 8.dp, vertical = 4.dp),
            horizontalArrangement = Arrangement.spacedBy(4.dp),
        ) {
            Text(label.ifEmpty { "模型" }, fontSize = 11.sp, color = ViewerColors.muted)
            Text("▾", fontSize = 11.sp, color = ViewerColors.muted)
        }
        DropdownMenu(expanded = expanded, onDismissRequest = { expanded = false }) {
            providers.forEach { provider ->
                provider.models.forEach { model ->
                    val name = provider.labels[model] ?: model
                    DropdownMenuItem(
                        text = { Text("${provider.label.ifEmpty { provider.providerId }} / $name", fontSize = 13.sp) },
                        onClick = {
                            expanded = false
                            onSelect(provider.providerId, model, runtime.effort)
                        },
                    )
                }
            }
            if (providers.isEmpty()) {
                DropdownMenuItem(text = { Text("执行端没有公布模型", fontSize = 13.sp) }, onClick = { expanded = false })
            }
        }
    }
}

/**
 * 顶部状态行的列表 key（"继续下拉加载更早的内容" / "正在加载…" / "已经是最早"）。
 *
 * 它是 LazyColumn 的第一个 item，但不是"内容"。ChatScrollController
 * 做锚点计算时必须跳过它，否则用户滑到顶部时锚点就成了它。
 */
private const val ArchiveHeaderKey = "archive-header"
private const val TimelineFooterKey = "timeline-footer"
