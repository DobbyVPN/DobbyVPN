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

import yaml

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
            subprocess.run(["git", "init", "-q", "-b", "main", str(root)], check=True)
            subprocess.run(["git", "-C", str(root), "-c", "user.name=Test", "-c", "user.email=fixture",
                            "commit", "-q", "--allow-empty", "-m", "test"], check=True)
        head = subprocess.check_output(["git", "-C", str(self.private), "rev-parse", "HEAD"]).decode().strip()
        subprocess.run(["git", "-C", str(self.private), "update-ref", "refs/remotes/origin/main", head], check=True)
        self.summary = self.root / "summary"
        self.summary.write_text("original summary\n")
        self.environment = {**os.environ, "RUNNER_TEMP": str(self.runner),
                            "SSH_AUTH_SOCK": "synthetic-agent", "GITHUB_TOKEN": SYNTHETIC,
                            "HETZNER_API_TOKEN": SYNTHETIC, "HETZNER_SSH_KEY": SYNTHETIC,
                            "TORTURER_READ_KEY": SYNTHETIC,
                            **{key: str(self.summary) for key in launcher.COMMAND_FILES}}
        # The outer workflow event must not change these local test branches.
        for key in ("GITHUB_EVENT_NAME", "GITHUB_REF", "GITHUB_HEAD_REF"):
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
        self.assertRegex(lines[-2], rf"^\[torturer\] {re.escape(label)}: (PASS \([0-9.]+s\)|FAIL \(exit=[0-9-]+, [0-9.]+s, reason=[A-Z_]+\)(?: scenario=functional\.[a-z0-9-]+)?(?: stage=[a-z0-9-]+)?(?: substep=[a-z0-9_-]+)?(?: protocol=[A-Z_]+)?(?: routing_phase=[a-z]+)?)$")
        return code, stdout.getvalue()


class ProgressTests(unittest.TestCase):
    def test_partial_log_is_private_bounded_and_does_not_move_writer(self):
        record = {"kind": "dobbyvpn.functional.progress", "protocol": "TRUST_TUNNEL",
                  "scenario": "functional.network-transition", "operation_id": "routing",
                  "extra": SYNTHETIC}
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "raw.log"
            with path.open("wb") as writer:
                writer.write(b"a" * 140000 + b"\n" + json.dumps(record).encode() + b"\n")
                writer.write(b"::error::private\n" + SYNTHETIC.encode() + b"\n{")
                writer.flush()
                pos = writer.tell()
                stop = Mock()
                stop.wait.side_effect = [False, True]
                output = io.StringIO()
                with path.open("rb") as reader, redirect_stdout(output):
                    launcher.report_progress(reader, "cli", time.monotonic(), stop)
                self.assertEqual(writer.tell(), pos)
                self.assertIn("stage=TRUST_TUNNEL functional.network-transition routing", output.getvalue())
                self.assertNotIn(SYNTHETIC, output.getvalue())
                self.assertNotIn("::", output.getvalue())

    @unittest.skipIf(os.name == "nt", "Linux CLI uses POSIX directory descriptors")
    def test_running_cli_uses_live_output_and_rejects_redirects(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory).resolve()
            logs = root / "torturer-cli/logs"
            logs.mkdir(parents=True)
            progress = logs / "functional.stdout.log"
            progress.write_text(json.dumps({"kind":"dobbyvpn.functional.progress",
                                            "protocol":"OUTLINE","scenario":"functional.profile-switch"}) + "\n")
            self.assertEqual(launcher.linux_functional_progress(root)[0], "OUTLINE functional.profile-switch")
            progress.unlink()
            progress.symlink_to(Path(__file__))
            with self.assertRaises(OSError):
                launcher.linux_functional_progress(root)

    def test_go_progress_exposes_only_fixed_fields(self):
        def stage(package, action):
            return launcher.progress_stage(json.dumps({
                "Package": package, "Action": action, "Test": SYNTHETIC, "Output": "::error::",
            }).encode())
        self.assertEqual(stage("core/routing", "run"), "go core/routing run")
        self.assertEqual(stage("unknown", "build-output"), "go-build")
        self.assertIsNone(stage("core/routing", "::error::"))
        self.assertIsNone(stage("core/routing", []))
        self.assertIsNone(stage([], "fail"))
        self.assertIsNone(stage("core/" + SYNTHETIC, "run"))
        self.assertEqual(launcher.progress_stage(
            b"[source-checks] go test -run ^TestWindowsUnderlyingDNSWithNetworkGuard$ ./dnscache"),
            "windows-dns-fixture")

    def test_unknown_stages_never_echo_private_text(self):
        self.assertIsNone(launcher.progress_stage(b'{"kind":"dobbyvpn.functional.progress","protocol":"::error::"}'))
        self.assertIsNone(launcher.progress_stage(b'{"kind":"dobbyvpn.local_vm.progress","command_label":[]}'))
        self.assertEqual(launcher.progress_stage(b"[source-checks] private"), "source-check")
        self.assertEqual(launcher.progress_stage(b'{"kind":"dobbyvpn.local_vm.progress","command_label":"functional"}'), "functional")


