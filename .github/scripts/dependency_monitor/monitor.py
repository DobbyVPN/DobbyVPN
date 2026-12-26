"""Report upstream dependency revisions without executing dependency code."""

from __future__ import annotations

import argparse
import base64
import functools
import html
import json
import os
from pathlib import Path
import re
from urllib.parse import quote, urlencode

from outline_history import FORK, outline_compare
from github import NotFound, GitHub, Inconclusive, SCHEMA, SHA, read_history, reason
from go_mod import directive, effective, parse

XRAY = "github.com/xtls/xray-core"
OUTLINE = "golang.getoutline.org/sdk"
XRAY_REPO = "XTLS/Xray-core"
OUTLINE_REPO = "OutlineFoundation/outline-sdk"
REPO = r"[\w.-]+/[\w.-]+"
NUMBER = r"(?:0|[1-9][0-9]*)"
STABLE = rf"v({NUMBER})\.({NUMBER})\.({NUMBER})"
FORK_TAG = rf"{STABLE}-dbby\.({NUMBER})"
VERSION = rf"{STABLE}(?:-[a-zA-Z0-9.-]+)?(?:\+incompatible)?"
PSEUDO = r"(?:-|\.)[0-9]{14}-([0-9a-f]{12})(?:\+incompatible)?$"
GO_VERSION = rf"{NUMBER}\.{NUMBER}(?:\.{NUMBER})?"
DATA_ERRORS = (Inconclusive, KeyError, TypeError, AttributeError, IndexError)


def revision(value):
    if not isinstance(value, str) or not re.fullmatch(SHA, value):
        raise Inconclusive("missing or invalid commit SHA")
    return value


def link(repo, namespace, name):
    return f"https://github.com/{repo}/{namespace}/{quote(name, safe='/:')}"


def source_for(module, path):
    if path == XRAY:
        return XRAY_REPO, ""
    if path in (OUTLINE, f"{OUTLINE}/x"):
        return OUTLINE_REPO, path.removeprefix(OUTLINE).lstrip("/")
    if not re.fullmatch(rf"github\.com/{REPO}(?:/[\w.-]+)*", path, re.ASCII):
        raise Inconclusive(f"unsupported effective source for {module}")
    _, owner, repo, *dirs = path.split("/")
    if any(part in (".", "..") for part in (owner, repo, *dirs)):
        raise Inconclusive("invalid effective GitHub source")
    return f"{owner}/{repo}", "/".join(dirs)


def tag_prefix(directory):
    return directory + "/" if directory else ""


