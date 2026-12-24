package daemon

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	providercodex "github.com/RenseiAI/donmai/provider/harness/codex"
)

func quotaTestWindows() []agent.UsageWindow {
	d := 10080
	return []agent.UsageWindow{
		{ID: "primary", Kind: agent.UsageWindowWeekly, Label: "Weekly", UsedPercent: 1, WindowDurationMins: &d},
	}
}

// quotaTestRefusedProbe is a failed read the provider answered (for
// example a JSON-RPC refusal): a real login verdict.
func quotaTestRefusedProbe(at time.Time) agent.UsageLimits {
	out := agent.MakeUnavailableUsageLimits(agent.ISOTime(at), agent.UsageUnavailableProbeFailed, "Codex could not read usage (JSON-RPC -32600).")
	out.Unavailable.Answered = true
	return out
}

// noteClaudeProbe records a check of the default Claude login.
func (q *quotaState) noteClaudeProbe(accountID string, probed agent.UsageLimits, at time.Time) {
	q.recordClaudeSlotAttempt("", accountID, probed, at, true)
}

func TestQuotaState_ProbeDueFiveMinutes(t *testing.T) {
	t.Parallel()
	q := &quotaState{}
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	if !q.quotaProbeDueAt(agent.UsageHarnessCodex, base).IsZero() || !q.quotaProbeDueAt(agent.UsageHarnessClaude, base).IsZero() || !q.quotaProbeDueAt(agent.UsageHarnessMuse, base).IsZero() {
		t.Fatal("first probe must be due")
	}
	q.noteCodexProbe("opaque-1", "promax", agent.MakeUsageLimits(agent.ISOTime(base), quotaTestWindows()), base)
	if q.quotaProbeDueAt(agent.UsageHarnessCodex, base.Add(4*time.Minute)).IsZero() {
		t.Error("codex probe inside the interval must not be due")
	}
	if !q.quotaProbeDueAt(agent.UsageHarnessCodex, base.Add(5*time.Minute)).IsZero() {
		t.Error("codex probe at the interval must be due")
	}
}

// An unanswered probe is due again after a minute: at most loginRetryLimit
// times in a row and then at the normal interval while the last verdict is
// not a good one, and without that limit after a good one.
func TestQuotaState_UnansweredProbeRetriesSooner(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	unanswered := agent.MakeUnavailableUsageLimits(agent.ISOTime(base), agent.UsageUnavailableProbeFailed, "unreachable")
	good := agent.MakeUsageLimits(agent.ISOTime(base), quotaTestWindows())
	for harness, note := range map[string]func(*quotaState, agent.UsageLimits, time.Time){
		agent.UsageHarnessCodex: func(q *quotaState, l agent.UsageLimits, at time.Time) { q.noteCodexProbe("opaque-1", "promax", l, at) },
		agent.UsageHarnessClaude: func(q *quotaState, l agent.UsageLimits, at time.Time) {
			q.recordClaudeSlotAttempt("", "opaque-2", l, at, true)
		},
		agent.UsageHarnessMuse: func(q *quotaState, l agent.UsageLimits, at time.Time) { q.noteMuseProbe("muse-host-session", l, at) },
	} {
		q := &quotaState{}
		at := base
		for i, step := range []struct {
			probed agent.UsageLimits
			want   time.Duration
		}{
			{unanswered, time.Minute},
			{unanswered, time.Minute},
			{unanswered, time.Minute},
			{unanswered, 5 * time.Minute},
			{good, 5 * time.Minute},
			{unanswered, time.Minute},
			{unanswered, time.Minute},
			{unanswered, time.Minute},
			{unanswered, time.Minute},
			{unanswered, time.Minute},
			{quotaTestRefusedProbe(base), 5 * time.Minute},
			{unanswered, time.Minute},
			{unanswered, time.Minute},
			{unanswered, time.Minute},
			{unanswered, 5 * time.Minute},
			{good, 5 * time.Minute},
		} {
			note(q, step.probed, at)
			due := q.quotaProbeDueAt(harness, at)
			if got := due.Sub(at); got != step.want {
				t.Errorf("%s step %d: next probe after %v, want %v", harness, i, got, step.want)
			}
			at = at.Add(step.want)
		}
	}
}

