"""Read-only GitHub REST transport and workflow report history."""

from __future__ import annotations

from contextlib import contextmanager
from datetime import datetime, timedelta, timezone
import io
from http.client import HTTPException
import json
import re
import signal
from threading import current_thread, main_thread
from time import monotonic
import zipfile
import zlib
from urllib.error import URLError
from urllib.parse import urlencode, urlsplit
from urllib.request import HTTPRedirectHandler, Request, build_opener

API = "https://api.github.com"
SHA = r"[0-9a-f]{40}"
# Accept both module|candidate and the original module|channel|pin|candidate.
SEEN_KEY = re.compile(r"([^|]+)\|(?:[^|]+\|" + SHA + r"\|)?(" + SHA + r")")
WORKFLOW = "dependency_monitor.yml"
ARTIFACT = "dependency-monitor-report"
SCHEMA = 1
MAX_BYTES = 16 * 1024 * 1024
MAX_ATTEMPT_LOOKBACK = 5
REQUEST_SECONDS = 15
HISTORY_SECONDS = 120
API_SECONDS = 600


class Inconclusive(ValueError):
    """The available evidence cannot establish a result."""


class NotFound(Inconclusive):
    """GitHub could not resolve the requested resource."""


class BudgetExhausted(Inconclusive):
    """No more requests fit in the active deadline."""


class NoRedirect(HTTPRedirectHandler):
    def http_error_302(self, req, fp, code, msg, headers):
        # Leave the response to the default error handler without parsing
        # Location. The artifact reader validates the raw header itself.
        return None

    http_error_301 = http_error_303 = http_error_307 = http_error_308 = http_error_302


@contextmanager
def request_alarm(timeout):
    # urllib's socket timeout alone does not bound a slow-drip response.
    # The Ubuntu workflow runs on the main thread with POSIX timers.
    if not hasattr(signal, "setitimer") or current_thread() is not main_thread():
        yield
        return

    def interrupt(signum, frame):
        raise TimeoutError

    handler = signal.signal(signal.SIGALRM, interrupt)
    original = signal.getitimer(signal.ITIMER_REAL)
    started = monotonic()
    try:
        signal.setitimer(signal.ITIMER_REAL, timeout)
        yield
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)
        signal.signal(signal.SIGALRM, handler)
        if original[0]:
            signal.setitimer(signal.ITIMER_REAL, max(0.000001, original[0] - (monotonic() - started)), original[1])


def get(url, headers, *, timeout):
    try:
        with request_alarm(timeout):
            # HTTPError is also a response. Read it without following redirects.
            try:
                response = build_opener(NoRedirect()).open(Request(url, headers=headers), timeout=timeout)
            except URLError as error:
                if not hasattr(error, "code"):
                    raise
                response = error
            with response:
                data = response.read(MAX_BYTES + 1)
                if len(data) > MAX_BYTES:
                    raise Inconclusive("API response exceeds size limit")
                return response.code, response.headers, data
    except (OSError, HTTPException):
        raise Inconclusive("API transport error or timeout") from None


def decode(data):
    try:
        return json.loads(data)
    except (ValueError, UnicodeError):
        raise Inconclusive("invalid API or history JSON") from None


