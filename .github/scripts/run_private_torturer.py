#!/usr/bin/env python3
"""Run private checks and preserve diagnostic text with credential redaction."""
from __future__ import annotations

import argparse
import base64
import binascii
import ctypes
import html
import json
import math
import os
import plistlib
from xml.parsers.expat import ExpatError
from pathlib import Path
import re
import secrets
import signal
import subprocess
import sys
import tempfile
import stat
import threading
from contextlib import contextmanager
import time
import traceback
import tomllib
import urllib.parse


def configure_output() -> None:
    """Use UTF-8 even under isolated Python on Windows; leave StringIO alone."""
    for stream in (sys.stdout, sys.stderr):
        if hasattr(stream, "reconfigure"):
            stream.reconfigure(encoding="utf-8", errors="backslashreplace")


def print_output(text: str, *, end: str = "\n") -> None:
    # Helpers are also called directly, without going through main().
    configure_output()
    print(text, end=end, flush=True)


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
                       check=True, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=15)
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

DIAGNOSTICS_VERSION = 10
CORE_LABELS = frozenset(LABELS[:10])
CI_SECRET_NAMES = frozenset({
    "HETZNER_API_TOKEN", "HETZNER_SSH_KEY", "TORTURER_READ_KEY", "FIREBASE_TESTLAB_SA_KEY",
    "GITHUB_TOKEN", "GH_TOKEN", "GH_ENTERPRISE_TOKEN",
    "DOBBYVPN_TEMP_ANDROID_KEYSTORE_PASSWORD", "DOBBYVPN_TEMP_ANDROID_KEY_PASSWORD",
    "KEYSTORE_FILE", "KEYSTORE_PASSWORD", "KEY_PASSWORD", "CERT_P12_BASE64", "CERT_P12_PASSWORD",
    "KEYCHAIN_PASSWORD", "FDROID_REPO_KEYSTORE", "FDROID_KEYSTORE_PASSWORD", "FDROID_KEY_PASSWORD",
    "MACOS_DEVELOPER_ID_APP_P12", "MACOS_DEVELOPER_ID_INSTALLER_P12",
    "MACOS_DEVELOPER_ID_P12_PASSWORD", "APP_STORE_API_KEY",
})


def private_environment_key(key, label):
    upper = key.upper()
    if upper.startswith(("GIT_", "SSH_", "TORTURER_", "ACTIONS_")) or upper in CI_SECRET_NAMES:
        return not ((label.startswith("hetzner-") and upper in {"HETZNER_API_TOKEN", "HETZNER_SSH_KEY"})
                    or (label == "candidate" and upper == "FIREBASE_TESTLAB_SA_KEY"))
    return label in CORE_LABELS and upper.startswith("HETZNER_")


def ci_secret_values(environment):
    values = [value for key, value in environment.items() if key in CI_SECRET_NAMES and value]
    # Tools may print individual service-account fields or reformat the JSON.
    # Redact credential values as well as the original complete secret.
    try:
        account = json.loads(environment.get("FIREBASE_TESTLAB_SA_KEY", "{}"))
        if isinstance(account, dict):
            values.extend(account[key] for key in ("private_key", "private_key_id", "client_email", "client_id")
                          if isinstance(account.get(key), str) and account[key])
    except (ValueError, TypeError):
        pass  # The complete malformed value above still receives redaction.
    return values


# These are fields in the VPN profile, never patterns applied to diagnostic text.
# Description, hashes, session IDs, ExcludeIPs and probe/DNS addresses stay visible.
PROFILE_FIELDS = {
    "Outline": {"server", "password", "websockethost", "websocketpath"},
    "Mieru": {"server", "username", "password"},
    "TrustTunnel": {"hostname", "addresses", "username", "password"},
    "Xray": {"address", "id", "password", "user", "pass", "publickey", "privatekey", "shortid",
             "servername", "host", "path", "servicename", "secretkey", "token"},
}


def profile_secret_values(profile):
    values = []

    def visit(record, fields):
        if isinstance(record, dict):
            for key, value in record.items():
                if key.lower() in fields:
                    if isinstance(value, str) and not (key.lower() in {"path", "websocketpath"} and value == "/"):
                        values.append(value)
                    elif isinstance(value, list):
                        values.extend(item for item in value if isinstance(item, str))
                else:
                    visit(value, fields)
        elif isinstance(record, list):
            for item in record:
                visit(item, fields)

    for protocol, fields in PROFILE_FIELDS.items():
        for record in profile.get(protocol, []):
            if protocol == "Xray" and "outbounds" in record:
                # Only the traffic-carrying outbound is a VPN endpoint. DNS and
                # probe addresses elsewhere in the profile are diagnostic data.
                visit(record["outbounds"][:1], fields)
            elif protocol == "TrustTunnel" and "endpoint" in record:
                visit(record["endpoint"], fields)
            else:
                visit(record, fields)
    # Source URLs are present in runner receipts, not ordinary Product TOML.
    for key in ("connection_url", "subscription_url", "source_url"):
        value = profile.get(key)
        if isinstance(value, str):
            values.append(value)
            parsed = urllib.parse.urlsplit(value)
            values.extend((parsed.hostname, parsed.username, parsed.password))
    return [value for value in values if value]


