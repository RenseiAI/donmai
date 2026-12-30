package daemon

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RenseiAI/donmai/agent"
	providerclaude "github.com/RenseiAI/donmai/provider/harness/claude"
	providercodex "github.com/RenseiAI/donmai/provider/harness/codex"
)

// fakeLogin stands in for one harness's provider process. Each read takes
// takes, or the whole time it is given when hang is set, then answers as
// scripted. It records when reads started and how many ran at once.
type fakeLogin struct {
	mu     sync.Mutex
	hang   bool // never answer
	refuse bool // answer with a rejected login
	// absent is what a Codex read reports when no provider was started
	// because the login has no login file.
	absent *providercodex.QuotaAndPrograms
	takes  time.Duration
	// unnamed is why a Claude read could not name the account; the usage
	// itself is read. unnamedRefused makes that a refusal.
	unnamed        string
	unnamedRefused bool
	// hangHomes are declared homes whose reads never answer.
	hangHomes map[string]bool
	reads     fakeReads
}

type fakeReads struct {
	starts        []time.Time
	homes         []string
	running, most int
}

func (f *fakeLogin) seen() fakeReads {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.reads
	out.starts, out.homes = slices.Clone(out.starts), slices.Clone(out.homes)
	return out
}

func (f *fakeLogin) set(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// read reports whether the read was answered.
func (f *fakeLogin) read(ctx context.Context, home string) (answered, refused bool) {
	f.mu.Lock()
	r := &f.reads
	r.starts = append(r.starts, time.Now())
	r.homes = append(r.homes, home)
	r.running++
	r.most = max(r.most, r.running)
	hang, refuse, takes := f.hang || f.hangHomes[home], f.refuse, f.takes
	f.mu.Unlock()
	defer f.set(func() { r.running-- })
	if hang {
		<-ctx.Done()
		return false, false
	}
	select {
	case <-time.After(takes):
		return true, refuse
	case <-ctx.Done():
		return false, false
	}
}

func (f *fakeLogin) limits(ctx context.Context, home string) agent.UsageLimits {
	answered, refused := f.read(ctx, home)
	if answered && !refused {
		return agent.MakeUsageLimits(agent.ISOTime(time.Now()), quotaTestWindows())
	}
	out := agent.MakeUnavailableUsageLimits(agent.ISOTime(time.Now()), agent.UsageUnavailableProbeFailed, "no answer")
	out.Unavailable.Answered = answered
	return out
}

func (f *fakeLogin) codex(ctx context.Context, home string) providercodex.QuotaAndPrograms {
	f.mu.Lock()
	absent := f.absent
	if absent != nil {
		f.reads.starts = append(f.reads.starts, time.Now())
	}
	f.mu.Unlock()
	if absent != nil {
		return *absent
	}
	return providercodex.QuotaAndPrograms{AccountID: "acct-codex", Plan: "plus", Limits: f.limits(ctx, home)}
}

func (f *fakeLogin) claude(ctx context.Context, home string) providerclaude.UsageRead {
	out := providerclaude.UsageRead{AccountID: "acct-claude", Limits: f.limits(ctx, home)}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.unnamed != "" {
		out.AccountID, out.Cause, out.LoginRefused = "", f.unnamed, f.unnamedRefused
	}
	return out
}

func (f *fakeLogin) muse(ctx context.Context) error {
	switch answered, refused := f.read(ctx, ""); {
	case !answered:
		return fmt.Errorf("%w: %w: no answer", agent.ErrProviderUnavailable, agent.ErrProbeUnfinished)
	case refused:
		return fmt.Errorf("%w: too old", agent.ErrProviderUnavailable)
	}
	return nil
}

// probe is the production periodic probe of the harness over the fake.
func (f *fakeLogin) probe(harness string, homes ...string) quotaProbeFunc {
	switch harness {
	case agent.UsageHarnessCodex:
		return codexQuotaProbe(f.codex, homes)
	case agent.UsageHarnessClaude:
		return claudeQuotaProbe(f.claude, homes, periodicLoginCheck)
	default:
		return museQuotaProbe(f.muse, periodicLoginCheck)
	}
}

// startsAfter is when each read started, counted from from.
func (f *fakeLogin) startsAfter(from time.Time) []time.Duration {
	var out []time.Duration
	for _, at := range f.seen().starts {
		out = append(out, at.Sub(from))
	}
	return out
}

func loginClockOf(q *quotaState, harness string) loginClock {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.logins[loginKey{harness: harness}]
}

func isolateLoginHomes(t *testing.T) {
	t.Helper()
	t.Setenv("CODEX_HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
}

// captureLoginLog collects the default logger's output for the test.
func captureLoginLog(t *testing.T) func() []string {
	t.Helper()
	var mu sync.Mutex
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}), nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		var lines []string
		for line := range strings.Lines(buf.String()) {
			if strings.Contains(line, "login check") {
				lines = append(lines, strings.TrimSpace(line))
			}
		}
		return lines
	}
}

