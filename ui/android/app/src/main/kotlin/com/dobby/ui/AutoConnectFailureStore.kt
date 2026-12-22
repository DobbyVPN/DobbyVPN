package com.dobby.ui

import android.content.Context
import com.dobby.presentation.AutoConnectFailureNotice
import org.json.JSONException
import org.json.JSONObject

/** The Activity, tile and notification share a single, app-private notice. */
internal object AutoConnectFailureStore {
    fun recordStartReply(
        context: Context, owner: String, mode: String, reply: JSONObject, envelope: String, retryDigest: String? = null,
    ) {
        if (mode != "AUTO_SELECT" || !reply.optBoolean("ok")) return
        val result = reply.optJSONObject("result") ?: return
        if (result.isNull("activation_id")) return
        val activation = try {
            unsignedInteger(result, envelope, "activation_id")
        } catch (_: JSONException) {
            return
        }
        update(context) { it.admit(owner, activation, retryDigest) }
    }

    fun observe(context: Context, snapshot: SessionData) = update(context) { notice ->
        notice.observe(
            snapshot.sessionId, snapshot.activationId,
            exhaustedDigest = snapshot.activeDigest.takeIf { snapshot.exhaustedAuto(notice.retryDigest) },
            ended = ended(snapshot),
        )
    }

    fun finish(context: Context, owner: String, activation: ULong?) =
        update(context) { it.finish(owner, activation) }

    fun end(context: Context, owner: String, activation: ULong?) =
        update(context) { it.end(owner, activation) }

    fun finishIfEnded(context: Context, snapshot: SessionData) {
        if (ended(snapshot)) end(context, snapshot.sessionId, snapshot.activationId)
    }

    private fun ended(snapshot: SessionData) = snapshot.state == "CONNECTED" || snapshot.failureAcknowledged

    @Synchronized
    private fun update(
        context: Context,
        change: (AutoConnectFailureNotice) -> AutoConnectFailureNotice,
    ): AutoConnectFailureNotice {
        val prefs = context.getSharedPreferences("auto-connect-failure-notice", Context.MODE_PRIVATE)
        val owner = prefs.getString("session", "").orEmpty()
        val activation = prefs.getString("activation", null)?.toULongOrNull()
        val savedPhase = prefs.getString("phase", null)
        val phase = AutoConnectFailureNotice.Phase.entries.firstOrNull { it.name == savedPhase }
        val previous = if (owner.isNotEmpty() && activation != null && activation > 0uL && phase != null) {
            val retryDigest = prefs.getString("retry-digest", null)?.takeIf(String::isNotEmpty)
            val failureDigest = prefs.getString("failure-digest", null)?.takeIf(String::isNotEmpty)
            AutoConnectFailureNotice(owner, activation, phase, retryDigest, failureDigest)
        } else AutoConnectFailureNotice()
        val current = change(previous)
        if (current != previous) {
            prefs.edit()
                .putString("session", current.sessionId)
                .putString("activation", current.activationId.toString())
                .putString("phase", current.phase.name)
                .putString("retry-digest", current.retryDigest.orEmpty())
                .putString("failure-digest", current.failureDigest.orEmpty())
                .apply()
        }
        return current
    }
}
