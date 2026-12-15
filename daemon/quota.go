package daemon

import (
	"sync"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/observation"
	providercodex "github.com/RenseiAI/donmai/provider/harness/codex"
)

// quotaState is the daemon's quota-snapshot cache. Each provider probe
// fires at most every 5 minutes; a failed probe keeps the last good
// windows while an unsupported reading clears them.
//
// Each probe also records the login-check outcome it implies. The
// outcome rides on the account entry as its authCheck: it is stamped
// with the probe time and only a probe replaces it, so a turn-driven
// update never refreshes the verdict.
type quotaState struct {
	mu         sync.Mutex
	codex      *agent.UsageLimits
	claude     *agent.UsageLimits
	muse       *agent.UsageLimits
	codexAt    time.Time
	claudeAt   time.Time
	museAt     time.Time
	codexPlan  string
	codexID    string
	claudeID   string
	museID     string
	codexAuth  *agent.UsageAuthCheck
	claudeAuth *agent.UsageAuthCheck
	// codexFailure is the bounded reason the latest default Codex usage
	// read could not refresh the published windows. It rides on the
	// published entry beside the retained windows and identity, and a
	// read that publishes fresh windows clears it.
	codexFailure *agent.UsageUnavailable
	museAuth     *agent.UsageAuthCheck

	claudeAttempts map[string]claudeSlotAttempt
	codexAttempts  map[string]codexSlotAttempt
	// codexPrograms is the default Codex login's public access-program
	// evidence, stored atomically with the default quota projection. It is
	// the only source for the default slot's programs: the default slot
	// never re-resolves the current default home to look up a different
	// attempt, so repointing the default home onto an already-probed extra
	// cannot mix the previous default identity and quota with the extra's
	// groups.
	codexPrograms []observation.AccessProgram

	// antigravity is the Antigravity login's latest reading. Its reads
	// and their schedule live in antigravity_observation.go.
	antigravity antigravityLogin
}

type codexSlotAttempt struct {
	at        time.Time
	accountID string
	plan      string
	limits    agent.UsageLimits
	auth      *agent.UsageAuthCheck
	programs  []observation.AccessProgram
}

type claudeSlotAttempt struct {
	at        time.Time
	accountID string
	limits    agent.UsageLimits
	auth      *agent.UsageAuthCheck
}

// QuotaSnapshot composes the heartbeat quota field: one entry per
// account with quota state. Nil-safe: a daemon that has never produced
// a snapshot reports nothing, and the beat omits the key. An embedding
// binary that runs its own heartbeat lane may call this to publish the
// same host login checks the daemon's own lane sends.
//
// Account IDs ride as opaque values the platform hashes; the snapshot
// never carries an address. Each entry carries the harness's latest
// login-check outcome as authCheck, or omits it when no probe has run.
// The returned accounts are copies: mutating them never disturbs the
// cached readings a later probe replaces.
func (d *Daemon) QuotaSnapshot() []agent.UsageAccount {
	if d == nil {
		return nil
	}
	return d.quota.snapshot()
}

