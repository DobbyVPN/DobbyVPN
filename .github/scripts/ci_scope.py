"""Select proven light, affected-platform union, or full CI from PR files."""

from __future__ import annotations

import argparse
from collections.abc import Callable, Iterable
from dataclasses import dataclass
import json
from pathlib import PurePosixPath
import re
import sys
from urllib.parse import urlencode
from urllib.request import Request, urlopen


TORTURER_CORE_SCOPE_VERSION = 6

PAGE_SIZE = 100
MAX_PULL_REQUEST_FILES = 3000
API_TIMEOUT_SECONDS = 15
MARKDOWN_SUFFIXES = {".md", ".markdown"}
ANDROID_GRADLE_PROPERTIES = "ui/android/gradle.properties"
VERSION_PATHS = {"VERSION", ANDROID_GRADLE_PROPERTIES}
CONTROL_RE = re.compile(r"[\x00-\x09\x0b-\x1f\x7f-\x9f\u2028\u2029]")

ALL_PLATFORMS = ("android", "apple", "linux", "windows")
PLATFORM_PREFIXES = (
    ("android", ("ui/android/",)),
    ("apple", ("ui/apple/",)),
    ("linux", ("ui/linux/",)),
    ("windows", ("ui/windows/",)),
)
# Cross-language control-plane wire files compiled by Go contract tests on Linux.
SHARED_WINDOWS_CONTRACT_FILES = frozenset({
    "ui/windows/DobbyVPN.Windows/DesktopControlDiagnostics.cs",
    "ui/windows/DobbyVPN.Windows/SessionProtocol.cs",
    "ui/windows/DobbyVPN.Windows/Snapshot.cs",
})


@dataclass(frozen=True)
class ScopeSelection:
    scope: str
    reason: str
    platforms: tuple[str, ...]

    @property
    def run_shared(self) -> bool:
        return self.scope == "full"

    def includes(self, platform: str) -> bool:
        return self.scope == "full" or platform in self.platforms

    def github_outputs(self) -> dict[str, str]:
        return {
            "scope": self.scope,
            "reason": self.reason,
            "platforms": ",".join(self.platforms),
            "run_shared": str(self.run_shared).lower(),
            "run_android": str(self.includes("android")).lower(),
            "run_apple": str(self.includes("apple")).lower(),
            "run_linux": str(self.includes("linux")).lower(),
            "run_windows": str(self.includes("windows")).lower(),
        }


class ScopeDetectionError(RuntimeError):
    """The pull-request file list could not be proven complete."""


def full_scope(reason: str) -> ScopeSelection:
    return ScopeSelection("full", reason, ALL_PLATFORMS)


def format_step_summary(selection: ScopeSelection, *, workflow_label: str = "CI") -> str:
    platforms_text = ", ".join(selection.platforms) if selection.platforms else "none"
    return (
        f"### {workflow_label} scope selection\n\n"
        f"- **Scope:** `{selection.scope}`\n"
        f"- **Selected platforms:** `{platforms_text}`\n"
        f"- **Reason:** `{selection.reason}`\n"
    )


def _validate_request(repository: str, pull_request: int, token: str) -> None:
    parts = repository.split("/")
    if len(parts) != 2 or not all(parts) or any(".." in part for part in parts):
        raise ScopeDetectionError("repository name is invalid")
    if pull_request < 1 or not token:
        raise ScopeDetectionError("pull request number or token is missing")


def _api_json(
    url: str,
    token: str,
    description: str,
    *,
    opener: Callable | None = None,
) -> object:
    request = Request(
        url,
        headers={
            "Accept": "application/vnd.github+json",
            "Authorization": f"Bearer {token}",
            "User-Agent": "DobbyVPN-CI-scope",
            "X-GitHub-Api-Version": "2022-11-28",
        },
    )
    try:
        with (opener or urlopen)(request, timeout=API_TIMEOUT_SECONDS) as response:
            return json.loads(response.read())
    except Exception as error:
        raise ScopeDetectionError(f"could not read {description}: {error}") from error


def _pull_request_metadata(
    repository: str,
    pull_request: int,
    token: str,
    *,
    opener: Callable | None = None,
) -> tuple[str, str, int]:
    _validate_request(repository, pull_request, token)
    url = f"https://api.github.com/repos/{repository}/pulls/{pull_request}"
    payload = _api_json(url, token, "pull request metadata", opener=opener)
    if not isinstance(payload, dict):
        raise ScopeDetectionError("pull request metadata is missing")
    try:
        head_sha = payload["head"]["sha"]
        base_sha = payload["base"]["sha"]
        changed_files = payload["changed_files"]
    except (KeyError, TypeError) as error:
        raise ScopeDetectionError("pull request metadata is incomplete") from error
    if (
        not isinstance(head_sha, str)
        or not head_sha
        or not isinstance(base_sha, str)
        or not base_sha
        or not isinstance(changed_files, int)
        or isinstance(changed_files, bool)
        or changed_files < 0
    ):
        raise ScopeDetectionError("pull request metadata has invalid identities or count")
    return head_sha, base_sha, changed_files


