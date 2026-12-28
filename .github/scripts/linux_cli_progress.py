"""Branch-only Linux CI observer. Never emit addresses, output text or packet data."""
import json
import os
from pathlib import Path
import shutil
import time

SCENARIOS = {"configure", "core-connection", "start-stop-start", "product-process-loss",
             "network-transition", "profile-switch"}
EVENTS = {"scenario-start", "scenario-finish", "operation-start", "operation-error",
          "scenario-cleanup-start", "scenario-cleanup-finish"}
OPS = {"connect", "disconnect", "reconnect", "observe_tunnel", "observe_routing_identity",
       "network_transition", "observe_leak", "inspect_cleanup", "switch_profile",
       "configure", "measure_sustained_load"}


def stage(line):
    try:
        row = json.loads(line)
        if not isinstance(row, dict) or row.get("kind") != "dobbyvpn.functional.progress":
            return None
        index = row.get("connection_index")
        scenario = str(row.get("scenario")).removeprefix("functional.")
        event, operation = row.get("event"), row.get("operation")
        if type(index) is not int or not 0 <= index < 256 or scenario not in SCENARIOS or event not in EVENTS:
            return None
        return index, scenario, event, operation if operation in OPS else "-"
    except (ValueError, TypeError, RecursionError):
        return None


def defaults():
    return {f[0] for line in Path("/proc/net/route").read_text().splitlines()
            if len(f := line.split()) >= 8 and f[1] == f[7] == "00000000" and int(f[3], 16) & 1}


def stats(root, original):
    now = defaults()
    carrier = any((Path("/sys/class/net") / dev / "operstate").read_text().strip() == "up"
                  for dev in original)
    free = next(int(line.split()[1]) for line in Path("/proc/meminfo").read_text().splitlines()
                if line.startswith("MemAvailable:"))
    oom = next((int(line.split()[1]) for line in Path("/proc/vmstat").read_text().splitlines()
                if line.startswith("oom_kill ")), -1)
    stderr = root / "functional.stderr.log"
    return (int(carrier), int(bool(now & original)), free // 1024, oom,
            shutil.disk_usage(root.parent).free // 1048576,
            stderr.stat().st_size // 1048576 if stderr.exists() else 0)


def monitor(root):
    original = defaults()
    start = time.monotonic()
    position, last, since = 0, None, -60
    state = ("-", "startup", "-", "-")
    progress = root / "functional.stdout.log"
    while True:
        try:
            if progress.is_file():
                with progress.open("rb") as stream:
                    stream.seek(position)
                    for line in stream:
                        if not line.endswith(b"\n"):
                            break
                        position += len(line)
                        if len(line) <= 65536:
                            state = stage(line) or state
            elapsed = int(time.monotonic() - start)
            values = stats(root, original)
            signature = (state, values[:2], values[3])
            if signature != last or elapsed - since >= 15:
                print("linux-watch", elapsed, *state, "link route memMiB oom diskMiB stderrMiB",
                      *values, flush=True)
                since, last = elapsed, signature
        except (OSError, ValueError, StopIteration):
            if last is not None:
                print("linux-watch sample unavailable", flush=True)
            last = None
        time.sleep(0.5)


if __name__ == "__main__":
    monitor(Path(os.environ["RUNNER_TEMP"]) / "torturer-cli" / "logs")
