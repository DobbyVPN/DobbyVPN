#!/usr/bin/env python3
"""Build, install, and test one native desktop platform package."""

from __future__ import annotations

import argparse
import csv
import ctypes
import hashlib
import io
import json
import locale
import ntpath
import os
from pathlib import Path
import platform as host_platform
import re
import shutil
import stat
import subprocess
import sys
import tempfile
import time
import traceback
import uuid
from typing import Any


ROOT = Path(__file__).resolve().parents[3]
SCRIPT_DIR = Path(__file__).resolve().parent
SERVICES = ROOT / "runtime" / "services"
VERSION_PATTERN = re.compile(r"^[0-9]+\.[0-9]+\.[0-9]+$")
SHA_PATTERN = re.compile(r"^[0-9a-f]{40}$")
PLATFORMS = ("linux", "windows", "macos")
NATIVE_UI_REQUIREMENTS = SCRIPT_DIR.parent / "requirements-native-ui.txt"
WINDOWS_MSI_VERIFY_TIMEOUT_SECONDS = 180
# Must equal the UpgradeCode of every released 1.5.x MSI (read from v1.5.0, v1.5.6 and
# v1.5.13); changing it makes MajorUpgrade miss the installed package. The debug MSI has
# its own identity so it never replaces the release build.
WINDOWS_RELEASE_UPGRADE_CODE = "{AC1AE299-9E08-57FF-A64E-70B0AC9ADB9B}"
WINDOWS_DEBUG_UPGRADE_CODE = "{5C16B3D0-831C-4024-AB10-A76DA27D14FB}"
# Must equal the REINSTALLMODE property of Package.wxs.
WINDOWS_REINSTALL_MODE = "amus"
WINDOWS_TEMP_PREFLIGHT_TIMEOUT_SECONDS = 30
# launchd reports the service running before the backend has created its
# control socket, so the smoke test waits for the socket before first contact.
MACOS_CONTROL_SOCKET = Path("/var/run/dobbyvpn/control.sock")
MACOS_CONTROL_SOCKET_TIMEOUT_SECONDS = 30.0
MACOS_CONTROL_SOCKET_POLL_SECONDS = 0.2
MACOS_SERVICE_LABEL = "system/com.dobby.vpnservice"
WINDOWS_TEMP_PATH_BUFFER_CAPACITY = 32768
WIX_VERSION = "6.0.0"

sys.path.insert(0, str(SCRIPT_DIR.parent))
sys.path.insert(0, str(SCRIPT_DIR))
sys.path.insert(0, str(SCRIPT_DIR.parent / "release"))
import windows_runtime_guard
import symbol_manifest
from bounded_process import (
    COMMAND_DEADLINE_ENV,
    CommandDeadlineError,
    PROCESS_CLEANUP_GRACE_SECONDS,
    command_deadline_remaining,
    exception_output,
    run_finite_capture,
    run_streamed,
)


class DesktopPlatformError(RuntimeError):
    """A desktop package build, install, or cleanup failure."""


def _fail(message: str) -> None:
    raise DesktopPlatformError(message)


def _log(message: str) -> None:
    print(f"[desktop] {message}", flush=True)


def _forward(stream: Any, payload: bytes) -> None:
    if not payload:
        return
    binary = getattr(stream, "buffer", None)
    if binary is not None:
        binary.write(payload)
        binary.flush()
    else:
        stream.write(payload.decode("utf-8", errors="backslashreplace"))
        stream.flush()


def _run(
    label: str,
    command: list[str],
    *,
    cwd: Path = ROOT,
    env: dict[str, str] | None = None,
    check: bool = True,
    capture: bool = False,
    timeout_seconds: float | None = None,
) -> subprocess.CompletedProcess[bytes]:
    _log(f"{label}: $ {' '.join(command)}")
    try:
        deadline_timeout = command_deadline_remaining(env)
    except CommandDeadlineError as error:
        raise DesktopPlatformError(f"{label}: {error}") from error
    supervised = deadline_timeout is not None
    try:
        if supervised and capture:
            completed = run_finite_capture(
                command,
                timeout_seconds=deadline_timeout,
                cwd=cwd,
                env=env,
                popen_kwargs={"stdin": subprocess.DEVNULL},
                cleanup_timeout_seconds=2 * PROCESS_CLEANUP_GRACE_SECONDS,
            )
        elif supervised:
            completed = run_streamed(
                command,
                timeout_seconds=deadline_timeout,
                cwd=cwd,
                env=env,
                stdin=subprocess.DEVNULL,
            )
        else:
            completed = subprocess.run(
                command,
                cwd=cwd,
                env=env,
                stdin=subprocess.DEVNULL,
                stdout=subprocess.PIPE if capture else None,
                stderr=subprocess.PIPE if capture else None,
                check=False,
                timeout=timeout_seconds,
            )
    except subprocess.TimeoutExpired as error:
        # Preserve output collected before termination, including process-group
        # cleanup notes from a supervised command.
        if capture:
            stdout, stderr = exception_output(error)
            _forward(sys.stdout, stdout or b"")
            _forward(sys.stderr, stderr or b"")
        notes = "; ".join(getattr(error, "__notes__", ()))
        suffix = f"; {notes}" if notes else ""
        raise DesktopPlatformError(f"{label}: {error}{suffix}") from error
    except OSError as error:
        _fail(f"{label}: command could not start: {error}")
    if capture:
        _forward(sys.stdout, completed.stdout or b"")
        _forward(sys.stderr, completed.stderr or b"")
    if check and completed.returncode != 0:
        _fail(f"{label}: command exited {completed.returncode}")
    return completed


def _deadline_sudo_assignments(
    environment: dict[str, str] | None = None,
) -> list[str]:
    source = os.environ if environment is None else environment
    value = source.get(COMMAND_DEADLINE_ENV)
    return [] if value is None else [f"{COMMAND_DEADLINE_ENV}={value}"]


def _macos_install_command(package_path: Path, uid: str) -> list[str]:
    return [
        "sudo", "-n", "env",
        f"DOBBYVPN_CONTROL_PEER_UID={uid}",
        *_deadline_sudo_assignments(),
        "installer", "-pkg", str(package_path), "-target", "/",
    ]


def _macos_uninstall_command(uninstaller: Path) -> list[str]:
    assignments = _deadline_sudo_assignments()
    if assignments:
        return ["sudo", "-n", "env", *assignments, str(uninstaller)]
    return ["sudo", "-n", str(uninstaller)]


def _windows_identity_details() -> tuple[str, str]:
    system_root = os.environ.get("SystemRoot") or os.environ.get("WINDIR") or r"C:\Windows"
    whoami = Path(system_root) / "System32" / "whoami.exe"
    completed = subprocess.run(
        [str(whoami), "/user", "/fo", "csv", "/nh"],
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        check=False,
    )
    stdout = completed.stdout or b""
    stderr = completed.stderr or b""
    _forward(sys.stdout, stdout)
    _forward(sys.stderr, stderr)
    if completed.returncode != 0:
        raise OSError(f"{whoami}: command exited {completed.returncode}")

    encoding = locale.getpreferredencoding(False) or "utf-8"
    decoded = stdout.decode(encoding, errors="replace")
    rows = list(csv.reader(io.StringIO(decoded)))
    if not rows or len(rows[0]) < 2:
        raise ValueError(f"{whoami}: expected account and SID in CSV output")
    return rows[0][0], rows[0][1]


def _windows_api_error() -> OSError:
    return ctypes.WinError(ctypes.get_last_error())


def _call_windows_temp_path(function: Any, function_name: str) -> str:
    function.argtypes = (ctypes.c_uint32, ctypes.POINTER(ctypes.c_wchar))
    function.restype = ctypes.c_uint32
    buffer = ctypes.create_unicode_buffer(WINDOWS_TEMP_PATH_BUFFER_CAPACITY)
    length = function(len(buffer), buffer)
    if length == 0:
        raise _windows_api_error()
    if length >= len(buffer):
        raise OSError(
            f"{function_name} path exceeds buffer capacity {len(buffer)}: {length}"
        )
    return buffer.value


def _windows_temp_paths(kernel32: Any) -> tuple[str, str | None]:
    legacy_path = _call_windows_temp_path(kernel32.GetTempPathW, "GetTempPathW")
    print(f"GetTempPathW={legacy_path}", flush=True)
    try:
        modern_function = kernel32.GetTempPath2W
    except AttributeError:
        return legacy_path, None
    return legacy_path, _call_windows_temp_path(modern_function, "GetTempPath2W")


def _normalized_temp_candidates(
    paths: list[tuple[str, str]],
) -> list[tuple[str, list[str]]]:
    candidates: list[tuple[str, list[str]]] = []
    positions: dict[str, int] = {}
    for label, path in paths:
        if not path or not path.strip():
            continue
        resolved = ntpath.abspath(path)
        root = ntpath.splitdrive(resolved)[0] + ntpath.sep
        trimmed = resolved.rstrip("\\/")
        if len(trimmed) < len(root):
            resolved = root
        else:
            resolved = trimmed
        key = ntpath.normcase(resolved)
        position = positions.get(key)
        if position is None:
            positions[key] = len(candidates)
            candidates.append((resolved, [label]))
        else:
            candidates[position][1].append(label)
    return candidates


