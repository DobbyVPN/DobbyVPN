"""Offline publication checks. Do not send requests to GitHub."""
import json
import os
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from issue_sync import BASE, BOT, FIXER, PRODUCT, candidates, main, sync
from test_monitor import Fixture


class MemoryIssues:
    def __init__(self):
        self.issues = []
        self.comments = {}
        self.posts = []

    def pages(self, path):
        if "/comments?" in path:
            return self.comments[path.split("?")[0]]
        if "creator=" in path:
            return [i for i in self.issues if i["user"]["login"] == BOT]
        return [i for i in self.issues if i["state"] == "open"]

    def write(self, path, payload):
        self.posts.append((path, payload))
        record = dict(payload, user={"login": BOT})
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
                                    title="Update the Outline SDK WebSocket module"))
        sync(self.api, [self.fork], "1")
        self.api.issues[0].update(number=854, title="Outline compatibility", pull_request={})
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
                                    title="fix(outline): update SDK/x to v0.4.0-dbby.1", pull_request={}))
        sync(self.api, [dict(i, related=[884]) for i in self.rows], "1")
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
                                    title="fix(outline): update SDK/x to v0.4.0-dbby.1", pull_request={}))
        result = sync(self.api, [self.simple, dict(self.simple, sha="f"*40)], "2")
        self.assertEqual(len(result), 1)
        self.assertFalse(self.api.posts)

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