func (q *quotaState) snapshot() []agent.UsageAccount {
	if q == nil {
		return nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	var out []agent.UsageAccount
	if q.codex != nil && q.codex.Unavailable == nil {
		out = append(out, agent.UsageAccount{
			ID:        q.codexID,
			Provider:  agent.UsageHarnessCodex,
			Plan:      q.codexPlan,
			LimitID:   providercodex.CodexMainLimitID,
			Limits:    q.codexPublishedLimits(),
			AuthCheck: copyAuthCheck(q.codexAuth),
		})
	}
	if q.claude != nil && q.claude.Unavailable == nil {
		out = append(out, agent.UsageAccount{
			ID:        q.claudeID,
			Provider:  agent.UsageHarnessClaude,
			Limits:    copyUsageLimits(q.claude),
			AuthCheck: copyAuthCheck(q.claudeAuth),
		})
	}
	if q.muse != nil && q.muse.Unavailable == nil {
		out = append(out, agent.UsageAccount{
			ID:        q.museID,
			Provider:  agent.UsageHarnessMuse,
			Limits:    copyUsageLimits(q.muse),
			AuthCheck: copyAuthCheck(q.museAuth),
		})
	}
	if account, ok := q.antigravity.quotaAccount(); ok {
		out = append(out, account)
	}
	return out
}

// copyUsageLimits returns a private copy so a published snapshot never
// aliases the cached readings a later probe replaces. Windows copy with
// make plus copy (guarded by a nil check) so an empty non-nil set stays
// an empty non-nil set on the wire, and each window duration pointer,
// the reset credits and the unavailability reason copy by value.
func copyUsageLimits(src *agent.UsageLimits) agent.UsageLimits {
	if src == nil {
		return agent.UsageLimits{}
	}
	out := *src
	if src.Windows != nil {
		out.Windows = make([]agent.UsageWindow, len(src.Windows))
		copy(out.Windows, src.Windows)
		for i := range src.Windows {
			if src.Windows[i].WindowDurationMins != nil {
				d := *src.Windows[i].WindowDurationMins
				out.Windows[i].WindowDurationMins = &d
			}
		}
	}
	if src.ResetCredits != nil {
		rc := *src.ResetCredits
		out.ResetCredits = &rc
	}
	if src.Unavailable != nil {
		u := *src.Unavailable
		out.Unavailable = &u
	}
	if src.Evidence != nil {
		out.Evidence = make([]agent.UsageMeterEvidence, len(src.Evidence))
		copy(out.Evidence, src.Evidence)
		for i := range src.Evidence {
			if src.Evidence[i].Limit != nil {
				v := *src.Evidence[i].Limit
				out.Evidence[i].Limit = &v
			}
			if src.Evidence[i].ResetsAt != nil {
				v := *src.Evidence[i].ResetsAt
				out.Evidence[i].ResetsAt = &v
			}
			if src.Evidence[i].DurationMins != nil {
				v := *src.Evidence[i].DurationMins
				out.Evidence[i].DurationMins = &v
			}
			if src.Evidence[i].Balance != nil {
				v := *src.Evidence[i].Balance
				out.Evidence[i].Balance = &v
			}
		}
	}
	return out
}

// copyAuthCheck returns a private copy so a published snapshot never
// aliases the cached verdict a later probe replaces.
func copyAuthCheck(check *agent.UsageAuthCheck) *agent.UsageAuthCheck {
	if check == nil {
		return nil
	}
	c := *check
	return &c
}

// noteCodexProbe records one codex quota probe outcome for the default
// login under the rules of applyCodexDefaultProbe. Every attempt
// advances the probe clock, so retries stay inside the 5-minute cadence
// even when the read fails. It carries no catalog evidence, so it clears
// the default program groups alongside the quota projection.
func (q *quotaState) noteCodexProbe(accountID, plan string, probed agent.UsageLimits, at time.Time) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.applyCodexDefaultProbe(accountID, plan, probed, at)
	q.codexPrograms = nil
}

// Bounded, client-safe reasons for a Codex read that answered but could
// not refresh the published windows.
const (
	codexNoAccountMessage = "Codex answered the usage request without naming the account."
	codexNoWindowsMessage = "Codex answered the usage request without usage windows."
)

