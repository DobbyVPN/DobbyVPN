package com.dobby.presentation

/** What the Quick Settings tile shows. */
enum class TileLook { OFF, CONNECTING, CONNECTED, STOPPING }

/** What a tap on the tile does. */
enum class TileAction { START, STOP, OPEN_APP }

/** The tile's decisions, taken from the same session fields the app's main button uses. */
object QuickTile {
    fun look(state: String, recovering: Boolean): TileLook = when {
        recovering -> TileLook.CONNECTING
        state == "CONNECTED" -> TileLook.CONNECTED
        state == "PROBING" || state == "PREPARING" -> TileLook.CONNECTING
        state == "STOPPING" -> TileLook.STOPPING
        else -> TileLook.OFF
    }

    /** A running, connecting or protected session is stopped; a start needs an accepted subscription and VPN consent. */
    fun tap(
        primaryAction: String,
        vpnActive: Boolean,
        configured: Boolean,
        canSwitch: Boolean,
        backendAvailable: Boolean,
        consentNeeded: () -> Boolean,
    ): TileAction = when {
        !backendAvailable -> TileAction.OPEN_APP
        primaryAction == "STOP" || vpnActive -> TileAction.STOP
        !configured || primaryAction != "START" && !canSwitch -> TileAction.OPEN_APP
        consentNeeded() -> TileAction.OPEN_APP
        else -> TileAction.START
    }
}
