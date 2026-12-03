#!/usr/bin/env bash
# guard-b-diff-gate-selftest.sh — prove guard-b-diff-gate.sh actually fires.
#
# This repo, not vendored — see scripts/guard-b-diff-gate.sh's own header.
#
# Mirrors scripts/guard-b-lint-selftest.sh's own reasoning: a gate nobody has
# watched fail is not evidence of anything. This builds a throwaway git repo,
# proves the gate goes RED when a rev-range adds a file containing a developer
# absolute path, proves it goes GREEN once that path is removed, and proves a
# PRE-EXISTING violation in a file the range does NOT touch is correctly left
# alone — the whole point of scoping to the diff instead of the tracked tree.
#
# Usage: scripts/guard-b-diff-gate-selftest.sh
# Exit 0 = every case behaved as specified; exit 1 otherwise.

set -eo pipefail

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
GATE="$REPO_ROOT/scripts/guard-b-diff-gate.sh"

# Isolate every git command this self-test runs from the invoking user's real
# global/system git config (signing, tag annotation, hooks, etc.) — the
# throwaway repos below must behave identically in CI and on a developer
# machine with an opinionated ~/.gitconfig.
export GIT_CONFIG_GLOBAL=/dev/null
export GIT_CONFIG_SYSTEM=/dev/null
export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.invalid
export GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.invalid

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

PASS=0
FAIL=0

fail() {
  echo "diff-gate self-test FAIL: $1" >&2
  FAIL=$((FAIL + 1))
}

# text_has <text> <grep-args>... — whether <text> matches. The text reaches
# grep on a here-string, never through a pipe. Under `set -o pipefail`,
# `printf "$out" | grep -q` reports a match as a miss when grep exits at its
# first match while printf still has lines to write: the writer dies of
# SIGPIPE (status 141) and the pipeline fails although grep succeeded. That
# is a timing race, and a loaded machine loses it. Same helper and the same
# two cases as scripts/guard-b-lint-selftest.sh.
text_has() {
  local text="$1"
  shift
  grep -q "$@" <<<"$text"
}

# A literal developer-absolute-path shape ("/Us[e]rs/<name>/") must not
# appear in this file's own source, or guard-b would flag this selftest the
# same way it flags the fixtures it builds below — see guard-b-lint.sh's own
# header for why a single bracketed letter defeats the match without
# changing what the pattern matches at scan time. Assembled at runtime here
# too, same convention guard-b-lint-selftest.sh uses for its own
# banned-literal fragments.
UD='U'
DEVPATH="/${UD}sers/someone/Developer/org/repo/notes.txt"

# init_repo — a fresh throwaway git repo the gate can run rev-ranges against.
init_repo() {
  local d="$1"
  mkdir -p "$d"
  (cd "$d" && git init -q .) >/dev/null 2>&1
}

commit_all() {
  local d="$1" msg="$2"
  (cd "$d" && git add -A && git commit -q -m "$msg") >/dev/null 2>&1
}

# ---- Case 1: a rev-range that ADDS a dev-abs-path file must FAIL -----------
check_red() {
  local d="$TMP/red-repo" out rc
  init_repo "$d"
  echo "clean base content" > "$d/base.txt"
  commit_all "$d" "base"
  (cd "$d" && git tag base)

  printf 'cloned from %s\n' "$DEVPATH" > "$d/leaked-cache-blob.txt"
  commit_all "$d" "add cache blob"

  set +e
  out="$(cd "$d" && "$GATE" DEV_ABS_PATH base..HEAD 2>&1)"
  rc=$?
  set -e

  echo "--- RED case: literal output ---"
  printf '%s\n' "$out"
  echo "--- exit code: $rc ---"

  if [[ $rc -ne 1 ]]; then
    fail "adding a dev-abs-path file did not fail the gate (rc=$rc)"
    return
  fi
  if ! text_has "$out" '\[rule: DEV_ABS_PATH '; then
    fail "gate failed, but not on DEV_ABS_PATH"
    return
  fi
  PASS=$((PASS + 1))
}
check_red

# ---- Case 2: removing the dev-abs-path content must PASS -------------------
check_green() {
  local d="$TMP/green-repo" out rc
  init_repo "$d"
  echo "clean base content" > "$d/base.txt"
  commit_all "$d" "base"
  (cd "$d" && git tag base)

  printf 'cloned from %s\n' "$DEVPATH" > "$d/leaked-cache-blob.txt"
  commit_all "$d" "add cache blob"

  # Remove the leaked path from the very file the previous commit added.
  echo "no developer paths here" > "$d/leaked-cache-blob.txt"
  commit_all "$d" "scrub the leaked path"

  set +e
  out="$(cd "$d" && "$GATE" DEV_ABS_PATH base..HEAD 2>&1)"
  rc=$?
  set -e

  echo "--- GREEN case: literal output ---"
  printf '%s\n' "$out"
  echo "--- exit code: $rc ---"

  if [[ $rc -ne 0 ]]; then
    fail "scrubbing the dev-abs-path content did not pass the gate (rc=$rc)"
    return
  fi
  PASS=$((PASS + 1))
}
check_green

