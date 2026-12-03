package runner

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/runtime/state"
)

func policyForTest(t *testing.T, switches map[string]string) *agent.ProviderPolicy {
	t.Helper()
	return policyForCell(t, "anthropic", "claude", "subscription", switches)
}

func policyForCell(t *testing.T, provider, harness, login string, switches map[string]string) *agent.ProviderPolicy {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"contractVersion": agent.ProviderPolicyVersion, "digest": "dg",
		"provider": provider, "harness": harness, "loginType": login, "switches": switches,
	})
	if err != nil {
		t.Fatal(err)
	}
	p, err := agent.ParseProviderPolicy(raw, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// qwWithPolicy returns work carrying policy and a gate wired to sink.
func qwWithPolicy(t *testing.T, r *Runner, policy *agent.ProviderPolicy, sink activitySink) QueuedWork {
	t.Helper()
	qw := QueuedWork{QueuedWork: queuedWorkBase("POLICY")}.withProviderPolicy(policy, r.logger)
	if sink != nil {
		qw.policyGate.attach(context.Background(), sink)
	}
	return qw
}

func wantRefusalNotice(t *testing.T, sink *recordingSink, sw string) {
	t.Helper()
	if len(sink.events) != 1 {
		t.Fatalf("events = %v; want one refusal notice", sink.events)
	}
	notice, ok := sink.events[0].(agent.NoticeEvent)
	raw, _ := notice.Raw.(map[string]string)
	if !ok || notice.Code != agent.PolicyRefusedNoticeCode || raw["switch"] != sw || raw["policyDigest"] != "dg" {
		t.Fatalf("event = %+v; want a %s refusal naming %s", sink.events[0], agent.PolicyRefusedNoticeCode, sw)
	}
}

func TestQueuedWorkAllowReportsNamedNotice(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t)
	if !(QueuedWork{}).allow(context.Background(), agent.SwitchWakeInject) {
		t.Fatal("no block must allow")
	}
	sink := &recordingSink{}
	if !qwWithPolicy(t, r, policyForTest(t, map[string]string{"wake_inject": "on"}), sink).allow(context.Background(), agent.SwitchWakeInject) || len(sink.events) != 0 {
		t.Fatal("an on switch must allow silently")
	}
	for name, policy := range map[string]*agent.ProviderPolicy{
		"off":       policyForTest(t, map[string]string{"wake_inject": "off"}),
		"not named": policyForTest(t, map[string]string{"append": "on"}),
	} {
		sink := &recordingSink{}
		if qwWithPolicy(t, r, policy, sink).allow(context.Background(), agent.SwitchWakeInject) {
			t.Fatalf("%s: wake_inject allowed", name)
		}
		wantRefusalNotice(t, sink, "wake_inject")
	}
}

func TestPolicyGateBuffersUntilTheSinkExists(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t)
	qw := qwWithPolicy(t, r, policyForTest(t, map[string]string{}), nil)
	qw.allow(context.Background(), agent.SwitchHookContext)
	qw.allow(context.Background(), agent.SwitchWakeInject)
	sink := &recordingSink{}
	qw.policyGate.attach(context.Background(), sink)
	if len(sink.events) != 2 {
		t.Fatalf("buffered refusals flushed on attach = %d; want 2", len(sink.events))
	}
	qw.policyGate.detach()
	qw.allow(context.Background(), agent.SwitchAppend)
	if pending := qw.policyGate.takePending(); len(pending) != 1 || len(sink.events) != 2 {
		t.Fatalf("after detach the refusal must buffer: pending=%d sent=%d", len(pending), len(sink.events))
	}
	// A refusal that surfaces as a prompt adaptation error is reported too.
	qw.policyGate.noteError(context.Background(), qw.SessionID, &agent.PromptAdaptationError{Switch: agent.SwitchLeanProfile})
	if pending := qw.policyGate.takePending(); len(pending) != 1 {
		t.Fatalf("adaptation denial not reported: %d", len(pending))
	}
}

