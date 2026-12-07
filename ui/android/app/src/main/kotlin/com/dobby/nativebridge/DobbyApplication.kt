package com.dobby

import android.app.Application
import com.dobby.nativebridge.DiagnosticLogMigration
import com.dobby.nativebridge.NativeVpnBridge

class DobbyApplication : Application() {
    override fun onCreate() {
        super.onCreate()
        DiagnosticLogMigration.migrate(filesDir, cacheDir)
        NativeVpnBridge.recordAppStarted(this)
    }
}
