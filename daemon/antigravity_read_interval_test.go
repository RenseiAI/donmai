package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
)

// agyItem is the Antigravity login's policy item, enabled or not, with the
// given usageReadIntervalSeconds JSON value ("" leaves the field out).
func agyItem(enabled bool, interval string) string {
	item := `{"kind":"subscription-login","slot":"default","harness":"antigravity","enabled":` + strconv.FormatBool(enabled)
	if interval != "" {
		item += `,"usageReadIntervalSeconds":` + interval
	}
	return item + `}`
}

// TestComputeAntigravityReadInterval covers every rule of the interval in
// force: the pushed interval among enabling registrations, the host's say
// over it, and the host value alone when nothing is pushed.
func TestComputeAntigravityReadInterval(t *testing.T) {
	t.Parallel()
	on := func(s int64) antigravityGovernedPolicy {
		return antigravityGovernedPolicy{enabled: true, intervalSeconds: s}
	}
	off := func(s int64) antigravityGovernedPolicy { return antigravityGovernedPolicy{intervalSeconds: s} }
	host := func(s int64) *int64 { return &s }
	for _, tc := range []struct {
		name          string
		governed      []antigravityGovernedPolicy
		neverGoverned int
		host          *int64
		want          int64
		wantSource    string
	}{
		{name: "no registration, host absent"},
		{name: "no registration, host 0", host: host(0), wantSource: "host"},
		{name: "no registration, host 600", host: host(600), want: 600, wantSource: "host"},
		{name: "never governed, host absent", neverGoverned: 1},
		{name: "never governed, host 900", neverGoverned: 1, host: host(900), want: 900, wantSource: "host"},
		{name: "never governed beside one enabling without a value, host 900", governed: []antigravityGovernedPolicy{on(0)}, neverGoverned: 1, host: host(900), want: 900, wantSource: "host"},
		{name: "all governed, none states a value, host 900", governed: []antigravityGovernedPolicy{on(0), off(0)}, host: host(900)},
		{name: "all governed, none states a value, host absent", governed: []antigravityGovernedPolicy{on(0)}},
		{name: "all governed, none states a value, host 0", governed: []antigravityGovernedPolicy{on(0)}, host: host(0)},
		{name: "one enabling with a value", governed: []antigravityGovernedPolicy{on(3600)}, want: 3600, wantSource: "policy"},
		{name: "two enabling, the longest wins", governed: []antigravityGovernedPolicy{on(3600), on(7200)}, want: 7200, wantSource: "policy"},
		{name: "one enabling with a value, one enabling without", governed: []antigravityGovernedPolicy{on(0), on(3600)}, want: 3600, wantSource: "policy"},
		{name: "a value on a disabled item is ignored", governed: []antigravityGovernedPolicy{off(7200), on(3600)}, want: 3600, wantSource: "policy"},
		{name: "only a disabled item states a value, all governed, host 600", governed: []antigravityGovernedPolicy{off(7200), on(0)}, host: host(600)},
		{name: "only a disabled item states a value, never governed, host 600", governed: []antigravityGovernedPolicy{off(7200)}, neverGoverned: 1, host: host(600), want: 600, wantSource: "host"},
		{name: "pushed, host 0 switches it off", governed: []antigravityGovernedPolicy{on(3600)}, host: host(0), wantSource: "host"},
		{name: "pushed, host shorter: never sped up", governed: []antigravityGovernedPolicy{on(3600)}, host: host(1800), want: 3600, wantSource: "policy"},
		{name: "pushed, host longer slows it", governed: []antigravityGovernedPolicy{on(3600)}, host: host(7200), want: 7200, wantSource: "host"},
		{name: "pushed, host equal", governed: []antigravityGovernedPolicy{on(3600)}, host: host(3600), want: 3600, wantSource: "policy"},
		{name: "pushed beside a never-governed registration", governed: []antigravityGovernedPolicy{on(3600)}, neverGoverned: 1, want: 3600, wantSource: "policy"},
		{name: "pushed below the floor counts for nothing", governed: []antigravityGovernedPolicy{on(299)}},
		{name: "host below the floor counts as absent", host: host(299)},
	} {
		got, source := computeAntigravityReadInterval(tc.governed, tc.neverGoverned, tc.host)
		if got != tc.want || source != tc.wantSource {
			t.Errorf("%s: interval = %d %q, want %d %q", tc.name, got, source, tc.want, tc.wantSource)
		}
	}
}