func TestQuotaState_SnapshotOmitsUnavailable(t *testing.T) {
	t.Parallel()
	q := &quotaState{}
	if got := q.snapshot(); len(got) != 0 {
		t.Fatalf("empty snapshot = %+v, want none", got)
	}
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	q.noteCodexProbe("opaque-1", "promax", agent.MakeUsageLimits(agent.ISOTime(base), quotaTestWindows()), base)
	q.noteClaudeProbe("opaque-2", agent.MakeUnavailableUsageLimits(agent.ISOTime(base), agent.UsageUnavailableUnsupported, ""), base)
	got := (&Daemon{quota: q}).QuotaSnapshot()
	if len(got) != 1 || got[0].Provider != "codex" || got[0].Plan != "promax" {
		t.Fatalf("snapshot = %+v, want the codex account only", got)
	}
	if got[0].ID != "opaque-1" || got[0].LimitID != "codex" {
		t.Errorf("account identity = %+v, want the opaque id and main bucket", got[0])
	}
}

func TestQuotaState_FailedProbeKeepsLastWindows(t *testing.T) {
	t.Parallel()
	q := &quotaState{}
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	q.noteCodexProbe("opaque-1", "promax", agent.MakeUsageLimits(agent.ISOTime(base), quotaTestWindows()), base)
	q.noteCodexProbe("opaque-1", "promax", agent.MakeUnavailableUsageLimits(agent.ISOTime(base.Add(time.Minute)), agent.UsageUnavailableProbeFailed, " unreachable"), base.Add(time.Minute))
	got := q.snapshot()
	if len(got) != 1 || len(got[0].Limits.Windows) != 1 || got[0].Limits.Windows[0].UsedPercent != 1 {
		t.Fatalf("snapshot = %+v, want the last good windows kept", got)
	}
}

// TestQuotaState_ClaudeUsageStaysWithItsAccount: a check that fails, or that
// reads the usage but no account, leaves the last usage with the last account.
func TestQuotaState_ClaudeUsageStaysWithItsAccount(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	later := base.Add(time.Hour)
	usage := func(used float64, at time.Time) agent.UsageLimits {
		windows := quotaTestWindows()
		windows[0].UsedPercent = used
		return agent.MakeUsageLimits(agent.ISOTime(at), windows)
	}
	for name, failed := range map[string]agent.UsageLimits{
		"no answer":  agent.MakeUnavailableUsageLimits(agent.ISOTime(later), agent.UsageUnavailableProbeFailed, "unreachable"),
		"no account": usage(80, later),
	} {
		q := &quotaState{}
		q.recordClaudeSlotAttempt("", "", failed, base, true)
		if got := q.snapshot(); len(got) != 0 {
			t.Fatalf("%s at the first check: published %+v", name, got)
		}
		q.recordClaudeSlotAttempt("", "opaque-1", usage(10, base), base, true)
		q.recordClaudeSlotAttempt("", "", failed, later, true)
		got := q.snapshot()
		if len(got) != 1 || got[0].ID != "opaque-1" || got[0].Limits.Windows[0].UsedPercent != 10 {
			t.Fatalf("%s: published %+v, want 10 percent of opaque-1", name, got)
		}
		if check := got[0].AuthCheck; check == nil || check.CheckedAt != agent.ISOTime(base) {
			t.Errorf("%s: login check %+v, want the one of %v", name, check, base)
		}
		if due := q.quotaProbeDueAt(agent.UsageHarnessClaude, later); due.Sub(later) != loginRetryInterval {
			t.Errorf("%s: next check after %v, want %v", name, due.Sub(later), loginRetryInterval)
		}
		q.recordClaudeSlotAttempt("", "opaque-2", usage(20, later), later.Add(time.Minute), true)
		if got := q.snapshot(); len(got) != 1 || got[0].ID != "opaque-2" || got[0].Limits.Windows[0].UsedPercent != 20 {
			t.Fatalf("%s: published %+v, want 20 percent of opaque-2", name, got)
		}
	}

	// An account without such limits ends the pairing.
	q := &quotaState{}
	q.recordClaudeSlotAttempt("", "opaque-1", usage(10, base), base, true)
	q.recordClaudeSlotAttempt("", "opaque-2", agent.MakeUnavailableUsageLimits(agent.ISOTime(later), agent.UsageUnavailableUnsupported, ""), later, true)
	q.recordClaudeSlotAttempt("", "", agent.MakeUnavailableUsageLimits(agent.ISOTime(later), agent.UsageUnavailableProbeFailed, "unreachable"), later, true)
	q.noteClaudeUpdate(agent.UsageLimitsUpdate{CheckedAt: agent.ISOTime(later), Windows: quotaTestWindows()}, later)
	if got := q.snapshot(); len(got) != 1 || got[0].ID != "" {
		t.Fatalf("published %+v, want usage without the previous account", got)
	}
}

