#!/usr/bin/env python3
"""Run pinned private checks with runner-local diagnostics and fixed public status."""
from __future__ import annotations

import argparse
import ctypes
import json
import math
import os
from pathlib import Path
import re
import secrets
import signal
import subprocess
import sys
import tempfile
import time

WINDOWS = os.name == "nt"
ACL_CONTEXT = r'''$ErrorActionPreference = 'Stop'
$path = $env:DOBBY_PRIVATE_PATH
$sid = [Security.Principal.WindowsIdentity]::GetCurrent().User
$allowed = @(@($sid.Value, 'S-1-5-18', 'S-1-5-32-544') | Select-Object -Unique)
$item = Get-Item -LiteralPath $path -Force
if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) { throw 'private path is a reparse point' }
'''
ACL_VERIFY = r'''$observed = Get-Acl -LiteralPath $path
$rules = @($observed.GetAccessRules($true, $true, [Security.Principal.SecurityIdentifier]))
$identities = @($rules | ForEach-Object { $_.IdentityReference.Value } | Select-Object -Unique)
if (-not $observed.AreAccessRulesProtected -or $observed.GetOwner([Security.Principal.SecurityIdentifier]).Value -ne $sid.Value -or
    $rules.Count -ne $allowed.Count -or $identities.Count -ne $allowed.Count) { throw 'private DACL verification failed' }
foreach ($rule in $rules) {
  if ($rule.IdentityReference.Value -notin $allowed -or $rule.IsInherited -or $rule.AccessControlType -ne 'Allow' -or
      $rule.FileSystemRights -ne [Security.AccessControl.FileSystemRights]::FullControl) { throw 'private DACL verification failed' }
}
'''
ACL_SCRIPT = ACL_CONTEXT + r'''if ($item.PSIsContainer) {
  $acl = [Security.AccessControl.DirectorySecurity]::new()
} else {
  $acl = [Security.AccessControl.FileSecurity]::new()
}
$acl.SetOwner($sid)
$acl.SetAccessRuleProtection($true, $false)
foreach ($identity in $allowed) {
  $principal = [Security.Principal.SecurityIdentifier]::new($identity)
  if ($item.PSIsContainer) {
    $rule = [Security.AccessControl.FileSystemAccessRule]::new($principal, 'FullControl', 'ContainerInherit,ObjectInherit', 'None', 'Allow')
  } else {
    $rule = [Security.AccessControl.FileSystemAccessRule]::new($principal, 'FullControl', 'Allow')
  }
  $acl.AddAccessRule($rule)
}
Set-Acl -LiteralPath $path -AclObject $acl
''' + ACL_VERIFY


def restrict(path: Path, *, verify_only: bool = False) -> None:
    if path.is_symlink():
        raise ValueError("private path cannot be a symlink")
    if WINDOWS:
        # Environment transport preserves native paths, spaces and apostrophes.
        subprocess.run(["powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command",
                        ACL_CONTEXT + ACL_VERIFY if verify_only else ACL_SCRIPT],
                       env={**os.environ, "DOBBY_PRIVATE_PATH": str(path.resolve())},
                       check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=15)
    else:
        path.chmod(0o700 if path.is_dir() else 0o600)


