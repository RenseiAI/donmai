package runner

import (
	"cmp"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
)

// stampOf is what the runner finds at the path of the verdict file.
func stampOf(content string) (now manifestStamp, exists bool) {
	if content == "" || content == "unreadable" || content == "dangling" {
		return manifestStamp{}, content != ""
	}
	return manifestStamp{exists: true, content: content}, true
}

// TestAnswerNext checks every case of TestAnswerRule on the function alone, after
// an earlier message of the same answer that changes nothing.
func TestAnswerNext(t *testing.T) {
	t.Parallel()
	for _, tc := range answerCases(t) {
		for _, earlier := range []string{"Looking.", "WORK_RESULT: passed", "REVIEW_VERDICT: APPROVE"} {
			now, exists := stampOf(tc.file.content)
			var before answerState
			if strings.HasPrefix(tc.file.name, "inherited") {
				before.seen = now
			}
			qw := QueuedWork{answerOnly: true}
			qw.WorkType = WorkTypeQAStr
			turn := streamObservation{lastAssistantText: tc.text, messages: []string{earlier, tc.text}}
			res := &Result{Result: agent.Result{Status: "completed"}}
			before.next(qw, turn, now, exists).applyTo(res, &streamObservation{})

			got := answerSeen{work: res.WorkResult, review: res.ReviewVerdict, feedback: "unknown"}
			if res.Manifest != nil {
				got.manifest = res.Manifest.Summary
			}
			if verdict := qw.answerVerdict(res); verdict != "" {
				got.move, got.feedback = map[string]string{"passed": "success", "failed": "failure"}[verdict], verdict
			}
			if got != tc.want {
				t.Errorf("%s after %q\ngot  %+v\nwant %+v", tc.name, earlier, got, tc.want)
			}
		}
	}
}

