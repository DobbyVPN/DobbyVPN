package com.dobby.presentation

import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit
import java.util.concurrent.atomic.AtomicInteger
import kotlin.concurrent.thread
import org.junit.Assert.*
import org.junit.Test

class ServiceInitializationTest {
    @Test fun destructionFencesLateInitialization() {
        val owner = ServiceInitialization()
        val entered = CountDownLatch(1)
        val release = CountDownLatch(1)
        val finished = CountDownLatch(1)
        val published = AtomicInteger()
        val retired = AtomicInteger()
        val worker = thread {
            entered.countDown()
            assertTrue(release.await(5, TimeUnit.SECONDS))
            if (!owner.complete { published.incrementAndGet() }) retired.incrementAndGet()
            finished.countDown()
        }
        assertTrue(entered.await(5, TimeUnit.SECONDS))
        assertFalse(owner.isReady())
        owner.retire()
        release.countDown()
        assertTrue(finished.await(5, TimeUnit.SECONDS))
        worker.join()
        assertEquals(0, published.get())
        assertEquals(1, retired.get())
        assertFalse(owner.isReady())
    }

    @Test fun failedAttachmentCannotPublishReadiness() {
        val owner = ServiceInitialization()
        try {
            owner.complete { error("attachment failed") }
            fail("attachment succeeded")
        } catch (_: IllegalStateException) {
            assertFalse(owner.isReady())
        }
        owner.retire()
        assertFalse(owner.complete { fail("retired owner published") })
    }
}