LABELS = (
    "go-tests", "go-race", "go-native-runtime", "python-tests", "local-protocol",
    "windows-mutations", "swift-unit", "swift-mutations", "android-unit", "android-mutations",
    "candidate", "mini", "hetzner-up", "hetzner-fetch", "hetzner-down", "hetzner-reap",
)
COMMAND_FILES = ("GITHUB_STEP_SUMMARY", "GITHUB_OUTPUT", "GITHUB_ENV", "GITHUB_PATH")
COMMAND_DEADLINE_ENV = "DOBBYVPN_COMMAND_DEADLINE_MONOTONIC"
FAILURE_STAGES = frozenset({
    "mini-bootstrap", "prepare", "run", "cleanup", "candidate-build", "candidate-build-and-test-pair",
    "desktop-package-build-install", "desktop-package-build", "desktop-package-install",
    "desktop-source-isolate", "desktop-source-restore", "build-control-user-sid",
    "network-interface", "release-stop-service", "service-start", "hosted-scm-start",
    "service-identity", "service-ready-pipe", "functional", "functional-suite",
    "android-package-install", "adapter-reset", "finalization", "scenario-cleanup",
})
# These are public contract tokens, not patterns accepting private identifiers.
FAILURE_SCENARIOS = frozenset({
    "functional.configure", "functional.core-connection", "functional.start-stop-start",
    "functional.product-process-loss",
})
FAILURE_CODES = frozenset({
    "ASSERTION_FAILED", "CAPABILITY_UNAVAILABLE", "SCENARIO_TIMEOUT", "PLATFORM_DEADLINE_EXCEEDED",
    "COMMAND_TIMEOUT", "COMMAND_START_FAILED", "COMMAND_INVALID", "CONFIGURE_REJECTED", "CONNECT_FAILED", "CONNECT_TIMEOUT",
    "CONNECTION_INVENTORY_REJECTED", "CONNECTION_INVENTORY_INVALID", "CONNECTION_NOT_SELECTED",
    "CONFIGURATION_NOT_ACCEPTED", "STATUS_FAILED", "DISCONNECT_FAILED", "DISCONNECT_TIMEOUT",
    "RECONNECT_CONNECT_FAILED", "RECONNECT_NOT_ESTABLISHED", "RECONNECT_TIMEOUT",
    "ROUTING_OBSERVATION_FAILED", "ROUTING_OBSERVATION_INVALID", "ROUTING_OBSERVATION_TIMEOUT",
    "ROUTING_OBSERVATION_ROUTE_FAILED", "ROUTING_OBSERVATION_SNAPSHOT_FAILED",
    "ROUTING_PROBE_RESOLUTION_FAILED", "ROUTING_PROBE_UNAVAILABLE", "ROUTING_PROBE_FAILED",
    "EXTERNAL_IDENTITY_FAILED", "EXTERNAL_IDENTITY_INVALID", "STABILITY_TIMEOUT",
    "STABILITY_ENDPOINT_CHANGED", "STABILITY_ENDPOINT_UNAVAILABLE", "MEASUREMENT_SERVICE_UNAVAILABLE",
    "THROUGHPUT_FAILED", "THROUGHPUT_INVALID", "THROUGHPUT_TIMEOUT", "THROUGHPUT_UNAVAILABLE",
    "THROUGHPUT_UPLOAD_UNAVAILABLE", "CLEANUP_STATUS_FAILED", "RESET_FAILED", "RESET_CLEANUP_UNVERIFIED",
    "PROCESS_LOSS_CONNECT_FAILED", "PROCESS_LOSS_PROFILE_CHANGED", "PROCESS_LOSS_NOT_RECOVERED",
    "PROCESS_LOSS_ROUTING_NOT_RECOVERED", "PROCESS_LOSS_TIMEOUT",
    "SERVICE_PID_PROBE_FAILED", "SERVICE_PID_NOT_CANDIDATE", "SERVICE_RESTART_NOT_READY",
})
FAILURE_SUBSTEPS = frozenset({
    "configure", "connect", "tunnel", "routing", "stability", "throughput", "disconnect", "cleanup",
    "reconnect", "second-tunnel", "second-routing", "final-disconnect", "process_loss",
})
FAILURE_PROTOCOLS = frozenset({"OUTLINE", "XRAY", "TRUST_TUNNEL"})
FAILURE_ROUTING_PHASES = frozenset({"direct", "blocked", "tunneled", "restored"})


def allowed_token(value, allowed):
    return value if isinstance(value, str) and value in allowed else None


def diagnostic_lines(stream):
    """Read bounded ASCII records from the retained descriptor, never a pathname."""
    stream.seek(0)
    while raw := stream.readline(16 * 1024 + 1):
        if len(raw) > 16 * 1024:
            while not raw.endswith(b"\n"):
                raw = stream.readline(16 * 1024 + 1)
                if not raw:
                    break
            continue
        try:
            yield raw.decode("ascii").rstrip("\r\n")
        except UnicodeDecodeError:
            continue


