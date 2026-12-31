"""Offline preflight and aggregate-only report for the temporary Windows job."""
import json
from pathlib import Path
import sys


def preflight(workflow, tests):
    text = workflow.read_text()
    for step, marker in (
        ("Fetch the shared profile over pinned SSH", "DOBBY_OUTLINE_TRACE: ${{ matrix.platform == 'windows' && '1' || '0' }}"),
        ("Delete the shared fixture and verify no resources remain", 'DOBBY_OUTLINE_REPORT: ${{ runner.temp }}'),
        ("Preserve bounded Outline handshake metadata", 'path: ${{ runner.temp }}/outline-${{ github.run_id }}.json'),
    ):
        section = text.partition("      - name: " + step + "\n")[2].split("\n      - ", 1)[0]
        if marker not in [line.strip() for line in section.splitlines()]:
            raise ValueError("Missing Outline instrumentation in " + step)
    for name, marker in (
        ("torturer_runner/outline_handshake.py", "def server_events("),
        ("torturer_runner/outline_handshake.py", "tcp-fin|tcp-rst"),
        ("torturer_runner/outline_handshake.py", "early_ack_other"),
        ("disposable_vpn_server/outline_trace.py", "early_ack_other"),
        ("torturer_runner/routing/leak_observation.py", "trace.observe(converted, tcp.ack"),
        ("torturer_runner/routing/leak_observation.py", '"outline-handshake"'),
        ("torturer_runner/ci_cli.py", "outline-trace.key"),
        ("disposable_vpn_server/hetzner.py", "DOBBY_OUTLINE_REPORT"),
    ):
        if marker not in (tests / name).read_text():
            raise ValueError("Missing trace support in " + name)
    print("Outline trace preflight passed")


def verify(rows):
    syn = [r["flow"] for r in rows if r.get("flag") == "syn"]
    ack = [r["flow"] for r in rows if r.get("flag") == "syn_ack"]
    paired = len(set(syn).intersection(ack))
    stats = rows[-1] if rows else {}
    if not rows or rows[0].get("terminal_flags") is not True:
        raise ValueError("Missing FIN/RST coverage in server report")
    if rows[0].get("early_ack") is not True:
        raise ValueError("Missing pre-handshake ACK coverage")
    endings = {name: sum(row.get("flag") == name for row in rows)
               for name in ("client_fin", "server_fin", "client_rst", "server_rst", "early_ack", "early_ack_other")}
    print("Outline server", json.dumps(dict(endings=endings, syn=len(syn), syn_ack=len(ack), paired=paired,
          repeated_syn=len(syn)-len(set(syn)), dropped=stats.get("dropped"),
          unparsed=stats.get("unparsed"), exit_code=stats.get("exit_code"))))
    if not paired or not rows[0].get("started") or stats.get("exit_code") != 0 or stats.get("unparsed") != 0 or stats.get("dropped") != 0:
        raise ValueError("Incomplete Outline trace; cannot attribute packet loss")


if __name__ == "__main__":
    if len(sys.argv) == 1:
        preflight(Path(".github/workflows/torturer_cli.yml"), Path("torturer"))
    else:
        verify(json.loads(Path(sys.argv[1]).read_text()))