func TestQuotaState_SparseUpdateMerges(t *testing.T) {
	t.Parallel()
	q := &quotaState{}
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	q.noteCodexProbe("opaque-1", "promax", agent.MakeUsageLimits(agent.ISOTime(base), quotaTestWindows()), base)
	q.noteClaudeProbe("opaque-2", agent.MakeUsageLimits(agent.ISOTime(base), quotaTestWindows()), base)
	q.noteClaudeUpdate(agent.UsageLimitsUpdate{
		CheckedAt: agent.ISOTime(base.Add(time.Minute)),
		Windows:   []agent.UsageWindow{{ID: "primary", Kind: agent.UsageWindowWeekly, Label: "Weekly", UsedPercent: 9}},
	}, base.Add(time.Minute))
	if got := q.snapshot(); len(got) != 2 {
		t.Fatalf("snapshot = %+v, want both providers", got)
	}
	for _, acct := range q.snapshot() {
		if acct.Provider == "claude" && (len(acct.Limits.Windows) != 1 || acct.Limits.Windows[0].UsedPercent != 9) {
			t.Fatalf("claude snapshot = %+v, want the merged 9 percent", acct.Limits.Windows)
		}
	}
	q.noteCodexUpdate(agent.UsageLimitsUpdate{
		CheckedAt: agent.ISOTime(base.Add(time.Minute)),
		Windows:   []agent.UsageWindow{{ID: "primary", Kind: agent.UsageWindowWeekly, Label: "Weekly", UsedPercent: 2}},
	}, base.Add(time.Minute))
	got := q.snapshot()
	if len(got) != 2 {
		t.Fatalf("snapshot = %+v, want both providers", got)
	}
	for _, acct := range got {
		if acct.Provider == "codex" {
			if len(acct.Limits.Windows) != 1 || acct.Limits.Windows[0].UsedPercent != 2 {
				t.Fatalf("codex snapshot = %+v, want the merged 2 percent", acct.Limits.Windows)
			}
			if acct.Limits.Windows[0].WindowDurationMins == nil {
				t.Error("sparse update dropped the probe's window duration")
			}
		}
	}
	var nilDaemon *Daemon
	if nilDaemon.QuotaSnapshot() != nil {
		t.Error("nil daemon must report no quota")
	}
}

