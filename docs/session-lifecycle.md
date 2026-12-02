# Session and mobile lifecycle fences

A session now publishes `activation_id` in Start receipts and snapshots. It changes for each accepted Start, manual Retry, or Switch and survives automatic candidate selection, health recovery, and retry. The identifier is scoped to `session_id`. Existing generation-only Stop requests retain their behavior. A Stop containing a nonzero `activation_id` checks ownership under the manager lock and stops that activation's current generation; its receipt identifies the generation whose cleanup must be observed. The CLI accepts `--activation-id` alongside the existing session and generation guards.

Manual switches retire previous retry-chain Stop authorization. Public-IP completion requires a connected, uncanceled attempt and cannot repopulate an observation after retirement. Restore-pending changes publish revisions and observer notifications.

Mobile restoration permits one in-flight coordinator with a two-minute retry window and 5/15/30/60-second backoff. Only unreachable source loads and explicitly classified physical-network unavailability retry. Saved disabled intent, malformed configuration, permission failures, and cleanup failures terminate immediately. Stop, manual configuration/selection, and teardown cancel the coordinator. Android physical-network availability can wake its backoff. Offline-restored inventories refresh once after CONNECTED, including when a path event occurred during preparation; late refresh writes remain fenced.

Android publishes its initial foreground notification before native initialization. One worker initializes Go, and readiness publication is serialized with destruction. Package replacement requests restoration only with existing VPN consent and previously enabled saved intent. An exhausted restore leaves the initialized service reusable so its completion cannot queue service destruction behind a new Start.

Configuration sources are limited to 1 MiB before binding clones, JNI payload allocation/copy, and iOS mailbox extraction. Provider request envelopes are limited to 64 KiB and request identifiers to 128 UTF-8 bytes. Absent and explicitly empty Start sources remain distinct.

On iOS, zero memory headroom preserves pressure until positive recovery margin returns; measured footprint also contributes pressure against a 50,000,000-byte budget. This is admission control, not a process memory guarantee. Physical-path invalidation advances a flow epoch and captures obsolete handles synchronously; asynchronous closure cannot include later flows. Pending TCP/UDP results must register against the epoch they began with.

## Verification

Deterministic Go tests use channel gates, session change notifications, manual retry callbacks, and injected restore clocks. They cover retry-to-switch authorization, stable activation ownership across candidates and health recovery, CLI cancellation and replacement, same-generation late public-IP completion, observer revisions, flow retirement and pending dials, early configuration bounds, restoration backoff/cancellation/final failures, and mobile network-event fencing.

Local checks:

- `GOMAXPROCS=2 go test -race -p 1 ./sessionapi ./sessionapi/mobilebinding ./sessionapi/wire ./sessionapi/runtime ./clientserver/controljson ./cmd/dobbyvpn ./tunnel`
- `GOMAXPROCS=2 CGO_ENABLED=0 GOOS=android GOARCH=arm64 go build -p 1 ./sessionapi ./sessionapi/wire ./sessionapi/runtime ./tunnel`
- `GOMAXPROCS=2 CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -p 1 ./sessionapi ./sessionapi/wire ./sessionapi/mobilebinding ./sessionapi/runtime ./cmd/dobbyvpn ./tunnel`

Full mobile/FFI and recursive session builds require native TrustTunnel artifacts and toolchains; CGO-disabled recursive builds stop at that existing dependency. Swift memory/mailbox tests and Kotlin initialization-fence tests are included but were not executed locally. Real-device unattended restoration, package upgrades, Doze, and physical iOS extension memory peaks still require platform qualification.
