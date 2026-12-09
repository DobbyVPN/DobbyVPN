package com.dobby.ui

import androidx.compose.foundation.Canvas
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.ui.platform.LocalView
import androidx.compose.foundation.focusable
import androidx.compose.foundation.interaction.collectIsDraggedAsState
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.foundation.gestures.detectTapGestures
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.PaddingValues
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.WindowInsetsSides
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.IntrinsicSize
import androidx.compose.foundation.layout.fillMaxHeight
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.layout.imePadding
import androidx.compose.foundation.layout.navigationBars
import androidx.compose.foundation.layout.only
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawing
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.windowInsetsBottomHeight
import androidx.compose.foundation.layout.windowInsetsPadding
import androidx.compose.foundation.layout.wrapContentHeight
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.lazy.rememberLazyListState
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.BasicTextField
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.TextButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.runtime.snapshotFlow
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.clipToBounds
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.PathEffect
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.StrokeJoin
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.graphics.drawscope.rotate
import androidx.compose.ui.graphics.drawscope.scale
import androidx.compose.ui.graphics.vector.PathParser
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.layout.onSizeChanged
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.LiveRegionMode
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.liveRegion
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.stateDescription
import androidx.compose.ui.semantics.testTagsAsResourceId
import androidx.compose.ui.semantics.text
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.text.style.TextDecoration
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.IntOffset
import androidx.compose.ui.unit.IntRect
import androidx.compose.ui.unit.IntSize
import androidx.compose.ui.unit.LayoutDirection
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.Popup
import androidx.compose.ui.window.PopupPositionProvider
import androidx.compose.ui.window.PopupProperties
import androidx.core.view.ViewCompat
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LifecycleEventEffect
import com.dobby.presentation.shownError
import com.dobby.nativebridge.NativeVpnBridge
import com.dobby.vpn.R
import kotlinx.coroutines.flow.first

internal val Paper = Color(0xFFD9D2C9)
internal val Ink = Color(0xFF141414)
internal val Surface = Color(0xFFF6F3EE)
internal val Muted = Color(0xFF55504A)
private val Rule = Color(0xFFB9B1A6)
private val Tray = Color(0xFFCCC4B9)

private val ButtonShape = RoundedCornerShape(10.dp)
private val MaxTrayHeight = 264.dp
private val MinTrayHeight = 72.dp
private val ControlsHeight = 180.dp
private val MinLogHeight = 48.dp
// The upload line (48 dp icons and 2 dp padding above and below) takes at most half of the logs area,
// so while it is shown the area keeps twice its height and the logs keep the other half.
private val MinLogAreaWithLine = 104.dp
private val MinControlsRoom = 56.dp
private val LogRuleHeight = 1.5.dp
private val TrayGap = 8.dp

private data class ProfileScrollRequest(
    val foregroundEpoch: Int,
    val sessionId: String,
    val digest: String,
)

@Composable
internal fun DobbyApp(controller: SessionController) {
    val focus = LocalFocusManager.current
    // A field left focused would bring the keyboard back when the app returns.
    LifecycleEventEffect(Lifecycle.Event.ON_STOP) { focus.clearFocus() }
    MaterialTheme(colorScheme = lightColorScheme(primary = Ink, background = Paper)) {
        BoxWithConstraints(
            Modifier.fillMaxSize()
                .imePadding()
                // Takes focus when the field gives it up, so the keyboard does not come back.
                .focusable()
                // A tap outside the subscription field hides the keyboard; buttons and the field handle their own taps.
                .pointerInput(Unit) { detectTapGestures { focus.clearFocus() } }
                .background(Paper)
                .semantics { testTagsAsResourceId = true },
        ) {
            // Four connections when there is room; on short screens the logs keep a quarter of the height.
            // The log buttons and the version line come out of the tray's budget, so the tray gives way first,
            // down to its usual minimum. When the window is still too short (a phone in landscape, very large
            // text) the top block scrolls: the logs keep their minimum and the buttons and the version line stay
            // below (decided 09.12). On ordinary heights the block fits and nothing scrolls.
            // The footer and the part of the block above the tray are natural sizes that neither the tray nor the
            // cap changes, so this settles. The part above the tray is the block minus the tray, both in whole
            // pixels: subtracting the tray's own dp value would let its rounding move the result every frame.
            var logFooterHeight by remember { mutableStateOf(0.dp) }
            var blockPx by remember { mutableStateOf(0) }
            var trayPx by remember { mutableStateOf(0) }
            val density = LocalDensity.current
            val controlsHeight = with(density) { (blockPx - trayPx).toDp() }
            val topInset = with(density) { WindowInsets.safeDrawing.getTop(this).toDp() }
            val budget = maxHeight - logFooterHeight
            // With the keyboard open on a landscape phone there is no room for all three; the field stays visible.
            val minLogArea = if (controller.state.showsUploadLine()) MinLogAreaWithLine else MinLogHeight
            val controlsRoom = (budget - topInset - LogRuleHeight - minLogArea).coerceAtLeast(MinControlsRoom)
            val trayHeight = (budget - ControlsHeight - budget / 4).coerceIn(MinTrayHeight, MaxTrayHeight)
                .coerceAtMost((controlsRoom - controlsHeight).coerceAtLeast(MinTrayHeight))
            Column(Modifier.fillMaxSize()) {
                Column(
                    Modifier.windowInsetsPadding(WindowInsets.safeDrawing.only(WindowInsetsSides.Top + WindowInsetsSides.Horizontal))
                        .heightIn(max = controlsRoom)
                        .testTag("connection.controls")
                        .semantics { contentDescription = MainActivity.CONNECTION_CONTROLS_DESCRIPTION }
                        .verticalScroll(rememberScrollState())
                        // Measured inside the scroll, so this is the whole block, not the part on screen.
                        .onSizeChanged { blockPx = it.height }
                        .padding(start = 12.dp, end = 12.dp, top = 8.dp, bottom = 12.dp),
                    verticalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    SubscriptionField(controller)
                    if (controller.state.session.offlineAcceptedAt.isNotEmpty()) {
                        Text("Using saved profiles from " + controller.state.session.offlineAcceptedAt,
                            color = Muted, fontSize = 12.sp, modifier = Modifier.testTag("configuration.offline"))
                    }
                    if (controller.state.source.isEmpty()) {
                        Text("Enter a subscription URL to connect.", color = Muted, fontSize = 13.sp)
                    }
                    MainActions(controller)
                    PublicIPLine(controller)
                    // Measured with its gap, so the block minus this is everything above the tray.
                    Connections(controller, Modifier.onSizeChanged { trayPx = it.height }.padding(top = TrayGap).height(trayHeight))
                }
                Logs(controller, Modifier.weight(1f), onFooterHeight = { logFooterHeight = it })
            }
        }
        ErrorDialog(controller)
        ImportDialog(controller)
    }
}