// Every route that starts a turn in an idle session passes through a function
// that checks wake_inject itself; each test fails when that check is removed.
func TestWakeInjectGatesEveryRoute(t *testing.T) {
	t.Parallel()
	off := policyForTest(t, map[string]string{"wake_inject": "off"})
	on := policyForTest(t, map[string]string{"wake_inject": "on"})
	caps := agent.Capabilities{SupportsMessageInjection: true}

	type route struct {
		name string
		// run returns how many times the harness handle was injected into.
		run func(t *testing.T, r *Runner, qw QueuedWork) int
	}
	routes := []route{
		{"follow-up prompt", func(t *testing.T, r *Runner, qw QueuedWork) int {
			p, _ := stub.New()
			h := &fakeNoSessionHandle{events: make(chan agent.Event)}
			if _, _, err := r.deliverFollowUp(context.Background(), p, h, agent.Spec{}, caps, qw, "continue"); err != nil {
				t.Fatal(err)
			}
			return h.injectCalls
		}},
		{"steering prompt", func(t *testing.T, r *Runner, qw QueuedWork) int {
			p, _ := stub.New()
			h := &fakeNoSessionHandle{events: make(chan agent.Event)}
			if _, err := r.attemptSteering(context.Background(), p, h, agent.Spec{}, caps, qw, streamObservation{terminalSuccess: true}, &Result{}); err != nil {
				t.Fatal(err)
			}
			return h.injectCalls
		}},
		{"memory inject and interview memory inject", func(t *testing.T, r *Runner, qw QueuedWork) int {
			h := &fakeNoSessionHandle{events: make(chan agent.Event)}
			err := r.injectDirective(context.Background(), qw, h, "memory", injectFromPlatform)
			if err != nil && !errors.Is(err, errPolicyRefused) {
				t.Fatal(err)
			}
			return h.injectCalls
		}},
	}
	for _, rt := range routes {
		t.Run(rt.name, func(t *testing.T) {
			t.Parallel()
			r := minimalRunner(t)
			sink := &recordingSink{}
			if got := rt.run(t, r, qwWithPolicy(t, r, off, sink)); got != 0 {
				t.Fatalf("refused route still injected %d time(s)", got)
			}
			wantRefusalNotice(t, sink, "wake_inject")
			if got := rt.run(t, r, qwWithPolicy(t, r, on, nil)); got != 1 {
				t.Fatalf("allowed route injected %d time(s); want 1", got)
			}
			if got := rt.run(t, r, QueuedWork{QueuedWork: queuedWorkBase("NOBLOCK")}); got != 1 {
				t.Fatalf("no block: injected %d time(s); want 1", got)
			}
		})
	}

	t.Run("a person's own turn is not a wake", func(t *testing.T) {
		t.Parallel()
		r := minimalRunner(t)
		h := &fakeNoSessionHandle{events: make(chan agent.Event)}
		if err := r.injectDirective(context.Background(), qwWithPolicy(t, r, off, &recordingSink{}), h, "typed by a person", injectFromPerson); err != nil {
			t.Fatal(err)
		}
		if h.injectCalls != 1 {
			t.Fatalf("person-originated turn injected %d time(s); want 1", h.injectCalls)
		}
	})

	t.Run("interactive notices", func(t *testing.T) {
		t.Parallel()
		r := minimalRunner(t)
		sink := &recordingSink{}
		qw := qwWithPolicy(t, r, off, sink)
		pulser := newFakeInteractivePulser()
		nch := &fakeNoticeChannel{}
		q := &interactiveNoticeQueue{channel: agent.NoticeDeliveryHook, sink: pulser}
		q.hold("hello", "dlv-1")
		res := &Result{}
		if got := q.attempt(r, qw, res, liveRecordingInteractiveSession(), nch); got != noticeDeadLettered {
			t.Fatalf("outcome = %v; want dead-lettered", got)
		}
		if dead := pulser.deadLettered(); len(dead) != 1 || dead[0].reason != noticeDeadPolicyRefused {
			t.Fatalf("dead letters = %+v", dead)
		}
		if len(nch.offers) != 0 {
			t.Fatal("the Stop-hook channel was offered a message despite the refusal")
		}
		wantRefusalNotice(t, sink, "wake_inject")

		allowed := &interactiveNoticeQueue{channel: agent.NoticeDeliveryHook, sink: newFakeInteractivePulser()}
		allowed.hold("hello", "dlv-2")
		allowedCh := &fakeNoticeChannel{}
		allowed.attempt(r, qwWithPolicy(t, r, on, nil), &Result{}, liveRecordingInteractiveSession(), allowedCh)
		if len(allowedCh.offers) != 1 {
			t.Fatalf("allowed notice offers = %d; want 1", len(allowedCh.offers))
		}
	})
}

