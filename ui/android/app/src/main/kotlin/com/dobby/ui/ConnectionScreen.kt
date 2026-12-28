package com.dobby.ui
import android.text.format.DateFormat

import androidx.compose.foundation.Canvas
import androidx.compose.foundation.ScrollState
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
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
import androidx.compose.foundation.layout.widthIn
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
import androidx.compose.foundation.relocation.BringIntoViewRequester
import androidx.compose.foundation.relocation.bringIntoViewRequester
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.text.BasicTextField
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.TextButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.material3.lightColorScheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.CompositionLocalProvider
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.runtime.snapshotFlow
import androidx.compose.ui.Alignment
import androidx.compose.ui.focus.onFocusChanged
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.draw.clipToBounds
import androidx.compose.ui.draw.drawWithContent
import androidx.compose.ui.graphics.nativeCanvas
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.geometry.Size
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.PathEffect
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.graphics.drawscope.rotate
import androidx.compose.ui.graphics.drawscope.scale
import androidx.compose.ui.graphics.vector.PathParser
import androidx.compose.ui.input.pointer.pointerInput
import androidx.compose.ui.layout.LayoutCoordinates
import androidx.compose.ui.layout.Layout
import androidx.compose.ui.layout.boundsInRoot
import androidx.compose.ui.layout.onGloballyPositioned
import androidx.compose.ui.layout.onSizeChanged
import androidx.compose.ui.platform.LocalConfiguration
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.platform.LocalViewConfiguration
import androidx.compose.ui.platform.ViewConfiguration
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.res.stringResource
import androidx.compose.ui.semantics.LiveRegionMode
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.heading
import androidx.compose.ui.semantics.liveRegion
import androidx.compose.ui.semantics.paneTitle
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.stateDescription
import androidx.compose.ui.semantics.testTagsAsResourceId
import androidx.compose.ui.semantics.text
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.TextRange
import androidx.compose.ui.text.rememberTextMeasurer
import androidx.compose.ui.text.input.TextFieldValue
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
import androidx.compose.ui.unit.DpSize
import androidx.compose.ui.unit.offset
import androidx.compose.ui.unit.sp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import androidx.compose.ui.window.Popup
import androidx.compose.ui.window.PopupPositionProvider
import androidx.compose.ui.window.PopupProperties
import androidx.core.view.ViewCompat
import java.time.Instant
import java.util.Date
import androidx.lifecycle.Lifecycle
import androidx.lifecycle.compose.LifecycleEventEffect
import com.dobby.presentation.LogUploadPresentation
import com.dobby.presentation.scrollableLogStackHeight
import com.dobby.presentation.shownError
import com.dobby.nativebridge.NativeVpnBridge
import com.dobby.presentation.SubscriptionSourcePresentation
import com.dobby.vpn.R
import kotlinx.coroutines.flow.first

internal val Paper = Color(0xFFD9D2C9)
internal val Ink = Color(0xFF141414)
internal val Surface = Color(0xFFF6F3EE)
internal val Muted = Color(0xFF55504A)
internal val LogConnected = Color(0xFF184D33)
internal val LogWarning = Color(0xFF704509)
internal val LogError = Color(0xFF872F26)
private val Rule = Color(0xFFB9B1A6)
private val Tray = Color(0xFFCCC4B9)

private val ButtonShape = RoundedCornerShape(10.dp)
private val MaxTrayHeight = 264.dp
private val MinTrayHeight = 72.dp
private val ControlsHeight = 180.dp
private val MinControlsRoom = 56.dp
private val LogRuleHeight = 1.5.dp
private val TrayGap = 16.dp

private data class ProfileScrollRequest(
    val foregroundEpoch: Int,
    val sessionId: String,
    val digest: String,
)

