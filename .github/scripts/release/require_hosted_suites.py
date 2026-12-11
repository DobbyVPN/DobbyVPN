"""Require exact-commit Core and all hosted CLI lanes before release work."""
from __future__ import annotations


def require_hosted_suites(repository, source_sha, api):
    selected = {}
    for workflow, required in (
        ('torturer_core.yml', {'Fast behavioral tests'}),
        ('torturer_cli.yml', {'cli / linux', 'cli / windows', 'cli / android'}),
    ):
        value = api(f'repos/{repository}/actions/workflows/{workflow}/runs?head_sha={source_sha}&per_page=100')
        runs = value.get('workflow_runs') if isinstance(value, dict) else None
        if not isinstance(runs, list):
            raise ValueError(f'{workflow}: workflow list unavailable')
        eligible = [r for r in runs if isinstance(r, dict) and r.get('head_sha') == source_sha
                    and r.get('head_branch') == 'main' and r.get('event') == 'push'
                    and r.get('path', '').split('@')[0] == f'.github/workflows/{workflow}'
                    and r.get('repository', {}).get('full_name') == repository]
        if not eligible:
            raise ValueError(f'{workflow}: no exact-commit main push run')
        run = max(eligible, key=lambda r: r['id'])
        passing = set()
        page = 1
        while True:
            result = api(f'repos/{repository}/actions/runs/{run["id"]}/jobs?filter=latest&per_page=100&page={page}')
            jobs = result.get('jobs') if isinstance(result, dict) else None
            if not isinstance(jobs, list):
                raise ValueError(f'{workflow}: jobs unavailable')
            passing.update(j.get('name') for j in jobs if j.get('status') == 'completed' and j.get('conclusion') == 'success')
            if len(jobs) < 100:
                break
            page += 1
        if run.get('status') != 'completed' or run.get('conclusion') != 'success' or not required <= passing:
            raise ValueError(f'{workflow}: required exact-commit checks are not green')
        selected[workflow] = run['id']
    return selected
