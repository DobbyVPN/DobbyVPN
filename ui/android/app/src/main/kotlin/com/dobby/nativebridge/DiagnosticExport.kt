package com.dobby.nativebridge

import android.os.Build
import java.io.File
import java.io.IOException
import java.io.OutputStream
import java.time.Instant
import java.util.zip.GZIPOutputStream

/** Header shared by every Android diagnostic archive, matching the other clients. */
internal fun diagnosticExportHeader(version: String, sourceCommit: String, nativeUnavailable: Boolean): String =
    "DobbyVPN $version\nSource commit: $sourceCommit\nPlatform: Android ${Build.VERSION.RELEASE}\n" +
        "Captured: ${Instant.now()}\nNative diagnostics unavailable: $nativeUnavailable\n\n"

/** Export exact retained bytes with bounded memory and explicit collection errors. */
internal fun writeDiagnosticArchive(destination: OutputStream, paths: List<File>, header: String, checkCancellation: () -> Unit = {}, requireComplete: Boolean = false) {
    val inputs = mutableListOf<DiagnosticFiles.Input>()
    val errors = mutableListOf<String>()
    var original: Throwable? = null
    try {
        for (file in paths) {
            checkCancellation()
            try { inputs.addAll(DiagnosticFiles.capture(file)) }
            catch (failure: Exception) { errors.add("${file.path}: ${failure.stackTraceToString()}") }
        }
        GZIPOutputStream(destination, 65_536).use { output ->
            output.write(header.toByteArray(Charsets.UTF_8))
            val buffer = ByteArray(65_536)
            for ((file, input, length) in inputs) {
                output.write("\n--- ${file.name} ---\n".toByteArray(Charsets.UTF_8))
                var remaining = length
                while (remaining > 0) {
                    checkCancellation()
                    val count = try {
                        input.read(buffer, 0, minOf(buffer.size.toLong(), remaining).toInt()).also {
                            if (it < 0) throw IOException("Log shortened during export: ${file.path}")
                        }
                    } catch (failure: IOException) {
                        errors.add("${file.path}: ${failure.stackTraceToString()}")
                        break
                    }
                    output.write(buffer, 0, count)
                    remaining -= count
                }
            }
            for ((file, input) in inputs) {
                try { input.close() } catch (failure: Exception) { errors.add("${file.path}: ${failure.stackTraceToString()}") }
            }
            inputs.clear()
            if (requireComplete && errors.isNotEmpty()) throw IOException("Diagnostic collection failed: " + errors.joinToString("\n"))
            if (errors.isNotEmpty()) {
                output.write("\nCollection errors\n${errors.joinToString("\n")}\n".toByteArray(Charsets.UTF_8))
            }
        }
    } catch (failure: Throwable) {
        original = failure
        throw failure
    } finally {
        var cleanupFailure: Throwable? = null
        for ((_, input) in inputs) {
            try { input.close() } catch (cleanup: Exception) {
                if (cleanupFailure == null) cleanupFailure = cleanup else cleanupFailure.addSuppressed(cleanup)
            }
        }
        if (cleanupFailure != null) {
            if (original != null) original.addSuppressed(cleanupFailure) else throw cleanupFailure
        }
    }
}
