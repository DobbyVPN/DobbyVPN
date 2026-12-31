import contextlib
import io
import json
from pathlib import Path
import runpy
import tempfile
import unittest

monitor = runpy.run_path(str(Path(__file__).with_name("linux_cli_progress.py")))
read = runpy.run_path(str(Path(__file__).with_name("run_private_torturer.py")))["linux_functional_progress"]


class ProgressTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.log = self.root / "torturer-cli/logs/functional.stdout.log"
        self.log.parent.mkdir(parents=True)
        self.route = self.root / "net/route"
        self.route.parent.mkdir()
        self.routes = "header\nprivate0 00000000 01020304 0003 0 0 10 00000000\n"
        self.route.write_text(self.routes)
        self.carrier = self.root / "private0/carrier"
        self.carrier.parent.mkdir()
        self.carrier.write_text("1")
        (self.root / "meminfo").write_text("MemAvailable: 2048 kB")
        (self.root / "vmstat").write_text("oom_kill 4")

    def capture(self, update, limit):
        seconds = 0

        def tick(delay):
            nonlocal seconds
            seconds += delay
            if seconds >= limit:
                raise StopIteration
            update(seconds)

        output = io.StringIO()
        with contextlib.redirect_stdout(output), self.assertRaises(StopIteration):
            monitor["observe"](read, self.root, self.root, self.root, lambda: seconds, tick)
        return output.getvalue()

    def test_disconnect_and_recovery(self):
        def step(t):
            self.route.write_text(self.routes if t == 2 else self.routes.replace("private0", "tun0"))
            self.carrier.write_text(str(t - 1))

        text = self.capture(step, 3)
        self.assertIn("carrier=0 original_default_v4=0", text)
        self.assertEqual(text.count("carrier=1 original_default_v4=1"), 2)
        self.assertIn("available_mib=2 oom_kills=4", text)
        self.assertNotIn("private0", text)
        self.assertNotIn("01020304", text)

    def test_untrusted_progress_and_notice_limit(self):
        def step(t):
            self.log.write_text(json.dumps(dict(kind="dobbyvpn.functional.progress",
                scenario="functional.network-transition" if t % 2 else "functional.configure",
                protocol="OUTLINE", operation_id="::error::private")) + "\n")

        text = self.capture(step, 24)
        self.assertIn("::linux-cli elapsed_s=1 stage=OUTLINE functional.network-transition", text)
        self.assertNotIn("private", text)
        self.assertEqual(text.count("::notice"), 9)

    def test_missing_and_stale(self):
        self.route.unlink()
        self.log.symlink_to(self.carrier)
        text = self.capture(lambda _: None, 62)
        self.assertIn("stage=pending quiet_s=60 carrier=-1 original_default_v4=-1", text)
        self.assertEqual(text.count("::notice"), 2)
