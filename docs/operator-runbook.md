# Lab Station Linux operator runbook

This runbook covers a controlled preview installation and its Gateway onboarding.
The current release reports `supportTier: unverified`; use a canary host and do
not treat a successful setup as distro, desktop, hardware, or production
certification.

## Before installation

1. Select a Linux host on the private management network and record its OS,
   architecture, supervisor, NIC, and current xrdp/SSH configuration.
2. Choose `dedicated`, `hybrid`, or `fmu-only`. The last profile does not install
   Tiny Desk GUI components. Use `hybrid` when the host is shared with local
   users whose sessions may need protection during remote reservations.
3. In Lab Manager, create or select the Linux Station. Set its SSH address and
   port, profile, and configured station application where applicable. Gateway
   generates and stores its private SSH key encrypted; copy the displayed
   public key for installation.
4. Obtain the host's SSH fingerprint through a trusted local console or another
   out-of-band channel. Do not confirm a fingerprint based only on discovery.
5. Obtain a release bundle from the approved release channel and verify its
   published checksum and signature when available. Do not deploy an unsigned
   or unverifiable bundle as a production release.

## Install the station

Extract the portable bundle and run its installer as root. The selected profile
and Gateway public key are required:

```sh
sudo ./install.sh \
  --profile dedicated \
  --management-public-key 'ssh-ed25519 AAAA...' \
  --gateway-address 'https://lab.example.edu'
```

Replace `dedicated` with the approved profile. Add `--no-fmu-executor` when the
station should not install the optional bundled FMU Executor. On hosts managed
by a configuration tool, install OS dependencies there and add
`--no-install-deps`. For Tiny Desk, include XRDP, Xorg, Openbox and `wmctrl`;
`wmctrl` is used to request app window closure during session release. Include
`xdotool` when configuring close-button coordinates.
For an approved Wake-on-LAN interface, add `--wake-interface <interface>` only
after checking that the NIC and firmware support the required mode.
`--gateway-address` is optional: supply the Gateway HTTPS hostname that resolves
to a trusted listener reachable from the Station VLAN. Lab Manager includes
its HTTPS origin in the Linux install command. Setup stores it so
Linux camera configuration can fetch its source IP automatically. If omitted,
interactive camera configuration asks for the Gateway address. When that path
is unavailable or untrusted, it asks for the source IP the Station observes;
non-interactive configuration can pass `--gateway-ip` instead.

Setup creates the restricted `labstation-ops` SSH account and service users. It
does not generate, request, or display an RDP password for `labuser`; a newly
created `labuser` account remains password-locked until an administrator sets
one. Before enabling Tiny Desk, set a unique password as root:

```sh
passwd labuser
```

The password cannot be retrieved later from Linux; if it is forgotten, run
`passwd labuser` again to replace it. Re-running setup preserves the password
state of an existing `labuser` account. Do not reuse the Gateway key or an
administrator's password.

## Configure Tiny Desk applications

Tiny Desk supports the existing single-application settings and a curated list
of up to eight applications. Every command must be an executable installed
under `/opt/lab/apps`; do not point it at a shell. With multiple entries, all
configured applications start together when the Tiny Desk session begins.
Openbox provides `Alt+Tab` and `Alt+Shift+Tab` window switching and `Alt+F4`
window closing. The list is selected by the station administrator in the
root-managed configuration; it is not a general-purpose application menu.

For a multi-application session, edit
`/etc/decentralabs/lab-station/station.toml`. Clear the legacy `command` and
`args` values in `[application]`, then add one `[[application.apps]]` table per
approved application. For example:

```toml
[application]
id = "lab-app"
command = ""
args = []
user = "labuser"
close_timeout_seconds = 10

[[application.apps]]
id = "instrument-panel"
command = "/opt/lab/apps/instrument-panel"
args = []
close_coordinates = [394, 395] # optional; only for the primary app

[[application.apps]]
id = "reference-viewer"
command = "/opt/lab/apps/reference-viewer"
args = ["--kiosk"]
```

The example paths are placeholders: install the approved programs there first.
Keep `id` values unique. After editing, validate and apply the profile as root:

```sh
sudo labstationctl config-check
sudo labstationctl app apply
sudo labstationctl status-json
```

