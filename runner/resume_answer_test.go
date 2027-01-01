package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
)

type resumedScript struct{ *verdictScriptProvider }

func (p resumedScript) Resume(ctx context.Context, _ string, spec agent.Spec) (agent.Handle, error) {
	return p.Spawn(ctx, spec)
}

func TestResumeAnswer(t *testing.T) {
	const answer = "The retry limit is three."
	for _, tc := range []struct {
		name, work                                     string
		native, legacy, dirty, commit, crash, delivery bool
		assistantOnly, fallback, retry, ownStage       bool
		sameStage                                      bool
		verdict, message                               string
	}{
		{name: "stage replaces briefing", work: "development", ownStage: true, delivery: true},
		{name: "stage repeats briefing", work: "development", sameStage: true},
		{name: "ordinary fallback", work: "development", fallback: true, delivery: true},
		{name: "message inside a word", work: "development", fallback: true, delivery: true, message: "go"},
		{name: "briefed fallback", work: "development", fallback: true},
		{name: "503 recovered", work: "development", retry: true},
		{name: "503 dirty", work: "development", retry: true, dirty: true, delivery: true},
		{name: "continued", work: "development", native: true, assistantOnly: true},
		{name: "briefing", work: "development"},
		{name: "review", work: "qa"},
		{name: "explicit review", work: "qa", verdict: "APPROVE"},
		{name: "committed", work: "development", commit: true, delivery: true},
		{name: "dirty", work: "development", dirty: true, delivery: true},
		{name: "missing flag", work: "development", legacy: true, native: true, delivery: true},
		{name: "ordinary review", work: "qa", legacy: true, delivery: true},
		{name: "failed", work: "development", crash: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turn := verdictScriptTurn{text: answer, crash: tc.crash}
			if tc.verdict != "" {
				turn.text += "\nREVIEW_VERDICT: " + tc.verdict
			}
			if tc.name == "briefing" {
				turn.events = []agent.Event{agent.ToolResultEvent{Content: "https://github.com/other/project/pull/42"}}
			}
			summary := turn.text
			// Codex leaves the terminal message empty. Claude supplies it.
			if tc.assistantOnly {
				turn.events = []agent.Event{agent.AssistantTextEvent{Text: summary}}
				turn.text = ""
			}
			if tc.dirty || tc.commit {
				turn.files = map[string]string{"change.txt": "change"}
			}
			if tc.commit {
				turn.push = []string{"refs/heads/" + scriptedSessionBranch}
			}
			var p *verdictScriptProvider
			res, _ := runScriptedSession(t, scriptedSession{
				workType: tc.work, repository: followUpRepository, narrationLimit: 1, backstop: true,
				provider: func(h agent.HarnessProvider) agent.Provider {
					p = &verdictScriptProvider{HarnessProvider: h, t: t, turns: []verdictScriptTurn{turn, {crash: true}}}
					if tc.fallback {
						return p // Resume returns ErrUnsupported.
					}
					if tc.retry {
						p.turns = append([]verdictScriptTurn{{providerError: "503 Service Unavailable"}}, p.turns...)
					}
					return resumedScript{p}
				},
				work: func(q *QueuedWork) {
					q.ResumeHasPrompt = !tc.legacy
					q.Transitions = stageTransitionsFixture()
					switch {
					case tc.fallback:
						q.NativeResume = &agent.NativeResume{Prompt: "How many retries?"}
						if tc.message != "" {
							q.NativeResume.Prompt = tc.message
							q.StagePrompt = "Implement the login goal and open a pull request."
						}
						if !tc.delivery {
							q.NativeResume.Briefing = "Prior work.\nHow many retries?"
						}
					case tc.native:
						q.NativeResume = &agent.NativeResume{Prompt: "How many retries?", Strict: true}
					default:
						q.ResumeBriefing = "Prior work.\nHow many retries?"
						if tc.ownStage {
							q.StagePrompt = "Finish the task"
						}
						if tc.sameStage {
							q.StagePrompt = q.ResumeBriefing
						}
					}
				},
			})
			if tc.crash {
				if res.Status != "failed" {
					t.Fatalf("status = %s", res.Status)
				}
				return
			}
			retries := 0
			if tc.retry {
				retries = 1
				if len(p.prompts) == 0 || p.prompts[0] != retryPrompt+" If that turn already printed or wrote its result, report it again: it did not count." {
					t.Fatalf("missing provider retry")
				}
			}
			if tc.delivery {
				if res.Status == "completed" || len(p.prompts) <= retries {
					t.Fatalf("no delivery prompt, status=%s error=%s", res.Status, res.Error)
				}
				return
			}
			if res.PullRequestURL != "" {
				t.Errorf("unexpected PR %s", res.PullRequestURL)
			}
			if tc.verdict == "APPROVE" {
				if tr := res.StageTransition; tr == nil || !tr.Attempted || tr.WriteStatus != "state-success" || tr.Reason != "passed" {
					t.Fatalf("stage transition = %+v", tr)
				}
			} else if res.StageTransition == nil || res.StageTransition.Attempted || res.StageTransition.Reason != "answer-only" {
				t.Fatalf("stage transition = %+v", res.StageTransition)
			}
			wantContinuations(t, res, 0, retries, false)
			if res.Status != "completed" || res.Summary != summary || res.ReviewVerdict != tc.verdict || len(p.prompts) != retries || res.BackstopReport != nil {
				t.Fatalf("status=%s summary=%q verdict=%q prompts=%d backstop=%v error=%s", res.Status, res.Summary, res.ReviewVerdict, len(p.prompts), res.BackstopReport != nil, res.Error)
			}
		})
	}
}

