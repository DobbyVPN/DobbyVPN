"""Read-only, best-effort live diagnostics for the hosted Linux CLI job."""
import os
from pathlib import Path
import runpy
import time


def defaults(proc):
    result = set()
    for line in (proc / "net/route").read_text().splitlines()[1:]:
        fields = line.split()
        if (len(fields) >= 8 and fields[1] == fields[7] == "00000000"
                and int(fields[3], 16) & 1 and fields[0].isalnum()):
            result.add(fields[0])
    return result


def counter(path, key, divisor=1):
    try:
        for line in path.read_text().splitlines():
            fields = line.split()
            if fields and fields[0] == key:
                return int(fields[1]) // divisor
    except (OSError, ValueError, IndexError):
        pass
    return -1


def network(proc, devices, initial):
    # Track the original uplink even if the VPN changes the preferred route.
    try:
        routed = int(bool(initial & defaults(proc))) if initial else -1
    except (OSError, ValueError):
        routed = -1
    try:
        carrier = int(any((devices / name / "carrier").read_text().strip() == "1"
                          for name in initial)) if initial else -1
    except OSError:
        carrier = -1
    return carrier, routed


def observe(read_progress, root, proc, devices, clock=time.monotonic, sleep=time.sleep):
    try:
        initial = defaults(proc)
    except (OSError, ValueError):
        initial = set()
    start = changed = clock()
    previous = last_state = None
    last_print = -30
    notices = 0
    while True:
        elapsed = int(clock() - start)
        try:
            # The pinned launcher checks file type, symlinks, size and public tokens.
            stage, size = read_progress(root)
        except (OSError, ValueError):
            stage, size = None, None
        if size != previous:
            changed = clock()
            previous = size
        idle = int(clock() - changed)
        carrier, route = network(proc, devices, initial)
        transition = "functional.network-transition" in (stage or "").split()
        state = (transition, carrier, route, idle >= 60)
        if state != last_state or elapsed - last_print >= 30:
            memory = counter(proc / "meminfo", "MemAvailable:", 1024)
            kills = counter(proc / "vmstat", "oom_kill")
            line = (f"linux-cli elapsed_s={elapsed} stage={stage or 'pending'} "
                    f"quiet_s={idle} carrier={carrier} original_default_v4={route} "
                    f"available_mib={memory} oom_kills={kills}")
            # Attempt a check annotation before each outage, even if the job
            # never reaches artifact upload. Delivery requires a connected agent.
            if notices < 9 and (last_state is None or
                                (transition and not last_state[0]) or
                                (state[3] and not last_state[3])):
                line = "::notice title=Linux CLI checkpoint::" + line
                notices += 1
            print(line, flush=True)
            last_state = state
            last_print = elapsed
        sleep(1)


if __name__ == "__main__":
    launcher = runpy.run_path(str(Path(__file__).with_name("run_private_torturer.py")))
    observe(launcher["linux_functional_progress"], Path(os.environ["RUNNER_TEMP"]),
            Path("/proc"), Path("/sys/class/net"))