type writerFunc func([]byte) (int, error)

func (w writerFunc) Write(p []byte) (int, error) { return w(p) }

var loginCheckHarnesses = []string{agent.UsageHarnessCodex, agent.UsageHarnessClaude, agent.UsageHarnessMuse}

// TestLoginCheck_VerifiedLoginIsRetriedUntilItAnswers drives the production
// loop of each harness on a fake clock: a login that was verified and then
// stops answering is tried again every minute for as long as it takes, one
// check at a time, and the published verdict keeps the time of the answered
// check throughout.
func TestLoginCheck_VerifiedLoginIsRetriedUntilItAnswers(t *testing.T) {
	isolateLoginHomes(t)
	for _, harness := range loginCheckHarnesses {
		t.Run(harness, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q, login, start := &quotaState{}, &fakeLogin{}, time.Now()
				poller := newQuotaPoller(q, map[string]quotaProbeFunc{harness: login.probe(harness)})
				poller.Start()
				defer poller.Stop()
				time.Sleep(time.Minute)
				answeredAt := login.seen().starts[0]
				login.set(func() { login.hang = true })
				time.Sleep(30 * time.Minute)
				want := []time.Duration{time.Second}
				for at := 5 * time.Minute; at <= 30*time.Minute; at += loginRetryInterval {
					want = append(want, at+time.Second) // the loop's first wait
				}
				if got := login.startsAfter(start); !slices.Equal(got, want) {
					t.Errorf("checks started at %v, want %v", got, want)
				}
				got := q.snapshot()
				if len(got) != 1 || got[0].AuthCheck == nil || !got[0].AuthCheck.OK || got[0].AuthCheck.CheckedAt != agent.ISOTime(answeredAt) {
					t.Errorf("snapshot = %+v, want the verdict answered at %v", got, answeredAt)
				}
				// An answer restores the normal interval.
				login.set(func() { login.hang = false; login.reads.starts = nil })
				time.Sleep(10 * time.Minute)
				if got := login.startsAfter(start); len(got) != 2 || got[1]-got[0] != 5*time.Minute {
					t.Errorf("checks after the login answers again started at %v, want two, five minutes apart", got)
				}
				if most := login.seen().most; most != 1 {
					t.Errorf("%d checks ran at once, want 1", most)
				}
			})
		})
	}
}

