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

    fun start(context: Context, owner: SubscriptionRefresh.Owner, source: String): Boolean {
        val attempt = delivery.begin(owner, source) ?: return false
        worker.execute {
            val backend = SubscriptionRefreshBackend()
            val outcome = try {
                SubscriptionPathWatch(context.getSystemService(ConnectivityManager::class.java)).use {
                    SubscriptionRefresh.runAttempt(owner, source, backend, attempt::current)
                }
            } catch (failure: LinkageError) {
                NativeVpnBridge.recordNativeFailure(context, "go.subscription_refresh_linkage_failed", failure)
                SubscriptionRefresh.Outcome(SubscriptionRefresh.Notice("Could not check the subscription. Try again.", false), null, false)
            } catch (_: RuntimeException) {
                SubscriptionRefresh.Outcome(SubscriptionRefresh.Notice("Could not check the subscription. Try again.", false), null, false)
            }
            main.post { delivery.finish(attempt, outcome, backend.observed) }
        }
        return true
    }

    fun presentSuccess(attempt: SubscriptionRefresh.Retained.Attempt): Boolean =
        delivery.presentSuccess(attempt) { delay, task ->
            main.postDelayed(task, delay)
            Runnable { main.removeCallbacks(task) }
        }

    override fun onCleared() {
        delivery.invalidate()
        worker.shutdownNow()
    }
}