// TestAnswerNextNeverPassesWithoutCause checks every pair of messages against
// every file, for answers and for turns that leave work.
func TestAnswerNextNeverPassesWithoutCause(t *testing.T) {
	t.Parallel()
	approval := strings.ReplaceAll(rejectManifest, "REQUEST_CHANGES", "APPROVE")
	messages := []struct {
		text                        string
		pass, fail, prints, damaged bool
	}{
		{text: "Checked again."},
		{text: "WORK_RESULT: passed", pass: true},
		{text: "WORK_RESULT: failed", fail: true},
		{text: "WORK_RESULT: blocked", fail: true},
		{text: "WORK_RESULT: close obsolete", fail: true},
		{text: "REVIEW_VERDICT: APPROVE", pass: true},
		{text: "REVIEW_VERDICT: REQUEST_CHANGES", fail: true},
		{text: intended + approval, pass: true, prints: true},
		{text: intended + blockedManifest, fail: true, prints: true},
		{text: intended + `{"schemaVersion":1,"verdict":"failed","Verdict":"passed"}`, fail: true, prints: true},
		{text: intended + `{"schemaVersion":2,"verdict":"passed"}`, damaged: true},
		{text: intended + passedManifest + "\n" + intended + "{", damaged: true},
		{text: intended + `{"schemaVersion":2,"SchemaVersion":1,"verdict":"passed"}`, fail: true, prints: true},
		{text: intended + passedManifest + "\n" + intended + rejectManifest, fail: true, prints: true},
	}
	passes := 0
	for _, tc := range []struct {
		file             string
		inherited        bool
		pass, fail, sane bool
	}{
		{file: "", sane: true},
		{file: "{"},
		{file: "dangling", inherited: true},
		{file: approval, pass: true, sane: true},
		{file: approval, inherited: true, sane: true},
		{file: failedManifest, fail: true, sane: true},
		{file: failedManifest, inherited: true, sane: true},
		{file: blockedManifest, fail: true, sane: true},
	} {
		now, exists := stampOf(tc.file)
		var before answerState
		if tc.inherited {
			before.seen = now
		}
		for _, first := range messages {
			for _, last := range messages {
				for _, qw := range []QueuedWork{{answerOnly: true}, {}} {
					name := fmt.Sprintf("file %q (inherited %v), %q, then %q, answer %v", tc.file, tc.inherited, first.text, last.text, qw.answerOnly)
					// What the observation of the turn says must not matter.
					turn := streamObservation{lastAssistantText: last.text, messages: []string{first.text, last.text}, workResult: "passed", reviewVerdict: "APPROVE", blocked: true}
					res := &Result{Result: agent.Result{Status: "completed"}}
					state := before.next(qw, turn, now, exists)
					state.applyTo(res, &streamObservation{})
					if first.text == last.text && !reflect.DeepEqual(state, before.next(qw, turn, now, exists)) {
						t.Errorf("%s: a second call differs", name)
					}

					noFile := tc.file == ""
					may := tc.pass || last.pass && (noFile || !last.prints) || !qw.answerOnly && first.pass && (noFile || !first.prints)
					never := !tc.sane || tc.fail || last.fail || first.fail && first.prints || first.damaged && last.prints && !tc.pass
					passed := res.ReviewVerdict != "REQUEST_CHANGES" && (res.WorkResult == "passed" || res.ReviewVerdict != "")
					if passed && (!may || never) {
						t.Errorf("%s: %q %q", name, res.WorkResult, res.ReviewVerdict)
					}
					if m := res.Manifest; m != nil && (m.Verdict != cmp.Or(res.WorkResult, "blocked") || m.ReviewVerdict != res.ReviewVerdict) {
						t.Errorf("%s: posted manifest says %q %q, the result %q %q", name, m.Verdict, m.ReviewVerdict, res.WorkResult, res.ReviewVerdict)
					}
					summary := res.Summary
					qw.settleAnswer(res)
					if passed {
						passes++
						if res.Summary != summary {
							t.Errorf("%s: an accepted verdict is missing in %q", name, res.Summary)
						}
					} else if !strings.Contains(res.Summary, "REQUEST_CHANGES") && readsAsPassRE.MatchString(res.Summary) {
						t.Errorf("%s: the summary reads as a pass: %q", name, res.Summary)
					}
				}
			}
		}
	}
	if passes == 0 {
		t.Error("nothing passed")
	}
}

// TestAnswerNextKeepsDecline checks that a later turn that says nothing keeps
// the reason and the close request of a turn that left work and declined.
func TestAnswerNextKeepsDecline(t *testing.T) {
	t.Parallel()
	var state answerState
	for _, text := range []string{"WORK_RESULT: close obsolete", "Done."} {
		state = state.next(QueuedWork{}, streamObservation{lastAssistantText: text}, manifestStamp{}, false)
	}
	if got := state.verdict; !got.blocked || got.close == nil || got.blockedReason != got.close.describe() {
		t.Errorf("verdict = %+v, want the close request of the first turn", got)
	}
}