@Composable
private fun ImportDialog(controller: SessionController) {
    val source = controller.state.pendingImport ?: return
    val host = runCatching { java.net.URI(source).host }.getOrNull().orEmpty()
    AlertDialog(
        onDismissRequest = { controller.cancelImport() },
        title = { Text("Replace subscription?") },
        text = { Text("$host\n\n$source\n\nThe saved subscription and the log upload address will be replaced.") },
        confirmButton = { TextButton(onClick = { controller.confirmImport() }) { Text("Replace") } },
        dismissButton = { TextButton(onClick = { controller.cancelImport() }) { Text("Cancel") } },
    )
}

@Composable
private fun SubscriptionField(controller: SessionController) {
    val state = controller.state
    val focus = LocalFocusManager.current
    val showPaste = state.source.isEmpty() && !state.loading && state.canPaste
    BasicTextField(
        value = state.source,
        onValueChange = { controller.sourceChanged(it) },
        modifier = Modifier.fillMaxWidth()
            .testTag("subscription.url")
            .semantics { contentDescription = "Connection configuration" },
        singleLine = true,
        textStyle = TextStyle(color = Ink, fontSize = 15.sp),
        keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Uri, imeAction = ImeAction.Done),
        keyboardActions = KeyboardActions(onDone = { focus.clearFocus() }),
        decorationBox = { input ->
            Row(
                Modifier.height(44.dp)
                    .clip(RoundedCornerShape(8.dp))
                    .background(Surface)
                    .border(1.5.dp, Ink, RoundedCornerShape(8.dp))
                    .padding(start = 12.dp, end = if (showPaste) 5.dp else 12.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                Box(Modifier.weight(1f)) {
                    if (state.source.isEmpty()) Text("Subscription URL", color = Muted, fontSize = 15.sp, maxLines = 1)
                    input()
                }
                if (state.loading) {
                    Text("Loading…", color = Muted, fontSize = 13.sp)
                } else if (showPaste) {
                    Box(
                        Modifier.height(34.dp)
                            .clip(RoundedCornerShape(6.dp))
                            .background(Ink)
                            .clickable(role = Role.Button) { focus.clearFocus(); controller.paste() }
                            .testTag("subscription.paste")
                            .padding(horizontal = 14.dp),
                        contentAlignment = Alignment.Center,
                    ) { Text("Paste", color = Surface, fontSize = 14.sp, fontWeight = FontWeight.SemiBold) }
                }
            }
        },
    )
}

@Composable
private fun MainActions(controller: SessionController) {
    if (controller.isProtectedFailure) {
        Row(Modifier.fillMaxWidth(), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
            MainButton(controller, Modifier.weight(1f))
            StopButton(controller, Modifier.weight(0.5f))
        }
    } else {
        MainButton(controller)
    }
}

