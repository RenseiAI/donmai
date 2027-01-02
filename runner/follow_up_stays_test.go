package runner

import (
	"bytes"
	"context"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/kit"
	"github.com/RenseiAI/donmai/internal/testlimit"
	"github.com/RenseiAI/donmai/runtime/heartbeat"
	"github.com/RenseiAI/donmai/stagewire"
)

type noStart struct{ agent.HarnessProvider }

func (noStart) Spawn(context.Context, agent.Spec) (agent.Handle, error) {
	return nil, agent.ErrSpawnFailed
}

// lockedLog collects log lines of a session's goroutines.
type lockedLog struct {
	mu  sync.Mutex
	out strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.out.Write(p)
}

// TestFollowUpStays plays whole sessions that fail or ask to close. A follow-up
// leaves the work item where it is, without even a start, unless a QA or review
// answer printed a rejection. A first run with the same turns moves it.
func TestFollowUpStays(t *testing.T) {
	t.Parallel()
	const pass, fail, reject, closing = "WORK_RESULT: passed", "WORK_RESULT: failed", "REVIEW_VERDICT: REQUEST_CHANGES", "WORK_RESULT: close obsolete"
	fatal := func(text string) verdictScriptTurn {
		return verdictScriptTurn{text: text, providerError: "401 Unauthorized" + agent.ProviderErrorNotRetryableSuffix}
	}
	left := func(turn verdictScriptTurn) verdictScriptTurn {
		turn.during = func(t *testing.T, cwd string) {
			if err := os.WriteFile(filepath.Join(cwd, "change.go"), []byte("package change\n"), 0o600); err != nil {
				t.Error(err)
			}
			for _, args := range [][]string{{"add", "change.go"}, {"commit", "-q", "-m", "left by the follow-up"}} {
				if out, err := runGit(context.Background(), cwd, gitIdentity{Name: "test", Email: "test@example.com"}, args...); err != nil {
					t.Errorf("%v: %v %s", args, err, out)
				}
			}
		}
		return turn
	}
	spent := verdictScriptTurn{events: concat(modelCall("Checking.", 1100, "checks"), modelCall("Rebasing.", 50, "rebase"))}
	budget := func(cfg *scriptedSession) { cfg.budget = tokenBudget() }
	noHarness := func(cfg *scriptedSession) {
		cfg.provider = func(h agent.HarnessProvider) agent.Provider { return noStart{h} }
	}
	deferred := func(cfg *scriptedSession) {
		cfg.work = func(q *QueuedWork) { q.DeferFailureTransition = true }
	}
	noCheckout := func(cfg *scriptedSession) {
		cfg.repositoryFree, cfg.work = false, func(q *QueuedWork) { q.Repository = "/nonexistent/repository" }
	}
	idle := func(cfg *scriptedSession) { cfg.idleTimeout = time.Minute }
	oldRejection := func(cfg *scriptedSession) {
		cfg.kitComposer = func(root string, _ kit.CompositionTarget, _ []kit.Selection) (*kit.ToolchainDemand, error) {
			writeVerdictFile(t, root, failedManifest)
			return &kit.ToolchainDemand{}, nil
		}
	}
	hang := func(turn verdictScriptTurn) []verdictScriptTurn {
		turn.hang = true
		return []verdictScriptTurn{turn}
	}
	// Breaks off. The retry plays next, and the last turn of them repeats.
	breaks := func(turn verdictScriptTurn, next ...verdictScriptTurn) []verdictScriptTurn {
		if turn.providerError = interrupted; next == nil {
			next = []verdictScriptTurn{{text: "Looking.", providerError: interrupted}}
		}
		turns := append([]verdictScriptTurn{turn}, next...)
		for range 7 {
			turns = append(turns, next[len(next)-1])
		}
		return turns
	}
	declinesFirst := func(turn verdictScriptTurn) verdictScriptTurn {
		turn.events = []agent.Event{agent.AssistantTextEvent{Text: "WORK_RESULT: blocked"}}
		return turn
	}
	idleRetries := func(cfg *scriptedSession) { cfg.inject, cfg.idleTimeout = "", time.Minute }
	retries := func(cfg *scriptedSession) { cfg.inject = "" }
	rejectFile := verdictScriptTurn{manifest: failedManifest, text: "Done."}
	rejected := answerSeen{move: "failure", feedback: "failed"}
	stopped := answerSeen{move: "failure"} // a stopped session sends no feedback
	staysFailed, staysClosed := "follow-up-failed", "follow-up-close"
	for _, tc := range []struct {
		name, work string
		turns      []verdictScriptTurn
		set        func(*scriptedSession)
		reason     string // of the stage record
		want       answerSeen
		legacy     string // the move on the path without transitions
		first      string // the writes of a first run with transitions
	}{
		{"no verdict", "qa", []verdictScriptTurn{fatal("Looking.")}, nil, staysFailed, answerSeen{feedback: "unknown"}, "", "state-start state-failure"},
		{"no verdict", "development", []verdictScriptTurn{fatal("Looking.")}, nil, staysFailed, answerSeen{feedback: "unknown"}, "", "state-start state-failure"},
		{"no verdict", "review", []verdictScriptTurn{fatal("Looking.")}, nil, staysFailed, answerSeen{feedback: "unknown"}, "", ""},
		{"no verdict", "acceptance", []verdictScriptTurn{fatal("Looking.")}, nil, staysFailed, answerSeen{feedback: "unknown"}, "", ""},
		{"pass before", "development", []verdictScriptTurn{{text: pass}, fatal("Looking.")}, nil, staysFailed, answerSeen{feedback: "unknown"}, "", ""},
		{"rejection", "qa", []verdictScriptTurn{fatal(reject)}, nil, "provider-error", answerSeen{move: "failure", review: "REQUEST_CHANGES", feedback: "failed"}, "Rejected", ""},
		{"rejection", "review", []verdictScriptTurn{fatal(fail)}, nil, "provider-error", answerSeen{move: "failure", work: "failed", feedback: "failed"}, "", ""},
		{"rejection", "acceptance", []verdictScriptTurn{fatal(fail)}, nil, staysFailed, answerSeen{work: "failed", feedback: "failed"}, "", ""},
		{"marker, then hangs", "qa", hang(verdictScriptTurn{text: fail}), idle, FailureNoProgress, stopped, "", ""},
		{"review verdict, then hangs", "qa", hang(verdictScriptTurn{text: reject}), idle, FailureNoProgress, stopped, "", ""},
		{"review verdict, then hangs", "review", hang(verdictScriptTurn{text: reject}), idle, FailureNoProgress, stopped, "", ""},
		{"verdict file, then hangs", "qa", hang(rejectFile), idle, FailureNoProgress, stopped, "", ""},
		{"marker, retries fail", "qa", breaks(verdictScriptTurn{text: fail}), retries, FailureProviderError, rejected, "Rejected", ""},
		{"review verdict, retries fail", "qa", breaks(verdictScriptTurn{text: reject}), retries, FailureProviderError, rejected, "Rejected", ""},
		{"review verdict, retries fail", "review", breaks(verdictScriptTurn{text: reject}), retries, FailureProviderError, rejected, "", ""},
		{"verdict file, retries fail", "qa", breaks(rejectFile), retries, FailureProviderError, rejected, "Rejected", ""},
		{"second answer rejects, then hangs", "qa", append([]verdictScriptTurn{{text: "The limit is three."}}, hang(verdictScriptTurn{text: fail})...), idle, FailureNoProgress, stopped, "", ""},
		{"rejection, retry passes", "qa", breaks(verdictScriptTurn{text: fail}, verdictScriptTurn{text: pass}), retries, "passed", answerSeen{move: "success", work: "passed", feedback: "passed"}, "Delivered", ""},
		{"rejection, retry answers", "qa", breaks(verdictScriptTurn{text: fail}, verdictScriptTurn{text: "The limit is three."}), retries, "answer-only", answerSeen{feedback: "unknown"}, "", ""},
		{"rejection, empty retries", "qa", breaks(verdictScriptTurn{text: fail}, verdictScriptTurn{}), retries, FailureContinuationsUnproductive, rejected, "Rejected", ""},
		{"rejection, empty retry, then fails", "qa", breaks(verdictScriptTurn{text: reject}, verdictScriptTurn{}, fatal("Looking.")), retries, FailureProviderError, rejected, "Rejected", ""},
		{"rejection, empty retry, then hangs", "review", breaks(verdictScriptTurn{text: reject}, verdictScriptTurn{}, hang(verdictScriptTurn{text: "Looking."})[0]), idleRetries, FailureNoProgress, stopped, "", ""},
		{"rejection, retry without verdict, work left", "qa", breaks(verdictScriptTurn{text: fail}, left(verdictScriptTurn{text: "Looking."}), verdictScriptTurn{text: "Looking."}), retries, FailureContinuationsUnproductive, rejected, "Rejected", ""},
		{"decline, then rejection, then hangs", "qa", append([]verdictScriptTurn{{text: "The limit is three."}}, hang(declinesFirst(verdictScriptTurn{text: fail}))...), idle, FailureNoProgress, stopped, "", ""},
		{"rejection, work left", "qa", []verdictScriptTurn{left(verdictScriptTurn{text: reject})}, nil, "failed", answerSeen{move: "failure", review: "REQUEST_CHANGES", feedback: "unknown"}, "", ""},
		{"verdict file from before", "qa", []verdictScriptTurn{fatal("Looking.")}, oldRejection, staysFailed, answerSeen{feedback: "unknown"}, "", ""},
		{"work left", "qa", []verdictScriptTurn{left(fatal("Looking."))}, nil, staysFailed, answerSeen{feedback: "unknown"}, "", ""},
		{"budget", "development", []verdictScriptTurn{spent}, budget, staysFailed, answerSeen{}, "", "state-start state-failure"},
		{"no harness", "qa", []verdictScriptTurn{{text: pass}}, noHarness, staysFailed, answerSeen{}, "", "state-start state-failure"},
		{"no checkout", "qa", nil, noCheckout, staysFailed, answerSeen{}, "", "state-start state-failure"},
		{"idle", "qa", []verdictScriptTurn{{text: "Looking.", hang: true}}, idle, staysFailed, answerSeen{}, "", "state-start state-failure"},
		{"no pull request", "development", []verdictScriptTurn{left(verdictScriptTurn{text: "Done."})}, nil, "no-pull-request", answerSeen{feedback: "unknown"}, "", "state-start state-failure"},
		{"deferred", "qa", []verdictScriptTurn{fatal("Looking.")}, deferred, staysFailed, answerSeen{feedback: "unknown"}, "", "state-start"},
		{"deferred rejection", "qa", []verdictScriptTurn{fatal(fail)}, deferred, "deferred-provider-error", answerSeen{work: "failed", feedback: "failed"}, "", ""},
		{"close", "qa", []verdictScriptTurn{{text: closing}}, nil, staysClosed, answerSeen{feedback: "unknown"}, "", "state-start state-close"},
		{"close, broken off", "acceptance", []verdictScriptTurn{fatal(closing)}, nil, staysClosed, answerSeen{feedback: "unknown"}, "", ""},
		{"close, work left", "qa", []verdictScriptTurn{left(verdictScriptTurn{text: closing})}, nil, staysClosed, answerSeen{feedback: "unknown"}, "", ""},
		{"decline, work left", "qa", []verdictScriptTurn{left(verdictScriptTurn{text: "WORK_RESULT: blocked"})}, nil, "blocked", answerSeen{move: "blocked", feedback: "unknown"}, "Rejected", ""},
	} {
		session := func(platform *recordingPlatformServer) scriptedSession {
			cfg := scriptedSession{workType: tc.work, repositoryFree: tc.work != "development" && !strings.HasSuffix(tc.name, "work left"), turns: tc.turns, platform: platform}
			if len(tc.turns) > 1 {
				cfg.inject = "And now?"
			}
			if tc.set != nil {
				tc.set(&cfg)
			}
			return cfg
		}
		for _, path := range []string{"stage", "legacy"} {
			t.Run(tc.work+"/"+tc.name+"/"+path, func(t *testing.T) {
				t.Parallel()
				want := tc.want
				if path == "legacy" {
					want.move = tc.legacy
				}
				got, res := runAnswer(t, path, "", session(newRecordingPlatformServer(t)))
				if got != want {
					t.Errorf("got  %+v\nwant %+v\nstatus %q, error %q", got, want, res.Status, res.Error)
				}
				if path == "stage" && (res.StageTransition.Reason != tc.reason || res.StageTransition.CommentPosted || res.StageStart == nil || res.StageStart.Attempted != (want.move != "") || (want.move == "" && res.StageStart.Reason != tc.reason)) {
					t.Errorf("start %+v, end %+v, want the reason %q", res.StageStart, res.StageTransition, tc.reason)
				}
			})
		}
		if tc.first == "" {
			continue
		}
		t.Run(tc.work+"/"+tc.name+"/first run", func(t *testing.T) {
			t.Parallel()
			platform := newRecordingPlatformServer(t)
			cfg := session(platform)
			work := cfg.work
			cfg.postSession, cfg.work = true, func(q *QueuedWork) {
				if q.Transitions = stageTransitionsFixture(); work != nil {
					work(q)
				}
			}
			runScriptedSession(t, cfg)
			if got := strings.Join(platform.issueWrites, " "); got != tc.first {
				t.Errorf("writes %q, want %q", got, tc.first)
			}
		})
	}
}