def _pull_request_file_page(
    repository: str,
    pull_request: int,
    page_number: int,
    token: str,
    *,
    opener: Callable | None = None,
) -> list[dict[str, object]]:
    _validate_request(repository, pull_request, token)

    query = urlencode({"per_page": PAGE_SIZE, "page": page_number})
    url = (
        f"https://api.github.com/repos/{repository}/pulls/"
        f"{pull_request}/files?{query}"
    )
    payload = _api_json(
        url,
        token,
        f"pull request file-list page {page_number}",
        opener=opener,
    )

    if not isinstance(payload, list) or len(payload) > PAGE_SIZE:
        raise ScopeDetectionError(
            f"pull request file-list page {page_number} has an invalid shape"
        )
    for item in payload:
        if not isinstance(item, dict) or not isinstance(item.get("filename"), str):
            raise ScopeDetectionError(
                f"pull request file-list page {page_number} has an invalid file entry"
            )
        previous = item.get("previous_filename")
        if previous is not None and not isinstance(previous, str):
            raise ScopeDetectionError(
                f"pull request file-list page {page_number} has an invalid rename entry"
            )
    return payload


def pull_request_files(
    repository: str,
    pull_request: int,
    token: str,
    *,
    expected_head_sha: str,
    expected_base_sha: str,
    expected_changed_files: int,
    opener: Callable | None = None,
) -> list[dict[str, object]]:
    """Read a complete file list pinned to the pull-request event identities."""
    if (
        not expected_head_sha
        or not expected_base_sha
        or not isinstance(expected_changed_files, int)
        or isinstance(expected_changed_files, bool)
        or expected_changed_files < 0
    ):
        raise ScopeDetectionError("pull request event identities or file count are missing")
    before = _pull_request_metadata(
        repository, pull_request, token, opener=opener
    )
    expected = (expected_head_sha, expected_base_sha, expected_changed_files)
    if before != expected:
        raise ScopeDetectionError("pull request has advanced beyond the workflow event")

    files: list[dict[str, object]] = []
    page_number = 1
    while True:
        page = _pull_request_file_page(
            repository, pull_request, page_number, token, opener=opener
        )
        files.extend(page)
        if len(files) >= MAX_PULL_REQUEST_FILES:
            raise ScopeDetectionError(
                "pull request file list reached GitHub's 3000-file response cap"
            )
        if len(page) < PAGE_SIZE:
            break
        page_number += 1

    after = _pull_request_metadata(
        repository, pull_request, token, opener=opener
    )
    if after != before or after != expected:
        raise ScopeDetectionError("pull request changed while its file list was read")
    filenames = [item["filename"] for item in files]
    if len(set(filenames)) != len(filenames):
        raise ScopeDetectionError("pull request file list contains duplicate paths")
    if len(filenames) != expected_changed_files:
        raise ScopeDetectionError("pull request file count does not match its event metadata")
    return files


def _allowed_markdown(path: str) -> bool:
    candidate = PurePosixPath(path)
    return candidate.suffix.lower() in MARKDOWN_SUFFIXES


def _is_valid_repo_path(path: object) -> bool:
    if not isinstance(path, str) or not path or path.startswith("/") or "\\" in path:
        return False
    return not any(part in {"", ".", ".."} for part in path.split("/"))


def _path_owner(path: str) -> str:
    """Return 'docs', a single platform name, or 'shared' (fail closed)."""
    if _allowed_markdown(path):
        return "docs"
    if path in SHARED_WINDOWS_CONTRACT_FILES:
        return "shared"
    for platform, prefixes in PLATFORM_PREFIXES:
        if any(path.startswith(prefix) for prefix in prefixes):
            return platform
    return "shared"


def _version_only_gradle_patch(item: dict[str, object]) -> bool:
    """Prove all changed lines and complete hunks against GitHub's diff totals."""
    patch = item.get("patch")
    totals = [item.get(key) for key in ("additions", "deletions", "changes")]
    if not isinstance(patch, str) or not patch or any(
        type(count) is not int or count < 0 for count in totals
    ):
        return False
    additions, deletions, changes = totals
    if not changes or changes != additions + deletions:
        return False

    added = removed = old_remaining = new_remaining = 0
    hunks = 0
    for line in patch.removesuffix("\n").split("\n"):
        if line.startswith("@@"):
            if old_remaining or new_remaining:
                return False
            header = re.fullmatch(r"@@ -[0-9]+(?:,([0-9]+))? \+[0-9]+(?:,([0-9]+))? @@(?: .*)?", line)
            if header is None:
                return False
            old_remaining = int(header[1]) if header[1] is not None else 1
            new_remaining = int(header[2]) if header[2] is not None else 1
            hunks += 1
        elif line == "\\ No newline at end of file" and hunks:
            continue
        elif hunks and line.startswith(("+", "-", " ")):
            prefix = line[0]
            if prefix in {"+", "-"} and re.fullmatch(
                r"(versionName=[0-9]+\.[0-9]+\.[0-9]+|versionCode=[0-9]+)", line[1:]
            ) is None:
                return False
            if prefix != "+":
                old_remaining -= 1
            if prefix != "-":
                new_remaining -= 1
            added += prefix == "+"
            removed += prefix == "-"
            if old_remaining < 0 or new_remaining < 0:
                return False
        else:
            return False
    return bool(hunks) and old_remaining == new_remaining == 0 and (added, removed) == (additions, deletions)


