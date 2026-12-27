#!/usr/bin/env python3
"""Create or resolve the immutable artifact inventory for one Build run."""

from __future__ import annotations

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import subprocess
import sys
from typing import Any

import release_inventory
from artifact_attempts import ArtifactAttemptError, parse_artifact_name, select_artifacts
from require_ci import find_reusable_ci_run

BUILD_WORKFLOW_PATH = ".github/workflows/build.yml"
MANIFEST_ARTIFACT = "build-manifest"
SHA_RE = re.compile(r"[0-9a-f]{40}\Z")
DIGEST_RE = re.compile(r"sha256:[0-9a-f]{64}\Z")
VERSION_RE = re.compile(r"(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\Z")
APPLE_PRODUCER = "build_apple / packages"
APPLE_ARTIFACTS = (
    "DobbyVPNRuntime.xcframework",
    "DobbyVPNRuntime-debug.xcframework",
    "DobbyVPN.xcarchive.tar.gz",
    "DobbyVPN.xcarchive-debug.tar.gz",
    "dobbyVPN-macos-universal.pkg",
    "dobbyVPN-macos-universal-debug.pkg",
    "dobbyvpn-symbols-macos-universal.tar.gz",
    "dobbyvpn-symbols-ios.tar.gz",
)


class BuildManifestError(ValueError):
    """The selected Build identity or artifact inventory is invalid."""


def required_artifacts(version: str) -> tuple[str, ...]:
    names = (
        "DobbyVPNRuntime.xcframework",
        "DobbyVPNRuntime-debug.xcframework",
        "DobbyVPN.xcarchive.tar.gz",
        "DobbyVPN.xcarchive-debug.tar.gz",
        "dobbyvpn-android-unsign.apk",
        "dobbyvpn-android-debug.apk",
        "dobbyvpn-android-build-metadata",
        "dobbyVPN-linux.deb",
        "dobbyVPN-linux-debug.deb",
        "dobbyVPN-windows-amd64.msi",
        "dobbyVPN-windows-amd64-debug.msi",
        "dobbyvpn-symbols-linux-amd64.tar.gz",
        "dobbyvpn-symbols-windows-amd64.tar.gz",
        "dobbyvpn-symbols-macos-universal.tar.gz",
        "dobbyvpn-symbols-android.tar.gz",
        "dobbyvpn-symbols-ios.tar.gz",
        *release_inventory.macos_package_names(version),
    )
    return tuple(sorted(names))


def _workflow_path_matches(value: Any, expected: str) -> bool:
    return isinstance(value, str) and (value == expected or value.startswith(expected + "@"))


def verify_apple_artifact_attempt(inventory: dict[str, dict[str, Any]], attempt: int) -> None:
    for name in APPLE_ARTIFACTS:
        artifact = inventory.get(name)
        if artifact is None or parse_artifact_name(artifact["name"])[1] != attempt:
            raise BuildManifestError(f"{name} must come from successful Apple producer attempt {attempt}")


def _json_command(command: list[str]) -> Any:
    result = subprocess.run(command, stdout=subprocess.PIPE, stderr=subprocess.PIPE, check=False)
    if result.returncode:
        sys.stdout.buffer.write(result.stdout)
        sys.stderr.buffer.write(result.stderr)
        raise BuildManifestError(f"command failed with exit code {result.returncode}: {command[0]}")
    try:
        return json.loads(result.stdout)
    except (UnicodeError, json.JSONDecodeError) as error:
        raise BuildManifestError(f"command returned invalid JSON: {command[0]}") from error