# ---- Case 3: a pre-existing violation OUTSIDE the diff must not fire -------
# This is the whole point of diff-scoping rather than flipping --all: a path
# nobody touches in this range cannot newly regress the gate.
check_preexisting_untouched_is_clean() {
  local d="$TMP/preexisting-repo" out rc
  init_repo "$d"
  printf 'legacy fixture: %s\n' "$DEVPATH" > "$d/legacy-fixture.txt"
  echo "clean base content" > "$d/base.txt"
  commit_all "$d" "base (already carries a pre-existing dev-abs-path fixture)"
  (cd "$d" && git tag base)

  # This range only touches base.txt — legacy-fixture.txt is untouched.
  echo "an unrelated, harmless change" >> "$d/base.txt"
  commit_all "$d" "unrelated change"

  set +e
  out="$(cd "$d" && "$GATE" DEV_ABS_PATH base..HEAD 2>&1)"
  rc=$?
  set -e

  echo "--- pre-existing/untouched case: literal output ---"
  printf '%s\n' "$out"
  echo "--- exit code: $rc ---"

  if [[ $rc -ne 0 ]]; then
    fail "a pre-existing violation in an UNTOUCHED file failed the gate (rc=$rc)"
    return
  fi
  PASS=$((PASS + 1))
}
check_preexisting_untouched_is_clean

# ---- Case 4: touching the SAME pre-existing violation must fire ------------
# Modifying a file that already carries the violation brings it into scope,
# same as guard-b-lint.sh --staged scanning whole staged files today.
check_touching_preexisting_fires() {
  local d="$TMP/touch-repo" out rc
  init_repo "$d"
  printf 'legacy fixture: %s\nsecond line\n' "$DEVPATH" > "$d/legacy-fixture.txt"
  commit_all "$d" "base (already carries a pre-existing dev-abs-path fixture)"
  (cd "$d" && git tag base)

  printf 'legacy fixture: %s\nsecond line, edited\n' "$DEVPATH" > "$d/legacy-fixture.txt"
  commit_all "$d" "touch the file that already carries the violation"

  set +e
  out="$(cd "$d" && "$GATE" DEV_ABS_PATH base..HEAD 2>&1)"
  rc=$?
  set -e

  echo "--- touched-pre-existing case: literal output ---"
  printf '%s\n' "$out"
  echo "--- exit code: $rc ---"

  if [[ $rc -ne 1 ]]; then
    fail "modifying a file that already carries the violation did not fail the gate (rc=$rc)"
    return
  fi
  PASS=$((PASS + 1))
}
check_touching_preexisting_fires

# ---- Case 5: an UNRESOLVABLE range must FAIL CLOSED, never report clean ----
# A range git cannot evaluate (unfetched base ref, a typo, any other git-diff
# error) must not look identical to "this range legitimately touches
# nothing" — that would be the exact silent-green failure this gate exists
# to eliminate. Exit code must be non-zero and distinct from the RED case's
# rule-violation exit (1), so a caller can tell "the rule fired" apart from
# "the range could not be read" if it ever needs to.
check_unresolvable_range_fails_closed() {
  local d="$TMP/unresolvable-repo" out rc
  init_repo "$d"
  echo "clean base content" > "$d/base.txt"
  commit_all "$d" "base"

  set +e
  out="$(cd "$d" && "$GATE" DEV_ABS_PATH "no-such-ref-anywhere...HEAD" 2>&1)"
  rc=$?
  set -e

  echo "--- unresolvable-range case: literal output ---"
  printf '%s
' "$out"
  echo "--- exit code: $rc ---"

  if [[ $rc -eq 0 ]]; then
    fail "an unresolvable rev-range reported a clean scan (rc=0) instead of failing closed"
    return
  fi
  if [[ $rc -eq 1 ]]; then
    fail "an unresolvable rev-range exited 1 — indistinguishable from a real rule violation"
    return
  fi
  if ! text_has "$out" 'could not evaluate rev-range'; then
    fail "gate failed closed but did not explain why (no 'could not evaluate rev-range' message)"
    return
  fi
  if ! text_has "$out" -i 'bad revision\|unknown revision'; then
    fail "git's own error was not visible in the gate's output"
    return
  fi
  PASS=$((PASS + 1))
}
check_unresolvable_range_fails_closed

# ---- A match must survive an output larger than a pipe buffer ----------------
# The first line matches and the rest is larger than any pipe buffer, so a
# reader that stops at its first match leaves the writer mid-write. Piped
# into `grep -q` under pipefail this fails every time; text_has must not.
check_match_survives_large_output() {
  local big
  big="$(printf 'needle-on-line-one\n'; head -c 1048576 /dev/zero | tr '\0' 'x')"
  if ! text_has "$big" 'needle-on-line-one'; then
    fail "a match on the first line of a large output was reported as a miss"
    return
  fi
  PASS=$((PASS + 1))
}
check_match_survives_large_output

# ---- No check in this file matches through a pipe ---------------------------
# The case above proves text_has is safe; this proves every check uses it. The
# pattern is written so that this function's own lines do not match it.
check_no_match_through_a_pipe() {
  local pat hits
  pat='[|][[:space:]]*grep[[:space:]]+-[a-zA-Z]*q'
  hits="$(grep -n -E "$pat" "${BASH_SOURCE[0]}" | grep -v -E '^[0-9]+:[[:space:]]*#' || true)"
  if [[ -n "$hits" ]]; then
    fail "a check pipes into an early-exit grep under pipefail; use text_has"
    printf '%s\n' "$hits" | sed 's/^/    /' >&2
    return
  fi
  PASS=$((PASS + 1))
}
check_no_match_through_a_pipe

# ---- Report -----------------------------------------------------------------
echo ""
if [[ $FAIL -eq 0 ]]; then
  echo "guard-b-diff-gate self-test: OK — $PASS/7 checks behaved as specified."
  exit 0
fi
echo "guard-b-diff-gate self-test: FAILED — $FAIL failing, $PASS passing (of 7)." >&2
exit 1