`app apply` updates the protected launcher profile and Tiny Desk window
bindings, then restarts the station daemon so readiness reflects the new
configuration. It does not rerun host setup or change SSH and XRDP
configuration. The new application set takes effect the next time the
`labuser` Tiny Desk session starts. `status-json` reports the application
unavailable until every configured executable exists and is executable. For
one application, continue using `application.command` and `application.args`
as before.

For one application, `close_coordinates` can be set in `[application]`:

```toml
[application]
command = "/opt/lab/apps/instrument-panel"
args = []
close_coordinates = [394, 395]
```

Coordinates are relative to the top-left of the app window. To capture them,
open the app at the same Tiny Desk size and layout used in normal operation,
open a terminal in that RDP session, and identify the app's window ID from
`wmctrl -lpG`. Then note the app window origin and start a short polling loop:

```sh
window_id=0x01200007 # replace with the app window ID from wmctrl
xdotool getwindowgeometry --shell "$window_id"
while :; do xdotool getmouselocation --shell | tr '\n' ' '; printf '\n'; sleep 0.2; done
```

Move the pointer over the intended in-app close/stop button and read the latest
pointer `X` and `Y`; press `Ctrl+C` to stop polling. Subtract the app window's
`X` and `Y` from the pointer's screen `X` and `Y` to get the two values for
`close_coordinates`. The numbers in the examples are placeholders. Configure
the setting only on the single app or, in a multi-app session, on the first
`[[application.apps]]` entry. Keep the app size, desktop scale and RDP
resolution consistent: the setting stores a position, and a changed layout can
make the same point land on a different control. This check cannot identify
which control is at that point. Keep the polling terminal visible but outside
the app button's area. If adding coordinates to an existing station, install
`xdotool` with the host's package manager before applying the app profile;
`app apply` does not install operating system packages.

Executable availability is a configuration check, not a test launch. In
particular, Chromium installed as a Snap has failed when its launcher tried to
create data in the protected, root-owned `labuser` home. Prefer a compatible
non-Snap browser for this setup and verify it in an actual RDP session.

An authorized provider may use the provider-managed RDP connection to start
Tiny Desk outside a reservation or demo; application launch itself does not
require a lease. Direct operator Prepare and Release, including `labstationctl`
and dispatcher v1, are serialized against the station lease journal and refuse
while a reservation or demo lease is active. Reservation-bound lifecycle
commands must carry their matching lease context. The Lab Manager operator
Release action follows the same no-active-lease rule. It is also refused while
any remote `labuser` session exists, even without a Station lease, because the
Station cannot prove that session is unreserved; the refusal runs no FMU
cleanup. Matching reservation Release closes managed Tiny Desk X11 sessions
for `labuser` in both profiles. Other desktop sessions stay signed in.
Release also restarts an installed FMU Executor to terminate its sessions and
clear temporary state. FMU cleanup failure makes Release fail. logind may report the seatless
`labuser` XRDP session as `Remote=no`; Lab Station still recognizes it as Tiny
Desk. Seat-bound sessions remain under the local-session safety policy. Both
paths use `labuser`, so disconnect provider maintenance sessions before a
reservation begins. Keep the direct Guacamole connection and RDP network path
restricted to trusted operators; the station does not enforce a lease at
application launch.

The local lease-expiry watchdog persists every Release attempt. A failure
before cleanup begins is retried with a fresh operation ID. If cleanup was
partial or its outcome was interrupted, the lease stays `recovery-required`
and blocks new reservations. `labstationd` starts a separate lease-bound
Release reconciliation with a new operation ID every 60 seconds until the
lease is cleared, either after expiry or sooner when a lease-bound Release
itself failed into `recovery-required`. A failed Prepare does not trigger
Release while the reservation is still active. Interrupted operations still
marked `processing` are treated as unknown only after their operation lock is
no longer held. The watchdog never replays the uncertain operation ID.
Scheduled Gateway end retries also use a fresh lease-bound Release ID and the
same local-session guard before FMU cleanup.

Before automatic Release or reconciliation, the agent requires a valid stored
lease identity, local mode off, a readable session inventory, and no protected
interactive user. Hybrid defers while any local user session is active; both
profiles defer for active remote accounts other than `labuser`. Dedicated may
continue past a local `labuser` session. Active `labuser` Tiny Desk sessions
are the intended cleanup target. Deferred recovery remains closed to new work
and is checked again after one minute. An invalid lease identity or unsupported
journal state remains blocked for operator repair.

