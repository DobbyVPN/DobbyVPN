package com.dobby.ui

import android.net.ConnectivityManager
import android.net.LinkAddress
import android.net.LinkProperties
import android.net.Network
import android.net.RouteInfo
import android.os.Build
import com.dobby.nativebridge.NativeGoSession
import com.dobby.presentation.SubscriptionRefresh
import java.net.InetAddress

/** Watches the app default path only for the lifetime of a manual subscription request. */
internal class SubscriptionPathWatch(private val manager: ConnectivityManager) : AutoCloseable {
    private val initial = manager.activeNetwork
    private val paths = SubscriptionRefresh.PathWatch<Network, SubscriptionRefresh.PathSignature<LinkAddress, RouteInfo, InetAddress>>(
        initial, initial?.let { manager.getLinkProperties(it)?.signature() },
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
            signal { paths.linkChanged(network, properties.signature()) }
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

private fun LinkProperties.signature() = SubscriptionRefresh.PathSignature(
    interfaceName, linkAddresses.toSet(), routes.toSet(), dnsServers.toList(),
    Build.VERSION.SDK_INT >= Build.VERSION_CODES.P && isPrivateDnsActive,
    if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) privateDnsServerName else null,
)
