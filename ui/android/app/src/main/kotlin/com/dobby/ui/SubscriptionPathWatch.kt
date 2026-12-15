package com.dobby.ui

import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.RouteInfo
import com.dobby.nativebridge.NativeGoSession
import com.dobby.presentation.SubscriptionRefresh

/** Watches the app default path only for the lifetime of a manual subscription request. */
internal class SubscriptionPathWatch(private val manager: ConnectivityManager) : AutoCloseable {
    private val initial = manager.activeNetwork
    private val paths = SubscriptionRefresh.PathWatch<Network, Set<RouteInfo>>(
        initial, initial?.let { manager.getLinkProperties(it)?.routes?.toSet() },
    )
    private var open = true

    @Synchronized
    private fun signal(change: () -> Boolean) {
        if (open && change()) NativeGoSession.subscriptionPathChanged()
    }

    private val callback = object : ConnectivityManager.NetworkCallback() {
        override fun onAvailable(network: Network) {
            signal { paths.available(network) }
        }

        override fun onLost(network: Network) {
            signal { paths.lost(network) }
        }

        override fun onLinkPropertiesChanged(network: Network, properties: LinkProperties) {
            signal { paths.routes(network, properties.routes.toSet()) }
        }
    }

    init {
        manager.registerDefaultNetworkCallback(callback)
    }

    override fun close() {
        synchronized(this) { open = false }
        manager.unregisterNetworkCallback(callback)
    }
}
