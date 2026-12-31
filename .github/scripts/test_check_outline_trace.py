import contextlib
import io
from pathlib import Path
import tempfile
import unittest
from check_outline_trace import preflight, verify


class TraceTest(unittest.TestCase):
    def test_missing_direction_or_metadata(self):
        a = dict(flow='a', flag='syn')
        b = dict(flow='a', flag='syn_ack')
        stats = dict(exit_code=0, dropped=0, unparsed=0)
        start = dict(started=True, terminal_flags=True, early_ack=True)
        with contextlib.redirect_stdout(io.StringIO()): verify([start,a,a,b,stats])
        for rows in ([], [dict(started=True,terminal_flags=True),a,b,stats], [dict(started=True),a,b,stats], [start,a,stats], [start,b,stats], [start,a,b],
                     [start,a,dict(b,flow='b'),stats], [start,a,b,dict(stats,dropped=1)],
                     [start,a,b,dict(stats,unparsed=1)], [start,a,b,dict(stats,exit_code=1)]):
            with contextlib.redirect_stdout(io.StringIO()), self.assertRaises(ValueError):
                verify(rows)

    def test_missing_workflow_wiring(self):
        workflow = Path('.github/workflows/torturer_cli.yml')
        tests = Path('torturer')
        preflight(workflow, tests)
        with tempfile.TemporaryDirectory() as root:
            broken = Path(root) / 'workflow'
            for key in ('DOBBY_OUTLINE_TRACE', 'DOBBY_OUTLINE_REPORT', 'Preserve bounded Outline'):
                broken.write_text(workflow.read_text().replace(key, 'removed'))
                with contextlib.redirect_stdout(io.StringIO()), self.assertRaises(ValueError):
                    preflight(broken, tests)

    def test_artifact_round_trip(self):
        import json
        import runpy
        launcher = runpy.run_path(".github/scripts/run_private_torturer.py")
        with tempfile.TemporaryDirectory() as root:
            tmp = Path(root).resolve()
            for name, label in (("DOBBY_OUTLINE_TRACE", "hetzner-fetch"),
                                ("DOBBY_OUTLINE_REPORT", "hetzner-down")):
                env = launcher["child_environment"]({name: "test"}, label, tmp)
                self.assertEqual(env.get(name), "test")
            logs = tmp / "torturer-cli/logs"
            (logs / "installed-backend").mkdir(parents=True)
            packets = [dict(flow="a"*24, flag=flag, local_port=54123, at_us=123456)
                       for flag in ("syn", "syn_ack")]
            client = {"event":"outline-handshake", "omitted":0, "packets":packets}
            socket = dict(endpoint_local_port=54123, dial_start_us=123456,
                          dial_duration_us=1147249, tcp_syn_retransmits=1)
            key = tmp / "torturer-cli/outline-trace.key"
            key.write_text("test-only-value")
            direct = dict(probe="9.9.9.9/4/udp", queries=1, replies=0, elapsed_ms=1001)
            paths = [("functional.stdout.log", client), ("installed-backend/backend.jsonl", socket),
                     ("functional.stderr.log", {"direct_dns_evidence": [direct]})]
            for name, row in paths:
                (logs / name).write_text(json.dumps(row)+"\n")
            dst = tmp / "cli-diagnostics"
            launcher["collect_diagnostics"](tmp, dst, {})
            for name, row in paths:
                self.assertEqual(json.loads((dst/"torturer-cli/logs"/name).read_text()), row)
            self.assertFalse((dst/"torturer-cli/outline-trace.key").exists())