def failure_context(stream) -> tuple[str | None, str | None]:
    """Select failed scenario/stage codes without publishing diagnostic text."""
    scenario = stage = None
    try:
        for line in diagnostic_lines(stream):
            try:
                record = json.loads(line)
            except (ValueError, RecursionError):
                record = None
            if isinstance(record, dict):
                kind, event = record.get("kind"), record.get("event")
                if kind == "dobbyvpn.functional.progress" and event == "scenario-finish" and record.get("outcome") in ("failed", "error", "unavailable"):
                    value = record.get("scenario")
                    if scenario is None and allowed_token(value, FAILURE_SCENARIOS):
                        scenario = value
                if kind == "dobbyvpn.local_vm.progress" and event == "phase-finish" and record.get("status") in ("failed", "interrupted"):
                    value = record.get("command_label") if record.get("phase") == "command" else record.get("phase")
                    # Nested failures finish before their parents: retain the
                    # first specific stage rather than the enclosing run.
                    if stage is None and isinstance(value, str) and value in FAILURE_STAGES:
                        stage = value
            elif stage is None:
                # Legacy LocalVMError messages have no structured progress.
                match = re.fullmatch(r"(?:torturer_runner\.local_vm_runtime\.)?LocalVMError: ([a-z0-9-]+):[^\r\n]*", line)
                if match and match[1] in FAILURE_STAGES:
                    stage = match[1]
    except OSError:
        pass
    return scenario, stage


def failure_details(stream) -> dict[str, str]:
    """Select one primary structured failure; never parse exception messages.

    Operation errors precede scenario cleanup and enclosing command failures.
    Do not combine a primary error with tokens from a later cleanup failure.
    """
    try:
        for line in diagnostic_lines(stream):
            try:
                record = json.loads(line)
            except (ValueError, RecursionError):
                continue
            if not isinstance(record, dict) or record.get("kind") != "dobbyvpn.functional.progress":
                continue
            event = record.get("event")
            if event == "operation-error":
                code = record.get("code")
            elif event == "scenario-finish" and record.get("outcome") in ("failed", "error", "unavailable"):
                code = record.get("failure_code")
            else:
                continue
            fields = (("failure_code", code, FAILURE_CODES),
                      ("substep", record.get("operation_id"), FAILURE_SUBSTEPS),
                      ("protocol", record.get("protocol"), FAILURE_PROTOCOLS),
                      ("routing_phase", record.get("routing_phase"), FAILURE_ROUTING_PHASES))
            return {key: value for key, raw, allowed in fields
                    if (value := allowed_token(raw, allowed)) is not None}
    except OSError:
        pass
    return {}


def failure_reason(stream) -> str:
    """Map known diagnostics to constants; never publish any captured bytes.

    Treat output as untrusted (including forged codes and workflow commands).
    Read a bounded tail, and return only literals owned by this launcher.
    """
    try:
        # Use the parent's retained descriptor, even if a child replaced the
        # pathname with a symlink, device or FIFO.
        stream.seek(0, os.SEEK_END)
        stream.seek(max(0, stream.tell() - 128 * 1024))
        data = stream.read(128 * 1024)
    except OSError:
        return "COMMAND_EXECUTION"
    # Argument validation fails before a child can emit a functional failure
    # code. Recognize only the exact LocalVMError and an allowlisted stage;
    # neither the exception text nor a captured identifier is published.
    for line in data.splitlines():
        match = re.fullmatch(
            rb"(?:torturer_runner\.local_vm_runtime\.)?LocalVMError: ([a-z0-9-]+): invalid command",
            line,
        )
        if match and match[1].decode("ascii") in FAILURE_STAGES:
            return "COMMAND_INVALID"
    signatures = (
        (b"A compatible .NET SDK was not found", "DOTNET_SDK_MISMATCH"),
        (b"requires an inherited platform deadline", "MISSING_COMMAND_DEADLINE"),
        (b"platform deadline expired before", "COMMAND_DEADLINE_EXPIRED"),
        (b"No module named pip", "MISSING_PIP"),
        (b"JAVA_HOME is not set", "MISSING_JAVA"),
        (b"JAVA_HOME is set to an invalid directory", "MISSING_JAVA"),
        (b"SDK location not found", "MISSING_ANDROID_SDK"),
        (b"Android NDK LLVM toolchain is unavailable", "MISSING_ANDROID_NDK"),
        (b"Could not resolve all", "DEPENDENCY_RESOLUTION"),
        (b"Verification failed for", "DEPENDENCY_VERIFICATION"),
        (b"unable to create native thread", "HOST_RESOURCE_LIMIT"),
        (b"Gradle build daemon disappeared unexpectedly", "GRADLE_DAEMON_LOST"),
    )
    return next((code for signature, code in signatures if signature in data), "COMMAND_EXECUTION")


