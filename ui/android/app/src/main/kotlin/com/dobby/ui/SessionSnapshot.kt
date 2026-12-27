package com.dobby.ui

import android.util.JsonReader
import android.util.JsonToken
import org.json.JSONArray
import org.json.JSONException
import org.json.JSONObject
import java.io.StringReader

private inline fun <reified T> JSONObject.field(name: String): T =
    get(name) as? T ?: throw JSONException("Invalid snapshot field: $name")

internal fun JSONObject.integer(name: String): Long = when (val value = get(name)) {
    is Int -> value.toLong()
    is Long -> value
    else -> throw JSONException("Invalid snapshot integer: $name")
}

private fun JSONObject.index(): Int {
    val value = integer("index")
    if (value !in Int.MIN_VALUE.toLong()..Int.MAX_VALUE.toLong()) throw JSONException("Invalid profile index")
    return value.toInt()
}

private fun JSONObject.optionalObject(name: String): JSONObject? =
    if (isNull(name)) null else field<JSONObject>(name)

private fun JSONObject.optionalText(name: String): String = if (has(name)) field<String>(name) else ""

private fun JSONObject.profile() = ProfileData(index(), field("description"), field("protocol"))

// JSONObject converts unsigned integers above Long.MAX_VALUE to Double.
// Recover the original integer token rather than narrowing an ownership fence.
internal fun unsignedInteger(snapshot: JSONObject, envelope: String, name: String): ULong {
    if (snapshot.get(name) !is Double) {
        return snapshot.integer(name).takeIf { it >= 0 }?.toULong()
            ?: throw JSONException("Invalid $name")
    }
    JsonReader(StringReader(envelope)).use { reader ->
        reader.beginObject()
        while (reader.hasNext()) {
            if (reader.nextName() != "result") {
                reader.skipValue()
                continue
            }
            reader.beginObject()
            while (reader.hasNext()) {
                if (reader.nextName() == name && reader.peek() == JsonToken.NUMBER) {
                    return reader.nextString().toULongOrNull() ?: throw JSONException("Invalid $name")
                }
                reader.skipValue()
            }
            reader.endObject()
        }
    }
    throw JSONException("Missing $name")
}

internal fun decodeSessionSnapshot(response: JSONObject, envelope: String): SessionData {
    val snapshot = response.getJSONObject("result")
    if (!snapshot.has("protocol_version") || snapshot.integer("protocol_version") != 1L) {
        throw JSONException("The app and the VPN service are different versions. Restart the app.")
    }
    snapshot.field<String>("service_version")
    snapshot.field<String>("source_kind")
    val profiles = snapshot.field<JSONArray>("profiles")
    val active = snapshot.optionalObject("active_profile")?.profile()
    val failure = snapshot.optionalObject("last_failure")
    val failureCode = failure?.field<String>("code").orEmpty()
    val index = snapshot.integer("active_index")
    if (index !in Int.MIN_VALUE.toLong()..Int.MAX_VALUE.toLong()) throw JSONException("Invalid active_index")
    return SessionData(
        sessionId = snapshot.field("session_id"),
        sequence = snapshot.integer("sequence").also { require(it >= 0) },
        generation = snapshot.integer("generation").also { require(it >= 0) },
        networkGeneration = unsignedInteger(snapshot, envelope, "network_generation"),
        activationId = if (snapshot.isNull("activation_id")) null else unsignedInteger(snapshot, envelope, "activation_id"),
        failureAcknowledged = if (snapshot.has("failure_acknowledged")) snapshot.field("failure_acknowledged") else false,
        failureProfile = snapshot.optionalObject("failure_profile")?.profile(),
        state = snapshot.field("state"),
        primaryAction = snapshot.field("primary_action"),
        vpnActive = snapshot.field("vpn_active"),
        canRetry = snapshot.field("can_retry"),
        canSwitch = snapshot.field("can_switch"),
        configured = snapshot.field("configured"),
        logsUploadAvailable = snapshot.field("logs_upload_available"),
        sourceUrl = snapshot.optionalText("source_url"),
        sourceError = snapshot.optionalText("source_error"),
        offlineAcceptedAt = snapshot.optionalText("offline_accepted_at"),
        savedProfilesVisible = if (snapshot.has("saved_profiles_visible")) snapshot.field("saved_profiles_visible") else false,
        digest = snapshot.field("digest"),
        profiles = (0 until profiles.length()).map { profiles.getJSONObject(it).profile() },
        activeDigest = snapshot.field("active_digest"),
        activeMode = snapshot.field("active_mode"),
        activeIndex = index.toInt(),
        activeProfileIndex = active?.index ?: -1,
        activeProfile = active,
        pendingTarget = snapshot.optionalObject("pending_target")?.let {
            SelectionData(it.field("digest"), it.field("mode"), it.index())
        },
        recovering = snapshot.field("recovering"),
        serviceRestorePending = snapshot.has("service_restore_pending") && snapshot.field("service_restore_pending"),
        cleanupComplete = snapshot.field("cleanup_complete"),
        failure = failure?.let {
            val message = it.field<String>("message")
            if (message.isBlank()) failureCode else "$message ($failureCode)"
        }.orEmpty(),
        failureCode = failureCode,
        publicIPPresent = snapshot.has("public_ip"),
        publicIPBefore = decodePublicIPMeasurement(snapshot.optionalObject("public_ip")?.optionalObject("before")),
        publicIPAfter = decodePublicIPMeasurement(snapshot.optionalObject("public_ip")?.optionalObject("after")),
    )
}

private fun decodePublicIPMeasurement(measurement: JSONObject?): PublicIPMeasurement =
    PublicIPMeasurement(
        state = measurement?.optionalText("state").orEmpty(),
        value = measurement?.optionalText("value").orEmpty(),
    )