class Monitor:
    def __init__(self, api, product_repo, product_go):
        self.api = api
        self.product_repo = product_repo
        self.product_go = product_go

    def repo_json(self, repo, path, **options):
        return self.api.json(f"/repos/{repo}/{path}", **options)

    @functools.cache
    def inventory(self, repo, kind):
        entries = self.api.pages(f"/repos/{repo}/{kind}?per_page=100")
        field = "tag_name" if kind == "releases" else "name"
        result = {}
        for entry in entries:
            name = entry[field]
            if not isinstance(name, str) or name in result:
                raise Inconclusive(f"invalid or ambiguous GitHub {kind} inventory")
            if kind == "releases" and any(type(entry[flag]) is not bool for flag in ("draft", "prerelease")):
                raise Inconclusive("invalid GitHub release flags")
            result[name] = entry
        return result

    def tag(self, repo, name, *, fresh=False):
        root = self.repo_json(repo, f"git/ref/tags/{quote(name)}", fresh=fresh)
        if root["ref"] != f"refs/tags/{name}":
            raise Inconclusive("GitHub returned a different tag ref")
        target = root["object"]
        root_sha = revision(target["sha"])
        visited = set()
        while target["type"] == "tag":
            sha = revision(target["sha"])
            if sha in visited or len(visited) >= 16:
                raise Inconclusive("incomplete annotated tag chain")
            visited.add(sha)
            tag = self.repo_json(repo, f"git/tags/{sha}")
            if revision(tag["sha"]) != sha:
                raise Inconclusive("annotated tag object mismatch")
            target = tag["object"]
        if target["type"] != "commit":
            raise Inconclusive("tag does not resolve to a commit")
        return root_sha, revision(target["sha"])

    def pin(self, repo, directory, version):
        match = re.search(PSEUDO, version)
        if match:
            prefix = match[1]
            commit = revision(self.repo_json(repo, f"commits/{prefix}")["sha"])
            if not commit.startswith(prefix):
                raise Inconclusive("pseudo-version commit prefix mismatch")
            return commit, None
        name = tag_prefix(directory) + version.removesuffix("+incompatible")
        return self.tag(repo, name)[1], name

    def candidate(self, repo, directory, channel):
        releases = self.inventory(repo, "releases")
        tags = releases if channel == "xray-stable" else self.inventory(repo, "tags")
        pattern = re.escape(tag_prefix(directory)) + (FORK_TAG if channel == "fork" else STABLE)
        candidates = []
        for name in tags:
            match = re.fullmatch(pattern, name)
            release = releases.get(name)
            if release and (release["draft"] or (release["prerelease"] and channel != "fork")):
                continue
            if match:
                candidates.append((tuple(map(int, match.groups())), name))
        if not candidates:
            raise Inconclusive("no eligible stable release or module tag")
        _, name = max(candidates)
        object_sha, commit = self.tag(repo, name)
        if channel != "xray-stable" and revision(tags[name]["commit"]["sha"]) != commit:
            raise Inconclusive("tag changed during inventory collection")
        release = releases.get(name)
        publication = "no-visible-release"
        if release is not None:
            publication = "prerelease" if release["prerelease"] else "release"
        detail = {
            "repository": repo,
            "tag": name,
            "tag_object_sha": object_sha,
            "sha": commit,
            "publication": publication,
            "url": link(repo, "releases/tag" if release is not None else "tree", name),
            "commit_url": link(repo, "commit", commit),
        }
        if release is None:
            detail["hidden_draft_possible"] = True
        elif publication == "prerelease":
            detail["review_required"] = True
        return detail

    def compare(self, pin, candidate):
        base, head = pin["sha"], candidate["sha"]
        if base == head:
            return {"relation": "same", "ahead": 0, "behind": 0, "merge_base_sha": base}
        repo = candidate["repository"]
        base_ref, head_ref = base, head
        if pin["repository"].lower() != repo.lower():
            base_owner, head_owner = pin["repository"].split("/")[0], repo.split("/")[0]
            if base_owner.lower() == head_owner.lower():
                raise Inconclusive("ambiguous cross-repository compare owners")
            base_ref, head_ref = f"{base_owner}:{base}", f"{head_owner}:{head}"
        route = f"{base_ref}...{head_ref}"
        try:
            result = self.repo_json(repo, f"compare/{quote(route, safe=':')}?per_page=1")
        except NotFound:
            if pin["repository"] == FORK and repo == OUTLINE_REPO:
                return outline_compare(pin, candidate)
            raise
        merge_base = revision(result["merge_base_commit"]["sha"])
        ahead, behind = result["ahead_by"], result["behind_by"]
        if (revision(result["base_commit"]["sha"]) != base
                or type(ahead) is not int or type(behind) is not int):
            raise Inconclusive("invalid comparison response")
        relation = result["status"]
        if not (
            (relation == "ahead" and ahead > 0 and behind == 0 and merge_base == base)
            or (relation == "behind" and ahead == 0 and behind > 0 and merge_base == head)
            or (relation == "diverged" and ahead > 0 and behind > 0 and merge_base not in (base, head))
        ):
            raise Inconclusive("comparison does not establish commit ancestry")
        return {
            "relation": relation,
            "ahead": ahead,
            "behind": behind,
            "merge_base_sha": merge_base,
            "url": link(repo, "compare", route),
        }

    def compatibility(self, module, pin, candidate, directory):
        repo, sha = candidate["repository"], candidate["sha"]
        path = f"{tag_prefix(directory)}go.mod"
        blob = self.repo_json(repo, f"contents/{quote(path)}?ref={sha}")
        if blob["type"] != "file" or blob["encoding"] != "base64":
            raise Inconclusive("candidate go.mod content unavailable")
        try:
            content = base64.b64decode("".join(blob["content"].split()), validate=True).decode()
        except (ValueError, UnicodeError):
            raise Inconclusive("invalid candidate go.mod content") from None
        parsed = parse(content)
        declared, required_go = directive(parsed, "module"), directive(parsed, "go")
        expected = {module}
        if repo.lower() == pin["repository"].lower():
            expected.add(pin["path"])
        if not re.fullmatch(r"[a-zA-Z0-9._/-]+", declared) or not re.fullmatch(GO_VERSION, required_go):
            raise Inconclusive("unsupported module path or Go version in candidate metadata")
        mismatch = []
        if declared not in expected:
            mismatch.append("candidate Go module path differs from the effective module")
        product_go = tuple(map(int, self.product_go.split(".")))
        candidate_go = tuple(map(int, required_go.split(".")))
        if (candidate_go + (0,))[:3] > (product_go + (0,))[:3]:
            mismatch.append("candidate requires a newer Go toolchain")
        metadata = {
            "status": "mismatch" if mismatch else "metadata_aligned",
            "module": declared,
            "go": required_go,
            "product_go": self.product_go,
            "notes": mismatch,
            "go_mod_url": link(repo, "blob", f"{sha}/{path}"),
        }
        if module == f"{OUTLINE}/x":
            root = [version for path, version in parsed["require"] if path == OUTLINE]
            if len(root) > 1 or any(not re.fullmatch(VERSION, version) for version in root):
                raise Inconclusive("ambiguous Outline root dependency in candidate go.mod")
            metadata["outline_root_requirement"] = root[0] if root else None
        return metadata

    def related(self, candidate):
        items = {}
        links = []
        terms = (candidate["tag"], candidate["sha"][:12], candidate["sha"])
        for term in terms:
            query = urlencode({"q": f'repo:{self.product_repo} in:title,body "{term}"'})
            links.append(f"https://github.com/search?{query}&type=issues")
        try:
            for term in terms:
                query = urlencode({"q": f'repo:{self.product_repo} in:title,body "{term}"', "per_page": 100})
                for item in self.api.pages(f"/search/issues?{query}", "items"):
                    number = item["number"]
                    if type(number) is not int or number < 1:
                        raise Inconclusive("invalid related issue or PR number")
                    kind = "pull" if "pull_request" in item else "issues"
                    state = item["state"]
                    if state not in ("open", "closed"):
                        raise Inconclusive("invalid related issue or PR state")
                    items[number] = {
                        "number": number, "kind": "PR" if kind == "pull" else "issue",
                        "state": state, "url": link(self.product_repo, kind, str(number)),
                    }
            return {"status": "complete", "items": list(items.values()), "search_urls": links}
        except DATA_ERRORS as error:
            return {"status": "inconclusive", "reason": reason(error),
                    "items": list(items.values()), "search_urls": links}

    def evaluate(self, module, channel, repo, directory, pin):
        row = {"module": module, "channel": channel, "pinned": pin}
        try:
            candidate = row["candidate"] = self.candidate(repo, directory, channel)
            row["ancestry"] = self.compare(pin, candidate)
            row["compatibility"] = self.compatibility(module, pin, candidate, directory)
            if self.tag(repo, candidate["tag"], fresh=True) != (candidate["tag_object_sha"], candidate["sha"]):
                raise Inconclusive("candidate tag changed while collecting evidence")
            if pin["tag"] and self.tag(pin["repository"], pin["tag"], fresh=True)[0] != pin["tag_object_sha"]:
                raise Inconclusive("pinned tag changed while collecting evidence")
            relation = row["ancestry"]["relation"]
            status = {"same": "current", "behind": "pin_newer", "diverged": "diverged", "ahead": "update"}[relation]
            ancestry = row["ancestry"]
            if ancestry.get("source") == "git" and ancestry["differing"] == 0 and relation in ("diverged", "ahead"):
                status = "upstream_paths_match"
            if status == "update" and row["compatibility"]["status"] == "mismatch":
                status = "review"
            row["status"] = status
        except DATA_ERRORS as error:
            row.update(status="inconclusive", reason=reason(error))
        if "candidate" in row:
            row["related"] = self.related(row["candidate"])
        return row

    def rows(self, product):
        for module, upstream, directory, channel in (
            (XRAY, XRAY_REPO, "", "xray-stable"),
            (OUTLINE, OUTLINE_REPO, "", "upstream"),
            (f"{OUTLINE}/x", OUTLINE_REPO, "x", "upstream"),
        ):
            pin = {}
            fork = None
            try:
                requested, path, version = effective(product, module)
                if not re.fullmatch(VERSION, requested):
                    raise Inconclusive("unsupported required Go version")
                pin["required_version"] = requested
                if path is None:
                    pin["replacement"] = "local"
                    raise Inconclusive("local Go replacement has no remote revision")
                pin_repo, pin_dir = source_for(module, path)
                if not re.fullmatch(VERSION, version):
                    raise Inconclusive("unsupported effective Go version")
                pin.update(path=path, version=version, repository=pin_repo)
                if upstream == OUTLINE_REPO and pin_repo.lower() != upstream.lower():
                    fork = pin_repo, pin_dir
                sha, tag = self.pin(pin_repo, pin_dir, version)
                pin.update(sha=sha, tag=tag, url=link(pin_repo, "commit", sha))
                if tag:
                    pin["tag_object_sha"] = self.tag(pin_repo, tag)[0]
            except DATA_ERRORS as error:
                for failed_channel in (("fork", channel) if fork else (channel,)):
                    yield {"module": module, "channel": failed_channel, "pinned": pin,
                           "status": "inconclusive", "reason": reason(error)}
                continue
            if fork:
                yield self.evaluate(module, "fork", *fork, pin)
            yield self.evaluate(module, channel, upstream, directory, pin)


