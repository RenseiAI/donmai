#!/bin/bash
# upgrade-acceptance.sh — the N → N+1 container upgrade driver.
#
# Runs INSIDE the booted acceptance container (systemd as PID 1) as the
# acceptance user. run-lane.sh dispatches it with `exec`; it is never passed
# to the container as arguments. It:
#
#   1. Checks the prerequisites the flow stands on: systemd is PID 1, the
#      acceptance user manager answers, and its cgroup v2 subtree is
#      delegated with the controllers a seat scope needs.
#   2. Builds daemon artifacts N (base revision) and N+1 (this revision), plus
#      the scripted fake harness (installed as ~/.local/bin/pi) and the
#      localhost stub orchestrator/receiver.
#   3. Verifies fresh-install seed and setup refusal on N+1, and verifies the
#      BASE_REV → HEAD binary upgrade when BASE_REV predates the headless
#      switch.
#   4. Installs N as a user service with sessionShim.enableHeadlessOwnership
#      enabled, dispatches one live headless seat on the fake harness held on
#      a trigger file, runs restart preflight, replaces the binary with N+1,
#      and restarts the unit through systemd.
#   5. Asserts the live headless seat survived: worker PID and start identity
#      unchanged, controller generation advanced by exactly one, and exactly
#      one terminal commit after touching the trigger file.
#   6. Reads the N+1 build's own selection rule (the record probe) and writes
#      the green record.
#
# Outcome — exit code and the record's verdict, never conflated:
#
#   0 green  live headless seat survived the N→N+1 upgrade and committed once.
#   1 red    a live-seat assertion failed (seat died, generation did not
#            advance, or terminal commit count was not 1).
#   2 infra  a prerequisite failed: boot, user manager, toolchain, build,
#            install, status, preflight, upgrade, or the probe.
#   3 stale  the N+1 selection-rule probe disagreed with the green posture.
#
# Environment:
#   ACCEPTANCE_BASE_REV   git revision for artifact N (default: HEAD~1)
#   ACCEPTANCE_RESULT_DIR where the record lands (default: ~/acceptance-results)
set -euo pipefail

export GOWORK=off
BASE_REV="${ACCEPTANCE_BASE_REV:-HEAD~1}"
RESULT_DIR="${ACCEPTANCE_RESULT_DIR:-${HOME}/acceptance-results}"
RECORD="${RESULT_DIR}/upgrade-acceptance.json"
# Deliberately off PATH and off ~/.local/bin: the upgrade must find the
# binary through the unit's own ExecStart, so a driver that guessed the path
# would replace nothing and fail upgrade_not_applied.
INSTALL_PATH="${HOME}/.local/opt/donmai-acceptance/donmai"
mkdir -p "${RESULT_DIR}" "$(dirname "${INSTALL_PATH}")" "${HOME}/.local/bin"

WORK="$(mktemp -d /tmp/upgrade-acceptance.XXXXXX)"
ORCH_PID=""
cleanup() {
  if [ -n "${ORCH_PID}" ]; then
    kill "${ORCH_PID}" >/dev/null 2>&1 || true
    wait "${ORCH_PID}" >/dev/null 2>&1 || true
  fi
  rm -rf "${WORK}"
}
trap cleanup EXIT

CHECKPOINTS='{}'
PROBE='null'
CASES='[]'

checkpoint() {
  CHECKPOINTS="$(jq -c --arg k "$1" --arg v "$2" '. + {($k): $v}' <<<"${CHECKPOINTS}")"
  echo "checkpoint ${1}: ${2}"
}

write_record() {
  jq -n --arg verdict "$1" --arg cause "$2" --arg detail "$3" \
    --argjson checkpoints "${CHECKPOINTS}" --argjson probe "${PROBE}" --argjson cases "${CASES}" \
    '{verdict: $verdict, cause: $cause, detail: $detail, checkpoints: $checkpoints, probe: $probe, cases: $cases}' \
    >"${RECORD}"
  cat "${RECORD}"
}

infra() {
  write_record infra "$1" "$2"
  echo "upgrade-acceptance: infra: $1: $2" >&2
  exit 2
}