// TestDecodeObservationPolicy_UsageReadInterval: the field is kept only on
// the Antigravity login's item and only when valid. Any other value is
// treated as absent, and the push never fails for it: the rest applies.
func TestDecodeObservationPolicy_UsageReadInterval(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		items string
		want  int64
	}{
		{name: "valid", items: agyItem(true, "3600"), want: 3600},
		{name: "the floor", items: agyItem(true, "300"), want: 300},
		{name: "the maximum", items: agyItem(true, strconv.FormatInt(antigravityMaxReadIntervalSeconds, 10)), want: antigravityMaxReadIntervalSeconds},
		{name: "absent", items: agyItem(true, "")},
		{name: "null", items: agyItem(true, "null")},
		{name: "zero", items: agyItem(true, "0")},
		{name: "299", items: agyItem(true, "299")},
		{name: "one", items: agyItem(true, "1")},
		{name: "negative", items: agyItem(true, "-600")},
		{name: "above the maximum", items: agyItem(true, strconv.FormatInt(antigravityMaxReadIntervalSeconds+1, 10))},
		{name: "beyond 64 bits", items: agyItem(true, "100000000000000000000000")},
		{name: "fraction", items: agyItem(true, "600.5")},
		{name: "exponent", items: agyItem(true, "6e2")},
		{name: "string", items: agyItem(true, `"600"`)},
		{name: "object", items: agyItem(true, `{"seconds":600}`)},
		{name: "on a disabled item it is kept and the interval rule ignores it", items: agyItem(false, "3600"), want: 3600},
		{name: "on a codex item", items: `{"kind":"subscription-login","slot":"default","harness":"codex","enabled":true,"usageReadIntervalSeconds":3600}`},
		{name: "on a claude item", items: `{"kind":"subscription-login","slot":"default","harness":"claude","enabled":true,"usageReadIntervalSeconds":3600}`},
		{name: "on another Antigravity slot", items: `{"kind":"subscription-login","slot":"0123456789abcdef","harness":"antigravity","enabled":true,"usageReadIntervalSeconds":3600}`},
	} {
		// The rest of the push is another harness's item.
		rest, restSlot := codexOn, codexSlot
		if strings.Contains(tc.items, `"harness":"codex"`) {
			rest, restSlot = claudeOn, claudeSlot
		}
		raw := json.RawMessage(`{"version":1,"items":[` + rest + `,` + tc.items + `]}`)
		items, err := decodeObservationPolicy(raw)
		if err != nil {
			t.Errorf("%s: decode failed: %v", tc.name, err)
			continue
		}
		if got := items[restSlot]; !got.Enabled {
			t.Errorf("%s: the rest of the push did not apply: %v = %+v", tc.name, restSlot, got)
		}
		if len(items) != 2 {
			t.Errorf("%s: decoded %d items, want 2", tc.name, len(items))
		}
		for key, item := range items {
			want := int64(0)
			if key == antigravityItemKey {
				want = tc.want
			}
			if item.UsageReadIntervalSeconds != want {
				t.Errorf("%s: %v interval = %d, want %d", tc.name, key, item.UsageReadIntervalSeconds, want)
			}
		}
		// Through the heartbeat lane the push is acknowledged, never failed.
		d := &Daemon{}
		apply := d.ApplyObservationMutations("tenant-a")
		applied, failures := apply(context.Background(), []PendingMutation{{ID: "p", Op: observationsPolicyOp, Params: raw}})
		if len(failures) != 0 || len(applied) != 1 {
			t.Errorf("%s: applied %v failures %v, want the push applied", tc.name, applied, failures)
		}
		if eff, pushed := d.effectiveObservationPolicy("tenant-a", restSlot); !pushed || !eff.Enabled {
			t.Errorf("%s: %v after the push = %+v pushed %v", tc.name, restSlot, eff, pushed)
		}
	}
}