def report(api, product_repo, product_sha, run_id, run_attempt, go_mod):
    with api.history_budget():
        history, seen = read_history(api, product_repo, run_id, run_attempt)
    input_problem = None
    try:
        product = parse(go_mod)
        product_go = directive(product, "go")
        if not re.fullmatch(GO_VERSION, product_go):
            raise Inconclusive("unsupported product Go version")
        rows = list(Monitor(api, product_repo, product_go).rows(product))
    except Inconclusive as error:
        input_problem = reason(error)
        rows = []
    for row in rows:
        if row["status"] in ("update", "diverged", "review"):
            key = "|".join((row["module"], row["candidate"]["sha"]))
            row["finding_key"] = key
            if key in seen:
                row["notification"] = "repeat"
            else:
                row["notification"] = {"available": "new", "first_run": "first_observation",
                                       "partial": "history_unknown", "unavailable": "history_unknown"}[history["status"]]
                seen.add(key)
    return {
        "schema": SCHEMA, "product_repository": product_repo, "product_sha": product_sha,
        "run_id": run_id, "run_attempt": run_attempt, "history": history,
        "input_problem": input_problem, "seen": sorted(seen), "dependencies": rows,
    }


def code(value):
    return "<code>" + html.escape(str(value)) + "</code>"


def markdown(data):
    sha = data["product_sha"]
    repo = data["product_repository"]
    history = data["history"]
    lines = ["# Weekly Go dependency monitor", "", f"Product snapshot [{sha}]({link(repo, 'commit', sha)}).", "",
             f"Dedup history: **{history['status']}**" + (f" — {history['reason']}" if history["reason"] else ""),
             "", "Compatibility checks inspect Go module metadata only. Build and runtime compatibility are unverified."]
    if data["input_problem"]:
        lines += ["", f"Product input: **inconclusive** — {data['input_problem']}"]
    for row in data["dependencies"]:
        pin = row["pinned"]
        lines += ["", f"## {code(row['module'])} · {row['channel']}", "",
                  f"Status: **{row['status']}**" + (f" · **{row['notification']}**" if "notification" in row else "")]
        if "reason" in row:
            lines.append(f"- Evidence: {row['reason']}")
        if "required_version" in pin:
            lines.append(f"- Required: {code(pin['required_version'])}")
        if "path" in pin:
            lines.append(f"- Effective pin: {code(pin['path'] + '@' + pin['version'])}")
        if "sha" in pin:
            lines.append(f"- Pinned commit: [{pin['sha']}]({pin['url']})")
        if "candidate" in row:
            c = row["candidate"]
            lines.append(f"- Candidate: [{code(c['tag'])}]({c['url']}) ({c['publication']}), "
                         f"commit [{c['sha']}]({c['commit_url']})")
            if c.get("hidden_draft_possible"):
                lines.append("- The GitHub API shows no release for this tag. A draft may be hidden.")
            if c.get("review_required"):
                lines.append("- Human review required: GitHub marks this Outline fork release as a prerelease.")
        if "ancestry" in row:
            a = row["ancestry"]
            relation = f"[{a['relation']}]({a['url']})" if "url" in a else a["relation"]
            lines.append(f"- Ancestry: {relation}, candidate ahead {a['ahead']}, behind {a['behind']}")
            if a.get("source") == "git":
                lines.append(f"- Git comparison against common ancestor `{a['merge_base_sha']}`: "
                             f"{a['matching']}/{a['upstream_changed']} upstream-changed module paths "
                             f"already identical, {a['differing']} different. "
                             "Differences can include intentional fork patches.")
        if "compatibility" in row:
            c = row["compatibility"]
            lines.append(f"- [Go module metadata]({c['go_mod_url']}): {c['status']}, "
                         f"{code(c['module'])}, Go {c['go']} (product {c['product_go']}).")
            for note in c["notes"]:
                lines.append(f"  - {note}")
            if c.get("outline_root_requirement"):
                lines.append(f"  - Outline x requires root {code(c['outline_root_requirement'])}.")
        if "related" in row:
            related = row["related"]
            matches = ", ".join(f"[{i['kind']} #{i['number']}]({i['url']}) ({i['state']})"
                                for i in related["items"])
            searches = ", ".join(f"[search by {label}]({url})" for label, url in
                                 zip(("tag", "short commit", "full commit"), related["search_urls"]))
            lookup = (f"inconclusive ({related['reason']})" if related["status"] == "inconclusive"
                      else "no matches in product issue/PR title or body")
            details = [matches] if matches else []
            if not matches or related["status"] == "inconclusive":
                details.append(lookup)
            lines.append("- Related work: " + " · ".join([*details, searches]) + ".")
    return "\n".join(lines) + "\n"


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--go-mod", type=Path, default=Path("core/go.mod"))
    parser.add_argument("--repository", required=True)
    parser.add_argument("--sha", required=True)
    parser.add_argument("--run-id", type=int, required=True)
    parser.add_argument("--run-attempt", type=int, required=True)
    parser.add_argument("--json", type=Path, required=True)
    parser.add_argument("--summary", type=Path, required=True)
    args = parser.parse_args()
    if not re.fullmatch(REPO, args.repository, re.ASCII) or args.run_id < 1 or args.run_attempt < 1:
        parser.error("invalid product repository or run identity")
    data = report(GitHub(os.environ.get("GH_TOKEN", "")), args.repository, revision(args.sha),
                  args.run_id, args.run_attempt, args.go_mod.read_text(encoding="utf-8"))
    args.json.write_text(json.dumps(data, indent=2) + "\n", encoding="utf-8")
    with args.summary.open("a", encoding="utf-8") as summary:
        summary.write(markdown(data))


if __name__ == "__main__":
    main()