// applyCodexDefaultProbe folds one default-login Codex usage read into the
// published projection. The caller holds q.mu.
//
// The account identity (id and plan) and the windows publish as one pair:
//
//   - A read that names its account replaces the pair outright.
//   - A failed or unrecognized read keeps the last known pair and records
//     the bounded reason beside it; with no known pair it publishes
//     nothing. It never touches the identity on its own, so retained
//     windows never ride under a blank account.
//   - A successful read that names no account cannot be attributed, so it
//     is treated as unrecognized: its windows never publish.
//   - A successful read that names the same account but reports no
//     windows, while that account's windows are published, is treated as
//     unrecognized and keeps them. A different account with no windows
//     replaces the pair; an account with nothing to report is truthful.
//   - An unsupported reading is authoritative and clears the pair.
//
// The login verdict derives from the read as received, so a read the
// provider answered successfully stays ok=true even when its payload is
// unusable.
func (q *quotaState) applyCodexDefaultProbe(accountID, plan string, probed agent.UsageLimits, at time.Time) {
	q.codexAt = at
	if check := agent.UsageAuthCheckAfterProbe(agent.UsageHarnessCodex, &probed, at); check != nil {
		q.codexAuth = check
	}
	published := q.codex != nil && q.codex.Unavailable == nil
	effective := probed
	if probed.Unavailable == nil {
		checkedAt := probed.CheckedAt
		if checkedAt == "" {
			checkedAt = agent.ISOTime(at)
		}
		switch {
		case accountID == "":
			effective = agent.MakeUnavailableUsageLimits(checkedAt, agent.UsageUnavailableUnrecognized, codexNoAccountMessage)
		case len(probed.Windows) == 0 && published && accountID == q.codexID && len(q.codex.Windows) > 0:
			effective = agent.MakeUnavailableUsageLimits(checkedAt, agent.UsageUnavailableUnrecognized, codexNoWindowsMessage)
		}
	}
	u := effective.Unavailable
	switch {
	case u == nil:
		q.codex = &effective
		q.codexID = accountID
		q.codexPlan = plan
		q.codexFailure = nil
	case (u.Reason == agent.UsageUnavailableProbeFailed || u.Reason == agent.UsageUnavailableUnrecognized) && published:
		// Keep the last known pair; only the reason changes.
		reason := *u
		q.codexFailure = &reason
	default:
		q.codex = &effective
		q.codexID = ""
		q.codexPlan = ""
		q.codexFailure = nil
	}
}

// codexPublishedLimits copies the published default Codex limits and
// attaches the latest read's failure reason, when the windows are
// retained from an earlier read. The caller holds q.mu.
func (q *quotaState) codexPublishedLimits() agent.UsageLimits {
	out := copyUsageLimits(q.codex)
	if q.codexFailure != nil {
		u := *q.codexFailure
		out.Unavailable = &u
	}
	return out
}

// noteClaudeProbe records one claude usage-read outcome under the same
// rules, login check included.
func (q *quotaState) noteClaudeProbe(accountID string, probed agent.UsageLimits, at time.Time) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.claude = agent.ResolveUsageLimitsAfterProbe(q.claude, &probed)
	q.claudeAt = at
	if check := agent.UsageAuthCheckAfterProbe(agent.UsageHarnessClaude, &probed, at); check != nil {
		q.claudeAuth = check
	}
	if q.claude != nil && q.claude.Unavailable == nil {
		q.claudeID = accountID
	}
}

func (q *quotaState) recordClaudeSlotAttempt(home, accountID string, probed agent.UsageLimits, at time.Time, isDefault bool) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.claudeAttempts == nil {
		q.claudeAttempts = make(map[string]claudeSlotAttempt)
	}
	// Ordered writes: a late completion from an older attempt never
	// replaces a newer result, for the slot or the default projection.
	if existing, ok := q.claudeAttempts[home]; ok && existing.at.After(at) {
		return
	}
	// A usage read without an attributable login is unknown, even when the
	// slot previously verified: the windows cannot be attributed to any
	// account, so the local attempt carries no windows and no verdict.
	slotLimits := probed
	slotAccountID := accountID
	if probed.Unavailable == nil && accountID == "" {
		checkedAt := probed.CheckedAt
		if checkedAt == "" {
			checkedAt = agent.ISOTime(at)
		}
		slotLimits = agent.MakeUnavailableUsageLimits(checkedAt, agent.UsageUnavailableProbeFailed, "Claude did not answer the identity request.")
		slotAccountID = ""
	}
	q.claudeAttempts[home] = claudeSlotAttempt{at: at, accountID: slotAccountID, limits: slotLimits, auth: agent.UsageAuthCheckAfterProbe(agent.UsageHarnessClaude, &slotLimits, at)}
	if !isDefault {
		return
	}
	q.claude = agent.ResolveUsageLimitsAfterProbe(q.claude, &probed)
	q.claudeAt = at
	if check := agent.UsageAuthCheckAfterProbe(agent.UsageHarnessClaude, &probed, at); check != nil {
		q.claudeAuth = check
	}
	if q.claude != nil && q.claude.Unavailable == nil {
		q.claudeID = accountID
	}
}

