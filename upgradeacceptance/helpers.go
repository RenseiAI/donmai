package upgradeacceptance

import (
	"context"
	"os"
	"runtime"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/daemon"
	"github.com/RenseiAI/donmai/daemon/seatbudget"
	"github.com/RenseiAI/donmai/provider/harness/pi"
)

// hostHeadlessKillScopeAvailable reports whether this host satisfies the
// kill-scope requirement for shim-owned headless seats: launchd on macOS, or
// a usable transient systemd scope on Linux.
func hostHeadlessKillScopeAvailable() bool {
	switch runtime.GOOS {
	case "darwin":
		return true
	case "linux":
		return seatbudget.HostPlacement() == seatbudget.PlacementSystemd
	default:
		return false
	}
}

// headlessShimLaunchEnabled reports whether this build launches a headless
// seat under shim ownership when the per-host switch is on. It follows the
// daemon's own SessionShimOwnsSession predicate directly so the acceptance
// suite and container record probe always read the production selection rule.
func headlessShimLaunchEnabled() bool {
	return adoptionProbeForHeadlessSpec(defaultAdoptionProbeDaemon()).ownsHeadless
}

// piSpec builds a minimal headless spec for the fake harness: a bare prompt
// in a work dir, with no model pin (the fake answers regardless). The
// FAKE_HARNESS_* knobs ride Spec.Env so they survive the harness's
// allowlist partition into the session credential file, which the fake
// restores at startup the way the real boundary extension does.
func piSpec(dir, prompt string) agent.Spec {
	return agent.Spec{
		Cwd:    dir,
		Prompt: prompt,
		Env: map[string]string{
			"FAKE_HARNESS_TRIGGER":      os.Getenv("FAKE_HARNESS_TRIGGER"),
			"FAKE_HARNESS_TRIGGER_WAIT": os.Getenv("FAKE_HARNESS_TRIGGER_WAIT"),
			"FAKE_HARNESS_STATE_DIR":    os.Getenv("FAKE_HARNESS_STATE_DIR"),
			"FAKE_HARNESS_REPLY":        os.Getenv("FAKE_HARNESS_REPLY"),
			"FAKE_HARNESS_STARTED":      os.Getenv("FAKE_HARNESS_STARTED"),
		},
	}
}

// collectAssistantText drains the handle's event stream until the terminal
// result event or the timeout, returning the concatenated assistant text.
func collectAssistantText(ctx context.Context, handle agent.Handle, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var text string
	for {
		select {
		case <-ctx.Done():
			return text, ctx.Err()
		case ev, ok := <-handle.Events():
			if !ok {
				return text, nil
			}
			switch e := ev.(type) {
			case agent.AssistantTextEvent:
				text += e.Text
			case agent.ResultEvent:
				return text, nil
			case agent.ErrorEvent:
				return text, nil
			}
		}
	}
}

// resumeFakeHarness re-execs the fake harness binary against a persisted
// session the way the pi provider's Resume does: argv carries the session
// flag so the harness loads its transcript history, and the caller then
// injects the resume directive as a follow-up turn — the same two-step the
// runner's stop-and-resume fallback uses (stop the turn, Resume, then the
// queued steer content rides an Inject). The first resumed turn reports the
// loaded history.
func resumeFakeHarness(ctx context.Context, provider *pi.Provider, dir, sessionID, prompt string) (agent.Handle, error) {
	// Drive the production Resume entry point: the fake answers get_entries
	// and reports its loaded history on the next turn.
	handle, err := provider.Resume(ctx, sessionID, piSpec(dir, prompt))
	if err != nil {
		return nil, err
	}
	if err := handle.Inject(ctx, prompt); err != nil {
		_ = handle.Stop(context.Background())
		return nil, err
	}
	return handle, nil
}

// adoptionProbeResult is the production selection-rule reading for one
// headless candidate spec, plus the inputs that reading depends on.
// ownsHeadless is true once the adoption slices let the daemon launch
// headless seats under shim ownership; compositionPending reports a
// mid-install posture where even an enabled rule answers false until the
// adoption pass completes. Recording the posture beside the answer is
// what keeps the staleness signal honest: a build whose probe daemon
// never reaches a settled posture has not proven the rule still refuses
// headless seats, and the lane must hear that as loudly as a flipped
// rule.
type adoptionProbeResult struct {
	ownsHeadless             bool
	ownsControl              bool
	compositionPending       bool
	ownershipEnabled         bool
	adoptionEnabled          bool
	headlessOwnershipEnabled bool
}

// defaultAdoptionProbeDaemon builds the daemon the acceptance probe asks
// its selection question of: shim adoption, ownership, and headless ownership
// enabled (the posture the green acceptance lane runs in daemon.yaml), with
// no registration so the probe is hermetic and never touches the network or
// the host unit.
func defaultAdoptionProbeDaemon() *daemon.Daemon {
	return daemon.New(daemon.Options{
		SkipRegistration: true,
		SessionShim: daemon.SessionShimConfig{
			EnableAdoption:          true,
			EnableOwnership:         true,
			EnableHeadlessOwnership: true,
		},
	})
}

// adoptionProbeForHeadlessSpec asks the production selection rule whether a
// headless seat — the seat class the N→N+1 driver upgrades — launches under
// shim ownership, with an interactive control alongside so a blanket-false
// rule cannot pass as green. It also reports the posture the answer was read
// under: whether composition is still pending and whether adoption, ownership,
// and headless ownership are enabled.
func adoptionProbeForHeadlessSpec(d *daemon.Daemon) adoptionProbeResult {
	headless := daemon.SessionSpec{SessionID: "acceptance-probe-headless"}
	control := daemon.SessionSpec{SessionID: "acceptance-probe-interactive", Mode: "interactive"}
	return adoptionProbeResult{
		ownsHeadless:             d.SessionShimOwnsSession(headless),
		ownsControl:              d.SessionShimOwnsSession(control),
		compositionPending:       d.SessionShimCompositionPending(),
		ownershipEnabled:         d.SessionShimOwnershipEnabled(),
		adoptionEnabled:          d.SessionShimAdoptionEnabled(),
		headlessOwnershipEnabled: d.SessionShimHeadlessOwnershipEnabled(),
	}
}
