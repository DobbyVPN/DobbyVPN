"""Exercise the private launcher boundary with real child processes and Git checkouts."""
import base64
from contextlib import redirect_stdout, redirect_stderr
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import time
import unittest
import urllib.parse
from unittest.mock import Mock, patch

SYNTHETIC = "test-credential"

spec = importlib.util.spec_from_file_location("run_private_torturer", Path(__file__).with_name("run_private_torturer.py"))
launcher = importlib.util.module_from_spec(spec)
spec.loader.exec_module(launcher)


class LauncherFixture(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name).resolve()
        self.product, self.private, self.runner = (self.root / name for name in ("product", "private", "runner"))
        self.runner.mkdir()
        for root in (self.product, self.private):
            root.mkdir()
            subprocess.run(["git", "init", "-q", str(root)], check=True)
            subprocess.run(["git", "-C", str(root), "-c", "user.name=Test", "-c", "user.email=fixture",
                            "commit", "-q", "--allow-empty", "-m", "test"], check=True)
        pin = subprocess.check_output(["git", "-C", str(self.private), "rev-parse", "HEAD"]).decode().strip()
        (self.product / ".github").mkdir()
        (self.product / ".github/torturer-revision").write_text(pin + "\n")
        self.summary = self.root / "summary"
        self.summary.write_text("original summary\n")
        self.environment = {**os.environ, "RUNNER_TEMP": str(self.runner),
                            "SSH_AUTH_SOCK": "synthetic-agent", "GITHUB_TOKEN": SYNTHETIC,
                            "HETZNER_API_TOKEN": SYNTHETIC, "HETZNER_SSH_KEY": SYNTHETIC,
                            "TORTURER_READ_KEY": SYNTHETIC,
                            **{key: str(self.summary) for key in launcher.COMMAND_FILES}}
        # These repositories have no remote main unless a test explicitly
        # creates it. The outer workflow event must not change the fixture.
        for key in ("GITHUB_EVENT_NAME", "GITHUB_REF"):
            self.environment.pop(key, None)

    def invoke(self, script, *, environment=None, timeout=15, label="python-tests"):
        stdout, stderr = io.StringIO(), io.StringIO()
        arguments = ["--product-root", str(self.product), "--torturer-root", str(self.private),
                     "--label", label, "--timeout-seconds", str(timeout)]
        with patch.dict(os.environ, self.environment if environment is None else environment, clear=True), redirect_stdout(stdout), redirect_stderr(stderr):
            code = launcher.main([*arguments, "--", sys.executable, "-c", script])
        self.assertEqual(stderr.getvalue(), "")
        self.assertEqual(self.summary.read_text(), "original summary\n")
        lines = stdout.getvalue().splitlines()
        self.assertRegex(lines[0], r"^::stop-commands::[0-9a-f]{64}$")
        self.assertEqual(lines[-1], "::" + lines[0].split("::")[-1] + "::")
        if code == 0 or label not in getattr(launcher, "PUBLIC_DETAIL_LABELS", ()):
            # Hosted labels and passing checks keep exactly the fixed contract.
            self.assertEqual(len(lines), 3)
        for line in lines[1:-1]:
            # A fixed prefix keeps captured text from starting a workflow command.
            self.assertTrue(line.startswith("[torturer] "), line)
        self.assertRegex(lines[-2], rf"^\[torturer\] {re.escape(label)}: (PASS \([0-9.]+s\)|FAIL \(exit=[0-9-]+, [0-9.]+s, reason=[A-Z_]+\)(?: scenario=functional\.[a-z0-9-]+)?(?: stage=[a-z0-9-]+)?(?: substep=[a-z0-9_-]+)?(?: protocol=[A-Z_]+)?(?: routing_phase=[a-z]+)?)$")
        return code, stdout.getvalue()


