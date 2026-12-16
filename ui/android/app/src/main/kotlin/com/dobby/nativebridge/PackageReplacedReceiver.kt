package com.dobby.nativebridge

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.net.VpnService
import java.io.DataInputStream
import java.io.File
import java.util.concurrent.atomic.AtomicBoolean
import org.json.JSONObject

/** Reopen a VPN left enabled when Android replaced this package. */
class PackageReplacedReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        if (intent.action != Intent.ACTION_MY_PACKAGE_REPLACED || !received.compareAndSet(false, true)) return
        val pending = goAsync()
        val app = context.applicationContext
        Thread({
            var generation = 0L
            try {
                runCatching { NativeGoSession.attach(app) }.getOrElse { failure ->
                    NativeVpnBridge.recordNativeFailure(app, "vpn.package_restore.attach_failed", failure)
                    if (wasEnabledBeforeUpdate(app)) reportFailure(app, "PLATFORM_FAILED")
                    return@Thread
                }
                val response = JSONObject(NativeGoSession.preparePackageRestore())
                if (!response.getBoolean("ok")) {
                    reportFailure(app, response.getJSONObject("error").getString("code"))
                } else {
                    generation = response.getJSONObject("result").getLong("generation")
                    if (generation != 0L) {
                        DobbyTileService.stateChanged(app)
                        if (VpnService.prepare(app) == null) {
                            app.startForegroundService(
                                Intent(app, DobbyVpnService::class.java)
                                    .setAction(DobbyVpnService.ACTION_RESTORE_AFTER_UPDATE)
                                    .putExtra(DobbyVpnService.EXTRA_RESTORE_GENERATION, generation),
                            )
                        } else {
                            refuseStart(app, generation)
                        }
                    }
                }
            } catch (failure: Exception) {
                NativeVpnBridge.recordNativeFailure(app, "vpn.package_restore.start_failed", failure)
                if (generation != 0L) refuseStart(app, generation)
            } finally {
                pending.finish()
            }
        }, "dobby-package-replaced").start()
    }

    companion object {
        private val received = AtomicBoolean()

        // A broken Go initialization cannot read its own saved state. Read
        // only enough of the activation record to decide whether to warn.
        // Admission and profile restoration always remain Go decisions.
        private fun wasEnabledBeforeUpdate(context: Context): Boolean = runCatching {
            val file = File(NativeVpnBridge.sourceURLPath(context) + ".activation.json")
            val length = file.length()
            if (length !in 1L..(1L shl 20)) return false
            val bytes = ByteArray(length.toInt())
            DataInputStream(file.inputStream()).use {
                it.readFully(bytes)
                if (it.read() != -1) return false
            }
            val activation = JSONObject(bytes.toString(Charsets.UTF_8))
            activation.optInt("version") in 1..2 && activation.opt("enabled") == true
        }.getOrDefault(false)

        internal fun refuseStart(context: Context, generation: Long) {
            val response = JSONObject(NativeGoSession.restorePackageUpdate(generation, false))
            if (!response.getBoolean("ok")) reportFailure(context, response.getJSONObject("error").getString("code"))
            DobbyTileService.stateChanged(context)
        }

        private fun reportFailure(context: Context, code: String) {
            if (code == "CANCELED" || code == "STALE_GENERATION") return
            NativeVpnBridge.recordServiceDiagnostic(context, "vpn.package_restore.failed", "code=$code", level = "ERROR")
            postRestoreFailureNotification(context, code)
        }
    }
}