// TestDroppedMessageMoves checks a launch that did not repeat the new message. The
// run did the stage's own work, so its failure moves the work item.
func TestDroppedMessageMoves(t *testing.T) {
	t.Parallel()
	for name, set := range map[string]func(*QueuedWork){
		"another stage prompt": func(q *QueuedWork) { q.StagePrompt = "Finish the task." },
		"resume not started": func(q *QueuedWork) {
			q.ResumeBriefing, q.NativeResume = "", &agent.NativeResume{Prompt: "How many retries?"}
		},
	} {
		for path, move := range map[string]string{"stage": "failure", "legacy": "Rejected"} {
			t.Run(name+"/"+path, func(t *testing.T) {
				t.Parallel()
				got, _ := runAnswer(t, path, "", scriptedSession{
					workType: "qa", repositoryFree: true, work: set,
					turns: []verdictScriptTurn{{text: "Looking.", providerError: "401 Unauthorized" + agent.ProviderErrorNotRetryableSuffix}},
				})
				if want := (answerSeen{move: move, feedback: "unknown"}); got != want {
					t.Errorf("got  %+v\nwant %+v", got, want)
				}
			})
		}
	}
}

// TestDroppedMessageStart checks the start of a run whose message was dropped. It
// is written as for a first run, also if the run then stays or never starts.
func TestDroppedMessageStart(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		set  func(*QueuedWork)
		want string
	}{
		"no verdict": {func(q *QueuedWork) {
			q.ResumeBriefing, q.NativeResume = "", &agent.NativeResume{Prompt: "How many retries?"}
		}, "state-start"},
		"no checkout": {func(q *QueuedWork) {
			q.StagePrompt, q.Repository = "Finish the task.", "/nonexistent/repository"
		}, "state-start state-failure"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			platform := newRecordingPlatformServer(t)
			runScriptedSession(t, scriptedSession{
				workType: "qa", repositoryFree: name == "no verdict", postSession: true, platform: platform,
				turns: []verdictScriptTurn{{text: "Looked."}},
				work: func(q *QueuedWork) {
					q.Transitions, q.ResumeHasPrompt, q.ResumeBriefing = stageTransitionsFixture(), true, "Please check again."
					tc.set(q)
				},
			})
			if got := strings.Join(platform.issueWrites, " "); got != tc.want {
				t.Errorf("writes %q, want %q", got, tc.want)
			}
		})
	}
}

