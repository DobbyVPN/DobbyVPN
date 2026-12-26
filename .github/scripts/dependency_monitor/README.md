# Weekly Go dependency monitor

The scheduled run starts on Mondays at 05:37 UTC. A manual run on main uses
the same policy. The report job reads GitHub metadata for Xray-core, Outline
SDK and SDK/x, writes a summary and retains JSON for 35 days.

Only the separate issues job in DobbyVPN/DobbyVPN can write issues. It
rejects stale main revisions. It skips incomplete searches and groups
candidates by module and commit. Existing manual work is linked in the
summary. New revisions go into comments on an open bot issue. Closing an
issue dismisses the recorded revisions. Retain the hidden markers in bot
issues and comments for deduplication.

Only a single stable fork packaging increment on the same Outline version
with aligned metadata and no root requirement qualifies for automatic Fixer
assignment on creation. Other new issues require manual triage. The workflow
does not edit existing assignments, change dependencies, open PRs or send
chat notifications.

Run offline tests from the repository root with
`python3 -B -m unittest discover -s .github/scripts/dependency_monitor`.