class PrivateLauncherTests(LauncherFixture):

    def test_cli_artifacts_retain_complete_child_and_platform_logs_with_only_secrets_removed(self):
        diagnostic = ("95.216.10.20 torturer-fixture.hetzner.cloud 2a01:4f9:1234::1\n"
                      "default via 95.216.10.1 dev eth0 table 51820\n"
                      "token refresh failed; no private key available; profile-switch failed\n"
                      "https://api.ipify.org TLS peer handshake failed\n"
                      "build=0123456789abcdef0123456789abcdef identifier=FunctionalRoutingObservationFailed\n")
        profile = ('[[Outline]]\nServer = "95.216.10.20"\nPassword = "fixture-password-73"\n'
                   '[[Xray]]\nid = "1812de70-cdec-4aeb-9abd-6ef64bac8147"\n'
                   'connection_url = "https://vpn.example.net/subscription/opaque-profile-73"\n')
        secrets = ("fixture-password-73", "1812de70-cdec-4aeb-9abd-6ef64bac8147",
                   "https://vpn.example.net/subscription/opaque-profile-73", "unlisted-password-73",
                   "vpn-user:uri-password@", "private-key-body-73", "ssh-rsa AAAAB3NzaRealKeyMaterial73",
                   "ghp_abcdefghijklmnopqrstuvwxyz0123456789", "bearer-token-73",
                   "ss://encoded-vpn-profile@95.216.10.20:443", "nested-message-password-73",
                   "environment-key-73")
        sensitive = ('password="unlisted-password-73"\n'
                     '{"message":"password=nested-message-password-73", "token_count":3}\n'
                     'environment-key-73\n'
                     'https://vpn-user:uri-password@vpn.example.net/fetch\n'
                     '-----BEGIN PRIVATE KEY-----\nprivate-key-body-73\n-----END PRIVATE KEY-----\n'
                     'ssh-rsa AAAAB3NzaRealKeyMaterial73\n'
                     'ghp_abcdefghijklmnopqrstuvwxyz0123456789\nAuthorization: Bearer bearer-token-73\n'
                     'ss://encoded-vpn-profile@95.216.10.20:443\n' + profile)
        for platform, relatives in (
            ("linux", ("service.log", ".service-123-456.log", "command.stderr.log")),
            ("windows", ("installed-backend/backend.jsonl", "installed-backend/backend.jsonl.stderr.previous",
                         "installed-backend/backend.jsonl.stdout", "installed-ui/ui_diagnostics.jsonl.previous")),
            ("android", ("android-go-app-logs.jsonl", "android-final/android-logcat.txt",
                         "hosted-qualification/android-failure/ui_diagnostics.jsonl")),
        ):
            with self.subTest(platform=platform):
                runner = self.runner / platform
                runner.mkdir()
                environment = {**self.environment, "RUNNER_TEMP": str(runner),
                               "TORTURER_READ_KEY": "environment-key-73"}
                self.assertEqual(self.invoke("print('prepare evidence')", label="candidate", environment=environment)[0], 0)
                script = f'''import os
from pathlib import Path
root = Path(os.environ['RUNNER_TEMP']) / 'torturer-cli'
root.mkdir(exist_ok=True)
(root / 'profile').write_text({profile!r})
payload = {(diagnostic + sensitive).encode()!r} + b'x' * (256 * 1024) + b'\\nFULL-LOG-END\\n\\x00\\xff\\n'
for relative in {relatives!r}:
    path = root / 'logs' / relative
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(payload)
os.write(1, payload)
os.write(2, b'child stderr failure detail\\n')
raise RuntimeError('primary failure with complete traceback')
'''
                self.assertEqual(self.invoke(script, label="cli", environment=environment)[0], 1)
                self.assertEqual(self.invoke("print('cleanup evidence'); raise SystemExit(9)",
                                             label="candidate", environment=environment)[0], 9)
                # Private material and unrelated checkout files never enter the artifact.
                for relative in ("profile", "connection-url.txt", "client.key", "private.pem", "github.env"):
                    path = runner / "torturer-cli/logs" / relative
                    path.write_text("DO-NOT-UPLOAD")
                if os.name != "nt":
                    (runner / "torturer-cli/logs/linked.log").symlink_to(runner / "torturer-cli/profile")
                destination = runner / "public"
                destination.mkdir()
                launcher.collect_cli_diagnostics(runner, destination, environment)
                files = [path for path in destination.rglob("*") if path.is_file()]
                self.assertEqual(len(files), len(relatives) + 3)
                child_logs = list(destination.glob("torturer-logs-*/raw.log"))
                self.assertEqual(len(child_logs), 3)
                child, = [path.read_bytes() for path in child_logs if b"FULL-LOG-END" in path.read_bytes()]
                self.assertIn(b"child stderr failure detail", child)
                self.assertIn(b"RuntimeError: primary failure with complete traceback", child)
                for relative in relatives:
                    data = (destination / "torturer-cli/logs" / relative).read_bytes()
                    self.assertIn(diagnostic.encode(), data)
                    self.assertTrue(data.endswith(b"x" * (256 * 1024) + b"\nFULL-LOG-END\n\x00\xff\n"))
                for path in files:
                    data = path.read_bytes()
                    self.assertNotIn(b"DO-NOT-UPLOAD", data)
                    for secret in secrets:
                        self.assertNotIn(secret.encode(), data)
                self.assertEqual((runner / "torturer-cli/profile").read_text(), profile)

    def test_invalid_cli_profile_still_preserves_timeout_output(self):
        run = self.runner / "torturer-cli"
        run.mkdir()
        (run / "profile").write_text('Password = "timeout-secret-73"\ninvalid = [')
        code, _ = self.invoke("import time; print('timeout-secret-73 before timeout'); time.sleep(30)",
                              label="cli", timeout=1)
        self.assertEqual(code, 124)
        destination = self.runner / "public"
        destination.mkdir()
        launcher.collect_cli_diagnostics(self.runner, destination, self.environment)
        log, = destination.glob("torturer-logs-cli-*/raw.log")
        self.assertEqual(log.read_text(), "[credential] before timeout\n")

    def test_cli_collector_scrubs_escaped_credentials_absent_from_snapshot(self):
        secret = 'unlisted secret "with quotes" and \\slashes'
        messages = [
            'password=' + json.dumps(secret),
            'connection_url=' + json.dumps(secret),
            json.dumps({"password": secret}),
            "pwd='unlisted single quoted secret'",
        ]
        source = self.runner / "torturer-logs-cli-escaped/raw.log"
        source.parent.mkdir()
        original = "\n".join(json.dumps({"message": message + "; diagnostic retained"})
                             for message in messages) + "\nFINAL-DETAIL\n"
        source.write_text(original)
        destination = self.runner / "public"
        launcher.collect_cli_diagnostics(self.runner, destination, {})
        text = (destination / source.relative_to(self.runner)).read_text()
        self.assertNotIn("unlisted", text)
        self.assertNotIn("with quotes", text)
        self.assertNotIn("slashes", text)
        self.assertEqual(text.count("diagnostic retained"), len(messages))
        self.assertTrue(text.endswith("\nFINAL-DETAIL\n"))
        self.assertEqual(source.read_text(), original)

    def test_cli_collector_scrubs_connection_material_from_malformed_profiles(self):
        secrets = ("profile-password-73", "1812de70-cdec-4aeb-9abd-6ef64bac8147",
                   "https://vpn.example.net/subscription/opaque-profile-73", "opaque-connection-73",
                   "dotted-secret-73", "inline-secret-73", "inline-profile-id-73",
                   "https://vpn.example.net/subscription/inline-profile-73")
        profile = ('Password = "profile-password-\\u0037\\u0033"\n'
                   "id = '1812de70-cdec-4aeb-9abd-6ef64bac8147'\n"
                   'source = "https://vpn.example.net/subscription/opaque-profile-73"\n'
                   'connection_profile = "opaque-connection-73"\n'
                   'server.password = "dotted-secret-73"\n'
                   'servers=[{password="inline-secret-73",id="inline-profile-id-73",'
                   'source="https://vpn.example.net/subscription/inline-profile-73"}]\n')
        for name in ("torturer-profile.toml", "torturer-cli/profile"):
            for suffix in ("", "invalid = ["):
                with self.subTest(profile=name, malformed=bool(suffix)):
                    runner = self.runner / (name.replace("/", "-") + str(bool(suffix)))
                    source = runner / "torturer-logs-cli-profile/raw.log"
                    source.parent.mkdir(parents=True)
                    snapshot = runner / name
                    snapshot.parent.mkdir(parents=True, exist_ok=True)
                    profile_text = ("missing_value =\n" if suffix else "") + profile + suffix
                    snapshot.write_text(profile_text)
                    text = "\n".join(form for secret in secrets for form in (
                        secret, json.dumps(secret)[1:-1], urllib.parse.quote(secret, safe=""),
                        base64.b64encode(secret.encode()).decode())) + "\nFAILURE-DETAIL\n"
                    source.write_text(text)
                    destination = runner / "public"
                    launcher.collect_cli_diagnostics(runner, destination, {})
                    log = (destination / source.relative_to(runner)).read_text()
                    for secret in secrets:
                        for form in (secret, urllib.parse.quote(secret, safe=""),
                                     base64.b64encode(secret.encode()).decode()):
                            self.assertNotIn(form, log)
                    self.assertTrue(log.endswith("\nFAILURE-DETAIL\n"))
                    self.assertEqual(source.read_text(), text)
                    self.assertEqual(snapshot.read_text(), profile_text)

    def test_bundle_retains_complete_output_and_each_candidate_invocation(self):
        # Larger than the status parser's tail, with non-UTF8 bytes, both
        # streams, and an exception chain/notes that must remain private.
        payload = b"stdout-start\x00\xff\n" + b"x" * (256 * 1024) + b"\nstdout-end\n"
        script = '''import os
os.write(1, b'stdout-start\\x00\\xff\\n' + b'x' * (256 * 1024) + b'\\nstdout-end\\n')
os.write(2, b'stderr-evidence\\n')
try:
    raise ValueError('original failure')
except ValueError as cause:
    error = RuntimeError('process-loss failure')
    error.add_note('routing_observation={"verified": false, "errors": ["probe error"]}')
    raise error from cause
'''
        # Device preparation and cleanup share a label; neither may overwrite
        # earlier output. A successful preparation also needs retaining.
        outcomes = [
            self.invoke("print('prepare evidence')", label="candidate"),
            self.invoke(script, label="mini"),
            self.invoke("print('cleanup evidence'); raise SystemExit(7)",
                        label="candidate"),
        ]
        self.assertEqual([code for code, _ in outcomes], [0, 1, 7])
        logs = list(self.runner.glob("torturer-logs-*/raw.log"))
        self.assertEqual(len(logs), 3)
        data, = [log.read_bytes() for log in logs if log.read_bytes().startswith(payload)]
        for expected in (b"stderr-evidence", b"original failure", b"process-loss failure",
                         b"direct cause", b'routing_observation={"verified": false', b"probe error"):
            self.assertIn(expected, data)
        candidates = [log.read_text() for log in logs if log.read_bytes() != data]
        self.assertCountEqual(candidates, ["prepare evidence\n", "cleanup evidence\n"])
        if os.name != "nt":
            for path in logs:
                self.assertEqual(stat.S_IMODE(path.stat().st_mode), 0o600)
                self.assertEqual(stat.S_IMODE(path.parent.stat().st_mode), 0o700)

    def test_bundle_contains_partial_output_after_timeout(self):
        code, output = self.invoke("import os,time; os.write(2, b'before timeout\\n'); time.sleep(30)",
                                   label="mini", timeout=1)
        self.assertEqual(code, 124)
        self.assertIn("reason=COMMAND_TIMEOUT", output)
        log, = self.runner.glob("torturer-logs-*/raw.log")
        self.assertEqual(log.read_bytes(), b"before timeout\n")

    def test_bundle_child_environment_dump_has_no_workflow_credentials(self):
        for label in ("candidate", "cli", "mini"):
            self.assertEqual(self.invoke("import os,json; print(json.dumps(dict(os.environ)))",
                                         label=label)[0], 0)
        logs = list(self.runner.glob("torturer-logs-*/raw.log"))
        self.assertEqual(len(logs), 3)
        for log in logs:
            data = json.loads(log.read_text())
            for credential in ("HETZNER_API_TOKEN", "HETZNER_SSH_KEY", "TORTURER_READ_KEY",
                               "SSH_AUTH_SOCK", "GITHUB_TOKEN"):
                self.assertTrue(credential not in data, f"credential environment key leaked: {credential}")
            self.assertTrue(SYNTHETIC not in data.values(), "synthetic credential value leaked")

    def test_public_console_excludes_raw_sentinels(self):
        secrets = ("RAW_LAUNCHER_SENTINEL_286", "PROFILE_SECRET_286",
                   "https://synthetic-user:synthetic-password@example.invalid/profile",
                   "::error::RAW_WORKFLOW_SENTINEL_286", "FORGED_PRIVATE_IDENTIFIER_286")
        records = [
            {"kind": "dobbyvpn.functional.progress", "event": "operation-error",
             "code": "ROUTING_OBSERVATION_FAILED", "operation_id": "connect",
             "protocol": "OUTLINE", "routing_phase": "blocked", "error": secrets[1]},
            {"kind": "dobbyvpn.functional.progress", "event": "scenario-finish",
             "outcome": "failed", "scenario": "functional.core-connection", "error": secrets[1]},
            {"kind": "dobbyvpn.local_vm.progress", "event": "phase-finish",
             "phase": "command", "command_label": "service-ready-pipe", "status": "failed"},
            {"kind": "dobbyvpn.functional.progress", "event": "scenario-finish",
             "outcome": "failed", "scenario": secrets[4]},
            {"kind": "dobbyvpn.local_vm.progress", "event": "phase-finish",
             "phase": secrets[4], "status": "failed"},
        ]
        payload = ("\n".join(secrets) + "\n" +
                   "\n".join(json.dumps(record) for record in records) + "\n").encode() + b"\x00\xff\n"
        script = f'''import os
os.write(1, {payload!r})
try:
    raise ValueError('PROFILE_SECRET_286')
except ValueError as cause:
    error = RuntimeError('RAW_LAUNCHER_SENTINEL_286')
    error.add_note('::error::RAW_WORKFLOW_SENTINEL_286')
    raise error from cause
'''
        outcomes = [self.invoke(script, label=label)
                    for label in ("candidate", "cli", "mini")]
        self.assertEqual([code for code, _ in outcomes], [1, 1, 1])
        logs = list(self.runner.glob("torturer-logs-*/raw.log"))
        self.assertEqual(len(logs), 3)
        for log in logs:
            raw = log.read_bytes()
            self.assertTrue(raw.startswith(payload))
            self.assertIn(b"direct cause", raw)
            self.assertIn(b"ValueError: PROFILE_SECRET_286", raw)
            self.assertIn(b"RuntimeError: RAW_LAUNCHER_SENTINEL_286", raw)
            self.assertTrue(raw.endswith(b"::error::RAW_WORKFLOW_SENTINEL_286\n"))
        for data in [output for _, output in outcomes]:
            self.assertIn("reason=ROUTING_OBSERVATION_FAILED)", data)
            self.assertIn(" scenario=functional.core-connection stage=service-ready-pipe"
                          " substep=connect protocol=OUTLINE routing_phase=blocked\n", data)
            for secret in secrets:
                self.assertNotIn(secret, data)
            self.assertNotIn("\x00", data)
            self.assertNotIn("\ufffd", data)
        # Additional hosted invocations retain their own private raw log.
        self.assertEqual(self.invoke("print('private only')", label="cli")[0], 0)
        self.assertEqual(len(list(self.runner.glob("torturer-logs-*/raw.log"))), 4)

    def test_failed_test_names_are_published_with_redacted_excerpts(self):
        payload = '\n'.join((
            json.dumps({"Action": "run", "Package": "core/routing", "Test": "TestFoo"}),
            json.dumps({"Action": "output", "Package": "core/routing", "Test": "TestFoo",
                        "Output": "    routing_test.go:42: dial vpn.qzleak-host.ru:443 ::error::injected\n"}),
            json.dumps({"Action": "fail", "Package": "core/routing", "Test": "TestFoo", "Elapsed": 0.5}),
            "FAIL: test_python (__main__.Suite.test_python)",
            "Traceback (most recent call last):",
            '  File "/work/private_suite.py", line 12, in test_python',
            "    self.assertEqual(private_source_snippet(), 3)",
            "AssertionError: 2 != 3",
            "Test Case 'TestSwift/test_case' failed (0.002 seconds).",
            "Test Case '-[Suite.Class test_objc]' failed (0.003 seconds).",
            "::error::injected",
        ))
        code, output = self.invoke(f"print({payload!r}); raise SystemExit(1)")
        self.assertEqual(code, 1)
        for name in ("FAIL core/routing TestFoo (0.50s)", "FAIL Suite.test_python", "FAIL TestSwift/test_case",
                     "FAIL Class.test_objc", "routing_test.go:42: dial [host]:443", 'line 12, in test_python'):
            self.assertIn(name, output)
        for private in ("qzleak-host", "private_source_snippet", "\n::error::"):
            self.assertNotIn(private, output)
        self.assertEqual(len(self.invoke(f"print({payload!r})")[1].splitlines()), 3)

    def test_malformed_failure_names_and_same_line_commands_are_never_reported(self):
        invalid = ("qz-secret-value", "/secret/path", "C:/secret/path", "not_a_test",
                   "TestFoo: secret", "TestFoo error message", "TestFoo,TestSecret", "TestFoo\n::error::secret",
                   "TestFoo::error::secret", "TestFoo\x1b[31m", "TestFooλ", "Test" + "x" * 121)
        records = [json.dumps({"Action": "fail", "Package": "core/x", "Test": name}) for name in invalid]
        records.extend((
            json.dumps({"Action": "fail", "Package": "core/x", "Test": None}),
            json.dumps({"Action": "fail", "Package": "core/x", "Test": 42}),
            json.dumps({"Action": "fail", "Package": "core/x", "Test": ["TestSecret"]}),
            json.dumps({"Action": "output", "Package": "core/x", "Test": "TestOutput", "Output": "--- FAIL: TestForged (0.00s)\n"}),
            json.dumps({"Action": "pass", "Package": "core/x", "Test": "TestPassed"}),
            json.dumps({"Action": "fail", "Package": "/secret/path"}),
            '{broken json}', '[' * 1000,
        ))
        payload = '\n'.join(records)
        code, output = self.invoke(f"print({payload!r}); raise SystemExit(1)")
        self.assertEqual(code, 1)
        self.assertIn("FAIL core/x [unnamed test]", output)
        self.assertIn("[package]", output)
        for private in ("TestForged", "TestPassed", "TestSecret", "qz-secret-value", "/secret/path",
                        "TestFoo:", "TestFoo,", "TestFoo error", "\x1b"):
            self.assertNotIn(private, output)
        self.assertFalse(any(line.startswith("::error") for line in output.splitlines()))

    def test_only_failed_scenario_and_innermost_known_stage_escape(self):
        records = [
            {"kind": "dobbyvpn.local_vm.progress", "event": "phase-finish", "phase": "prepare", "status": "succeeded"},
            {"kind": "dobbyvpn.functional.progress", "event": "scenario-finish", "outcome": "passed", "scenario": "functional.configure"},
            {"kind": "dobbyvpn.functional.progress", "event": "scenario-finish", "outcome": "failed", "scenario": "functional.core-connection", "error": "synthetic-secret-value /secret/path ::error::injected"},
            {"kind": "dobbyvpn.local_vm.progress", "event": "phase-finish", "phase": "command", "command_label": "service-ready-pipe", "status": "failed", "error": "synthetic-secret-value"},
            {"kind": "dobbyvpn.local_vm.progress", "event": "phase-finish", "phase": "service-start", "status": "failed"},
            {"kind": "dobbyvpn.local_vm.progress", "event": "phase-finish", "phase": "run", "status": "failed"},
        ]
        payload = "\n".join(json.dumps(record) for record in records)
        code, output = self.invoke(f"print({payload!r}); raise SystemExit(1)", label="mini")
        self.assertEqual(code, 1)
        self.assertIn(" scenario=functional.core-connection stage=service-ready-pipe\n", output)
        for value in ("synthetic-secret-value", "/secret/path", "::error::", "functional.configure"):
            self.assertNotIn(value, output)
        self.assertNotIn(" scenario=", self.invoke(f"print({payload!r})", label="mini")[1])
        self.assertNotIn(" stage=", self.invoke(f"print({payload!r})", label="mini")[1])

    def test_primary_operation_failure_exposes_only_fixed_contract_tokens(self):
        record = {"kind": "dobbyvpn.functional.progress", "event": "operation-error",
                  "scenario": "functional.core-connection", "operation_id": "connect",
                  "code": "ROUTING_OBSERVATION_FAILED", "protocol": "OUTLINE", "routing_phase": "blocked",
                  "error": "synthetic-secret-value /secret/path ::error::injected"}
        later = {**record, "code": "CONNECT_FAILED", "routing_phase": "tunneled"}
        payload = "\n".join(json.dumps(item) for item in (record, later))
        code, output = self.invoke(f"print({payload!r}); raise SystemExit(1)", label="mini")
        self.assertEqual(code, 1)
        self.assertIn("reason=ROUTING_OBSERVATION_FAILED)", output)
        self.assertIn(" substep=connect protocol=OUTLINE routing_phase=blocked\n", output)
        for secret in ("synthetic-secret-value", "/secret/path", "::error::", "CONNECT_FAILED", "tunneled"):
            self.assertNotIn(secret, output)
        self.assertNotIn("substep=", self.invoke(f"print({payload!r})", label="mini")[1])

    def test_failed_scenario_reports_structured_assertion_code_and_protocol(self):
        record = {"kind": "dobbyvpn.functional.progress", "event": "scenario-finish",
                  "outcome": "failed", "scenario": "functional.core-connection",
                  "failure_code": "ASSERTION_FAILED", "protocol": "TRUST_TUNNEL"}
        code, output = self.invoke(f"print({json.dumps(record)!r}); raise SystemExit(1)")
        self.assertEqual(code, 1)
        self.assertIn("reason=ASSERTION_FAILED)", output)
        self.assertIn("scenario=functional.core-connection protocol=TRUST_TUNNEL", output)

    def test_failed_mieru_scenario_reports_structured_assertion_code_and_protocol(self):
        record = {"kind": "dobbyvpn.functional.progress", "event": "scenario-finish",
                  "outcome": "failed", "scenario": "functional.core-connection",
                  "failure_code": "ASSERTION_FAILED", "protocol": "MIERU"}
        code, output = self.invoke(f"print({json.dumps(record)!r}); raise SystemExit(1)")
        self.assertEqual(code, 1)
        self.assertIn("reason=ASSERTION_FAILED)", output)
        self.assertIn("scenario=functional.core-connection protocol=MIERU", output)

    def test_diagnostic_details_reject_even_well_formed_private_identifiers(self):
        for invalid in ("PRIVATE_IDENTIFIER", "private-identifier", "OUTLINE suffix", "::error::secret",
                        "192.0.2.1", "/secret/path", "tunneled\nsecret", "λ", None, [], {}, 42):
            record = {"kind": "dobbyvpn.functional.progress", "event": "operation-error",
                      "code": invalid, "operation_id": invalid, "protocol": invalid, "routing_phase": invalid}
            with self.subTest(value=invalid):
                self.assertEqual(launcher.failure_details(io.BytesIO(json.dumps(record).encode())), {})
        # Neither an arbitrary exception message nor nested inner JSON is a
        # structured contract event. Oversized records cannot smuggle a suffix.
        payload = (b"ROUTING_OBSERVATION_FAILED /secret/path\n"
                   b'{"failure_code":"CONNECT_FAILED"}\n' + b"x" * (16 * 1024 + 1) +
                   b'{"kind":"dobbyvpn.functional.progress","event":"operation-error","code":"CONNECT_FAILED"}\n')
        self.assertEqual(launcher.failure_details(io.BytesIO(payload)), {})
        stream = Mock()
        stream.seek.side_effect = OSError("private file error")
        self.assertEqual(launcher.failure_details(stream), {})

    def test_context_rejects_malformed_codes_forged_records_and_oversized_lines(self):
        records = []
        for value in ("/secret/path", "C:/secret/path", "functional.foo ::error::secret", "functional.foo\nsecret",
                      "functional.private-identifier", "functional.fooλ", "functional." + "x" * 81, "synthetic-secret-value", None, [], {}):
            records.extend((
                json.dumps({"kind": "dobbyvpn.functional.progress", "event": "scenario-finish", "outcome": "error", "scenario": value}),
                json.dumps({"kind": "dobbyvpn.local_vm.progress", "event": "phase-finish", "status": "failed", "phase": value}),
            ))
        records.extend((
            '{"kind":"dobbyvpn.functional.progress","event":"scenario-finish","outcome":[],"scenario":"functional.configure"}',
            '{"kind":"dobbyvpn.local_vm.progress","event":"phase-finish","status":[],"phase":"run"}',
            '{"kind":"dobbyvpn.functional.progress","event":"scenario-finish","outcome":"failed","scenario":"functional.configure"} ::error::secret',
            'LocalVMError: /secret/path: service-start',
            'stage=synthetic-secret-value scenario=functional.configure',
            'x' * (16 * 1024 + 1) + '{"kind":"dobbyvpn.local_vm.progress","event":"phase-finish","status":"failed","phase":"run"}',
        ))
        payload = "\n".join(records)
        code, output = self.invoke(f"print({payload!r}); raise SystemExit(1)")
        self.assertEqual(code, 1)
        status = output.splitlines()[-2]
        self.assertNotIn(" scenario=", status)
        self.assertNotIn(" stage=", status)
        stream = Mock()
        stream.seek.side_effect = OSError("private file error")
        self.assertEqual(launcher.failure_context(stream), (None, None))

    def test_legacy_local_vm_errors_publish_only_allowlisted_stage(self):
        payload = "torturer_runner.local_vm_runtime.LocalVMError: service-start: synthetic-secret-value /secret/path ::error::injected"
        code, output = self.invoke(f"print({payload!r}); raise SystemExit(1)", label="mini")
        self.assertEqual(code, 1)
        self.assertIn(" stage=service-start\n", output)
        self.assertNotIn("synthetic-secret-value", output)
        self.assertNotIn("/secret/path", output)

    def test_invalid_local_vm_command_reports_fixed_reason_and_stage(self):
        for prefix in ("", "torturer_runner.local_vm_runtime."):
            with self.subTest(prefix=prefix):
                payload = ("synthetic-secret-value /secret/path ::error::injected\n"
                           + prefix + "LocalVMError: service-start: invalid command")
                code, output = self.invoke(f"print({payload!r}); raise SystemExit(1)", label="mini")
                self.assertEqual(code, 1)
                self.assertIn("reason=COMMAND_INVALID) stage=service-start\n", output)
                for private in ("synthetic-secret-value", "/secret/path", "::error::", "LocalVMError"):
                    self.assertNotIn(private, output)

    def test_invalid_command_reason_requires_exact_exception_and_allowlisted_stage(self):
        for payload in (
            "LocalVMError: private-stage: invalid command",
            "OtherError: service-start: invalid command",
            "prefix LocalVMError: service-start: invalid command",
            "LocalVMError: service-start: invalid command /secret/path ::error::injected",
            "LocalVMError: service-start: COMMAND_INVALID",
            "LocalVMError: service-start: invalid command\x1b[31m",
        ):
            with self.subTest(payload=payload):
                self.assertEqual(launcher.failure_reason(io.BytesIO(payload.encode())), "COMMAND_EXECUTION")

    def test_failure_context_survives_private_log_tail(self):
        payload = (json.dumps({"kind": "dobbyvpn.functional.progress", "event": "scenario-finish", "outcome": "error", "scenario": "functional.start-stop-start"})
                   + "\n" + "private diagnostic\n" * 10000)
        self.assertEqual(launcher.failure_context(io.BytesIO(payload.encode())), ("functional.start-stop-start", None))

    def test_compiler_traceback_and_workflow_commands_are_filtered_and_raw_log_keeps_all(self):
        payload = ('compiler private_file.go:42: undefined: qzHelper\nTraceback (most recent call last):\n'
                   '  File "/w/private_tool.py", line 9, in run\n    private_source_snippet(token)\nRuntimeError: boom\n'
                   '::error::injected\n::set-output name=leak::private')
        script = f'''import os,sys
print({payload!r})
print({payload!r},file=sys.stderr)
for name in {launcher.COMMAND_FILES!r}:
    with open(os.environ[name], 'w') as stream: stream.write({payload!r})
raise SystemExit(7)
'''
        code, output = self.invoke(script)
        self.assertEqual(code, 7)
        self.assertIn("private_file.go:42: undefined: qzHelper", output)
        self.assertIn('line 9, in run', output)
        self.assertNotIn("private_source_snippet", output)
        self.assertFalse(any(line.startswith("::") for line in output.splitlines()[1:-1]))
        logs = list(self.runner.glob("torturer-logs-*/raw.log"))
        self.assertEqual(len(logs), 1)
        if os.name != "nt":
            self.assertEqual(stat.S_IMODE(logs[0].stat().st_mode), 0o600)
        self.assertIn(payload, logs[0].read_text())

    def test_child_temp_is_separate_from_restricted_diagnostics(self):
        with patch.object(launcher, "restrict", wraps=launcher.restrict) as restrict:
            code, _ = self.invoke('''import os
from pathlib import Path
work = Path(os.environ['TMPDIR'])
assert str(work) == os.environ['TMP'] == os.environ['TEMP']
assert work.name.startswith('torturer-work-')
assert not (work / 'raw.log').exists()
(work / 'child-marker').touch()
''')
        self.assertEqual(code, 0)
        work, = self.runner.glob("torturer-work-*")
        log_dir, = self.runner.glob("torturer-logs-*")
        self.assertEqual(work.parent, log_dir.parent)
        self.assertTrue((work / "child-marker").is_file())
        self.assertNotIn(work, [call.args[0] for call in restrict.call_args_list])
        self.assertIn(log_dir, [call.args[0] for call in restrict.call_args_list])
        self.assertIn(log_dir / "raw.log", [call.args[0] for call in restrict.call_args_list])
        if os.name != "nt":
            self.assertEqual(stat.S_IMODE(work.stat().st_mode), 0o755)
            self.assertEqual(stat.S_IMODE(log_dir.stat().st_mode), 0o700)

    def test_success_and_credential_removal(self):
        for root in (self.product, self.private):
            subprocess.run(["git", "-C", str(root), "config", "http.https://github.com/.extraheader", "AUTHORIZATION: synthetic"], check=True)
        code, _ = self.invoke('''import os, subprocess
for name in ('TORTURER_READ_KEY','SSH_AUTH_SOCK','GITHUB_TOKEN','HETZNER_API_TOKEN','HETZNER_SSH_KEY'):
    assert name not in os.environ, name
assert os.environ['GIT_CONFIG_GLOBAL'] == os.devnull
assert subprocess.run(['git','config','--local','--get-regexp','extraheader'], capture_output=True).returncode == 1
''')
        self.assertEqual(code, 0)

    def test_only_fixed_failure_reasons_escape_untrusted_output(self):
        for diagnostic, reason in (
            ("A compatible .NET SDK was not found. private/path/global.json", "DOTNET_SDK_MISMATCH"),
            ("public Swift fixture requires an inherited platform deadline: private snippet", "MISSING_COMMAND_DEADLINE"),
            ("Could not resolve all artifacts: private/path", "DEPENDENCY_RESOLUTION"),
            ("reason=INVENTED_PRIVATE_CODE ::error::private snippet", "COMMAND_EXECUTION"),
        ):
            with self.subTest(reason=reason):
                code, output = self.invoke(f"print({diagnostic!r}); raise SystemExit(1)")
                self.assertEqual(code, 1)
                status = output.splitlines()[-2]
                self.assertIn(f"reason={reason}", status)
                self.assertNotIn("private", status)
                self.assertNotIn("INVENTED_PRIVATE_CODE", status)

    @unittest.skipIf(os.name == "nt", "POSIX log path replacement")
    def test_reason_uses_retained_descriptor_after_child_replaces_log_with_fifo(self):
        code, output = self.invoke('''import os
from pathlib import Path
path, = Path(os.environ['TMPDIR']).parent.glob('torturer-logs-*/raw.log')
path.unlink()
os.mkfifo(path)
print('JAVA_HOME is not set: private path', flush=True)
print('--- FAIL: TestRetainedDescriptor (0.00s)', flush=True)
raise SystemExit(1)
''')
        self.assertEqual(code, 1)
        self.assertIn("reason=MISSING_JAVA", output)
        # Names come from the retained descriptor, not the replaced pathname.
        self.assertIn("FAIL TestRetainedDescriptor (0.00s)", output)

    def test_child_deadline_is_bounded_and_preserves_a_shorter_job_budget(self):
        for remaining in (5, 600):
            deadline = time.monotonic() + remaining
            code, _ = self.invoke('''import os,time
deadline = float(os.environ['DOBBYVPN_COMMAND_DEADLINE_MONOTONIC'])
assert 0 < deadline - time.monotonic() <= 15
assert os.path.isdir(os.environ['DOBBY_PRODUCT_ROOT'])
''', environment={**self.environment, launcher.COMMAND_DEADLINE_ENV: str(deadline)})
            self.assertEqual(code, 0)
            if remaining == 5:
                self.assertEqual(self.invoke(f"import os; assert float(os.environ[{launcher.COMMAND_DEADLINE_ENV!r}]) == {deadline!r}",
                    environment={**self.environment, launcher.COMMAND_DEADLINE_ENV: str(deadline)})[0], 0)

    def test_expired_or_invalid_deadline_does_not_start_private_commands(self):
        marker = self.root / "executed"
        for value in (str(time.monotonic() - 1), "nan", "inf", "invalid"):
            code, output = self.invoke(f"from pathlib import Path; Path({str(marker)!r}).touch()",
                environment={**self.environment, launcher.COMMAND_DEADLINE_ENV: value})
            self.assertEqual(code, 124 if value not in {"nan", "inf", "invalid"} else 2)
            self.assertFalse(marker.exists())

    def test_parent_also_enforces_the_shorter_job_budget(self):
        code, output = self.invoke("import time; time.sleep(30)",
            environment={**self.environment, launcher.COMMAND_DEADLINE_ENV: str(time.monotonic() + 1)})
        self.assertEqual(code, 124)
        self.assertIn("reason=COMMAND_TIMEOUT", output)

    def test_missing_checkout_or_pin_and_mismatched_pin_fail_closed(self):
        marker = self.root / "executed"
        script = f"from pathlib import Path; Path({str(marker)!r}).touch()"
        for case in ("pin", "mismatch", "checkout"):
            with self.subTest(case=case):
                env = self.environment.copy()
                pin = self.product / ".github/torturer-revision"
                original = pin.read_text()
                if case == "pin": pin.unlink()
                if case == "mismatch": pin.write_text("f" * 40)
                if case == "checkout": (self.private / ".git").rename(self.private / "saved-git")
                self.assertEqual(self.invoke(script, environment=env)[0], 2)
                self.assertFalse(marker.exists())
                pin.write_text(original)
                if case == "checkout": (self.private / "saved-git").rename(self.private / ".git")

    def test_timeout_and_start_failure_are_sanitized(self):
        code, output = self.invoke("import time; print('waiting for vpn.qztimeout-host.ru', flush=True); time.sleep(10)", timeout=1)
        self.assertEqual(code, 124)
        self.assertIn("waiting for [host]", output)
        self.assertNotIn("qztimeout-host", output)
        self.assertLessEqual(len(output.splitlines()), 302)
        with patch.object(launcher.subprocess, "Popen", side_effect=OSError("secret start failure")):
            self.assertEqual(self.invoke("pass")[0], 2)

    @unittest.skipIf(os.name == "nt", "POSIX cancellation signal")
    def test_cancellation_retires_the_child_and_emits_only_fixed_failure(self):
        for label in ("python-tests", "mini"):
            with self.subTest(label=label):
                pid_file = self.root / f"{label}-child.pid"
                # Publish only a complete PID: existence can race with the
                # open/truncate before its first write on a busy runner.
                child = (f"import os,time; from pathlib import Path; print('private cancellation marker', flush=True); "
                         f"path=Path({str(pid_file)!r}); ready=path.with_suffix('.ready'); "
                         "ready.write_text(str(os.getpid())); ready.replace(path); time.sleep(30)")
                arguments = ["--product-root", str(self.product), "--torturer-root", str(self.private),
                             "--label", label]
                process = subprocess.Popen([sys.executable, str(Path(launcher.__file__)), *arguments,
                    "--", sys.executable, "-c", child], env=self.environment, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
                try:
                    deadline = time.monotonic() + 5
                    while not pid_file.exists() and time.monotonic() < deadline:
                        time.sleep(.02)
                    self.assertTrue(pid_file.exists())
                    child_pid = int(pid_file.read_text())
                    process.terminate()
                    output, error = process.communicate(timeout=10)
                    self.assertEqual(process.returncode, 130)
                    self.assertIn(b"FAIL (exit=130,", output)
                    self.assertIn(b"reason=COMMAND_CANCELLED)", output)
                    self.assertNotIn(b"private cancellation marker", output + error)
                    self.assertEqual(error, b"")
                    self.assertEqual(len(output.splitlines()), 3)
                    with self.assertRaises(ProcessLookupError):
                        os.kill(child_pid, 0)
                finally:
                    if process.poll() is None:
                        process.kill()
                        process.wait()
        logs = list(self.runner.glob("torturer-logs-*/raw.log"))
        self.assertEqual(len(logs), 2)
        for log in logs:
            self.assertEqual(log.read_bytes(), b"private cancellation marker\n")

    def test_workspace_temp_is_rejected(self):
        env = {**self.environment, "RUNNER_TEMP": str(self.private)}
        self.assertEqual(self.invoke("raise AssertionError('must not execute')", environment=env)[0], 2)

    def test_windows_private_directories_and_logs_use_verified_sid_dacl(self):
        with patch.object(launcher, "WINDOWS", True), patch.object(launcher.subprocess, "run") as run:
            launcher.restrict(self.runner)
        command = run.call_args.args[0]
        self.assertIn("SetAccessRuleProtection($true, $false)", command[-1])
        self.assertIn("$rules.Count -ne $allowed.Count", command[-1])
        self.assertIn("'S-1-5-18'", command[-1])
        self.assertIn("'S-1-5-32-544'", command[-1])
        self.assertIn("GetCurrent().User", command[-1])
        self.assertEqual(run.call_args.kwargs["env"]["DOBBY_PRIVATE_PATH"], str(self.runner.resolve()))
        self.assertTrue(run.call_args.kwargs["check"])

    def test_main_pin_must_be_merged_but_prs_and_branch_dispatches_may_test_paired_commits(self):
        merged = (self.product / ".github/torturer-revision").read_text().strip()
        subprocess.run(["git", "-C", str(self.private), "update-ref", "refs/remotes/origin/main", merged], check=True)
        for event, ref in (("push", "refs/heads/main"), ("workflow_dispatch", "refs/heads/main")):
            with self.subTest(event=event, merged=True):
                self.assertEqual(self.invoke("pass", environment={**self.environment,
                    "GITHUB_EVENT_NAME": event, "GITHUB_REF": ref})[0], 0)
        subprocess.run(["git", "-C", str(self.private), "-c", "user.name=Test", "-c", "user.email=fixture",
                        "commit", "-q", "--allow-empty", "-m", "paired change"], check=True)
        pin = subprocess.check_output(["git", "-C", str(self.private), "rev-parse", "HEAD"]).decode().strip()
        (self.product / ".github/torturer-revision").write_text(pin + "\n")
        for event, ref, expected in (("push", "refs/heads/main", 2), ("workflow_dispatch", "refs/heads/main", 2),
                                     ("pull_request", "refs/pull/1/merge", 0),
                                     ("workflow_dispatch", "refs/heads/paired", 0)):
            with self.subTest(event=event, ref=ref, merged=False):
                self.assertEqual(self.invoke("pass", environment={**self.environment,
                    "GITHUB_EVENT_NAME": event, "GITHUB_REF": ref})[0], expected)
        # Once main advances to include the pin, an older pinned ancestor is valid too.
        subprocess.run(["git", "-C", str(self.private), "update-ref", "refs/remotes/origin/main", pin], check=True)
        subprocess.run(["git", "-C", str(self.private), "checkout", "-q", merged], check=True)
        (self.product / ".github/torturer-revision").write_text(merged + "\n")
        self.assertEqual(self.invoke("pass", environment={**self.environment,
            "GITHUB_EVENT_NAME": "push", "GITHUB_REF": "refs/heads/main"})[0], 0)
        subprocess.run(["git", "-C", str(self.private), "update-ref", "-d", "refs/remotes/origin/main"], check=True)
        self.assertEqual(self.invoke("pass", environment={**self.environment,
            "GITHUB_EVENT_NAME": "push", "GITHUB_REF": "refs/heads/main"})[0], 2)

    def test_existing_cache_verifies_only_root_without_rewriting_acl(self):
        for invocation in range(2):
            with patch.object(launcher, "restrict", wraps=launcher.restrict) as restrict:
                self.assertEqual(self.invoke("pass")[0], 0)
            calls = [call for call in restrict.call_args_list if call.args[0] == self.runner / "torturer-go-cache"]
            self.assertEqual(len(calls), 1)
            self.assertEqual(calls[0].kwargs, {} if invocation == 0 else {"verify_only": True})
        with patch.object(launcher, "WINDOWS", True), patch.object(launcher.subprocess, "run") as run:
            launcher.restrict(self.runner, verify_only=True)
        script = run.call_args.args[0][-1]
        self.assertIn("Get-Acl", script)
        self.assertIn("AreAccessRulesProtected", script)
        self.assertIn("GetOwner", script)
        self.assertNotIn("Set-Acl", script)
        self.assertNotIn("Get-ChildItem", script)

    def test_windows_job_contains_child_before_execution_and_closes_after_normal_exit(self):
        events = []
        job, process = Mock(), Mock()
        process.wait.side_effect = lambda **kwargs: events.append("wait") or 0
        job.assign_and_resume.side_effect = lambda child: events.append("assign-resume")
        job.close.side_effect = lambda: events.append("close")
        with patch.object(launcher, "WINDOWS", True), patch.object(launcher, "WindowsJob", return_value=job), \
             patch.object(launcher.subprocess, "Popen", return_value=process) as popen:
            self.assertEqual(launcher.execute(["python"], self.private, {}, None, 1), 0)
        self.assertEqual(events, ["assign-resume", "wait", "close", "wait"])
        self.assertEqual(popen.call_args.kwargs["creationflags"] & 0x4, 0x4)
        job.assign_and_resume.assert_called_once_with(process)
        job.close.assert_called_once()

    def test_windows_job_setup_failure_kills_suspended_child_and_closes_job(self):
        job, process = Mock(), Mock()
        process.poll.return_value = None
        job.assign_and_resume.side_effect = OSError("job assignment failed")
        with patch.object(launcher, "WINDOWS", True), patch.object(launcher, "WindowsJob", return_value=job), \
             patch.object(launcher.subprocess, "Popen", return_value=process), self.assertRaises(OSError):
            launcher.execute(["python"], self.private, {}, None, 1)
        job.close.assert_called_once()
        process.kill.assert_called_once()
        process.wait.assert_called_once()

    def test_windows_native_job_owns_descendants_until_empty_and_uses_pointer_sized_handles(self):
        kernel = Mock()
        job_handle, snapshot, thread = (2**40 + value for value in (1, 2, 3))
        kernel.CreateJobObjectW.return_value = job_handle
        kernel.CreateToolhelp32Snapshot.return_value = snapshot
        kernel.OpenThread.return_value = thread
        kernel.ResumeThread.return_value = 1
        kernel.Thread32Next.return_value = 0
        def enumerate_thread(handle, entry):
            entry._obj.th32OwnerProcessID = 42
            entry._obj.th32ThreadID = 99
            return 1
        kernel.Thread32First.side_effect = enumerate_thread
        limits_seen = []
        def configure(handle, kind, limits, size):
            limits_seen.append(limits._obj.BasicLimitInformation.LimitFlags)
            return 1
        kernel.SetInformationJobObject.side_effect = configure
        active = iter((1, 0))
        def accounting(handle, kind, info, size, returned):
            info._obj.ActiveProcesses = next(active)
            return 1
        kernel.QueryInformationJobObject.side_effect = accounting
        with patch.object(launcher.ctypes, "WinDLL", return_value=kernel, create=True), \
             patch.object(launcher.ctypes, "get_last_error", return_value=18, create=True):
            job = launcher.WindowsJob()
            job.assign_and_resume(Mock(pid=42, _handle=2**40 + 4))
            job.close()
            job.close()  # Closing twice must not target a recycled native handle.
        self.assertEqual(limits_seen, [0x2000])
        self.assertIs(kernel.CreateJobObjectW.restype, launcher.ctypes.c_void_p)
        self.assertEqual(kernel.AssignProcessToJobObject.argtypes, [launcher.ctypes.c_void_p] * 2)
        names = [call[0] for call in kernel.mock_calls]
        self.assertLess(names.index('AssignProcessToJobObject'), names.index('ResumeThread'))
        self.assertLess(names.index('TerminateJobObject'), names.index('QueryInformationJobObject'))
        self.assertEqual(kernel.QueryInformationJobObject.call_count, 2)
        self.assertEqual(kernel.CloseHandle.call_args_list, [unittest.mock.call(snapshot),
            unittest.mock.call(thread), unittest.mock.call(job_handle)])

    def test_windows_job_configuration_failure_closes_native_handle(self):
        kernel = Mock()
        kernel.CreateJobObjectW.return_value = 2**40
        kernel.SetInformationJobObject.return_value = 0
        with patch.object(launcher.ctypes, "WinDLL", return_value=kernel, create=True), self.assertRaises(OSError):
            launcher.WindowsJob()
        kernel.CloseHandle.assert_called_once_with(2**40)

    def test_windows_job_timeout_still_closes_job_and_reaps_parent(self):
        job, process = Mock(), Mock()
        process.wait.side_effect = [subprocess.TimeoutExpired('python', 1), 0]
        with patch.object(launcher, "WINDOWS", True), patch.object(launcher, "WindowsJob", return_value=job), \
             patch.object(launcher.subprocess, "Popen", return_value=process), self.assertRaises(subprocess.TimeoutExpired):
            launcher.execute(["python"], self.private, {}, None, 1)
        job.close.assert_called_once()
        self.assertEqual(process.wait.call_count, 2)

    @unittest.skipUnless(os.name == "nt", "requires Windows Job Objects")
    def test_windows_job_reaps_grandchild_after_parent_exits_normally(self):
        pid_file = self.root / "grandchild.pid"
        grandchild = "import time; time.sleep(60)"
        script = f"import subprocess,sys; from pathlib import Path; child=subprocess.Popen([sys.executable,'-c',{grandchild!r}]); Path({str(pid_file)!r}).write_text(str(child.pid))"
        self.assertEqual(self.invoke(script)[0], 0)
        kernel = launcher.ctypes.WinDLL("kernel32", use_last_error=True)
        kernel.OpenProcess.argtypes = [launcher.ctypes.c_uint32, launcher.ctypes.c_int, launcher.ctypes.c_uint32]
        kernel.OpenProcess.restype = launcher.ctypes.c_void_p
        kernel.WaitForSingleObject.argtypes = [launcher.ctypes.c_void_p, launcher.ctypes.c_uint32]
        kernel.CloseHandle.argtypes = [launcher.ctypes.c_void_p]
        handle = kernel.OpenProcess(0x00100000, False, int(pid_file.read_text()))
        if handle:
            try:
                self.assertEqual(kernel.WaitForSingleObject(handle, 1000), 0)
            finally:
                kernel.CloseHandle(handle)
        else:
            self.assertEqual(launcher.ctypes.get_last_error(), 87)

    def test_cloud_credentials_only_reach_fixture_lifecycle(self):
        child = launcher.child_environment(self.environment, "mini", self.runner)
        self.assertNotIn("HETZNER_API_TOKEN", child)
        child = launcher.child_environment(self.environment, "hetzner-up", self.runner)
        self.assertEqual(child["HETZNER_API_TOKEN"], SYNTHETIC)
        self.assertNotIn("TORTURER_READ_KEY", child)


class TemporaryRootAliasTests(unittest.TestCase):
    @unittest.skipIf(os.name == "nt", "POSIX temporary-root symlink")
    def test_fixture_checks_use_canonical_temporary_roots(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            real = root / "real"
            real.mkdir()
            alias = root / "alias"
            alias.symlink_to(real, target_is_directory=True)
            for name in (
                "test_existing_cache_verifies_only_root_without_rewriting_acl",
                "test_bundle_retains_complete_output_and_each_candidate_invocation",
                "test_workspace_temp_is_rejected",
            ):
                with self.subTest(case=name):
                    case = PrivateLauncherTests(name)
                    result = unittest.TestResult()
                    with patch.object(tempfile, "tempdir", str(alias)):
                        case.run(result)
                    self.assertEqual(result.testsRun, 1)
                    self.assertEqual(result.errors, [])
                    self.assertEqual(result.failures, [])
                    self.assertEqual(result.skipped, [])
                    temporary = Path(case.temporary.name)
                    self.assertEqual(temporary.parent, alias)
                    self.assertEqual(case.root, temporary.resolve())
                    self.assertNotEqual(temporary, case.root)
                    self.assertFalse(temporary.exists())
                    self.assertFalse(case.root.exists())
                    self.assertTrue(real.is_dir())
                    self.assertTrue(alias.is_symlink())
                    self.assertEqual(list(real.iterdir()), [])


def event(action, test=None, output=None, package="core/x", **extra):
    record = {"Action": action, "Package": package}
    if test is not None:
        record["Test"] = test
    if output is not None:
        record["Output"] = output
    record.update(extra)
    return json.dumps(record)


def go_json_test(name, lines, *, package="core/x", result="fail", elapsed=0.42):
    """Events of one Go test as `go test -json` reports them."""
    events = [event("run", name, package=package), event("output", name, f"=== RUN   {name}\n", package)]
    events += [event("output", name, line + "\n", package) for line in lines]
    if result:
        events.append(event("output", name, f"--- {result.upper()}: {name} ({elapsed:.2f}s)\n", package))
        events.append(event(result, name, package=package, Elapsed=elapsed))
    return events


def fragments(value, size=6):
    value = str(value)
    if len(value) <= size:
        return {value}
    return {value[index:index + size] for index in range(len(value) - size + 1)}


WIREGUARD_KEY = base64.b64encode(bytes(range(7, 39))).decode()           # 44 characters with '='
REALITY_KEY = base64.urlsafe_b64encode(bytes(range(91, 123))).decode().rstrip("=")  # 43 characters
SUBSCRIPTION = base64.b64encode(("\n".join(
    f"vless://5e0c{index:04d}-9a1b-4c2d-8e3f-a0b1c2d3e4f5@qzsub{index}-host.ru:443?pbk={REALITY_KEY}#node{index}"
    for index in range(3)) + "\n").encode()).decode()
SUBSCRIPTION_LINES = [SUBSCRIPTION[index:index + 76] for index in range(0, 76 * 3, 76)]
PEM_BODY = [base64.b64encode(bytes((index * 7 + offset * 13) % 256 for offset in range(48))).decode() for index in range(3)]
OPENSSH_BODY = ["b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtzc2gtZW",
                "QyNTUxOQAAACBqZXJhbmRvbXF6b3BlbnNzaGJvZHl2YWx1ZTEyMzQ1Njc4OTBhYmNkZWZn"]
HETZNER_TOKEN = "Zq7Rk2Lm9Xc4Vb8Nt1Hy6Jp3Wd5Fs0Ge" * 2
VMESS = base64.b64encode(json.dumps({"add": "qzvmess-host.com", "id": "0d9c7b6a-5f4e-4d3c-9b2a-1f0e9d8c7b6a",
                                     "port": 443, "ps": "qzvmessname"}).encode()).decode()
SS_USERINFO = base64.urlsafe_b64encode(b"chacha20-ietf-poly1305:qzSsPassword9").decode().rstrip("=")
GITHUB_STYLE_TOKEN = "ghp_Qz12ab34CD56ef78GH90ij12KL34mn56OP78"

# Each form is (lines a failing test prints, secret parts that must not appear).
SECRET_FORMS = {
    "https link": (["source=https://sub.qzvpn-host.ru/api/v1/client/subscribe?token=QzTokVal8812xx"],
                   ["qzvpn-host", "QzTokVal8812xx", "client/subscribe"]),
    "http link": (["fetch http://qzplain-host.net:8080/path/qzsecretpath failed"], ["qzplain-host", "qzsecretpath"]),
    "vless link": ([f"vless://3f1c9a2e-5b7d-4e8f-9a0b-1c2d3e4f5a6b@95.216.10.20:443?security=reality&pbk={REALITY_KEY}&sid=a1b2c3d4e5f60718#qzname"],
                   ["3f1c9a2e-5b7d", "95.216.10.20", REALITY_KEY, "a1b2c3d4e5f60718", "qzname"]),
    "vmess link": ([f"vmess://{VMESS}"], [VMESS]),
    "trojan link": (["trojan://qzTrjPass77@qztrj-host.org:443"], ["qzTrjPass77", "qztrj-host"]),
    "shadowsocks link": ([f"ss://{SS_USERINFO}@1.2.3.4:8388#qztag"], [SS_USERINFO, "1.2.3.4", "qztag"]),
    "ssconf link": (["ssconf://qzsscf-host.com/qzkeyfile.json"], ["qzsscf-host", "qzkeyfile"]),
    "hysteria2 link": (["hysteria2://qzHyPass@qzhy-host.net:443/?sni=qzsni-name.com"], ["qzHyPass", "qzhy-host", "qzsni-name"]),
    "hy2 link": (["hy2://qzHy2Pass@203.0.114.9:443"], ["qzHy2Pass", "203.0.114.9"]),
    "tuic link": (["tuic://7a6b5c4d-3e2f-4a1b-9c8d-7e6f5a4b3c2d:qzTuicPw@qztuic-host.net:443"], ["7a6b5c4d-3e2f", "qzTuicPw", "qztuic-host"]),
    "socks5 link": (["proxy socks5://qzuser:qzSocksPw@qzsocks-host.com:1080 refused"], ["qzSocksPw", "qzsocks-host"]),
    "trusttunnel link": (["tt://qzTtUser:qzTtPw@qztt-host.com:443"], ["qzTtUser", "qzTtPw", "qztt-host"]),
    "wireguard link": ([f"wireguard://{WIREGUARD_KEY}@qzwg-host.com:51820"], [WIREGUARD_KEY, "qzwg-host"]),
    "json escaped link": (['{"url":"https:\\/\\/qzjson-host.com\\/sub?token=qzJsonTok55"}'], ["qzjson-host", "qzJsonTok55"]),
    "unicode escaped query": (["got https://qzamp-host.com/s?a=1\\u0026token=qzAmpTok66"], ["qzamp-host", "qzAmpTok66"]),
    "go quoted link": (['got "https://qzquote-host.com/x?token=qzQuoteTok7", want ""'], ["qzquote-host", "qzQuoteTok7"]),
    "percent encoded link": (["link=https%3A%2F%2Fqzpct-host.com%2Fsub%3Ftoken%3DqzPctTok88"], ["qzpct-host", "qzPctTok88"]),
    "subscription body": (SUBSCRIPTION_LINES, SUBSCRIPTION_LINES),
    "wireguard key": ([f"private key {WIREGUARD_KEY} rejected"], [WIREGUARD_KEY]),
    "reality key": ([f"public {REALITY_KEY} mismatch"], [REALITY_KEY]),
    "short id": (["short a1b2c3d4e5f60718 rejected"], ["a1b2c3d4e5f60718"]),
    "uuid": (["client 3f1c9a2e-5b7d-4e8f-9a0b-1c2d3e4f5a6b unknown"], ["3f1c9a2e-5b7d-4e8f-9a0b-1c2d3e4f5a6b"]),
    "jwt": (["bearer eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJxeiJ9.qzSigPart1234567 expired"], ["eyJhbGciOiJIUzI1NiJ9", "qzSigPart1234567"]),
    "github token": ([f"using {GITHUB_STYLE_TOKEN} now"], [GITHUB_STYLE_TOKEN]),
    "hetzner token": ([f"api {HETZNER_TOKEN} denied"], [HETZNER_TOKEN]),
    "token after an unlisted key": ([f"settings={HETZNER_TOKEN[:40]}"], [HETZNER_TOKEN[:40]]),
    "authorization header": (["Authorization: Bearer qzBearerTok99"], ["qzBearerTok99"]),
    "password assignment": (["password=qzPwValue1 retry"], ["qzPwValue1"]),
    "json password": (['{"password": "qzPwJson2"}'], ["qzPwJson2"]),
    "toml password": (['password = "qzPwToml3"'], ["qzPwToml3"]),
    "yaml uuid": (["uuid: qzYamlUuidVal4"], ["qzYamlUuidVal4"]),
    "cli token": (["run --token=qzCliTok5 --verbose"], ["qzCliTok5"]),
    "pem private key": (["-----BEGIN PRIVATE KEY-----", *PEM_BODY, "-----END PRIVATE KEY-----", "after pem"], PEM_BODY),
    "openssh private key": (["-----BEGIN OPENSSH PRIVATE KEY-----", *OPENSSH_BODY, "-----END OPENSSH PRIVATE KEY-----"], OPENSSH_BODY),
    "ssh public key": (["ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIQzSshPubKeyBody0123456789abcdefXYZ qz@laptop"],
                       ["AAAAC3NzaC1lZDI1NTE5AAAAIQzSshPubKeyBody"]),
    "public ipv4": (["dial 95.216.10.20 failed"], ["95.216.10.20"]),
    "public ipv4 with port": (["resolver 8.8.8.8:53 timeout"], ["8.8.8.8"]),
    "full ipv6": (["peer 2a01:04f8:0c17:1a2b:0000:0000:0000:0001 down"], ["2a01:04f8:0c17:1a2b"]),
    "compressed ipv6": (["peer 2a01:4f8:c17:1a2b::1 down"], ["2a01:4f8:c17:1a2b"]),
    "bracketed ipv6": (["dial [2a01:4f8::1]:443 refused"], ["2a01:4f8::1"]),
    "mapped public ipv6": (["peer ::ffff:95.216.10.21 down"], ["95.216.10.21"]),
    "hostname with port": (["dial vpn.qzprovider.ru:443 refused"], ["qzprovider"]),
    "uppercase hostname": (["lookup VPN.QZPROVIDER.COM failed"], ["QZPROVIDER"]),
    "capitalised suffix": (["lookup customer-token.Com: no such host"], ["customer-token"]),
    "trailing dot fqdn": (["lookup qzfqdn-host.net. failed"], ["qzfqdn-host"]),
    "punycode host": (["lookup qzidn.xn--p1ai failed"], ["qzidn"]),
    "email": (["owner qzuser@qzmail-host.com"], ["qzuser", "qzmail-host"]),
    "userinfo": (["dial qzui:qzUiPass@qzui-host.com:443"], ["qzUiPass", "qzui-host"]),
}

OVERSIZED_SCRIPT = r'''import json,sys
w=sys.stdout.write
def ev(a,t=None,o=None,**x):
    r={"Action":a,"Package":"core/x"}
    if t: r["Test"]=t
    if o is not None: r["Output"]=o
    r.update(x); w(json.dumps(r)+"\n")
ev("run","TestHuge")
for i in range(200000): ev("output","TestHuge",f"    huge_test.go:1: line {i}\n")
ev("output","TestHuge","    huge_test.go:2: " + "x"*(2*1024*1024) + "\n")
ev("fail","TestHuge",Elapsed=1.0)
for n in range(120):
    ev("run",f"TestMany{n:03d}"); ev("output",f"TestMany{n:03d}","    many_test.go:9: "+"word "*80+"\n"); ev("fail",f"TestMany{n:03d}",Elapsed=0.1)
ev("fail",Elapsed=9.0)
sys.stdout.flush()
raise SystemExit(1)
'''

REAL_GO_TESTS = '''package realgo

import (
    "testing"
    "time"
)

func TestRealFail(t *testing.T) { t.Errorf("dial 95.216.10.20:443 for vpn.qzreal-host.ru: refused") }

func TestRealTable(t *testing.T) {
    t.Run("vless://qzuser@95.216.10.21:443", func(t *testing.T) { t.Error("bad link") })
    t.Run("plain_case", func(t *testing.T) {})
}

func TestRealPanic(t *testing.T) {
    var value *int
    _ = *value
}

func TestRealHang(t *testing.T) { time.Sleep(time.Minute) }
'''


class PublicFailureDetailsTests(LauncherFixture):
    def publish(self, lines, *, code=1, label="go-native-runtime", environment=None, timeout=15, before_exit=""):
        data = self.root / f"fixture-{len(list(self.root.glob('fixture-*')))}.bin"
        payload = lines if isinstance(lines, bytes) else ("\n".join(lines) + "\n").encode()
        data.write_bytes(payload)
        script = (f"import sys,time; sys.stdout.buffer.write(open({str(data)!r},'rb').read()); sys.stdout.flush(); "
                  f"{before_exit}raise SystemExit({code})")
        result, output = self.invoke(script, label=label, environment=environment, timeout=timeout)
        return result, output, output.splitlines()[1:-2]

    def assertNoFragments(self, output, secret, size=6):
        found = sorted(fragment for fragment in fragments(secret, size) if fragment in output)
        self.assertEqual(found, [], f"fragments of {secret!r} were published")

    def raw_log(self):
        log, = self.runner.glob("torturer-logs-*/raw.log")
        return log.read_text(errors="replace")

    def test_go_json_failing_test_publishes_name_and_tail(self):
        lines = [f"    session_test.go:{index}: step {index} ok" for index in range(40)]
        lines.append('    session_test.go:99: status = "stopping", want "stopped"')
        code, output, details = self.publish([event("start"), *go_json_test("TestStartStop", lines),
                                              event("output", output="FAIL\tcore/x\t0.5s\n"), event("fail", Elapsed=0.5)])
        self.assertEqual(code, 1)
        self.assertIn("[torturer] go-native-runtime: FAIL core/x TestStartStop (0.42s)", details)
        excerpt = [line for line in details if line.startswith("[torturer]   | ")]
        self.assertEqual(excerpt[-1], '[torturer]   |     session_test.go:99: status = "stopping", want "stopped"')
        self.assertIn("earlier lines omitted", output)
        self.assertNotIn("step 0 ok", output)
        self.assertLessEqual(len(excerpt), 26)
        self.assertNotIn("=== RUN", output)
        self.assertNotIn("--- FAIL", output)
        self.assertEqual(details[0], "[torturer] go-native-runtime: 1 failures found, details for 1")

    def test_go_text_failing_test_publishes_name_and_tail(self):
        code, output, details = self.publish([
            "[source-checks] $ go test -v -count=1 ./x", "=== RUN   TestParA", "=== PAUSE TestParA",
            "=== RUN   TestParB", "=== PAUSE TestParB", "=== CONT  TestParA", "    p_test.go:3: a1",
            "=== CONT  TestParB", "    p_test.go:4: b1", "    p_test.go:4: b2", "--- PASS: TestParB (0.01s)",
            "=== NAME  TestParA", "    p_test.go:3: a-fail", "--- FAIL: TestParA (0.02s)", "FAIL",
            "FAIL\tcore/x\t0.184s", "FAIL"])
        self.assertEqual(code, 1)
        self.assertIn("[torturer] go-native-runtime: FAIL core/x TestParA (0.02s)", details)
        self.assertIn("[torturer]   |     p_test.go:3: a1", details)
        self.assertIn("[torturer]   |     p_test.go:3: a-fail", details)
        published = "\n".join(details)
        self.assertNotIn("b1", published)
        self.assertNotIn("TestParB", published)

    @staticmethod
    def mutation_result(**changes):
        return json.dumps({"kind": "dobbyvpn.go-mutation.v1", "outcome": "rejected",
                           "package": "core/x", "test": "TestControl", **changes})

    @staticmethod
    def mutation_failure():
        return ["=== RUN   TestControl", "    control_test.go:12: controlled failure",
                "--- FAIL: TestControl (0.00s)", "FAIL", "FAIL core/x 0.01s"]

    def test_verified_negative_control_does_not_mask_later_harness_error(self):
        lines = [*self.mutation_failure(), self.mutation_result(),
                 "E: Failed to fetch Ubuntu package indexes", "apt update exited with status 100"]
        code, output, _ = self.publish(lines)
        self.assertEqual(code, 1)
        self.assertNotIn("FAIL core/x TestControl", output)
        self.assertIn("no test failure recognised; harness tail", output)
        self.assertIn("apt update exited with status 100", output)
        self.assertIn("--- FAIL: TestControl", self.raw_log())

    def test_unverified_or_incomplete_mutation_remains_visible(self):
        for changes in (None, {"outcome": "survived"}, {"package": "core/y"}, {"test": "TestOther"}):
            with self.subTest(changes=changes):
                parser = launcher._Parser()
                lines = self.mutation_failure()
                if changes is not None:
                    lines.append(self.mutation_result(**changes))
                for line in lines:
                    parser.feed((line + "\n").encode())
                self.assertEqual([failure.name for failure in parser.finish()], ["TestControl"])
        parser = launcher._Parser()
        for line in [*self.mutation_failure()[:-1], self.mutation_result()]:
            parser.feed((line + "\n").encode())
        self.assertEqual([failure.name for failure in parser.finish()], ["TestControl"])

    def test_marker_cannot_acknowledge_an_earlier_or_multi_test_invocation(self):
        for extra in (["=== RUN   TestNext"],
                      ["=== RUN   TestOther", "--- FAIL: TestOther (0.00s)", "FAIL core/x 0.01s"]):
            with self.subTest(extra=extra):
                parser = launcher._Parser()
                for line in [*self.mutation_failure(), *extra, self.mutation_result()]:
                    parser.feed((line + "\n").encode())
                self.assertIn("TestControl", [failure.name for failure in parser.finish()])

    def test_mutation_acknowledgement_preserves_real_failure_of_same_test(self):
        parser = launcher._Parser()
        for line in [*self.mutation_failure(), *self.mutation_failure(), self.mutation_result(),
                     *self.mutation_failure()]:
            parser.feed((line + "\n").encode())
        self.assertEqual([failure.name for failure in parser.finish()], ["TestControl", "TestControl"])

    def test_failing_subtest_reports_leaf_and_hides_data_bearing_name(self):
        name = f"TestParse/vless://3f1c9a2e-5b7d-4e8f-9a0b-1c2d3e4f5a6b@95.216.10.20:443?pbk={REALITY_KEY}#n"
        events = [event("run", "TestParse"), event("output", "TestParse", "=== RUN   TestParse\n")]
        events += go_json_test("TestParse/valid_case", [], result="pass")
        events += go_json_test(name, ["    parse_test.go:30: rejected"])
        events += [event("output", "TestParse", "--- FAIL: TestParse (0.42s)\n"), event("fail", "TestParse", Elapsed=0.42)]
        code, output, details = self.publish(events)
        self.assertIn("[torturer] go-native-runtime: FAIL core/x TestParse/<subtest-2> (0.42s)", details)
        self.assertFalse(any(line.endswith(" TestParse (0.42s)") for line in details))
        for secret in ("3f1c9a2e", "95.216.10.20", REALITY_KEY, "vless"):
            self.assertNoFragments(output, secret)

    def test_data_bearing_subtest_names_get_stable_ordinals(self):
        # R-C: table cases named after data show their table position, never a redacted name.
        children = ["valid_case", "https://qzsub-host.ru/s?token=qzTok1", "95.216.10.20:443", "192.168.1.1",
                    "qzcase-host.ru", "example.com", "token_" + HETZNER_TOKEN[:24], "short_name"]
        events = [event("run", "TestTable")]
        for child in children:
            events += go_json_test(f"TestTable/{child}", ["    table_test.go:9: mismatch"],
                                   result="pass" if child == "valid_case" else "fail")
        events.append(event("fail", "TestTable", Elapsed=0.42))
        text = ["=== RUN   TestText", *[f"=== RUN   TestText/{child}" for child in children[:3]],
                "--- FAIL: TestText (0.00s)", "    --- PASS: TestText/valid_case (0.00s)",
                f"    --- FAIL: TestText/{children[1]} (0.00s)", f"    --- FAIL: TestText/{children[2]} (0.00s)",
                "FAIL\tcore/y\t0.1s"]
        code, output, details = self.publish(events + text)
        headers = [line for line in details if " FAIL " in line]
        self.assertEqual(headers, [
            "[torturer] go-native-runtime: FAIL core/x TestTable/<subtest-2> (0.42s)",
            "[torturer] go-native-runtime: FAIL core/x TestTable/<subtest-3> (0.42s)",
            "[torturer] go-native-runtime: FAIL core/x TestTable/<subtest-4> (0.42s)",
            "[torturer] go-native-runtime: FAIL core/x TestTable/<subtest-5> (0.42s)",
            "[torturer] go-native-runtime: FAIL core/x TestTable/<subtest-6> (0.42s)",
            "[torturer] go-native-runtime: FAIL core/x TestTable/<subtest-7> (0.42s)",
            "[torturer] go-native-runtime: FAIL core/x TestTable/short_name (0.42s)",
            "[torturer] go-native-runtime: FAIL core/y TestText/<subtest-2> (0.00s)",
            "[torturer] go-native-runtime: FAIL core/y TestText/<subtest-3> (0.00s)",
        ])
        for secret in ("qzsub-host", "qzTok1", "95.216.10.20", "192.168.1.1", "qzcase-host", HETZNER_TOKEN[:24]):
            self.assertNoFragments(output, secret)

    def test_panic_inside_test_shows_panic_head_and_first_goroutine_only(self):
        lines = ["    engine_test.go:10: starting", "panic: runtime error: invalid memory address or nil pointer dereference",
                 "[signal SIGSEGV: segmentation violation code=0x2 addr=0x0 pc=0x102a602c4]", "",
                 "goroutine 42 [running]:", "core/x.(*Engine).Close(...)", "\t/w/core/x/engine.go:211 +0x1c",
                 "core/x.TestClose(0x4c6511fe6248?)", "\t/w/core/x/engine_test.go:12 +0x4", ""]
        for number in range(30):
            lines += [f"goroutine {100 + number} [select]:", f"core/x.worker{number}()", "\t/w/core/x/worker.go:5 +0x10", ""]
        code, output, details = self.publish(go_json_test("TestClose", lines))
        self.assertIn("[torturer] go-native-runtime: FAIL core/x TestClose (0.42s)", details)
        self.assertIn("[torturer]   | panic: runtime error: invalid memory address or nil pointer dereference", details)
        self.assertIn("[torturer]   | goroutine 42 [running]:", details)
        self.assertIn("[torturer]   |   /w/core/x/engine.go:211 +0x1c", details)
        self.assertIn("other goroutines omitted", output)
        self.assertNotIn("goroutine 101 [", output)

    def test_panic_outside_any_test_is_package_panic(self):
        code, output, details = self.publish([
            event("start"), event("output", output="panic: init failed: missing fixture\n"),
            event("output", output="\n"), event("output", output="goroutine 1 [running]:\n"),
            event("output", output="core/x.init.0()\n"), event("output", output="FAIL\tcore/x\t0.01s\n"),
            event("fail", Elapsed=0.01)], code=1)
        self.assertIn("[torturer] go-native-runtime: PANIC core/x (no test name)", details)
        self.assertIn("[torturer]   | panic: init failed: missing fixture", details)

    def test_go_timeout_names_running_tests(self):
        events = go_json_test("TestOther", ["    other_test.go:4: waiting"], result=None)
        events += go_json_test("TestHang", ["panic: test timed out after 2m0s", "\trunning tests:",
                                            "\t\tTestHang (2m0s)", "\t\tTestOther (1m59s)", "",
                                            "goroutine 35 [running]:", "testing.(*M).startAlarm.func1()"], result=None)
        events += [event("output", output="FAIL\tcore/x\t120.1s\n"), event("fail", Elapsed=120.1)]
        code, output, details = self.publish(events)
        self.assertIn("[torturer] go-native-runtime: TIMEOUT core/x TestHang", details)
        self.assertIn("[torturer] go-native-runtime: TIMEOUT core/x TestOther", details)
        self.assertIn("[torturer]   | panic: test timed out after 2m0s", details)
        self.assertNotIn("INCOMPLETE", output)

    def test_launcher_deadline_reports_incomplete_tests_from_partial_log(self):
        lines = [event("start"), *go_json_test("TestFast", [], result="pass"),
                 *go_json_test("TestSlow", ["    slow_test.go:8: waiting for 95.216.10.20"], result=None)]
        code, output, details = self.publish(lines, code=0, timeout=1, before_exit="time.sleep(30); ")
        self.assertEqual(code, 124)
        self.assertIn("[torturer] go-native-runtime: INCOMPLETE core/x TestSlow", details)
        self.assertIn("[torturer]   |     slow_test.go:8: waiting for [ip]", details)
        self.assertNotIn("TestFast", output)
        self.assertIn("reason=COMMAND_TIMEOUT", output.splitlines()[-2])

    def test_windows_exec_wrapper_deadline_is_recognised(self):
        lines = [*go_json_test("TestWindowsCacheRefresh", ["    cache_test.go:88: refreshing"], result=None),
                 "[windows-go-test-exec] inherited command deadline expired; Go test child was terminated after 12.0 seconds",
                 "Traceback (most recent call last):",
                 '  File "C:\\a\\torturer\\source_tests\\windows_go_test_exec.py", line 67, in main',
                 "    result = subprocess.run(", "             ^^^^^^^^^^^^^^^",
                 "subprocess.TimeoutExpired: Command '['x.test.exe']' timed out after 12 seconds"]
        code, output, details = self.publish(lines, code=124, label="windows-mutations")
        self.assertIn("[torturer] windows-mutations: INCOMPLETE core/x TestWindowsCacheRefresh", details)
        self.assertIn("inherited command deadline expired", output)
        self.assertIn('windows_go_test_exec.py", line 67, in main', output)
        self.assertNotIn("subprocess.run(", output)
        self.assertNotIn("^^^", output)

    def test_build_failure_json_and_text(self):
        build = "core/b [core/b.test]"
        json_lines = [json.dumps({"ImportPath": "", "Action": "build-output", "Output": "WORK=/tmp/go-build1\n"}),
                      json.dumps({"ImportPath": build, "Action": "build-output",
                                  "Output": "cat >/tmp/go-build1/b123/importcfg << 'EOF' # internal\n# import config\npackagefile testing=/x/testing.a\nEOF\n"}),
                      json.dumps({"ImportPath": build, "Action": "build-output", "Output": "cd /w/core/b\n"}),
                      json.dumps({"ImportPath": build, "Action": "build-output", "Output": "/usr/local/go/pkg/tool/darwin_arm64/compile -o $WORK/b123/_pkg_.a\n"}),
                      json.dumps({"ImportPath": build, "Action": "build-output", "Output": "# core/b [core/b.test]\n"}),
                      json.dumps({"ImportPath": build, "Action": "build-output", "Output": "./b_test.go:3:31: declared and not used: x\n"}),
                      json.dumps({"ImportPath": build, "Action": "build-fail"}),
                      event("start", package="core/b"), event("output", output="FAIL\tcore/b [build failed]\n", package="core/b"),
                      event("fail", package="core/b", Elapsed=0, FailedBuild=build)]
        text_lines = ["# core/c [core/c.test]", "./c_test.go:7:2: undefined: helper",
                      "FAIL\tcore/c [build failed]", "FAIL"]
        code, output, details = self.publish(json_lines + text_lines)
        self.assertIn("[torturer] go-native-runtime: BUILD core/b", details)
        self.assertIn("[torturer]   | ./b_test.go:3:31: declared and not used: x", details)
        self.assertIn("[torturer] go-native-runtime: BUILD core/c", details)
        self.assertIn("[torturer]   | ./c_test.go:7:2: undefined: helper", details)
        for trace in ("importcfg", "packagefile", "WORK=", "/pkg/tool/", "cd /w"):
            self.assertNotIn(trace, output)

    def test_race_report_head_is_kept(self):
        lines = ["==================", "WARNING: DATA RACE", "Write at 0x00c000123456 by goroutine 7:",
                 "  core/x.(*Cache).Set()", "      /w/core/x/cache.go:40 +0x64", "",
                 "Previous read at 0x00c000123456 by goroutine 8:", "  core/x.(*Cache).Get()", "==================",
                 *[f"    cache_test.go:{index}: iteration" for index in range(40)],
                 "    testing.go:1490: race detected during execution of test"]
        code, output, details = self.publish(go_json_test("TestCacheRace", lines))
        self.assertIn("[torturer] go-native-runtime: FAIL core/x TestCacheRace (0.42s)", details)
        self.assertIn("[torturer]   | WARNING: DATA RACE", details)
        self.assertIn("[torturer]   | Write at 0x00c000123456 by goroutine 7:", details)
        self.assertIn("[torturer]   |     testing.go:1490: race detected during execution of test", details)

    def test_package_failure_without_failing_test(self):
        code, output, details = self.publish([*go_json_test("TestA", [], result="pass"),
                                              event("output", output="setup: fixture missing, exiting\n"),
                                              event("output", output="FAIL\tcore/x\t0.02s\n"), event("fail", Elapsed=0.02)])
        self.assertIn("[torturer] go-native-runtime: PACKAGE core/x", details)
        self.assertIn("[torturer]   | setup: fixture missing, exiting", details)

    def test_every_secret_form_is_redacted_in_public_output_but_kept_in_raw_log(self):
        for name, (lines, secrets_) in SECRET_FORMS.items():
            with self.subTest(form=name):
                for log in self.runner.glob("torturer-logs-*"):
                    shutil.rmtree(log)
                code, output, details = self.publish(go_json_test("TestSecretForm", [f"    form_test.go:7: {line}" for line in lines]))
                self.assertIn("FAIL core/x TestSecretForm", output)
                raw = "\n".join(json.loads(record).get("Output", "") for record in self.raw_log().splitlines())
                for secret in secrets_:
                    self.assertNoFragments(output, secret)
                    self.assertIn(secret, raw)
        code, output, _ = self.publish(go_json_test("TestZoned", ["    zone_test.go:3: link fe80::1%eth0 up"]))
        self.assertIn("link fe80::1%eth0 up", output)

    def test_operational_text_survives_redaction(self):
        kept = ("TestWindowsUnderlyingDNSWithNetworkGuard", "core/sessionapi/runtime/internal", "routing_test.go:42",
                "<torturer>/source_tests/checks.py:702", "source_tests/windows_go_test_exec",
                "/Applications/DobbyVPN.app/Contents", "errors_test.go", "context.DeadlineExceeded", "net.OpError",
                "java.io.IOException", "version 1.26.10", "127.0.0.1:8080", "[::1]:53", "10.0.0.2/24", "198.18.0.1",
                "example.com", "api.test", "0xc000123456", "12:30:45", "duration=1.5s", "+0x1c", "fe80::1%eth0",
                "connection refused", "got 3, want 4", "exit status 1", "testing.tRunner(0xc000123456, 0x1)")
        for text in kept:
            with self.subTest(text=text):
                self.assertEqual(launcher.redact_line(text)[0], text)

    def test_ported_product_redaction_cases(self):
        # core/log/redact_test.go TestRedactText. Differences are deliberate:
        # typed placeholders, kept schemes, kept private/special/reserved
        # addresses (decision D2), kept file names, and lines with a secret
        # keyword withheld whole (owner decision 07.12).
        cases = (
            ("Loading subscription revision=104 source=https://example.test/sub?token=SYNTHETIC_SECRET&id=7",
             launcher.WITHHELD_LINE),
            ("Loading subscription revision=104 source=https://example.test/sub?q=SYNTHETIC_VALUE&n=7",
             "Loading subscription revision=104 source=https://[url]"),
            ("peer=2001:db8::", "peer=2001:db8::"), ("peer=fe80::1.", "peer=fe80::1."), ("peer=3fff::1", "peer=[ip]"),
            ("peer=[fe80::1]:443", "peer=[fe80::1]:443"), ("loopback ::1", "loopback ::1"),
            ("link-local fe80::1%eth0", "link-local fe80::1%eth0"), ("[fe80::1%eth0]:443", "[fe80::1%eth0]:443"),
            ("tcp:10.20.30.40:443", "tcp:10.20.30.40:443"), ("tcp:95.216.10.20:443", "tcp:[ip]:443"),
            ("server=tunnel.example.net:443", "server=tunnel.example.net:443"),
            ("server=tunnel.qz-provider.net:443", "server=[host]:443"),
            ("server=tunnel.example.xn--p1ai:443", "server=[host]:443"),
            ("server=tunnel.example.XN--P1AI:443", "server=[host]:443"), ("mac=aa:bb:cc:dd:ee:ff", "mac=[mac]"),
            ("lookup customer-token.Com: no such host (DNS_ERROR)", launcher.WITHHELD_LINE),
            ("lookup customer-vpn.Com: no such host (DNS_ERROR)", "lookup [host]: no such host (DNS_ERROR)"),
            ("TLS x509: certificate is valid for cert-secret.Org, not customer-token.Com (TLS_ERROR)", launcher.WITHHELD_LINE),
            ("TLS x509: certificate is valid for cert-edge.Org, not customer-vpn.Com (TLS_ERROR)",
             "TLS x509: certificate is valid for [host], not [host] (TLS_ERROR)"),
            ("server=customer-token.COM:443", launcher.WITHHELD_LINE), ("server=customer-vpn.COM:443", "server=[host]:443"),
            ("net.OpError: lookup customer-vpn.Com: no such host (DNS_ERROR)",
             "net.OpError: lookup [host]: no such host (DNS_ERROR)"),
            ("net.Error java.lang.Exception pkg.IOError", "net.Error java.lang.Exception pkg.IOError"),
            ("net.OpError: dial tcp: connection refused", "net.OpError: dial tcp: connection refused"),
            ("java.net.UnknownHostException", "java.net.UnknownHostException"),
            ("java.io.IOException", "java.io.IOException"),
            ("javax.net.ssl.SSLHandshakeException", "javax.net.ssl.SSLHandshakeException"),
            ("12:30:45", "12:30:45"), ("ratio 1:2:3", "ratio 1:2:3"), ("version 1.26.10", "version 1.26.10"),
            ("duration=1.5s", "duration=1.5s"), ("config.json", "config.json"),
            ("phase=connect generation=2 session=abc123", launcher.WITHHELD_LINE),
            ("mapped ::ffff:192.168.0.1", "mapped ::ffff:192.168.0.1"), ("mapped ::ffff:95.216.10.20", "mapped [ip]"),
        )
        for text, expected in cases:
            with self.subTest(text=text):
                self.assertEqual(launcher.redact_line(text)[0], expected)

    def test_long_logical_line_is_redacted_whole_before_it_is_cut(self):
        # R-A: a secret that starts before the 240-character cut must not leave its prefix.
        pad = "    cut_test.go:5: " + "context " * 27
        secrets_ = {"github token": GITHUB_STYLE_TOKEN, "opaque key": WIREGUARD_KEY, "public ip": "95.216.10.20",
                    "host": "qzcut-host.ru", "link": "https://qzcutlink-host.ru/" + "p" * 80 + "?q=qzCutTok"}
        for name, secret in secrets_.items():
            for shift in range(0, 12, 3):
                with self.subTest(form=name, shift=shift):
                    line = pad[:len(pad) - shift] + secret + " tail " + "x " * 30
                    self.assertGreater(len(line), 240)
                    published = launcher.public_excerpt_line(line)
                    self.assertLessEqual(len(launcher.EXCERPT_PREFIX + published), launcher.LINE_CHARS)
                    self.assertRegex(published, r" \.\.\.\[\+[0-9]+ chars\]$")
                    self.assertNoFragments(published, secret.split("://")[-1])
        # Output fragments of one logical line are joined before redaction.
        code, output, _ = self.publish([
            event("run", "TestSplit"), event("output", "TestSplit", "    split_test.go:4: value " + GITHUB_STYLE_TOKEN[:14]),
            event("output", "TestSplit", GITHUB_STYLE_TOKEN[14:] + " end\n"), event("fail", "TestSplit", Elapsed=0.42)])
        self.assertIn("split_test.go:4: value [token] end", output)
        self.assertNoFragments(output, GITHUB_STYLE_TOKEN)

    def test_ci_secret_values_printed_by_tests_withhold_the_entry(self):
        # R-B: a CI secret value that survives the pattern rules still never reaches the log.
        values = {"GITHUB_TOKEN": "plainwordsecretvalue", "TORTURER_READ_KEY": "qz val/with+chars&more",
                  "HETZNER_API_TOKEN": "qzshortval1", "HETZNER_SSH_KEY": "", "GH_TOKEN": "abc",
                  "HETZNER_LOCATION": "fsn1"}
        environment = {**self.environment, **values}
        printed = {"TestRaw": "got plainwordsecretvalue",
                   "TestUrlEncoded": "rejected " + urllib.parse.quote(values["TORTURER_READ_KEY"], safe=""),
                   "TestBase64": "encoded " + base64.b64encode(values["HETZNER_API_TOKEN"].encode()).decode(),
                   "TestSubstring": "fragment wordsecr end", "TestShort": "location fsn1",
                   "TestClean": "abc ordinary failure"}
        events = []
        for name, text in printed.items():
            events += go_json_test(name, [f"    ci_test.go:3: {text}"])
        code, output, details = self.publish(events, environment=environment)
        self.assertEqual(code, 1)
        self.assertEqual(output.count("details withheld (matched a CI secret value)"), 5)
        self.assertIn("FAIL core/x TestClean", output)
        self.assertIn("abc ordinary failure", output)
        for name in ("TestRaw", "TestUrlEncoded", "TestBase64", "TestSubstring", "TestShort"):
            self.assertNotIn(name, output)
        for value in ("plainwordsecretvalue", "qz%20key", "cXpzaG9ydHZhbDE", "wordsecr"):
            self.assertNotIn(value, output)
        clean = self.publish(go_json_test("TestOnly", ["    a_test.go:1: abc"]), environment=environment)[1]
        self.assertNotIn("withheld (matched", clean)

    def test_ci_secret_snapshot_covers_every_stripped_secret(self):
        # R-B: the expectation comes from the stripping policy itself, not from a hand-written list.
        names = ["GITHUB_TOKEN", "GH_TOKEN", "GH_ENTERPRISE_TOKEN", "TORTURER_READ_KEY", "TORTURER_SECRET_URL",
                 "HETZNER_API_TOKEN", "HETZNER_SSH_KEY", "HETZNER_ANYTHING", "ACTIONS_RUNTIME_TOKEN",
                 "ACTIONS_ID_TOKEN_REQUEST_URL", "ACTIONS_OPAQUE", "SSH_AUTH_SOCK", "SSH_PRIVATE", "GIT_CONFIG_VALUE_0",
                 "GIT_ASKPASS", "git_lowercase", "PATH", "HOME", "LANG", "GOFLAGS", "RUNNER_OS"]
        environment = {name: f"value-of-{name.lower()}-qz" for name in names}
        for label in sorted(launcher.PUBLIC_DETAIL_LABELS):
            with self.subTest(label=label):
                child = launcher.child_environment(dict(environment), label, self.root)
                stripped = {name for name in names if child.get(name) != environment[name]}
                self.assertTrue({"GIT_CONFIG_VALUE_0", "TORTURER_SECRET_URL", "SSH_PRIVATE", "ACTIONS_OPAQUE",
                                 "HETZNER_ANYTHING"} <= stripped)
                snapshot = set(launcher.ci_secret_values(environment, label))
                self.assertEqual(snapshot, {environment[name] for name in stripped})

    def test_oversized_output_is_bounded(self):
        started = time.monotonic()
        code, output = self.invoke(OVERSIZED_SCRIPT, label="go-tests", timeout=120)
        self.assertLess(time.monotonic() - started, 60)
        details = output.splitlines()[1:-2]
        self.assertLessEqual(len(details), 300)
        self.assertLessEqual(len("\n".join(details).encode()), 48 * 1024)
        self.assertTrue(all(len(line) <= launcher.LINE_CHARS for line in details))
        self.assertTrue(output.isascii())
        self.assertIn("FAIL core/x TestHuge (1.00s)", output)
        self.assertIn("121 failures found, details for 10", output)
        headers = [line for line in details if " FAIL core/x Test" in line]
        self.assertLessEqual(len(headers), 50)
        self.assertNotIn("x" * 300, output)
        self.assertRegex(output, r"\.\.\. and [0-9]+ more failures|report truncated")

    def test_workflow_commands_and_terminal_controls_are_inert(self):
        lines = ["::error::injected", "::add-mask::x", "::set-output name=a::b", "::stop-commands::abc",
                 "::" + "0" * 64 + "::", "   ::warning::leading", "\x1b[31mred\x1b[0m text", "progress 10%\rprogress 100%",
                 "bidi \u202eevil\u202c text", "nul \x00 byte", "zero\u200bwidth", "caf\u00e9"]
        events = go_json_test("TestControls", [f"    ctl_test.go:1: {line}" for line in lines])
        raw = ("\n".join(events) + "\n").encode() + b"invalid \xff\xfe utf8\n" + b"::error::raw\n"
        code, output, details = self.publish(raw)
        self.assertTrue(output.isascii())
        for line in output.splitlines()[1:-1]:
            self.assertFalse(line.lstrip().startswith("::"), line)
            self.assertFalse(re.search(r"[\x00-\x08\x0b-\x1f\x7f]", line), repr(line))
        self.assertIn("red text", output)
        self.assertIn("progress 100%", output)
        self.assertNotIn("progress 10%", output)
        self.assertIn("caf\\u00e9", output)

    def test_hosted_labels_still_publish_only_fixed_tokens(self):
        events = go_json_test("TestHosted", ["    hosted_test.go:1: qzhosted detail"])
        for label in ("candidate", "cli", "mini", "hetzner-fetch"):
            with self.subTest(label=label):
                code, output, details = self.publish(events, label=label)
                self.assertEqual(code, 1)
                self.assertEqual(details, [])
                self.assertNotIn("TestHosted", output)

    def test_reporter_error_never_changes_exit_code_or_status(self):
        events = go_json_test("TestBroken", ["    broken_test.go:1: detail"])
        with patch.object(launcher, "public_failure_report", side_effect=RuntimeError("private reporter bug")):
            code, output, details = self.publish(events, code=3)
        self.assertEqual(code, 3)
        self.assertEqual(details, ["[torturer] go-native-runtime: failure details unavailable (reporter error)"])
        self.assertRegex(output.splitlines()[-2], r"FAIL \(exit=3, [0-9.]+s, reason=COMMAND_EXECUTION\)$")
        self.assertNotIn("private reporter bug", output)

    def test_python_unittest_failure_names_and_traceback_without_source(self):
        lines = ["test_y (pkg.mod.Suite.test_y) ... ok", "test_x (pkg.mod.Suite.test_x) ... FAIL", "",
                 "=" * 70, "FAIL: test_x (pkg.mod.Suite.test_x)", "-" * 70, "Traceback (most recent call last):",
                 '  File "/w/stage/.github/scripts/release/test_private.py", line 12, in test_x',
                 "    self.assertEqual(private_fixture_call(), 3)", "    ^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^^",
                 "AssertionError: 2 != 3", "", "-" * 70, "Ran 2 tests in 0.010s", "", "FAILED (failures=1)"]
        code, output, details = self.publish(lines, label="python-tests")
        self.assertIn("[torturer] python-tests: FAIL Suite.test_x", details)
        self.assertIn('test_private.py", line 12, in test_x', output)
        self.assertIn("AssertionError: 2 != 3", output)
        self.assertNotIn("private_fixture_call", output)

    def test_compiler_source_context_is_dropped(self):
        lines = ["/w/Sources/Foo.swift:12:9: error: cannot find 'k2' in scope", "10 |   func a() {",
                 '11 |     let k = "qzSwiftSourceSecret"', "12 |     print(k2)",
                 "   |           `- error: cannot find 'k2' in scope", "Foo.swift:20:5: error: old style",
                 '    let k = "qzOldStyleSource"', "        ^", "** BUILD FAILED **"]
        code, output, details = self.publish(lines, label="swift-unit", code=65)
        self.assertIn("Foo.swift:12:9: error: cannot find 'k2' in scope", output)
        self.assertIn("Foo.swift:20:5: error: old style", output)
        for source in ("qzSwiftSourceSecret", "qzOldStyleSource", "func a()", "print(k2)"):
            self.assertNotIn(source, output)

    def test_pem_without_end_withholds_rest_of_excerpt(self):
        code, output, details = self.publish(go_json_test("TestPem", [
            "    pem_test.go:3: loading", "-----BEGIN PRIVATE KEY-----", *PEM_BODY, "qzAfterPemLine detail"]))
        self.assertIn("[torturer]   | [pem]", details)
        self.assertNotIn("qzAfterPemLine", output)
        for body in PEM_BODY:
            self.assertNoFragments(output, body)

    def test_withheld_majority_drops_excerpt(self):
        lines = [f"    leak_test.go:{index}: PRIVATE KEY material {index}" for index in range(8)] + ["    leak_test.go:9: ok"]
        code, output, details = self.publish(go_json_test("TestLeaky", lines))
        self.assertIn("[torturer] go-native-runtime: FAIL core/x TestLeaky (0.42s) [details withheld]", details)
        self.assertNotIn("material", output)

    def test_withheld_failure_retains_safe_metadata(self):
        lines = [
            "    session_test.go:148: assert.Equal: password=qzCredentialValue9 got qzRawValue7 want qzExpected8",
            "    auto_retry_test.go:148: snapshot did not reach the expected state: {SessionID:qzPrivateValue9}",
            "    restore_intent_test.go:617: pending source = {Password:qzSourceValue9}",
            "    session_test.go:149: ok",
        ]
        formats = (
            go_json_test("TestSafeMetadata", lines),
            ["=== RUN   TestSafeMetadata", *lines, "--- FAIL: TestSafeMetadata (0.42s)", "FAIL\tcore/x\t0.5s"],
        )
        for records in formats:
            with self.subTest(format="json" if records[0].startswith("{") else "text"):
                code, output, details = self.publish(records)
                self.assertEqual(code, 1)
                self.assertIn("[torturer] go-native-runtime: FAIL core/x TestSafeMetadata (0.42s) [details withheld]", details)
                self.assertIn("[torturer]   | source=session_test.go:148 check=assert.Equal category=assertion", details)
                self.assertIn("[torturer]   | source=auto_retry_test.go:148", details)
                self.assertIn("[torturer]   | source=restore_intent_test.go:617", details)
                for value in ("qzCredentialValue9", "qzRawValue7", "qzExpected8", "qzPrivateValue9", "qzSourceValue9"):
                    self.assertNoFragments(output, value)

    def test_withheld_metadata_validates_locations_and_identifiers(self):
        cases = (
            ("/private/qzDirectory9/session_test.go:12:3", "require.NoError: password=hidden",
             "session_test.go:12:3 check=require.NoError category=assertion"),
            (r"C:\private\qzDirectory9\session_test.go:12", "context deadline exceeded: password=hidden",
             "session_test.go:12 category=timeout"),
            ("session_test.go:12", "context canceled: password=hidden", "session_test.go:12 category=canceled"),
            ("session_test.go:12", "panic: password=hidden", "session_test.go:12 category=panic"),
            ("session_test.go:12", "AssertionError: password=hidden", "session_test.go:12 category=assertion"),
            ("session_test.go:12", "WARNING: DATA RACE password=hidden", "session_test.go:12 category=data_race"),
            ("session_test.go:12", "check=qzUnknown9 category=qzCategory9 password=hidden", "session_test.go:12"),
            ("session_test.go:12", "context canceledExtra password=hidden", "session_test.go:12"),
            ("session_test.go:0", "password=hidden", None),
            ("session_test.go:12345678", "password=hidden", None),
            ("session_test.go:12:0", "password=hidden", None),
            ("../session_test.go:12", "password=hidden", None),
            (r"C:\private\..\session_test.go:12", "password=hidden", None),
            ("https://private/session_test.go:12", "password=hidden", None),
            ("private space/session_test.go:12", "password=hidden", None),
            ("sessión_test.go:12", "password=hidden", None),
            ("7Rk2Lm9Xc4Vb8Nt1Hy6Jp3Wd5Fs0Ge.go:12", "password=hidden", None),
            ("session_test.go:12", "password=hidden\r source_test.go:9: assert.Equal: password=hidden", None),
            ("missing-location", "password=hidden", None),
        )
        for location, message, expected in cases:
            with self.subTest(location=location, message=message):
                output = self.report("\n".join(go_json_test("TestLocation", [f"    {location}: {message}"])) + "\n")
                metadata = [line for line in output.splitlines() if line.startswith("[torturer]   | source=")]
                self.assertEqual(metadata, [] if expected is None else ["[torturer]   | source=" + expected])
                self.assertIn("[details withheld]", output)
                for value in ("qzDirectory9", "qzUnknown9", "qzCategory9", "hidden"):
                    self.assertNotIn(value, output)

    def test_withheld_metadata_is_bounded_and_scoped_to_each_failure(self):
        lines = [f"    session_test.go:{number}: password=hidden" for number in (1, 1, 2, 3, 4)]
        records = go_json_test("TestOne", lines)
        records += go_json_test("TestTwo", ["    other_test.go:9: password=hidden"])
        records += go_json_test("TestOne", ["    repeated_test.go:8: password=hidden"])
        output = self.report("\n".join(records) + "\n")
        metadata = [line for line in output.splitlines() if line.startswith("[torturer]   | source=")]
        self.assertEqual(metadata, [
            "[torturer]   | source=session_test.go:1",
            "[torturer]   | source=session_test.go:2",
            "[torturer]   | source=session_test.go:3",
            "[torturer]   | source=other_test.go:9",
            "[torturer]   | source=repeated_test.go:8",
        ])
        self.assertTrue(all(len(line) <= launcher.LINE_CHARS for line in output.splitlines()))

    def test_ci_secret_collision_with_metadata_withholds_whole_entry(self):
        for basename, value in (("sensitive_test.go", "sensitive"),
                                ("c2VjcmV0YWJj_test.go", "secretabc")):
            with self.subTest(basename=basename):
                records = go_json_test("TestMetadataCollision", [f"    {basename}:12: password=hidden"])
                output = self.report("\n".join(records) + "\n", {"GITHUB_TOKEN": value})
                self.assertIn("details withheld (matched a CI secret value)", output)
                self.assertNotIn("source=", output)
                self.assertNotIn("TestMetadataCollision", output)
                self.assertNotIn(basename, output)

    def test_protected_blocks_cannot_supply_withheld_metadata(self):
        blocks = (
            ["-----BEGIN PRIVATE KEY-----", "protected_test.go:5: password=hidden", "-----END PRIVATE KEY-----"],
            ["cat >/tmp/private <<'EOF'", "protected_test.go:5: password=hidden", "EOF"],
            ["Traceback (most recent call last):", "    protected_test.go:5: password=hidden", "AssertionError: password=hidden"],
        )
        for block in blocks:
            with self.subTest(block=block[0]):
                lines = [*block, *["    visible_test.go:9: password=hidden"] * 4]
                output = self.report("\n".join(go_json_test("TestProtectedMetadata", lines)) + "\n")
                self.assertIn("[torturer]   | source=visible_test.go:9", output)
                self.assertNotIn("protected_test.go", output)

    def test_unchanged_status_line_grammar_is_last(self):
        code, output, details = self.publish(go_json_test("TestLast", ["    last_test.go:1: x"]), code=9)
        lines = output.splitlines()
        self.assertRegex(lines[-2], r"^\[torturer\] go-native-runtime: FAIL \(exit=9, [0-9.]+s, reason=COMMAND_EXECUTION\)$")
        self.assertRegex(lines[-3], r"^\[torturer\] go-native-runtime: redaction url=[0-9]+ ip=[0-9]+ host=[0-9]+ "
                                    r"key=[0-9]+ opaque=[0-9]+ withheld=[0-9]+; ")

    # Review round 1 -------------------------------------------------------
    def report(self, text, environment=None, label="python-tests"):
        data = text if isinstance(text, bytes) else text.encode()
        return "\n".join(launcher.public_failure_report(io.BytesIO(data), label,
                                                        secrets=launcher.ci_secret_values(environment or {})))

    @staticmethod
    def go_probe(lines, test="TestProbe"):
        records = [{"Action": "run", "Package": "core/x", "Test": test}]
        records += [{"Action": "output", "Package": "core/x", "Test": test, "Output": line} for line in lines]
        records.append({"Action": "fail", "Package": "core/x", "Test": test})
        return "\n".join(map(json.dumps, records)) + "\n"

    def test_colored_and_tab_indented_source_guards_see_the_canonical_line(self):
        # B1: guards and redaction inspect the same text (ANSI, controls and format characters removed first).
        cases = {
            "ansi traceback": "\x1b[31mTraceback (most recent call last):\x1b[0m\n"
                              '  File "/w/private.py", line 2, in test_x\n'
                              '    private_fixture_call("shortvalue")\nValueError: wrong\n',
            "tab traceback": 'Traceback (most recent call last):\n  File "/w/private.py", line 2, in test_x\n'
                             '\tprivate_fixture_call("shortvalue")\nValueError: wrong\n',
            "format-split traceback": "Trace\u2060back (most recent call last):\n"
                                      '  File "/w/private.py", line 2, in test_x\n'
                                      '    private_fixture_call("shortvalue")\nValueError: wrong\n',
            "ansi compiler context": 'x.swift:2:3: error: bad\n\x1b[31m2 | let fixtureValue = "shortvalue"\x1b[0m\n',
            "ansi split pem": "-----BE\x1b[31mGIN PRIVATE KEY-----\nShortKeyPartOne\nShortKeyPartTwo\n"
                              "ShortKeyPartThree\n-----END PRIVATE KEY-----\nafter the block\n",
        }
        for title, text in cases.items():
            for framing in ("text", "json"):
                with self.subTest(case=title, framing=framing):
                    data = text if framing == "text" else self.go_probe(text.splitlines(keepends=True))
                    published = self.report(data)
                    for private in ("private_fixture_call", "shortvalue", "fixtureValue", "ShortKeyPart"):
                        self.assertNotIn(private, published)
                    if "pem" in title:
                        self.assertIn("[pem]", published)
                        self.assertIn("after the block", published)
                    if "traceback" in title:
                        self.assertIn("ValueError: wrong", published)

    def test_omitted_input_makes_later_excerpts_fail_closed(self):
        # B2: a discarded record or logical line could have opened a protected block.
        source = '  File "/w/private.py", line 2, in test_x\n    private_fixture_call("shortvalue")\nValueError: wrong\n'
        cases = {
            "oversized record": self.go_probe(["padding " * 150000 + "\nTraceback (most recent call last):\n", source]),
            "oversized logical line": self.go_probe([
                "-----BEGIN PRIVATE KEY-----" + " " * 70000,
                "\nShortKeyPartOne\nShortKeyPartTwo\nShortKeyPartThree\n-----END PRIVATE KEY-----\n"]),
            "oversized text line": "-----BEGIN PRIVATE KEY-----" + " " * (2 * 1024 * 1024) + "\n"
                                   "ShortKeyPartOne\n=== RUN   TestText\n    t_test.go:1: ShortKeyPartTwo\n"
                                   "--- FAIL: TestText (0.00s)\nFAIL\tcore/t\t0.1s\n",
        }
        for title, data in cases.items():
            with self.subTest(case=title):
                published = self.report(data)
                for private in ("private_fixture_call", "shortvalue", "ShortKeyPart"):
                    self.assertNotIn(private, published)
                # Validated names are still collected.
                self.assertRegex(published, r"FAIL core/[xt] Test(Probe|Text)")
                self.assertRegex(published, r"[1-9][0-9]* oversized")

    def test_protected_block_spans_test_attribution_switches(self):
        # B2: a PEM block opened under one test still protects lines attributed to another.
        data = "\n".join(map(json.dumps, [
            {"Action": "run", "Package": "core/x", "Test": "TestOne"},
            {"Action": "output", "Package": "core/x", "Test": "TestOne", "Output": "-----BEGIN PRIVATE KEY-----\n"},
            {"Action": "run", "Package": "core/x", "Test": "TestTwo"},
            {"Action": "output", "Package": "core/x", "Test": "TestTwo",
             "Output": "ShortKeyPartOne\nShortKeyPartTwo\nShortKeyPartThree\n-----END PRIVATE KEY-----\n"},
            {"Action": "output", "Package": "core/x", "Test": "TestTwo", "Output": "    two_test.go:3: visible\n"},
            {"Action": "fail", "Package": "core/x", "Test": "TestOne"},
            {"Action": "fail", "Package": "core/x", "Test": "TestTwo"}])) + "\n"
        published = self.report(data)
        self.assertNotIn("ShortKeyPart", published)
        self.assertIn("FAIL core/x TestTwo", published)
        self.assertIn("two_test.go:3: visible", published)

    def test_heredoc_trace_forms_are_withheld(self):
        # M1: double quotes, extra whitespace, <<- and an unparseable terminator.
        body = 'private_fixture_call("shortvalue")\n'
        cases = ['cat >/tmp/importcfg << "EOF"\n' + body + "EOF\nafter\n",
                 "cat > /tmp/importcfg << 'EOF'\n" + body + "EOF\nafter\n",
                 "cat  >/tmp/importcfg << 'EOF'\n" + body + "EOF\nafter\n",
                 "cat >/tmp/importcfg <<-EOF\n" + body + "\tEOF\nafter\n",
                 "\tcat >/tmp/importcfg <<EOF # internal\n" + body + "EOF\nafter\n"]
        for text in cases:
            with self.subTest(text=text.splitlines()[0]):
                published = self.report(text)
                self.assertNotIn("private_fixture_call", published)
                self.assertIn("after", published)
        uncertain = self.report("cat >/tmp/importcfg << $(tag)\n" + body + "after\n")
        self.assertNotIn("private_fixture_call", uncertain)

    def test_stripped_variables_outside_keyword_families_withhold_entries(self):
        # M2: every variable child_environment strips is snapshotted, whatever its name says.
        for environment in ({"GIT_CONFIG_VALUE_0": "qzkeyxyz"},
                            {"TORTURER_SECRET_URL": "https://vpn.example.invalid/qzkeyxyz"},
                            {"SSH_PRIVATE": "qzkeyxyz"}, {"ACTIONS_OPAQUE": "qzkeyxyz"}):
            with self.subTest(environment=environment):
                published = self.report("got qzkeyxyz\n", environment)
                self.assertNotIn("qzkeyxyz", published)
                self.assertIn("details withheld (matched a CI secret value)", published)

    def test_encoded_split_and_short_ci_secret_values_withhold_the_entry(self):
        # M3: bounded encodings of a known value, format-character splits and short values.
        cases = [
            ("ABCDEF12", "got " + "".join("%%%02X" % byte for byte in b"ABCDEF12")),
            ("ABCDEF12", "got " + "".join("%%%02x" % byte for byte in b"ABCDEF12")),
            ("ABCDEF12", "got " + b"ABCDEF12".hex()),
            ("ABCDEF12", "got " + b"ABCDEF12".hex().upper()),
            ("a+b/c=d?", "got " + urllib.parse.quote("a+b/c=d?").lower()),
            ("qzkeyxyz", "got qzke\u2060yxyz"),
            ("qzkeyxy", "got qzkeyxy"),
            ("qzkeyxy", "got " + b"qzkeyxy".hex()),
        ]
        for value, line in cases:
            with self.subTest(line=line):
                published = self.report(line + "\n", {"GITHUB_TOKEN": value})
                self.assertIn("details withheld (matched a CI secret value)", published)
                self.assertNotIn(line[4:], published)
        # Trivial short values do not withhold ordinary output.
        ordinary = self.report("got true at 0 qzkeyxyzz other\n",
                               {"ACTIONS_STEP_DEBUG": "true", "GIT_TERMINAL_PROMPT": "0", "GH_TOKEN": "qzkeyxy"})
        self.assertNotIn("details withheld", ordinary)
        self.assertIn("got true at 0 qzkeyxyzz other", ordinary)

    def test_escaped_url_long_run_is_removed(self):
        # M3/F1: an escaped URL hides its syntax; a long run containing separators is not proof of safety.
        published = self.report(r"got https\u003a\u002f\u002fuser\u003asecret123\u0040vpn.vendor.net\u002fsubscription" + "\n")
        self.assertNotIn("secret123", published)
        kept = launcher.redact_line("core/x.(*Engine).Close(...)\tgithub.com/DobbyVPN/DobbyVPN/core/internal/tunnel."
                                    "(*Manager).StartTunnel(0xc000123456,")[0]
        self.assertIn("github.com/DobbyVPN/DobbyVPN/core/internal/tunnel.(*Manager).StartTunnel", kept)

    def test_value_split_by_carriage_return_is_withheld(self):
        # R-A keeps the text after the last CR; a value cut by that CR must not leave its tail.
        self.assertEqual(launcher.public_excerpt_line("password=qzke\ryxyz"), launcher.WITHHELD_LINE)
        self.assertEqual(launcher.public_excerpt_line("progress 10%\rprogress 100%"), "progress 100%")
        self.assertEqual(launcher.public_excerpt_line("token=qzkeyxyz\r done"), launcher.WITHHELD_LINE)

    def assertBothFramings(self, text, private, expected=()):
        for framing in ("text", "json"):
            with self.subTest(framing=framing, text=text.splitlines()[0]):
                data = text if framing == "text" else self.go_probe(
                    [piece + "\n" for piece in text.split("\n")[:-1]])
                published = self.report(data)
                self.assertNotIn(private, published)
                for kept in expected:
                    self.assertIn(kept, published)

    def test_unicode_lines_keep_tab_and_carriage_return(self):
        # Round 2, R2-B1: the non-ASCII path keeps tab and CR exactly like the ASCII path.
        self.assertEqual(launcher.canonical_line('\tprivate_fixture_call("caf\xe9")'), '\tprivate_fixture_call("caf\xe9")')
        self.assertEqual(launcher.canonical_line("progress caf\xe9\rprogress 100%"), "progress caf\xe9\rprogress 100%")
        self.assertBothFramings('Traceback (most recent call last):\n  File "/w/private.py", line 2, in test_x\n'
                                '\tprivate_fixture_call("caf\xe9")\nValueError: wrong\n',
                                "private_fixture_call", expected=("ValueError: wrong",))
        for framing in ("text", "json"):
            with self.subTest(framing=framing):
                line = "progress caf\xe9\rprogress 100%\n"
                published = self.report(line if framing == "text" else self.go_probe([line]))
                self.assertIn("| progress 100%", published)
                self.assertNotIn("caf", published)

    def test_carriage_return_does_not_hide_block_openers(self):
        # Round 2, R2-B2: an opener before a CR still protects the lines after it.
        self.assertBothFramings('Traceback (most recent call last):\rprogress\n  File "/w/private.py", line 2, in test_x\n'
                                '    private_fixture_call("shortvalue")\nValueError: wrong\n', "private_fixture_call")
        self.assertBothFramings('cat >/tmp/importcfg << "EOF"\rprogress\nprivate_fixture_call("shortvalue")\nEOF\n',
                                "private_fixture_call")
        self.assertIn("later output withheld (block state unknown)",
                      self.report('Traceback (most recent call last):\rprogress\n    private_fixture_call("x")\n'))
        # A CR without an opener still shows the final part only.
        self.assertBothFramings("step 1\rstep 2 done\n    x_test.go:3: mismatch\n", "step 1",
                                expected=("step 2 done", "x_test.go:3: mismatch"))

    def test_long_and_deep_test_names_are_bounded_before_retention(self):
        # Round 2, R2-M1: raw names are bounded before they are kept, and the leaf rule
        # expands no prefixes.
        name = "TestNested/" + "/".join(["part"] * 128)
        with patch.object(launcher, "TRACKED_TESTS", 2):
            parser = launcher._Parser()
            parser.feed(json.dumps({"Action": "fail", "Package": "core/x", "Test": name}).encode())
            failures = parser.finish()
        self.assertEqual(len(failures), 1)
        for retained in [*parser.packages["core/x"].tests, failures[0].name]:
            self.assertLessEqual(len(retained), launcher.NAME_CHARS)
            self.assertLessEqual(retained.count("/"), launcher.NAME_DEPTH)
        published = self.report(json.dumps({"Action": "fail", "Package": "core/x", "Test": name}) + "\n")
        self.assertIn("FAIL core/x TestNested/<subtest-1>", published)
        self.assertNotIn("/".join(["part"] * 40), published)
        # The leaf rule still hides only real parents ("TestA-b" sorts between TestA and TestA/x).
        parser = launcher._Parser()
        for test in ("TestA", "TestA/x", "TestA-b"):
            parser.feed(json.dumps({"Action": "fail", "Package": "core/x", "Test": test}).encode())
        self.assertEqual(sorted(failure.name for failure in parser.finish()), ["TestA-b", "TestA/x"])
        # finish() honours the shared deadline.
        parser = launcher._Parser()
        for test in ("TestA", "TestA/x"):
            parser.feed(json.dumps({"Action": "run", "Package": "core/x", "Test": test}).encode())
        parser.finish(deadline=time.monotonic() - 1)
        self.assertTrue(parser.budget_hit)

    def test_hosted_children_keep_noncredential_hetzner_settings(self):
        # Round 2, R2-m1: only Core strips (and snapshots) the whole HETZNER_* family.
        environment = {"HETZNER_LOCATION": "fsn1", "HETZNER_API_TOKEN": "secretvalue", "HETZNER_SSH_KEY": "keyvalue"}
        expected = {"go-tests": {}, "python-tests": {}, "candidate": {"HETZNER_LOCATION": "fsn1"},
                    "mini": {"HETZNER_LOCATION": "fsn1"}, "hetzner-up": environment}
        for label, kept in expected.items():
            with self.subTest(label=label):
                child = launcher.child_environment(dict(environment), label, self.root)
                self.assertEqual({key: value for key, value in child.items() if key.startswith("HETZNER_")}, kept)
        self.assertEqual(sorted(launcher.ci_secret_values(environment, "go-tests")), ["fsn1", "keyvalue", "secretvalue"])

    # PR review follow-up --------------------------------------------------
    def test_lines_with_a_secret_keyword_are_withheld_whole(self):
        # Owner decision 07.12: a line that holds a secret keyword (a word or a part of an
        # identifier, any case) is withheld whole; no value boundaries are parsed.
        withheld = [
            # Every case raised in review of the earlier value-boundary scanner.
            'connect --password "alpha"\'beta gamma\' done', 'connect --password "alpha\\" beta gamma done',
            "connect --password 'alpha\\' beta gamma' done", 'run --command "curl --password orchard --silent"',
            "run -c 'curl --token orchard -s'", "sh -c 'curl --password=orchard'", "env TOKEN=orchard ./run",
            'env CURL_OPTS="--password orchard" ./run', "password=[alpha]beta", "password=abc)orchardE",
            "failed: password=$(echo alpha\\) orchard)", 'password=$(echo "alpha) orchard")', "key=`cat orchard`",
            "key=${orchard}", 'password=[pre"mid] orchard"', "db_password_host=123456", "--password=alpha,orchard",
            "authentication rejected: Bearer orchard", 'server: "localhost: rejected --password orchard --silent"',
            'login password="[orchard]" token=[orchard]', "auth: Bearer orchard13",
            # Compound, camelCase and JSON keys.
            "proxy_token: orchard", "--admin-password orchard", "API_KEY=orchard", '"client-secret": "orchard"',
            "x_auth_token=orchard", "x-auth-token: orchard", "dbPassword=orchard", "xAuthToken: orchard",
            "client.secret=orchard", "preSharedKey: orchard", '{"token": "orchard"}', "{'apiKey': 'orchard'}",
            '{"user": "orchard"}', "user_id=orchard", "userId: orchard", "--session-id orchard", "thread_id=5",
            # Headers, schemes and the other names of the old key list.
            "Authorization: Basic orchard", "Cookie: a=orchard", "Set-Cookie: s=orchard", "Digest orchard",
            "Negotiate orchard", "psk orchard", "pbk=orchard", "sid=orchard", "uuid: orchard", "shortid: orchard",
            "credentials: orchard", "pwd=orchard", "passwd: orchard", "pass orchard", "privatekey: orchard",
            "secret orchard", "accessKey=orchard", "publicKey: orchard", "username=orchard",
            # Harmless lines with a keyword are withheld as well (accepted trade-off).
            "password is required",
            # Review round 6: a file name that is not a source location, mixed case, user name spellings.
            '{"db.password.go":"orchard"}', "config db.password.go orchard", "tOkEn=orchard", "PassWord: orchard",
            "--user-name orchard", "user_name=orchard", "userName: orchard"]
        for line in withheld:
            with self.subTest(line=line):
                self.assertEqual(launcher.redact_line(line)[0], launcher.WITHHELD_LINE)
            for framing in ("text", "json"):
                with self.subTest(line=line, framing=framing):
                    published = self.report(line + "\n" if framing == "text" else self.go_probe([line + "\n"]))
                    for word in ("orchard", "alpha", "beta", "123456"):
                        self.assertNotIn(word, published)
        readable = ["keyboard=us", "user_agent=curl", "sidecar=enabled", "got [1 2 3] want [1 2]", "dial [::1]:443",
                    "--- FAIL: TestFoo", "expected 3 got 4", "keyring=ok passed=2 tokenizer=v2",
                    # Source file names are code, not data: their lines stay readable.
                    "    token_test.go:15: got 3 want 4", "\t/w/core/auth/session.go:211 +0x1c",
                    "password.go:15: got 3 want 4", '  File "/w/core/token_store.py", line 3, in test_x',
                    "the user said hi", "//go:build linux", "// see the docs"]
        for line in readable:
            with self.subTest(line=line):
                self.assertEqual(launcher.redact_line(line)[0], line)
        # A scheme-relative link is redacted like a link with a scheme.
        for line, expected in (("url=//feeds.example.com/s/greenorchard", "url=//[url]"),
                               ("endpoint: //feeds.example.com/s/greenorchard x", "endpoint: //[url] x")):
            with self.subTest(line=line):
                self.assertEqual(launcher.redact_line(line)[0], expected)
        # Package paths and test identifiers are code: core/auth keeps its name.
        self.assertEqual(launcher._package_name("core/auth"), "core/auth")
        published = self.report(self.go_probe(["    auth_test.go:3: boom\n"]).replace("core/x", "core/auth"))
        self.assertIn("FAIL core/auth TestProbe", published)

    def test_long_unbroken_lines_are_scanned_in_linear_time(self):
        hex_line = "    hex_test.go:9: " + "0123456789abcdef" * 1000
        started = time.monotonic()
        published = self.report(self.go_probe([hex_line + "\n"] * 25))
        self.assertLess(time.monotonic() - started, 5)
        self.assertIn("FAIL core/x TestProbe", published)
        self.assertNotIn("0123456789abcdef" * 2, published)

    def test_render_deadline_is_checked_between_excerpt_lines(self):
        slow = launcher._excerpt_text

        def excerpt_text(*args, **kwargs):
            time.sleep(0.1)
            return slow(*args, **kwargs)
        lines = [f"    slow_test.go:{index}: line {index}\n" for index in range(10)]
        with patch.object(launcher, "RENDER_SECONDS", 0.3 - launcher.PARSE_SECONDS), \
                patch.object(launcher, "_excerpt_text", excerpt_text):
            published = self.report(self.go_probe(lines))
        self.assertIn("parse budget exceeded", published)
        self.assertNotIn("slow_test.go:9: line 9", published)

    def test_anchor_excerpts_fit_the_excerpt_limit(self):
        def excerpt(lines):
            code, output, details = self.publish(go_json_test("TestAnchor", lines))
            return [line for line in details if line.startswith(launcher.EXCERPT_PREFIX)]

        race = ["    race_test.go:1: start", "WARNING: DATA RACE", *[f"  diag {index}" for index in range(39)]]
        published = excerpt(race)
        self.assertLessEqual(len(published), launcher.EXCERPT_LINES)
        self.assertIn(launcher.EXCERPT_PREFIX + "WARNING: DATA RACE", published)
        self.assertIn(launcher.EXCERPT_PREFIX + "  diag 38", published)
        self.assertTrue(any("lines omitted" in line for line in published))
        panic = ["    panic_test.go:1: start", "panic: boom", "", "goroutine 1 [running]:",
                 *[f"core/x.frame{index}()" for index in range(25)], "", "goroutine 2 [select]:", "core/x.other()"]
        published = excerpt(panic)
        self.assertLessEqual(len(published), launcher.EXCERPT_LINES)
        self.assertIn(launcher.EXCERPT_PREFIX + "panic: boom", published)
        self.assertIn(launcher.EXCERPT_PREFIX + "... other goroutines omitted", published)
        self.assertNotIn(launcher.EXCERPT_PREFIX + "goroutine 2 [select]:", published)
        # A short anchor block keeps every line, plus the tail after it.
        short = ["WARNING: DATA RACE", "  diag a", "    race_test.go:9: race detected"]
        self.assertEqual(excerpt(short), [launcher.EXCERPT_PREFIX + line for line in short])

    def test_held_result_line_still_counts_when_input_stops(self):
        # The test's own --- FAIL: line is held for the caret check when the input stops.
        text = "=== RUN   TestHeld\n    held_test.go:3: boom\n--- FAIL: TestHeld (0.01s)\n"
        with patch.object(launcher, "PARSE_BYTES", len(text)):
            published = self.report(text + "FAIL\n")
        self.assertIn("parse budget exceeded", published)
        self.assertIn(": FAIL TestHeld (0.01s)", published)
        self.assertNotIn("INCOMPLETE", published)
        # An oversized record right after it is discarded through omit().
        with patch.object(launcher, "RECORD_BYTES", 1000):
            published = self.report(text + "x" * 2000 + "\n")
        self.assertIn("1 oversized lines", published)
        self.assertIn(": FAIL TestHeld (0.01s)", published)
        self.assertNotIn("INCOMPLETE", published)

    def test_parse_budget_stop_drops_the_held_back_source_line(self):
        # The budget ends after a source line and before its caret line.
        head = "Foo.swift:20:5: error: old style\n    let k = \"qzOldStyleSource\"\n"
        with patch.object(launcher, "PARSE_BYTES", len(head)):
            published = self.report(head + "        ^\n")
        self.assertIn("parse budget exceeded", published)
        self.assertNotIn("qzOldStyleSource", published)
        records = self.go_probe(["Foo.swift:20:5: error: old style\n", '    let k = "qzOldStyleSource"\n',
                                 "        ^\n"]).splitlines()
        budget = len("\n".join(records[:3]) + "\n")
        with patch.object(launcher, "PARSE_BYTES", budget):
            published = self.report("\n".join(records) + "\n")
        self.assertIn("parse budget exceeded", published)
        self.assertNotIn("qzOldStyleSource", published)

    def test_plain_heredoc_closes_only_on_the_exact_delimiter(self):
        body = 'private_fixture_call("shortvalue")\n'
        cases = ["cat >/tmp/importcfg << 'EOF'\n  EOF\n" + body + "EOF\nafter\n",
                 "cat >/tmp/importcfg << 'EOF'\n\tEOF\n" + body + "EOF\nafter\n",
                 "cat >/tmp/importcfg <<-EOF\n  EOF\n" + body + "\tEOF\nafter\n"]
        for text in cases:
            for framing in ("text", "json"):
                with self.subTest(text=text.splitlines()[:2], framing=framing):
                    data = text if framing == "text" else self.go_probe(
                        [piece + "\n" for piece in text.split("\n")[:-1]])
                    published = self.report(data)
                    self.assertNotIn("private_fixture_call", published)
                    self.assertIn("after", published)

    def test_pending_source_line_is_dropped_when_input_is_lost(self):
        source = '    let k = "qzOldStyleSource"\n'
        oversized = "        ^" + " " * (2 * 1024 * 1024) + "\n"
        text = "Foo.swift:20:5: error: old style\n" + source + oversized
        published = self.report(text)
        self.assertNotIn("qzOldStyleSource", published)
        records = self.go_probe(["Foo.swift:20:5: error: old style\n", source])
        lines = records.splitlines()
        oversized_record = json.dumps({"Action": "output", "Package": "core/x", "Test": "TestProbe",
                                       "Output": oversized})
        published = self.report("\n".join([*lines[:-1], oversized_record, lines[-1]]) + "\n")
        self.assertIn("FAIL core/x TestProbe", published)
        self.assertNotIn("qzOldStyleSource", published)

    def test_second_invocation_of_a_test_gets_a_fresh_buffer(self):
        first = [event("start"), *go_json_test("TestTwice", ["    twice_test.go:3: first run ok"], result="pass"),
                 event("output", output="ok  \tcore/x\t0.1s\n"), event("pass", Elapsed=0.1)]
        second = [*go_json_test("TestTwice", ["    twice_test.go:3: second run detail"]),
                  event("output", output="FAIL\tcore/x\t0.1s\n"), event("fail", Elapsed=0.1)]
        for title, events in (("with start", first + [event("start")] + second), ("without start", first + second)):
            with self.subTest(case=title):
                published = self.report("\n".join(events) + "\n")
                self.assertIn("FAIL core/x TestTwice (0.42s)", published)
                self.assertIn("second run detail", published)
                self.assertNotIn("first run ok", published)
        text = ["=== RUN   TestText", "    t_test.go:1: first ok", "--- PASS: TestText (0.00s)",
                "=== RUN   TestText", "    t_test.go:1: second detail", "--- FAIL: TestText (0.00s)", "FAIL\tcore/t\t0.1s"]
        published = self.report("\n".join(text) + "\n")
        self.assertIn("second detail", published)
        self.assertNotIn("first ok", published)

    def test_logical_line_limit_holds_wherever_the_newline_arrives(self):
        long_part = "x" * (launcher.PARTIAL_LINE_CHARS - 30)  # the last fragment crosses the limit
        splits = {"newline in last fragment": ["    a_test.go:1: ", long_part, "qzTailAfterLimit\n"],
                  "newline alone": ["    a_test.go:1: ", long_part, "qzTailAfterLimit", "\n"],
                  "one fragment": ["    a_test.go:1: " + long_part + "qzTailAfterLimit\n"]}
        for title, fragments_ in splits.items():
            with self.subTest(case=title):
                published = self.report(self.go_probe([*fragments_, "    a_test.go:2: later line\n"]))
                self.assertIn("FAIL core/x TestProbe", published)
                self.assertNotIn("qzTailAfterLimit", published)
                self.assertNotIn("later line", published)
                self.assertIn("1 oversized lines", published)

    def test_parse_budget_stop_discards_unfinished_logical_lines(self):
        records = [json.dumps({"Action": "run", "Package": "core/x", "Test": "TestBudget"}),
                   json.dumps({"Action": "output", "Package": "core/x", "Test": "TestBudget",
                               "Output": "    b_test.go:1: complete line\n"}),
                   json.dumps({"Action": "output", "Package": "core/x", "Test": "TestBudget",
                               "Output": "    b_test.go:1: held for its caret check\n"}),
                   json.dumps({"Action": "output", "Package": "core/x", "Test": "TestBudget",
                               "Output": "    b_test.go:2: value " + GITHUB_STYLE_TOKEN[:14]}),
                   json.dumps({"Action": "output", "Package": "core/x", "Test": "TestBudget",
                               "Output": GITHUB_STYLE_TOKEN[14:] + " end\n"})]
        data = "\n".join(records) + "\n"
        budget = len("\n".join(records[:4]) + "\n")
        with patch.object(launcher, "PARSE_BYTES", budget):
            published = self.report(data)
        self.assertIn("parse budget exceeded", published)
        self.assertIn("complete line", published)
        self.assertNotIn(GITHUB_STYLE_TOKEN[:8], published)
        # At a real end of input an unterminated final line is still shown.
        published = self.report("\n".join(records[:4]) + "\n")
        self.assertIn("b_test.go:2: value", published)

    def test_kept_host_values_in_subtest_names_get_ordinals(self):
        # M4: redaction keeps localhost readable, but a table case named after it is still data.
        for child in ("localhost", "ip6-localhost", "localhost_v6"):
            with self.subTest(child=child):
                published = self.report("\n".join(map(json.dumps, (
                    {"Action": "run", "Package": "core/x", "Test": "TestTable"},
                    {"Action": "run", "Package": "core/x", "Test": "TestTable/" + child},
                    {"Action": "fail", "Package": "core/x", "Test": "TestTable/" + child},
                    {"Action": "fail", "Package": "core/x", "Test": "TestTable"}))) + "\n")
                self.assertIn("FAIL core/x TestTable/<subtest-1>", published)
                self.assertNotIn("localhost", published)

    def test_reporter_setup_error_keeps_child_exit_and_status(self):
        # M5: building the redaction context is inside the same boundary as the report itself.
        events = go_json_test("TestBroken", ["    broken_test.go:1: detail"])
        with patch.object(launcher, "report_redactor", side_effect=RuntimeError("private reporter bug")):
            code, output, details = self.publish(events, code=9)
        self.assertEqual(code, 9)
        self.assertEqual(details, ["[torturer] go-native-runtime: failure details unavailable (reporter error)"])
        self.assertRegex(output.splitlines()[-2], r"FAIL \(exit=9, [0-9.]+s, reason=COMMAND_EXECUTION\)$")
        self.assertNotIn("private reporter bug", output)

    def test_parse_budget_bounds_oversized_line_drain_and_retained_state(self):
        # m1: the byte budget also covers draining an oversized line.
        class CountingStream(io.BytesIO):
            total = 0

            def readline(self, *args):
                line = super().readline(*args)
                self.total += len(line)
                return line
        stream = CountingStream(b"x" * 10000 + b"\n" + b"y" * 10000 + b"\n")
        with patch.object(launcher, "RECORD_BYTES", 100), patch.object(launcher, "PARSE_BYTES", 200):
            lines = launcher.public_failure_report(stream, "python-tests")
        self.assertLessEqual(stream.total, 200)
        self.assertIn("parse budget exceeded", lines[-1])
        # Retained groups and failures are capped globally, with an omitted count.
        text = "".join(f"FAIL\tcore/p{index}\t0.1s\n" for index in range(12))
        with patch.object(launcher, "TRACKED_TESTS", 2):
            parser = launcher._Parser()
            for line in text.splitlines(keepends=True):
                parser.feed(line.encode())
            failures = parser.finish()
        self.assertLessEqual(len(parser.text_groups), 2)
        self.assertLessEqual(len(failures), 2)
        self.assertEqual(parser.omitted, 10)

    def test_every_published_line_fits_the_line_bound(self):
        # m2: one clipping helper reserves prefix and marker space for headers and excerpts.
        long_name = "TestLong" + "Abc" * 70
        package = "core/" + "/".join(["segment"] * 19)
        events = go_json_test(long_name, ["    long_test.go:1: " + "word " * 80], package=package)
        lines = self.report("\n".join(events) + "\n").splitlines()
        self.assertTrue(any("word word" in line for line in lines))
        for line in lines:
            self.assertLessEqual(len(line), launcher.LINE_CHARS, line)
        self.assertTrue(any(re.search(r" \.\.\.\[\+[0-9]+ chars\]$", line) for line in lines))

    def test_digest_pins_match_launcher(self):
        root = Path(__file__).resolve().parents[2]
        digest = hashlib.sha256((root / ".github/scripts/run_private_torturer.py").read_bytes().replace(b"\r\n", b"\n")).hexdigest()
        pins = []
        for relative in (".github/workflows/torturer_core.yml", ".github/workflows/torturer_cli.yml",
                         ".github/actions/private-torturer/action.yml"):
            text = (root / relative).read_text()
            pins += re.findall(r"(?:'run_private_torturer\.py': '|launcher-sha256: |TORTURER_BOOTSTRAP_SHA256: )([0-9a-f]{64})", text)
        self.assertEqual(len(pins), 7)
        self.assertEqual(set(pins), {digest})

    def test_real_go_toolchain_formats(self):
        if os.environ.get("_DOBBY_LAUNCHER_MAIN_PUSH_CHILD") == "1":
            # The main-push child has a 180 s budget; the parent suite runs this probe.
            self.skipTest("runs in the parent suite")
        go = shutil.which("go")
        if go is None:
            if os.environ.get("GITHUB_ACTIONS") == "true":
                self.fail("go is required on CI runners")
            self.skipTest("go is not installed")
        module = self.root / "gomodule"
        module.mkdir()
        (module / "go.mod").write_text("module core/realgo\n\ngo 1.21\n")
        (module / "real_test.go").write_text(REAL_GO_TESTS)
        broken = self.root / "gobroken"
        broken.mkdir()
        (broken / "go.mod").write_text("module core/realbroken\n\ngo 1.21\n")
        (broken / "broken_test.go").write_text('package realbroken\n\nimport "testing"\n\nfunc TestBroken(t *testing.T) { var x int = "s" }\n')
        environment = {**self.environment, "GOTOOLCHAIN": "local", "GOFLAGS": "-mod=mod", "GOPROXY": "off",
                       "GOPATH": str(self.root / "gopath")}
        for flags in (["-json", "-x"], ["-v"]):
            with self.subTest(flags=flags):
                runs = [(module, ["-run", "TestRealFail|TestRealTable|TestRealPanic"]),
                        (module, ["-timeout", "2s", "-run", "TestRealHang"]), (broken, [])]
                script = "import subprocess,sys\ncode=0\n"
                for directory, extra in runs:
                    script += (f"code |= subprocess.run([{go!r}, 'test', '-count=1', *{flags!r}, *{extra!r}, '.'], "
                               f"cwd={str(directory)!r}, stdout=sys.stdout, stderr=subprocess.STDOUT).returncode\n")
                script += "raise SystemExit(code)\n"
                code, output = self.invoke(script, label="go-native-runtime", environment=environment, timeout=240)
                self.assertNotEqual(code, 0)
                self.assertRegex(output, r"FAIL core/realgo TestRealFail \([0-9.]+s\)")
                self.assertRegex(output, r"FAIL core/realgo TestRealTable/<subtest-1> \([0-9.]+s\)")
                self.assertRegex(output, r"FAIL core/realgo TestRealPanic \([0-9.]+s\)")
                self.assertIn("panic: runtime error: invalid memory address or nil pointer dereference", output)
                self.assertIn("TIMEOUT core/realgo TestRealHang", output)
                self.assertIn("BUILD core/realbroken", output)
                self.assertIn("broken_test.go:5:", output)
                for secret in ("95.216.10.2", "qzreal-host", "qzuser", "importcfg", "packagefile"):
                    self.assertNotIn(secret, output)


class MainPushEnvironmentTests(unittest.TestCase):
    @unittest.skipIf(os.environ.get("_DOBBY_LAUNCHER_MAIN_PUSH_CHILD") == "1", "already inside the main-push suite")
    def test_entire_suite_with_inherited_main_push_environment(self):
        result = subprocess.run(
            [sys.executable, str(Path(__file__).resolve())],
            env={**os.environ, "GITHUB_EVENT_NAME": "push", "GITHUB_REF": "refs/heads/main",
                 "_DOBBY_LAUNCHER_MAIN_PUSH_CHILD": "1"},
            capture_output=True, timeout=180,
        )
        self.assertEqual(result.returncode, 0, result.stdout.decode(errors="replace") + result.stderr.decode(errors="replace"))


if __name__ == "__main__":
    unittest.main()
