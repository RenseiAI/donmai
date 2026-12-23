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
// no answer is tried again after loginRetryInterval, at most loginRetryLimit
// times in a row; a provider that still does not answer is then checked at
// the normal probe interval until it does. The retries all start before the
// last answered check is quotaConsumerFreshnessTTL old.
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
}

// next is when the login's next check is due; zero when it was never
// checked.
func (c loginClock) next() time.Time {
	switch {
	case c.at.IsZero():
		return time.Time{}
	case c.misses > 0 && c.misses <= loginRetryLimit:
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
	clock := loginClock{at: at}
	if !loginCheckAnswered(probed) {
		clock.misses = q.logins[key].misses + 1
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

// runLoginCheck runs one check of the login and records its outcome under
// the time it started. Checks of one login never overlap: a check that finds
// one running waits for it first. check returns how to record what it read;
// a check its caller cancelled is not recorded, because it says nothing
// about the login. A check that got no answer is logged.
func (q *quotaState) runLoginCheck(ctx context.Context, key loginKey, run loginCheckRun, check func(context.Context) (record func(at time.Time))) {
	ctx, cancel := context.WithTimeout(ctx, run.limit)
	defer cancel()
	release, ok := q.claimLoginCheck(ctx, key, run.dueOnly)
	if !ok {
		return
	}
	defer release()
	at := time.Now()
	record := check(ctx)
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	record(at)
	q.logUnansweredCheck(key, at)
}

// claimLoginCheck reserves the login for one check. It waits for a running
// check to end and reports false when no check should run after all: ctx
// ended, the login is not due, or the check it waited for got no answer, so
// another one right behind it would not help.
func (q *quotaState) claimLoginCheck(ctx context.Context, key loginKey, dueOnly bool) (release func(), ok bool) {
	missesBefore, waited := 0, false
	for ctx.Err() == nil {
		q.mu.Lock()
		clock, running := q.logins[key], q.checking[key]
		if running == nil {
			if (dueOnly && time.Now().Before(clock.next())) || (waited && clock.misses > missesBefore) {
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
		missesBefore, waited = clock.misses, true
		select {
		case <-running:
		case <-ctx.Done():
		}
	}
	return nil, false
}

// logUnansweredCheck says that the check that started at at got no answer;
// it says nothing about an answered one.
func (q *quotaState) logUnansweredCheck(key loginKey, at time.Time) {
	q.mu.Lock()
	clock := q.logins[key]
	q.mu.Unlock()
	if clock.misses == 0 || !clock.at.Equal(at) {
		return
	}
	now := time.Now()
	attrs := []any{
		"harness", key.harness,
		"waited", now.Sub(at).Round(time.Millisecond),
		"unansweredInARow", clock.misses,
		"nextTryIn", max(clock.next().Sub(now), 0).Round(time.Second),
	}
	if key.home != "" {
		attrs = append(attrs, "home", key.home)
	}
	slog.Warn("daemon: login check got no answer", attrs...)
}
