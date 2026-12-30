package daemon

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/RenseiAI/donmai/agent"
	providercodex "github.com/RenseiAI/donmai/provider/harness/codex"
)

// Bounds of the retries after an unanswered login check. A check that got
// no answer is tried again after loginRetryInterval. A login whose last
// verdict was good is retried like that until it answers: on a busy machine
// many checks in a row can be cut off, and a longer pause would let the
// verdict grow old although the login works. Any other login is retried at
// most loginRetryLimit times in a row and then checked at the normal probe
// interval.
const (
	loginRetryInterval = time.Minute
	loginRetryLimit    = 3
)

// loginKey names one login the daemon checks. home is empty for the
// harness's default login and the declared home's key otherwise.
type loginKey struct{ harness, home string }

// loginClock is one login's check schedule: when its latest check started
// and how many checks in a row, that one included, got no answer. It only
// decides when to check again; the published verdict keeps the time of the
// check that was answered.
type loginClock struct {
	at     time.Time
	misses int
	// answeredAt is when the latest answered check started.
	answeredAt time.Time
	// verified is set while the login's latest verdict is a good one.
	verified bool
	// missing is set while the login has nothing to check.
	missing bool
}

// next is when the login's next check is due; zero when it was never
// checked.
func (c loginClock) next() time.Time {
	switch {
	case c.at.IsZero():
		return time.Time{}
	case c.misses > 0 && (c.verified || c.misses <= loginRetryLimit):
		return c.at.Add(loginRetryInterval)
	default:
		return c.at.Add(providercodex.RateLimitsProbeInterval)
	}
}

// loginCheckAnswered reports whether the provider replied at all. A refusal
// and a reply the daemon could not use are both answers: asking again
// sooner would not change them.
func loginCheckAnswered(probed *agent.UsageLimits) bool {
	u := probed.Unavailable
	return u == nil || u.Reason != agent.UsageUnavailableProbeFailed || u.Answered
}

// noteLoginCheck advances the login's clock past the check that started at
// at. The caller holds q.mu.
func (q *quotaState) noteLoginCheck(key loginKey, probed *agent.UsageLimits, at time.Time) {
	clock := q.logins[key]
	clock.at = at
	if loginCheckAnswered(probed) {
		clock.misses, clock.answeredAt = 0, at
	} else {
		clock.misses++
	}
	if check := agent.UsageAuthCheckAfterProbe(key.harness, probed, at); check != nil {
		clock.verified = check.OK
	}
	if q.logins == nil {
		q.logins = make(map[loginKey]loginClock)
	}
	q.logins[key] = clock
}

// retainLogins forgets the clocks of the harness's declared homes outside
// homes, so a home the poller no longer checks never keeps it due.
func (q *quotaState) retainLogins(harness string, homes map[string]bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for key := range q.logins {
		if key.harness == harness && key.home != "" && !homes[key.home] {
			delete(q.logins, key)
		}
	}
}