// TestObservationPolicy_ReadIntervalSurvivesRestart: the field is part of
// the persisted last-applied policy, so a restarted daemon computes the
// interval from it without a new push; a file written before the field
// existed loads as before.
func TestObservationPolicy_ReadIntervalSurvivesRestart(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	opts := Options{ObservationPolicyDir: dir}
	before := New(opts)
	pushPolicy(t, before, "tenant-a", codexOn+","+agyItem(true, "3600"))
	if got, source := before.antigravityReadIntervalInForce(); got != 3600 || source != "policy" {
		t.Fatalf("before restart interval = %d %q, want 3600 policy", got, source)
	}
	after := New(opts)
	if got, source := after.antigravityReadIntervalInForce(); got != 3600 || source != "policy" {
		t.Fatalf("after restart interval = %d %q, want 3600 policy from the persisted push", got, source)
	}
	if got := after.antigravityReadInterval(); got != time.Hour {
		t.Fatalf("after restart the poller's interval = %v, want 1h", got)
	}

	old := t.TempDir()
	if err := os.WriteFile(filepath.Join(old, observationPolicyFileName("tenant-a")),
		[]byte(`{"version":1,"items":[`+codexOn+`,`+agyItem(true, "")+`]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded := New(Options{ObservationPolicyDir: old})
	if eff, pushed := loaded.effectiveObservationPolicy("tenant-a", antigravityItemKey); !pushed || !eff.Enabled || eff.UsageReadIntervalSeconds != 0 {
		t.Fatalf("an older policy file loads as %+v pushed %v, want the item enabled with no interval", eff, pushed)
	}
	if eff, _ := loaded.effectiveObservationPolicy("tenant-a", codexSlot); !eff.Enabled || eff.GuardPercent != 20 {
		t.Fatalf("an older policy file's codex item = %+v", eff)
	}
	if got, source := loaded.antigravityReadIntervalInForce(); got != 0 || source != "" {
		t.Fatalf("an older policy file gives interval %d %q, want none", got, source)
	}
}

// TestAntigravityHarnessConfig_ReadIntervalPresence: daemon.yaml tells an
// absent key from an explicit 0, refuses 299, and a rewrite keeps an
// explicit 0.
func TestAntigravityHarnessConfig_ReadIntervalPresence(t *testing.T) {
	t.Parallel()
	const head = "machine:\n  id: m\norchestrator:\n  url: https://example.test\n"
	for _, tc := range []struct {
		name, body string
		want       *int64
		wantErr    bool
	}{
		{name: "absent", body: ""},
		{name: "absent under harness", body: "harness:\n  antigravity:\n    binaryPath: /usr/local/bin/agy\n"},
		{name: "null", body: "harness:\n  antigravity:\n    usageReadIntervalSeconds: null\n"},
		{name: "zero", body: "harness:\n  antigravity:\n    usageReadIntervalSeconds: 0\n", want: new(int64)},
		{name: "300", body: "harness:\n  antigravity:\n    usageReadIntervalSeconds: 300\n", want: func() *int64 { v := int64(300); return &v }()},
		{name: "299", body: "harness:\n  antigravity:\n    usageReadIntervalSeconds: 299\n", wantErr: true},
	} {
		path := filepath.Join(t.TempDir(), "daemon.yaml")
		if err := os.WriteFile(path, []byte(head+tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig(path)
		if tc.wantErr {
			if err == nil {
				t.Errorf("%s: loaded, want refused", tc.name)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		got := cfg.Harness.Antigravity.UsageReadIntervalSeconds
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%s: usageReadIntervalSeconds = %v, want %v", tc.name, got, tc.want)
		}
		// A rewrite keeps exactly what was there: an explicit 0 stays 0,
		// an absent key stays absent.
		if err := WriteConfig(path, cfg); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(path) //nolint:gosec // G304: the test's own temp file.
		if err != nil {
			t.Fatal(err)
		}
		if has := strings.Contains(string(raw), "usageReadIntervalSeconds"); has != (tc.want != nil) {
			t.Errorf("%s: rewritten file carries the key = %v, want %v:\n%s", tc.name, has, tc.want != nil, raw)
		}
		reloaded, err := LoadConfig(path)
		if err != nil {
			t.Fatalf("%s: reload: %v", tc.name, err)
		}
		again := reloaded.Harness.Antigravity.UsageReadIntervalSeconds
		if (again == nil) != (tc.want == nil) || (again != nil && *again != *tc.want) {
			t.Errorf("%s: after a rewrite usageReadIntervalSeconds = %v, want %v", tc.name, again, tc.want)
		}
	}
	// The daemon's config copy does not share the host value.
	zero := int64(0)
	d := &Daemon{config: &Config{Harness: HarnessConfig{Antigravity: AntigravityHarnessConfig{UsageReadIntervalSeconds: &zero}}}}
	*d.Config().Harness.Antigravity.UsageReadIntervalSeconds = 600
	if zero != 0 {
		t.Error("a change to Config()'s copy reached the daemon's host value")
	}
}

// pollerAt is a poller over d's Antigravity probe whose wait began ago, on
// the interval in force now, as Start would leave it.
func pollerAt(d *Daemon, ago time.Duration) *quotaPoller {
	p := newQuotaPoller(d.quota, d.quotaProbes())
	p.antigravityInterval = d.antigravityReadInterval
	p.antigravityFrom = time.Now().Add(-ago)
	p.antigravityScheduled = d.antigravityReadInterval()
	return p
}

// elapse moves the poller's wait and the recorded reads back by by, as if
// that much time had passed.
func elapse(d *Daemon, p *quotaPoller, by time.Duration) {
	p.antigravityFrom = p.antigravityFrom.Add(-by)
	d.quota.mu.Lock()
	defer d.quota.mu.Unlock()
	for _, at := range []*time.Time{&d.quota.antigravity.startedAt, &d.quota.antigravity.askedAt} {
		if !at.IsZero() {
			*at = at.Add(-by)
		}
	}
}

// pollOnce runs one poller tick and returns how many times the program ran.
func pollOnce(t *testing.T, d *Daemon, p *quotaPoller, program string) int {
	t.Helper()
	before := len(antigravityRunPIDs(t, program))
	p.untilNextDue(agent.UsageHarnessAntigravity, time.Now())
	p.probeDue(context.Background(), agent.UsageHarnessAntigravity)
	d.antigravityRuns.wg.Wait()
	return len(antigravityRunPIDs(t, program)) - before
}

// TestAntigravityReadInterval_PushNeverStartsARead: a push that sets or
// shortens the interval never makes a read due by itself, never inside the
// five-minute gap of the last program start, and the new interval applies
// from the moment the poller sees it.
func TestAntigravityReadInterval_PushNeverStartsARead(t *testing.T) {
	home, _ := antigravityHome(t)
	t.Setenv("HOME", home)
	t.Setenv("TMPDIR", t.TempDir())
	for _, tc := range []struct {
		name string
		// first is the interval pushed before the poller's wait began
		// ("" for none), then is the push under test.
		first, then string
		// waited is how long ago the wait began; lastStart how long ago the
		// program last started (zero: never).
		waited, lastStart time.Duration
		// after is how long after the push the poller looks again, inside
		// the new interval.
		after time.Duration
		next  time.Duration
	}{
		{name: "a first interval pushed", then: "300", waited: 24 * time.Hour, after: 4 * time.Minute, next: 5 * time.Minute},
		{name: "a shorter interval pushed", first: "14400", then: "3600", waited: 3 * time.Hour, lastStart: 2 * time.Hour, after: 59 * time.Minute, next: time.Hour},
		{name: "a shorter interval pushed just after a read", first: "3600", then: "300", waited: 3 * time.Hour, lastStart: 2 * time.Minute, after: 4 * time.Minute, next: 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			program, _ := fakeAntigravity(t, antigravitySignedIn, 0, false)
			d := antigravityDaemon(program)
			t.Cleanup(d.stopAntigravityReads)
			pushPolicy(t, d, "tenant-a", agyItem(true, tc.first))
			p := pollerAt(d, tc.waited)
			if tc.lastStart > 0 {
				d.quota.setAntigravityStarted(time.Now().Add(-tc.lastStart))
			}
			if n := pollOnce(t, d, p, program); n != 0 {
				t.Fatalf("before the push the poller ran the program %d times, want 0", n)
			}
			pushPolicy(t, d, "tenant-a", agyItem(true, tc.then))
			if n := pollOnce(t, d, p, program); n != 0 {
				t.Fatalf("the push alone ran the program %d times, want 0", n)
			}
			elapse(d, p, tc.after)
			if n := pollOnce(t, d, p, program); n != 0 {
				t.Fatalf("%v after the push the program ran %d times, want 0 before one new interval", tc.after, n)
			}
			elapse(d, p, tc.next-tc.after)
			if n := pollOnce(t, d, p, program); n != 1 {
				t.Fatalf("one new interval after the push the program ran %d times, want 1", n)
			}
		})
	}
}

// TestObservationMarks_AntigravityReadInterval: the local listing carries
// the interval in force and its source on the Antigravity login's mark
// only, and never a registration.
func TestObservationMarks_AntigravityReadInterval(t *testing.T) {
	t.Parallel()
	host := func(s int64) *int64 { return &s }
	for _, tc := range []struct {
		name       string
		push       string
		host       *int64
		want       int64
		wantSource string
	}{
		{name: "nobody asked"},
		{name: "policy", push: agyItem(true, "3600"), want: 3600, wantSource: "policy"},
		{name: "host value on a standalone host", host: host(7200), want: 7200, wantSource: "host"},
		{name: "host value longer than the pushed one", push: agyItem(true, "3600"), host: host(7200), want: 7200, wantSource: "host"},
		{name: "host switches it off", push: agyItem(true, "3600"), host: host(0), wantSource: "host"},
		{name: "every registration governed, host value alone", push: agyItem(true, ""), host: host(7200)},
	} {
		d := antigravityDaemon("/nonexistent/agy")
		d.config.Harness.Antigravity.UsageReadIntervalSeconds = tc.host
		d.quota.noteAntigravityFound(time.Now(), true)
		seedQuotaWindows(d, []agent.UsageWindow{quotaClaimWindow("five_hour", 10, "2031-02-03T04:05:06Z")})
		if tc.push != "" {
			pushPolicy(t, d, "tenant-registration-a", tc.push)
		}
		result, err := d.ObservationsNow()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(result.Marks)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), "tenant-registration-a") {
			t.Errorf("%s: marks name a registration: %s", tc.name, raw)
		}
		var marks []map[string]any
		if err := json.Unmarshal(raw, &marks); err != nil {
			t.Fatal(err)
		}
		harnesses := map[string]string{}
		for _, it := range result.Report.Items {
			harnesses[it.Ref().ItemKey] = observationHarness(it)
		}
		seen := 0
		for _, m := range marks {
			seconds, hasSeconds := m["usageReadIntervalSeconds"]
			source, hasSource := m["usageReadIntervalSource"]
			if harnesses[m["itemKey"].(string)] != agent.UsageHarnessAntigravity {
				if hasSeconds || hasSource {
					t.Errorf("%s: a %s mark carries the interval: %v", tc.name, harnesses[m["itemKey"].(string)], m)
				}
				continue
			}
			seen++
			if !hasSeconds || !hasSource || seconds != float64(tc.want) || source != tc.wantSource {
				t.Errorf("%s: antigravity mark = %v, want interval %d source %q", tc.name, m, tc.want, tc.wantSource)
			}
		}
		if seen != 1 || len(marks) < 2 {
			t.Errorf("%s: %d antigravity marks among %d, want one beside another item", tc.name, seen, len(marks))
		}
	}
}

// TestAntigravityReadInterval_NoneInForceWhereReadsDisabled: where reads
// are disabled there is no periodic read whatever the interval, so the
// poller has none due and the listing reports none: interval 0 and an
// empty source.
func TestAntigravityReadInterval_NoneInForceWhereReadsDisabled(t *testing.T) {
	t.Parallel()
	host := func(s int64) *int64 { return &s }
	for _, tc := range []struct {
		name          string
		push          string
		host          *int64
		localDisabled bool
		want          int64
		wantSource    string
	}{
		{name: "daemon.yaml disables the item, a tenant enables it with 600", push: agyItem(true, "600"), localDisabled: true},
		{name: "daemon.yaml disables the item on a standalone host with a host value", host: host(7200), localDisabled: true},
		{name: "every registration governed, none enables it, host value set", push: agyItem(false, "600"), host: host(7200)},
		{name: "every registration governed, the item omitted, host value set", push: codexOn, host: host(7200)},
		// The control: the same push with reads allowed is in force.
		{name: "a tenant enables it with 600, reads allowed", push: agyItem(true, "600"), want: 600, wantSource: "policy"},
	} {
		d := antigravityDaemon("/nonexistent/agy")
		d.config.Harness.Antigravity.UsageReadIntervalSeconds = tc.host
		if tc.localDisabled {
			d.config.Observations = &ObservationsConfig{Items: []LocalObservationItem{{
				Kind: antigravityItemKey.kind, Slot: antigravityItemKey.slot, Harness: antigravityItemKey.harness, Disabled: true,
			}}}
		}
		d.quota.noteAntigravityFound(time.Now(), true)
		if tc.push != "" {
			pushPolicy(t, d, "tenant-a", tc.push)
		}
		if got, source := d.antigravityReadIntervalInForce(); got != tc.want || source != tc.wantSource {
			t.Errorf("%s: interval in force = %d %q, want %d %q", tc.name, got, source, tc.want, tc.wantSource)
		}
		if got := d.antigravityReadInterval(); got != time.Duration(tc.want)*time.Second {
			t.Errorf("%s: the poller's interval = %v, want %ds", tc.name, got, tc.want)
		}
		result, err := d.ObservationsNow()
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, m := range result.Marks {
			if m.UsageReadIntervalSeconds == nil {
				continue
			}
			found = true
			if *m.UsageReadIntervalSeconds != tc.want || m.UsageReadIntervalSource == nil || *m.UsageReadIntervalSource != tc.wantSource {
				t.Errorf("%s: antigravity mark = %d %v, want %d %q", tc.name, *m.UsageReadIntervalSeconds, m.UsageReadIntervalSource, tc.want, tc.wantSource)
			}
		}
		if !found {
			t.Errorf("%s: no antigravity mark carries the interval", tc.name)
		}
	}
}

// TestQuotaPoller_AntigravityProbeRechecksIntervalEveryMinute: with the
// Antigravity probe registered the poller never sleeps longer than
// antigravityIntervalRecheck, so a change of the interval in force is seen
// within a minute even when nothing is due for hours; without that probe
// the wait is the plain wait to the next due probe.
func TestQuotaPoller_AntigravityProbeRechecksIntervalEveryMinute(t *testing.T) {
	t.Parallel()
	noop := func(context.Context, *quotaState) {}
	for _, tc := range []struct {
		name        string
		antigravity bool
		interval    time.Duration
		wantAtMost  time.Duration
		wantAbove   time.Duration
	}{
		{name: "antigravity probe, a day-long interval", antigravity: true, interval: 24 * time.Hour, wantAtMost: antigravityIntervalRecheck},
		{name: "antigravity probe, no interval in force", antigravity: true, wantAtMost: antigravityIntervalRecheck},
		{name: "no antigravity probe", wantAtMost: 5 * time.Minute, wantAbove: antigravityIntervalRecheck},
	} {
		now := time.Now()
		q := &quotaState{}
		// A fresh codex attempt: codex is next due one probe interval out.
		q.noteCodexProbe("fixture-codex-account", "plus", agent.MakeUsageLimits(agent.ISOTime(now), nil), now)
		probes := map[string]quotaProbeFunc{agent.UsageHarnessCodex: noop}
		harness := agent.UsageHarnessCodex
		if tc.antigravity {
			harness = agent.UsageHarnessAntigravity
			probes[agent.UsageHarnessAntigravity] = noop
		}
		p := newQuotaPoller(q, probes)
		interval := tc.interval
		p.antigravityInterval = func() time.Duration { return interval }
		p.antigravityFrom, p.antigravityScheduled = now, interval
		wait := p.untilNextDue(harness, now)
		if wait <= 0 || wait > tc.wantAtMost || wait <= tc.wantAbove {
			t.Errorf("%s: wait = %v, want above %v and at most %v", tc.name, wait, tc.wantAbove, tc.wantAtMost)
		}
	}
}