// TestLoginCheck_UnverifiedLoginBacksOff: a login without a good verdict is
// tried again a minute after each miss, three times, then at the normal
// interval: when it never answered, when its last answer was a refusal and
// when it went missing since it was verified.
func TestLoginCheck_UnverifiedLoginBacksOff(t *testing.T) {
	isolateLoginHomes(t)
	missing := agent.MakeUnavailableUsageLimits("", agent.UsageUnavailableProbeFailed, "no answer")
	for _, harness := range loginCheckHarnesses {
		for name, before := range map[string]func(*fakeLogin){
			"never answered": nil,
			"refused":        func(f *fakeLogin) { f.refuse = true },
			"missing": func(f *fakeLogin) {
				f.absent = &providercodex.QuotaAndPrograms{Limits: missing, LoginMissing: true}
			},
		} {
			if name == "missing" && harness != agent.UsageHarnessCodex {
				continue
			}
			t.Run(harness+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					q, login := &quotaState{}, &fakeLogin{}
					poller := newQuotaPoller(q, map[string]quotaProbeFunc{harness: login.probe(harness)})
					if before == nil {
						login.hang = true
					}
					poller.Start()
					defer poller.Stop()
					first := time.Second
					if before != nil {
						time.Sleep(time.Minute) // verified at 0:01
						login.set(func() { before(login) })
						time.Sleep(5 * time.Minute) // the other answer at 5:01
						login.set(func() { login.hang, login.absent, login.reads.starts = true, nil, nil })
						first = 4*time.Minute + time.Second
					}
					from := time.Now()
					time.Sleep(first + 14*time.Minute)
					var want []time.Duration
					for _, at := range []time.Duration{0, 1, 2, 3, 8, 13} {
						want = append(want, first+at*time.Minute)
					}
					if got := login.startsAfter(from); !slices.Equal(got, want) {
						t.Errorf("checks started at %v, want %v", got, want)
					}
				})
			})
		}
	}
}

// TestLoginCheck_StarvedHomesAreCheckedOneAtATime: however many homes of a
// harness get no answer, their retries never run at the same time, and each
// home keeps being tried.
func TestLoginCheck_StarvedHomesAreCheckedOneAtATime(t *testing.T) {
	isolateLoginHomes(t)
	homes := []string{normalizeProbeHome(t.TempDir()), normalizeProbeHome(t.TempDir())}
	for _, harness := range []string{agent.UsageHarnessCodex, agent.UsageHarnessClaude} {
		t.Run(harness, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q, login := &quotaState{}, &fakeLogin{}
				poller := newQuotaPoller(q, map[string]quotaProbeFunc{harness: login.probe(harness, homes...)})
				poller.Start()
				defer poller.Stop()
				time.Sleep(time.Minute)
				login.set(func() { login.hang, login.reads.homes = true, nil })
				time.Sleep(30 * time.Minute)
				reads := login.seen()
				if reads.most != 1 {
					t.Errorf("%d checks ran at once, want 1", reads.most)
				}
				for _, home := range append([]string{""}, homes...) {
					n := 0
					for _, read := range reads.homes {
						if read == home {
							n++
						}
					}
					// Three checks of 40 seconds each take two minutes a round.
					if n < 12 || n > 14 {
						t.Errorf("home %q was checked %d times in 26 minutes, want one check every two minutes", home, n)
					}
				}
			})
		})
	}
}

// TestLoginCheck_RejectedLoginKeepsTheInterval: a rejection is an answer.
func TestLoginCheck_RejectedLoginKeepsTheInterval(t *testing.T) {
	isolateLoginHomes(t)
	lines := captureLoginLog(t)
	for _, harness := range loginCheckHarnesses {
		t.Run(harness, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q, login, start := &quotaState{}, &fakeLogin{refuse: true}, time.Now()
				poller := newQuotaPoller(q, map[string]quotaProbeFunc{harness: login.probe(harness)})
				poller.Start()
				defer poller.Stop()
				time.Sleep(6 * time.Minute)
				if got, want := login.startsAfter(start), []time.Duration{time.Second, 5*time.Minute + time.Second}; !slices.Equal(got, want) {
					t.Errorf("checks started at %v, want %v", got, want)
				}
			})
		})
	}
	if got := lines(); len(got) != 0 {
		t.Errorf("answered checks logged %q, want nothing", got)
	}
}