// TestQuotaState_AuthCheck covers the login-check verdict each probe
// leaves on its account entry: ok after a read that produced windows,
// not ok after a failed read, stamped with the probe time, and omitted
// until a probe has run.
func TestQuotaState_AuthCheck(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	later := base.Add(10 * time.Minute)
	good := func(at time.Time) agent.UsageLimits {
		return agent.MakeUsageLimits(agent.ISOTime(at), quotaTestWindows())
	}
	failed := quotaTestRefusedProbe
	unreached := func(at time.Time) agent.UsageLimits {
		return agent.MakeUnavailableUsageLimits(agent.ISOTime(at), agent.UsageUnavailableProbeFailed, "Codex did not answer the usage request.")
	}
	update := func(at time.Time) agent.UsageLimitsUpdate {
		return agent.UsageLimitsUpdate{
			CheckedAt: agent.ISOTime(at),
			Windows:   []agent.UsageWindow{{ID: "primary", Kind: agent.UsageWindowWeekly, Label: "Weekly", UsedPercent: 9}},
		}
	}
	check := func(harness string, ok bool, at time.Time) *agent.UsageAuthCheck {
		return &agent.UsageAuthCheck{Harness: harness, OK: ok, CheckedAt: agent.ISOTime(at)}
	}

	tests := []struct {
		name string
		run  func(q *quotaState)
		// want maps provider to the expected authCheck. A present key
		// with a nil value is an entry that must carry no authCheck; an
		// absent key is an entry that must not be reported.
		want map[string]*agent.UsageAuthCheck
	}{
		{
			name: "successful codex probe is ok at the probe time",
			run:  func(q *quotaState) { q.noteCodexProbe("opaque-1", "promax", good(base), base) },
			want: map[string]*agent.UsageAuthCheck{"codex": check("codex", true, base)},
		},
		{
			name: "successful claude probe is ok at the probe time",
			run:  func(q *quotaState) { q.noteClaudeProbe("opaque-2", good(base), base) },
			want: map[string]*agent.UsageAuthCheck{"claude": check("claude", true, base)},
		},
		{
			name: "failed probe after a good one is not ok at the failure time",
			run: func(q *quotaState) {
				q.noteCodexProbe("opaque-1", "promax", good(base), base)
				q.noteCodexProbe("opaque-1", "promax", failed(later), later)
			},
			want: map[string]*agent.UsageAuthCheck{"codex": check("codex", false, later)},
		},
		{
			name: "next good probe restores ok",
			run: func(q *quotaState) {
				q.noteClaudeProbe("opaque-2", good(base), base)
				q.noteClaudeProbe("opaque-2", failed(base.Add(5*time.Minute)), base.Add(5*time.Minute))
				q.noteClaudeProbe("opaque-2", good(later), later)
			},
			want: map[string]*agent.UsageAuthCheck{"claude": check("claude", true, later)},
		},
		{
			name: "each harness carries its own verdict",
			run: func(q *quotaState) {
				q.noteCodexProbe("opaque-1", "promax", good(base), base)
				q.noteClaudeProbe("opaque-2", good(base), base)
				q.noteClaudeProbe("opaque-2", failed(later), later)
			},
			want: map[string]*agent.UsageAuthCheck{
				"codex":  check("codex", true, base),
				"claude": check("claude", false, later),
			},
		},
		{
			name: "read that never reached the provider keeps the previous verdict",
			run: func(q *quotaState) {
				q.noteCodexProbe("opaque-1", "promax", good(base), base)
				q.noteCodexProbe("opaque-1", "promax", unreached(later), later)
			},
			want: map[string]*agent.UsageAuthCheck{"codex": check("codex", true, base)},
		},
		{
			name: "read that never reached the provider records no first verdict",
			run: func(q *quotaState) {
				q.noteClaudeUpdate(update(base), base)
				q.noteClaudeProbe("opaque-2", unreached(later), later)
			},
			want: map[string]*agent.UsageAuthCheck{"claude": nil},
		},
		{
			name: "turn update never refreshes the verdict",
			run: func(q *quotaState) {
				q.noteCodexProbe("opaque-1", "promax", good(base), base)
				q.noteCodexUpdate(update(later), later)
			},
			want: map[string]*agent.UsageAuthCheck{"codex": check("codex", true, base)},
		},
		{
			name: "windows from a turn update alone carry no verdict",
			run:  func(q *quotaState) { q.noteClaudeUpdate(update(base), base) },
			want: map[string]*agent.UsageAuthCheck{"claude": nil},
		},
		{
			name: "probe without a time records no verdict",
			run:  func(q *quotaState) { q.noteCodexProbe("opaque-1", "promax", good(base), time.Time{}) },
			want: map[string]*agent.UsageAuthCheck{"codex": nil},
		},
		{
			name: "account with no subscription windows is not reported",
			run: func(q *quotaState) {
				q.noteClaudeProbe("opaque-2", agent.MakeUnavailableUsageLimits(agent.ISOTime(base), agent.UsageUnavailableUnsupported, ""), base)
			},
			want: map[string]*agent.UsageAuthCheck{},
		},
		{
			name: "no probe reports nothing",
			run:  func(_ *quotaState) {},
			want: map[string]*agent.UsageAuthCheck{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			q := &quotaState{}
			tt.run(q)
			got := map[string]*agent.UsageAuthCheck{}
			for _, acct := range (&Daemon{quota: q}).QuotaSnapshot() {
				got[acct.Provider] = acct.AuthCheck
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("authCheck by provider = %+v, want %+v", got, tt.want)
			}
		})
	}
}

// TestQuotaState_FailedProbeKeepsWindowsButReportsNotOK pins the two
// facts a consumer needs together after a lapsed login: the last good
// bars stay published, and the verdict beside them says the check failed.
func TestQuotaState_FailedProbeKeepsWindowsButReportsNotOK(t *testing.T) {
	t.Parallel()
	q := &quotaState{}
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	later := base.Add(time.Minute)
	q.noteCodexProbe("opaque-1", "promax", agent.MakeUsageLimits(agent.ISOTime(base), quotaTestWindows()), base)
	q.noteCodexProbe("opaque-1", "promax", quotaTestRefusedProbe(later), later)
	got := q.snapshot()
	if len(got) != 1 {
		t.Fatalf("snapshot = %+v, want one account", got)
	}
	if len(got[0].Limits.Windows) != 1 || got[0].Limits.CheckedAt != agent.ISOTime(base) {
		t.Errorf("limits = %+v, want the windows from the good probe", got[0].Limits)
	}
	if got[0].AuthCheck == nil || got[0].AuthCheck.OK || got[0].AuthCheck.CheckedAt != agent.ISOTime(later) {
		t.Errorf("authCheck = %+v, want not ok at the failure time", got[0].AuthCheck)
	}
}

