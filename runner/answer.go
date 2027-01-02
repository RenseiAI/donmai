package runner

import (
	"cmp"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
)

// A run that answers a new message (QueuedWork.ResumeHasPrompt) starts in a
// checkout that can still hold the verdict of the run before it. One rule
// decides its verdict. The issue move, the posted result and the routing
// feedback all read what answerState.applyTo leaves on the Result.
//
//  1. Only the turns of this answer count. The verdict of a turn that broke off
//     is held back until it is known whether the turn is retried. The retry has
//     to give the verdict again. Without a retry, for whatever reason, the held
//     one counts. A file that is unchanged since the answer began does not
//     count. Of its messages only the last can pass; a decline and a printed
//     negative verdict stand. In a turn that leaves work or broke off, the
//     latest marker counts.
//  2. A file this answer wrote decides. While what is at its path cannot be read
//     as a verdict, whoever put it there, the answer has no positive verdict.
//  3. A printed manifest is positive only when nothing is at that path and every
//     printed manifest of the turn can be read: one object and nothing else, up
//     to the end of its fence or paragraph. A negative one counts anywhere.
//  4. When two sources disagree, the more negative one counts, also for two
//     markers in one message: one of them may quote an earlier result.
//  5. Without a verdict the work item stays and no verdict is rewarded. What a
//     finished session earns for its work alone is not part of this rule.

// answerState is what the turns of an answer that count came to.
type answerState struct {
	verdict      streamObservation // only the fields withVerdict takes
	manifest     *TurnManifest     // the posted one: it says the same
	text         string            // the last message
	work, review string            // markers and printed manifests so far
	before, seen manifestStamp     // the file that does not count, and the one now
	left         bool              // a turn left work: later turns continue it
	answered     bool              // the last turn ended well and left no work
}

// verdictRank orders both verdict fields from positive to negative; none is 0.
var verdictRank = map[string]int{
	"passed": 1, "APPROVE": 1, "APPROVE_WITH_FOLLOWUPS": 2,
	"unknown": 3, "failed": 4, "REQUEST_CHANGES": 4, "blocked": 5,
}

func positive(verdict string) bool { return verdictRank[verdict] == 1 || verdictRank[verdict] == 2 }

// worse returns the more negative verdict. A positive b counts only if allowed.
func worse(a, b string, allowPositive bool) string {
	if verdictRank[b] > verdictRank[a] && (allowPositive || !positive(b)) {
		return b
	}
	return a
}

// printedManifests returns where the text after each `Intended manifest:` label
// is. It ends at the next label, which no object contains.
func printedManifests(text string) (parts [][2]int) {
	labels := inlineManifestLabelRE.FindAllStringIndex(asciiLower(text), -1)
	for i, label := range labels {
		end := len(text)
		if i+1 < len(labels) {
			end = labels[i+1][0]
		}
		parts = append(parts, [2]int{label[1], end})
	}
	return parts
}

// What may stand around the one object of a printed manifest: the end of a label
// in bold or code, one bullet and one fence. Without a fence, the object's own
// paragraph ends it.
var (
	manifestLeadRE = regexp.MustCompile("^[*_]*(?:`\\s)?[\\s>]*(?:(?:[-*+]|[0-9]+[.)])[ \\t]+)?" +
		"(?:(```+|~~~+)[ \\t]*[\\w/+.-]*[ \\t\\r]*\\n)?[\\s>*_`]*")
	manifestEndRE = regexp.MustCompile("^[ \\t*_`]*\\r?(?:$|\\n[ \\t\\r]*(?:$|\\n))")
	fenceEndRE    = regexp.MustCompile("^[\\s>]*(```+|~~~+)[ \\t\\r]*(?:$|\\n)")
)

