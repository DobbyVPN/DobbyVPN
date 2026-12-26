"""Offline publication checks. Do not send requests to GitHub."""
from functools import partial
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from github import Inconclusive
from issue_sync import BASE, BOT, FIXER, PRODUCT, candidates, main, sync as publish
from test_monitor import Fixture

sync = partial(publish, expected="a"*40)


class MemoryIssues:
    def __init__(self):
        self.issues = []
        self.comments = {}
        self.posts = []
        self.head = "a"*40

    def json(self, path, *, fresh=False):
        assert fresh
        if path == BASE + "/commits/main":
            return {"sha": self.head}
        return next(i.copy() for i in self.issues if i["number"] == int(path.split("/")[-1]))

    def pages(self, path):
        if "/comments?" in path:
            return self.comments[path.split("?")[0]]
        if "creator=" in path:
            return [i for i in self.issues if i["user"]["login"] == BOT]
        return [i for i in self.issues if i["state"] == "open"]

    def write(self, path, payload):
        self.posts.append((path, payload))
        record = dict(payload, user={"login": BOT}, created_at="2026-12-20T00:00:00Z")
        if path == "/issues":
            record.update(number=len(self.issues)+1, state="open", comments=0)
            self.issues.append(record)
        else:
            self.comments.setdefault(BASE + path, []).append(record)
            self.issues[int(path.split("/")[2])-1]["comments"] += 1
        return dict(record, assignees=[{"login": who} for who in payload.get("assignees", [])])