// TestQuotaState_MuseProbeEmitsWindowlessEntry pins the muse
// heartbeat entry: the login check proves a supported CLI is
// installed, never usage windows, so the entry carries an empty
// window set beside its verdict, with the probe time on both.
func TestQuotaState_MuseProbeEmitsWindowlessEntry(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	q := &quotaState{}
	if got := q.snapshot(); len(got) != 0 {
		t.Fatalf("empty snapshot = %+v, want none", got)
	}
	q.noteMuseProbe("muse-host-session", agent.MakeUsageLimits(agent.ISOTime(base), nil), base)
	got := (&Daemon{quota: q}).QuotaSnapshot()
	if len(got) != 1 {
		t.Fatalf("snapshot = %+v, want the one muse entry", got)
	}
	acct := got[0]
	if acct.ID != "muse-host-session" || acct.Provider != agent.UsageHarnessMuse {
		t.Errorf("account = %+v, want the host-session muse entry", acct)
	}
	if acct.Plan != "" || acct.LimitID != "" {
		t.Errorf("account = %+v, want no plan or bucket on a windowless entry", acct)
	}
	if acct.Limits.CheckedAt != agent.ISOTime(base) || len(acct.Limits.Windows) != 0 {
		t.Errorf("limits = %+v, want an empty window set at the probe time", acct.Limits)
	}
	if acct.AuthCheck == nil || acct.AuthCheck.Harness != agent.UsageHarnessMuse || !acct.AuthCheck.OK || acct.AuthCheck.CheckedAt != agent.ISOTime(base) {
		t.Errorf("authCheck = %+v, want ok:true for muse at the probe time", acct.AuthCheck)
	}
	// A refused check keeps the verdict shape: ok:false at the new
	// probe time, still without windows.
	later := base.Add(5 * time.Minute)
	refused := agent.MakeUnavailableUsageLimits(agent.ISOTime(later), agent.UsageUnavailableProbeFailed, "Muse did not answer the usage request.")
	refused.Unavailable.Answered = true
	q.noteMuseProbe("muse-host-session", refused, later)
	got = (&Daemon{quota: q}).QuotaSnapshot()
	if len(got) != 1 {
		t.Fatalf("snapshot = %+v, want the one muse entry", got)
	}
	if got[0].AuthCheck == nil || got[0].AuthCheck.OK || got[0].AuthCheck.CheckedAt != agent.ISOTime(later) {
		t.Errorf("authCheck = %+v, want not ok at the failure time", got[0].AuthCheck)
	}
	if len(got[0].Limits.Windows) != 0 {
		t.Errorf("limits = %+v, want no windows after a refused check", got[0].Limits)
	}
	// A read that never reached the CLI keeps the previous verdict.
	unreached := agent.MakeUnavailableUsageLimits(agent.ISOTime(later.Add(time.Minute)), agent.UsageUnavailableProbeFailed, "Muse did not answer the usage request.")
	q.noteMuseProbe("muse-host-session", unreached, later.Add(time.Minute))
	got = (&Daemon{quota: q}).QuotaSnapshot()
	if len(got) != 1 || got[0].AuthCheck == nil || got[0].AuthCheck.OK || got[0].AuthCheck.CheckedAt != agent.ISOTime(later) {
		t.Fatalf("authCheck = %+v, want the refused verdict untouched", got[0].AuthCheck)
	}
}

// TestQuotaState_SnapshotDoesNotAliasAuthCheck guards the published
// snapshot against mutating the cached verdict.
func TestQuotaState_SnapshotDoesNotAliasAuthCheck(t *testing.T) {
	t.Parallel()
	q := &quotaState{}
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	q.noteCodexProbe("opaque-1", "promax", agent.MakeUsageLimits(agent.ISOTime(base), quotaTestWindows()), base)
	first := q.snapshot()
	if len(first) != 1 || first[0].AuthCheck == nil {
		t.Fatalf("snapshot = %+v, want one account with an authCheck", first)
	}
	first[0].AuthCheck.OK = false
	first[0].AuthCheck.CheckedAt = "tampered"
	again := q.snapshot()
	if len(again) != 1 || again[0].AuthCheck == nil || !again[0].AuthCheck.OK || again[0].AuthCheck.CheckedAt != agent.ISOTime(base) {
		t.Fatalf("authCheck = %+v, want the cached ok verdict untouched", again[0].AuthCheck)
	}
}

