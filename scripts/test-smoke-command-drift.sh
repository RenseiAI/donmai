#!/usr/bin/env bash
# Contract tests for scripts/check-smoke-command-drift.sh, run by
# scripts/test-release-workflows.sh.
set -euo pipefail

root_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
check="${root_dir}/scripts/check-smoke-command-drift.sh"
self="${root_dir}/.github/workflows/merge-queue-smokes.yml"
release="${root_dir}/.github/workflows/release.yml"
temp_dir=$(mktemp -d)
trap 'rm -rf "${temp_dir}"' EXIT

fail() {
  printf 'FAIL: %s\n' "$1" >&2
  exit 1
}

expect() {
  local want=$1 name=$2 needle=$3
  shift 3
  local out rc=0
  out=$(bash "$check" "$@" 2>&1) || rc=$?
  if [[ "$want" == pass && "$rc" -ne 0 ]]; then
    fail "${name}: want pass, got rc=${rc}: ${out}"
  fi
  if [[ "$want" == fail && "$rc" -eq 0 ]]; then
    fail "${name}: want fail, got pass: ${out}"
  fi
  if [[ "$out" != *"$needle"* ]]; then
    fail "${name}: output lacks '${needle}': ${out}"
  fi
}

# The repository's own files agree.
expect pass repo-files 'matches the release gate' "$self" "$release"

# A match followed by far more than a pipe buffer still matches. A check that
# pipes into an early-exiting reader under pipefail reports this as a miss.
padded="${temp_dir}/release-padded.yml"
cp "$release" "$padded"
awk 'BEGIN { for (i = 0; i < 4000; i++) printf "# padding line %04d .......................................\n", i }' >>"$padded"
[[ $(wc -c <"$padded") -gt 200000 ]] || fail 'padding is smaller than 200 KB'
expect pass padded-release 'matches the release gate' "$self" "$padded"

# The release command changed.
changed="${temp_dir}/release-changed.yml"
sed 's|GOWORK=off go test -race -v ./... -timeout 20m|GOWORK=off go test -race -v ./... -timeout 25m|' "$release" >"$changed"
cmp -s "$release" "$changed" && fail 'changed-command fixture did not change release.yml'
expect fail changed-command 'is not in' "$self" "$changed"

# Two command lines in the smoke workflow.
two="${temp_dir}/smokes-two.yml"
cp "$self" "$two"
printf '          GOWORK=off go test ./...\n' >>"$two"
expect fail two-lines 'found 2' "$two" "$release"

# No command line in the smoke workflow.
none="${temp_dir}/smokes-none.yml"
sed 's|^\([[:space:]]*\)GOWORK=off go test |\1go test |' "$self" >"$none"
expect fail no-line 'found 0' "$none" "$release"

printf 'smoke command drift tests: PASS (5 cases)\n'
