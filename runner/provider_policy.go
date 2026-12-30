package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sync"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/activity"
	"github.com/RenseiAI/donmai/runtime/heartbeat"
)

// policyGate is the per-session enforcement point for the provider policy
// block. It is created once at launch when a block is present and shared by
// pointer through every copy of the session's QueuedWork, so a check made at
// any depth of the loop reports through the same buffer and sink.
//
// Every refusal is logged and reported as a provider_policy_refused notice
// (switch name and digest only). Until the session's event sink exists
// refusals are buffered; whatever is still buffered when the launch ends is
// flushed through a short-lived sink so a refused launch is visible too.
type policyGate struct {
	policy *agent.ProviderPolicy
	logger *slog.Logger

	mu      sync.Mutex
	sink    activitySink
	pending []agent.NoticeEvent
}

func newPolicyGate(policy *agent.ProviderPolicy, logger *slog.Logger) *policyGate {
	return &policyGate{policy: policy, logger: logger}
}

// setPolicy replaces the policy the gate reports against (the launch
// reconciles the incoming block with the persisted one after the gate exists).
func (g *policyGate) setPolicy(policy *agent.ProviderPolicy) {
	g.mu.Lock()
	g.policy = policy
	g.mu.Unlock()
}

func (g *policyGate) digest() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.policy == nil {
		return ""
	}
	return g.policy.Digest
}

// refuse logs and reports one refusal.
func (g *policyGate) refuse(ctx context.Context, sessionID string, refusal *agent.PolicyRefusal) {
	if g == nil || refusal == nil {
		return
	}
	if g.logger != nil {
		g.logger.Warn("provider policy refused an action",
			"sessionId", sessionID, "switch", string(refusal.Switch), "policyDigest", refusal.Digest)
	}
	g.notify(ctx, refusal.Notice())
}

// notify sends notice to the event sink, or keeps it until there is one.
func (g *policyGate) notify(ctx context.Context, notice agent.NoticeEvent) {
	if g == nil {
		return
	}
	g.mu.Lock()
	sink := g.sink
	if sink == nil {
		g.pending = append(g.pending, notice)
	}
	g.mu.Unlock()
	if sink != nil {
		sink.Send(ctx, notice)
	}
}

// attach hands the gate the session's event sink and flushes what was
// buffered before it existed.
func (g *policyGate) attach(ctx context.Context, sink activitySink) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.sink = sink
	pending := g.pending
	g.pending = nil
	g.mu.Unlock()
	for _, notice := range pending {
		sink.Send(ctx, notice)
	}
}

// detach stops sending to the sink (it is about to close); later refusals
// buffer again.
func (g *policyGate) detach() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.sink = nil
	g.mu.Unlock()
}

func (g *policyGate) takePending() []agent.NoticeEvent {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	pending := g.pending
	g.pending = nil
	return pending
}

// noteError reports a refusal that surfaced as an error from another layer,
// such as a prompt adaptation denied by a switch.
func (g *policyGate) noteError(ctx context.Context, sessionID string, err error) {
	if g == nil || err == nil {
		return
	}
	var denial *agent.PromptAdaptationError
	if errors.As(err, &denial) && denial.Switch != "" {
		g.refuse(ctx, sessionID, &agent.PolicyRefusal{Switch: denial.Switch, Digest: g.digest()})
		return
	}
	var refusal *agent.PolicyRefusal
	if errors.As(err, &refusal) {
		g.refuse(ctx, sessionID, refusal)
	}
}

// allow reports whether the session's policy allows sw; with no block it
// always does. A refusal is reported through the gate.
func (qw QueuedWork) allow(ctx context.Context, sw agent.PolicySwitch) bool {
	err := qw.providerPolicy.Check(sw)
	if err == nil {
		return true
	}
	var refusal *agent.PolicyRefusal
	if errors.As(err, &refusal) {
		qw.policyGate.refuse(ctx, qw.SessionID, refusal)
	}
	return false
}

// withProviderPolicy returns qw carrying policy and its gate. The gate is
// created on first use (even for no policy) and reused afterwards, so every
// copy of the work item shares one refusal buffer.
func (qw QueuedWork) withProviderPolicy(policy *agent.ProviderPolicy, logger *slog.Logger) QueuedWork {
	qw.providerPolicy = policy
	if qw.policyGate == nil {
		qw.policyGate = newPolicyGate(policy, logger)
	} else {
		qw.policyGate.setPolicy(policy)
	}
	return qw
}

// errPolicyRefused is returned by injectDirective when the policy refuses the
// message. Callers skip the message; nothing was sent.
var errPolicyRefused = errors.New("runner: provider policy refused the message")

// injectOrigin says who started a message that injectDirective delivers.
type injectOrigin int

const (
	// injectFromPlatform is a message the platform or runner originated
	// (a memory block, a follow-up). Delivering it starts a turn nobody in
	// the session asked for, so it is a wake and needs wake_inject.
	injectFromPlatform injectOrigin = iota
	// injectFromPerson is a message a person typed into the session (an
	// interview turn). The person started that turn, so it is not a wake.
	injectFromPerson
)

// policedInjects keeps a message that wake_inject refuses out of a buffer that
// acknowledges what it takes. The message is reported as not delivered instead,
// so its sender learns of the refusal. Used on the heartbeat goroutine only.
type policedInjects struct {
	qw     QueuedWork
	accept func(heartbeat.InjectPayload) bool
	report interface {
		DeadLetterInject(deliveryID, reason string)
	}
	refused map[string]bool
}

