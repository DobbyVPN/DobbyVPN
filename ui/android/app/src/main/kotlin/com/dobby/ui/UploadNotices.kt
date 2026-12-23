package com.dobby.ui

import androidx.compose.foundation.Canvas
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.BoxWithConstraints
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.key
import androidx.compose.runtime.mutableLongStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.Path
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.StrokeJoin
import androidx.compose.ui.graphics.drawscope.Stroke
import androidx.compose.ui.graphics.drawscope.scale
import androidx.compose.ui.graphics.vector.PathParser
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.LocalView
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.clearAndSetSemantics
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.stateDescription
import androidx.compose.ui.semantics.text
import androidx.compose.ui.text.AnnotatedString
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.rememberTextMeasurer
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.unit.Constraints
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import com.dobby.presentation.shownError
import kotlinx.coroutines.delay

private val CopyIcon = PathParser().parsePathString(
    "M10.5 8.5 H17.5 A2 2 0 0 1 19.5 10.5 V17.5 A2 2 0 0 1 17.5 19.5 H10.5 A2 2 0 0 1 8.5 17.5 V10.5 A2 2 0 0 1 10.5 8.5 Z " +
        "M15.5 8.5 V6.5 A2 2 0 0 0 13.5 4.5 H6.5 A2 2 0 0 0 4.5 6.5 V13.5 A2 2 0 0 0 6.5 15.5 H8.5",
).toPath()
private val CloseIcon = PathParser().parsePathString("M6.5 6.5 L17.5 17.5 M17.5 6.5 L6.5 17.5").toPath()

private val CheckIcon = PathParser().parsePathString("M4 12 L9 17 L20 6").toPath()
private val SuccessIcon = PathParser().parsePathString("M22 12 A10 10 0 1 1 2 12 A10 10 0 1 1 22 12 M7 12 L10.5 15.5 L17 9").toPath()
private val ErrorIcon = PathParser().parsePathString("M22 12 A10 10 0 1 1 2 12 A10 10 0 1 1 22 12 M12 7 V13 M12 17 V17.2").toPath()
internal val ShareIcon = PathParser().parsePathString("M8 9 H4 V21 H20 V9 H16 M12 15 V2 M7.5 6.5 L12 2 L16.5 6.5").toPath()
internal val UploadIcon = PathParser().parsePathString(
    "M7 18 H6 A4.5 4.5 0 0 1 5 9.1 A7 7 0 0 1 18.8 9 A4.5 4.5 0 0 1 18 18 H17 M12 21 V10 M8 14 L12 10 L16 14",
).toPath()

@Composable
internal fun LogIcon(icon: Path, tint: Color, dimension: Dp) {
    Canvas(Modifier.size(dimension)) {
        scale(size.width / 24f, pivot = Offset.Zero) {
            drawPath(icon, tint, style = Stroke(if (icon === CheckIcon) 1.5f else 1.9f, cap = StrokeCap.Round, join = StrokeJoin.Round))
        }
    }
}

private val HeadingStyle = TextStyle(fontSize = 15.sp, lineHeight = 18.sp, fontWeight = FontWeight.SemiBold)
private val ReferenceStyle = TextStyle(fontSize = 12.sp, lineHeight = 16.sp)
private val FailureStyle = TextStyle(fontSize = 13.sp, lineHeight = 17.sp, fontWeight = FontWeight.Normal)

internal data class NoticeHeight(val preferred: Dp, val minimum: Dp, val actionRow: Dp) {
    companion object {
        val MinLogHeight = 48.dp
    }

    fun roomWithin(height: Dp): Dp {
        // Keep the usual log strip unless that would clip a touch target.
        val oneRow = minOf(actionRow, height - 1.dp)
        return maxOf(height / 2, minOf(preferred, height - MinLogHeight),
            minOf(minimum, maxOf(oneRow, height - 24.dp)))
    }
}

@Composable
internal fun ScreenState.noticeHeight(width: Dp): NoticeHeight {
    if (uploadingLogs || (uploadedReference.isEmpty() && uploadError.isEmpty())) return NoticeHeight(0.dp, 0.dp, 0.dp)
    val measurer = rememberTextMeasurer()
    return with(LocalDensity.current) {
        // Count the same rounded pixels as Row, including the two fixed touch targets.
        val textWidth = width.roundToPx() - 12.dp.roundToPx() - 4.dp.roundToPx() -
            22.dp.roundToPx() - 8.dp.roundToPx() - 2 * 48.dp.roundToPx()
        val bounds = Constraints(maxWidth = textWidth.coerceAtLeast(1))
        fun height(value: String, style: TextStyle, lines: Int) =
            measurer.measure(value, style, maxLines = lines, constraints = bounds).size.height
        fun row(pixels: Int) = (maxOf(48.dp.roundToPx(), pixels) + 2 * 2.dp.roundToPx() + 1.dp.roundToPx()).toDp()
        val success = if (uploadedReference.isEmpty()) 0.dp else row(
            height("Logs uploaded", HeadingStyle, Int.MAX_VALUE) + 2.dp.roundToPx() + height(uploadedReference, ReferenceStyle, 1),
        )
        val failure = if (uploadError.isEmpty()) 0.dp else row(height(uploadError, FailureStyle, 6))
        NoticeHeight(success + failure, success + (if (uploadError.isEmpty()) 0.dp else row(0)), row(0))
    }
}

