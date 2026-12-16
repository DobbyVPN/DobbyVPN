# DobbyVPN Design

This is the implementation-backed design reference for audits and changes.
The [README](README.md) covers setup, supported OS versions and configuration
examples; [log upload](docs/log-upload.md) defines the upload protocol.
Code anchors below identify the implementation to check when behavior changes.
Platform behavior described here is based on source inspection, not a promise
that every OS path has been exercised at runtime.

## 1. Product and trust boundaries

DobbyVPN turns provider-supplied TOML into a system VPN on Windows, macOS,
Linux, Android and iOS, using Outline/Shadowsocks, Xray, TrustTunnel and Mieru engines.
Users load an HTTPS subscription and choose Auto connect or a profile.
The provider controls protocol settings, exclusions and the upload destination.

- This is a client, not a server, subscription panel or billing service.
  Expiry, renewal and revocation belong to the provider (#400).
- Share links (`vless://`, `ss://`), base64 lists, JSON, YAML and Clash bodies
  are rejected rather than converted. Subscription metadata headers are ignored.
- There is no user-editable per-app split tunnel. `[Telemetry]` is rejected;
  diagnostic upload is an explicit user action (Section 7.4).
- The provider/exit server is trusted. The client does not provide anonymity
  from that provider or protection from a compromised OS, root or administrator.

| Boundary | Actual guarantee and limits |
|---|---|
| Local network / censor | Ordinary application traffic uses the protocol transport. Direct-routing exceptions and bootstrap traffic are specified in Section 2.2. |
| Network failure | Retained protection prevents ordinary connectivity during recovery, subject to the platform mechanisms and exceptions in Sections 4–5. |
| Screen, copied errors, exported diagnostics | Visibility differs by surface; there is no universal secrecy guarantee. See Section 7.1–7.2. |
| Local accounts / processes | Desktop clients share a machine-wide session; authorization is an account boundary, not application identity. See Section 6. |

## 2. Architecture and packet policy

### 2.1 Shared core and native policy

`core/sessionapi.Manager` owns configuration, selection, session state, retry
and recovery. Desktop clients use JSON over the local control channel; mobile
uses `core/sessionapi/mobilebinding` through `core/ffi`. Native shells own UI,
consent, OS VPN APIs, storage adapters, diagnostic transfer and OS lifecycle
policy. They also implement consequential platform policy (Section 5), rather
than being interchangeable wrappers.

Go interprets profiles and exclusions. `ActivationStore` stores Go-owned
restore bytes through platform adapters. `Snapshot` is authoritative; mobile
callbacks carry advisory session ID, **network generation**, state and failure
code (`mobilebinding/platform_mobile.go:publishStateChanges`). Android uses
these notifications for ownership and foreground-service behavior.

Protocol-attempt generation (`SessionRef`) fences runtime callbacks. Network
generation identifies the retained VPN attachment across protocol attempts;
it must not be substituted for an attempt generation. Late events must not
mutate a replacement owner.

### 2.2 Packet path, bypass and DNS

```text
apps → OS TUN → gVisor / tun2socks → destination policy
                                  ├─ bypass match → direct physical socket
                                  └─ switching proxy → authenticated local SOCKS
                                     → protocol engine → protected physical socket
```

The stack, VPN interface, routes and DNS belong to the session, not a protocol.
They persist across protocol switches/retries. tun2socks is process-global:
a second owner is rejected rather than replacing the existing handle.
Non-loopback engine dials use `tunnel/protected_dialer`; protection failure
aborts the dial.

`core/tunnel/bypass_policy.go:BypassPolicy.IsBypass` matches destination IPs
against configured `[ExcludeIPs]`, resolved exclusion hosts and numeric protocol
upstream IPs. **Application traffic targeting an upstream IP also bypasses**;
the rule is not limited to engine transport sockets. Matching TCP/UDP is sent
directly by `core/tunnel/tunnel.go`. On macOS, destination port 53 is exempt
from bypass matching, keeping application DNS on the tunnel even for an
excluded resolver. This port exception must not be generalized to other OSes.

For the proxy path, while no attempt is ready, TCP waits under the stack's dial
context and UDP is dropped. There is no automatic direct fallback on this path.
VPN DNS uses `9.9.9.9` and `1.1.1.1`, which also answer AAAA queries
(`core/common/dns.go`). Gateway bootstrap uses physical-network DNS. A failed
lookup may reuse a remembered answer from the same network under the bounded
stale-answer policy in `core/dnscache`; network changes discard these answers.
Subscription fetches and public-IP lookups have their own network paths
(Sections 3.2 and 4.1), so the protocol transport is not the only external contact.

Exclusions apply to outgoing connections. On Linux and macOS, inbound
connections from excluded networks remain blocked while connected; connecting
can cut SSH/RDP from such a LAN (#399, #455, #525).
`DOBBYVPN_LINUX_MANAGEMENT_PEERS` permits the physical TCP return path for
connections initiated by listed exact peer IPs. Host-initiated connections
still follow VPN policy. Linux separately preserves DHCP, IPv6 neighbour
discovery and MLD; established application flows have no general exemption.

### 2.3 Protocol adapters and dependencies

| Profile | Engine and adapter behavior |
|---|---|
| `[[Outline]]` | Outline SDK: Shadowsocks, optional WebSocket and `DisguisePrefix`. `Cloak = true` is rejected as `UNSUPPORTED`. |
| `[[Xray]]` | Xray-core: only `outbounds`, `dns`, `policy`, `log` pass through. The first outbound carries traffic and cannot be `freedom`; the adapter supplies its own local inbound. |
| `[[TrustTunnel]]` | `go-go-tunnel` wrapper: endpoint certificate verification is mandatory; `skip_verification` must be false and belongs only under `endpoint`. |
| `[[Mieru]]` | Apache-2.0 `mieru-dbby`: explicit TCP or safe nonce+1 UDP carrier, one server/port, username/password. No unsafe legacy mode or share-link conversion. |

TrustTunnel replaces `listener.socks` with a loopback listener and random
credentials, and reaches the endpoint through a protected local forwarder
(`core/trusttunnel/trusttunnel_device.go`, `endpoint_forwarder.go`). Native
start acceptance does not directly observe that listener's readiness;
through-proxy readiness is checked by the runtime.

Mieru wraps the engine's existing authenticated local SOCKS bridge
(`core/mieru/mieru_device.go`). Construction reserves its loopback endpoint and
resolves gateway addresses through the network-owned cache. Every carrier socket
uses the attempt's protected dialer; application domains stay inside the proxy.
The attempt owns both bridge and client, aborts client I/O before joining bridge
cleanup, and retains ownership if a cleanup caller's context expires.

`core/go.mod` explicitly replaces `golang.getoutline.org/sdk` and its `/x`
module with `DobbyVPN/outline-sdk-dbby` modules, and `trusttunnel-go` with
`DobbyVPN/go-go-tunnel`. A blanket claim that engines are never forked would
be inaccurate. Dependency changes must be reviewed against the actual module
replacements and adapter contracts. Rate limits or stream resets alone do not
establish upstream fault: attributing a failure requires causal evidence,
including whether client behavior provoked it.

## 3. Configuration, persistence and cache

### 3.1 Acceptance and inventory

Sources are HTTPS URLs, CLI files and inline TOML. Fetch redirects must remain
HTTPS. Ordered protocol sections, root `logs_endpoint` and `[ExcludeIPs]` are
supported; unknown root sections/keys are rejected. Limits are in Section 8.
`core/sessionapi/config.go`, `config_loader.go` and `config_diagnostics.go`
define acceptance; the README carries syntax examples.

- Acceptance publishes an immutable ordered inventory atomically. Failed loads
  preserve the previous accepted inventory.
- The digest is **SHA-256 of raw subscription bytes**, not normalized TOML.
  Whitespace or provider reserialization can change identity without changing
  settings. `Start` requires profile index and digest; stale identity produces
  `CONFLICT` (CLI exit 8).
- Loaded and active inventories can differ. Configure preserves a connected
  transport; an ordinary manual Start may finish using its captured inventory.
  The automatic-retry cancellation rule is in Section 4.3.
- Loading/importing does not itself select or start a protocol. On iOS it can
  start the control-only VPN extension (Section 5.1).
- Accepted URL and body persist through `AcceptedStore`. File/inline bodies
  remain in memory; protection intent can persist separately (Section 4.4).
- Invalid exclusion addresses, `/0`, and lists covering at least half of IPv4
  or half of global IPv6 `2000::/3` are filtered out. Unresolvable exclusion
  hosts are ignored, keeping that traffic in the VPN. Count warnings describe
  these drops. Malformed TOML and unknown exclusion keys still reject the load.
- Unknown Outline fields have a warning cap **per Outline profile**, plus an
  omitted-count summary; other warning types are additional. Error messages may
  include provider descriptions (Section 7.1).

Import confirmation uses a generic warning that the log upload address will
be replaced; it does not identify a destination and appears even if the new
subscription has no `logs_endpoint` (native import dialogs).

### 3.2 Offline restore and refresh

Cache fallback is restore-only, for classified unreachable-origin failures
(`api.go:configure`, `config_loader.go`, `restore_retry.go:isUnreachableLoad`).
Eligible failures include same-origin DNS/socket reachability errors and
timeouts (including TLS handshake timeouts), or a same-origin response-body
deadline. HTTP status errors, certificate rejection, parsing errors, cleanup
failures and ordinary manual loads do not authorize fallback.
`accepted_config.go:readAccepted` checks schema, timestamp presence, HTTPS
source, body size and digest; fallback requires exact saved-source matching.
There is **no maximum cache age**. The digest verifies local consistency,
not provider authenticity; security relies on protected filesystem/Keychain
storage and the original HTTPS acceptance.

An offline-restored inventory schedules one refresh only when a **later
`NetworkEvent` arrives while already connected** (`api.go:NetworkEvent`).
Connecting alone does not trigger it. `restore_retry.go:refreshAfterOfflineRestore`
uses the ordinary configuration loader/HTTP client, not an explicit SOCKS
transport. The path depends on platform routing; provider sockets on iOS bypass
the tunnel, so this refresh is direct there. A failed refresh is logged and
is not automatically rearmed by that pending flag. Epoch, generation, source
and current state fence acceptance of its result.

## 4. Shared connection lifecycle

### 4.1 Commands, state and observations

States are `IDLE`, `CONFIGURED`, `PROBING`, `PREPARING`, `CONNECTED`, `STOPPING`
and `FAILED`. User commands are Configure, Start, Stop and Snapshot, with
network, import and diagnostic helpers. Restore is an OS/service entry point.
Snapshots also expose `recovering`, `pending_target`, `next_retry_at_unix_ms`,
`public_ip`, `logs_upload_available` and `network_generation`
(`core/sessionapi/wire/response.go`). Errors have stable failure codes.

Stop's optional `acknowledge_failure` defaults to true. Automatic failed-Start
cleanup sends false with a positive captured `activation_id`, releasing only
that activation without acknowledging its retained row failure. Explicit Stop
acknowledges the row only after cleanup; `last_failure` remains diagnostic history.
Generation-only non-acknowledging cleanup is limited to pre-activation protection:
no activation may have been accepted, and the captured generation must still match.

Auto connect tries profiles in subscription order, accepting the first ready
one. Explicit selection uses only that profile, including health recovery.
Switching stops the old protocol before starting the new one; a failed switch
does not reconnect the old profile. Existing application connections may need
to reconnect after transport failure or switching.

Before initial activation, an ordinary HTTP client queries public-IP services
directly, outside the VPN; this synchronous step can delay Start by its timeout.
During a profile switch it observes the egress still active at that moment,
not necessarily the physical egress. The after lookup explicitly uses the
connected SOCKS endpoint, including on iOS. Targets are
`https://api.ipify.org` then `https://ifconfig.me/ip`.
Results are informational and never disconnect the VPN. Actual addresses are
visible in snapshots, native UIs and CLI output, including `external-ip`;
measurement logs retain outcomes rather than the addresses
(`core/sessionapi/publicip.go`, `core/publicip`, `core/cmd/dobbyvpn/main.go`).

### 4.2 Readiness and health recovery

Readiness and connected-health requests go through the protocol's SOCKS path.
The hard-coded targets in `core/probe/probe.go:httpProbeURLs` are:

- `https://www.google.com/generate_204`
- `https://www.cloudflare.com/cdn-cgi/trace`
- `https://about.google`

A quorum of successful HTTP responses is required; exact acceptance, attempts,
timing and failure thresholds are in Section 8. Reachability of these external
services can determine connection failure/failover even when other tunnel
traffic works. Outline first completes its shared IPv6 capability observation;
only a conclusive negative result enables immediate IPv6 refusal. Unknown and
inconclusive results retain the existing optimistic policy. TrustTunnel also
waits for native transport readiness. Both use the optional protocol readiness
hook before tunnel attachment (`core/sessionapi/runtime/lifecycle.go`).

A connected-health failure re-runs selection for Auto connect and can choose a
different profile. Explicit selection retries the same profile. The immediate
health-recovery allowance resets after a stable connected interval; exhaustion
ends in FAILED. This allowance is distinct from delayed protected-failure retries.

Wake/path notifications are coalesced, preferring wake, and request an immediate
check of a monitored connected generation. Platform path invalidation may close
flows owned by the old attempt; an older notification cannot close newer flows.

### 4.3 Protected failure and automatic retry

Only `PROBE_FAILED` and `RUNTIME_FAILED` are auto-retryable, and **none of the
joined causes may be unfixable** (`core/sessionapi/auto_retry.go`). `NO_NETWORK`,
`PLATFORM_FAILED`, `CANCELED`, cleanup and configuration failures never enter
this automatic retry policy. Android currently originates `NO_NETWORK` when
Start finds no physical network; restoring connectivity alone does not retry it.

A retryable failure with the network retained leaves FAILED under protection.
Snapshot publishes the next retry time; Retry attempts immediately, and Stop
cancels the chain. Stop accepts generations belonging to the current retry
chain so a stale display cannot lose the user's stop request. Delays and the
healthy reset interval are in Section 8.

Accepting a raw-byte digest different from the active inventory cancels
scheduled retries and a running **automatic** attempt in PROBING/PREPARING,
then resets the chain (`api.go:acceptConfigurationLocked`). It does not cancel
an ordinary user-started attempt. Replacing configuration during a protected
failure can therefore leave traffic blocked with no retry pending until the
user starts again or stops. A replaced captured inventory cannot arm a retry.

### 4.4 Restore, ownership and teardown

Go persists selection intent on accepted Start/Stop. Health recovery and OS
teardown do not change it. Desktop startup exposes control before background
restore, honors a saved Stop, and retries classified unreachable-source loads
within the startup window. Configure, Start or Stop supersedes pending restore.
OS/user mobile activation may request the saved selection independently of the
service-restart enabled bit (`core/sessionapi/restore.go`, `restore_retry.go`).

Auto restoration loads the latest accepted source, not the URL from the last
Start. Restoring an explicit profile requires both the saved source identity
and exact saved digest: a changed source or body cannot silently select a
different profile at the saved index. Missing or unreadable accepted storage
never falls back to the last-started source. File/inline configurations cannot
reconnect after process loss. Desktop `ProtectionOnly`
restore reinstates protection and returns guidance to reapply configuration or
Stop; ordinary connectivity can remain blocked indefinitely without either.

Desktop guards can outlive a service crash/exit and are reconciled on restart.
Explicit Stop releases protection, even if a protocol never started. First
activation that fails all candidates before any successful connection rolls
back a newly installed guard; retained/restored networks remain guarded.
Reboot persistence differs by platform (Section 5.2).

`routing.Plan` records acquired leases and releases them LIFO and idempotently;
it releases only its own resources. Session ownership is tracked in the
`api.go` ledger. Cleanup has a deadline measured from the first stop request.
`CLEANUP_FAILED` retains ownership records and blocks a new attempt until
resolved. Stop must not wait on hung lookups. A replacement mobile attachment
can resume only after the previous owner's resources are released (`Manager.Resume`).

## 5. Platform and OS lifecycle policy

### 5.1 Mobile

**iOS:** Go runs inside `NEPacketTunnelProvider`. Every provider command,
including Snapshot and Configure, ensures the extension is running in
`dobby_control_only` mode. Commands require an installed/authorized VPN profile;
even configuring a subscription therefore needs VPN permission. iOS can show
VPN connected while the Go session is IDLE. Control mode sets
`includeAllNetworks = false` and `enforceRoutes = false`; it does not yet claim
all traffic. Go's tunnel-acquisition callback applies active network settings
(`ui/apple/ios/integration/VpnManagerImpl.swift`, `VPNPreferenceCoordinator.swift`,
`PacketTunnelProvider.swift`).

Every Start silently attempts to enable Connect On Demand with an always-connect
rule for any interface. Go Start and guarded Go cleanup do not wait for advisory
preference callbacks. Stop revalidates captured ownership before native effects
and acknowledges that activation only after successful native persistence.
A Go rejection skips native writes. Unconfirmed delivery, readiness failure or
deadline expiry still schedules On Demand disable without acknowledging a row,
as required by P20. Native writes remain serialized through late callbacks;
an enable-intent revision prevents an older unconfirmed Stop from overwriting a
later Start. Preference failure leaves the failed row available for another Stop;
retained diagnostics are not discarded. Enable failure remains non-gating.

The app retains an unexpected provider-replacement notice through healthy
snapshots until Close or explicit Stop acknowledges it. Only that replacement's
launch ID is persisted in app-group defaults, so reopening the app does not
repeat the acknowledged notice; a later replacement still reports normally.
Generic disconnect failures are not persisted as replacement acknowledgements
(`IOSLifecycleDiagnostics.swift`).

Swift combines OS memory-pressure events and `os_proc_available_memory` into
`IOSFlowPressure`. Go pauses new TCP/UDP admission under pressure; critical
pressure also closes idle flows (`core/tunnel/flow_pressure.go`). Active/pending
TCP and UDP caps can refuse work even with a healthy transport; thresholds are
in Section 8. Shared Keychain items use `AfterFirstUnlockThisDeviceOnly`
(`SharedKeychainSecretStore.swift`): saved secrets cannot be relied on before
the first unlock after reboot, including an early On Demand activation.

**Android:** Go runs through JNI inside `VpnService`. The shell owns VPN consent,
physical-network availability and foreground-service attachment; session policy
remains in Go. OS Always-on and optional Block connections without VPN provide
system lifecycle/lockdown behavior. Android installability on older releases
is not a support guarantee; supported versions are in the README.

An Android automatic restore that fails before acquiring a tunnel leaves a
separate, dismissible notification with static failure guidance and an Open
app action. It survives service cleanup; canceled or superseded attempts do
not post it. Failures with a retained tunnel keep the existing protected
notification and Retry/Disconnect actions.
Disconnect carries the session, generation and activation captured for the
displayed notification. Publishing a successor notification cannot retarget an
already captured action to that successor.

### 5.2 Desktop

| Platform | Service, VPN and protection | Reboot / installation edge |
|---|---|---|
| Windows | One background service, Wintun and WFP guard (`routing/windows_guard_windows.go`). | The WFP fail-closed base filter is stored persistently and survives reboot until service reconciliation or Stop; transient permits are separate. |
| Linux | systemd `dobbyvpn.service`, TUN/policy routing and nftables `inet` table (`routing/filter_linux.go`). | In-kernel nftables protection survives process loss but clears on reboot. Activation requires working systemd-resolved D-Bus calls; the DEB currently declares only `init-system-helpers`. |
| macOS | launchd `com.dobby.vpnservice`, Packet Tunnel system extension (`includeAllNetworks = true`) and DobbyVPN Protection filter extension. | Both extensions require approval. Configure/Start wait for setup while Snapshot/Stop remain available. Legacy pf state and its `/var/run` token clear at reboot (`routing/pf_macos.go`); do not apply that legacy rule to the current filter extension. |

The macOS root service changes VPN preferences by running the signed app as
the installed GUI user via `launchctl asuser … sudo -u #uid … --network-extension`,
keyed by `DOBBYVPN_CONTROL_PEER_UID`
(`core/sessionapi/macosprovider/desktop_darwin.go`). Native extension and filter
implementations live under `core/cmd/macos-provider` and
`ui/apple/macos/protection`.

## 6. Local control and process trust

Desktop control is single-request JSON over a Unix socket or named pipe,
authorized on each connection. All admitted clients control **one shared
session and configuration**; authentication does not isolate users.

- Default packaged Linux runs unpinned: `/run/dobbyvpn/control.sock` is mode
  **0666**, and peer authorization admits root plus resolvable local accounts
  with UID **1000–59999**. Those accounts can Start/Stop, replace configuration,
  read the subscription URL and request upload credentials. The packaged unit
  sets no `DOBBYVPN_CONTROL_PEER_UID`. Pinning changes this account policy
  (`core/clientserver/controlplane/unix.go`, `unix_peer_linux.go`).
- macOS pins the installed UID and rejects other accounts, including root;
  Windows grants LocalSystem full pipe access and the installed user SID
  read/write (`D:P(A;;GA;;;SY)(A;;GRGW;;;<installed user SID>)`), rejecting remote
  pipe clients (`unix_peer_darwin.go`, `windows_pipe.go`). User CLI calls from
  other accounts / sudo are refused with exit 5.
- These checks do not verify application identity within an authorized account.
  Local SOCKS endpoints separately require credentials.

Authorized wire snapshots include `SourceURL`; `PrepareLogUpload` returns a
ready-to-use Basic authorization header when endpoint userinfo is configured
(`core/sessionapi/wire/response.go`, `log_upload.go`). The CLI's removal of
`source_url` and addition of `source_url_set` occur **after receiving it** and
are display-only. The control channel, not CLI formatting, is the trust boundary.

## 7. Visibility and diagnostics

### 7.1 Separate display surfaces

- **Editable URL:** Android `SubscriptionField` binds `BasicTextField` directly
  to `state.source`, exposing the actual URL on screen
  (`ui/android/app/src/main/kotlin/com/dobby/ui/ConnectionScreen.kt`). Safe labels
  elsewhere do not hide an editor's contents.
- **Provider labels:** descriptions are provider-controlled text. Some rejection
  messages interpolate them without sanitization (`config_diagnostics.go:profileRef.label`);
  Windows displays descriptions directly (`MainWindow.xaml.cs`). They can contain
  identifiers and are not a safe-secret boundary.
- **Errors and Copy:** native diagnostic redactors sanitize many dialog/copy
  paths, but caller responses and mobile binding cause text retain detail
  (`mobilebinding/binding.go`). Do not infer universal error sanitization.
- **CLI:** snapshot URL omission is described in Section 6. Remote failures are
  printed with raw remote messages by `core/cmd/dobbyvpn/main.go:writeJSONFailure`,
  even though structured logged copies are redacted. This is a current visibility
  gap. `configure -` reads from stdin to avoid shell-history/process-list exposure.

### 7.2 Write-time redaction and exceptions

Structured Go log records pass message and fields through `core/log/redact.go`
before writing. The Windows and macOS GUI writers apply the same text rules to
their message and recursively to string field values before persistence; record
metadata and property keys stay readable. URLs, hostname-shaped tokens,
IPv4/IPv6 and MAC addresses are heuristically replaced; ports, counts, durations
and protocols remain readable. Dotted tokens ending in `Error` or `Exception`
are intentionally exempt, even if hostname-shaped. This is heuristic redaction,
not proof that arbitrary provider text or secrets have been removed.

Raw OS stderr, panics and native-library output redirected by
`core/diagnostics/stderr.go` bypass this rule: descriptor redirection and
`stderrWriter.Write` append bytes unchanged (`stderr_unix.go` uses `Dup2`).
An exported diagnostic archive may therefore contain unredacted raw output.

There are four redaction implementations to keep in sync: Go `redact.go`,
Android `DiagnosticRedaction.kt`, Apple `DobbyDiagnosticRedaction.swift` and
Windows `DiagnosticRedaction.cs`. The Go diagnostic owner alone migrates legacy
`.dobbyvpn/app_logs.txt` and stderr history into the retained destination; the
Windows and macOS GUI writers only append and rotate under the shared
destination lock. Android performs a one-time purge of older unredacted
on-device diagnostic history after upgrade; existing desktop history and
exported copies cannot be recalled. Review changes against all four
implementations and their callers.

### 7.3 Retention and recorded evidence

Two diagnostic destinations each retain current and previous generations, with
whole-record rotation. Lifecycle and hang records use that same budget; Clear
only hides earlier view entries, and exports still include retained history.
`core/diagnostics/timeline.go` defines `lifecycle.stage` / `TIMELINE`, attempt
correlation, process role, stage, result and elapsed time. Probe outcomes,
network events and cleanup records provide additional evidence; their presence
does not guarantee that every failure can be explained without reproduction.

Slow engine Stop and Outline Close each arm a diagnostic capture after their
slow-operation threshold (`tunnel/tunnel.go`, `outline/ownership.go`). Captures
run independently of the stuck operation's locks and are bounded; they are
ordinary log records, not extra dump files. Limits are in Section 8.

### 7.4 Provider opt-in upload

`logs_endpoint` must be HTTPS without query/fragment. Upload is manual, with no
automatic retry or analysis service. Go fences preparation by session/digest
and returns immutable parameters; **the client creates/transfers the archive**.
The four transfer implementations are CLI `core/cmd/dobbyvpn/logs.go`, Android
`LogUploader.kt`, Apple `DobbyDiagnostics.swift` and Windows `LogUpload.cs`;
protocol changes must keep them in sync.

UUIDv7 names double as support references. Only `201 Created` succeeds;
requests use `If-None-Match: *`, cancellation and a deadline. Oversized archives
fail without truncation; manual Share/Save remains available. Credentials are
separate from the reference, subject to the control-wire boundary in Section 6.
See [the upload contract](docs/log-upload.md) for request details.

## 8. Constants and thresholds

Values are production defaults unless identified as an acceptance rule.
Paths are relative to `core/` except the Swift memory-pressure anchor.

| Mechanism | Value | Code anchor |
|---|---|---|
| Configuration body/inline limit | 1 MiB | `sessionapi/config.go:maxConfigBytes` |
| Configuration fetch deadline | 20 s | `sessionapi/config_loader.go:configFetchTimeout` |
| HTTPS redirect limit | 10; reject when `len(via) >= 10` | `sessionapi/config_loader.go:setConfigRedirectPolicy` |
| Unknown Outline field warnings | 20 per profile, then summary; other warnings additional | `sessionapi/config_diagnostics.go:unknownOutlineFieldWarnings` |
| Probe quorum / accepted HTTP status | 2 of 3; 200–399 | `probe/probe.go:httpProbeMinSuccesses`, `probeEndpoint` |
| Initial readiness | 6 tries, 5 s each, 200 ms between | `sessionapi/runtime/lifecycle.go:initialReadinessAttempts` |
| Connected checks | 10 s spacing; 3 consecutive failures | `sessionapi/runtime/lifecycle.go:connectedHealthInterval`, `connectedHealthFailureThreshold` |
| Immediate recovery allowance / reset | 3 / 5 connected minutes | `sessionapi/api.go:autoRecoveryLimit`, `autoRecoveryStable` |
| Delayed retry / healthy reset | 5, 15, 30, 60, 120 s; repeat 120 s / 30 s healthy | `sessionapi/auto_retry.go:autoRetryDelays`, `autoRetryProvenHealthy` |
| Cleanup budget | 30 s from first stop/rollback | `sessionapi/shutdown.go:CleanupTimeout` |
| Startup unreachable-source retry | 10 s interval, 2 min window | `sessionapi/restore_retry.go:restoreRetryInterval`, `restoreRetryWindow` |
| Public-IP before / after deadline | 3 s / 10 s | `sessionapi/publicip.go:publicIPBeforeTimeout`, `publicIPAfterTimeout` |
| Offline cache maximum age | None | `sessionapi/accepted_config.go:readAccepted` |
| iOS TCP active / pending; UDP associations | 64 / 64; 64 | `tunnel/platform_engine/tcp_reject.go:iosActiveTCPLimit`, `iosPendingTCPLimit`; `tunnel/flow_pressure.go:iosUDPAssociationLimit` |
| iOS available-memory pressure | Warning below 8 MiB; critical below 4 MiB; zero keeps OS signal | `ui/apple/ios/integration/IOSLifecycleDiagnostics.swift:IOSFlowPressure.effective` |
| iOS pending TCP admission wait | 10 s | `tunnel/platform_engine/tcp_reject.go:iosTCPWait` |
| Critical-pressure idle reclamation | 5 s idle | `tunnel/flow_pressure.go:pressureIdlePeriod` |
| Retained log generations / rotation | At most 4 files; 150,000,000-byte rotation trigger (whole records may exceed it) | `diagnostics/files.go:Threshold`; `log/logger.go` |
| Slow Stop/Close capture / size | 3 s; 1 MiB collector cap, engine record further capped at 64 KiB | `tunnel/tunnel.go:Engine.Stop`, `outline/ownership.go:Close`, `diagnostics/capture.go:HangCaptureMaxBytes` |
| Upload size / deadline | 150,000,000 bytes / 15 min | `sessionapi/log_upload.go:LogUploadMaxBytes`; four transfer implementations in Section 7.4 |

## 9. Review navigation

Use the canonical sections above when classifying a report as intentional;
exceptions and visibility gaps are part of the contract, not blanket exemptions
from bug investigation. Change this document with implementation changes and
reconcile user-facing claims in the README in the same review.

| Review topic | Canonical statement |
|---|---|
| Direct routing, DNS, inbound administration | [Packet policy](#22-packet-path-bypass-and-dns) |
| Configuration identity and offline acceptance | [Configuration and cache](#3-configuration-persistence-and-cache) |
| Switching, failover and protected failure | [Shared lifecycle](#4-shared-connection-lifecycle) |
| Restore, crash and cleanup ownership | [Restore and teardown](#44-restore-ownership-and-teardown) |
| Native activation, resource limits and reboot | [Platform policy](#5-platform-and-os-lifecycle-policy) |
| Authorized local access and wire secrets | [Local control](#6-local-control-and-process-trust) |
| Display, raw output, retention and sharing | [Visibility and diagnostics](#7-visibility-and-diagnostics) |