def diagnostic_values(runner_temp, environment):
    values = ci_secret_values(environment)
    for path in (runner_temp / "torturer-profile.toml", runner_temp / "torturer-cli/profile"):
        if path.is_file() and not path.is_symlink():
            text = path.read_text(encoding="utf-8")
            try:
                profile = tomllib.loads(text)
            except tomllib.TOMLDecodeError:
                # Preserve actual values even if profile preparation stopped mid-file.
                profile = {}
                protocol = None
                for line in text.splitlines():
                    table = re.match(r"\[\[?([A-Za-z]+)(?:\.[^]]+)?\]\]?", line.strip())
                    if table:
                        protocol = table[1]
                    elif protocol in PROFILE_FIELDS:
                        try:
                            profile_secret = tomllib.loads(line)
                        except tomllib.TOMLDecodeError:
                            continue
                        profile.setdefault(protocol, []).append(profile_secret)
            values.extend(profile_secret_values(profile))
    url_file = runner_temp / "torturer-cli/connection-url.txt"
    if url_file.is_file() and not url_file.is_symlink():
        url = url_file.read_text(encoding="utf-8").strip()
        values.extend(profile_secret_values({"connection_url": url}))
    return values


# Mirrored in the other repository's Firebase/private artifact collector.
_DIAGNOSTIC_TEXT_SUFFIXES = frozenset({
    '.txt', '.log', '.json', '.jsonl', '.ndjson', '.xml', '.ips', '.crash',
    '.csv', '.md', '.yaml', '.yml', '.plist', '.logcat', '.out', '.err',
    '.results', '.stdout', '.stderr',
})
_DIAGNOSTIC_BLOCKED_SUFFIXES = frozenset({
    '.p12', '.pfx', '.pem', '.key', '.p8', '.mobileprovision', '.provisionprofile',
    '.cer', '.crt', '.cert', '.der', '.csr', '.jks', '.keystore', '.p7b', '.p7c',
    '.p7s', '.ppk', '.asc', '.gpg', '.pgp', '.kdbx',
    '.apk', '.aab', '.ipa', '.zip', '.tar', '.gz', '.bz2', '.xz', '.7z', '.rar',
    '.dmg', '.pkg', '.exe', '.dll', '.so', '.dylib', '.a', '.o', '.class', '.jar',
    '.aar', '.bin', '.dat', '.png', '.jpg', '.jpeg', '.gif', '.webp', '.heic',
    '.pdf', '.mp4', '.mov', '.avi', '.webm', '.mp3', '.wav', '.pcap', '.pcapng',
    '.etl', '.trace', '.xcresult', '.xcactivitylog', '.profdata', '.profraw', '.sqlite', '.db',
    '.pkcs12', '.pkcs8', '.pub', '.bmp', '.ico', '.tif', '.tiff', '.svg', '.avif',
    '.mkv', '.m4v', '.m4a', '.flac', '.ogg', '.aac', '.aiff', '.caf', '.tgz',
    '.zst', '.lz4', '.wasm', '.dmp', '.core',
})


def diagnostic_exclusion(path) -> str | None:
    """Admit named text formats only; a trailing .log cannot hide a credential."""
    name = path.name.casefold().lstrip('.')
    # Desktop state backups are private during installation and may be owned
    # by root. Never open them, even on a runner which could read them.
    stores = ("source-store.json", "accepted-store.json", "activation-store.json")
    if any(name == prefix + store or name.startswith(prefix + store + ".")
           for prefix in ("", "system-") for store in stores):
        return "private desktop state; excluded from diagnostics"
    protected = ('profile', 'torturer-profile', 'connection-url', 'accepted-configuration',
                 'account', 'application_default_credentials', 'firebase-test-lab-key')
    if any(name == stem or any(name.startswith(stem + boundary) for boundary in '-_.') for stem in protected):
        return 'protected credential filename; excluded from diagnostics'
    # Prefixing also exposes the suffix of dotfiles such as .key.log or .pem.
    suffixes = [suffix.casefold() for suffix in Path('artifact' + path.name).suffixes]
    blocked = sorted(set(suffixes) & _DIAGNOSTIC_BLOCKED_SUFFIXES)
    if blocked:
        return 'credential/binary suffix ' + ', '.join(blocked) + '; excluded from diagnostics'
    if path.name.casefold() in {'logcat', 'stdout', 'stderr'} or re.fullmatch(r'\d{4}_logcat', path.name, re.I):
        return None
    if suffixes and (suffixes[-1] == '.previous' or suffixes[-1][1:].isdigit()):
        suffixes.pop()  # A single explicit log rotation generation.
    if not suffixes or suffixes[-1] not in _DIAGNOSTIC_TEXT_SUFFIXES:
        return 'unrecognized diagnostic text format; excluded from diagnostics'
    return None


