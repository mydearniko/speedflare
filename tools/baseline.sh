#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d "${TMPDIR:-/tmp}/speedflare-baseline.XXXXXXXX")"
trap 'rm -rf -- "$tmp"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

git -C "$root" archive c01134b -- go.mod go.sum internal cmd | tar -x -C "$tmp"

cp "$root/internal/app/receiver_lab_test.go" "$tmp/internal/app/receiver_lab_test.go"
cp "$root/internal/app/lab_cases_test.go" "$tmp/internal/app/lab_cases_test.go"
cp "$root/internal/app/testdata/baseline.go" "$tmp/internal/app/lab_adapter_test.go"
cp "$root/internal/app/testdata/bench.go" "$tmp/internal/app/bench_test.go"

cd "$tmp"
if [[ -n "${SPEEDFLARE_BASE_BIN:-}" ]]; then
	if [[ "$SPEEDFLARE_BASE_BIN" != /* || -e "$SPEEDFLARE_BASE_BIN" || -L "$SPEEDFLARE_BASE_BIN" ]]; then
		echo "SPEEDFLARE_BASE_BIN must be an absolute non-existing path: $SPEEDFLARE_BASE_BIN" >&2
		exit 2
	fi
	go test -tags measurement -c -o "$SPEEDFLARE_BASE_BIN" ./internal/app
else
	go test -tags measurement -run '^TestReceiverLab$' -v -parallel 5 "$@" ./internal/app
fi
