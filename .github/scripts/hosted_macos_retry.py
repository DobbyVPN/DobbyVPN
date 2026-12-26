#!/usr/bin/env python3
"""Retry PR macOS jobs explicitly cancelled before a hosted runner was allocated."""

from __future__ import annotations

from dataclasses import dataclass
from datetime import datetime, timezone
from email.utils import parsedate_to_datetime
import copy
import json
import os
import re
import socket
import sys
import time
from urllib.error import HTTPError, URLError
from urllib.parse import urlsplit
from urllib.request import Request, urlopen


API_ROOT = "https://api.github.com"
API_TIMEOUT_SECONDS = 30
ACTIONS_APP_ID = 15368
HOSTED_UNAVAILABLE_MESSAGE = (
    "The job was not acquired by Runner of type hosted even after multiple attempts"
)
RETRY_LIMIT = 10
CONTROLLER_SECONDS = 350 * 60
POLL_SECONDS = 15
MAX_PAGES = 100
MAX_SECONDARY_RETRIES = 3
SECONDARY_BASE_WAIT = 60
REPOSITORY_RE = re.compile(r"^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$")
SHA_RE = re.compile(r"^[0-9a-f]{40}$")


@dataclass(frozen=True)
class Target:
    workflow_path: str
    workflow_name: str
    workflow_file: str
    job_name: str
    aggregate_name: str
    label: str


TARGETS = (
    Target(
        workflow_path=".github/workflows/ci.yml",
        workflow_name="CI",
        workflow_file="ci.yml",
        job_name="Apple development checks",
        aggregate_name="Complete CI",
        label="macos-26",
    ),
    Target(
        workflow_path=".github/workflows/torturer_core.yml",
        workflow_name="Torturer Core",
        workflow_file="torturer_core.yml",
        job_name="Core / macos",
        aggregate_name="Fast behavioral tests",
        label="macos-26",
    ),
)


class Skip(Exception):
    def __init__(self, reason: str):
        super().__init__(reason)
        self.reason = reason


class APIError(Exception):
    def __init__(self, reason: str):
        super().__init__(reason)
        self.reason = reason


class DeadlineExceeded(Exception):
    pass


class TransportError(Exception):
    pass


class APIConflict(Exception):
    def __init__(self, status: int):
        super().__init__(f"http-{status}")
        self.status = status


class APIUncertain(Exception):
    def __init__(self, reason: str):
        super().__init__(reason)
        self.reason = reason


class RateLimitWait(Exception):
    def __init__(self, seconds: float, *, secondary: bool):
        super().__init__(seconds)
        self.seconds = seconds
        self.secondary = secondary


class Exhausted(Exception):
    def __init__(self, candidate: "Candidate"):
        super().__init__("retry-budget")
        self.candidate = candidate


@dataclass(frozen=True)
class Budget:
    sleep: object
    monotonic: object
    deadline: float

    @classmethod
    def start(cls, sleep, monotonic) -> "Budget":
        return cls(sleep=sleep, monotonic=monotonic, deadline=monotonic() + CONTROLLER_SECONDS)

    def check(self) -> None:
        if self.monotonic() > self.deadline:
            raise DeadlineExceeded()

    def wait(self, seconds: float) -> None:
        if seconds < 0:
            raise APIError("invalid-wait")
        if seconds == 0:
            return
        if seconds > self.deadline - self.monotonic():
            raise DeadlineExceeded()
        self.sleep(seconds)


@dataclass
class RawResponse:
    status: int
    headers: dict[str, str]
    body: bytes


@dataclass(frozen=True)
class ParsedJob:
    id: int
    run_id: int
    run_attempt: int
    head_sha: str
    name: str
    status: str
    conclusion: object
    steps: list
    labels: tuple[str, ...]
    runner_id: object
    runner_name: object
    started: datetime | None
    completed: datetime | None


@dataclass(frozen=True)
class Candidate:
    run_id: int
    workflow_id: int
    repository_id: int
    pr_number: int
    head_sha: str
    head_branch: str
    head_repo_name: str
    head_repo_id: int
    run_attempt: int
    target_job_id: int
    used_retries: int


def _headers(response) -> dict[str, str]:
    raw = getattr(response, "headers", None)
    if raw is None:
        return {}
    try:
        items = raw.items()
    except AttributeError:
        return {}
    return {str(key).lower(): str(value) for key, value in items}


def _raw_request(opener, url: str, method: str, token: str,
                 if_none_match: str | None = None) -> RawResponse:
    headers = {
        "Accept": "application/vnd.github+json",
        "Authorization": f"Bearer {token}",
        "User-Agent": "dobbyvpn-hosted-macos-retry",
    }
    if if_none_match:
        headers["If-None-Match"] = if_none_match
    request = Request(url, method=method, headers=headers)
    try:
        response = opener(request, timeout=API_TIMEOUT_SECONDS)
    except HTTPError as error:
        response = error
    except (URLError, TimeoutError, socket.timeout, OSError) as error:
        raise TransportError("transport") from error
    try:
        status = getattr(response, "status", None)
        if status is None and hasattr(response, "getcode"):
            status = response.getcode()
        if type(status) is not int:
            raise TransportError("status")
        body = response.read()
        if not isinstance(body, (bytes, bytearray)):
            raise TransportError("body")
        return RawResponse(status=status, headers=_headers(response), body=bytes(body))
    except (TimeoutError, socket.timeout, OSError) as error:
        raise TransportError("read") from error
    finally:
        close = getattr(response, "close", None)
        if close is not None:
            close()