def _artifact_inventory(
    repository: str, run_id: int, run_attempt: int = 1,
    logical_names: tuple[str, ...] | None = None,
) -> dict[str, dict[str, Any]]:
    payload = _json_command([
        "gh", "api", "--paginate", "--slurp",
        f"repos/{repository}/actions/runs/{run_id}/artifacts?per_page=100",
    ])
    pages = payload if isinstance(payload, list) else [payload]
    records: list[dict[str, Any]] = []
    for page in pages:
        artifacts = page.get("artifacts") if isinstance(page, dict) else None
        if not isinstance(artifacts, list):
            raise BuildManifestError("GitHub returned an invalid Build artifact list")
        for artifact in artifacts:
            if not isinstance(artifact, dict) or not isinstance(artifact.get("name"), str):
                raise BuildManifestError("GitHub returned an invalid Build artifact record")
            records.append(artifact)
    if logical_names is None:
        # Test/Release callers select an exact physical artifact name themselves.
        # Keep their attempt suffixes intact, including test-result-attempt-1.
        inventory = {}
        for artifact in records:
            name = artifact["name"]
            if name in inventory:
                raise BuildManifestError(f"artifact name is ambiguous: {name}")
            inventory[name] = artifact
        return inventory
    try:
        return select_artifacts(records, run_attempt, required_names=logical_names)
    except ArtifactAttemptError as error:
        raise BuildManifestError(str(error)) from error


def _verify_prior_attempts(repository: str, run: dict[str, Any]) -> None:
    attempt = run.get("run_attempt")
    if type(attempt) is not int or attempt < 1:
        raise BuildManifestError("Build has invalid attempt metadata")
    for prior_attempt in range(1, attempt):
        prior = _json_command([
            "gh", "api", f"repos/{repository}/actions/runs/{run['id']}/attempts/{prior_attempt}",
        ])
        prior_repo = prior.get("repository") if isinstance(prior, dict) else None
        if (
            not isinstance(prior, dict)
            or type(prior.get("id")) is not int or prior["id"] != run.get("id")
            or type(prior.get("run_attempt")) is not int or prior["run_attempt"] != prior_attempt
            or not isinstance(prior_repo, dict) or prior_repo.get("full_name") != repository
            or prior.get("head_sha") != run.get("head_sha")
            or prior.get("run_number") != run.get("run_number")
            or not _workflow_path_matches(prior.get("path"), BUILD_WORKFLOW_PATH)
            or prior.get("event") != "workflow_dispatch"
            or prior.get("status") != "completed"
        ):
            raise BuildManifestError(f"Build prior attempt {prior_attempt} has invalid identity or status")
        if prior.get("conclusion") == "success":
            raise BuildManifestError(f"Build retry rejected because prior attempt {prior_attempt} succeeded")
        if prior.get("conclusion") not in {"failure", "timed_out", "cancelled"}:
            raise BuildManifestError(f"Build prior attempt {prior_attempt} has an unsupported conclusion")


def _run(repository: str, run_id: int, *, require_main: bool = False) -> dict[str, Any]:
    run = _json_command([
        "gh", "api", f"repos/{repository}/actions/runs/{run_id}",
    ])
    if not isinstance(run, dict):
        raise BuildManifestError("GitHub returned an invalid Build run")
    repo = run.get("repository")
    if not isinstance(repo, dict) or repo.get("full_name") != repository:
        raise BuildManifestError("selected Build belongs to a different repository")
    if type(run.get("id")) is not int or run["id"] != run_id:
        raise BuildManifestError("selected Build response does not match its run ID")
    if not _workflow_path_matches(run.get("path"), BUILD_WORKFLOW_PATH) or run.get("event") != "workflow_dispatch":
        raise BuildManifestError("selected run is not a manually dispatched Build workflow")
    if (
        type(run.get("run_attempt")) is not int or run["run_attempt"] < 1
        or run.get("status") != "completed" or run.get("conclusion") != "success"
    ):
        raise BuildManifestError("selected Build must be successful and completed")
    if require_main and run.get("head_branch") != "main":
        raise BuildManifestError("production Release can only select a Build from main")
    if not isinstance(run.get("head_sha"), str) or not SHA_RE.fullmatch(run["head_sha"]):
        raise BuildManifestError("selected Build has an invalid source revision")
    _verify_prior_attempts(repository, run)
    return run


