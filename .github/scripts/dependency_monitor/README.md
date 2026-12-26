# Weekly Go dependency monitor

The scheduled run starts on Mondays at 05:37 UTC. A manual run on main uses
the same policy. The report job reads GitHub metadata for Xray-core, Outline
SDK and SDK/x, writes a summary and retains JSON for 35 days.

Only the separate issues job in DobbyVPN/DobbyVPN can write issues. It
rechecks main without caching immediately before each write. GitHub does
not offer an atomic branch check with an issue write. A subsequent change
to main cannot retract a completed write. It skips incomplete searches and groups
candidates by module and commit. Existing manual work suppresses publication only for a matching
module and target (explicit update title or one linked Target field).
Search hits alone do not count as coverage. New revisions go into comments on an open bot issue. Closing an
issue dismisses revisions recorded before closure. Comments at or after
the closure timestamp remain eligible on a rerun. Retain the hidden markers in bot
issues and comments for deduplication.

Only a single stable fork packaging increment on the same Outline version
with aligned metadata and no root requirement qualifies for automatic Fixer
assignment on creation. Other new issues require manual triage. The workflow
does not edit existing assignments, change dependencies, open PRs or send
chat notifications.

Run offline tests from the repository root with
`python3 -B -m unittest discover -s .github/scripts/dependency_monitor`.

## Independent Outline histories

Only a 404 from the cross-repository compare endpoint for the known SDK
pair enables the Git fallback. It fetches the two verified commit IDs over
HTTPS into a temporary bare repository without a checkout or credentials.
The report shows commit counts and the number of paths changed since the
common ancestor whose final content and mode already match the client pin.
Root comparisons exclude x/. A fully matched upstream delta produces no
issue. A partially matched or divergent history calls for human review,
since custom fork patches can change the same files. No shared base,
multiple merge bases or failed fetches leave the comparison inconclusive.
