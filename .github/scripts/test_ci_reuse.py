"""Verify merged-PR CI evidence without changing ordinary main reuse."""
from copy import deepcopy
from io import BytesIO
import json
from urllib.parse import parse_qs, urlparse
import unittest

import ci_reuse

REPOSITORY = 'DobbyVPN/DobbyVPN'
SOURCE = 'a' * 40
HEAD = 'b' * 40
TREE = 'c' * 40


class MergedPRCITests(unittest.TestCase):
    def setUp(self):
        repo = {'full_name': REPOSITORY}
        self.pr = {'number': 825, 'merged_at': '2026-12-18T00:00:00Z',
                   'merge_commit_sha': SOURCE, 'head': {'sha': HEAD, 'repo': repo},
                   'base': {'ref': 'main', 'repo': repo}}
        self.trees = {SOURCE: TREE, HEAD: TREE}
        self.run = dict(id=17, head_sha=HEAD, head_branch='feature', event='pull_request',
                        status='completed', conclusion='success', run_attempt=1,
                        path='.github/workflows/ci.yml', repository=repo, head_repository=repo)
        self.jobs = [dict(name=name, status='completed', conclusion='success',
                          steps=[dict(name=step, status='completed', conclusion='success')
                                 for step in ci_reuse.REQUIRED_CI_JOB_STEPS.get(name, ())])
                     for name in ci_reuse.REQUIRED_CI_JOB_NAMES]
        self.calls = []
        self.pr_page = 1

    def api(self, endpoint):
        self.calls.append(endpoint)
        path = endpoint.split('?')[0]
        if path.endswith('/pulls'):
            page = int(parse_qs(urlparse(endpoint).query)['page'][0])
            if page < self.pr_page:
                return [{}] * 100
            return [self.pr]
        if path.startswith('commits/'):
            return {'commit': {'tree': {'sha': self.trees[path.split('/')[1]]}}}
        if path.endswith('/runs'):
            sha = parse_qs(urlparse(endpoint).query)['head_sha'][0]
            runs = [self.run] if sha == self.run['head_sha'] else []
            return {'total_count': len(runs), 'workflow_runs': runs}
        if path == 'actions/runs/17/jobs':
            return {'total_count': len(self.jobs), 'jobs': self.jobs}
        raise AssertionError(endpoint)

    def opener(self, request, *, timeout):
        self.assertEqual(timeout, ci_reuse.API_TIMEOUT_SECONDS)
        endpoint = request.full_url.split(f'/repos/{REPOSITORY}/')[1]
        return BytesIO(json.dumps(self.api(endpoint)).encode())

    def lookup(self, **kwargs):
        return ci_reuse.find_reusable_ci_run(REPOSITORY, SOURCE, 'unit-token',
                                            opener=self.opener, **kwargs)

    def test_exact_tree_merged_pr_is_opt_in(self):
        self.assertIsNone(self.lookup()[0])
        self.assertFalse(any('/pulls?' in call for call in self.calls))
        self.assertEqual(self.lookup(allow_merged_pr=True), (17, 'verified full CI'))
        self.assertIn(f'commits/{SOURCE}', self.calls)
        self.assertIn(f'commits/{HEAD}', self.calls)

    def test_exact_success_does_not_depend_on_pr_api(self):
        self.run.update(head_sha=SOURCE, event='workflow_dispatch')
        self.assertEqual(self.lookup(allow_merged_pr=True)[0], 17)
        self.assertFalse(any('/pulls?' in call for call in self.calls))

    def test_pr_lookup_paginates(self):
        self.pr_page = 2
        self.assertEqual(self.lookup(allow_merged_pr=True)[0], 17)
        self.assertIn(f'commits/{SOURCE}/pulls?per_page=100&page=2', self.calls)

    def test_unmerged_wrong_merge_fork_base_or_head_is_rejected(self):
        original = deepcopy(self.pr)
        for change in (
            {'merged_at': None}, {'merge_commit_sha': 'd' * 40},
            {'head': {'sha': HEAD, 'repo': {'full_name': 'fork/repo'}}},
            {'head': {'sha': 'invalid', 'repo': {'full_name': REPOSITORY}}},
            {'base': {'ref': 'other', 'repo': {'full_name': REPOSITORY}}},
            {'base': {'ref': 'main', 'repo': {'full_name': 'fork/repo'}}},
        ):
            with self.subTest(change=change):
                self.pr = {**original, **change}
                self.assertIsNone(self.lookup(allow_merged_pr=True)[0])

    def test_different_or_missing_tree_is_rejected(self):
        for tree in ('d' * 40, None, ''):
            with self.subTest(tree=tree):
                self.trees[HEAD] = tree
                self.assertIsNone(self.lookup(allow_merged_pr=True)[0])
        self.trees[HEAD] = TREE
        self.trees[SOURCE] = None
        self.assertIsNone(self.lookup(allow_merged_pr=True)[0])

    def test_pr_run_still_requires_trusted_identity_and_full_jobs(self):
        original = deepcopy(self.run)
        for change in (
            {'repository': {'full_name': 'fork/repo'}},
            {'head_repository': {'full_name': 'fork/repo'}},
            {'path': '.github/workflows/other.yml'}, {'event': 'pull_request_target'},
            {'head_sha': 'd' * 40}, {'status': 'in_progress'}, {'conclusion': 'failure'},
            {'run_attempt': 0},
        ):
            with self.subTest(change=change):
                self.run = {**original, **change}
                self.assertIsNone(self.lookup(allow_merged_pr=True)[0])
        self.run = original
        self.jobs = self.jobs[:-1]
        self.assertIsNone(self.lookup(allow_merged_pr=True)[0])

    def test_complete_ci_allows_light_jobs_only_when_explicitly_requested(self):
        self.jobs = [job for job in self.jobs if job['name'] in ('Select CI scope', 'Complete CI')]
        self.assertIsNone(self.lookup(allow_merged_pr=True)[0])
        self.assertEqual(self.lookup(allow_merged_pr=True,
                                    required_job_names=('Select CI scope', 'Complete CI'))[0], 17)
        self.jobs[-1]['conclusion'] = 'skipped'
        self.assertIsNone(self.lookup(allow_merged_pr=True,
                                     required_job_names=('Select CI scope', 'Complete CI'))[0])

    def test_api_errors_fail_closed(self):
        self.trees.clear()
        self.assertIsNone(self.lookup(allow_merged_pr=True)[0])


if __name__ == '__main__':
    unittest.main()