_PLAIN_ASCII_RUN = re.compile(rb'[\x09\x0a\x0d\x20-\x7e]{4,}')
_UTF16_LE_RUN = re.compile(rb'(?:\xff\xfe)?(?:[\x09\x0a\x0d\x20-\x7e]\x00){4,}(?:[\x09\x0a\x0d\x20-\xff]\x00)*')
_UTF16_BE_RUN = re.compile(rb'(?:\xfe\xff)?(?:\x00[\x09\x0a\x0d\x20-\x7e]){4,}(?:\x00[\x09\x0a\x0d\x20-\xff])*')


def _is_valid_or_truncated_json(text: str) -> bool:
    """Admit valid JSON or a genuinely EOF-truncated JSON object/array."""
    try:
        json.loads(text)
        return True
    except ValueError:
        pass
    stripped = text.lstrip()
    if not stripped or stripped[0] not in '{[':
        return False
    try:
        json.JSONDecoder().raw_decode(stripped)
        return False
    except json.JSONDecodeError as error:
        if error.msg.startswith('Unterminated string'):
            return not any(ord(ch) < 32 for ch in stripped[error.pos:])
        if error.msg.startswith('Expecting'):
            tail = stripped[error.pos:]
            return (not tail or error.pos >= len(stripped) - 1 or tail == '-'
                    or any(lit.startswith(tail) for lit in ('true', 'false', 'null')))
        return False


def decode_diagnostic_text(path, payload: bytes) -> str | None:
    """Decode admitted UTF-8/UTF-16 diagnostic text; return None for binary payloads."""
    magic = (
        b'bplist', b'\x89PNG', b'PK\x03\x04', b'PK\x05\x06', b'PK\x07\x08',
        b'\x7fELF', b'\xfe\xed\xfa\xce', b'\xce\xfa\xed\xfe',
        b'\xfe\xed\xfa\xcf', b'\xcf\xfa\xed\xfe', b'\xca\xfe\xba\xbe',
        b'\xbe\xba\xfe\xca', b'\xca\xfe\xba\xbf', b'\xbf\xba\xfe\xca',
        b'\x30\x80', b'\x30\x81', b'\x30\x82', b'\x30\x83', b'\x30\x84',
        b'\x0a\x0d\x0d\x0a', b'%PDF-', b'\x1f\x8b',
    )
    beginning = payload.removeprefix(b'\xef\xbb\xbf').lstrip(b' \t\r\n')
    if payload.startswith(magic) or beginning.startswith(magic):
        return None
    if payload.startswith((b'\xff\xfe\x00\x00', b'\x00\x00\xfe\xff')):
        return None
    try:
        if payload.startswith((b'\xff\xfe', b'\xfe\xff')):
            text = payload.decode('utf-16', errors='replace')
        elif b'\x00' not in payload:
            text = payload.decode('utf-8-sig', errors='replace')
        else:
            decoded_utf16 = None
            if (not _PLAIN_ASCII_RUN.search(payload)
                    and len(payload) >= 4 and len(payload) % 2 == 0):
                pairs = len(payload) // 2
                even_nuls = payload[0::2].count(0)
                odd_nuls = payload[1::2].count(0)
                if odd_nuls * 10 >= pairs * 4 and even_nuls * 10 <= pairs:
                    decoded_utf16 = payload.decode('utf-16-le', errors='replace')
                elif even_nuls * 10 >= pairs * 4 and odd_nuls * 10 <= pairs:
                    decoded_utf16 = payload.decode('utf-16-be', errors='replace')
            if decoded_utf16 is not None:
                text = decoded_utf16
            else:
                # Decode UTF-16 runs forwarded inline into UTF-8 logs (e.g. msiexec stderr),
                # while still rejecting ordinary binary files with embedded NUL bytes.
                mixed = _UTF16_LE_RUN.sub(
                    lambda m: m[0].removeprefix(b'\xff\xfe').decode('utf-16-le', errors='replace').encode('utf-8'),
                    payload,
                )
                mixed = _UTF16_BE_RUN.sub(
                    lambda m: m[0].removeprefix(b'\xfe\xff').decode('utf-16-be', errors='replace').encode('utf-8'),
                    mixed,
                )
                if b'\x00' in mixed:
                    return None
                text = mixed.decode('utf-8-sig', errors='replace')
        if '\x00' in text:
            return None
        # Preserve normal whitespace, terminal backspace, and ANSI log colors.
        controls = sum((ord(char) < 32 or 127 <= ord(char) <= 159) and
                       char not in '\t\n\r\f\b\x1b' for char in text)
        if controls * 100 > len(text):  # More than 1% non-text controls.
            return None
        if text and text.count('\ufffd') * 10 > len(text):  # More than 10% undecodable bytes.
            return None
        suffixes = {suffix.casefold() for suffix in Path('artifact' + path.name).suffixes}
        if '.json' in suffixes:
            if not _is_valid_or_truncated_json(text):
                return None
        if '.ndjson' in suffixes:
            lines = [line for line in text.splitlines() if line.strip()]
            for line in lines[:-1]:
                json.loads(line)
            if lines and not _is_valid_or_truncated_json(lines[-1]):
                return None
        if '.plist' in suffixes:
            if not text.lstrip().startswith(('<?xml', '<plist')):
                return None
            plistlib.loads(text.encode('utf-8'))
        return text
    except (UnicodeError, ValueError, plistlib.InvalidFileException, ExpatError):
        return None


