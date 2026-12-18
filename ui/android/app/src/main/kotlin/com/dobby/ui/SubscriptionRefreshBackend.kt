package com.dobby.ui

import com.dobby.nativebridge.NativeGoSession
import com.dobby.presentation.SubscriptionRefresh
import org.json.JSONObject

internal fun SessionData.refreshOwner() = SubscriptionRefresh.Owner(
    sessionId, sequence, generation, networkGeneration.toLong(), sourceUrl, digest, configured,
    SubscriptionRefresh.disconnected(
        state, primaryAction, vpnActive, recovering, cleanupComplete,
        pendingTarget != null, serviceRestorePending,
    ),
)

/** Created on the load worker for one attempt. Only the authoritative snapshot supplies profiles. */
internal class SubscriptionRefreshBackend(
    private val read: () -> String = { NativeGoSession.snapshot("") },
    private val renew: (String, Long, String) -> String = NativeGoSession::refreshSubscription,
    private val load: (String, Long, ByteArray) -> String = NativeGoSession::configureSubscription,
) : SubscriptionRefresh.Backend {
    var observed: SessionData? = null
        private set

    override fun snapshot(): SubscriptionRefresh.Owner {
        observed = null
        val envelope = read()
        val response = JSONObject(envelope)
        check(response.get("ok") == true)
        val session = decodeSessionSnapshot(response, envelope)
        observed = session
        return session.refreshOwner()
    }

    override fun refresh(session: String, sequence: Long, digest: String) =
        reply(renew(session, sequence, digest))

    override fun configure(session: String, sequence: Long, source: String) =
        reply(load(session, sequence, source.toByteArray(Charsets.UTF_8)))

    private fun reply(envelope: String): SubscriptionRefresh.Reply {
        val response = JSONObject(envelope)
        if (response.get("ok") == false) {
            val failure = response.getJSONObject("error")
            return SubscriptionRefresh.Reply.rejected(failure.getString("code"), failure.optString("message"))
        }
        check(response.get("ok") == true)
        val result = response.getJSONObject("result")
        return SubscriptionRefresh.Reply.accepted(result.get("digest") as String, result.integer("sequence"))
    }
}