// TestLoginCheck_SlowProviderDelaysNothingElse: while one harness's check
// waits out its limit, the other harnesses are checked on time and the
// heartbeat's snapshot is served.
func TestLoginCheck_SlowProviderDelaysNothingElse(t *testing.T) {
	isolateLoginHomes(t)
	synctest.Test(t, func(t *testing.T) {
		q, start := &quotaState{}, time.Now()
		logins, probes := map[string]*fakeLogin{}, map[string]quotaProbeFunc{}
		for _, harness := range loginCheckHarnesses {
			logins[harness] = &fakeLogin{hang: harness == agent.UsageHarnessCodex}
			probes[harness] = logins[harness].probe(harness)
		}
		poller := newQuotaPoller(q, probes)
		poller.Start()
		defer poller.Stop()
		time.Sleep(2 * time.Second)
		if logins[agent.UsageHarnessCodex].seen().running != 1 {
			t.Fatal("the slow check is not running")
		}
		if got := (&Daemon{quota: q}).QuotaSnapshot(); len(got) != 2 {
			t.Errorf("snapshot during a slow check = %+v, want the two other logins", got)
		}
		for _, harness := range loginCheckHarnesses {
			if got := logins[harness].startsAfter(start); !slices.Equal(got, []time.Duration{time.Second}) {
				t.Errorf("%s checks started at %v, want one at 1s", harness, got)
			}
		}
		// The check may use its whole limit, not only the first seconds.
		time.Sleep(quotaProbeTimeout - 2*time.Second)
		if logins[agent.UsageHarnessCodex].seen().running != 1 {
			t.Errorf("the slow check ended before its %v limit", quotaProbeTimeout)
		}
	})
}

// TestLoginCheck_ScanTakesTheRunningCheck: a scan that finds the periodic
// check of the same login running starts none of its own and is answered by
// that check's result, however little of the scan's limit is left.
func TestLoginCheck_ScanTakesTheRunningCheck(t *testing.T) {
	isolateLoginHomes(t)
	slot := buildCodexScanPlan(nil)[0]
	for _, tc := range []struct {
		name  string
		login *fakeLogin
		took  time.Duration
		want  string // the verdict's time, counted from the start
	}{
		{"answered", &fakeLogin{takes: 30 * time.Second}, 30 * time.Second, "1s"},
		{"unanswered", &fakeLogin{hang: true}, quotaProbeTimeout, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q, start := &quotaState{}, time.Now()
				poller := newQuotaPoller(q, map[string]quotaProbeFunc{agent.UsageHarnessCodex: tc.login.probe(agent.UsageHarnessCodex)})
				poller.Start()
				defer poller.Stop()
				// The running check ends a second before the scan's limit.
				time.Sleep(time.Second + tc.took - observationScanCheckTimeout + time.Second)
				if tc.login.seen().running != 1 {
					t.Fatal("no periodic check is running")
				}
				q.checkCodexSlot(t.Context(), tc.login.codex, slot, scanLoginCheck)
				if reads := tc.login.seen(); reads.most != 1 || len(reads.starts) != 1 || reads.running != 0 {
					t.Errorf("%d checks started, %d at once, %d still running; want the running one alone, waited for", len(reads.starts), reads.most, reads.running)
				}
				attempt, ok := q.codexSlotAttempt(slot.key)
				if !ok {
					t.Fatal("the scan returned before the running check recorded its result")
				}
				got := ""
				if attempt.auth != nil {
					at, _ := parseQuotaInstant(attempt.auth.CheckedAt)
					got = at.Sub(start).String()
				}
				if got != tc.want {
					t.Errorf("verdict checked at %q, want %q", got, tc.want)
				}
			})
		})
	}
}

// TestLoginCheck_CancelledCheckAnswersNoOneElse: a scan that waited for a
// check its caller cancelled runs its own.
func TestLoginCheck_CancelledCheckAnswersNoOneElse(t *testing.T) {
	isolateLoginHomes(t)
	synctest.Test(t, func(t *testing.T) {
		q, first, second := &quotaState{}, &fakeLogin{hang: true}, &fakeLogin{}
		slot := codexScanSlot{isDefault: true}
		ctx, cancel := context.WithCancel(t.Context())
		go q.checkCodexSlot(ctx, first.codex, slot, scanLoginCheck)
		synctest.Wait()
		time.AfterFunc(5*time.Second, cancel)
		q.checkCodexSlot(t.Context(), second.codex, slot, scanLoginCheck)
		if got := len(second.seen().starts); got != 1 {
			t.Errorf("%d checks started after the cancelled one, want 1", got)
		}
	})
}

