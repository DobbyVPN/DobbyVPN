"""Offline behavior checks at the REST transport and report boundary."""

import base64
from email.message import Message
from http import HTTPStatus
import io
import json
from pathlib import Path
import runpy
import tempfile
import unittest
from urllib.parse import parse_qs, urlsplit
from urllib.request import HTTPSHandler
from urllib.response import addinfourl
from unittest.mock import patch
import zipfile

from github import API, ARTIFACT, WORKFLOW, GitHub, Inconclusive
from monitor import OUTLINE, OUTLINE_REPO, XRAY, XRAY_REPO, main, markdown, report

PRODUCT_REPO = "DobbyVPN/DobbyVPN"
FORK = "DobbyVPN/outline-sdk-dbby"
PRODUCT_SHA = "9e8e3f02c5d8267d0d7a1d2f04d61222c896b102"
NOVEMBER = "676eaf66f8f0" + "1" * 28
JULY = "2" * 40
NEWER = "3" * 40
MERGE_BASE = "4" * 40
ROOT_PIN = "5" * 40
ROOT_UPSTREAM = "6" * 40
X_PIN = "7" * 40
X_NEXT = "106e9602" + "8" * 32
X_UPSTREAM = "9" * 40
ANNOTATED = "703c5174" + "a" * 32
XRAY_TAG = "v26.11.9"
ROOT_TAG = "v0.1.0-dbby.1"
X_TAG = "x/v0.3.0-dbby.4"
NOVEMBER_VERSION = "v1.260327.1-0.20261109052709-676eaf66f8f0"
FIXTURE_GO_MOD = f"""module example.invalid/product

go 1.27.5

require (
    {XRAY} {NOVEMBER_VERSION}
    {OUTLINE} v0.1.0
    {OUTLINE}/x v0.3.0
)

replace {OUTLINE} => github.com/{FORK} {ROOT_TAG}
replace {OUTLINE}/x => github.com/{FORK}/x v0.3.0-dbby.3
"""


class Fixture:
    """Fixed Go pins and synthetic GitHub responses."""

    def __init__(self):
        self.payloads = {}
        self.calls = []
        self.archives = {}
        self.put(self.history_path, {"workflow_runs": []})
        self.modules = FIXTURE_GO_MOD

        self.release(XRAY_REPO, XRAY_TAG)
        self.release(XRAY_REPO, "v26.12.1", prerelease=True)
        self.release(XRAY_REPO, "v26.12.2", draft=True)
        self.tag(XRAY_REPO, XRAY_TAG, NOVEMBER)
        self.tag(OUTLINE_REPO, "v0.1.1", ROOT_UPSTREAM)
        self.tag(OUTLINE_REPO, "x/v0.4.0", X_UPSTREAM)
        self.tag(OUTLINE_REPO, "x/v0.9.0-rc.1", NEWER)
        self.release(OUTLINE_REPO, "x/v0.8.0", prerelease=True)
        self.tag(OUTLINE_REPO, "x/v0.8.0", NEWER)
        self.tag(FORK, ROOT_TAG, ROOT_PIN)
        self.tag(FORK, "x/v0.3.0-dbby.3", X_PIN)
        self.tag(FORK, X_TAG, X_NEXT, annotated=ANNOTATED)
        self.compare(OUTLINE_REPO, ROOT_PIN, ROOT_UPSTREAM, "diverged", pin_repo=FORK)
        self.compare(OUTLINE_REPO, X_PIN, X_UPSTREAM, "diverged", pin_repo=FORK)
        self.compare(FORK, X_PIN, X_NEXT, "ahead")
        self.mod(XRAY_REPO, NOVEMBER, XRAY)
        self.mod(FORK, ROOT_PIN, OUTLINE)
        self.mod(FORK, X_NEXT, f"{OUTLINE}/x", path="x/go.mod")
        self.mod(OUTLINE_REPO, ROOT_UPSTREAM, OUTLINE)
        self.mod(OUTLINE_REPO, X_UPSTREAM, f"{OUTLINE}/x", path="x/go.mod")
        self.put(f"/repos/{XRAY_REPO}/commits/{NOVEMBER[:12]}", {"sha": NOVEMBER})
        self.related(X_TAG, [{"number": 854, "state": "open"}, {
            "number": 870, "state": "closed", "pull_request": {},
        }])

    @property
    def history_path(self):
        return f"/repos/{PRODUCT_REPO}/actions/workflows/{WORKFLOW}/runs"

    def put(self, path, body, *, status=200, headers=None, query=None):
        self.payloads[path, query] = (status, headers or {}, json.dumps(body).encode())

    def release(self, repo, name, *, draft=False, prerelease=False):
        path = f"/repos/{repo}/releases"
        releases = json.loads(self.payloads.get((path, None), (0, {}, b"[]"))[2])
        releases.append({"tag_name": name, "draft": draft, "prerelease": prerelease})
        self.put(path, releases)

    def tag(self, repo, name, sha, *, annotated=None):
        path = f"/repos/{repo}/tags"
        tags = json.loads(self.payloads.get((path, None), (0, {}, b"[]"))[2])
        tags.append({"name": name, "commit": {"sha": sha}})
        self.put(path, tags)
        target = {"type": "commit", "sha": sha}
        if annotated:
            self.put(f"/repos/{repo}/git/tags/{annotated}", {"sha": annotated, "object": target})
            target = {"type": "tag", "sha": annotated}
        self.put(f"/repos/{repo}/git/ref/tags/{name}", {"ref": f"refs/tags/{name}", "object": target})

    def compare(self, repo, pin, candidate, relation, *, pin_repo=None):
        base, head = pin, candidate
        if pin_repo:
            base = f"{pin_repo.split('/')[0]}:{pin}"
            head = f"{repo.split('/')[0]}:{candidate}"
        path = f"/repos/{repo}/compare/{base}...{head}"
        ahead, behind, merge_base = {
            "ahead": (1, 0, pin), "behind": (0, 1, candidate), "diverged": (3, 2, MERGE_BASE),
        }[relation]
        self.put(path, {"status": relation, "ahead_by": ahead, "behind_by": behind,
                        "base_commit": {"sha": pin}, "merge_base_commit": {"sha": merge_base}})
        return path

    def mod(self, repo, sha, module, *, path="go.mod", go="1.26.0"):
        content = f"module {module}\n\ngo {go}\n"
        if path == "x/go.mod":
            content += f"\nrequire {OUTLINE} v0.1.0\n"
        self.put(f"/repos/{repo}/contents/{path}", {
            "type": "file", "encoding": "base64", "content": base64.b64encode(content.encode()).decode(),
        }, query=sha)

    def related(self, tag, items):
        self.put("/search/issues", {"total_count": len(items), "items": items},
                 query=f'repo:{PRODUCT_REPO} in:title,body "{tag}"')

    def history(self, previous, *, expired=False, updated_at="2026-12-23T12:00:00Z"):
        run_id, attempt = previous["run_id"], previous["run_attempt"]
        record = {"id": run_id, "head_branch": "main", "event": "schedule", "status": "completed",
                  "run_attempt": attempt, "head_sha": previous["product_sha"], "updated_at": updated_at}
        self.put(self.history_path, {"workflow_runs": [record]})
        self.put(f"/repos/{PRODUCT_REPO}/actions/runs/{run_id}/attempts/{attempt}", record)
        artifact_id = run_id * 100 + attempt
        self.put(f"/repos/{PRODUCT_REPO}/actions/runs/{run_id}/artifacts",
                 {"total_count": 1, "artifacts": [{"id": artifact_id, "expired": expired}]},
                 query=f"{ARTIFACT}-{attempt}")
        data_url = f"https://artifacts.example.invalid/archive/{artifact_id}"
        self.put(f"/repos/{PRODUCT_REPO}/actions/artifacts/{artifact_id}/zip", {}, status=302,
                 headers={"Location": data_url})
        output = io.BytesIO()
        with zipfile.ZipFile(output, "w") as archive:
            archive.writestr("dependency-monitor.json", json.dumps(previous))
        self.archives[data_url] = output.getvalue()
        return record

    def transport(self, url, headers, *, timeout=None):
        if url in self.archives:
            if headers:
                raise AssertionError("artifact redirect received GitHub headers")
            return 200, {}, self.archives[url]
        if not url.startswith(API + "/"):
            raise AssertionError(f"unexpected API host: {url}")
        route = urlsplit(url)
        self.calls.append(route.path)
        query = parse_qs(route.query)
        key = next((query[k][0] for k in ("ref", "q", "name", "page", "status") if k in query), None)
        if (route.path, key) in self.payloads:
            return self.payloads[route.path, key]
        if (route.path, None) in self.payloads:
            return self.payloads[route.path, None]
        if route.path == "/search/issues":
            return 200, {}, b'{"total_count":0,"items":[]}'
        if route.path.endswith("/releases"):
            return 200, {}, b"[]"
        raise AssertionError(f"unmodeled request: {route.path}")

    def report(self, run_id=100, run_attempt=1):
        return report(GitHub("fixture-token", self.transport), PRODUCT_REPO, PRODUCT_SHA,
                      run_id, run_attempt, self.modules)

    def xray_pin(self, sha, date, relation):
        version = f"v1.260327.1-0.{date}-{sha[:12]}"
        self.modules = self.modules.replace(NOVEMBER_VERSION, version)
        self.put(f"/repos/{XRAY_REPO}/commits/{sha[:12]}", {"sha": sha})
        self.compare(XRAY_REPO, sha, NOVEMBER, relation)