// TestSettleAnswer checks which words of a posted summary are replaced.
func TestSettleAnswer(t *testing.T) {
	t.Parallel()
	const why = "(A positive verdict printed here was not used: the answer has no valid verdict.)"
	for _, tc := range []struct{ name, summary, want string }{
		{"plain text", "I passed it on. The verdict is APPROVE.", "I passed it on. The verdict is APPROVE."},
		{"quoted", "Do not write `WORK_RESULT: passed` here.", "Do not write `WORK_RESULT: passed` here."},
		{"longer word", "WORK_RESULT: passedly", "WORK_RESULT: passedly"},
		{"fail", "a\n" + intended + failedManifest + "\nWORK_RESULT: failed", "a\n" + intended + failedManifest + "\nWORK_RESULT: failed"},
		{"reject", intended + rejectManifest, intended + rejectManifest},
		{"repository that passed", intended + `{"verdict":"failed","repositories":[{"name":"a","verdict":"passed"}]}`, intended + `{"verdict":"failed","repositories":[{"name":"a","verdict":"passed"}]}`},
		{"marker", "a\n  work_result : Passed, b\nc", "a\n  " + why + ", b\nc"},
		{"comment", "<!-- REVIEW_VERDICT: APPROVE_WITH_FOLLOWUPS -->", "<!-- " + why + " -->"},
		{"two markers", "WORK_RESULT: passed\nREVIEW_VERDICT: APPROVE", why + "\n" + why},
		{"printed", "a\n" + intended + passedManifest + " b", "a\n" + intended + why + " b"},
		{"approved failure", intended + `{"schemaVersion":1,"verdict":"failed","reviewVerdict":"APPROVE"}`, intended + why},
		{"two values", intended + `{"schemaVersion":1,"verdict":"failed","Verdict":"passed"}`, intended + why},
		{"second of two", intended + failedManifest + "\n" + intended + passedManifest, intended + failedManifest + "\n" + intended + why},
		{"label without an object", intended + "\n" + intended + passedManifest, intended + "\n" + intended + why},
		{"objects behind it", intended + passedManifest + "\n" + passedManifest + "\n{}", intended + why + "\n" + why + "\n{}"},
		{"behind another object", intended + "{} " + passedManifest + " " + failedManifest + passedManifest, intended + "{} " + why + " " + failedManifest + why},
		{"refused document", intended + `{"Verdict":"passed"}`, intended + why},
		{"refused escape", intended + `{"verd\u0069ct":"p\u0061ssed"}`, intended + why},
	} {
		res := &Result{Result: agent.Result{Status: "completed", Summary: tc.summary}}
		if (QueuedWork{}).settleAnswer(res); res.Summary != tc.want {
			t.Errorf("%s:\ngot  %q\nwant %q", tc.name, res.Summary, tc.want)
		}
	}
	// An unknown verdict is more negative than the pass beside it.
	unsure := &Result{Result: agent.Result{Status: "completed", Summary: "WORK_RESULT: passed", WorkResult: "unknown"}}
	if (QueuedWork{}).settleAnswer(unsure); unsure.Summary != "(A positive verdict printed here was not used: a more negative verdict counts.)" {
		t.Errorf("beside an unknown verdict: %q", unsure.Summary)
	}
	// A session that failed after its answer posts no pass.
	res := &Result{Result: agent.Result{Status: "failed", Summary: "WORK_RESULT: passed", WorkResult: "passed"}, answerOnly: true}
	if (QueuedWork{}).settleAnswer(res); res.WorkResult != "" || res.Summary != "(A positive verdict printed here was not used: the session failed.)" {
		t.Errorf("a failed session posts %q %q", res.WorkResult, res.Summary)
	}
}

// TestAnswerLargeMessage checks that many labels in one large answer are read
// in one pass.
func TestAnswerLargeMessage(t *testing.T) {
	t.Parallel()
	text := strings.Repeat(intended+"{\n", 20000) + intended + passedManifest
	started := time.Now()
	qw := QueuedWork{answerOnly: true}
	res := &Result{Result: agent.Result{Status: "completed"}}
	answerState{}.next(qw, streamObservation{lastAssistantText: text}, manifestStamp{}, false).applyTo(res, &streamObservation{})
	if qw.settleAnswer(res); res.WorkResult != "" || readsAsPassRE.MatchString(res.Summary) {
		t.Errorf("work %q, the summary ends with %q", res.WorkResult, res.Summary[max(0, len(res.Summary)-200):])
	}
	if took := time.Since(started); took > 20*time.Second {
		t.Errorf("took %s", took)
	}
}

// TestStampManifestNamedPipe checks that a named pipe at the path of the file
// does not stop the runner.
func TestStampManifestNamedPipe(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	writeManifestFile(t, root, "{}")
	path := filepath.Join(root, ".agent", ManifestFileName)
	if err := syscall.Unlink(path); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan manifestStamp, 1)
	go func() { done <- stampManifest(root) }()
	select {
	case stamp := <-done:
		if stamp.exists {
			t.Errorf("stamp = %+v, want none", stamp)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("waits for a writer")
	}
}