def diagnostic_text_payload(path, payload: bytes) -> bool:
    """Admit decodable UTF-8/UTF-16 diagnostic text only, regardless of extension."""
    return decode_diagnostic_text(path, payload) is not None


_AUTH_FIELD = (
    r'(?:access_?token|refresh_?token|id_?token|auth_?token|bearer_?token|oauth2?_?token|'
    r'oauth_?(?:signature|verifier)|client_?(?:secret|assertion)|private_?key|api_?key|'
    r'consumer_?secret|authorization_?code)'
)
_AUTH_ASSIGNMENT = re.compile(
    rf'''(?ix)\b{_AUTH_FIELD}\b(?P<key_quote>\\*["'])?\s*[:=]\s*'''
)


def _redact_json_keys(text: str) -> str:
    """Decode escaped keys in valid JSON, preserving unrelated source text."""
    if '\\u' not in text:
        return text  # Ordinary keys are handled by the existing field scanner.
    if text.startswith('\ufeff'):
        return '\ufeff' + _redact_json_keys(text[1:])
    try:
        json.loads(text)
    except ValueError:
        lines = text.splitlines(keepends=True)
        return ''.join(_redact_json_keys(line) for line in lines) if len(lines) > 1 else text
    edits, covered_to = [], 0
    decoder = json.JSONDecoder()
    for token in re.finditer(r'"(?:\\.|[^"\\])*"', text):
        if token.start() < covered_to:
            continue
        value = json.loads(token[0])
        after = token.end()
        while after < len(text) and text[after].isspace():
            after += 1
        if after < len(text) and text[after] == ':':
            if re.fullmatch(_AUTH_FIELD, value, re.I):
                start = after + 1
                while text[start].isspace():
                    start += 1
                _, end = decoder.raw_decode(text, start)
                edits.append((start, end, '"[redacted]"'))
                covered_to = end
        elif value.lstrip().startswith(('{', '[', '"')):
            nested = _redact_json_keys(value)
            if nested != value:
                edits.append((token.start(), token.end(), json.dumps(nested)))
    for start, end, replacement in reversed(edits):
        text = text[:start] + replacement + text[end:]
    return text


