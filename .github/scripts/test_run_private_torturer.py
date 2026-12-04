"""Exercise the private launcher boundary with real child processes and Git checkouts."""
from contextlib import redirect_stdout, redirect_stderr
import importlib.util
import io
import json
import os
from pathlib import Path
import re
import stat
import subprocess
import sys
import tempfile
import time
import unittest
from unittest.mock import Mock, patch

SYNTHETIC = "test-credential"

spec = importlib.util.spec_from_file_location("run_private_torturer", Path(__file__).with_name("run_private_torturer.py"))
launcher = importlib.util.module_from_spec(spec)
spec.loader.exec_module(launcher)


class PrivateLauncherTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.root = Path(self.temporary.name)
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

    def invoke(self, script, *, environment=None, timeout=15, label="python-tests", diagnostics=None):
        stdout, stderr = io.StringIO(), io.StringIO()
        arguments = ["--product-root", str(self.product), "--torturer-root", str(self.private),
                     "--label", label, "--timeout-seconds", str(timeout)]
        if diagnostics is not None:
            arguments.extend(["--diagnostics-dir", str(diagnostics)])
        with patch.dict(os.environ, self.environment if environment is None else environment, clear=True), redirect_stdout(stdout), redirect_stderr(stderr):
            code = launcher.main([*arguments, "--", sys.executable, "-c", script])
        self.assertEqual(stderr.getvalue(), "")
        self.assertEqual(self.summary.read_text(), "original summary\n")
        lines = stdout.getvalue().splitlines()
        self.assertRegex(lines[0], r"^::stop-commands::[0-9a-f]{64}$")
        self.assertEqual(lines[-1], "::" + lines[0].split("::")[-1] + "::")
        self.assertEqual(len(lines), 3)
        self.assertRegex(lines[1], rf"^\[torturer\] {re.escape(label)}: (PASS \([0-9.]+s\)|FAIL \(exit=[0-9-]+, [0-9.]+s, reason=[A-Z_]+\)(?: scenario=functional\.[a-z0-9-]+)?(?: stage=[a-z0-9-]+)?(?: substep=[a-z0-9_-]+)?(?: protocol=[A-Z_]+)?(?: routing_phase=[a-z]+)?)$")
        return code, stdout.getvalue()

    def test_bundle_retains_complete_output_and_each_candidate_invocation(self):
        directory = self.runner / "torturer-mini"
        # Larger than the status parser's tail, with non-UTF8 bytes, both
        # streams, and an exception chain/notes that must reach the artifact.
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
        self.assertEqual(self.invoke("print('prepare evidence')", label="candidate", diagnostics=directory)[0], 0)
        self.assertEqual(self.invoke(script, label="mini", diagnostics=directory)[0], 1)
        self.assertEqual(self.invoke("print('cleanup evidence'); raise SystemExit(7)",
                                     label="candidate", diagnostics=directory)[0], 7)
        logs = list(directory.glob("launcher-*/raw.log"))
        self.assertEqual(len(logs), 3)
        mini, = directory.glob("launcher-mini-*/raw.log")
        data = mini.read_bytes()
        self.assertTrue(data.startswith(payload))
        for expected in (b"stderr-evidence", b"original failure", b"process-loss failure",
                         b"direct cause", b'routing_observation={"verified": false', b"probe error"):
            self.assertIn(expected, data)
        candidates = [log.read_text() for log in directory.glob("launcher-candidate-*/raw.log")]
        self.assertCountEqual(candidates, ["prepare evidence\n", "cleanup evidence\n"])
        if os.name != "nt":
            self.assertEqual(stat.S_IMODE(directory.stat().st_mode), 0o700)
            for log in logs:
                self.assertEqual(stat.S_IMODE(log.stat().st_mode), 0o600)

    def test_bundle_contains_partial_output_after_timeout(self):
        directory = self.runner / "torturer-mini"
        code, _ = self.invoke("import os,time; os.write(2, b'before timeout\\n'); time.sleep(30)",
                              label="mini", diagnostics=directory, timeout=1)
        self.assertEqual(code, 124)
        log, = directory.glob("launcher-mini-*/raw.log")
        self.assertEqual(log.read_bytes(), b"before timeout\n")

    def test_bundle_child_environment_dump_has_no_workflow_credentials(self):
        directory = self.runner / "torturer-mini"
        for label in ("candidate", "mini"):
            self.assertEqual(self.invoke("import os,json; print(json.dumps(dict(os.environ)))",
                                         label=label, diagnostics=directory)[0], 0)
        for log in directory.glob("launcher-*/raw.log"):
            data = json.loads(log.read_text())
            for credential in ("HETZNER_API_TOKEN", "HETZNER_SSH_KEY", "TORTURER_READ_KEY",
                               "SSH_AUTH_SOCK", "GITHUB_TOKEN"):
                self.assertTrue(credential not in data, f"credential environment key leaked: {credential}")
            self.assertTrue(SYNTHETIC not in data.values(), "synthetic credential value leaked")

    def test_bundle_rejects_credential_bearing_labels_and_paths_outside_runner_temp(self):
        marker = self.root / "executed"
        for label, directory in (("hetzner-fetch", self.runner / "torturer-mini"),
                                 ("mini", self.root / "outside")):
            with self.subTest(label=label):
                self.assertEqual(self.invoke(f"from pathlib import Path; Path({str(marker)!r}).touch()",
                                             label=label, diagnostics=directory)[0], 2)
                self.assertFalse(marker.exists())
                self.assertFalse(directory.exists())

    def test_private_test_names_and_adjacent_diagnostics_never_escape(self):
        payload = '\n'.join((
            json.dumps({"Action": "fail", "Test": "TestFoo", "Package": "/secret/path",
                        "Output": "synthetic-secret-value ::error::injected"}),
            "    --- FAIL: TestBar/sub-case_1.2 (0.01s)",
            "FAIL: test_python (__main__.Suite.test_python)",
            "Test Case 'TestSwift/test_case' failed (0.002 seconds).",
            "Test Case '-[Suite.Class test_objc]' failed (0.003 seconds).",
            "synthetic-secret-value", "/secret/path:42: private_source_snippet",
            "::error::injected", "Traceback (most recent call last):",
        ))
        code, output = self.invoke(f"print({payload!r}); raise SystemExit(1)")
        self.assertEqual(code, 1)
        self.assertNotIn("tests=", output)
        self.assertNotIn("TestFoo", output)
        self.assertNotIn("test_python", output)
        for secret in ("synthetic-secret-value", "/secret/path", "private_source_snippet", "::error::", "Traceback", "Suite.Class"):
            self.assertNotIn(secret, output)
        self.assertEqual(self.invoke(f"print({payload!r})")[0], 0)
        self.assertNotIn("tests=", self.invoke(f"print({payload!r})")[1])

    def test_malformed_failure_names_and_same_line_commands_are_never_reported(self):
        invalid = ("synthetic-secret-value", "/secret/path", "C:/secret/path", "not_a_test",
                   "TestFoo: secret", "TestFoo error message", "TestFoo,TestSecret", "TestFoo\n::error::secret",
                   "TestFoo::error::secret", "TestFoo\x1b[31m", "TestFooλ", "Test" + "x" * 93,
                   "", None, 42, ["TestSecret"])
        records = [json.dumps({"Action": "fail", "Test": name}) for name in invalid]
        records.extend((
            '--- FAIL: TestGo (0.00s) ::error::synthetic-secret-value',
            'FAIL: test_python (__main__.Suite.test_python) ::error::synthetic-secret-value',
            "Test Case 'TestSwift' failed (0.001 seconds). ::error::synthetic-secret-value",
            '{"Action":"fail","Test":"TestJSON"} ::error::synthetic-secret-value',
            'private/path.go:42: --- FAIL: TestEmbedded (0.00s)',
            '::error::--- FAIL: TestEmbedded (0.00s)',
            json.dumps({"Action": "output", "Test": "TestOutput", "Output": "--- FAIL: TestForged (0.00s)"}),
            json.dumps({"Action": "pass", "Test": "TestPassed"}),
            json.dumps({"Action": "fail", "Package": "/secret/path"}),
            '{broken json}', '[' * 1000,
        ))
        payload = '\n'.join(records)
        code, output = self.invoke(f"print({payload!r}); raise SystemExit(1)")
        self.assertEqual(code, 1)
        self.assertNotIn("tests=", output)
        for secret in ("Test", "test_python", "synthetic-secret-value", "/secret/path", "::error::"):
            self.assertNotIn(secret, output)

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
        code, output = self.invoke(f"print({payload!r}); raise SystemExit(1)")
        self.assertEqual(code, 1)
        self.assertIn(" scenario=functional.core-connection stage=service-ready-pipe\n", output)
        for value in ("synthetic-secret-value", "/secret/path", "::error::", "functional.configure"):
            self.assertNotIn(value, output)
        self.assertNotIn(" scenario=", self.invoke(f"print({payload!r})")[1])
        self.assertNotIn(" stage=", self.invoke(f"print({payload!r})")[1])

    def test_primary_operation_failure_exposes_only_fixed_contract_tokens(self):
        record = {"kind": "dobbyvpn.functional.progress", "event": "operation-error",
                  "scenario": "functional.core-connection", "operation_id": "connect",
                  "code": "ROUTING_OBSERVATION_FAILED", "protocol": "OUTLINE", "routing_phase": "blocked",
                  "error": "synthetic-secret-value /secret/path ::error::injected"}
        later = {**record, "code": "CONNECT_FAILED", "routing_phase": "tunneled"}
        payload = "\n".join(json.dumps(item) for item in (record, later))
        code, output = self.invoke(f"print({payload!r}); raise SystemExit(1)")
        self.assertEqual(code, 1)
        self.assertIn("reason=ROUTING_OBSERVATION_FAILED)", output)
        self.assertIn(" substep=connect protocol=OUTLINE routing_phase=blocked\n", output)
        for secret in ("synthetic-secret-value", "/secret/path", "::error::", "CONNECT_FAILED", "tunneled"):
            self.assertNotIn(secret, output)
        self.assertNotIn("substep=", self.invoke(f"print({payload!r})")[1])

    def test_failed_scenario_reports_structured_assertion_code_and_protocol(self):
        record = {"kind": "dobbyvpn.functional.progress", "event": "scenario-finish",
                  "outcome": "failed", "scenario": "functional.core-connection",
                  "failure_code": "ASSERTION_FAILED", "protocol": "TRUST_TUNNEL"}
        code, output = self.invoke(f"print({json.dumps(record)!r}); raise SystemExit(1)")
        self.assertEqual(code, 1)
        self.assertIn("reason=ASSERTION_FAILED)", output)
        self.assertIn("scenario=functional.core-connection protocol=TRUST_TUNNEL", output)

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
        self.assertNotIn(" scenario=", output)
        self.assertNotIn(" stage=", output)
        stream = Mock()
        stream.seek.side_effect = OSError("private file error")
        self.assertEqual(launcher.failure_context(stream), (None, None))

    def test_legacy_local_vm_errors_publish_only_allowlisted_stage(self):
        payload = "torturer_runner.local_vm_runtime.LocalVMError: service-start: synthetic-secret-value /secret/path ::error::injected"
        code, output = self.invoke(f"print({payload!r}); raise SystemExit(1)")
        self.assertEqual(code, 1)
        self.assertIn(" stage=service-start\n", output)
        self.assertNotIn("synthetic-secret-value", output)
        self.assertNotIn("/secret/path", output)

    def test_invalid_local_vm_command_reports_fixed_reason_and_stage(self):
        for prefix in ("", "torturer_runner.local_vm_runtime."):
            with self.subTest(prefix=prefix):
                payload = ("synthetic-secret-value /secret/path ::error::injected\n"
                           + prefix + "LocalVMError: service-start: invalid command")
                code, output = self.invoke(f"print({payload!r}); raise SystemExit(1)")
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

    def test_compiler_traceback_secrets_and_workflow_commands_never_escape(self):
        payload = 'compiler private_file.go:42: private_source_snippet\nTraceback (most recent call last):\nsynthetic-secret-value\n::error::injected\n::set-output name=leak::private'
        script = f'''import os,sys
print({payload!r})
print({payload!r},file=sys.stderr)
for name in {launcher.COMMAND_FILES!r}:
    with open(os.environ[name], 'w') as stream: stream.write({payload!r})
raise SystemExit(7)
'''
        code, output = self.invoke(script)
        self.assertEqual(code, 7)
        self.assertNotIn("private_source_snippet", output)
        self.assertNotIn("synthetic-secret-value", output)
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
                self.assertIn(f"reason={reason}", output)
                self.assertNotIn("private", output)
                self.assertNotIn("INVENTED_PRIVATE_CODE", output)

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
        self.assertNotIn("TestRetainedDescriptor", output)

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
        self.assertEqual(self.invoke("import time; print('private timeout'); time.sleep(10)", timeout=1)[0], 124)
        with patch.object(launcher.subprocess, "Popen", side_effect=OSError("secret start failure")):
            self.assertEqual(self.invoke("pass")[0], 2)

    @unittest.skipIf(os.name == "nt", "POSIX cancellation signal")
    def test_cancellation_retires_the_child_and_emits_only_fixed_failure(self):
        pid_file = self.root / "child.pid"
        # Publish only a complete PID: existence can race with write_text's
        # open/truncate before its first write on a busy runner.
        child = (f"import os,time; from pathlib import Path; print('private cancellation marker'); "
                 f"path=Path({str(pid_file)!r}); ready=path.with_suffix('.ready'); "
                 "ready.write_text(str(os.getpid())); ready.replace(path); time.sleep(30)")
        process = subprocess.Popen([sys.executable, str(Path(launcher.__file__)),
            "--product-root", str(self.product), "--torturer-root", str(self.private), "--label", "python-tests",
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
            self.assertNotIn(b"private cancellation marker", output + error)
            self.assertEqual(error, b"")
            with self.assertRaises(ProcessLookupError):
                os.kill(child_pid, 0)
        finally:
            if process.poll() is None:
                process.kill()
                process.wait()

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