red() {
  write_record red "$1" "$2"
  echo "upgrade-acceptance: red: $1: $2" >&2
  exit 1
}

unit_diagnostics() {
  systemctl --user status "${UNIT:-none}" --no-pager -n 40 2>&1 | tail -40 || true
  journalctl --user -u "${UNIT:-none}" --no-pager -n 40 2>&1 | tail -40 || true
  if [ -d "${HOME}/.donmai/session-shims" ]; then
    ls -la "${HOME}/.donmai/session-shims" 2>&1 || true
    for f in "${HOME}/.donmai/session-shims"/*.log; do
      [ -f "${f}" ] && echo "--- ${f} ---" && tail -40 "${f}" 2>&1 || true
    done
  fi
  [ -f "${WORK}/stuborchestrator.log" ] && echo "--- stuborchestrator.log ---" && tail -40 "${WORK}/stuborchestrator.log" 2>&1 || true
}

# status_json prints the daemon's status projection, or fails when no daemon
# answers. The caller decides what an unreachable status means; it is never
# folded into an empty projection.
status_json() {
  "${WORK}/donmai-next" host status --json 2>/dev/null
}

# wait_serving waits until the daemon reports version $1 from a main PID other
# than $2, and prints that status. wait_serving_timeout is the same probe
# with an explicit deadline in seconds, for the fresh-refusal check where
# serving must NOT happen and a 90s wait would burn the lane.
wait_serving_timeout() {
  local want="$1" not_pid="$2" timeout="$3"
  local deadline=$((SECONDS + timeout)) out
  while [ "${SECONDS}" -lt "${deadline}" ]; do
    if out="$(status_json)" \
      && [ "$(jq -r '.version // empty' <<<"${out}")" = "${want}" ] \
      && [ "$(jq -r '.pid // 0' <<<"${out}")" != "${not_pid}" ]; then
      printf '%s' "${out}"
      return 0
    fi
    sleep 1
  done
  return 1
}
wait_serving() {
  wait_serving_timeout "$1" "$2" 90
}

wait_adopted_seat() {
  local session_id="$1" timeout="$2"
  local deadline=$((SECONDS + timeout)) out entry
  while [ "${SECONDS}" -lt "${deadline}" ]; do
    if out="$(status_json)"; then
      entry="$(jq -c --arg sid "${session_id}" '(.sessionShim.adopted // [])[] | select(.sessionId == $sid)' <<<"${out}" | head -1)"
      if [ -n "${entry}" ]; then
        printf '%s' "${entry}"
        return 0
      fi
    fi
    sleep 1
  done
  return 1
}

wait_file_nonempty() {
  local path="$1" timeout="$2"
  local deadline=$((SECONDS + timeout))
  while [ "${SECONDS}" -lt "${deadline}" ]; do
    if [ -s "${path}" ]; then
      return 0
    fi
    sleep 1
  done
  return 1
}

# --- 1. Prerequisites ----------------------------------------------------------
[ "$(cat /proc/1/comm)" = "systemd" ] || infra pid1_not_systemd "PID 1 is $(cat /proc/1/comm)"
[ "$(stat -fc %T /sys/fs/cgroup)" = "cgroup2fs" ] || infra not_cgroup_v2 "/sys/fs/cgroup is $(stat -fc %T /sys/fs/cgroup)"
MANAGER_STATE="$(systemctl --user is-system-running 2>&1 || true)"
case "${MANAGER_STATE}" in
  running | degraded) checkpoint user_manager "${MANAGER_STATE}" ;;
  *) infra user_manager_unreachable "systemctl --user is-system-running: ${MANAGER_STATE}" ;;
esac
MANAGER_CGROUP="$(systemctl show -p ControlGroup --value "user@$(id -u).service")"
CONTROLLERS="$(cat "/sys/fs/cgroup${MANAGER_CGROUP}/cgroup.controllers" 2>/dev/null || true)"
for want in memory pids; do
  case " ${CONTROLLERS} " in
    *" ${want} "*) ;;
    *) infra cgroup_not_delegated "user manager cgroup ${MANAGER_CGROUP} controllers: '${CONTROLLERS}' (want ${want})" ;;
  esac
done
checkpoint delegated_controllers "${CONTROLLERS}"

# --- 2. Build N, N+1, fake harness, and stub orchestrator ----------------------
cd /src
BASE_SHA="$(git rev-parse --verify --quiet "${BASE_REV}^{commit}")" || infra base_rev_unresolved "${BASE_REV}"
HEAD_SHA="$(git rev-parse HEAD)"
N_VERSION="0.0.0-acceptance.n.${BASE_SHA:0:12}"
NEXT_VERSION="0.0.1-acceptance.next.${HEAD_SHA:0:12}"
echo "building artifact N (${N_VERSION}) from ${BASE_REV}"
mkdir -p "${WORK}/n"
git archive --format=tar "${BASE_SHA}" | tar -x -C "${WORK}/n" || infra base_tree_failed "${BASE_SHA}"
(cd "${WORK}/n" && go build -ldflags "-X main.version=${N_VERSION}" -o "${WORK}/donmai-n" ./cmd/donmai) \
  || infra build_n_failed "${BASE_SHA}"
echo "building artifact N+1 (${NEXT_VERSION}) from this revision"
go build -ldflags "-X main.version=${NEXT_VERSION}" -o "${WORK}/donmai-next" ./cmd/donmai || infra build_next_failed "${HEAD_SHA}"
go build -o "${HOME}/.local/bin/pi" ./upgradeacceptance/testdata/fakeharness || infra build_fakeharness_failed "${HEAD_SHA}"
go build -o "${WORK}/stuborchestrator" ./upgradeacceptance/testdata/stuborchestrator || infra build_stuborch_failed "${HEAD_SHA}"
go test -c -o "${WORK}/acceptance.test" ./upgradeacceptance || infra build_probe_failed "${HEAD_SHA}"
for pair in "donmai-n:${N_VERSION}" "donmai-next:${NEXT_VERSION}"; do
  "${WORK}/${pair%%:*}" --version 2>&1 | grep -qF "${pair#*:}" || infra version_not_injected "${pair%%:*} --version does not report ${pair#*:}"
done
checkpoint artifacts "N=${N_VERSION} N+1=${NEXT_VERSION}"

# --- 3. Fresh-install N+1 as a user service, then verify refusal ---------------
rm -f "${HOME}/.donmai/daemon.yaml" "${HOME}/.donmai/daemon.jwt"
install -m 0755 "${WORK}/donmai-next" "${INSTALL_PATH}"
INSTALL_OUT="$("${INSTALL_PATH}" host install --user 2>&1)" || infra install_failed "${INSTALL_OUT}"
SEED_PATH="${HOME}/.donmai/daemon.yaml"
[ -f "${SEED_PATH}" ] || infra fresh_seed_missing "host install wrote no config at ${SEED_PATH}"
grep -q '^apiVersion: donmai.dev/v2' "${SEED_PATH}" || infra fresh_seed_not_v2 "seed config is not the fresh-host file-queue seed: $(head -3 "${SEED_PATH}")"
checkpoint fresh_seed "host install seeded ${SEED_PATH}"
UNIT_PATH="$(sed -n 's/^Service registered: //p' <<<"${INSTALL_OUT}" | head -1)"
[ -n "${UNIT_PATH}" ] || infra install_failed "no unit path in: ${INSTALL_OUT}"
UNIT="$(basename "${UNIT_PATH}")"
EXEC_PATH="$(systemctl --user show -p ExecStart --value "${UNIT}" | sed -n 's/.*path=\([^ ;]*\).*/\1/p' | head -1)"
[ -n "${EXEC_PATH}" ] && [ -x "${EXEC_PATH}" ] || infra unit_exec_unresolved "${UNIT}: ExecStart path '${EXEC_PATH}'"
"${EXEC_PATH}" --version 2>&1 | grep -qF "${NEXT_VERSION}" || infra unit_exec_not_next "${EXEC_PATH} is not artifact N+1"
checkpoint unit "${UNIT} ExecStart=${EXEC_PATH}"
PREVENT_STATUS="$(systemctl --user show -p RestartPreventExitStatus --value "${UNIT}")"
case " ${PREVENT_STATUS} " in
  *" 4 "*) ;;
  *) infra fresh_refusal_restartable "unit does not hold the setup refusal failed (RestartPreventExitStatus='${PREVENT_STATUS}', want 4)" ;;