// TestDaemon_QuotaSnapshot_NilSafeAndSeeded pins the exported snapshot
// contract: nil and empty daemons report nothing, and a daemon with all
// three probes seeded reports one account per harness, each with its
// login verdict.
func TestDaemon_QuotaSnapshot_NilSafeAndSeeded(t *testing.T) {
	t.Parallel()
	var nilDaemon *Daemon
	if got := nilDaemon.QuotaSnapshot(); got != nil {
		t.Fatalf("nil daemon snapshot = %+v, want nil", got)
	}
	if got := (&Daemon{}).QuotaSnapshot(); got != nil {
		t.Fatalf("empty daemon snapshot = %+v, want nil", got)
	}
	if got := New(Options{}).QuotaSnapshot(); got != nil {
		t.Fatalf("fresh daemon snapshot = %+v, want nil", got)
	}
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	q := &quotaState{}
	q.noteCodexProbe("opaque-1", "promax", agent.MakeUsageLimits(agent.ISOTime(base), quotaTestWindows()), base)
	q.noteClaudeProbe("opaque-2", agent.MakeUsageLimits(agent.ISOTime(base), quotaTestWindows()), base)
	q.noteMuseProbe("muse-host-session", agent.MakeUsageLimits(agent.ISOTime(base), nil), base)
	got := (&Daemon{quota: q}).QuotaSnapshot()
	if len(got) != 3 {
		t.Fatalf("snapshot = %+v, want one account per harness", got)
	}
	byProvider := map[string]agent.UsageAccount{}
	for _, acct := range got {
		byProvider[acct.Provider] = acct
	}
	for _, harness := range []string{agent.UsageHarnessCodex, agent.UsageHarnessClaude, agent.UsageHarnessMuse} {
		acct, ok := byProvider[harness]
		if !ok {
			t.Fatalf("snapshot has no %s entry: %+v", harness, got)
		}
		if acct.AuthCheck == nil || acct.AuthCheck.Harness != harness {
			t.Errorf("%s authCheck = %+v, want a verdict for %s", harness, acct.AuthCheck, harness)
		}
	}
}

// TestDaemon_QuotaSnapshot_DeepCopy guards the published snapshot
// against aliasing the cache: mutating every mutable field of a
// returned account leaves the next call untouched.
func TestDaemon_QuotaSnapshot_DeepCopy(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	probed := agent.MakeUsageLimits(agent.ISOTime(base), quotaTestWindows())
	probed.ResetCredits = &agent.ResetCredits{AvailableCount: 2, NextExpiresAt: agent.ISOTime(base)}
	q := &quotaState{}
	q.noteCodexProbe("opaque-1", "promax", probed, base)
	d := &Daemon{quota: q}
	first := d.QuotaSnapshot()
	if len(first) != 1 {
		t.Fatalf("snapshot = %+v, want the one codex account", first)
	}
	if first[0].AuthCheck == nil || first[0].Limits.ResetCredits == nil || len(first[0].Limits.Windows) != 1 || first[0].Limits.Windows[0].WindowDurationMins == nil {
		t.Fatalf("snapshot = %+v, want verdict, reset credits and a window duration to mutate", first)
	}
	want := d.QuotaSnapshot()
	mut := &first[0]
	mut.AuthCheck.OK = !mut.AuthCheck.OK
	mut.AuthCheck.CheckedAt = "tampered"
	mut.Limits.Windows[0].UsedPercent = 999
	*mut.Limits.Windows[0].WindowDurationMins = 9999
	mut.Limits.ResetCredits.AvailableCount = 999
	mut.Limits.Windows = append(mut.Limits.Windows, agent.UsageWindow{ID: "injected", Kind: agent.UsageWindowWeekly, Label: "Injected", UsedPercent: 50})
	got := d.QuotaSnapshot()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("second snapshot = %+v, want the pristine %+v", got, want)
	}
	if got[0].Limits.Windows[0].UsedPercent == 999 || *got[0].Limits.Windows[0].WindowDurationMins == 9999 {
		t.Errorf("windows = %+v, want the probe's values untouched", got[0].Limits.Windows)
	}
	if got[0].Limits.ResetCredits.AvailableCount == 999 {
		t.Errorf("resetCredits = %+v, want the probe's count untouched", got[0].Limits.ResetCredits)
	}
	if len(got[0].Limits.Windows) != 1 {
		t.Errorf("windows = %+v, want the appended row kept out of the cache", got[0].Limits.Windows)
	}
}

// TestDaemon_QuotaSnapshot_MuseWindowsEmptyArray pins the windowless
// entry's wire shape: an empty non-nil window set serializes as [],
// never null, both on first read and on a copy.
func TestDaemon_QuotaSnapshot_MuseWindowsEmptyArray(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	q := &quotaState{}
	q.noteMuseProbe("muse-host-session", agent.MakeUsageLimits(agent.ISOTime(base), nil), base)
	d := &Daemon{quota: q}
	for _, snap := range []struct {
		name string
		acct []agent.UsageAccount
	}{
		{"first read", d.QuotaSnapshot()},
		{"copy", d.QuotaSnapshot()},
	} {
		if len(snap.acct) != 1 {
			t.Fatalf("%s: snapshot = %+v, want the one muse entry", snap.name, snap.acct)
		}
		raw, err := json.Marshal(snap.acct[0].Limits)
		if err != nil {
			t.Fatalf("%s: marshal limits: %v", snap.name, err)
		}
		if !strings.Contains(string(raw), `"windows":[]`) {
			t.Errorf("%s: limits = %s, want an empty windows array", snap.name, raw)
		}
	}
}