def verify_checkout(product: Path, torturer: Path, environment: dict[str, str]) -> None:
    pin = (product / ".github/torturer-revision").read_text().strip()
    if not re.fullmatch(r"[0-9a-f]{40}", pin) or not torturer.is_dir() or not (torturer / ".git").exists():
        raise ValueError("immutable checkout required")
    head = subprocess.run(["git", "-C", str(torturer), "rev-parse", "HEAD"],
                          stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, check=True, timeout=15)
    if head.stdout.decode("ascii").strip() != pin:
        raise ValueError("checkout revision mismatch")
    if (environment.get("GITHUB_EVENT_NAME") in {"push", "workflow_dispatch"}
            and environment.get("GITHUB_REF") == "refs/heads/main"):
        # Authenticated checkout fetches full history on main before removing
        # its deploy key. PRs may deliberately pin an unmerged paired change.
        subprocess.run(["git", "-C", str(torturer), "merge-base", "--is-ancestor",
                        pin, "refs/remotes/origin/main"], check=True,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=15)
    # Checkout uses persist-credentials:false. Also clear any local credential
    # configuration left by an interrupted checkout before running either tree.
    for root in (product, torturer):
        keys = subprocess.run(["git", "-C", str(root), "config", "--local", "--name-only",
                               "--get-regexp", r"(extraheader|sshcommand|credential\..*)$"],
                              stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=15, check=False)
        if keys.returncode not in (0, 1):
            raise ValueError("could not inspect checkout credentials")
        for key in keys.stdout.decode().splitlines():
            subprocess.run(["git", "-C", str(root), "config", "--local", "--unset-all", key],
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, timeout=15, check=True)


def child_environment(environment: dict[str, str], label: str, scratch: Path) -> dict[str, str]:
    child = {key: value for key, value in environment.items()
             if not key.upper().startswith(("GIT_", "SSH_", "TORTURER_", "ACTIONS_"))
             and key.upper() not in {"GITHUB_TOKEN", "GH_TOKEN", "GH_ENTERPRISE_TOKEN", "ACTIONS_STEP_DEBUG"}}
    if not label.startswith("hetzner-"):
        child.pop("HETZNER_API_TOKEN", None)
        child.pop("HETZNER_SSH_KEY", None)
    child.update({key: os.devnull for key in COMMAND_FILES})
    child.update(GIT_CONFIG_GLOBAL=os.devnull, GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_COUNT="0",
                 GIT_TERMINAL_PROMPT="0", GIT_SSH_COMMAND=(
                     f'ssh -F "{os.devnull}" -o IdentityAgent=none -o IdentitiesOnly=yes '
                     f'-o BatchMode=yes -o IdentityFile="{os.devnull}"'),
                 TMPDIR=str(scratch), TMP=str(scratch), TEMP=str(scratch), PYTHONUNBUFFERED="1",
                 GOCACHE=str(scratch.parent / "torturer-go-cache"))
    return child


class _JobLimits(ctypes.Structure):
    _fields_ = [
        ("PerProcessUserTimeLimit", ctypes.c_int64), ("PerJobUserTimeLimit", ctypes.c_int64),
        ("LimitFlags", ctypes.c_uint32), ("MinimumWorkingSetSize", ctypes.c_size_t),
        ("MaximumWorkingSetSize", ctypes.c_size_t), ("ActiveProcessLimit", ctypes.c_uint32),
        ("Affinity", ctypes.c_size_t), ("PriorityClass", ctypes.c_uint32),
        ("SchedulingClass", ctypes.c_uint32),
    ]


