"""Offline Git fixtures and API failure boundaries."""
from pathlib import Path
import tempfile
import unittest
from unittest.mock import patch

from github import Inconclusive
from monitor import OUTLINE, OUTLINE_REPO, markdown
from outline_history import compare, git, outline_compare
from test_monitor import Fixture, FORK, ROOT_PIN, ROOT_UPSTREAM, X_PIN, X_NEXT, row


class History(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.d = Path(tmp.name)
        git(self.d, "init", "--template=")
        (self.d/"x").mkdir()
        self.base = self.commit("a", "a")
        self.tip = self.commit("b", "b")
        git(self.d, "checkout", "--detach", self.base)
        self.local = self.commit("b", "c")

    def commit(self, root, x):
        (self.d/"go.mod").write_text(root)
        (self.d/"x"/"main.go").write_text(x)
        git(self.d, "add", ".")
        git(self.d, "-c", "user.name=Test", "-c", "user.email=test@example.invalid",
            "commit", "-m", "fixture")
        return git(self.d, "rev-parse", "HEAD").decode().strip()

    def test_graph_and_module_specific_ported_changes(self):
        for base, head, relation in [(self.base, self.tip, "ahead"), (self.tip, self.base, "behind"),
                                     (self.local, self.tip, "diverged"), (self.tip, self.tip, "same")]:
            self.assertEqual(compare(self.d, base, head, False)["relation"], relation)
        a = compare(self.d, self.local, self.tip, False)
        self.assertEqual((a["matching"], a["differing"], a["merge_base_sha"]), (1, 0, self.base))
        b = compare(self.d, self.local, self.tip, True)
        self.assertEqual((b["matching"], b["differing"]), (0, 1))

    def test_reject_unrelated_and_shallow(self):
        git(self.d, "checkout", "--orphan", "other")
        other = self.commit("c", "d")
        with self.assertRaises(Inconclusive):
            compare(self.d, self.local, other, True)
        (self.d/".git"/"shallow").write_text(self.local+"\n")
        with self.assertRaisesRegex(Inconclusive, "incomplete"):
            compare(self.d, self.local, self.tip, False)

    def test_no_fetch_for_untrusted_sources(self):
        for repo, sha in [("untrusted/repo", ROOT_PIN), (FORK, "--option")]:
            with patch("outline_history.git") as call, self.assertRaises(Inconclusive):
                outline_compare(dict(repository=repo, sha=sha), dict(repository=OUTLINE_REPO, sha=self.tip))
            call.assert_not_called()

    def test_404_only_for_independent_fork(self):
        f = Fixture()
        path = f.compare(OUTLINE_REPO, ROOT_PIN, ROOT_UPSTREAM, "diverged", pin_repo=FORK)
        f.put(path, {}, status=404)
        evidence = compare(self.d, self.local, self.tip, False)
        with patch("monitor.outline_compare", return_value=evidence) as call:
            data = f.report()
            call.assert_called_once()
            self.assertEqual(row(data, OUTLINE, "upstream")["status"], "upstream_paths_match")
            self.assertIn("1/1 upstream-changed", markdown(data))
        with patch("monitor.outline_compare", side_effect=Inconclusive("missing history")):
            self.assertEqual(row(f.report(), OUTLINE, "upstream")["status"], "inconclusive")
        f.put(path, {}, status=403)
        f.put(f.compare(FORK, X_PIN, X_NEXT, "ahead"), {}, status=404)
        with patch("monitor.outline_compare") as call:
            data = f.report()
            call.assert_not_called()
            for module, channel in [(OUTLINE, "upstream"), (OUTLINE+"/x", "fork")]:
                self.assertEqual(row(data, module, channel)["status"], "inconclusive")

    def test_git_failure_preserves_stderr_in_inconclusive_reason(self):
        with self.assertRaisesRegex(Inconclusive, r"rc=\d+.*not a git command|unknown"):
            git(self.d, "definitely-not-a-git-subcommand")