/// One quiet line "before → with VPN" under the main button while a connection
/// attempt is live. The arrow sits in the middle; a long address (IPv6) wraps
/// inside its own half.
@Composable
private fun PublicIPLine(controller: SessionController) {
    val (before, after) = controller.publicIP ?: return
    Row(
        Modifier.fillMaxWidth().testTag("connection.ip"),
        horizontalArrangement = Arrangement.spacedBy(6.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        PublicIPValue("Before connection", before, "connection.ip.before", TextAlign.End, Modifier.weight(1f))
        Text("→", color = Muted, fontSize = 13.sp, fontFamily = FontFamily.Monospace,
            modifier = Modifier.clearAndSetSemantics {})
        PublicIPValue("With VPN", after, "connection.ip.after", TextAlign.Start, Modifier.weight(1f))
    }
}

@Composable
private fun PublicIPValue(label: String, measurement: PublicIPMeasurement, tag: String, align: TextAlign, modifier: Modifier) {
    val spoken = "$label: ${spokenPublicIP(measurement)}"
    Text(
        displayPublicIP(measurement),
        color = Muted,
        fontSize = 13.sp,
        fontFamily = FontFamily.Monospace,
        textAlign = align,
        modifier = modifier.testTag(tag).semantics { contentDescription = spoken },
    )
}

@Composable
private fun MainButton(controller: SessionController, modifier: Modifier = Modifier) {
    val title = controller.mainActionTitle
    val enabled = controller.mainActionEnabled
    val status = controller.status
    val idle = title == "Auto connect"
    val filled = enabled && idle
    val outlined = enabled || !idle
    val style = when {
        filled -> Modifier.background(Ink)
        outlined -> Modifier.border(2.dp, Ink, ButtonShape)
        else -> Modifier.border(1.5.dp, Rule, ButtonShape)
    }
    Box(
        modifier.fillMaxWidth()
            .height(60.dp)
            .clip(ButtonShape)
            .then(style)
            .clickable(enabled = enabled, role = Role.Button, onClick = controller::mainAction)
            .testTag(if (controller.isProtectedFailure) "connection.retry" else "connection.action")
            .semantics {
                contentDescription = if (controller.isProtectedFailure) "Retry VPN connection" else "VPN connection action"
                stateDescription = status
                liveRegion = LiveRegionMode.Polite
            },
        contentAlignment = Alignment.Center,
    ) {
        Text(
            title,
            color = if (filled) Surface else if (outlined) Ink else Muted,
            fontSize = 20.sp,
            fontWeight = FontWeight.SemiBold,
        )
    }
}

@Composable
private fun StopButton(controller: SessionController, modifier: Modifier = Modifier) {
    Box(
        modifier.fillMaxWidth()
            .height(60.dp)
            .clip(ButtonShape)
            .border(2.dp, Ink, ButtonShape)
            .clickable(enabled = controller.stopActionEnabled, role = Role.Button, onClick = controller::stop)
            .testTag("connection.stop")
            .semantics {
                contentDescription = "Stop VPN connection"
                stateDescription = controller.status
            },
        contentAlignment = Alignment.Center,
    ) {
        Text("Stop", color = Ink, fontSize = 18.sp, fontWeight = FontWeight.SemiBold)
    }
}

@Composable
private fun Connections(controller: SessionController, modifier: Modifier) {
    val session = controller.state.session
    val orphan = controller.orphanProfile
    // Keep the saveable position even while an empty/error placeholder replaces the list.
    val listState = rememberLazyListState()
    val dragged by listState.interactionSource.collectIsDraggedAsState()
    var foreground by remember { mutableStateOf(false) }
    var foregroundEpoch by remember { mutableStateOf(0) }
    var consumedRequest by remember { mutableStateOf<ProfileScrollRequest?>(null) }
    LifecycleEventEffect(Lifecycle.Event.ON_START) {
        foreground = true
        foregroundEpoch++
    }
    LifecycleEventEffect(Lifecycle.Event.ON_STOP) { foreground = false }

    val orphanKey = remember(session.activeDigest, orphan?.index) {
        orphan?.let { "active:${session.activeDigest}:${it.index}" }
    }
    fun eligible(status: ProfileStatus?): Boolean = when (status) {
        ProfileStatus.CONNECTING, ProfileStatus.CONNECTED, ProfileStatus.RECONNECTING -> true
        else -> false
    }
    val orphanActive = orphan != null && eligible(controller.orphanStatus())
    val activeIndex = if (orphanActive) -1 else session.profiles.indexOfFirst {
        eligible(controller.profileStatus(it.index))
    }
    val targetPosition = when {
        orphanActive -> 0
        activeIndex >= 0 -> activeIndex + if (orphan != null) 1 else 0
        else -> -1
    }
    val targetKey = remember(orphanActive, orphanKey, session.digest, session.profiles, activeIndex) {
        when {
            orphanActive -> orphanKey
            activeIndex >= 0 -> "profile:${session.digest}:${session.profiles[activeIndex].index}"
            else -> null
        }
    }
    val request = remember(foregroundEpoch, session.sessionId, session.digest) {
        ProfileScrollRequest(foregroundEpoch, session.sessionId, session.digest)
    }
    val itemCount = session.profiles.size + if (orphan != null) 1 else 0
    LaunchedEffect(foreground, request, session.profiles, orphanKey, targetKey, targetPosition, itemCount, dragged) {
        if (!foreground || targetKey == null || targetPosition < 0 || consumedRequest == request) {
            return@LaunchedEffect
        }
        if (dragged || listState.isScrollInProgress) {
            consumedRequest = request
            return@LaunchedEffect
        }
        val layout = snapshotFlow {
            if (dragged || listState.isScrollInProgress) null else listState.layoutInfo
        }.first { info ->
            info == null || info.totalItemsCount == itemCount &&
                info.viewportEndOffset > info.viewportStartOffset &&
                info.visibleItemsInfo.isNotEmpty() &&
                info.visibleItemsInfo.all { item ->
                    val profilePosition = item.index - if (orphan != null) 1 else 0
                    val expected = if (orphan != null && item.index == 0) orphanKey
                    else session.profiles.getOrNull(profilePosition)?.let {
                        "profile:${session.digest}:${it.index}"
                    }
                    expected != null && item.key == expected
                }
        }
        if (layout == null || !foreground || dragged || listState.isScrollInProgress) {
            consumedRequest = request
            return@LaunchedEffect
        }
        val shown = layout.visibleItemsInfo.firstOrNull { it.key == targetKey }
        val start = layout.viewportStartOffset + layout.beforeContentPadding
        val end = layout.viewportEndOffset - layout.afterContentPadding
        if (shown == null || shown.offset < start || shown.offset + shown.size > end) {
            listState.scrollToItem(targetPosition)
        }
        consumedRequest = request
    }
    Box(modifier.fillMaxWidth().clip(RoundedCornerShape(14.dp)).background(Tray)
        .testTag("connection.profiles")) {
        if (session.profiles.isEmpty() && orphan == null && controller.state.loadError.isNotEmpty()) {
            Column(
                Modifier.align(Alignment.Center),
                horizontalAlignment = Alignment.CenterHorizontally,
                verticalArrangement = Arrangement.spacedBy(10.dp),
            ) {
                SockIcon(holey = true, width = 40.dp)
                Text("Couldn't load the subscription", color = Ink, fontSize = 15.sp, fontWeight = FontWeight.Medium)
                Box(
                    Modifier.heightIn(min = 40.dp)
                        .clip(RoundedCornerShape(8.dp))
                        .background(Ink)
                        .clickable(role = Role.Button, onClick = controller::retryLoad)
                        .testTag("tray.retry")
                        .padding(horizontal = 22.dp),
                    contentAlignment = Alignment.Center,
                ) { Text("Retry", color = Surface, fontSize = 15.sp, fontWeight = FontWeight.SemiBold) }
            }
        } else if (session.profiles.isEmpty() && orphan == null) {
            SockIcon(
                holey = false,
                width = 40.dp,
                modifier = Modifier.align(Alignment.Center).semantics { contentDescription = "No subscription yet" },
            )
        } else {
            LazyColumn(
                Modifier.fillMaxSize(),
                state = listState,
                contentPadding = PaddingValues(8.dp),
                verticalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                if (orphan != null) item(key = orphanKey!!) { OrphanRow(controller, orphan) }
                items(session.profiles, key = { "profile:${session.digest}:${it.index}" }) {
                    ConnectionRow(controller, it, session.digest)
                }
            }
        }
    }
}

@Composable
private fun ConnectionRow(controller: SessionController, profile: ProfileData, digest: String) {
    val status = controller.profileStatus(profile.index)
    val title = controller.actionTitle(profile.index)
    ConnectionButton(
        name = profile.name,
        details = listOfNotNull(protocolName(profile.protocol), status?.label),
        status = status,
        action = if (title == "Disconnect") "Connected" else if (status == ProfileStatus.CONNECTING || title == "Stop") "Connecting…" else title,
        enabled = title != "Disconnect" && controller.canAct(profile.index),
        onClick = { controller.connectOrDisconnect(profile.index) },
        modifier = Modifier.testTag("profile.$digest.index.${profile.index}.role.action")
            .semantics { contentDescription = "Profile ${profile.index + 1} action" },
    )
}

@Composable
private fun OrphanRow(controller: SessionController, profile: ProfileData) {
    val status = controller.orphanStatus()
    ConnectionButton(
        name = profile.name,
        details = listOfNotNull(protocolName(profile.protocol), status?.label, "not in subscription"),
        status = status,
        action = if (controller.mainActionTitle == "Disconnect") "Connected" else controller.mainActionTitle,
        enabled = controller.mainActionTitle != "Disconnect" && controller.mainActionEnabled,
        onClick = controller::mainAction,
        modifier = Modifier.testTag("profile.active"),
    )
}

@Composable
private fun ConnectionButton(
    name: String,
    details: List<String>,
    status: ProfileStatus?,
    action: String,
    enabled: Boolean,
    onClick: () -> Unit,
    modifier: Modifier,
) {
    val on = status == ProfileStatus.CONNECTED || status == ProfileStatus.RECONNECTING
    Row(
        Modifier.fillMaxWidth()
            .heightIn(min = 56.dp)
            .clip(ButtonShape)
            .background(Surface)
            .border(if (on) 3.dp else 1.5.dp, Ink, ButtonShape)
            .clickable(enabled = enabled, role = Role.Button, onClick = onClick)
            .then(modifier)
            .padding(horizontal = 14.dp),
        verticalAlignment = Alignment.CenterVertically,
        horizontalArrangement = Arrangement.spacedBy(12.dp),
    ) {
        Column(Modifier.weight(1f)) {
            Text(name, color = Ink, fontSize = 17.sp, lineHeight = 20.sp, fontWeight = FontWeight.Medium, maxLines = 1, overflow = TextOverflow.Ellipsis)
            Text(
                details.joinToString(" · "),
                color = if (on) Ink else Muted,
                fontSize = 13.sp,
                lineHeight = 16.sp,
                fontWeight = if (on) FontWeight.SemiBold else FontWeight.Normal,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
        }
        Text(action, color = Ink, fontSize = 15.sp, fontWeight = FontWeight.SemiBold)
    }
}

private fun protocolName(protocol: String): String? = when (protocol) {
    "" -> null
    "OUTLINE" -> "Outline"
    "XRAY" -> "Xray"
    "TRUST_TUNNEL" -> "TrustTunnel"
    else -> protocol
}

@Composable
private fun Logs(controller: SessionController, modifier: Modifier, onFooterHeight: (Dp) -> Unit) {
    val state = controller.state
    val density = LocalDensity.current
    var menuAt by remember { mutableStateOf<IntOffset?>(null) }
    Column(modifier.fillMaxWidth().background(Surface)) {
        Box(Modifier.fillMaxWidth().height(LogRuleHeight).background(Ink))
        // The upload line may take at most half of this area, so the logs always keep room.
        BoxWithConstraints(Modifier.fillMaxWidth().weight(1f)) {
            val lineMaxHeight = maxHeight / 2
            Column(Modifier.fillMaxSize()) {
                UploadLine(controller, lineMaxHeight)
                Box(Modifier.fillMaxWidth().weight(1f)) {
                    AndroidView(
                        factory = { context ->
                            controller.createLogView(context).apply {
                                with(density) { setPadding(12.dp.roundToPx(), 6.dp.roundToPx(), 12.dp.roundToPx(), 0) }
                                onDoubleTap = { x, y -> menuAt = IntOffset(x, y) }
                                // Send over… and Upload are buttons below; TalkBack keeps only Clear here.
                                ViewCompat.addAccessibilityAction(this, "Clear") { _, _ -> controller.clearLogs(); true }
                            }
                        },
                        modifier = Modifier.fillMaxSize().clipToBounds(),
                        update = {
                            it.update(state.logs, state.clearRevision)
                            controller.restoreRetainedLogView(it)
                        },
                    )
                    menuAt?.let { position ->
                        LogsMenu(controller, position, close = { menuAt = null })
                    }
                }
            }
        }
        // The two log buttons, then the build line as the last line of the screen. Its natural height is
        // reported even when the window squeezes it, so the reported height never feeds back into the layout.
        Column(
            Modifier.fillMaxWidth()
                .wrapContentHeight(align = Alignment.Top, unbounded = true)
                .onSizeChanged { with(density) { onFooterHeight(it.height.toDp()) } },
        ) {
            LogButtons(controller)
            Text(
                NativeVpnBridge.buildLine(),
                Modifier.fillMaxWidth().padding(start = 8.dp, end = 8.dp, top = 3.dp, bottom = 6.dp).testTag("app.version"),
                color = Muted,
                fontSize = 11.sp,
                textAlign = TextAlign.Center,
            )
            Spacer(Modifier.windowInsetsBottomHeight(WindowInsets.navigationBars))
        }
    }
}

// Send over… on the left and, when the configuration allows it, Upload on the right; without
// upload, Send over… takes the whole row. While uploading only the Upload button changes.
@Composable
private fun LogButtons(controller: SessionController) {
    val state = controller.state
    Row(
        Modifier.fillMaxWidth().padding(start = 12.dp, end = 12.dp, top = 8.dp, bottom = 4.dp).height(IntrinsicSize.Min),
        horizontalArrangement = Arrangement.spacedBy(8.dp),
    ) {
        LogButton("Send over…", "Send logs over…", "logs.export", enabled = !state.exportingLogs, Modifier.weight(1f)) {
            controller.exportLogs()
        }
        if (state.session.logsUploadAvailable) {
            val uploading = state.uploadingLogs
            LogButton(
                if (uploading) "Uploading…" else "Upload",
                if (uploading) "Uploading logs" else "Upload logs",
                "logs.upload",
                enabled = !uploading,
                Modifier.weight(1f),
            ) { controller.uploadLogs() }
        }
    }
}

// Outlined, so the main VPN button stays the only filled one; disabled text is muted with a light border.
// Compose drops the description of a clickable node that merges a Text child, so the button
// replaces its child semantics: TalkBack reads the label, and the visible title stays its text.
@Composable
private fun LogButton(title: String, label: String, tag: String, enabled: Boolean, modifier: Modifier, onClick: () -> Unit) {
    Box(
        modifier.fillMaxHeight().heightIn(min = 48.dp).testTag(tag)
            .clip(ButtonShape)
            .background(Surface)
            .border(1.5.dp, if (enabled) Ink else Rule, ButtonShape)
            .clickable(enabled = enabled, role = Role.Button, onClick = onClick)
            .clearAndSetSemantics {
                contentDescription = label
                text = AnnotatedString(title)
            }
            .padding(horizontal = 6.dp, vertical = 3.dp),
        contentAlignment = Alignment.Center,
    ) {
        Text(title, color = if (enabled) Ink else Muted, fontSize = 15.sp, fontWeight = FontWeight.SemiBold, textAlign = TextAlign.Center)
    }
}

// The line above the logs: the upload number, or the upload error; nothing while an upload runs.
private fun ScreenState.showsUploadLine() =
    !uploadingLogs && (uploadedReference.isNotEmpty() || uploadError.isNotEmpty())

// After an upload, one line above the logs: "Uploaded: <number>" with copy and close icons, or the
// error with a close icon. Nothing covers the screen; the logs and the main button stay usable.
@Composable
private fun UploadLine(controller: SessionController, maxHeight: Dp) {
    val state = controller.state
    val reference = state.uploadedReference
    val view = LocalView.current
    LaunchedEffect(reference) {
        if (reference.isNotEmpty() && reference != controller.announcedUploadReference) {
            controller.announcedUploadReference = reference
            @Suppress("DEPRECATION") // TalkBack hears the number once when the line appears.
            view.announceForAccessibility("Logs uploaded $reference")
        }
    }
    if (!state.showsUploadLine()) return
    val text: String
    val tag: String
    if (reference.isNotEmpty()) {
        text = "Uploaded: $reference"
        tag = "logs.upload.success"
    } else {
        text = state.uploadError
        tag = "logs.upload.error"
    }
    // The icons keep their full size beside the text at every font size; only the text is
    // limited to the line's share and scrolls inside it.
    Row(Modifier.fillMaxWidth().padding(start = 12.dp, end = 4.dp, top = 2.dp, bottom = 2.dp), verticalAlignment = Alignment.CenterVertically) {
        Text(
            text,
            Modifier.weight(1f).heightIn(max = (maxHeight - 4.dp).coerceAtLeast(0.dp))
                .verticalScroll(rememberScrollState()).padding(vertical = 4.dp).testTag(tag),
            color = Ink,
            fontSize = 13.sp,
        )
        if (reference.isNotEmpty()) {
            ResultIcon(CopyIcon, "Copy upload number", "logs.upload.success.copy") { controller.copyUploadReference() }
            ResultIcon(CloseIcon, "Close upload result", "logs.upload.success.close") { controller.dismissUploadSuccess() }
        } else {
            ResultIcon(CloseIcon, "Close upload error", "logs.upload.error.close") { controller.dismissUploadError() }
        }
    }
}

// The mockup's stroke icons on a 24-unit grid.
private val CopyIcon = PathParser().parsePathString(
    "M10.5 8.5 H17.5 A2 2 0 0 1 19.5 10.5 V17.5 A2 2 0 0 1 17.5 19.5 H10.5 A2 2 0 0 1 8.5 17.5 V10.5 A2 2 0 0 1 10.5 8.5 Z " +
        "M15.5 8.5 V6.5 A2 2 0 0 0 13.5 4.5 H6.5 A2 2 0 0 0 4.5 6.5 V13.5 A2 2 0 0 0 6.5 15.5 H8.5",
).toPath()
private val CloseIcon = PathParser().parsePathString("M6.5 6.5 L17.5 17.5 M17.5 6.5 L6.5 17.5").toPath()

@Composable
private fun ResultIcon(icon: androidx.compose.ui.graphics.Path, label: String, tag: String, onClick: () -> Unit) {
    // The icon grows with the font, up to twice its size; the touch target stays at least 48 dp.
    val iconSize = 18.dp * LocalDensity.current.fontScale.coerceIn(1f, 2f)
    Box(
        Modifier.size(48.dp).testTag(tag)
            .clickable(role = Role.Button, onClickLabel = label, onClick = onClick)
            .semantics { contentDescription = label },
        contentAlignment = Alignment.Center,
    ) {
        Canvas(Modifier.size(iconSize)) {
            scale(size.width / 24f, pivot = Offset.Zero) {
                drawPath(icon, Ink, style = Stroke(1.9f, cap = StrokeCap.Round, join = StrokeJoin.Round))
            }
        }
    }
}

// The logs menu opens at the double-tap point as one panel in the app's button style.
// Send over… and Upload are buttons under the logs, so Clear is its only action.
@Composable
private fun LogsMenu(controller: SessionController, position: IntOffset, close: () -> Unit) {
    val shape = RoundedCornerShape(14.dp)
    val margin = with(LocalDensity.current) { 12.dp.roundToPx() }
    // A large font or a short window can make the menu taller than the window.
    val maxHeight = (LocalConfiguration.current.screenHeightDp - 24).coerceAtLeast(120).dp
    Popup(
        popupPositionProvider = remember(position, margin) { TapPositionProvider(position, margin) },
        onDismissRequest = close,
        properties = PopupProperties(focusable = true),
    ) {
        Column(
            Modifier.semantics { testTagsAsResourceId = true }
                .width(260.dp)
                .heightIn(max = maxHeight)
                .clip(shape)
                .background(Surface)
                .border(1.5.dp, Ink, shape)
                .verticalScroll(rememberScrollState()),
        ) {
            MenuRow("Clear", "logs.clear") { close(); controller.clearLogs() }
        }
    }
}

@Composable
private fun MenuRow(title: String, tag: String, enabled: Boolean = true, onClick: () -> Unit) {
    Box(
        Modifier.fillMaxWidth().heightIn(min = 48.dp).testTag(tag)
            .clickable(enabled = enabled, role = Role.Button, onClick = onClick)
            .padding(horizontal = 12.dp, vertical = 6.dp),
        contentAlignment = Alignment.Center,
    ) {
        Text(title, color = if (enabled) Ink else Muted, fontSize = 15.sp, fontWeight = FontWeight.SemiBold, textAlign = TextAlign.Center)
    }
}


// Places the menu at the tap point like a dropdown: below it when it fits, otherwise above,
// kept inside the window with a small margin.
private class TapPositionProvider(private val tap: IntOffset, private val margin: Int) : PopupPositionProvider {
    override fun calculatePosition(anchorBounds: IntRect, windowSize: IntSize, layoutDirection: LayoutDirection, popupContentSize: IntSize): IntOffset {
        val left = anchorBounds.left + tap.x
        val top = anchorBounds.top + tap.y
        val x = left.coerceAtMost(windowSize.width - popupContentSize.width - margin).coerceAtLeast(margin)
        val below = top + popupContentSize.height <= windowSize.height - margin
        val y = (if (below) top else top - popupContentSize.height).coerceAtLeast(margin)
        return IntOffset(x, y)
    }
}

internal fun displayErrorDetail(raw: String): String {
    val limit = 32_768
    if (raw.codePointCount(0, raw.length) <= limit) return raw
    return raw.substring(0, raw.offsetByCodePoints(0, limit)) + "\n[Details truncated; Copy includes the complete error.]"
}

@Composable
private fun ErrorDialog(controller: SessionController) {
    val errors = controller.errors
    LaunchedEffect(controller.rawErrors, controller.state.session.sessionId) { controller.forgetClearedErrors() }
    val detail = shownError(errors, controller.dismissedErrors) ?: return
    val loadFailed = detail == controller.state.loadError
    val noNetwork = !loadFailed && detail == controller.state.session.failure &&
        controller.state.session.failureCode == "NO_NETWORK"
    val protectedFailure = controller.isProtectedFailure
    val showStop = controller.state.session.primaryAction == "STOP" && controller.state.session.vpnActive
    val close = { controller.dismissError(detail) }
    val status = controller.status
    Dialog(onDismissRequest = close) {
        Column(
            Modifier.fillMaxWidth()
                .semantics { testTagsAsResourceId = true }
                .testTag("error.dialog")
                .semantics { stateDescription = status }
                .clip(ButtonShape)
                .background(Surface)
                .border(1.5.dp, Ink, ButtonShape)
                .padding(start = 16.dp, end = 16.dp, top = 16.dp, bottom = 12.dp),
        ) {
            Row(verticalAlignment = Alignment.CenterVertically, horizontalArrangement = Arrangement.spacedBy(10.dp)) {
                SockIcon(holey = true, width = 26.dp)
                Text(
                    when {
                        loadFailed -> "Couldn't load the subscription"
                        noNetwork -> stringResource(R.string.connection_error_no_network_title)
                        else -> "Something went wrong"
                    },
                    color = Ink,
                    fontSize = 18.sp,
                    lineHeight = 22.sp,
                    fontWeight = FontWeight.SemiBold,
                )
            }
            if (loadFailed) {
                Text(
                    "Check the link and whether another VPN is blocking it.",
                    color = Muted,
                    fontSize = 14.sp,
                    lineHeight = 20.sp,
                    modifier = Modifier.padding(top = 8.dp),
                )
            }
            if (noNetwork) {
                Text(
                    stringResource(R.string.connection_error_no_network_message),
                    color = Muted,
                    fontSize = 14.sp,
                    lineHeight = 20.sp,
                    modifier = Modifier.padding(top = 8.dp),
                )
            } else Row(
                Modifier.weight(1f, fill = false).padding(top = 10.dp)
                    .heightIn(max = 240.dp)
                    .fillMaxWidth()
                    .border(1.dp, Rule, RoundedCornerShape(6.dp))
                    .padding(horizontal = 10.dp, vertical = 8.dp),
                verticalAlignment = Alignment.CenterVertically,
                horizontalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                Text(
                    displayErrorDetail(detail),
                    color = Ink,
                    fontSize = 11.5.sp,
                    lineHeight = 16.sp,
                    fontFamily = FontFamily.Monospace,
                    modifier = Modifier.weight(1f).verticalScroll(rememberScrollState()).testTag("error.detail"),
                )
                Text(
                    "Copy",
                    color = Ink,
                    fontSize = 12.sp,
                    fontWeight = FontWeight.SemiBold,
                    textDecoration = TextDecoration.Underline,
                    modifier = Modifier.clickable(role = Role.Button) { controller.copyToClipboard(detail) },
                )
            }
            Row(Modifier.padding(top = 14.dp), horizontalArrangement = Arrangement.spacedBy(8.dp)) {
                DialogButton("Close", filled = false, modifier = Modifier.weight(1f), onClick = close)
                if (loadFailed) {
                    DialogButton(
                        "Retry",
                        filled = true,
                        modifier = Modifier.weight(1f).testTag("subscription.retry"),
                    ) { controller.retryLoad() }
                } else if (protectedFailure) {
                    DialogButton(
                        "Retry",
                        filled = true,
                        enabled = controller.retryActionEnabled,
                        modifier = Modifier.weight(1f).testTag("failure.retry"),
                    ) { controller.retry() }
                    DialogButton(
                        "Stop",
                        filled = false,
                        enabled = controller.stopActionEnabled,
                        modifier = Modifier.weight(1f).testTag("failure.stop"),
                    ) { controller.stop() }
                } else if (showStop) {
                    DialogButton(
                        "Stop",
                        filled = true,
                        enabled = controller.stopActionEnabled,
                        modifier = Modifier.weight(1f).testTag("failure.stop"),
                    ) { controller.stop() }
                }
            }
        }
    }
}

@Composable
private fun DialogButton(
    title: String,
    filled: Boolean,
    modifier: Modifier,
    enabled: Boolean = true,
    onClick: () -> Unit,
) {
    val shape = RoundedCornerShape(8.dp)
    Box(
        modifier.height(44.dp)
            .clip(shape)
            .then(if (filled) Modifier.background(Ink) else Modifier.border(1.5.dp, Ink, shape))
            .clickable(enabled = enabled, role = Role.Button, onClick = onClick),
        contentAlignment = Alignment.Center,
    ) {
        Text(title, color = if (!enabled) Muted else if (filled) Surface else Ink, fontSize = 15.sp, fontWeight = FontWeight.SemiBold)
    }
}

private val SockPath = PathParser().parsePathString(
    "M17 3 H29 Q30.5 3 30.5 4.5 V27 Q32 36 26 40 L14 46.5 Q8 49 4.8 44.5 Q2.2 39.5 7.5 36 L13 32.5 Q15.5 30.8 15.5 27.5 V4.5 Q15.5 3 17 3 Z",
).toPath()
private val HoleRays = PathParser().parsePathString(
    "M5.6 39.6 l-1.5 -0.7 M6.4 43.8 l-1.2 1.1 M9.8 45.5 l-0.3 1.6 M13.6 44.6 l1 1.3 M15.6 41.2 l1.6 0.2 M14 37.6 l1.1 -1.3 M10.2 36.6 l-0.2 -1.6 M7 37.2 l-1 -1.2",
).toPath()

@Composable
private fun SockIcon(holey: Boolean, width: Dp, modifier: Modifier = Modifier) {
    Canvas(modifier.size(width, width * 1.25f)) {
        scale(size.width / 40f, pivot = Offset.Zero) {
            if (holey) {
                drawPath(SockPath, Paper)
                drawPath(SockPath, Ink, style = Stroke(2.5f, cap = StrokeCap.Round, pathEffect = PathEffect.dashPathEffect(floatArrayOf(3.2f, 2.8f))))
                rotate(-25f, pivot = Offset(10.5f, 41f)) {
                    drawOval(Ink, topLeft = Offset(6.9f, 38.1f), size = Size(7.2f, 5.8f))
                }
                drawPath(HoleRays, Ink, style = Stroke(1.2f, cap = StrokeCap.Round))
            } else {
                drawPath(SockPath, Surface)
                drawPath(SockPath, Ink, style = Stroke(2.5f))
                drawLine(Ink, Offset(15.5f, 8.5f), Offset(30.5f, 8.5f), 2f)
                drawLine(Ink, Offset(15.5f, 12.5f), Offset(30.5f, 12.5f), 2f)
            }
        }
    }
}