def _build_run_matches_source(repository: str, run: dict[str, Any], source_sha: str) -> bool:
    if not isinstance(source_sha, str) or not SHA_RE.fullmatch(source_sha):
        return False
    title = run.get("display_title")
    if title is not None:
        if not isinstance(title, str):
            return False
        title_match = re.fullmatch(r"Build \((.+)\)\Z", title)
        if title_match and title_match.group(1) != source_sha:
            return False
    if run.get("head_sha") == source_sha:
        return True
    if (
        run.get("event") != "workflow_dispatch"
        or run.get("head_branch") != "main"
        or run.get("display_title") != f"Build ({source_sha})"
    ):
        return False
    from product_tree import is_main_ancestor
    return is_main_ancestor(repository, source_sha, head_sha=run.get("head_sha"))


def _current_build_run(repository: str, run_id: int, run_number: int, source_sha: str) -> dict[str, Any]:
    if not isinstance(source_sha, str) or not SHA_RE.fullmatch(source_sha):
        raise BuildManifestError("source commit must be a full lowercase Git identity")
    run = _json_command(["gh", "api", f"repos/{repository}/actions/runs/{run_id}"])
    repo = run.get("repository") if isinstance(run, dict) else None
    if not isinstance(repo, dict) or repo.get("full_name") != repository:
        raise BuildManifestError("current Build belongs to a different repository")
    if not _workflow_path_matches(run.get("path"), BUILD_WORKFLOW_PATH) or run.get("event") != "workflow_dispatch":
        raise BuildManifestError("current run is not a manually dispatched Build workflow")
    if (
        type(run.get("id")) is not int or run["id"] != run_id
        or type(run.get("run_number")) is not int or run["run_number"] != run_number
        or type(run.get("run_attempt")) is not int or run["run_attempt"] < 1
        or not _build_run_matches_source(repository, run, source_sha)
    ):
        raise BuildManifestError("current Build identity does not match its source revision or attempt")
    if run.get("status") not in {"queued", "in_progress"}:
        raise BuildManifestError("Build manifest must be created by the active Build run")
    _verify_prior_attempts(repository, run)
    return run


def create_manifest(
    *, repository: str, run_id: int, run_number: int, source_sha: str,
    source_tree: str, version: str, android_version_code: int,
    apple_build_number: int, apple_producer_attempt: int | None = None,
) -> dict[str, Any]:
    if not SHA_RE.fullmatch(source_sha) or not SHA_RE.fullmatch(source_tree):
        raise BuildManifestError("source commit and tree must be full lowercase Git identities")
    if any(type(value) is not int or value <= 0 for value in (run_id, run_number, android_version_code, apple_build_number)):
        raise BuildManifestError("Build IDs, run numbers and version numbers must be positive integers")
    if not isinstance(version, str) or not VERSION_RE.fullmatch(version):
        raise BuildManifestError("Build version must be canonical X.Y.Z")
    current_run = _current_build_run(repository, run_id, run_number, source_sha)
    run_attempt = current_run["run_attempt"]
    inventory = _artifact_inventory(repository, run_id, run_attempt, required_artifacts(version))
    if apple_producer_attempt is not None:
        if type(apple_producer_attempt) is not int or not 1 <= apple_producer_attempt <= run_attempt:
            raise BuildManifestError("invalid successful Apple producer attempt")
        verify_apple_artifact_attempt(inventory, apple_producer_attempt)
    artifacts: list[dict[str, Any]] = []
    for name in required_artifacts(version):
        item = inventory.get(name)
        if item is None or item.get("expired") is not False:
            raise BuildManifestError(f"Build artifact is missing or expired: {name}")
        digest = item.get("digest")
        size = item.get("size_in_bytes")
        if not isinstance(digest, str) or not DIGEST_RE.fullmatch(digest):
            raise BuildManifestError(f"Build artifact has no valid SHA-256 digest: {name}")
        if type(size) is not int or size <= 0:
            raise BuildManifestError(f"Build artifact has an invalid size: {name}")
        artifacts.append({"name": name, "sha256": digest[7:], "size": size})
    return {
        "schema": 2,
        "repository": repository,
        "workflow_path": BUILD_WORKFLOW_PATH,
        "run_id": run_id,
        "run_number": run_number,
        "run_attempt": run_attempt,
        "source_sha": source_sha,
        "source_tree": source_tree,
        "version": version,
        "android_version_code": android_version_code,
        "apple_build_number": apple_build_number,
        "artifacts": artifacts,
    }