// printedValue returns the JSON value printed after a label, "" when anything
// else stands there. prints is false for a label in plain text. readManifest
// refuses every value that is no object.
func printedValue(after string) (value string, prints bool) {
	lead := manifestLeadRE.FindStringSubmatch(after)
	body := after[len(lead[0]):]
	var raw json.RawMessage
	decoder := json.NewDecoder(strings.NewReader(body))
	if decoder.Decode(&raw) != nil {
		return "", lead[1] != "" || strings.Contains(after, "{") || strings.IndexAny(body, "[\"") == 0
	}
	rest := body[decoder.InputOffset():]
	ends := manifestEndRE.MatchString(rest)
	if fence := lead[1]; fence != "" {
		end := fenceEndRE.FindStringSubmatch(rest)
		ends = end != nil && strings.HasPrefix(end[1], fence)
	}
	if !ends {
		return "", true
	}
	return string(raw), true
}

// readManifest reads a written or printed manifest of an answer, nil when it is
// no verdict. With two different schema versions nobody can tell what it means.
func (q QueuedWork) readManifest(raw string) (m *TurnManifest, conflict bool) {
	var said manifestValues
	_ = json.Unmarshal([]byte(raw), &said)
	m, err := decodeManifest([]byte(raw))
	if conflict = len(slices.Compact(said.SchemaVersion)) > 1; conflict || err != nil || validateManifestDeclaration(q, m) != nil {
		return nil, conflict
	}
	return m, false
}

// scanMessage returns the most negative of the markers in a message. Each stands
// on its own line.
func scanMessage(text string) (marker, reason string, closeReq *WorkClose, review string) {
	for line := range strings.Lines(text) {
		said, why, request := scanMarker(line)
		if said == "blocked" {
			reason, closeReq = cmp.Or(reason, why), cmp.Or(closeReq, request)
		}
		marker, review = worse(marker, said, true), worse(review, scanReviewVerdict(line), true)
	}
	return marker, reason, closeReq, review
}

// next returns the answer after one more turn that counts. It has no side
// effects. exists is true for anything at the path of the verdict file, also
// for what cannot be read.
func (a answerState) next(qw QueuedWork, turn streamObservation, now manifestStamp, exists bool) answerState {
	if !a.left { // this turn is an answer of its own
		a = answerState{before: a.seen, seen: a.seen}
	}
	a.left, a.answered, a.text = !qw.answerOnly, qw.answerOnly, turn.answerText()
	file, _ := qw.readManifest(now.content)
	readable, printable := !exists || file != nil, !exists
	if file == nil || now == a.before {
		file = &TurnManifest{} // says nothing
	}
	if file.Verdict != "" && now != a.seen { // replaces what an earlier turn said
		a.work = ""
		if file.ReviewVerdict != "" {
			a.review = ""
		}
	}
	a.seen = now
	manifests, printed := []*TurnManifest{cmp.Or(a.manifest, file)}, TurnManifest{}
	declined := streamObservation{blocked: true, blockedReason: a.verdict.blockedReason, close: a.verdict.close}
	turn.messages = append(turn.messages, a.text)
	for i, text := range turn.messages {
		if qw.answerOnly {
			a.work, a.review = worse("", a.work, false), worse("", a.review, false)
		}
		marker, reason, closeReq, review := scanMessage(text)
		if marker == "blocked" {
			declined.blockedReason, declined.close = cmp.Or(reason, declined.blockedReason), closeReq
		}
		if marker != "" && (a.work != "blocked" || !qw.answerOnly) {
			a.work = marker
		}
		a.review = cmp.Or(review, a.review)
		for _, part := range printedManifests(text) {
			after := text[part[0]:part[1]]
			value, prints := printedValue(after)
			if !prints {
				continue
			}
			m, _ := qw.readManifest(value)
			printable = printable && m != nil
			for first := true; ; first = false { // a negative verdict counts wherever it stands
				raw, found := extractBalancedJSONObject(after)
				if !found {
					break
				}
				after = after[strings.IndexByte(after, '{')+len(raw):]
				m, conflict := qw.readManifest(raw)
				readable = readable && !(first && conflict)
				if m == nil || !first && !rejects(m) {
					continue
				}
				canPass := i == len(turn.messages)-1
				printed.Verdict, printed.ReviewVerdict = worse(printed.Verdict, m.Verdict, canPass), worse(printed.ReviewVerdict, m.ReviewVerdict, canPass)
				manifests = append(manifests, m)
			}
		}
	}
	// Without a file, a rejection keeps the work result it was printed with.
	printable = printable || !exists && printed.ReviewVerdict == "REQUEST_CHANGES"

	// A negative verdict of the file outlives the file.
	a.work = worse(worse(a.work, printed.Verdict, printable), file.Verdict, false)
	a.review = worse(worse(a.review, printed.ReviewVerdict, printable), file.ReviewVerdict, false)
	work, review := worse(a.work, file.Verdict, true), worse(a.review, file.ReviewVerdict, true)
	work = worse("", work, readable)
	review = worse("", review, readable && (work == "" || work == "passed"))
	a.verdict = streamObservation{workResult: work, reviewVerdict: review}
	if work == "blocked" { // posted as FailureAgentBlocked (classifyBlocked)
		review, a.verdict = "", declined
	}
	a.manifest = nil
	for _, m := range append(manifests, file) {
		if work != "" && m.Verdict == work && (a.manifest == nil || m.ReviewVerdict == review) {
			posted := *m
			posted.ReviewVerdict = review
			a.manifest = &posted
		}
	}
	return a
}

