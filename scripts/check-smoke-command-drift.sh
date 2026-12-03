#!/usr/bin/env bash
# Fails when the merge-queue smoke workflow's test command is not the release
# gate's test command.
#
# Usage: check-smoke-command-drift.sh [smoke-workflow] [release-workflow]
#   defaults: .github/workflows/merge-queue-smokes.yml .github/workflows/release.yml
#
# The smoke workflow must hold exactly one line starting (after indentation)
# with `GOWORK=off go test `, and release.yml must hold the same line,
# ignoring indentation.
#
# No pipeline here has a reader that can stop early (`grep -q`, `head`): under
# pipefail the writer then fails on a closed pipe and a match reads as a miss.
# Every search reads a whole file.
set -euo pipefail

self=${1:-.github/workflows/merge-queue-smokes.yml}
release=${2:-.github/workflows/release.yml}
pattern='^[[:space:]]+GOWORK=off go test '

if [[ ! -f "$self" ]]; then
  echo "::error::${self} not found; update this check if the file was renamed."
  exit 1
fi
if [[ ! -f "$release" ]]; then
  echo "::error::${release} not found."
  exit 1
fi

count=$(grep -cE -- "$pattern" "$self" || true)
if [[ "$count" -ne 1 ]]; then
  echo "::error::expected exactly one smoke test command line in ${self}, found ${count}."
  exit 1
fi

line=$(grep -E -- "$pattern" "$self")
cmd=${line#"${line%%[![:space:]]*}"}

normalised=$(mktemp)
trap 'rm -f "$normalised"' EXIT
sed -E 's/^[[:space:]]+//' "$release" >"$normalised"

if ! grep -Fxq -- "$cmd" "$normalised"; then
  echo "::error::the smoke test command in ${self} is not in ${release}; change both together. Command: ${cmd}"
  exit 1
fi
echo "Smoke test command matches the release gate: ${cmd}"