// TestLateStartAfterStop checks the held back start of a run whose message was
// dropped. Another worker or a person may have moved the work item since.
func TestLateStartAfterStop(t *testing.T) {
	t.Parallel()
	for failure, want := range map[string]string{
		FailureLostOwnership: "", FailureOperatorCancelled: "", FailureTimeout: "state-start",
	} {
		srv, calls, mu := stubProxyServer(t)
		qw := QueuedWork{QueuedWork: queuedWorkBase("LATE-" + failure)}
		qw.WorkType, qw.Transitions = WorkTypeQAStr, stageTransitionsFixture()
		res := resultOf("failed", failure, "", "")
		makePostSessionRunner(t, srv).finishStageTransition(context.Background(), qw, &res, nil)
		if states, _ := stateWrites(t, calls, mu); strings.Join(states, " ") != want || res.StageStart == nil || res.StageStart.Attempted != (want != "") || res.StageStart.Reason == "" {
			t.Errorf("%s: writes %q, start %+v, want %q", failure, states, res.StageStart, want)
		}
	}
}

// TestFollowUpStaysIsLogged checks that the path without transitions, which has no
// stage record, logs why a follow-up stays. It replaces the default logger, so it
// is not parallel.
func TestFollowUpStaysIsLogged(t *testing.T) {
	out := &lockedLog{}
	before, writer, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(out, nil)))
	t.Cleanup(func() {
		slog.SetDefault(before)
		log.SetOutput(writer) // SetDefault redirects the log package too
		log.SetFlags(flags)
	})
	runAnswer(t, "legacy", "", scriptedSession{workType: "qa", repositoryFree: true, turns: []verdictScriptTurn{{text: "WORK_RESULT: close obsolete"}}})
	out.mu.Lock()
	defer out.mu.Unlock()
	if got := strings.Count(out.out.String(), "reason=follow-up-close"); got != 1 {
		t.Errorf("the reason is logged %d times, want once", got)
	}
}

