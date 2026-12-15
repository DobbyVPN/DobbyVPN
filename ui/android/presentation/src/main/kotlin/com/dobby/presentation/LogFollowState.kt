package com.dobby.presentation

class LogFollowState(initiallyFollowing: Boolean = true) {
    var followsLatest: Boolean = initiallyFollowing
        private set

    fun restore(following: Boolean) {
        followsLatest = following
    }

    /** Returns true when a rendered viewport at the bottom should catch up. */
    fun scrolled(canScrollDown: Boolean): Boolean {
        followsLatest = !canScrollDown
        return followsLatest
    }

    /** A resize ends a reading pause only when there is no scroll range left. */
    fun viewportResized(hadScrollRange: Boolean, hasScrollRange: Boolean): Boolean {
        if (followsLatest || !hadScrollRange || hasScrollRange) return false
        resume()
        return true
    }

    fun resume() {
        followsLatest = true
    }

    fun pause() {
        followsLatest = false
    }
}
