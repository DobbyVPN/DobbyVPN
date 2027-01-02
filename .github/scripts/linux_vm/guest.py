"""Run the original installed CLI suite. Transport progress independently of IP."""
import json
import os
from pathlib import Path
import runpy
import subprocess
import sys
import tarfile
import threading
import time

ROOT = Path('/home/ubuntu/product')
TMP = Path('/home/ubuntu/tmp')
PORT = Path('/dev/virtio-ports')
LIMIT = 'DOBBYVPN_COMMAND_DEADLINE_MONOTONIC'


def run_phase(action, deadline):
    env = dict(os.environ, RUNNER_TEMP=str(TMP), GITHUB_WORKSPACE=str(ROOT),
               GITHUB_EVENT_NAME='workflow_dispatch', GITHUB_REF=Path('/mnt/input/ref').read_text(),
               GITHUB_SHA=subprocess.check_output(['git','rev-parse','HEAD'],text=True).strip(),
               RUNNER_OS='Linux', PLATFORM='linux', CI='true', GITHUB_ACTIONS='true')
    cleanup = action == 'cleanup'
    if not cleanup:
        env[LIMIT] = str(deadline)
    args = ['python3', '.github/scripts/run_private_torturer.py', '--torturer-root', str(ROOT/'torturer'),
            '--label', 'cli' if action == 'run' else 'candidate',
            '--timeout-seconds', '180' if cleanup else '2700', '--',
            'python3', '-m', 'torturer_runner.ci_cli', action, '--platform', 'linux',
            '--product-root', str(ROOT), '--run-dir', str(TMP/'torturer-cli')]
    if not cleanup:
        args += ['--profile', str(TMP/'torturer-profile.toml')]
    with (PORT/'phase').open('w') as phase:
        print(action, file=phase, flush=True)
        return subprocess.run(args, cwd=ROOT, env=env).returncode


def route_kind():
    # Kernel route lookup only, no probe traffic and no exported interface identifiers.
    try:
        result = subprocess.run(['ip', '-j', '-4', 'route', 'get', '192.0.2.1'],
                                capture_output=True, timeout=0.5)
        if result.returncode:
            return 'unreachable' if b'unreachable' in result.stderr.lower() else 'unknown'
        device = json.loads(result.stdout)[0]['dev']
        interface = Path('/sys/class/net') / device
        if (interface / 'tun_flags').exists():
            return 'tun'
        return 'uplink' if (interface / 'device').exists() else 'other'
    except (OSError, ValueError, TypeError, KeyError, IndexError, subprocess.TimeoutExpired):
        return 'unknown'


def heartbeat(port):
    counters = {}
    try:
        labels, values = (line.split() for line in Path('/proc/net/snmp').read_text().splitlines()
                          if line.startswith('Tcp:'))
        counters = dict(zip(labels, values))
    except (OSError, ValueError):
        pass
    fields = ['ActiveOpens', 'AttemptFails', 'EstabResets', 'RetransSegs', 'OutSegs']
    print(int(time.monotonic()), *(counters.get(k, -1) for k in fields), file=port, flush=True)


def pump(stop):
    offset = 0
    source = TMP/'torturer-cli/logs/functional.stdout.log'
    with (PORT/'progress').open('wb') as stream, (PORT/'health').open('w') as health:
        while True:
            done = stop.wait(2)
            heartbeat(health)
            print("route", int(time.time()*1000), route_kind(), file=health, flush=True)
            if source.is_file():
                with source.open('rb') as current:
                    current.seek(offset)
                    while block := current.read(65536):
                        stream.write(block)
                    offset = current.tell()
                stream.flush()
            if done:
                return


def main():
    os.chdir(ROOT)
    deadline = time.monotonic() + float(Path('/mnt/input/budget').read_text()) - time.time()
    stop = threading.Event()
    sender = threading.Thread(target=pump, args=(stop,), daemon=True)
    sender.start()
    result = 1
    try:
        for phase in ('prepare', 'run'):
            print('phase', phase, flush=True)
            result = run_phase(phase, deadline)
            if result:
                break
    finally:
        print('phase cleanup', flush=True)
        cleanup = run_phase('cleanup', deadline)
        stop.set()
        sender.join(10)
        output = TMP/'cli-diagnostics'
        runpy.run_path('.github/scripts/run_private_torturer.py')['collect_diagnostics'](TMP, output, os.environ)
        with (PORT/'evidence').open('wb') as dest, tarfile.open(fileobj=dest, mode='w|gz') as archive:
            for file in output.rglob('*'):
                if file.is_file() and not file.is_symlink():
                    archive.add(file, arcname=file.relative_to(output), recursive=False)
    return result or cleanup


if __name__ == '__main__':
    sys.exit(main())