class PrivateLauncherTests(LauncherFixture):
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


    def test_complete_failure_output_for_all_labels_and_timeout(self):
        payload = ("test_session_auth_key_token_username_id\n"
                   "127.0.0.1 10.1.2.3 192.0.2.3 2001:db8::1 probe.example.org\n"
                   "session=1812de70-cdec-4aeb-9abd-6ef64bac8147 sha=0123456789abcdef0123456789abcdef\n"
                   "C:/Users/runner/work/core/file.go:432: undefined: AuthToken\n"
                   "https://api.ipify.org key=ordinary-value\n" + "x" * (256 * 1024) + "\nFULL-END\n")
        for label in ("go-tests", "python-tests", "candidate", "cli", "hetzner-up"):
            with self.subTest(label=label):
                prefix, tail = payload.split("x" * (256 * 1024))
                code, output = self.invoke(f"print({prefix!r} + 'x' * (256 * 1024) + {tail!r}); raise RuntimeError('full traceback detail')", label=label)
                self.assertEqual(code, 1)
                self.assertIn(payload, output)
                self.assertIn('Traceback (most recent call last):', output)
                self.assertIn('RuntimeError: full traceback detail', output)
                self.assertNotIn('[line withheld]', output)
                self.assertNotIn('[details withheld]', output)
        code, output = self.invoke("import time; print('timeout detail', flush=True); time.sleep(10)", timeout=1)
        self.assertEqual(code, 124)
        self.assertIn('timeout detail', output)
        self.assertIn('TimeoutExpired', output)

    def test_cp1252_failure_preserves_child_exit_full_output_and_redaction(self):
        prefix = f"PASS core/log: café 😀 {SYNTHETIC}\n"
        tail = f"\nFAIL: résumé 😀 {SYNTHETIC}\n"
        stderr_line = f"stderr: déjà vu 😀 {SYNTHETIC}\n"
        script = ("import sys; sys.stdout.buffer.write(("
                  f"{ascii(prefix)} + 'x' * (256 * 1024) + {ascii(tail)}).encode('utf-8')); "
                  "sys.stdout.buffer.flush(); "
                  f"sys.stderr.buffer.write({ascii(stderr_line)}.encode('utf-8')); raise SystemExit(1)")
        arguments = ["--product-root", str(self.product), "--torturer-root", str(self.private),
                     "--label", "go-tests", "--timeout-seconds", "15",
                     "--", sys.executable, "-c", script]
        expected = (prefix + 'x' * (256 * 1024) + tail + stderr_line).replace(SYNTHETIC, "[redacted]")
        for entrypoint in ("main", "cli"):
            with self.subTest(entrypoint=entrypoint):
                if entrypoint == "main":
                    with (io.TextIOWrapper(io.BytesIO(), encoding="cp1252", errors="strict", newline="\n") as stdout,
                          io.TextIOWrapper(io.BytesIO(), encoding="cp1252", errors="strict", newline="\n") as stderr):
                        self.assertEqual((stdout.encoding, stdout.errors), ("cp1252", "strict"))
                        with patch.dict(os.environ, self.environment, clear=True), redirect_stdout(stdout), redirect_stderr(stderr):
                            code = launcher.main(arguments)
                        stdout.flush()
                        stderr.flush()
                        output = stdout.buffer.getvalue().decode("utf-8")
                        error_output = stderr.buffer.getvalue()
                else:
                    # Reproduce Windows' strict legacy streams under Python -I,
                    # without depending on the host's locale or environment flags.
                    bootstrap = (
                        "import io, runpy, sys; "
                        "sys.stdout = io.TextIOWrapper(sys.stdout.buffer, encoding='cp1252', errors='strict', newline='\\n'); "
                        "sys.stderr = io.TextIOWrapper(sys.stderr.buffer, encoding='cp1252', errors='strict', newline='\\n'); "
                        "sys.argv = sys.argv[1:]; "
                        "runpy.run_path(sys.argv[0], run_name='__main__')"
                    )
                    result = subprocess.run([sys.executable, "-I", "-c", bootstrap,
                                             str(Path(launcher.__file__).resolve()), *arguments],
                                            env=self.environment, capture_output=True, timeout=30)
                    code, output, error_output = result.returncode, result.stdout.decode("utf-8"), result.stderr
                self.assertEqual(code, 1, output)
                self.assertEqual(error_output, b"", error_output.decode("utf-8"))
                self.assertIn(expected, output)
                self.assertNotIn(SYNTHETIC, output)
                self.assertNotIn("UnicodeEncodeError", output)
                self.assertIn("go-tests: FAIL (exit=1,", output)
                self.assertFalse(list(self.runner.glob("torturer-logs-*/launcher-error.log")))
                lines = output.splitlines()
                self.assertEqual(lines[-1], "::" + lines[0].split("::")[-1] + "::")

    def test_cp1252_argument_errors_use_utf8_stderr(self):
        with (io.TextIOWrapper(io.BytesIO(), encoding="cp1252", errors="strict") as stdout,
              io.TextIOWrapper(io.BytesIO(), encoding="cp1252", errors="strict") as stderr):
            with redirect_stdout(stdout), redirect_stderr(stderr), self.assertRaises(SystemExit) as error:
                launcher.main(["--torturer-root", str(self.private), "--label", "café😀"])
            self.assertEqual(error.exception.code, 2)
            stderr.flush()
            self.assertIn("café😀", stderr.buffer.getvalue().decode("utf-8"))

    def test_absent_secrets_skip_regex(self):
        text = 'ordinary diagnostic output\n' * 100000
        with patch.object(launcher.re, 'compile', side_effect=AssertionError('unexpected regex compilation')):
            self.assertIs(launcher.redact_text(text, ['absent-secret-731']), text)

    def test_sparse_secrets_preserve_boundaries_encodings_and_longest_match(self):
        values = [f'absent-secret-{i}' for i in range(100)] + ['secret.731', 'secret.731/long']
        text = ('ordinary diagnostic output\n' * 100000
                + 'secret.731/long secret.731 secret.731%2Flong c2VjcmV0LjczMQ== xsecret.731 secret.731x')
        expected = ('ordinary diagnostic output\n' * 100000
                    + '[redacted] [redacted] [redacted] [redacted] xsecret.731 secret.731x')
        self.assertEqual(launcher.redact_text(text, values), expected)

    def test_profile_and_ci_values_are_the_only_redactions(self):
        profile = ('[[Outline]]\nServer="vpn.example.net"\nPassword="vpn-password-731"\n'
                   '[[Xray]]\noutbounds=[{settings={vnext=[{address="198.51.100.73",'
                   'users=[{id="1812de70-cdec-4aeb-9abd-6ef64bac8147"}]}]}}]\n'
                   '[[TrustTunnel]]\n[TrustTunnel.endpoint]\nusername="vpn-user-731"\n'
                   'password="vpn-password-732"\naddresses=["2001:db8:73::1"]\n')
        (self.runner/'torturer-profile.toml').write_text(profile)
        expected = ['vpn.example.net', 'vpn-password-731', '198.51.100.73',
                    '1812de70-cdec-4aeb-9abd-6ef64bac8147', 'vpn-user-731', 'vpn-password-732', '2001:db8:73::1', SYNTHETIC]
        visible = 'session_id=35fe3829-f219-4bf3-b864-cb26fdf7f106 username=runner token=ordinary-key /tmp/build/key.py\n'
        values = launcher.diagnostic_values(self.runner, self.environment)
        for label in ('python-tests', 'cli'):
            payload = visible + '\n'.join(form for value in expected for form in (
                value, json.dumps(value)[1:-1], urllib.parse.quote(value, safe=''), base64.b64encode(value.encode()).decode()))
            code, output = self.invoke(f"print({payload!r}); raise SystemExit(4)", label=label)
            self.assertEqual(code, 4)
            self.assertIn(visible, output)
            for value in expected:
                self.assertNotIn(value, output)
            raw = max(self.runner.glob('torturer-logs-*/raw.log'), key=lambda p:p.stat().st_mtime_ns).read_text()
            self.assertIn(payload, raw)
        self.assertNotIn('runner', values)
        self.assertNotIn('/tmp/build/key.py', values)

    def test_complete_bundle_includes_prepare_run_cleanup_receipts_screenshots_and_traces(self):
        profile = '[[Outline]]\nServer="vpn.example.net"\nPassword="fixture-password-73"\n'
        (self.runner/'torturer-profile.toml').write_text(profile)
        for script, label in (("print('prepare evidence')", 'candidate'),
                              ("print('execution evidence'); raise SystemExit(3)", 'cli'),
                              ("print('cleanup stderr evidence'); raise SystemExit(7)", 'candidate')):
            self.invoke(script, label=label)
        root=self.runner/'torturer-cli'
        for name in ('logs/backend.jsonl.stderr.previous', 'platform.json', 'functional.json',
                     'output/receipt.json', 'logs/trace.log', 'emulator-boot.log'):
            path=root/name; path.parent.mkdir(parents=True,exist_ok=True)
            payload = '127.0.0.1 probe.example.org\nfixture-password-73\nvpn.example.net\n' + 'x'*300000 + '\nFULL-END λ 😀'
            path.write_text(json.dumps(payload.splitlines(), ensure_ascii=False) if path.suffix == '.json' else payload)
        png=root/'output/screenshot.png'; png.write_bytes(b'\x89PNG\r\n\x1a\n\x00\xffpixel data')
        (root/'profile').write_text(profile)
        (root/'connection-url.txt').write_text('https://vpn.example.net/private-subscription')
        if os.name!='nt':
            (root/'logs/link.log').symlink_to(root/'profile')
        destination=self.runner/'bundle'
        launcher.collect_diagnostics(self.runner,destination,self.environment)
        child_logs=list(destination.glob('torturer-logs-*/raw.log'))
        self.assertEqual(len(child_logs),3)
        combined=b'\n'.join(path.read_bytes() for path in child_logs)
        for evidence in (b'prepare evidence',b'execution evidence',b'cleanup stderr evidence'):
            self.assertIn(evidence,combined)
        for name in ('platform.json','functional.json','output/receipt.json','logs/trace.log','emulator-boot.log', 'logs/backend.jsonl.stderr.previous'):
            data=(destination/'torturer-cli'/name).read_bytes()
            self.assertIn(b'127.0.0.1 probe.example.org',data)
            self.assertIn('FULL-END λ 😀'.encode(),data)
            self.assertNotIn(b'fixture-password-73',data)
            self.assertNotIn(b'vpn.example.net',data)
        self.assertFalse((destination/'torturer-cli/output/screenshot.png').exists())
        self.assertFalse((destination/'torturer-cli/profile').exists())
        self.assertFalse((destination/'torturer-cli/connection-url.txt').exists())
        self.assertFalse((destination/'torturer-cli/logs/link.log').exists())
        exclusions = json.loads((destination/'excluded-diagnostics.json').read_text(encoding='utf-8'))['excluded']
        excluded_map = {row['path']: row['reason'] for row in exclusions}
        self.assertIn('torturer-cli/output/screenshot.png', excluded_map)
        self.assertIn('torturer-cli/profile', excluded_map)
        self.assertIn('torturer-cli/connection-url.txt', excluded_map)
        if os.name != 'nt':
            self.assertIn('torturer-cli/logs/link.log', excluded_map)

    def test_collector_decodes_utf16_msi_stray_bytes_truncated_json_and_records_binary_exclusions(self):
        root = self.runner / 'torturer-cli' / 'logs'
        root.mkdir(parents=True)
        (self.runner / 'torturer-cli' / 'profile').write_text('[[Outline]]\nPassword = "fixture-password-73"\n')
        # UTF-16 with BOM and BOM-less MSI logs, plus mixed UTF-8/UTF-16 stderr from _emit_file.
        (root / 'desktop-package-install.msi.log').write_bytes(
            'MSI (s) Note: fixture-password-73 ok λ\r\n'.encode('utf-16')
        )
        (root / 'desktop-package-uninstall.msi.log').write_bytes(
            'MSI (s) Note: uninstall complete\r\n'.encode('utf-16-le')
        )
        (root / 'install-stderr.log').write_bytes(
            b'[desktop install-log begin]\n'
            + 'MSI (s) (12:34) Note: Bearer leaked-token-99\r\n'.encode('utf-16')
            + b'\n[desktop install-log end]\n'
        )
        # Even-length mixed UTF-8/UTF-16 logs in BOTH byte alignments (>40% NUL pairs)
        # with secrets in both the UTF-8 wrapper and UTF-16 body must never decode as whole-file UTF-16.
        msi_long = ('MSI (s) (12:34) Note: ' + ('a' * 80) + ' Bearer msi-secret-even\r\n').encode('utf-16')
        mixed_even = (
            b'[desktop begin]\nBearer utf8-even-secret\n'  # 40 bytes (even offset -> odd NULs)
            + msi_long
            + b'\n[desktop end]\n!'  # 16 bytes -> even total
        )
        mixed_odd = (
            b'[desktop begin]!\nBearer utf8-odd-secret1\n'  # 41 bytes (odd offset -> even NULs)
            + msi_long
            + b'\n[desktop end]\n'  # 15 bytes -> even total
        )
        self.assertEqual(len(mixed_even) % 2, 0)
        self.assertGreaterEqual(mixed_even[1::2].count(0) * 10, (len(mixed_even) // 2) * 4)
        self.assertEqual(len(mixed_odd) % 2, 0)
        self.assertGreaterEqual(mixed_odd[0::2].count(0) * 10, (len(mixed_odd) // 2) * 4)
        (root / 'install-stderr-even.log').write_bytes(mixed_even)
        (root / 'install-stderr-odd.log').write_bytes(mixed_odd)
        (root / 'android-logcat.txt').write_bytes(b'INFO startup ok\nbad \xff byte in logcat\n')
        (root / 'partial-receipt.json').write_bytes(b'{"status": "running", "access_token": "truncated-secret')
        (root / 'disguised-png.log').write_bytes(b'\x89PNG\r\n\x1a\nnot-text')
        (root / 'embedded-nul.log').write_bytes(b'visible\x00hidden')
        destination = self.runner / 'bundle-decode'
        launcher.collect_diagnostics(self.runner, destination, self.environment)
        out = destination / 'torturer-cli' / 'logs'
        msi_bom = (out / 'desktop-package-install.msi.log').read_text(encoding='utf-8')
        self.assertIn('MSI (s) Note:', msi_bom)
        self.assertIn('ok λ', msi_bom)
        self.assertNotIn('fixture-password-73', msi_bom)
        self.assertIn('uninstall complete', (out / 'desktop-package-uninstall.msi.log').read_text(encoding='utf-8'))
        stderr_text = (out / 'install-stderr.log').read_text(encoding='utf-8')
        self.assertIn('[desktop install-log begin]', stderr_text)
        self.assertIn('MSI (s) (12:34) Note: Bearer [redacted]', stderr_text)
        self.assertNotIn('leaked-token-99', stderr_text)
        self.assertIn('[desktop install-log end]', stderr_text)
        for filename, prefix, utf8_secret in (
            ('install-stderr-even.log', '[desktop begin]\nBearer [redacted]\n', 'utf8-even-secret'),
            ('install-stderr-odd.log', '[desktop begin]!\nBearer [redacted]\n', 'utf8-odd-secret1'),
        ):
            text = (out / filename).read_text(encoding='utf-8')
            self.assertTrue(text.startswith(prefix), (filename, text[:80]))
            self.assertIn('MSI (s) (12:34) Note: ' + ('a' * 80) + ' Bearer [redacted]', text)
            self.assertIn('[desktop end]', text)
            self.assertNotIn(utf8_secret, text)
            self.assertNotIn('msi-secret-even', text)
        logcat = (out / 'android-logcat.txt').read_text(encoding='utf-8')
        self.assertIn('INFO startup ok', logcat)
        self.assertIn('\ufffd', logcat)
        partial = (out / 'partial-receipt.json').read_text(encoding='utf-8')
        self.assertIn('"status": "running"', partial)
        self.assertNotIn('truncated-secret', partial)
        self.assertFalse((out / 'disguised-png.log').exists())
        self.assertFalse((out / 'embedded-nul.log').exists())
        exclusions = {
            row['path']: row['reason']
            for row in json.loads((destination / 'excluded-diagnostics.json').read_text(encoding='utf-8'))['excluded']
        }
        self.assertEqual(exclusions['torturer-cli/logs/disguised-png.log'], 'binary or invalid diagnostic text payload')
        self.assertEqual(exclusions['torturer-cli/logs/embedded-nul.log'], 'binary or invalid diagnostic text payload')

    def test_collector_keeps_evidence_without_traversing_checkouts_or_staged_sources(self):
        evidence = (
            'torturer-logs-candidate-build-1/raw.log',
            'torturer-logs-candidate-prepare-2/nested/compiler.stderr',
            'torturer-logs-cli-3/receipt.json',
            'torturer-cli/platform.json', 'torturer-cli/functional.json',
            'torturer-cli/prepare.log', 'torturer-cli/logs/backend.jsonl.stderr.previous',
            'torturer-cli/logs/nested/stdout', 'torturer-cli/logs/coverage.out',
            'torturer-cli/output/trace.log',
            'torturer-cli/output/nested/receipt.json', 'torturer-cli/crashes/native.log',
            'torturer-cli/work/check/logs/raw.log',
            'torturer-work-core-1/command.log',
            'torturer-work-core-1/check/logs/raw.log',
            'torturer-work-core-1/check/trace.log', 'emulator-boot.log',
            'dobbyvpn-go-coverage/coverage.out',
            'dobbyvpn-swift-coverage/coverage.json',
            'dobbyvpn-desktop-windows-1/logs/installer.log',
            'torturer-emulator/emulator.log',
        )
        excluded = (
            'torturer-cli/output/screenshot.png', 'torturer-cli/traces/network.pcapng',
            'torturer-cli/tests/torturer_runner/hosted_service_scripts.json',
            'torturer-cli/tests/source_tests/android-verification-pins.xml',
            'torturer-cli/source/core/build/intermediates/receipt.json',
            'torturer-cli/source/core/build/compiler.log',
            'torturer-cli/torturer/private.txt',
            'torturer-cli/work/check/torturer-product-source-leftover/product/private.json',
            'torturer-work-core-1/torturer-product-source-killed/product/private.json',
            'torturer-work-core-1/check/torturer-product-source-killed/product/build.xml',
            'torturer-work-core-1/tests/private.json',
            'torturer-work-core-1/source/build.log',
            'torturer-work-core-1/torturer/private.txt',
            'torturer/private.json', 'torturer-product-source-orphan/product/private.json',
            'unrelated/logs/raw.log', 'pinned-tool-archives/large/metadata.json',
            'torturer-go-cache/huge/cache.json', 'cli-diagnostics/old/logs/raw.log',
            'core-diagnostics/old/logs/raw.log',
            'torturer-cli/hosted-tools/git/toolcache.json',
            'torturer-work-core-1/pinned-tool-archives/extracted/readme.txt',
        )
        for name in (*evidence, *excluded):
            path = self.runner / name
            path.parent.mkdir(parents=True, exist_ok=True)
            payload = 'complete evidence λ 😀' if name in evidence else 'private checkout copy'
            path.write_text(json.dumps(payload, ensure_ascii=False) if path.suffix == '.json' else payload)
        destination = self.runner / 'bundle'
        visited = []
        original_scandir = os.scandir
        def scandir(path):
            visited.append(Path(path))
            if Path(path).name in {'unrelated', 'pinned-tool-archives', 'torturer-go-cache', 'cli-diagnostics', 'core-diagnostics', 'bundle', 'hosted-tools'}:
                raise AssertionError('collector traversed unrelated/output directory: ' + str(path))
            return original_scandir(path)
        with patch.object(os, 'scandir', scandir):
            launcher.collect_diagnostics(self.runner, destination, self.environment)
        collected = {path.relative_to(destination).as_posix() for path in destination.rglob('*') if path.is_file()}
        self.assertEqual(collected, {'run.json', 'excluded-diagnostics.json', *evidence})
        recorded = {
            row['path']
            for row in json.loads((destination / 'excluded-diagnostics.json').read_text(encoding='utf-8'))['excluded']
        }
        self.assertEqual(recorded, {'torturer-cli/output/screenshot.png', 'torturer-cli/traces/network.pcapng'})
        for name in evidence:
            self.assertEqual((destination / name).read_bytes(), (self.runner / name).read_bytes())
        for path in visited:
            parts = path.relative_to(self.runner).parts
            self.assertFalse(any(part in {'tests', 'source', 'torturer'} or
                                 part.startswith('torturer-product-source-') for part in parts), path)

    def test_collector_preserves_tracebacks_and_other_files_after_copy_error(self):
        root=self.runner/'torturer-cli'; root.mkdir()
        (root/'functional.json').write_text(json.dumps('full functional receipt'))
        broken=root/'platform.json'; broken.write_text('broken')
        original=Path.read_bytes
        def read(path):
            if path==broken:
                raise OSError('synthetic collector failure café 😀 '+SYNTHETIC)
            return original(path)
        destination=self.runner/'bundle'
        with io.TextIOWrapper(io.BytesIO(), encoding='cp1252', errors='strict') as stdout:
            with patch.object(Path,'read_bytes',read), redirect_stdout(stdout), self.assertRaisesRegex(RuntimeError, 'diagnostic collection failed'):
                launcher.collect_diagnostics(self.runner,destination,self.environment)
            stdout.flush()
            output=stdout.buffer.getvalue().decode('utf-8')
        error=(destination/'collector-errors.log').read_text(encoding='utf-8')
        self.assertIn('Traceback (most recent call last):',error)
        self.assertIn('synthetic collector failure café 😀 [redacted]',error)
        self.assertNotIn(SYNTHETIC,error)
        self.assertEqual(output.replace('\r\n', '\n'), error+'\n')
        self.assertIn('full functional receipt',(destination/'torturer-cli/functional.json').read_text())

    def test_resolved_branch_and_sha_and_missing_checkout(self):
        main=subprocess.check_output(['git','-C',str(self.private),'rev-parse','HEAD']).decode().strip()
        subprocess.run(['git','-C',str(self.private),'-c','user.name=Test','-c','user.email=fixture',
                        'commit','-q','--allow-empty','-m','paired branch'],check=True)
        paired=subprocess.check_output(['git','-C',str(self.private),'rev-parse','HEAD']).decode().strip()
        subprocess.run(['git','-C',str(self.private),'update-ref','refs/remotes/origin/handler/paired',paired],check=True)
        for event, branch, expected in (('pull_request','handler/paired',paired),('pull_request','absent',main),
                                        ('push','handler/paired',main),('workflow_dispatch','handler/paired',main),('schedule','',main)):
            subprocess.run(['git','-C',str(self.private),'checkout','-q','--detach',expected],check=True)
            code,output=self.invoke('pass',environment={**self.environment,'GITHUB_EVENT_NAME':event,'GITHUB_HEAD_REF':branch})
            self.assertEqual(code,0)
            self.assertIn(expected,output)
            self.assertIn('refs/heads/'+('handler/paired' if expected==paired else 'main'),output)
        subprocess.run(['git','-C',str(self.private),'checkout','-q','--detach',paired],check=True)
        self.assertEqual(self.invoke('pass')[0],2)
        shutil.rmtree(self.private/'.git')
        self.assertEqual(self.invoke('pass')[0],2)

    def test_digest_pins_match_launcher(self):
        root = Path(__file__).resolve().parents[2]
        digest = hashlib.sha256((root / '.github/scripts/run_private_torturer.py').read_bytes().replace(b'\r\n',b'\n')).hexdigest()
        pins=[]
        for relative in ('.github/workflows/ci.yml','.github/workflows/torturer_core.yml','.github/workflows/torturer_cli.yml','.github/workflows/firebase_devices.yml','.github/actions/private-torturer/action.yml'):
            text=(root/relative).read_text()
            pins+=re.findall(r"(?:'run_private_torturer\.py': '|launcher-sha256: |TORTURER_BOOTSTRAP_SHA256: )([0-9a-f]{64})",text)
        self.assertEqual(len(pins),13)
        self.assertEqual(set(pins),{digest})

    def test_action_and_launcher_agree_on_manual_branch_and_reject_wrong_checkout(self):
        root = Path(__file__).resolve().parents[2]
        action = yaml.load((root / '.github/actions/private-torturer/action.yml').read_text(),
                           Loader=yaml.BaseLoader)
        resolve = next(step['run'] for step in action['runs']['steps']
                       if step.get('name') == 'Resolve Torturer branch')
        core = yaml.load((root / '.github/workflows/torturer_core.yml').read_text(), Loader=yaml.BaseLoader)
        self.assertEqual(resolve, next(step['run'] for step in core['jobs']['core']['steps']
                                       if step.get('name') == 'Resolve Torturer branch'))
        main = subprocess.check_output(['git', '-C', str(self.private), 'rev-parse', 'HEAD']).decode().strip()
        subprocess.run(['git', '-C', str(self.private), '-c', 'user.name=Test', '-c', 'user.email=fixture',
                        'commit', '-q', '--allow-empty', '-m', 'paired branch'], check=True)
        paired = subprocess.check_output(['git', '-C', str(self.private), 'rev-parse', 'HEAD']).decode().strip()
        subprocess.run(['git', '-C', str(self.private), 'update-ref',
                        'refs/remotes/origin/handler/paired', paired], check=True)
        cases = (
            ('workflow_dispatch', '', 'refs/heads/handler/paired', paired),
            ('workflow_dispatch', 'absent', 'refs/heads/handler/paired', paired),
            ('workflow_dispatch', 'handler/paired', 'refs/heads/main', main),
            ('workflow_dispatch', '', 'refs/heads/absent', main),
            ('workflow_dispatch', 'handler/paired', 'refs/tags/handler/paired', main),
            ('workflow_dispatch', 'handler/paired', '', main),
            ('pull_request', 'handler/paired', 'refs/pull/123/merge', paired),
            ('pull_request', 'absent', 'refs/heads/handler/paired', main),
            ('push', 'handler/paired', 'refs/heads/handler/paired', main),
            ('schedule', 'handler/paired', 'refs/heads/handler/paired', main),
        )
        for event, head_ref, ref, expected in cases:
            with self.subTest(event=event, head_ref=head_ref, ref=ref):
                environment = {**self.environment, 'GITHUB_EVENT_NAME': event,
                               'GITHUB_HEAD_REF': head_ref, 'GITHUB_REF': ref}
                result = subprocess.run(['bash', '-c', resolve], cwd=self.private, env=environment,
                                        capture_output=True, text=True, timeout=15)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertIn('Torturer exact commit SHA: ' + expected, result.stdout)
                code, output = self.invoke('pass', environment=environment)
                self.assertEqual(code, 0, output)
                self.assertIn(expected, output)
                wrong = main if expected == paired else paired
                subprocess.run(['git', '-C', str(self.private), 'checkout', '-q', '--detach', wrong], check=True)
                self.assertEqual(self.invoke('pass', environment=environment)[0], 2)

    def test_bootstrap_replaces_launcher_without_manual_branch_support(self):
        root = Path(__file__).resolve().parents[2]
        for filename, job in (('ci.yml', 'ci_scope'), ('torturer_core.yml', 'scope'),
                              ('torturer_core.yml', 'core'), ('torturer_cli.yml', 'scope')):
            with self.subTest(workflow=filename, job=job), tempfile.TemporaryDirectory() as name:
                workflow = yaml.load((root / '.github/workflows' / filename).read_text(), Loader=yaml.BaseLoader)
                bootstrap = next(step['run'] for step in workflow['jobs'][job]['steps']
                                 if step.get('name') == 'Select trusted helpers with digest-checked bootstrap')
                script = bootstrap.split("<<'PY'\n", 1)[1].rsplit('\nPY', 1)[0]
                workspace = Path(name) / 'workspace'
                candidate = workspace / 'candidate/.github/scripts'
                trusted = Path(name) / 'trusted/.github/scripts'
                candidate.mkdir(parents=True)
                trusted.mkdir(parents=True)
                for helper in ('ci_scope.py', 'run_private_torturer.py'):
                    shutil.copyfile(root / '.github/scripts' / helper, candidate / helper)
                    shutil.copyfile(root / '.github/scripts' / helper, trusted / helper)
                (trusted / 'run_private_torturer.py').write_text('DIAGNOSTICS_VERSION = 4\n')
                result = subprocess.run([sys.executable, '-I', '-c', script],
                                        env={**os.environ, 'TRUSTED_CI': str(trusted.parents[1]),
                                             'GITHUB_WORKSPACE': str(workspace)},
                                        capture_output=True, timeout=15)
                self.assertEqual(result.returncode, 0, result.stderr)
                self.assertEqual((trusted / 'run_private_torturer.py').read_bytes(),
                                 (candidate / 'run_private_torturer.py').read_bytes())


class FirebaseDiagnosticTests(unittest.TestCase):
    def setUp(self):
        self.temporary = tempfile.TemporaryDirectory()
        self.addCleanup(self.temporary.cleanup)
        self.runner = Path(self.temporary.name)
        self.account = {'project_id': 'test-project', 'private_key_id': 'synthetic-key-id-73',
                        'private_key': SYNTHETIC + '\n' + SYNTHETIC + '-second-line',
                        'client_email': SYNTHETIC + '-account', 'client_id': 'synthetic-client-id-73'}
        self.environment = dict(FIREBASE_TESTLAB_SA_KEY=json.dumps(self.account),
                                HETZNER_API_TOKEN=SYNTHETIC + '-api', HETZNER_SSH_KEY=SYNTHETIC + '-ssh',
                                TORTURER_READ_KEY=SYNTHETIC + '-checkout')

    def test_crash_and_ndjson_evidence_is_retained_and_redacted(self):
        paths = ('torturer-diagnostics/device-results/CrashLogs/App.ips',
                 'torturer-diagnostics/device-results/CrashLogs/App.crash',
                 'torturer-diagnostics/device-results/filtered.ndjson',
                 'torturer-diagnostics/device-results/App.ips.log')
        for name in paths:
            source = self.runner / name
            source.parent.mkdir(parents=True, exist_ok=True)
            payload = 'full crash stack λ 😀 ' + self.account['client_email'] + '\n'
            source.write_text(json.dumps(payload, ensure_ascii=False) if source.suffix == '.ndjson' else payload)
        destination = self.runner / 'bundle'
        launcher.collect_diagnostics(self.runner, destination, self.environment)
        for name in paths:
            text = (destination / name).read_text()
            self.assertEqual(json.loads(text) if name.endswith('.ndjson') else text, 'full crash stack λ 😀 [redacted]\n')

    def test_unknown_auth_secrets_are_redacted_from_every_text_artifact(self):
        tokens = ['audit-bearer-token-73', 'dXNlcjphdWRpdC1wYXNz', 'audit-oauth-73',
                  'audit-refresh-73', 'eyJhbGciOiJub25lIn0.eyJzdWIiOiJhdWRpdCJ9.c2ln', 'AUDIT-PRIVATE-MATERIAL', 'audit-signature-73', 'a/b+==']
        payload = json.dumps({'message': 'evidence λ 😀 Bearer ' + tokens[0] + ' Basic ' + tokens[1] + ' OAuth ' + tokens[2],
                              'refresh_token': tokens[3], 'jwt': tokens[4],
                              'nested_auth': 'OAuth oauth_signature="' + tokens[6] + '"',
                              'escaped_basic': 'Basic ' + tokens[7],
                              'pem': '-----BEGIN PRIVATE KEY-----\n' + tokens[5] + '\n-----END PRIVATE KEY-----'}).replace(tokens[7], r'a\/b+==')
        for suffix in ('.ips', '.ndjson', '.log', '.json', '.txt', '.xml', '.crash'):
            path = self.runner / ('torturer-diagnostics/device-results/report' + suffix)
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(payload)
        destination = self.runner / 'bundle'
        launcher.collect_diagnostics(self.runner, destination, self.environment)
        for path in (destination / 'torturer-diagnostics/device-results').iterdir():
            text = path.read_text()
            document = json.loads(text)
            self.assertIn('evidence λ 😀', document['message'])
            self.assertEqual(document['escaped_basic'], 'Basic [redacted]')
            self.assertIn('Bearer [redacted]', text)
            for token in tokens:
                self.assertNotIn(token, text)
        self.assertEqual(len(list((destination / 'torturer-diagnostics/device-results').iterdir())), 7)

    def test_credential_and_binary_suffixes_cannot_be_smuggled_into_log_roots(self):
        blocked = ('credentials.p12', 'image.png', 'capture.pcapng', 'private.pem', '.key',
                   'profile.mobileprovision', 'capture.pcap', 'trace.etl', 'video.mp4', 'test.zip',
                   'credentials.p12.log', 'private.pem.txt', '.key.log', 'image.PNG.json',
                   'capture.PCAPNG.ndjson', 'trace.trace.log', 'unknown', 'report.txt.unknown')
        for root in ('torturer-diagnostics', 'torturer-logs-candidate', 'torturer-cli/output'):
            for name in blocked:
                source = self.runner / root / name
                source.parent.mkdir(parents=True, exist_ok=True)
                source.write_text('must never be read or staged')
        xml = self.runner / 'torturer-diagnostics/retained.plist'
        xml.write_bytes(launcher.plistlib.dumps({'message': 'evidence'}))
        binary = self.runner / 'torturer-diagnostics/binary.plist.log'
        binary.write_bytes(launcher.plistlib.dumps({'secret': 'private'}, fmt=launcher.plistlib.FMT_BINARY))
        destination = self.runner / 'bundle'
        original = Path.read_bytes
        def read(path):
            if path.name in blocked:
                raise AssertionError('collector read a denied artifact')
            return original(path)
        with patch.object(Path, 'read_bytes', read):
            launcher.collect_diagnostics(self.runner, destination, self.environment)
        self.assertEqual({path.relative_to(destination).as_posix() for path in destination.rglob('*') if path.is_file()},
                         {'run.json', 'excluded-diagnostics.json', 'torturer-diagnostics/retained.plist'})

    def test_plist_pairs_auth_schemes_and_unicode_escaped_json_keys(self):
        import plistlib
        redact = launcher.redact_auth_secrets
        values = {key: 'sensitive' for key in ('access_token', 'refresh_token', 'client_secret', 'private_key')}
        values['visible'] = 'retain λ 😀'
        decoded = plistlib.loads(redact(plistlib.dumps(values).decode()).encode())
        self.assertEqual(decoded, {key: value if key == 'visible' else '[redacted]' for key, value in values.items()})
        for scheme in ('Bearer', 'Basic', 'OAuth'):
            self.assertEqual(redact('access_token=' + scheme + ' sensitive status=visible'),
                             'access_token=[redacted] status=visible')
            self.assertEqual(redact(scheme + r'\nsensitive'), scheme + r'\n[redacted]')
        document = r'{"\u0061ccess_token":"sensitive","visible":"keep"}'
        for depth in range(3):
            value = document
            for _ in range(depth):
                value = json.dumps({'message': value})
            redacted = redact(value)
            self.assertNotIn('sensitive', redacted)
            for _ in range(depth):
                redacted = json.loads(redacted)['message']
            self.assertEqual(json.loads(redacted), {'access_token': '[redacted]', 'visible': 'keep'})
        ndjson = document + '\n' + r'{"\u0072efresh_token":"sensitive","visible":"keep"}' + '\n'
        redacted = redact(ndjson)
        self.assertNotIn('sensitive', redacted)
        self.assertEqual([json.loads(line)['visible'] for line in redacted.splitlines()], ['keep', 'keep'])
        self.assertEqual(redact(redacted), redacted)

    def test_json_and_ndjson_payloads_must_parse_before_upload(self):
        root = self.runner / 'torturer-diagnostics'
        root.mkdir()
        der = b'\x30\x62\x04\x60' + b'A' * 96
        payloads = {'der.json': der, 'der.ndjson': der, 'not-json.json': b'not JSON',
                    'not-json.ndjson': b'not JSON', 'multiple.json': b'{"a":1}\n{"b":2}\n',
                    'valid.json': b'{"visible":"keep"}', 'valid.ndjson': b'{"a":1}\n{"b":2}\n'}
        for name, payload in payloads.items():
            (root / name).write_bytes(payload)
        destination = self.runner / 'bundle'
        launcher.collect_diagnostics(self.runner, destination, self.environment)
        self.assertEqual({path.name for path in (destination / 'torturer-diagnostics').iterdir()},
                         {'valid.json', 'valid.ndjson'})
        for name in ('valid.json', 'valid.ndjson'):
            self.assertEqual((destination / 'torturer-diagnostics' / name).read_bytes(), payloads[name])

    def test_complete_token_fields_xml_escaping_and_whitespace_jwt_headers(self):
        import xml.etree.ElementTree as ET
        redact = launcher.redact_auth_secrets
        fields = ('accessToken', 'refreshToken', 'idToken', 'clientSecret', 'privateKey',
                  'access_token', 'refresh_token', 'id_token', 'client_secret', 'private_key')
        secret = 'audit-prefix\\escaped-suffix-"END-731'
        document = {name: secret for name in fields}
        document['visible'] = 'retain λ 😀'
        for depth in range(4):
            value = json.dumps(document)
            for _ in range(depth):
                value = json.dumps({'message': value})
            redacted = redact(value)
            self.assertNotIn('audit-prefix', redacted)
            self.assertNotIn('END-731', redacted)
            self.assertEqual(redact(redacted), redacted)
            for _ in range(depth):
                redacted = json.loads(redacted)['message']
            decoded = json.loads(redacted)
            self.assertEqual(decoded['visible'], document['visible'])
            for name in fields:
                self.assertEqual(decoded[name], '[redacted]')
        for name in fields:
            for value in (name + '=' + json.dumps(secret), name + ': audit-prefix\\suffix-END-731'):
                redacted = redact(value + ' status=visible')
                self.assertNotIn('audit-prefix', redacted)
                self.assertNotIn('END-731', redacted)
                self.assertIn('status=visible', redacted)
                self.assertEqual(redact(redacted), redacted)
        xml = ('<logs access_token="audit-attribute-END-731" clientSecret="audit-client-END-731">'
               '<accessToken>audit-element-END-731</accessToken>'
               '<refresh_token>audit-refresh-END-731</refresh_token>'
               '<privateKey><![CDATA[audit </privateKey> suffix-END-731]]>'
               '<privateKey>nested-END-731</privateKey>outer-END-731</privateKey>'
               '<visible>retain λ 😀</visible></logs>')
        redacted = redact(xml)
        self.assertNotIn('END-731', redacted)
        decoded = ET.fromstring(redacted)
        self.assertEqual(set(decoded.attrib.values()), {'[redacted]'})
        for tag in ('accessToken', 'refresh_token', 'privateKey'):
            self.assertEqual(decoded.findtext(tag), '[redacted]')
        self.assertEqual(decoded.findtext('visible'), 'retain λ 😀')
        for header in ('{\n  "alg":"HS256"}', '{ "typ":"JWT"}', '{\t"alg":"none"}'):
            encoded = base64.urlsafe_b64encode(header.encode()).decode().rstrip('=')
            jwt = encoded + '.e30.c2ln'
            self.assertEqual(redact('jwt=' + jwt + ' status=visible'), 'jwt=[redacted] status=visible')
        self.assertEqual(redact('version=1.2.3 status=visible'), 'version=1.2.3 status=visible')
        opaque = base64.urlsafe_b64encode(b'{"visible":true}').decode().rstrip('=') + '.e30.c2ln'
        self.assertEqual(redact(opaque), opaque)

    def test_linux_checkpoint_never_reads_desktop_state(self):
        stores = {prefix + kind + "-store.json" for prefix in ("", "system-")
                  for kind in ("source", "activation", "accepted")}
        root = self.runner / "torturer-cli"
        root.mkdir(exist_ok=True)
        for name in stores:
            (root / name).write_text(SYNTHETIC)
        (root / "source-store-diagnostic.log").write_text("preserve")
        original = Path.read_bytes

        def read(path):
            if path.name in stores:
                raise PermissionError("private desktop state")
            return original(path)

        destination = self.runner / "cli-prepared-checkpoint"
        with patch.object(Path, "read_bytes", read):
            launcher.collect_diagnostics(self.runner, destination, self.environment)
        self.assertEqual((destination / root.name / "source-store-diagnostic.log").read_text(), "preserve")
        excluded = json.loads((destination / "excluded-diagnostics.json").read_text())["excluded"]
        self.assertEqual({Path(item["path"]).name for item in excluded}, stores)
        for name in stores:
            self.assertFalse((destination / root.name / name).exists())

    def test_protected_credential_stems_cannot_be_uploaded_under_rotated_names(self):
        blocked = ('account.json.log', 'firebase-test-lab-key.json.1',
                   'application_default_credentials.json.previous', '.ACCOUNT.JSON.LOG',
                   'profile.toml.log', 'connection-url.txt.1.log',
                   'account-20261224.json', 'firebase-test-lab-key_backup.json')
        root = self.runner / 'torturer-diagnostics'
        root.mkdir()
        for name in blocked:
            (root / name).write_text('must never be read or staged')
        (root / 'accounting.log').write_text('retain diagnostic text')
        original = Path.read_bytes
        def read(path):
            if path.name in blocked:
                raise AssertionError('collector read a protected credential stem')
            return original(path)
        destination = self.runner / 'bundle'
        with patch.object(Path, 'read_bytes', read):
            launcher.collect_diagnostics(self.runner, destination, self.environment)
        self.assertEqual({path.relative_to(destination).as_posix() for path in destination.rglob('*') if path.is_file()},
                         {'run.json', 'excluded-diagnostics.json', 'torturer-diagnostics/accounting.log'})

    def test_binary_payloads_are_rejected_under_all_admitted_extensions(self):
        binary = [b'visible\x00hidden', b'bplist00binary', b'\x89PNG\r\n\x1a\nimage',
                  b'PK\x03\x04archive', b'\xcf\xfa\xed\xfemach-o', b'\x7fELFexecutable',
                  b'\x30\x82pkcs12', b'\x0a\x0d\x0d\x0apcapng', b'%PDF-1.7\npdf',
                  b'\x1f\x8bgzip', b'\x01\x02\x03\x04control-data', bytes(range(128, 256))]
        root = self.runner / 'torturer-diagnostics'
        root.mkdir()
        for index, value in enumerate(binary):
            for suffix in ('.ips', '.ndjson', '.log', '.txt', '.json', '.xml', '.csv', '.md', '.yaml', '.yml', '.plist'):
                (root / f'binary-{index}{suffix}').write_bytes(value)
        clean = 'full diagnostic λ 😀\r\n\x1b[32mINFO\x1b[0m\n'.encode()
        (root / 'retained.log').write_bytes(clean)
        destination = self.runner / 'bundle'
        launcher.collect_diagnostics(self.runner, destination, self.environment)
        self.assertEqual({path.relative_to(destination).as_posix() for path in destination.rglob('*') if path.is_file()},
                         {'run.json', 'excluded-diagnostics.json', 'torturer-diagnostics/retained.log'})
        self.assertEqual((destination / 'torturer-diagnostics/retained.log').read_bytes(), clean)

    def test_pem_inside_pretty_account_json_preserves_diagnostics_and_redacts_key_lines(self):
        body = ['c3ludGhldGljLWtleS1saW5lLTcz', 'c3ludGhldGljLWtleS1saW5lLTc0']
        for kind in ('PRIVATE KEY', 'RSA PRIVATE KEY', 'OPENSSH PRIVATE KEY'):
            with self.subTest(kind=kind):
                key = f'-----BEGIN {kind}-----\n' + '\n'.join(body) + f'\n-----END {kind}-----\n'
                account = {**self.account, 'private_key': key}
                raw = json.dumps(account, indent=2)
                environment = {**self.environment, 'FIREBASE_TESTLAB_SA_KEY': raw}
                logs = self.runner / 'torturer-firebase/logs'
                logs.mkdir(parents=True, exist_ok=True)
                evidence = {'state': 'FINISHED', 'testExecutions': [{'id': 'matrix-test'}],
                            'credential': account['client_email']}
                (logs / 'firebase-matrix-test.json').write_text(json.dumps(evidence, indent=2) + '\n')
                forms = [form for value in (raw, key, *body) for form in (
                    value, json.dumps(value)[1:-1], urllib.parse.quote(value, safe=''),
                    base64.b64encode(value.encode()).decode())]
                (logs / 'compiler.stderr').write_text('\n'.join(forms) + '\nIntent { cmp=app/Activity }\n')
                destination = self.runner / kind.replace(' ', '-')
                launcher.collect_diagnostics(self.runner, destination, environment)
                saved = destination / 'torturer-firebase/logs'
                self.assertEqual(json.loads((saved / 'firebase-matrix-test.json').read_text()),
                                 {**evidence, 'credential': '[redacted]'})
                output = (saved / 'compiler.stderr').read_text()
                self.assertIn('Intent { cmp=app/Activity }', output)
                for form in forms:
                    self.assertNotIn(form, output)

    def test_collection_keeps_full_diagnostics_and_redacts_complete_and_individual_secrets(self):
        (self.runner/'torturer-profile.toml').write_text('[[Outline]]\nPassword=' + json.dumps(SYNTHETIC + '-vpn') + '\n')
        logs = self.runner/'torturer-firebase/logs'
        logs.mkdir(parents=True)
        values = [*self.environment.values(), self.account['private_key_id'], self.account['private_key'],
                  self.account['client_email'], self.account['client_id'], SYNTHETIC + '-vpn']
        forms = [form for value in values for form in (value, json.dumps(value)[1:-1],
                 urllib.parse.quote(value, safe=''), base64.b64encode(value.encode()).decode())]
        payload = 'FULL-BUILD-START\n' + '\n'.join(forms) + '\n' + 'x'*300000 + '\nFULL-TEST-END λ 😀'
        (logs / 'compiler.stderr').write_bytes(payload.encode('utf-8'))
        for name in ('firebase-android-diagnostics', 'firebase-ios-diagnostics'):
            with self.subTest(bundle=name):
                destination = self.runner/name
                launcher.collect_diagnostics(self.runner, destination, self.environment)
                data = (destination/'torturer-firebase'/'logs'/'compiler.stderr').read_text()
                self.assertIn('FULL-BUILD-START', data)
                self.assertIn('FULL-TEST-END λ 😀', data)
                self.assertIn('x'*300000, data)
                for value in forms:
                    self.assertNotIn(value, data)
                self.assertFalse((destination/'torturer-profile.toml').exists())

    def test_collector_prunes_interrupted_secret_workspaces_and_excludes_loose_credentials(self):
        excluded = ('torturer-firebase/private/firebase-interrupted/auth/account.json',
                    'torturer-firebase/private/firebase-interrupted/test.apk',
                    'torturer-firebase/gcloud/application_default_credentials.json',
                    'torturer-firebase/logs/account.json', 'torturer-firebase/logs/torturer-profile.toml',
                    'torturer-firebase/logs/firebase-test-lab-key.json',
                    'torturer-firebase/logs/application_default_credentials.json',
                    'torturer-firebase/logs/test.apk', 'torturer-firebase/output/tests.zip')
        for name in excluded:
            path = self.runner/name
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text('raw secret bytes')
        evidence = self.runner/'torturer-firebase/logs/device-result.xml'
        evidence.write_text('<testsuite failures="1">full assertion detail</testsuite>')
        original = os.scandir
        def scandir(path):
            if Path(path).name in {'private', 'gcloud'}:
                raise AssertionError('collector descended into secret workspace')
            return original(path)
        with patch.object(os, 'scandir', side_effect=scandir):
            destination = self.runner/'bundle'
            launcher.collect_diagnostics(self.runner, destination, self.environment)
        self.assertEqual({p.relative_to(destination).as_posix() for p in destination.rglob('*') if p.is_file()},
                         {'run.json', 'excluded-diagnostics.json', 'torturer-firebase/logs/device-result.xml'})

    def test_firebase_credential_is_only_forwarded_to_candidate_and_malformed_json_is_redacted(self):
        for label in launcher.LABELS:
            child = launcher.child_environment(self.environment, label, self.runner)
            self.assertEqual('FIREBASE_TESTLAB_SA_KEY' in child, label == 'candidate')
        values = launcher.ci_secret_values({'FIREBASE_TESTLAB_SA_KEY': 'malformed-synthetic-key'})
        self.assertEqual(launcher.redact_text('tool error malformed-synthetic-key', values), 'tool error [redacted]')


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
                "test_complete_bundle_includes_prepare_run_cleanup_receipts_screenshots_and_traces",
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


if __name__ == "__main__":
    unittest.main()