def _parse_prefixed_int(headers: dict[str, str], name: str) -> int | None:
    raw = headers.get(name)
    if raw is None:
        return None
    try:
        value = int(raw)
    except (TypeError, ValueError) as error:
        raise APIError("invalid-rate-header") from error
    if value < 0:
        raise APIError("invalid-rate-header")
    return value


def _parse_retry_after(value: str, now: float) -> float:
    try:
        seconds = float(value)
    except (TypeError, ValueError):
        try:
            moment = parsedate_to_datetime(value)
        except (TypeError, ValueError, IndexError) as error:
            raise APIError("invalid-rate-header") from error
        if moment.tzinfo is None:
            moment = moment.replace(tzinfo=timezone.utc)
        seconds = moment.timestamp() - now
    if seconds < 0:
        return 0.0
    return seconds


def _json_body(body: bytes):
    try:
        return json.loads(body.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as error:
        raise APIError("malformed-json") from error


def _next_link(header: object) -> str | None:
    if header is None or header == "":
        return None
    if not isinstance(header, str):
        raise APIError("malformed-pagination")
    matches = list(re.finditer(r"<([^<>]+)>\s*;\s*([^,]+)", header))
    if not matches:
        raise APIError("malformed-pagination")
    for match in matches:
        params = match.group(2)
        rel_match = re.search(r'rel\s*=\s*"?([^";\s]+)"?', params, re.IGNORECASE)
        if rel_match and "next" in rel_match.group(1):
            return match.group(1)
    return None


class GitHubAPI:
    def __init__(self, repository: str, repository_id: int, token: str,
                 budget: Budget, opener, now):
        self.repository = repository
        self.repository_id = repository_id
        self.token = token
        self.budget = budget
        self.opener = opener
        self.now = now
        self.cache: dict[str, dict] = {}
        self.blocked_until = 0.0
        self.poll_interval = 0

    def _url(self, relative: str) -> str:
        return f"{API_ROOT}/repos/{self.repository}/{relative}"

    def _validate_next(self, url: str) -> str:
        parts = urlsplit(url)
        prefixes = (
            f"/repos/{self.repository}/",
            f"/repositories/{self.repository_id}/",
        )
        if (parts.scheme != "https" or parts.netloc != "api.github.com"
                or parts.username is not None or parts.password is not None
                or parts.fragment
                or not any(parts.path.startswith(prefix) for prefix in prefixes)):
            raise APIError("malformed-pagination")
        return url

    def _record_headers(self, headers: dict[str, str]) -> None:
        remaining = _parse_prefixed_int(headers, "x-ratelimit-remaining")
        reset = _parse_prefixed_int(headers, "x-ratelimit-reset")
        if remaining == 0:
            if reset is None:
                raise APIError("invalid-rate-header")
            delay = max(0.0, reset - self.now())
            self.blocked_until = max(self.blocked_until,
                                     self.budget.monotonic() + delay)
        elif remaining is not None and remaining > 0:
            self.blocked_until = 0.0
        poll = _parse_prefixed_int(headers, "x-poll-interval")
        if poll is not None and poll > 0:
            self.poll_interval = max(self.poll_interval, poll)

    def _rate_wait(self, response: RawResponse) -> tuple[float | None, bool] | None:
        if response.status not in {403, 429}:
            return None
        retry_after = response.headers.get("retry-after")
        if retry_after is not None:
            return _parse_retry_after(retry_after, self.now()), False
        remaining = _parse_prefixed_int(response.headers, "x-ratelimit-remaining")
        reset = _parse_prefixed_int(response.headers, "x-ratelimit-reset")
        if remaining == 0:
            if reset is None:
                raise APIError("invalid-rate-header")
            return max(0.0, reset - self.now()), False
        secondary = response.status == 429
        if not secondary:
            try:
                payload = _json_body(response.body)
                message = payload.get("message", "") if isinstance(payload, dict) else ""
            except APIError:
                message = ""
            if isinstance(message, str):
                lowered = message.lower()
                secondary = ("secondary rate limit" in lowered
                             or "abuse detection" in lowered)
        if secondary:
            return None, True
        return None

    def _wait_blocked(self, *, for_post: bool) -> None:
        self.budget.check()
        delay = self.blocked_until - self.budget.monotonic()
        if delay <= 0:
            return
        if for_post:
            raise RateLimitWait(delay, secondary=False)
        try:
            self.budget.wait(delay)
        except DeadlineExceeded as error:
            raise APIError("rate-limit-deadline") from error

    def _get_once(self, url: str):
        secondary_attempts = 0
        while True:
            self._wait_blocked(for_post=False)
            cached = self.cache.get(url)
            if_none_match = cached.get("etag") if cached else None
            try:
                response = _raw_request(
                    self.opener, url, "GET", self.token,
                    if_none_match=if_none_match,
                )
            except TransportError as error:
                raise APIError("transport") from error
            self._record_headers(response.headers)
            rate = self._rate_wait(response)
            if rate is not None:
                delay, secondary = rate
                if delay is None:
                    if secondary_attempts >= MAX_SECONDARY_RETRIES:
                        raise APIError("rate-limit-exhausted")
                    delay = SECONDARY_BASE_WAIT * (2 ** secondary_attempts)
                    secondary_attempts += 1
                try:
                    self.budget.wait(delay)
                except DeadlineExceeded as error:
                    raise APIError("rate-limit-deadline") from error
                continue
            if response.status == 304:
                if cached is None:
                    raise APIError("unexpected-304")
                return copy.deepcopy(cached["payload"]), cached.get("link")
            if response.status == 200:
                payload = _json_body(response.body)
                entry = {
                    "etag": response.headers.get("etag"),
                    "payload": payload,
                    "link": response.headers.get("link"),
                }
                self.cache[url] = entry
                return copy.deepcopy(payload), entry["link"]
            raise APIError(f"http-{response.status}")

    def get_object(self, relative: str) -> dict:
        payload, _ = self._get_once(self._url(relative))
        if not isinstance(payload, dict):
            raise APIError("malformed-response")
        return payload

    def paginate(self, relative: str, collection_key: str | None):
        url = self._url(relative)
        items = []
        total = None
        seen = set()
        pages = 0
        while True:
            if url in seen:
                raise APIError("pagination-loop")
            seen.add(url)
            pages += 1
            if pages > MAX_PAGES:
                raise APIError("pagination-limit")
            payload, link = self._get_once(url)
            if collection_key is None:
                if not isinstance(payload, list):
                    raise APIError("malformed-response")
                page_items = payload
            else:
                if (not isinstance(payload, dict)
                        or not isinstance(payload.get(collection_key), list)):
                    raise APIError("malformed-response")
                count = payload.get("total_count")
                if type(count) is not int or count < 0:
                    raise APIError("malformed-response")
                if total is None:
                    total = count
                elif total != count:
                    raise APIError("inconsistent-pagination")
                page_items = payload[collection_key]
            items.extend(page_items)
            next_url = _next_link(link)
            if next_url is None:
                break
            url = self._validate_next(next_url)
        if total is not None and total != len(items):
            raise APIError("incomplete-pagination")
        return items

    def rerun_job(self, job_id: int, secondary_attempts: int) -> None:
        self._wait_blocked(for_post=True)
        url = self._url(f"actions/jobs/{job_id}/rerun")
        try:
            response = _raw_request(self.opener, url, "POST", self.token)
        except TransportError as error:
            raise APIUncertain("post-transport") from error
        if response.status == 201:
            self._record_headers(response.headers)
            return
        if response.status in {403, 429}:
            rate = self._rate_wait(response)
            if rate is not None:
                delay, secondary = rate
                if delay is None:
                    if secondary_attempts >= MAX_SECONDARY_RETRIES:
                        raise APIError("rate-limit-exhausted")
                    delay = SECONDARY_BASE_WAIT * (2 ** secondary_attempts)
                    self._record_headers(response.headers)
                    raise RateLimitWait(delay, secondary=True)
                self._record_headers(response.headers)
                raise RateLimitWait(delay, secondary=False)
        self._record_headers(response.headers)
        if response.status in {403, 409, 422}:
            raise APIConflict(response.status)
        if response.status >= 500:
            raise APIUncertain(f"post-http-{response.status}")
        raise APIError(f"http-{response.status}")


def _positive_int(value) -> bool:
    return type(value) is int and value > 0


def _nonnegative_int(value) -> bool:
    return type(value) is int and value >= 0


def _parse_time(value) -> datetime | None:
    if not isinstance(value, str) or not value:
        return None
    try:
        moment = datetime.fromisoformat(value.replace("Z", "+00:00"))
    except ValueError:
        return None
    if moment.tzinfo is None:
        moment = moment.replace(tzinfo=timezone.utc)
    return moment.astimezone(timezone.utc)


def _extract_repo_identity(value) -> tuple[str, int] | None:
    if not isinstance(value, dict):
        return None
    name = value.get("full_name")
    ident = value.get("id")
    if not isinstance(name, str) or not name or not _positive_int(ident):
        return None
    return name, ident


def _normalize_workflow_path(value, repository: str) -> str | None:
    if not isinstance(value, str):
        return None
    path = value.split("@", 1)[0].lstrip("/")
    prefix = f"{repository}/"
    if path.startswith(prefix):
        path = path[len(prefix):]
    return path or None


def _find_target(workflow_name, workflow_path, repository: str) -> Target | None:
    if not isinstance(workflow_name, str) or not isinstance(workflow_path, str):
        return None
    normalized = _normalize_workflow_path(workflow_path, repository)
    for target in TARGETS:
        if target.workflow_name == workflow_name and target.workflow_path == normalized:
            return target
    return None


def _preliminary(event, repository: str) -> tuple[Target, dict]:
    if not isinstance(event, dict):
        raise APIError("malformed-event")
    if event.get("action") != "completed":
        raise Skip("unsupported-action")
    source_run = event.get("workflow_run")
    if not isinstance(source_run, dict):
        raise APIError("malformed-event")
    if source_run.get("event") != "pull_request":
        raise Skip("not-pull-request")
    repo = _extract_repo_identity(source_run.get("repository"))
    if repo is None or repo[0] != repository:
        raise Skip("foreign-repository")
    target = _find_target(source_run.get("name"), source_run.get("path"), repository)
    if target is None:
        raise Skip("unsupported-workflow")
    if (not _positive_int(source_run.get("id"))
            or not _positive_int(source_run.get("run_attempt"))
            or not _positive_int(source_run.get("workflow_id"))
            or not isinstance(source_run.get("head_sha"), str)
            or not SHA_RE.fullmatch(source_run["head_sha"])
            or not isinstance(source_run.get("head_branch"), str)
            or not source_run["head_branch"]
            or _extract_repo_identity(source_run.get("head_repository")) is None):
        raise Skip("invalid-event")
    return target, source_run


def _parse_job(job, *, require_times: bool = False) -> ParsedJob | None:
    if not isinstance(job, dict):
        return None
    ident = job.get("id")
    run_id = job.get("run_id")
    run_attempt = job.get("run_attempt")
    head_sha = job.get("head_sha")
    name = job.get("name")
    status = job.get("status")
    conclusion = job.get("conclusion")
    steps = job.get("steps")
    labels = job.get("labels")
    started = _parse_time(job.get("started_at"))
    completed = _parse_time(job.get("completed_at"))
    if (not _positive_int(ident) or not _positive_int(run_id)
            or not _positive_int(run_attempt)
            or not isinstance(head_sha, str) or not SHA_RE.fullmatch(head_sha)
            or not isinstance(name, str) or not name
            or not isinstance(status, str) or not status
            or not (conclusion is None or isinstance(conclusion, str))
            or not isinstance(steps, list)
            or any(not isinstance(step, dict) for step in steps)
            or not isinstance(labels, list)
            or any(not isinstance(label, str) for label in labels)
            or "runner_id" not in job or "runner_name" not in job
            or not (job.get("runner_id") is None or _nonnegative_int(job.get("runner_id")))
            or not (job.get("runner_name") is None or isinstance(job.get("runner_name"), str))):
        return None
    if require_times and (started is None or completed is None):
        return None
    return ParsedJob(
        id=ident, run_id=run_id, run_attempt=run_attempt, head_sha=head_sha,
        name=name, status=status, conclusion=conclusion, steps=steps,
        labels=tuple(labels), runner_id=job.get("runner_id"),
        runner_name=job.get("runner_name"), started=started, completed=completed,
    )


def _job_matches_run(job, run: dict) -> bool:
    parsed = _parse_job(job)
    return bool(
        parsed is not None
        and parsed.run_id == run["id"]
        and parsed.run_attempt == run["run_attempt"]
        and parsed.head_sha == run["head_sha"]
    )


def _validate_run_basic(run: dict, repository: str, target: Target) -> tuple[int, str, str, int, int]:
    if not isinstance(run, dict):
        raise APIError("malformed-response")
    ident = run.get("id")
    workflow_id = run.get("workflow_id")
    repository_identity = _extract_repo_identity(run.get("repository"))
    head_identity = _extract_repo_identity(run.get("head_repository"))
    head_sha = run.get("head_sha")
    head_branch = run.get("head_branch")
    path = _normalize_workflow_path(run.get("path"), repository)
    if (not _positive_int(ident) or not _positive_int(workflow_id)
            or repository_identity is None or repository_identity[0] != repository
            or head_identity is None
            or not isinstance(head_sha, str) or not SHA_RE.fullmatch(head_sha)
            or not isinstance(head_branch, str) or not head_branch
            or not _positive_int(run.get("run_attempt"))
            or not isinstance(run.get("status"), str)
            or not (run.get("conclusion") is None or isinstance(run.get("conclusion"), str))
            or run.get("event") != "pull_request"
            or run.get("name") != target.workflow_name
            or path != target.workflow_path):
        raise Skip("run-identity")
    return ident, head_sha, head_branch, head_identity[1], repository_identity[1]


def _pull_matches(pr: dict, *, repository: str, repository_id: int,
                  head_sha: str, head_branch: str,
                  head_repo_name: str, head_repo_id: int) -> bool | None:
    if not isinstance(pr, dict) or not _positive_int(pr.get("number")):
        return None
    state = pr.get("state")
    merged = pr.get("merged")
    merged_at = pr.get("merged_at")
    base = pr.get("base")
    head = pr.get("head")
    if (not isinstance(state, str) or not isinstance(merged, bool)
            or not isinstance(base, dict) or not isinstance(head, dict)):
        return None
    base_repo = _extract_repo_identity(base.get("repo"))
    head_repo = _extract_repo_identity(head.get("repo"))
    if (base_repo is None or head_repo is None
            or not isinstance(base.get("ref"), str)
            or not isinstance(head.get("sha"), str)
            or not isinstance(head.get("ref"), str)):
        return None
    if (state != "open" or merged is not False or merged_at is not None
            or base.get("ref") != "main" or base_repo != (repository, repository_id)
            or head.get("sha") != head_sha or head.get("ref") != head_branch
            or head_repo != (head_repo_name, head_repo_id)):
        return False
    return True


def _fetch_pull(api: GitHubAPI, number: int) -> dict:
    return api.get_object(f"pulls/{number}")


def _validate_workflow(api: GitHubAPI, target: Target, repository: str,
                       expected_id: int) -> dict:
    workflow = api.get_object(f"actions/workflows/{target.workflow_file}")
    workflow_id = workflow.get("id")
    name = workflow.get("name")
    path = _normalize_workflow_path(workflow.get("path"), repository)
    if (not _positive_int(workflow_id) or workflow_id != expected_id
            or name != target.workflow_name or path != target.workflow_path):
        raise Skip("workflow-mismatch")
    return workflow


def _resolve_pr(api: GitHubAPI, repository: str,
                repository_id: int, head_sha: str, head_branch: str,
                head_repo_name: str, head_repo_id: int,
                ctx: dict) -> int:
    pulls = api.paginate(
        f"commits/{head_sha}/pulls?per_page=100", None)
    numbers = []
    for item in pulls:
        if not isinstance(item, dict) or not _positive_int(item.get("number")):
            raise APIError("malformed-response")
        number = item["number"]
        if number not in numbers:
            numbers.append(number)
    matches = []
    for number in numbers:
        pr = _fetch_pull(api, number)
        if pr.get("number") != number:
            raise Skip("ambiguous-pr")
        decision = _pull_matches(
            pr, repository=repository, repository_id=repository_id,
            head_sha=head_sha, head_branch=head_branch,
            head_repo_name=head_repo_name, head_repo_id=head_repo_id,
        )
        if decision is None:
            raise Skip("ambiguous-pr")
        if decision:
            matches.append(pr)
    if not matches:
        raise Skip("pr-not-current")
    if len(matches) != 1:
        raise Skip("ambiguous-pr")
    pr = matches[0]
    ctx["pr"] = pr["number"]
    return pr["number"]


def _exact_attempt_jobs(api: GitHubAPI, run_id: int, attempt: int) -> list[dict]:
    jobs = api.paginate(
        f"actions/runs/{run_id}/attempts/{attempt}/jobs?per_page=100", "jobs")
    if any(not isinstance(job, dict) for job in jobs):
        raise APIError("malformed-response")
    return jobs


def _execution_key(job: ParsedJob):
    return job.name, job.started, job.completed


def _job_signature(job: ParsedJob):
    runner_id = 0 if job.runner_id is None else job.runner_id
    runner_name = "" if job.runner_name is None else job.runner_name
    steps = json.dumps(job.steps, sort_keys=True, separators=(",", ":"))
    return (job.head_sha, job.status, job.conclusion,
            runner_id, runner_name, tuple(job.labels), steps)


def _history_retries(api: GitHubAPI, run: dict, target: Target,
                     current: ParsedJob) -> int:
    all_jobs = api.paginate(
        f"actions/runs/{run['id']}/jobs?filter=all&per_page=100", "jobs")
    if any(not isinstance(job, dict) for job in all_jobs):
        raise APIError("malformed-response")
    identities: dict[object, tuple[object, ParsedJob]] = {}
    current_found = False
    for raw in all_jobs:
        if raw.get("name") != target.job_name:
            continue
        parsed = _parse_job(raw, require_times=True)
        if (parsed is None or parsed.run_id != run["id"]
                or parsed.head_sha != run["head_sha"]
                or parsed.status != "completed" or parsed.conclusion is None):
            raise APIError("ambiguous-job-history")
        key = _execution_key(parsed)
        signature = _job_signature(parsed)
        existing = identities.get(key)
        if existing is None:
            identities[key] = (signature, parsed)
        elif existing[0] != signature:
            raise APIError("conflicting-job-history")
        if (parsed.id == current.id
                and parsed.run_attempt == current.run_attempt
                and parsed.head_sha == current.head_sha):
            current_found = True
    if not current_found:
        raise APIError("incomplete-job-history")
    return max(0, len(identities) - 1)


def _inspect_candidate(api: GitHubAPI, repository: str, target: Target,
                       *, expected_workflow_id: int, expected_run_id: int,
                       expected_attempt: int | None,
                       expected_pr_number: int | None,
                       expected_head_sha: str | None,
                       ctx: dict) -> Candidate:
    _validate_workflow(api, target, repository, expected_workflow_id)
    run = api.get_object(f"actions/runs/{expected_run_id}")
    run_id, head_sha, head_branch, head_repo_id, repository_id = _validate_run_basic(
        run, repository, target)
    if repository_id != api.repository_id:
        raise Skip("run-identity")
    if expected_run_id is not None and run_id != expected_run_id:
        raise Skip("stale-run")
    if run["workflow_id"] != expected_workflow_id:
        raise Skip("workflow-mismatch")
    if expected_attempt is not None and run["run_attempt"] != expected_attempt:
        raise Skip("stale-attempt")
    if expected_head_sha is not None and head_sha != expected_head_sha:
        raise Skip("stale-run")
    ctx["run"] = run_id
    ctx["attempt"] = run["run_attempt"]
    if run["status"] != "completed":
        raise Skip("run-not-completed")
    if run["conclusion"] == "cancelled":
        raise Skip("run-cancelled")
    head_repo = _extract_repo_identity(run.get("head_repository"))
    if head_repo is None:
        raise Skip("run-identity")
    head_repo_name, head_repo_id = head_repo
    pr_number = _resolve_pr(
        api, repository, repository_id, head_sha, head_branch,
        head_repo_name, head_repo_id, ctx)
    if expected_pr_number is not None and pr_number != expected_pr_number:
        raise Skip("pr-not-current")
    jobs = _exact_attempt_jobs(api, run_id, run["run_attempt"])
    for job in jobs:
        if not _job_matches_run(job, run):
            raise Skip("ambiguous-attempt-jobs")
    targets = [job for job in jobs if job["name"] == target.job_name]
    if not targets:
        raise Skip("target-job-absent")
    if len(targets) != 1:
        raise Skip("ambiguous-target-job")
    target_raw = targets[0]
    target_job = _parse_job(target_raw, require_times=True)
    if target_job is None or target_job.run_id != run_id or target_job.head_sha != head_sha:
        raise Skip("ambiguous-target-job")
    ctx["job"] = target_job.id
    if target_job.runner_id not in (0, None) or target_job.runner_name not in ("", None):
        raise Skip("target-executed")
    if target_job.steps:
        raise Skip("target-executed")
    if target_job.status != "completed":
        raise Skip("target-not-completed")
    if target_job.conclusion != "cancelled":
        raise Skip("target-not-cancelled")
    if tuple(target_job.labels) != (target.label,):
        raise Skip("target-labels")
    if target_job.started is None or target_job.completed is None:
        raise Skip("ambiguous-target-job")

    aggregate_count = 0
    for job in jobs:
        if job["name"] == target.job_name:
            continue
        parsed = _parse_job(job)
        if parsed is None:
            raise Skip("ambiguous-attempt-jobs")
        if job["name"] == target.aggregate_name:
            aggregate_count += 1
            if (parsed.status != "completed"
                    or parsed.conclusion not in {"failure", "cancelled", "skipped"}):
                raise Skip("mixed-failure")
            continue
        if parsed.status != "completed" or parsed.conclusion not in {
                "success", "skipped", "neutral"}:
            raise Skip("mixed-failure")
    if aggregate_count > 1:
        raise Skip("ambiguous-attempt-jobs")
    if run["conclusion"] != "failure":
        raise Skip("run-not-failed")

    check_url = target_raw.get("check_run_url")
    check_prefix = f"{API_ROOT}/repos/{repository}/check-runs/"
    if (not isinstance(check_url, str) or not check_url.startswith(check_prefix)
            or not check_url[len(check_prefix):].isdigit()
            or int(check_url[len(check_prefix):]) <= 0):
        raise Skip("ambiguous-check-run")
    check_id = int(check_url[len(check_prefix):])
    check = api.get_object(f"check-runs/{check_id}")
    app = check.get("app")
    if (check.get("id") != check_id
            or check.get("name") != target.job_name
            or check.get("head_sha") != head_sha
            or check.get("status") != "completed"
            or check.get("conclusion") != "cancelled"
            or not isinstance(app, dict)
            or app.get("id") != ACTIONS_APP_ID
            or app.get("slug") != "github-actions"):
        raise Skip("check-run-mismatch")
    annotations = api.paginate(
        f"check-runs/{check_id}/annotations?per_page=100", None)
    if any(not isinstance(annotation, dict) for annotation in annotations):
        raise APIError("malformed-response")
    if not any(
            annotation.get("annotation_level") == "failure"
            and annotation.get("message") == HOSTED_UNAVAILABLE_MESSAGE
            for annotation in annotations):
        raise Skip("annotation-missing")

    used_retries = _history_retries(api, run, target, target_job)
    return Candidate(
        run_id=run_id,
        workflow_id=expected_workflow_id,
        repository_id=repository_id,
        pr_number=pr_number,
        head_sha=head_sha,
        head_branch=head_branch,
        head_repo_name=head_repo_name,
        head_repo_id=head_repo_id,
        run_attempt=run["run_attempt"],
        target_job_id=target_job.id,
        used_retries=used_retries,
    )


def _advanced(run: object, fence: Candidate) -> bool:
    if not isinstance(run, dict) or run.get("id") != fence.run_id:
        return False
    attempt = run.get("run_attempt")
    if type(attempt) is not int or attempt < fence.run_attempt:
        return False
    if attempt > fence.run_attempt:
        return True
    return run.get("status") != "completed"


def _sleep_poll(api: GitHubAPI) -> None:
    api.budget.wait(max(POLL_SECONDS, api.poll_interval))


def _supervise(api: GitHubAPI, repository: str, target: Target,
               fence: Candidate, ctx: dict) -> Candidate:
    while True:
        api.budget.check()
        pr = _fetch_pull(api, fence.pr_number)
        decision = _pull_matches(
            pr, repository=repository, repository_id=fence.repository_id,
            head_sha=fence.head_sha, head_branch=fence.head_branch,
            head_repo_name=fence.head_repo_name, head_repo_id=fence.head_repo_id,
        )
        if decision is not True:
            raise Skip("pr-not-current")
        run = api.get_object(f"actions/runs/{fence.run_id}")
        run_id, run_head_sha, run_head_branch, run_head_repo_id, run_repo_id = _validate_run_basic(
            run, repository, target)
        if (run_id != fence.run_id or run_repo_id != fence.repository_id
                or run.get("workflow_id") != fence.workflow_id):
            raise Skip("stale-run")
        if (run_head_sha != fence.head_sha or run_head_branch != fence.head_branch
                or run_head_repo_id != fence.head_repo_id):
            raise Skip("stale-run")
        if run.get("run_attempt", 0) < fence.run_attempt:
            raise APIError("run-attempt-regressed")
        if run.get("status") == "completed" and run.get("conclusion") == "cancelled":
            raise Skip("run-cancelled")
        if run.get("status") != "completed":
            if run.get("run_attempt", 0) > fence.run_attempt:
                jobs = _exact_attempt_jobs(api, fence.run_id, run["run_attempt"])
                target_jobs = [job for job in jobs if job.get("name") == target.job_name]
                if len(target_jobs) == 1:
                    parsed = _parse_job(target_jobs[0])
                    if (parsed is not None
                            and parsed.run_id == fence.run_id
                            and parsed.run_attempt == run["run_attempt"]
                            and parsed.head_sha == fence.head_sha
                            and (parsed.runner_id not in (0, None)
                                 or parsed.runner_name not in ("", None)
                                 or parsed.steps)):
                        raise Skip("target-executed")
                elif len(target_jobs) > 1:
                    raise Skip("ambiguous-target-job")
            _sleep_poll(api)
            continue
        if run.get("run_attempt") == fence.run_attempt:
            _sleep_poll(api)
            continue
        candidate = _inspect_candidate(
            api, repository, target,
            expected_workflow_id=fence.workflow_id,
            expected_run_id=fence.run_id,
            expected_attempt=None,
            expected_pr_number=fence.pr_number,
            expected_head_sha=fence.head_sha,
            ctx=ctx,
        )
        return candidate


def _reconcile(api: GitHubAPI, fence: Candidate) -> dict | None:
    try:
        run = api.get_object(f"actions/runs/{fence.run_id}")
    except APIError:
        return None
    if isinstance(run, dict) and run.get("id") == fence.run_id and _advanced(run, fence):
        return run
    return None


def _submit(api: GitHubAPI, repository: str, target: Target,
            candidate: Candidate, ctx: dict, emit) -> Candidate:
    secondary_attempts = 0
    while True:
        fresh = _inspect_candidate(
            api, repository, target,
            expected_workflow_id=candidate.workflow_id,
            expected_run_id=candidate.run_id,
            expected_attempt=candidate.run_attempt,
            expected_pr_number=candidate.pr_number,
            expected_head_sha=candidate.head_sha,
            ctx=ctx,
        )
        if (fresh.target_job_id != candidate.target_job_id
                or fresh.pr_number != candidate.pr_number
                or fresh.head_sha != candidate.head_sha):
            raise Skip("state-changed")
        candidate = fresh
        if candidate.used_retries >= RETRY_LIMIT:
            raise Exhausted(candidate)
        pr = _fetch_pull(api, candidate.pr_number)
        if (pr.get("number") != candidate.pr_number
                or _pull_matches(
                    pr, repository=repository,
                    repository_id=candidate.repository_id,
                    head_sha=candidate.head_sha,
                    head_branch=candidate.head_branch,
                    head_repo_name=candidate.head_repo_name,
                    head_repo_id=candidate.head_repo_id) is not True):
            raise Skip("pr-not-current")
        try:
            api.rerun_job(candidate.target_job_id, secondary_attempts)
        except RateLimitWait as wait:
            if wait.secondary:
                secondary_attempts += 1
            try:
                api.budget.wait(wait.seconds)
            except DeadlineExceeded as error:
                raise APIError("rate-limit-deadline") from error
            continue
        except APIConflict as conflict:
            run = _reconcile(api, candidate)
            if run is None:
                raise APIError(f"http-{conflict.status}")
            _report("skipped", "manual-retry-adopted", ctx, emit)
            return candidate
        except APIUncertain:
            run = _reconcile(api, candidate)
            if run is None:
                raise APIError("submission-unverified")
            ctx["retries"] = candidate.used_retries + 1
            _report("retried", "rerun-requested", ctx, emit)
            return candidate
        ctx["retries"] = candidate.used_retries + 1
        _report("retried", "rerun-requested", ctx, emit)
        return candidate


def _report(outcome: str, reason: str, ctx: dict, emit) -> None:
    prefix = "::error::" if outcome in {"exhausted", "api-error"} else ""
    values = {key: ctx.get(key, 0) for key in ("pr", "run", "attempt", "job", "retries")}
    safe = {key: value if type(value) is int and value >= 0 else 0
            for key, value in values.items()}
    line = (f"{prefix}hosted-macos-retry outcome={outcome} reason={reason} "
            f"pr={safe['pr']} run={safe['run']} attempt={safe['attempt']} "
            f"job={safe['job']} retries={safe['retries']}")
    emit(line)


def _execute(api: GitHubAPI, repository: str, target: Target,
             event_attempt: int, ctx: dict, emit) -> int:
    candidate = _inspect_candidate(
        api, repository, target,
        expected_workflow_id=ctx["workflow_id"],
        expected_run_id=ctx["run"],
        expected_attempt=event_attempt,
        expected_pr_number=None,
        expected_head_sha=None,
        ctx=ctx,
    )
    while True:
        if candidate.used_retries >= RETRY_LIMIT:
            raise Exhausted(candidate)
        fence = _submit(api, repository, target, candidate, ctx, emit)
        candidate = _supervise(api, repository, target, fence, ctx)


def retry_pr_macos(event: dict, repository: str, token: str, *,
                   opener=urlopen, sleep=time.sleep,
                   monotonic=time.monotonic, now=time.time,
                   emit=print) -> int:
    ctx = {"pr": 0, "run": 0, "attempt": 0, "job": 0, "retries": 0}
    try:
        if not isinstance(repository, str) or not REPOSITORY_RE.fullmatch(repository):
            raise APIError("invalid-repository")
        target, source_run = _preliminary(event, repository)
        ctx["run"] = source_run["id"]
        ctx["attempt"] = source_run["run_attempt"]
        ctx["workflow_id"] = source_run["workflow_id"]
        if not isinstance(token, str) or not token:
            raise APIError("missing-token")
        budget = Budget.start(sleep, monotonic)
        api = GitHubAPI(
            repository, source_run["repository"]["id"], token, budget,
            opener, now)
        return _execute(api, repository, target, source_run["run_attempt"], ctx, emit)
    except Skip as skipped:
        _report("skipped", skipped.reason, ctx, emit)
        return 0
    except Exhausted as exhausted:
        candidate = exhausted.candidate
        ctx.update(pr=candidate.pr_number, run=candidate.run_id,
                   attempt=candidate.run_attempt, job=candidate.target_job_id,
                   retries=candidate.used_retries)
        _report("exhausted", "retry-budget", ctx, emit)
        return 1
    except APIError as error:
        _report("api-error", error.reason, ctx, emit)
        return 1
    except DeadlineExceeded:
        _report("api-error", "controller-deadline", ctx, emit)
        return 1
    except TransportError:
        _report("api-error", "transport", ctx, emit)
        return 1
    except Exception:
        _report("api-error", "internal-error", ctx, emit)
        return 1


def _summary_writer():
    def emit(line: str) -> None:
        print(line, flush=True)
        summary = os.environ.get("GITHUB_STEP_SUMMARY")
        if not summary:
            return
        try:
            with open(summary, "a", encoding="utf-8") as stream:
                stream.write(line + "\n")
        except OSError:
            pass
    return emit


def main() -> int:
    event_path = os.environ.get("GITHUB_EVENT_PATH")
    repository = os.environ.get("GITHUB_REPOSITORY", "")
    if not event_path:
        _report("api-error", "missing-event", {"pr": 0, "run": 0,
                "attempt": 0, "job": 0, "retries": 0}, _summary_writer())
        return 1
    try:
        with open(event_path, "r", encoding="utf-8") as stream:
            event = json.load(stream)
    except (OSError, json.JSONDecodeError):
        _report("api-error", "invalid-event", {"pr": 0, "run": 0,
                "attempt": 0, "job": 0, "retries": 0}, _summary_writer())
        return 1
    return retry_pr_macos(
        event,
        repository,
        os.environ.get("GITHUB_TOKEN", ""),
        opener=urlopen,
        emit=_summary_writer(),
    )


if __name__ == "__main__":
    raise SystemExit(main())