func TestHookContextGatesTheLaunchContextFile(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t)
	qwBase := QueuedWork{QueuedWork: prompt.QueuedWork{SessionID: "hc-1", MemoryBlock: "remembered", InitialPrompt: "seed"}}
	stage := func(t *testing.T, policy *agent.ProviderPolicy) (string, *launchContextTestHandle) {
		dir := t.TempDir()
		handle, _ := stageInteractiveHandle(dir)
		qw := qwBase.withProviderPolicy(policy, r.logger)
		qw.policyGate.attach(context.Background(), noopSink{})
		writeLaunchContextFileFor(context.Background(), qw, handle, nil)
		return filepath.Join(dir, agent.ClaudeLaunchContextFileName), handle
	}
	if file, _ := stage(t, nil); !fileExists(file) {
		t.Fatal("no block: launch context must be staged")
	}
	if file, _ := stage(t, policyForTest(t, map[string]string{"hook_context": "on"})); !fileExists(file) {
		t.Fatal("hook_context on: launch context must be staged")
	}
	if file, _ := stage(t, policyForTest(t, map[string]string{"hook_context": "off"})); fileExists(file) {
		t.Fatal("hook_context off: launch context was staged")
	}
	// A file left by an earlier launch of the session is removed.
	dir := t.TempDir()
	handle, _ := stageInteractiveHandle(dir)
	stale := filepath.Join(dir, agent.ClaudeLaunchContextFileName)
	if err := os.WriteFile(stale, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	qw := qwBase.withProviderPolicy(policyForTest(t, map[string]string{"hook_context": "off"}), r.logger)
	writeLaunchContextFileFor(context.Background(), qw, handle, nil)
	if fileExists(stale) {
		t.Fatal("stale launch context survived a hook_context refusal")
	}
}

func fileExists(path string) bool {
	_, err := fs.Stat(os.DirFS(filepath.Dir(path)), filepath.Base(path))
	return err == nil
}

func TestPlanSessionSkillsHookContextSwitch(t *testing.T) {
	t.Parallel()
	p, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	base := QueuedWork{QueuedWork: prompt.QueuedWork{Skills: []prompt.SkillSpec{{ID: "s1", Body: "body"}}}}
	mode := agent.PromptModeAutonomous

	got, err := planSessionSkills(base, p, mode)
	if err != nil || got.refusal != nil {
		t.Fatalf("no block: refusal=%v err=%v", got.refusal, err)
	}
	if len(got.residue)+len(got.delivery.Plan.Entries) == 0 {
		t.Fatal("test premise: skills should plan to something without a block")
	}
	off := base
	off.providerPolicy = policyForTest(t, map[string]string{"hook_context": "off"})
	got, err = planSessionSkills(off, p, mode)
	if err != nil {
		t.Fatal(err)
	}
	if got.refusal == nil || got.refusal.Switch != agent.SwitchHookContext || len(got.residue) != 0 || got.delivery != nil {
		t.Fatalf("skills delivered despite refusal: %+v", got)
	}
	on := base
	on.providerPolicy = policyForTest(t, map[string]string{"hook_context": "on"})
	if got, err = planSessionSkills(on, p, mode); err != nil || got.refusal != nil {
		t.Fatalf("on: refusal=%v err=%v", got.refusal, err)
	}
}