func TestResumeAnswerRequiresCleanCheckouts(t *testing.T) {
	dir := t.TempDir()
	gitInit(t, dir)
	q := QueuedWork{ResumeHasPrompt: true}
	res := &Result{}
	res.Summary = "Answer"
	turn := streamObservation{terminalSuccess: true, lastAssistantText: "Answer"}
	recordRescueTargets(t.Context(), res, []rescueTarget{{path: dir}, {path: t.TempDir()}})
	if q.isResumeAnswer(t.Context(), res, turn) {
		t.Error("unreadable second checkout waived delivery")
	}
	res.rescueTargets = res.rescueTargets[:1]
	if !q.isResumeAnswer(t.Context(), res, turn) {
		t.Fatal("clean checkout required delivery")
	}
	gitRun(t, dir, "checkout", "-q", "-b", "look")
	gitRun(t, dir, "checkout", "-q", "-")
	if !q.isResumeAnswer(t.Context(), res, turn) {
		t.Error("looking at another branch required delivery")
	}
	t.Run("checkout budget", func(t *testing.T) {
		bin := t.TempDir()
		if err := testexec.WriteFile(filepath.Join(bin, "git"), []byte("#!/bin/sh\ncase \" $* \" in *' status '*) exec sleep 2;; esac\nPATH=$REAL_PATH exec git \"$@\"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("REAL_PATH", os.Getenv("PATH"))
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		limited, err := ReconcileStageBudget(q, []byte(`{"checkoutInspectionTimeoutSeconds":1}`))
		if err != nil || limited.isResumeAnswer(t.Context(), res, turn) {
			t.Fatalf("slow status bypassed checkout budget: %v", err)
		}
	})
	t.Run("unreadable directory", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads every directory")
		}
		writeFile(t, dir, "src/new.go", "package src")
		locked := filepath.Join(dir, "src")
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		answered := q.isResumeAnswer(t.Context(), res, turn)
		if err := os.Chmod(locked, 0o700); err != nil { //nolint:gosec // G302: directory in t.TempDir()
			t.Fatal(err)
		}
		if answered {
			t.Error("incomplete checkout scan waived delivery")
		}
		if err := os.RemoveAll(locked); err != nil {
			t.Fatal(err)
		}
	})
	writeFile(t, dir, "dist/index.js", "changed")
	gitRun(t, dir, "add", "dist/index.js")
	if q.isResumeAnswer(t.Context(), res, turn) {
		t.Error("staged change waived delivery")
	}
}

func TestResumeAnswerLegacy(t *testing.T) {
	l, _ := newFollowUpLaunch(t, "Answer")
	srv, calls, mu := stubProxyServer(t)
	l.h.runner.poster = makePostSessionRunner(t, srv).poster
	l.h.runner.skipPostSession = false
	l.work.WorkType, l.work.ResumeHasPrompt = "development", true

	res, err := l.run(t)
	if err != nil || res.Status != "completed" || res.PullRequestURL != "" {
		t.Errorf("status=%s pr=%q err=%v", res.Status, res.PullRequestURL, err)
	}
	if states, comments := stateWrites(t, calls, mu); len(states) != 0 || comments != 0 {
		t.Errorf("states=%v comments=%d", states, comments)
	}
}

func TestResumeHasPromptWire(t *testing.T) {
	for _, want := range []bool{true, false} {
		raw, err := json.Marshal(QueuedWork{ResumeHasPrompt: want})
		if err != nil {
			t.Fatal(err)
		}
		var got QueuedWork
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatal(err)
		}
		if got.ResumeHasPrompt != want || strings.Contains(string(raw), "resumeHasPrompt") != want {
			t.Errorf("wire form of %v read back as %v", want, got.ResumeHasPrompt)
		}
	}
}