class _JobExtendedLimits(ctypes.Structure):
    _fields_ = [
        ("BasicLimitInformation", _JobLimits), ("IoInfo", ctypes.c_uint64 * 6),
        ("ProcessMemoryLimit", ctypes.c_size_t), ("JobMemoryLimit", ctypes.c_size_t),
        ("PeakProcessMemoryUsed", ctypes.c_size_t), ("PeakJobMemoryUsed", ctypes.c_size_t),
    ]


class _JobAccounting(ctypes.Structure):
    _fields_ = [
        ("TotalUserTime", ctypes.c_int64), ("TotalKernelTime", ctypes.c_int64),
        ("ThisPeriodTotalUserTime", ctypes.c_int64), ("ThisPeriodTotalKernelTime", ctypes.c_int64),
        ("TotalPageFaultCount", ctypes.c_uint32), ("TotalProcesses", ctypes.c_uint32),
        ("ActiveProcesses", ctypes.c_uint32), ("TotalTerminatedProcesses", ctypes.c_uint32),
    ]


class _ThreadEntry(ctypes.Structure):
    _fields_ = [
        ("dwSize", ctypes.c_uint32), ("cntUsage", ctypes.c_uint32),
        ("th32ThreadID", ctypes.c_uint32), ("th32OwnerProcessID", ctypes.c_uint32),
        ("tpBasePri", ctypes.c_int32), ("tpDeltaPri", ctypes.c_int32), ("dwFlags", ctypes.c_uint32),
    ]


class WindowsJob:
    """Contain a suspended child before it can create any descendants."""

    def __init__(self):
        self.kernel = ctypes.WinDLL("kernel32", use_last_error=True)
        handle, uint, pointer = ctypes.c_void_p, ctypes.c_uint32, ctypes.c_void_p
        signatures = {
            "CreateJobObjectW": ([pointer, ctypes.c_wchar_p], handle),
            "SetInformationJobObject": ([handle, ctypes.c_int, pointer, uint], ctypes.c_int),
            "AssignProcessToJobObject": ([handle, handle], ctypes.c_int),
            "CreateToolhelp32Snapshot": ([uint, uint], handle),
            "Thread32First": ([handle, pointer], ctypes.c_int),
            "Thread32Next": ([handle, pointer], ctypes.c_int),
            "OpenThread": ([uint, ctypes.c_int, uint], handle),
            "ResumeThread": ([handle], uint),
            "TerminateJobObject": ([handle, uint], ctypes.c_int),
            "QueryInformationJobObject": ([handle, ctypes.c_int, pointer, uint, pointer], ctypes.c_int),
            "CloseHandle": ([handle], ctypes.c_int),
        }
        for name, (arguments, result) in signatures.items():
            function = getattr(self.kernel, name)
            function.argtypes, function.restype = arguments, result
        self.handle = self.kernel.CreateJobObjectW(None, None)
        self.check(self.handle)
        try:
            limits = _JobExtendedLimits()
            limits.BasicLimitInformation.LimitFlags = 0x00002000  # JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
            self.check(self.kernel.SetInformationJobObject(
                self.handle, 9, ctypes.byref(limits), ctypes.sizeof(limits)))
        except BaseException:
            self.kernel.CloseHandle(self.handle)
            self.handle = None
            raise

    @staticmethod
    def check(result):
        if not result:
            raise OSError("Windows job operation failed")
        return result

    def assign_and_resume(self, process):
        self.check(self.kernel.AssignProcessToJobObject(self.handle, int(process._handle)))
        # CPython closes CreateProcess's primary thread handle. Reopen the sole
        # thread of our still-suspended child, as in Torturer's windows_job.py.
        snapshot = self.kernel.CreateToolhelp32Snapshot(0x00000004, 0)  # TH32CS_SNAPTHREAD
        if snapshot in (None, 0, ctypes.c_void_p(-1).value):
            raise OSError("Windows thread snapshot failed")
        threads = []
        try:
            entry = _ThreadEntry()
            entry.dwSize = ctypes.sizeof(entry)
            self.check(self.kernel.Thread32First(snapshot, ctypes.byref(entry)))
            while True:
                if entry.th32OwnerProcessID == process.pid:
                    threads.append(entry.th32ThreadID)
                if not self.kernel.Thread32Next(snapshot, ctypes.byref(entry)):
                    if ctypes.get_last_error() != 18:  # ERROR_NO_MORE_FILES
                        raise OSError("Windows thread enumeration failed")
                    break
        finally:
            self.check(self.kernel.CloseHandle(snapshot))
        if len(threads) != 1:
            raise OSError("Windows primary thread missing or ambiguous")
        thread = self.check(self.kernel.OpenThread(0x0002, False, threads[0]))  # THREAD_SUSPEND_RESUME
        try:
            if self.kernel.ResumeThread(thread) != 1:
                raise OSError("Windows primary thread resume failed")
        finally:
            self.check(self.kernel.CloseHandle(thread))

    def close(self):
        if self.handle is None:
            return
        try:
            # Terminate and observe an empty job before cleanup can remove any
            # files, including after the direct child has already exited.
            self.check(self.kernel.TerminateJobObject(self.handle, 1))
            deadline = time.monotonic() + 10
            while True:
                accounting = _JobAccounting()
                self.check(self.kernel.QueryInformationJobObject(
                    self.handle, 1, ctypes.byref(accounting), ctypes.sizeof(accounting), None))
                if accounting.ActiveProcesses == 0:
                    break
                if time.monotonic() >= deadline:
                    raise OSError("Windows job cleanup timed out")
                time.sleep(.01)
        finally:
            handle, self.handle = self.handle, None
            self.check(self.kernel.CloseHandle(handle))


