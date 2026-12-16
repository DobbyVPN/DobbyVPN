# Agent workflow

## Read before coding
- Read README.md and, when accessible, DobbyVPN/Specs PRD.md and TDD.md:
  https://github.com/DobbyVPN/Specs
- Read the affected Specs subsystem contracts; Specs is authoritative.
- If Specs is inaccessible, state that limitation; do not invent its rules.
- Before coding, state PRD Non-Goals compliance, affected TDD invariants/contracts,
  and whether new dependencies or IPC changes are introduced.
- Respect Specs write permissions; propose contract changes to an authorized writer.

## Build, lint, test
Run from the repository root with the toolchain pinned by .go-version and native
SDK/bridge prerequisites from the desktop build helpers and CI.
- Build Go: `python3 .github/scripts/source_checks.py go-build`
- Go lint: `python3 .github/scripts/source_checks.py lint-go`
- Android lint: `python3 .github/scripts/source_checks.py lint-android`
- Swift lint (macOS): `python3 .github/scripts/source_checks.py lint-swift`
- Workflow lint: `python3 .github/scripts/source_checks.py actionlint`
- Secret scan: `python3 .github/scripts/source_checks.py security`
- Go tests, with native library environment configured: `(cd core && go test -count=1 ./...)`
- Linux package (Linux): `python3 .github/scripts/desktop/desktop_package.py build --platform linux --output-dir "$TMPDIR/linux-package"`
- Windows package (Windows): `python3 .github/scripts/desktop/desktop_package.py build --platform windows --output-dir "$TMPDIR/windows-package"`
- macOS package (macOS): `python3 .github/scripts/desktop/desktop_package.py build --platform macos --output-dir "$TMPDIR/macos-package"`
Product build and unit checks must not require Torturer.

## Change boundaries
- Keep protocol parsing, profile selection, retry/backoff and session policy in Go, not ui/.
- Update changed IPC contracts and every affected platform consumer atomically.
- Redact subscription URLs and identifiers at output/write time across CLI, UI, logs and exports.
- Review dependency changes for PolyForm Perimeter 1.0.1 compatibility and update THIRD_PARTY_NOTICES or LICENSES/.
  If notices truly do not change, explain with `Third-Party-Notices: unchanged (reason)`.
- For non-obvious OS, network-stack, installer or lifecycle fixes, include a 1–2 line
  proposed entry for Specs TDD.md's Hidden Information Log in the PR.
- Run targeted regression checks and report exact observed results before delivery.
