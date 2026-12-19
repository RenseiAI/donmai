package agent

// NativeResume names the harness conversation a successor session continues
// natively, and the staged copy of the predecessor's retained state it
// continues from (ADR-2026-11-23, 2026-12-17 amendment). The host stages the
// copy before launch; the adapter copies it into its own state location and
// resumes the conversation by id. The copy is never moved, so the
// predecessor's evidence survives.
type NativeResume struct {
	// PredecessorSessionID is the session whose conversation continues.
	PredecessorSessionID string `json:"predecessorSessionId"`
	// Harness is the predecessor's harness; a different harness cannot
	// load the conversation.
	Harness string `json:"harness"`
	// ConversationID is the harness-native id (Codex thread id, Claude
	// session id).
	ConversationID string `json:"conversationId"`
	// StagedPath is the absolute directory holding the successor's copy of
	// the retained conversation, in the harness's own layout.
	StagedPath string `json:"stagedPath"`
	// Strict is true for the `native` mode: a resume that cannot start
	// fails the session instead of starting a fresh conversation.
	Strict bool `json:"strict,omitempty"`
	// ExpectedCredentialKind and ExpectedCredentialFingerprint identify
	// the account or key the predecessor ran with. The runner compares its
	// own identity before it resumes; a mismatch never resumes.
	ExpectedCredentialKind        string `json:"expectedCredentialKind,omitempty"`
	ExpectedCredentialFingerprint string `json:"expectedCredentialFingerprint,omitempty"`
	// Prompt, when set, is the first new user turn of the resumed
	// conversation, in place of the session's ordinary prompt.
	Prompt string `json:"prompt,omitempty"`
	// Briefing, when set, is the carry-over text a fresh conversation
	// starts from when this resume does not start and the session falls
	// back to lossy (auto only). A started native resume never sees it.
	Briefing string `json:"briefing,omitempty"`
	// PredecessorBranch names the branch the predecessor worked on, when
	// known. The runner verifies whether this pushed branch exists on the
	// remote and checks it out at its verified tip in a new isolated worktree,
	// or refuses when absent unless WorkspacePolicy is "clean-base".
	PredecessorBranch string `json:"predecessorBranch,omitempty"`
	// WorkspacePolicy controls missing-branch handling for the successor's
	// isolated worktree: "" / "branch" (default) or "clean-base".
	WorkspacePolicy string `json:"workspacePolicy,omitempty"`
	// ExpectedBranchTip, when verified before launch, pins the remote tip
	// commit SHA of PredecessorBranch that the successor checks out.
	ExpectedBranchTip string `json:"expectedBranchTip,omitempty"`
}

// ConversationState locates a running session's harness conversation on the
// host: what kind of state it is, where it lives, and which files there are
// credentials. Locations only, never bytes.
type ConversationState struct {
	// Kind is a runtime/conversation state kind ("codex-home",
	// "claude-config").
	Kind string
	// Path is the absolute state location.
	Path string
	// CredentialFiles are absolute paths under Path the host deletes when
	// the session ends.
	CredentialFiles []string
}

// ConversationLocator is implemented by a provider whose conversations a
// host can retain and a successor can resume natively.
type ConversationLocator interface {
	// ConversationState locates the conversation conversationID of a
	// session spawned with spec. ok is false when the provider cannot
	// locate it.
	ConversationState(spec Spec, conversationID string) (ConversationState, bool)
}

// ConversationResolver is implemented by a handle whose conversation id is
// learned only after the harness starts: an interactive TUI creates its
// thread on the first turn. ResolveConversation reports the id and where
// the conversation lives once known; ok is false until then. Safe to call
// repeatedly and concurrently with the session.
type ConversationResolver interface {
	ResolveConversation() (conversationID string, state ConversationState, ok bool)
}

// HarnessProcess is implemented by a handle that knows its harness
// process id without Spec.OnProcessSpawned: an interactive PTY session.
// The id (with its OS start time) is the evidence a host later uses to
// prove an unended session's harness dead. Zero when unknown.
type HarnessProcess interface {
	HarnessPID() int
}
