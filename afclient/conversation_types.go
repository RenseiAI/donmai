package afclient

import "time"

// ConversationDiagnoseOptions carries optional query parameters for
// GET /api/daemon/sessions/<id>/conversation/diagnose.
type ConversationDiagnoseOptions struct {
	Interactive        bool `json:"interactive,omitempty"`
	EndpointBound      bool `json:"endpointBound,omitempty"`
	PlatformGateway    bool `json:"platformGateway,omitempty"`
	RequireSameAccount bool

	OrganizationID string
	Mode           string
	Harness        string
	ConversationID string
	Cwd            string
	Branch         string
}

// ConversationReason is one structured precondition outcome reported by
// conversation resume preflight or diagnostics.
type ConversationReason struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ConversationDiagnosticDiscovery reports how the daemon located (or failed
// to locate) a predecessor session's conversation state.
type ConversationDiagnosticDiscovery struct {
	Status           string `json:"status"`
	Source           string `json:"source,omitempty"`
	Harness          string `json:"harness,omitempty"`
	ConversationID   string `json:"conversationId,omitempty"`
	CandidatePath    string `json:"candidatePath,omitempty"`
	CandidateBinding string `json:"candidateBinding,omitempty"`
	Matches          int    `json:"matches,omitempty"`
	SubagentMatches  int    `json:"subagentMatches,omitempty"`
	Reason           string `json:"reason,omitempty"`
	Message          string `json:"message,omitempty"`
}

// ConversationDiagnosticIdentity reports a secret-free credential identity
// outcome for either the predecessor's historical account proof or the
// host's current credential.
type ConversationDiagnosticIdentity struct {
	Status            string `json:"status"`
	Source            string `json:"source,omitempty"`
	Kind              string `json:"kind,omitempty"`
	Fingerprint       string `json:"fingerprint,omitempty"`
	MatchesHistorical *bool  `json:"matchesHistorical,omitempty"`
	Reason            string `json:"reason,omitempty"`
	Message           string `json:"message,omitempty"`
}

// ConversationDiagnosticLiveness reports the predecessor's process/shim
// liveness proof.
type ConversationDiagnosticLiveness struct {
	Status       string     `json:"status"`
	Evidence     string     `json:"evidence"`
	ProvablyDead bool       `json:"provablyDead"`
	EndedAt      *time.Time `json:"endedAt,omitempty"`
	ResumedBy    string     `json:"resumedBy,omitempty"`
	Reason       string     `json:"reason,omitempty"`
	Message      string     `json:"message,omitempty"`
}

// ConversationDiagnosticRetention reports the durable store record and
// retention status.
type ConversationDiagnosticRetention struct {
	RecordStatus    string     `json:"recordStatus"`
	Retained        bool       `json:"retained"`
	Readable        bool       `json:"readable"`
	RetainedFiles   int        `json:"retainedFiles,omitempty"`
	OriginalEndedAt *time.Time `json:"originalEndedAt,omitempty"`
	RetainUntil     *time.Time `json:"retainUntil,omitempty"`
	Expired         bool       `json:"expired"`
	Reason          string     `json:"reason,omitempty"`
	Message         string     `json:"message,omitempty"`
}

// ConversationDiagnosticWorkspace reports what is observed about the
// original workspace and branch.
type ConversationDiagnosticWorkspace struct {
	Status         string `json:"status"`
	OriginalCwd    string `json:"originalCwd,omitempty"`
	WorktreeExists bool   `json:"worktreeExists"`
	Branch         string `json:"branch,omitempty"`
	Repository     string `json:"repository,omitempty"`
	Message        string `json:"message,omitempty"`
}

// ConversationDiagnoseResponse is the response from
// GET /api/daemon/sessions/<id>/conversation/diagnose.
type ConversationDiagnoseResponse struct {
	LaunchAssumption   string                          `json:"launchAssumption,omitempty"`
	SessionID          string                          `json:"sessionId"`
	OrganizationID     string                          `json:"organizationId,omitempty"`
	Mode               string                          `json:"mode,omitempty"`
	EligibleNative     bool                            `json:"eligibleNative"`
	Reasons            []ConversationReason            `json:"reasons,omitempty"`
	Discovery          ConversationDiagnosticDiscovery `json:"discovery"`
	HistoricalIdentity ConversationDiagnosticIdentity  `json:"historicalIdentity"`
	CurrentIdentity    ConversationDiagnosticIdentity  `json:"currentIdentity"`
	Liveness           ConversationDiagnosticLiveness  `json:"liveness"`
	Retention          ConversationDiagnosticRetention `json:"retention"`
	Workspace          ConversationDiagnosticWorkspace `json:"workspace"`
}