def classify_paths_detail(paths: Iterable[str]) -> ScopeSelection:
    """Classify changed paths into light, affected-platform union, or full CI."""
    selected = tuple(paths)
    if not selected:
        return full_scope("no-changed-files")
    platforms: set[str] = set()
    markdown_only = True
    for path in selected:
        if not _is_valid_repo_path(path):
            return full_scope("unrecognized-path")
        owner = _path_owner(path)
        if owner == "docs":
            continue
        markdown_only = False
        if owner == "shared":
            return full_scope("shared-path")
        platforms.add(owner)
    if markdown_only:
        return ScopeSelection("light", "markdown-only", ())
    ordered = tuple(platform for platform in ALL_PLATFORMS if platform in platforms)
    if not ordered:
        return full_scope("unrecognized-path")
    if ordered == ALL_PLATFORMS:
        return full_scope("all-platforms")
    reason = f"{ordered[0]}-only" if len(ordered) == 1 else "+".join(ordered)
    return ScopeSelection("platforms", reason, ordered)


def classify_paths(paths: Iterable[str]) -> tuple[str, str]:
    selection = classify_paths_detail(paths)
    return selection.scope, selection.reason


def classify_pull_request_files_detail(
    files: Iterable[dict[str, object]],
) -> ScopeSelection:
    """Classify a proven file list; version-only scope also requires diff evidence."""
    paths: list[str] = []
    version_only = True
    for item in files:
        if not isinstance(item, dict):
            return full_scope("invalid-file-entry")
        filename = item.get("filename")
        if not isinstance(filename, str):
            return full_scope("invalid-file-entry")
        paths.append(filename)
        previous_filename = item.get("previous_filename")
        if previous_filename is not None:
            if not isinstance(previous_filename, str):
                return full_scope("invalid-rename-entry")
            paths.append(previous_filename)
        version_only = version_only and (
            item.get("status") == "modified"
            and previous_filename is None
            and filename in VERSION_PATHS
            and isinstance(item.get("patch"), str)
            and bool(item["patch"])
            and CONTROL_RE.search(item["patch"]) is None
            and (filename != ANDROID_GRADLE_PROPERTIES or _version_only_gradle_patch(item))
        )
    if paths and version_only:
        return ScopeSelection("light", "version-bump-only", ())
    return classify_paths_detail(paths)


def classify_pull_request_files(
    files: Iterable[dict[str, object]],
) -> tuple[str, str]:
    selection = classify_pull_request_files_detail(files)
    return selection.scope, selection.reason


def select_pull_request_scope_detail(
    repository: str,
    pull_request: int,
    token: str,
    *,
    expected_head_sha: str,
    expected_base_sha: str,
    expected_changed_files: int,
    opener: Callable | None = None,
) -> ScopeSelection:
    """Choose full CI whenever the API cannot establish the complete file set."""
    try:
        files = pull_request_files(
            repository,
            pull_request,
            token,
            expected_head_sha=expected_head_sha,
            expected_base_sha=expected_base_sha,
            expected_changed_files=expected_changed_files,
            opener=opener,
        )
    except ScopeDetectionError as error:
        print(f"CI scope detection is uncertain; selecting full CI: {error}", file=sys.stderr)
        return full_scope("file-list-incomplete")
    return classify_pull_request_files_detail(files)


def select_pull_request_scope(
    repository: str,
    pull_request: int,
    token: str,
    *,
    expected_head_sha: str,
    expected_base_sha: str,
    expected_changed_files: int,
    opener: Callable | None = None,
) -> tuple[str, str]:
    selection = select_pull_request_scope_detail(
        repository,
        pull_request,
        token,
        expected_head_sha=expected_head_sha,
        expected_base_sha=expected_base_sha,
        expected_changed_files=expected_changed_files,
        opener=opener,
    )
    return selection.scope, selection.reason


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repository", required=True)
    parser.add_argument("--pull-request", required=True, type=int)
    parser.add_argument("--token", required=True)
    parser.add_argument("--expected-head-sha", required=True)
    parser.add_argument("--expected-base-sha", required=True)
    parser.add_argument("--expected-changed-files", required=True, type=int)
    args = parser.parse_args(argv)

    selection = select_pull_request_scope_detail(
        args.repository,
        args.pull_request,
        args.token,
        expected_head_sha=args.expected_head_sha,
        expected_base_sha=args.expected_base_sha,
        expected_changed_files=args.expected_changed_files,
    )
    for key, value in selection.github_outputs().items():
        print(f"{key}={value}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