Reservation preparation clears Tiny Desk work files and FMU temporary state
through bounded helper processes running as the account that owns each data
directory. The systemd service grants those helpers access to the managed
workspace paths inside its filesystem sandbox. If the prepare deadline expires
during cleanup, the operation returns `STATION_OPERATION_CANCELLED` and its
lease cannot become active. Incomplete FMU or workspace cleanup returns a hard
Prepare failure and leaves the lease `recovery-required`.

On systemd hosts, privileged control operations run through the separate
`decentralabs-labstation-helper.service`. Its Unix socket accepts requests only
from `labstationd` (or root); the helper still validates each operation and
session identity. This keeps the main daemon's privilege hardening in place.

When a Tiny Desk session is released, Lab Station first tries the configured
coordinate click for the single app or the first app in a multi-app session.
It does so only when exactly one top-level window belongs to that app process
group, that window is active, the coordinates are within its bounds, and the
window under the pointer at that point belongs to the same app process group.
In a multi-app session, switching to another app skips the coordinate click.
The click stage uses at most one quarter of the shared close deadline (up to
2.5 seconds with the default timeout). If `xdotool` is missing or these checks
fail, the click is skipped.

Lab Station then requests a normal X11 window close for matching app windows
through Openbox; requests for all app windows are sent concurrently. Apps that
remain open receive `SIGTERM` concurrently, followed by `SIGKILL` at the end of
the shared deadline. `close_timeout_seconds` sets that deadline, capped at 10
seconds. Existing configuration values above 10 remain accepted but are capped
at runtime. The `wmctrl` package is required for X11 window-close requests; if
it is missing or an app window cannot be matched to its process group, the
launcher falls back to process signals.
For a commanded Release, if the session's application supervisor cannot be
identified, the privileged helper revalidates the XRDP session and uses
logind's session termination as the final fallback. During the local
disconnect grace, that forced fallback is deferred so Gateway can retry it.
This behavior applies to managed XRDP/Xorg Tiny Desk sessions, not Wayland
desktops.

Closing the browser or Guacamole tunnel disconnects, but does not immediately
release, the XRDP session. During a reservation, the agent keeps Tiny Desk
available for 120 seconds. A reconnect within that window resumes the same
desktop and leaves its applications running. If it remains disconnected, the
agent requests the controlled Tiny Desk close, waits for the session to end,
and publishes `reservationDisconnectClose` with the reservation and lease
identity. If the first local attempt fails, Station keeps the disconnected
XRDP session and makes one retry 25 seconds after that attempt began (normally
about 145 seconds after disconnect). Ops Worker waits for a successful status
before running reservation end energy phases. If the retry also fails or the
status is still missing, Gateway can run the matching `release-session` after
180 seconds; that retry uses the same controlled Tiny Desk close and can
terminate the desktop if its orderly close still fails. If Station already
closed the desktop but failed to report it, Gateway rechecks the session and
its release remains safe to repeat.
Any XRDP disconnected-session timer is a host policy and can affect all XRDP
users. Setup preserves that policy. Upgrades from packages that applied a
Station-wide 240-second timer restore the original settings from the saved
`sesman.ini` backup.

This local 120-second grace does not clear a Gateway reservation lease, release
energy policies, or stop an FMU. Reservation end still follows the matching
Gateway `Release` or the lease-expiry reconciler. Without a matching lease or
Gateway proof that the exact session is unreserved, the daemon leaves a remote
`labuser` session open because it may belong to an active reservation whose
lease has not reached the Station. Gateway-authorized Prepare can hand off only
session IDs covered by its reservation check; otherwise an operator must confirm
no reservation is active before ending the OS session.

### Configure Guacamole for Linux XRDP

The isolated canary used Ubuntu 24.04.4 amd64, XRDP `0.9.24-4ubuntu0.1`,
xorgxrdp `1:0.9.19-1`, Xorg `2:21.1.12-1ubuntu1.9`, and Guacamole's
`guacamole/guacd:1.6.0` RDP client. It launched an X11 test app and reconnected
to the same XRDP display and session PID after disconnecting. Test the actual
browser-to-Gateway flow and the lab applications on your station before
accepting the deployment. Install current distribution security updates and
record the package versions you actually tested.

On the Ubuntu station, verify the host and package versions before connecting:

