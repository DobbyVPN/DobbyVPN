"""Publish verified candidates to GitHub Issues only. Never edit user content."""

import json
import os
from pathlib import Path
import re
import sys
from urllib.error import URLError
from urllib.request import build_opener, Request

from github import API, GitHub, Inconclusive, NoRedirect, SHA, decode
from outline_history import FORK
from monitor import FORK_TAG, OUTLINE, OUTLINE_REPO, STABLE, VERSION, XRAY, XRAY_REPO

PRODUCT = "DobbyVPN/DobbyVPN"
BOT = "github-actions[bot]"
FIXER = "botherer-from-hell"
NAMES = {XRAY: "Xray-core", OUTLINE: "Outline SDK", OUTLINE + "/x": "Outline SDK/x"}
BASE = "/repos/" + PRODUCT


def candidates(report):
    """Export a bounded subset, with no free-form remote text or URLs."""
    for row in report["dependencies"]:
        if row["status"] not in ("update", "review", "diverged"):
            continue
        related = row["related"]
        if related["status"] != "complete":
            continue
        pin, new = row["pinned"], row["candidate"]
        if row["channel"] == "fork" and new["repository"] != FORK:
            continue
        yield dict(module=row["module"], channel=row["channel"], version=pin["version"],
                   tag=new["tag"], sha=new["sha"], status=row["status"],
                   stable=new["publication"] == "release",
                   aligned=row["compatibility"]["status"] == "metadata_aligned",
                   root=row["compatibility"].get("outline_root_requirement"),
                   related=[i["number"] for i in related["items"] if i["state"] == "open"][:100])


def source(item):
    module, channel = item["module"], item["channel"]
    if module not in NAMES or item["status"] not in ("update", "review", "diverged"):
        raise ValueError("unexpected module or status")
    if module == XRAY:
        repo = {"xray-stable": XRAY_REPO}[channel]
    else:
        repo = {"upstream": OUTLINE_REPO, "fork": FORK}[channel]
    pattern = ("x/" if module.endswith("/x") else "") + (FORK_TAG if repo == FORK else STABLE)
    for key, rule in (("tag", pattern), ("version", VERSION), ("sha", SHA)):
        if len(item[key]) > 120 or not re.fullmatch(rule, item[key], re.ASCII):
            raise ValueError("invalid candidate metadata")
    return repo


def simple(item):
    # Only a new stable packaging revision on the same Outline version.
    tag = item["tag"].removeprefix("x/")
    return (item["channel"] == "fork" and item["status"] == "update"
            and item["aligned"] is True and item["stable"] is True
            and not item["root"] and re.fullmatch(FORK_TAG, item["version"])
            and tag.split("-")[0] == item["version"].split("-")[0]
            and int(tag.rsplit(".", 1)[1]) > int(item["version"].rsplit(".", 1)[1]))


class Tracker(GitHub):
    def write(self, path, payload):
        # No redirects or automatic retries of non-idempotent operations.
        request = Request(API + BASE + path, data=json.dumps(payload).encode(),
                          headers={**self.headers, "Content-Type": "application/json"})
        with build_opener(NoRedirect()).open(request, timeout=15) as result:
            return decode(result.read(1024 * 1024))


UPDATE = re.compile(
    r"(?:(?:fix|chore|build|ci)\((?P<scope>outline|deps)\):\s*)?"
    r"(?:update|upgrade|bump|refresh)\s+(?:the\s+)?"
    r"(?P<name>xray(?:-core)?|(?:outline\s+)?sdk(?:/x| websocket(?: module)?)?)"
    r"(?:\s+(?:from\s+(?P<previous>\S+)\s+to\s+|to\s+)?(?P<target>\S+))?", re.I)


def related_work(issue, item):
    # A search hit is only a hint. Parse a complete update title, rejecting
    # incidental mentions, documentation work and source-only versions.
    match = UPDATE.fullmatch(issue["title"].strip())
    if not match:
        return False
    name = match["name"].lower()
    target = (match["target"] or "").strip("`")
    if name.startswith("xray"):
        module = XRAY
    else:
        if not name.startswith("outline ") and (match["scope"] or "").lower() != "outline":
            return False
        previous = (match["previous"] or "").strip("`")
        if previous.startswith("x/v") and not (target.startswith("x/v") or name.endswith("/x") or "websocket" in name):
            return False
        nested = name.endswith("/x") or "websocket" in name or target.startswith("x/v")
        module = OUTLINE + "/x" if nested else OUTLINE
    if module != item["module"]:
        return False
    if not target:
        if issue["number"] not in item["related"]:
            return False
        fields = re.findall(r"^target(?: revision| version)?:[ \t]*(.*)$",
                            issue.get("body") or "", re.I | re.M)
        if len(fields) != 1:
            return False
        target = fields[0].strip(" `\r")
    tags = {item["tag"], item["sha"], item["sha"][:12]}
    if module == OUTLINE + "/x":
        tags.add(item["tag"].removeprefix("x/"))
    return target in tags


def check_main(api, expected):
    if api.json(BASE + "/commits/main", fresh=True)["sha"] != expected:
        raise SystemExit("Stale report. Run again on the current main branch.")


def recorded(ticket, comment):
    if ticket["state"] == "open":
        return True
    # GitHub uses UTC timestamps with second precision. A tie cannot prove
    # that the maintainer saw this revision before closing the issue.
    return (ticket["state"] == "closed" and ticket.get("closed_at")
            and comment["created_at"] < ticket["closed_at"])


