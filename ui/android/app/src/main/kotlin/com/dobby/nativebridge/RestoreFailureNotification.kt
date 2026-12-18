package com.dobby.nativebridge

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import com.dobby.vpn.R

internal const val VPN_NOTIFICATION_CHANNEL = "dobby_vpn"
internal const val VPN_STATUS_NOTIFICATION_CHANNEL = "dobby_vpn_status"
internal const val RESTORE_FAILURE_NOTIFICATION_ID = 102

internal fun Context.vpnNotificationManager(): NotificationManager =
    getSystemService(NotificationManager::class.java).also {
        it.createNotificationChannel(
            NotificationChannel(
                VPN_NOTIFICATION_CHANNEL,
                getString(R.string.vpn_notification_alert_channel),
                NotificationManager.IMPORTANCE_LOW,
            ),
        )
        it.createNotificationChannel(
            NotificationChannel(
                VPN_STATUS_NOTIFICATION_CHANNEL,
                getString(R.string.vpn_notification_status_channel),
                NotificationManager.IMPORTANCE_LOW,
            ).apply { setShowBadge(false) },
        )
    }

internal fun buildRestoreFailureNotification(context: Context, failureCode: String): Notification {
    val body = when (failureCode) {
        "MALFORMED_CONFIG" -> R.string.vpn_notification_restore_invalid
        "CONFLICT" -> R.string.vpn_notification_restore_selection_changed
        "NOT_CONFIGURED" -> R.string.vpn_notification_restore_not_configured
        else -> R.string.vpn_notification_restore_hint
    }
    val launcher = context.packageManager.getLaunchIntentForPackage(context.packageName)?.let {
        PendingIntent.getActivity(context, 0, it, PendingIntent.FLAG_IMMUTABLE)
    }
    return Notification.Builder(context, VPN_NOTIFICATION_CHANNEL)
        .setSmallIcon(R.drawable.ic_notification_sock)
        .setContentTitle(context.getString(R.string.vpn_notification_restore_failed))
        .setContentText(context.getString(body))
        .setOngoing(false)
        .setAutoCancel(true)
        .setShowWhen(false)
        .setContentIntent(launcher)
        .addAction(
            Notification.Action.Builder(null, context.getString(R.string.vpn_notification_open_app), launcher).build(),
        )
        .build()
}

internal fun postRestoreFailureNotification(context: Context, failureCode: String) =
    context.vpnNotificationManager().notify(RESTORE_FAILURE_NOTIFICATION_ID, buildRestoreFailureNotification(context, failureCode))