// TestQuotaState_CodexIdentityStaysPairedWithWindows pins the pairing the
// heartbeat consumer depends on: a Codex entry that publishes windows
// always names the account those windows belong to. A failed, unanswered
// or unattributable read keeps the last known identity beside the last
// known windows (with a bounded reason), or publishes neither; it never
// publishes retained windows under a blank account id or plan.
func TestQuotaState_CodexIdentityStaysPairedWithWindows(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	later := base.Add(5 * time.Minute)
	good := agent.MakeUsageLimits(agent.ISOTime(base), quotaTestWindows())
	unanswered := agent.MakeUnavailableUsageLimits(agent.ISOTime(later), agent.UsageUnavailableProbeFailed, "Codex did not answer the usage request.")
	windowless := agent.MakeUsageLimits(agent.ISOTime(later), nil)
	laterGood := agent.MakeUsageLimits(agent.ISOTime(later), quotaTestWindows())
	okAt := func(at time.Time) *agent.UsageAuthCheck {
		return &agent.UsageAuthCheck{Harness: agent.UsageHarnessCodex, OK: true, CheckedAt: agent.ISOTime(at)}
	}
	notOKAt := func(at time.Time) *agent.UsageAuthCheck {
		return &agent.UsageAuthCheck{Harness: agent.UsageHarnessCodex, OK: false, CheckedAt: agent.ISOTime(at)}
	}

	type probe struct {
		id, plan string
		limits   agent.UsageLimits
		at       time.Time
	}
	tests := []struct {
		name   string
		probes []probe
		// wantEntry false means no codex entry may be published.
		wantEntry   bool
		wantID      string
		wantPlan    string
		wantWindows int
		wantReason  agent.UnavailableReason // "" means no reason on the entry
		wantAuth    *agent.UsageAuthCheck
	}{
		{
			name:        "unanswered probe after a good one keeps identity with the windows",
			probes:      []probe{{"opaque-1", "promax", good, base}, {"", "", unanswered, later}},
			wantEntry:   true,
			wantID:      "opaque-1",
			wantPlan:    "promax",
			wantWindows: 1,
			wantReason:  agent.UsageUnavailableProbeFailed,
			wantAuth:    okAt(base),
		},
		{
			name:        "refused probe after a good one keeps identity and reports not ok",
			probes:      []probe{{"opaque-1", "promax", good, base}, {"", "", quotaTestRefusedProbe(later), later}},
			wantEntry:   true,
			wantID:      "opaque-1",
			wantPlan:    "promax",
			wantWindows: 1,
			wantReason:  agent.UsageUnavailableProbeFailed,
			wantAuth:    notOKAt(later),
		},
		{
			name:      "successful read without an account id never publishes its windows",
			probes:    []probe{{"", "promax", good, base}},
			wantEntry: false,
		},
		{
			name:        "successful read without an account id keeps the known pair and refreshes the login",
			probes:      []probe{{"opaque-1", "promax", good, base}, {"", "plus", laterGood, later}},
			wantEntry:   true,
			wantID:      "opaque-1",
			wantPlan:    "promax",
			wantWindows: 1,
			wantReason:  agent.UsageUnavailableUnrecognized,
			wantAuth:    okAt(later),
		},
		{
			name:        "same account answering without windows keeps the known windows",
			probes:      []probe{{"opaque-1", "promax", good, base}, {"opaque-1", "promax", windowless, later}},
			wantEntry:   true,
			wantID:      "opaque-1",
			wantPlan:    "promax",
			wantWindows: 1,
			wantReason:  agent.UsageUnavailableUnrecognized,
			wantAuth:    okAt(later),
		},
		{
			name:        "a different account answering without windows replaces the pair",
			probes:      []probe{{"opaque-1", "promax", good, base}, {"opaque-2", "plus", windowless, later}},
			wantEntry:   true,
			wantID:      "opaque-2",
			wantPlan:    "plus",
			wantWindows: 0,
			wantAuth:    okAt(later),
		},
		{
			name:        "next good probe clears the reason",
			probes:      []probe{{"opaque-1", "promax", good, base}, {"", "", unanswered, base.Add(time.Minute)}, {"opaque-1", "promax", laterGood, later}},
			wantEntry:   true,
			wantID:      "opaque-1",
			wantPlan:    "promax",
			wantWindows: 1,
			wantAuth:    okAt(later),
		},
		{
			name:      "unanswered probe on a cold cache publishes nothing",
			probes:    []probe{{"", "", unanswered, later}},
			wantEntry: false,
		},
	}
	feeds := map[string]func(q *quotaState, p probe){
		"noteCodexProbe": func(q *quotaState, p probe) { q.noteCodexProbe(p.id, p.plan, p.limits, p.at) },
		"recordCodexSlotAttempt": func(q *quotaState, p probe) {
			q.recordCodexSlotAttempt("", p.id, p.plan, p.limits, nil, p.at, true)
		},
	}
	for feedName, feed := range feeds {
		for _, tt := range tests {
			t.Run(feedName+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				q := &quotaState{}
				for _, p := range tt.probes {
					feed(q, p)
				}
				var codex []agent.UsageAccount
				for _, acct := range q.snapshot() {
					if acct.Provider == agent.UsageHarnessCodex {
						codex = append(codex, acct)
					}
				}
				if !tt.wantEntry {
					if len(codex) != 0 {
						t.Fatalf("codex entries = %+v, want none", codex)
					}
					return
				}
				if len(codex) != 1 {
					t.Fatalf("codex entries = %+v, want one", codex)
				}
				got := codex[0]
				if len(got.Limits.Windows) > 0 && (got.ID == "" || got.Plan == "") {
					t.Fatalf("entry publishes %d windows under id %q plan %q: windows without identity", len(got.Limits.Windows), got.ID, got.Plan)
				}
				if got.ID != tt.wantID || got.Plan != tt.wantPlan {
					t.Errorf("identity = (%q, %q), want (%q, %q)", got.ID, got.Plan, tt.wantID, tt.wantPlan)
				}
				if len(got.Limits.Windows) != tt.wantWindows {
					t.Errorf("windows = %+v, want %d", got.Limits.Windows, tt.wantWindows)
				}
				var reason agent.UnavailableReason
				if got.Limits.Unavailable != nil {
					reason = got.Limits.Unavailable.Reason
					if got.Limits.Unavailable.Message == "" {
						t.Errorf("unavailable = %+v, want a bounded message", got.Limits.Unavailable)
					}
				}
				if reason != tt.wantReason {
					t.Errorf("unavailable reason = %q, want %q", reason, tt.wantReason)
				}
				if !reflect.DeepEqual(got.AuthCheck, tt.wantAuth) {
					t.Errorf("authCheck = %+v, want %+v", got.AuthCheck, tt.wantAuth)
				}
			})
		}
	}
}

