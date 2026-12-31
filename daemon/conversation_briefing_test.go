package daemon

import (
	"encoding/json"
	"errors"
	"strconv"
	"testing"

	"github.com/RenseiAI/donmai/runtime/conversation"
)

const testBriefing = "Carry-over: you were fixing the flaky retry test; the nonce is 7f3a.\ncontinue from where you stopped"

// TestClaimFallbackCarriesTheBriefing pins the directive's briefing: a
// successor this host runs lossy carries it to the runner, apart from the
// claim's own prompts, whether auto
// degraded a failed native precondition or lossy was asked. A native
// resume never receives it as a prompt; it rides the native block for the
// runner's own fallback. A prompt the claim already carries is kept.
func TestClaimFallbackCarriesTheBriefing(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name            string
		recorded        conversation.Credential
		mode            string
		interactive     bool
		claimPrompt     string
		wantMode        conversation.Mode
		wantInitial     string
		wantBriefing    string
		wantNativeBrief bool
		withoutPrompt   bool
	}{
		{name: "auto degraded interactive starts from the briefing", recorded: hostCodexCredential(), mode: "auto", interactive: true, wantMode: conversation.ModeLossy, wantBriefing: testBriefing},
		{name: "auto degraded headless starts from the briefing", recorded: hostCodexCredential(), mode: "auto", wantMode: conversation.ModeLossy, wantBriefing: testBriefing},
		{name: "lossy on request starts from the briefing", recorded: claimKeyCredential(), mode: "lossy", interactive: true, wantMode: conversation.ModeLossy, wantBriefing: testBriefing},
		{name: "headless resume without a message", recorded: claimKeyCredential(), mode: "lossy", withoutPrompt: true, wantMode: conversation.ModeLossy, wantBriefing: testBriefing},
		{name: "headless native message", recorded: claimKeyCredential(), mode: "native", wantMode: conversation.ModeNative, wantNativeBrief: true},
		{name: "a claim prompt is kept", recorded: hostCodexCredential(), mode: "auto", interactive: true, claimPrompt: "operator prompt", wantMode: conversation.ModeLossy, wantInitial: "operator prompt"},
		{name: "native never prompts with the briefing", recorded: claimKeyCredential(), mode: "auto", interactive: true, wantMode: conversation.ModeNative, wantNativeBrief: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, seen, ended := claimResumeDaemon(t, tc.recorded)
			spec, detail := resumeClaim("succ", tc.mode)
			spec.Resume.Briefing = testBriefing
			if tc.withoutPrompt {
				spec.Resume.Prompt = ""
			}
			if tc.interactive {
				detail.Mode = "interactive"
			}
			detail.InitialPrompt = tc.claimPrompt
			if _, err := d.AcceptWorkWithDetail(spec, detail); err != nil {
				t.Fatalf("claim: %v", err)
			}
			waitSessionEnd(t, ended)
			got := seen("succ")
			if got == nil || got.Resume == nil || got.Resume.Mode != tc.wantMode {
				t.Fatalf("successor detail = %+v, want mode %s", got, tc.wantMode)
			}
			if got.ResumeHasPrompt != (!tc.withoutPrompt && tc.claimPrompt == "") {
				t.Errorf("resumeHasPrompt = %v", got.ResumeHasPrompt)
			}
			if got.InitialPrompt != tc.wantInitial || got.ResumeBriefing != tc.wantBriefing || got.StagePrompt != "" {
				t.Errorf("initialPrompt=%q resumeBriefing=%q stagePrompt=%q; want %q, %q and none",
					got.InitialPrompt, got.ResumeBriefing, got.StagePrompt, tc.wantInitial, tc.wantBriefing)
			}
			if gotBrief := got.NativeResume != nil && got.NativeResume.Briefing == testBriefing; gotBrief != tc.wantNativeBrief {
				t.Errorf("native block %+v; want the briefing on it %v", got.NativeResume, tc.wantNativeBrief)
			}
		})
	}
}

// TestPollItemCarriesTheBriefingAndAccountRule pins the wire: briefing and
// requireSameAccount reach the session spec the claim admits.
func TestPollItemCarriesTheBriefingAndAccountRule(t *testing.T) {
	t.Parallel()
	var item PollWorkItem
	raw := `{"sessionId":"s","resume":{"predecessorSessionId":"pred","mode":"auto","briefing":` + strconv.Quote(testBriefing) + `,"requireSameAccount":true}}`
	if err := json.Unmarshal([]byte(raw), &item); err != nil {
		t.Fatal(err)
	}
	spec := PollItemToSessionSpec(item, nil)
	if spec.Resume == nil || spec.Resume.Briefing != testBriefing || !spec.Resume.RequireSameAccount {
		t.Fatalf("spec resume = %+v", spec.Resume)
	}
}

