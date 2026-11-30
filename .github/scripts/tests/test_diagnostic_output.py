import contextlib
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest import mock

SCRIPTS = Path(__file__).resolve().parents[1]


def load(name, path):
    spec = importlib.util.spec_from_file_location(name, path)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    return module


collector = load("collector", SCRIPTS / "collect_diagnostics.py")
android = load("android_diagnostics", SCRIPTS / "android/android_emulator_diagnostics.py")


class DiagnosticOutputTests(unittest.TestCase):
    def test_large_logs_remain_exact_in_artifact_with_only_manifest_on_console(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            source = root / "raw"
            source.mkdir()
            payload = b"sentinel diagnostic payload\x00\xff\n" * 100000 + b"last line"
            (source / "android-logcat.txt").write_bytes(payload)
            binary = bytes(range(256))
            (source / "capture.bin").write_bytes(binary)
            stdout, stderr = io.StringIO(), io.StringIO()
            with mock.patch.dict(os.environ, {"DOBBY_COLLECT_VERBOSE_STDERR": "0"}), contextlib.redirect_stdout(stdout), contextlib.redirect_stderr(stderr):
                records = collector.collect([source], root / "artifact")
            self.assertEqual(stderr.getvalue(), "")
            self.assertLess(len(stdout.getvalue()), 2000)
            record = next(row for row in records if row["kind"] == "text")
            self.assertEqual(record["line_count"], 100001)
            self.assertEqual(record["sha256"], hashlib.sha256(payload).hexdigest())
            self.assertEqual(record["bytes"], len(payload))
            self.assertEqual((root / "artifact/raw/android-logcat.txt").read_bytes(), payload)
            self.assertEqual((root / "artifact/raw/capture.bin").read_bytes(), binary)
            self.assertEqual(json.loads((root / "artifact/manifest.json").read_text())["files"], records)
            self.assertEqual([json.loads(line) for line in stdout.getvalue().splitlines()], records)

    def test_verbose_forwarding_requires_exact_opt_in(self):
        for value in ("", "true", "1"):
            with self.subTest(value=value), tempfile.TemporaryDirectory() as directory:
                root = Path(directory)
                source = root / "raw"
                source.mkdir()
                (source / "failure.log").write_text("failure sentinel")
                stderr = io.StringIO()
                with mock.patch.dict(os.environ, {"DOBBY_COLLECT_VERBOSE_STDERR": value}), contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(stderr):
                    collector.collect([source], root / "artifact")
                self.assertEqual("failure sentinel" in stderr.getvalue(), value == "1")

    def test_adb_trace_requires_exact_opt_in_and_clears_inherited_flags(self):
        for value in ("", "0", "true", "1"):
            with self.subTest(value=value), mock.patch.dict(os.environ, {"ENABLE_ADB_TRACE": value, "ADB_TRACE": "auth,transport"}):
                android.configure_adb_trace()
                self.assertEqual(os.environ.get("ADB_TRACE"), "auth,transport,sockets" if value == "1" else None)

    def test_workflow_exposes_disabled_trace_input_and_guards_daemon_collection(self):
        # Parse with BaseLoader so GitHub's `on` remains a string under YAML 1.1.
        import yaml
        workflow = yaml.load((SCRIPTS.parents[0] / "workflows/qualification_platform.yml").read_text(), Loader=yaml.BaseLoader)
        option = workflow["on"]["workflow_call"]["inputs"]["enable_adb_trace"]
        self.assertEqual(option["default"], "false")
        steps = workflow["jobs"]["qualification"]["steps"]
        retain = next(step for step in steps if step["name"] == "Retain Android daemon transport diagnostics")
        self.assertIn("inputs.enable_adb_trace", retain["if"])
        setup = next(step["run"] for step in steps if "android-adbd-trace-prepare" in step.get("run", ""))
        self.assertIn('if [ "$ENABLE_ADB_TRACE" = 1 ]; then', setup)
        self.assertIn('env -u ADB_TRACE "${adb_trace_env[@]}"', setup)

