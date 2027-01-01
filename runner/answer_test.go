package runner

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/kit"
	"github.com/RenseiAI/donmai/runtime/heartbeat"
	"github.com/RenseiAI/donmai/stagewire"
)

const (
	rejectManifest  = `{"schemaVersion":1,"verdict":"passed","reviewVerdict":"REQUEST_CHANGES","summary":"needs edits"}`
	blockedManifest = `{"schemaVersion":1,"verdict":"blocked","summary":"cannot proceed","blockedReason":"no access"}`
	intended        = "Intended manifest: "
	interrupted     = "503 Service Unavailable"
)

// lookedAtPR is what a turn shows that read the pull request it checks.
var lookedAtPR = []agent.Event{toolUse("view", "gh pr view 7"), toolResult("view", "url: "+followUpPR)}

// readsAsPassRE is a simple reader that looks for a verdict in posted text.
var readsAsPassRE = regexp.MustCompile(`(?im)^[ \t]*(<!--)?[ \t]*(work_result\W+passed|review_verdict\W+approve)|"(verdict"\s*:\s*"passed|reviewVerdict"\s*:\s*"approve)`)

// answerSeen is what one scripted session showed to its three readers.
type answerSeen struct {
	move, work, review, manifest, feedback string
}

// runAnswer plays turns in a checkout that already holds the inherited verdict
// file and returns what the issue move, the posted result and the routing
// feedback saw.
func runAnswer(t *testing.T, path, inherited string, cfg scriptedSession) (answerSeen, *Result) {
	t.Helper()
	if cfg.platform == nil {
		cfg.platform = newRecordingPlatformServer(t)
	}
	cfg.postSession = true
	if cfg.workType == "review" {
		cfg.workTypeRole = "review"
	}
	if inherited != "" {
		cfg.kitComposer = func(root string, _ kit.CompositionTarget, _ []kit.Selection) (*kit.ToolchainDemand, error) {
			writeVerdictFile(t, root, inherited)
			return &kit.ToolchainDemand{}, nil
		}
	}
	work := cfg.work
	cfg.work = func(q *QueuedWork) {
		q.ResumeHasPrompt = true
		q.ResumeBriefing = "Please check again."
		if path == "stage" {
			q.Transitions = stageTransitionsFixture()
		}
		if work != nil {
			work(q)
		}
	}
	res, _ := runScriptedSession(t, cfg)

	var seen answerSeen
	if tr := res.StageTransition; tr != nil && tr.Succeeded {
		seen.move = strings.TrimPrefix(tr.WriteStatus, "state-")
	}
	if tr := res.LinearStatusTransition; tr != nil && tr.Succeeded {
		seen.move = tr.TargetStatus
	}
	cfg.platform.mu.Lock()
	writes := slices.DeleteFunc(slices.Clone(cfg.platform.issueWrites), func(state string) bool { return state == "state-start" })
	cfg.platform.mu.Unlock()
	if got := strings.TrimPrefix(strings.Join(writes, " "), "state-"); got != seen.move {
		t.Errorf("the issue was moved to %q, the result says %q", got, seen.move)
	}
	var posted struct {
		Result, ReviewVerdict, Summary string
		Manifest                       *TurnManifest
	}
	raw, err := json.Marshal(cfg.platform.terminalStatus(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &posted); err != nil {
		t.Fatal(err)
	}
	if posted.Result != res.WorkResult || posted.ReviewVerdict != res.ReviewVerdict || (posted.Manifest == nil) != (res.Manifest == nil) {
		t.Errorf("posted %+v, result has %q %q %+v", posted, res.WorkResult, res.ReviewVerdict, res.Manifest)
	}
	seen.work, seen.review = posted.Result, posted.ReviewVerdict
	if m := posted.Manifest; m != nil {
		seen.manifest = m.Summary
		if m.Verdict != cmp.Or(seen.work, "blocked") || m.ReviewVerdict != seen.review {
			t.Errorf("posted manifest says %q %q, the result %q %q", m.Verdict, m.ReviewVerdict, seen.work, seen.review)
		}
	}
	if seen.work != "passed" && !strings.HasPrefix(seen.review, "APPROVE") && !strings.Contains(posted.Summary, "REQUEST_CHANGES") && readsAsPassRE.MatchString(posted.Summary) {
		t.Errorf("the posted summary reads as a pass: %q", posted.Summary)
	}
	cfg.platform.mu.Lock()
	defer cfg.platform.mu.Unlock()
	seen.feedback = cfg.platform.feedback.QAResult
	return seen, res
}

// writeVerdictFile writes the verdict file. "unreadable" puts a directory in
// its place, which fails to read for every user, and "dangling" a link to a
// file that does not exist.
func writeVerdictFile(t *testing.T, root, content string) {
	t.Helper()
	path := filepath.Join(root, ".agent", ManifestFileName)
	err := os.MkdirAll(filepath.Dir(path), 0o750)
	switch {
	case err != nil:
	case content == "unreadable":
		err = os.Mkdir(path, 0o750)
	case content == "dangling":
		err = os.Symlink("missing.json", path)
	default:
		writeManifestFile(t, root, content)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// answerCase is one combination of a file, a printed manifest and a marker.
type answerCase struct {
	name, text string
	file       struct{ name, content, verdict string }
	want       answerSeen
}

// answerCases returns every combination with what the rule of answer.go says.
func answerCases(t *testing.T) (cases []answerCase) {
	t.Helper()
	for _, file := range []struct{ name, content, verdict string }{
		{"written_pass", passedManifest, "passed"},
		{"written_fail", failedManifest, "failed"},
		{"inherited_pass", passedManifest, ""},
		{"inherited_fail", failedManifest, ""},
		{"damaged", "{", "no pass"},
		{"unreadable", "unreadable", "no pass"},
		{"dangling", "dangling", "no pass"},
		{"none", "", ""},
	} {
		for _, printed := range []struct{ name, content, verdict string }{
			{"print_none", "", ""},
			{"print_pass", passedManifest, "passed"},
			{"print_fail", failedManifest, "failed"},
			{"print_conflicting", rejectManifest, "passed"},
		} {
			for _, marker := range []string{"", "passed", "failed", "unknown"} {
				tc := answerCase{name: file.name + "/" + printed.name + "/mark_" + marker, text: "Checked again.", file: file}
				if marker != "" {
					tc.text += "\nWORK_RESULT: " + marker
				}
				if printed.content != "" {
					tc.text += "\n" + intended + printed.content
				}
				// The most negative source counts. A pass needs a sound
				// file, and from a printed manifest no file at all.
				has := func(verdict string) bool {
					return marker == verdict || file.verdict == verdict ||
						printed.verdict == verdict && (verdict != "passed" || file.name == "none")
				}
				tc.want.feedback = "unknown"
				switch {
				case has("failed"):
					tc.want.work, tc.want.move, tc.want.feedback = "failed", "failure", "failed"
				case has("unknown"):
					tc.want.work = "unknown"
				case has("passed") && file.verdict != "no pass":
					tc.want.work, tc.want.move, tc.want.feedback = "passed", "success", "passed"
				}
				if printed.content == rejectManifest {
					tc.want.review, tc.want.move, tc.want.feedback = "REQUEST_CHANGES", "failure", "failed"
				}
				// The posted manifest says the same as the verdict.
				switch {
				case tc.want.work == "":
				case tc.want.work == printed.verdict && tc.want.review != "":
					tc.want.manifest = summaryOf(t, printed.content)
				case tc.want.work == file.verdict:
					tc.want.manifest = summaryOf(t, file.content)
				case tc.want.work == printed.verdict:
					tc.want.manifest = summaryOf(t, printed.content)
				}
				cases = append(cases, tc)
			}
		}
	}
	return cases
}

// TestAnswerRule plays every file with every printed manifest, each with one of
// the markers in turn (TestAnswerNext has all of them), after a turn that broke
// off on a provider error. That turn looked at the pull request, left the damaged
// file and printed a verdict of its own, one of those below: none of them counts,
// and the turn is retried.
func TestAnswerRule(t *testing.T) {
	t.Parallel()
	broken := []string{intended + passedManifest, "REVIEW_VERDICT: APPROVE", "WORK_RESULT: passed", "WORK_RESULT: failed", "WORK_RESULT: blocked", "WORK_RESULT: close obsolete", intended + blockedManifest}
	for i, tc := range answerCases(t) {
		row := i / 4
		if i%4 != (row+row/4)%4 {
			continue
		}
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			broke, answer := verdictScriptTurn{events: lookedAtPR, text: broken[row%len(broken)], providerError: interrupted}, verdictScriptTurn{text: tc.text}
			write := func(t *testing.T, root string) { writeVerdictFile(t, root, tc.file.content) }
			inherited := ""
			switch {
			case strings.HasPrefix(tc.file.name, "inherited"):
				inherited = tc.file.content
			case tc.file.verdict == "no pass":
				broke.during = write
			case tc.file.content != "":
				answer.during = write
			}
			got, res := runAnswer(t, "stage", inherited, scriptedSession{workType: "qa", repositoryFree: true, turns: []verdictScriptTurn{broke, answer}})
			if got != tc.want {
				t.Errorf("after %q\ngot  %+v\nwant %+v", broke.text, got, tc.want)
			}
			if res.TurnContinuations == nil || res.TurnContinuations.Retried != 1 {
				t.Errorf("after %q: turn continuations = %+v, want one retry", broke.text, res.TurnContinuations)
			}
		})
	}
}

func summaryOf(t *testing.T, manifest string) string {
	t.Helper()
	var m TurnManifest
	if err := json.Unmarshal([]byte(manifest), &m); err != nil {
		t.Fatal(err)
	}
	return m.Summary
}

// TestAnswerWorkTypes checks which answers move their work item on each status
// path. The legacy status table has no targets for review.
func TestAnswerWorkTypes(t *testing.T) {
	t.Parallel()
	for _, work := range []string{"qa", "review", "acceptance", "development", "security"} {
		for _, path := range []string{"stage", "legacy"} {
			if path == "legacy" && (work == "acceptance" || work == "security") {
				continue // like development
			}
			for _, tc := range []struct{ name, text, move, work, review string }{
				{"question", "The limit is three.", "", "", ""},
				{"approve", "REVIEW_VERDICT: APPROVE", "success", "", "APPROVE"},
				{"reject", "REVIEW_VERDICT: REQUEST_CHANGES", "failure", "", "REQUEST_CHANGES"},
				{"pass", "WORK_RESULT: passed", "success", "passed", ""},
				{"fail", intended + failedManifest, "failure", "failed", ""},
				{"unsure", "WORK_RESULT: unknown\nREVIEW_VERDICT: APPROVE", "", "unknown", ""},
				{"blocked", "WORK_RESULT: blocked", "", "", ""},
			} {
				t.Run(work+"/"+path+"/"+tc.name, func(t *testing.T) {
					t.Parallel()
					want := answerSeen{move: tc.move, work: tc.work, review: tc.review, feedback: "unknown"}
					switch {
					case work != "qa" && work != "review":
						want.move = ""
					case tc.move != "":
						want.feedback = map[string]string{"success": "passed", "failure": "failed"}[tc.move]
					}
					if path == "legacy" {
						want.move = map[string]string{"qasuccess": "Delivered", "qafailure": "Rejected"}[work+want.move]
					}
					got, _ := runAnswer(t, path, "", scriptedSession{
						workType: work, repositoryFree: true, turns: []verdictScriptTurn{{text: tc.text}},
						work: func(q *QueuedWork) {
							if work == "security" {
								q.Stage = &stagewire.Stage{ID: "check", Key: "check", Name: "Check", Role: stagewire.RoleReview}
							}
						},
					})
					if got.manifest = ""; got != want {
						t.Errorf("got  %+v\nwant %+v", got, want)
					}
				})
			}
		}
	}
}

// TestAnswerTurns checks what counts inside one answer, across two answers and
// in a resumed run that leaves work behind.
func TestAnswerTurns(t *testing.T) {
	t.Parallel()
	const (
		approve = "REVIEW_VERDICT: APPROVE"
		reject  = "REVIEW_VERDICT: REQUEST_CHANGES"
		blocked = "WORK_RESULT: blocked"
		pass    = "WORK_RESULT: passed"
	)
	// said is a turn of several messages.
	said := func(messages ...string) verdictScriptTurn {
		turn := verdictScriptTurn{text: messages[len(messages)-1]}
		for _, text := range messages[:len(messages)-1] {
			turn.events = append(turn.events, agent.AssistantTextEvent{Text: text})
		}
		return turn
	}
	wrote := func(manifest, text string) verdictScriptTurn {
		return verdictScriptTurn{manifest: manifest, text: text, laterMtime: true}
	}
	broke := func(text string) verdictScriptTurn {
		return verdictScriptTurn{text: text, providerError: interrupted}
	}
	brokeAfter := func(manifest string) verdictScriptTurn {
		return verdictScriptTurn{manifest: manifest, text: "Writing it down.", providerError: interrupted}
	}
	lines := func(texts ...string) string { return strings.Join(texts, "\n") }
	left := func(turn verdictScriptTurn) verdictScriptTurn {
		turn.files = map[string]string{"notes.txt": "left behind"}
		return turn
	}
	const approvedFailure = `{"schemaVersion":1,"verdict":"failed","reviewVerdict":"APPROVE","summary":"two tests fail"}`
	passed := answerSeen{move: "success", work: "passed", feedback: "passed"}
	failed := answerSeen{move: "failure", work: "failed", feedback: "failed"}
	passedFile := answerSeen{move: "success", work: "passed", manifest: "all done", feedback: "passed"}
	failedFile := answerSeen{move: "failure", work: "failed", manifest: manifestSummary, feedback: "failed"}
	rejected := answerSeen{move: "failure", review: "REQUEST_CHANGES", feedback: "failed"}
	none := answerSeen{feedback: "unknown"}
	for _, tc := range []struct {
		name, inherited string
		turns           []verdictScriptTurn
		want            answerSeen
	}{
		// One answer.
		{"reject, then no verdict", "", []verdictScriptTurn{said(reject, "Checked again.")}, rejected},
		{"approve, then no verdict", "", []verdictScriptTurn{said(approve, "Checked again.")}, none},
		{"reject, then approve", "", []verdictScriptTurn{said(reject, approve)}, answerSeen{move: "success", review: "APPROVE", feedback: "passed"}},
		{"blocked, then pass", "", []verdictScriptTurn{said(blocked, pass)}, none},
		{"reject, then a printed pass", "", []verdictScriptTurn{said(reject, intended+passedManifest)}, answerSeen{move: "failure", work: "passed", review: "REQUEST_CHANGES", manifest: "all done", feedback: "failed"}},
		{"blocked, then a printed pass", "", []verdictScriptTurn{said(blocked, intended+passedManifest)}, none},
		{"blocked, then approve", "", []verdictScriptTurn{said(blocked, approve)}, none},
		{"close, then pass", "", []verdictScriptTurn{said("WORK_RESULT: close obsolete", pass)}, answerSeen{move: "close", feedback: "unknown"}},
		{"printed pass and printed fail", "", []verdictScriptTurn{said(lines(intended+passedManifest, intended+failedManifest))}, failedFile},
		{"printed pass and printed decline", "", []verdictScriptTurn{said(lines(intended+passedManifest, intended+blockedManifest))}, answerSeen{manifest: "cannot proceed", feedback: "unknown"}},
		{"printed approval and printed rejection", "", []verdictScriptTurn{said(lines(intended+strings.ReplaceAll(rejectManifest, "REQUEST_CHANGES", "APPROVE"), intended+rejectManifest))}, answerSeen{move: "failure", work: "passed", review: "REQUEST_CHANGES", manifest: "needs edits", feedback: "failed"}},
		{"printed fail, then a printed pass", "", []verdictScriptTurn{said(intended+failedManifest, intended+passedManifest)}, failedFile},
		{"printed fail, then pass", "", []verdictScriptTurn{said(intended+failedManifest, pass)}, failedFile},
		{"printed fail of another version, then a printed pass", "", []verdictScriptTurn{said(intended+`{"schemaVersion":2,"verdict":"failed"}`, intended+passedManifest)}, none},
		{"printed pass and one that is cut off", "", []verdictScriptTurn{said(lines(intended+passedManifest, intended+`{"schemaVersion":1,"verdict":"fai`))}, none},
		{"printed pass, then null", "", []verdictScriptTurn{said(lines(intended+passedManifest, intended+"null"))}, none},
		{"printed empty list, then a printed pass", "", []verdictScriptTurn{said(intended+"[]", intended+passedManifest)}, none},
		{"null before the printed pass", "", []verdictScriptTurn{said(lines(intended+"null", passedManifest))}, none},
		{"printed pass in a list", "", []verdictScriptTurn{said(intended + "[" + passedManifest + "]")}, none},
		{"printed pass and fail in a list in a code block", "", []verdictScriptTurn{said(lines(intended, "```json", "["+passedManifest+", "+failedManifest+"]", "```"))}, failedFile},
		{"printed pass in a list that is cut off", "", []verdictScriptTurn{said(intended + "[" + passedManifest + `,{"schemaVersion":1,"verdict":"fai`)}, none},
		{"bold label, null, then a pass", "", []verdictScriptTurn{said(lines("**Intended manifest:** `null`", passedManifest))}, none},
		{"label in plain text, then a printed pass", "", []verdictScriptTurn{said(intended+"I will print it at the end.", lines("**Intended manifest:**", intended+passedManifest))}, passedFile},
		{"printed pass in a list of another kind", "", []verdictScriptTurn{said(lines(intended, "```application/json", "["+passedManifest+"]", "```"))}, none},
		{"printed pass in a list after a bullet", "", []verdictScriptTurn{said(lines(intended, "- ["+passedManifest+"]"))}, none},
		{"printed pass, then a fail under one label", "", []verdictScriptTurn{said(lines(intended+passedManifest, failedManifest))}, failedFile},
		{"printed pass, then a fail in one code block", "", []verdictScriptTurn{said(lines(intended, "```json", passedManifest, failedManifest, "```"))}, failedFile},
		{"printed pass, a fail further down", "", []verdictScriptTurn{said(lines(intended+passedManifest, "", failedManifest))}, failedFile},
		{"printed pass, an approval further down", "", []verdictScriptTurn{said(lines(intended+passedManifest, "", "Earlier: "+strings.ReplaceAll(rejectManifest, "REQUEST_CHANGES", "APPROVE")))}, passedFile},
		{"printed rejection with text behind it", "", []verdictScriptTurn{said(intended + rejectManifest + " Please fix.")}, answerSeen{move: "failure", work: "passed", review: "REQUEST_CHANGES", manifest: "needs edits", feedback: "failed"}},
		{"printed rejection with its marker", "", []verdictScriptTurn{said(lines(intended+rejectManifest, reject))}, answerSeen{move: "failure", work: "passed", review: "REQUEST_CHANGES", manifest: "needs edits", feedback: "failed"}},
		{"printed pass with its marker", "", []verdictScriptTurn{said(lines(intended+passedManifest, pass))}, passedFile},
		{"printed pass in a code block that ends too short", "", []verdictScriptTurn{said(lines(intended, "````json", passedManifest, "```"))}, none},
		{"printed pass in a code block of another kind", "", []verdictScriptTurn{said(lines(intended, "~~~json", passedManifest, "```"))}, none},
		{"code block without a value, then a printed pass", "", []verdictScriptTurn{said(lines(intended, "```", "", "```json", "null", intended+passedManifest))}, none},
		{"printed pass twice under one label", "", []verdictScriptTurn{said(intended + passedManifest + passedManifest)}, none},
		{"printed pass with text behind it", "", []verdictScriptTurn{said(intended + passedManifest + " is not final")}, none},
		{"printed pass with text before it", "", []verdictScriptTurn{said(intended + "not " + passedManifest)}, none},
		{"printed pass in an open code block", "", []verdictScriptTurn{said(lines(intended, "```json", passedManifest))}, none},
		{"printed pass after a bullet in a code block", "", []verdictScriptTurn{said(lines("**Intended manifest:**", "- ```application/json", passedManifest, "```", "Bye."))}, passedFile},
		{"printed pass in bold and code", "", []verdictScriptTurn{said(lines("**Intended manifest:** `"+passedManifest+"`", "", "Bye."))}, passedFile},
		{"printed pass in a quote", "", []verdictScriptTurn{said(lines("> Intended manifest:", "> "+passedManifest))}, passedFile},
		{"printed fail in a list", "", []verdictScriptTurn{said(intended + "[" + failedManifest + "]")}, failedFile},
		{"printed pass in a code block", "", []verdictScriptTurn{said(lines(intended, "```json", passedManifest, "```"))}, passedFile},
		{"printed pass beside a rejection", "", []verdictScriptTurn{said(lines(reject, intended+passedManifest))}, answerSeen{move: "failure", work: "passed", review: "REQUEST_CHANGES", manifest: "all done", feedback: "failed"}},
		{"failed file with an approval", "", []verdictScriptTurn{wrote(approvedFailure, "Two tests fail.")}, answerSeen{move: "failure", work: "failed", manifest: "two tests fail", feedback: "failed"}},
		{"decline with an approval", "", []verdictScriptTurn{said(intended + strings.ReplaceAll(blockedManifest, `"summary"`, `"reviewVerdict":"APPROVE","summary"`))}, answerSeen{manifest: "cannot proceed", feedback: "unknown"}},
		// Without retries, the verdict of a turn that broke off counts.
		{"printed pass in a turn that broke off", "", []verdictScriptTurn{broke(intended + passedManifest)}, passedFile},
		{"approval in a turn that broke off", "", []verdictScriptTurn{broke(approve)}, answerSeen{review: "APPROVE", feedback: "unknown"}},
		{"old dangling link, then a printed pass", "dangling", []verdictScriptTurn{said(intended + passedManifest)}, none},
		{"old damaged file, then a printed pass", "{", []verdictScriptTurn{said(intended + passedManifest)}, none},
		{"old unreadable file, then a printed pass", "unreadable", []verdictScriptTurn{said(intended + passedManifest)}, none},
		{"close beside an old pass", passedManifest, []verdictScriptTurn{said("WORK_RESULT: close obsolete")}, answerSeen{move: "close", feedback: "unknown"}},
		{"file repaired", "{", []verdictScriptTurn{wrote(passedManifest, "Repaired.")}, passedFile},
		{"file removed", "{", []verdictScriptTurn{{removeManifest: true, text: pass}}, passed},
		{"file rewritten unchanged", passedManifest, []verdictScriptTurn{wrote(passedManifest, "Still good.")}, passedFile},
		{"two spellings in the file", "", []verdictScriptTurn{wrote(`{"schemaVersion":1,"verdict":"passed","ReviewVerdict":"REQUEST_CHANGES","reviewverdict":"APPROVE","summary":"two values"}`, pass)}, answerSeen{move: "failure", work: "passed", review: "REQUEST_CHANGES", manifest: "two values", feedback: "failed"}},
		{"two spellings in the printed manifest", "", []verdictScriptTurn{said(intended + `{"schemaVersion":1,"verdict":"failed","Verdict":"passed","summary":"two values"}`)}, answerSeen{move: "failure", work: "failed", manifest: "two values", feedback: "failed"}},
		{"two schema versions in the file", "", []verdictScriptTurn{wrote(`{"schemaVersion":2,"SchemaVersion":1,"verdict":"passed"}`, pass)}, none},
		{"two schema versions in the printed manifest", "", []verdictScriptTurn{said(lines(pass, intended+`{"schemaVersion":2,"SchemaVersion":1,"verdict":"passed"}`))}, none},
		{"one key twice in the file", "", []verdictScriptTurn{wrote(`{"schemaVersion":1,"verdict":"failed","verdict":"passed","summary":"two values"}`, pass)}, answerSeen{move: "failure", work: "failed", manifest: "two values", feedback: "failed"}},
		{"blank closing text", "", []verdictScriptTurn{{text: approve, terminal: "  "}}, answerSeen{move: "success", review: "APPROVE", feedback: "passed"}},
		{"status word as the closing text", "", []verdictScriptTurn{{text: pass, terminal: "finish_reason=STOP"}}, passed},
		{"closing text repeats the message before a late one", "", []verdictScriptTurn{{events: said(pass, "").events, text: "The helper is done.", terminal: pass}}, passed},
		// Two answers: the second starts empty. Rows with two turns have no retries.
		{"fail, then a pass that broke off", "", []verdictScriptTurn{said("WORK_RESULT: failed"), broke(pass)}, passed},
		{"fail, then a printed pass that broke off", "", []verdictScriptTurn{wrote(failedManifest, "Not yet."), broke(intended + passedManifest)}, failedFile},
		{"reject, then an approval that broke off", "", []verdictScriptTurn{said(reject), broke(approve)}, answerSeen{review: "APPROVE", feedback: "unknown"}},
		{"reject, then no verdict and broken off", "", []verdictScriptTurn{said(reject), broke("Looking.")}, rejected},
		{"question, then a pass that broke off", "", []verdictScriptTurn{said("The limit is three."), broke(pass)}, passed},
		{"pass, always broken off", "", []verdictScriptTurn{broke(pass), broke(pass), broke(pass), broke(pass)}, answerSeen{move: "failure", feedback: "unknown"}},
		{"pass, then a fail that broke off", "", []verdictScriptTurn{said(pass), broke("WORK_RESULT: failed")}, failed},
		{"pass, then a decline that broke off", "", []verdictScriptTurn{said(pass), broke(blocked)}, answerSeen{move: "blocked", feedback: "unknown"}},
		{"fail, then a question", "", []verdictScriptTurn{wrote(failedManifest, "Not yet."), said("The limit is three.")}, none},
		{"fail, then pass", "", []verdictScriptTurn{wrote(failedManifest, "Not yet."), said(pass)}, passed},
		{"fail, then a printed pass", "", []verdictScriptTurn{wrote(failedManifest, "Not yet."), said(intended + passedManifest)}, none},
		{"damaged file, then a printed pass", "", []verdictScriptTurn{wrote("{", "Not yet."), said(intended + passedManifest)}, none},
		{"reject, then a printed pass and no file", "", []verdictScriptTurn{said(reject), said(intended + passedManifest)}, passedFile},
		{"passed file in a turn that broke off, then a question", "", []verdictScriptTurn{brokeAfter(passedManifest), said("The limit is three.")}, none},
		{"passed file in a retry that broke off, then no verdict", "", []verdictScriptTurn{broke("Checking."), brokeAfter(passedManifest), said("The tests do not run here.")}, none},
		{"failed file in a turn that broke off, then pass", "", []verdictScriptTurn{brokeAfter(failedManifest), said(pass)}, passed},
		{"fail, then a new file", "", []verdictScriptTurn{wrote(failedManifest, "Not yet."), {during: func(t *testing.T, root string) { writeVerdictFile(t, root, passedManifest) }, text: "Fixed."}}, passedFile},
		// A turn that leaves work owes the delivery of its contract.
		{"work left beside an old pass", passedManifest, []verdictScriptTurn{left(said("Checked again."))}, none},
		{"work left beside an old fail", failedManifest, []verdictScriptTurn{left(said(intended + passedManifest))}, none},
		{"work left with a pass", failedManifest, []verdictScriptTurn{left(said(pass))}, passed},
		{"work left, pass kept", "", []verdictScriptTurn{left(said(intended + passedManifest)), said("Done.")}, passedFile},
		{"work left, broken turn forgotten", "", []verdictScriptTurn{left(said("Checked.")), broke(pass), said(intended + passedManifest)}, passedFile},
		{"work left, file of a broken turn forgotten", "", []verdictScriptTurn{left(said("Checked.")), brokeAfter(passedManifest), said("The limit is three.")}, none},
		{"work left, fail and reject replaced by a new file", "", []verdictScriptTurn{left(said(lines("WORK_RESULT: failed", reject))), wrote(strings.ReplaceAll(rejectManifest, "REQUEST_CHANGES", "APPROVE"), "Fixed.")}, answerSeen{move: "success", work: "passed", review: "APPROVE", manifest: "needs edits", feedback: "passed"}},
		{"work left, failed file removed", "", []verdictScriptTurn{left(wrote(failedManifest, "Not yet.")), {removeManifest: true, text: intended + passedManifest}}, failedFile},
		{"work left, fail kept", "", []verdictScriptTurn{left(said("WORK_RESULT: failed")), said(intended + passedManifest)}, answerSeen{move: "failure", work: "failed", feedback: "failed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := scriptedSession{workType: "qa", repositoryFree: tc.turns[0].files == nil, skipSteering: len(tc.turns) < 3, turns: tc.turns}
			if len(tc.turns) == 2 {
				cfg.inject = "And now?"
			}
			if got, _ := runAnswer(t, "stage", tc.inherited, cfg); got != tc.want {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// TestAnswerPullRequest checks development work whose turn broke off. With its
// pull request in place the turn is not retried, so its verdict counts. Without
// one it is retried, and the retry has to give the verdict, whatever an earlier
// turn said.
func TestAnswerPullRequest(t *testing.T) {
	const pass, fail = "WORK_RESULT: passed", "WORK_RESULT: failed"
	say := func(text string) verdictScriptTurn { return verdictScriptTurn{text: text} }
	broke := func(turn verdictScriptTurn) verdictScriptTurn {
		turn.providerError = interrupted
		return turn
	}
	pushed := func(manifest, text string, refs ...string) verdictScriptTurn {
		return verdictScriptTurn{files: map[string]string{"change.go": "package change\n"}, push: refs, manifest: manifest, text: text}
	}
	branch := "refs/heads/" + scriptedSessionBranch
	opened := func(manifest, text string) verdictScriptTurn {
		turn := pushed(manifest, text, branch, "refs/pull/7/head")
		turn.events = []agent.Event{toolUse("pr", "gh pr create --fill"), toolResult("pr", followUpPR)}
		return turn
	}
	continued := func(manifest, text string) verdictScriptTurn {
		return pushed(manifest, text, "refs/heads/continued/pr-12", "refs/pull/12/head")
	}
	refused := opened(passedManifest, "Writing it down.")
	refused.providerError = "401 Unauthorized" + agent.ProviderErrorNotRetryableSuffix
	silent := opened(passedManifest, "Writing it down.")
	silent.silentClose = true
	named := strings.Replace(passedManifest, `"summary"`, `"pullRequestUrl":"`+followUpPR+`","summary"`, 1)

	passed := answerSeen{move: "success", work: "passed", feedback: "passed"}
	passedFile := answerSeen{move: "success", work: "passed", manifest: "all done", feedback: "passed"}
	failed := answerSeen{move: "failure", work: "failed", feedback: "failed"}
	failedFile := answerSeen{move: "failure", work: "failed", manifest: manifestSummary, feedback: "failed"}
	none := answerSeen{feedback: "unknown"}
	for _, tc := range []struct {
		name      string
		continues int
		inject    string
		turns     []verdictScriptTurn
		want      answerSeen
		retries   int
		unread    bool // the first look at the pull request fails
	}{
		{name: "passed file", turns: []verdictScriptTurn{broke(opened(passedManifest, "Writing it down."))}, want: passedFile},
		{name: "pass", turns: []verdictScriptTurn{broke(opened("", pass))}, want: passed},
		{name: "failed file", turns: []verdictScriptTurn{broke(opened(failedManifest, "Writing it down."))}, want: failedFile},
		{name: "passed file, error that a retry cannot fix", turns: []verdictScriptTurn{refused}, want: passedFile},
		{name: "passed file, continued pull request", continues: 12, turns: []verdictScriptTurn{broke(continued(passedManifest, "Writing it down."))}, want: passedFile},
		{name: "passed file that alone names the pull request", turns: []verdictScriptTurn{broke(pushed(named, "Writing it down.", branch, "refs/pull/7/head"))}, want: passedFile},
		{name: "passed file that names another pull request", turns: []verdictScriptTurn{broke(opened(strings.Replace(named, "/7", "/9", 1), "Writing it down."))}, want: passedFile},
		{name: "passed file, pull request not read at first", unread: true, turns: []verdictScriptTurn{broke(opened(passedManifest, "Writing it down.")), say("It is " + followUpPR)}, want: passedFile},
		{name: "question, then a passed file and no end", inject: "And now?", turns: []verdictScriptTurn{say("The limit is three."), silent}, want: passedFile},
		{name: "passed file, then a question", inject: "And now?", turns: []verdictScriptTurn{broke(opened(passedManifest, "Writing it down.")), say("The limit is three.")}, want: passedFile},
		{name: "two questions, continued pull request", continues: 12, inject: "And now?", turns: []verdictScriptTurn{broke(say("Looking.")), say("The limit is three.")}, want: none},
		{name: "no pull request, pass in the retry", turns: []verdictScriptTurn{broke(pushed(passedManifest, "Writing it down.", branch)), opened("", pass)}, want: passed, retries: 1},
		{name: "no pull request, no verdict in the retry", turns: []verdictScriptTurn{broke(pushed(passedManifest, pass, branch)), opened("", "Opened it.")}, want: none, retries: 1},
		{name: "passed file, then a fail that broke off", inject: "And now?", turns: []verdictScriptTurn{pushed(passedManifest, "Pushed.", branch), broke(say(fail)), opened("", fail)}, want: failed, retries: 1},
		{name: "fail, then a pass that broke off", inject: "And now?", turns: []verdictScriptTurn{pushed("", fail, branch), broke(say(pass)), opened("", pass)}, want: passed, retries: 1},
		{name: "passed file, then a fail that broke off when asked for the pull request", turns: []verdictScriptTurn{pushed(passedManifest, "Pushed.", branch), broke(say(fail)), opened("", fail)}, want: failed, retries: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := scriptedSession{workType: "development", repository: followUpRepository, continueNumber: tc.continues, inject: tc.inject, turns: tc.turns}
			if tc.continues == 0 {
				cfg.pulls = map[int]string{7: pullAtSessionCommit}
			}
			if spare := say(pass); tc.retries == 0 { // a wrong retry would play it
				if tc.want.work == "passed" {
					spare.text = fail
				}
				cfg.turns = append(cfg.turns, spare)
			}
			if tc.unread {
				cfg.lookup = func(ctx context.Context, root string, refs ...string) (map[string]string, error) {
					if tc.unread {
						tc.unread = false
						return nil, errors.New("no route to host")
					}
					return originRefs(ctx, root, refs...)
				}
			}
			got, res := runAnswer(t, "stage", "", cfg)
			retries := 0
			if res.TurnContinuations != nil {
				retries = res.TurnContinuations.Retried
			}
			if got != tc.want || retries != tc.retries || res.Status != "completed" {
				t.Errorf("got  %+v after %d retries\nwant %+v after %d\nstatus %q, error %q", got, retries, tc.want, tc.retries, res.Status, res.Error)
			}
			if url := fmt.Sprintf("%s/pull/%d", followUpRepository, cmp.Or(tc.continues, 7)); tc.want.move != "" && res.PullRequestURL != url {
				t.Errorf("pull request = %q, want %q", res.PullRequestURL, url)
			}
		})
	}
}

// TestAnswerRetriesLaterMessage checks that a second message that broke off is
// retried although the first one was answered, and that the retry gives the
// verdict also when the first turn left work behind.
func TestAnswerRetriesLaterMessage(t *testing.T) {
	t.Parallel()
	const pass, fail = "WORK_RESULT: passed", "WORK_RESULT: failed"
	left := map[string]string{"notes.txt": "left behind"}
	for _, tc := range []struct {
		name           string
		first          verdictScriptTurn
		broken, answer string
		want           answerSeen
		file           string // written by the turn that broke off
	}{
		{"rejection", verdictScriptTurn{text: "REVIEW_VERDICT: REQUEST_CHANGES"}, pass, "REVIEW_VERDICT: APPROVE", answerSeen{move: "success", review: "APPROVE", feedback: "passed"}, ""},
		{"work left with a passed file", verdictScriptTurn{manifest: passedManifest, text: "Checked.", files: left}, fail, fail, answerSeen{move: "failure", work: "failed", feedback: "failed"}, ""},
		{"work left with a failed file", verdictScriptTurn{manifest: failedManifest, text: "Checked.", files: left}, fail, pass, answerSeen{move: "failure", work: "failed", manifest: manifestSummary, feedback: "failed"}, ""},
		{"work left with a fail", verdictScriptTurn{text: fail, files: left}, pass, pass, answerSeen{move: "success", work: "passed", feedback: "passed"}, ""},
		{"work left with a passed file, no new verdict", verdictScriptTurn{manifest: passedManifest, text: "Checked.", files: left}, "Looking.", "Done.", answerSeen{move: "success", work: "passed", manifest: "all done", feedback: "passed"}, ""},
		{"work left with a fail, passed file in the broken turn", verdictScriptTurn{text: fail, files: left}, "Writing it down.", "Done.", answerSeen{move: "failure", work: "failed", feedback: "failed"}, passedManifest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, res := runAnswer(t, "stage", "", scriptedSession{
				workType: "qa", repositoryFree: tc.first.files == nil, inject: "And now?",
				turns: []verdictScriptTurn{tc.first, {manifest: tc.file, laterMtime: tc.file != "", text: tc.broken, providerError: interrupted}, {text: tc.answer}},
			})
			if got != tc.want {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
			if res.TurnContinuations == nil || res.TurnContinuations.Retried != 1 {
				t.Errorf("turn continuations = %+v, want one retry", res.TurnContinuations)
			}
		})
	}
}

// TestAnswerNotRetried checks turns that broke off on a provider error and were
// not retried, each for another reason. Their verdict counts, and a decline ends
// as in any other run. Without a verdict the answer before the turn stays.
func TestAnswerNotRetried(t *testing.T) {
	t.Parallel()
	const pass, fail, decline = "WORK_RESULT: passed", "WORK_RESULT: failed", "WORK_RESULT: blocked"
	passed := answerSeen{move: "success", work: "passed", feedback: "passed"}
	failed := answerSeen{move: "failure", work: "failed", feedback: "failed"}
	blocked := answerSeen{move: "blocked", feedback: "unknown"}
	off := func(cfg *scriptedSession) { cfg.continuationLimit = -1 }
	none := func(cfg *scriptedSession) { cfg.work = func(q *QueuedWork) { q.Retry = &stagewire.Retry{} } }
	lost := func(cfg *scriptedSession) { cfg.turns = cfg.turns[:len(cfg.turns)-1] } // no turn takes the prompt
	for _, tc := range []struct {
		name, work, first, broken string
		set                       func(*scriptedSession)
		want                      answerSeen
		status                    string
	}{
		{"research, pass", "research", "", pass, nil, passed, "completed"},
		{"research, fail", "research", "", fail, nil, failed, "completed"},
		{"research, decline", "research", "", decline, nil, blocked, "failed"},
		{"research, fail, then no verdict", "research", fail, "Looking.", nil, answerSeen{work: "failed", feedback: "unknown"}, "completed"},
		{"retries off, pass", "qa", "", pass, off, passed, "completed"},
		{"retries off, fail", "qa", pass, fail, off, failed, "completed"},
		{"retries off, decline", "qa", pass, decline, off, blocked, "failed"},
		{"retries off, development, decline", "development", "", decline, off, blocked, "failed"},
		{"retry not delivered, pass", "qa", fail, pass, lost, passed, "completed"},
		{"retry not delivered, decline", "qa", "", decline, lost, blocked, "failed"},
		{"retries used up, fail", "qa", "", fail, none, failed, "failed"},
		{"retries used up, decline", "qa", "", decline, none, blocked, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := scriptedSession{workType: tc.work, repositoryFree: tc.work != "development", turns: []verdictScriptTurn{{text: tc.broken, providerError: interrupted}}}
			if tc.first != "" {
				cfg.inject, cfg.turns = "And now?", append([]verdictScriptTurn{{text: tc.first}}, cfg.turns...)
			}
			spare := verdictScriptTurn{text: pass} // a wrong retry would play it
			if tc.broken == pass {
				spare.text = fail
			}
			cfg.turns = append(cfg.turns, spare)
			if tc.set != nil {
				tc.set(&cfg)
			}
			got, res := runAnswer(t, "stage", "", cfg)
			if got != tc.want || res.Status != tc.status {
				t.Errorf("got  %+v\nwant %+v\nstatus %q, error %q", got, tc.want, res.Status, res.Error)
			}
			if c := res.TurnContinuations; c != nil && c.Retried != 0 || res.SteeringTriggered {
				t.Errorf("turn continuations = %+v, asked for a pull request = %v, want neither", c, res.SteeringTriggered)
			}
			if tc.status == "completed" && res.Summary != tc.broken {
				t.Errorf("summary = %q, want the last message", res.Summary)
			}
		})
	}
}

// TestAnswerStoppedBeforeRetry checks a session that its host stops after a turn
// broke off and before the retry: the failed verdict of that turn is posted.
func TestAnswerStoppedBeforeRetry(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	got, res := runAnswer(t, "stage", "", scriptedSession{
		workType: "development", repository: followUpRepository, caller: ctx,
		lookup: func(context.Context, string, ...string) (map[string]string, error) {
			stop() // the turn is over, its pull request is being checked
			return nil, nil
		},
		turns: []verdictScriptTurn{{events: lookedAtPR, text: "WORK_RESULT: failed", providerError: interrupted}, {text: "WORK_RESULT: passed"}},
	})
	if want := (answerSeen{work: "failed"}); got != want || res.FailureMode != FailureTimeout {
		t.Errorf("got  %+v\nwant %+v\nfailure mode %q, error %q", got, want, res.FailureMode, res.Error)
	}
}

// TestDeclineAtBudgetStop checks a decline and a close request in a turn that the
// budget ended, in a first run and in an answer. The session failed: it neither
// declines nor closes its work item.
func TestDeclineAtBudgetStop(t *testing.T) {
	t.Parallel()
	spent := concat(modelCall("Checking CI.", 1100, "checks"), modelCall("Rebasing.", 50, "rebase"))
	for _, tc := range []struct {
		name, work, text string
		answer           bool
		first            []verdictScriptTurn
	}{
		{"first run, close", "qa", "WORK_RESULT: close obsolete", false, nil},
		{"first run, decline", "qa", "WORK_RESULT: blocked", false, nil},
		{"answer, close", "qa", "WORK_RESULT: close obsolete", true, nil},
		{"later message, close", "qa", "WORK_RESULT: close obsolete", true, []verdictScriptTurn{{text: "WORK_RESULT: passed"}}},
		{"later message, decline", "qa", "WORK_RESULT: blocked", true, []verdictScriptTurn{{text: "WORK_RESULT: passed"}}},
		{"later message, development, close", "development", "WORK_RESULT: close obsolete", true, []verdictScriptTurn{{text: "The limit is three."}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := scriptedSession{
				workType: tc.work, budget: tokenBudget(), postSession: true,
				turns: append(tc.first, verdictScriptTurn{events: concat(modelCall(tc.text, 100), spent)}),
				work: func(q *QueuedWork) {
					q.Transitions, q.ResumeHasPrompt = stageTransitionsFixture(), tc.answer
				},
			}
			if tc.first != nil {
				cfg.inject = "And now?"
			}
			res, _ := runScriptedSession(t, cfg)
			if tr := res.StageTransition; tr == nil || tr.WriteStatus != "state-failure" {
				t.Errorf("transition = %+v, want the failure target", tr)
			}
			if res.WorkClose != nil || res.FailureMode != FailureBudgetExceeded {
				t.Errorf("close request %+v, failure mode %q", res.WorkClose, res.FailureMode)
			}
		})
	}
}

// TestAnswerKeepsFileOverBrokenTurn checks a session that left work and a passed
// file, and then got two more messages. The turn of the first one broke off and
// wrote nothing, so the file still counts after the second one.
func TestAnswerKeepsFileOverBrokenTurn(t *testing.T) {
	platform := newRecordingPlatformServer(t)
	for _, text := range []string{"And now?", "Are you there?"} {
		platform.queueInject(heartbeat.InjectPayload{DeliveryID: text, Text: text})
	}
	got, _ := runAnswer(t, "stage", "", scriptedSession{
		workType: "qa", platform: platform, skipSteering: true,
		turns: []verdictScriptTurn{
			{manifest: passedManifest, text: "Checked.", files: map[string]string{"notes.txt": "left behind"}},
			{text: "Looking.", providerError: interrupted},
			{text: "Done."},
		},
	})
	if want := (answerSeen{move: "success", work: "passed", manifest: "all done", feedback: "passed"}); got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// TestAnswerFailsOnFatalError checks that a pass, also one in a retried turn or
// in the answer before, does not hide a provider error that a new attempt
// cannot fix. Nobody sees or rewards that pass.
func TestAnswerFailsOnFatalError(t *testing.T) {
	t.Parallel()
	fatal := verdictScriptTurn{events: lookedAtPR, text: "WORK_RESULT: passed", providerError: "401 Unauthorized" + agent.ProviderErrorNotRetryableSuffix}
	for _, tc := range []struct {
		name, inject string
		turns        []verdictScriptTurn
	}{
		{"first turn", "", []verdictScriptTurn{fatal}},
		{"retry", "", []verdictScriptTurn{{text: "Checking.", providerError: interrupted}, fatal}},
		{"second message", "And now?", []verdictScriptTurn{{text: "WORK_RESULT: passed"}, fatal}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, res := runAnswer(t, "stage", "", scriptedSession{workType: "qa", repositoryFree: true, inject: tc.inject, turns: tc.turns})
			if want := (answerSeen{move: "failure", feedback: "unknown"}); got != want {
				t.Errorf("got  %+v\nwant %+v", got, want)
			}
			if res.Status != "failed" || res.FailureMode != FailureProviderError || !strings.Contains(res.Error, "not retryable") {
				t.Errorf("status %q, failure mode %q, error %q", res.Status, res.FailureMode, res.Error)
			}
		})
	}
}

// TestAnswerInFailedSession checks an answer after a turn that the harness
// reported as failed, which fails the session. A pass is dropped. A negative
// verdict stays, for the work item and for the routing feedback too.
func TestAnswerInFailedSession(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		path, text string
		want       answerSeen
	}{
		{"stage", "WORK_RESULT: failed", answerSeen{move: "failure", work: "failed", feedback: "failed"}},
		{"legacy", "WORK_RESULT: failed", answerSeen{move: "Rejected", work: "failed", feedback: "failed"}},
		{"stage", "WORK_RESULT: passed", answerSeen{move: "failure", feedback: "unknown"}},
		{"legacy", "WORK_RESULT: passed", answerSeen{feedback: "unknown"}},
		{"stage", "WORK_RESULT: passed\nREVIEW_VERDICT: REQUEST_CHANGES", answerSeen{move: "failure", review: "REQUEST_CHANGES", feedback: "failed"}},
		{"legacy", "WORK_RESULT: passed\nREVIEW_VERDICT: REQUEST_CHANGES", answerSeen{move: "Rejected", review: "REQUEST_CHANGES", feedback: "failed"}},
		{"legacy", intended + rejectManifest, answerSeen{move: "Rejected", review: "REQUEST_CHANGES", feedback: "failed"}},
		{"legacy", "WORK_RESULT: passed\nREVIEW_VERDICT: APPROVE", answerSeen{feedback: "unknown"}},
	} {
		t.Run(tc.path+"/"+tc.text, func(t *testing.T) {
			t.Parallel()
			got, res := runAnswer(t, tc.path, "", scriptedSession{
				workType: "qa", repositoryFree: true, inject: "And now?", idleClock: newIdleManualClock(),
				turns: []verdictScriptTurn{
					{events: []agent.Event{agent.ResultEvent{Success: false}}, hang: true}, // no second ending
					{text: tc.text},
				},
			})
			if got != tc.want || res.Status != "failed" {
				t.Errorf("got  %+v\nwant %+v\nstatus %q", got, tc.want, res.Status)
			}
		})
	}
}

// TestAnswerAtBudgetStop checks a second turn that the budget ended. For work
// that owes a pull request it counts, also without one: what it reported is not
// lost. Otherwise nobody sees the pass of the answer before, as the session fails.
func TestAnswerAtBudgetStop(t *testing.T) {
	const pass = "WORK_RESULT: passed"
	spent := concat(modelCall("Checking CI.", 1100, "checks"), modelCall("Rebasing onto main.", 50, "rebase"))
	opened := concat([]agent.Event{toolUse("pr", "gh pr create --fill"), toolResult("pr", followUpPR)}, modelCall("Opened "+followUpPR+"\n"+pass, 100))
	for _, tc := range []struct {
		work, status string
		turns        []verdictScriptTurn
		want         answerSeen
	}{
		{"development", "completed", []verdictScriptTurn{{text: "The limit is three."}, {events: concat(opened, spent)}}, answerSeen{move: "success", work: "passed", feedback: "passed"}},
		{"development", "failed", []verdictScriptTurn{{text: "The limit is three."}, {events: concat(modelCall("WORK_RESULT: failed", 100), spent)}}, answerSeen{move: "failure", work: "failed"}},
		{"qa", "failed", []verdictScriptTurn{{text: pass}, {events: spent}}, answerSeen{move: "failure"}},
	} {
		t.Run(tc.work+"/"+tc.status, func(t *testing.T) {
			got, res := runAnswer(t, "stage", "", scriptedSession{
				workType: tc.work, repository: followUpRepository, pulls: map[int]string{7: pullAtSessionCommit},
				budget: tokenBudget(), inject: "And now?", turns: tc.turns,
			})
			if got != tc.want || res.Status != tc.status || res.BudgetBreach == nil {
				t.Errorf("got  %+v\nwant %+v\nstatus %q, error %q, breach %+v", got, tc.want, res.Status, res.Error, res.BudgetBreach)
			}
		})
	}
}

// writesThenStalls is a harness whose first request hangs after the agent wrote
// a passed verdict file.
type writesThenStalls struct{ *stallScriptProvider }

func (p writesThenStalls) Spawn(ctx context.Context, spec agent.Spec) (agent.Handle, error) {
	writeManifestFile(p.t, spec.Cwd, passedManifest)
	return p.stallScriptProvider.Spawn(ctx, spec)
}

// Resume checks that the retry asks for the result again.
func (p writesThenStalls) Resume(ctx context.Context, id string, spec agent.Spec) (agent.Handle, error) {
	if text := deliveredMessage(p.t, spec); !strings.Contains(text, "report it again") {
		p.t.Errorf("retry prompt = %q", text)
	}
	return p.stallScriptProvider.Resume(ctx, id, spec)
}

// TestAnswerForgetsFileOfStalledRequest checks that the retry of a request that
// hung does not take over the verdict file of that request.
func TestAnswerForgetsFileOfStalledRequest(t *testing.T) {
	t.Parallel()
	clock := newStallClock()
	got, res := runAnswer(t, "stage", "", scriptedSession{
		workType: "qa", repositoryFree: true, providerStallTimeout: stallWindow, idleClock: clock, providerStallRetries: 1,
		provider: func(base agent.HarnessProvider) agent.Provider {
			const text = "The tests do not run here."
			return writesThenStalls{&stallScriptProvider{HarnessProvider: base, t: t, clock: clock, resumeTurns: [][]agent.Event{
				{agent.AssistantTextEvent{Text: text}, agent.ResultEvent{Success: true, Message: text}},
			}}}
		},
	})
	if want := (answerSeen{feedback: "unknown"}); got != want || res.TurnContinuations == nil || res.TurnContinuations.Retried != 1 {
		t.Errorf("got  %+v\nwant %+v\nturn continuations = %+v, want one retry", got, want, res.TurnContinuations)
	}
}

// TestAnswerBlockedKeepsManifest checks that a decline that is both written and
// printed posts the summary and the reason of the file.
func TestAnswerBlockedKeepsManifest(t *testing.T) {
	t.Parallel()
	got, res := runAnswer(t, "stage", "", scriptedSession{
		workType: "qa", repositoryFree: true,
		turns: []verdictScriptTurn{{manifest: blockedManifest, text: "WORK_RESULT: blocked"}},
	})
	if want := (answerSeen{manifest: "cannot proceed", feedback: "unknown"}); got != want {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if res.FailureMode != FailureAgentBlocked || res.Summary != "cannot proceed" || !strings.Contains(res.Error, "no access") {
		t.Errorf("failure=%q summary=%q error=%q", res.FailureMode, res.Summary, res.Error)
	}
}

// TestRecoveredRunKeepsItsFile checks a run that continues without a new
// message: it finishes its own turn, so the file in its checkout counts.
func TestRecoveredRunKeepsItsFile(t *testing.T) {
	t.Parallel()
	const twoValues = `{"schemaVersion":1,"verdict":"failed","Verdict":"passed","summary":"two values"}`
	failed := answerSeen{move: "failure", work: "failed", manifest: "two values", feedback: "failed"}
	for _, tc := range []struct {
		name, inherited, text string
		want                  answerSeen
	}{
		{"passed file", passedManifest, "Finished.", answerSeen{move: "success", work: "passed", manifest: "all done", feedback: "passed"}},
		{"failed file", failedManifest, "Finished.", answerSeen{move: "failure", work: "failed", manifest: manifestSummary, feedback: "failed"}},
		// Two values for one key must not leave the marker alone.
		{"two values in the file", twoValues, "WORK_RESULT: passed", failed},
		{"two values in the printed manifest", "", intended + twoValues, failed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, _ := runAnswer(t, "stage", tc.inherited, scriptedSession{
				workType: "qa", repositoryFree: true, turns: []verdictScriptTurn{{text: tc.text}},
				work: func(q *QueuedWork) { q.ResumeHasPrompt = false },
			})
			if got != tc.want {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// TestAnswerReward checks that a pass in an answer raises the score only for QA.
// For other work the score says that the session finished, as for a question.
func TestAnswerReward(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		work           string
		question, pass float64
	}{{"qa", 0.7, 1}, {"acceptance", 0.7, 0.7}, {"development", 0.5, 0.5}, {"security", 1, 1}} {
		for text, want := range map[string]float64{"The limit is three.": tc.question, "WORK_RESULT: passed": tc.pass} {
			t.Run(tc.work+"/"+text, func(t *testing.T) {
				t.Parallel()
				platform := newRecordingPlatformServer(t)
				runAnswer(t, "stage", "", scriptedSession{workType: tc.work, repositoryFree: true, platform: platform, turns: []verdictScriptTurn{{text: text}}})
				platform.mu.Lock()
				defer platform.mu.Unlock()
				if got := platform.feedback.Reward; got != want {
					t.Errorf("score = %v, want %v", got, want)
				}
			})
		}
	}
}

// TestAnswerSummary checks the posted text of an answer: a pass the run did not
// accept is replaced by a sentence, and every other word stays.
func TestAnswerSummary(t *testing.T) {
	t.Parallel()
	const note = "(A positive verdict printed here was not used: "
	for _, tc := range []struct {
		name, inherited string
		turn            verdictScriptTurn
		want            string
	}{
		{"status word as the closing text", "", verdictScriptTurn{text: "The limit is three.", terminal: "finish_reason=STOP"}, "The limit is three."},
		{"accepted", "", verdictScriptTurn{text: "Fixed.\n" + intended + passedManifest + "\n\nBye."}, "all done"},
		{"beside a link", "dangling", verdictScriptTurn{text: "Fixed.\n" + intended + passedManifest + "\nBye."}, "Fixed.\n" + intended + note + "the answer has no valid verdict.)\nBye."},
		{"beside an old file", failedManifest, verdictScriptTurn{text: intended + passedManifest}, intended + note + "the answer has no valid verdict.)"},
		{"marker beside a rejection", "", verdictScriptTurn{text: "WORK_RESULT: passed\nREVIEW_VERDICT: REQUEST_CHANGES\nSee above."}, note + "a more negative verdict counts.)\nREVIEW_VERDICT: REQUEST_CHANGES\nSee above."},
		{"marker in the middle of a line", "", verdictScriptTurn{text: "I will not say WORK_RESULT: passed."}, "I will not say WORK_RESULT: passed."},
		{"refused document", "", verdictScriptTurn{text: intended + `{"schemaVersion":2,"verdict":"passed"}`}, intended + note + "the answer has no valid verdict.)"},
		{"broke off", "{", verdictScriptTurn{text: "WORK_RESULT: passed\nBye.", providerError: interrupted}, note + "the answer has no valid verdict.)\nBye."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, res := runAnswer(t, "stage", tc.inherited, scriptedSession{workType: "qa", repositoryFree: true, skipSteering: true, turns: []verdictScriptTurn{tc.turn}})
			if res.Summary != tc.want {
				t.Errorf("got  %q\nwant %q", res.Summary, tc.want)
			}
		})
	}
}

// TestAnswerTwoMarkers checks a message that quotes one result and gives another.
// The more negative one counts, in both orders.
func TestAnswerTwoMarkers(t *testing.T) {
	t.Parallel()
	failed := answerSeen{move: "failure", work: "failed", feedback: "failed"}
	for _, tc := range []struct {
		name, text string
		want       answerSeen
	}{
		{"pass, then fail", "Before:\nWORK_RESULT: passed\nNow:\nWORK_RESULT: failed", failed},
		{"fail, then pass", "Before:\nWORK_RESULT: failed\nNow:\nWORK_RESULT: passed", failed},
		{"pass, then unknown", "WORK_RESULT: passed\nWORK_RESULT: unknown", answerSeen{work: "unknown", feedback: "unknown"}},
		{"pass, then decline", "WORK_RESULT: passed\nWORK_RESULT: blocked\nAGENT_BLOCKED: no access", answerSeen{feedback: "unknown"}},
		{"decline, then pass", "AGENT_BLOCKED: no access\nWORK_RESULT: passed", answerSeen{feedback: "unknown"}},
		{"pass, then no valid close", "WORK_RESULT: passed\nWORK_RESULT: close maybe later", answerSeen{move: "success", work: "passed", feedback: "passed"}},
		{"approval, then rejection", "REVIEW_VERDICT: APPROVE\nREVIEW_VERDICT: REQUEST_CHANGES", answerSeen{move: "failure", review: "REQUEST_CHANGES", feedback: "failed"}},
		{"the same pass twice", "WORK_RESULT: passed\nWORK_RESULT: passed", answerSeen{move: "success", work: "passed", feedback: "passed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, res := runAnswer(t, "stage", "", scriptedSession{workType: "qa", repositoryFree: true, skipSteering: true, turns: []verdictScriptTurn{{text: tc.text}}})
			if got != tc.want {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
			if strings.Contains(tc.text, "AGENT_BLOCKED") && !strings.Contains(res.Error, "no access") {
				t.Errorf("error = %q, want the reason", res.Error)
			}
			if res.WorkClose != nil {
				t.Errorf("close request %+v", res.WorkClose)
			}
		})
	}
	// A close request stands, also in and before a message that quotes a result.
	const closing = "WORK_RESULT: close obsolete"
	for _, messages := range [][]string{{"WORK_RESULT: passed\n" + closing}, {closing, "WORK_RESULT: passed\n" + closing}, {closing, "WORK_RESULT: passed"}, {closing + "\nAGENT_BLOCKED: no longer needed"}} {
		got := answerState{}.next(QueuedWork{answerOnly: true}, streamObservation{lastAssistantText: messages[len(messages)-1], messages: messages}, manifestStamp{}, false).verdict
		if !got.blocked || got.close == nil {
			t.Errorf("%q: verdict %+v, want the close request", messages, got)
		}
	}
}

// TestAnswerOldPassStaysDropped checks that a pass does not come back when a
// later turn rejected, broke off, and its retry gave no verdict. An older
// rejection stays.
func TestAnswerOldPassStaysDropped(t *testing.T) {
	t.Parallel()
	const pass, fail = "WORK_RESULT: passed", "WORK_RESULT: failed"
	for _, tc := range []struct {
		name, first string
		broken      string
		want        answerSeen
	}{
		{"work left, fail", pass, fail, answerSeen{feedback: "unknown"}},
		{"work left with a passed file, fail", "Checked.", fail, answerSeen{feedback: "unknown"}},
		{"work left, no newer verdict", pass, "Looking.", answerSeen{move: "success", work: "passed", feedback: "passed"}},
		{"fail", pass, fail, answerSeen{feedback: "unknown"}},
		{"rejection", pass, "REVIEW_VERDICT: REQUEST_CHANGES", answerSeen{feedback: "unknown"}},
		{"decline", pass, "WORK_RESULT: blocked", answerSeen{feedback: "unknown"}},
		{"two rejections", fail, "WORK_RESULT: blocked", answerSeen{move: "failure", work: "failed", feedback: "failed"}},
		{"older rejection", fail, pass, answerSeen{move: "failure", work: "failed", feedback: "failed"}},
		{"no newer verdict", pass, "Looking.", answerSeen{move: "success", work: "passed", feedback: "passed"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			first := verdictScriptTurn{text: tc.first}
			if strings.HasPrefix(tc.name, "work left") {
				first.files = map[string]string{"notes.txt": "left behind"}
			}
			if strings.Contains(tc.name, "file") {
				first.manifest = passedManifest
			}
			got, res := runAnswer(t, "stage", "", scriptedSession{
				workType: "qa", repositoryFree: first.files == nil, inject: "And now?",
				turns: []verdictScriptTurn{first, {text: tc.broken, providerError: interrupted}, {text: "Still looking.", providerError: interrupted}},
			})
			if got != tc.want {
				t.Errorf("got  %+v\nwant %+v", got, tc.want)
			}
			if res.TurnContinuations == nil || res.TurnContinuations.Retried != 1 {
				t.Errorf("turn continuations = %+v, want one retry", res.TurnContinuations)
			}
		})
	}
}

// TestAnswerAfterBrokenDecline checks a message that came after a turn that
// declined and broke off. When its own turn breaks off too, it is retried or
// fails like any other turn.
func TestAnswerAfterBrokenDecline(t *testing.T) {
	t.Parallel()
	const pass, decline = "WORK_RESULT: passed", "WORK_RESULT: blocked"
	for _, tc := range []struct {
		name, err string
		want      answerSeen
		retried   int
	}{
		{"retried", interrupted, answerSeen{move: "failure", work: "failed", feedback: "failed"}, 1},
		{"fatal", "401 Unauthorized" + agent.ProviderErrorNotRetryableSuffix, answerSeen{move: "failure", feedback: "unknown"}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, res := runAnswer(t, "stage", "", scriptedSession{
				workType: "qa", repositoryFree: true, inject: "And now?",
				turns: []verdictScriptTurn{{text: decline, providerError: interrupted}, {text: pass, providerError: tc.err}, {text: "WORK_RESULT: failed"}},
			})
			retried := 0
			if c := res.TurnContinuations; c != nil {
				retried = c.Retried
			}
			if got != tc.want || retried != tc.retried {
				t.Errorf("got  %+v\nwant %+v\nretried %d, error %q", got, tc.want, retried, res.Error)
			}
		})
	}
}
