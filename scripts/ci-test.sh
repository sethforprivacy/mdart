#!/bin/sh
# Run go vet, the full test suite, and enforce the coverage floor. CI and
# developers run the same script so a local pass matches the PR checks.
set -eu

COVERAGE_PROFILE="${COVERAGE_PROFILE:-}"
if [ -z "$COVERAGE_PROFILE" ]; then
  COVERAGE_PROFILE="$(mktemp)"
  trap 'rm -f "$COVERAGE_PROFILE"' EXIT
fi
MIN_COVERAGE="${MIN_COVERAGE:-80}"

export CGO_ENABLED=0
go vet ./...
go test -count=1 -covermode=atomic -coverpkg=./... -coverprofile="$COVERAGE_PROFILE" ./...
report=$(go tool cover -func="$COVERAGE_PROFILE")
printf '%s\n' "$report"

total=$(printf '%s\n' "$report" | awk '/^total:/ { gsub(/%/, "", $3); print $3 }')
echo "Total coverage: ${total}% (minimum ${MIN_COVERAGE}%)"
awk -v total="$total" -v min="$MIN_COVERAGE" 'BEGIN { if (total < min) { print "Coverage below " min "% threshold"; exit 1 } }'
