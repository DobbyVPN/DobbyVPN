package com.dobby.ui

import android.os.Bundle

/** Identity of the Auto dialog that launched a diagnostic action. */
internal data class LogDialogOwner(val sessionId: String, val activationId: ULong) {
    fun toBundle() = Bundle().apply {
        putString("session", sessionId)
        putString("activation", activationId.toString())
    }

    companion object {
        fun restore(sessionId: String?, activationId: String?): LogDialogOwner? {
            val activation = activationId?.toULongOrNull()?.takeIf { it > 0uL } ?: return null
            return sessionId?.takeIf(String::isNotEmpty)?.let { LogDialogOwner(it, activation) }
        }

        fun restore(bundle: Bundle?): LogDialogOwner? =
            restore(bundle?.getString("session"), bundle?.getString("activation"))
    }
}