class GitHub:
    def __init__(self, token="", transport=get):
        self.headers = {"Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28"}
        if token:
            self.headers["Authorization"] = f"Bearer {token}"
        self.transport = transport
        self.cache = {}
        self.deadline = monotonic() + API_SECONDS

    @contextmanager
    def history_budget(self):
        total_deadline = self.deadline
        self.deadline = min(total_deadline, monotonic() + HISTORY_SECONDS)
        try:
            yield
        finally:
            self.deadline = total_deadline

    def remaining(self):
        seconds = self.deadline - monotonic()
        if seconds <= 0:
            raise BudgetExhausted("GitHub API time budget exhausted")
        return seconds

    def fetch(self, url, headers):
        timeout = min(REQUEST_SECONDS, self.remaining())
        try:
            return self.transport(url, headers, timeout=timeout)
        finally:
            self.remaining()

    def request(self, url, *, expected=200):
        if not url.startswith(API + "/"):
            raise Inconclusive("invalid GitHub API URL")
        status, headers, data = self.fetch(url, self.headers)
        if status != expected:
            if status == 404:
                raise NotFound("GitHub API HTTP 404")
            raise Inconclusive(f"GitHub API HTTP {status}")
        return headers, data

    def json(self, path, *, fresh=False):
        if fresh or path not in self.cache:
            _, data = self.request(API + path)
            self.cache[path] = decode(data)
        return self.cache[path]

    def pages(self, path, field=None):
        items = []
        url = API + path
        visited = set()
        while url:
            if url in visited or len(visited) >= 50:
                raise Inconclusive("incomplete GitHub API pagination")
            visited.add(url)
            headers, data = self.request(url)
            payload = decode(data)
            page = payload if field is None else payload[field]
            if not isinstance(page, list) or not all(isinstance(item, dict) for item in page):
                raise Inconclusive("invalid GitHub API page")
            items.extend(page)
            if isinstance(payload, dict) and payload.get("incomplete_results"):
                raise Inconclusive("incomplete GitHub search results")
            link = headers.get("Link", "")
            next_links = re.findall(r'<([^>]+)>;\s*rel="next"', link)
            if 'rel="next"' in link and len(next_links) != 1:
                raise Inconclusive("invalid GitHub pagination link")
            url = next_links[0] if next_links else None
            if (not url and isinstance(payload, dict)
                    and payload.get("total_count", 0) > len(items)):
                raise Inconclusive("incomplete GitHub API result count")
        return items

    def history_zip(self, repo, artifact_id):
        headers, _ = self.request(f"{API}/repos/{repo}/actions/artifacts/{artifact_id}/zip", expected=302)
        url = headers.get("Location", "")
        try:
            location = urlsplit(url)
        except ValueError:
            raise Inconclusive("invalid Actions artifact redirect") from None
        if location.scheme != "https" or not location.hostname or location.username or location.password:
            raise Inconclusive("invalid Actions artifact redirect")
        status, _, data = self.fetch(url, {})
        if status != 200:
            raise Inconclusive(f"Actions history download HTTP {status}")
        try:
            with zipfile.ZipFile(io.BytesIO(data)) as archive:
                entry = archive.getinfo("dependency-monitor.json")
                if archive.namelist() != [entry.filename] or entry.file_size > MAX_BYTES:
                    raise Inconclusive("invalid Actions report archive")
                return decode(archive.read(entry))
        except (KeyError, OSError, RuntimeError, NotImplementedError, zipfile.BadZipFile, zlib.error):
            raise Inconclusive("invalid Actions report archive") from None


def completion_time(run):
    try:
        timestamp = datetime.fromisoformat(run["updated_at"].replace("Z", "+00:00"))
    except (AttributeError, KeyError, ValueError):
        raise Inconclusive("missing or invalid Actions completion timestamp") from None
    if timestamp.tzinfo is None:
        raise Inconclusive("Actions completion timestamp is missing a time zone")
    return timestamp


HISTORY_ERRORS = (Inconclusive, KeyError, TypeError, AttributeError)


def execution_identity(run):
    run_id, attempt = run["id"], run["run_attempt"]
    if any(type(value) is not int or value < 1 for value in (run_id, attempt)):
        raise Inconclusive("invalid Actions run identity")
    return run_id, attempt


def completed_attempt(api, repo, run_id, attempt):
    prior = api.json(f"/repos/{repo}/actions/runs/{run_id}/attempts/{attempt}")
    if (execution_identity(prior) != (run_id, attempt)
            or prior["status"] != "completed" or prior["head_branch"] != "main"
            or prior["event"] not in ("schedule", "workflow_dispatch")):
        raise Inconclusive("invalid previous attempt identity")
    return completion_time(prior), prior