esac
STARTS_BEFORE="$(systemctl --user show -p NRestarts --value "${UNIT}")"
if wait_serving_timeout "${NEXT_VERSION}" 0 12 >/dev/null 2>&1; then
  infra fresh_unit_served "the fresh-host unit served without a harness or repository profile; it must refuse until setup completes"
fi
STARTS_AFTER="$(systemctl --user show -p NRestarts --value "${UNIT}")"
[ "${STARTS_AFTER}" = "${STARTS_BEFORE}" ] || infra fresh_unit_restart_storm "fresh unit restarts ${STARTS_BEFORE} -> ${STARTS_AFTER} in 12s; the setup refusal must not crash-loop"
FRESH_JOURNAL="$(journalctl --user -u "${UNIT}" --no-pager -n 30 2>/dev/null || true)"
grep -qF 'host setup' <<<"${FRESH_JOURNAL}" \
  || infra fresh_refusal_unactionable "$(unit_diagnostics)"
checkpoint fresh_refusal "unit refuses without setup and does not restart (restarts=${STARTS_AFTER})"

# --- 4. Determine N binary for the live-seat upgrade ---------------------------
# If BASE_REV predates sessionShim.enableHeadlessOwnership (e.g., on the PR
# introducing the switch), first verify the BASE_REV → HEAD binary replacement
# without a live seat, then run the live-seat N → N+1 upgrade between two
# distinct switch-capable builds. Once on main, BASE_REV itself drives N.
if grep -q 'enableHeadlessOwnership' "${WORK}/n/daemon/config.go" 2>/dev/null; then
  SEAT_N_BIN="${WORK}/donmai-n"
  SEAT_N_VERSION="${N_VERSION}"
