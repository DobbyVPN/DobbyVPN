# doBBYVPN - do Better By VPN

DobbyVPN is a VPN client for Outline, Xray, TrustTunnel, and Mieru configurations.

**License:** DobbyVPN is source-available under the
[PolyForm Perimeter License 1.0.1](LICENSE). Third-party components retain their
respective licenses; see [Third-party notices](THIRD_PARTY_NOTICES).

**For VPN Providers & Operators:** Commercial and free VPN services may recommend
DobbyVPN, link to official downloads, mirror unmodified signed release packages
(keeping `LICENSE` and its `Required Notice:` intact), and issue subscription URLs
to paying or free users without a separate license. Rebranding, white-labeling,
or distributing a competing/substitute client based on DobbyVPN is prohibited
without written permission from Alexander Potemkin.

**Open-Source Conversion (Countdown on Request):** If you require a binding
time-delayed conversion to Apache-2.0 (via PolyForm Countdown) before adopting
DobbyVPN, open a request in
[GitHub Discussions](https://github.com/DobbyVPN/Forum/discussions) and this
clause (`+2 years`) will be added immediately.

**Discussions & Feedback:** Issues and external pull requests are closed. Use
[GitHub Discussions](https://github.com/DobbyVPN/Forum/discussions) for bug
reports, licensing requests, and proposals.

## Using DobbyVPN

DobbyVPN has native apps for Windows, macOS, Android and iOS. Linux uses the
command-line interface. Desktop installations include a background VPN service
and the `dobby-cli` command.

A connection that fails by itself keeps its failed status and reason. Explicit
Stop clears that profile row's failure status after cleanup, including when
another client stops the session. The failure reason remains in error details
and diagnostics; a new connection failure is shown again. Automatic cleanup after
a failed CLI Start also keeps the failure visible until an explicit Stop.

### Supported platforms

| Platform | Minimum version | Architectures | Package |
|---|---|---|---|
| Windows | Windows 10 version 1809 (build 17763) | x64 | MSI |
| macOS | macOS 13 | Apple silicon (arm64), Intel (x86_64) | PKG |
| Linux | Debian/Ubuntu-based systems; requires `init-system-helpers` 1.54 or later | amd64 | DEB |
| Android | Android 15 (API 35); installs on Android 8.0 (API 26) and later | arm64-v8a, x86_64 | APK |
| iOS | iOS 15.6 | arm64 | App Store |

Android permits installation on Android 8.0 (API 26) and later. Current testing
uses Android 15 (API 35), and support is limited to Android 15 and later.
Android 8–14 are not currently tested or supported.

Where `dobby-cli` is installed:

- **macOS:** the package links `/usr/local/bin/dobby-cli` to the copy inside
  the app, on both Intel and Apple silicon, so `dobby-cli` works from a new
  terminal. The linked file is
  `/Applications/Dobby VPN.app/Contents/Resources/dobby-cli`.
- **Linux:** the DEB links `/usr/local/bin/dobby-cli` to
  `/opt/dobbyvpn/bin/dobby-cli`.
- **Windows:** the installer does not change `PATH`. Run the command by its
  full path, normally `"C:\Program Files\DobbyVPN\bin\dobby-cli.exe"`
  (use `& "C:\Program Files\DobbyVPN\bin\dobby-cli.exe" snapshot` in
  PowerShell).

After installing a desktop package, `dobby-cli snapshot` connects to the
installed background service. On macOS it uses the packaged socket without
an environment override; on Linux the service socket lives in the system
runtime directory `/run/dobbyvpn/control.sock` and works without a desktop
session. `DOBBYVPN_CONTROL_SOCKET` can still select an alternative Unix
socket when needed.

CLI snapshot results omit the subscription URL and report `source_url_set`
as a Boolean instead. This indicates whether an accepted URL is retained,
including while disconnected; it does not indicate an active VPN connection.

Linux DEB installation starts the service when system policy permits. Upgrades
preserve disabled and masked services. The first upgrade from the older 1.5.4
package may re-enable a disabled, unmasked service because that package did
not retain enablement history; later upgrades preserve the administrator's
choice. Removing or purging the package preserves subscription data.

On a remotely managed Linux host, configure a systemd drop-in for
`dobbyvpn.service` before enabling VPN auto-connect. Under `[Service]`, set
`Environment="DOBBYVPN_LINUX_MANAGEMENT_PEERS=192.0.2.10"`, replacing the
example with the IP address your administrator connects from. You can list
multiple exact IPv4 and IPv6 addresses separated by spaces. The service keeps
the physical return path for TCP connections that those peers initiate.
Connections initiated by the Linux host continue to follow the VPN policy.


### Connecting for the first time on macOS

Install the universal package and open **Dobby VPN** from Applications. On the first connection, macOS asks you to approve **DobbyVPN Protection** and **DobbyVPN PacketTunnel** in System Settings. Allow Dobby VPN to add its VPN configuration and filter network traffic. The window and `dobby-cli` use the same connection and approvals. Keep System Integrity Protection enabled.

### Uninstalling on macOS

```sh
sudo /usr/local/libexec/dobbyvpn-uninstall
```

macOS may ask for administrator approval to remove each system extension. The script must run as root. It stops and unregisters the
`com.dobby.vpnservice` background service, then removes
`/Library/LaunchDaemons/com.dobby.vpnservice.plist`, the control socket
`/var/run/dobbyvpn/control.sock` (and its directory if empty), the
`com.dobby.pkg` package receipt, `/Applications/Dobby VPN.app` and the script
itself. Logs in `/Library/Logs/DobbyVPN` are not removed.

Enter or paste an HTTPS subscription URL to load its profiles automatically.
On Android, Windows and Apple, the field shows the host and an ellipsis while
unfocused. Focus it to view or edit the full original link. Masking does not
change the saved subscription URL.
Choose **Auto connect** to try profiles in subscription order, or **Connect**
beside a profile to select it. Choosing another profile while connected stops
the old protocol connection before starting the new one, retaining the VPN
interface. If the new connection fails, DobbyVPN
does not reconnect the old profile automatically. Loading a subscription keeps
the current connection running. Failed loads offer **Retry**; **Stop** or
**Disconnect** remains available for the active connection. The backend saves
the accepted URL and restores it when the app reopens. The startup log shows the
version and commit. File and inline configuration remain available in the CLI.

On Apple and Android, editing or replacing rejected subscription input clears its
validation message. Closing a later load failure keeps earlier validation dismissed.

On iOS, the last accepted subscription and profiles are available without starting
the VPN provider. Offline startup shows the saved inventory with a network notice.
Connect can wait for the network while the app remains open; **Cancel** clears
that pending request. Once online, the app refreshes live session state before
connecting, without restarting a connection that already satisfies the request.
A running provider remains observable while reconnecting offline, keeping
**Stop** available. A changed manual profile inventory requires choosing the profile again.
During provider startup, status replies wait until saved subscription storage is
attached, preserving the saved list and pending Connect while initialization finishes.

On Android, returning to the app brings an off-screen active profile into view.
An already visible active row keeps its position, and ordinary foreground
scrolling is not pinned to the active row. With no active connection, the list
keeps its scroll position across background returns and Activity recreation.

The VPN interface, routes and DNS stay active while DobbyVPN switches protocols.
If a server becomes unreachable and VPN protection is still active, DobbyVPN
retries the saved selection automatically. **Retry** starts the next attempt
immediately. **Stop** cancels scheduled attempts and releases VPN protection.
Existing application connections may need to reconnect after a transport failure.

The public IP shown with a VPN connection is observed through that connection's
authenticated proxy, including on macOS. A failed lookup shows **Unavailable**
without interrupting the VPN or substituting an earlier address. Diagnostics
retain redacted lookup errors, not the observed address.

On Windows, protected-failure details scroll within a bounded area. **Stop**
remains separate from those details during failure and retry. **Copy** beside
the details copies the complete message; diagnostic exports retain it too.

VPN DNS uses the IPv4 resolvers `9.9.9.9` and `1.1.1.1` on every platform;
they also answer AAAA queries. Gateway hostnames use the underlying network's DNS.
On Linux and macOS, a static `/etc/hosts` entry for the VPN endpoint hostname
takes precedence over that DNS lookup while the configured hostname still
provides the TLS identity. Static entries are not reused as remembered DNS
answers.
If that resolver temporarily fails, DobbyVPN can reuse a recent address for
the VPN server from the same network.
IPv4 and IPv6 application traffic are supported independently of the gateway's
address family. IPv6 destinations require IPv6 connectivity at the VPN exit. Xray configurations retain their protocol and transport settings,
including Trojan and Hysteria2.

Outline checks the server's IPv6 forwarding before reporting a connection ready,
including after profile switches. If IPv4 works but IPv6 does not, the tunnel
refuses IPv6 connections immediately so dual-stack applications can use IPv4.
An inconclusive check does not disable IPv6; the existing capability retry policy
still applies.
Stopping an Outline WebSocket connection interrupts pending stream and packet I/O,
including on an unresponsive TLS peer. Full closure allows 100 ms for normal
WebSocket/TLS shutdown before closing the underlying socket, including after
a stream write-half close. Automatic Pong
responses retain their own deadline even when an application's write deadline
has expired; application writes keep their original deadline.
Outline records `Outline WSS connected` at INFO after each successful WebSocket
upgrade over verified TLS, including reconnects. Failed handshakes and plain
WebSocket connections do not produce this event; it contains no endpoint details.

On Android, allowing notifications lets you retry a protected failure or
disconnect from the VPN notification. Disconnect targets the session displayed
by that notification, not a later replacement. You can still connect if you decline
notification permission. Android supports the system's **Always-on VPN** and
**Block connections without VPN** settings. On iOS, connect once to save a selection, then enable **Connect on
demand** to let the system start it automatically. Stop disables On Demand even
when provider delivery cannot be confirmed, without assuming failure acknowledgement.
Pending advisory Start preferences do not delay connection cleanup. A failed
On Demand update leaves a failed session's Stop available for retry.

Logs show timestamps and messages, with emphasis for warnings and errors and a
small leading marker and label for confirmed connections, warnings or active
recovery/retry, and errors or final connection failures. Routine progress and
normal disconnects stay neutral. Complete exports retain severity and source fields.
Scroll up to hold your reading position; return to the bottom to follow updates.
**Clear** hides earlier entries
across app restarts without deleting diagnostics. Share logs (Save logs on
Windows) exports both retained generations as a gzip file with version and
platform information, including entries hidden by Clear.

An installed native app accepts `dobbyvpn://` to open it and
`dobbyvpn://import?url=https%3A%2F%2Fexample.com%2Fsubscription` to fill and
load a subscription. Imports do not connect or disconnect a tunnel. Linux
continues to use the CLI.

On Linux and other desktop platforms, use `dobby-cli logs` to view diagnostics,
`dobby-cli logs --follow` to follow new entries, or
`dobby-cli logs export diagnostics.gz` to save a compressed snapshot to a new file.
`dobby-cli logs clear` hides earlier entries in the CLI view without removing
retained diagnostics from exports. `DOBBY_CLI_LOG_PATH` selects the CLI log
and its saved view boundary. Diagnostics use two destinations, each with current and previous
generations (at most four retained files in total), rotating after 150 MB while preserving complete records.
Go and the native GUI diagnostic writers redact network identifiers in messages
and structured field values before persisting them. The Go diagnostic owner
migrates historical log files on desktop; the Windows and macOS GUI writers only
append and rotate their shared history. Android's first startup with the historical-log privacy
fix removes older diagnostic history and cached share archives once; later
restarts preserve newly recorded history. This does not remove log copies
already saved outside the app. Treat exported diagnostics as private.

When enabled by your provider, Upload in the log menu sends a complete compressed
snapshot and shows a support reference after the server confirms it. You can
cancel the upload, copy the full reference, or share its text. Linux and other
desktop platforms also support `dobby-cli logs upload`. On macOS and Windows,
the window and `dobby-cli logs` show the same latest successful upload reference.
Manual Share/Save remains
available if an upload fails or exceeds the size limit.

For providers, the [HTTPS log-upload guide](docs/log-upload.md) explains the
optional subscription setting, version compatibility and a stock Caddy example.


AppStore: https://apps.apple.com/us/app/dobbyvpn-do-better-by-vpn/id6741442515

Android: [Add the DobbyVPN repository to F-Droid](https://fdroid.link/#https://f-repo.dobbyvpn.com/fdroid/repo?fingerprint=F22F23E62C095BEED3A71C4B0D69C7F3A768E52DFE6A83AAF6A2E6AB9E2FEDC4).
With F-Droid installed, open this link, confirm the repository, then install
DobbyVPN. Updates will arrive through F-Droid.
[Repository details and QR code](https://f-repo.dobbyvpn.com/).

From 1.5.3, [GitHub Releases](https://github.com/DobbyVPN/DobbyVPN/releases)
include native Debug builds with a `-debug` filename suffix: Linux DEB,
Windows MSI, a universal macOS PKG for Intel and Apple silicon, an Android APK, and an
unsigned iOS Xcode archive. These builds retain symbols and disable Go
optimization and inlining for debugging. Prebuilt third-party libraries retain
their upstream build settings.

When building desktop packages from a source archive without Git metadata, pass
`--source-sha` and `--source-tree` to `desktop_package.py build`. The tree identity
can also be supplied as `SOURCE_TREE`; symbol bundles retain that identity.

Release tooling derives the public asset allowlist from the
[release inventory](.github/scripts/release/release_inventory.py). The
[published-provenance commands](.github/scripts/release/release_provenance.py)
select it with `--release-inventory`; explicit `--asset` lists remain supported.
The [publication workflow](.github/workflows/publish.yml) independently verifies
prepared, existing and downloaded release assets.

`Test` also uploads `change-summary-attempt-<N>` with seven-day retention. Its
`change-summary.json` uses public GitHub metadata and complete git history, with
no AI calls. `since_last_release` starts at the latest published stable release
(falling back to the highest semantic tag); `since_previous_integration` starts
at the previous green main `Test` on an ancestor commit, excluding same-SHA
reruns, or falls back to the release base. An absent base is null with empty
lists. File entries contain paths, statuses and line counts, with the original
path for renames. File entries omit raw patches to keep the artifact compact;
downstream consumers needing line-level diff verification check the recorded
`compare_url` or the GitHub compare API.
The artifact contains only these two named ranges and top-level identity fields.
`cli_run_id` is the newest completed, successful `torturer_cli.yml` run verified
by the shared hosted-suite trust filter: a `workflow_dispatch` on `main` for the
same head SHA, with both repositories matching the target repository and a valid
workflow path, run ID and attempt. It is null if no such run exists. The companion
is independent of `test-result.json` and release provenance; its job allows errors, so companion
generation or upload failures cannot fail the overall `Test` workflow.

A trusted default-branch workflow observes completed `CI` and `Torturer Core` pull-request
runs. When `Apple development checks` or `Core / macos` is cancelled with the exact
hosted-runner non-acquisition annotation and no executed steps, it immediately uses the
single-job rerun API, refreshing dependent merge gates while leaving unrelated jobs alone.
Each target job in a source run has a budget of ten retries. Stale heads, closed or
ambiguous pull requests, cancellations without that evidence, executed failures, and mixed
failures are skipped. Reports and exhaustion or API errors appear in the observer run
summary and logs. Other automation must defer these retries and use current run and job
state; protected-main qualification retry policy is unchanged.

Windows Release and Debug installers built from this version cannot be installed
together; uninstall the installed flavor before switching. Installers built
before this change do not have the opposite-flavor guard, so uninstall the
installed flavor before running an older installer. Other desktop Debug
installers replace the regular installation. Android Debug uses
a separate app named **DobbyVPN Debug** and a development certificate; a later
Debug APK may require uninstalling the previous Debug app first. The iOS archive
includes dSYMs and requires your own development signing and provisioning
with debugger attachment (`get-task-allow`) enabled for the app and packet-tunnel extension before device installation. Production
updates remain available through the usual channels.

DeepWiki: https://deepwiki.com/DobbyVPN/DobbyVPN

Subscriptions use TOML. The CLI also accepts TOML files and inline configuration.
HTTP URLs are rejected, redirects must remain HTTPS, and downloaded or inline
configuration is limited to 1 MiB. Add each connection variant in an ordered
`[[Outline]]`, `[[Xray]]`, `[[TrustTunnel]]`, or `[[Mieru]]` section. The optional root
`[ExcludeIPs]` section bypasses the VPN for connections you open to destinations in its `IPs` list.
Listing a peer leaves the policy for incoming connections from that peer unchanged.
An optional `logs_endpoint` root setting enables provider log uploads. Place it before the first table, including when piping the subscription to `dobby-cli configure -`. Other root sections or keys are rejected. TrustTunnel
certificate verification is required, so keep `skip_verification = false`
(or omit it). This setting is valid only inside `[TrustTunnel.endpoint]`; a
profile-level `skip_verification` key is rejected. In `[[Xray]]`, the first
outbound carries all traffic and must not be `freedom`. Only `outbounds`, `dns`,
`policy` and `log` (`loglevel`, `dnsLog`, `maskAddress`) are passed to Xray;
other Xray settings are ignored. A subscription is never rejected because of
the addresses listed in `ExcludeIPs`; malformed TOML or unknown keys in that
section are still format errors. An invalid address or network and an entry with
prefix `/0` (`0.0.0.0/0`, `::/0`, `::ffff:0.0.0.0/96`) are dropped. If the IPv4
entries together cover half of IPv4 or more, all IPv4 entries, single addresses
included, are dropped; the same applies to IPv6 entries when they cover half of
`2000::/3` or more. Unique local and link-local IPv6 entries are kept. A host
name that cannot be resolved at connection time is ignored. Dropped traffic
stays in the VPN, and the service log gets a warning with counts only.

If a subscription is rejected, the error names the profile (its position in the file, counted from 1) and the field. A response that is not a DobbyVPN subscription (HTML, JSON, YAML, a base64 list or a single share link such as `vless://`) is reported as such; it is not converted. Unknown `[[Outline]]` fields, a non-string `DisguisePrefix`, and a `WebSocketPath` without `WebSocket = true` do not reject the subscription; they are written to the service log as warnings.

<a id="mieru-profiles"></a>

Mieru uses the Apache-2.0 clean-room `mieru-dbby` engine. Each `[[Mieru]]` requires
`Server` (hostname or IP), integer `Port` (1–65535), `Username`, `Password`, and
`Transport` (`"TCP"` or `"UDP"`). Credentials contain 1–64 UTF-8 bytes and are
preserved unchanged; `Description` is optional. Unknown Mieru fields are rejected.
Both carriers transport application TCP and UDP. UDP uses the safe nonce+1 wire
mode and requires a compatible peer; it is not compatible with upstream legacy
UDP payloads and never automatically downgrades. Unsafe legacy mode, share-link
imports, and engine tuning fields are not supported.

Mieru permits up to 1024 concurrent local connections and remote sessions per
attempt. Failures produce credential-free warnings, limited to one per operation
every five seconds. Server sockets use the shared protected dialer; Mieru adds no
server-IP routing bypass.

**Subscription compatibility:** Clients without Mieru support reject an entire
subscription containing `[[Mieru]]`, even when the selected profile uses Outline,
Xray, or TrustTunnel. This applies to online loads and saved-inventory inspection
or offline restore after a rollback. Upgrade all readers before publishing a mixed
subscription, or keep a separate subscription without Mieru for older clients and
rollbacks. Rejection does not erase the saved record. Recovery requires a
Mieru-capable client or an online load of a compatible subscription. If the
compatible body's raw bytes differ, explicitly select the desired profile again
instead of restoring its previous index.

On Apple, Android, and Windows, invalid typed subscription input shows a safe
reason beneath the sock illustration instead of opening a dialog. Rejected
replacements preserve accepted profiles and their actions. See the authoritative
[native UI contract](https://github.com/DobbyVPN/Specs/blob/main/subsystems/ui.md)
and [typing-feedback decision](https://github.com/DobbyVPN/DobbyVPN/issues/704).

On Apple, Android, and Windows, subscription-load error dialogs use safe
subscription labels and redact nested network identifiers. Copy preserves the
complete safe diagnostic rather than the truncated display text. HTTP statuses
and failure categories remain available without exposing subscription links.
Capitalized hostname suffixes are redacted too; qualified failure names ending in
`Error` or `Exception`, such as `net.OpError`, remain readable.

**Connection variants** (automatic first-working selection and failover)
```toml
[[Outline]] # First variant
Description = "My fast SS"
Server = "1.1.1.1"
Port = 443
Password = "Qwerty123"
DisguisePrefix = "POST "

[[Xray]] # Second variant
Description = "My VLESS Reality"
log = { loglevel = "info" }
outbounds = [
{ tag = "proxy", protocol = "vless", settings = { vnext = [{address = "www.myserver.com", port = 443, users = [{id = "hi8WIXyln+amtgfQeT11zQ==", flow = "xtls-rprx-vision", encryption = "none"}]}]}, streamSettings = {network = "tcp",security = "reality", realitySettings = {show= false, fingerprint = "randomized", serverName = "secretSNI.com", publicKey = "9x3F9q3piIG9yZamqnbl+e6Tr9ZZZrjhfrsqHkG3+Yo=", shortId = "a1b2c3d4", spiderX = "/"}}},
{tag = "direct", protocol = "freedom"}]

[[TrustTunnel]] # Third variant
loglevel = "info"
vpn_mode = "general"
post_quantum_group_enabled = true
exclusions = []
[TrustTunnel.endpoint]
hostname = "domain.com"
addresses = ["ip:port"]
custom_sni = "domain.com"
username = "your_username"
password = "your_password"
client_random = ""
skip_verification = false
upstream_protocol = "http3"
anti_dpi = true
dns_upstreams = []
[TrustTunnel.listener.socks]
address = "127.0.0.1:10808"

[[Mieru]] # Fourth variant; synthetic settings, replace with your provider's
Description = "Mieru TCP"
Server = "vpn.example.invalid"
Port = 8964
Username = "synthetic-user"
Password = "synthetic-password"
Transport = "TCP"

[[Mieru]] # Safe UDP requires a compatible peer
Description = "Mieru safe UDP"
Server = "vpn.example.invalid"
Port = 8965
Username = "synthetic-user"
Password = "synthetic-password"
Transport = "UDP"

[ExcludeIPs] # Optional; shared by all variants
IPs = ["200.200.200.200/32"]
```

**Auto connect** tries configured variants in order and keeps the first one whose
tunnel becomes ready. Selecting a profile explicitly uses only that profile,
including during recovery. On desktop,
`dobby-cli configure <file-or-https-url>` accepts a TOML file or HTTPS
subscription URL and returns the ordered backend profile inventory as JSON.
It also accepts a complete TOML subscription as a single argument quoted for
your shell. Root settings can precede the first profile table in the inline subscription.
`dobby-cli configure -` reads the HTTPS subscription URL (or a TOML profile)
from standard input instead, so the URL does not appear in the process list or
shell history: `printf '%s\n' "$SUBSCRIPTION_URL" | dobby-cli configure -`.
Stdin accepts a URL or TOML only, never a file path; to configure from a file
whose name is `-`, write `./-`.
`dobby-cli start --profile <index> --session-id <id> --config-digest <digest>`
starts one accepted profile and switches through the existing connection when
already connected; no extra replacement flag or separate Stop is needed.
`stop --session-id <id> --generation <number>` ends that generation.
Start waits only for its accepted activation: an outside Stop returns a
nonzero `CANCELED` result with a stopped message, including when Configure
follows completed cleanup. A superseding activation returns a conflict
instead of another caller's success. Retrying a saved selection uses its
active inventory even when a different inventory has been loaded; explicit
configuration guards still check the loaded inventory. Session commands
always emit one final JSON result; failed or canceled Start cleanup cannot
stop a newer activation.

On macOS, Start exits with code 6 and a `PENDING_APPROVAL` JSON failure when
setup needs system-extension approval or initial content-filter authorization.
The message identifies the authorization operation. If macOS shows a permission
prompt, approve it. The accepted connection remains pending; use
`dobby-cli snapshot` to check progress, including when no prompt appears, or
`dobby-cli stop` to cancel. See the
[public owner-approved contract](https://github.com/DobbyVPN/DobbyVPN/issues/700#issuecomment-7800336242)
for approval reporting and cancellation requirements.

`dobby-cli` exits with one of these codes, so scripts can tell the cases apart:

| Code | Meaning |
| ---- | ------- |
| 0 | Success. |
| 2 | Wrong command line or options, or a rejected configuration source. |
| 3 | The Dobby VPN service is unavailable: it is stopped, not installed, or its endpoint cannot be reached. On non-Windows platforms, access to the service endpoint is also reported as unavailable. The message names the check to run, and JSON commands print the failure code `SERVICE_UNAVAILABLE`. |
| 4 | The operation failed, including timeouts, failures reported by the service, and Windows control-pipe server verification failures. |
| 5 | Caller authorization was refused (`PERMISSION_DENIED`), including denied access to the Windows control pipe. For installed-user-pinned services, run as the user Dobby VPN was installed for, without sudo or another account. Unpinned headless Linux services still allow root. |
| 6 | macOS setup needs approval. The message names the permission; the accepted connection remains pending until approved or stopped. |
| 8 | Conflict: the accepted configuration or the session generation changed; take a new `snapshot` and retry. |

The command line is checked before anything is written or connected, so a typo
exits with 2 even when the service is down.

After an automatically selected connection becomes unhealthy, DobbyVPN allows
up to three automatic recovery attempts. If another health failure occurs
before five uninterrupted connected minutes, the connection fails while VPN
protection remains active. Five uninterrupted connected minutes reset this
initial recovery allowance. After a retryable protected failure, DobbyVPN
tries again after 5, 15, 30 and 60 seconds, then every two minutes. Thirty
seconds of healthy connection reset the delay for the next protected failure.
The same ordered `[[Outline]]`, `[[Xray]]`, `[[TrustTunnel]]`, and `[[Mieru]]`
section format works for one profile or several.

`[ExcludeIPs]` intentionally bypasses the VPN for the destinations in `IPs`. The
traffic still enters the tunnel on some platforms before the runtime routes it
outside the proxy. On Linux and Windows, base firewall protection can remain
active after the VPN service exits unexpectedly. On restart, the service
reconciles that policy. Use Stop to release the protection. Behavior after
shutdown or reboot depends on the platform. Android's optional system lockdown is controlled in Android
settings.

**Clean ShadowSocks** (best performance)
```toml
[[Outline]] # Implementation library
Description = "My fast SS" # whatever you like
Server = "1.1.1.1" # IP or DNS name for the server
Port = 443 # ShadowSocks port
Password = "Qwerty123" # user's 'secret' from the Outline's config - NOT the part in 'ss://' config
DisguisePrefix = "POST " # one - for TCP & UDP for now; for options - see ref. # 1 below

[ExcludeIPs] # Optional
IPs = [
  "200.200.200.200/32" # IP address or subnet to exclude from VPN routing
]
```

**ShadowSocks via WebSocket** (caddy -> outline-ss-server) 
```toml
[[Outline]] # Implementation library
Description = "My beautiful SS in WS" # whatever you like
WebSocket = true # flag to enable WebSocket
Server = "www.myserver.com" # DNS name of the server
Password = "Qwerty123" # user's 'secret' from the Outline's config
WebSocketPath = "/WS_Ooth5OoCoo7reDah5oich1gai0che2ugh8pho" # listeners.path (one for both TCP & UDP for now) 
DisguisePrefix = "POST " # for options see ref. # 1 below

[ExcludeIPs] # Optional
IPs = [
  "200.200.200.200/32" # IP address or subnet to exclude from VPN routing
]
```

**VLESS + Reality over xray-core** ([more details](https://xtls.github.io/en/config/outbounds/vless.html))
```toml
[[Xray]] # Implementation library
log = { loglevel = "info" } # Providing DobbyVPN and xray's log level
# Warning: Inbound field will be modified due to custom tunneling settings
outbounds = [
{ tag = "proxy", protocol = "vless", settings = { vnext = [{address = "www.myserver.com", port = 443, users = [{id = "hi8WIXyln+amtgfQeT11zQ==", flow = "xtls-rprx-vision", encryption = "none"}]}]}, streamSettings = {network = "tcp",security = "reality", realitySettings = {show= false, fingerprint = "randomized", serverName = "secretSNI.com", publicKey = "9x3F9q3piIG9yZamqnbl+e6Tr9ZZZrjhfrsqHkG3+Yo=", shortId = "a1b2c3d4", spiderX = "/"}}},
{tag = "direct", protocol = "freedom"}]

[ExcludeIPs] # Optional
IPs = [
  "200.200.200.200/32" # IP address or subnet to exclude from VPN routing
]
```

**TrustTunnel** ([more details](https://github.com/TrustTunnel/TrustTunnel))
```toml
[[TrustTunnel]]
loglevel = "info"
vpn_mode = "general"
post_quantum_group_enabled = true
exclusions = []
[TrustTunnel.endpoint]
hostname = "domain.com"
addresses = ["ip:port"]
custom_sni = "domain.com"
username = "your_username"
password = "your_password"
client_random = ""
skip_verification = false
upstream_protocol = "http3"
anti_dpi = true
dns_upstreams = []
[TrustTunnel.listener.socks]
address = "127.0.0.1:10808"
```

Remote telemetry has been removed. `[Telemetry]` configuration blocks are not
supported.

## macOS package signing

From 1.5.17, the distributed Release and Debug installers use Developer ID signing and Apple notarization. The Debug package includes symbols. For live debugger attachment, use a development-signed build with the debugging entitlement.

## Pull request reviews

Ready (non-draft) pull requests receive an automated review pass once CI checks
complete:

- **`critic: passed`:** No blocking defects were found on the current head
  commit. Pushing a new commit clears this label until the updated commit is
  reviewed.
- **`critic: needs fixes`:** One or more blocking defects were flagged in the
  review comment. Pushing fixes triggers a follow-up review that updates the
  label automatically.

Core CI includes deliberate Go mutation failures to verify that regression tests
reject former behavior. A validated mutation result excludes only that negative
control from public failure excerpts; unexpected or incomplete tests remain
visible. A later infrastructure error still fails the job and retains its own
diagnostics.

Pull requests to `main` run CI, Core and live CLI before merge; these workflows
also support manual dispatch and do not run again on a `main` push. Markdown-only
PRs and proven version-only PRs run version metadata, secret, dependency and workflow
checks and skip application builds, Core and CLI; Critic remains required.
Version-only means modifications to `VERSION` and/or only the `versionName=` and
`versionCode=` lines in `ui/android/gradle.properties`, with complete diff evidence.
Both version files require LF line endings and no other control characters.
Android properties reject escaped keys and continued assignments so Java Properties
cannot hide or consume a version assignment.
Other changes select every platform. External fork PRs fail the private gates
without accessing private credentials. The CLI gate is **Live CLI behavioral tests**.
Windows CLI uses two parallel runners, partitioning the complete scenario matrix
and running the final sustained load once. The daily CLI schedule only reaps leases.

Hosted Core and CLI diagnostic artifacts retain command logs, receipts,
screenshots, traces and coverage evidence. Collection prunes private test
checkouts, product source copies and staged build trees before traversal, and
only visits Torturer/DobbyVPN scratch roots rather than unrelated runner caches.

## References:
* 1. [Connection Prefix Disguises](https://developers.google.com/outline/docs/guides/service-providers/prefixing)
