package com.dobby.ui

import android.content.Context
import android.net.ConnectivityManager
import android.os.Handler
import android.os.Looper
import androidx.lifecycle.ViewModel
import com.dobby.nativebridge.NativeVpnBridge
import com.dobby.presentation.SubscriptionRefresh
import java.util.concurrent.Executors

internal class RetainedSubscriptionRefresh : ViewModel() {
    val delivery = SubscriptionRefresh.Retained<SessionData>()
    private val worker = Executors.newSingleThreadExecutor()
    private val main = Handler(Looper.getMainLooper())

    fun start(context: Context, owner: SubscriptionRefresh.Owner, source: String) {
        val attempt = delivery.begin(owner, source)
        worker.execute {
            val backend = SubscriptionRefreshBackend()
            val notice = try {
                SubscriptionPathWatch(context.getSystemService(ConnectivityManager::class.java)).use {
                    SubscriptionRefresh.run(owner, source, backend, attempt::current)
                }
            } catch (failure: LinkageError) {
                NativeVpnBridge.recordNativeFailure(context, "go.subscription_refresh_linkage_failed", failure)
                SubscriptionRefresh.Notice("Could not check the subscription. Try again.", false)
            } catch (_: RuntimeException) {
                SubscriptionRefresh.Notice("Could not check the subscription. Try again.", false)
            }
            main.post { delivery.finish(attempt, notice, backend.observed) }
        }
    }

    override fun onCleared() {
        delivery.invalidate()
        worker.shutdownNow()
    }
}