else
  cat >"${HOME}/.donmai/daemon.yaml" <<'YAML'
apiVersion: donmai.dev/v1
kind: LocalDaemon
machine:
  id: upgrade-acceptance
capacity:
  maxConcurrentSessions: 2
orchestrator:
  url: http://127.0.0.1:1
YAML
  cp "${WORK}/donmai-n" "${EXEC_PATH}.next"
  mv -f "${EXEC_PATH}.next" "${EXEC_PATH}"
  systemctl --user restart "${UNIT}" || infra restart_failed "$(unit_diagnostics)"
  BASE_STATUS="$(wait_serving "${N_VERSION}" 0)" || infra base_not_serving "$(unit_diagnostics)"
  BASE_PID="$(jq -r '.pid' <<<"${BASE_STATUS}")"
  cp "${WORK}/donmai-next" "${EXEC_PATH}.next"
  mv -f "${EXEC_PATH}.next" "${EXEC_PATH}"
  systemctl --user restart "${UNIT}" || infra restart_failed "$(unit_diagnostics)"
  wait_serving "${NEXT_VERSION}" "${BASE_PID}" >/dev/null || infra base_upgrade_not_applied "$(unit_diagnostics)"
  checkpoint base_upgrade "BASE_REV=${N_VERSION} -> HEAD=${NEXT_VERSION}"

  SEAT_N_VERSION="0.0.0-acceptance.seat-n.${HEAD_SHA:0:12}"
  SEAT_N_BIN="${WORK}/donmai-seat-n"
  go build -ldflags "-X main.version=${SEAT_N_VERSION}" -o "${SEAT_N_BIN}" ./cmd/donmai || infra build_seat_n_failed "${HEAD_SHA}"
fi

# --- 5. Live headless seat across N → N+1 upgrade through systemd --------------
git init -b main "${WORK}/repo-src" >/dev/null 2>&1 || infra repo_init_failed "git init"
git -C "${WORK}/repo-src" -c user.name="Acceptance" -c user.email="acceptance@example.invalid" \
  commit --allow-empty -m "init" >/dev/null 2>&1 || infra repo_commit_failed "git commit"
git clone --bare "${WORK}/repo-src" "${WORK}/repo.git" >/dev/null 2>&1 || infra repo_clone_failed "git clone --bare"