def _probe_windows_temp_candidate(
    path: str,
    labels: list[str],
) -> list[tuple[str, BaseException]]:
    label_text = ",".join(labels)
    print(f"TempCandidate={label_text} path={path}", flush=True)
    probe = ntpath.join(
        path,
        f"dobbyvpn-temp-preflight-{uuid.uuid4().hex}.tmp",
    )
    descriptor: int | None = None
    created = False
    primary: BaseException | None = None
    cleanup_errors: list[BaseException] = []
    try:
        attributes = os.stat(path)
        if not stat.S_ISDIR(attributes.st_mode):
            raise NotADirectoryError(f"Temp candidate is not a directory: {path}")
        free = shutil.disk_usage(path).free
        print(f"TempCandidate={label_text} available_bytes={free}", flush=True)
        flags = os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_BINARY", 0)
        descriptor = os.open(probe, flags, 0o600)
        created = True
        payload = b"DobbyVPN Windows temp preflight\n"
        remaining = memoryview(payload)
        while remaining:
            written = os.write(descriptor, remaining)
            if written <= 0:
                raise OSError("temporary preflight write made no progress")
            remaining = remaining[written:]
        os.fsync(descriptor)
    except Exception as error:
        primary = error
    finally:
        if descriptor is not None:
            try:
                os.close(descriptor)
            except Exception as error:
                cleanup_errors.append(error)
        if created:
            try:
                os.unlink(probe)
            except Exception as error:
                cleanup_errors.append(error)

    failures: list[tuple[str, BaseException]] = []
    if primary is not None:
        failures.append((f"Temp candidate {label_text} primary failure", primary))
    failures.extend(
        (f"Temp candidate {label_text} cleanup failure", error)
        for error in cleanup_errors
    )
    if not failures:
        print(f"TempCandidate={label_text} create_write_delete=passed", flush=True)
    return failures


def _print_preflight_exception(
    label: str,
    error: BaseException,
) -> None:
    print(label, file=sys.stderr, flush=True)
    traceback.print_exception(
        type(error),
        error,
        error.__traceback__,
        file=sys.stderr,
    )
    sys.stderr.flush()


def _windows_temp_preflight_probe() -> int:
    try:
        if os.name != "nt":
            raise OSError("Windows temp preflight probe requires Windows")
        identity, sid = _windows_identity_details()
        is_system = sid == "S-1-5-18"
        print(f"Identity={identity} SID={sid} IsSystem={is_system}", flush=True)
        for name in ("TEMP", "TMP", "SystemTemp", "DOTNET_ROLL_FORWARD"):
            print(f"{name}={os.environ.get(name, '')}", flush=True)

        kernel32 = ctypes.WinDLL("kernel32", use_last_error=True)
        legacy_path, modern_path = _windows_temp_paths(kernel32)
        paths = [("GetTempPathW", legacy_path)]
        if modern_path is None:
            print("GetTempPath2W=unavailable fallback=GetTempPathW", flush=True)
        else:
            print(f"GetTempPath2W={modern_path}", flush=True)
            paths.append(("GetTempPath2W", modern_path))

        failures: list[tuple[str, BaseException]] = []
        for path, labels in _normalized_temp_candidates(paths):
            failures.extend(_probe_windows_temp_candidate(path, labels))
        if failures:
            print("Windows temp preflight failed:", file=sys.stderr, flush=True)
            for label, error in failures:
                _print_preflight_exception(label, error)
            return 1
        return 0
    except Exception as error:
        _print_preflight_exception("Windows temp preflight exception:", error)
        return 1


def _emit_file(label: str, path: Path) -> None:
    print(f"[desktop {label} begin]", file=sys.stderr, flush=True)
    try:
        payload = path.read_bytes()
    except OSError as error:
        print(f"[desktop {label} collection error] {error}", file=sys.stderr, flush=True)
    else:
        _forward(sys.stderr, payload)
    print(f"[desktop {label} end]", file=sys.stderr, flush=True)


def _sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as stream:
        for block in iter(lambda: stream.read(1024 * 1024), b""):
            digest.update(block)
    return digest.hexdigest()