func (q *quotaState) claudeSlotAttempt(home string) (claudeSlotAttempt, bool) {
	if q == nil {
		return claudeSlotAttempt{}, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	attempt, ok := q.claudeAttempts[home]
	return attempt, ok
}

// mapCodexPrograms translates provider program groups into public
// observation groups, owning every model slice. The observation encoder
// still allowlists models and tiers, so this mapping only renames fields.
func mapCodexPrograms(groups []providercodex.AccessProgramGroup) []observation.AccessProgram {
	if len(groups) == 0 {
		return nil
	}
	out := make([]observation.AccessProgram, 0, len(groups))
	for _, g := range groups {
		models := make([]string, len(g.Models))
		copy(models, g.Models)
		out = append(out, observation.AccessProgram{
			ProgramID: g.Program,
			State:     string(g.State),
			Tier:      g.Tier,
			Models:    models,
		})
	}
	return out
}

func copyAccessPrograms(src []observation.AccessProgram) []observation.AccessProgram {
	if src == nil {
		return nil
	}
	out := make([]observation.AccessProgram, len(src))
	for i, g := range src {
		out[i] = g
		if g.Models != nil {
			models := make([]string, len(g.Models))
			copy(models, g.Models)
			out[i].Models = models
		}
	}
	return out
}

func (q *quotaState) recordCodexSlotAttempt(home, accountID, plan string, probed agent.UsageLimits, programs []providercodex.AccessProgramGroup, at time.Time, isDefault bool) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.codexAttempts == nil {
		q.codexAttempts = make(map[string]codexSlotAttempt)
	}
	// Ordered writes: a late completion from an older attempt never
	// replaces a newer result for its slot. The default projection has
	// its own clock: a stale default attempt that started before a newer
	// scan published must not regress the default identity, quota and
	// programs, even when its slot key differs after a home rotation.
	// The slot write still lands so a re-declared home keeps its latest
	// reading, but the default stays paired with its own publication.
	if existing, ok := q.codexAttempts[home]; ok && existing.at.After(at) {
		return
	}
	mapped := mapCodexPrograms(programs)
	// A slot attempt publishes its own latest read. A read that names no
	// account cannot be attributed, so its windows never publish under a
	// blank identity; the login verdict still derives from the read as
	// received.
	slotLimits := probed
	slotPlan := plan
	if probed.Unavailable == nil && accountID == "" {
		checkedAt := probed.CheckedAt
		if checkedAt == "" {
			checkedAt = agent.ISOTime(at)
		}
		slotLimits = agent.MakeUnavailableUsageLimits(checkedAt, agent.UsageUnavailableUnrecognized, codexNoAccountMessage)
		slotPlan = ""
	}
	q.codexAttempts[home] = codexSlotAttempt{at: at, accountID: accountID, plan: slotPlan, limits: slotLimits, auth: agent.UsageAuthCheckAfterProbe(agent.UsageHarnessCodex, &probed, at), programs: mapped}
	if !isDefault {
		return
	}
	// Stale default completion: the default already moved forward on a
	// newer attempt start, so keep the paired identity, quota and
	// programs instead of republishing the older login alongside them.
	if !q.codexAt.IsZero() && q.codexAt.After(at) {
		return
	}
	q.applyCodexDefaultProbe(accountID, plan, probed, at)
	q.codexPrograms = copyAccessPrograms(mapped)
}

func (q *quotaState) codexSlotAttempt(home string) (codexSlotAttempt, bool) {
	if q == nil {
		return codexSlotAttempt{}, false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	attempt, ok := q.codexAttempts[home]
	return attempt, ok
}

// noteCodexUpdate folds one turn-driven codex update into the published
// snapshot. Windows merge by ID; omitted windows are unchanged.
func (q *quotaState) noteCodexUpdate(update agent.UsageLimitsUpdate, at time.Time) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.codex = agent.ApplyUsageLimitsUpdate(q.codex, update, agent.ISOTime(at))
}

// noteClaudeUpdate folds one streamed claude update into the published
// snapshot.
func (q *quotaState) noteClaudeUpdate(update agent.UsageLimitsUpdate, at time.Time) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.claude = agent.ApplyUsageLimitsUpdate(q.claude, update, agent.ISOTime(at))
}