def _redact_auth_fields(text: str) -> str:
    """Scan complete values; escaped characters must not leave a secret suffix."""
    edits = []
    covered_to = 0
    for match in _AUTH_ASSIGNMENT.finditer(text):
        if match.start() < covered_to or match.end() == len(text):
            continue
        start = match.end()
        if text.startswith('[redacted]', start):
            continue  # Firebase and the uploader may sanitize the same text.
        quote_at = start
        while quote_at < len(text) and text[quote_at] == '\\':
            quote_at += 1
        replacement = '[redacted]'
        if quote_at < len(text) and text[quote_at] in {'"', "'"}:
            quote = text[quote_at]
            # At JSON nesting depth d a delimiter has 2**d - 1 backslashes.
            # A value's escaped quote has the opposite parity at that depth.
            escapes = quote_at - start
            start = quote_at + 1
            end = len(text)  # A truncated quoted secret is redacted to EOF.
            for index in range(start, len(text)):
                if text[index] != quote:
                    continue
                preceding = index
                while preceding > start and text[preceding - 1] == '\\':
                    preceding -= 1
                if (index - preceding) % (2 * (escapes + 1)) == escapes:
                    end = index - escapes
                    break
        elif text[start] in '{[':
            try:
                _, end = json.JSONDecoder().raw_decode(text, start)
            except ValueError:
                end = len(text)
            replacement = '"[redacted]"'
        else:
            header = re.match(r'(?i)(?:Bearer|Basic|OAuth)(?:\s|\\[nrt]|\\u00(?:09|0a|0d|20))+(?:\[redacted\]|(?:[A-Za-z0-9._~+/-]|\\/)+=*)', text[start:])
            end = start + header.end() if header else start
            while end < len(text):
                if text[end] == '\\' and end + 1 < len(text):
                    end += 2
                elif text[end].isspace() or text[end] in '\'"<>,;&}]':
                    break
                else:
                    end += 1
            if end == start:
                continue
            if match['key_quote']:
                try:
                    json.loads(text[start:end])
                    replacement = '"[redacted]"'
                except ValueError:
                    pass
        edits.append((start, end, replacement))
        covered_to = end
    output, cursor = [], 0
    for start, end, replacement in edits:
        output.extend((text[cursor:start], replacement))
        cursor = end
    output.append(text[cursor:])
    text = ''.join(output)
    # Tokenize XML so CDATA/comments and nested tags cannot end a field early.
    spans, active = [], None
    plist_key_start, plist_key = None, None
    tags = re.finditer(
        r'''(?s)<!\[CDATA\[.*?\]\]>|<!--.*?-->|<(?P<closing>/)?(?P<tag>[\w:.-]+)
            (?=[\s/>])(?:[^<>"']|"[^"]*"|'[^']*')*>''', text, flags=re.X)
    for tag in tags:
        name = tag['tag']
        if name is None:
            continue
        name = name.casefold()
        closing, self_closing = bool(tag['closing']), tag[0].endswith('/>')
        if active is not None:
            owner, start, depth = active
            if name == owner:
                depth += -1 if closing else (0 if self_closing else 1)
                active = (owner, start, depth)
                if depth == 0:
                    spans.append((start, tag.start()))
                    active = None
        elif not closing and not self_closing:
            sensitive = re.fullmatch(_AUTH_FIELD, name.split(':')[-1], re.I)
            if name == 'string' and plist_key is not None:
                key, key_end = plist_key
                sensitive = sensitive or (not text[key_end:tag.start()].strip() and
                                           re.fullmatch(_AUTH_FIELD, key, re.I))
            if sensitive:
                active = (name, tag.end(), 1)
        if name == 'key':
            if not closing:
                plist_key_start = tag.end()
            elif plist_key_start is not None:
                plist_key = (html.unescape(text[plist_key_start:tag.start()]).strip(), tag.end())
                plist_key_start = None
    if active is not None:
        spans.append((active[1], len(text)))
    output, cursor = [], 0
    for start, end in spans:
        output.extend((text[cursor:start], '[redacted]'))
        cursor = end
    output.append(text[cursor:])
    return ''.join(output)


def _redact_jwt(match) -> str:
    def decode(segment):
        raw = segment.encode('ascii')
        return base64.b64decode(raw + b'=' * (-len(raw) % 4), altchars=b'-_', validate=True)

    try:
        header = decode(match[1])
        if not header.lstrip().startswith(b'{'):
            return match[0]
        header = json.loads(header)
        if not isinstance(header, dict) or not ({'alg', 'typ'} & header.keys()):
            return match[0]
        decode(match[2])
        decode(match[3])
    except (ValueError, UnicodeError, binascii.Error):
        return match[0]
    return '[redacted]'


def redact_auth_secrets(text: str) -> str:
    """Redact structured secret fields, auth schemes, JWTs, and PEM material."""
    text = re.sub(r'-----BEGIN ([A-Z0-9 ]+)-----.*?(?:-----END \1-----|\Z)',
                  '[redacted]', text, flags=re.S)
    text = re.sub(r'(?i)\b((?:Bearer|Basic)(?:\s|\\[nrt]|\\u00(?:09|0a|0d|20))+)((?:[A-Za-z0-9._~+/-]|\\/)+=*)',
                  lambda match: match[1] + '[redacted]', text)
    text = _redact_json_keys(text)
    text = _redact_auth_fields(text)
    text = re.sub(r'(?i)\b(OAuth(?:\s|\\[nrt]|\\u00(?:09|0a|0d|20))+)((?:[A-Za-z0-9._~+/-]|\\/)+=*)',
                  lambda match: match[1] + '[redacted]', text)
    text = re.sub(r'(?<![A-Za-z0-9_-])([A-Za-z0-9_-]+)\.([A-Za-z0-9_-]+)\.([A-Za-z0-9_-]*)(?![A-Za-z0-9_-])',
                  _redact_jwt, text)
    return re.sub(r'\bya29\.[A-Za-z0-9._~-]+', '[redacted]', text)

def redact_text(text, values):
    """Redact known profile/CI values and generic authentication material."""
    forms = set()
    for value in values:
        if not value:
            continue
        variants = {value, value.replace("\\n", "\n").replace("\r\n", "\n")}
        # PEM bodies can be printed one line at a time by API/SSH tools.
        # Extract only lines inside the PEM, including when it is embedded in
        # service-account JSON. Treating every JSON line as key material also
        # redacts lone braces and destroys unrelated diagnostic JSON/logcat.
        for variant in tuple(variants):
            for pem in re.finditer(r"-----BEGIN ([A-Z0-9 ]*PRIVATE KEY)-----\n(.*?)\n-----END \1-----", variant, re.S):
                variants.update(line for line in pem[2].splitlines() if line)
        for variant in variants:
            forms.update((variant, json.dumps(variant, ensure_ascii=False)[1:-1],
                          urllib.parse.quote(variant, safe=""), base64.b64encode(variant.encode()).decode()))
    present = [value for value in sorted(forms, key=len, reverse=True) if value in text]
    if not present:
        return redact_auth_secrets(text)
    # Short credentials and exact IPs must not erase parts of unrelated identifiers.
    pattern = re.compile(r"(?<![\w])(?:" + "|".join(re.escape(value) for value in present) + r")(?![\w])")
    return redact_auth_secrets(pattern.sub("[redacted]", text))