// TestLoginCheck_MissedScanKeepsAFreshVerdict: a scan's check that gets no
// answer leaves a declared home's fresh result alone and brings the next
// periodic check forward; a result too old to count is replaced.
func TestLoginCheck_MissedScanKeepsAFreshVerdict(t *testing.T) {
	isolateLoginHomes(t)
	for _, slot := range []codexScanSlot{{isDefault: true}, {key: "/declared", dir: "/declared"}} {
		synctest.Test(t, func(t *testing.T) {
			q, login := &quotaState{}, &fakeLogin{}
			scan := func() codexSlotAttempt {
				q.checkCodexSlot(t.Context(), login.codex, slot, scanLoginCheck)
				attempt, _ := q.codexSlotAttempt(slot.key)
				return attempt
			}
			answered := scan()
			if answered.auth == nil || !answered.auth.OK || len(answered.limits.Windows) == 0 {
				t.Fatalf("first scan = %+v, want a verified login", answered)
			}
			login.set(func() { login.hang = true })
			time.Sleep(quotaConsumerFreshnessTTL - time.Second)
			missedAt := time.Now()
			if got := scan(); got.auth == nil || *got.auth != *answered.auth || len(got.limits.Windows) != len(answered.limits.Windows) {
				t.Errorf("home %q after a missed scan = %+v, want %+v", slot.key, got, answered)
			}
			key := loginKey{agent.UsageHarnessCodex, slot.key}
			q.mu.Lock()
			next := q.logins[key].next()
			q.mu.Unlock()
			if want := missedAt.Add(loginRetryInterval); !next.Equal(want) {
				t.Errorf("home %q: next check at %v, want %v", slot.key, next, want)
			}
			if got := scan(); got.auth != nil || got.limits.Unavailable == nil {
				t.Errorf("home %q: a missed scan kept a stale result: %+v", slot.key, got)
			}
		})
	}
}

// TestLoginCheck_MissedPeriodicChecksKeepAFreshVerdict: a declared home that
// stops answering keeps its last result, under the time it was given, while
// that is fresh. The first miss after that replaces it.
func TestLoginCheck_MissedPeriodicChecksKeepAFreshVerdict(t *testing.T) {
	isolateLoginHomes(t)
	home := normalizeProbeHome(t.TempDir())
	for _, harness := range []string{agent.UsageHarnessCodex, agent.UsageHarnessClaude} {
		t.Run(harness, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q, login := &quotaState{}, &fakeLogin{}
				result := func() (*agent.UsageAuthCheck, agent.UsageLimits) {
					if harness == agent.UsageHarnessCodex {
						attempt, _ := q.codexSlotAttempt(home)
						return attempt.auth, attempt.limits
					}
					attempt, _ := q.claudeSlotAttempt(home)
					return attempt.auth, attempt.limits
				}
				misses := func() int {
					q.mu.Lock()
					defer q.mu.Unlock()
					return q.logins[loginKey{harness, home}].misses
				}
				poller := newQuotaPoller(q, map[string]quotaProbeFunc{harness: login.probe(harness, home)})
				poller.Start()
				defer poller.Stop()
				time.Sleep(time.Minute)
				answered, limits := result()
				if answered == nil || !answered.OK || len(limits.Windows) == 0 {
					t.Fatalf("first check = %+v, %+v, want a verified login", answered, limits)
				}
				login.set(func() { login.hangHomes = map[string]bool{home: true} })
				time.Sleep(quotaConsumerFreshnessTTL - time.Minute)
				if got, want := misses(), 5; got != want { // from 5:01 to 9:01
					t.Fatalf("%d misses in a row, want %d", got, want)
				}
				if auth, got := result(); auth == nil || *auth != *answered || got.CheckedAt != limits.CheckedAt || len(got.Windows) != len(limits.Windows) {
					t.Errorf("after the misses = %+v, %+v, want %+v, %+v", auth, got, answered, limits)
				}
				time.Sleep(time.Minute)
				if got, want := misses(), 6; got != want {
					t.Fatalf("%d misses in a row, want %d", got, want)
				}
				if auth, got := result(); auth != nil || got.Unavailable == nil {
					t.Errorf("a missed check kept a stale result: %+v, %+v", auth, got)
				}
			})
		})
	}
}

