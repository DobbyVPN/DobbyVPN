package com.dobby.presentation

import java.time.Instant

/** Merge streams without separating undated rows from their dated context.
 * Trailing raw rows follow the preceding dated row; leading raw rows precede
 * the first dated row. Entirely undated streams retain source order first.
 * Anchors affect ordering only: original timestamps and records stay intact.
 */
fun <T> orderLogStreams(streams: List<List<T>>, timestamp: (T) -> Instant?): List<T> =
    streams.flatMap { stream ->
        var anchor = stream.firstNotNullOfOrNull(timestamp) ?: Instant.MIN
        stream.map { entry ->
            timestamp(entry)?.let { anchor = it }
            entry to anchor
        }
    }.sortedBy { it.second }.map { it.first }
