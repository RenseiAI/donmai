package daemon

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/RenseiAI/donmai/agent"
	providercodex "github.com/RenseiAI/donmai/provider/harness/codex"
)

// fakeLogin stands in for one harness's provider process. Each read takes
// takes, or the whole time it is given when hang is set, then answers as
// scripted. It records when reads started and how many ran at once.
type fakeLogin struct {
	mu     sync.Mutex
	hang   bool // never answer
	refuse bool // answer with a rejected login
	takes  time.Duration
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
	return providercodex.QuotaAndPrograms{AccountID: "acct-codex", Plan: "plus", Limits: f.limits(ctx, home)}
}

func (f *fakeLogin) claude(ctx context.Context, home string) (string, agent.UsageLimits) {
	return "acct-claude", f.limits(ctx, home)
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

// TestLoginCheck_UnansweredIsRetriedThenBacksOff drives the production loop
// of each harness on a fake clock: a login that answered and then stops
// answering is tried again a minute after each miss, three times, then at
// the normal interval, and the published verdict keeps the time of the
// answered check throughout.
func TestLoginCheck_UnansweredIsRetriedThenBacksOff(t *testing.T) {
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
				time.Sleep(18 * time.Minute)
				want := []time.Duration{0, 5 * time.Minute, 6 * time.Minute, 7 * time.Minute, 8 * time.Minute, 13 * time.Minute, 18 * time.Minute}
				for i := range want {
					want[i] += time.Second // the loop's first wait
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

// TestLoginCheck_NeverOverlaps: a scan that finds the periodic check of the
// same login running waits for it, then reads afresh; behind a check that
// got no answer it starts nothing more.
func TestLoginCheck_NeverOverlaps(t *testing.T) {
	isolateLoginHomes(t)
	codexSlot := codexScanSlot{isDefault: true}
	for _, tc := range []struct {
		name   string
		login  *fakeLogin
		scanAt time.Duration
		want   int
	}{
		{"answered", &fakeLogin{takes: 5 * time.Second}, 2 * time.Second, 2},
		{"unanswered", &fakeLogin{hang: true}, quotaProbeTimeout - 10*time.Second, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				q := &quotaState{}
				poller := newQuotaPoller(q, map[string]quotaProbeFunc{agent.UsageHarnessCodex: tc.login.probe(agent.UsageHarnessCodex)})
				poller.Start()
				defer poller.Stop()
				time.Sleep(tc.scanAt)
				if tc.login.seen().running != 1 {
					t.Fatal("no periodic check is running")
				}
				q.checkCodexSlot(t.Context(), tc.login.codex, codexSlot, scanLoginCheck)
				reads := tc.login.seen()
				if reads.most != 1 {
					t.Errorf("%d checks of one login ran at once", reads.most)
				}
				if got := len(reads.starts); got != tc.want {
					t.Errorf("%d checks started, want %d", got, tc.want)
				}
			})
		})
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
			for _, want := range []string{"level=WARN", "harness=" + harness, "waited=40s", "nextTryIn=20s"} {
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