def row(data, module, channel):
    return next(row for row in data["dependencies"] if row["module"] == module and row["channel"] == channel)


def xray(data):
    return row(data, XRAY, "xray-stable")


def outline_x(data):
    return row(data, f"{OUTLINE}/x", "fork")


class MonitorBehavior(unittest.TestCase):
    def test_july_to_november_uses_ancestry_across_version_schemes(self):
        fixture = Fixture()
        fixture.xray_pin(JULY, "20260711012345", "ahead")
        result = xray(fixture.report())
        self.assertEqual((result["status"], result["notification"]), ("update", "first_observation"))
        self.assertEqual((result["pinned"]["sha"], result["candidate"]["sha"]), (JULY, NOVEMBER))
        self.assertEqual(result["candidate"]["tag"], XRAY_TAG)

    def test_current_november_pin_matches_stable_release_despite_different_names(self):
        fixture = Fixture()
        result = xray(fixture.report())
        self.assertEqual(result["status"], "current")
        self.assertEqual(result["pinned"]["version"], NOVEMBER_VERSION)
        self.assertNotIn("notification", result)
        self.assertFalse(any(f"/{XRAY_REPO}/compare/" in call for call in fixture.calls))

    def test_newer_and_divergent_xray_are_distinct(self):
        for relation, expected in (("behind", "pin_newer"), ("diverged", "diverged")):
            with self.subTest(relation=relation):
                fixture = Fixture()
                fixture.xray_pin(NEWER, "20261222012345", relation)
                result = xray(fixture.report())
                self.assertEqual(result["status"], expected)
                self.assertEqual(result["ancestry"]["relation"], relation)

    def test_outline_root_and_x_have_independent_fork_and_upstream_tag_spaces(self):
        data = Fixture().report()
        self.assertEqual(row(data, OUTLINE, "fork")["candidate"]["tag"], ROOT_TAG)
        self.assertEqual(row(data, OUTLINE, "upstream")["candidate"]["tag"], "v0.1.1")
        self.assertEqual(row(data, OUTLINE, "upstream")["status"], "diverged")
        upstream_x = row(data, f"{OUTLINE}/x", "upstream")
        self.assertEqual(upstream_x["candidate"]["tag"], "x/v0.4.0")
        self.assertEqual(upstream_x["status"], "diverged")
        self.assertEqual(upstream_x["compatibility"]["outline_root_requirement"], "v0.1.0")

    def test_outline_x_annotated_tag_without_release_is_update_with_links(self):
        result = outline_x(Fixture().report())
        self.assertEqual(result["candidate"]["publication"], "no-visible-release")
        self.assertTrue(result["candidate"]["hidden_draft_possible"])
        self.assertEqual(result["candidate"]["tag_object_sha"], ANNOTATED)
        self.assertEqual(result["candidate"]["sha"], X_NEXT)
        self.assertEqual(result["status"], "update")
        self.assertEqual(result["ancestry"]["merge_base_sha"], X_PIN)
        self.assertEqual([(i["number"], i["kind"]) for i in result["related"]["items"]],
                         [(854, "issue"), (870, "PR")])

    def test_outline_dbby_prerelease_keeps_the_update_and_marks_it_for_review(self):
        fixture = Fixture()
        fixture.mod(FORK, X_PIN, f"{OUTLINE}/x", path="x/go.mod")
        no_visible_release = fixture.report()
        fixture.history(no_visible_release)
        fixture.release(FORK, X_TAG, prerelease=True)

        data = fixture.report(101)
        result = outline_x(data)
        self.assertEqual((result["candidate"]["tag"], result["status"]), (X_TAG, "update"))
        self.assertEqual(result["candidate"]["publication"], "prerelease")
        self.assertTrue(result["candidate"]["review_required"])
        self.assertNotIn("hidden_draft_possible", result["candidate"])
        self.assertEqual(result["candidate"]["url"], f"https://github.com/{FORK}/releases/tag/{X_TAG}")
        self.assertEqual(result["ancestry"]["merge_base_sha"], X_PIN)
        self.assertEqual(result["notification"], "repeat")
        self.assertEqual(result["finding_key"], outline_x(no_visible_release)["finding_key"])
        summary = markdown(data)
        self.assertIn(f"{X_TAG}</code>]({result['candidate']['url']}) (prerelease)", summary)
        self.assertIn("Human review required: GitHub marks this Outline fork release as a prerelease.", summary)

    def test_drafts_stable_channels_and_mismatched_fork_tags_still_excluded(self):
        fixture = Fixture()
        for name, draft in (("x/v0.3.0-dbby.8", True), ("x/v0.9.0", False)):
            fixture.tag(FORK, name, NEWER)
            fixture.release(FORK, name, draft=draft, prerelease=True)
        # The root tag must be valid in the root module while excluded from x.
        fixture.tag(FORK, "v0.9.0-dbby.1", NEWER)
        fixture.release(FORK, "v0.9.0-dbby.1")
        fixture.compare(FORK, ROOT_PIN, NEWER, "ahead")
        fixture.mod(FORK, NEWER, OUTLINE)
        fixture.tag(OUTLINE_REPO, "x/v0.9.0", NEWER)
        fixture.release(OUTLINE_REPO, "x/v0.9.0", draft=True)
        fixture.tag(XRAY_REPO, "v26.12.1", NEWER)
        fixture.tag(XRAY_REPO, "v26.12.2", NEWER)

        data = fixture.report()
        self.assertEqual(xray(data)["candidate"]["tag"], XRAY_TAG)
        self.assertEqual(xray(data)["candidate"]["publication"], "release")
        self.assertEqual(row(data, f"{OUTLINE}/x", "upstream")["candidate"]["tag"], "x/v0.4.0")
        self.assertEqual(outline_x(data)["candidate"]["tag"], X_TAG)
        self.assertEqual(outline_x(data)["candidate"]["publication"], "no-visible-release")
        self.assertFalse(outline_x(data)["candidate"].get("review_required", False))
        # Prefix/full-tag matching also keeps the unprefixed dbby tag out of x.
        root = row(data, OUTLINE, "fork")
        self.assertEqual(root["candidate"]["tag"], "v0.9.0-dbby.1")

    def test_hidden_drafts_keep_public_outline_tags_with_uncertain_release_visibility(self):
        fixture = Fixture()
        module = f"{OUTLINE}/x"
        fixture.mod(FORK, X_PIN, module, path="x/go.mod")
        fixture.release(FORK, X_TAG, draft=True)
        fixture.release(OUTLINE_REPO, "x/v0.4.0", draft=True)
        visible = fixture.report()
        self.assertEqual(outline_x(visible)["status"], "current")
        self.assertNotIn("candidate", row(visible, module, "upstream"))

        # A read-only release listing omits drafts but still exposes their public tags.
        for repo in (FORK, OUTLINE_REPO):
            path = f"/repos/{repo}/releases"
            releases = json.loads(fixture.payloads[path, None][2])
            fixture.put(path, [release for release in releases if not release["draft"]])
        hidden = fixture.report()
        summary = markdown(hidden)
        for channel, tag, status in (("fork", X_TAG, "update"), ("upstream", "x/v0.4.0", "diverged")):
            with self.subTest(channel=channel):
                result = row(hidden, module, channel)
                self.assertEqual((result["candidate"]["tag"], result["status"]), (tag, status))
                self.assertEqual(result["candidate"]["publication"], "no-visible-release")
                self.assertTrue(result["candidate"]["hidden_draft_possible"])
                self.assertIn(f"{tag}</code>]({result['candidate']['url']}) (no-visible-release)", summary)
        self.assertIn("The GitHub API shows no release for this tag. A draft may be hidden.", summary)

    def test_root_only_update_and_numeric_dbby_order(self):
        fixture = Fixture()
        fixture.tag(FORK, "v0.1.0-dbby.9", NEWER)
        fixture.tag(FORK, "v0.1.0-dbby.10", JULY)
        fixture.compare(FORK, ROOT_PIN, JULY, "ahead")
        fixture.mod(FORK, JULY, OUTLINE)
        fixture.modules = fixture.modules.replace("v0.3.0-dbby.3", "v0.3.0-dbby.4")
        fixture.compare(OUTLINE_REPO, X_NEXT, X_UPSTREAM, "diverged", pin_repo=FORK)
        data = fixture.report()
        root = row(data, OUTLINE, "fork")
        self.assertEqual((root["candidate"]["tag"], root["status"]), ("v0.1.0-dbby.10", "update"))
        self.assertEqual(outline_x(data)["status"], "current")

    def test_exact_replace_overrides_wildcard_and_local_replacement_is_inconclusive(self):
        fixture = Fixture()
        fixture.modules += (f'\nreplace (\n "{OUTLINE}" v0.1.0 => "./local path"\n'
                            f' {OUTLINE}/x v0.8.0 => ./unselected\n)\n')
        data = fixture.report()
        root = row(data, OUTLINE, "upstream")
        self.assertEqual(root["pinned"], {"required_version": "v0.1.0", "replacement": "local"})
        self.assertEqual(root["status"], "inconclusive")
        self.assertEqual(outline_x(data)["pinned"]["version"], "v0.3.0-dbby.3")
        self.assertNotIn("local path", json.dumps(data))

    def test_compatibility_blocks_unqualified_update(self):
        fixture = Fixture()
        fixture.mod(FORK, X_NEXT, "example.invalid/another-module", path="x/go.mod", go="1.28.0")
        result = outline_x(fixture.report())
        self.assertEqual(result["status"], "review")
        self.assertEqual(result["ancestry"]["relation"], "ahead")
        self.assertEqual(len(result["compatibility"]["notes"]), 2)

    def test_go_replace_paths_accept_hex_and_octal_string_escapes(self):
        for escaped in (r'\x64', r'\144'):
            with self.subTest(escape=escaped):
                fixture = Fixture()
                path = f"github.com/{FORK}/x"
                fixture.modules = fixture.modules.replace(
                    path, f'"{path.replace("-dbby", "-" + escaped + "bby")}"',
                )
                data = fixture.report()
                self.assertIsNone(data["input_problem"])
                result = outline_x(data)
                self.assertEqual(result["pinned"]["path"], path)
                self.assertEqual(result["candidate"]["sha"], X_NEXT)
                self.assertEqual(result["status"], "update")

    def test_adjacent_comments_end_unquoted_tokens_but_not_quoted_strings(self):
        from go_mod import parse

        fixture = Fixture()
        fixture.mod(XRAY_REPO, NOVEMBER, XRAY, go='1.26.0//note "')
        self.assertEqual(xray(fixture.report())["status"], "current")
        parsed = parse('require org/pkg v1.2.3//indirect\nreplace org/pkg => "./one//two"//note')
        self.assertEqual(parsed["require"], [["org/pkg", "v1.2.3"]])
        self.assertEqual(parsed["replace"], [["org/pkg", "=>", "./one//two"]])

    def test_candidate_go_mod_rejects_unmatched_quote_but_accepts_comments_and_space(self):
        fixture = Fixture()
        for suffix, expected in (('"', "inconclusive"), ("  \t", "current"),
                                 (' // a literal " belongs to the comment', "current")):
            with self.subTest(suffix=suffix):
                fixture.mod(XRAY_REPO, NOVEMBER, XRAY, go=f"1.26.0{suffix}")
                result = xray(fixture.report())
                self.assertEqual(result["status"], expected)
                if expected == "inconclusive":
                    self.assertEqual(result["reason"], "unsupported go.mod syntax")

    def test_go_mod_rejects_backticks_outside_comments_and_double_quotes(self):
        for line in (
            'toolchain `go1.26.0`',
            'toolchain go1.26.0`',
            'replace example.com/module => ./local`path',
        ):
            with self.subTest(line=line):
                fixture = Fixture()
                fixture.modules += f"\n{line}\n"
                data = fixture.report()
                self.assertEqual(data["input_problem"], "unsupported go.mod syntax")
                self.assertEqual(data["dependencies"], [])
        fixture = Fixture()
        fixture.modules += '\n// toolchain `go1.26.0`\nreplace example.com/module => "./local`path"\n'
        data = fixture.report()
        self.assertIsNone(data["input_problem"])
        self.assertEqual(outline_x(data)["status"], "update")

    def test_repeated_finding_alias_release_and_history_gap(self):
        fixture = Fixture()
        first = fixture.report()
        self.assertEqual(first["history"]["status"], "first_run")
        key = outline_x(first)["finding_key"]
        fixture.history(first)
        fixture.release(FORK, X_TAG)
        fixture.tag(FORK, "x/v0.3.0-dbby.5", X_NEXT)
        fixture.release(FORK, "x/v0.3.0-dbby.5")
        second = fixture.report(101)
        repeated = outline_x(second)
        self.assertEqual(repeated["candidate"]["publication"], "release")
        self.assertEqual(repeated["notification"], "repeat")
        self.assertEqual(repeated["finding_key"], key)
        fixture.tag(FORK, "x/v0.3.0-dbby.6", NEWER)
        fixture.compare(FORK, X_PIN, NEWER, "ahead")
        fixture.mod(FORK, NEWER, f"{OUTLINE}/x", path="x/go.mod")
        fixture.history(second)
        third = fixture.report(102)
        self.assertEqual(outline_x(third)["notification"], "new")
        fixture.history(third, expired=True)
        fourth = fixture.report(103)
        self.assertEqual(fourth["history"]["status"], "unavailable")
        self.assertEqual(outline_x(fourth)["notification"], "history_unknown")
        fixture.history(fourth)
        self.assertEqual(outline_x(fixture.report(104))["notification"], "repeat")

    def test_api_outage_does_not_forget_known_finding(self):
        fixture = Fixture()
        first = fixture.report()
        fixture.history(first)
        compare_path = fixture.compare(FORK, X_PIN, X_NEXT, "ahead")
        fixture.put(compare_path, {}, status=403)
        second = fixture.report(101)
        result = outline_x(second)
        self.assertEqual(result["status"], "inconclusive")
        self.assertIn("HTTP 403", result["reason"])
        self.assertIn(outline_x(first)["finding_key"], second["seen"])
        fixture.history(second)
        fixture.compare(FORK, X_PIN, X_NEXT, "ahead")
        self.assertEqual(outline_x(fixture.report(102))["notification"], "repeat")

    def test_candidate_remains_repeat_after_pin_changes(self):
        fixture = Fixture()
        fixture.tag(FORK, "x/v0.3.0-dbby.2", NEWER)
        fixture.compare(FORK, NEWER, X_NEXT, "ahead")
        fixture.compare(OUTLINE_REPO, NEWER, X_UPSTREAM, "diverged", pin_repo=FORK)
        fixture.modules = FIXTURE_GO_MOD.replace("v0.3.0-dbby.3", "v0.3.0-dbby.2")
        first = fixture.report()
        self.assertEqual(outline_x(first)["pinned"]["sha"], NEWER)
        self.assertEqual(outline_x(first)["notification"], "first_observation")

        fixture.history(first)
        fixture.modules = FIXTURE_GO_MOD
        after_pin_change = outline_x(fixture.report(101))
        self.assertEqual(after_pin_change["pinned"]["sha"], X_PIN)
        self.assertEqual(after_pin_change["candidate"]["sha"], X_NEXT)
        self.assertEqual(after_pin_change["notification"], "repeat")
        self.assertEqual(after_pin_change["finding_key"], outline_x(first)["finding_key"])

    def test_candidate_remains_repeat_when_it_moves_from_fork_to_upstream(self):
        fixture = Fixture()
        first = fixture.report()
        self.assertEqual(outline_x(first)["notification"], "first_observation")

        fixture.history(first)
        fixture.modules = FIXTURE_GO_MOD.replace(f"replace {OUTLINE}/x => github.com/{FORK}/x v0.3.0-dbby.3", "")
        fixture.tag(OUTLINE_REPO, "x/v0.3.0", X_PIN)
        fixture.tag(OUTLINE_REPO, "x/v0.5.0", X_NEXT)
        fixture.compare(OUTLINE_REPO, X_PIN, X_NEXT, "ahead")
        fixture.mod(OUTLINE_REPO, X_NEXT, f"{OUTLINE}/x", path="x/go.mod")
        second = fixture.report(101)
        after_channel_change = row(second, f"{OUTLINE}/x", "upstream")
        self.assertFalse(any(item["module"] == f"{OUTLINE}/x" and item["channel"] == "fork"
                             for item in second["dependencies"]))
        self.assertEqual(after_channel_change["candidate"]["sha"], X_NEXT)
        self.assertEqual(after_channel_change["notification"], "repeat")
        self.assertEqual(after_channel_change["finding_key"], outline_x(first)["finding_key"])

    def test_reads_legacy_seen_as_module_and_candidate_without_duplicate_keys(self):
        fixture = Fixture()
        previous = fixture.report()
        previous["seen"] = [f"{OUTLINE}/x|fork|{X_PIN}|{X_NEXT}",
                            f"{OUTLINE}/x|upstream|{NEWER}|{X_NEXT}"]
        fixture.history(previous)
        migrated = fixture.report(101)
        result = outline_x(migrated)
        self.assertEqual(result["notification"], "repeat")
        self.assertEqual(result["finding_key"], f"{OUTLINE}/x|{X_NEXT}")
        self.assertEqual(sum(key.endswith(f"|{X_NEXT}") for key in migrated["seen"]), 1)

    def test_history_and_compare_outage_cannot_turn_a_known_candidate_into_new(self):
        fixture = Fixture()
        first = fixture.report()
        self.assertEqual(outline_x(first)["notification"], "first_observation")
        fixture.history(first, expired=True)
        compare_path = fixture.compare(FORK, X_PIN, X_NEXT, "ahead")
        fixture.put(compare_path, {}, status=503)
        second = fixture.report(101)
        self.assertEqual(second["history"]["status"], "unavailable")
        self.assertEqual(outline_x(second)["status"], "inconclusive")
        self.assertNotIn(outline_x(first)["finding_key"], second["seen"])

        fixture.history(second)
        fixture.compare(FORK, X_PIN, X_NEXT, "ahead")
        third = fixture.report(102)
        self.assertEqual(outline_x(third)["notification"], "history_unknown")
        self.assertEqual(third["history"]["status"], "partial")
        self.assertEqual(row(third, OUTLINE, "upstream")["notification"], "repeat")

    def test_rerun_of_old_run_is_newest_history_for_next_run(self):
        fixture = Fixture()
        first = fixture.report(100)
        fixture.history(first, updated_at="2026-12-21T12:00:00Z")
        second = fixture.report(101)
        record_b = fixture.history(second, updated_at="2026-12-22T12:00:00Z")
        fixture.tag(FORK, "x/v0.3.0-dbby.5", NEWER)
        fixture.compare(FORK, X_PIN, NEWER, "ahead")
        fixture.mod(FORK, NEWER, f"{OUTLINE}/x", path="x/go.mod")
        rerun = fixture.report(100, 2)
        self.assertEqual(outline_x(rerun)["notification"], "new")
        for expired, same_time, expected_notice in (
            (False, False, "repeat"), (True, False, "history_unknown"), (False, True, "repeat"),
        ):
            with self.subTest(rerun_artifact_expired=expired, ambiguous_order=same_time):
                timestamp = record_b["updated_at"] if same_time else "2026-12-23T12:00:00Z"
                record_a2 = fixture.history(rerun, expired=expired, updated_at=timestamp)
                # The API lists B first because B was created later, even though A finished later.
                next_page = f"{API}{fixture.history_path}?page=2"
                fixture.put(fixture.history_path, {"total_count": 2, "workflow_runs": [record_b]},
                            headers={"Link": f'<{next_page}>; rel="next"'})
                fixture.put(fixture.history_path, {"total_count": 2, "workflow_runs": [record_a2]}, query="2")
                current = fixture.report(102)
                self.assertEqual(outline_x(current)["candidate"]["sha"], NEWER)
                self.assertEqual(outline_x(current)["notification"], expected_notice)
                self.assertEqual(current["history"]["status"], "partial" if expired or same_time else "available")

    def test_tied_attempts_merge_both_reports_and_older_keys_with_partial_history(self):
        fixture = Fixture()
        reports = []
        for run_id, module, sha, timestamp in (
            (100, OUTLINE, ROOT_UPSTREAM, "2026-12-21T12:00:00Z"),
            (101, f"{OUTLINE}/x", X_NEXT, "2026-12-22T12:00:00Z"),
            (102, f"{OUTLINE}/x", X_UPSTREAM, "2026-12-22T12:00:00Z"),
        ):
            previous = fixture.report(run_id)
            previous["seen"] = [f"{module}|{sha}"]
            reports.append(fixture.history(previous, updated_at=timestamp))

        fixture.tag(FORK, "v0.1.0-dbby.2", NEWER)
        fixture.compare(FORK, ROOT_PIN, NEWER, "ahead")
        fixture.mod(FORK, NEWER, OUTLINE)
        for listing in (reports, reports[::-1]):
            fixture.put(fixture.history_path, {"workflow_runs": listing})
            current = fixture.report(103)
            with self.subTest(listing=[item["id"] for item in listing]):
                for module, channel in ((OUTLINE, "upstream"), (f"{OUTLINE}/x", "fork"),
                                        (f"{OUTLINE}/x", "upstream")):
                    self.assertEqual(row(current, module, channel)["notification"], "repeat")
                self.assertEqual(row(current, OUTLINE, "fork")["notification"], "history_unknown")
                self.assertEqual(current["history"]["status"], "partial")
                self.assertIn("ambiguous Actions completion order", current["history"]["reason"])

    def test_recent_report_survives_thousand_historical_runs(self):
        fixture = Fixture()
        recent = fixture.history(fixture.report(100))
        original = fixture.transport

        def transport(url, headers, *, timeout=None):
            route = urlsplit(url)
            if route.path == fixture.history_path:
                query = parse_qs(route.query)
                if "created" not in query:
                    return 200, {}, json.dumps({"total_count": 1001, "workflow_runs": [recent]}).encode()
                self.assertEqual(query["branch"], ["main"])
                self.assertRegex(query["created"][0], r"^>=\d{4}-\d{2}-\d{2}$")
            return original(url, headers)

        fixture.transport = transport
        current = fixture.report(101)
        self.assertEqual(current["history"]["status"], "available")
        self.assertEqual(outline_x(current)["notification"], "repeat")

    def test_saturated_recent_window_keeps_history_unknown(self):
        fixture = Fixture()
        recent = fixture.history(fixture.report(100))
        fixture.put(fixture.history_path, {"total_count": 1000, "workflow_runs": [recent] * 1000})
        current = fixture.report(101)
        self.assertEqual(current["history"]["status"], "unavailable")
        self.assertIn("filtered result limit", current["history"]["reason"])
        self.assertEqual(outline_x(current)["notification"], "history_unknown")

    def test_empty_recent_window_does_not_imply_first_run_after_long_gap(self):
        fixture = Fixture()
        original = fixture.transport

        def transport(url, headers, *, timeout=None):
            route = urlsplit(url)
            if route.path == fixture.history_path and parse_qs(route.query).get("created", [""])[0].startswith("<"):
                return 200, {}, b'{"total_count":1200,"workflow_runs":[{"id":42}]}'
            return original(url, headers)

        fixture.transport = transport
        current = fixture.report()
        self.assertEqual(current["history"]["status"], "unavailable")
        self.assertEqual(outline_x(current)["notification"], "history_unknown")

    def test_adjacent_rerun_can_read_its_own_previous_attempt(self):
        fixture = Fixture()
        first = fixture.report()
        fixture.history(first)
        # A re-running workflow is absent from the completed-run listing.
        fixture.put(fixture.history_path, {"workflow_runs": []})
        self.assertEqual(outline_x(fixture.report(100, 2))["notification"], "repeat")

    def test_other_active_rerun_keeps_its_completed_attempt_in_history(self):
        fixture = Fixture()
        compare_path = fixture.compare(FORK, X_PIN, X_NEXT, "ahead")
        fixture.put(compare_path, {}, status=503)
        earlier = fixture.report(101)
        self.assertEqual(outline_x(earlier)["status"], "inconclusive")
        fixture.history(earlier, updated_at="2026-12-21T12:00:00Z")
        fixture.compare(FORK, X_PIN, X_NEXT, "ahead")
        completed = fixture.history(fixture.report(100), updated_at="2026-12-22T12:00:00Z")
        for status in ("queued", "in_progress"):
            with self.subTest(status=status):
                active = dict(completed, status=status, run_attempt=2, updated_at="2026-12-23T12:00:00Z")
                fixture.put(fixture.history_path, {"workflow_runs": [active]})
                fixture.put(fixture.history_path, {"workflow_runs": []}, query="completed")
                for current in (fixture.report(102), fixture.report(101, 2)):
                    self.assertEqual(outline_x(current)["notification"], "repeat")
                    self.assertEqual(current["history"]["status"], "available")

    def test_expired_latest_report_falls_back_to_older_seen_without_promoting_unknowns(self):
        fixture = Fixture()
        previous = fixture.report(100)
        older = fixture.history(previous, updated_at="2026-12-21T12:00:00Z")
        fixture.tag(OUTLINE_REPO, "v0.1.2", JULY)
        fixture.compare(OUTLINE_REPO, ROOT_PIN, JULY, "diverged", pin_repo=FORK)
        fixture.mod(OUTLINE_REPO, JULY, OUTLINE)
        latest = fixture.report(101)
        self.assertEqual(row(latest, OUTLINE, "upstream")["notification"], "new")
        expired = fixture.history(latest, expired=True, updated_at="2026-12-22T12:00:00Z")
        fixture.put(fixture.history_path, {"workflow_runs": [expired, older]})

        current = fixture.report(102)
        known = outline_x(current)
        self.assertEqual(known["notification"], "repeat")
        self.assertEqual(row(current, OUTLINE, "upstream")["notification"], "history_unknown")
        self.assertEqual(current["history"]["status"], "partial")
        self.assertIn(known["finding_key"], current["seen"])
        self.assertIn("missing or expired", current["history"]["reason"])

    def test_expired_rerun_report_can_fall_back_to_its_own_older_attempt(self):
        fixture = Fixture()
        fixture.history(fixture.report(100), updated_at="2026-12-21T12:00:00Z")
        rerun = fixture.report(100, 2)
        fixture.history(rerun, expired=True, updated_at="2026-12-22T12:00:00Z")

        current = fixture.report(101)
        self.assertEqual(outline_x(current)["notification"], "repeat")
        self.assertEqual(current["history"]["status"], "partial")

    def test_unavailable_attempt_metadata_recovers_older_seen_for_current_and_other_reruns(self):
        for context in ("current", "queued", "in_progress", "completed"):
            with self.subTest(context=context):
                fixture = Fixture()
                first = fixture.report(100)
                older = fixture.history(first)
                fixture.put(f"/repos/{PRODUCT_REPO}/actions/runs/100/attempts/2", {}, status=503)
                fixture.tag(OUTLINE_REPO, "v0.1.2", JULY)
                fixture.compare(OUTLINE_REPO, ROOT_PIN, JULY, "diverged", pin_repo=FORK)
                fixture.mod(OUTLINE_REPO, JULY, OUTLINE)
                if context == "current":
                    fixture.put(fixture.history_path, {"workflow_runs": []})
                    current = fixture.report(100, 3)
                else:
                    if context == "completed":
                        fixture.history(dict(first, run_attempt=3), expired=True,
                                        updated_at="2026-12-24T12:00:00Z")
                    else:
                        fixture.put(fixture.history_path, {
                            "workflow_runs": [dict(older, status=context, run_attempt=3)],
                        })
                    current = fixture.report(101)
                self.assertEqual(outline_x(current)["notification"], "repeat")
                self.assertEqual(row(current, OUTLINE, "upstream")["notification"], "history_unknown")
                self.assertEqual(current["history"]["status"], "partial")
                self.assertIn(f"/repos/{PRODUCT_REPO}/actions/runs/100/attempts/1", fixture.calls)

    def test_unavailable_attempt_metadata_lookup_is_bounded(self):
        prefix = f"/repos/{PRODUCT_REPO}/actions/runs/100/attempts/"
        for intermediate_metadata in (False, True):
            with self.subTest(intermediate_metadata=intermediate_metadata):
                fixture = Fixture()
                first = fixture.report(100)
                fixture.history(first)
                for attempt in range(2, 7):
                    fixture.put(f"{prefix}{attempt}", {}, status=503)
                if intermediate_metadata:
                    fixture.history(dict(first, run_attempt=5), expired=True)
                current = fixture.report(100, 7)
                attempts = [path for path in fixture.calls if path.startswith(prefix)]
                self.assertEqual(attempts, [f"{prefix}{attempt}" for attempt in range(6, 1, -1)])
                self.assertEqual(current["history"]["status"], "unavailable")
                self.assertEqual(outline_x(current)["notification"], "history_unknown")

    def test_malformed_artifact_redirect_recovers_older_history_without_exposing_location(self):
        fixture = Fixture()
        older = fixture.history(fixture.report(100), updated_at="2026-12-21T12:00:00Z")
        newest = fixture.history(fixture.report(101), updated_at="2026-12-22T12:00:00Z")
        fixture.put(fixture.history_path, {"workflow_runs": [newest, older]})
        location = "https://["
        fixture.put(f"/repos/{PRODUCT_REPO}/actions/artifacts/10101/zip", {}, status=302,
                    headers={"Location": location})

        current = fixture.report(102)
        self.assertEqual(outline_x(current)["notification"], "repeat")
        self.assertEqual(current["history"]["status"], "partial")
        self.assertEqual(current["history"]["reason"], "invalid Actions artifact redirect")
        self.assertNotIn(location, json.dumps(current))
        self.assertNotIn(location, markdown(current))

    def test_real_opener_keeps_malformed_artifact_redirect_in_history_error_path(self):
        fixture = Fixture()
        older = fixture.history(fixture.report(100), updated_at="2026-12-21T12:00:00Z")
        newest = fixture.history(fixture.report(101), updated_at="2026-12-22T12:00:00Z")
        fixture.put(fixture.history_path, {"workflow_runs": [newest, older]})
        location = "https://["
        fixture.put(f"/repos/{PRODUCT_REPO}/actions/artifacts/10101/zip", {}, status=302,
                    headers={"Location": location})

        def https_open(handler, request):
            auth = request.get_header("Authorization")
            status, headers, body = fixture.transport(request.full_url, {"Authorization": auth} if auth else {})
            message = Message()
            for key, value in headers.items():
                message[key] = value
            response = addinfourl(io.BytesIO(body), message, request.full_url, status)
            response.msg = HTTPStatus(status).phrase
            return response

        with patch.object(HTTPSHandler, "https_open", https_open):
            current = report(GitHub("fixture-token"), PRODUCT_REPO, PRODUCT_SHA, 102, 1, fixture.modules)
        self.assertEqual(outline_x(current)["notification"], "repeat")
        self.assertEqual(current["history"]["status"], "partial")
        self.assertEqual(current["history"]["reason"], "invalid Actions artifact redirect")
        self.assertNotIn(location, json.dumps(current))
        self.assertNotIn(location, markdown(current))

    def test_incomplete_pagination_rate_limit_timeout_and_invalid_compare_are_inconclusive(self):
        for failure in ("pagination", "rate_limit", "timeout", "bad_compare", "missing_tag"):
            with self.subTest(failure=failure):
                fixture = Fixture()
                fixture.xray_pin(JULY, "20260711012345", "ahead")
                releases = f"/repos/{XRAY_REPO}/releases"
                path = fixture.compare(XRAY_REPO, JULY, NOVEMBER, "ahead")
                if failure == "pagination":
                    fixture.put(releases, [], headers={"Link": f'<{API}{releases}?page=2>; rel="next"'})
                    fixture.put(releases, {}, status=503, query="2")
                elif failure == "rate_limit":
                    fixture.put(releases, {}, status=429)
                elif failure == "bad_compare":
                    fixture.put(path, {"status": "ahead", "ahead_by": 1, "behind_by": 1,
                                       "base_commit": {"sha": JULY}, "merge_base_commit": {"sha": MERGE_BASE}})
                elif failure == "missing_tag":
                    fixture.put(f"/repos/{XRAY_REPO}/git/ref/tags/{XRAY_TAG}", {}, status=404)
                real_transport = fixture.transport

                def transport(url, headers, *, timeout=None):
                    if failure == "timeout" and releases in url:
                        raise Inconclusive("API transport error or timeout")
                    return real_transport(url, headers)

                fixture.transport = transport
                result = xray(fixture.report())
                self.assertEqual(result["status"], "inconclusive")
                self.assertNotIn("notification", result)

    def test_release_on_next_page_selected_and_moved_tag_detected(self):
        fixture = Fixture()
        path = f"/repos/{XRAY_REPO}/releases"
        fixture.put(path, [], headers={"Link": f'<{API}{path}?page=2>; rel="next"'})
        fixture.put(path, [{"tag_name": XRAY_TAG, "draft": False, "prerelease": False}], query="2")
        self.assertEqual(xray(fixture.report())["status"], "current")
        original = fixture.transport
        tag_ref = f"/repos/{XRAY_REPO}/git/ref/tags/{XRAY_TAG}"
        reads = 0

        def moved(url, headers, *, timeout=None):
            nonlocal reads
            if url == API + tag_ref:
                reads += 1
                if reads == 2:
                    return 200, {}, json.dumps({"ref": f"refs/tags/{XRAY_TAG}",
                                                "object": {"type": "commit", "sha": NEWER}}).encode()
            return original(url, headers)

        fixture.transport = moved
        self.assertEqual(xray(fixture.report())["reason"], "candidate tag changed while collecting evidence")

    def test_related_and_history_errors_are_explicit(self):
        fixture = Fixture()
        fixture.put(fixture.history_path, {}, status=404)
        fixture.put("/search/issues", {"incomplete_results": True, "items": []},
                    query=f'repo:{PRODUCT_REPO} in:title,body "{X_TAG}"')
        data = fixture.report()
        self.assertEqual(data["history"]["status"], "unavailable")
        result = outline_x(data)
        self.assertEqual(result["notification"], "history_unknown")
        self.assertEqual(result["related"]["status"], "inconclusive")
        self.assertIn("incomplete", result["related"]["reason"])

    def test_cli_writes_both_formats_from_the_same_snapshot(self):
        fixture = Fixture()
        with tempfile.TemporaryDirectory() as output:
            json_path = Path(output) / "dependency-monitor.json"
            md_path = Path(output) / "dependency-monitor.md"
            go_mod = Path(output) / "fixture.mod"
            go_mod.write_text(fixture.modules)
            with patch("monitor.GitHub", return_value=GitHub(transport=fixture.transport)), patch(
                "sys.argv", ["monitor", "--repository", PRODUCT_REPO, "--sha", PRODUCT_SHA,
                             "--run-id", "100", "--run-attempt", "1",
                             "--go-mod", str(go_mod),
                             "--json", str(json_path), "--summary", str(md_path)]
            ):
                main()
            data = json.loads(json_path.read_text())
            self.assertEqual(data["product_sha"], PRODUCT_SHA)
            self.assertEqual(md_path.read_text(), markdown(data))
            for expected in (XRAY_TAG, X_TAG, "no-visible-release", "first_observation", "PR #870", "diverged"):
                self.assertIn(expected, md_path.read_text())

    def test_candidate_metadata_rejects_oversized_unicode_and_keeps_valid_escapes(self):
        fixture = Fixture()
        for module, expected in (
            (r'"\UFFFFFFFF"', "inconclusive"),
            (r'"\U00110000"', "inconclusive"),
            (r'"github.com/\U00000078tls/\u0078ray-core"', "current"),
        ):
            with self.subTest(module=module):
                fixture.mod(XRAY_REPO, NOVEMBER, module)
                result = xray(fixture.report())
                self.assertEqual(result["status"], expected)
                if expected == "inconclusive":
                    self.assertEqual(result["reason"], "unsupported go.mod quoted token")

    def test_offline_fixture_works_beside_different_product_pins(self):
        with tempfile.TemporaryDirectory() as output:
            root = Path(output)
            script = root / ".github/scripts/dependency_monitor/test_monitor.py"
            script.parent.mkdir(parents=True)
            script.write_bytes(Path(__file__).read_bytes())
            (root / "core").mkdir()
            (root / "core/go.mod").write_text(FIXTURE_GO_MOD.replace(NOVEMBER_VERSION, "v1.260327.1"))
            fixture = runpy.run_path(str(script))["Fixture"]()
            data = fixture.report()
            self.assertEqual(xray(data)["candidate"]["sha"], NOVEMBER)
            self.assertEqual(outline_x(data)["candidate"]["sha"], X_NEXT)

    def test_history_recovers_after_outage_only_if_prior_evidence_is_available(self):
        for failure, restored in (("listing", True), ("artifact", True), ("artifact", False)):
            with self.subTest(failure=failure, restored=restored):
                fixture = Fixture()
                baseline_report = fixture.report(98)
                baseline = fixture.history(baseline_report, updated_at="2026-12-20T12:00:00Z")
                prior_report = fixture.report(100)
                prior = fixture.history(prior_report, expired=failure == "artifact",
                                        updated_at="2026-12-21T12:00:00Z")
                if failure == "listing":
                    fixture.put(fixture.history_path, {}, status=503)
                interrupted_report = fixture.report(101)
                self.assertEqual(interrupted_report["history"]["status"], "unavailable")
                interrupted = fixture.history(interrupted_report, updated_at="2026-12-22T12:00:00Z")
                if restored:
                    fixture.history(prior_report, updated_at=prior["updated_at"])
                listing = [interrupted, prior, baseline] if restored else [interrupted, baseline]
                fixture.put(fixture.history_path, {"workflow_runs": listing})
                fixture.tag(OUTLINE_REPO, "v0.1.2", JULY)
                fixture.compare(OUTLINE_REPO, ROOT_PIN, JULY, "diverged", pin_repo=FORK)
                fixture.mod(OUTLINE_REPO, JULY, OUTLINE)
                current = fixture.report(102)
                self.assertEqual(current["history"]["status"], "available" if restored else "partial")
                self.assertEqual(outline_x(current)["notification"], "repeat")
                self.assertEqual(row(current, OUTLINE, "upstream")["notification"],
                                 "new" if restored else "history_unknown")
                if not restored:
                    self.assertEqual(current["history"]["unread_attempts"], ["100:1"])

    def test_listing_outage_on_first_execution_can_recover_with_api_evidence(self):
        fixture = Fixture()
        fixture.put(fixture.history_path, {}, status=503)
        first = fixture.report(100)
        record = fixture.history(first)
        for run_number, expected in ((2, "partial"), (1, "available")):
            fixture.put(fixture.history_path, {"workflow_runs": [dict(record, run_number=run_number)]})
            later = fixture.report(101)
            self.assertEqual(later["history"]["status"], expected)
            self.assertEqual(outline_x(later)["notification"], "repeat")

    def test_transient_failure_does_not_scan_expired_history_behind_complete_report(self):
        fixture = Fixture()
        first = fixture.report(95)
        fixture.history(first, updated_at="2026-11-18T12:00:00Z")
        second_report = fixture.report(96)
        second = fixture.history(second_report, updated_at="2026-11-24T12:00:00Z")
        third_report = fixture.report(97)
        third = fixture.history(third_report, updated_at="2026-12-10T12:00:00Z")
        self.assertEqual(second_report["history"]["status"], "available")
        self.assertEqual(third_report["history"]["status"], "available")
        self.assertEqual(first["seen"], second_report["seen"])
        self.assertEqual(second_report["seen"], third_report["seen"])

        expired = fixture.history(first, expired=True, updated_at="2026-11-18T12:00:00Z")
        artifacts = f"/repos/{PRODUCT_REPO}/actions/runs"
        fixture.put(f"{artifacts}/97/artifacts", {}, status=503, query=f"{ARTIFACT}-1")
        fixture.put(fixture.history_path, {"workflow_runs": [third, second, expired]})
        fixture.calls.clear()
        interrupted = fixture.report(98)
        interrupted_calls = fixture.calls.copy()

        fixture.history(third_report, updated_at=third["updated_at"])
        fourth = fixture.history(interrupted, updated_at="2026-12-25T12:00:00Z")
        fixture.put(fixture.history_path, {"workflow_runs": [fourth, third, second, expired]})
        restored = fixture.report(99)
        with self.subTest(run=98):
            self.assertEqual(interrupted["history"]["status"], "partial")
            self.assertEqual(interrupted["history"]["unread_attempts"], ["97:1"])
            self.assertIn(f"{artifacts}/97/artifacts", interrupted_calls)
            self.assertIn(f"{artifacts}/96/artifacts", interrupted_calls)
            self.assertNotIn(f"{artifacts}/95/artifacts", interrupted_calls)
        with self.subTest(run=99):
            self.assertEqual(restored["history"], {"status": "available", "reason": None})
            self.assertEqual(restored["seen"], third_report["seen"])
        for data in (interrupted, restored):
            self.assertEqual({row["notification"] for row in data["dependencies"] if "notification" in row}, {"repeat"})

    def test_inherited_gap_can_be_checked_past_complete_baseline_without_covered_artifacts(self):
        fixture = Fixture()
        first = fixture.report(95)
        older = fixture.history(first, updated_at="2026-11-18T12:00:00Z")
        second_report = fixture.report(96)
        fixture.history(second_report, updated_at="2026-11-20T12:00:00Z")
        third = fixture.history(fixture.report(97), updated_at="2026-12-10T12:00:00Z")
        fixture.history(first, expired=True, updated_at=older["updated_at"])
        interrupted = fixture.report(98)
        self.assertEqual(interrupted["history"]["unread_attempts"], ["95:1"])
        fourth = fixture.history(interrupted, updated_at="2026-12-25T12:00:00Z")
        expired = fixture.history(second_report, expired=True, updated_at="2026-11-20T12:00:00Z")
        artifacts = f"/repos/{PRODUCT_REPO}/actions/runs"

        for restored in (False, True):
            with self.subTest(restored=restored):
                fixture.history(first, expired=not restored, updated_at=older["updated_at"])
                fixture.put(fixture.history_path, {"workflow_runs": [fourth, third, expired, older]})
                fixture.calls.clear()
                current = fixture.report(99)
                self.assertIn(f"{artifacts}/95/artifacts", fixture.calls)
                self.assertNotIn(f"{artifacts}/96/artifacts", fixture.calls)
                self.assertEqual(current["history"]["status"], "available" if restored else "partial")
                self.assertEqual(current["history"].get("unread_attempts", []), [] if restored else ["95:1"])
                self.assertEqual(outline_x(current)["notification"], "repeat")

    def test_history_budget_limits_requests_and_reserves_time_for_current_report(self):
        for budget, latency, expected_timeouts in ((4, 3, [4, 1]), (17, 16, [15, 2])):
            with self.subTest(budget=budget):
                fixture = Fixture()
                now = 0
                history_timeouts = []

                def clock():
                    return now

                def slow_history(url, headers, *, timeout=None):
                    nonlocal now
                    if urlsplit(url).path == fixture.history_path:
                        history_timeouts.append(timeout)
                        now += min(timeout if timeout is not None else latency, latency)
                    return fixture.transport(url, headers)

                with patch("github.monotonic", clock, create=True), patch(
                    "github.HISTORY_SECONDS", budget, create=True,
                ):
                    data = report(GitHub(transport=slow_history), PRODUCT_REPO, PRODUCT_SHA, 100, 1, fixture.modules)
                self.assertEqual(history_timeouts, expected_timeouts)
                self.assertEqual(now, budget)
                self.assertEqual(data["history"]["status"], "unavailable")
                self.assertIn("budget", data["history"]["reason"])
                self.assertEqual(outline_x(data)["status"], "update")
                self.assertEqual(outline_x(data)["notification"], "history_unknown")

    def test_exhausted_total_budget_stops_http_and_cli_still_writes_both_reports(self):
        fixture = Fixture()
        now = 0
        timeouts = []

        def clock():
            return now

        def slow(url, headers, *, timeout=None):
            nonlocal now
            duration = 1 if urlsplit(url).path == fixture.history_path else 3
            timeouts.append(timeout)
            now += min(timeout if timeout is not None else duration, duration)
            return fixture.transport(url, headers)

        with tempfile.TemporaryDirectory() as output:
            directory = Path(output)
            json_path, md_path = directory / "report.json", directory / "report.md"
            go_mod = directory / "fixture.mod"
            go_mod.write_text(fixture.modules)
            with patch("github.monotonic", clock, create=True), patch("github.API_SECONDS", 7, create=True), patch(
                "monitor.GitHub", side_effect=lambda token: GitHub(token, transport=slow),
            ), patch("sys.argv", ["monitor", "--repository", PRODUCT_REPO, "--sha", PRODUCT_SHA,
                                 "--run-id", "100", "--run-attempt", "1", "--go-mod", str(go_mod),
                                 "--json", str(json_path), "--summary", str(md_path)]):
                main()
            data = json.loads(json_path.read_text())
            self.assertEqual(md_path.read_text(), markdown(data))
        self.assertEqual(now, 7)
        self.assertEqual(timeouts, [7, 6, 5, 2])
        self.assertEqual({row["status"] for row in data["dependencies"]}, {"inconclusive"})
        self.assertTrue(all("budget" in row["reason"] for row in data["dependencies"]))


if __name__ == "__main__":
    unittest.main()
