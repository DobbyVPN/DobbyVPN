"""Product content identity, excluding only the private test revision pin."""
from __future__ import annotations

import hashlib
from pathlib import Path
import re
import subprocess

PIN = '.github/torturer-revision'
SHA = re.compile(r'[0-9a-f]{40}\Z')


def _digest(entries):
    records = []
    seen = set()
    for mode, kind, sha, path in entries:
        if path in seen or not SHA.fullmatch(sha):
            raise ValueError('invalid or duplicate product tree entry')
        seen.add(path)
        if kind != 'tree' and path != PIN:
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