def execute(command: list[str], cwd: Path, environment: dict[str, str], log, timeout: float) -> int:
    job = WindowsJob() if WINDOWS else None
    process = None
    try:
        options = {"creationflags": 0x00000004 | 0x00000200} if WINDOWS else {"start_new_session": True}
        process = subprocess.Popen(command, cwd=cwd, env=environment, stdin=subprocess.DEVNULL,
                                   stdout=log, stderr=subprocess.STDOUT, **options)
        if job is not None:
            job.assign_and_resume(process)
        return process.wait(timeout=timeout)
    finally:
        # The retained job covers descendants after normal exit, timeout and
        # cancellation; setup failures also retire a still-suspended child.
        try:
            if job is not None:
                job.close()
            elif process is not None:
                try:
                    os.killpg(process.pid, signal.SIGTERM)
                except ProcessLookupError:
                    pass
        finally:
            if process is not None:
                if WINDOWS and process.poll() is None:
                    process.kill()
                try:
                    process.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    if WINDOWS:
                        process.kill()
                    else:
                        os.killpg(process.pid, signal.SIGKILL)
                    process.wait()
                if not WINDOWS:
                    try:
                        os.killpg(process.pid, signal.SIGKILL)
                    except ProcessLookupError:
                        pass



def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--product-root", type=Path, default=Path.cwd())
    parser.add_argument("--torturer-root", type=Path, required=True)
    parser.add_argument("--label", choices=LABELS, required=True)
    parser.add_argument("--diagnostics-dir", type=Path,
                        help="retain unfiltered candidate/mini output beneath the runner temp directory")
    parser.add_argument("--timeout-seconds", type=int, default=1800)
    parser.add_argument("command", nargs=argparse.REMAINDER)
    args = parser.parse_args(argv)
    started = time.monotonic()
    code = 2
    reason = "CHECKOUT_VERIFICATION"
    token = secrets.token_hex(32)
    print(f"::stop-commands::{token}", flush=True)
    scenario = stage = None
    details = {}
    previous = {}
    def interrupted(signum, _frame):
        raise InterruptedError(signum)
    try:
        for sig in (signal.SIGINT, signal.SIGTERM):
            previous[sig] = signal.signal(sig, interrupted)
        product, torturer = args.product_root.resolve(), args.torturer_root.resolve()
        verify_checkout(product, torturer, dict(os.environ))
        reason = "PRIVATE_STORAGE"
        runner_temp = Path(os.environ["RUNNER_TEMP"]).resolve(strict=True)
        if any(runner_temp.is_relative_to(root) for root in (product, torturer)):
            raise ValueError("runner diagnostics must be outside the checkouts")
        log_parent, log_prefix = runner_temp, "torturer-logs-"
        if args.diagnostics_dir is not None:
            # Fixture lifecycle children receive cloud/SSH credentials. Only
            # credential-stripped candidate/mini children may enter a bundle.
            if args.label not in {"candidate", "mini"} or args.diagnostics_dir.is_symlink():
                raise ValueError("candidate/mini diagnostics directory required")
            log_parent = args.diagnostics_dir.resolve()
            if not log_parent.is_relative_to(runner_temp):
                raise ValueError("diagnostics must be inside runner temp")
            log_parent.mkdir(mode=0o700, parents=True, exist_ok=True)
            restrict(log_parent)
            # A separate file per invocation preserves prepare/device/cleanup
            # output as well as the failed run, even on timeout/cancellation.
            log_prefix = f"launcher-{args.label}-"
        log_dir = Path(tempfile.mkdtemp(prefix=log_prefix, dir=log_parent))
        restrict(log_dir)
        # Ownership fixtures run peer-user helpers beneath the child temp root.
        # Keep their parents traversable, independently of private diagnostics.
        # Unlike mkdtemp(mode=0700), mkdir(0755) inherits normal temp ACLs on
        # Windows, including on Python versions that harden mode 0700 there.
        work_dir = runner_temp / ("torturer-work-" + secrets.token_hex(16))
        work_dir.mkdir(mode=0o755)
        if not WINDOWS:
            work_dir.chmod(0o755)
        cache = runner_temp / "torturer-go-cache"
        if cache.is_symlink():
            raise ValueError("private build cache cannot be a symlink")
        try:
            cache.mkdir(mode=0o700, exist_ok=False)
        except FileExistsError:
            if not cache.is_dir():
                raise ValueError("private build cache must be a directory")
            restrict(cache, verify_only=True)
        else:
            restrict(cache)
        command = args.command[1:] if args.command[:1] == ["--"] else args.command
        reason = "COMMAND_CONFIGURATION"
        if not command or args.timeout_seconds <= 0:
            raise ValueError("bounded command required")
        environment = child_environment(dict(os.environ), args.label, work_dir)
        # Source/toolchain helpers use the same monotonic clock as this runner.
        # Preserve a shorter job budget; never extend it for a later selector.
        deadline = time.monotonic() + args.timeout_seconds
        if COMMAND_DEADLINE_ENV in environment:
            inherited = float(environment[COMMAND_DEADLINE_ENV])
            if not math.isfinite(inherited):
                raise ValueError("finite command deadline required")
            deadline = min(deadline, inherited)
        environment[COMMAND_DEADLINE_ENV] = str(deadline)
        environment["DOBBY_PRODUCT_ROOT"] = str(product)
        descriptor = os.open(log_dir / "raw.log", os.O_RDWR | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(descriptor, "w+b") as log:
            restrict(log_dir / "raw.log")
            reason = "COMMAND_START"
            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise subprocess.TimeoutExpired(command, 0)
            try:
                code = execute(command, torturer, environment, log, remaining)
                if code:
                    details = failure_details(log)
                    reason = details.get("failure_code") or failure_reason(log)
            finally:
                if code:
                    scenario, stage = failure_context(log)
    except subprocess.TimeoutExpired:
        code = 124
        reason = "COMMAND_TIMEOUT"
    except (KeyboardInterrupt, InterruptedError):
        code = 130
        reason = "COMMAND_CANCELLED"
    except BaseException:
        # Exception messages and tracebacks can contain private paths/source.
        code = 2
    finally:
        for sig, handler in previous.items():
            signal.signal(sig, handler)
        elapsed = time.monotonic() - started
        status = f"PASS ({elapsed:.1f}s)" if code == 0 else f"FAIL (exit={code}, {elapsed:.1f}s, reason={reason})"
        if code and scenario:
            status += " scenario=" + scenario
        if code and stage:
            status += " stage=" + stage
        if code:
            for key in ("substep", "protocol", "routing_phase"):
                if key in details:
                    status += f" {key}={details[key]}"
        print(f"[torturer] {args.label}: {status}", flush=True)
        print(f"::{token}::", flush=True)
    return code if 0 <= code <= 255 else 1


if __name__ == "__main__":
    raise SystemExit(main())
