"""Require trusted Core and completed main-dispatch CLI before release work."""
from __future__ import annotations

import re

from ci_reuse import merged_pr_head_shas, missing_or_failed_required_jobs


def require_hosted_suites(repository, source_sha, api):
    selected = {}
    for workflow in ('torturer_core.yml', 'torturer_cli.yml'):
        eligible = []
        for merged_pr in ((False, True) if workflow == 'torturer_core.yml' else (False,)):
            heads = merged_pr_head_shas(
                repository, source_sha, lambda path: api(f'repos/{repository}/{path}'),
            ) if merged_pr else set()
            for sha in sorted(heads) if merged_pr else (source_sha,):
                page = 1
                while True:
                    value = api(f'repos/{repository}/actions/workflows/{workflow}/runs?head_sha={sha}&per_page=100&page={page}')
                    runs = value.get('workflow_runs') if isinstance(value, dict) else None
                    if not isinstance(runs, list):
                        raise ValueError(f'{workflow}: workflow list unavailable')
                    for run in runs:
                        if not isinstance(run, dict):
                            continue
                        event = run.get('event')
                        exact = (run.get('head_sha') == source_sha and (
                            (event == 'workflow_dispatch' or (event == 'push' and run.get('head_branch') == 'main'))
                            if workflow == 'torturer_core.yml' else
                            (event == 'workflow_dispatch' and run.get('head_branch') == 'main')))
                        pr = event == 'pull_request' and run.get('head_sha') in heads
                        if (not (exact or pr)
                                or run.get('path', '').split('@')[0] not in {
                                    f'.github/workflows/{workflow}', f'{repository}/.github/workflows/{workflow}'}
                                or (run.get('repository') or {}).get('full_name') != repository
                                or (run.get('head_repository') or {}).get('full_name') != repository
                                or type(run.get('id')) is not int or run['id'] <= 0
                                or type(run.get('run_attempt')) is not int or run['run_attempt'] < 1):
                            continue
                        eligible.append(run)
                    if len(runs) < 100:
                        break
                    page += 1
            if eligible:
                break
        if not eligible:
            raise ValueError(f'{workflow}: no trusted run for the selected commit')
        run = max(eligible, key=lambda r: r['id'])
        jobs = []
        page = 1
        while True:
            result = api(f'repos/{repository}/actions/runs/{run["id"]}/jobs?filter=latest&per_page=100&page={page}')
            values = result.get('jobs') if isinstance(result, dict) else None
            if not isinstance(values, list):
                raise ValueError(f'{workflow}: jobs unavailable')
            jobs.extend(values)
            if len(values) < 100:
                break
            page += 1
        required = {'Core / linux', 'Core / linux-arm', 'Core / windows',
                    'Core / macos', 'Core / android', 'Fast behavioral tests'}
        if workflow == 'torturer_cli.yml':
            required = {'start_vpn', 'stop_vpn', 'cli / linux', 'cli / android', 'Live CLI behavioral tests'}
            windows = {j.get('name') for j in jobs if isinstance(j, dict)
                       and isinstance(j.get('name'), str) and j['name'].startswith('cli / windows-')}
            if windows:
                shards = {int(match[1]) for name in windows
                          if (match := re.fullmatch(r'cli / windows-([1-9][0-9]*)', name))}
                if (len(shards) != len(windows) or len(shards) < 2
                        or sorted(shards) != list(range(1, len(shards) + 1))):
                    raise ValueError(f'{workflow}: Windows shards must be contiguous from 1, including 1 and 2')
                required.update(windows)
            else:
                required.add('cli / windows')
        failures = missing_or_failed_required_jobs({'jobs': jobs}, tuple(sorted(required)))
        if run.get('status') != 'completed' or run.get('conclusion') != 'success' or failures:
            raise ValueError(f'{workflow}: required checks are not green: {", ".join(failures)}')
        selected[workflow] = run['id']
    return selected