// quotaProbeDueAt returns when the named harness's next probe may fire: the
// earliest next check of its logins. Zero when the probe is already due.
func (q *quotaState) quotaProbeDueAt(harness string, now time.Time) time.Time {
	if q == nil {
		return now
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	due := q.logins[loginKey{harness: harness}].next()
	for key, clock := range q.logins {
		if next := clock.next(); key.harness == harness && next.Before(due) {
			due = next
		}
	}
	if !now.Before(due) {
		return time.Time{}
	}
	return due
}

// loginCheckRun is how one trigger runs login checks.
type loginCheckRun struct {
	// limit bounds the whole attempt, a wait for a running check included.
	limit time.Duration
	// dueOnly skips a login whose next check is not due yet.
	dueOnly bool
}

var (
	periodicLoginCheck = loginCheckRun{limit: quotaProbeTimeout, dueOnly: true}
	scanLoginCheck     = loginCheckRun{limit: observationScanCheckTimeout}
)

// loginCheckResult is what one login check read.
type loginCheckResult struct {
	limits agent.UsageLimits
	// missing is true when there is no login to check, so no provider
	// process was started.
	missing bool
	// cause says why the check got no answer, as a fixed phrase without
	// account data; empty when the reader cannot tell.
	cause string
	// record publishes the result under the time the check started.
	record func(at time.Time)
}

// runLoginCheck runs one check of the login and records its outcome under
// the time it started. Checks of one login never overlap: a check that finds
// one running takes that one's result instead (claimLoginCheck). A check its
// caller cancelled is not recorded, because it says nothing about the login.
//
// A check that got no answer never replaces the result of a recent answer,
// which keeps the time it was given: it only moves the login's clock, so the
// login is tried again soon. A result too old to count is replaced.
func (q *quotaState) runLoginCheck(ctx context.Context, key loginKey, run loginCheckRun, check func(context.Context) loginCheckResult) {
	ctx, cancel := context.WithTimeout(ctx, run.limit)
	defer cancel()
	release, ok := q.claimLoginCheck(ctx, key, run.dueOnly)
	if !ok {
		return
	}
	defer release()
	at := time.Now()
	result := check(ctx)
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	missed := !result.missing && !loginCheckAnswered(&result.limits)
	if missed && q.loginAnsweredRecently(key, at) {
		q.mu.Lock()
		q.noteLoginCheck(key, &result.limits, at)
		q.mu.Unlock()
	} else {
		result.record(at)
	}
	q.noteLoginMissing(key, result.missing)
	q.logUnansweredCheck(key, at, missCause(ctx, result))
}

// loginAnsweredRecently reports whether the login's last answer is still
// fresh for the quota consumer at now.
func (q *quotaState) loginAnsweredRecently(key loginKey, now time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	answeredAt := q.logins[key].answeredAt
	return !answeredAt.IsZero() && now.Sub(answeredAt) < quotaConsumerFreshnessTTL
}

// noteLoginMissing records whether the login has anything to check. A
// missing login is no missed answer, so it starts no quick retries, and it
// is logged once until it changes.
func (q *quotaState) noteLoginMissing(key loginKey, missing bool) {
	q.mu.Lock()
	clock := q.logins[key]
	first := missing && !clock.missing
	clock.missing = missing
	if missing {
		clock.misses, clock.verified = 0, false
	}
	q.logins[key] = clock
	q.mu.Unlock()
	if !first {
		return
	}
	attrs := []any{"harness", key.harness}
	if key.home != "" {
		attrs = append(attrs, "home", key.home)
	}
	slog.Warn("daemon: login check found no login; not logged again until that changes", attrs...)
}

// claimLoginCheck reserves the login for one check. When a check of the login
// is running it waits for that one to end. It reports false when no check
// should run: ctx ended, the login is not due, or the check it waited for
// recorded a result, which then answers this caller too. A check that ended
// without a result, because its own caller cancelled it, does not.
func (q *quotaState) claimLoginCheck(ctx context.Context, key loginKey, dueOnly bool) (release func(), ok bool) {
	var before time.Time
	waited := false
	for ctx.Err() == nil {
		q.mu.Lock()
		clock, running := q.logins[key], q.checking[key]
		if running == nil {
			if (dueOnly && time.Now().Before(clock.next())) || (waited && !clock.at.Equal(before)) {
				q.mu.Unlock()
				return nil, false
			}
			done := make(chan struct{})
			if q.checking == nil {
				q.checking = make(map[loginKey]chan struct{})
			}
			q.checking[key] = done
			q.mu.Unlock()
			return func() {
				q.mu.Lock()
				delete(q.checking, key)
				q.mu.Unlock()
				close(done)
			}, true
		}
		q.mu.Unlock()
		if !waited {
			before, waited = clock.at, true
		}
		select {
		case <-running:
		case <-ctx.Done():
		}
	}
	return nil, false
}

// missCause is the logged cause of a check that got no answer: what its
// reader said, else that the check ran out of time, else the fixed message
// that goes with its result.
func missCause(ctx context.Context, result loginCheckResult) string {
	switch {
	case result.cause != "":
		return result.cause
	case ctx.Err() != nil:
		return "the check reached its time limit"
	case result.limits.Unavailable != nil:
		return result.limits.Unavailable.Message
	default:
		return ""
	}
}

// logUnansweredCheck says that the check that started at at got no answer,
// and why; it says nothing about an answered one.
func (q *quotaState) logUnansweredCheck(key loginKey, at time.Time, cause string) {
	q.mu.Lock()
	clock := q.logins[key]
	q.mu.Unlock()
	if clock.misses == 0 || !clock.at.Equal(at) {
		return
	}
	now := time.Now()
	attrs := []any{
		"harness", key.harness,
		"cause", cause,
		"waited", now.Sub(at).Round(time.Millisecond),
		"unansweredInARow", clock.misses,
		"nextTryIn", max(clock.next().Sub(now), 0).Round(time.Second),
	}
	if key.home != "" {
		attrs = append(attrs, "home", key.home)
	}
	slog.Warn("daemon: login check got no answer", attrs...)
}
