#!/bin/sh
# Run go vet, the full test suite, and enforce the coverage floor. CI and
# developers run the same script so a local pass matches the PR checks.
set -eu

COVERAGE_PROFILE="${COVERAGE_PROFILE:-/tmp/mdart-coverage.out}"
MIN_COVERAGE="${MIN_COVERAGE:-80}"

export CGO_ENABLED=0
go vet ./...
go test -count=1 -covermode=atomic -coverpkg=./... -coverprofile="$COVERAGE_PROFILE" ./...
go tool cover -func="$COVERAGE_PROFILE"

total=$(go tool cover -func="$COVERAGE_PROFILE" | awk '/^total:/ { gsub(/%/, "", $3); print $3 }')
echo "Total coverage: ${total}% (minimum ${MIN_COVERAGE}%)"
awk -v total="$total" -v min="$MIN_COVERAGE" 'BEGIN { if (total < min) { print "Coverage below " min "% threshold"; exit 1 } }'
