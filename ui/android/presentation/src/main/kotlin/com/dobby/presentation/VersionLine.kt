package com.dobby.presentation

/**
 * The build line shown at the bottom of the main screen and in the startup log record:
 * `doBBYVPN <version> · <first 8 characters of the source commit>`. A build without a commit
 * ("" or "N/A") shows only the version; local markers such as "local" are kept as they are.
 */
fun versionLine(version: String, commit: String): String {
    val short = commit.trim().takeUnless { it.isEmpty() || it == "N/A" }?.take(8)
    return if (short == null) "doBBYVPN $version" else "doBBYVPN $version · $short"
}