// TestQuotaState_CodexTokenRefreshFailureStaysPublished pins the heartbeat
// entry for a login whose stored token can no longer be refreshed: the
// probe reports an answered refusal, so the entry keeps the known account
// paired with its windows, carries the bounded reason, and reports the
// login as not ok at the failure time, instead of a stale ok or an entry
// with no windows.
func TestQuotaState_CodexTokenRefreshFailureStaysPublished(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC)
	later := base.Add(5 * time.Minute)
	refused := agent.MakeUnavailableUsageLimits(agent.ISOTime(later), agent.UsageUnavailableProbeFailed, providercodex.LoginRefreshFailedMessage)
	refused.Unavailable.Answered = true
	q := &quotaState{}
	q.recordCodexSlotAttempt("", "opaque-1", "promax", agent.MakeUsageLimits(agent.ISOTime(base), quotaTestWindows()), nil, base, true)
	q.recordCodexSlotAttempt("", "", "", refused, nil, later, true)
	snap := q.snapshot()
	if len(snap) != 1 {
		t.Fatalf("snapshot = %+v, want one codex entry", snap)
	}
	got := snap[0]
	if got.ID != "opaque-1" || got.Plan != "promax" || len(got.Limits.Windows) == 0 {
		t.Fatalf("entry = %+v, want the known account paired with its windows", got)
	}
	if got.Limits.Unavailable == nil || got.Limits.Unavailable.Message != providercodex.LoginRefreshFailedMessage {
		t.Errorf("unavailable = %+v, want the token-refresh reason", got.Limits.Unavailable)
	}
	want := &agent.UsageAuthCheck{Harness: agent.UsageHarnessCodex, OK: false, CheckedAt: agent.ISOTime(later)}
	if !reflect.DeepEqual(got.AuthCheck, want) {
		t.Errorf("authCheck = %+v, want %+v", got.AuthCheck, want)
	}
}