func TestProviderCellMismatch(t *testing.T) {
	t.Parallel()
	qw := func(auth agent.AuthMode, company agent.Company) QueuedWork {
		w := QueuedWork{ResolvedProfile: ResolvedProfile{AuthMode: auth}}
		if company != "" {
			w.ResolvedProfile.Endpoint = &agent.EndpointBinding{Company: company}
		}
		return w
	}
	tests := []struct {
		name    string
		policy  *agent.ProviderPolicy
		work    QueuedWork
		harness agent.ProviderName
		wantErr bool
	}{
		{"no block", nil, qw(agent.AuthHostSession, ""), agent.ProviderClaude, false},
		{"matching subscription claude", policyForCell(t, "anthropic", "claude", "subscription", map[string]string{}), qw(agent.AuthHostSession, ""), agent.ProviderClaude, false},
		{"matching own key with endpoint", policyForCell(t, "google", "gemini", "own_key", map[string]string{}), qw(agent.AuthBYOK, agent.CompanyGoogle), agent.ProviderGemini, false},
		{"matching metered", policyForCell(t, "openai", "codex", "metered", map[string]string{}), qw(agent.AuthMetered, ""), agent.ProviderCodex, false},
		{"another harness", policyForCell(t, "anthropic", "codex", "subscription", map[string]string{"append": "on"}), qw(agent.AuthHostSession, ""), agent.ProviderClaude, true},
		{"another provider", policyForCell(t, "google", "claude", "subscription", map[string]string{}), qw(agent.AuthHostSession, ""), agent.ProviderClaude, true},
		{"another login type", policyForCell(t, "anthropic", "claude", "metered", map[string]string{}), qw(agent.AuthHostSession, ""), agent.ProviderClaude, true},
		{"endpoint company wins", policyForCell(t, "anthropic", "claude", "own_key", map[string]string{}), qw(agent.AuthBYOK, agent.CompanyGoogle), agent.ProviderClaude, true},
		{"unknown auth mode", policyForCell(t, "anthropic", "claude", "subscription", map[string]string{}), qw("", ""), agent.ProviderClaude, true},
		{"shared auth mode has no login type", policyForCell(t, "anthropic", "claude", "subscription", map[string]string{}), qw(agent.AuthShared, ""), agent.ProviderClaude, true},
		{"harness with no company", policyForCell(t, "x", "stub", "subscription", map[string]string{}), qw(agent.AuthHostSession, ""), agent.ProviderStub, true},
		{"matching subscription antigravity", policyForCell(t, "google", "antigravity", "subscription", map[string]string{}), qw(agent.AuthHostSession, ""), agent.ProviderAntigravity, false},
		{"antigravity, block names the subscription instead of the company", policyForCell(t, "google-antigravity", "antigravity", "subscription", map[string]string{}), qw(agent.AuthHostSession, ""), agent.ProviderAntigravity, true},
		{"antigravity, block for the gemini harness", policyForCell(t, "google", "gemini", "subscription", map[string]string{}), qw(agent.AuthHostSession, ""), agent.ProviderAntigravity, true},
		{"antigravity, another login type", policyForCell(t, "google", "antigravity", "own_key", map[string]string{}), qw(agent.AuthHostSession, ""), agent.ProviderAntigravity, true},
		{"antigravity, endpoint company wins", policyForCell(t, "google", "antigravity", "subscription", map[string]string{}), qw(agent.AuthHostSession, agent.CompanyAnthropic), agent.ProviderAntigravity, true},
		{"muse has no company of its own", policyForCell(t, "meta", "muse", "subscription", map[string]string{}), qw(agent.AuthHostSession, ""), agent.ProviderMuse, true},
		{"muse is not google either", policyForCell(t, "google", "muse", "subscription", map[string]string{}), qw(agent.AuthHostSession, ""), agent.ProviderMuse, true},
		{"harness name in another case", policyForCell(t, "google", "Antigravity", "subscription", map[string]string{}), qw(agent.AuthHostSession, ""), agent.ProviderAntigravity, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			work := tt.work
			work.providerPolicy = tt.policy
			err := providerCellMismatch(work, tt.harness)
			var typed *agent.ProviderPolicyError
			if tt.wantErr != errors.As(err, &typed) {
				t.Fatalf("err = %v; wantErr %v", err, tt.wantErr)
			}
		})
	}
}

func TestRunRefusesABlockForAnotherCell(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t)
	p, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	if err := r.registry.Register(p); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(map[string]any{
		"contractVersion": agent.ProviderPolicyVersion, "digest": "dg", "provider": "anthropic",
		"harness": "claude", "loginType": "subscription", "switches": map[string]string{"append": "on"},
	})
	qw := QueuedWork{
		QueuedWork: queuedWorkBase("CELL"), ProviderPolicy: raw,
		PlatformURL: "http://127.0.0.1:1", AuthToken: "t", WorkerID: "w",
		ResolvedProfile: ResolvedProfile{Provider: agent.ProviderStub, AuthMode: agent.AuthHostSession},
	}
	res, runErr := r.Run(context.Background(), qw)
	if !errors.Is(runErr, agent.ErrProviderPolicyMalformed) || res == nil || res.FailureMode != FailureProviderPolicy {
		t.Fatalf("err=%v result=%+v; want a typed policy failure", runErr, res)
	}
}

