#!/usr/bin/env python3
"""Build a public change-summary companion; never read or rewrite Test provenance."""
from __future__ import annotations

import argparse
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import re
import subprocess
import sys
from urllib.error import HTTPError, URLError
from urllib.parse import quote
from urllib.request import Request, urlopen

from product_tree import is_main_ancestor
from require_hosted_suites import _pinned_title_sha, is_trusted_hosted_run
from version_metadata import parse_version

SHA = re.compile(r"[0-9a-f]{40}\Z")
TAG = re.compile(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\Z")
TEST_TITLE_RE = re.compile(r"Test \(([0-9a-f]{40})\)\Z")


def _effective_test_sha(run):
    if (
        isinstance(run, dict)
        and run.get("event") == "workflow_dispatch"
        and run.get("head_branch") == "main"
        and isinstance(run.get("display_title"), str)
    ):
        match = TEST_TITLE_RE.fullmatch(run["display_title"])
        if match:
            return match.group(1)
    return run.get("head_sha") if isinstance(run, dict) else None


def github_json(endpoint):
    # Fixed public host: do not inherit GH_HOST or serialize tokens/API bodies.
    headers = {"Accept": "application/vnd.github+json", "User-Agent": "DobbyVPN-change-summary",
               "X-GitHub-Api-Version": "2022-11-28"}
    if os.environ.get("GH_TOKEN"):
        headers["Authorization"] = f"Bearer {os.environ['GH_TOKEN']}"
    try:
        with urlopen(Request(f"https://api.github.com/{endpoint}", headers=headers), timeout=30) as response:
            return json.load(response)
    except HTTPError as error:
        raise ValueError(f"GitHub API returned HTTP {error.code}") from error
    except URLError as error:
        raise ValueError("GitHub API unavailable") from error


def pages(api, endpoint, key=None):
    page = 1
    while True:
        value = api(f"{endpoint}{'&' if '?' in endpoint else '?'}per_page=100&page={page}")
        if key and not isinstance(value, dict):
            raise ValueError("invalid GitHub list response")
        items = value.get(key) if key else value
        if not isinstance(items, list) or len(items) > 100 or any(not isinstance(i, dict) for i in items):
            raise ValueError("invalid GitHub list response")
        yield from items
        if len(items) < 100:
            return
        if key == "workflow_runs" and page == 10:
            raise ValueError("GitHub workflow search reached its 1000-run cap")
        page += 1


def git(root, *args, ancestor=False):
    result = subprocess.run(["git", "-C", str(root), *args], capture_output=True, timeout=60)
    if ancestor and result.returncode == 1:
        return False
    if result.returncode:
        raise ValueError("public git history unavailable or incomplete")
    return True if ancestor else result.stdout.decode("utf-8")


def timestamp(value):
    if not isinstance(value, str) or not value.endswith("Z"):
        raise ValueError("invalid GitHub UTC timestamp")
    return datetime.fromisoformat(value.replace("Z", "+00:00"))


def release_base(api, repository):
    releases = list(pages(api, f"repos/{repository}/releases"))
    stable = []
    for release in releases:
        if type(release.get("draft")) is not bool or type(release.get("prerelease")) is not bool:
            raise ValueError("invalid GitHub release state")
        if not release["draft"] and not release["prerelease"]:
            stable.append(release)
    if stable:
        tag = max(stable, key=lambda r: timestamp(r["published_at"]))["tag_name"]
    else:
        tags = [t["name"] for t in pages(api, f"repos/{repository}/tags")]
        semantic = [t for t in tags if TAG.fullmatch(t)]
        tag = max(semantic, key=lambda t: tuple(map(int, TAG.fullmatch(t).groups()))) if semantic else None
    if tag is None:
        return None, None
    if not isinstance(tag, str) or not tag:
        raise ValueError("invalid GitHub release tag")
    # Resolves annotated tags to commits; target_commitish can merely be 'main'.
    sha = api(f"repos/{repository}/commits/{quote(tag, safe='')}")["sha"]
    if not isinstance(sha, str) or not SHA.fullmatch(sha):
        raise ValueError("invalid GitHub release commit")
    return tag, sha


def previous_integration(api, repository, head, current, root):
    runs = pages(api, f"repos/{repository}/actions/workflows/test.yml/runs?branch=main&status=success", "workflow_runs")
    # GitHub returns workflow runs newest first. Stop at the first qualifying
    # ancestor rather than exhaust the API's search cap on old green history.
    for run in runs:
        prev_sha = _effective_test_sha(run)
        if not isinstance(prev_sha, str) or not SHA.fullmatch(prev_sha):
            if run.get("status") == "completed" and run.get("conclusion") == "success" and is_trusted_hosted_run(run, repository, run.get("head_sha"), "test.yml"):
                raise ValueError("invalid previous Test head SHA")
            continue
        pinned_ok = (
            prev_sha != run.get("head_sha")
            and git(root, "merge-base", "--is-ancestor", prev_sha, run.get("head_sha", ""), ancestor=True)
            and is_main_ancestor(repository, prev_sha, api, head_sha=run.get("head_sha"))
        )
        if (not is_trusted_hosted_run(run, repository, prev_sha, "test.yml", main_ancestor_verified=pinned_ok)
                or run["id"] >= current["id"] or prev_sha == head
                or run.get("status") != "completed" or run.get("conclusion") != "success"):
            continue
        if (timestamp(run["updated_at"]) < timestamp(current["run_started_at"])
                and git(root, "merge-base", "--is-ancestor", prev_sha, head, ancestor=True)):
            return prev_sha, run["id"]
    return None, None


def successful_cli_run(api, repository, head):
    eligible_by_id = {}
    runs = pages(api, f"repos/{repository}/actions/workflows/torturer_cli.yml/runs?head_sha={head}", "workflow_runs")
    # GitHub returns newest runs first. Verify the response rather than trusting
    # the SHA filter or treating a still-running/failed CLI matrix as evidence.
    for run in runs:
        if (is_trusted_hosted_run(run, repository, head, "torturer_cli.yml")
                and run.get("status") == "completed" and run.get("conclusion") == "success"):
            eligible_by_id[run["id"]] = run
    if is_main_ancestor(repository, head, api):
        for page in range(1, 4):
            value = api(
                f"repos/{repository}/actions/workflows/torturer_cli.yml/runs"
                f"?branch=main&event=workflow_dispatch&per_page=100&page={page}"
            )
            page_runs = value.get("workflow_runs") if isinstance(value, dict) else None
            if not isinstance(page_runs, list) or any(not isinstance(item, dict) for item in page_runs):
                raise ValueError("invalid GitHub list response")
            for run in page_runs:
                pinned_ok = (
                    _pinned_title_sha(run, "Torturer CLI") == head
                    and is_main_ancestor(repository, head, api, head_sha=run.get("head_sha"))
                )
                if (is_trusted_hosted_run(run, repository, head, "torturer_cli.yml", main_ancestor_verified=pinned_ok)
                        and run.get("status") == "completed" and run.get("conclusion") == "success"):
                    eligible_by_id[run["id"]] = run
            if len(page_runs) < 100:
                break
    return max(eligible_by_id) if eligible_by_id else None


def changed_files(root, base, head):
    # Complete git output avoids GitHub compare's 300-file cap. -z preserves paths
    # containing whitespace. Preserve rename sources alongside destination paths.
    stats = iter(git(root, "diff", "--no-ext-diff", "--no-textconv", "--numstat", "-z", "-M", base, head, "--").split("\0")[:-1])
    counts = {}
    for record in stats:
        added, deleted, name = record.split("\t", 2)
        if not name:
            next(stats)  # previous filename
            name = next(stats)
        counts[name] = (int(added) if added != "-" else 0, int(deleted) if deleted != "-" else 0)
    names = iter(git(root, "diff", "--no-ext-diff", "--no-textconv", "--name-status", "-z", "-M", base, head, "--").split("\0")[:-1])
    files = []
    statuses = {"A": "added", "D": "removed", "M": "modified", "R": "renamed", "T": "changed"}
    for status in names:
        name = next(names)
        previous = name if status.startswith("R") else None
        if previous is not None:
            name = next(names)
        added, deleted = counts.pop(name)
        item = {"filename": name, "status": statuses[status[0]], "additions": added, "deletions": deleted}
        if previous is not None:
            item["previous_filename"] = previous
        files.append(item)
    if counts:
        raise ValueError("inconsistent git file statistics")
    return sorted(files, key=lambda item: item["filename"])


def change_range(api, repository, root, base, head, pr_cache):
    result = {"base_sha": base, "head_sha": head, "compare_url": None,
              "commits": [], "merged_prs": [], "files": []}
    if base is None:
        return result
    if not git(root, "merge-base", "--is-ancestor", base, head, ancestor=True):
        raise ValueError("change-summary base is not an ancestor of its head")
    result["compare_url"] = f"https://github.com/{repository}/compare/{base}...{head}"
    commits = [record.split("\x1f", 1) for record in
               git(root, "log", "--reverse", "-z", "--format=%H%x1f%s", f"{base}..{head}", "--").split("\0")[:-1]]
    shas = {sha for sha, _subject in commits}
    prs = {}
    for sha, subject in commits:
        result["commits"].append({"sha": sha[:12], "subject": subject})
        if sha not in pr_cache:
            pr_cache[sha] = list(pages(api, f"repos/{repository}/commits/{sha}/pulls"))
        for pr in pr_cache[sha]:
            if (not pr.get("merged_at") or pr.get("merge_commit_sha") not in shas
                    or pr["base"]["ref"] != "main" or pr["base"]["repo"]["full_name"] != repository):
                continue
            number = pr["number"]
            if type(number) is not int or number <= 0 or not isinstance(pr["title"], str):
                raise ValueError("invalid merged GitHub PR")
            timestamp(pr["merged_at"])
            labels = sorted(label["name"] for label in pr["labels"])
            if any(not isinstance(label, str) for label in labels):
                raise ValueError("invalid GitHub PR labels")
            prs[number] = {"number": number, "title": pr["title"], "url": f"https://github.com/{repository}/pull/{number}",
                           "merged_at": pr["merged_at"], "labels": labels}
    result["merged_prs"] = [prs[number] for number in sorted(prs)]
    result["files"] = changed_files(root, base, head)
    return result


def build_summary(*, repository, head_sha, version, test_run_id, test_run_attempt,
                  build_run_id, root=Path("."), api=None):
    api = api or github_json
    if (not re.fullmatch(r"[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+", repository)
            or not SHA.fullmatch(head_sha)):
        raise ValueError("invalid public repository or head SHA")
    if any(type(i) is not int or i <= 0 for i in (test_run_id, test_run_attempt, build_run_id)):
        raise ValueError("Test/Build identities must be positive integers")
    repo = api(f"repos/{repository}")
    if repo.get("private") is not False or repo.get("visibility") != "public" or repo.get("full_name") != repository:
        raise ValueError("change-summary requires a public GitHub repository")
    current = api(f"repos/{repository}/actions/runs/{test_run_id}")
    pinned_ok = (
        isinstance(current, dict)
        and current.get("head_sha") != head_sha
        and is_main_ancestor(repository, head_sha, api, head_sha=current.get("head_sha"))
    )
    if (not is_trusted_hosted_run(current, repository, head_sha, "test.yml", main_ancestor_verified=pinned_ok)
            or current.get("id") != test_run_id or current.get("run_attempt") != test_run_attempt):
        raise ValueError("change-summary does not match the current main Test identity")
    version = parse_version(version).version_name
    if parse_version(git(root, "show", f"{head_sha}:VERSION")).version_name != version:
        raise ValueError("change-summary version differs from the public Test source")
    if git(root, "rev-parse", "--is-shallow-repository").strip() != "false":
        raise ValueError("change-summary requires complete public git history")
    tag, release_sha = release_base(api, repository)
    previous_sha, previous_id = previous_integration(api, repository, head_sha, current, root)
    cache = {}
    release = change_range(api, repository, root, release_sha, head_sha, cache)
    integration = change_range(api, repository, root, previous_sha or release_sha, head_sha, cache)
    summary = {
        "schema_version": 1, "generated_at_utc": datetime.now(timezone.utc).isoformat(timespec="seconds").replace("+00:00", "Z"),
        "repository": repository, "head_sha": head_sha, "version": version,
        "test_run_id": test_run_id, "test_run_attempt": test_run_attempt, "build_run_id": build_run_id,
        "cli_run_id": successful_cli_run(api, repository, head_sha),
        "since_last_release": {"base_tag": tag, **release},
        "since_previous_integration": {"base_run_id": previous_id, **integration},
    }
    return summary


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ("repository", "head-sha", "version"):
        parser.add_argument(f"--{name}", required=True)
    for name in ("test-run-id", "test-run-attempt", "build-run-id"):
        parser.add_argument(f"--{name}", type=int, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args(argv)
    try:
        summary = build_summary(**{key: value for key, value in vars(args).items() if key != "output"})
        args.output.write_text(json.dumps(summary, sort_keys=True, separators=(",", ":")) + "\n", encoding="utf-8")
    except (OSError, ValueError, KeyError, TypeError, AttributeError, StopIteration, subprocess.SubprocessError) as error:
        print(f"Change-summary failed: {error}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
