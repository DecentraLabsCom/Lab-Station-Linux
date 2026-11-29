#!/bin/sh
set -eu

coverage_file=$(mktemp "${TMPDIR:-/tmp}/labstation-go-coverage.XXXXXX")
trap 'rm -f "$coverage_file"' EXIT HUP INT TERM

go test -race -coverprofile="$coverage_file" ./...
coverage_report=$(go tool cover -func="$coverage_file")
printf '%s\n' "$coverage_report" | tail -n 1

total_coverage=$(printf '%s\n' "$coverage_report" | awk '$1 == "total:" { gsub("%", "", $3); print $3 }')
# Keep the gate just below the current 59.7% GitHub Actions baseline.
minimum=${LABSTATION_COVERAGE_MINIMUM:-59.0}
if [ -z "$total_coverage" ] || ! awk -v coverage="$total_coverage" -v minimum="$minimum" 'BEGIN { exit !(coverage >= minimum) }'; then
    echo "Go coverage is below the ${minimum}% repository gate: ${total_coverage:-unavailable}%" >&2
    exit 1
fi