// noteMuseProbe records one muse login-check outcome: the check
// proves a supported CLI is installed, never usage windows, so the
// muse entry always carries an empty window set beside its verdict.
// A verdict — ok or refused — publishes the entry outright; only a
// read that never reached the CLI leaves the previous entry
// untouched. Every attempt advances the probe clock, so retries stay
// inside the 5-minute cadence even when the read fails.
func (q *quotaState) noteMuseProbe(accountID string, probed agent.UsageLimits, at time.Time) {
	if q == nil {
		return
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	q.museAt = at
	if check := agent.UsageAuthCheckAfterProbe(agent.UsageHarnessMuse, &probed, at); check != nil {
		q.museAuth = check
		q.museID = accountID
		q.muse = &agent.UsageLimits{CheckedAt: agent.ISOTime(at), Windows: []agent.UsageWindow{}}
	}
}

// Subscription-window exhaustion claim admission refuses a poll-claimed
// host-session whose cached subscription allowance is exhausted, before
// AcceptWorkWithDetail can reserve or spawn. The decision is structural only:
// it never parses prose and never infers exhaustion from agent.UpstreamError
// or a provider 429.
const (
	subscriptionWindowExhaustedContractVersion = "subscription-window-exhausted/v1"
	subscriptionWindowExhaustedCode            = "subscription_window_exhausted"
)

// subscriptionWindowExhaustedError refuses an exhausted host-session claim.
// resetAt is the canonical RFC3339 effective reset; usable reports whether
// every blocking window supplied a valid future instant — the only case that
// may publish the typed NACK member. An unusable reset still refuses (fail
// closed) when the snapshot is fresh; the prose stays fixed so identical
// text never gains authority. A stale snapshot or a reset at or before now
// admits, so the refusal never wedges on a cache the probe has not refreshed.
type subscriptionWindowExhaustedError struct {
	resetAt string
	usable  bool
}

func (e *subscriptionWindowExhaustedError) Error() string {
	return "subscription window exhausted"
}

// quotaClaimAdmission decides whether a poll-claimed session may proceed
// past claim admission given this host's cached quota snapshot. It runs over
// the locked snapshot copy; a nil daemon admits. The refusal is armed by
// EnableSubscriptionWindowExhaustionRefusal: with the flag off (the default)
// every item is admitted, exactly as before the refusal existed.
func (d *Daemon) quotaClaimAdmission(spec SessionSpec) error {
	if d == nil || !d.opts.EnableSubscriptionWindowExhaustionRefusal {
		return nil
	}
	return decideQuotaClaimAdmission(d.QuotaSnapshot(), spec.AuthMode, spec.Harness, time.Now())
}

// parseQuotaInstant parses a snapshot instant in either RFC3339 form the
// snapshots carry (ISOTime renders RFC3339Nano, which also reads plain
// RFC3339). It reports false on a missing or malformed value.
func parseQuotaInstant(value string) (time.Time, bool) {
	if value == "" {
		return time.Time{}, false
	}
	if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
		return parsed, true
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

// quotaSnapshotFresh reports whether a snapshot CheckedAt still verifies the
// host: a missing, malformed, or older-than-TTL reading is unknown and
// admits. The probe interval stays below the TTL, so a live harness keeps
// its snapshot fresh; a stale one means the cache has not been refreshed
// since the window may have reset.
func quotaSnapshotFresh(checkedAt string, now time.Time) bool {
	parsed, ok := parseQuotaInstant(checkedAt)
	if !ok {
		return false
	}
	return now.Sub(parsed) <= quotaConsumerFreshnessTTL
}

// decideQuotaClaimAdmission is the clock-parameterized admission decision over
// one copied snapshot. It refuses only host-session claims whose harness
// matches a cached account with a fresh, still-blocking exhausted window
// (UsedPercent >= 100 with a valid future reset); anything else preserves
// current admission (nil). A reset at or before now means the window has
// reset and admits; a stale snapshot admits as unknown. Only a fresh
// snapshot with a missing or malformed reset fails closed without the typed
// member, bounded by the freshness TTL. The effective reset is the latest
// future RFC3339 instant across all still-blocking windows.
func decideQuotaClaimAdmission(accounts []agent.UsageAccount, authMode, harness string, now time.Time) error {
	if authMode != string(agent.AuthHostSession) || harness == "" {
		return nil
	}
	var matched *agent.UsageAccount
	for i := range accounts {
		if accounts[i].Provider == harness {
			matched = &accounts[i]
			break
		}
	}
	if matched == nil {
		return nil
	}
	if !quotaSnapshotFresh(matched.Limits.CheckedAt, now) {
		return nil
	}
	latest := time.Time{}
	sawBlocking := false
	for _, window := range matched.Limits.Windows {
		if window.UsedPercent < 100 {
			continue
		}
		reset, ok := parseQuotaInstant(window.ResetsAt)
		if !ok {
			return &subscriptionWindowExhaustedError{}
		}
		if !reset.After(now) {
			// The window has reset since the snapshot was taken: it no
			// longer blocks this harness.
			continue
		}
		sawBlocking = true
		if reset.After(latest) {
			latest = reset
		}
	}
	if !sawBlocking {
		return nil
	}
	return &subscriptionWindowExhaustedError{resetAt: latest.UTC().Format(time.RFC3339), usable: true}
}

// quotaServedClaimLanes is the set of claim lanes the subscription-window
// exhaustion gate measures a snapshot against. Suspending the whole poll
// request stops every lane on the response — the session lane, the other
// auth modes, and the non-session lanes riding it (kg extraction, landing
// triggers, inbox) — so the gate may only suspend when every lane this host
// could serve is freshly exhausted. Any served lane the snapshot does not
// freshly block counts as available and keeps the poll open; the exhausted
// harness is then refused per item after the poll.
type quotaServedClaimLanes struct {
	// harnesses are the host-session lanes this host can serve, by harness
	// name. A served harness with no fresh blocking snapshot — none, stale,
	// unsupported, or a harness with no probe at all — is available.
	harnesses []string
	// otherAuthModes reports whether the host can serve key-carried
	// (non-host-session) sessions. Their credentials ride the session rather
	// than the host login, so subscription windows never bind them and the
	// lane is always available.
	otherAuthModes bool
}

// quotaClaimHarnessForProvider maps a registered runtime provider name onto
// the host-session harness lane it can serve. The quota-tracked harnesses
// and the real harness providers without a quota probe alike map onto
// themselves; ok is false for names that can never serve a poll-claimed
// session (stub is test-only, shell is interactive-only PTY whose headless
// spawn fails loudly by design), so neither constrains claiming.
func quotaClaimHarnessForProvider(name string) (string, bool) {
	switch name {
	case "", "stub", "shell":
		return "", false
	default:
		return name, true
	}
}

// quotaServedClaimLanesForSnapshot derives the served lanes from what the
// host declares plus what its snapshot shows. The registered runtime
// registry states which harnesses this host can run; a configured quota
// probe declares its harness served even before its first reading lands;
// snapshot providers speak for a host with no runtime view at all (nil
// registry), where failing closed on the snapshots is the only safe
// posture. A host with a registered runtime can additionally serve
// key-carried sessions, so its other-auth-mode lane is always available;
// a host with no runtime view declares nothing beyond its snapshots, and
// an embedder that serves key-carried work without a registry wires a
// trivial ProviderRegistry (two methods) to say so.
func quotaServedClaimLanesForSnapshot(accounts []agent.UsageAccount, probes map[string]string, registry ProviderRegistry) quotaServedClaimLanes {
	set := map[string]struct{}{}
	add := func(harness string) {
		if harness == "" {
			return
		}
		set[harness] = struct{}{}
	}
	for i := range accounts {
		add(accounts[i].Provider)
	}
	for harness := range probes {
		add(harness)
	}
	if registry != nil {
		for _, name := range registry.Names() {
			if harness, ok := quotaClaimHarnessForProvider(name); ok {
				add(harness)
			}
		}
	}
	served := quotaServedClaimLanes{otherAuthModes: registry != nil}
	for harness := range set {
		served.harnesses = append(served.harnesses, harness)
	}
	return served
}

// quotaExhaustionSuspendsClaiming is the host-wide, pre-claim counterpart of
// the per-item admission decision. A subscription window binds one harness's
// host-session lane only. The gate suspends ONLY when every served lane is
// freshly still-blocking (UsedPercent >= 100 with a future reset, or a
// fresh missing/malformed reset that fails closed); otherwise the poll
// request still goes out and the per-item admission refuses only the
// exhausted harness's host-session items. Stale snapshots and past resets
// admit as available, so the gate reopens on reset or probe refresh without
// a restart. It never parses prose and never infers exhaustion from endpoint
// errors or 429s. On a fully-blocked host the stopped poll also pauses the
// non-session lanes riding the same response until the window resets.
func quotaExhaustionSuspendsClaiming(accounts []agent.UsageAccount, served quotaServedClaimLanes, now time.Time) (bool, string) {
	fresh := map[string]bool{}
	blocked := map[string]bool{}
	latest := map[string]time.Time{}
	sawUnusable := false
	for i := range accounts {
		harness := accounts[i].Provider
		if harness == "" || !quotaSnapshotFresh(accounts[i].Limits.CheckedAt, now) {
			continue
		}
		fresh[harness] = true
		for _, window := range accounts[i].Limits.Windows {
			if window.UsedPercent < 100 {
				continue
			}
			reset, ok := parseQuotaInstant(window.ResetsAt)
			if !ok {
				blocked[harness] = true
				sawUnusable = true
				continue
			}
			if !reset.After(now) {
				continue
			}
			blocked[harness] = true
			if reset.After(latest[harness]) {
				latest[harness] = reset
			}
		}
	}
	// One available served lane keeps the poll open: a harness without a
	// fresh blocking snapshot can still claim — its items, the other auth
	// modes, and the non-session lanes on the same response keep flowing,
	// while the exhausted harness is refused per item after the poll.
	for _, harness := range served.harnesses {
		if !fresh[harness] || !blocked[harness] {
			return false, ""
		}
	}
	if served.otherAuthModes {
		// Key-carried sessions never consume a subscription window.
		return false, ""
	}
	overallLatest := time.Time{}
	if len(blocked) == 0 {
		return false, ""
	}
	for harness := range blocked {
		if latest[harness].After(overallLatest) {
			overallLatest = latest[harness]
		}
	}
	if !overallLatest.IsZero() {
		return true, "subscription window exhausted until " + overallLatest.UTC().Format(time.RFC3339)
	}
	if sawUnusable {
		return true, "subscription window exhausted (awaiting fresh quota probe)"
	}
	return false, ""
}

// quotaSuspendsClaiming reports whether this host's cached quota snapshot
// must stop the poll loop from claiming new work. Nil-safe: no snapshot
// never suspends. Armed by EnableSubscriptionWindowExhaustionRefusal: with
// the flag off (the default) claiming is never suspended, exactly as before
// the refusal existed.
func (d *Daemon) quotaSuspendsClaiming(now time.Time) (bool, string) {
	if d == nil || !d.opts.EnableSubscriptionWindowExhaustionRefusal {
		return false, ""
	}
	accounts := d.QuotaSnapshot()
	served := quotaServedClaimLanesForSnapshot(accounts, d.opts.QuotaProbeBinaries, d.opts.ProviderRegistry)
	return quotaExhaustionSuspendsClaiming(accounts, served, now)
}

// museProbeDue reports whether the muse login check may fire now.
func (q *quotaState) museProbeDue(now time.Time) bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return agent.UsageProbeAllowed(q.museAt, now, providercodex.RateLimitsProbeInterval)
}

// codexProbeDue reports whether the codex quota probe may fire now.
func (q *quotaState) codexProbeDue(now time.Time) bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return agent.UsageProbeAllowed(q.codexAt, now, providercodex.RateLimitsProbeInterval)
}

// claudeProbeDue reports whether the claude usage read may fire now.
func (q *quotaState) claudeProbeDue(now time.Time) bool {
	if q == nil {
		return false
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	return agent.UsageProbeAllowed(q.claudeAt, now, providercodex.RateLimitsProbeInterval)
}
