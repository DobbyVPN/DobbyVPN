"""Regression tests for DobbyVPN PR CI scope selection and workflow gating."""

from __future__ import annotations

import hashlib
import io
import json
from pathlib import Path
import sys
import unittest

import yaml

SCRIPT_DIR = Path(__file__).resolve().parent
REPO_ROOT = SCRIPT_DIR.parents[1]
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import ci_scope  # noqa: E402


class FakeResponse:
    def __init__(self, payload: object) -> None:
        self._raw = json.dumps(payload).encode("utf-8")

    def read(self) -> bytes:
        return self._raw

    def __enter__(self) -> FakeResponse:
        return self

    def __exit__(self, *_exc: object) -> None:
        return None


class CIScopeClassificationTests(unittest.TestCase):
    def test_single_platform_paths_select_only_that_platform(self) -> None:
        cases = [
            (["ui/android/app/src/MainActivity.kt"], "platforms", "android-only", ("android",)),
            (["ui/apple/macos/App.swift"], "platforms", "apple-only", ("apple",)),
            (["ui/windows/DobbyVPN.Windows/MainWindow.xaml.cs"], "platforms", "windows-only", ("windows",)),
            (["ui/linux/installer/postinst"], "platforms", "linux-only", ("linux",)),
            (["ui/android/app/src/MainActivity.kt", "README.md", "docs/guide.markdown"], "platforms", "android-only", ("android",)),
        ]
        for paths, scope, reason, platforms in cases:
            with self.subTest(paths=paths):
                sel = ci_scope.classify_paths_detail(paths)
                self.assertEqual((sel.scope, sel.reason, sel.platforms), (scope, reason, platforms))

    def test_mixed_platform_union_skips_untouched_platforms(self) -> None:
        sel = ci_scope.classify_paths_detail([
            "ui/android/app/src/MainActivity.kt",
            "ui/windows/DobbyVPN.Windows/MainWindow.xaml.cs",
            "docs/notes.md",
        ])
        self.assertEqual(sel.scope, "platforms")
        self.assertEqual(sel.reason, "android+windows")
        self.assertEqual(sel.platforms, ("android", "windows"))
        outputs = sel.github_outputs()
        self.assertEqual(outputs["run_android"], "true")
        self.assertEqual(outputs["run_windows"], "true")
        self.assertEqual(outputs["run_apple"], "false")
        self.assertEqual(outputs["run_linux"], "false")
        self.assertEqual(outputs["run_shared"], "false")

    def test_mixed_change_touching_apple_includes_apple_only_with_peers(self) -> None:
        sel = ci_scope.classify_paths_detail([
            "ui/windows/DobbyVPN.Windows/App.xaml.cs",
            "ui/apple/ios/SceneDelegate.swift",
        ])
        self.assertEqual(sel.scope, "platforms")
        self.assertEqual(sel.reason, "apple+windows")
        self.assertEqual(sel.platforms, ("apple", "windows"))
        self.assertTrue(sel.includes("apple"))
        self.assertTrue(sel.includes("windows"))
        self.assertFalse(sel.includes("android"))
        self.assertFalse(sel.includes("linux"))

    def test_all_four_platforms_collapse_to_full(self) -> None:
        sel = ci_scope.classify_paths_detail([
            "ui/android/a.kt",
            "ui/apple/b.swift",
            "ui/linux/installer/postinst",
            "ui/windows/DobbyVPN.Windows/App.xaml",
        ])
        self.assertEqual(sel.scope, "full")
        self.assertEqual(sel.reason, "all-platforms")
        self.assertEqual(sel.platforms, ci_scope.ALL_PLATFORMS)

    def test_shared_core_ci_contract_and_unresolved_pin_fail_closed_to_full(self) -> None:
        shared_cases = [
            ["core/tunnel/tunnel.go"],
            ["ui/android/app/Main.kt", "core/routing/plan.go"],
            [".github/workflows/ci.yml"],
            [".github/scripts/ci_scope.py"],
            [".github/torturer-revision"],
            ["global.json"],
            [".go-version"],
            ["publishing/fastlane/Fastfile"],
            ["ui/windows/DobbyVPN.Windows/SessionProtocol.cs"],
            ["ui/windows/DobbyVPN.Windows/Snapshot.cs"],
            ["ui/windows/DobbyVPN.Windows/DesktopControlDiagnostics.cs"],
            ["unknown-root-file.txt"],
        ]
        for paths in shared_cases:
            with self.subTest(paths=paths):
                sel = ci_scope.classify_paths_detail(paths)
                self.assertEqual(sel.scope, "full")
                self.assertEqual(sel.reason, "shared-path")
                self.assertTrue(sel.run_shared)

    def test_empty_and_invalid_paths_fail_closed(self) -> None:
        self.assertEqual(ci_scope.classify_paths_detail([]), ci_scope.full_scope("no-changed-files"))
        for bad in ("/ui/android/a.kt", "ui\\android\\a.kt", "ui/android/../core/a.go", ""):
            with self.subTest(bad=bad):
                sel = ci_scope.classify_paths_detail([bad])
                self.assertEqual(sel.scope, "full")
                self.assertEqual(sel.reason, "unrecognized-path")

    def test_markdown_and_version_bump_light_paths_preserved(self) -> None:
        md = ci_scope.classify_pull_request_files_detail([
            {"filename": "README.md", "status": "modified"},
            {"filename": "docs/arch.markdown", "status": "added"},
        ])
        self.assertEqual(md, ci_scope.ScopeSelection("light", "markdown-only", ()))

        bump = ci_scope.classify_pull_request_files_detail([
            {"filename": "VERSION", "status": "modified", "patch": "@@ -1 +1 @@\n-1.6.0\n+1.6.1\n"},
            {
                "filename": "ui/android/gradle.properties",
                "status": "modified",
                "additions": 2,
                "deletions": 2,
                "changes": 4,
                "patch": "@@ -1,2 +1,2 @@\n-versionName=1.6.0\n-versionCode=10600\n+versionName=1.6.1\n+versionCode=10601\n",
            },
        ])
        self.assertEqual(bump, ci_scope.ScopeSelection("light", "version-bump-only", ()))

        # Non-version edit to ui/android/gradle.properties narrows to android rather than light.
        gradle_edit = ci_scope.classify_pull_request_files_detail([
            {
                "filename": "ui/android/gradle.properties",
                "status": "modified",
                "additions": 1,
                "deletions": 1,
                "changes": 2,
                "patch": "@@ -5 +5 @@\n-org.gradle.jvmargs=-Xmx2g\n+org.gradle.jvmargs=-Xmx3g\n",
            },
        ])
        self.assertEqual(gradle_edit, ci_scope.ScopeSelection("platforms", "android-only", ("android",)))

    def test_deletions_and_both_sides_of_renames_are_accounted_for(self) -> None:
        # Deletion in Apple UI still selects Apple.
        deleted = ci_scope.classify_pull_request_files_detail([
            {"filename": "ui/apple/ios/Legacy.swift", "status": "removed"},
        ])
        self.assertEqual(deleted, ci_scope.ScopeSelection("platforms", "apple-only", ("apple",)))

        # Rename across platforms runs union of both platforms.
        cross_rename = ci_scope.classify_pull_request_files_detail([
            {
                "filename": "ui/windows/DobbyVPN.Windows/Copied.cs",
                "previous_filename": "ui/android/app/Old.kt",
                "status": "renamed",
            },
        ])
        self.assertEqual(cross_rename, ci_scope.ScopeSelection("platforms", "android+windows", ("android", "windows")))

        # Rename involving shared path fails closed to full.
        shared_rename = ci_scope.classify_pull_request_files_detail([
            {
                "filename": "ui/android/app/Moved.kt",
                "previous_filename": "core/common/Old.go",
                "status": "renamed",
            },
        ])
        self.assertEqual(shared_rename, ci_scope.full_scope("shared-path"))

        # Deleting VERSION is not a version-bump-only light PR.
        deleted_version = ci_scope.classify_pull_request_files_detail([
            {"filename": "VERSION", "status": "removed", "patch": "@@ -1 +0,0 @@\n-1.6.0\n"},
        ])
        self.assertEqual(deleted_version, ci_scope.full_scope("shared-path"))

    def test_api_failure_or_mismatch_fails_closed(self) -> None:
        def failing_opener(_req: object, timeout: int = 15) -> FakeResponse:
            raise OSError("network unreachable")

        sel = ci_scope.select_pull_request_scope_detail(
            "DobbyVPN/DobbyVPN",
            768,
            "tok",
            expected_head_sha="a" * 40,
            expected_base_sha="b" * 40,
            expected_changed_files=1,
            opener=failing_opener,
        )
        self.assertEqual(sel, ci_scope.full_scope("file-list-incomplete"))

    def test_truncated_file_list_fails_closed(self) -> None:
        head, base = "a" * 40, "b" * 40
        for expected_count, page_files in (
            (2, [{"filename": "ui/android/a.kt", "status": "modified"}]),
            (1, []),
        ):
            metadata = {"head": {"sha": head}, "base": {"sha": base}, "changed_files": expected_count}

            def truncated_opener(req: object, timeout: int = 15, meta=metadata, files=page_files) -> FakeResponse:
                if req.full_url.endswith("/pulls/768"):
                    return FakeResponse(meta)
                return FakeResponse(files)

            sel = ci_scope.select_pull_request_scope_detail(
                "DobbyVPN/DobbyVPN",
                768,
                "tok",
                expected_head_sha=head,
                expected_base_sha=base,
                expected_changed_files=expected_count,
                opener=truncated_opener,
            )
            self.assertEqual(sel, ci_scope.full_scope("file-list-incomplete"))

    def test_step_summary_contains_scope_platforms_and_reason(self) -> None:
        summary = ci_scope.format_step_summary(
            ci_scope.ScopeSelection("platforms", "android+windows", ("android", "windows")),
            workflow_label="CI",
        )
        self.assertIn("`platforms`", summary)
        self.assertIn("`android, windows`", summary)
        self.assertIn("`android+windows`", summary)


