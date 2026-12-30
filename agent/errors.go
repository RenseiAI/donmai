package agent

import "errors"

// Sentinel errors returned by Provider and Handle implementations.
//
// Callers wrap these with fmt.Errorf("context: %w", err) and check
// with errors.Is. Per F.1.1 §2 these are the contract-level errors;
// provider-specific errors live in the provider subpackage.
var (
	// ErrUnsupported is returned when a provider is asked to perform a
	// capability it does not advertise (e.g. Handle.Inject on a
	// provider with SupportsMessageInjection=false, or Provider.Resume
	// on a provider with SupportsSessionResume=false).
	ErrUnsupported = errors.New("agent: capability not supported by provider")

	// ErrInstructionUnsupported is returned before spawn when a required
	// instruction translates to "unsupported" on the selected harness.
	ErrInstructionUnsupported = errors.New("agent: required instruction unsupported by harness")

	// ErrNoTurnRunning is returned by Handle.Inject when the handle has no
	// running turn to take the message (the session is idle, has ended, or
	// its turn has been answered) and the message was never sent to the
	// agent: nothing was delivered, so it may be delivered another way. On
	// a harness whose handle ends with its turn, waking an idle session is
	// a Provider.Resume, which a caller does only where the session's
	// policy allows a wake; a caller that cannot wake it reports the
	// message as not delivered and never drops it silently.
	ErrNoTurnRunning = errors.New("agent: no running turn took the message")

	// ErrDeliveryUnknown is returned by Handle.Inject when the message was
	// sent to the agent but the agent did not confirm it inside the running
	// turn: the turn ended first, or the wait for the confirmation ended.
	// The agent may have run it, inside the turn or as a turn of its own.
	// The outcome is final: never deliver the message again automatically
	// (no wake, no retry with the same text); report it to its sender as
	// delivery unknown.
	//
	// Provider.Resume returns it for a Spec.UserTurn that was sent and got no
	// answer. There the caller may send the turn once more, if the text then
	// says that it may be a repeat.
	ErrDeliveryUnknown = errors.New("agent: the message was sent but its delivery is unknown; the agent may have run it")

	// ErrNoProvider is returned when the runner cannot resolve a
	// Provider for a requested ProviderName (e.g. an org's profile
	// names a provider not registered with the running binary).
	ErrNoProvider = errors.New("agent: no provider registered for name")

	// ErrSessionNotFound is returned by Provider.Resume when the
	// requested session id is unknown or has already terminated.
	ErrSessionNotFound = errors.New("agent: session id not found")

	// ErrSpawnFailed is returned by Provider.Spawn when the provider
	// could not start the session (CLI missing, app-server
	// unreachable, etc.). Wrap with fmt.Errorf for context.
	ErrSpawnFailed = errors.New("agent: spawn failed")

	// ErrProviderUnavailable is returned by provider constructors
	// (provider.New) when the provider's runtime dependency is missing
	// or not reachable (e.g. `claude` binary not on PATH, codex
	// app-server failed to start). It is a probe-time error distinct
	// from ErrSpawnFailed which is per-session.
	ErrProviderUnavailable = errors.New("agent: provider runtime unavailable")

	// ErrProbeUnfinished marks a native CLI check (version or host login)
	// that reached no verdict: it did not answer within its time limit, or
	// its process could not be confirmed stopped. It travels with
	// ErrProviderUnavailable and means "unknown", never "not installed" or
	// "not signed in".
	ErrProbeUnfinished = errors.New("agent: native check did not finish")

	// ErrInvalidScope is returned by ValidateScope when a ProviderScope
	// violates the base-contract scope rules (002-provider-base-contract.md
	// §"Scope resolution"): an unknown level, or a non-global level with an
	// empty selector (rule 4 — declare what the scope applies to, or use
	// level "global").
	ErrInvalidScope = errors.New("agent: invalid provider scope")

	// ErrNotAuthenticated is returned when a provider's first-turn
	// failure classifies as a logged-out host (e.g. a subscriber
	// login that lapsed). Providers whose hosts expose no
	// login-status probe wrap this alongside ErrSpawnFailed so
	// callers can match the auth cause without parsing prose.
	ErrNotAuthenticated = errors.New("agent: provider host is not authenticated")

	// ErrModelNotEntitled is returned when a provider's first-turn
	// failure classifies as a model the account may not use (e.g.
	// the host reports the model id does not exist or the account
	// lacks access). Wrapped alongside ErrSpawnFailed like
	// ErrNotAuthenticated.
	ErrModelNotEntitled = errors.New("agent: model not entitled for this account")

	// ErrWorkspaceTrustNotRecorded classifies a spawn failure where the
	// provider could not record that a headless or unattended session may
	// work in its directory. The session is not started, because nobody
	// could answer the CLI's trust question. It is retryable: the usual cause is a
	// lock that other starting sessions keep busy. Wrapped alongside
	// ErrSpawnFailed.
	ErrWorkspaceTrustNotRecorded = errors.New("agent: workspace trust not recorded")

	// ErrPolicyExtensionSlowStart classifies a spawn failure where a
	// healthy policy extension started too slowly to complete its
	// handshake within the attempt deadline. It is retryable: the
	// extension is not known-broken, only slow. Wrapped alongside
	// ErrSpawnFailed so callers can tell it apart from a broken
	// extension without parsing prose.
	ErrPolicyExtensionSlowStart = errors.New("agent: policy extension slow start")

	// ErrPolicyExtensionBroken classifies a spawn failure where the
	// policy extension is known-bad: it exited, rejected the
	// handshake, or spoke malformed protocol data. It is
	// non-retryable. Wrapped alongside ErrSpawnFailed so callers can
	// tell it apart from a slow start without parsing prose.
	ErrPolicyExtensionBroken = errors.New("agent: policy extension broken")
)
