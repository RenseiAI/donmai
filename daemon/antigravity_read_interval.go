package daemon

import (
	"bytes"
	"encoding/json"
	"strconv"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/observation"
)

// The periodic read interval of the Antigravity login. A tenant may ask
// for one on its observations.policy item for the login
// (usageReadIntervalSeconds); the host may set one in daemon.yaml
// (harness.antigravity.usageReadIntervalSeconds). The login is one account
// on the host, so the interval in force is a host fact, never per tenant:
//
//   - the pushed interval is the longest valid non-zero value among the
//     registrations whose applied policy enables the item; a value on a
//     disabled item, or on any other item, counts for nothing;
//   - with a pushed interval, the host can slow the read or switch it off,
//     never speed it up: host key absent, the pushed interval; host 0, no
//     periodic read; host 300 or more, the longer of the two;
//   - with no pushed interval and every registration governed, there is no
//     periodic read: the host value alone does not start one;
//   - with no pushed interval and no registration, or at least one
//     registration that never received a policy, the host value alone
//     decides, as on a standalone daemon.
//
// computeAntigravityReadInterval is the one place this is decided; the
// poller and the local observation listing both use it.

// Sources of the interval in force, as the local observation listing
// reports them. Empty: nobody asked for a periodic read.
const (
	antigravityIntervalFromPolicy = "policy"
	antigravityIntervalFromHost   = "host"
)

// antigravityItemKey is the policy item of the host's Antigravity login.
var antigravityItemKey = observationSlotKey{observation.KindSubscriptionLogin, observation.DefaultSlot, agent.UsageHarnessAntigravity}

// antigravityGovernedPolicy is one governed registration's applied policy
// for the Antigravity login: whether it enables the item, and the interval
// it asks for (zero: none).
type antigravityGovernedPolicy struct {
	enabled         bool
	intervalSeconds int64
}

// validAntigravityReadInterval reports whether seconds is a usable non-zero
// interval: at least the five-minute floor and at most what a duration
// holds.
func validAntigravityReadInterval(seconds int64) bool {
	return seconds >= antigravityMinReadIntervalSeconds && seconds <= antigravityMaxReadIntervalSeconds
}

// computeAntigravityReadInterval returns the periodic read interval in
// force in seconds (zero: no periodic read) and who decided it. governed
// holds the applied policy of every governed registration; neverGoverned
// counts the registrations that never received one; host is the host
// value (nil: the key is absent). It does no I/O.
func computeAntigravityReadInterval(governed []antigravityGovernedPolicy, neverGoverned int, host *int64) (seconds int64, source string) {
	var pushed int64
	for _, p := range governed {
		if p.enabled && validAntigravityReadInterval(p.intervalSeconds) && p.intervalSeconds > pushed {
			pushed = p.intervalSeconds
		}
	}
	// A host value outside the range is refused when daemon.yaml loads;
	// should one reach here it counts as absent.
	if host != nil && *host != 0 && !validAntigravityReadInterval(*host) {
		host = nil
	}
	if pushed > 0 {
		// The host can slow the read or switch it off, never speed it up.
		switch {
		case host == nil:
			return pushed, antigravityIntervalFromPolicy
		case *host == 0:
			return 0, antigravityIntervalFromHost
		case *host > pushed:
			return *host, antigravityIntervalFromHost
		default:
			return pushed, antigravityIntervalFromPolicy
		}
	}
	if len(governed) > 0 && neverGoverned == 0 {
		// Every registration is governed and none asks for a read.
		return 0, ""
	}
	if host == nil {
		return 0, ""
	}
	// Standalone, or a registration never governed: the host value alone.
	return *host, antigravityIntervalFromHost
}

// antigravityReadIntervalInForce gathers the applied policies of every
// registration the daemon holds and the host value, and computes the
// interval in force. Where reads are disabled (daemon.yaml disables the
// item, or every registration is governed and none enables it) there is no
// periodic read whatever the interval, so none is in force.
func (d *Daemon) antigravityReadIntervalInForce() (seconds int64, source string) {
	if d == nil {
		return 0, ""
	}
	// antigravityReadsDisabled takes the policies lock itself: it runs
	// before the read lock below, never inside it.
	if d.antigravityReadsDisabled() {
		return 0, ""
	}
	var host *int64
	if cfg := d.Config(); cfg != nil {
		host = cfg.Harness.Antigravity.UsageReadIntervalSeconds
	}
	registrations := d.observationRegistrations()
	var governed []antigravityGovernedPolicy
	neverGoverned := 0
	d.observationPolicies.mu.RLock()
	for _, registration := range registrations {
		items, ok := d.observationPolicies.byRegistration[registration]
		if !ok {
			neverGoverned++
			continue
		}
		item := items[antigravityItemKey]
		governed = append(governed, antigravityGovernedPolicy{enabled: item.Enabled, intervalSeconds: item.UsageReadIntervalSeconds})
	}
	d.observationPolicies.mu.RUnlock()
	return computeAntigravityReadInterval(governed, neverGoverned, host)
}

// decodePolicyReadInterval reads a pushed usageReadIntervalSeconds. Absent
// or null is zero. A value that is not an integer, or is outside 0 and
// 300 up to the maximum, is never rounded: ok is false and the caller
// treats it as absent.
func decodePolicyReadInterval(raw json.RawMessage) (seconds int64, ok bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return 0, true
	}
	seconds, err := strconv.ParseInt(string(raw), 10, 64)
	if err != nil || (seconds != 0 && !validAntigravityReadInterval(seconds)) {
		return 0, false
	}
	return seconds, true
}