@Composable
internal fun UploadNotices(
    controller: SessionController, available: Dp, notices: NoticeHeight,
    dialogOwner: LogDialogOwner? = null,
    copy: (String) -> Boolean = controller::copyUploadText,
) {
    val state = dialogOwner?.let(controller.state::forLogDialog) ?: controller.state
    if (state.uploadingLogs) return
    val reference = state.uploadedReference
    val error = state.uploadError
    val view = LocalView.current
    val unobscured = state.pendingImport == null &&
        (dialogOwner != null || shownError(controller.errors, controller.dismissedErrors) == null)
    val announcements = controller.uploadAnnouncements
    LaunchedEffect(announcements, reference, error.isNotEmpty(), unobscured, dialogOwner) {
        val message = controller.takeUploadAnnouncement(unobscured, dialogOwner) ?: return@LaunchedEffect
        @Suppress("DEPRECATION")
        view.announceForAccessibility(message)
    }
    if (reference.isEmpty() && error.isEmpty()) return
    // Normally only the error text scrolls. Below the minimum, measure both
    // action rows at full height and scroll the viewport instead of shrinking buttons.
    val room = notices.roomWithin(available)
    val viewport = Modifier.heightIn(max = room)
    val layout = if (room < notices.minimum) {
        val scroll = key(reference, error) { rememberScrollState() }
        viewport.testTag("logs.upload.notices").verticalScroll(scroll).heightIn(max = notices.minimum)
    } else viewport
    val scopedCopy: (String) -> Boolean = { controller.canUseUploadNotices(dialogOwner) && copy(it) }
    Column(layout) {
        if (reference.isNotEmpty()) {
            UploadNotice(reference, true, scopedCopy) { controller.dismissUploadSuccess(dialogOwner) }
        }
        if (error.isNotEmpty()) {
            UploadNotice(error, false, scopedCopy) { controller.dismissUploadError(dialogOwner) }
        }
    }
}

@Composable
private fun UploadNotice(value: String, success: Boolean, copy: (String) -> Boolean, close: () -> Unit) {
    val tag = if (success) "logs.upload.success" else "logs.upload.error"
    val ink = if (success) Color(0xFF184D33) else Color(0xFF872F26)
    val fill = if (success) Color(0xFFE4EFE5) else Color(0xFFFCE5DE)
    val divider = if (success) Color(0xFFB5CABA) else Color(0xFFE6BAB0)
    key(tag, value) {
        Row(
            Modifier.fillMaxWidth().background(fill).padding(start = 12.dp, end = 4.dp, top = 2.dp, bottom = 2.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            LogIcon(if (success) SuccessIcon else ErrorIcon, ink, 22.dp)
            Spacer(Modifier.width(8.dp))
            if (success) {
                Column(Modifier.weight(1f).testTag(tag).clearAndSetSemantics {
                    contentDescription = "Logs uploaded $value"
                    text = AnnotatedString(value)
                }) {
                    Text("Logs uploaded", color = ink, style = HeadingStyle)
                    Spacer(Modifier.height(2.dp))
                    Text(value, color = ink, style = ReferenceStyle, maxLines = 1, overflow = TextOverflow.Ellipsis)
                }
            } else {
                BoxWithConstraints(Modifier.weight(1f)) {
                    // Measure six lines at this exact width. Keep one unabridged
                    // text node, so scrolling and TalkBack reach the same end.
                    val measurement = rememberTextMeasurer().measure(
                        value, FailureStyle, maxLines = 6, constraints = Constraints(maxWidth = constraints.maxWidth),
                    )
                    val lines = (1..measurement.lineCount).lastOrNull {
                        measurement.getLineBottom(it - 1) <= constraints.maxHeight
                    } ?: 1
                    val limit = with(LocalDensity.current) {
                        if (lines == measurement.lineCount) measurement.size.height.toDp()
                        else measurement.getLineBottom(lines - 1).toDp()
                    }
                    val viewport = Modifier.heightIn(max = limit).testTag(tag)
                    val scroll = measurement.didOverflowHeight || lines < measurement.lineCount
                    Text(value, if (scroll) viewport.verticalScroll(rememberScrollState()) else viewport,
                        style = FailureStyle, color = ink)
                }
            }
            var confirmation by remember { mutableLongStateOf(0L) }
            LaunchedEffect(confirmation) {
                if (confirmation != 0L) {
                    delay(2_000)
                    confirmation = 0L
                }
            }
            NoticeButton(
                if (confirmation == 0L) CopyIcon else CheckIcon, ink,
                if (success) "Copy upload number" else "Copy upload error", "$tag.copy",
                copied = confirmation != 0L,
            ) {
                confirmation = if (copy(value)) confirmation + 1 else 0
            }
            NoticeButton(CloseIcon, ink, if (success) "Close upload result" else "Close upload error", "$tag.close", onClick = close)
        }
        Spacer(Modifier.fillMaxWidth().height(1.dp).background(divider))
    }
}

@Composable
private fun NoticeButton(icon: Path, ink: Color, label: String, tag: String, copied: Boolean = false, onClick: () -> Unit) {
    Box(
        Modifier.size(48.dp).testTag(tag).clickable(role = Role.Button, onClick = onClick).semantics {
            contentDescription = label
            if (copied) stateDescription = "Copied"
        },
        contentAlignment = Alignment.Center,
    ) {
        LogIcon(icon, ink, 18.dp * LocalDensity.current.fontScale.coerceIn(1f, 2f))
    }
}