def load_seen(api, repo, execution):
    run_id, attempt = execution_identity(execution)
    query = urlencode({"name": f"{ARTIFACT}-{attempt}", "per_page": 100})
    artifacts = api.pages(f"/repos/{repo}/actions/runs/{run_id}/artifacts?{query}", "artifacts")
    if len(artifacts) != 1 or artifacts[0].get("expired") is not False:
        raise Inconclusive("previous Actions report is missing or expired")
    artifact_id = artifacts[0]["id"]
    if type(artifact_id) is not int or artifact_id < 1:
        raise Inconclusive("invalid Actions artifact ID")
    report = api.history_zip(repo, artifact_id)
    if (report["schema"] != SCHEMA or report["product_repository"] != repo
            or report["run_id"] != run_id or report["run_attempt"] != attempt
            or report["product_sha"] != execution["head_sha"]):
        raise Inconclusive("previous Actions report identity mismatch")
    if not isinstance(report["seen"], list):
        raise Inconclusive("invalid Actions report dedup data")
    seen = set()
    for key in report["seen"]:
        match = SEEN_KEY.fullmatch(key) if isinstance(key, str) else None
        if not match:
            raise Inconclusive("invalid Actions report dedup key")
        seen.add("|".join(match.groups()))
    history = report["history"]
    status = history["status"]
    if status in ("unavailable", "partial"):
        if "unread_attempts" not in history:
            # Legacy reports did not record enough evidence to clear a gap.
            return seen, False, set(), True
        unread = history["unread_attempts"]
        unverified = history["unverified"]
        if (not isinstance(unread, list) or type(unverified) is not bool
                or not all(isinstance(item, str) and re.fullmatch(r"[1-9][0-9]*:[1-9][0-9]*", item)
                           for item in unread)):
            raise Inconclusive("invalid Actions report history gaps")
        return seen, False, set(unread), unverified
    if status not in ("available", "first_run"):
        raise Inconclusive("invalid Actions report history status")
    return seen, True, set(), False


def history_result(status, seen, detail=None, unread=(), *, unverified=False):
    history = {"status": status, "reason": detail}
    if status in ("partial", "unavailable"):
        history.update(unread_attempts=sorted(unread), unverified=unverified)
    return history, seen


