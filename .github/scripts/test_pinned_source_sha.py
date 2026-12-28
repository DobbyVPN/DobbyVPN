"""Tests for pinned main-ancestor workflow dispatches across release helpers."""
from __future__ import annotations

import hashlib
import io
import json
import os
from pathlib import Path
import runpy
import shutil
import subprocess
import tempfile
import unittest
from unittest import mock
import zipfile

import build_change_summary
import build_manifest
import download_artifact
import package_readiness
import product_tree
import release_guard
import require_hosted_suites
import test_manifest
import yaml

REPO = "DobbyVPN/DobbyVPN"
SHA0 = "0" * 40
SHA1 = "1" * 40
SHA2 = "2" * 40
TREE = "a" * 40
TREE_SHA256 = "b" * 64


def _compare_ok(sha):
    return {"status": "ahead", "merge_base_commit": {"sha": sha}}


class PinnedSourceShaTests(unittest.TestCase):
    def test_test_workflow_keeps_helpers_while_reading_pinned_product_version(self):
        workflow_path = Path(__file__).resolve().parents[1] / "workflows" / "test.yml"
        jobs = yaml.load(workflow_path.read_text(), Loader=yaml.BaseLoader)["jobs"]
        resolve = jobs["resolve_build"]["steps"]
        target_step = next(step for step in resolve if step.get("id") == "target")
        # All three jobs execute release helpers, including final guard validation.
        for job in ("resolve_build", "change_summary", "qualification_result"):
            checkout = next(step for step in jobs[job]["steps"] if step.get("uses", "").startswith("actions/checkout@"))
            self.assertEqual(checkout["with"]["ref"], "${{ github.sha }}")
        summary_checkout = jobs["change_summary"]["steps"][0]
        self.assertEqual(summary_checkout["with"], {
            "ref": "${{ github.sha }}", "fetch-depth": "0", "persist-credentials": "false",
        })
        summary = next(step for step in jobs["change_summary"]["steps"] if "run" in step)
        self.assertEqual(summary["env"]["HEAD_SHA"], "${{ needs.resolve_build.outputs.target_source_sha }}")
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)

            def git(*args):
                return subprocess.check_output(["git", "-C", tmp, *args], text=True).strip()

            git("init", "-q")
            git("config", "user.name", "Test")
            git("config", "user.email", "test@example.invalid")
            (root / "VERSION").write_text("1.6.1\n")
            git("add", ".")
            git("commit", "-qm", "Product before pinned workflow support")
            pinned = git("rev-parse", "HEAD")
            (root / "VERSION").write_text("1.6.2\n")
            helper = root / ".github/scripts/release/workflow-helper"
            helper.parent.mkdir(parents=True)
            helper.write_text("current helper\n")
            git("add", ".")
            git("commit", "-qm", "Workflow with pinned source support")
            head = git("rev-parse", "HEAD")
            output = root / "outputs"
            env = {**os.environ, "GITHUB_REF": "refs/heads/main", "GITHUB_SHA": head,
                   "GITHUB_OUTPUT": str(output), "GITHUB_REPOSITORY": REPO,
                   "BUILD_RUN_ID": "55", "RUNNER_TEMP": tmp}
            for requested, selected, version, code in (
                (pinned, pinned, "1.6.1", 1006001),
                ("", head, "1.6.2", 1006002),
            ):
                with self.subTest(source_sha=requested):
                    subprocess.run(["bash", "-c", target_step["run"]], cwd=tmp,
                                   env={**env, "INPUT_SOURCE_SHA": requested}, check=True)
                    self.assertIn(f"source_sha={selected}\n", output.read_text())
                    self.assertEqual(git("rev-parse", "HEAD"), head)
                    self.assertEqual(helper.read_text(), "current helper\n")
                    build = {"source_sha": selected, "version": version,
                             "android_version_code": code, "apple_build_number": code + 90,
                             "run_number": 90}
                    with mock.patch.dict(os.environ, {**env, "SOURCE_SHA": selected}), \
                            mock.patch.object(package_readiness, "package_snapshot", return_value=(build, {})):
                        previous = Path.cwd()
                        try:
                            os.chdir(tmp)
                            package_readiness.main()
                        finally:
                            os.chdir(previous)
                    self.assertEqual(json.loads((root / "build.json").read_text()), build)
                    self.assertIn(f"version_name={version}\n", output.read_text())

    def test_is_and_require_main_ancestor(self):
        calls = []

        def api(endpoint):
            calls.append(endpoint)
            if endpoint == f"repos/{REPO}/compare/{SHA1}...{SHA2}":
                return _compare_ok(SHA1)
            if endpoint == f"repos/{REPO}/compare/{SHA1}...main":
                return {"status": "identical", "merge_base_commit": {"sha": SHA1}}
            if endpoint == f"repos/{REPO}/compare/{SHA0}...main":
                return {"status": "diverged", "merge_base_commit": {"sha": SHA2}}
            raise RuntimeError("api error")

        self.assertTrue(product_tree.is_main_ancestor(REPO, SHA1, api=api, head_sha=SHA2))
        self.assertEqual(
            calls,
            [f"repos/{REPO}/compare/{SHA1}...{SHA2}", f"repos/{REPO}/compare/{SHA1}...main"],
        )
        self.assertFalse(product_tree.is_main_ancestor(REPO, SHA0, api=api))
        self.assertFalse(product_tree.is_main_ancestor(REPO, "bad-sha", api=api))
        self.assertFalse(product_tree.is_main_ancestor(REPO, SHA2, api=api, head_sha="bad"))
        with self.assertRaisesRegex(RuntimeError, "api error"):
            product_tree.is_main_ancestor(REPO, "3" * 40, api=api)
        with self.assertRaisesRegex(ValueError, "invalid GitHub compare response"):
            product_tree.is_main_ancestor(REPO, SHA1, api=lambda _e: {})
        with self.assertRaises(ValueError):
            product_tree.require_main_ancestor(REPO, SHA0, api=api)

    def test_build_manifest_matches_pinned_main_ancestor(self):
        pinned_run = {
            "id": 101,
            "run_number": 5,
            "run_attempt": 1,
            "repository": {"full_name": REPO},
            "head_repository": {"full_name": REPO},
            "path": ".github/workflows/build.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA2,
            "display_title": f"Build ({SHA1})",
            "status": "in_progress",
        }
        with mock.patch.object(build_manifest, "_json_command", return_value=pinned_run), \
                mock.patch.object(product_tree, "is_main_ancestor", return_value=True) as anc:
            found = build_manifest._current_build_run(REPO, 101, 5, SHA1)
        self.assertEqual(found["id"], 101)
        anc.assert_called_once_with(REPO, SHA1, head_sha=SHA2)

        with mock.patch.object(build_manifest, "_json_command", return_value={**pinned_run, "display_title": "Build"}), \
                mock.patch.object(product_tree, "is_main_ancestor", return_value=True):
            with self.assertRaises(build_manifest.BuildManifestError):
                build_manifest._current_build_run(REPO, 101, 5, SHA1)

        with mock.patch.object(build_manifest, "_json_command", return_value=pinned_run), \
                mock.patch.object(product_tree, "is_main_ancestor", return_value=False):
            with self.assertRaises(build_manifest.BuildManifestError):
                build_manifest._current_build_run(REPO, 101, 5, SHA1)

    def test_package_readiness_allows_pinned_workflow_run_head_sha(self):
        version = "1.6.0"
        required = set(build_manifest.required_artifacts(version))
        inventory = {}
        jobs_by_attempt = {1: []}
        job_id = 10
        seen_jobs = set()
        for group, mapping in package_readiness.PACKAGES.items():
            for logical, producer in mapping.items():
                artifact_name = logical
                inventory[artifact_name] = {
                    "id": job_id * 100,
                    "name": artifact_name,
                    "digest": "sha256:" + ("c" * 64),
                    "expired": False,
                    "size_in_bytes": 123,
                    "workflow_run": {"id": 55, "head_sha": SHA2},
                }
                if producer not in seen_jobs:
                    seen_jobs.add(producer)
                    jobs_by_attempt[1].append({
                        "id": job_id,
                        "name": producer,
                        "status": "completed",
                        "conclusion": "success",
                    })
                    job_id += 1
        for missing in required - set(inventory):
            inventory[missing] = {
                "id": 9999,
                "name": missing,
                "digest": "sha256:" + ("d" * 64),
                "expired": False,
                "size_in_bytes": 1,
                "workflow_run": {"id": 55, "head_sha": SHA2},
            }
        if build_manifest.APPLE_PRODUCER not in seen_jobs:
            jobs_by_attempt[1].append({
                "id": 88,
                "name": build_manifest.APPLE_PRODUCER,
                "status": "completed",
                "conclusion": "success",
            })

        build = {"run_id": 55, "run_attempt": 1, "source_sha": SHA1}
        with self.assertRaisesRegex(ValueError, "invalid package identity"):
            package_readiness.select_group(build, inventory, jobs_by_attempt, "linux")
        selected = package_readiness.select_group(build, inventory, jobs_by_attempt, "linux", run_head_sha=SHA2)
        self.assertEqual(selected["dobbyVPN-linux.deb"]["source_sha"], SHA1)

    def test_release_guard_standalone_and_pinned_product_sha(self):
        with tempfile.TemporaryDirectory() as tmp:
            standalone = Path(tmp) / "release_guard.py"
            source = Path(__file__).resolve().parent / "release" / "release_guard.py"
            shutil.copyfile(source, standalone)
            guard = runpy.run_path(str(standalone))

        candidate = {
            "schema": guard["PUBLIC_SCHEMA"],
            "build_run_id": 55,
            "build_manifest_sha256": TREE_SHA256,
            "product_sha": SHA1,
        }
        run = {
            "id": 202,
            "repository": {"full_name": REPO},
            "path": ".github/workflows/test.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "run_attempt": 1,
            "head_sha": SHA2,
            "display_title": f"Test ({SHA1})",
            "status": "completed",
            "conclusion": "success",
        }

        class FakeAPI:
            def __init__(self, compare_status="ahead", merge_base=SHA1):
                self.compare_status = compare_status
                self.merge_base = merge_base

            def request(self, method, path, payload=None):
                if path == f"repos/{REPO}/actions/runs/202":
                    return run
                if path.startswith(f"repos/{REPO}/compare/{SHA1}..."):
                    return {
                        "status": self.compare_status,
                        "merge_base_commit": {"sha": self.merge_base},
                    }
                raise AssertionError(path)

        checked = guard["_get_run"](FakeAPI(), REPO, 202, candidate)
        self.assertEqual(checked["id"], 202)
        with self.assertRaisesRegex(Exception, "product SHA does not match"):
            guard["_get_run"](FakeAPI(compare_status="diverged", merge_base=SHA0), REPO, 202, candidate)

    def test_test_manifest_resolves_pinned_test_with_reused_build(self):
        build = {
            "run_id": 55,
            "run_number": 9,
            "source_sha": SHA0,
            "version": "1.6.0",
            "manifest_sha256": TREE_SHA256,
        }
        run = {
            "id": 303,
            "run_number": 12,
            "run_attempt": 1,
            "repository": {"full_name": REPO},
            "path": ".github/workflows/test.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA2,
            "display_title": f"Test ({SHA1})",
            "status": "completed",
            "conclusion": "success",
        }
        result_payload = {
            "schema": 4,
            "repository": REPO,
            "workflow_path": ".github/workflows/test.yml",
            "run_id": 303,
            "run_attempt": 1,
            "build_run_id": 55,
            "source_sha": SHA1,
            "build_manifest_sha256": TREE_SHA256,
            "release_attempt_id": 77,
            "android_pairing": {
                "build_run_id": 55,
                "build_manifest_sha256": TREE_SHA256,
                "product_sha": SHA1,
                "unsigned_product_apk_sha256": "e" * 64,
            },
            "checks": {name: "success" for name in test_manifest.PUBLIC_CHECKS},
        }
        raw = json.dumps(result_payload, sort_keys=True, separators=(",", ":")).encode()
        guard_candidate = {
            "schema": 2,
            "build_run_id": 55,
            "build_manifest_sha256": TREE_SHA256,
            "product_sha": SHA1,
        }

        def fake_download(cmd, **kwargs):
            dst = Path(cmd[-1])
            (dst / "test-result.json").write_bytes(raw)
            return subprocess.CompletedProcess(cmd, 0)

        with tempfile.TemporaryDirectory() as tmp, \
                mock.patch.object(test_manifest, "_selected_test_run", return_value=run), \
                mock.patch.object(product_tree, "require_main_ancestor") as req_anc, \
                mock.patch.object(product_tree, "require_same_product") as same_prod, \
                mock.patch.object(test_manifest, "_artifact_inventory", return_value={
                    "test-result-attempt-1": {
                        "name": "test-result-attempt-1",
                        "expired": False,
                        "size_in_bytes": len(raw),
                        "digest": "sha256:" + hashlib.sha256(raw).hexdigest(),
                    },
                }), \
                mock.patch.object(test_manifest.subprocess, "run", side_effect=fake_download), \
                mock.patch.object(test_manifest.release_guard, "require_success", return_value={
                    "state": "success",
                    "candidate": guard_candidate,
                    "test_run_id": 303,
                    "run_attempt": 1,
                    "deployment_id": 77,
                }):
            resolved = test_manifest.resolve_test(REPO, 303, build, Path(tmp) / "out")

        req_anc.assert_called_once_with(REPO, SHA1, head_sha=SHA2)
        self.assertGreaterEqual(same_prod.call_count, 1)
        self.assertEqual(resolved["source_sha"], SHA1)

    def test_require_hosted_suites_finds_pinned_cli_run_after_failed_exact_run(self):
        failed_exact_cli = {
            "id": 400,
            "repository": {"full_name": REPO},
            "head_repository": {"full_name": REPO},
            "path": ".github/workflows/torturer_cli.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA1,
            "display_title": "Torturer CLI",
            "run_attempt": 1,
            "status": "completed",
            "conclusion": "failure",
        }
        pinned_cli = {
            "id": 401,
            "repository": {"full_name": REPO},
            "head_repository": {"full_name": REPO},
            "path": ".github/workflows/torturer_cli.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA2,
            "display_title": f"Torturer CLI ({SHA1})",
            "run_attempt": 1,
            "status": "completed",
            "conclusion": "success",
        }
        core_run = {
            "id": 300,
            "repository": {"full_name": REPO},
            "head_repository": {"full_name": REPO},
            "path": ".github/workflows/torturer_core.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA1,
            "run_attempt": 1,
            "status": "completed",
            "conclusion": "success",
        }

        def api(endpoint):
            if f"torturer_core.yml/runs?head_sha={SHA1}" in endpoint:
                return {"workflow_runs": [core_run]}
            if f"torturer_cli.yml/runs?head_sha={SHA1}" in endpoint:
                return {"workflow_runs": [failed_exact_cli]}
            if "torturer_cli.yml/runs?branch=main&event=workflow_dispatch" in endpoint:
                return {"workflow_runs": [pinned_cli]}
            if endpoint.startswith(f"repos/{REPO}/compare/{SHA1}..."):
                return _compare_ok(SHA1)
            if endpoint.startswith("repos/DobbyVPN/DobbyVPN/actions/runs/300/jobs"):
                return {"jobs": [
                    {"name": name, "status": "completed", "conclusion": "success"}
                    for name in (
                        "Core / linux", "Core / linux-arm", "Core / windows",
                        "Core / macos", "Core / android", "Fast behavioral tests",
                    )
                ]}
            if endpoint.startswith("repos/DobbyVPN/DobbyVPN/actions/runs/401/jobs"):
                return {"jobs": [
                    {"name": name, "status": "completed", "conclusion": "success"}
                    for name in (
                        "start_vpn", "stop_vpn", "cli / linux",
                        "cli / android", "cli / windows", "Live CLI behavioral tests",
                    )
                ]}
            raise AssertionError(endpoint)

        selected = require_hosted_suites.require_hosted_suites(REPO, SHA1, api)
        self.assertEqual(selected, {"torturer_core.yml": 300, "torturer_cli.yml": 401})

    def test_change_summary_handles_pinned_test_and_cli_runs(self):
        current_test = {
            "id": 502,
            "repository": {"full_name": REPO},
            "head_repository": {"full_name": REPO},
            "path": ".github/workflows/test.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA2,
            "display_title": f"Test ({SHA1})",
            "run_attempt": 1,
            "run_started_at": "2026-12-26T02:00:00Z",
        }
        prev_test = {
            "id": 500,
            "repository": {"full_name": REPO},
            "head_repository": {"full_name": REPO},
            "path": ".github/workflows/test.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA2,
            "display_title": f"Test ({SHA0})",
            "run_attempt": 1,
            "updated_at": "2026-12-26T01:00:00Z",
            "status": "completed",
            "conclusion": "success",
        }
        pinned_cli = {
            "id": 601,
            "repository": {"full_name": REPO},
            "head_repository": {"full_name": REPO},
            "path": ".github/workflows/torturer_cli.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA2,
            "display_title": f"Torturer CLI ({SHA1})",
            "run_attempt": 1,
            "status": "completed",
            "conclusion": "success",
        }

        def api(endpoint):
            if endpoint == f"repos/{REPO}":
                return {"private": False, "visibility": "public", "full_name": REPO}
            if endpoint == f"repos/{REPO}/actions/runs/502":
                return current_test
            if endpoint.startswith(f"repos/{REPO}/releases"):
                return []
            if endpoint.startswith(f"repos/{REPO}/tags"):
                return []
            if endpoint.startswith(f"repos/{REPO}/actions/workflows/test.yml/runs"):
                return {"workflow_runs": [prev_test]}
            if endpoint.startswith(f"repos/{REPO}/actions/workflows/torturer_cli.yml/runs?head_sha={SHA1}"):
                return {"workflow_runs": []}
            if endpoint.startswith(f"repos/{REPO}/actions/workflows/torturer_cli.yml/runs?branch=main&event=workflow_dispatch"):
                return {"workflow_runs": [pinned_cli]}
            if endpoint.startswith(f"repos/{REPO}/compare/{SHA1}..."):
                return _compare_ok(SHA1)
            if endpoint.startswith(f"repos/{REPO}/compare/{SHA0}..."):
                return _compare_ok(SHA0)
            if endpoint.startswith(f"repos/{REPO}/commits/"):
                return []
            raise AssertionError(endpoint)

        def fake_git(_root, *args, ancestor=False):
            if args[:2] == ("merge-base", "--is-ancestor"):
                return True
            if args[0] == "show":
                return "1.6.0\n"
            if args == ("rev-parse", "--is-shallow-repository"):
                return "false\n"
            if args[0] == "log":
                return f"{SHA1}\x1fchange subject\0"
            if args[:5] == ("diff", "--no-ext-diff", "--no-textconv", "--numstat", "-z"):
                return "1\t0\tREADME.md\0"
            if args[:5] == ("diff", "--no-ext-diff", "--no-textconv", "--name-status", "-z"):
                return "M\0README.md\0"
            raise AssertionError(args)

        with mock.patch.object(build_change_summary, "git", side_effect=fake_git):
            summary = build_change_summary.build_summary(
                repository=REPO,
                head_sha=SHA1,
                version="1.6.0",
                test_run_id=502,
                test_run_attempt=1,
                build_run_id=499,
                root=Path("."),
                api=api,
            )

        self.assertEqual(summary["cli_run_id"], 601)
        self.assertEqual(summary["since_previous_integration"]["base_run_id"], 500)
        self.assertEqual(summary["since_previous_integration"]["base_sha"], SHA0)

    def test_pinned_run_for_other_commit_does_not_satisfy_head_sha(self):
        pinned_cli = {
            "id": 701,
            "repository": {"full_name": REPO},
            "head_repository": {"full_name": REPO},
            "path": ".github/workflows/torturer_cli.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA2,
            "display_title": f"Torturer CLI ({SHA1})",
            "run_attempt": 1,
            "status": "completed",
            "conclusion": "success",
        }
        pinned_test = {
            **pinned_cli,
            "id": 702,
            "path": ".github/workflows/test.yml@refs/heads/main",
            "display_title": f"Test ({SHA1})",
        }
        pinned_build = {
            **pinned_cli,
            "id": 703,
            "path": ".github/workflows/build.yml@refs/heads/main",
            "display_title": f"Build ({SHA1})",
        }
        self.assertFalse(require_hosted_suites.is_trusted_hosted_run(pinned_cli, REPO, SHA2, "torturer_cli.yml"))
        self.assertTrue(require_hosted_suites.is_trusted_hosted_run(
            pinned_cli, REPO, SHA1, "torturer_cli.yml", main_ancestor_verified=True))
        self.assertFalse(require_hosted_suites.is_trusted_hosted_run(pinned_test, REPO, SHA2, "test.yml"))
        self.assertFalse(release_guard._run_matches_product_sha(None, REPO, pinned_test, SHA2))
        self.assertFalse(build_manifest._build_run_matches_source(REPO, pinned_build, SHA2))

        core_run = {
            "id": 700,
            "repository": {"full_name": REPO},
            "head_repository": {"full_name": REPO},
            "path": ".github/workflows/torturer_core.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA2,
            "run_attempt": 1,
            "status": "completed",
            "conclusion": "success",
        }

        def api(endpoint):
            if f"torturer_core.yml/runs?head_sha={SHA2}" in endpoint:
                return {"workflow_runs": [core_run]}
            if f"torturer_cli.yml/runs?head_sha={SHA2}" in endpoint:
                return {"workflow_runs": [pinned_cli]}
            if "torturer_cli.yml/runs?branch=main&event=workflow_dispatch" in endpoint:
                return {"workflow_runs": [pinned_cli]}
            if endpoint.startswith(f"repos/{REPO}/compare/{SHA2}..."):
                return _compare_ok(SHA2)
            if endpoint.startswith(f"repos/{REPO}/actions/runs/700/jobs"):
                return {"jobs": [
                    {"name": name, "status": "completed", "conclusion": "success"}
                    for name in (
                        "Core / linux", "Core / linux-arm", "Core / windows",
                        "Core / macos", "Core / android", "Fast behavioral tests",
                    )
                ]}
            raise AssertionError(endpoint)

        with self.assertRaisesRegex(ValueError, "no trusted run"):
            require_hosted_suites.require_hosted_suites(REPO, SHA2, api)
        self.assertIsNone(build_change_summary.successful_cli_run(api, REPO, SHA2))

    def test_download_artifact_accepts_pinned_selection_and_rejects_mismatched_run_head(self):
        archive_buffer = io.BytesIO()
        with zipfile.ZipFile(archive_buffer, "w") as zipped:
            zipped.writestr("package.deb", b"deb bytes")
        archive_bytes = archive_buffer.getvalue()
        digest = "sha256:" + hashlib.sha256(archive_bytes).hexdigest()

        version = "1.6.0"
        required = set(build_manifest.required_artifacts(version))
        inventory = {}
        jobs_by_attempt = {1: []}
        job_id = 10
        seen_jobs = set()
        for group, mapping in package_readiness.PACKAGES.items():
            for logical, producer in mapping.items():
                inventory[logical] = {
                    "id": job_id * 100,
                    "name": logical,
                    "digest": digest if logical == "dobbyVPN-linux.deb" else "sha256:" + ("c" * 64),
                    "expired": False,
                    "size_in_bytes": 123,
                    "workflow_run": {"id": 55, "head_sha": SHA2},
                }
                if producer not in seen_jobs:
                    seen_jobs.add(producer)
                    jobs_by_attempt[1].append({
                        "id": job_id,
                        "name": producer,
                        "status": "completed",
                        "conclusion": "success",
                    })
                    job_id += 1
        for missing in required - set(inventory):
            inventory[missing] = {
                "id": 9999,
                "name": missing,
                "digest": "sha256:" + ("d" * 64),
                "expired": False,
                "size_in_bytes": 1,
                "workflow_run": {"id": 55, "head_sha": SHA2},
            }
        if build_manifest.APPLE_PRODUCER not in seen_jobs:
            jobs_by_attempt[1].append({
                "id": 88,
                "name": build_manifest.APPLE_PRODUCER,
                "status": "completed",
                "conclusion": "success",
            })

        build = {"run_id": 55, "run_attempt": 1, "source_sha": SHA1}
        selected = package_readiness.select_group(build, inventory, jobs_by_attempt, "linux", run_head_sha=SHA2)
        deb_id = selected["dobbyVPN-linux.deb"]["id"]
        self.assertEqual(selected["dobbyVPN-linux.deb"]["run_head_sha"], SHA2)

        def run_download(head_sha, destination, selection_override=None):
            attempt_payload = json.dumps({"id": 55, "run_attempt": 1}).encode("utf-8")
            metadata_payload = json.dumps([{
                "artifacts": [{
                    "id": deb_id,
                    "name": "dobbyVPN-linux.deb",
                    "expired": False,
                    "digest": digest,
                    "workflow_run": {"head_sha": head_sha},
                }],
            }]).encode("utf-8")
            calls = 0

            def fake_run(command, **kwargs):
                nonlocal calls
                calls += 1
                if calls == 1:
                    return subprocess.CompletedProcess(command, 0, stdout=attempt_payload, stderr=b"")
                if calls == 2:
                    return subprocess.CompletedProcess(command, 0, stdout=metadata_payload, stderr=b"")
                if calls == 3:
                    kwargs["stdout"].write(archive_bytes)
                    return subprocess.CompletedProcess(command, 0)
                raise AssertionError(command)

            packages = selection_override if selection_override is not None else selected
            with mock.patch.dict("os.environ", {"DOBBY_BUILD_PACKAGES": json.dumps(packages)}), \
                    mock.patch.object(download_artifact.subprocess, "run", side_effect=fake_run):
                download_artifact.download_artifact("55", "dobbyVPN-linux.deb", str(destination), REPO)
            return calls

        with tempfile.TemporaryDirectory() as tmp:
            dst = Path(tmp) / "ok"
            self.assertEqual(run_download(SHA2, dst), 3)
            self.assertEqual((dst / "package.deb").read_bytes(), b"deb bytes")
            for bad_head in (SHA1, SHA0):
                with self.subTest(bad_head=bad_head), \
                        self.assertRaisesRegex(SystemExit, "differs from package readiness selection"):
                    run_download(bad_head, Path(tmp) / f"bad-{bad_head[:6]}")

    def test_torturer_cli_scope_checkout_uses_truthy_depth_for_pinned_dispatch(self):
        workflow_path = Path(__file__).resolve().parents[1] / "workflows" / "torturer_cli.yml"
        workflow = yaml.load(workflow_path.read_text(encoding="utf-8"), Loader=yaml.BaseLoader)
        checkout = next(
            step for step in workflow["jobs"]["scope"]["steps"]
            if step.get("name") == "Check out candidate"
        )
        self.assertEqual(
            checkout["with"]["fetch-depth"],
            "${{ github.event_name == 'workflow_dispatch' && inputs.source_sha != '' && '0' || '1' }}",
        )
        for job_name in ("start_vpn", "stop_vpn"):
            job_checkout = workflow["jobs"][job_name]["steps"][0]
            self.assertEqual(
                job_checkout["with"]["ref"],
                "${{ github.event.pull_request.head.sha || github.sha }}",
                job_name,
            )
        cli_steps = workflow["jobs"]["cli"]["steps"]
        self.assertEqual(
            cli_steps[0]["with"]["ref"],
            "${{ github.event.pull_request.head.sha || github.sha }}",
        )
        self.assertEqual(
            cli_steps[0]["with"]["fetch-depth"],
            "${{ github.event_name == 'workflow_dispatch' && inputs.source_sha != '' && '0' || '1' }}",
        )
        private_idx = next(i for i, s in enumerate(cli_steps) if s.get("uses") == "./.github/actions/private-torturer")
        stage_idx = next(i for i, s in enumerate(cli_steps) if s.get("name") == "Stage verified launcher outside candidate checkout")
        detach_idx = next(i for i, s in enumerate(cli_steps) if s.get("name") == "Resolve and verify target main commit")
        self.assertLess(private_idx, stage_idx)
        self.assertLess(stage_idx, detach_idx)

    def test_require_hosted_suites_rejects_newer_failed_or_running_pinned_cli_over_older_green_exact_run(self):
        core_run = {
            "id": 300,
            "repository": {"full_name": REPO},
            "head_repository": {"full_name": REPO},
            "path": ".github/workflows/torturer_core.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA1,
            "run_attempt": 1,
            "status": "completed",
            "conclusion": "success",
        }
        exact_cli = {
            "id": 400,
            "repository": {"full_name": REPO},
            "head_repository": {"full_name": REPO},
            "path": ".github/workflows/torturer_cli.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA1,
            "display_title": "Torturer CLI",
            "run_attempt": 1,
            "status": "completed",
            "conclusion": "success",
        }
        pinned_runs = [{
            "id": 401,
            "repository": {"full_name": REPO},
            "head_repository": {"full_name": REPO},
            "path": ".github/workflows/torturer_cli.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA2,
            "display_title": f"Torturer CLI ({SHA1})",
            "run_attempt": 1,
            "status": "completed",
            "conclusion": "failure",
        }]
        cli_jobs = {"jobs": [
            {"name": name, "status": "completed", "conclusion": "success"}
            for name in (
                "start_vpn", "stop_vpn", "cli / linux",
                "cli / android", "cli / windows", "Live CLI behavioral tests",
            )
        ]}

        def api(endpoint):
            if f"torturer_core.yml/runs?head_sha={SHA1}" in endpoint:
                return {"workflow_runs": [core_run]}
            if f"torturer_cli.yml/runs?head_sha={SHA1}" in endpoint:
                return {"workflow_runs": [exact_cli]}
            if "torturer_cli.yml/runs?branch=main&event=workflow_dispatch" in endpoint:
                return {"workflow_runs": [exact_cli, *pinned_runs]}
            if endpoint.startswith(f"repos/{REPO}/compare/{SHA1}..."):
                return _compare_ok(SHA1)
            if endpoint.startswith(f"repos/{REPO}/actions/runs/300/jobs"):
                return {"jobs": [
                    {"name": name, "status": "completed", "conclusion": "success"}
                    for name in (
                        "Core / linux", "Core / linux-arm", "Core / windows",
                        "Core / macos", "Core / android", "Fast behavioral tests",
                    )
                ]}
            if any(f"/actions/runs/{rid}/jobs" in endpoint for rid in (400, 401, 402)):
                return cli_jobs
            raise AssertionError(endpoint)

        with self.assertRaisesRegex(ValueError, "torturer_cli.yml: required checks are not green"):
            require_hosted_suites.require_hosted_suites(REPO, SHA1, api)

        pinned_runs[0]["status"] = "in_progress"
        pinned_runs[0]["conclusion"] = None
        with self.assertRaisesRegex(ValueError, "torturer_cli.yml: required checks are not green"):
            require_hosted_suites.require_hosted_suites(REPO, SHA1, api)

        pinned_runs.append({
            **pinned_runs[0],
            "id": 402,
            "status": "completed",
            "conclusion": "success",
        })
        self.assertEqual(
            require_hosted_suites.require_hosted_suites(REPO, SHA1, api),
            {"torturer_core.yml": 300, "torturer_cli.yml": 402},
        )

    def test_require_hosted_suites_fails_closed_when_compare_errors_with_older_green_exact_run(self):
        core_run = {
            "id": 300,
            "repository": {"full_name": REPO},
            "head_repository": {"full_name": REPO},
            "path": ".github/workflows/torturer_core.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA1,
            "run_attempt": 1,
            "status": "completed",
            "conclusion": "success",
        }
        exact_cli = {
            "id": 400,
            "repository": {"full_name": REPO},
            "head_repository": {"full_name": REPO},
            "path": ".github/workflows/torturer_cli.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA1,
            "display_title": "Torturer CLI",
            "run_attempt": 1,
            "status": "completed",
            "conclusion": "success",
        }
        failed_pinned_cli = {
            "id": 401,
            "repository": {"full_name": REPO},
            "head_repository": {"full_name": REPO},
            "path": ".github/workflows/torturer_cli.yml@refs/heads/main",
            "event": "workflow_dispatch",
            "head_branch": "main",
            "head_sha": SHA2,
            "display_title": f"Torturer CLI ({SHA1})",
            "run_attempt": 1,
            "status": "completed",
            "conclusion": "failure",
        }

        def make_api(compare_response):
            def api(endpoint):
                if f"torturer_core.yml/runs?head_sha={SHA1}" in endpoint:
                    return {"workflow_runs": [core_run]}
                if f"torturer_cli.yml/runs?head_sha={SHA1}" in endpoint:
                    return {"workflow_runs": [exact_cli]}
                if "torturer_cli.yml/runs?branch=main&event=workflow_dispatch" in endpoint:
                    return {"workflow_runs": [exact_cli, failed_pinned_cli]}
                if endpoint.startswith(f"repos/{REPO}/compare/"):
                    return compare_response(endpoint)
                if endpoint.startswith(f"repos/{REPO}/actions/runs/300/jobs"):
                    return {"jobs": [
                        {"name": name, "status": "completed", "conclusion": "success"}
                        for name in (
                            "Core / linux", "Core / linux-arm", "Core / windows",
                            "Core / macos", "Core / android", "Fast behavioral tests",
                        )
                    ]}
                if endpoint.startswith(f"repos/{REPO}/actions/runs/400/jobs"):
                    return {"jobs": [
                        {"name": name, "status": "completed", "conclusion": "success"}
                        for name in (
                            "start_vpn", "stop_vpn", "cli / linux",
                            "cli / android", "cli / windows", "Live CLI behavioral tests",
                        )
                    ]}
                raise AssertionError(endpoint)
            return api

        def fail_main(_endpoint):
            raise OSError("compare outage")

        def fail_head(endpoint):
            if endpoint.endswith(f"...{SHA2}"):
                raise OSError("compare outage")
            return _compare_ok(SHA1)

        with self.assertRaisesRegex(OSError, "compare outage"):
            require_hosted_suites.require_hosted_suites(REPO, SHA1, make_api(fail_main))
        with self.assertRaisesRegex(OSError, "compare outage"):
            require_hosted_suites.require_hosted_suites(REPO, SHA1, make_api(fail_head))
        with self.assertRaisesRegex(ValueError, "invalid GitHub compare response"):
            require_hosted_suites.require_hosted_suites(REPO, SHA1, make_api(lambda _e: {}))

    def test_standalone_torturer_sha_dispatches_never_qualify_product_or_release(self):
        for wf, title in (
            ("torturer_core.yml", f"Torturer Core (torturer@{SHA2})"),
            ("torturer_cli.yml", f"Torturer CLI (torturer@{SHA2})"),
        ):
            standalone_run = {
                "id": 910,
                "repository": {"full_name": REPO},
                "head_repository": {"full_name": REPO},
                "path": f".github/workflows/{wf}@refs/heads/main",
                "event": "workflow_dispatch",
                "head_branch": "main",
                "head_sha": SHA1,
                "display_title": title,
                "run_attempt": 1,
                "status": "completed",
                "conclusion": "success",
            }
            self.assertFalse(
                require_hosted_suites.is_trusted_hosted_run(
                    standalone_run, REPO, SHA1, wf, main_ancestor_verified=True,
                ),
                wf,
            )


if __name__ == "__main__":
    unittest.main()
