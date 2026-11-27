# Linux release packaging

`build.sh` cross-compiles static Go payloads for Linux amd64 and arm64 and
creates one portable archive per architecture from the same FHS file layout.
It emits `SHA256SUMS` and a JSON manifest. When `MINISIGN_SECRET_KEY` points to
a protected key, it signs the checksums. Do not publish an unsigned archive as
a release.

`build-packages.sh` packages each portable payload as `.deb` and `.rpm` using
`fpm`, keeping binaries and defaults identical between archive and packages.
When the payload contains optional FMU demos, the packages include the staged
`/var/lib/decentralabs/fmu-executor/fmu-data` assets as well.
The package manager installs dependencies; `labstationctl setup` applies the
selected station profile after an operator supplies the Gateway public key.
For a station that should not install the optional bundled FMU Executor, pass
`--no-fmu-executor` to `install.sh`.

Set `FMU_EXECUTOR_SOURCE` to a clean Git checkout of the separately versioned
shared FMU Executor to include its source tree in the payload. The checkout must
match the version, commit, source tree digest, and runtime payload digest in
`internal/agent/fmu_executor_source_lock.json`. This is the same generated
`SOURCE.lock.json` published by the FMU Executor release and pinned by Windows
Lab Station and Lab Gateway. The portable release manifest records the source
identity and both content digests. Setup verifies the release lock and every
runtime file before installation. This is a build-time input; a station never
downloads executable source during setup. When omitted, FMU remains an optional
capability and can be installed separately.
Update this lock and the Windows station's
`fmu-executor/SOURCE.lock.json` from the same reviewed FMU Executor release.

The pinned runtime understands FMI-LS-REF companion declarations. It prefers
the declared webapp ZIP (or a same-stem `.webapp.zip`), then the declared GLB,
then a same-stem `.glb`. Keep the Linux and Windows pins on the same reviewed
Executor commit so Gateway receives consistent companion discovery
from either Station platform.

The pinned checkout provides `examples/smart-warehouse-cell`. The packager
verifies its Linux x64 FMU and standalone GLB against the asset lock, then
checks that the GLB embedded in the FMU and included in the app ZIP matches the
standalone file. The amd64 bundle installs the FMU and companions in
`/var/lib/decentralabs/fmu-executor/fmu-data`; Lab Manager can import either
visual asset through the authenticated
`GET /internal/fmu/companion-asset?assetType=...` endpoint. The arm64 bundle
deliberately omits this x86_64-only demo model; providers can still provision
their own arm64-compatible FMUs there.

The same pinned checkout provides six reference FMUs in
`examples/reference-fmus`. Linux amd64 releases include all six archives and
their BSD license. Linux arm64 releases include the three FMI 3 archives that
contain native aarch64 binaries (`Stair`, `StateSpace`, and `VanDerPol`). The
packager validates each archive's binary for the target architecture before
staging it in `/var/lib/decentralabs/fmu-executor/fmu-data`; the remaining
reference models are available in the FMU-Executor repository for x86_64
Stations.

## Preparing a GitHub release

`release.sh` prepares signed portable archives, `.deb` and `.rpm` packages for
amd64 and arm64, per-architecture manifests, and an aggregate `SHA256SUMS`
file. It requires a matching `vX.Y.Z` tag, release notes in `CHANGELOG.md`,
and a clean checkout of the pinned FMU Executor source. The script refuses to
build unsigned release artifacts or reuse a non-empty output directory. Its
checks verify package metadata, archive signatures, checksums, and the
public/private signing-key pair.

The GitHub release workflow publishes only valid version tags already contained
in `main`. A manual run defaults to a dry run: with no tag supplied it builds
the current revision, signs and verifies the assets, and skips publication.
Manual publication requires an existing version tag and `dry_run` set to
`false`. Published releases remain prereleases because the supported Linux
distro, desktop, and hardware matrix has not yet been certified.

Create a dedicated, unencrypted CI key pair on a trusted offline machine:

```sh
minisign -G -W -s minisign.key -p minisign.pub
base64 -w0 minisign.key
base64 -w0 minisign.pub
```

In the GitHub repository, create a `MiniSign` environment and add the first
base64 value as the `MINISIGN_SECRET_KEY_BASE64` environment secret and the
second as the `MINISIGN_PUBLIC_KEY_BASE64` environment variable. Restrict the
environment to trusted maintainers and require review before deployment. Do
not commit either key file. Keep the private key in an approved secret store,
and distribute the public key fingerprint through a trusted channel separate
from the GitHub release; a public key attached to a release does not establish
its own authenticity.

Verify a downloaded release using the public key whose fingerprint you have
already trusted:

```sh
minisign -Vm SHA256SUMS -p minisign.pub
sha256sum -c SHA256SUMS
```

The aggregate checksum list covers the archives, package files, manifests,
per-archive checksum lists and signatures, and `minisign.pub`.

The portable `install.sh` installer creates a `.previous` copy of replaced
agent binaries. `rollback.sh` restores that copy. `uninstall.sh` stops the
station services, restores the xrdp configuration backup when present, and
removes the managed Tiny Desk launcher and Openbox policy only when they still
match the installed versions. It preserves station configuration, user
accounts, FMU models, secrets, and operational evidence. `--purge-data` removes
only station state and secrets.