def _write_json(path: Path, value: dict[str, Any]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    temporary = path.with_name(f".{path.name}.tmp")
    temporary.write_text(
        json.dumps(value, sort_keys=True, indent=2) + "\n", encoding="utf-8"
    )
    temporary.replace(path)


def _read_json(path: Path, label: str) -> dict[str, Any]:
    try:
        value = json.loads(path.read_text(encoding="utf-8"))
    except (OSError, UnicodeError, ValueError) as error:
        raise DesktopPlatformError(f"{label} is unreadable: {path}") from error
    if not isinstance(value, dict):
        _fail(f"{label} must contain a JSON object")
    return value


def _host() -> tuple[str, str]:
    system = host_platform.system().lower()
    machine = host_platform.machine().lower()
    platform = {"darwin": "macos", "windows": "windows", "linux": "linux"}.get(system)
    architecture = "arm64" if machine in {"arm64", "aarch64"} else "amd64" if machine in {"amd64", "x86_64", "x64"} else ""
    if platform is None or not architecture:
        _fail(f"unsupported desktop build host: {system}/{machine}")
    return platform, architecture


def _source_sha(requested: str | None) -> str:
    if requested is not None and SHA_PATTERN.fullmatch(requested) is None:
        _fail("--source-sha must be a full lowercase 40-character commit SHA")
    if (ROOT / ".git").exists():
        result = _run(
            "source revision",
            ["git", "rev-parse", "HEAD"],
            check=False,
            capture=True,
        )
        observed = (result.stdout or b"").decode("ascii", errors="replace").strip()
        if result.returncode != 0 or SHA_PATTERN.fullmatch(observed) is None:
            _fail("could not read the full lowercase source commit SHA")
        if requested is not None and requested != observed:
            _fail(f"checked out {observed}, expected source commit {requested}")
        return requested or observed
    if requested is None:
        _fail("--source-sha is required when the source archive has no Git metadata")
    return requested


def _source_tree(requested: str | None) -> str:
    if requested is not None and SHA_PATTERN.fullmatch(requested) is None:
        _fail("--source-tree must be a full lowercase 40-character tree SHA")
    if (ROOT / ".git").exists():
        result = _run(
            "source tree",
            ["git", "rev-parse", "HEAD^{tree}"],
            check=False,
            capture=True,
        )
        observed = (result.stdout or b"").decode("ascii", errors="replace").strip()
        if result.returncode != 0 or SHA_PATTERN.fullmatch(observed) is None:
            _fail("could not read the full lowercase source tree SHA")
        if requested is not None and requested != observed:
            _fail(f"checked out tree {observed}, expected source tree {requested}")
        return requested or observed
    if requested is None:
        _fail("--source-tree is required when the source archive has no Git metadata")
    return requested


def _version(requested: str | None) -> str:
    value = requested or (ROOT / "VERSION").read_text(encoding="utf-8").strip()
    if VERSION_PATTERN.fullmatch(value) is None:
        _fail("version must be numeric x.y.z")
    return value


def _select_host(platform: str, architecture: str | None) -> tuple[str, str]:
    observed_platform, observed_arch = _host()
    selected_arch = architecture or ("universal" if platform == "macos" else observed_arch)
    if platform != observed_platform:
        _fail(f"{platform} packages must be built on a {platform} runner")
    if selected_arch != observed_arch and not (platform == "macos" and selected_arch == "universal"):
        _fail(
            f"{platform} {selected_arch} packages must be built on a native {selected_arch} runner; "
            f"this host is {observed_arch}"
        )
    if platform in {"linux", "windows"} and selected_arch != "amd64":
        _fail(f"{platform} packages are supported only for amd64")
    return platform, selected_arch


MACOS_EXECUTABLES = ("DobbyVPNMacApp", "dobbyvpn-backend", "dobby-cli", "DobbyPacketTunnel", "DobbyProtection")

TOOLCHAIN_PROBES = {
    "macos": {
        "go": ["go", "version"],
        "swift": ["swift", "--version"],
        "xcodebuild": ["xcodebuild", "-version"],
        "clang": ["clang", "--version"],
    },
    "windows": {
        "go": ["go", "version"],
        "dotnet": ["dotnet", "--version"],
        "dotnet_sdks": ["dotnet", "--list-sdks"],
        "mingw": ["gcc", "-dumpmachine"],
    },
    "linux": {
        "go": ["go", "version"],
        "gcc": ["gcc", "--version"],
        "dpkg_deb": ["dpkg-deb", "--version"],
    },
}
WINDOWS_APP_SDK_PATTERN = re.compile(r'Microsoft\.WindowsAppSDK" Version="([^"]+)"')
LLVM_LIBCXX_VERSION = "21.1.8"
TRUST_TUNNEL_BRIDGE_VERSION = "1.0.2"
MACOS_MINIMUM_SYSTEM_VERSION = "13.0"
LIBRARY_PROBES = {"linux": ("libc++.so.1", "libc++abi.so.1")}


def _diagnostics_document() -> dict[str, Any]:
    return {
        "enabled": True,
        "feature_flags": None,
        "files": symbol_manifest.diagnostics_files(ROOT),
        "constants": dict(symbol_manifest.DIAGNOSTIC_CONSTANTS),
    }


def _build_flags(platform: str, configuration: str, source_sha: str, version: str) -> dict[str, Any]:
    """State the Go link flags this build uses, plus the platform-only flags."""
    flags: dict[str, Any] = {
        "go_ldflags": (
            f"-buildid= -X core/buildinfo.Version={version}"
            f" -X core/buildinfo.Commit={source_sha}"
            f" -X core/buildinfo.Configuration={configuration}"
        ),
        "go_toolchain": "local",
    }
    if platform == "macos":
        flags["extra"] = {"swift": "-Xswiftc -g", "macos_minimum": MACOS_MINIMUM_SYSTEM_VERSION}
    elif platform == "windows":
        flags["extra"] = {"dotnet_configuration": configuration, "platform": "x64"}
    else:
        flags["extra"] = {
            "libcxx": LLVM_LIBCXX_VERSION,
            "trust_tunnel_bridge": TRUST_TUNNEL_BRIDGE_VERSION,
        }
    return flags


def _toolchain_document(
    platform: str, environment: dict[str, str], wix_version: str | None = None,
) -> dict[str, str]:
    import desktop_build

    probes = TOOLCHAIN_PROBES[platform]
    captured: dict[str, str] = {}
    developer_dir = environment.get("DEVELOPER_DIR")
    if developer_dir:
        environment = {**environment, "DEVELOPER_DIR": developer_dir}
    for name, command in probes.items():
        try:
            result = subprocess.run(
                command, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                text=True, check=False, env=desktop_build.child_environment(command, environment), timeout=120,
            )
        except (OSError, subprocess.SubprocessError) as error:
            raise DesktopPlatformError(f"toolchain probe failed: {name}: {error}") from error
        if result.returncode != 0:
            raise DesktopPlatformError(f"toolchain probe failed: {name}: {result.stdout}")
        lines = [line for line in (result.stdout or "").splitlines() if line.strip()]
        if not lines:
            raise DesktopPlatformError(f"toolchain probe produced no output: {name}")
        captured[name] = lines[0].strip()
    if platform == "macos":
        captured["macos_minimum"] = MACOS_MINIMUM_SYSTEM_VERSION
    elif platform == "windows":
        # WiX lives only in the package build's temporary tool path, so the
        # MSI build reports the version it ran instead of a late PATH probe.
        if not wix_version:
            raise DesktopPlatformError("toolchain probe produced no output: wix")
        captured["wix"] = wix_version
        project = ROOT / "ui" / "windows" / "DobbyVPN.Windows" / "DobbyVPN.Windows.csproj"
        match = WINDOWS_APP_SDK_PATTERN.search(project.read_text(encoding="utf-8"))
        if match is None:
            raise DesktopPlatformError("Windows App SDK version is missing from the project")
        captured["windows_app_sdk"] = match.group(1)
    else:
        captured["libcxx"] = LLVM_LIBCXX_VERSION
        captured["trust_tunnel_bridge"] = TRUST_TUNNEL_BRIDGE_VERSION
    return captured


def _third_party_document(platform: str) -> list[dict[str, Any]]:
    library_names = LIBRARY_PROBES.get(platform, ())
    return [
        {
            "name": name,
            "sha256": None,
            "source": f"desktop_build.py pinned digest for {name}",
        }
        for name in library_names
    ]


def collect_symbols(
    *, platform: str, architecture: str, service_directory: Path,
    frontend_directory: Path | None, output_dir: Path, version: str,
    source_sha: str, source_tree: str, package: Path, debug: bool, environment: dict[str, str],
    wix_version: str | None = None,
) -> Path:
    """Produce this platform's symbol bundle beside the package."""
    return symbol_manifest.collect_desktop_symbols(
        platform=platform,
        architecture=architecture,
        service_directory=service_directory,
        frontend_directory=frontend_directory,
        output_dir=output_dir,
        version=version,
        source_sha=source_sha,
        source_tree=source_tree,
        package=package,
        toolchain=_toolchain_document(platform, environment, wix_version),
        build_flags=_build_flags(platform, "Debug" if debug else "Release", source_sha, version),
        diagnostics=_diagnostics_document(),
        third_party=_third_party_document(platform),
        debug=debug,
    )


def _manifest_digest(bundle: Path) -> str:
    """Hash the build-identity.json carried inside one symbol bundle."""
    import tarfile

    with tarfile.open(bundle) as tar:
        member = next(
            (item for item in tar.getmembers() if item.name.endswith("/build-identity.json")),
            None,
        )
        if member is None:
            raise DesktopPlatformError(f"symbol bundle carries no manifest: {bundle}")
        source = tar.extractfile(member)
        if source is None:
            raise DesktopPlatformError(f"symbol manifest is unreadable: {bundle}")
        return hashlib.sha256(source.read()).hexdigest()


def _strip_macos_debug_sections(binary: Path, environment: dict[str, str]) -> None:
    """Ship the macOS frontend without debug sections; LC_UUID stays."""
    if not binary.is_file():
        raise DesktopPlatformError(f"macOS frontend is missing before stripping: {binary}")
    result = subprocess.run(
        ["strip", "-S", str(binary)], stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
        text=True, check=False, env=environment,
    )
    if result.returncode != 0:
        raise DesktopPlatformError(f"could not strip macOS debug sections: {result.stdout}")


def _macos_uuids(path: Path) -> set[tuple[bytes, bytes]]:
    output = _run("read Mach-O UUIDs", ["dwarfdump", "--uuid", str(path)], capture=True)
    return set(re.findall(rb"UUID: ([A-Fa-f0-9-]+) \(([^)]+)\)", output.stdout or b""))


def _merge_macos_slices(destination: Path) -> None:
    destination.mkdir(parents=True, exist_ok=True)
    arm, intel = SERVICES / "macos-arm64", SERVICES / "macos-amd64"
    for name in MACOS_EXECUTABLES:
        binary = destination / name
        _run("merge executable slices", ["lipo", "-create", str(arm / name), str(intel / name), "-output", str(binary)])
        # Release also ships dSYMs: a symbol bundle whose dSYMs are absent or
        # unmerged cannot be bound to a universal executable.
        symbols = destination / "DebugSymbols" / f"{name}.dSYM"
        shutil.copytree(arm / "DebugSymbols" / symbols.name, symbols, dirs_exist_ok=True)
        dwarf = Path("Contents/Resources/DWARF") / name
        _run("merge debug symbol slices", ["lipo", "-create",
             str(arm / "DebugSymbols" / symbols.name / dwarf),
             str(intel / "DebugSymbols" / symbols.name / dwarf),
             "-output", str(symbols / dwarf)])
        ids = _macos_uuids(binary)
        if {arch for _, arch in ids} != {b"arm64", b"x86_64"} or len(ids) != 2 or ids != _macos_uuids(symbols):
            _fail(f"universal debug symbols do not match {binary}")


def _build(args: argparse.Namespace) -> int:
    platform, architecture = _select_host(args.platform, args.arch)
    version = _version(args.version)
    source_sha = _source_sha(args.source_sha)
    source_tree = _source_tree(args.source_tree)
    output = args.output_dir.resolve()
    service_arch = architecture
    service_directory = SERVICES / f"{platform}-{service_arch}"
    environment = os.environ.copy()
    environment["VERSION_NAME"] = version
    environment["GITHUB_SHA"] = source_sha
    environment["SOURCE_TREE"] = source_tree
    environment["APP_MAJOR_VERSION"], environment["APP_MINOR_VERSION"], environment["APP_MAINTENANCE_VERSION"] = version.split(".")

    if platform == "windows":
        _windows_temp_preflight(environment)

    output.mkdir(parents=True, exist_ok=True)
    for arch in (("arm64", "amd64") if architecture == "universal" else (architecture,)):
        directory = SERVICES / f"{platform}-{arch}"
        desktop = SCRIPT_DIR / "desktop_build.py"
        _run(
            "Go backend and CLI build",
            [
                sys.executable,
                str(desktop),
                "libs",
                "--platform", platform,
                "--arch", arch,
                "--with-cli",
                *(["--debug"] if args.debug else []),
                *( ["--skip-deps"] if args.skip_deps else [] ),
            ],
            env=environment,
        )
        if platform in {"windows", "macos"}:
            ui_output = directory / ("frontend" if platform == "windows" else "DobbyVPNMacApp")
            _run(
                "native desktop UI build",
                [
                    sys.executable,
                    str(desktop),
                    "native-ui",
                    "--platform", platform,
                    "--arch", arch,
                    "--output", str(ui_output),
                    *(["--debug"] if args.debug else []),
                ],
                env=environment,
            )

        if platform == "macos":
            import desktop_build
            go = desktop_build.prepare_toolchain("macos", args.skip_deps)
            _run("macOS Network Extensions", [
                sys.executable, str(Path(__file__).with_name("macos_extensions.py")),
                str(go), arch, str(directory), *(["--debug"] if args.debug else []),
            ], env=environment)

        if platform == "macos":
            # Both configurations keep symbols: a release symbol bundle whose
            # dSYMs are not bound to the shipped binaries would prove nothing.
            symbols = directory / "DebugSymbols"
            symbols.mkdir(exist_ok=True)
            for name in MACOS_EXECUTABLES:
                _run("macOS debug symbols", ["dsymutil", str(directory / name), "-o", str(symbols / f"{name}.dSYM")], env=environment)

    if architecture == "universal":
        _merge_macos_slices(service_directory)

    if platform == "macos":
        # The dSYM is read from the debug info; the shipped frontend must not
        # carry it, and the retained symbol bundle copies the unstripped bytes
        # and the dSYMs captured above.
        _strip_macos_debug_sections(service_directory / "DobbyVPNMacApp", environment)

    wix_version: str | None = None
    with tempfile.TemporaryDirectory(prefix="dobbyvpn-desktop-package-") as temporary:
        work = Path(temporary)
        build_environment = (
            _ensure_windows_pillow(work, environment)
            if platform == "windows"
            else environment
        )
        archives = work / "archives"
        archives.mkdir()
        package_command = [
            sys.executable,
            str(SCRIPT_DIR / "package_desktop.py"),
            "--version", version,
            "--staging-root", str(SERVICES),
            "--output", str(archives),
            "--platform", platform,
            *(["--debug"] if args.debug else []),
        ]
        if platform == "macos":
            package_command.extend(("--arch", architecture))
        _run("desktop application payload assembly", package_command, env=build_environment)

        if platform == "linux":
            produced = archives / f"dobby-vpn_{version}_amd64.deb"
            _verify_deb(produced, version, work)
            target = output / "dobbyVPN-linux.deb"
        elif platform == "windows":
            archive = archives / f"dobby-vpn-{version}-windows-amd64.zip"
            produced, wix_version = _build_windows_msi(archive, service_directory, version, source_sha, work, build_environment, args.debug)
            target = output / "dobbyVPN-windows-amd64.msi"
        else:
            archive_arch = "aarch64" if architecture == "arm64" else architecture
            archive = archives / f"dobby-vpn-{version}-mac-{archive_arch}.zip"
            produced = _build_macos_pkg(archive, service_directory, architecture, version, source_sha, work, environment)
            target = output / f"dobbyVPN-macos-{archive_arch}.pkg"
        if not produced.is_file():
            _fail(f"package build did not produce {produced}")
        if args.debug:
            target = target.with_stem(target.stem + "-debug")
        shutil.copyfile(produced, target)

    frontend_directory = service_directory / "frontend" if platform == "windows" else None
    symbols_bundle: Path | None = None
    try:
        symbols_bundle = collect_symbols(
            platform=platform,
            architecture=architecture,
            service_directory=service_directory,
            frontend_directory=frontend_directory,
            output_dir=output,
            version=version,
            source_sha=source_sha,
            source_tree=source_tree,
            package=target,
            debug=args.debug,
            environment=environment,
            wix_version=wix_version,
        )
    except symbol_manifest.SymbolManifestError as error:
        _fail(f"symbol bundle: {error}")

    package_record = {
        "file_name": target.name,
        "path": str(target.resolve()),
        "sha256": _sha256(target),
    }
    descriptor = {
        "schema": 1,
        "mode": "desktop-package",
        "configuration": "Debug" if args.debug else "Release",
        "platform": platform,
        "architecture": architecture,
        "version": version,
        "source_sha": source_sha,
        "package": package_record,
        "package_path": package_record["path"],
        "package_sha256": package_record["sha256"],
    }
    if symbols_bundle is not None:
        descriptor["symbols"] = {
            "file_name": symbols_bundle.name,
            "sha256": _sha256(symbols_bundle),
            "manifest_sha256": _manifest_digest(symbols_bundle),
        }
    _write_json(output / "desktop-package.json", descriptor)
    _log(f"built {package_record['file_name']} sha256={package_record['sha256']}")
    if symbols_bundle is not None:
        _log(f"symbols {symbols_bundle}")
    return 0


def _describe(args: argparse.Namespace) -> int:
    """Record identity for a package downloaded from the selected Build run."""
    platform, architecture = _select_host(args.platform, args.arch)
    version = _version(args.version)
    source_sha = _source_sha(args.source_sha)
    package = args.package.resolve(strict=True)
    if not package.is_file():
        _fail(f"desktop package is not a regular file: {package}")

    if platform == "linux":
        expected_name = "dobbyVPN-linux.deb"
        if package.name != expected_name:
            _fail(f"Linux package must be named {expected_name}")
        package_version = _run(
            "read Linux package version",
            ["dpkg-deb", "-f", str(package), "Version"],
            capture=True,
        )
        architecture_result = _run(
            "read Linux package architecture",
            ["dpkg-deb", "-f", str(package), "Architecture"],
            capture=True,
        )
        observed_version = (package_version.stdout or b"").decode("utf-8", errors="replace").strip()
        observed_architecture = (architecture_result.stdout or b"").decode("utf-8", errors="replace").strip()
        if observed_version != version or observed_architecture != architecture:
            _fail(
                "Linux package metadata differs from the selected Build checkout: "
                f"version={observed_version!r}, architecture={observed_architecture!r}"
            )
        with tempfile.TemporaryDirectory(prefix="dobbyvpn-desktop-package-check-") as temporary:
            _verify_deb(package, version, Path(temporary))
    elif platform == "windows":
        expected_name = "dobbyVPN-windows-amd64.msi"
        if package.name != expected_name:
            _fail(f"Windows package must be named {expected_name}")
        _verify_msi(package, version, os.environ.copy())
    else:
        archive_arch = "aarch64" if architecture == "arm64" else architecture
        suffix = "-debug" if getattr(args, "debug", False) else ""
        expected_name = f"dobbyVPN-macos-{archive_arch}{suffix}.pkg"
        if package.name != expected_name:
            _fail(f"macOS package must be named {expected_name}")
        with tempfile.TemporaryDirectory(prefix="dobbyvpn-desktop-package-check-") as temporary:
            work = Path(temporary)
            _verify_pkg(package, version, work)
            _verify_macos_package_source(package, source_sha, architecture, work, expected_version=version, debug=getattr(args, "debug", False))

    package_record = {
        "file_name": package.name,
        "path": str(package),
        "sha256": _sha256(package),
    }
    descriptor = {
        "schema": 1,
        "mode": "desktop-package",
        "platform": platform,
        "architecture": architecture,
        "version": version,
        "source_sha": source_sha,
        "package": package_record,
        "package_path": package_record["path"],
        "package_sha256": package_record["sha256"],
    }
    _write_json(args.output, descriptor)
    _log(f"recorded {package.name} sha256={package_record['sha256']}")
    return 0


def _verify_macos_package_source(
    package: Path, source_sha: str, architecture: str, work: Path, *,
    expected_version: str, fresh: bool = False, debug: bool = False,
) -> None:
    expanded = work / "expanded-pkg"
    if not expanded.is_dir():
        _run("expand macOS package for source identity check", ["pkgutil", "--expand-full", str(package), str(expanded)])
    info_plists = list(expanded.glob("**/Dobby VPN.app/Contents/Info.plist"))
    if len(info_plists) != 1:
        _fail(f"expected one application Info.plist in macOS package, found {len(info_plists)}")
    import plistlib

    with info_plists[0].open("rb") as stream:
        info = plistlib.load(stream)
    if info.get("DobbySourceCommit") != source_sha:
        _fail("macOS package source commit does not match the selected Build checkout")
    contents = info_plists[0].parent
    expected = {"arm64", "x86_64"} if architecture == "universal" else {
        "arm64" if architecture == "arm64" else "x86_64"
    }
    binaries = ["MacOS/DobbyVPNMacApp", "Resources/dobbyvpn-backend", "Resources/dobby-cli"]
    if info.get("CFBundleShortVersionString") != expected_version:
        _fail("macOS app version differs from the verified package version")
    version = tuple(map(int, expected_version.split(".")))
    # Downloads through 1.6.0 may be original releases or rebuilds with the current toolchain.
    # Only historical packages may omit the plist target. All slices must agree with it.
    minimum = MACOS_MINIMUM_SYSTEM_VERSION
    if not fresh and version <= (1, 6, 0) and info.get("LSMinimumSystemVersion", "12.0") == "12.0":
        minimum = "12.0"
    if info.get("LSMinimumSystemVersion", "12.0") != minimum:
        _fail(f"Info.plist does not declare macOS {minimum}")
    if version >= (1, 5, 17) or (contents / "Library/SystemExtensions").is_dir():
        for suffix, executable in (("PacketTunnel", "DobbyPacketTunnel"), ("Protection", "DobbyProtection")):
            binaries.append(f"Library/SystemExtensions/vpn.dobby.desktop.{suffix}.systemextension/Contents/MacOS/{executable}")
    for rel in binaries:
        binary = contents / rel
        observed = _run("read macOS executable architectures", ["lipo", "-archs", str(binary)], capture=True)
        if set((observed.stdout or b"").decode().split()) != expected:
            _fail(f"{rel} does not contain exactly {sorted(expected)}")
        for arch in sorted(expected):
            metadata = _run("read macOS deployment target", ["xcrun", "vtool", "-arch", arch, "-show-build", str(binary)], capture=True)
            if not re.search(rb"(?m)^\s*minos\s+" + re.escape(minimum.encode("ascii")) + rb"\s*$", metadata.stdout or b""):
                _fail(f"{rel} {arch} does not declare macOS {minimum}")
        if debug:
            symbols = contents / "Resources" / "DebugSymbols" / f"{binary.name}.dSYM"
            ids = _macos_uuids(binary)
            if len(ids) != len(expected) or ids != _macos_uuids(symbols):
                _fail(f"installed payload debug symbols do not match {rel}")


def _ensure_windows_pillow(work: Path, env: dict[str, str]) -> dict[str, str]:
    target = work / "python-packages"
    _run(
        "install pinned Windows icon packaging dependency",
        [
            sys.executable, "-m", "pip", "install", "--disable-pip-version-check",
            "--only-binary=:all:", "--target", str(target),
            "--requirement", str(NATIVE_UI_REQUIREMENTS),
        ],
        env=env,
    )
    updated = env.copy()
    existing = updated.get("PYTHONPATH")
    updated["PYTHONPATH"] = str(target) + (os.pathsep + existing if existing else "")
    return updated


def _windows_temp_preflight(env: dict[str, str] | None = None) -> None:
    _run(
        "Windows temp preflight",
        [
            sys.executable,
            "-c",
            "import runpy, sys; "
            "raise SystemExit(runpy.run_path(sys.argv[1])"
            "['_windows_temp_preflight_probe']())",
            str(Path(__file__).resolve()),
        ],
        env=env,
        timeout_seconds=WINDOWS_TEMP_PREFLIGHT_TIMEOUT_SECONDS,
    )


def _build_windows_msi(
    archive: Path,
    service_directory: Path,
    version: str,
    source_sha: str,
    work: Path,
    environment: dict[str, str],
    debug: bool = False,
) -> tuple[Path, str]:
    env = environment.copy()
    # build.bat reads DOBBYVPN_DEBUG: set it for debug, never inherit it for release.
    if debug:
        env["DOBBYVPN_DEBUG"] = "1"
    else:
        env.pop("DOBBYVPN_DEBUG", None)
    installer = work / "windows-installer"
    installer.mkdir()
    source_installer = ROOT / "ui" / "windows" / "installer"
    for name in ("build.bat", "Package.wxs", "Folders.wxs", "AppComponents.wxs"):
        shutil.copyfile(source_installer / name, installer / name)
    shutil.copyfile(archive, installer / "dobbyVPN-windows.zip")
    for name in ("dobbyvpn-backend.exe", "dobby_bridge.dll", "wintun.dll"):
        shutil.copyfile(service_directory / name, installer / name)

    wix_tools = work / "wix-tools"
    wix_tools.mkdir()
    _run(
        "install WiX tool",
        ["dotnet", "tool", "install", "wix", "--version", WIX_VERSION, "--tool-path", str(wix_tools)],
        cwd=installer,
        env=env,
    )
    env["PATH"] = str(wix_tools) + os.pathsep + env.get("PATH", "")
    probe = _run("WiX version", [str(wix_tools / "wix.exe"), "--version"], cwd=installer, env=env, capture=True)
    wix_lines = [line.strip() for line in (probe.stdout or b"").decode("utf-8", "replace").splitlines() if line.strip()]
    if not wix_lines:
        raise DesktopPlatformError("toolchain probe produced no output: wix")
    _run(
        "install WiX Util extension",
        [str(wix_tools / "wix.exe"), "extension", "add", f"WixToolset.Util.wixext/{WIX_VERSION}"],
        cwd=installer,
        env=env,
    )
    # The explicit .\ path works with NoDefaultCurrentDirectoryInExePath=1, which hides the current directory from cmd.
    completed = _run(
        "Windows MSI build", ["cmd.exe", "/c", r".\build.bat"],
        cwd=installer, env=env, capture=True, check=False,
    )
    if completed.returncode == 0 and debug and os.environ.get("GITHUB_REF")=="refs/heads/diag/msi-rollback-owner-lab":
        xml = (installer / "Package.wxs").read_text(encoding="utf-8-sig")
        for label, ver, body in (
            ("legacy", "1.6.3", xml.replace('<RemoveRegistryValues Sequence="1950" />', '')),
            ("fault", "1.6.5", xml.replace("</Package>", '<util:FailWhenDeferred xmlns:util="http://wixtoolset.org/schemas/v4/wxs/util" /></Package>')),
        ):
            (installer / "Test.wxs").write_text(body, encoding="utf-8")
            _run("WiX lab " + label, [str(wix_tools / "wix.exe"), "build", "-ext", "WixToolset.Util.wixext",
                 "-src","Test.wxs","-src","Folders.wxs","-src","AppComponents.wxs","-b",".",
                 "-d","DOBBYVPN_PLATFORM=amd64","-d","DOBBYVPN_VERSION="+ver,"-d","DOBBYVPN_DEBUG=1",
                 "-arch","x64","-o",str(Path(os.environ["RUNNER_TEMP"])/(label+".msi"))],cwd=installer,env=env)
    if completed.returncode != 0:
        # Keep the original WiX streams above, then inspect the exact reported
        # paths before TemporaryDirectory removes the failed build's inputs.
        _log(f"MSI failure cwd={installer} TEMP={env.get('TEMP')} TMP={env.get('TMP')}")
        _log("Failure inspection follows WiX exit; WiX may already have removed its own scratch directory")
        output = (completed.stdout or b"") + (completed.stderr or b"")
        cabinets = re.findall(r"failed to compress cabinet: ([^\r\n]+)", output.decode("utf-8", errors="replace"))
        try:
            paths = list(installer.rglob("*"))
        except OSError as error:
            _log(f"MSI failure input collection error={error}")
            paths = [installer]
        for cabinet in cabinets:
            path = Path(cabinet.strip())
            paths.extend((path, path.parent, path.parent.parent))
        for path in dict.fromkeys(paths):
            try:
                attributes = path.stat()
                _log(f"MSI failure path={path} length={len(str(path))} directory={path.is_dir()} bytes={attributes.st_size}")
            except OSError as error:
                _log(f"MSI failure path={path} inspection error={error}")
        _fail(f"Windows MSI build: command exited {completed.returncode}")
    package = installer / "bin" / "amd64" / "dobbyVPN-windows-amd64.msi"
    log_path = installer / "bin" / "amd64" / "dobbyVPN-windows-amd64.msi.log"
    try:
        _verify_msi(package, version, env, debug)
    finally:
        if log_path.exists():
            _emit_file("Windows MSI build log", log_path)
    return package, wix_lines[0]


def _verify_msi(package: Path, version: str, env: dict[str, str], debug: bool = False) -> None:
    script = r'''
$ErrorActionPreference = "Stop"
$msi = (Resolve-Path $env:DOBBYVPN_PACKAGE).Path
$installer = New-Object -ComObject WindowsInstaller.Installer
$database = $installer.GetType().InvokeMember("OpenDatabase", "InvokeMethod", $null, $installer, @($msi, 0))
function Get-MsiProperty($name) {
  $view = $database.GetType().InvokeMember("OpenView", "InvokeMethod", $null, $database, "SELECT Value FROM Property WHERE Property = '$name'")
  $view.GetType().InvokeMember("Execute", "InvokeMethod", $null, $view, $null)
  $record = $view.GetType().InvokeMember("Fetch", "InvokeMethod", $null, $view, $null)
  if ($null -eq $record) { throw "MSI $name property is missing" }
  return $record.GetType().InvokeMember("StringData", "GetProperty", $null, $record, 1)
}
$actual = Get-MsiProperty "ProductVersion"
Write-Output "MSI ProductVersion=$actual"
if ($actual -ne $env:DOBBYVPN_EXPECTED_VERSION) { throw "MSI version mismatch" }
$upgradeCode = Get-MsiProperty "UpgradeCode"
Write-Output "MSI UpgradeCode=$upgradeCode"
if ($upgradeCode -ne $env:DOBBYVPN_EXPECTED_UPGRADE_CODE) { throw "MSI UpgradeCode mismatch: expected $env:DOBBYVPN_EXPECTED_UPGRADE_CODE" }
$productName = Get-MsiProperty "ProductName"
Write-Output "MSI ProductName=$productName"
if ($productName -ne $env:DOBBYVPN_EXPECTED_PRODUCT_NAME) { throw "MSI ProductName mismatch: expected $env:DOBBYVPN_EXPECTED_PRODUCT_NAME" }
# 'a' copies every file regardless of version, so an older bundled runtime is not skipped by a major upgrade (see Package.wxs).
$reinstallMode = Get-MsiProperty "REINSTALLMODE"
Write-Output "MSI REINSTALLMODE=$reinstallMode"
if ($reinstallMode -cne $env:DOBBYVPN_EXPECTED_REINSTALLMODE) { throw "MSI REINSTALLMODE mismatch: expected $env:DOBBYVPN_EXPECTED_REINSTALLMODE" }
$view = $database.GetType().InvokeMember("OpenView", "InvokeMethod", $null, $database, 'SELECT `FileName` FROM `File`')
$view.GetType().InvokeMember("Execute", "InvokeMethod", $null, $view, $null)
$files = [Collections.Generic.HashSet[string]]::new([StringComparer]::OrdinalIgnoreCase)
while ($true) {
  $record = $view.GetType().InvokeMember("Fetch", "InvokeMethod", $null, $view, $null)
  if ($null -eq $record) { break }
  $name = $record.GetType().InvokeMember("StringData", "GetProperty", $null, $record, 1)
  [void]$files.Add(($name -split '\|')[-1])
}
foreach ($required in @("dobbyvpn-backend.exe", "dobby_bridge.dll", "wintun.dll")) {
  if (-not $files.Contains($required)) { throw "MSI is missing $required" }
}
# An install under SYSTEM without DOBBYVPN_CONTROL_PIPE_SID must stop before anything is installed (see AppComponents.wxs).
$view = $database.GetType().InvokeMember("OpenView", "InvokeMethod", $null, $database, 'SELECT `Condition` FROM `LaunchCondition`')
$view.GetType().InvokeMember("Execute", "InvokeMethod", $null, $view, $null)
$systemGuard = 0
while ($true) {
  $record = $view.GetType().InvokeMember("Fetch", "InvokeMethod", $null, $view, $null)
  if ($null -eq $record) { break }
  $condition = $record.GetType().InvokeMember("StringData", "GetProperty", $null, $record, 1)
  if ($condition.Contains("DOBBYVPN_CONTROL_PIPE_SID") -and $condition.Contains("S-1-5-18") -and $condition.Contains("UserSID") -and $condition.Contains("REMOVE")) { $systemGuard++ }
}
if ($systemGuard -ne 1) { throw "MSI must contain exactly one SYSTEM install launch condition, found $systemGuard" }
'''
    verify_env = env.copy()
    verify_env["DOBBYVPN_PACKAGE"] = str(package)
    verify_env["DOBBYVPN_EXPECTED_VERSION"] = version
    verify_env["DOBBYVPN_EXPECTED_UPGRADE_CODE"] = WINDOWS_DEBUG_UPGRADE_CODE if debug else WINDOWS_RELEASE_UPGRADE_CODE
    verify_env["DOBBYVPN_EXPECTED_REINSTALLMODE"] = WINDOWS_REINSTALL_MODE
    verify_env["DOBBYVPN_EXPECTED_PRODUCT_NAME"] = "DobbyVPN Debug" if debug else "DobbyVPN"
    _run(
        "Windows MSI content and version check",
        ["powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", script],
        env=verify_env,
        timeout_seconds=WINDOWS_MSI_VERIFY_TIMEOUT_SECONDS,
    )
    _check_msi_runtime(package, env)


def _msi_runtime_version(package: Path, env: dict[str, str]) -> str:
    """Read the version of the bundled coreclr.dll from the MSI File table."""
    script = r'''
$ErrorActionPreference = "Stop"
$msi = (Resolve-Path $env:DOBBYVPN_PACKAGE).Path
$installer = New-Object -ComObject WindowsInstaller.Installer
$database = $installer.GetType().InvokeMember("OpenDatabase", "InvokeMethod", $null, $installer, @($msi, 0))
$view = $database.GetType().InvokeMember("OpenView", "InvokeMethod", $null, $database, 'SELECT `FileName`, `Version` FROM `File`')
$view.GetType().InvokeMember("Execute", "InvokeMethod", $null, $view, $null)
while ($true) {
  $record = $view.GetType().InvokeMember("Fetch", "InvokeMethod", $null, $view, $null)
  if ($null -eq $record) { break }
  $name = $record.GetType().InvokeMember("StringData", "GetProperty", $null, $record, 1)
  if ((($name -split '\|')[-1]) -ieq 'coreclr.dll') {
    Write-Output ("RUNTIME_VERSION=" + $record.GetType().InvokeMember("StringData", "GetProperty", $null, $record, 2))
  }
}
'''
    run_env = env.copy()
    run_env["DOBBYVPN_PACKAGE"] = str(package)
    completed = _run(
        f"read the bundled runtime of {package.name}",
        ["powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", script],
        env=run_env, capture=True, timeout_seconds=WINDOWS_MSI_VERIFY_TIMEOUT_SECONDS,
    )
    found = re.findall(r"^RUNTIME_VERSION=(\S+)\s*$", (completed.stdout or b"").decode("utf-8", errors="replace"), re.MULTILINE)
    if len(found) != 1:
        _fail(f"{package.name} must contain exactly one coreclr.dll, found {len(found)}")
    return found[0]


def _check_msi_runtime(package: Path, env: dict[str, str]) -> None:
    """The bundled .NET runtime must not be older than the shipped floor or the previous release's."""
    candidate = _msi_runtime_version(package, env)
    previous_msi = env.get("DOBBYVPN_PREVIOUS_RELEASE_MSI")
    previous = _msi_runtime_version(Path(previous_msi), env) if previous_msi else None
    _log(f"bundled runtime: {candidate}; previous release: {previous or 'not available'}")
    try:
        windows_runtime_guard.check_runtime(candidate, floor=windows_runtime_guard.load_floor(), previous=previous)
    except windows_runtime_guard.RuntimeGuardError as error:
        _fail(str(error))


def _build_macos_pkg(
    archive: Path,
    service_directory: Path,
    architecture: str,
    version: str,
    source_sha: str,
    work: Path,
    environment: dict[str, str],
) -> Path:
    label = "aarch64" if architecture == "arm64" else architecture
    aliases = {"arm64": "arm64", "amd64": "amd64", "universal": "universal"}
    installer = work / "installer" / "macos"
    installer.mkdir(parents=True)
    # build.sh enters bin/<package-architecture> before it resolves the
    # service path '../../services/<architecture>/dobbyvpn-backend'. Stage
    # the binary under this installer directory so that relative path still
    # resolves after that cwd change.
    staging = installer / "services" / aliases[architecture]
    staging.mkdir(parents=True)
    shutil.copyfile(service_directory / "dobbyvpn-backend", staging / "dobbyvpn-backend")
    for name in ("build.sh", "preinstall.sh", "postinstall.sh", "uninstall.sh", "vpnservice.plist"):
        shutil.copyfile(ROOT / "ui" / "apple" / "macos" / "installer" / name, installer / name)
    shutil.copyfile(archive, installer / f"dobbyVPN-macos-{label}.zip")
    env = environment.copy()
    env["APP_MAJOR_VERSION"], env["APP_MINOR_VERSION"], env["APP_MAINTENANCE_VERSION"] = version.split(".")
    env["GITHUB_SHA"] = source_sha
    _run("macOS installer package build", ["/bin/bash", "build.sh", architecture], cwd=installer, env=env)
    package = installer / "bin" / label / f"dobbyVPN-macos-{label}.pkg"
    _verify_pkg(package, version, work)
    _verify_macos_package_source(package, source_sha, architecture, work, expected_version=version, fresh=True)
    return package


def _verify_pkg(package: Path, version: str, work: Path) -> None:
    expanded = work / "expanded-pkg"
    _run("expand macOS package for version check", ["pkgutil", "--expand-full", str(package), str(expanded)])
    records = list(expanded.rglob("PackageInfo"))
    if len(records) != 1:
        _fail(f"expected one PackageInfo in macOS package, found {len(records)}")
    import xml.etree.ElementTree as ET

    actual = ET.parse(records[0]).getroot().get("version")
    if actual != version:
        _fail(f"macOS package version {actual!r} does not match {version!r}")
    link = expanded / "Payload" / "usr" / "local" / "bin" / "dobby-cli"
    expected_target = "/Applications/Dobby VPN.app/Contents/Resources/dobby-cli"
    if not link.is_symlink() or os.readlink(link) != expected_target:
        _fail(f"macOS package must link /usr/local/bin/dobby-cli to {expected_target!r}")


def _verify_deb(package: Path, version: str, work: Path) -> None:
    result = _run(
        "Linux DEB version check",
        ["dpkg-deb", "-f", str(package), "Version"],
        capture=True,
    )
    actual = (result.stdout or b"").decode("utf-8", errors="replace").strip()
    if actual != version:
        _fail(f"DEB version {actual!r} does not match {version!r}")
    dependency_result = _run(
        "Linux DEB init-system-helpers dependency check",
        ["dpkg-deb", "-f", str(package), "Depends"],
        capture=True,
    )
    dependencies = (dependency_result.stdout or b"").decode("utf-8", errors="replace").strip()
    if "init-system-helpers (>= 1.54~)" not in dependencies:
        _fail("Linux DEB does not require init-system-helpers (>= 1.54~)")
    expanded = work / "expanded-deb"
    _run("expand Linux package for closure check", ["dpkg-deb", "-x", str(package), str(expanded)])
    service = expanded / "opt" / "dobbyvpn" / "bin" / "dobbyvpn-backend"
    cli = expanded / "opt" / "dobbyvpn" / "bin" / "dobby-cli"
    unit = expanded / "usr" / "lib" / "systemd" / "system" / "dobbyvpn.service"
    if not service.is_file() or not cli.is_file() or not unit.is_file():
        _fail("Linux DEB is missing its service, CLI, or systemd unit")
    library_path = expanded / "opt" / "dobbyvpn" / "lib"
    unit_text = unit.read_text(encoding="utf-8")
    if "ExecStart=/opt/dobbyvpn/bin/dobbyvpn-backend" not in unit_text:
        _fail("Linux DEB systemd unit does not start the packaged backend")
    if "RuntimeDirectory=dobbyvpn" not in unit_text:
        _fail("Linux DEB systemd unit lacks its runtime directory")
    control = work / "expanded-deb-control"
    _run("expand Linux package maintainer scripts", ["dpkg-deb", "-e", str(package), str(control)])
    expected_script_fragments = {
        "preinst": ('dpkg --compare-versions "$old" gt "$new"',),
        "postinst": (
            'case "${1:-}" in\n    configure)',
            "admin_masked() {",
            'deb-systemd-helper debian-installed "$unit"',
            'deb-systemd-helper --quiet was-enabled "$unit"',
            'deb-systemd-helper update-state "$unit"',
            'deb-systemd-helper enable "$unit"',
            'deb-systemd-invoke start "$unit"',
            'deb-systemd-invoke restart "$unit"',
        ),
        "prerm": ("deb-systemd-invoke stop dobbyvpn.service",),
        "postrm": (
            "deb-systemd-helper purge dobbyvpn.service",
            "systemctl daemon-reload",
        ),
    }
    for name, fragments in expected_script_fragments.items():
        script = control / name
        if not script.is_file():
            _fail(f"Linux DEB maintainer script {name} is missing")
        script_text = script.read_text(encoding="utf-8")
        missing = [fragment for fragment in fragments if fragment not in script_text]
        if missing:
            _fail(f"Linux DEB maintainer script {name} is missing {missing!r}")
        if "|| true" in script_text:
            _fail(f"Linux DEB maintainer script {name} suppresses a failure")
        if name == "prerm" and (
            "upgrade" in script_text
            or "systemctl disable" in script_text
            or "deb-systemd-helper disable" in script_text
        ):
            _fail("Linux DEB prerm must neither stop nor disable the service on upgrade")
        _run(f"check Linux DEB {name} syntax", ["sh", "-n", str(script)])
    env = os.environ.copy()
    env["LD_LIBRARY_PATH"] = str(library_path)
    library_check = _run(
        "Linux DEB shared-library check",
        ["ldd", str(service)],
        env=env,
        capture=True,
    )
    if b"not found" in (library_check.stdout or b"") or b"not found" in (library_check.stderr or b""):
        _fail("Linux DEB service has an unresolved shared-library dependency")


def _install(args: argparse.Namespace) -> int:
    build = _read_json(args.build_descriptor, "desktop package descriptor")
    if build.get("schema") != 1 or build.get("mode") != "desktop-package":
        _fail("desktop package descriptor schema or mode is invalid")
    platform = build.get("platform")
    if platform not in PLATFORMS:
        _fail("desktop package descriptor platform is invalid")
    host, architecture = _select_host(str(platform), str(build.get("architecture", "")))
    package_path = Path(str(build.get("package_path", ""))).resolve(strict=True)
    expected_hash = build.get("package_sha256")
    if not isinstance(expected_hash, str) or _sha256(package_path) != expected_hash:
        _fail("desktop package hash does not match its descriptor")
    if build.get("architecture") != architecture:
        _fail("desktop package descriptor architecture does not match this host")
    run_dir = args.run_dir.resolve()
    run_dir.mkdir(parents=True, exist_ok=True)
    network = run_dir / ".dobbyvpn-run" / "s"
    network.parent.mkdir(parents=True, exist_ok=True)
    descriptor: dict[str, Any] = {
        "schema": 1,
        "mode": "installed-package",
        "platform": host,
        "architecture": architecture,
        "version": build["version"],
        "source_sha": build.get("source_sha"),
        "package_path": str(package_path),
        "package_sha256": expected_hash,
        "install_attempted": True,
        "installed": False,
        "network": str(network),
    }
    if host == "linux":
        descriptor.update(
            service="/opt/dobbyvpn/bin/dobbyvpn-backend",
            cli="/opt/dobbyvpn/bin/dobby-cli",
            library_path="/opt/dobbyvpn/lib",
        )
    elif host == "windows":
        program_files = os.environ.get("ProgramW6432") or os.environ.get("ProgramFiles")
        if not program_files:
            _fail("Windows Program Files directory is unavailable")
        binary_root = Path(program_files) / "DobbyVPN" / "bin"
        descriptor.update(
            service=str(binary_root / "dobbyvpn-backend.exe"),
            cli=str(binary_root / "dobby-cli.exe"),
            ui=str(binary_root / "DobbyVPN.exe"),
        )
    else:
        resources = Path("/Applications/Dobby VPN.app/Contents/Resources")
        descriptor.update(
            service=str(resources / "dobbyvpn-backend"),
            cli=str(resources / "dobby-cli"),
            ui="/Applications/Dobby VPN.app",
        )
    _write_json(args.output, descriptor)

    logs = run_dir / "logs"
    logs.mkdir(parents=True, exist_ok=True)
    msi_log = logs / "desktop-package-install.msi.log"
    if host == "linux":
        systemd_available = Path("/run/systemd/system").is_dir() and shutil.which("systemctl") is not None
        if systemd_available and any(
            path.is_file()
            for path in (
                Path("/usr/lib/systemd/system/dobbyvpn.service"),
                Path("/lib/systemd/system/dobbyvpn.service"),
            )
        ):
            _run("stop existing DobbyVPN service before package installation", ["sudo", "-n", "systemctl", "stop", "dobbyvpn.service"])
        _run("install Linux DEB", ["sudo", "-n", "dpkg", "-i", str(package_path)])
        if systemd_available:
            _run("keep packaged DobbyVPN service stopped for qualification", ["sudo", "-n", "systemctl", "stop", "dobbyvpn.service"])
    elif host == "windows":
        command = ["msiexec.exe", "/i", str(package_path), "/qn", "/norestart"]
        if args.control_pipe_sid:
            command.append(f"DOBBYVPN_CONTROL_PIPE_SID={args.control_pipe_sid}")
        command.extend(("/L*v", str(msi_log)))
        try:
            _run("install Windows MSI", command)
        finally:
            if msi_log.exists():
                _emit_file("Windows MSI install log", msi_log)
    else:
        uid = str(os.getuid())
        _run("install macOS PKG", _macos_install_command(package_path, uid))

    required = [Path(descriptor["cli"]), Path(descriptor["service"])]
    if host == "windows":
        required.append(Path(descriptor["ui"]))
    if host == "macos":
        ui = Path(descriptor["ui"])
        if not ui.is_dir():
            _fail("installed macOS application bundle is missing")
    missing = [str(path) for path in required if not path.is_file()]
    if missing:
        _fail("installed package is missing expected files:\n" + "\n".join(missing))
    descriptor["installed"] = True
    _write_json(args.output, descriptor)
    _log(f"installed exact package {package_path} sha256={expected_hash}")
    return 0


def _uninstall(args: argparse.Namespace) -> int:
    descriptor = _read_json(args.installed_descriptor, "installed package descriptor")
    if descriptor.get("schema") != 1 or descriptor.get("mode") != "installed-package":
        _fail("installed package descriptor schema or mode is invalid")
    platform = descriptor.get("platform")
    if platform not in PLATFORMS:
        _fail("installed package descriptor platform is invalid")
    if descriptor.get("install_attempted") is not True:
        _log("package installation was not attempted; nothing to remove")
        return 0
    package = Path(str(descriptor.get("package_path", "")))
    run_dir = args.run_dir.resolve()
    logs = run_dir / "logs"
    logs.mkdir(parents=True, exist_ok=True)
    if platform == "linux":
        query = _run(
            "check Linux package installation state",
            ["dpkg-query", "-W", "-f=${db:Status-Status}", "dobby-vpn"],
            check=False,
            capture=True,
        )
        if query.returncode == 0:
            _run("remove Linux DEB", ["sudo", "-n", "dpkg", "-r", "dobby-vpn"])
        elif query.returncode != 1:
            _fail(f"dpkg-query exited {query.returncode} while checking cleanup state")
    elif platform == "windows":
        msi_log = logs / "desktop-package-uninstall.msi.log"
        try:
            result = _run(
                "remove Windows MSI",
                ["msiexec.exe", "/x", str(package), "/qn", "/norestart", "/L*v", str(msi_log)],
                check=False,
            )
            if result.returncode not in ({0} if descriptor.get("installed") else {0, 1605}):
                _fail(f"Windows MSI uninstall exited {result.returncode}")
        finally:
            if msi_log.exists():
                _emit_file("Windows MSI uninstall log", msi_log)
    else:
        uninstaller = Path("/usr/local/libexec/dobbyvpn-uninstall")
        if not uninstaller.is_file():
            uninstaller = ROOT / "ui" / "apple" / "macos" / "installer" / "uninstall.sh"
        _run("remove macOS PKG", _macos_uninstall_command(uninstaller))
    descriptor["installed"] = False
    descriptor["cleanup_complete"] = True
    _write_json(args.installed_descriptor, descriptor)
    return 0


def _macos_service_state() -> str:
    """Summarize launchd's view of the service for a readiness failure."""
    result = _run(
        "read macOS service state",
        ["launchctl", "print", MACOS_SERVICE_LABEL],
        check=False,
        capture=True,
        timeout_seconds=10,
    )
    if result.returncode != 0:
        return f"launchctl print {MACOS_SERVICE_LABEL} exited {result.returncode}"
    fields = {}
    for line in result.stdout.decode("utf-8", errors="replace").splitlines():
        key, separator, value = line.strip().partition(" = ")
        if separator and key in ("state", "pid", "last exit code", "runs") and key not in fields:
            fields[key] = value
    return ", ".join(f"{key} = {value}" for key, value in fields.items()) or "no state reported"


def _wait_for_macos_control_socket(
    path: Path = MACOS_CONTROL_SOCKET,
    *,
    timeout_seconds: float = MACOS_CONTROL_SOCKET_TIMEOUT_SECONDS,
    poll_seconds: float = MACOS_CONTROL_SOCKET_POLL_SECONDS,
    clock: Any = time.monotonic,
    sleep: Any = time.sleep,
    service_state: Any = _macos_service_state,
) -> None:
    """Wait until the installed backend has created its control socket.

    Only the socket's presence is awaited: whatever the first command then
    reports is the smoke test's result, so other failures are not retried.
    """
    try:
        remaining = command_deadline_remaining(None)
    except CommandDeadlineError as error:
        raise DesktopPlatformError(f"wait for macOS control socket: {error}") from error
    if remaining is not None:
        timeout_seconds = remaining
    started = clock()
    last_error = "not created yet"
    while True:
        try:
            mode = path.stat().st_mode
            if stat.S_ISSOCK(mode):
                _log(f"macOS control socket {path} appeared after {clock() - started:.1f} s")
                return
            last_error = f"exists but is not a socket (mode {stat.filemode(mode)})"
        except (FileNotFoundError, PermissionError) as error:
            # The backend creates its directory owner-only and opens it to
            # clients only after the socket is ready.
            last_error = f"{type(error).__name__}: {error.strerror}"
        left = timeout_seconds - (clock() - started)
        if left <= 0:
            break
        sleep(min(poll_seconds, left))
    try:
        launchd = service_state()
    except Exception as error:  # keep the socket diagnostic if launchd cannot be read
        launchd = f"unavailable ({error})"
    _fail(
        f"macOS control socket {path} was not ready {timeout_seconds:g} s after package installation "
        f"({last_error}); launchd {MACOS_SERVICE_LABEL}: {launchd}"
    )


def _smoke_macos(args: argparse.Namespace) -> int:
    if _host() != ("macos", "arm64"):
        _fail("the universal package smoke test requires a native ARM macOS runner")
    args.run_dir.mkdir(parents=True)
    build = args.run_dir / "desktop-package.json"
    installed = args.run_dir / "installed.json"
    _describe(argparse.Namespace(
        platform="macos", arch="universal", version=args.version, source_sha=args.source_sha,
        package=args.package, output=build,
    ))
    executable = Path("/Applications/Dobby VPN.app/Contents/MacOS/DobbyVPNMacApp")
    if executable.parent.parent.parent.exists():
        _fail("the smoke-test runner already has DobbyVPN installed")
    ui = None
    failure = None
    try:
        _install(argparse.Namespace(
            build_descriptor=build, run_dir=args.run_dir, output=installed, control_pipe_sid=None,
        ))
        _wait_for_macos_control_socket()
        ui = subprocess.Popen(["arch", "-arm64", str(executable)], stdin=subprocess.DEVNULL)
        cli = executable.parent.parent / "Resources/dobby-cli"
        _run("native ARM CLI and backend Snapshot", ["arch", "-arm64", str(cli), "snapshot"], timeout_seconds=30)
        if ui.poll() is not None:
            _fail(f"macOS window exited during the ARM smoke test: {ui.returncode}")
    except BaseException as error:
        failure = error
        raise
    finally:
        try:
            if ui is not None and ui.poll() is None:
                ui.terminate()
                try:
                    ui.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    ui.kill()
                    ui.wait(timeout=5)
        finally:
            if installed.exists():
                try:
                    _uninstall(argparse.Namespace(installed_descriptor=installed, run_dir=args.run_dir))
                except Exception as error:
                    if failure is None:
                        raise
                    failure.add_note(f"ARM package uninstall failed: {error}")
                    _log(f"ARM package uninstall failed: {error}")
    return 0


def _parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="action", required=True)
    commands.add_parser(
        "preflight-windows-temp",
        help="verify writable Windows temp paths used by desktop builds",
    )
    build = commands.add_parser("build", help="build and package one native desktop target")
    build.add_argument("--platform", choices=PLATFORMS, required=True)
    build.add_argument("--arch", choices=("amd64", "arm64", "universal"))
    build.add_argument("--version")
    build.add_argument("--source-sha")
    build.add_argument("--source-tree", default=os.environ.get("SOURCE_TREE"))
    build.add_argument("--output-dir", type=Path, required=True)
    build.add_argument("--debug", action="store_true")
    build.add_argument("--skip-deps", action="store_true")
    describe = commands.add_parser("describe", help="validate and record a downloaded Build package")
    describe.add_argument("--platform", choices=PLATFORMS, required=True)
    describe.add_argument("--arch", choices=("amd64", "arm64", "universal"))
    describe.add_argument("--version", required=True)
    describe.add_argument("--source-sha", required=True)
    describe.add_argument("--debug", action="store_true")
    describe.add_argument("--package", type=Path, required=True)
    describe.add_argument("--output", type=Path, required=True)
    smoke = commands.add_parser("smoke-macos", help="verify native ARM execution of the exact universal package")
    smoke.add_argument("--package", type=Path, required=True)
    smoke.add_argument("--version", required=True)
    smoke.add_argument("--source-sha", required=True)
    smoke.add_argument("--run-dir", type=Path, required=True)
    install = commands.add_parser("install", help="install the package described by a build result")
    install.add_argument("--build-descriptor", type=Path, required=True)
    install.add_argument("--run-dir", type=Path, required=True)
    install.add_argument("--output", type=Path, required=True)
    install.add_argument("--control-pipe-sid")
    uninstall = commands.add_parser("uninstall", help="remove the package installed by this run")
    uninstall.add_argument("--installed-descriptor", type=Path, required=True)
    uninstall.add_argument("--run-dir", type=Path, required=True)
    return parser


def main(argv: list[str] | None = None) -> int:
    arguments = list(sys.argv[1:] if argv is None else argv)
    args = _parser().parse_args(arguments)
    if args.action == "build":
        return _build(args)
    if args.action == "preflight-windows-temp":
        _select_host("windows", "amd64")
        _windows_temp_preflight()
        return 0
    if args.action == "describe":
        return _describe(args)
    if args.action == "smoke-macos":
        return _smoke_macos(args)
    if args.action == "install":
        return _install(args)
    if args.action == "uninstall":
        return _uninstall(args)
    _fail(f"unsupported command: {args.action}")
    return 2


if __name__ == "__main__":
    try:
        raise SystemExit(main())
    except DesktopPlatformError as error:
        print(str(error), file=sys.stderr)
        raise SystemExit(2)