@Composable
internal fun DobbyApp(controller: SessionController, controlsInsets: WindowInsets = WindowInsets.safeDrawing) {
    val focus = LocalFocusManager.current
    // A field left focused would bring the keyboard back when the app returns.
    LifecycleEventEffect(Lifecycle.Event.ON_STOP) { focus.clearFocus() }
    LifecycleEventEffect(Lifecycle.Event.ON_PAUSE) { focus.clearFocus() }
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
            val topInset = with(density) { controlsInsets.getTop(this).toDp() }
            val budget = maxHeight - logFooterHeight
            // With the keyboard open on a landscape phone there is no room for all three; the field stays visible.
            val notices = controller.state.noticeHeight(maxWidth)
            val minLogArea = if (controller.state.uploadError.isEmpty()) maxOf(NoticeHeight.MinLogHeight, notices.preferred * 2)
                else notices.preferred + NoticeHeight.MinLogHeight
            // Keep the large-text cap on the whole block, including the safe inset.
            val subscriptionRoom = controller.state.subscriptionNotice?.let { subscriptionNoticeHeight(it, maxWidth) } ?: 0.dp
            val controlsCap = minOf(maxHeight * 3 / 4, budget - LogRuleHeight - minLogArea - subscriptionRoom)
            val controlsRoom = (controlsCap - topInset).coerceAtLeast(MinControlsRoom)
            val trayHeight = (budget - ControlsHeight - budget / 4).coerceIn(MinTrayHeight, MaxTrayHeight)
                .coerceAtMost((controlsRoom - controlsHeight).coerceAtLeast(MinTrayHeight))
            // With the IME open even one action row can lose its entire viewport.
            // Only then let the whole stack scroll, keeping a bounded area for Logs.
            val fixedLogStack = topInset + MinControlsRoom + LogRuleHeight + notices.actionRow + 1.dp + logFooterHeight
            val scrollHeight = scrollableLogStackHeight(
                maxHeight.value, fixedLogStack.value, notices.minimum.value, subscriptionRoom.value,
            )?.dp
            val stackScroll = if (scrollHeight != null) rememberScrollState() else null
            val stack = if (stackScroll != null && scrollHeight != null) {
                Modifier.fillMaxSize().verticalScroll(stackScroll).height(scrollHeight)
            } else Modifier.fillMaxSize()
            val controlsScroll = rememberScrollState()
            Column(stack) {
                Column(
                    Modifier.heightIn(max = minOf(this@BoxWithConstraints.maxHeight * 3 / 4, topInset + controlsRoom))
                        .windowInsetsPadding(controlsInsets.only(WindowInsetsSides.Top + WindowInsetsSides.Horizontal))
                        .testTag("connection.controls")
                        .semantics { contentDescription = MainActivity.CONNECTION_CONTROLS_DESCRIPTION }
                        .verticalScroll(controlsScroll)
                        // Measured inside the scroll, so this is the whole block, not the part on screen.
                        .onSizeChanged { blockPx = it.height }
                        .padding(start = 12.dp, end = 12.dp, top = 8.dp, bottom = 8.dp),
                    verticalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    SubscriptionField(controller)
                    Column {
                        MainActions(controller)
                        InlineConnectionFailure(controller)
                        PublicIPLine(controller)
                        Connections(controller, trayHeight, controlsScroll, stackScroll,
                            Modifier.onSizeChanged { trayPx = it.height })
                    }
                }
                Logs(controller, Modifier.weight(1f), notices, onFooterHeight = { logFooterHeight = it })
            }
        }
        ErrorDialog(controller)
        if (controller.showAutoConnectFailure) AutoConnectFailureDialog(controller)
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
    val showRefresh = controller.canRefreshSubscription ||
        (state.refreshingSubscription && state.session.refreshOwner().ready() && state.source.isNotBlank())
    val showPaste = state.source.isEmpty() && !state.loading && state.canPaste
    var focused by remember { mutableStateOf(false) }
    var rawValue by remember { mutableStateOf(TextFieldValue(state.source, TextRange(state.source.length))) }
    if (rawValue.text != state.source) {
        rawValue = TextFieldValue(state.source, TextRange(state.source.length))
    }
    val masked = remember(state.source) { TextFieldValue(SubscriptionSourcePresentation.masked(state.source)) }
    val acceptsEdits = focused
    val savedAt = state.session.offlineAcceptedAt.takeIf {
        it.isNotEmpty() && state.session.savedProfilesVisible && state.session.configured &&
            state.session.profiles.isNotEmpty() && state.session.sourceUrl.isNotBlank()
    }
    // The badge belongs to the displayed inventory, never to an unaccepted draft.
    val editingAnotherSource = state.source.trim() != state.session.sourceUrl
    val caption = stringResource(R.string.subscription_saved_profiles)
    val captionStyle = TextStyle(color = Muted, fontSize = 11.sp, fontWeight = FontWeight.SemiBold)
    val editorStyle = TextStyle(color = Ink, fontSize = 15.sp)
    val textMeasurer = rememberTextMeasurer()
    val captionHeight = textMeasurer.measure(caption, style = captionStyle, maxLines = 1).size.height
    val editorLineHeight = textMeasurer.measure("Mg", style = editorStyle, maxLines = 1).size.height
    val outlineHeight = with(LocalDensity.current) { (editorLineHeight + captionHeight).toDp() + 4.dp }
    // The controls column already provides 8 dp above the outline. Add only
    // the clearance needed for this font scale, in either inventory state.
    val extraTop = with(LocalDensity.current) { (captionHeight / 2).toDp() - 7.dp }.coerceAtLeast(0.dp)
    SubscriptionFieldFrame(savedAt, caption, captionStyle, extraTop, editingAnotherSource) {
        BasicTextField(
            value = if (focused) rawValue else masked,
            onValueChange = { next ->
                if (acceptsEdits) {
                    val changed = next.text != rawValue.text
                    rawValue = next
                    if (changed) controller.sourceChanged(next.text)
                }
            },
            modifier = Modifier.fillMaxWidth()
                .onFocusChanged {
                    if (it.isFocused != focused) {
                        rawValue = if (it.isFocused) {
                            TextFieldValue(controller.state.source, TextRange(controller.state.source.length))
                        } else {
                            rawValue.copy(composition = null)
                        }
                        focused = it.isFocused
                    }
                }
                .testTag("subscription.url")
                .semantics { contentDescription = "Connection configuration" },
            singleLine = true,
            textStyle = editorStyle,
            keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Uri, imeAction = ImeAction.Done),
            keyboardActions = KeyboardActions(onDone = { focus.clearFocus() }),
            decorationBox = { input ->
                Row(
                    Modifier.heightIn(min = maxOf(outlineHeight, if (showRefresh) 48.dp else 44.dp))
                        .clip(RoundedCornerShape(8.dp))
                        .background(Surface)
                        .border(1.5.dp, Ink, RoundedCornerShape(8.dp))
                        .padding(start = 12.dp, end = if (showRefresh) 0.dp else if (showPaste) 5.dp else 12.dp),
                    verticalAlignment = Alignment.CenterVertically,
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    Box(Modifier.weight(1f).testTag("subscription.url.editor")) {
                        if (state.source.isEmpty()) Text("Subscription URL", color = Muted, fontSize = 15.sp, maxLines = 1)
                        input()
                    }
                    if (showRefresh) {
                        RefreshSubscriptionButton(state.refreshingSubscription) {
                            focus.clearFocus()
                            controller.refreshSubscription()
                        }
                    } else if (state.loading && !state.refreshingSubscription) {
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
}

/** Measure the badge independently so its notch never takes width from the editor. */
@Composable
private fun SubscriptionFieldFrame(
    savedAt: String?,
    caption: String,
    captionStyle: TextStyle,
    extraTop: Dp,
    editingAnotherSource: Boolean,
    field: @Composable () -> Unit,
) {
    Layout(modifier = Modifier.padding(top = extraTop).testTag("subscription.outline"), content = {
        field()
        if (savedAt != null) SavedProfilesBorderButton(savedAt, caption, captionStyle, editingAnotherSource)
    }) { children, constraints ->
        val leading = 10.dp.roundToPx()
        val editor = children[0].measure(constraints)
        val badge = children.getOrNull(1)?.measure(
            constraints.offset(horizontal = -2 * leading).copy(minWidth = 0, minHeight = 0),
        )
        layout(editor.width, editor.height) {
            editor.placeRelative(0, 0)
            if (badge != null)
                badge.placeRelative(leading, -(badge.height / 2), zIndex = 1f)
        }
    }
}

@Composable
private fun SavedProfilesBorderButton(
    savedAt: String,
    caption: String,
    captionStyle: TextStyle,
    editingAnotherSource: Boolean,
) {
    val title = stringResource(if (editingAnotherSource) R.string.displayed_profiles_last_updated else R.string.subscription_last_updated)
    var showDetails by remember { mutableStateOf(false) }
    val viewConfiguration = LocalViewConfiguration.current
    // This border caption sits beside the editor. Expanding its target into
    // the field makes the two controls overlap for touch and accessibility.
    val captionConfiguration = remember(viewConfiguration) {
        object : ViewConfiguration by viewConfiguration {
            override val minimumTouchTargetSize = DpSize.Zero
        }
    }
    CompositionLocalProvider(LocalViewConfiguration provides captionConfiguration) {
        Text(
            caption,
            style = captionStyle,
            maxLines = 1,
            modifier = Modifier.clip(RoundedCornerShape(3.dp))
                .background(Surface)
                .clickable(role = Role.Button, onClickLabel = title) {
                    showDetails = true
                }
                .testTag("configuration.offline")
                .semantics { liveRegion = LiveRegionMode.Polite }
                .padding(horizontal = 5.dp),
        )
    }
    if (showDetails) {
        val context = LocalContext.current
        val date = remember(savedAt) { runCatching { Date.from(Instant.parse(savedAt)) }.getOrNull() }
        val value = if (date == null) {
            stringResource(R.string.subscription_last_updated_unavailable)
        } else {
            stringResource(R.string.subscription_last_updated_value,
                DateFormat.getDateFormat(context).format(date), DateFormat.getTimeFormat(context).format(date))
        }
        AlertDialog(
            onDismissRequest = { showDetails = false },
            title = { Text(title) },
            text = { Text(value, modifier = Modifier.testTag("subscription.last-updated")) },
            confirmButton = {
                TextButton(onClick = { showDetails = false }) { Text(stringResource(android.R.string.ok)) }
            },
        )
    }
}

@Composable
private fun MainActions(controller: SessionController) {
    if (controller.isProtectedFailure || controller.state.session.hasUnacknowledgedTerminalFailure) {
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
    val (before, after) = controller.publicIP ?: run {
        Spacer(Modifier.height(TrayGap))
        return
    }
    Row(
        Modifier.fillMaxWidth().padding(top = 2.25.dp, bottom = 2.5.dp).testTag("connection.ip"),
        horizontalArrangement = Arrangement.spacedBy(6.dp, Alignment.CenterHorizontally),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Text("IP", color = Muted, fontSize = 13.sp, lineHeight = 16.sp, fontWeight = FontWeight.SemiBold,
            modifier = Modifier.clearAndSetSemantics {})
        PublicIPValue("Before connection", before, "connection.ip.before", TextAlign.End, Modifier.weight(1f, fill = false))
        Text("→", color = Muted, fontSize = 13.sp, lineHeight = 16.sp, fontFamily = FontFamily.Monospace,
            modifier = Modifier.clearAndSetSemantics {})
        PublicIPValue("With VPN", after, "connection.ip.after", TextAlign.Start, Modifier.weight(1f, fill = false))
    }
}

@Composable
private fun PublicIPValue(label: String, measurement: PublicIPMeasurement, tag: String, align: TextAlign, modifier: Modifier) {
    val spoken = "$label: ${spokenPublicIP(measurement)}"
    Text(
        displayPublicIP(measurement),
        color = Muted,
        fontSize = 13.sp, lineHeight = 16.sp,
        fontFamily = FontFamily.Monospace,
        textAlign = align,
        modifier = modifier.testTag(tag).semantics { contentDescription = spoken },
    )
}

@Composable
private fun MainButton(controller: SessionController, modifier: Modifier = Modifier) {
    val focus = LocalFocusManager.current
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
            .clickable(enabled = enabled, role = Role.Button) { focus.clearFocus(); controller.mainAction() }
            .testTag(if (controller.isProtectedFailure) "connection.retry" else "connection.action")
            .semantics {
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
    val focus = LocalFocusManager.current
    Box(
        modifier.fillMaxWidth()
            .height(60.dp)
            .clip(ButtonShape)
            .border(2.dp, Ink, ButtonShape)
            .clickable(enabled = controller.stopActionEnabled, role = Role.Button) { focus.clearFocus(); controller.stop() }
            .testTag("connection.stop")
            .semantics {
                stateDescription = controller.status
            },
        contentAlignment = Alignment.Center,
    ) {
        Text("Stop", color = Ink, fontSize = 18.sp, fontWeight = FontWeight.SemiBold)
    }
}

@Composable
private fun Connections(
    controller: SessionController, trayHeight: Dp, controlsScroll: ScrollState,
    stackScroll: ScrollState?, modifier: Modifier,
) {
    val session = controller.state.session
    val orphan = controller.orphanProfile
    // Keep the saveable position even while an empty/error placeholder replaces the list.
    val listState = rememberLazyListState()
    val dragged by listState.interactionSource.collectIsDraggedAsState()
    val controlsDragged by controlsScroll.interactionSource.collectIsDraggedAsState()
    val stackDragged = stackScroll?.interactionSource?.collectIsDraggedAsState()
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
    val activeRequester = remember(targetKey) { BringIntoViewRequester() }
    var activeRow by remember(targetKey) { mutableStateOf<LayoutCoordinates?>(null) }
    val activeRowModifier = Modifier.bringIntoViewRequester(activeRequester)
        .onGloballyPositioned { activeRow = it }
    LaunchedEffect(foreground, request, session.profiles, orphanKey, targetKey, targetPosition,
        itemCount, dragged, controlsDragged, stackDragged?.value,
    ) {
        fun scrolling() = dragged || controlsDragged || stackDragged?.value == true ||
            listState.isScrollInProgress || controlsScroll.isScrollInProgress || stackScroll?.isScrollInProgress == true
        if (!foreground || targetKey == null || targetPosition < 0 || consumedRequest == request) {
            return@LaunchedEffect
        }
        if (scrolling()) {
            consumedRequest = request
            return@LaunchedEffect
        }
        val layout = snapshotFlow {
            if (scrolling()) null else listState.layoutInfo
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
        if (layout == null || !foreground || scrolling()) {
            consumedRequest = request
            return@LaunchedEffect
        }
        val shown = layout.visibleItemsInfo.firstOrNull { it.key == targetKey }
        val start = layout.viewportStartOffset + layout.beforeContentPadding
        val end = layout.viewportEndOffset - layout.afterContentPadding
        if (shown == null || shown.offset < start || shown.offset + shown.size > end) {
            listState.scrollToItem(targetPosition)
        }
        // The list may already show the whole row while the controls viewport clips it.
        val (row, interrupted) = snapshotFlow { activeRow?.takeIf { it.isAttached } to scrolling() }
            .first { (placed, scrolling) -> placed != null || scrolling }
        if (!interrupted && foreground && !scrolling() && row?.isAttached == true &&
            row.boundsInRoot().height < row.size.height - 0.5f
        ) {
            activeRequester.bringIntoView()
        }
        consumedRequest = request
    }
    val tray = modifier.fillMaxWidth().clip(RoundedCornerShape(14.dp)).background(Tray)
        .testTag("connection.profiles")
    if (session.profiles.isEmpty() && orphan == null && controller.state.loadError.isNotEmpty()) {
        FailedSubscriptionTray(trayHeight, controller.state.loadError, tray,
            onRetry = (controller::retryLoad).takeIf {
                runCatching { java.net.URI(controller.state.source.trim()) }.getOrNull()
                    .let { it?.scheme?.lowercase() == "https" && !it.host.isNullOrEmpty() }
            })
        return
    }
    Box(tray.height(trayHeight)) {
        if (session.profiles.isEmpty() && orphan == null) {
            SockIcon(
                holey = false,
                width = 40.dp,
                modifier = Modifier.align(Alignment.Center).semantics { contentDescription = "No subscription yet" },
            )
        } else {
            LazyColumn(
                Modifier.fillMaxSize().drawWithContent {
                    drawContent()
                    listState.scrollIndicatorState?.let { bar ->
                        drawContext.canvas.nativeCanvas.drawScrollThumb(
                            density, size.width, size.height, bar.contentSize, bar.scrollOffset,
                        )
                    }
                },
                state = listState,
                contentPadding = PaddingValues(8.dp),
                verticalArrangement = Arrangement.spacedBy(8.dp),
            ) {
                if (orphan != null) item(key = orphanKey!!) {
                    OrphanRow(controller, orphan, if (orphanKey == targetKey) activeRowModifier else Modifier)
                }
                items(session.profiles, key = { "profile:${session.digest}:${it.index}" }) {
                    val modifier = if ("profile:${session.digest}:${it.index}" == targetKey) activeRowModifier else Modifier
                    ConnectionRow(controller, it, session.digest, modifier)
                }
            }
        }
    }
}

@Composable
internal fun FailedSubscriptionTray(trayHeight: Dp, reason: String, modifier: Modifier = Modifier, onRetry: (() -> Unit)? = null) {
    // The surrounding controls already scroll. Let the failure card measure
    // its Retry target even when the ordinary profiles tray is very short.
    Box(modifier.heightIn(min = trayHeight), contentAlignment = Alignment.Center) {
        Column(
            horizontalAlignment = Alignment.CenterHorizontally,
            verticalArrangement = Arrangement.spacedBy(10.dp),
            modifier = Modifier.fillMaxWidth().padding(12.dp),
        ) {
            SockIcon(holey = true, width = 40.dp)
            Text(displayErrorDetail(com.dobby.presentation.DiagnosticRedaction.redact(reason)), color = Ink, fontSize = 15.sp,
                textAlign = TextAlign.Center, modifier = Modifier.fillMaxWidth().testTag("tray.subscription-error"))
            if (onRetry != null) Box(
                Modifier.heightIn(min = 40.dp)
                    .clip(RoundedCornerShape(8.dp))
                    .background(Ink)
                    .clickable(role = Role.Button, onClick = onRetry)
                    .testTag("tray.retry")
                    .padding(horizontal = 22.dp),
                contentAlignment = Alignment.Center,
            ) { Text("Retry", color = Surface, fontSize = 15.sp, fontWeight = FontWeight.SemiBold) }
        }
    }
}

@Composable
private fun ConnectionRow(controller: SessionController, profile: ProfileData, digest: String, modifier: Modifier) {
    val focus = LocalFocusManager.current
    val status = controller.profileStatus(profile.index)
    val title = controller.actionTitle(profile.index)
    ConnectionButton(
        name = profile.name,
        details = listOfNotNull(protocolName(profile.protocol), status?.label,
            controller.state.session.failure.takeIf { status == ProfileStatus.FAILED }),
        status = status,
        action = if (title == "Disconnect") "Connected" else if (status == ProfileStatus.CONNECTING || title == "Stop") "Connecting…" else title,
        enabled = title != "Disconnect" && controller.canAct(profile.index),
        onClick = { focus.clearFocus(); controller.connectOrDisconnect(profile.index) },
        modifier = modifier.testTag("profile.$digest.index.${profile.index}.role.action"),
    )
}

@Composable
private fun OrphanRow(controller: SessionController, profile: ProfileData, modifier: Modifier) {
    val focus = LocalFocusManager.current
    val status = controller.orphanStatus()
    ConnectionButton(
        name = profile.name,
        details = listOfNotNull(protocolName(profile.protocol), status?.label,
            controller.state.session.failure.takeIf { status == ProfileStatus.FAILED }, "not in subscription"),
        status = status,
        action = if (controller.mainActionTitle == "Disconnect") "Connected" else controller.mainActionTitle,
        enabled = controller.mainActionTitle != "Disconnect" && controller.mainActionEnabled,
        onClick = { focus.clearFocus(); controller.mainAction() },
        modifier = modifier.testTag("profile.active"),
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
    "MIERU" -> "Mieru"
    else -> protocol
}

@Composable
private fun Logs(controller: SessionController, modifier: Modifier, notices: NoticeHeight, onFooterHeight: (Dp) -> Unit) {
    val state = controller.state
    val density = LocalDensity.current
    var menuAt by remember { mutableStateOf<IntOffset?>(null) }
    Column(modifier.fillMaxWidth().background(Surface)) {
        Box(Modifier.fillMaxWidth().height(LogRuleHeight).background(Ink))
        state.subscriptionNotice?.let { SubscriptionNotice(it, controller::dismissSubscriptionNotice) }
        BoxWithConstraints(Modifier.fillMaxWidth().weight(1f)) {
            Column(Modifier.fillMaxSize()) {
                if (!controller.showAutoConnectFailure) {
                    UploadNotices(controller, this@BoxWithConstraints.maxHeight, notices)
                }
                Box(Modifier.fillMaxWidth().weight(1f)) {
                    AndroidView(
                        factory = { context ->
                            controller.createLogView(context).apply {
                                isVerticalScrollBarEnabled = false
                                with(density) { setPadding(12.dp.roundToPx(), 0, 12.dp.roundToPx(), 0) }
                                onDoubleTap = { x, y -> menuAt = IntOffset(x, y) }
                                // The footer exposes log actions; TalkBack keeps only Clear here.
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
            if (!controller.showAutoConnectFailure) {
                LogExportFeedback(controller.state.logExportError, Modifier.padding(horizontal = 12.dp))
            }
            LogButtons(
                controller,
                prefix = "logs",
                modifier = Modifier.padding(start = 12.dp, end = 12.dp, top = (20f / 3).dp, bottom = 4.dp),
            )
            Text(
                NativeVpnBridge.buildLine(),
                Modifier.fillMaxWidth().padding(start = 8.dp, end = 8.dp, top = 3.dp, bottom = 6.dp).testTag("app.version"),
                color = Muted,
                fontSize = 12.sp,
                lineHeight = 16.sp,
                textAlign = TextAlign.Center,
            )
            Spacer(Modifier.windowInsetsBottomHeight(WindowInsets.navigationBars))
        }
    }
}

@Composable
private fun LogButtons(
    controller: SessionController,
    prefix: String,
    modifier: Modifier = Modifier,
    upload: LogUploadPresentation = controller.state.logUpload,
    onUpload: () -> Unit = controller::uploadLogs,
    onShare: () -> Unit = controller::exportLogs,
) {
    val state = controller.state
    BoxWithConstraints(modifier.fillMaxWidth()) {
        val showIcons = maxWidth >= 280.dp && LocalDensity.current.fontScale <= 1.3f
        Row(
            Modifier.fillMaxWidth().height(IntrinsicSize.Min),
            horizontalArrangement = Arrangement.spacedBy(8.dp),
        ) {
            LogButton(
                "Share", "Share logs", "$prefix.export", !state.exportingLogs,
                Modifier.weight(1f), ShareIcon.takeIf { showIcons },
                onClick = onShare,
            )
            if (upload.visible) {
                LogButton(
                    upload.title, upload.accessibleName, "$prefix.upload", upload.canStart && !state.uploadingLogs,
                    Modifier.weight(1.7f), UploadIcon.takeIf { showIcons }, primary = true,
                    uploading = upload.uploading, onClick = onUpload,
                )
            }
        }
    }
}

@Composable
private fun LogButton(
    title: String, label: String, tag: String, enabled: Boolean, modifier: Modifier,
    icon: androidx.compose.ui.graphics.Path?, primary: Boolean = false, uploading: Boolean = false,
    onClick: () -> Unit,
) {
    val tint = when {
        !enabled -> Muted
        primary -> Surface
        else -> Ink
    }
    Row(
        modifier.fillMaxHeight().heightIn(min = 48.dp).testTag(tag)
            .clip(ButtonShape)
            .background(if (primary && enabled) Ink else Surface)
            .border(1.5.dp, if (enabled) Ink else Rule, ButtonShape)
            .clickable(enabled = enabled, role = Role.Button, onClick = onClick)
            .clearAndSetSemantics {
                contentDescription = label
                text = AnnotatedString(title)
            }
            .padding(horizontal = 8.dp, vertical = 6.dp),
        horizontalArrangement = Arrangement.spacedBy(6.dp, Alignment.CenterHorizontally),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        if (uploading) {
            CircularProgressIndicator(Modifier.size(18.dp), color = tint, strokeWidth = 2.dp)
        } else if (icon != null) {
            LogIcon(icon, tint, 18.dp)
        }
        Text(title, color = tint, fontSize = 15.sp, lineHeight = 19.sp, fontWeight = FontWeight.SemiBold, textAlign = TextAlign.Center)
    }
}

// The logs menu opens at the double-tap point as one panel in the app's button style.
// The footer exposes log actions, so Clear is the menu's only action.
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
private fun InlineConnectionFailure(controller: SessionController) {
    if (controller.showAutoConnectFailure) return
    val detail = controller.inlineConnectionFailure ?: return
    val text = if (controller.state.connectionError.isEmpty() && controller.state.session.failureCode == "NO_NETWORK") {
        stringResource(R.string.connection_error_no_network_title) + " " +
            stringResource(R.string.connection_error_no_network_message)
    } else detail
    Text(
        displayErrorDetail(text),
        color = LogError,
        fontSize = 13.sp,
        lineHeight = 18.sp,
        modifier = Modifier.fillMaxWidth().padding(top = 6.dp).heightIn(max = 90.dp)
            .verticalScroll(rememberScrollState()).testTag("connection.failure.inline")
            .semantics { liveRegion = LiveRegionMode.Polite },
    )
}

@Composable
private fun AutoConnectFailureDialog(controller: SessionController) {
    val owner = controller.autoFailureLogOwner ?: return
    val focus = LocalFocusManager.current
    LaunchedEffect(owner) { focus.clearFocus() }
    val close = { if (owner == controller.autoFailureLogOwner) controller.dismissAutoConnectFailure() }
    Dialog(onDismissRequest = close, properties = DialogProperties(usePlatformDefaultWidth = false)) {
        Box(Modifier.fillMaxWidth().padding(horizontal = 12.dp, vertical = 8.dp), contentAlignment = Alignment.Center) {
            Column(
                Modifier.widthIn(max = 420.dp).fillMaxWidth()
                    .semantics {
                        testTagsAsResourceId = true
                        paneTitle = "Couldn't connect."
                    }
                    .testTag("connection.failure.auto")
                    .clip(ButtonShape).background(Surface).border(1.5.dp, Ink, ButtonShape)
                    .padding(start = 14.dp, end = 14.dp, bottom = 14.dp),
            ) {
                Box(
                    Modifier.align(Alignment.End).size(48.dp).testTag("connection.failure.auto.dismiss")
                        .clickable(role = Role.Button, onClick = close)
                        .semantics { contentDescription = "Dismiss connection dialog" },
                    contentAlignment = Alignment.Center,
                ) {
                    Text("×", color = Ink, fontSize = 24.sp, modifier = Modifier.clearAndSetSemantics {})
                }
                Column(
                    Modifier.weight(1f, fill = false).verticalScroll(rememberScrollState()),
                    verticalArrangement = Arrangement.spacedBy(10.dp),
                ) {
                    Text(
                        "Couldn't connect.", color = Ink, fontSize = 20.sp, lineHeight = 24.sp,
                        fontWeight = FontWeight.SemiBold,
                        modifier = Modifier.semantics { heading() },
                    )
                    Text(
                        "Please send logs to your provider for troubleshooting.",
                        color = Muted, fontSize = 15.sp, lineHeight = 21.sp,
                    )
                    val state = controller.state.forLogDialog(owner)
                    if (state.uploadedReference.isNotEmpty() || state.uploadError.isNotEmpty()) {
                        BoxWithConstraints(Modifier.fillMaxWidth()) {
                            UploadNotices(controller, 224.dp, state.noticeHeight(maxWidth), dialogOwner = owner)
                        }
                    }
                    LogExportFeedback(state.logExportError)
                    val target = controller.autoFailureUploadTarget
                    LogButtons(
                        controller, prefix = "connection.failure.auto",
                        upload = LogUploadPresentation(target != null, target != null && state.uploadingLogs),
                        onUpload = { target?.let(controller::uploadAutoFailureLogs) },
                        onShare = { controller.exportAutoFailureLogs(owner) },
                    )
                }
            }
        }
    }
}

@Composable
private fun LogExportFeedback(error: String, modifier: Modifier = Modifier) {
    if (error.isEmpty()) return
    Text(
        error, color = LogError, fontSize = 13.sp, lineHeight = 18.sp,
        modifier = modifier.fillMaxWidth().testTag("logs.export.error")
            .semantics { liveRegion = LiveRegionMode.Polite },
    )
}

@Composable
private fun ErrorDialog(controller: SessionController) {
    val focus = LocalFocusManager.current
    val errors = controller.errors
    LaunchedEffect(controller.rawErrors, controller.state.session.sessionId) { controller.forgetClearedErrors() }
    if (controller.showAutoConnectFailure) return
    val detail = shownError(errors, controller.dismissedErrors) ?: return
    val loadFailed = detail == controller.state.loadError
    val protectedFailure = controller.isProtectedFailure
    val showStop = controller.state.session.primaryAction == "STOP" && controller.state.session.vpnActive ||
        controller.state.session.hasUnacknowledgedTerminalFailure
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
                    if (loadFailed) "Couldn't load the subscription" else "Something went wrong",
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
            Row(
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
                    ) { focus.clearFocus(); controller.retryLoad() }
                } else if (protectedFailure) {
                    DialogButton(
                        "Retry",
                        filled = true,
                        enabled = controller.retryActionEnabled,
                        modifier = Modifier.weight(1f).testTag("failure.retry"),
                    ) { focus.clearFocus(); controller.retry() }
                    DialogButton(
                        "Stop",
                        filled = false,
                        enabled = controller.stopActionEnabled,
                        modifier = Modifier.weight(1f).testTag("failure.stop"),
                    ) { focus.clearFocus(); controller.stop() }
                } else if (showStop) {
                    DialogButton(
                        "Stop",
                        filled = true,
                        enabled = controller.stopActionEnabled,
                        modifier = Modifier.weight(1f).testTag("failure.stop"),
                    ) { focus.clearFocus(); controller.stop() }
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