def resolve_build(repository: str, run_id: int, destination: Path, *, require_main: bool = False) -> dict[str, Any]:
    manifest, _ = resolve_build_with_inventory(repository, run_id, destination, require_main=require_main)
    return manifest


def resolve_build_with_inventory(
    repository: str, run_id: int, destination: Path, *, require_main: bool = False,
) -> tuple[dict[str, Any], dict[str, dict[str, Any]]]:
    run = _run(repository, run_id, require_main=require_main)
    destination.mkdir(mode=0o700, parents=True, exist_ok=False)
    subprocess.run([
        sys.executable,
        str(Path(__file__).with_name("download_artifact.py")),
        str(run_id), MANIFEST_ARTIFACT, str(destination),
    ], check=True, env={**os.environ, "GITHUB_REPOSITORY": repository})
    files = [path for path in destination.iterdir() if path.is_file() and not path.is_symlink()]
    if len(files) != 1 or files[0].name != "build.json":
        raise BuildManifestError("Build manifest artifact must contain exactly build.json")
    manifest = json.loads(files[0].read_text(encoding="utf-8"))
    if not isinstance(manifest, dict) or manifest.get("schema") != 2:
        raise BuildManifestError("selected Build manifest has an unsupported schema")
    if (
        manifest.get("repository") != repository
        or manifest.get("workflow_path") != BUILD_WORKFLOW_PATH
        or manifest.get("run_id") != run_id
        or manifest.get("run_number") != run.get("run_number")
        or not isinstance(manifest.get("source_sha"), str)
        or not SHA_RE.fullmatch(manifest["source_sha"])
        or not _build_run_matches_source(repository, run, manifest["source_sha"])
        or manifest.get("run_attempt", 1) != run.get("run_attempt")
    ):
        raise BuildManifestError("Build manifest does not match the selected GitHub run")
    expected_fields = {
        "schema", "repository", "workflow_path", "run_id", "run_number", "source_sha",
        "source_tree", "version", "android_version_code", "apple_build_number", "artifacts",
    }
    manifest_fields = set(manifest)
    has_attempt = "run_attempt" in manifest_fields
    if manifest_fields != expected_fields | ({"run_attempt"} if has_attempt else set()):
        raise BuildManifestError("Build manifest has unexpected or missing fields")
    if (not has_attempt and run.get("run_attempt") != 1) or (
        has_attempt and (type(manifest.get("run_attempt")) is not int or manifest["run_attempt"] < 1)
    ):
        raise BuildManifestError("Build manifest attempt does not match selected Build")
    if (
        type(manifest.get("run_id")) is not int
        or type(manifest.get("run_number")) is not int
        or type(manifest.get("android_version_code")) is not int
        or type(manifest.get("apple_build_number")) is not int
        or manifest["run_id"] <= 0 or manifest["run_number"] <= 0
        or manifest["android_version_code"] <= 0 or manifest["apple_build_number"] <= 0
        or not isinstance(manifest.get("source_tree"), str)
        or not SHA_RE.fullmatch(manifest["source_tree"])
        or not isinstance(manifest.get("version"), str)
        or not VERSION_RE.fullmatch(manifest["version"])
    ):
        raise BuildManifestError("Build manifest contains invalid version or run metadata")
    expected_names = set(required_artifacts(manifest["version"]))
    records = manifest.get("artifacts")
    if not isinstance(records, list) or len(records) != len(expected_names):
        raise BuildManifestError("Build manifest does not list the complete package set")
    names: set[str] = set()
    current = _artifact_inventory(repository, run_id, run["run_attempt"], tuple(expected_names))
    for record in records:
        if not isinstance(record, dict) or set(record) != {"name", "sha256", "size"}:
            raise BuildManifestError("Build manifest contains an invalid artifact record")
        name, sha256, size = record["name"], record["sha256"], record["size"]
        if (
            not isinstance(name, str) or name not in expected_names or name in names
            or not isinstance(sha256, str) or not re.fullmatch(r"[0-9a-f]{64}", sha256)
            or type(size) is not int or size <= 0
        ):
            raise BuildManifestError("Build manifest contains an invalid or duplicate artifact identity")
        names.add(name)
        item = current.get(record["name"])
        if (
            item is None or item.get("expired") is not False
            or item.get("digest") != f"sha256:{record.get('sha256')}"
            or item.get("size_in_bytes") != record.get("size")
        ):
            raise BuildManifestError(f"Build artifact changed since its manifest was written: {record['name']}")
    if names != expected_names:
        raise BuildManifestError("Build manifest does not list the complete package set")
    manifest["manifest_sha256"] = hashlib.sha256(files[0].read_bytes()).hexdigest()
    return manifest, current


