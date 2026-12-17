package com.dobby.presentation

enum class LogHighlight {
    NEUTRAL,
    CONNECTED,
    WARNING,
    ERROR,
}

private val recognizedLogStates = setOf(
    "IDLE", "CONFIGURED", "PROBING", "PREPARING", "CONNECTED", "STOPPING", "FAILED",
)

fun logHighlight(
    level: String,
    event: String?,
    category: String?,
    message: String,
    state: String?,
    recovering: Boolean?,
    failureCode: String?,
): LogHighlight {
    val normalizedLevel = level.uppercase()
    if (normalizedLevel == "RAW" || normalizedLevel == "DEBUG" || normalizedLevel == "TRACE" ||
        event == "stderr.capture"
    ) return LogHighlight.NEUTRAL
    val sessionTransition = event == "log.message" && category == "SESSION" &&
        message == "[SESSION] session state changed"
    if (sessionTransition) {
        if (state == "FAILED") return LogHighlight.ERROR
        if (recovering == true && state != null && state in recognizedLogStates) return LogHighlight.WARNING
    }
    if (normalizedLevel == "ERROR" || normalizedLevel == "FATAL" || normalizedLevel == "PANIC") {
        return LogHighlight.ERROR
    }
    if (normalizedLevel == "WARN" || normalizedLevel == "WARNING") return LogHighlight.WARNING
    if (normalizedLevel == "INFO" && event == "log.message" && category == "SESSION" &&
        (message == "[SESSION] automatic retry scheduled" || message == "[SESSION] automatic retry started")
    ) return LogHighlight.WARNING
    if (normalizedLevel == "INFO" && sessionTransition && state == "CONNECTED" &&
        recovering == false && failureCode.isNullOrEmpty()
    ) return LogHighlight.CONNECTED
    return LogHighlight.NEUTRAL
}

fun logHighlightForLevel(level: String): LogHighlight = when (level.uppercase()) {
    "ERROR", "FATAL", "PANIC" -> LogHighlight.ERROR
    "WARN", "WARNING" -> LogHighlight.WARNING
    else -> LogHighlight.NEUTRAL
}
