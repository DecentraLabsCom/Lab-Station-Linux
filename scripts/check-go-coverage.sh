#!/bin/sh
set -eu

unit_profile=$(mktemp "${TMPDIR:-/tmp}/labstation-go-unit-coverage.XXXXXX")
setup_profile=$(mktemp "${TMPDIR:-/tmp}/labstation-go-setup-coverage.XXXXXX")
combined_profile=$(mktemp "${TMPDIR:-/tmp}/labstation-go-combined-coverage.XXXXXX")
trap 'rm -f "$unit_profile" "$setup_profile" "$combined_profile"' EXIT HUP INT TERM

if [ ! -f /.dockerenv ] || [ "$(id -u)" -ne 0 ]; then
    echo "the 80% Go coverage gate must run as root in a disposable Docker container" >&2
    exit 2
fi
if ! command -v sudo >/dev/null 2>&1; then
    echo "install sudo in the disposable Go container before running the coverage gate" >&2
    exit 2
fi

python3 scripts/test_merge_go_coverage.py -q
go test -race -coverprofile="$unit_profile" ./...

# Privileged setup paths run inside this disposable root container. Merge
# their profile with the regular unit suite so coverage counts each Go block
# once when either test run reached it.
LABSTATION_SETUP_COVERAGE_PROFILE="$setup_profile" \
    sh packaging/test-setup.sh
python3 scripts/merge_go_coverage.py "$combined_profile" "$unit_profile" "$setup_profile"

coverage_report=$(go tool cover -func="$combined_profile")
printf '%s\n' "$coverage_report" | tail -n 1

total_coverage=$(printf '%s\n' "$coverage_report" | awk '$1 == "total:" { gsub("%", "", $3); print $3 }')
minimum=80.0
if [ -z "$total_coverage" ] || ! awk -v coverage="$total_coverage" -v minimum="$minimum" 'BEGIN { exit !(coverage >= minimum) }'; then
    echo "Go coverage is below the ${minimum}% repository gate: ${total_coverage:-unavailable}%" >&2
    exit 1
fi
