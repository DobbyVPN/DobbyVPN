package com.dobby.presentation

/** Serializes readiness publication with destruction after slow initialization. */
class ServiceInitialization(private val lock: Any = Any()) {
    private var retired = false
    private var ready = false

    fun complete(publish: () -> Unit): Boolean = synchronized(lock) {
        if (retired) false else {
            publish()
            ready = true
            true
        }
    }

    fun retire() = synchronized(lock) {
        retired = true
        ready = false
    }

    fun isReady(): Boolean = synchronized(lock) { ready && !retired }
}
