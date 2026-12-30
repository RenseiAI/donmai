package runner

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/prompt"
	"github.com/RenseiAI/donmai/provider/harness/claude"
	"github.com/RenseiAI/donmai/stagewire"
)

// untrustedSpawnProvider is an interactive provider whose first starts fail
// because the workspace trust entry could not be written.
type untrustedSpawnProvider struct {
	*promptCaptureInteractiveProvider
	failures, spawns int
}

func (p *untrustedSpawnProvider) Spawn(ctx context.Context, spec agent.Spec) (agent.Handle, error) {
	p.spawns++
	if p.spawns <= p.failures {
		p.raw = spec
		return nil, fmt.Errorf("%w: %w: attempt %d: the lock stayed busy", agent.ErrSpawnFailed, agent.ErrWorkspaceTrustNotRecorded, p.spawns)
	}
	return p.promptCaptureInteractiveProvider.Spawn(ctx, spec)
}

func runInteractiveForAttendance(t *testing.T, failures int, change func(*QueuedWork)) (*runnerHarness, *untrustedSpawnProvider, *Result, error) {
	t.Helper()
	t.Setenv(envAttachURL, "")
	t.Setenv(envAttachToken, "")
	provider := &untrustedSpawnProvider{failures: failures, promptCaptureInteractiveProvider: &promptCaptureInteractiveProvider{
		name: agent.ProviderClaude, caps: (&claude.Provider{}).Capabilities(), manifest: (&claude.Provider{}).Manifest(),
	}}
	h := newRunnerHarness(t)
	h.runner.registry = NewRegistry()
	if err := h.runner.registry.Register(provider); err != nil {
		t.Fatal(err)
	}
	qw := h.queuedWork("ATTENDANCE-1")
	qw.Mode = prompt.InteractiveRunMode
	qw.InitialPrompt = "seed"
	qw.ResolvedProfile.Provider = agent.ProviderClaude
	change(&qw)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	res, err := h.runner.Run(ctx, qw)
	return h, provider, res, err
}

// TestRun_AttendanceReachesTheProvider: the provider gets the work item's
// attendance, and the session stays human-controlled.
func TestRun_AttendanceReachesTheProvider(t *testing.T) {
	_, provider, res, err := runInteractiveForAttendance(t, 0, func(qw *QueuedWork) { qw.Attendance = agent.AttendanceUnattended })
	if err != nil || res.Status != "completed" {
		t.Fatalf("Run = %+v, %v", res, err)
	}
	if got, mode := provider.raw.Attendance, agent.PromptModeForSpec(provider.raw); got != agent.AttendanceUnattended || mode != agent.PromptModeHumanControlled {
		t.Errorf("spec attendance %q, prompt mode %q", got, mode)
	}
}

// TestTranslateSpec_AttendanceChangesNothingElse: the prompt mode, the
// permissions and the tools do not depend on the attendance.
func TestTranslateSpec_AttendanceChangesNothingElse(t *testing.T) {
	t.Parallel()
	translate := func(attendance agent.Attendance) agent.Spec {
		qw := QueuedWork{QueuedWork: prompt.QueuedWork{SessionID: "s", Mode: prompt.InteractiveRunMode, Attendance: attendance}}
		return translateSpec(qw, (&claude.Provider{}).Capabilities(), SpecInputs{Cwd: "/work", Prompt: "seed", Autonomous: true})
	}
	want := translate("")
	if want.Attendance != "" {
		t.Errorf("a work item without the field has attendance %q", want.Attendance)
	}
	for _, attendance := range []agent.Attendance{agent.AttendanceAttended, agent.AttendanceUnattended} {
		got := translate(attendance)
		if got.Attendance != attendance {
			t.Errorf("attendance = %q, want %q", got.Attendance, attendance)
		}
		got.Attendance = ""
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%q changes more than the attendance:\n%+v\n%+v", attendance, got, want)
		}
	}
}

// TestRun_UntrustedStartIsRetriedAndReported: a start that fails for its trust
// entry is tried again under the work item's retry policy. When every try
// fails, the session is reported as failed with the reason of the last one.
func TestRun_UntrustedStartIsRetriedAndReported(t *testing.T) {
	for name, tc := range map[string]struct {
		retry                *stagewire.Retry
		failures, wantSpawns int
		wantFailed           bool
	}{
		"succeeds on the last try": {&stagewire.Retry{Retries: 2}, 2, 3, false},
		"every try fails":          {&stagewire.Retry{Retries: 2}, 9, 3, true},
		"no retry policy":          {nil, 9, 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			h, provider, res, err := runInteractiveForAttendance(t, tc.failures, func(qw *QueuedWork) {
				qw.Attendance, qw.Retry = agent.AttendanceUnattended, tc.retry
			})
			if provider.spawns != tc.wantSpawns {
				t.Errorf("%d starts, want %d", provider.spawns, tc.wantSpawns)
			}
			if !tc.wantFailed {
				if err != nil || res.Status != "completed" {
					t.Fatalf("Run = %+v, %v; want a completed session", res, err)
				}
				return
			}
			if !errors.Is(err, agent.ErrWorkspaceTrustNotRecorded) || res.Status != "failed" || res.FailureMode != FailureSpawn || res.FailurePhase != "spawn" {
				t.Fatalf("Run = %+v, %v; want a failed start", res, err)
			}
			body, err := h.runner.poster.PrepareTerminalStatusBody(t.Context(), res.SessionID, res.Result, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range []string{`"failureMode":"spawn-failed"`, agent.ErrWorkspaceTrustNotRecorded.Error(), fmt.Sprintf("attempt %d: the lock stayed busy", tc.wantSpawns)} {
				if !strings.Contains(string(body), want) {
					t.Errorf("report lacks %q: %s", want, body)
				}
			}
		})
	}
}