// TestRejectionIsRemembered checks what keeps and what takes back a rejection.
func TestRejectionIsRemembered(t *testing.T) {
	t.Parallel()
	qw, res := QueuedWork{ResumeHasPrompt: true}, resultOf("failed", FailureProviderError, "", "")
	qw.WorkType = WorkTypeQAStr
	for _, tc := range []struct {
		text string
		want bool
	}{{"Looking.", false}, {"WORK_RESULT: failed", true}, {"WORK_RESULT: passed", true}} {
		turn := streamObservation{messages: []string{tc.text}, lastAssistantText: tc.text}
		answerState{}.noteRejection(qw, &res, turn, manifestStamp{}, false)
		if got := qw.followUpRejects(&res); got != tc.want {
			t.Errorf("after %q: %t, want %t", tc.text, got, tc.want)
		}
	}
	for _, tc := range []struct {
		name     string
		answered bool
		verdict  streamObservation
		want     bool
	}{
		{"an answer", true, streamObservation{}, true},
		{"neither", false, streamObservation{}, false},
		{"a pass that left work", false, streamObservation{workResult: "passed"}, true},
		{"an approval that left work", false, streamObservation{reviewVerdict: "APPROVE"}, true},
		{"another rejection", true, streamObservation{workResult: "failed"}, false},
		{"another rejection after a pass", true, streamObservation{workResult: "passed", reviewVerdict: "REQUEST_CHANGES"}, false},
	} {
		if got := (answerState{answered: tc.answered, verdict: tc.verdict}).settlesRejection(); got != tc.want {
			t.Errorf("%s takes it back: %t, want %t", tc.name, got, tc.want)
		}
	}
	qw.ResumeHasPrompt, res.ReviewVerdict = false, "REQUEST_CHANGES"
	if qw.followUpRejects(&res) {
		t.Error("a first run counts as a follow-up")
	}
}

