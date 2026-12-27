"""Product content identity for build and candidate comparisons."""
from __future__ import annotations

import hashlib
from pathlib import Path
import re
import subprocess

SHA = re.compile(r'[0-9a-f]{40}\Z')
REPOSITORY_RE = re.compile(r'[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+\Z')


def _digest(entries):
    records = []
    seen = set()
    for mode, kind, sha, path in entries:
        if path in seen or not SHA.fullmatch(sha):
            raise ValueError('invalid or duplicate product tree entry')
        seen.add(path)
        if kind != 'tree':
            records.append(f'{mode} {kind} {sha}\t{path}'.encode())
    if not records:
        raise ValueError('empty product tree')
    return hashlib.sha1(b'\0'.join(sorted(records)) + b'\0').hexdigest()


def product_tree(root: Path, revision: str = 'HEAD') -> str:
    output = subprocess.check_output(['git', '-C', str(root), 'ls-tree', '-rz', '--full-tree', revision])
    entries = []
    for record in output.decode().split('\0'):
        if record:
            identity, path = record.split('\t', 1)
            entries.append((*identity.split(), path))
    return _digest(entries)


def github_product_tree(repository: str, revision: str, api=None) -> str:
    if not SHA.fullmatch(revision):
        raise ValueError('invalid product revision')
    if api is None:
        from build_manifest import _json_command
        api = lambda endpoint: _json_command(["gh", "api", endpoint])
    commit = api(f'repos/{repository}/git/commits/{revision}')
    tree_sha = commit['tree']['sha']
    if not SHA.fullmatch(tree_sha):
        raise ValueError('invalid product commit tree')
    tree = api(f'repos/{repository}/git/trees/{tree_sha}?recursive=1')
    if not isinstance(tree, dict) or tree.get('truncated') is not False or not isinstance(tree.get('tree'), list):
        raise ValueError('complete product tree is unavailable')
    return _digest((item['mode'], item['type'], item['sha'], item['path']) for item in tree['tree'])


def require_same_product(repository: str, original: str, candidate: str, api=None) -> None:
    if not SHA.fullmatch(original) or not SHA.fullmatch(candidate):
        raise ValueError('invalid product revisions')
    if original != candidate and github_product_tree(repository, original, api) != github_product_tree(repository, candidate, api):
        raise ValueError('Build and candidate product trees differ')


def is_main_ancestor(repository: str, source_sha: str, api=None, head_sha: str | None = None) -> bool:
    """Return True only when source_sha is confirmed an ancestor of main (and head_sha if given)."""
    if not isinstance(repository, str) or not REPOSITORY_RE.fullmatch(repository):
        return False
    if not isinstance(source_sha, str) or not SHA.fullmatch(source_sha):
        return False
    if head_sha is not None and (not isinstance(head_sha, str) or not SHA.fullmatch(head_sha)):
        return False
    if api is None:
        from build_manifest import _json_command
        api = lambda endpoint: _json_command(['gh', 'api', endpoint])
    targets = (head_sha, 'main') if head_sha and head_sha != source_sha else ('main',)
    for target in targets:
        compare = api(f'repos/{repository}/compare/{source_sha}...{target}')
        if not isinstance(compare, dict) or compare.get('status') not in {'identical', 'ahead', 'behind', 'diverged'}:
            raise ValueError('invalid GitHub compare response')
        if (
            compare.get('status') not in {'identical', 'ahead'}
            or not isinstance(compare.get('merge_base_commit'), dict)
            or compare['merge_base_commit'].get('sha') != source_sha
        ):
            return False
    return True


def require_main_ancestor(repository: str, source_sha: str, api=None, head_sha: str | None = None) -> None:
    if not is_main_ancestor(repository, source_sha, api=api, head_sha=head_sha):
        raise ValueError(f'{source_sha} is not a merged ancestor on main')
