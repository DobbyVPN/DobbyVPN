package com.dobby.ui

import android.animation.ValueAnimator
import androidx.compose.animation.core.LinearEasing
import androidx.compose.animation.core.animateFloat
import androidx.compose.animation.core.infiniteRepeatable
import androidx.compose.animation.core.rememberInfiniteTransition
import androidx.compose.animation.core.tween
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.graphics.vector.PathParser
import androidx.compose.ui.platform.LocalDensity
import androidx.compose.ui.platform.testTag
import androidx.compose.ui.semantics.LiveRegionMode
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.liveRegion
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.semantics.stateDescription
import androidx.compose.ui.text.TextStyle
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.rememberTextMeasurer
import androidx.compose.ui.unit.Constraints
import androidx.compose.ui.unit.Dp
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import com.dobby.presentation.SubscriptionRefresh

private val RefreshArrow = PathParser().parsePathString("M20 10 a8.3 8.3 0 1 0 -0.8 6 M20 4 v6 h-6").toPath()
private val Dismiss = PathParser().parsePathString("M6 6 L18 18 M18 6 L6 18").toPath()
private const val Circle = "M22 12 A10 10 0 1 1 2 12 A10 10 0 1 1 22 12 "
private val Updated = PathParser().parsePathString(Circle + "M7 12 L10.5 15.5 L17 9").toPath()
private val Failed = PathParser().parsePathString(Circle + "M12 7 V13 M12 17 V17.2").toPath()

@Composable
internal fun RefreshSubscriptionButton(running: Boolean, onClick: () -> Unit) {
    val rotation = if (running && ValueAnimator.areAnimatorsEnabled()) {
        rememberInfiniteTransition(label = "Subscription").animateFloat(
            initialValue = 0f, targetValue = 360f,
            animationSpec = infiniteRepeatable(tween(1000, easing = LinearEasing)),
            label = "Arrow rotation",
        )
    } else null
    Box(
        Modifier.size(48.dp).testTag("subscription.refresh")
            .clickable(enabled = !running, role = Role.Button, onClick = onClick)
            .semantics {
                contentDescription = "Refresh subscription"
                if (running) stateDescription = "In progress"
            },
        contentAlignment = Alignment.Center,
    ) {
        Box(Modifier.graphicsLayer {
            rotationZ = rotation?.value ?: 0f
            alpha = if (running && rotation == null) 0.5f else 1f
        }) {
            LogIcon(RefreshArrow, Ink, 23.dp)
        }
    }
}

private val NoticeStyle = TextStyle(fontWeight = FontWeight.SemiBold, fontSize = 14.sp, lineHeight = 18.sp)

@Composable
internal fun subscriptionNoticeHeight(notice: SubscriptionRefresh.Notice, width: Dp): Dp {
    val measurer = rememberTextMeasurer()
    return with(LocalDensity.current) {
        val textWidth = width.roundToPx() - 11.dp.roundToPx() - 4.dp.roundToPx() - 19.dp.roundToPx() -
            2 * 8.dp.roundToPx() - 48.dp.roundToPx()
        val height = measurer.measure(notice.text(), NoticeStyle, constraints = Constraints(maxWidth = textWidth.coerceAtLeast(1)))
        (height.size.height.toDp() + 8.dp).coerceIn(48.dp, 96.dp) + 1.dp
    }
}

@Composable
internal fun SubscriptionNotice(notice: SubscriptionRefresh.Notice, dismiss: () -> Unit) {
    val success = notice.success()
    val ink = if (success) Color(0xFF205B40) else Color(0xFF912D20)
    val fill = if (success) Color(0xFFE5F0E7) else Color(0xFFFBE6E0)
    val divider = if (success) Color(0xFFA1C9AD) else Color(0xFFEBB6A9)
    Column(Modifier.fillMaxWidth().background(fill)) {
        Row(
            Modifier.fillMaxWidth().padding(start = 11.dp, end = 4.dp),
            horizontalArrangement = Arrangement.spacedBy(8.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            LogIcon(if (success) Updated else Failed, ink, 19.dp)
            Text(
                notice.text(),
                Modifier.weight(1f).heightIn(max = 96.dp).verticalScroll(rememberScrollState())
                    .padding(vertical = 4.dp).testTag("subscription.notice")
                    .semantics { liveRegion = LiveRegionMode.Polite },
                color = ink, style = NoticeStyle,
            )
            Box(
                Modifier.size(48.dp).testTag("subscription.notice.close")
                    .clickable(role = Role.Button, onClick = dismiss)
                    .semantics { contentDescription = "Close subscription notice" },
                contentAlignment = Alignment.Center,
            ) {
                LogIcon(Dismiss, ink, 22.dp)
            }
        }
        Spacer(Modifier.fillMaxWidth().height(1.dp).background(divider))
    }
}