SEAT_SESSION_ID="11111111-1111-4111-8111-111111111111"
TRIGGER_FILE="${WORK}/trigger"
STARTED_FILE="${WORK}/started"
ORCH_ADDR_FILE="${WORK}/orch.url"

"${WORK}/stuborchestrator" \
  -listen 127.0.0.1:0 \
  -addr-file "${ORCH_ADDR_FILE}" \
  -session-id "${SEAT_SESSION_ID}" \
  -project-id "acceptance-proj" \
  -repo "file://${WORK}/repo.git" \
  -trigger "${TRIGGER_FILE}" \
  -started "${STARTED_FILE}" >"${WORK}/stuborchestrator.log" 2>&1 &
ORCH_PID=$!
wait_file_nonempty "${ORCH_ADDR_FILE}" 15 || infra stub_orchestrator_failed "$(cat "${WORK}/stuborchestrator.log" 2>/dev/null || true)"
ORCH_URL="$(tr -d '\r\n' <"${ORCH_ADDR_FILE}")"
checkpoint stub_orchestrator "${ORCH_URL}"

rm -f "${HOME}/.donmai/daemon.jwt"
cat >"${HOME}/.donmai/daemon.yaml" <<YAML
apiVersion: donmai.dev/v1
kind: LocalDaemon
machine:
  id: upgrade-acceptance
capacity:
  maxConcurrentSessions: 2
projects:
  - id: acceptance-proj
    repository: file://${WORK}/repo.git
orchestrator:
  url: ${ORCH_URL}
  authToken: rsp_live_acceptance
sessionShim:
  enableAdoption: true
  enableOwnership: true
  enableHeadlessOwnership: true
YAML

cp "${SEAT_N_BIN}" "${EXEC_PATH}.next"
mv -f "${EXEC_PATH}.next" "${EXEC_PATH}"
systemctl --user restart "${UNIT}" || infra restart_failed "$(unit_diagnostics)"
N_STATUS="$(wait_serving "${SEAT_N_VERSION}" 0)" || infra n_not_serving "$(unit_diagnostics)"
N_PID="$(jq -r '.pid' <<<"${N_STATUS}")"
checkpoint n_serving "version=${SEAT_N_VERSION} pid=${N_PID}"

BEFORE_ENTRY="$(wait_adopted_seat "${SEAT_SESSION_ID}" 60)" || red seat_not_launched "headless seat ${SEAT_SESSION_ID} was not launched under shim ownership; status=$(status_json || true); diag=$(unit_diagnostics)"
wait_file_nonempty "${STARTED_FILE}" 60 || red fake_harness_not_started "fake harness never wrote started marker ${STARTED_FILE}; diag=$(unit_diagnostics)"
BEFORE_WORKER_PID="$(jq -r '.harnessPid // 0' <<<"${BEFORE_ENTRY}")"
BEFORE_WORKER_START="$(jq -r '.harnessStartedAt // 0' <<<"${BEFORE_ENTRY}")"
BEFORE_GEN="$(jq -r '.controllerGeneration // 0' <<<"${BEFORE_ENTRY}")"
BEFORE_PROTO="$(jq -r '.protocolVersion // 0' <<<"${BEFORE_ENTRY}")"
[ "${BEFORE_WORKER_PID}" -gt 0 ] || red seat_missing_pid "before upgrade: harnessPid=${BEFORE_WORKER_PID}"
[ "${BEFORE_WORKER_START}" -gt 0 ] || red seat_missing_start_identity "before upgrade: harnessStartedAt=${BEFORE_WORKER_START}"
[ "${BEFORE_GEN}" -eq 1 ] || red seat_unexpected_initial_generation "before upgrade: controllerGeneration=${BEFORE_GEN}, want 1"
[ "${BEFORE_PROTO}" -eq 6 ] || red seat_unexpected_protocol "before upgrade: protocolVersion=${BEFORE_PROTO}, want 6"
checkpoint seat_launched "pid=${BEFORE_WORKER_PID} start=${BEFORE_WORKER_START} gen=${BEFORE_GEN} proto=${BEFORE_PROTO}"

