package claude

import (
	"context"
	"fmt"
	"os/exec"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/harness/clijsonl"
)

// DefaultBinary is the executable name probed on $PATH at construction.
// Override via Options.Binary for tests or non-standard installs.
const DefaultBinary = "claude"

// Options configure a Provider. The zero value is valid and probes the
// system $PATH for the `claude` binary.
type Options struct {
	// Binary names the claude CLI executable to invoke. When empty,
	// DefaultBinary is used. Tests inject a fake-CLI script path here
	// to drive deterministic JSONL fixtures.
	Binary string

	// LookPath overrides the binary-resolution function. Defaults to
	// exec.LookPath. Tests inject a fake to assert probe behavior
	// without touching the host's PATH.
	LookPath func(name string) (string, error)
}

// Provider is the v0.5.0 agent.Provider implementation that shells out
// to the Claude Code CLI.
//
// Constructed via New, which probes for the `claude` binary on PATH
// and returns agent.ErrProviderUnavailable if missing. Once
// constructed, the Provider is safe for concurrent use; each Spawn
// returns an independent Handle backed by its own subprocess.
type Provider struct {
	binary string
	// skillTempDir is where per-session skill plugin directories are
	// created; "" is the OS temporary directory. A test seam.
	skillTempDir string
}

// New constructs a Provider after probing for the `claude` binary on
// $PATH (or at the configured Options.Binary path).
//
// Returns a non-nil error wrapping agent.ErrProviderUnavailable when
// the binary is not on PATH; the runner is expected to short-circuit
// and surface the failure before any worktree provisioning runs.
//
// Per F.1.1 §3.1: fail-fast at construction is the contract.
func New(opts Options) (*Provider, error) {
	binary := opts.Binary
	if binary == "" {
		binary = DefaultBinary
	}
	lookup := opts.LookPath
	if lookup == nil {
		lookup = exec.LookPath
	}

	resolved, err := lookup(binary)
	if err != nil {
		return nil, fmt.Errorf(
			"%w: claude CLI %q not on PATH (install: https://docs.claude.com/en/docs/agents/claude-code/cli or `npm i -g @anthropic-ai/claude-code`): %v",
			agent.ErrProviderUnavailable, binary, err,
		)
	}

	return &Provider{binary: resolved}, nil
}

// Name returns ProviderClaude. Stable for the lifetime of the Provider.
func (*Provider) Name() agent.ProviderName { return agent.ProviderClaude }

// Capabilities returns the v0.5.0 capability matrix.
//
// Per F.1.1 §3.1 and the F.2.3-cap-flip coordinator decision:
//
//   - SupportsMessageInjection=true. Implemented by spawning a fresh
//     `claude --resume <session-id> -p <text>` subprocess between turns
//     and forwarding its JSONL stream to the parent Handle's events
//     channel. This is between-turn injection — same semantic level as
//     the legacy TS Agent SDK and the future Go-native option C upgrade
//     (which replaces the subprocess shell-out with the
//     Anthropic Go SDK + a Go-native agent loop for true mid-turn
//     injection without subprocess overhead).
//   - SupportsSessionResume=true. The harness owns its resume token: a
//     fresh Spawn mints a session id and passes it as `--session-id`, so
//     the token is known before the first turn; Provider.Resume
//     continues that conversation via `--resume <session-id>`.
//
// All other flags follow the legacy claude-provider.ts capability
// table verbatim, except SupportsCodeIntelligenceEnforcement which is
// gated on the canUseTool callback the CLI does not yet expose.
func (*Provider) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		SupportsMessageInjection:            true, // between-turn injection via --resume
		SupportsSessionResume:               true, // owned --session-id at launch, --resume to continue
		SupportsToolPlugins:                 true,
		NeedsBaseInstructions:               false,
		NeedsPermissionConfig:               false,
		SupportsCodeIntelligenceEnforcement: false, // v0.5.0; flips in F.5 wrapper
		EmitsSubagentEvents:                 true,
		SupportsReasoningEffort:             true,
		SupportsServiceSpeed:                true, // "fastMode": true on --settings (speed.go)
		SupportsTranscriptRead:              true, // interactiveHandle.ReadTranscript normalizes session JSONL at stop
		ToolPermissionFormat:                "claude",
		// Tool-use surface (002 v2): both wired through the CLI.
		// Spec.AllowedTools → --allowedTools; Spec.MCPServers →
		// --mcp-config <tmpfile>. See cli_args.go and mcp.go.
		AcceptsAllowedToolsList: true,
		AcceptsMcpServerSpec:    true,
		HumanLabel:              "Claude",
	}
}