// TestLoginCheck_UnnamedAccountKeepsAFreshVerdict: a login whose usage was read
// but whose account name was not keeps its fresh result under the time it was
// given, is tried again soon and is logged with the cause. A declared home's old
// result is replaced, and so is a fresh one when the login check refused. The
// default login's usage stays published with the account it was read for.
func TestLoginCheck_UnnamedAccountKeepsAFreshVerdict(t *testing.T) {
	isolateLoginHomes(t)
	lines := captureLoginLog(t)
	home := normalizeProbeHome(t.TempDir())
	const cause = "the login status read reached its time limit"
	for name, refused := range map[string]bool{"no answer": false, "refused": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				before := len(lines())
				q, login := &quotaState{}, &fakeLogin{}
				poller := newQuotaPoller(q, map[string]quotaProbeFunc{agent.UsageHarnessClaude: login.probe(agent.UsageHarnessClaude, home)})
				poller.Start()
				defer poller.Stop()
				time.Sleep(time.Minute)
				defaultHome := buildClaudeScanPlan(nil)[0].key
				answered := map[string]claudeSlotAttempt{}
				for _, key := range []string{defaultHome, home} {
					first, _ := q.claudeSlotAttempt(key)
					if first.auth == nil || !first.auth.OK || first.accountID == "" {
						t.Fatalf("first check of %q = %+v, want a verified login", key, first)
					}
					answered[key] = first
				}
				published := q.snapshot()
				if len(published) != 1 || published[0].ID != "acct-claude" {
					t.Fatalf("published %+v, want the default login's account", published)
				}
				login.set(func() { login.unnamed, login.unnamedRefused = cause, refused })
				time.Sleep(5*time.Minute - 30*time.Second)
				for key, first := range answered {
					got, _ := q.claudeSlotAttempt(key)
					if kept := got.auth != nil && got.at.Equal(first.at) && got.accountID == first.accountID; kept == refused {
						t.Errorf("%q after an unnamed read = %+v, want the result of %v kept: %v", key, got, first.at, !refused)
					}
				}
				for _, key := range []string{"", home} {
					q.mu.Lock()
					clock := q.logins[loginKey{agent.UsageHarnessClaude, key}]
					q.mu.Unlock()
					if clock.misses != 1 || clock.next().Sub(clock.at) != loginRetryInterval {
						t.Errorf("clock of %q = %+v, want one miss and a retry after %v", key, clock, loginRetryInterval)
					}
				}
				logged := lines()[before:]
				if len(logged) != 2 || strings.Contains(logged[0], home) || !strings.Contains(logged[1], home) ||
					!strings.Contains(logged[0], "cause=\""+cause+"\"") || !strings.Contains(logged[1], "cause=\""+cause+"\"") {
					t.Errorf("log = %q, want one line with the cause for each login", logged)
				}
				time.Sleep(6 * time.Minute)
				if got, _ := q.claudeSlotAttempt(home); got.auth != nil || got.limits.Unavailable == nil {
					t.Errorf("unnamed reads kept an old result: %+v", got)
				}
				if got := q.snapshot(); !reflect.DeepEqual(got, published) {
					t.Errorf("published %+v, want %+v", got, published)
				}
			})
		})
	}
}