TOKEN_FILE="${HOME}/.donmai/control-token"
AUTH=()
[ -r "${TOKEN_FILE}" ] && AUTH=(-H "Authorization: Bearer $(cat "${TOKEN_FILE}")")
PREPARE="$(curl -sS -X POST "${AUTH[@]}" -w '\n%{http_code}' http://127.0.0.1:7734/api/daemon/restart/prepare 2>&1)" \
  || infra preflight_unreachable "${PREPARE}"
PREPARE_CODE="$(tail -1 <<<"${PREPARE}")"
PREPARE_STATE="$(sed '$d' <<<"${PREPARE}" | jq -r '.state // empty' 2>/dev/null || true)"
case "${PREPARE_CODE}:${PREPARE_STATE}" in
  200:prepared | 200:not_required) checkpoint preflight "${PREPARE_STATE}" ;;
  *) red preflight_refused_live_headless_seat "HTTP ${PREPARE}" ;;
esac

# Upgrade N → N+1 through systemd while the live headless seat is held on the trigger.
cp "${WORK}/donmai-next" "${EXEC_PATH}.next"
mv -f "${EXEC_PATH}.next" "${EXEC_PATH}"
systemctl --user restart "${UNIT}" || infra restart_failed "$(unit_diagnostics)"
NEXT_STATUS="$(wait_serving "${NEXT_VERSION}" "${N_PID}")" || infra upgrade_not_applied "$(unit_diagnostics)"
NEXT_PID="$(jq -r '.pid' <<<"${NEXT_STATUS}")"
checkpoint upgraded "version=${NEXT_VERSION} pid=${NEXT_PID}"
checkpoint ownership_mode "$(jq -r '.sessionShim.ownershipMode // "absent"' <<<"${NEXT_STATUS}")"

AFTER_ENTRY="$(wait_adopted_seat "${SEAT_SESSION_ID}" 30)" || red seat_lost_across_upgrade "headless seat ${SEAT_SESSION_ID} was not adopted by N+1; status=$(status_json || true); diag=$(unit_diagnostics)"
AFTER_WORKER_PID="$(jq -r '.harnessPid // 0' <<<"${AFTER_ENTRY}")"
AFTER_WORKER_START="$(jq -r '.harnessStartedAt // 0' <<<"${AFTER_ENTRY}")"
AFTER_GEN="$(jq -r '.controllerGeneration // 0' <<<"${AFTER_ENTRY}")"
AFTER_SOURCE="$(jq -r '.source // empty' <<<"${AFTER_ENTRY}")"
AFTER_PROTO="$(jq -r '.protocolVersion // 0' <<<"${AFTER_ENTRY}")"

[ "${AFTER_WORKER_PID}" = "${BEFORE_WORKER_PID}" ] || red worker_pid_changed "worker pid ${BEFORE_WORKER_PID} -> ${AFTER_WORKER_PID}"
[ "${AFTER_WORKER_START}" = "${BEFORE_WORKER_START}" ] || red worker_start_identity_changed "worker start ${BEFORE_WORKER_START} -> ${AFTER_WORKER_START}"
[ "${AFTER_GEN}" -eq $((BEFORE_GEN + 1)) ] || red generation_did_not_advance_by_one "controller generation ${BEFORE_GEN} -> ${AFTER_GEN}, want $((BEFORE_GEN + 1))"
[ "${AFTER_SOURCE}" = "adopted" ] || red unexpected_post_upgrade_source "post-upgrade source=${AFTER_SOURCE}, want adopted"
[ "${AFTER_PROTO}" -eq 6 ] || red unexpected_post_upgrade_protocol "post-upgrade protocolVersion=${AFTER_PROTO}, want 6"
kill -0 "${AFTER_WORKER_PID}" 2>/dev/null || red worker_process_not_alive "worker pid ${AFTER_WORKER_PID} is not alive after adoption"
checkpoint seat_survived "pid=${AFTER_WORKER_PID} start=${AFTER_WORKER_START} gen=${BEFORE_GEN}->${AFTER_GEN}"

