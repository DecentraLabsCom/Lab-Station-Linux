#!/bin/sh
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
TEMP_DIR=$(mktemp -d)
trap 'rm -rf "$TEMP_DIR"' EXIT INT TERM
OUTPUT_DIR="$TEMP_DIR/dist"
export OUTPUT_DIR
VALID_FMU_SOURCE=${FMU_EXECUTOR_SOURCE:-}
if [ -n "$VALID_FMU_SOURCE" ]; then
    FMU_EXECUTOR_SOURCE="$VALID_FMU_SOURCE" sh "$ROOT/packaging/build.sh"
else
    unset FMU_EXECUTOR_SOURCE
    sh "$ROOT/packaging/build.sh"
fi

for arch in amd64 arm64; do
    version=$(cat "$ROOT/VERSION")
    archive="$OUTPUT_DIR/lab-station-linux-$version-linux-$arch.tar.gz"
    manifest="$OUTPUT_DIR/lab-station-linux-$version-linux-$arch.manifest.json"
    sums="$archive.SHA256SUMS"
    test -s "$archive"
    test -s "$manifest"
    test -s "$sums"
    (cd "$OUTPUT_DIR" && sha256sum -c "$(basename "$sums")")
    grep -F '"contractVersion":"3.0.0"' "$manifest" >/dev/null
    grep -F '"runtimeDownloads":false' "$manifest" >/dev/null
    if [ -n "$VALID_FMU_SOURCE" ]; then
        python3 - "$ROOT/internal/agent/fmu_executor_source_lock.json" "$manifest" "$archive" <<'PY'
import json
import sys
import tarfile
from pathlib import Path

source_lock = json.loads(Path(sys.argv[1]).read_text(encoding="utf-8"))
release_manifest = json.loads(Path(sys.argv[2]).read_text(encoding="utf-8"))
expected = {
    "fmuExecutorVersion": source_lock["version"],
    "fmuExecutorCommit": source_lock["commit"],
    "fmuExecutorSha256": source_lock["sourceTree"]["sha256"],
    "fmuExecutorRuntimeSha256": source_lock["runtimePayload"]["sha256"],
    "fmuExecutorContainerImageDigest": source_lock["containerImage"]["digest"],
    "fmuExecutorContainerImageReference": source_lock["containerImage"]["reference"],
}
for field, value in expected.items():
    if release_manifest.get(field) != value:
        raise SystemExit(f"release manifest {field} does not match the canonical source lock")

lock_member = "payload/usr/share/decentralabs/lab-station/fmu-executor-source/SOURCE.lock.json"
with tarfile.open(sys.argv[3], "r:gz") as archive:
    packaged_lock_entry = next(
        (member for member in archive.getmembers() if member.name.removeprefix("./") == lock_member),
        None,
    )
    if packaged_lock_entry is None:
        raise SystemExit("packaged FMU Executor source lock is missing")
    packaged_lock_stream = archive.extractfile(packaged_lock_entry)
    if packaged_lock_stream is None:
        raise SystemExit("packaged FMU Executor source lock could not be read")
    packaged_lock = json.load(packaged_lock_stream)
if packaged_lock != source_lock:
    raise SystemExit("packaged FMU Executor source lock does not match the canonical release lock")
PY
        tar -tzf "$archive" | grep -F 'payload/usr/share/decentralabs/lab-station/fmu-executor-source/SOURCE.lock.json' >/dev/null
        tar -tzf "$archive" | grep -F 'payload/usr/share/decentralabs/lab-station/fmu-executor-source/requirements.txt' >/dev/null
        tar -tzf "$archive" | grep -F 'payload/usr/share/decentralabs/lab-station/fmu-executor-source/app/main.py' >/dev/null
    else
        grep -F '"fmuExecutorVersion":null' "$manifest" >/dev/null
        grep -F '"fmuExecutorCommit":null' "$manifest" >/dev/null
        grep -F '"fmuExecutorSha256":null' "$manifest" >/dev/null
        grep -F '"fmuExecutorRuntimeSha256":null' "$manifest" >/dev/null
        grep -F '"fmuExecutorContainerImageDigest":null' "$manifest" >/dev/null
        grep -F '"fmuExecutorContainerImageReference":null' "$manifest" >/dev/null
    fi
    if [ "$arch" = amd64 ] && [ -n "$VALID_FMU_SOURCE" ]; then
        grep -F '"smartWarehouseDemo":true' "$manifest" >/dev/null
        for demo_file in SmartWarehouseCell.fmu SmartWarehouseCell.glb SmartWarehouseCell.webapp.zip SmartWarehouseCell.LICENSE.txt; do
            tar -tzf "$archive" | grep -F "payload/var/lib/decentralabs/fmu-executor/fmu-data/$demo_file" >/dev/null
        done
    else
        grep -F '"smartWarehouseDemo":false' "$manifest" >/dev/null
        if tar -tzf "$archive" | grep -F 'payload/var/lib/decentralabs/fmu-executor/fmu-data/SmartWarehouseCell.' >/dev/null; then
            echo "Unexpected Smart Warehouse assets in the $arch bundle without a compatible x86_64 FMU." >&2
            exit 1
        fi
    fi
    grep -F "\"arch\":\"$arch\"" "$manifest" >/dev/null
    grep -F '"signed":false' "$manifest" >/dev/null
    tar -tzf "$archive" | grep -F 'payload/usr/bin/labstationctl' >/dev/null
    tar -tzf "$archive" | grep -F 'payload/usr/lib/decentralabs/lab-station/labstation-helper-bin' >/dev/null
    tar -tzf "$archive" | grep -F './install.sh' >/dev/null
    tar -tzf "$archive" | grep -F './uninstall.sh' >/dev/null
    tar -tzf "$archive" | grep -F './rollback.sh' >/dev/null
done

INVALID_FMU_SOURCE="$TEMP_DIR/invalid-fmu-source"
mkdir -p "$INVALID_FMU_SOURCE/app"
printf "print('unverified source')\n" > "$INVALID_FMU_SOURCE/app/main.py"
printf '0.1.0\n' > "$INVALID_FMU_SOURCE/VERSION"
printf 'example-dependency==1.0\n' > "$INVALID_FMU_SOURCE/requirements.txt"
if FMU_EXECUTOR_SOURCE="$INVALID_FMU_SOURCE" OUTPUT_DIR="$OUTPUT_DIR" sh "$ROOT/packaging/build.sh" >/dev/null 2>&1; then
    echo 'Build accepted an FMU Executor source outside the pinned Git commit.' >&2
    exit 1
fi

echo 'Linux release bundles passed archive, manifest, and checksum smoke checks.'
