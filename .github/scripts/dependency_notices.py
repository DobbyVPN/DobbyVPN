#!/usr/bin/env python3
"""Require dependency changes to carry notice updates or a reasoned exception."""
from __future__ import annotations

import argparse
import json
import os
from pathlib import Path
import re
import subprocess
import sys


ROOT = Path(__file__).resolve().parents[2]
GIT_TIMEOUT_SECONDS = 10
MANIFEST_PATTERNS = (
    re.compile(r"ui/android/(?:[^/]+/)*[^/]+\.gradle[^/]*"),
    re.compile(r"ui/android/(?:[^/]+/)*libs\.versions\.toml"),
    re.compile(r"ui/apple/(?:[^/]+/)*[^/]+\.xcodeproj/project\.pbxproj"),
    re.compile(r"ui/apple/(?:[^/]+/)*Package\.resolved"),
)
EXCEPTION_LINE = re.compile(r"[ \t]*Third-Party-Notices: unchanged \(([^\r\n]*)\)[ \t]*")


class NoticeCheckError(RuntimeError):
    """The event or Git history could not be checked safely."""


class _ArgumentParser(argparse.ArgumentParser):
    def error(self, message: str) -> None:
        raise NoticeCheckError("invalid command-line arguments; use --help for usage")


def is_dependency_manifest(path: str) -> bool:
    return path in {"core/go.mod", "global.json"} or any(
        pattern.fullmatch(path) is not None for pattern in MANIFEST_PATTERNS
    )


def is_notice_path(path: str) -> bool:
    return path == "THIRD_PARTY_NOTICES" or (
        path.startswith("LICENSES/") and len(path) > len("LICENSES/")
    )


def exception_reason(text: str) -> str | None:
    for line in text.split("\n"):
        match = EXCEPTION_LINE.fullmatch(line.removesuffix("\r"))
        if match is None:
            continue
        raw_reason = match.group(1)
        if any(
            ord(character) < 32 or 127 <= ord(character) <= 159
            or character in "\u2028\u2029"
            for character in raw_reason
        ):
            continue
        reason = raw_reason.strip()
        if reason and "<reason>" not in reason:
            return reason
    return None


def _git(repository: Path, arguments: list[str], failure: str) -> bytes:
    try:
        result = subprocess.run(
            ["git", *arguments], cwd=repository, shell=False,
            stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            timeout=GIT_TIMEOUT_SECONDS,
        )
    except subprocess.TimeoutExpired as error:
        raise NoticeCheckError("Git command timed out") from error
    except OSError as error:
        raise NoticeCheckError("could not run Git in the requested repository") from error
    if result.returncode != 0:
        raise NoticeCheckError(failure)
    return result.stdout


def _resolve_base(repository: Path, base_sha: str) -> str:
    if not base_sha.strip():
        raise NoticeCheckError("base revision is empty")
    output = _git(
        repository, ["rev-parse", "--verify", "--end-of-options", f"{base_sha}^{{commit}}"],
        "could not resolve base revision",
    )
    try:
        resolved = output.decode("ascii").strip()
    except UnicodeError as error:
        raise NoticeCheckError("could not resolve base revision") from error
    if not resolved or any(character not in "0123456789abcdef" for character in resolved):
        raise NoticeCheckError("could not resolve base revision")
    return resolved


def _changed_paths(repository: Path, resolved_base: str) -> list[str]:
    output = _git(
        repository,
        ["diff", "--no-ext-diff", "--no-textconv", "--no-renames", "--name-only", "-z",
         f"{resolved_base}...HEAD", "--"],
        "could not enumerate changed paths",
    )
    return [os.fsdecode(path) for path in output.split(b"\0") if path]


def changed_paths(repository: Path, base_sha: str) -> list[str]:
    return _changed_paths(repository, _resolve_base(repository, base_sha))


def _commit_messages(repository: Path, resolved_base: str) -> list[str]:
    output = _git(
        repository, ["rev-list", f"{resolved_base}..HEAD", "--"],
        "could not enumerate pull-request commits",
    )
    messages = []
    for commit in output.splitlines():
        try:
            identity = commit.decode("ascii")
        except UnicodeError as error:
            raise NoticeCheckError("could not enumerate pull-request commits") from error
        message = _git(
            repository, ["show", "-s", "--format=%B", identity],
            "could not read pull-request commit message",
        )
        messages.append(message.decode("utf-8", errors="replace"))
    return messages


def commit_messages(repository: Path, base_sha: str) -> list[str]:
    return _commit_messages(repository, _resolve_base(repository, base_sha))


def check_dependency_notices(repository: Path, *, base_sha: str, pr_body: str) -> list[str]:
    resolved_base = _resolve_base(repository, base_sha)
    paths = _changed_paths(repository, resolved_base)
    manifests = sorted({path for path in paths if is_dependency_manifest(path)})
    if not manifests or any(is_notice_path(path) for path in paths):
        return []
    if exception_reason(pr_body) is not None:
        return []
    if any(exception_reason(message) is not None for message in _commit_messages(repository, resolved_base)):
        return []
    return manifests


def _pr_body(event_path: Path) -> str:
    try:
        event = json.loads(event_path.read_text(encoding="utf-8"))
    except (OSError, UnicodeError, ValueError) as error:
        raise NoticeCheckError("could not read pull-request event JSON") from error
    if not isinstance(event, dict) or not isinstance(event.get("pull_request"), dict):
        raise NoticeCheckError("event must contain a pull_request object")
    body = event["pull_request"].get("body")
    if body is None:
        return ""
    if not isinstance(body, str):
        raise NoticeCheckError("pull-request body must be a string or null")
    return body


def main(argv: list[str] | None = None) -> int:
    parser = _ArgumentParser(description=__doc__)
    parser.add_argument("--base-sha", required=True)
    parser.add_argument("--event-path", type=Path, required=True)
    parser.add_argument("--repository", type=Path, default=ROOT)
    try:
        args = parser.parse_args(argv)
        body = _pr_body(args.event_path)
        manifests = check_dependency_notices(args.repository, base_sha=args.base_sha, pr_body=body)
    except NoticeCheckError as error:
        print(f"[dependency-notices] ERROR: {error}", file=sys.stderr)
        return 2
    if manifests:
        paths = ", ".join(repr(path) for path in manifests)
        print(
            "[dependency-notices] ERROR: dependency manifests changed without a notice update: "
            f"{paths}; update THIRD_PARTY_NOTICES or LICENSES/, or provide "
            "Third-Party-Notices: unchanged (<reason>) with a real reason",
            file=sys.stderr,
        )
        return 1
    print("[dependency-notices] dependency notice requirement satisfied")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