# Release the trigger file and assert exactly one terminal commit.
printf 'go\n' >"${TRIGGER_FILE}"
COMMIT_DEADLINE=$((SECONDS + 60))
COMMIT_COUNT=0
while [ "${SECONDS}" -lt "${COMMIT_DEADLINE}" ]; do
  ORCH_STATE="$(curl -sS "${ORCH_URL}/_acceptance/state" 2>/dev/null || echo '{}')"
  COMMIT_COUNT="$(jq -r --arg sid "${SEAT_SESSION_ID}" '.terminalCommitsBySession[$sid] // 0' <<<"${ORCH_STATE}")"
  STILL_ADOPTED="$(status_json | jq -r --arg sid "${SEAT_SESSION_ID}" '[(.sessionShim.adopted // [])[] | select(.sessionId == $sid)] | length' 2>/dev/null || echo 1)"
  if [ "${COMMIT_COUNT}" -ge 1 ] && [ "${STILL_ADOPTED}" -eq 0 ]; then
    break
  fi
  sleep 1
done
sleep 1
ORCH_STATE="$(curl -sS "${ORCH_URL}/_acceptance/state" 2>/dev/null || echo '{}')"
TOTAL_COMMITS="$(jq -r '.totalTerminalCommits // 0' <<<"${ORCH_STATE}")"
SESSION_COMMITS="$(jq -r --arg sid "${SEAT_SESSION_ID}" '.terminalCommitsBySession[$sid] // 0' <<<"${ORCH_STATE}")"
[ "${TOTAL_COMMITS}" -eq 1 ] && [ "${SESSION_COMMITS}" -eq 1 ] \
  || red terminal_commit_count_mismatch "totalTerminalCommits=${TOTAL_COMMITS} sessionCommits=${SESSION_COMMITS}, want 1; state=${ORCH_STATE}"
checkpoint terminal_commit "commits=${SESSION_COMMITS}"

# --- 6. Record probe and green verdict -----------------------------------------
# Run the record probe inside the user manager's own cgroup (user.slice), the
# same bus/cgroup context the installed daemon user unit runs under.
(cd /src/upgradeacceptance && systemd-run --user --scope --quiet --collect \
  "${WORK}/acceptance.test" -test.run '^TestRecordProbe$' -test.count=1 \
  -acceptance.record-probe="${WORK}/probe.json" >"${WORK}/probe.log" 2>&1) \
  || infra probe_failed "$(tail -20 "${WORK}/probe.log")"
PROBE="$(jq -c . "${WORK}/probe.json")" || infra probe_failed "unreadable probe output"
[ "$(jq -r '[.liveHalves[] | .slot] | length' <<<"${PROBE}")" -gt 0 ] \
  || infra probe_failed "probe lists no live-half slots; a gated live half dropped out"
[ "$(jq -r '.interactiveOwned' <<<"${PROBE}")" = "true" ] \
  || infra probe_not_reading_rule "the N+1 selection rule does not own the interactive control spec"
if [ "$(jq -r '.compositionPending' <<<"${PROBE}")" = "true" ] || \
   [ "$(jq -r '.ownershipEnabled' <<<"${PROBE}")" != "true" ] || \
   [ "$(jq -r '.adoptionEnabled' <<<"${PROBE}")" != "true" ] || \
   [ "$(jq -r '.headlessOwnershipEnabled' <<<"${PROBE}")" != "true" ] || \
   [ "$(jq -r '.headlessOwned' <<<"${PROBE}")" != "true" ]; then
  write_record stale probe_posture_unsettled "the N+1 probe did not report headlessOwned=true in the settled green posture: ${PROBE}"
  exit 3
fi
CASES="$(jq -c '[.liveCases[] | {name, status: (if .name == "seat-survives-upgrade" or .name == "exactly-one-terminal-commit" then "green" else "pending" end)}]' <<<"${PROBE}")" \
  || infra probe_failed "unreadable live cases"
write_record green headless_seat_survived_upgrade \
  "live headless seat ${SEAT_SESSION_ID} (pid=${AFTER_WORKER_PID}, start=${AFTER_WORKER_START}) survived ${SEAT_N_VERSION} -> ${NEXT_VERSION} restart through ${UNIT}, advanced controller generation ${BEFORE_GEN} -> ${AFTER_GEN}, and committed exactly once"
exit 0
