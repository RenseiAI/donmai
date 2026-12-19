// Package upgradeacceptance is the container upgrade acceptance harness for
// headless session-shim adoption.
//
// The acceptance flow (decision record: headless session-shim adoption, test
// plan section) upgrades a live seat across a daemon replacement inside a
// Linux container with a systemd user manager and delegated cgroup v2:
//
//  1. Build two daemon artifacts, N and N+1, where N+1 differs in version
//     string and in one harmless observable behaviour.
//  2. Install N as a user service from the generated unit, dispatch one
//     headless seat whose harness is a scripted fake speaking the pi
//     headless RPC line protocol, and hold the seat on a trigger file.
//  3. Prepare the restart, replace the binary with N+1, restart the unit
//     through systemd.
//  4. Assert the seat survived: worker PID and start identity unchanged,
//     controller generation advanced by exactly one, capacity charged
//     throughout, lease refresh succeeding, and exactly one terminal commit
//     after the trigger is touched.
//
// With the per-host headless shim switch enabled (sessionShim.enableHeadlessOwnership),
// the container lane dispatches a live headless seat on the scripted fake harness,
// replaces daemon N with N+1 through systemd, and records green: worker PID and
// start identity unchanged, controller generation advanced by exactly one, and
// exactly one terminal commit after the trigger file is touched.
//
// Layout:
//
//   - testdata/fakeharness — the scripted fake harness binary (pi RPC line
//     protocol, trigger-file gating with distinct release, abort and
//     timeout verdicts, session-owned transcript variant, start marker).
//   - testdata/stuborchestrator — the localhost stub orchestrator/receiver
//     process used by the container driver to dispatch one live headless seat
//     and verify exact-once terminal commit.
//   - stubreceiver.go — the in-process stub hosted receiver (lease refresh,
//     step heartbeat, terminal status with exact replay; worker id rotation on
//     re-registration, with or without an overlap window).
//   - failurematrix.go — the failure matrix as table-driven cases; every
//     local row names its in-repo driver.
//   - container/Containerfile, container/run-lane.sh and
//     container/upgrade-acceptance.sh — the systemd user-manager image, the
//     host-side lane runner, and the N→N+1 driver.
//   - accept_test.go and record_probe_test.go — the in-repo suite driving
//     the production entry points, the green assertion, and the record probe the
//     container driver runs from the N+1 tree.
//
// The container lane (.github/workflows/upgrade-acceptance.yml) asserts the
// flow's infrastructure for real — systemd as PID 1, the user manager and
// its delegated controllers, the toolchain go.mod requires, both artifacts,
// the generated unit, the live headless seat dispatch and restart preflight,
// the N→N+1 replacement through systemd, surviving worker identity and
// controller generation advancement, and exact-once terminal commit after
// trigger release — and records green.
package upgradeacceptance