// Spawn starts a new Claude session.
//
// Steps (per F.1.1 §3.1):
//
//  1. Write Spec.MCPServers to a per-session JSON tmpfile.
//  2. Translate Spec into CLI args via buildArgs.
//  3. exec.CommandContext the resolved claude binary with stream-json
//     output. Stdin receives the prompt; stdout is parsed as JSONL.
//  4. Return a Handle whose Events channel emits agent.Event values
//     mapped from each JSONL line.
//
// On any pre-spawn failure (tmpfile write, exec start) the provider
// returns an error wrapping agent.ErrSpawnFailed and cleans up any
// half-allocated resources.
func (p *Provider) Spawn(ctx context.Context, spec agent.Spec) (agent.Handle, error) {
	var err error
	spec, err = agent.PrepareHarness(spec, p.Manifest())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", agent.ErrSpawnFailed, err)
	}
	// A speed this harness cannot select is refused before anything
	// starts, never run at the standard speed (speed.go).
	if _, err := resolveFastMode(spec); err != nil {
		return nil, fmt.Errorf("%w: %w", agent.ErrSpawnFailed, err)
	}
	// Project the resolved model-endpoint binding (when set) onto the spec
	// BEFORE the interactive/headless split below, so both spawn modes see
	// the identical routing knobs: serving-host env vars (direct/bedrock/
	// vertex per endpoint.go), binding credentials, and Endpoint.Model
	// overriding Spec.Model. This used to run only inside the headless
	// spawn() path (see below) — AFTER the interactive branch had already
	// forked off with the raw, unprojected spec — so a resolved endpoint
	// binding was silently dropped on the interactive PTY floor. Interactive
	// endpoint projection, sibling of the model-projection fix (#323): #323
	// taught the interactive REPL to read Spec.Model, but the endpoint's own
	// model override (and every other binding-derived knob) never reached it
	// because applyEndpoint itself never ran ahead of spawnInteractive.
	spec, err = applyEndpoint(spec)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", agent.ErrSpawnFailed, err)
	}
	if spec.Env, err = withProviderHTTPHeaders(spec.Env); err != nil {
		return nil, fmt.Errorf("%w: %w", agent.ErrSpawnFailed, err)
	}
	// Reasoning effort is fixed through the environment only for stamped
	// headless sessions (effort.go): the configured level, or the model's
	// own default when none is configured — never a level saved in the
	// operator's settings. Interactive sessions keep the operator's own
	// effort control (the --effort flag when a level is known, plus the
	// in-session effort command and saved preferences), and unstamped
	// standalone sessions inherit the environment untouched.
	if forceEffortEnv(spec) {
		spec.Env = withEffortEnv(spec.Env, spec.Effort)
	}
	spec.Env = withAutoMemoryDisabledEnv(spec.Env)
	// A host-login session (host-session/local) must authenticate with the
	// host's own CLI login: strip every model-provider key and billing
	// redirect from the spec layer here, and from the composed child env in
	// spawn (auth_mode.go).
	spec, unsetEnv := applyAuthMode(spec)
	// Interactive spawn mode (W4): capability-gated on the live manifest, not
	// a static branch — a future edit that flips SupportsInteractivePTY back
	// to false makes this a silent no-op fallthrough to the headless path
	// rather than a crash. See interactive.go.
	if spec.Interactive != nil && p.Manifest().Caps.SupportsInteractivePTY {
		return p.spawnInteractive(ctx, spec)
	}
	// Own the resume token at launch: mint the session id here so it is
	// known before the first turn (no InitEvent wait, no transcript read)
	// and pass it as `--session-id` on the fresh spawn. The CLI echoes it
	// on the init line, which the handle captures as confirmation.
	ownedSessionID, err := generateOwnedSessionID()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", agent.ErrSpawnFailed, err)
	}
	return p.spawn(ctx, spec, "", ownedSessionID, unsetEnv)
}