func (p *policedInjects) offer(msg heartbeat.InjectPayload) bool {
	// In an interview a person types the user turns: they are no wake.
	typed := p.qw.isInterview() && msg.Kind == injectKindUser
	if typed || p.qw.providerPolicy.Allows(agent.SwitchWakeInject) {
		return p.accept(msg)
	}
	if !p.refused[msg.DeliveryID] { // The server repeats it until it has the report.
		if p.refused == nil {
			p.refused = map[string]bool{}
		}
		p.refused[msg.DeliveryID] = true
		ctx := context.Background()
		p.qw.allow(ctx, agent.SwitchWakeInject)
		p.qw.policyGate.notify(ctx, agent.MessageDeliveryNotice(agent.MessageNotDelivered, noticeDeadPolicyRefused, msg.DeliveryID))
	}
	p.report.DeadLetterInject(msg.DeliveryID, noticeDeadPolicyRefused)
	return false
}

// providerCellMismatch compares the block's cell with the session being
// launched and returns a typed error when they differ.
//
//   - harness: the block's harness must equal the selected harness provider's
//     name (for example "claude").
//   - provider: the model company. The bound endpoint's company when the
//     launch carries one; otherwise the harness's own company (claude is
//     anthropic, codex is openai, gemini and antigravity are google: the
//     Antigravity harness's only cell is the Google host sign-in, and
//     models of other companies are out of scope for it by contract; the
//     adapter itself does not refuse one). Any other harness with no
//     endpoint binding cannot establish a company, so a block is refused.
//   - loginType: derived from the resolved auth mode: host-session is
//     subscription, byok is own_key, metered is metered. Any other or empty
//     auth mode cannot be mapped, so a block is refused.
//
// All comparisons are exact and case-sensitive.
func providerCellMismatch(qw QueuedWork, harness agent.ProviderName) error {
	policy := qw.providerPolicy
	if policy == nil {
		return nil
	}
	fail := func(format string, args ...any) error {
		return &agent.ProviderPolicyError{Reason: "block is for another cell: " + fmt.Sprintf(format, args...)}
	}
	if policy.Harness != string(harness) {
		return fail("harness %q, session runs %q", policy.Harness, harness)
	}
	company := ""
	if qw.ResolvedProfile.Endpoint != nil && qw.ResolvedProfile.Endpoint.Company != "" {
		company = string(qw.ResolvedProfile.Endpoint.Company)
	} else {
		switch harness {
		case agent.ProviderClaude:
			company = string(agent.CompanyAnthropic)
		case agent.ProviderCodex:
			company = string(agent.CompanyOpenAI)
		case agent.ProviderGemini, agent.ProviderAntigravity:
			company = string(agent.CompanyGoogle)
		}
	}
	if company == "" {
		return fail("the session's model provider cannot be established")
	}
	if policy.Provider != company {
		return fail("provider %q, session uses %q", policy.Provider, company)
	}
	login := ""
	switch qw.ResolvedProfile.AuthMode {
	case agent.AuthHostSession:
		login = "subscription"
	case agent.AuthBYOK:
		login = "own_key"
	case agent.AuthMetered:
		login = "metered"
	}
	if login == "" {
		return fail("the session's login type cannot be established from auth mode %q", qw.ResolvedProfile.AuthMode)
	}
	if policy.LoginType != login {
		return fail("loginType %q, session uses %q", policy.LoginType, login)
	}
	return nil
}

// ProviderPolicyBlocksEqual reports whether two raw provider policy blocks
// hold the same JSON value; an absent block equals only an absent block.
func ProviderPolicyBlocksEqual(a, b json.RawMessage) bool {
	if len(a) == 0 || len(b) == 0 {
		return len(a) == 0 && len(b) == 0
	}
	var av, bv any
	if json.Unmarshal(a, &av) != nil || json.Unmarshal(b, &bv) != nil {
		return false
	}
	return reflect.DeepEqual(av, bv)
}

// startActivityPoster starts the per-session activity poster and returns it
// as the event sink with its stop function. Best-effort: a construction or
// start error is logged and the noop sink is returned so the caller carries
// on.
func (r *Runner) startActivityPoster(ctx context.Context, qw QueuedWork, providerName string) (activitySink, func()) {
	var credentialProvider activity.CredentialProvider
	if r.credentialProvider != nil {
		credentialProvider = func(ctx context.Context) (activity.RuntimeCredentials, error) {
			creds, err := r.credentialProvider(ctx)
			return activity.RuntimeCredentials{
				WorkerID:  creds.WorkerID,
				AuthToken: creds.AuthToken,
			}, err
		}
	}
	poster, err := activity.New(activity.Config{
		SessionID:          qw.SessionID,
		WorkerID:           qw.WorkerID,
		BaseURL:            qw.PlatformURL,
		AuthToken:          qw.AuthToken,
		CredentialProvider: credentialProvider,
		Traceparent:        qw.Traceparent,
		Tracestate:         qw.Tracestate,
		HTTPClient:         r.httpClient,
		Logger:             r.logger,
		// ProviderName flows onto the wire payload so the platform's
		// hook-bus bridge can build a faithful ProviderRef for the
		// reconstructed Layer 6 hook events.
		ProviderName: providerName,
	})
	if err != nil {
		r.logger.Warn("activity poster construct failed", "err", err)
		return noopSink{}, func() {}
	}
	if err := poster.Start(ctx); err != nil {
		r.logger.Warn("activity poster start failed", "err", err)
		return noopSink{}, func() {}
	}
	return poster, func() { _ = poster.Stop() }
}