class Publication(unittest.TestCase):
    def setUp(self):
        self.api = MemoryIssues()
        self.report = Fixture().report()
        self.rows = list(candidates(self.report))
        self.fork = next(r for r in self.rows if r["channel"] == "fork")
        self.simple = dict(self.fork, root=None, stable=True)

    def test_batch_and_rerun(self):
        sync(self.api, self.rows, "91")
        self.assertEqual(len(self.api.issues), 2)
        self.assertEqual(self.api.issues[1]["body"].count("<!-- revision:"), 2)
        sync(self.api, self.rows, "92")
        self.assertEqual(len(self.api.posts), 2)
        self.assertTrue(all("assignees" not in issue for issue in self.api.issues))

    def test_followup_comment_preserves_original_and_deduplicates(self):
        sync(self.api, [self.simple], "1")
        original = self.api.issues[0]["body"]
        self.assertEqual(self.api.issues[0]["assignees"], [FIXER])
        later = dict(self.simple, sha="b"*40, tag="x/v0.3.0-dbby.5")
        for run in ("2", "3"):
            sync(self.api, [later], run)
        self.assertEqual(self.api.issues[0]["body"], original)
        self.assertEqual([p for p, _ in self.api.posts], ["/issues", "/issues/1/comments"])
        self.assertIn(later["sha"], self.api.posts[-1][1]["body"])

    def test_closed_revision_stays_closed_but_new_one_can_open(self):
        sync(self.api, [self.fork], "1")
        self.api.issues[0]["state"] = "closed"
        sync(self.api, [self.fork], "2")
        self.assertEqual(len(self.api.posts), 1)
        sync(self.api, [dict(self.fork, sha="c"*40)], "3")
        self.assertEqual(len(self.api.issues), 2)

    def test_manual_work_is_not_edited_or_duplicated(self):
        self.api.issues.append(dict(state="open", user={"login": "person"}, number=859,
                                    title="Update the Outline SDK WebSocket module to x/v0.3.0-dbby.4"))
        sync(self.api, [self.fork], "1")
        self.api.issues[0].update(number=854, title="Update Outline SDK/x", body="Target: " + self.fork["sha"], pull_request={})
        sync(self.api, [self.fork], "2")
        self.assertFalse(self.api.posts)

    def test_general_monitor_mention_does_not_hide_update(self):
        self.api.issues.append(dict(state="open", user={"login": "person"}, number=854,
                                    title="Monitor dependency updates"))
        sync(self.api, [self.fork], "1")
        self.assertEqual(len(self.api.posts), 1)

    def test_missing_creator_results_do_not_duplicate_open_ticket(self):
        sync(self.api, [self.fork], "1")
        with patch.object(self.api, "pages", side_effect=lambda path:
                          [] if "creator=" in path else self.api.issues):
            sync(self.api, [self.fork], "2")
        self.assertEqual(len(self.api.posts), 1)

    def test_paired_x_pr_does_not_hide_root_update(self):
        self.api.issues.append(dict(state="open", user={"login": "person"}, number=884,
                                    title="fix(outline): update SDK/x to v0.3.0-dbby.4", pull_request={}))
        sync(self.api, [dict(i, related=[884]) for i in self.rows[:2]], "1")
        self.assertEqual(len(self.api.posts), 1)
        self.assertIn("Outline SDK dependency", self.api.posts[0][1]["title"])

    def test_unrelated_fork_never_links_to_our_fork(self):
        for row in self.report["dependencies"]:
            if row["channel"] == "fork":
                row["candidate"]["repository"] = "elsewhere/sdk"
        self.assertNotIn("fork", [i["channel"] for i in candidates(self.report)])

    def test_assignment_failure_and_existing_pair_are_reported_once(self):
        with patch.object(self.api, "write", return_value={"number": 43}) as write:
            result = sync(self.api, [self.simple], "1")
            self.assertIn("check assignment manually", result[-1])
            write.assert_called_once()
        self.api.issues.append(dict(state="open", user={"login": "person"}, number=884,
                                    title="fix(outline): update SDK/x to v0.3.0-dbby.4", pull_request={}))
        result = sync(self.api, [self.simple, dict(self.simple, tag="x/v0.3.0-dbby.5", sha="f"*40)], "2")
        self.assertEqual(len(result), 2)
        self.assertEqual(len(self.api.posts), 1)
        self.assertIn("x/v0.3.0-dbby.5", self.api.posts[0][1]["body"])

    def test_newer_revision_and_unrelated_mentions_still_tracked(self):
        for title in ("Update Outline SDK/x from x/v0.3.0-dbby.4",
                      "Update Outline SDK/x docs for x/v0.3.0-dbby.4",
                      "Update Outline SDK/x", "Update Outline SDK/x to x/v0.3.0-dbby.40",
                      "Update Outline SDK/x from x/v0.3.0-dbby.4 to x/v0.4.0-dbby.1",
                      "Update Outline SDK", "Outline compatibility"):
            with self.subTest(title=title):
                api = MemoryIssues()
                api.issues.append(dict(state="open", user={"login":"person"}, number=854,
                                       title=title, body="Notes: "+self.fork["sha"]))
                sync(api, [self.fork], "1")
                self.assertEqual(len(api.posts), 1)

    def test_nested_tag_in_title_never_covers_root(self):
        self.api.issues.append(dict(state="open", user={"login": "person"}, number=854,
                                    title="Update Outline SDK x/v0.3.0-dbby.4",
                                    body="Target: " + self.rows[0]["sha"]))
        sync(self.api, [dict(self.rows[0], related=[854]), self.fork], "1")
        self.assertEqual(len(self.api.posts), 1)
        self.assertIn("Outline SDK dependency", self.api.posts[0][1]["title"])

    def test_nested_source_with_bare_target_cannot_suppress_root(self):
        self.api.issues.append(dict(state="open", user={"login": "person"}, number=854,
                                    title="Update Outline SDK from x/v0.1.0 to v0.1.1"))
        sync(self.api, [self.rows[0]], "1")
        self.assertEqual(len(self.api.posts), 1)

    def test_conflicting_title_does_not_use_stale_target(self):
        self.api.issues.append(dict(state="open", user={"login": "person"}, number=854,
                                    title="Update Outline SDK/x to x/v0.4.0-dbby.1",
                                    body="Target: " + self.fork["sha"]))
        sync(self.api, [self.fork], "1")
        self.assertEqual(len(self.api.posts), 1)

    def test_stale_main_before_comment(self):
        sync(self.api, [self.simple], "1")
        self.api.head = "b" * 40
        with self.assertRaisesRegex(SystemExit, "Stale"):
            sync(self.api, [dict(self.simple, sha="e" * 40)], "2")
        self.assertEqual(len(self.api.posts), 1)

    def test_closed_before_comment(self):
        sync(self.api, [self.simple], "1")
        with patch.object(self.api, "json", return_value={"state": "closed"}), \
                self.assertRaisesRegex(Inconclusive, "closed"):
            sync(self.api, [dict(self.simple, sha="e" * 40)], "2")
        self.assertEqual(len(self.api.posts), 1)

    def test_closed_comment_order(self):
        for second, count in [(0, 2),(1, 3),(2, 3)]:
            api = MemoryIssues()
            sync(api, [self.simple], "1")
            later = dict(self.simple, sha="e" * 40)
            sync(api, [later], "2")
            api.issues[0].update(state="closed", closed_at="2026-12-20T00:00:01Z")
            next(iter(api.comments.values()))[0]["created_at"]=f"2026-12-20T00:00:0{second}Z"
            sync(api, [later], "3")
            self.assertEqual(len(api.posts), count)

    def test_closed_during_write_is_not_reported_as_updated(self):
        sync(self.api, [self.simple], "1")
        write = self.api.write

        def close(path, payload):
            self.api.issues[0].update(state="closed", closed_at="2026-12-19T00:00:00Z")
            return write(path, payload)

        later = dict(self.simple, sha="e" * 40)
        with patch.object(self.api, "write", side_effect=close), self.assertRaisesRegex(Inconclusive, "closed"):
            sync(self.api, [later], "2")
        sync(self.api, [later], "3")
        self.assertEqual(self.api.posts[-1][0], "/issues")

    def test_main_advances_between_writes(self):
        with patch.dict(os.environ, GITHUB_REPOSITORY=PRODUCT, GITHUB_REF="refs/heads/main",
                        GITHUB_EVENT_NAME="schedule", GH_TOKEN="fake", GITHUB_SHA=self.api.head,
                        FINDINGS=json.dumps(self.rows), GITHUB_RUN_ID="1"), patch("sys.argv", ["sync", "sync"]), \
                patch("issue_sync.Tracker", return_value=self.api):
            write = self.api.write

            def advance(path, payload):
                self.api.head = "b" * 40
                return write(path, payload)

            with patch.object(self.api, "write", side_effect=advance), self.assertRaisesRegex(SystemExit, "Stale"):
                main()
            self.assertEqual(len(self.api.posts), 1)

    def test_risky_or_non_patch_updates_stay_unassigned(self):
        for edit in (dict(stable=False), dict(aligned=False), dict(status="diverged"),
                     dict(tag="x/v0.4.0-dbby.1"), dict(root="v0.1.1"), dict(status="review")):
            with self.subTest(edit):
                api = MemoryIssues()
                sync(api, [dict(self.simple, **edit)], "1")
                self.assertNotIn("assignees", api.issues[0])

    def test_incomplete_search_and_ambiguous_evidence_do_not_publish(self):
        for row in self.report["dependencies"]:
            row["related"]["status"] = "inconclusive"
        self.assertEqual(list(candidates(self.report)), [])
        for row in self.report["dependencies"]:
            row.update(status="inconclusive", related={"status": "complete"})
        self.assertEqual(list(candidates(self.report)), [])

    def test_untrusted_fields_cannot_reach_writes(self):
        for edit in (dict(tag="@user"), dict(sha="0"*39+"\n"), dict(version="v0.3.0\n@all")):
            with self.assertRaises(ValueError):
                sync(self.api, [self.simple, dict(self.simple, **edit)], "1")
        self.assertFalse(self.api.posts)

    def test_export_and_stale_main(self):
        with tempfile.TemporaryDirectory() as td:
            out = Path(td)/"output"
            (Path(td)/"dependency-monitor.json").write_text(json.dumps(self.report))
            with patch.dict(os.environ, RUNNER_TEMP=td, GITHUB_OUTPUT=str(out)), patch("sys.argv", ["sync", "export"]):
                main()
            self.assertEqual(json.loads(out.read_text().split("=", 1)[1]), self.rows)
        with patch.dict(os.environ, GITHUB_REPOSITORY=PRODUCT, GITHUB_REF="refs/heads/main",
                        GITHUB_EVENT_NAME="schedule", GH_TOKEN="fake", GITHUB_SHA="a"*40), \
                patch("sys.argv", ["sync", "sync"]), patch("issue_sync.Tracker") as tracker:
            tracker.return_value.json.return_value = {"sha": "b"*40}
            with self.assertRaisesRegex(SystemExit, "Stale report"):
                main()
            tracker.return_value.write.assert_not_called()
