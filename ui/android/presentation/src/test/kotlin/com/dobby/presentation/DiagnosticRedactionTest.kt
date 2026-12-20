package com.dobby.presentation

import java.io.IOException
import java.net.UnknownHostException
import javax.net.ssl.SSLHandshakeException
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test

/**
 * The text table is mirrored by core/log/redact_test.go in the Go backend;
 * change both sides together so both record writers keep the same rules.
 */
class DiagnosticRedactionTest {
    @Test
    fun `text table redacts identifiers and preserves diagnostic text`() {
        val cases = listOf(
            "Loading subscription revision=104 source=https://example.test/sub?token=SYNTHETIC_SECRET&id=7" to
                "Loading subscription revision=104 source=[redacted]",
            "peer=2001:db8::" to "peer=[redacted]",
            "peer=fe80::1." to "peer=[redacted].",
            "peer=3fff::1" to "peer=[redacted]",
            "peer=[fe80::1]:443" to "peer=[redacted]:443",
            "loopback ::1" to "loopback [redacted]",
            "link-local fe80::1%eth0" to "link-local [redacted]",
            "[fe80::1%eth0]:443" to "[redacted]:443",
            "tcp:10.20.30.40:443" to "tcp:[redacted]:443",
            "server=tunnel.example.net:443" to "server=[redacted]:443",
            "server=tunnel.example.xn--p1ai:443" to "server=[redacted]:443",
            "server=tunnel.example.XN--P1AI:443" to "server=[redacted]:443",
            "mac=aa:bb:cc:dd:ee:ff" to "mac=[redacted]",
            "lookup customer-token.Com: no such host (DNS_ERROR)" to
                "lookup [redacted]: no such host (DNS_ERROR)",
            "TLS x509: certificate is valid for cert-secret.Org, not customer-token.Com (TLS_ERROR)" to
                "TLS x509: certificate is valid for [redacted], not [redacted] (TLS_ERROR)",
            "server=customer-token.COM:443" to "server=[redacted]:443",
            "net.OpError: lookup customer-token.Com: no such host (DNS_ERROR)" to
                "net.OpError: lookup [redacted]: no such host (DNS_ERROR)",
            "net.Error java.lang.Exception pkg.IOError" to "net.Error java.lang.Exception pkg.IOError",
            "net.OpError: dial tcp: connection refused" to "net.OpError: dial tcp: connection refused",
            "java.net.UnknownHostException" to "java.net.UnknownHostException",
            "java.io.IOException" to "java.io.IOException",
            "javax.net.ssl.SSLHandshakeException" to "javax.net.ssl.SSLHandshakeException",
            "12:30:45" to "12:30:45",
            "ratio 1:2:3" to "ratio 1:2:3",
            "version 1.26.10" to "version 1.26.10",
            "duration=1.5s" to "duration=1.5s",
            "config.json" to "[redacted]",
            "phase=connect generation=2 session=abc123" to "phase=connect generation=2 session=abc123",
            "mapped ::ffff:192.168.0.1" to "mapped [redacted]",
        )
        for ((input, expected) in cases) {
            assertEquals(input, expected, DiagnosticRedaction.redact(input))
        }
    }

    @Test
    fun `failure keeps its type and frames and redacts its message`() {
        val failure = UnknownHostException(
            "cannot resolve https://example.test/sub?token=SYNTHETIC_SECRET&id=7 at fe80::1",
        )
        failure.stackTrace = arrayOf(StackTraceElement("com.dobby.Example", "load", "Foo.kt", 156))

        val detail = DiagnosticRedaction.redactFailure(failure)

        assertTrue(detail, detail.contains("java.net.UnknownHostException"))
        assertTrue(detail, detail.contains("com.dobby.Example.load(Foo.kt:156)"))
        assertFalse(detail, detail.contains("SYNTHETIC_SECRET"))
        assertFalse(detail, detail.contains("example.test"))
        assertFalse(detail, detail.contains("fe80::1"))
        assertTrue("original message must stay intact", failure.message.orEmpty().contains("SYNTHETIC_SECRET"))
    }

    @Test
    fun `nested failure redacts messages and keeps types and frames readable`() {
        val handshake = SSLHandshakeException("handshake with tunnel.example.xn--p1ai failed")
        handshake.stackTrace = arrayOf(
            StackTraceElement("com.dobby.ui.MainActivity\$load\$1", "invokeSuspend", "MainActivity.kt", 869),
        )
        val failure = IOException(
            "subscription https://example.test/sub?token=SYNTHETIC_SECRET&id=7 failed",
            handshake,
        )
        failure.stackTrace = arrayOf(
            StackTraceElement("com.dobby.ui.MainActivity\$load\$1", "invokeSuspend", "MainActivity.kt", 870),
        )

        val detail = DiagnosticRedaction.redactFailure(failure)

        assertTrue(detail, detail.contains("java.io.IOException: subscription [redacted] failed"))
        assertTrue(detail, detail.contains("com.dobby.ui.MainActivity\$load\$1.invokeSuspend(MainActivity.kt:870)"))
        assertTrue(
            detail,
            detail.contains("Caused by: javax.net.ssl.SSLHandshakeException: handshake with [redacted] failed"),
        )
        assertFalse(detail, detail.contains("SYNTHETIC_SECRET"))
        assertFalse(detail, detail.contains("example.test"))
        assertFalse(detail, detail.contains("xn--p1ai"))
        assertTrue("original message must stay intact", failure.message.orEmpty().contains("SYNTHETIC_SECRET"))
    }

    @Test
    fun `failure graph keeps causes suppressed references and cycles`() {
        val loop = IllegalArgumentException("loop")
        val cyclic = IllegalStateException("cycle", loop)
        loop.initCause(cyclic)
        val cause = IllegalStateException("peer fe80::1 unreachable")
        val suppressed = IllegalArgumentException("source https://example.test/x?token=SYNTHETIC_SECRET")
        val failure = RuntimeException("5fff::2 refused", cause)
        failure.stackTrace = arrayOf(StackTraceElement("com.dobby.Example", "run", "Example.kt", 42))
        failure.addSuppressed(suppressed)
        cause.addSuppressed(suppressed)
        failure.addSuppressed(cyclic)

        val detail = DiagnosticRedaction.redactFailure(failure)

        assertTrue(detail, detail.contains("java.lang.RuntimeException: [redacted] refused"))
        assertTrue(detail, detail.contains("com.dobby.Example.run(Example.kt:42)"))
        assertTrue(detail, detail.contains("Caused by: java.lang.IllegalStateException: peer [redacted] unreachable"))
        assertTrue(detail, detail.contains("Suppressed: java.lang.IllegalArgumentException: source [redacted]"))
        assertTrue(detail, detail.contains("CIRCULAR REFERENCE"))
        assertFalse(detail, detail.contains("SYNTHETIC_SECRET"))
        assertFalse(detail, detail.contains("fe80::1"))
        assertTrue("original cycle must stay intact", loop.cause === cyclic)
    }
}
