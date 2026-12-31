package runner

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/stub"
	"github.com/RenseiAI/donmai/runtime/heartbeat"
	"github.com/RenseiAI/donmai/stagewire"
)

// slowStartProvider is a harness that does not finish its start on its own.
type slowStartProvider struct {
	agent.Provider
	started         chan struct{}
	spawns, resumes atomic.Int32
	// late makes the start succeed although its context has ended, and fails makes
	// it fail at once.
	late, fails bool
	// stops counts how often the harness of a late start was stopped.
	stops atomic.Int32
}

type stopCountingHandle struct {
	agent.Handle
	stops *atomic.Int32
}

func (h stopCountingHandle) Stop(ctx context.Context) error {
	h.stops.Add(1)
	return h.Handle.Stop(ctx)
}

func (p *slowStartProvider) wait(ctx context.Context) error {
	p.started <- struct{}{}
	if p.fails {
		return errors.New("no harness")
	}
	<-ctx.Done()
	return ctx.Err()
}

func (p *slowStartProvider) Spawn(ctx context.Context, spec agent.Spec) (agent.Handle, error) {
	p.spawns.Add(1)
	err := p.wait(ctx)
	if p.late {
		handle, err := p.Provider.Spawn(context.WithoutCancel(ctx), spec)
		return stopCountingHandle{handle, &p.stops}, err
	}
	return nil, errors.Join(agent.ErrSpawnFailed, err)
}

func (p *slowStartProvider) Resume(ctx context.Context, _ string, _ agent.Spec) (agent.Handle, error) {
	p.resumes.Add(1)
	return nil, errors.Join(agent.ErrSpawnFailed, p.wait(ctx))
}

func (p *slowStartProvider) Capabilities() agent.Capabilities {
	c := p.Provider.Capabilities()
	c.SupportsSessionResume = true
	return c
}

// TestALostSessionDoesNotFinishItsStart: an operator stops the session, or another
// worker takes it over, while the harness starts.
func TestALostSessionDoesNotFinishItsStart(t *testing.T) {
	t.Parallel()
	stopped := map[string]any{"refreshed": true, "stop": true}
	for _, test := range []struct {
		name   string
		answer map[string]any
		resume bool
		late   bool
		retry  *stagewire.Retry // The start fails at once and is tried again under this policy.
		want   string
	}{
		{name: "stopped", answer: stopped, want: FailureOperatorCancelled},
		{name: "taken over", answer: map[string]any{"refreshed": false}, want: FailureLostOwnership},
		{name: "stopped during a resume", answer: stopped, resume: true, want: FailureOperatorCancelled},
		{name: "stopped at the very end of the start", answer: stopped, late: true, want: FailureOperatorCancelled},
		{name: "stopped between two attempts", answer: stopped, retry: &stagewire.Retry{Retries: 1, BackoffSeconds: 30}, want: FailureOperatorCancelled},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			h := newRunnerHarness(t)
			var lost atomic.Bool
			original := h.server.Config.Handler
			h.server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/lock-refresh") && lost.Load() {
					_ = json.NewEncoder(w).Encode(test.answer)
					return
				}
				original.ServeHTTP(w, r)
			})
			base, err := stub.New()
			if err != nil {
				t.Fatal(err)
			}
			provider := &slowStartProvider{Provider: base, started: make(chan struct{}, 10), late: test.late, fails: test.retry != nil}
			h.runner.registry = NewRegistry()
			if err := h.runner.registry.Register(provider); err != nil {
				t.Fatal(err)
			}
			h.runner.hbInterval = 5 * time.Millisecond
			qw := h.queuedWork("stop-during-start")
			qw.Retry = test.retry
			if test.resume {
				qw.NativeResume = &agent.NativeResume{ConversationID: "conversation", Briefing: "briefing"}
			}
			go func() {
				<-provider.started
				lost.Store(true)
			}()
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			began := time.Now()
			res, err := h.runner.Run(ctx, qw)
			if !errors.Is(err, heartbeat.ErrLostOwnership) {
				t.Errorf("error = %v, want %v", err, heartbeat.ErrLostOwnership)
			}
			if res == nil || res.Status != "failed" || res.FailureMode != test.want || res.Error == "" {
				t.Fatalf("result = %+v, want failure mode %s and its reason", res, test.want)
			}
			if took := time.Since(began); test.retry != nil && took >= 25*time.Second {
				t.Errorf("the run ended after %s, want an end during the pause of %d s", took, test.retry.BackoffSeconds)
			}
			wantSpawns, wantResumes := int32(1), int32(0)
			if test.resume {
				wantSpawns, wantResumes = 0, 1
			}
			if s, r := provider.spawns.Load(), provider.resumes.Load(); s != wantSpawns || r != wantResumes {
				t.Errorf("starts = %d, resumes = %d; want %d and %d", s, r, wantSpawns, wantResumes)
			}
			if test.late && provider.stops.Load() == 0 {
				t.Error("the harness that still came up was not stopped")
			}
		})
	}
}

// TestAStoppedRunnerHasNotLostItsSession: the runner itself is stopped while the
// harness starts. Nobody has stopped the session or taken it over.
func TestAStoppedRunnerHasNotLostItsSession(t *testing.T) {
	t.Parallel()
	h := newRunnerHarness(t)
	base, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	provider := &slowStartProvider{Provider: base, started: make(chan struct{}, 10)}
	h.runner.registry = NewRegistry()
	if err := h.runner.registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	go func() {
		<-provider.started
		cancel()
	}()
	res, err := h.runner.Run(ctx, h.queuedWork("stopped-runner"))
	if err == nil || errors.Is(err, heartbeat.ErrLostOwnership) {
		t.Errorf("error = %v, want one that does not say the session is lost", err)
	}
	if res == nil || res.Status != "failed" || res.FailureMode == FailureLostOwnership || res.FailureMode == FailureOperatorCancelled {
		t.Errorf("result = %+v, want a failure that is neither a stop nor a takeover", res)
	}
}

// contextProvider keeps the context of its start.
type contextProvider struct {
	agent.Provider
	atStart context.Context
}

func (p *contextProvider) Spawn(ctx context.Context, spec agent.Spec) (agent.Handle, error) {
	p.atStart = ctx
	return p.Provider.Spawn(ctx, spec)
}

// TestAStartedHarnessKeepsItsContext: a harness may end with the context of its
// start, so nothing but the run may end that.
func TestAStartedHarnessKeepsItsContext(t *testing.T) {
	t.Parallel()
	h := newRunnerHarness(t)
	base, err := stub.New()
	if err != nil {
		t.Fatal(err)
	}
	provider := &contextProvider{Provider: base}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pulser, err := heartbeat.New(heartbeat.Config{SessionID: "s", WorkerID: "w", IssueID: "i", BaseURL: h.server.URL, AuthToken: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.runner.spawnWhileOwned(ctx, provider, agent.Spec{}, &QueuedWork{}, pulser); err != nil {
		t.Fatal(err)
	}
	if err := provider.atStart.Err(); err != nil {
		t.Errorf("the context of the start ended with the start: %v", err)
	}
	cancel()
	if provider.atStart.Err() == nil {
		t.Error("the context of the start outlives the run")
	}
}
