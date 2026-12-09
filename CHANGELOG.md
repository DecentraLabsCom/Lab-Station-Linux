# Changelog

## [Unreleased]

## [0.9.1] - 2026-12-09

### Fixed

- Start Tiny Desk through a protected per-user XRDP launcher that prepares a
  writable home for labuser before launching the managed session.
- Limit desktop cleanup at reservation Release to managed Tiny Desk sessions,
  preserving other desktops and the host's XRDP disconnect policy.

### Added

- Add `labstationctl tiny-desk check` and stage timings for Openbox, application
  launch and first windows. Document the Guacamole and XRDP canary recipe.

## [0.9.0] - 2026-12-02

### Added
- Configure USB and private IP camera relays through the Station camera CLI,
  including on-demand publishing, source-secret handling, and Gateway export.

### Changed
- Enforce at least 80% combined Go coverage in CI, including the privileged
  setup integration suite.

## [0.8.1] - 2026-11-21

### Fixed
- Dedicated release logs off active local non-LABUSER seat sessions for both
  reservation-bound and administrative Release while preserving local LABUSER.

## [0.8.0] - 2026-11-20

### Changed
- Make reservation disconnect cleanup match Windows: one local Tiny Desk
  close retry 25 seconds after the first attempt, while keeping XRDP available
  for Gateway's 180-second `release-session` fallback if both attempts fail.

## [0.7.0] - 2026-11-19

### Added
- Keep a reservation's XRDP Tiny Desk session available for a 120-second
  reconnect window; after expiry, close managed applications and the desktop
  session in order, then report completion with the reservation and lease
  identity to Ops Worker.
- Keep disconnected XRDP sessions available for 240 seconds, allowing the
  Gateway's 180-second `release-session` retry to request orderly Tiny Desk
  cleanup before the operating-system fallback.

## [0.6.0] - 2026-11-17

### Changed
- Apply profile-specific Prepare handoffs: Hybrid requires confirmation for
  eligible local and Gateway-authorized remote `labuser` sessions; Dedicated
  warns, waits through the grace period, and hands off without confirmation.
- Authorize residual remote `labuser` handoffs from Gateway reservation
  evidence and exact OS session IDs; protect active reservation leases from
  unrelated actions.

### Fixed
- Reconcile `recovery-required` leases with fresh lease-bound Release attempts,
  preserve protected interactive sessions, and keep admission closed until
  cleanup succeeds.
- Keep remote `labuser` sessions protected when their reservation association
  cannot be established; a missing Station lease alone does not authorize
  disconnect-driven cleanup.

## [0.5.0] - 2026-11-15

### Changed
- Require affirmative confirmation in a per-session Linux desktop dialog
  before hybrid Prepare evicts a local session; install `zenity` for physical
  profiles and fail before cleanup when acknowledgement is unavailable while
  the session remains active.
- Release restarts an installed FMU Executor to terminate its sessions and
  clear temporary data, matching Windows; cleanup failure leaves the release
  incomplete and prevents a requested reboot.
- Persist lease-expiry Release attempts and retry only known pre-effect failures;
  partial cleanup failures and interrupted operations require reconciliation,
  matching Windows.

## [0.4.6] - 2026-11-14

### Fixed
- Generate the privileged helper's systemd runtime directory from the shared
  socket path so the helper starts and the unreserved Tiny Desk watchdog can
  release disconnected sessions under `NoNewPrivileges`.

## [0.4.5] - 2026-11-14

### Fixed
- Route privileged station operations through a root-owned helper socket with
  peer credential checks so systemd's `NoNewPrivileges` hardening does not
  prevent watchdog cleanup.
- Release unreserved Tiny Desk sessions after 10 seconds without an RDP client.

## [0.4.4] - 2026-11-14

### Added
- Automatically release an unreserved Tiny Desk session after its RDP client
  has remained disconnected for one minute.

### Fixed
- Preserve Tiny Desk sessions while a reservation/demo lease is active, cancel
  automatic cleanup when an RDP client reconnects, and fail closed when the
  station cannot determine the RDP connection state.

## [0.4.3] - 2026-11-14

### Fixed
- Release Tiny Desk sessions when logind reports a seatless `labuser` X11
  session as `Remote=no`, while preserving the local-seat termination guard.

## [0.4.2] - 2026-11-14

### Added
- Support configured application close coordinates for Linux single-app and
  workspace sessions, followed by graceful window-close and process fallbacks.

### Fixed
- Run Tiny Desk and FMU temporary-data cleanup as the owning service account,
  avoiding privileged symlink races.
- Keep cancelled or expired session preparation from activating a reservation
  lease.
- Preserve `TMPDIR` for launched applications and allow the systemd service to
  clean Tiny Desk and already-installed FMU data during upgrades.
- Include optional FMU demo data in Debian and RPM packages.

## [0.4.1] - 2026-11-14

### Fixed
- Read heartbeat and status artifacts from the live agent state so SSH
  dispatchers report readiness correctly when the daemon runs with systemd
  privilege hardening.

### Changed
- Allow portable installation to skip the optional bundled FMU Executor with
  `--no-fmu-executor`.

## [0.4.0] - 2026-11-13

### Fixed
- Correct the pinned FMU Executor runtime and Smart Warehouse app digests so release bundles validate against the pinned source.

### Added
- Include the Linux x64 Smart Warehouse FMU, companion GLB and Three.js app in
  amd64 Station releases, pinned to the canonical FMU Executor assets.
- Expose companion GLB assets to the authenticated Gateway through the shared
  FMU Executor service.

### Changed
- Keep the arm64 Station packages free of the x86_64-only demo model.

## [0.3.0] - 2026-10-09

### Added
- Bundle FMU Executor 0.2.1 with reservation-scoped batch jobs, cancellation,
  persistent result history, and bounded retention.

### Changed
- Pin the shared FMU Executor 0.2.1 source, commit, and runtime payload.

## [0.2.0] - 2026-10-09

### Fixed
- Validate Linux account and owner IDs before integer conversion and `chown`, including bounds for signed system-call arguments.

### Changed
- Upload Debian `.deb` packages for amd64 and arm64 alongside the signed portable bundles and RPM packages.
- Update the embedded shared FMU Executor source and runtime payload to version 0.1.1.

## [0.1.0] - 2026-10-09

Initial preview release of the native Linux Lab Station agent.

- Publishes signed portable bundles and `.deb`/`.rpm` packages for Linux amd64 and arm64.
- Includes the pinned FMU Executor source and runtime payload in each release bundle.
- Provides SHA-256 checksums, Minisign signatures, and per-architecture manifests.
- Linux distro, desktop, and hardware support remains unverified; review the support boundary in the README before deployment.
