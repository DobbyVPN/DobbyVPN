# DobbyVPN Design

This document is the reference for what DobbyVPN is meant to do. Audits,
reviews and contributions are checked against it. It states product intent,
architecture boundaries, lifecycle and privacy invariants, and the behaviors
that are intentional ("by design"). The [README](README.md) is the user
manual and describes the same behaviors in user terms; the code is the
implementation. When the three disagree, treat the difference as a defect in
whichever one is wrong, and fix the code or the documentation in the same change.

Terms: **MUST** / **MUST NOT** are invariants; a violation is a bug.
**By design** marks behavior that is intentional and should not be filed as a bug.

## 1. Product

### What DobbyVPN is

- A **client** that turns provider-supplied configuration into a system VPN on
  Windows, macOS, Linux, Android and iOS.
- A **shell over existing protocol engines** (Outline/Shadowsocks, Xray,
  TrustTunnel), with its own configuration format (TOML subscriptions).
- Built for **restrictive and censored networks**: connections fail closed,
  recover automatically, and keep working across network changes.
- Configured by the **service provider**. Users enter one HTTPS subscription
  URL (or a `dobbyvpn://import` link) and choose Auto connect or a profile.
  Routing policy, bypass lists and upload endpoints come from the provider.

### What DobbyVPN is not