// sendsBack reports a rejection.
func (o streamObservation) sendsBack() bool {
	return o.workResult == "failed" || o.reviewVerdict == "REQUEST_CHANGES"
}

// noteRejection remembers a rejection that a turn printed. The result shows none
// when the turn was stopped, or when it broke off and its retry gave no verdict.
// It counts until a later turn answers itself (settlesRejection).
func (a answerState) noteRejection(qw QueuedWork, res *Result, turn streamObservation, file manifestStamp, exists bool) {
	qw.answerOnly = false // says something of the turn before
	if a.next(qw, turn.withVerdict(streamObservation{}), file, exists).verdict.sendsBack() {
		res.rejected = true
	}
}

// settlesRejection reports whether a turn that ended well takes back an earlier
// rejection: it answered or passed. An empty turn, or one that left work without
// a verdict, did neither.
func (a answerState) settlesRejection() bool {
	passed := positive(a.verdict.workResult) || positive(a.verdict.reviewVerdict)
	return (a.answered || passed) && !a.verdict.sendsBack()
}

// applyTo makes the result and the session's observation say what the answer
// came to, and nothing else. The zero state says nothing.
func (a answerState) applyTo(res *Result, obs *streamObservation) {
	*obs = obs.withVerdict(a.verdict)
	res.WorkResult, res.ReviewVerdict, res.Manifest = obs.workResult, obs.reviewVerdict, nil
	res.Summary = cmp.Or(a.text, res.Summary)
	if a.manifest != nil {
		foldTurnManifest(a.manifest, res, obs)
	}
}

// withVerdict returns the observation with the verdict of another one.
func (o streamObservation) withVerdict(from streamObservation) streamObservation {
	o.workResult, o.reviewVerdict = from.workResult, from.reviewVerdict
	o.blocked, o.blockedReason, o.close = from.blocked, from.blockedReason, from.close
	return o
}

// negative reports a verdict that is worse than a pass.
func (o streamObservation) negative() bool {
	return o.blocked || verdictRank[o.workResult] > 2 || verdictRank[o.reviewVerdict] > 2
}

// rejects reports the same for a manifest.
func rejects(m *TurnManifest) bool {
	return verdictRank[m.Verdict] > 2 || verdictRank[m.ReviewVerdict] > 2
}

// withoutPass takes what is positive out of the answer and keeps a rejection.
// The file that gave a pass is old from now on.
func (a answerState) withoutPass() answerState {
	if positive(a.verdict.workResult) || positive(a.verdict.reviewVerdict) {
		a.before = a.seen
	}
	a.work, a.review = worse("", a.work, false), worse("", a.review, false)
	a.verdict.workResult, a.verdict.reviewVerdict = worse("", a.verdict.workResult, false), worse("", a.verdict.reviewVerdict, false)
	if m := a.manifest; m != nil && (positive(m.Verdict) || positive(m.ReviewVerdict)) {
		a.manifest = nil
	}
	return a
}