// spawn is the internal Provider.Spawn/Resume implementation. It writes
// the MCP config tmpfile, builds the CLI args, and starts the subprocess
// via the shared clijsonl driver, returning a fully-wired Handle.
//
// The endpoint-binding projection (applyEndpoint) already ran in Spawn,
// before the interactive/headless split — spec arrives here with it applied.
//
// On any failure prior to the subprocess being started, the driver
// cleans up the MCP tmpfile and returns an error wrapping
// agent.ErrSpawnFailed.
func (p *Provider) spawn(ctx context.Context, spec agent.Spec, resumeSessionID, ownedSessionID string, unsetEnv []string) (agent.Handle, error) {
	// Materialize the session's native skills on EVERY spawn, fresh and
	// resumed alike, into a new plugin directory, verified against the
	// plan before the child starts (skills.go).
	skills, err := skillMaterializer{tempDir: p.skillTempDir}.MaterializeSkills(spec)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", agent.ErrSpawnFailed, err)
	}
	releaseSkills := func() {
		if skills.Cleanup != nil {
			_ = skills.Cleanup()
		}
	}
	mcpPath, err := clijsonl.WriteMCPConfigWithEnv(spec.MCPServers, spec.Env)
	if err != nil {
		releaseSkills()
		return nil, fmt.Errorf("%w: %v", agent.ErrSpawnFailed, err)
	}

	argv, stdinPrompt := buildArgsWithSkills(spec, mcpPath, resumeSessionID, ownedSessionID, skills.Args)
	// Between-turn Inject re-enters the session cwd, where a repo-local
	// settings file could redirect the follow-up turn's bearer: hand the
	// driver the same routing pin this spawn carries so every --resume
	// resolves on the pinned layer. Host-login sessions pin nothing and
	// keep the resume argv byte-identical.
	//
	// The owned id rides into the handle ahead of the CLI's own init line
	// (see SpawnBinaryWithOwnedSessionID): SessionID() is the resume token
	// from the moment Spawn/Resume returns, not from the first event.
	//
	// The skill plugin directory rides every Inject --resume too (the
	// driver admits exactly that pair beside the pin), and is removed when
	// the handle stops. Everything else the session started with rides it
	// as well (followUpArgs).
	resumeExtra := followUpArgs(spec, skills.Args, mcpPath)
	// Fast mode falls back to the standard speed without failing the turn
	// (speed.go): the requested speed is seeded into the handle before its
	// reader starts, so each result line is preceded by an echo of the speed
	// the API served and a fallback is visible.
	handle, err := clijsonl.SpawnBinaryWithRequestedSpeed(ctx, p.binary, argv, stdinPrompt, mcpPath, resumeExtra, spec.Cwd, spec.Env, spec.OnProcessSpawned, ownedSessionIDForHandle(resumeSessionID, ownedSessionID), requestedClaudeSpeed(spec), unsetEnv...)
	if err != nil {
		releaseSkills()
		return nil, err
	}
	handle.AddCleanup(skills.Cleanup)
	return handle, nil
}

// ownedSessionIDForHandle resolves the resume token the handle owns from
// spawn time: the resumed id on the restore path, the minted id on a fresh
// launch. Empty only for callers that own no token (never in production;
// Spawn always mints, Resume always names one).
func ownedSessionIDForHandle(resumeSessionID, ownedSessionID string) string {
	if resumeSessionID != "" {
		return resumeSessionID
	}
	return ownedSessionID
}

// Resume continues the conversation owned by sessionID via
// `claude --resume <session-id>`. An empty id is not a fresh spawn — it
// is a caller bug — and fails with agent.ErrSessionNotFound so the
// restore state machine (agent.DecideRestore) can tell "no token" from
// "token gone": only the latter admits fresh_primed without an explicit
// flag.
//
// Resume validates synchronously only this far: the CLI accepts --resume
// optimistically and a conversation that vanished since reports "No
// conversation found" on the handle's event stream, not here. That turn's
// error feeds the NEXT restore decision; see agent/restore.go.
func (p *Provider) Resume(ctx context.Context, sessionID string, spec agent.Spec) (agent.Handle, error) {
	if sessionID == "" {
		return nil, fmt.Errorf("provider/claude: Resume: %w: empty session id is not a fresh spawn", agent.ErrSessionNotFound)
	}
	var err error
	spec, err = agent.PrepareHarness(spec, p.Manifest())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", agent.ErrSpawnFailed, err)
	}
	// A speed this harness cannot select is refused before anything
	// starts, never run at the standard speed (speed.go).
	if _, err := resolveFastMode(spec); err != nil {
		return nil, fmt.Errorf("%w: %w", agent.ErrSpawnFailed, err)
	}
	spec, err = applyEndpoint(spec)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", agent.ErrSpawnFailed, err)
	}
	if spec.Env, err = withProviderHTTPHeaders(spec.Env); err != nil {
		return nil, fmt.Errorf("%w: %w", agent.ErrSpawnFailed, err)
	}
	if forceEffortEnv(spec) {
		spec.Env = withEffortEnv(spec.Env, spec.Effort)
	}
	spec.Env = withAutoMemoryDisabledEnv(spec.Env)
	spec, unsetEnv := applyAuthMode(spec)
	if spec.NativeResume != nil {
		if err := stageNativeResume(spec, sessionID); err != nil {
			return nil, fmt.Errorf("%w: claude native resume: %w", agent.ErrSpawnFailed, err)
		}
		if spec.Interactive != nil && p.Manifest().Caps.SupportsInteractivePTY {
			return p.spawnInteractive(ctx, spec)
		}
	}
	return p.spawn(ctx, spec, sessionID, "", unsetEnv)
}

// Shutdown is a no-op for the CLI shell-out provider. Each session is
// backed by its own subprocess that terminates with the Handle, so
// the provider holds no long-lived resources to release.
func (*Provider) Shutdown(_ context.Context) error { return nil }

// KeptLiveMCPGatewayBearer reports that both Claude lanes re-read the gateway
// bearer from MCP_GATEWAY_TOKEN_FILE through a headersHelper whenever the
// file is set (see clijsonl.WriteMCPConfigWithEnv).
func (p *Provider) KeptLiveMCPGatewayBearer(tokenFile string) bool { return tokenFile != "" }
