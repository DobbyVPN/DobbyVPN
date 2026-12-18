#!/usr/bin/env python3
"""Run pinned private checks with runner-local diagnostics, a fixed public status line and,
for failed Core checks only, bounded redacted failure excerpts."""
from __future__ import annotations

import argparse
import base64
import collections
import ctypes
import ipaddress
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
import tomllib
import unicodedata
import urllib.parse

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
    "candidate", "cli", "mini", "hetzner-up", "hetzner-fetch", "hetzner-down", "hetzner-reap",
)
COMMAND_FILES = ("GITHUB_STEP_SUMMARY", "GITHUB_OUTPUT", "GITHUB_ENV", "GITHUB_PATH")
COMMAND_DEADLINE_ENV = "DOBBYVPN_COMMAND_DEADLINE_MONOTONIC"
FAILURE_STAGES = frozenset({
    "cli-bootstrap", "mini-bootstrap", "prepare", "run", "cleanup", "candidate-build", "candidate-build-and-test-pair",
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
FAILURE_PROTOCOLS = frozenset({"OUTLINE", "XRAY", "TRUST_TUNNEL", "MIERU"})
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
    """Map known diagnostics to constants; this status token never contains captured bytes.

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

# Public failure details ------------------------------------------------------
#
# Core children receive no credentials and no server profile. When a Core check
# fails, the launcher prints the failed test names and a short redacted tail of
# each failure. Hosted labels (candidate, mini, hetzner-*) never get details.
# Every published line is redacted as one whole logical line and only then cut
# (a prefix of a long secret cannot survive the cut). The assembled report is
# also checked against the values of CI secrets this launcher removes from the
# child environment; a matching entry is withheld as a whole.
PUBLIC_DETAILS_VERSION = 1
PUBLIC_DETAIL_LABELS = frozenset({
    "go-tests", "go-race", "go-native-runtime", "python-tests", "local-protocol",
    "windows-mutations", "swift-unit", "swift-mutations", "android-unit", "android-mutations",
})
EXCERPT_LINES = 25
ANCHOR_LINES = 30
ANCHOR_TAIL = 5
INCOMPLETE_LINES = 10
BUILD_LINES = 20
DETAILED_FAILURES = 10
LISTED_FAILURES = 50
LINE_CHARS = 240
REPORT_LINES = 300
REPORT_BYTES = 48 * 1024
HARNESS_LINES = 15
HARNESS_LINES_ALONE = 40
PARSE_SECONDS = 30
PARSE_BYTES = 512 * 1024 * 1024
RECORD_BYTES = 1024 * 1024
STORED_LINE_CHARS = 16 * 1024
PARTIAL_LINE_CHARS = 64 * 1024
RENDER_SECONDS = 10
TRACKED_TESTS = 20000
NAME_CHARS = 512
NAME_DEPTH = 16
PEM_LINES = 200
SECRET_WINDOW = 8
SHORT_SECRET_CHARS = 4
EXCERPT_PREFIX = "[torturer]   | "
LONG_LINE = "[long line omitted]"
WITHHELD_LINE = "[line withheld]"

_ANSI = re.compile(r"\x1b\[[0-?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)?|\x1b[@-Z\\-_]")
_CONTROLS = re.compile(r"[\x00-\x08\x0a-\x0c\x0e-\x1f\x7f-\x9f]")  # tab and CR are kept
_URL = re.compile(r"(?i)(?<![a-z0-9+.\-])([a-z][a-z0-9+.\-]{0,31})(?::(?://|\\/\\/)|%3a%2f%2f)(?:\\[^\s]|[^\s\"'<>\\`])+")
# Owner decision 07.12: a line that holds one of these words, alone or as a part of
# an identifier (db_password, xAuthToken, API_KEY, "token":), is withheld whole; no
# value boundaries are parsed. id, user and username are common words: they count only
# as the last part of a key (user_id=, userId:, --session-id, user_name=). A source
# location is code, not data, and is skipped (session_test.go:12:, File "x.py", line 3).
# Patterns start only at token boundaries, so a long unbroken run is scanned once.
_SECRET_WORDS = frozenset((
    "password passwd pass pwd secret token apikey accesskey secretkey privatekey publickey pbk psk presharedkey "
    "key auth authorization credential credentials cookie session sessionid sid shortid uuid "
    "bearer basic digest negotiate").split())
_KEY_WORDS = frozenset("id user username".split())
_WORD = re.compile(r"[A-Z]+(?![a-z])|[A-Z]?[a-z]+|[0-9]+")
_KEY_NAME = re.compile(r"""(?<![A-Za-z0-9_-])([A-Za-z0-9_-]+)["']?\s*[:=]|--([A-Za-z][A-Za-z0-9_-]*)""")
_SOURCE_FILE = re.compile(r"""(?<![\w./\\-])[\w./\\-]+\.(?:go|py|kt|kts|java|swift|mm?|c|cc|cpp|h|rs|js|ts|sh)"""
                          r"""(?=:\d|", line \d)""")
_RELATIVE_URL = re.compile(r"(?<![\w:/\\])//[A-Za-z0-9-]+\.[A-Za-z0-9.-]+[^\s\"'<>`]*")
_TOKENS = (
    re.compile(r"\beyJ[\w-]{5,}\.[\w-]{5,}\.[\w-]*"), re.compile(r"\bgh[pousr]_[A-Za-z0-9]{20,}"),
    re.compile(r"\bgithub_pat_\w{20,}"), re.compile(r"\bxox[abprs]-[\w-]+"), re.compile(r"\bAKIA[0-9A-Z]{16}\b"),
    re.compile(r"\bsk-[\w-]{20,}"), re.compile(r"\bglpat-[\w-]{20,}"),
)
_SSH_KEY = re.compile(r"\b(ssh-(?:ed25519|rsa|dss)|(?:ssh-)?ecdsa-sha2-nistp\d+) AAAA[\w+/=]+")
_UUID = re.compile(r"\b[0-9a-fA-F]{8}-(?:[0-9a-fA-F]{4}-){3}[0-9a-fA-F]{12}\b")
_USERINFO = re.compile(r"(?<![\w.+-])[^\s:/@\[\]\"'(]+:[^\s/@\"']+@")
_EMAIL = re.compile(r"(?<![\w.+-])[\w.+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)+")
_HEX = re.compile(r"(?<![0-9A-Za-z_])[0-9a-fA-F]{16,}(?![0-9A-Za-z_])")
# A token right after "=" (any key=value) is checked as well.
_OPAQUE = re.compile(r"(?<![A-Za-z0-9+/_-])[A-Za-z0-9+/_-]{20,}={0,2}(?![A-Za-z0-9+/_=-])")
_HUMPS = re.compile(r"[A-Z]+(?![a-z])|[A-Z]?[a-z]+|\d+")
_BRACKET_IPV6 = re.compile(r"\[([0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*)(%[A-Za-z0-9_.\-]+)?\]")
_IPV6_TOKEN = re.compile(r"[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*:[0-9A-Fa-f:.]*(?:%[A-Za-z0-9_.\-]+)?")
_MAC = re.compile(r"\b[0-9A-Fa-f]{2}(?::[0-9A-Fa-f]{2}){5}\b")
# An address glued to a word ("host95.216.10.20") still redacts.
_IPV4 = re.compile(r"(?<![\d.])\d{1,3}(?:\.\d{1,3}){3}(?!\d|\.\d)")
_HOST = re.compile(r"(?<![\w.\-])(?:[^\W_]|-)+(?:\.(?:[^\W_]|-)+)+\.?(?![\w\-]|\.[\w\-])")
_TLD = re.compile(r"[^\W\d_]{2,24}|[Xx][Nn]--[A-Za-z0-9-]+")
_TYPE_NAME = re.compile(r"(?:[A-Z][A-Za-z]*)?(?:Error|Exception)")
_LONG_RUN = re.compile(r"\S{64,}")
_WITHHOLD = re.compile(r"(?i)://|:\\/\\/|%3a%2f%2f|-----BEGIN|PRIVATE KEY|@(?:[^\W_]|-)+\.(?:[^\W_]|-)")
_RESERVED_LABELS = frozenset({"test", "example", "invalid", "localhost", "local", "internal"})
_RESERVED_DOMAINS = ("example.com", "example.net", "example.org")
_CODE_EXTENSIONS = frozenset((
    "go s c h cc cpp hpp m mm swift kt kts java json jsonl toml yaml yml txt log xml plist gradle mod sum exe dll "
    "dylib a o obj lib pdb ps1 psm1 bat cmd mjs cjs csv tmp bak lock cfg ini conf pem crt cer der p12 pfx jks aar "
    "xcconfig xcodeproj xcworkspace csproj sln props targets resx xaml nupkg").split())
_TLD_EXTENSIONS = frozenset("py sh md rs pl so cs ps zip mov app dev".split())
_PUBLIC_MODULE_HOSTS = frozenset({"github.com", "golang.org", "google.golang.org", "gopkg.in"})
# Decision D2: these ranges cannot route on the public internet, so they never
# identify a server a hosted runner can reach.
_KEPT_NETWORKS = tuple(ipaddress.ip_network(value) for value in (
    "0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
    "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4",
    "255.255.255.255/32", "::/128", "::1/128", "fe80::/10", "fc00::/7", "2001:db8::/32", "ff00::/8"))


def _address(text):
    try:
        return ipaddress.ip_address(text.split("%", 1)[0])
    except ValueError:
        return None


def _kept_address(address):
    address = getattr(address, "ipv4_mapped", None) or address
    return any(address in network for network in _KEPT_NETWORKS if network.version == address.version)


def _reserved_host(name):
    name = name.rstrip(".").lower()
    return (name == "localhost" or name.rsplit(".", 1)[-1] in _RESERVED_LABELS
            or any(name == domain or name.endswith("." + domain) for domain in _RESERVED_DOMAINS))


def _identifier(token):
    """True when a long base64-alphabet run reads as code (a name or a path)."""
    if "+" in token or "=" in token:
        return False
    segments = []
    for part in re.split(r"[/_.\-]+", token):
        pieces = _HUMPS.findall(part)
        if "".join(pieces) != part:
            return False
        segments += pieces
    if not segments:
        return True  # separators only, such as a line of dashes
    singles = digits = short = 0
    for segment in segments:
        if segment.isdigit():
            if len(segment) > 4:
                return False
            digits += 1
        elif len(segment) == 1:
            singles += 1
        elif segment.isupper() and len(segment) > 6:
            return False
        elif len(segment) == 2:
            short += 1
    count = len(segments)
    return singles * 4 <= count and digits * 3 <= count and short * 2 <= count


def _code_run(run):
    """F1 keeps a long run only when every piece of it reads as code: a Go
    symbol or module path, a short number, a version or a pointer. Escapes,
    percent encoding and userinfo never qualify."""
    if "\\" in run or "%" in run or re.search(r"@(?!v\d)", run):
        return False
    pieces = [piece for piece in re.split(r"[/.:()*,+<>\[\]{}#=@\-]+", run) if piece]
    return all(re.fullmatch(r"[A-Za-z]{1,3}|0x[0-9a-fA-F]+|v?\d{1,6}", piece) or _identifier(piece)
               for piece in pieces)


def _secret_keyword(text):
    """True when the line holds a secret keyword (see _SECRET_WORDS)."""
    text = _SOURCE_FILE.sub(" ", text)
    words = {word.lower() for word in _WORD.findall(text) + re.findall(r"[A-Za-z0-9]+", text)}  # dbPassword, tOkEn
    if _SECRET_WORDS & (words | {word[:-1] for word in words if word.endswith("s")}):
        return True
    for key, cli in _KEY_NAME.findall(text):
        parts = [part.lower() for part in _WORD.findall(cli or key)]
        if parts and (parts[-1] in _KEY_WORDS or "".join(parts[-2:]) in _KEY_WORDS):
            return True
    return False


class Redactor:
    """Redaction rules R0-R11 with fail-closed fallbacks, for one logical line at a time."""

    def __init__(self, paths=(), module_hosts=()):
        self.paths = []
        seen = set()
        for path, placeholder in sorted(((str(path), placeholder) for path, placeholder in paths if path),
                                        key=lambda item: -len(item[0])):
            path = path.rstrip("/\\")
            if len(path) < 4 or path.lower() in seen:
                continue
            seen.add(path.lower())
            pattern = "".join(r"[/\\]" if character in "/\\" else re.escape(character) for character in path)
            self.paths.append((re.compile(pattern + r"(?=[/\\\"'\s:;,)]|$)", re.IGNORECASE), placeholder))
        self.module_hosts = _PUBLIC_MODULE_HOSTS | {host.lower() for host in module_hosts}

    def apply(self, text, counts):
        for pattern, placeholder in self.paths:                                   # R0
            text = pattern.sub(placeholder.replace("\\", "\\\\"), text)
        text = re.sub(r"<work>[/\\][^/\\\s\"']+", "<stage>", text)

        def count(kind, replacement):
            def replace(match):
                counts[kind] = counts.get(kind, 0) + 1
                return replacement(match) if callable(replacement) else replacement
            return replace
        text = _URL.sub(count("url", lambda match: match[1] + "://[url]"), text)    # R2
        text = _RELATIVE_URL.sub(count("url", "//[url]"), text)
        for pattern in _TOKENS:                                                     # R5
            text = pattern.sub(count("key", "[token]"), text)
        text = _SSH_KEY.sub(count("key", lambda match: match[1] + " [key]"), text)
        text = _UUID.sub(count("key", "[uuid]"), text)                              # R6
        text = _USERINFO.sub(count("key", "[secret]@"), text)                       # R7
        text = _EMAIL.sub(count("key", "[email]"), text)
        text = _HEX.sub(lambda match: self._hex(match, counts), text)               # R8
        text = _OPAQUE.sub(lambda match: match[0] if _identifier(match[0]) else count("opaque", "[opaque]")(match), text)  # R9
        text = self._addresses(text, counts)                                        # R10
        text = _HOST.sub(lambda match: self._host(match, counts), text)             # R11
        return _LONG_RUN.sub(lambda match: self._long(match, counts), text)         # F1

    @staticmethod
    def _hex(match, counts):
        value = match[0]
        if len(value) >= 32 or (re.search(r"\d", value) and re.search(r"[A-Fa-f]", value)):
            counts["key"] = counts.get("key", 0) + 1
            return "[hex]"
        return value

    @staticmethod
    def _long(match, counts):
        run = match[0]
        if len(set(run)) < 8 or _code_run(run):
            return run
        counts["opaque"] = counts.get("opaque", 0) + 1
        return "[long]"

    @staticmethod
    def _addresses(text, counts):
        def bracketed(match):
            address = _address(match[1])
            if address is None or _kept_address(address):
                return match[0]
            counts["ip"] = counts.get("ip", 0) + 1
            return "[ip]"
        text = _BRACKET_IPV6.sub(bracketed, text)
        pieces, last = [], 0
        for match in _IPV6_TOKEN.finditer(text):
            start, end = match.span()
            if start > 0 and (text[start - 1].isalnum() or text[start - 1] in ":._-"):
                continue
            if end < len(text) and (text[end].isalnum() or text[end] in ":._-"):
                continue
            token = match[0]
            stripped = token.rstrip(".")
            address = _address(stripped)
            if address is None or _kept_address(address):
                continue
            counts["ip"] = counts.get("ip", 0) + 1
            pieces += [text[last:start], "[ip]" + token[len(stripped):]]
            last = end
        text = "".join(pieces) + text[last:]
        text = _MAC.sub(lambda match: (counts.__setitem__("ip", counts.get("ip", 0) + 1), "[mac]")[1], text)

        def ipv4(match):
            address = _address(match[0])
            if address is None or _kept_address(address):
                return match[0]
            counts["ip"] = counts.get("ip", 0) + 1
            return "[ip]"
        return _IPV4.sub(ipv4, text)

    def _host(self, match, counts):
        token = match[0]
        text, start, end = match.string, match.start(), match.end()
        name = token.rstrip(".")
        last = name.rsplit(".", 1)[-1]
        lower = last.lower()
        before = text[start - 1] if start else ""
        after = text[end:]
        if (not _TLD.fullmatch(last) or _TYPE_NAME.fullmatch(last) or re.search(r"[a-z][A-Z]", last)
                or after.startswith("(") or _reserved_host(name) or lower in _CODE_EXTENSIONS
                or (lower in _TLD_EXTENSIONS and (before in ("/", "\\") or re.match(r':\d|", line', after)))
                or (after.startswith("/") and name.lower() in self.module_hosts)):
            return token
        counts["host"] = counts.get("host", 0) + 1
        return "[host]" + token[len(name):]


_DEFAULT_REDACTOR = Redactor()


def _escape(text):
    return "".join(character if character.isascii() else f"\\u{ord(character):04x}" if ord(character) < 0x10000
                   else f"\\U{ord(character):08x}" for character in text)


def canonical_line(text):
    """The one normalization that every guard, parser rule and redaction rule
    sees: ANSI sequences, control characters other than tab and CR, and Unicode
    format and separator characters (zero-width, bidi, word joiner, BOM, soft
    hyphen) are removed from the complete logical line."""
    text = _CONTROLS.sub("", _ANSI.sub("", text))
    if text.isascii():
        return text
    return "".join(character for character in text
                   if character in "\t\r" or unicodedata.category(character) not in ("Cc", "Cf", "Zl", "Zp"))


def _clip(text, limit):
    """Cut text to at most limit characters, the omission marker included."""
    if len(text) <= limit:
        return text
    count = len(text) - limit
    while True:
        marker = f" ...[+{count} chars]"
        omitted = len(text) - limit + len(marker)
        if omitted == count:
            return text[:limit - len(marker)] + marker
        count = omitted


def redact_line(text, redactor=None, keywords=True):
    """Redact one whole logical line. Returns (ASCII text, replacement counts).
    keywords=False is for names that are code (package paths, test identifiers)."""
    counts = {}
    try:
        if text and text.count("\ufffd") * 4 >= len(text):
            return "[binary]", counts                                              # P2
        text = canonical_line(text)                                                 # P1
        if keywords and _secret_keyword(text):                                     # R4
            counts["withheld"] = counts.get("withheld", 0) + 1
            return WITHHELD_LINE, counts
        text = (redactor or _DEFAULT_REDACTOR).apply(text, counts)
        if _WITHHOLD.search(text.replace("://[url]", "")):                         # F2
            counts["withheld"] = counts.get("withheld", 0) + 1
            return WITHHELD_LINE, counts
    except Exception:                                                               # F3
        counts["withheld"] = counts.get("withheld", 0) + 1
        return WITHHELD_LINE, counts
    return _escape(text), counts


def _excerpt_text(text, redactor=None, counts=None):
    """Redact the complete logical line first (rule R-A); only then drop
    progress-bar text before the last CR. The result is not cut yet."""
    redacted, line_counts = redact_line(text, redactor)
    if counts is not None:
        for key, value in line_counts.items():
            counts[key] = counts.get(key, 0) + value
    before, _, visible = redacted.rpartition("\r")
    if re.search(r"\[[a-z]+\]$", before) and visible[:1].strip():
        return WITHHELD_LINE  # a redacted value continues after the CR; its tail is not shown
    return visible.replace("\t", "  ").rstrip()


def public_excerpt_line(text, redactor=None, counts=None, limit=LINE_CHARS - len(EXCERPT_PREFIX)):
    """One published excerpt line without its prefix: redacted whole, then cut."""
    return _clip(_excerpt_text(text, redactor, counts), limit)


_TOP_TEST = re.compile(r"(?:Test|Example|Fuzz|Benchmark)[A-Za-z0-9_]{0,120}")
_CLEAN_COMPONENT = re.compile(r"[A-Za-z0-9_\-#=,+]{1,80}")


def _data_bearing(component):
    """Rule R-C: a subtest component built from data is never shown, not even redacted."""
    if not _CLEAN_COMPONENT.fullmatch(component) or redact_line(component)[0] != component:
        return True
    if "localhost" in re.split(r"[_\-#=,+]+", component.lower()):
        return True  # redaction keeps localhost readable, but a case named after it is data
    return any(not _identifier(run) for run in re.findall(r"[A-Za-z0-9]{16,}", component))


class TestNames:
    """Go test names per package. Subtests built from data become <subtest-N>,
    N being the stable position of that case among its parent's subtests."""

    def __init__(self):
        self.known = {}
        self.children = {}

    def _parent(self, package, name):
        names, parent = self.known.get(package, ()), None
        index = name.find("/")
        while index != -1:
            if name[:index] in names:
                parent = name[:index]
            index = name.find("/", index + 1)
        if parent is None and "/" in name:
            parent = name.split("/", 1)[0]
        return parent

    def add(self, package, name):
        names = self.known.setdefault(package, set())
        if name in names or len(names) >= TRACKED_TESTS:
            return
        parent = self._parent(package, name)
        if parent is not None and parent not in names:
            self.add(package, parent)
        names.add(name)
        if parent is not None:
            siblings = self.children.setdefault((package, parent), [])
            component = name[len(parent) + 1:]
            if component not in siblings:
                siblings.append(component)

    def display(self, package, name):
        if not isinstance(name, str):
            return "[unnamed test]"
        self.add(package, name)
        parent = self._parent(package, name)
        if parent is None:
            return name if _TOP_TEST.fullmatch(name) else "[unnamed test]"
        head = self.display(package, parent)
        component = name[len(parent) + 1:]
        siblings = self.children.setdefault((package, parent), [])
        if component not in siblings:
            siblings.append(component)
        shown = f"<subtest-{siblings.index(component) + 1}>" if _data_bearing(component) else component
        result = f"{head}/{shown}"
        return result if len(result) <= 200 else f"{head}/<subtest-{siblings.index(component) + 1}>"


def _package_name(package):
    if (isinstance(package, str) and re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_./-]{0,159}", package)
            and ".." not in package and redact_line(package, keywords=False)[0] == package):
        return package
    return "[package]"


class _Note(str):
    """Launcher-owned excerpt text (omission notes); never captured output."""


_FAILURE_LOCATION = re.compile(
    r"^[ \t]*((?:[A-Za-z]:)?[A-Za-z0-9_./\\-]+):([0-9]{1,7})(?::([0-9]{1,7}))?:[ \t]+(.*)$")
_FAILURE_BASENAME = re.compile(
    r"[A-Za-z_][A-Za-z0-9_-]{0,79}\.(?:go|py|kt|kts|java|swift|mm?|c|cc|cpp|h|rs|js|ts|sh)")
_FAILURE_CHECK = re.compile(r"((?:assert|require)\.(?:Equal|NotEqual|NoError|Error|True|False))(?=[:(])")
_FAILURE_CATEGORY = (
    (re.compile(r"AssertionError:"), "assertion"),
    (re.compile(r"TimeoutError:|context deadline exceeded(?=$|[\s:;,])"), "timeout"),
    (re.compile(r"context canceled(?=$|[\s:;,])"), "canceled"),
    (re.compile(r"panic:|fatal error:"), "panic"),
    (re.compile(r"WARNING: DATA RACE(?=$|[\s:;,])"), "data_race"),
)


def _failure_metadata(lines, redactor, deadline):
    """Recover only validated code locations and closed diagnostic identifiers."""
    records = []
    for line in lines:
        if time.monotonic() > deadline:
            break
        if isinstance(line, _Note) or len(line) > STORED_LINE_CHARS or "\r" in line:
            continue
        match = _FAILURE_LOCATION.fullmatch(line)
        if match is None:
            continue
        path, number, column, message = match.groups()
        parts = re.split(r"[/\\]", re.sub(r"^[A-Za-z]:", "", path))
        basename = parts[-1]
        if (any(part in (".", "..") for part in parts) or not _FAILURE_BASENAME.fullmatch(basename)
                or not int(number) or (column is not None and not int(column))
                or redact_line(basename, redactor, keywords=False)[0] != basename
                or any(not _identifier(run) for run in re.findall(r"[A-Za-z0-9]{16,}", basename.rsplit(".", 1)[0]))):
            continue
        record = EXCERPT_PREFIX + f"source={basename}:{int(number)}"
        if column is not None:
            record += f":{int(column)}"
        check = _FAILURE_CHECK.match(message)
        if check is not None:
            record += f" check={check[1]} category=assertion"
        else:
            for pattern, category in _FAILURE_CATEGORY:
                if pattern.match(message):
                    record += f" category={category}"
                    break
        if record not in records:
            records.append(record)
            if len(records) == 3:
                break
    return records


_ANCHOR = re.compile(r"^\s*(?:panic: |fatal error: |WARNING: DATA RACE|Exception 0x[0-9a-fA-F]+)")
_GOROUTINE = re.compile(r"^goroutine \d+ \[")
_FRAMING = re.compile(r"^(?:=== (?:RUN|PAUSE|CONT|NAME|ATTR)\b|\s*--- (?:PASS|FAIL|SKIP|BENCH):|(?:PASS|FAIL)\s*$"
                      r"|ok\s+\S+|FAIL\s+\S+|\?\s+\S+\s+\[no test files\]|coverage: |-{20,}\s*$|={20,}\s*$)")
_COMPILER = re.compile(r"^\s*(?:\S+\.go:\d+(?::\d+)?: |(?:go|vet): )")


class _Buffer:
    """Bounded lines of one test or package: the tail plus the first anchor block."""

    def __init__(self, keep=EXCERPT_LINES):
        self.tail = collections.deque(maxlen=keep)
        self.anchor = []
        self.count = 0

    def add(self, line):
        if _FRAMING.match(line):
            return
        if len(line) > STORED_LINE_CHARS:
            line = _Note(LONG_LINE)
        index, self.count = self.count, self.count + 1
        self.tail.append((index, line))
        if self.anchor:
            if len(self.anchor) < ANCHOR_LINES:
                self.anchor.append((index, line))
        elif not isinstance(line, _Note) and _ANCHOR.match(line):
            self.anchor.append((index, line))

    def excerpt(self, limit=EXCERPT_LINES):
        selected = list(self.tail)[-limit:]
        if self.anchor:
            block, goroutines = [], 0
            for index, line in self.anchor:
                if _GOROUTINE.match(line):
                    goroutines += 1
                    if goroutines == 2:
                        break
                block.append((index, line))
            # Room is kept for up to two omission notes, so the excerpt stays within limit.
            if goroutines == 2:
                return self._number(block[:limit - 2]) + [_Note("... other goroutines omitted")]
            later = [item for item in list(self.tail)[-ANCHOR_TAIL:] if item[0] > block[-1][0]][:limit - 2]
            selected = block[:limit - 2 - len(later)] + later
        return self._number(selected)

    def _number(self, selected):
        lines, previous = [], -1
        for index, line in selected:
            gap = index - previous - 1
            if gap > 0:
                lines.append(_Note(f"... {gap} earlier lines omitted" if previous < 0 else f"... {gap} lines omitted"))
            lines.append(line)
            previous = index
        return lines


_PEM_BEGIN = re.compile(r"-----BEGIN [A-Z0-9 ]+-----")
_PEM_END = re.compile(r"-----END [A-Z0-9 ]+-----")
_PEM_PAIR = re.compile(r"-----BEGIN [A-Z0-9 ]+-----.*-----END [A-Z0-9 ]+-----")
_HEREDOC_START = re.compile(r"^\s*cat\b.*<<")
_HEREDOC = re.compile(r"""^\s*cat\s*>.*?<<(-?)\s*(['"]?)([A-Za-z_][A-Za-z0-9_]*)\2(?:\s+#.*)?\s*$""")
_TRACEBACK = "Traceback (most recent call last):"
_TRACE = re.compile(r"^\s*(?:WORK=|mkdir -p |cd |rm -r|cp |packagefile |importmap |# import config)")


class _Guard:
    """Source guards G1-G3 and the stateful PEM rule R1.

    One state covers the whole output, so a protected block opened under one
    test keeps protecting lines attributed to another. Once input has been
    discarded, or a trace block cannot be parsed, the block state is unknown:
    the guard is uncertain and accepts nothing more (validated names are still
    collected by the parser)."""

    def __init__(self):
        self.pem = 0
        self.heredoc = None
        self.traceback = False
        self.pending = None  # (owner, line) held back for the caret rule
        self.uncertain = False

    def push(self, owner, line):
        if self.uncertain:
            return []
        if self.pem:
            self.pem += 1
            if self.pem <= PEM_LINES and _PEM_END.search(line):
                self.pem = 0
            return []  # without END in PEM_LINES lines, the rest of the output stays withheld
        if self.heredoc is not None:
            delimiter, tabs = self.heredoc
            if (line.lstrip("\t") if tabs else line) == delimiter:  # << needs the exact delimiter
                self.heredoc = None
            return []
        if isinstance(line, _Note):
            return self._emit(owner, line)
        hidden, _, visible = line.rpartition("\r")
        stripped = visible.strip()
        if any(_HEREDOC_START.match(part) or _TRACEBACK in part for part in hidden.split("\r") if hidden):
            self.uncertain = True  # a block opened in text a CR hides: where it ends is unknown
            return self.flush()
        if _HEREDOC_START.match(visible):
            heredoc = _HEREDOC.match(visible)
            if heredoc is None:
                self.uncertain = True  # the end of this trace block is unknown
                return self.flush()
            self.heredoc = (heredoc[3], bool(heredoc[1]))
            return []
        if _TRACE.match(visible) or "$WORK" in line or "/pkg/tool/" in line or "\\pkg\\tool\\" in line:
            return []
        if _PEM_BEGIN.search(line):
            self.pem = 0 if _PEM_PAIR.search(line) else 1
            return self._emit(owner, _Note("[pem]"))
        if _TRACEBACK in visible:
            self.traceback = True
        elif self.traceback:
            if re.match(r'^\s*File "', visible):
                return self._emit(owner, line)
            if visible[:1] in (" ", "\t"):
                return []  # source echo and caret lines of a Python traceback
            if stripped:
                self.traceback = False
        if re.match(r"^\s*(?:\d+\s*)?\|", visible):
            return []  # compiler source context
        if stripped and re.fullmatch(r"[~^]+", stripped):
            self.pending = None  # a caret line and the source line above it
            return []
        return self._emit(owner, line)

    def _emit(self, owner, line):
        previous, self.pending = self.pending, (owner, line)
        return [] if previous is None else [previous]

    def release(self, owner):
        if self.pending is not None and self.pending[0] == owner:
            line, self.pending = self.pending[1], None
            return line
        return None

    def flush(self):
        previous, self.pending = self.pending, None
        return [] if previous is None else [previous]


class _Failure:
    def __init__(self, kind, group, name=None, elapsed=None, lines=None, buffer=None, limit=EXCERPT_LINES):
        self.kind, self.group, self.name, self.elapsed = kind, group, name, elapsed
        self.lines, self.buffer, self.limit = lines, buffer, limit

    def excerpt(self):
        if self.lines is not None:
            return list(self.lines)
        return self.buffer.excerpt(self.limit) if self.buffer is not None else []

    def header(self):
        group = self.group
        parts = [self.kind]
        if group is not None and group.package is not None:
            parts.append(_package_name(group.package))
        if self.name is not None:
            parts.append(group.names.display("", self.name) if group is not None else self.name)
        if self.kind == "PANIC":
            parts.append("(no test name)")
        elif self.elapsed is not None:
            parts.append(f"({self.elapsed}s)")
        return " ".join(parts)


def _bounded_name(name):
    """Cut a raw test name to NAME_DEPTH components and NAME_CHARS characters
    before anything keeps it; the cut tail shows as one data component."""
    if len(name) <= NAME_CHARS and name.count("/") <= NAME_DEPTH:
        return name
    head = "/".join(name.split("/", NAME_DEPTH)[:NAME_DEPTH])
    return head[:NAME_CHARS - len("/<long-name>")] + "/<long-name>"


class _Test:
    def __init__(self):
        self.buffer = _Buffer()
        self.terminal = None


class _Group:
    """One Go package: a JSON Package, or a text-mode package before its result line."""

    def __init__(self, parser, package=None):
        self.parser = parser
        self.package = package
        self.tests = {}
        self.names = TestNames()
        self.buffer = _Buffer()
        self.failed = False
        self.timeout = None
        self.collecting = None
        self.build = None
        self.current = None

    def start(self, name):
        """A new run of a test: a finished earlier run of that name keeps its
        own buffer in its failure entry, and this run gets a fresh state."""
        state = self.tests.get(name)
        if state is not None and state.terminal is not None:
            del self.tests[name]
        return self.test(name)

    def test(self, name):
        state = self.tests.get(name)
        if state is None:
            if self.parser.tracked >= TRACKED_TESTS:  # one global bound for every package
                return None
            self.parser.tracked += 1
            state = self.tests[name] = _Test()
            self.names.add("", name)
        return state

    def watch_timeout(self, line):
        if line.startswith("panic: test timed out after"):
            self.timeout, self.collecting = [], "panic"
        elif self.collecting == "panic" and re.match(r"^\s+running tests:\s*$", line):
            self.collecting = "names"
        elif self.collecting == "names":
            match = re.match(r"^\s+(\S+) \([^)]*\)\s*$", line)
            if match and len(self.timeout) < TRACKED_TESTS:
                self.timeout.append(_bounded_name(match[1]))
            else:
                self.collecting = None


_MARKERS = (
    (re.compile(r"^(?:FAIL|ERROR): (\w+) \(([\w.]+)\)"), "python"),
    (re.compile(r"^Test Case '-\[(\S+) (\S+)\]' failed"), "objc"),
    (re.compile(r"^Test Case '(\S+)' failed"), "xctest"),
    (re.compile(r"^(\S+) > (\S+).* FAILED$"), "gradle"),
)
_GO_STATE = re.compile(r"^=== (RUN|PAUSE|CONT|NAME)\s+(\S+)")
_GO_TERMINAL = re.compile(r"^\s*--- (FAIL|PASS|SKIP): (\S+) \(([0-9.]+)s\)")
_GO_PACKAGE = re.compile(r"^(ok|FAIL|\?)\s+([\w./-]+)(?:\s+(?:\(cached\)|[0-9.]+s|\[[^\]]*\]).*)?$")
_GO_BUILD = re.compile(r"^# ([\w.\-]+(?:/[\w.\-]+)*)(?: \[[^\]]+\])?$")


def _marker_name(kind, match):
    if kind == "python":
        parts = match[2].split(".")
        if parts[-1] == match[1]:
            parts = parts[:-1]
        name = f"{parts[-1]}.{match[1]}" if parts else match[1]
    elif kind in ("objc", "gradle"):
        name = f"{match[1].rsplit('.', 1)[-1]}.{match[2]}"
    else:
        name = match[1]
    name = re.sub(r"\(\)$", "", name)
    if re.fullmatch(r"[A-Za-z_][A-Za-z0-9_]{0,120}(?:[./][A-Za-z_][A-Za-z0-9_]{0,120}){0,3}", name) and \
            redact_line(name, keywords=False)[0] == name:
        return name
    return "[unnamed test]"


class _Parser:
    def __init__(self):
        self.tracked = 0
        self.omitted = 0
        self.packages = {}
        self.retired = []
        self.text = _Group(self)
        self.text_groups = [self.text]
        self.failures = []
        self.harness = collections.deque(maxlen=HARNESS_LINES_ALONE)
        self.guard = _Guard()
        self.partial = {}
        self.builds = {}
        self.marker = None
        self.skipped = 0
        self.lines = 0
        self.budget_hit = False

    def feed(self, raw):
        self.lines += 1
        text = raw.decode("utf-8", "replace").rstrip("\r\n")
        if text.startswith("{"):
            try:
                record = json.loads(text)
            except (ValueError, RecursionError):
                record = None
            if isinstance(record, dict) and record.get("kind") == "dobbyvpn.go-mutation.v1":
                self.acknowledge_mutation(record)
                return
            if isinstance(record, dict) and isinstance(record.get("Action"), str):
                self.event(record)
                return
        self.line("text", canonical_line(text))

    def acknowledge_mutation(self, record):
        """Exclude only the just-completed, verified single-test negative control.

        Earlier failures, unexpected mutant outcomes and interrupted runs remain
        failures. No test names or human-readable log messages are special-cased.
        """
        for owner, line in self.guard.flush():
            self.deliver(owner, line)
        if (record.get("outcome") != "rejected" or len(self.text_groups) < 2 or
                self.text.tests or self.text.build is not None):
            return
        group = self.text_groups[-2]
        if group.package != record.get("package") or list(group.tests) != [record.get("test")]:
            return
        failures = [failure for failure in self.failures if failure.group is group]
        if (len(failures) == 1 and failures[0].kind == "FAIL" and
                failures[0].name == record.get("test") and
                group.tests[failures[0].name].terminal == "fail"):
            self.failures.remove(failures[0])

    def omit(self):
        """Input was discarded. Whatever block it opened is unknown, so later
        excerpts fail closed; validated names are still collected."""
        self.skipped += 1
        self.guard.uncertain = True
        self.drop_pending()

    def drop_pending(self):
        """The caret check of the held line can no longer run: the line is not
        shown, but a test name or result in it still counts."""
        held, self.guard.pending = self.guard.pending, None
        if held is not None:
            self.names_only(*held)

    def names_only(self, key, text):
        if key == "text":
            self.text_line(text, evidence=False)
        elif key[0] == "test" and key[1] in self.packages and not isinstance(text, _Note):
            self.packages[key[1]].watch_timeout(text)

    # Go JSON events -------------------------------------------------------
    def event(self, record):
        action = record["Action"]
        if action in ("build-output", "build-fail"):
            path = record.get("ImportPath")
            if isinstance(path, str) and action == "build-output" and isinstance(record.get("Output"), str):
                self.output(("build", path), record["Output"])
            return
        package = record.get("Package")
        if not isinstance(package, str):
            return
        group = self.packages.get(package)
        if group is None:
            if len(self.packages) >= TRACKED_TESTS:
                return
            group = self.packages[package] = _Group(self, package)
        test = record.get("Test")
        if test is not None and not isinstance(test, str):
            test = repr(test)
        if test is not None:
            test = _bounded_name(test)
        if action == "start" and (group.tests or group.failed):
            # A new go test invocation of this package starts with fresh state.
            for key in [key for key in self.partial if key[:2] == ("test", package)]:
                self.flush_key(key)
            if len(self.retired) < TRACKED_TESTS:
                self.retired.append(group)
            group = self.packages[package] = _Group(self, package)
        if action == "run" and test:
            group.start(test)
        elif action == "output" and isinstance(record.get("Output"), str):
            self.output(("test", package, test), record["Output"])
        elif action in ("pass", "skip", "fail") and test:
            self.flush_key(("test", package, test))
            for key in [key for key in self.partial if key[:1] == ("test",) and key[1] == package
                        and isinstance(key[2], str) and key[2].startswith(test + "/")]:
                self.flush_key(key)
            state = group.test(test)
            if state is None:
                return
            state.terminal = action
            if action == "fail":
                elapsed = record.get("Elapsed")
                elapsed = f"{elapsed:.2f}" if isinstance(elapsed, (int, float)) and not isinstance(elapsed, bool) else None
                self.record(group, _Failure("FAIL", group, test, elapsed, buffer=state.buffer))
            else:
                state.buffer = None
        elif action in ("pass", "fail") and not test:
            for key in [key for key in self.partial if key[:2] == ("test", package)]:
                self.flush_key(key)
            self.flush_key(("test", package, None))
            if action == "fail":
                failed_build = record.get("FailedBuild")
                if isinstance(failed_build, str):
                    self.flush_key(("build", failed_build))
                    lines = [line for line in self.builds.get(failed_build, []) if _COMPILER.match(line)]
                    group.package = failed_build.split(" ", 1)[0]
                    self.record(group, _Failure("BUILD", group, lines=lines[:BUILD_LINES]))
                else:
                    self.package_failed(group)

    def output(self, key, text):
        if key not in self.partial and len(self.partial) >= TRACKED_TESTS:
            self.omit()
            return
        parts, overflow = self.partial.get(key, ([], False))
        pieces = text.split("\n")
        for index, piece in enumerate(pieces):
            if index < len(pieces) - 1:
                line, parts = "".join(parts) + piece, []
                if overflow:
                    overflow = False  # R-A: an oversized logical line is omitted whole, never split
                elif len(line) > PARTIAL_LINE_CHARS:
                    self.omit()
                else:
                    self.line(key, canonical_line(line.rstrip("\r")))
            elif piece:
                if overflow or sum(map(len, parts)) + len(piece) > PARTIAL_LINE_CHARS:
                    if not overflow:
                        self.omit()
                    parts, overflow = [], True
                else:
                    parts.append(piece)
        self.partial[key] = (parts, overflow)

    def flush_key(self, key):
        parts, overflow = self.partial.pop(key, ([], False))
        if parts and not overflow:
            self.line(key, canonical_line("".join(parts)))
        pending = self.guard.release(key)
        if pending is not None:
            self.deliver(key, pending)

    def line(self, key, text):
        """One complete canonical logical line, before any guard or rule sees it."""
        if self.guard.uncertain:
            self.names_only(key, text)
            return
        for owner, accepted in self.guard.push(key, text):
            self.deliver(owner, accepted)

    def deliver(self, key, line):
        if key == "text":
            self.text_line(line)
        else:
            self.attribute(key, line)

    def attribute(self, key, line):
        if key[0] == "build":
            if key[1] not in self.builds and len(self.builds) >= TRACKED_TESTS:
                return
            stored = self.builds.setdefault(key[1], [])
            if len(stored) < 200 and not isinstance(line, _Note):
                stored.append(line)
            return
        _, package, test = key
        group = self.packages.get(package)
        if group is None:
            return
        if not isinstance(line, _Note):
            group.watch_timeout(line)
        state = group.test(test) if test else None
        (state.buffer if state is not None and state.buffer is not None else group.buffer).add(line)

    # Text output -----------------------------------------------------------
    def text_line(self, line, evidence=True):
        """Text output. Without evidence (block state unknown) only names and
        results are parsed; nothing is kept for an excerpt."""
        note = isinstance(line, _Note)
        if not note:
            for pattern, kind in _MARKERS:
                match = pattern.match(line)
                if match:
                    self.marker = _Failure("FAIL", None, _marker_name(kind, match), lines=[])
                    self.record(None, self.marker)
                    return
            if (evidence and self.marker is not None and len(self.marker.lines) < EXCERPT_LINES
                    and not _FRAMING.match(line)):
                self.marker.lines.append(line)
        group = self.text
        match = None if note else _GO_STATE.match(line)
        if match:
            name = _bounded_name(match[2])
            state = group.start(name) if match[1] == "RUN" else group.test(name)
            if match[1] != "PAUSE":
                group.current = name if state is not None else None
            group.build = None
            return
        match = None if note else _GO_TERMINAL.match(line)
        if match:
            name = _bounded_name(match[2])
            state = group.test(name)
            if state is not None:
                state.terminal = match[1].lower()
                if match[1] == "FAIL":
                    self.record(group, _Failure("FAIL", group, name, match[3], buffer=state.buffer))
                else:
                    state.buffer = None
            return
        match = None if note else _GO_PACKAGE.match(line)
        if match:
            self.finish_text(match[1], match[2])
            return
        match = None if note else _GO_BUILD.match(line)
        if match:
            group.build = (match[1], [])
            group.current = None
            return
        if group.build is not None:
            if evidence and not note and len(group.build[1]) < 200:
                group.build[1].append(line)
            return
        if not note:
            group.watch_timeout(line)
        if not evidence:
            return
        state = group.tests.get(group.current) if group.current else None
        if state is not None and state.buffer is not None:
            state.buffer.add(line)
            return
        group.buffer.add(line)
        if not _FRAMING.match(line):
            self.harness.append(line)

    def finish_text(self, result, package):
        group = self.text
        group.package = package
        if result == "FAIL":
            if group.build is not None:
                lines = [line for line in group.build[1] if _COMPILER.match(line)]
                group.package = group.build[0]
                self.record(group, _Failure("BUILD", group, lines=lines[:BUILD_LINES]))
            else:
                self.package_failed(group)
        self.text = _Group(self)
        if len(self.text_groups) < TRACKED_TESTS:
            self.text_groups.append(self.text)

    def package_failed(self, group):
        if group.timeout:
            for name in group.timeout:
                state = group.test(name)
                if state is not None:
                    state.terminal = "timeout"
                    self.record(group, _Failure("TIMEOUT", group, name, buffer=state.buffer, limit=INCOMPLETE_LINES))
            return
        if group.failed:
            return
        anchored = group.buffer if group.buffer.anchor else next(
            (state.buffer for state in group.tests.values()
             if state.terminal is None and state.buffer is not None and state.buffer.anchor), None)
        if anchored is not None:
            self.record(group, _Failure("PANIC", group, buffer=anchored))
        else:
            self.record(group, _Failure("PACKAGE", group, buffer=group.buffer))

    def record(self, group, failure):
        if group is not None:
            group.failed = True
        if len(self.failures) >= TRACKED_TESTS:
            self.omitted += 1
            return
        self.failures.append(failure)

    def finish(self, deadline=None):
        def late():
            if deadline is not None and time.monotonic() > deadline:
                self.budget_hit = True
            return self.budget_hit
        for key in list(self.partial):
            self.flush_key(key)
        for owner, line in self.guard.flush():
            self.deliver(owner, line)
        failures = list(self.failures)
        for group in [*self.packages.values(), *self.retired, *self.text_groups]:
            for name, state in group.tests.items():
                if state.terminal is None and state.buffer is not None:
                    if len(failures) >= TRACKED_TESTS or late():
                        self.omitted += 1
                        continue
                    failures.append(_Failure("INCOMPLETE", group, name, buffer=state.buffer, limit=INCOMPLETE_LINES))
        if late():
            return failures
        # Leaf rule: a parent whose subtest is listed is not listed separately.
        # Component tuples sort every descendant right after its parent, so no
        # prefix strings are built.
        named = sorted((id(failure.group), tuple(failure.name.split("/")), index)
                       for index, failure in enumerate(failures) if failure.group is not None and failure.name)
        parents = set()
        for position, (group, parts, index) in enumerate(named):
            following = position + 1
            while following < len(named) and named[following][:2] == (group, parts):
                following += 1
            if (following < len(named) and named[following][0] == group
                    and named[following][1][:len(parts)] == parts):
                parents.add(index)
        return [failure for index, failure in enumerate(failures) if index not in parents]


_PRIVATE_ENV_PREFIXES = ("GIT_", "SSH_", "TORTURER_", "ACTIONS_")
_PRIVATE_ENV_NAMES = frozenset({"GITHUB_TOKEN", "GH_TOKEN", "GH_ENTERPRISE_TOKEN"})
_TRIVIAL_VALUES = frozenset("true false yes no on off none null".split())


def private_environment_key(key, label):
    """One policy for both: child_environment strips these variables, and rule
    R-B snapshots their values. Core labels lose the whole HETZNER_* family;
    candidate and mini lose only its two credentials; hetzner-* keep it."""
    upper = key.upper()
    if upper.startswith(_PRIVATE_ENV_PREFIXES) or upper in _PRIVATE_ENV_NAMES:
        return True
    if label in PUBLIC_DETAIL_LABELS:
        return upper.startswith("HETZNER_")
    return not label.startswith("hetzner-") and upper in {"HETZNER_API_TOKEN", "HETZNER_SSH_KEY"}


def ci_secret_values(environment, label="go-tests"):
    """Rule R-B: the values of every variable child_environment strips,
    snapshotted before removal. Skipped are only values that would withhold
    ordinary output: shorter than SHORT_SECRET_CHARS, booleans and short numbers."""
    values = []
    for key, value in environment.items():
        if not (isinstance(key, str) and isinstance(value, str) and private_environment_key(key, label)):
            continue
        core = value.strip()
        if (len(core) >= SHORT_SECRET_CHARS and core.lower() not in _TRIVIAL_VALUES
                and not (core.isdigit() and len(core) < SECRET_WINDOW)):
            values.append(value)
    return values


class _SecretMatcher:
    """Rule R-B on public text: any SECRET_WINDOW-character window of a bounded
    set of encodings of a known value (raw, published escape, JSON, hex, percent
    in both cases and with the default safe characters, base64), or a complete
    known value or encoding shorter than the window as a whole token."""

    def __init__(self, values):
        self.windows, short = set(), set()
        for value in values:
            data = value.encode("utf-8", "surrogatepass")
            forms = {value, _escape(value), json.dumps(value)[1:-1], data.hex(), data.hex().upper(),
                     "".join(f"%{byte:02X}" for byte in data), urllib.parse.quote(data, safe=""),
                     urllib.parse.quote(data), urllib.parse.quote_plus(data)}
            for offset in range(3 if len(data) >= SECRET_WINDOW else 1):
                forms.add(base64.b64encode(data[offset:]).decode().rstrip("="))
                forms.add(base64.urlsafe_b64encode(data[offset:]).decode().rstrip("="))
            forms |= {re.sub(r"%[0-9A-F]{2}", lambda match: match[0].lower(), form) for form in forms}
            for form in forms:
                if len(form) >= SECRET_WINDOW:
                    self.windows.update(form[index:index + SECRET_WINDOW]
                                        for index in range(len(form) - SECRET_WINDOW + 1))
                elif len(form) >= SHORT_SECRET_CHARS:
                    short.add(form)
        self.short = re.compile("|".join(
            rf"(?<![A-Za-z0-9]){re.escape(form)}(?![A-Za-z0-9])"
            for form in sorted(short, key=len, reverse=True))) if short else None

    def hit(self, text):
        if self.windows and any(text[index:index + SECRET_WINDOW] in self.windows
                                for index in range(len(text) - SECRET_WINDOW + 1)):
            return True
        return bool(self.short and self.short.search(text))


def public_failure_report(stream, label, *, redactor=None, secrets=()):
    """Return bounded, redacted public lines describing a failed Core check."""
    started = time.monotonic()
    if secrets is None:
        raise ValueError("CI secret snapshot unavailable")
    matcher = _SecretMatcher(secrets)
    parser = _Parser()
    budget_hit = discarding = False
    consumed = 0
    stream.seek(0)
    # One input loop: every byte read, oversized lines included, counts
    # against the parse budget, and time is checked for every read.
    while True:
        if consumed >= PARSE_BYTES or time.monotonic() - started > PARSE_SECONDS:
            budget_hit = True
            break
        raw = stream.readline(min(RECORD_BYTES + 1, PARSE_BYTES - consumed))
        if not raw:
            break
        consumed += len(raw)
        complete = raw.endswith(b"\n")
        if discarding or len(raw) > RECORD_BYTES or (not complete and consumed >= PARSE_BYTES):
            if not discarding:
                parser.omit()
            discarding = not complete
            continue
        parser.feed(raw)
    if budget_hit:
        parser.partial.clear()  # their continuation was never read; only a real end of input flushes them
        parser.drop_pending()  # its caret line was never read either
    render_deadline = started + PARSE_SECONDS + RENDER_SECONDS
    failures = parser.finish(render_deadline)
    budget_hit = budget_hit or parser.budget_hit
    total = len(failures) + parser.omitted
    counts = {}
    prefix = f"[torturer] {label}: "

    def render(lines):
        nonlocal budget_hit
        published, withheld, real, secret = [], 0, 0, False
        for line in lines:
            if time.monotonic() > render_deadline:
                budget_hit = True
                break
            if isinstance(line, _Note):
                published.append(EXCERPT_PREFIX + line)
                continue
            real += 1
            text = _excerpt_text(line, redactor, counts)
            secret = secret or matcher.hit(text)  # checked before the cut (R-A, R-B)
            withheld += text == WITHHELD_LINE
            published.append(EXCERPT_PREFIX + _clip(text, LINE_CHARS - len(EXCERPT_PREFIX)))
        return published, bool(real and withheld * 2 > real), secret  # F4

    listed = failures[:LISTED_FAILURES]
    harness_size = HARNESS_LINES if failures else HARNESS_LINES_ALONE
    harness = list(parser.harness)[-harness_size:]
    if not failures and not harness and not (budget_hit or parser.skipped or parser.guard.uncertain):
        return []
    fixed = 2 + len(listed) + (total > len(listed)) + (len(harness) + 1 if harness else 0) + 1
    room = max(0, REPORT_LINES - fixed)
    withheld_mark = " [details withheld]"
    notice = prefix + "details withheld (matched a CI secret value)"
    entries = []
    for index, failure in enumerate(listed):
        title = prefix + failure.header()
        lines, metadata, withheld, secret = [], [], False, matcher.hit(title)
        if index < DETAILED_FAILURES:
            if time.monotonic() > render_deadline:
                budget_hit = True
            else:
                excerpt = failure.excerpt()[:room]
                lines, withheld, secret_lines = render(excerpt)
                secret = secret or secret_lines
                if withheld and not secret:
                    metadata = _failure_metadata(excerpt, redactor, render_deadline)[:room]
                    secret = any(matcher.hit(record) for record in metadata)
                    if time.monotonic() > render_deadline:
                        budget_hit = True
        if secret:
            entries.append([notice])
            continue
        if withheld:
            room -= len(metadata)
            entries.append([_clip(title, LINE_CHARS - len(withheld_mark)) + withheld_mark, *metadata])
            continue
        room -= len(lines)
        entries.append([_clip(title, LINE_CHARS), *lines])
    if total > len(listed):
        entries.append([prefix + f"... and {total - len(listed)} more failures"])
    if harness and time.monotonic() <= render_deadline:
        lines, withheld, secret = render(harness)
        title = prefix + ("harness tail" if failures else "no test failure recognised; harness tail")
        entries.append([notice] if secret else [title + withheld_mark] if withheld else [title, *lines])
    summary = [prefix + f"{total} failures found, details for {min(len(listed), DETAILED_FAILURES)}"] if failures else []
    totals = " ".join(f"{key}={counts.get(key, 0)}" for key in ("url", "ip", "host", "key", "opaque", "withheld"))
    footer = (prefix + f"redaction {totals}; omitted {max(0, total - DETAILED_FAILURES)} failures, "
              f"{parser.skipped} oversized lines"
              + ("; later output withheld (block state unknown)" if parser.guard.uncertain else "")
              + f"; parsed {parser.lines} lines in {time.monotonic() - started:.1f}s"
              + ("; parse budget exceeded" if budget_hit else ""))
    footer = _clip(footer, LINE_CHARS)
    report, size = [], len(footer) + 1
    for line in summary + [line for entry in entries for line in entry]:
        line = _clip(line, LINE_CHARS)
        if len(report) + 2 > REPORT_LINES or size + len(line) + 1 > REPORT_BYTES - 128:
            report.append(prefix + "report truncated")
            break
        report.append(line)
        size += len(line) + 1
    return report + [footer]


def failure_report_lines(stream, label, *, secrets=(), context=None):
    """Never let the report change the outcome: building the redaction context
    and the report share one boundary, and any error prints one fixed line."""
    try:
        redactor = context() if context is not None else None
        return public_failure_report(stream, label, redactor=redactor, secrets=secrets)
    except (KeyboardInterrupt, InterruptedError):
        raise
    except BaseException:
        return [f"[torturer] {label}: failure details unavailable (reporter error)"]


def report_redactor(product, torturer, work_dir, runner_temp, environment):
    paths = [(product, "<product>"), (torturer, "<torturer>"), (work_dir, "<work>"), (runner_temp, "<runner-temp>"),
             (environment.get("GITHUB_WORKSPACE"), "<workspace>"), (environment.get("RUNNER_TOOL_CACHE"), "<tool-cache>"),
             (environment.get("HOME"), "~"), (environment.get("USERPROFILE"), "~")]
    expanded = []
    for path, placeholder in paths:
        if path:
            expanded.append((str(path), placeholder))
            try:
                expanded.append((str(Path(path).resolve()), placeholder))
            except OSError:
                pass
    hosts = []
    try:
        text = (product / "core/go.mod").read_text(errors="replace")
        hosts = re.findall(r"(?m)^\s*(?:require\s+)?([a-z0-9.-]+\.[a-z]{2,})/\S+\s+v", text)
    except OSError:
        pass
    return Redactor(expanded, hosts)


# CLI artifacts retain diagnostic text in full. The Core console redactor above
# deliberately hides addresses and ordinary identifiers, so it is unsuitable here.
_CLI_CREDENTIAL = re.compile(
    r"(?:[a-z0-9_-]*(?:password|passwd|secret|token|credential|credentials|"
    r"privatekey|publickey|private_key|public_key|api_key|apikey|accesskey|presharedkey|psk|_key)|"
    r"key|pwd|authorization|cookie|username)", re.IGNORECASE)
# Match JSON-escaped quoted values before ordinary quotes or bare tokens.
_CLI_VALUE = (r'''\\"(?:\\\\(?:\\.|[^"\\])|\\[^"\\]|[^"\\])*\\"|'''
              r'''"(?:\\.|[^"\\])*"|'[^']*'|[^\s,;}\]"']+''')
_CLI_ASSIGNMENT = re.compile(
    r'''(?i)(?<![\w-])((?:\\?["'])?(''' + _CLI_CREDENTIAL.pattern
    + r'''|connection[_-]?(?:url|profile))(?:\\?["'])?\s*[:=]\s*)(''' + _CLI_VALUE + r''')''')
# Overlapping matches keep a malformed outer value from hiding nested keys.
_CLI_PROFILE_ASSIGNMENT = re.compile(
    r'''(?i)(?=(?<![\w-])["']?([a-z0-9_-]+)["']?\s*=\s*(''' + _CLI_VALUE + r'''))''')
_CLI_VPN_URL = re.compile(
    r"(?i)\b(?:ss|ssconf|ssr|vmess|vless|trojan|hysteria2?|hy2|tuic|mieru|wireguard|"
    r"outline|trusttunnel|dobbyvpn|dobby|vpn)(?:://|:\\/\\/|%3a%2f%2f)[^\s\"'<>]+")


def cli_artifact_text(text, values):
    """Remove credentials and connection material without clipping diagnostics."""
    # Exact known values also cover credentials printed without a field name.
    forms = set()
    for value in values:
        if not value:
            continue
        data = value.encode("utf-8")
        forms.update((value, json.dumps(value, ensure_ascii=False)[1:-1],
                      urllib.parse.quote(value, safe=""), base64.b64encode(data).decode()))
    if forms:
        text = re.sub("|".join(re.escape(value) for value in sorted(forms, key=len, reverse=True)),
                      "[credential]", text)
    text = re.sub(r"-----BEGIN ([A-Z0-9 ]*KEY)-----.*?(?:-----END \1-----|\Z)",
                  "[key]", text, flags=re.DOTALL)
    text = _SSH_KEY.sub("[key]", text)
    for pattern in _TOKENS:
        text = pattern.sub("[token]", text)
    text = _CLI_VPN_URL.sub("[connection-url]", text)
    text = _USERINFO.sub("[credential]@", text)
    text = re.sub(r"(?i)\b(Bearer|Basic)\s+[A-Za-z0-9+/_.=-]+", r"\1 [credential]", text)

    return _CLI_ASSIGNMENT.sub(lambda match: match[1] + '"[credential]"', text)


def collect_cli_diagnostics(runner_temp: Path, destination: Path, environment) -> None:
    """Copy the hosted job's plain logs after service/emulator teardown."""
    values = [value for key, value in environment.items()
              if _CLI_CREDENTIAL.fullmatch(key) and key.lower() != "username"]

    def profile_values(record):
        if isinstance(record, dict):
            for key, value in record.items():
                if isinstance(value, str) and ((_CLI_CREDENTIAL.fullmatch(key) and key.lower() != "username")
                                              or key.lower() == "id" or "://" in value
                                              or re.fullmatch(r"connection[_-]?(?:url|profile)", key, re.I)):
                    values.append(value)
                else:
                    profile_values(value)
        elif isinstance(record, list):
            for value in record:
                profile_values(value)

    for profile in (runner_temp / "torturer-profile.toml", runner_temp / "torturer-cli/profile"):
        if profile.is_file() and not profile.is_symlink():
            text = profile.read_text(encoding="utf-8")
            values.append(text)
            try:
                profile_values(tomllib.loads(text))
            except tomllib.TOMLDecodeError:
                # Invalid profile preparation must still leave failure output.
                for match in _CLI_PROFILE_ASSIGNMENT.finditer(text):
                    try:
                        value = tomllib.loads("value = " + match[2])["value"]
                    except tomllib.TOMLDecodeError:
                        value = match[2].strip("\"'")
                    profile_values({match[1]: value})

    paths = [path for label in ("candidate", "cli")
             for path in runner_temp.glob(f"torturer-logs-{label}-*/raw.log")]
    logs = runner_temp / "torturer-cli/logs"
    paths.extend(path for path in logs.rglob("*")
                 if re.search(r"\.(?:log|jsonl)(?:\.[\w-]+)*$|\.(?:txt|logcat)$", path.name))
    paths.append(runner_temp / "torturer-cli/emulator-boot.log")
    for path in paths:
        relative = path.relative_to(runner_temp)
        if (not path.is_file() or any(parent.is_symlink() for parent in (path, *path.parents))
                or path.name in {"profile", "profile.toml", "connection-url.txt", "accepted-configuration.json"}):
            continue
        target = destination / relative
        target.parent.mkdir(parents=True, exist_ok=True)
        text = path.read_bytes().decode("utf-8", errors="surrogateescape")
        target.write_bytes(cli_artifact_text(text, values).encode("utf-8", errors="surrogateescape"))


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
    child = {key: value for key, value in environment.items() if not private_environment_key(key, label)}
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
    parser.add_argument("--timeout-seconds", type=int, default=1800)
    parser.add_argument("command", nargs=argparse.REMAINDER)
    args = parser.parse_args(argv)
    started = time.monotonic()
    code = 2
    reason = "CHECKOUT_VERIFICATION"
    token = secrets.token_hex(32)
    print(f"::stop-commands::{token}", flush=True)
    # Rule R-B: snapshot CI secret values before child_environment removes them.
    try:
        ci_secrets = ci_secret_values(dict(os.environ), args.label)
    except Exception:
        ci_secrets = None  # the report then prints only its fixed error line
    report = []
    cancelled = False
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
        log_dir = Path(tempfile.mkdtemp(prefix=f"torturer-logs-{args.label}-", dir=runner_temp))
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
            except (KeyboardInterrupt, InterruptedError):
                cancelled = True
                raise
            finally:
                if code:
                    scenario, stage = failure_context(log)
                # Core children hold no credentials or profiles; hosted labels never publish details.
                if code not in (0, 130) and not cancelled and args.label in PUBLIC_DETAIL_LABELS:
                    report = failure_report_lines(
                        log, args.label, secrets=ci_secrets,
                        context=lambda: report_redactor(product, torturer, work_dir, runner_temp, dict(os.environ)))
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
        line = f"[torturer] {args.label}: {status}\n"
        if code and code != 130:
            for excerpt in report:
                print(excerpt, flush=True)
        print(line, end="", flush=True)
        print(f"::{token}::", flush=True)
    return code if 0 <= code <= 255 else 1


if __name__ == "__main__":
    raise SystemExit(main())