- Not a server, panel or subscription/billing service. Expiry, renewal and key
  revocation belong to the provider (#400).
- Not a general "Xray client": it does not import share links (`vless://`,
  `ss://`), base64 lists, JSON, YAML or Clash formats, and does not read
  `subscription-userinfo` / `profile-update-interval` headers.
- Not an anonymity tool. It hides traffic from the local network and on-path
  observers. It does not hide traffic from the VPN provider.
- Not a per-app or user-editable split-tunnel tool. Bypass policy is the
  provider's `[ExcludeIPs]` (#330).
- Not a DPI-evasion research platform (GoodbyeDPI-style techniques #96, DPI
  pre-checks #108 are not planned). Evasion comes from the protocols.
- No remote telemetry. `[Telemetry]` blocks are rejected.

### Threat model

| Adversary | In scope | Expectation |
|---|---|---|
| On-path network observer / censor (ISP, Wi-Fi, national firewall) | Yes | Sees only the protocol transport to the VPN server. Application traffic and application DNS stay in the tunnel. No plaintext fallback. |
| Network failure or interference mid-session | Yes | Fail closed: traffic is blocked, not leaked, until recovery or explicit Stop. |
| Someone who sees the screen, a screenshot, a copied error or shared logs | Yes | Must not obtain the subscription URL, credentials, server hostnames or IPs, or visited destinations. |
| Other local unprivileged users/processes | Partly | Desktop control is authenticated per connection (Section 5.4). The local SOCKS endpoint is authenticated. |
| VPN provider / exit server | No | Trusted by definition; it supplies the configuration. |
| Compromised OS, root/admin, malicious kernel extension | No | Out of scope. |

## 2. Architecture

### 2.1 Core and platform boundary

**Go owns the product.** The Go core (`core/`) owns configuration parsing,
session state, profile selection, health checks, recovery, retry policy, routing
policy, DNS policy, redaction and log retention. Native code is a **thin shell**:
UI, OS permission/consent, OS VPN APIs, and storage adapters.

- `core/sessionapi` is the transport-neutral session API. Every platform reaches
  the same `Manager` (desktop over the control socket/pipe, mobile through the
  in-process binding in `sessionapi/mobilebinding`).
- Native code MUST NOT parse profiles, choose a protocol, interpret
  `[ExcludeIPs]`, or implement its own retry or recovery policy.
  `ExcludeSet`/`ExcludeHosts` are interpreted once by Go per accepted
  configuration.
- Mobile restore state (`ActivationStore`) is written by Go; native storage only
  stores bytes.
- Clients read `Snapshot` for authoritative state. State-change callbacks carry
  no content; they only tell the client to read `Snapshot` again.

### 2.2 Platform shells

| Platform | UI | Where Go runs | OS VPN mechanism | Fail-closed enforcement |
|---|---|---|---|---|
| Windows | WinUI 3 (Windows App SDK) app + `dobby-cli` | Background Windows service; named-pipe control | Wintun adapter | Persistent WFP filters (`routing/windows_guard_windows.go`) |
| macOS | SwiftUI/AppKit app + `dobby-cli` | `com.dobby.vpnservice` launchd service (Unix socket control) plus a Packet Tunnel system extension | `NEPacketTunnelProvider`, `includeAllNetworks = true` | **DobbyVPN Protection** packet-filter system extension |
| Linux | `dobby-cli` only (no GUI) | `dobbyvpn.service` (systemd), `/run/dobbyvpn/control.sock` | TUN device + policy routing | Persistent nftables `inet` table (`routing/filter_linux.go`) |
| Android | Jetpack Compose app | In-process via JNI (`ffi/android`) inside `VpnService` | `VpnService`; system Always-on / Block connections without VPN supported | OS VPN routing; optional system lockdown |
| iOS | SwiftUI app | Inside the `NEPacketTunnelProvider` extension (`ffi/ios`) | Packet Tunnel; Connect on demand supported | OS VPN routing |

Desktop installs one background service per machine. The window and `dobby-cli`
are both clients of that service and share one session, one configuration and
one set of approvals.

### 2.3 Packet path

```
apps → OS TUN → gVisor netstack (tun2socks) → switching proxy
     → authenticated local SOCKS of the active protocol device
     → protocol engine (Outline SDK | Xray-core | TrustTunnel) → protected socket → physical network
```

- The packet stack (`core/tunnel`) is **owned by the session, not by a protocol**.
  It and the VPN interface, routes and DNS persist while protocols are switched
  or retried.
- tun2socks is process-global. Exactly one owner handle exists. A second start
  is rejected; it never replaces the current owner.
- While no protocol attempt is ready, TCP waits under the stack's dial context
  and UDP is dropped. Nothing is sent outside the tunnel.
- Protocol dials to non-loopback addresses go through the protected dialer
  (`tunnel/protected_dialer`). A socket-protection failure aborts that dial.

### 2.4 Protocols

| Section | Engine | Notes |
|---|---|---|
| `[[Outline]]` | Outline SDK (`golang.getoutline.org/sdk`) | Shadowsocks, optional WebSocket transport and `DisguisePrefix`. |
| `[[Xray]]` | `xray-core` | Only `outbounds`, `dns`, `policy`, `log` are passed through. The first outbound carries all traffic and MUST NOT be `freedom`. Transports (VLESS/Reality, gRPC, xhttp, Trojan, Hysteria2…) keep their Xray settings. |
| `[[TrustTunnel]]` | TrustTunnel via the DobbyVPN-maintained Go wrapper `go-go-tunnel` | Certificate verification is mandatory: `skip_verification` must be `false` and is valid only in `[TrustTunnel.endpoint]`. |

**Cloak is removed.** An `[[Outline]]` profile with `Cloak = true` is rejected
as `UNSUPPORTED` (`sessionapi/config.go`). New protocols (for example AmneziaWG,
tracked in #90) are added only by explicit owner decision.

### 2.5 Upstream dependency policy

- **Never modify upstream engine source.** Fixes, resource bounds and hardening
  belong in DobbyVPN code and configuration around the engine (ownership
  handles, deadlines, close paths, flow limits), not in a patched or vendored copy.
- **Core engines are owner-gated.** Do not upgrade or replace Outline SDK, Xray,
  TrustTunnel, tun2socks, gVisor, WireGuard/Wintun, sing/sing-shadowsocks,
  uTLS/QUIC without an explicit owner decision.
- Routine patch/minor security bumps of ordinary utility or indirect libraries
  are allowed (example: `pion/dtls`, #625).
- An upstream defect is documented and contained (bounded, logged, recovered),
  not hidden. Example: VLESS gRPC stream resets (#342) stay an upstream/server
  behavior.

## 3. Configuration and subscriptions

- **Sources:** HTTPS subscription URL (GUI and CLI), TOML file or inline TOML (CLI).
  `http://` is rejected. Redirects MUST stay HTTPS. Body and inline size limit: 1 MiB.
- **Format:** TOML only. Ordered `[[Outline]]`, `[[Xray]]`, `[[TrustTunnel]]`
  sections; optional root `logs_endpoint` (before the first table) and optional
  `[ExcludeIPs]`. Other root keys or sections are rejected. Foreign formats are
  identified and reported, never converted.
- **Errors** name the profile by its 1-based position and the field, never its
  value. Settings that are accepted but have no effect produce service-log
  warnings with the profile number and field name only, at most 20 per load.
- **Inventory** is immutable once published: one digest, one ordered profile
  list. `Start` names a profile by index *and* digest. If the configuration
  changed, `Start` fails with `CONFLICT` (CLI exit 8) instead of starting a
  different profile.
- **Persistence:** the accepted URL and the last accepted body are kept by the
  backend (`AcceptedStore`). Inline/file configuration stays in memory only.
- **Loading a subscription never connects or disconnects.** A load while
  connected keeps the current connection. `dobbyvpn://import` only fills and loads.
- **`[ExcludeIPs]`:** applies to connections this device opens to the listed
  destinations, for all profiles. A subscription is never rejected for its
  address list. Entries that are invalid, `/0`, or together cover at least half of
  IPv4 (or half of `2000::/3` for IPv6) are dropped. Hostnames that cannot be
  resolved are ignored. Dropped traffic stays in the VPN. The warning reports
  counts only.

## 4. Connection lifecycle

### 4.1 States and control surface

States: `IDLE → CONFIGURED → PROBING → PREPARING → CONNECTED → STOPPING`, plus `FAILED`.
Control commands: `Configure`, `Start`, `Stop`, `Snapshot` (plus helpers:
`NetworkEvent`, log read/flush/upload preparation, import-link parsing).
`Restore` is an OS/service lifecycle entry point, not a user command.

- Every runtime callback carries a `SessionRef` (session + generation). Late
  callbacks from an old generation MUST NOT affect a newer one.
- `Stop` names a generation. A Stop for any generation of the current automatic
  retry chain is accepted, so the user's Stop always wins over a retry.
- Errors carry a stable `FailureCode` (`PROBE_FAILED`, `RUNTIME_FAILED`,
  `NO_NETWORK`, `PLATFORM_FAILED`, `CLEANUP_FAILED`, …). UIs show messages
  based on the code.

### 4.2 Starting and switching

- **Auto connect** tries profiles in subscription order and keeps the first
  one whose tunnel passes readiness. **Explicit selection** uses only that
  profile, also during recovery.
- Switching profiles while connected stops the old protocol before starting the
  new one. The VPN interface, routes and DNS stay up. If the new profile fails,
  the old one is **not** reconnected automatically.
- The public IP is measured before the tunnel takes over and again through the
  tunnel's SOCKS endpoint after connecting (`api.ipify.org`, then `ifconfig.me`).
  This is information only. It never triggers a disconnect (#122).

### 4.3 Health, recovery and retry

- Connected-health failure: `AUTO_SELECT` may fail over to another profile.
  `PROFILE_INDEX` restarts the same profile.
- Initial recovery allowance: up to three automatic recoveries. Another health
  failure before five uninterrupted connected minutes ends in `FAILED`.
  Five connected minutes reset the allowance.
- **Protected failure:** a retryable failure (`PROBE_FAILED`, `RUNTIME_FAILED`)
  leaves the session `FAILED` **with the tunnel kept**, so nothing leaks. It
  retries after 5 s, 15 s, 30 s, 60 s, then every 2 min. 30 s of healthy
  connection reset the schedule. `NextRetryAt` is in `Snapshot`. **Retry**
  starts the next attempt now. **Stop** cancels retries and releases protection.
- Failures that need the user or the system (bad configuration, missing
  permission, platform failure, cleanup failure, cancel, internal error) are
  not retried automatically.
- A subscription replaced during an attempt cancels the attempt and arms no retry.
- Existing application connections may need to reconnect after a transport
  failure. That is by design.

### 4.4 Network transitions and offline

- OS wake and path-change notifications are combined into one `NetworkEvent`
  ("wake" takes priority). A monitored connected generation runs a health check
  immediately.
- A network change discards remembered gateway DNS answers. Where the platform
  reports a path change, flows owned by the attempt that was active on the old
  path may be closed. An older notification never closes a newer attempt's flows.
- Gateway hostnames resolve on the physical network's DNS. If that DNS fails,
  a remembered answer from the same network may be reused for a limited time
  (RFC 8767 style, `dnscache`).
- **Offline connect:** with no physical network, the attempt fails with
  `NO_NETWORK`. The UI shows "No network connection / restore your network and
  try again" instead of a generic error. Android does this today (#635); other
  shells should use the same code.
- **Offline restore:** a restore can connect from the last accepted subscription
  body. Once connected, it refreshes the inventory once through the tunnel.

### 4.5 Startup restore ownership

- **Go decides.** User intent (enabled/disabled, mode, index, digest, source) is
  saved by Go on accepted Start/Stop only. Health recovery and OS teardown do
  not change user intent.
- **Desktop service restart** restores the last session only if the user had not
  pressed Stop. The restore runs in the background after the control channel
  is up. If the subscription is unreachable at boot, it is retried for a short
  window. Failures appear in `Snapshot` and the log. The service keeps running.
- **OS-initiated activation** (Android Always-on, iOS On Demand, OS/user toggle)
  may request the last selection even after a service restart. iOS **Stop
  disables On Demand**.
- A restore of an explicitly selected profile requires the exact saved digest.
  A changed subscription MUST NOT silently connect a different profile with the
  same index.
- An explicit Start replaces any pending automatic restore.

### 4.6 Fail-closed protection and teardown

- **Desktop protection is kernel/OS policy that can outlive the service process**
  (Linux nftables, Windows WFP, macOS Protection filter). Go user intent decides
  when it may be released. Only **Stop** releases it. A crash or exit leaves it
  in force; the next service start reconciles it.
- A first activation that fails on every candidate before any successful
  connection rolls back a newly installed desktop guard, so a bad first setup
  does not leave the machine offline. Retained or restored networks stay
  guarded.
- Stop releases protection even after a protocol device failed to start
  (`releaseProtectionLocked`, #600).
- Routing resources are held in a `routing.Plan`. Each resource is recorded as
  a lease as soon as it is installed. Release runs LIFO, is idempotent, and
  releases only what this plan acquired. There is no process-global "cleanup
  everything".
- **Cleanup is bounded** (`CleanupTimeout` from the first stop request). A failed
  cleanup returns `CLEANUP_FAILED`, keeps ownership records, and **blocks the
  next attempt** until it is resolved. Stop MUST NOT wait on hung lookups
  (#604).
- Mobile: a new VPN service attachment resumes only after the previous one's
  resources are confirmed released (`Manager.Resume`).
- macOS: system-extension approval is a required one-time step. Until approval,
  `Configure`/`Start` wait for it. `Snapshot`/`Stop` stay available, and the UI
  links to System Settings (#603).

### 4.7 ExcludeIPs and inbound traffic

- ExcludeIPs bypasses the VPN for **outgoing** connections. On some platforms
  the traffic enters the TUN before the runtime sends it outside the proxy. That
  is by design.
- **Inbound connections from excluded networks are blocked while connected** on
  Linux and macOS (#399/#455, #525). Example: SSH/RDP to this machine from a
  LAN listed in ExcludeIPs. A connect can therefore cut a remote admin session.
- Linux escape hatch for remotely managed hosts: `DOBBYVPN_LINUX_MANAGEMENT_PEERS`
  (exact IPs in a systemd drop-in) keeps the physical return path only for TCP
  connections those peers start. Connections started by the host still follow the VPN.
- Linux keeps DHCP, IPv6 neighbour discovery and MLD on the physical link.
  Already-established application flows get no exemption.

## 5. Security, privacy and diagnostics

### 5.1 Secrets never shown

- The subscription URL, its userinfo/query, profile passwords/UUIDs/keys, and
  `logs_endpoint` credentials MUST NOT appear in UI text, error dialogs, Copy
  output, notifications, CLI output or logs.
- UIs show a **safe subscription label**, not the link. Error dialogs and Copy
  redact nested network identifiers. HTTP status, DNS/TLS failure type and failure
  code stay visible (#648).
- CLI `snapshot` omits the URL and reports `source_url_set` (Boolean) (#649).
  `dobby-cli configure -` reads the URL from stdin, so it stays out of the
  process list and shell history.

### 5.2 Log redaction (write-time)

- All diagnostics go through the redaction rule in `core/log/redact.go`
  (Android's record writer uses the same rule). URLs, hostnames, IPv4/IPv6
  (including compressed and bracketed forms) and MAC addresses become
  `[redacted]` in the message and structured fields **before the record is
  written**.
- Ports, protocols, counts, durations, phases, stage results and error type
  names (`…Error`, `…Exception`) stay readable.
- Values returned to callers and sent on the control wire keep full detail.
  Only logged copies are redacted.
- On Android, the first start after upgrading from an unredacted build removes
  older on-device diagnostic history once (#652). Copies already exported
  cannot be removed.
- Endpoint and bypass logging uses counts and hashes, never names or addresses.

### 5.3 Retention and diagnostics budget

- **At most four retained log files per platform**: two destinations, each with
  a current and a previous generation, rotating at 150,000,000 bytes and keeping
  records whole. Lifecycle-stage records and hang captures are ordinary records
  inside this budget. They never create extra files.
- A hang capture is one bounded goroutine snapshot (`HangCaptureMaxBytes`).
  It is collected independently of the locks that may be stuck.
- Every start attempt gets a random correlation ID. Stage records show the
  process role, stage, result and monotonic elapsed time, so a stuck
  Stop can be explained from the export.
- Diagnostics MUST capture enough to explain a failure without a repro: the
  version and commit at startup, `FailureCode` and cause chain, stage timeline,
  probe outcome per endpoint, network events, cleanup results, and public-IP
  before/after state.
- **Clear** hides earlier entries in the view. It does not delete retained
  diagnostics, and exports still include them.

### 5.4 Local control and process trust

- Desktop control is a single-request JSON protocol over a Unix socket or named
  pipe, authenticated per connection by peer credentials.
- macOS and Windows services are **pinned to the installed user**. Other
  accounts and `sudo` get `PERMISSION_DENIED` (CLI exit 5).
- Linux allows root and regular local accounts, so a headless host works
  without a desktop session.
- The tunnel's local SOCKS endpoint requires credentials.

### 5.5 Log upload (provider opt-in)

- Upload is available only when the subscription has `logs_endpoint` (HTTPS,
  no query or fragment). There is no automatic upload, no automatic retry and
  no analysis service.
- The archive name is a UUIDv7 and is also the support reference. Only HTTP
  `201 Created` counts as success. Requests use `If-None-Match: *`, a 150 MB
  archive cap, cancel support and a 15-minute deadline. Logs are never cut to
  fit; manual Share/Save remains available.
- Upload credentials are never stored with the reference or shown. See
  [docs/log-upload.md](docs/log-upload.md).

## 6. UX principles

- **One path:** paste or import a subscription → Auto connect or pick a profile
  → connected. No other settings are required.
- **Never silently unprotected:** failures keep protection and show **Retry**
  and **Stop**. Being connected is shown only after readiness passes.
- **Quiet feedback:** a compact status indicator (Android: the sock icon in the
  status bar, with notification updates combined during recovery), and errors
  that name the cause category (no network, unreachable server, bad
  subscription, approval needed).
- **Same behavior everywhere:** lifecycle, retry timing and error codes come
  from Go, so all platforms behave the same. Platform differences are limited
  to OS mechanisms (Section 2.2).
- **Logs are for support, readable by humans:** timestamps, emphasized
  warnings/errors, scroll-to-hold, return-to-bottom-to-follow.

## 7. Do / Don't

**Do**

- Put session, retry, routing and parsing logic in Go. Keep native shells thin.
- Fail closed. If unsure, keep the guard and expose Stop.
- Fence everything by generation and digest. Make every release idempotent and owned.
- Redact at write time. Show labels, not links. Log counts, not lists.
- Bound everything that waits or grows: cleanup deadlines, upload deadline,
  probe quorum, warning counts, hang capture size, log rotation.
- Contain upstream engine defects in DobbyVPN code. Document the residual behavior.
- Update this file, the README and the code in the same change when behavior changes.

**Don't**

- Don't fork, patch or casually upgrade core engines.
- Don't add plaintext or direct-route fallbacks "to keep the user online".
- Don't parse subscriptions, ExcludeIPs or profiles in Kotlin/Swift/C#.
- Don't release desktop protection on crash, exit, network loss or failed
  reconnect. Only Stop (or first-activation rollback) does that.
- Don't add retention files, dump directories or telemetry outside the
  four-file budget.
- Don't print subscription URLs, credentials, hostnames or destination
  addresses anywhere a user can see or share them.
- Don't adapt product behavior to a particular test environment. Lab problems
  are fixed in the lab.

## 8. By-design register

These behaviors are intentional. Re-filing them as bugs is not useful unless
the report shows they differ from what is described here.

| # | Behavior | Rationale / decision |
|---|---|---|
| D1 | Connecting blocks inbound connections from ExcludeIPs networks (SSH/RDP cut) on Linux and macOS | ExcludeIPs is outbound-only (#399, #455, #525). Linux admins use `DOBBYVPN_LINUX_MANAGEMENT_PEERS`. |
| D2 | Linux/Windows/macOS guard stays active after the service crashes or exits | Fail closed. Only Stop releases it. The service reconciles it on restart. |
| D3 | `FAILED` with the tunnel kept blocks traffic until retry succeeds or Stop | Protected failure: no leak during outages. |
| D4 | A failed profile switch does not return to the previous profile | Explicit user choice wins. The user can pick another profile. |
| D5 | Explicit profile selection does not fail over to other profiles | Only Auto connect fails over. |
| D6 | Existing app connections may reset on a transport failure or protocol switch | Flows belong to the old transport. The interface stays up. |
| D7 | Loading or importing a subscription does not connect, disconnect or switch | Configuration and connection are separate user actions. |
| D8 | No automatic subscription refresh, expiry date or billing display | Provider responsibility (#400). An offline restore refreshes once after connecting. |
| D9 | Share links, base64, JSON, YAML and Clash bodies are rejected, not converted | DobbyVPN has its own TOML format. |
| D10 | Cloak profiles are rejected as `UNSUPPORTED` | Removed protocol. |
| D11 | No user-editable bypass or per-app split tunnel | Routing is provider policy (#330). |
| D12 | VPN DNS is fixed to `9.9.9.9` and `1.1.1.1` (IPv4 resolvers, which also answer AAAA) | Uniform, predictable policy (#645). Configurable DNS is a separate, deferred feature. |
| D13 | Too-broad ExcludeIPs entries (`/0`, ≥ half of the address space) are dropped silently except for a count warning | Prevents provider mistakes from turning the VPN off. |
| D14 | Logs redact hostnames/IPs/URLs, including type-like names that happen to match hostnames | Privacy has priority over readability of free text. |
| D15 | Logs keep timings, ports, protocols and error chains, and sharing shows no extra warning prompt | Logs go to a trusted operator. Removing content or adding prompts beyond identifier redaction is rejected (#329). |
| D16 | Clear does not delete diagnostics, and exports include cleared entries | Support needs the full history. |
| D17 | Upload is manual, provider opt-in, without auto-retry, and over 150 MB fails without cutting the logs | Section 5.5, docs/log-upload.md. |
| D18 | Public-IP before/after is display only | Not a health signal (#122). |
| D19 | Health checks can end a connection and fail over | Recovery algorithm retained (#121 not planned). |
| D20 | macOS requires approving two system extensions once. Connect waits until they are approved | OS requirement for packet tunnel and packet filter. |
| D21 | `dobby-cli` on macOS/Windows refuses `sudo` and other users (exit 5) | Service is pinned to the installed user. |
| D22 | Android 8–14 can install but are not supported | Supported versions are listed in the README. |
| D23 | Third-party rate limiting or server-side stream resets seen through the tunnel are not client defects | Examples: #505 (CDN HTTP 429), #342 (upstream gRPC resets). |

## 9. Changing this document

- A behavior change that contradicts a MUST, a Don't or a register entry needs
  an explicit owner decision, recorded in the issue/PR, and an update to this file
  in the same PR.
- Add a register entry when an issue is closed as "not planned / by design",
  with the issue number.
- Keep statements checkable: name the package, file or code they rely on.