class WorkflowBootstrapAndGateTests(unittest.TestCase):
    def _step_run(self, workflow_name: str, job_name: str, step_name: str) -> str:
        wf = yaml.load(
            (REPO_ROOT / ".github/workflows" / workflow_name).read_text(encoding="utf-8"),
            Loader=yaml.BaseLoader,
        )
        return next(
            step["run"]
            for step in wf["jobs"][job_name]["steps"]
            if step.get("name") == step_name
        )

    def test_workflow_bootstrap_digests_and_markers_match_ci_scope(self) -> None:
        digest = hashlib.sha256(
            (SCRIPT_DIR / "ci_scope.py").read_bytes().replace(b"\r\n", b"\n")
        ).hexdigest()
        marker = f"TORTURER_CORE_SCOPE_VERSION = {ci_scope.TORTURER_CORE_SCOPE_VERSION}"
        for name in ("ci.yml", "torturer_core.yml", "torturer_cli.yml"):
            text = (REPO_ROOT / ".github/workflows" / name).read_text(encoding="utf-8")
            with self.subTest(workflow=name):
                self.assertIn(f"'ci_scope.py': '{digest}'", text)
                self.assertIn(marker, text)
                yaml.load(text, Loader=yaml.BaseLoader)

    def test_complete_ci_gate_accepts_selected_union_and_rejects_cancelled_or_spoofed(self) -> None:
        import subprocess, tempfile

        script = self._step_run("ci.yml", "complete_ci", "Require every selected CI job")
        base_env = {
            "PATH": "/usr/bin:/bin",
            "CI_SCOPE": "platforms",
            "CI_SCOPE_REASON": "android+windows",
            "CI_PLATFORMS": "android,windows",
            "RUN_SHARED": "false",
            "RUN_ANDROID": "true",
            "RUN_APPLE": "false",
            "RUN_LINUX": "false",
            "RUN_WINDOWS": "true",
            "DEPENDENCY_SCAN_RESULT": "success",
            "VERSION_METADATA_RESULT": "success",
            "CI_SCOPE_RESULT": "success",
            "GO_BUILD_RESULT": "skipped",
            "WINDOWS_UI_BUILD_RESULT": "success",
            "ANDROID_LINT_RESULT": "success",
            "LINT_GO_RESULT": "skipped",
            "APPLE_RESULT": "skipped",
            "SECURITY_RESULT": "success",
            "ACTIONLINT_RESULT": "success",
            "ANDROID_BUILD_RESULT": "success",
        }
        with tempfile.TemporaryDirectory() as tmp:
            summary = Path(tmp) / "summary.md"
            ok = subprocess.run(
                ["bash", "-c", script],
                env={**base_env, "GITHUB_STEP_SUMMARY": str(summary)},
                capture_output=True,
                text=True,
                check=False,
            )
            self.assertEqual(ok.returncode, 0, ok.stderr)
            self.assertIn("android,windows", summary.read_text(encoding="utf-8"))
            self.assertIn("android+windows", summary.read_text(encoding="utf-8"))

        # Cancelled required job must still fail Complete CI.
        cancelled = subprocess.run(
            ["bash", "-c", script],
            env={**base_env, "WINDOWS_UI_BUILD_RESULT": "cancelled"},
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertNotEqual(cancelled.returncode, 0)

        # Unselected job that unexpectedly failed instead of skipping must fail.
        spoofed = subprocess.run(
            ["bash", "-c", script],
            env={**base_env, "APPLE_RESULT": "failure"},
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertNotEqual(spoofed.returncode, 0)

        # Mismatched platforms label vs booleans must fail.
        mismatch = subprocess.run(
            ["bash", "-c", script],
            env={**base_env, "CI_PLATFORMS": "android"},
            capture_output=True,
            text=True,
            check=False,
        )
        self.assertNotEqual(mismatch.returncode, 0)

    def test_torturer_cli_gate_allows_apple_only_skip_and_rejects_other_unselected(self) -> None:
        import subprocess

        script = self._step_run("torturer_cli.yml", "required", "Require all selected CLI jobs")
        apple_skip = {
            "PATH": "/usr/bin:/bin",
            "SCOPE_RESULT": "success",
            "SELECTED": "false",
            "CI_SCOPE": "platforms",
            "CI_SCOPE_REASON": "apple-only",
            "CI_PLATFORMS": "apple",
            "START_RESULT": "skipped",
            "CLI_RESULT": "skipped",
            "STOP_RESULT": "skipped",
        }
        self.assertEqual(
            subprocess.run(["bash", "-c", script], env=apple_skip, capture_output=True, check=False).returncode,
            0,
        )
        # Android-only cannot skip CLI!
        bad_skip = {**apple_skip, "CI_SCOPE_REASON": "android-only", "CI_PLATFORMS": "android"}
        self.assertNotEqual(
            subprocess.run(["bash", "-c", script], env=bad_skip, capture_output=True, check=False).returncode,
            0,
        )


if __name__ == "__main__":
    unittest.main()