def _write_output(path: Path, manifest: dict[str, Any]) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps(manifest, sort_keys=True, separators=(",", ":")) + "\n", encoding="utf-8")


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    create = sub.add_parser("create")
    create.add_argument("--repository", required=True)
    create.add_argument("--run-id", type=int, required=True)
    create.add_argument("--run-number", type=int, required=True)
    create.add_argument("--source-sha", required=True)
    create.add_argument("--source-tree", required=True)
    create.add_argument("--version", required=True)
    create.add_argument("--android-version-code", type=int, required=True)
    create.add_argument("--apple-build-number", type=int, required=True)
    create.add_argument("--apple-producer-attempt", type=int, required=True)
    create.add_argument("--output", type=Path, required=True)
    resolve = sub.add_parser("resolve")
    resolve.add_argument("--repository", required=True)
    resolve.add_argument("--run-id", type=int, required=True)
    resolve.add_argument("--download-dir", type=Path, required=True)
    resolve.add_argument("--output", type=Path, required=True)
    resolve.add_argument("--require-main", action="store_true")
    verify = sub.add_parser("verify-run")
    verify.add_argument("--repository", required=True)
    verify.add_argument("--run-id", type=int, required=True)
    verify.add_argument("--run-number", type=int, required=True)
    verify.add_argument("--source-sha", required=True)
    args = parser.parse_args(argv)
    try:
        if args.command == "create":
            manifest = create_manifest(
                repository=args.repository, run_id=args.run_id, run_number=args.run_number,
                source_sha=args.source_sha, source_tree=args.source_tree, version=args.version,
                android_version_code=args.android_version_code, apple_build_number=args.apple_build_number,
                apple_producer_attempt=args.apple_producer_attempt,
            )
            _write_output(args.output, manifest)
        elif args.command == "resolve":
            manifest = resolve_build(args.repository, args.run_id, args.download_dir, require_main=args.require_main)
            _write_output(args.output, manifest)
        else:
            run = _current_build_run(args.repository, args.run_id, args.run_number, args.source_sha)
            if run.get("head_branch") != "main" or run.get("head_repository", {}).get("full_name") != args.repository:
                raise BuildManifestError("Build requires the main branch of the selected repository")
            token = os.environ.get("GH_TOKEN")
            if not token:
                raise BuildManifestError("GH_TOKEN is required to verify full CI")
            ci_id, reason = find_reusable_ci_run(args.repository, args.source_sha, token, allow_merged_pr=True)
            if ci_id is None:
                raise BuildManifestError(f"full CI unavailable for {args.source_sha}: {reason}")
            print(f"Complete CI run {ci_id} passed for {args.source_sha}")
    except (BuildManifestError, OSError, ValueError, subprocess.SubprocessError) as error:
        print(f"Build manifest error: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