```sh
sudo labstationctl tiny-desk check
dpkg-query -W xrdp xorgxrdp xserver-xorg-core
sudo -u xrdp test -r /etc/xrdp/key.pem
```

On the Gateway, confirm the Guacamole web application and `guacd` versions.
The Gateway Compose deployment pins both at 1.6.0. Apply these settings to the
station's Guacamole RDP connection.

| Setting | Canary value |
|---|---|
| XRDP session type | Xorg |
| Security mode | Any |
| Disable Graphics Pipeline Extension | Enabled (`disable-gfx=true`) |
| Disable audio, copying and pasting | Enabled (`disable-audio=true`, `disable-copy=true`, `disable-paste=true`) |
| Drive, printing and microphone redirection | Disabled |
| Color depth and resize | 24-bit, resize method unset |
| Initial program | Blank |

The canary used **Ignore server certificate** on an isolated network with a
self-signed certificate. On the station's production connection, verify the
server certificate or configure its verified SHA-256 fingerprint under
**Fingerprints of trusted host certificates**. Keep the same Xorg session
type and color depth across reconnects. XRDP's default Xorg session policy
also permits a change in resolution. An administrator-defined policy can
require other attributes to match. See the
[Guacamole RDP parameter reference](https://guacamole.apache.org/doc/1.6.0/gug/configuring-guacamole.html).

The canary reproduced an RDP negotiation failure before Xorg with GFX enabled,
and with client audio and clipboard redirection enabled while server channels
were disabled. Apply the connection settings above first if you see
`xrdp_mcs_recv failed` before an Xorg session starts. Confirm a fresh start,
disconnect and reconnect within 120 seconds, and a matching reservation
Release. Record the display and session ID before and after reconnect and
verify that any separate operator desktop stays usable.

### Diagnose a black or grey Tiny Desk screen

XRDP selects the root-managed `startwm.sh` in the protected login home of
`labuser` using `EnableUserWindowManager=true` and
`UserWindowManager=startwm.sh` in `sesman.ini`. That script switches to the
private writable runtime home before running the managed `.xsession`. Tiny
Desk starts directly without the distribution's generic Xsession hooks or
desktop auto-detection. The runtime home contains `.ssh`, the XDG cache,
configuration, data and state directories, and the session log. The XRDP
Xorg and xauth shims redirect the log and Xauthority only for the managed UID.

Setup leaves the global `/etc/xrdp/startwm.sh` in place and saves private
backups of `xrdp.ini` and `sesman.ini` with the suffix
`.decentralabs-lab-station.bak` before editing them. If a previous manual
workaround modified the global startup script, review it against your
distribution's or site's configuration. Schedule setup for a maintenance
window if the host serves other XRDP users, because applying host-wide XRDP
configuration restarts the services.

Correlate the XRDP or Guacamole connection timestamp with the display number.

```sh
sudo journalctl --utc -u xrdp.service -u xrdp-sesman.service -o short-iso-precise --since '10 minutes ago'
sudo tail -n 100 /var/log/xrdp.log /var/log/xrdp-sesman.log
sudo -u labuser sh -c 'tail -n 100 /var/lib/decentralabs/lab-station/tiny-desk-home/.xsession-errors'
sudo -u labuser find /var/lib/decentralabs/lab-station/tiny-desk-home -maxdepth 1 -name '.xorgxrdp.*.log' -type f -print
```

- XRDP records negotiation, the Xorg start, display readiness and which
  startup script ran. If `session-start` is missing for the attempt, inspect
  those records and the Xorg log before looking at application startup.
- The session log records `session-start`, `openbox-start`,
  `window-manager-ready`, and `app-launch-start` with timestamps and the
  display. Each application records process start, first window managed by
  Openbox, and exit. Elapsed milliseconds accompany the launcher and
  application stages. A process can start seconds before it opens a window,
  and a window managed by Openbox can precede its first frame in Guacamole.
  If an application delegates its window to another process group,
  `application-window-unobserved` can appear after 45 seconds.
- The Station operational log records the disconnect watch, its cancellation
  on RDP traffic, controlled close attempts, and Release results. Use the
  logind session ID and XRDP display in `xrdp-sesman.log` to confirm that a
  client rejoined the existing session.

## Confirm Gateway trust and readiness

In Lab Manager, review the discovered SSH host fingerprint against the
out-of-band value and confirm it explicitly. Then run the Station verification
and wait for an authenticated Station Contract v3 identity and readiness result.
An SSH banner or an unverified discovery result does not establish station
identity.

### Restrict SSH and XRDP to Gateway traffic

From the local console, run `sudo labstationctl network check` to see the
sources proposed for the installed profile. When using the Gateway HTTPS
document, the check compares the address selected by local routing with the
address Gateway observed. Confirm a connection using the actual Gateway before
applying. If the reported addresses cannot be used, for example behind NAT,
pass `--ssh-source` and, on graphical Stations, `--rdp-source` with the private
IPv4 sources observed at the Station. Supply the same options to
`sudo labstationctl network apply`.

The apply operation restricts the Lab Gateway key for `labstation-ops`.
On graphical Stations with nftables installed it also adds a persistent
filter for the XRDP TCP port, allowing the selected source and loopback.
The host firewall must also permit that traffic. After applying, verify a
fresh SSH and RDP connection through Gateway before leaving the local console.
Use `sudo labstationctl network clear` from that console to remove these scopes.
If another firewall tool flushes the entire nftables ruleset, reapply the
Station rules after the reload.

On the host, inspect local status and the service without printing secrets:

```sh
sudo labstationctl status-json
sudo systemctl status decentralabs-labstation.service
sudo systemctl status decentralabs-labstation-helper.service
sudo journalctl -u decentralabs-labstation.service --since today
sudo journalctl -u decentralabs-labstation-helper.service --since today
```

On OpenRC, use `rc-service decentralabs-labstation status` and inspect
`/var/log/decentralabs/lab-station/labstation.log`. Station state is under
`/var/lib/decentralabs/lab-station`; logs are under
`/var/log/decentralabs/lab-station`. Never copy the root-only FMU token into a
terminal transcript, issue, heartbeat, or log.

For `fmu-only`, enroll the token through Gateway's authenticated station secret
operation, then check service health and capacity from the managed workflow. Do
not put the token in command-line arguments or queue files.

## Routine checks and recovery

Use `labstationctl status-json` to review platform, profile, capabilities, and
readiness. Local mode is time-limited:

```sh
sudo labstationctl local-mode status
sudo labstationctl local-mode set --ttl=28800
sudo labstationctl local-mode clear
```

A valid expiry or recognized legacy timestamp ends the flag on Hybrid. A
malformed or marker-only Hybrid flag remains active until `clear`; file
modification time is not used to infer when local use began. Dedicated reports
local mode as disabled and removes or ignores stale markers.

Enable local mode only on a `hybrid` station, with a successful session
inventory and no remote `labuser` session. The Station also rejects an active
persisted lease. Its v3 command does not query Gateway's authoritative
reservation projection, so enable local mode outside active reservation
windows. It marks exclusive on-site use and expires after eight hours by
default. `clear` remains available on any profile to remove a stale flag.
`Prepare` and `Release`
are supported only for `dedicated` and `hybrid` physical stations. Dedicated
warns every eligible local desktop session and any remote `labuser` session
Gateway has authorized for handoff, waits the configured grace period, then
hands the Station to the reservation without asking a user to accept or decline. If
`wall` cannot send the warning, Prepare leaves sessions open and fails safely.
Hybrid requires each eligible local desktop session to confirm its graphical
prompt. A remote `labuser` session follows that same flow only when Gateway
authoritatively confirms it has no existing reservation-access evidence. For
reservation-bound Prepare, the incoming reservation may be the sole active or
imminent reservation, provided it has no such evidence; another mapped-lab
reservation or unknown reservation state blocks handoff. The
90-second Gateway grace deadline (minimum 30
seconds) starts when the first prompt appears; time spent confirming counts
against it, and any remaining time allows voluntary sign-out. Setup installs
`zenity` for this prompt; with `--no-install-deps`, install `zenity` manually.
If a Hybrid prompt is declined, times out, or cannot be displayed while its
session remains active, Prepare fails before cleanup. A session that signs out
during its prompt is already released. Gateway passes the observed remote
`labuser` session IDs to Prepare; Linux rechecks the exact inventory before
prompting and before each termination. Set
`station.allow_local_session_eviction = false` to make Hybrid Prepare fail
safely without terminating a local session; Windows uses the equivalent
`AllowLocalSessionEviction=false` entry in `labstation/data/station-profile.ini`.
Hybrid `--no-guard` is an explicit administrative bypass. Dedicated always
shows its warning and observes the grace period, including when a silent or
bypass option is supplied. Matching reservation Release closes the
managed remote `labuser` Tiny Desk session and preserves other desktops in
both profiles. Release then
restarts an installed FMU Executor and clears temporary data. This service-wide
cleanup can interrupt local FMU work. Release is rejected while a reservation or demo lease is active
and is also blocked while any remote `labuser` session is present without a
lease, because that session may belong to a reservation whose lease is missing.
Prepare protects a remote `labuser` session when an associated reservation is
active or Gateway cannot verify reservation state. Administrative Prepare is
allowed to hand off the session only when no reservation is active or imminent
for any mapped lab. Reservation-bound Prepare can hand off a residual session
when its own reservation is the only active or imminent one and has no prior
access-session evidence. Administrative Release remains blocked by every remote
`labuser` session; it does not clear an unleased remote session.
Remote sessions under other account names are not currently included in
Prepare's handoff. Shared FMU Executor cleanup may affect their work, so do not
assume that concurrent remote-account use is isolated.

Before each physical reservation, Prepare clears Tiny Desk `tmp`, cache,
Downloads, `Documents/LabStationScratch`, the XDG trash and recent-file list.
It restarts an installed FMU Executor to close its sessions and clears its
temporary work directory. It preserves desktop/application configuration and
FMU models. Hybrid records each eligible session's affirmative acknowledgement
before eviction; a successful send alone is not treated as acknowledgement.
If a Hybrid session declines, does not respond, or has no usable graphical
prompt while it remains active, Prepare leaves it open and fails before cleanup
or lease activation. Dedicated does not request acknowledgement: it notifies
all eligible sessions, waits the grace period, then releases the sessions that
remain. A session that signs out during the warning/grace period is treated as
already released. New or changed session inventory fails safely before logoff.
Incomplete workspace or FMU cleanup is a failed Prepare (exit code 2) and
leaves the lease `recovery-required`. Admission stays closed through the
reservation window; after its expiry, the automatic Release reconciler attempts
to restore a clean state. Protected user activity defers reconciliation, which
is checked again after one minute. Operator repair is needed if the lease
identity or journal is invalid.
A local user who signs out during the grace interval is treated as already
released; new or changed sessions cause Prepare to refuse before terminating
any session.

Before changing energy or reboot state, inspect the report and make sure no
active user or FMU work would be interrupted:

```sh
sudo labstationctl energy audit
sudo labstationctl recovery reboot-if-needed
```

Gateway shutdown requests use `power shutdown --delay=0 --require-idle`. Windows
and Linux Stations follow the same guard: the Gateway checks the advertised
capability, local mode, and session inventory before dispatch; the Station
checks local mode and sessions before powering off. It cancels shutdown if
local mode is enabled, the inventory is unavailable, or a user session is
active at either check. When a command requests a nonzero delay, the Station
checks again when that delay ends.

If Gateway reports a host-key mismatch, stop remote actions and compare the
fingerprint through the trusted console before changing the pin. If the outcome
of a specific dispatcher operation ID is uncertain, query that ID's recorded
status and inspect the lease journal before deciding what to do; do not manually
resubmit the same work under a new ID. The local recovery reconciler deliberately
uses a fresh Release ID only after the lease is `recovery-required` and its
preconditions pass. Disconnect provider maintenance sessions before a
reservation begins.

For an agent rollback from the portable bundle, run `rollback.sh` as root. It
restores the previous agent binaries and restarts the station service. For a
package installation, use the approved package-manager rollback procedure and
verify the package version and service status afterwards. Do not remove station
state as part of routine rollback.

To uninstall a portable installation, run `uninstall.sh` as root. It preserves
configuration, accounts, FMU models, secrets, and operational evidence by
default. Use `--purge-data` only after an approved backup and explicit data
retention decision. If setup detects that an administrator changed a managed
SSH, xrdp, or Wake-on-LAN file, it preserves that file for manual reconciliation.

## Evidence to keep with a canary

Record the artifact version and hashes, OS image and architecture, supervisor,
profile, setup result, Station identity and capabilities, SSH fingerprint
confirmation, relevant service logs, and any recovery action. Keep credentials,
private keys, FMU tokens, and model data out of the evidence bundle. A canary
does not by itself establish distro-matrix, GUI, WoL, hardware,
release-signing, or upgrade/rollback readiness.