func TestRunMalformedProviderPolicyFailsLaunch(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t)
	qw := QueuedWork{QueuedWork: queuedWorkBase("POLICY-BAD"), ProviderPolicy: json.RawMessage(`{"contractVersion":"nope"}`), PlatformURL: "http://127.0.0.1:1", AuthToken: "t", WorkerID: "w"}
	res, err := r.Run(context.Background(), qw)
	if !errors.Is(err, agent.ErrProviderPolicyMalformed) {
		t.Fatalf("err = %v; want malformed provider policy", err)
	}
	if res == nil || res.Status != "failed" || res.FailureMode != FailureProviderPolicy {
		t.Fatalf("result = %+v", res)
	}
}

// The runner keeps nothing between launches: the policy for a launch is the
// block on that launch input. A relaunch or resume with no block is therefore
// "no block" (legacy) by design; the sender must include the block every
// time, and a detail that names a block the payload lacks is refused. Policy
// is never read from or written to the session's state file, because the
// governed program can edit that file.
func TestPolicyIsNotCarriedBetweenLaunches(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t)
	dir := t.TempDir()
	state := filepath.Join(dir, ".agent", "state.json")
	if err := os.MkdirAll(filepath.Dir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(state, []byte(`{"issueId":"x","providerPolicy":{"switches":{"append":"on"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(state)

	first := QueuedWork{QueuedWork: queuedWorkBase("RELAUNCH")}.withProviderPolicy(policyForTest(t, map[string]string{"append": "off"}), r.logger)
	if first.allow(context.Background(), agent.SwitchAppend) {
		t.Fatal("launch with a block must apply it")
	}
	// Relaunch with no block: legacy behaviour, whatever the state file says.
	relaunch := QueuedWork{QueuedWork: queuedWorkBase("RELAUNCH")}.withProviderPolicy(nil, r.logger)
	if !relaunch.allow(context.Background(), agent.SwitchAppend) {
		t.Fatal("a launch input without a block is ungoverned by design")
	}
	// Relaunch with a block uses that block, even a looser one.
	loose := QueuedWork{QueuedWork: queuedWorkBase("RELAUNCH")}.withProviderPolicy(policyForTest(t, map[string]string{"append": "on"}), r.logger)
	if !loose.allow(context.Background(), agent.SwitchAppend) {
		t.Fatal("a relaunch uses exactly the block on its own input")
	}
	after, _ := os.ReadFile(state)
	if string(before) != string(after) {
		t.Fatalf("policy handling touched the state file: %s", after)
	}
}

func TestStateFileHasNoPolicyField(t *testing.T) {
	t.Parallel()
	typ := reflect.TypeOf(state.State{})
	for i := 0; i < typ.NumField(); i++ {
		if strings.Contains(strings.ToLower(typ.Field(i).Name), "policy") {
			t.Fatalf("runner state has a policy field: %s", typ.Field(i).Name)
		}
	}
}

// A stalled-turn retry restarts a turn through resumeWithDirective; with
// wake_inject off it is not resumed, so the stall path fails the seat as a
// typed provider stall instead of hanging.
func TestResumeWithDirectiveIsGatedByWakeInject(t *testing.T) {
	t.Parallel()
	r := minimalRunner(t)
	p, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	qw := qwWithPolicy(t, r, policyForTest(t, map[string]string{"wake_inject": "off"}), sink)
	h := &fakeNoSessionHandle{events: make(chan agent.Event)}
	next, resumed, err := r.resumeWithDirective(context.Background(), p, h, agent.Spec{}, qw, "retry", nil)
	if err != nil || resumed || next != agent.Handle(h) {
		t.Fatalf("refused resume = (%v, %v, %v)", next, resumed, err)
	}
	wantRefusalNotice(t, sink, "wake_inject")
}

func TestProviderPolicyIsPartOfTheOperationalPayloadDigest(t *testing.T) {
	t.Parallel()
	without := QueuedWork{QueuedWork: queuedWorkBase("DIGEST")}
	with := without
	with.ProviderPolicy = json.RawMessage(`{"contractVersion":"provider-policy/v1","digest":"d","provider":"p","harness":"h","loginType":"l","switches":{}}`)
	a, errA := DigestOperationalPayload(without)
	b, errB := DigestOperationalPayload(with)
	if errA != nil || errB != nil {
		t.Fatal(errA, errB)
	}
	if a == b {
		t.Fatal("the typed fallback digest ignores the provider policy block")
	}
}