// TestAnswerTakesRejectionBack plays a rejection that broke off, a retry that
// answers, and a message that arrives meanwhile and whose turn fails.
func TestAnswerTakesRejectionBack(t *testing.T) {
	t.Parallel()
	platform := newRecordingPlatformServer(t)
	refreshed := func(after int) int {
		for end := time.Now().Add(testlimit.Hang); time.Now().Before(end); time.Sleep(time.Millisecond) {
			if _, n := platform.lastSessionClass(); n > after {
				return n
			}
		}
		t.Error("no heartbeat")
		return 0
	}
	arrives := func() {
		_, before := platform.lastSessionClass()
		platform.queueInject(heartbeat.InjectPayload{DeliveryID: "dlv-1", Text: "And now?"})
		for range 3 { // one under way, the one with the message, and the next
			before = refreshed(before)
		}
	}
	got, res := runAnswer(t, "stage", "", scriptedSession{
		workType: "qa", repositoryFree: true, platform: platform, heartbeatInterval: 5 * time.Millisecond,
		turns: []verdictScriptTurn{
			{text: "WORK_RESULT: failed", providerError: interrupted},
			{text: "The limit is three.", before: arrives},
			{text: "Looking.", providerError: "401 Unauthorized" + agent.ProviderErrorNotRetryableSuffix},
		},
	})
	if want := (answerSeen{feedback: "unknown"}); got != want || res.Status != "failed" || res.StageTransition.Reason != "follow-up-failed" {
		t.Errorf("got  %+v\nwant %+v\nstatus %q, error %q, end %+v", got, want, res.Status, res.Error, res.StageTransition)
	}
}