def read_history(api, repo, run_id, run_attempt):
    """Recover known observations while preserving gaps in execution history."""
    try:
        # The completed filter hides old attempts while their run is being retried.
        # Limit the filtered listing to recent runs. 90 days covers the
        # 30-day rerun window plus 35-day artifact retention with margin.
        cutoff = (datetime.now(timezone.utc).date() - timedelta(days=90)).isoformat()
        path = f"/repos/{repo}/actions/workflows/{WORKFLOW}/runs"
        query = urlencode({"branch": "main", "created": f">={cutoff}", "per_page": 100})
        runs = api.pages(f"{path}?{query}", "workflow_runs")
        if len(runs) >= 1000:
            raise Inconclusive("Actions run listing reached the filtered result limit")
    except HISTORY_ERRORS as error:
        return history_result("unavailable", set(), reason(error))

    candidates = []
    gap = None
    failed = set()
    unverified = False
    attempt_floors = {}

    def queue_previous_attempt(other_id, attempt):
        nonlocal gap, unverified
        # Keep the same floor when a recovered attempt later needs its own
        # predecessor. Each run gets one bounded window across the scan.
        floor = attempt_floors.setdefault(other_id, max(1, attempt - MAX_ATTEMPT_LOOKBACK))
        for number in range(attempt - 1, floor - 1, -1):
            try:
                candidates.append(completed_attempt(api, repo, other_id, number))
                return
            except HISTORY_ERRORS as error:
                failed.add(f"{other_id}:{number}")
                if isinstance(error, BudgetExhausted):
                    gap = reason(error)
                    raise
                gap = gap or reason(error)
        if floor > 1:
            gap = gap or "Actions attempt history lookback limit reached"
            unverified = True

    for run in runs:
        try:
            if (run["id"] == run_id or run["head_branch"] != "main"
                    or run["event"] not in ("schedule", "workflow_dispatch")):
                continue
            other_id, attempt = execution_identity(run)
            if run["status"] == "completed":
                candidates.append((completion_time(run), run))
            elif attempt > 1:
                queue_previous_attempt(other_id, attempt)
        except HISTORY_ERRORS as error:
            gap = gap or reason(error)
            if isinstance(error, BudgetExhausted):
                return history_result("unavailable", set(), gap, failed, unverified=unverified)
            unverified = True
    if run_attempt > 1:
        try:
            queue_previous_attempt(run_id, run_attempt)
        except BudgetExhausted:
            return history_result("unavailable", set(), gap, failed, unverified=unverified)
    if not candidates and gap is None:
        # After a long gap, check existence only. Paging expired history
        # would hit the same filtered-list limit and cannot recover artifacts.
        query = urlencode({"branch": "main", "created": f"<{cutoff}", "per_page": 1})
        try:
            older = api.json(f"{path}?{query}")
            if older["workflow_runs"] != [] or older.get("total_count", 0) != 0:
                return history_result("unavailable", set(), "Actions history predates the report window",
                                      unverified=True)
        except HISTORY_ERRORS as error:
            return history_result("unavailable", set(), reason(error))
        return history_result("first_run", set())

    seen = set()
    found_report = False
    complete_baseline = False
    verified = set()
    inherited_unread = set()
    tied_time = None
    while candidates:
        pending = inherited_unread.difference(verified, failed)
        if complete_baseline and not pending:
            break
        # Keep every report at a tied completion time and look for an older
        # baseline. The tie leaves ordering uncertain even if all are readable.
        candidates.sort(key=lambda entry: entry[0])
        if not complete_baseline and len(candidates) > 1 and candidates[-1][0] == candidates[-2][0]:
            gap = gap or "ambiguous Actions completion order"
            unverified = True
            tied_time = candidates[-1][0]
        completed_at, execution = candidates.pop()
        previous_id, attempt = execution_identity(execution)
        identity = f"{previous_id}:{attempt}"
        # A complete report already covers older attempts. Only an inherited
        # gap warrants reading an older artifact past that baseline.
        if not complete_baseline or identity in pending:
            try:
                recovered, complete, previous_unread, previous_unverified = load_seen(api, repo, execution)
                seen.update(recovered)
                verified.add(identity)
                inherited_unread.update(previous_unread)
                unverified |= previous_unverified
                found_report = True
                first_execution = attempt == 1 and execution.get("run_number") == 1
                if (complete or first_execution) and completed_at != tied_time:
                    complete_baseline = True
                elif not complete:
                    complete_baseline = False
            except HISTORY_ERRORS as error:
                failed.add(identity)
                if isinstance(error, BudgetExhausted):
                    gap = reason(error)
                    break
                gap = gap or reason(error)
        # A missing or partial rerun artifact may still have an older attempt
        # with observations. Merge it into the same completion order.
        if attempt > 1:
            pending = inherited_unread.difference(verified, failed)
            if complete_baseline and not any(
                f"{previous_id}:{number}" in pending
                for number in range(max(1, attempt - MAX_ATTEMPT_LOOKBACK), attempt)
            ):
                continue
            try:
                queue_previous_attempt(previous_id, attempt)
            except BudgetExhausted:
                break

    unread = (failed | inherited_unread) - verified
    if not found_report:
        return history_result("unavailable", set(), gap, unread, unverified=unverified)
    if gap or unread or unverified or not complete_baseline:
        detail = gap or "previous Actions report has incomplete dedup history"
        return history_result("partial", seen, detail, unread, unverified=unverified)
    return history_result("available", seen)


def reason(error):
    # Raw HTTP bodies, redirects and arbitrary JSON fields can contain secrets.
    return str(error) if isinstance(error, Inconclusive) else "invalid API or history data"