// TestLoginCheck_MissingLoginIsLoggedOnce: a login without a login file is
// checked at the normal interval and logged once until it changes, never as
// a check that got no answer.
func TestLoginCheck_MissingLoginIsLoggedOnce(t *testing.T) {
	isolateLoginHomes(t)
	lines := captureLoginLog(t)
	notLoggedIn := agent.MakeUnavailableUsageLimits("", agent.UsageUnavailableProbeFailed, providercodex.NotLoggedInMessage)
	notLoggedIn.Unavailable.Answered = true
	for name, limits := range map[string]agent.UsageLimits{
		"no login file": notLoggedIn,
		"no home":       agent.MakeUnavailableUsageLimits("", agent.UsageUnavailableProbeFailed, "no answer"),
	} {
		synctest.Test(t, func(t *testing.T) {
			before := len(lines())
			absent := &providercodex.QuotaAndPrograms{Limits: limits, LoginMissing: true}
			q, login, start := &quotaState{}, &fakeLogin{absent: absent}, time.Now()
			poller := newQuotaPoller(q, map[string]quotaProbeFunc{agent.UsageHarnessCodex: login.probe(agent.UsageHarnessCodex)})
			poller.Start()
			defer poller.Stop()
			wantLines := func(n int, when string) {
				t.Helper()
				got := lines()[before:]
				if len(got) != n {
					t.Fatalf("%s: log %s = %q, want %d lines", name, when, got, n)
				}
				for _, line := range got {
					if !strings.Contains(line, "found no login") || !strings.Contains(line, "harness=codex") {
						t.Errorf("%s: log line %q does not say that codex has no login", name, line)
					}
				}
			}
			time.Sleep(12 * time.Minute)
			if got, want := login.startsAfter(start), []time.Duration{time.Second, 5*time.Minute + time.Second, 10*time.Minute + time.Second}; !slices.Equal(got, want) {
				t.Errorf("%s: checks started at %v, want %v", name, got, want)
			}
			if got := q.snapshot(); len(got) != 0 {
				t.Errorf("%s: snapshot = %+v, want no entry for a login never seen", name, got)
			}
			wantLines(1, "while the login is missing")
			login.set(func() { login.absent = nil })
			time.Sleep(5 * time.Minute)
			wantLines(1, "after the login appeared")
			login.set(func() { login.absent = absent })
			time.Sleep(10 * time.Minute)
			wantLines(2, "after it went missing again")
		})
	}
}

// TestLoginCheck_MissingClaudeHomeIsNoMissedAnswer: a declared Claude home
// that does not exist starts no quick retries and is logged once.
func TestLoginCheck_MissingClaudeHomeIsNoMissedAnswer(t *testing.T) {
	isolateLoginHomes(t)
	lines := captureLoginLog(t)
	home := normalizeProbeHome(t.TempDir()) + "/gone"
	synctest.Test(t, func(t *testing.T) {
		q, login := &quotaState{}, &fakeLogin{}
		read := func(ctx context.Context, dir string) providerclaude.UsageRead {
			if dir == home {
				login.set(func() { login.reads.homes = append(login.reads.homes, dir) })
				return providerclaude.UsageRead{Limits: agent.MakeUnavailableUsageLimits("", agent.UsageUnavailableProbeFailed, "no answer")}
			}
			return login.claude(ctx, "")
		}
		poller := newQuotaPoller(q, map[string]quotaProbeFunc{agent.UsageHarnessClaude: claudeQuotaProbe(read, []string{home}, periodicLoginCheck)})
		poller.Start()
		defer poller.Stop()
		time.Sleep(7 * time.Minute)
		if got, want := login.seen().homes, []string{"", home, "", home}; !slices.Equal(got, want) {
			t.Errorf("checked homes %q, want %q", got, want)
		}
	})
	if got := lines(); len(got) != 1 || !strings.Contains(got[0], "found no login") {
		t.Errorf("log = %q, want one line saying that there is no login", got)
	}
}

