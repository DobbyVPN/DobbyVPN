package com.dobby.nativebridge

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.net.VpnService
import android.util.Log

/** Go evaluates saved enabled intent; package replacement never selects a profile. */
class PackageReplacedReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action != Intent.ACTION_MY_PACKAGE_REPLACED || VpnService.prepare(context) != null) return
        try {
            context.startForegroundService(Intent(context, DobbyVpnService::class.java)
                .setAction(DobbyVpnService.ACTION_RESTORE_ENABLED))
        } catch (failure: RuntimeException) {
            Log.e("DobbyVPN", "Package replacement restore could not start", failure)
        }
    }
}