// TestStalledRejectionCounts checks a rejection printed in a request that was
// stopped and retried. The turn that fails afterwards says nothing of it.
func TestStalledRejectionCounts(t *testing.T) {
	t.Parallel()
	clock := newStallClock()
	got, res := runAnswer(t, "stage", "", scriptedSession{
		workType: "qa", repositoryFree: true, providerStallTimeout: stallWindow, idleClock: clock, providerStallRetries: 1,
		provider: func(base agent.HarnessProvider) agent.Provider {
			return &stallScriptProvider{HarnessProvider: base, t: t, clock: clock, says: "WORK_RESULT: failed", resumeTurns: [][]agent.Event{
				{agent.AssistantTextEvent{Text: "Looking."}, agent.ResultEvent{Success: false, Errors: []string{"401 Unauthorized" + agent.ProviderErrorNotRetryableSuffix}}},
			}}
		},
	})
	if want := (answerSeen{move: "failure", feedback: "failed"}); got != want || res.TurnContinuations == nil || res.TurnContinuations.Retried != 1 {
		t.Errorf("got  %+v\nwant %+v\nstatus %q, error %q, turn continuations %+v, want one retry", got, want, res.Status, res.Error, res.TurnContinuations)
	}
}

// TestFirstRunRejectionFeedback checks that the rule for the feedback of a failed
// follow-up does not reach a first run.
func TestFirstRunRejectionFeedback(t *testing.T) {
	t.Parallel()
	platform := newRecordingPlatformServer(t)
	runScriptedSession(t, scriptedSession{
		workType: "qa", repositoryFree: true, postSession: true, platform: platform,
		turns: []verdictScriptTurn{{text: "REVIEW_VERDICT: REQUEST_CHANGES", providerError: "401 Unauthorized" + agent.ProviderErrorNotRetryableSuffix}},
	})
	platform.mu.Lock()
	defer platform.mu.Unlock()
	if got := platform.feedback.QAResult; got != "unknown" {
		t.Errorf("feedback %q, want unknown", got)
	}
}

// TestNoStartWithoutTarget checks a follow-up whose outcome has the target "stay".
func TestNoStartWithoutTarget(t *testing.T) {
	t.Parallel()
	got, res := runAnswer(t, "stage", "", scriptedSession{
		workType: "qa", repositoryFree: true, turns: []verdictScriptTurn{{text: "WORK_RESULT: passed"}},
		work: func(q *QueuedWork) { q.Transitions.Success = &stagewire.Transition{} },
	})
	if want := (answerSeen{work: "passed", feedback: "passed"}); got != want || res.StageStart == nil || res.StageStart.Attempted {
		t.Errorf("got  %+v\nwant %+v\nstart %+v", got, want, res.StageStart)
	}
}

// TestFollowUpStaysRule checks that the rule is for headless runs only, and that a
// decline and a stop from outside keep their own rules.
func TestFollowUpStaysRule(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ runMode, failure, want string }{
		{"", FailureProviderError, "follow-up-failed"},
		{interactiveRunMode, FailureProviderError, ""},
		{"", FailureAgentBlocked, ""},
		{"", FailureOperatorCancelled, ""},
		{"", FailureTimeout, ""},
		{"", FailureLostOwnership, ""},
	} {
		qw := QueuedWork{ResumeHasPrompt: true}
		qw.WorkType, qw.Mode = WorkTypeQAStr, tc.runMode
		res := resultOf("failed", tc.failure, "", "")
		if got := qw.followUpStays(&res); got != tc.want {
			t.Errorf("mode %q, failure %q: %q, want %q", tc.runMode, tc.failure, got, tc.want)
		}
	}
}

// TestLateStartFails checks that a start that cannot be written is reported and
// does not stop the move, and that a cancelled run still tries it.
func TestLateStartFails(t *testing.T) {
	t.Parallel()
	srv, calls, mu := stubProxyServer(t)
	accept := srv.Config.Handler
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		if strings.Contains(string(body), "state-start") {
			http.Error(w, "no such state", http.StatusBadRequest)
			return
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
		accept.ServeHTTP(w, req)
	})
	qw := QueuedWork{QueuedWork: queuedWorkBase("LATE-START"), ResumeHasPrompt: true, answerOnly: true}
	qw.WorkType, qw.Transitions = WorkTypeQAStr, stageTransitionsFixture()
	res := resultOf("completed", "", "passed", "")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	makePostSessionRunner(t, srv).finishStageTransition(cancelled, qw, &res, nil)
	if states, _ := stateWrites(t, calls, mu); strings.Join(states, " ") != "state-success" || res.StageStart == nil || strings.Contains(res.StageStart.Error, "canceled") || res.StageStart.Error == "" || len(res.PostSessionWarnings) != 1 {
		t.Errorf("writes %q, start %+v, warnings %q", states, res.StageStart, res.PostSessionWarnings)
	}
}