def collect_diagnostics(runner_temp: Path, destination: Path, environment) -> None:
    """Collect evidence roots, pruning private checkouts before scratch removal."""
    destination.mkdir(parents=True, exist_ok=True)
    values = ci_secret_values(environment)
    (destination / "run.json").write_text(redact_text(json.dumps({
        "event": environment.get("GITHUB_EVENT_NAME"), "product_sha": environment.get("GITHUB_SHA"),
        "run_id": environment.get("GITHUB_RUN_ID"), "attempt": environment.get("GITHUB_RUN_ATTEMPT"),
    }, indent=2), values) + "\n", encoding="utf-8")
    errors = []
    try:
        values = diagnostic_values(runner_temp, environment)
    except Exception:
        errors.append(traceback.format_exc())
    paths = [runner_temp / "emulator-boot.log"]

    def evidence_directory(path):
        name = path.name.casefold()
        return (not path.is_symlink() and name not in {
            "tests", "source", "torturer", "cli-diagnostics", "core-diagnostics",
            "torturer-go-cache", "torturer-tool-cache", "pinned-tool-archives",
            "hosted-tools", "screenshot-python", ".local-tools", ".gradle", "__pycache__",
            "private", "gcloud",
        } and not name.startswith("torturer-product-source-"))

    def walk_error(error):
        raise error

    # Every evidence root uses the same text-only filename admission policy.
    roots = []
    excluded: dict[str, str] = {}

    def record_exclusion(file_path: Path, reason: str) -> None:
        try:
            rel = file_path.relative_to(runner_temp).as_posix()
        except ValueError:
            rel = file_path.name
        excluded.setdefault(rel, reason)

    try:
        for root in runner_temp.iterdir():
            if root == destination or not root.name.startswith(("torturer-", "dobbyvpn-")):
                continue
            # These are dependency caches, not evidence. Never enumerate them.
            if root.name in {"torturer-go-cache", "torturer-tool-cache"}:
                continue
            if root.is_symlink():
                record_exclusion(root, "symlink; excluded from diagnostics")
            elif root.is_dir():
                roots.append(root)
            else:
                reason = diagnostic_exclusion(root)
                if reason is None:
                    paths.append(root)
                else:
                    record_exclusion(root, reason)
    except Exception:
        errors.append(traceback.format_exc())
    for root in roots:
        try:
            if not root.is_dir() or not evidence_directory(root):
                continue
            for directory, subdirs, files in os.walk(root, topdown=True, onerror=walk_error):
                # Prune before descent: an interrupted check may leave a full
                # staged product tree at any depth inside a scratch directory.
                subdirs[:] = [name for name in subdirs if evidence_directory(Path(directory) / name)]
                for name in files:
                    candidate = Path(directory) / name
                    if any(parent.is_symlink() for parent in (candidate, *candidate.parents)):
                        record_exclusion(candidate, "symlink; excluded from diagnostics")
                        continue
                    reason = diagnostic_exclusion(candidate)
                    if reason is None:
                        paths.append(candidate)
                    else:
                        record_exclusion(candidate, reason)
        except Exception:
            errors.append(traceback.format_exc())
    for path in sorted(set(paths)):
        try:
            if any(parent.is_symlink() for parent in (path, *path.parents)):
                record_exclusion(path, "symlink; excluded from diagnostics")
                continue
            if not path.is_file():
                continue
            reason = diagnostic_exclusion(path)
            if reason is not None:
                record_exclusion(path, reason)
                continue
            payload = path.read_bytes()
            text = decode_diagnostic_text(path, payload)
            if text is None:
                record_exclusion(path, "binary or invalid diagnostic text payload")
                continue
            payload = redact_text(text, values).encode("utf-8", errors="strict")
            target = destination / path.relative_to(runner_temp)
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(payload)
        except Exception:
            errors.append(traceback.format_exc())
    if excluded:
        report = [{"path": key, "reason": excluded[key]} for key in sorted(excluded)]
        (destination / "excluded-diagnostics.json").write_text(
            redact_text(json.dumps({"excluded": report}, indent=2), values) + "\n",
            encoding="utf-8",
        )
    if errors:
        details = redact_text("\n".join(errors), values)
        (destination / "collector-errors.log").write_text(details, encoding="utf-8")
        print_output(details)
        raise RuntimeError("diagnostic collection failed; see collector-errors.log")