// answerVerdict is the verdict that moves the work item of an answer and earns
// its reward: "passed", "failed" or "". Only QA and review answers have one. A
// session that failed has no pass left here (settleAnswer).
func (q QueuedWork) answerVerdict(res *Result) string {
	switch {
	case !q.answerOnly || (q.WorkType != WorkTypeQAStr && q.WorkType != "review"):
		return ""
	case res.WorkResult == "failed" || res.ReviewVerdict == "REQUEST_CHANGES":
		return "failed"
	case res.WorkResult == "passed" || res.ReviewVerdict != "":
		return "passed"
	}
	return ""
}

// followUp reports a headless run that somebody's new message started.
func (q QueuedWork) followUp() bool { return q.ResumeHasPrompt && !q.isInteractive() }

// followUpRejects reports a QA or review follow-up that printed a rejection. It
// counts even if the session then failed.
func (q QueuedWork) followUpRejects(res *Result) bool {
	return q.followUp() && (q.WorkType == WorkTypeQAStr || q.WorkType == "review") &&
		(res.rejected || res.WorkResult == "failed" || res.ReviewVerdict == "REQUEST_CHANGES")
}

// followUpStays returns why a follow-up leaves its work item where it is although
// it ended with an outcome, "" when the ordinary rules decide. A question must
// not move the work item because its session failed, and closing is not for the
// answer to decide. A decline, a stop from outside and a time limit have rules of
// their own (classifyStageOutcome).
func (q QueuedWork) followUpStays(res *Result) string {
	switch {
	case !q.followUp():
		return ""
	case res.WorkClose != nil:
		return "follow-up-close"
	case res.Status != "failed" || q.followUpRejects(res):
		return ""
	}
	switch res.FailureMode {
	case FailureAgentBlocked, FailureOperatorCancelled, FailureTimeout, FailureLostOwnership:
		return ""
	}
	return "follow-up-failed"
}

// printedPassRE matches the markers of a positive verdict.
var printedPassRE = regexp.MustCompile(`(?i)(` + markerLead + `)(?:work_result` + markerSeparator +
	`passed|review_verdict` + markerSeparator + `approve(?:_with_followups)?)\b`)

// readsAsPass reports whether a reader can take a positive verdict out of a
// manifest, also out of one that this runner reads otherwise or not at all.
func readsAsPass(manifest string) bool {
	var said manifestValues
	_ = json.Unmarshal([]byte(manifest), &said)
	return slices.ContainsFunc(said.ReviewVerdict, positive) ||
		slices.ContainsFunc(said.Verdict, positive) && !slices.Contains(said.ReviewVerdict, "REQUEST_CHANGES")
}

// settleAnswer ends a run that answered a new message. A session that failed
// posts no positive verdict, whatever its work owes, but it keeps a rejection. A
// reader of the posted summary may look for a verdict there, so a sentence
// replaces each pass in it unless the run passed.
func (q QueuedWork) settleAnswer(res *Result) {
	why := "the answer has no valid verdict"
	passed := positive(res.WorkResult) || positive(res.ReviewVerdict)
	switch {
	case passed && res.Status == "failed" && (q.followUp() || res.answerOnly || !q.requiresPR()):
		why = "the session failed"
		said := streamObservation{workResult: res.WorkResult, reviewVerdict: res.ReviewVerdict}
		answerState{verdict: said, manifest: res.Manifest}.withoutPass().applyTo(res, &streamObservation{})
	case verdictRank[res.WorkResult] > 2, verdictRank[res.ReviewVerdict] > 2, res.FailureMode == FailureAgentBlocked:
		why = "a more negative verdict counts"
	case passed:
		return
	}
	sentence := "(A positive verdict printed here was not used: " + why + ".)"
	var out strings.Builder
	from := 0
	for _, part := range printedManifests(res.Summary) {
		for {
			raw, found := extractBalancedJSONObject(res.Summary[part[0]:part[1]])
			if !found {
				break
			}
			at := part[0] + strings.IndexByte(res.Summary[part[0]:], '{')
			if part[0] = at + len(raw); readsAsPass(raw) {
				out.WriteString(res.Summary[from:at] + sentence)
				from = part[0]
			}
		}
	}
	res.Summary = out.String() + res.Summary[from:]
	res.Summary = printedPassRE.ReplaceAllString(res.Summary, "${1}"+sentence)
}
