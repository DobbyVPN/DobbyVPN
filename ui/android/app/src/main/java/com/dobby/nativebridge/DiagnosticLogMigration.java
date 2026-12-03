package com.dobby.nativebridge;

import java.io.File;
import java.io.IOException;
import java.nio.file.DirectoryStream;
import java.nio.file.Files;
import java.nio.file.LinkOption;
import java.nio.file.NoSuchFileException;
import java.nio.file.Path;
import java.nio.file.attribute.BasicFileAttributes;

/** Retire potentially unredacted history before any diagnostic writer starts. */
public final class DiagnosticLogMigration {
    private DiagnosticLogMigration() {}

    public static synchronized void migrate(File filesDirectory, File cacheDirectory) throws IOException {
        Path marker = filesDirectory.toPath().resolve("diagnostic-redaction-v1");
        try {
            BasicFileAttributes attributes = Files.readAttributes(
                marker, BasicFileAttributes.class, LinkOption.NOFOLLOW_LINKS);
            if (!attributes.isRegularFile()) {
                throw new IOException("Diagnostic privacy marker is not a regular file");
            }
            return;
        } catch (NoSuchFileException absent) {
            // No completed cutover: retry even if a previous attempt removed some files.
        }

        Path diagnostics = filesDirectory.toPath().resolve("diagnostics");
        // Recovery can republish staged plaintext, so retire it before visible history.
        for (String name : new String[]{
                "go_app_logs.jsonl.legacy-commit", "go_app_logs.jsonl.legacy-commit.tmp",
                "go_app_logs.jsonl.legacy-stage", "go_app_logs.jsonl.legacy-stage.previous"}) {
            Files.deleteIfExists(diagnostics.resolve(name));
        }
        for (String name : new String[]{
                "ui_diagnostics.jsonl", "go_app_logs.jsonl",
                "go_app_logs.jsonl.stderr", "native_logs.jsonl"}) {
            Files.deleteIfExists(diagnostics.resolve(name));
            Files.deleteIfExists(diagnostics.resolve(name + ".previous"));
        }

        DirectoryStream<Path> archives;
        try {
            archives = Files.newDirectoryStream(cacheDirectory.toPath());
        } catch (NoSuchFileException absent) {
            archives = null;
        }
        if (archives != null) {
            try (DirectoryStream<Path> inputs = archives) {
                for (Path archive : inputs) {
                    String name = archive.getFileName().toString();
                    if (name.startsWith("DobbyVPN_logs_") && name.endsWith(".jsonl.gz")) {
                        Files.deleteIfExists(archive);
                    }
                }
            }
        }
        // Atomic empty-file creation is last: failures must never certify old history.
        Files.createFile(marker);
    }
}
