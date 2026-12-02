"""Lightweight source contracts for native boundaries unavailable on this host.

Behavioral Go regressions cover the shared backend and command output. These
checks pin native integration wiring without invoking a platform toolchain.
"""
from pathlib import Path
import unittest
import re

ROOT = Path(__file__).resolve().parents[1]


def source(path):
    return (ROOT / path).read_text()


class RedactionBoundaryTests(unittest.TestCase):
    def test_invalid_engine_log_setting_does_not_echo_its_value(self):
        text = source("core/trusttunnel/internal/log.go")
        self.assertIn('fmt.Errorf("TrustTunnel loglevel must be a string")', text)
        self.assertNotIn('invalid TrustTunnel loglevel: %v', text)

    def test_windows_diagnostics_do_not_serialize_control_parameters(self):
        client = source("ui/windows/DobbyVPN.Windows/DesktopControlClient.cs")
        for line in client.splitlines():
            if "diagnostics.Record" in line:
                self.assertNotIn("parameters", line)
        window = source("ui/windows/DobbyVPN.Windows/MainWindow.xaml.cs")
        self.assertNotIn("accepted_source =", window)
        self.assertNotIn("next_source =", window)
        self.assertNotIn("Could not load {request.Source}", window)
        self.assertIn("Showing profiles from the previously accepted subscription.", window)
        self.assertIn(".Select(DiagnosticRedaction.Text)", window)
        writer = source("ui/windows/DobbyVPN.Windows/NativeDiagnostics.cs")
        self.assertIn("message = DiagnosticRedaction.Text(message)", writer)
        self.assertIn("fields = DiagnosticRedaction.Fields(fields)", writer)
        self.assertNotIn("Original diagnostic:", writer)

    def test_apple_diagnostics_and_error_copy_use_redaction(self):
        client = source("ui/apple/macos/app/MacDesktopSessionClient.swift")
        self.assertNotIn('"parameters": ["source": source]', client)
        self.assertIn('"response_read_monotonic_uptime"', client)
        writer = source("ui/apple/shared/diagnostics/DiagnosticFiles.swift")
        self.assertIn('"message": DiagnosticRedaction.text(message)', writer)
        self.assertIn('recordWithFields["fields"] = DiagnosticRedaction.fields(fields)', writer)
        model = source("ui/apple/shared/ui/DobbySessionViewModel.swift")
        self.assertNotIn('Could not load \\(source)', model)
        self.assertNotIn('Showing profiles from \\(accepted)', model)
        view = source("ui/apple/shared/ui/DobbyRootView.swift")
        self.assertEqual(view.count("let text = DiagnosticRedaction.text(text)"), 2)
        self.assertIn("DiagnosticRedaction.text(model.visibleFailure)", view)
        self.assertIn("import DobbyDiagnosticFiles", view)
        self.assertIn("import DobbyDiagnosticFiles", model)
        fallback = source("ui/apple/ios/integration/LogStore.swift")
        self.assertNotIn("Original record:", fallback)
        self.assertNotIn("String(reflecting: error)", fallback)

    def test_ios_error_metadata_is_allowlisted(self):
        text = source("ui/apple/ios/integration/IOSLifecycleDiagnostics.swift")
        formatter = text.split("public func diagnosticErrorDescription", 1)[1].split("/// Execute", 1)[0]
        self.assertIn("safeDomains.contains(error.domain)", formatter)
        self.assertNotIn("localizedDescription", formatter)
        self.assertNotIn("String(reflecting:", formatter)
        self.assertNotIn("userInfo.keys", formatter)
        self.assertIn("NSUnderlyingErrorKey", formatter)

    def test_android_errors_and_fallbacks_use_redaction(self):
        activity = source("ui/android/app/src/main/kotlin/com/dobby/ui/MainActivity.kt")
        self.assertNotIn("Could not load ${request.source}", activity)
        self.assertNotIn("Showing profiles from $accepted", activity)
        self.assertIn(".map(DiagnosticRedaction::redact)", activity)
        self.assertIn("val text = DiagnosticRedaction.redact(text)", activity)
        bridge = source("ui/android/app/src/main/kotlin/com/dobby/nativebridge/NativeVpnBridge.kt")
        self.assertNotIn('"Native failure could not be stored: $event", failure', bridge)
        self.assertNotIn('emitNativeDiagnosticChunks("write-error", error.stackTraceToString())', bridge)
        self.assertIn('emitNativeDiagnosticChunks("write-error", DiagnosticRedaction.redactFailure(error))', bridge)
        service = source("ui/android/app/src/main/kotlin/com/dobby/nativebridge/DobbyVpnService.kt")
        for line in service.splitlines():
            if "Log.e(" in line:
                self.assertIn("DiagnosticRedaction.redactFailure", line)


class NativeRedactionPatternTests(unittest.TestCase):
    def test_native_url_and_credential_patterns_cover_long_unicode_errors(self):
        # Execute the committed URL/credential expressions with the compatible
        # Python regex engine. Integration contracts above pin their call sites.
        policies = [
            ("ui/windows/DobbyVPN.Windows/NativeDiagnostics.cs",
             r'Url = new\(@"([^"\n]+)"\)', r'Credential = new\("""(.*?)"""\)'),
            ("ui/apple/shared/diagnostics/DiagnosticFiles.swift",
             r'\(#"(\[A-Za-z\]\[A-Za-z0-9.*?://.*?)"#, marker\)',
             r'\(#"(\(\?i\).*?)"#, "\$1" \+ marker\)'),
            ("ui/android/presentation/src/main/kotlin/com/dobby/presentation/DiagnosticRedaction.kt",
             r'urlPattern = Regex\("""(.*?)"""\)', r'credential = Regex\("""(.*?)"""\)'),
        ]
        for path, url_pattern, credential_pattern in policies:
            with self.subTest(path=path):
                text = source(path)
                url = re.search(url_pattern, text)
                credential = re.search(credential_pattern, text)
                self.assertIsNotNone(url)
                self.assertIsNotNone(credential)
                prefix = "失敗 😀 " * 9000
                inputs = [
                    'https://user:PASS_CANARY@subscription.invalid/PATH_CANARY?x="&token=TOKEN_CANARY',
                    r'https://user:PASS_CANARY@subscription.invalid/PATH_CANARY?x=\&token=TOKEN_CANARY',
                    'Password="PASSWORD_CANARY" Authorization: Bearer AUTH_CANARY',
                ]
                for private in inputs:
                    detail = prefix + private
                    result = re.sub(credential.group(1), lambda match: match[1] + "[redacted]", detail)
                    result = re.sub(url.group(1), "[redacted]", result)
                    self.assertNotIn("CANARY", result)
                    self.assertTrue(result.startswith(prefix))
                    self.assertIn("[redacted]", result)


if __name__ == "__main__":
    unittest.main()