// TestLoginCheck_ScanWaitsForARunningCheck: the production scan starts no
// check of a login that is being checked, and still ends by its limit.
func TestLoginCheck_ScanWaitsForARunningCheck(t *testing.T) {
	isolateLoginHomes(t)
	const missing = "/nonexistent-provider-binary"
	d := New(Options{QuotaProbeBinaries: map[string]string{
		agent.UsageHarnessCodex: missing, agent.UsageHarnessClaude: missing, agent.UsageHarnessMuse: missing,
	}})
	synctest.Test(t, func(t *testing.T) {
		for _, harness := range loginCheckHarnesses {
			release, ok := d.quota.claimLoginCheck(t.Context(), loginKey{harness: harness}, true)
			if !ok {
				t.Fatalf("%s: a login never checked is not due", harness)
			}
			defer release()
		}
		start := time.Now()
		if _, err := d.scanObservationsProduction(t.Context(), observationScanKindTimeout); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(start); took != observationScanCheckTimeout {
			t.Errorf("scan took %v, want %v", took, observationScanCheckTimeout)
		}
		if len(d.quota.logins) != 0 {
			t.Errorf("scan checked logins that were being checked: %+v", d.quota.logins)
		}
	})
}

// TestLoginCheck_DeclaredHomesKeepTheirOwnClock: a declared home that got no
// answer is tried again without checking the answered default again, and a
// home the poller does not check never keeps its harness due.
func TestLoginCheck_DeclaredHomesKeepTheirOwnClock(t *testing.T) {
	isolateLoginHomes(t)
	home := normalizeProbeHome(t.TempDir())
	for _, harness := range []string{agent.UsageHarnessCodex, agent.UsageHarnessClaude} {
		t.Run(harness, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q, login := &quotaState{}, &fakeLogin{hangHomes: map[string]bool{home: true}}
				q.mu.Lock()
				unanswered := agent.MakeUnavailableUsageLimits("", agent.UsageUnavailableProbeFailed, "")
				q.noteLoginCheck(loginKey{harness, "/elsewhere"}, &unanswered, time.Now())
				q.mu.Unlock()
				poller := newQuotaPoller(q, map[string]quotaProbeFunc{harness: login.probe(harness, home)})
				poller.Start()
				defer poller.Stop()
				time.Sleep(2 * time.Minute)
				if want := []string{"", home, home}; !slices.Equal(login.seen().homes, want) {
					t.Errorf("checked homes %q, want %q", login.seen().homes, want)
				}
				if due := q.quotaProbeDueAt(harness, time.Now()); due.IsZero() {
					t.Error("a home the poller does not check keeps the harness due")
				}
			})
		})
	}
}

// TestLoginCheck_LogsWhatGotNoAnswer: one line per unanswered check names
// the harness, the wait and the next try; a check the daemon cancelled is
// neither logged nor recorded.
func TestLoginCheck_LogsWhatGotNoAnswer(t *testing.T) {
	isolateLoginHomes(t)
	lines := captureLoginLog(t)
	for _, harness := range loginCheckHarnesses {
		synctest.Test(t, func(t *testing.T) {
			before := len(lines())
			q, login := &quotaState{}, &fakeLogin{hang: true}
			poller := newQuotaPoller(q, map[string]quotaProbeFunc{harness: login.probe(harness)})
			poller.Start()
			time.Sleep(time.Second + quotaProbeTimeout + time.Second)
			got := lines()[before:]
			if len(got) != 1 {
				t.Fatalf("%s: log = %q, want one line", harness, got)
			}
			for _, want := range []string{"level=WARN", "harness=" + harness, `cause="the check reached its time limit"`, "waited=40s", "nextTryIn=20s"} {
				if !strings.Contains(got[0], want) {
					t.Errorf("%s: log line %q lacks %q", harness, got[0], want)
				}
			}
			time.Sleep(30 * time.Second) // inside the retry
			clock := loginClockOf(q, harness)
			poller.Stop()
			synctest.Wait()
			if reads := login.seen(); len(reads.starts) != 2 || reads.running != 0 {
				t.Fatalf("%s: %d checks started, %d running, want the retry started and stopped", harness, len(reads.starts), reads.running)
			}
			if got := lines()[before:]; len(got) != 1 {
				t.Errorf("%s: log after a cancelled check = %q, want no second line", harness, got)
			}
			if after := loginClockOf(q, harness); after != clock {
				t.Errorf("%s: a cancelled check moved the clock from %+v to %+v", harness, clock, after)
			}
		})
	}
}
