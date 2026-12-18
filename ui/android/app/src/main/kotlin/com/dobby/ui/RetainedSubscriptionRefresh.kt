package com.dobby.ui

import android.content.Context
import android.net.ConnectivityManager
import android.os.Handler
import android.os.Looper
import androidx.lifecycle.ViewModel
import com.dobby.nativebridge.NativeGoSession
import com.dobby.nativebridge.NativeVpnBridge
import com.dobby.presentation.SubscriptionRefresh
import java.util.concurrent.Executors
import java.util.concurrent.atomic.AtomicLong

internal class RetainedSubscriptionRefresh : ViewModel() {
    val delivery = SubscriptionRefresh.Retained<SessionData>()
    private val worker = Executors.newSingleThreadExecutor()
    private val main = Handler(Looper.getMainLooper())

    private class Operation(val session: String, val id: Long) {
        fun end() = NativeGoSession.endSubscriptionOperation(session, id)
    }

    private companion object {
        val nextOperation = AtomicLong()
    }

    private var currentOperation: Operation? = null
    // Go may have committed an edited URL before the old Activity sees its reply.
    var acceptedSourceNeedsReadBack = false
        private set

    fun acceptedSourceObserved() {
        acceptedSourceNeedsReadBack = false
    }

    fun invalidateSource() {
        delivery.invalidate()
        val operation = currentOperation
        currentOperation = null
        operation?.end()
    }

    fun start(context: Context, owner: SubscriptionRefresh.Owner, source: String): Boolean {
        if (delivery.inFlight()) return false
        val attempt = delivery.begin(owner, source) ?: return false
        val operation = Operation(owner.session(), nextOperation.incrementAndGet())
        val admitted = try {
            NativeGoSession.beginSubscriptionOperation(operation.session, operation.id)
        } catch (failure: LinkageError) {
            NativeVpnBridge.recordNativeFailure(context, "go.subscription_refresh_linkage_failed", failure)
            false
        }
        if (!admitted) {
            // There is no duplicate while this attempt owns delivery. Report
            // native rejection after the controller records its request.
            main.post { delivery.finish(attempt, checkFailed(), null) }
            return true
        }
        currentOperation = operation
        if (owner.source() != source) acceptedSourceNeedsReadBack = true
        worker.execute {
            val backend = SubscriptionRefreshBackend(
                renew = { session, sequence, digest ->
                    NativeGoSession.refreshSubscriptionForOperation(session, sequence, operation.id, digest)
                },
                load = { session, sequence, config ->
                    NativeGoSession.configureSubscriptionForOperation(session, sequence, operation.id, config)
                },
            )
            val outcome = try {
                SubscriptionPathWatch(context.getSystemService(ConnectivityManager::class.java)).use {
                    SubscriptionRefresh.runAttempt(owner, source, backend, attempt::current)
                }
            } catch (failure: LinkageError) {
                NativeVpnBridge.recordNativeFailure(context, "go.subscription_refresh_linkage_failed", failure)
                checkFailed()
            } catch (_: RuntimeException) {
                checkFailed()
            } finally {
                operation.end()
            }
            main.post {
                if (currentOperation === operation) currentOperation = null
                delivery.finish(attempt, outcome, backend.observed)
            }
        }
        return true
    }

    private fun checkFailed() = SubscriptionRefresh.Outcome(
        SubscriptionRefresh.Notice("Could not check the subscription. Try again.", false), null, false,
    )

    fun presentSuccess(attempt: SubscriptionRefresh.Retained.Attempt): Boolean =
        delivery.presentSuccess(attempt) { delay, task ->
            main.postDelayed(task, delay)
            Runnable { main.removeCallbacks(task) }
        }

    override fun onCleared() {
        invalidateSource()
        worker.shutdownNow()
    }
}