def verify_checkout(product: Path, torturer: Path, environment: dict[str, str]) -> None:
    head = subprocess.check_output(["git", "-C", str(torturer), "rev-parse", "HEAD"], timeout=15).decode().strip()
    ref = "refs/heads/main"
    branch = None
    if environment.get("GITHUB_EVENT_NAME") == "pull_request":
        branch = environment.get("GITHUB_HEAD_REF")
    elif environment.get("GITHUB_EVENT_NAME") == "workflow_dispatch":
        product_ref = environment.get("GITHUB_REF", "")
        if product_ref.startswith("refs/heads/"):
            branch = product_ref.removeprefix("refs/heads/")
    if branch:
        candidate = "refs/heads/" + branch
        found = subprocess.run(["git", "-C", str(torturer), "show-ref", "--verify", "--quiet",
                                candidate.replace("refs/heads/", "refs/remotes/origin/", 1)], timeout=15)
        if found.returncode == 0:
            ref = candidate
        elif found.returncode != 1:
            raise ValueError("could not resolve Torturer branch")
    expected = subprocess.check_output(["git", "-C", str(torturer), "rev-parse",
                                       ref.replace("refs/heads/", "refs/remotes/origin/", 1)], timeout=15).decode().strip()
    if head != expected:
        raise ValueError("Torturer checkout does not match resolved branch")
    print_output(f"[torturer] resolved ref: {ref}; commit: {head}")
    # Checkout uses persist-credentials:false. Also clear any local credential
    # configuration left by an interrupted checkout before running either tree.
    for root in (product, torturer):
        keys = subprocess.run(["git", "-C", str(root), "config", "--local", "--name-only",
                               "--get-regexp", r"(extraheader|sshcommand|credential\..*)$"],
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=15, check=False)
        if keys.returncode not in (0, 1):
            raise ValueError("could not inspect checkout credentials: " + keys.stderr.decode("utf-8", errors="replace"))
        for key in keys.stdout.decode().splitlines():
            subprocess.run(["git", "-C", str(root), "config", "--local", "--unset-all", key],
                           stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=15, check=True)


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


# Only these package names and Go actions may enter live CI. Go -json
# also emits arbitrary compiler paths, test names and captured output.
_NATIVE_PACKAGES = frozenset({
    "core/dnscache", "core/diagnostics", "core/log", "core/cmd/dobbyvpn",
    "core/clientserver/controlplane", "core/clientserver/controljson",
    "core/clientserver/executor", "core/routing", "core/sessionapi",
    "core/sessionapi/mobilebinding", "core/sessionapi/runtime/internal",
    "core/tunnel/platform_engine", "core/probe", "core/sessionapi/runtime",
    "core/tunnel/protected_dialer", "core/trusttunnel", "core/xray", "core/xray/internal",
})


def progress_stage(raw: bytes) -> str | None:
    # Private output may contain arbitrary text and workflow commands. Never
    # echo a line, test name, exception or caller-supplied path into live CI.
    if raw.startswith(b"[source-checks] "):
        if b"^TestWindowsUnderlyingDNSWithNetworkGuard$" in raw:
            return "windows-dns-fixture"
        return "source-check"
    try:
        event = json.loads(raw.decode("ascii"))
    except (ValueError, RecursionError):
        return None
    if not isinstance(event, dict):
        return None
    package = allowed_token(event.get("Package"), _NATIVE_PACKAGES)
    if package:
        action = allowed_token(event.get("Action"), {"start", "run", "pass", "fail", "skip"})
        if action:
            return f"go {package} {action}"
        return None
    if event.get("Action") in ("build-output", "build-fail"):
        return "go-build"
    if event.get("kind") == "dobbyvpn.local_vm.progress":
        return allowed_token(event.get("command_label"), FAILURE_STAGES)
    if event.get("kind") != "dobbyvpn.functional.progress":
        return None
    tokens = (allowed_token(event.get("protocol"), FAILURE_PROTOCOLS),
              allowed_token(event.get("scenario"), FAILURE_SCENARIOS |
                            {"functional.profile-switch", "functional.network-transition"}),
              allowed_token(event.get("operation_id"), FAILURE_SUBSTEPS))
    return " ".join(filter(None, tokens)) or None


def last_stage(reader):
    # A separate reader leaves the child's file offset untouched. Ignore
    # incomplete records on either edge of a bounded window.
    size = os.fstat(reader.fileno()).st_size
    offset = max(0, size - 131072)
    reader.seek(offset)
    lines = reader.read(131072).split(b"\n")
    for raw in reversed(lines[int(offset != 0):-1]):
        if len(raw) <= 16384 and (stage := progress_stage(raw)):
            return stage, size
    return None, size


