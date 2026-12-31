"""Read only commit graphs and trees, never check out or execute remote files."""
import os
import re
import subprocess
import tempfile

from github import Inconclusive, SHA

FORK = "DobbyVPN/outline-sdk-dbby"
UPSTREAM = "OutlineFoundation/outline-sdk"


def git(directory, *args):
    env = dict(PATH=os.environ["PATH"], HOME=str(directory), GIT_CONFIG_NOSYSTEM="1",
               GIT_TERMINAL_PROMPT="0", GIT_ALLOW_PROTOCOL="https", LC_ALL="C")
    try:
        return subprocess.run(
            ["git", "-c", "http.followRedirects=false", "-c", "core.hooksPath=/dev/null",
             *args], cwd=directory, env=env, check=True, stdout=subprocess.PIPE,
            stderr=subprocess.PIPE, stdin=subprocess.DEVNULL, timeout=60).stdout
    except subprocess.CalledProcessError as exc:
        err = (exc.stderr or b"").decode("utf-8", errors="replace").strip()
        out = (exc.stdout or b"").decode("utf-8", errors="replace").strip()
        detail = f"stderr={err} | stdout={out}" if (err and out) else (err or out)
        suffix = f" (rc={exc.returncode}: {detail})" if detail else f" (rc={exc.returncode})"
        raise Inconclusive(f"Outline history unavailable or unrelated{suffix}") from None
    except (OSError, subprocess.SubprocessError) as exc:
        extra = ""
        if isinstance(exc, subprocess.TimeoutExpired):
            err = (exc.stderr or b"").decode("utf-8", errors="replace").strip() if isinstance(exc.stderr, bytes) else (exc.stderr or "").strip()
            out = (exc.stdout or b"").decode("utf-8", errors="replace").strip() if isinstance(exc.stdout, bytes) else (exc.stdout or "").strip()
            streams = f"stderr={err} | stdout={out}" if (err and out) else (err or out or "(empty output)")
            extra = f": {streams}"
        raise Inconclusive(f"Outline history unavailable or unrelated ({type(exc).__name__}: {exc}{extra})") from None


def paths(directory, left, right, scope):
    names = git(directory, "diff", "--no-ext-diff", "--no-renames", "--name-only",
                "-z", left, right, "--", *scope)
    return set(names.split(b"\0")) - {b""}


def compare(directory, base, head, submodule):
    if not all(re.fullmatch(SHA, sha) for sha in (base, head)):
        raise Inconclusive("invalid Outline revision")
    if git(directory, "rev-parse", "--is-shallow-repository").strip() != b"false":
        raise Inconclusive("incomplete Outline history")
    common = git(directory, "merge-base", "--all", base, head).strip()
    if not re.fullmatch(SHA.encode(), common):
        raise Inconclusive("ambiguous Outline merge base")
    ancestor = common.decode()
    behind, ahead = map(int, git(directory, "rev-list", "--left-right", "--count",
                                 base + "..." + head).split())
    relation = ("diverged" if behind else "ahead") if ahead else ("behind" if behind else "same")
    scope = ["x/"] if submodule else [":(exclude)x/**"]
    changed = paths(directory, ancestor, head, scope)
    remaining = changed & paths(directory, base, head, scope)
    return dict(relation=relation, ahead=ahead, behind=behind, merge_base_sha=ancestor,
                source="git", upstream_changed=len(changed), matching=len(changed - remaining),
                differing=len(remaining))


def outline_compare(pin, candidate):
    try:
        return fetch_and_compare(pin, candidate)
    except OSError:
        raise Inconclusive("Outline temporary storage unavailable") from None


def fetch_and_compare(pin, candidate):
    base, head = pin["sha"], candidate["sha"]
    if (pin["repository"] != FORK or candidate["repository"] != UPSTREAM
            or not all(re.fullmatch(SHA, sha) for sha in (base, head))):
        raise Inconclusive("unexpected Outline sources")
    with tempfile.TemporaryDirectory() as directory:
        git(directory, "init", "--bare", "--template=")
        for repo, sha in ((FORK, base), (UPSTREAM, head)):
            git(directory, "fetch", "--no-auto-maintenance", "--no-tags", "--no-recurse-submodules",
                "https://github.com/" + repo + ".git", sha)
            if git(directory, "rev-parse", "--verify", "FETCH_HEAD^{commit}").strip() != sha.encode():
                raise Inconclusive("unexpected Outline fetch result")
        return compare(directory, base, head, candidate["tag"].startswith("x/"))