def sync(api, items, run, expected):
    if not items:
        return []
    if not re.fullmatch(r"[1-9][0-9]*", run) or len(items) > 5:
        raise ValueError("invalid run or report size")
    for item in items:
        source(item)
    # Fetch directly, not via a possibly stale search index. Include closed
    # bot issues so that a dismissed revision stays dismissed.
    owned = api.pages(BASE + "/issues?state=all&creator=github-actions%5Bbot%5D&per_page=100")
    opened = api.pages(BASE + "/issues?state=open&per_page=100")
    owned = {i["number"]: i for i in [*owned, *opened]}.values()
    results = []
    for module, name in NAMES.items():
        marker = f"<!-- dependency-monitor:{module} -->"
        tickets = [i for i in owned if i["user"]["login"] == BOT and "pull_request" not in i
                   and (i.get("body") or "").startswith(marker)]
        active = [i for i in tickets if i["state"] == "open"]
        if len(active) > 1:
            results.append(f"{name}: multiple open tracking issues, review manually")
            continue
        batch = {}
        for item in items:
            if item["module"] == module:
                batch.setdefault(item["sha"], item)
        if not batch:
            continue
        seen = set()
        for ticket in tickets:
            texts = [ticket["body"]]
            if ticket["comments"]:
                comments = api.pages(BASE + f"/issues/{int(ticket['number'])}/comments?per_page=100")
                texts.extend(c["body"] for c in comments if c["user"]["login"] == BOT and recorded(ticket, c))
            for text in texts:
                seen.update(re.findall(r"<!-- revision:(" + SHA + r") -->", text))
        active_numbers = {i["number"] for i in active}
        new = []
        for sha, item in batch.items():
            if sha in seen:
                continue
            # Existing human issues or PRs own their own lifecycle.
            matches = [i["number"] for i in opened if i["number"] not in active_numbers
                       and related_work(i, item)]
            if matches:
                results.append(f"{name}: existing work " + ", ".join(f"#{n}" for n in matches))
                continue
            new.append(item)
        if not new:
            continue
        lines = []
        for item in new:
            sha = item["sha"]
            lines += [f"<!-- revision:{sha} -->",
                      f"- {item['channel']}: `{item['version']}` → "
                      f"[`{item['tag']}`](https://github.com/{source(item)}/commit/{sha}) "
                      f"({item['status']})"]
        if any(i["status"] == "diverged" for i in new):
            lines.append("Check which upstream changes are already ported. Preserve intentional fork "
                         "patches and verify any remaining differences before proposing an update.")
        lines += ["", f"[Check the weekly report](https://github.com/{PRODUCT}/actions/runs/{run}) "
                  "for compatibility evidence. Verify upstream changes, licensing and regression tests "
                  "before changing the pin."]
        body = "\n".join(lines)
        if active:
            number = int(active[0]["number"])
            path = f"/issues/{number}"
            ticket = api.json(BASE + path, fresh=True)
            if (ticket["state"] != "open" or ticket["user"]["login"] != BOT
                    or not (ticket.get("body") or "").startswith(marker)):
                raise Inconclusive("Tracking issue closed or changed before publication")
            check_main(api, expected)
            comment = api.write(path + "/comments", {"body": body})
            if not recorded(api.json(BASE + path, fresh=True), comment):
                raise Inconclusive("Tracking issue closed during publication. Rerun to track late revisions.")
            results.append(f"{name}: updated #{number}")
        else:
            issue = {"title": f"Review {name} dependency updates", "body": marker + "\n" + body}
            if len(batch) == 1 and simple(new[0]):
                issue["assignees"] = [FIXER]
            check_main(api, expected)
            created = api.write("/issues", issue)
            results.append(f"{name}: created #{int(created['number'])}")
            if "assignees" in issue and FIXER not in [u["login"] for u in created.get("assignees", [])]:
                results.append(f"{name}: check assignment manually")
    return list(dict.fromkeys(results))


def main():
    if sys.argv[1:] == ["export"]:
        report = json.loads((Path(os.environ["RUNNER_TEMP"]) / "dependency-monitor.json").read_text())
        with open(os.environ["GITHUB_OUTPUT"], "a") as out:
            print("findings=" + json.dumps(list(candidates(report)), separators=(",", ":")), file=out)
        return
    if (sys.argv[1:] != ["sync"] or os.environ["GITHUB_REPOSITORY"] != PRODUCT
            or os.environ["GITHUB_REF"] != "refs/heads/main"
            or os.environ["GITHUB_EVENT_NAME"] not in ("schedule", "workflow_dispatch")):
        raise SystemExit("Unexpected issue publisher context")
    api = Tracker(os.environ["GH_TOKEN"])
    try:
        expected = os.environ["GITHUB_SHA"]
        check_main(api, expected)
        results = sync(api, json.loads(os.environ["FINDINGS"]), os.environ["GITHUB_RUN_ID"], expected)
    except (Inconclusive, URLError, OSError, ValueError, KeyError, TypeError):
        raise SystemExit("Issue synchronization failed. Check permissions and the report.") from None
    with open(os.environ["GITHUB_STEP_SUMMARY"], "a") as summary:
        print("## Dependency issues", *(results or ["No new issues or comments."]), sep="\n\n", file=summary)


if __name__ == "__main__":
    main()