def linux_functional_progress(root):
    # The CLI copies functional stdout into raw.log only when its child exits.
    # No symlink traversal, FIFO waits or arbitrary filenames in this reader.
    directory = os.O_DIRECTORY | os.O_NOFOLLOW | os.O_RDONLY
    fd = os.open(root, directory)
    try:
        for part in ("torturer-cli", "logs"):
            child = os.open(part, directory, dir_fd=fd)
            os.close(fd)
            fd = child
        file_fd = os.open("functional.stdout.log", os.O_NOFOLLOW | os.O_NONBLOCK | os.O_RDONLY,
                          dir_fd=fd)
        with os.fdopen(file_fd, "rb") as stream:
            if not stat.S_ISREG(os.fstat(stream.fileno()).st_mode):
                raise ValueError("invalid progress file")
            return last_stage(stream)
    finally:
        os.close(fd)


def report_progress(reader, label, started, stop, root=None):
    stage = "starting"
    while not stop.wait(30):
        try:
            new, size = last_stage(reader)
            if label == "cli" and root is not None and sys.platform == "linux":
                try:
                    new, size = linux_functional_progress(root)
                except (OSError, ValueError):
                    pass
            stage = new or stage
            elapsed = int(time.monotonic() - started)
            print_output(f"[progress] {label} elapsed_s={elapsed} log_bytes={size} stage={stage}")
        except (OSError, ValueError):
            return


@contextmanager
def live_progress(path, label, started):
    if label not in {"cli", "go-native-runtime", "windows-mutations"}:
        yield
        return
    try:
        reader = path.open("rb")
    except OSError:
        yield
        return
    with reader:
        stop = threading.Event()
        worker = threading.Thread(target=report_progress, args=(reader, label, started, stop, path.parent.parent), daemon=True)
        worker.start()
        try:
            yield
        finally:
            stop.set()
            worker.join()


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
    configure_output()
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
    print_output(f"::stop-commands::{token}")
    values = ci_secret_values(os.environ)
    log_dir = None
    scenario = stage = None
    details = {}
    previous = {}
    def interrupted(signum, _frame):
        raise InterruptedError(signum)
    try:
        for sig in (signal.SIGINT, signal.SIGTERM):
            previous[sig] = signal.signal(sig, interrupted)
        product, torturer = args.product_root.resolve(), args.torturer_root.resolve()
        reason = "PRIVATE_STORAGE"
        runner_temp = Path(os.environ["RUNNER_TEMP"]).resolve(strict=True)
        if any(runner_temp.is_relative_to(root) for root in (product, torturer)):
            raise ValueError("runner diagnostics must be outside the checkouts")
        log_dir = Path(tempfile.mkdtemp(prefix=f"torturer-logs-{args.label}-", dir=runner_temp))
        restrict(log_dir)
        verify_checkout(product, torturer, dict(os.environ))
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
        log_path = log_dir / "raw.log"
        descriptor = os.open(log_path, os.O_RDWR | os.O_CREAT | os.O_EXCL, 0o600)
        with os.fdopen(descriptor, "w+b") as log:
            restrict(log_dir / "raw.log")
            reason = "COMMAND_START"
            try:
                with live_progress(log_path, args.label, started):
                    remaining = deadline - time.monotonic()
                    if remaining <= 0:
                        raise subprocess.TimeoutExpired(command, 0)
                    code = execute(command, torturer, environment, log, remaining)
                if code:
                    details = failure_details(log)
                    reason = details.get("failure_code") or failure_reason(log)
            except (KeyboardInterrupt, InterruptedError):
                raise
            except BaseException:
                log.write(traceback.format_exc().encode("utf-8"))
                raise
            finally:
                if code:
                    if args.label == "go-native-runtime":
                        last, size = last_stage(log)
                        print_output(f"[progress] go-native-runtime exited log_bytes={size} stage={last or 'unknown'}")
                    scenario, stage = failure_context(log)
                if code and code != 130:
                    log.seek(0)
                    values = diagnostic_values(runner_temp, os.environ)
                    print_output(redact_text(log.read().decode("utf-8", errors="replace"), values), end="")
    except (KeyboardInterrupt, InterruptedError):
        code = 130
        reason = "COMMAND_CANCELLED"
    except BaseException as error:
        code = 124 if isinstance(error, subprocess.TimeoutExpired) else 2
        if code == 124:
            reason = "COMMAND_TIMEOUT"
        detail = traceback.format_exc()
        if isinstance(error, subprocess.CalledProcessError):
            detail += (error.output or b"").decode("utf-8", errors="replace")
        print_output(redact_text(detail, values))
        if log_dir is not None:
            (log_dir / "launcher-error.log").write_text(detail, encoding="utf-8")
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
        print_output(line, end="")
        print_output(f"::{token}::")
    return code if 0 <= code <= 255 else 1


if __name__ == "__main__":
    raise SystemExit(main())