// TestRequireSameAccountRefusesLossy pins the provider-terms rule: under
// requireSameAccount a successor is refused in every mode, lossy included,
// unless this host's current account is the one the predecessor recorded.
// Without the rule a lossy continuation still runs on another account.
func TestRequireSameAccountRefusesLossy(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		recorded    conversation.Credential
		mode        string
		require     bool
		predecessor string
		wantRefused string
		wantMode    conversation.Mode
	}{
		{name: "lossy on another account is refused", recorded: hostCodexCredential(), mode: "lossy", require: true, wantRefused: conversation.ReasonCredentialMismatch},
		{name: "auto on another account is refused", recorded: hostCodexCredential(), mode: "auto", require: true, wantRefused: conversation.ReasonCredentialMismatch},
		{name: "an unrecorded account is refused", recorded: conversation.Credential{}, mode: "lossy", require: true, wantRefused: conversation.ReasonCredentialUnverified},
		{name: "no record is refused", recorded: claimKeyCredential(), mode: "lossy", require: true, predecessor: "nobody", wantRefused: conversation.ReasonCredentialUnverified},
		{name: "lossy on the same account runs", recorded: claimKeyCredential(), mode: "lossy", require: true, wantMode: conversation.ModeLossy},
		{name: "native on the same account runs", recorded: claimKeyCredential(), mode: "native", require: true, wantMode: conversation.ModeNative},
		{name: "without the rule lossy runs on another account", recorded: hostCodexCredential(), mode: "lossy", wantMode: conversation.ModeLossy},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d, seen, ended := claimResumeDaemon(t, tc.recorded)
			spec, detail := resumeClaim("succ", tc.mode)
			spec.Resume.RequireSameAccount = tc.require
			if tc.predecessor != "" {
				spec.Resume.PredecessorSessionID = tc.predecessor
			}
			// The preflight answers the same.
			pre, _ := d.ResumeSession(spec.Resume.PredecessorSessionID, ResumeRequest{
				Mode: tc.mode, DryRun: true, RequireSameAccount: tc.require, Credential: ptrCredential(claimKeyCredential()),
			})
			handle, err := d.AcceptWorkWithDetail(spec, detail)
			if tc.wantRefused != "" {
				var refusal *ResumeRefusal
				if !errors.As(err, &refusal) || !hasReason(refusal.Reasons, tc.wantRefused) {
					t.Fatalf("err = %v, want a refusal with %s", err, tc.wantRefused)
				}
				if handle != nil || len(d.ActiveSessions()) != 0 {
					t.Fatal("a refused claim started a session")
				}
				if !pre.Refused || !hasReason(pre.Reasons, tc.wantRefused) {
					t.Errorf("preflight = %+v, want refused with %s", pre, tc.wantRefused)
				}
				return
			}
			if err != nil {
				t.Fatalf("claim: %v", err)
			}
			waitSessionEnd(t, ended)
			if got := seen("succ"); got == nil || got.Resume == nil || got.Resume.Mode != tc.wantMode {
				t.Fatalf("successor detail = %+v, want mode %s", got, tc.wantMode)
			}
		})
	}
}

func ptrCredential(c conversation.Credential) *conversation.Credential { return &c }

func TestResumeAnswerWithoutConversationStore(t *testing.T) {
	d := &Daemon{}
	d.conversationsOnce.Do(func() {}) // Leave the store unavailable.
	spec, detail := resumeClaim("successor", "auto")
	spec.Resume.Briefing = "Context without the question"
	if _, err := d.admitResume(spec, detail); err != nil || detail.ResumeHasPrompt {
		t.Fatalf("unrelated briefing: marked=%v err=%v", detail.ResumeHasPrompt, err)
	}
	spec.Resume.Prompt, spec.Resume.Briefing = "go", "Implement the login goal"
	if _, err := d.admitResume(spec, detail); err != nil || detail.ResumeHasPrompt {
		t.Fatalf("message inside a word: marked=%v err=%v", detail.ResumeHasPrompt, err)
	}
	spec.Resume.Prompt, spec.Resume.Briefing = "continue from where you stopped", testBriefing
	rollback, err := d.admitResume(spec, detail)
	if err != nil {
		t.Fatal(err)
	}
	defer rollback(true)
	if !detail.ResumeHasPrompt || detail.ResumeBriefing != testBriefing || detail.NativeResume != nil {
		t.Fatal("briefing fallback lost the new message flag or retained a native conversation")
	}
}
