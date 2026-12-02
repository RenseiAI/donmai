package antigravity

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/provider/acp"
)

// ProviderName is this adapter's provider identifier.
const ProviderName agent.ProviderName = "antigravity"

// Defaults for Options. Each is a visible Options field.
const (
	DefaultStartTimeout = 60 * time.Second
	DefaultStopGrace    = 5 * time.Second
	DefaultTurnTimeout  = 24 * time.Hour
)

// ownKeyMethod is the sign-in method id the program documents for a key it
// reads from its own environment. It is the only method id this adapter
// ever passes to authenticate.
const ownKeyMethod = "gemini-api-key"

// impersonatedClients are names of other editors and clients. The client
// identity sent at initialize is the embedding binary's own; these are
// refused so no configuration can make the adapter present itself as one
// of them (or as the program itself).
var impersonatedClients = []string{
	"zed", "jetbrains", "jetbrains air", "intellij", "intellij idea",
	"android studio", "android performance analyzer", "xcode",
	"vscode", "visual studio code", "cursor", "windsurf",
	"antigravity", "agy", "antigravity acp server", "gemini", "gemini cli", "gemini-cli",
}

// Options configure a Provider.
type Options struct {
	// ClientInfo is the identity sent at initialize. It is the embedding
	// binary's own name, title and version. Name and Version are required.
	ClientInfo acp.Implementation

	// BinaryPath is the host-configured absolute path to the installed
	// program. Empty means "agy" on PATH. It is resolved once, here.
	BinaryPath string

	// StartTimeout bounds starting the program, initialize and session
	// creation. Zero means DefaultStartTimeout.
	StartTimeout time.Duration

	// TurnTimeout bounds one turn. When it passes the turn is cancelled and
	// the session ends with ErrorSubtype "turn_timeout". Zero means
	// DefaultTurnTimeout.
	TurnTimeout time.Duration

	// StopGrace bounds how long the program may take to exit after its
	// input closes before it is killed. Zero means DefaultStopGrace.
	StopGrace time.Duration

	// UsageTimeout bounds one usage read (ReadUsage, CheckLogin). Zero
	// means DefaultUsageTimeout.
	UsageTimeout time.Duration

	// Logger receives method names, timings, stop reasons and permission
	// decisions. Nil means slog.Default().
	Logger *slog.Logger

	fsys fileSystem
	// beforePermission is a test seam run at the start of every permission
	// answer.
	beforePermission func()
	// now is a test seam for the clock a usage read is taken at; nil means
	// time.Now.
	now func() time.Time
	// inherited is a test seam for the inherited process environment; nil
	// means os.Environ. It lets tests give the program a home directory
	// without setting one in the session environment, which is refused.
	inherited func() []string
}

// Provider launches the user's installed program over the Agent Client
// Protocol, one program process per session.
type Provider struct {
	program      program
	clientInfo   acp.Implementation
	startTimeout time.Duration
	turnTimeout  time.Duration
	stopGrace    time.Duration
	usageTimeout time.Duration
	logger       *slog.Logger
	fsys         fileSystem

	beforePermission func()
	inherited        func() []string
	now              func() time.Time
}

// New resolves the installed program and validates the client identity. It
// does not run the program.
func New(opts Options) (*Provider, error) {
	if err := validateClientInfo(opts.ClientInfo); err != nil {
		return nil, err
	}
	fsys := opts.fsys
	if fsys == nil {
		fsys = osFileSystem{}
	}
	program, err := resolveProgram(fsys, opts.BinaryPath)
	if err != nil {
		return nil, err
	}
	p := &Provider{
		program:      program,
		clientInfo:   opts.ClientInfo,
		startTimeout: opts.StartTimeout,
		turnTimeout:  opts.TurnTimeout,
		stopGrace:    opts.StopGrace,
		usageTimeout: opts.UsageTimeout,
		logger:       opts.Logger,
		fsys:         fsys,

		beforePermission: opts.beforePermission,
		inherited:        opts.inherited,
		now:              opts.now,
	}
	if p.startTimeout <= 0 {
		p.startTimeout = DefaultStartTimeout
	}
	if p.turnTimeout <= 0 {
		p.turnTimeout = DefaultTurnTimeout
	}
	if p.stopGrace <= 0 {
		p.stopGrace = DefaultStopGrace
	}
	if p.now == nil {
		p.now = time.Now
	}
	if p.usageTimeout <= 0 {
		p.usageTimeout = DefaultUsageTimeout
	}
	if p.logger == nil {
		p.logger = slog.Default()
	}
	p.logger = p.logger.With("harness", string(agent.HarnessAntigravity))
	return p, nil
}

func validateClientInfo(ci acp.Implementation) error {
	if strings.TrimSpace(ci.Name) == "" || strings.TrimSpace(ci.Version) == "" {
		return errors.New("antigravity: Options.ClientInfo needs the embedding binary's name and version")
	}
	for _, field := range []string{ci.Name, ci.Title} {
		norm := strings.ToLower(strings.TrimSpace(field))
		for _, other := range impersonatedClients {
			if norm == other {
				return fmt.Errorf("antigravity: client identity %q names another product; send the embedding binary's own name", field)
			}
		}
	}
	return nil
}

// Program returns where the program was found and the file it resolves to.
func (p *Provider) Program() (path, resolved string) { return p.program.path, p.program.resolved }

// Name returns ProviderName.
func (*Provider) Name() agent.ProviderName { return ProviderName }

// Capabilities declares only what this adapter implements.
func (*Provider) Capabilities() agent.Capabilities {
	return agent.Capabilities{
		SupportsMessageInjection: false,
		SupportsSessionResume:    false,
		SupportsToolPlugins:      false,
		EmitsSubagentEvents:      false,
		SupportsReasoningEffort:  false,
		ToolPermissionFormat:     "claude",
		AcceptsAllowedToolsList:  false,
		AcceptsMcpServerSpec:     false,
		HumanLabel:               "Antigravity",
	}
}

// Spawn starts the program for one Headless session, completes initialize
// and session creation, and sends spec.Prompt as the first turn. A program
// that reports no usable sign-in fails Spawn with a *ConditionError of kind
// ConditionSignInRequired wrapping agent.ErrNotAuthenticated.
func (p *Provider) Spawn(ctx context.Context, spec agent.Spec) (agent.Handle, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", agent.ErrSpawnFailed, err)
	}
	if spec.Interactive != nil {
		return nil, fmt.Errorf("%w: antigravity: interactive sessions run over the protocol, not a terminal; not implemented yet: %w",
			agent.ErrSpawnFailed, agent.ErrUnsupported)
	}
	prepared, err := agent.PrepareHarness(spec, p.Manifest())
	if err != nil {
		return nil, fmt.Errorf("%w: %w", agent.ErrSpawnFailed, err)
	}
	if strings.TrimSpace(prepared.Prompt) == "" {
		return nil, fmt.Errorf("%w: antigravity: the session has no prompt", agent.ErrSpawnFailed)
	}
	return p.start(ctx, prepared)
}

// Resume is not implemented yet.
func (*Provider) Resume(context.Context, string, agent.Spec) (agent.Handle, error) {
	return nil, fmt.Errorf("antigravity: Resume: %w", agent.ErrUnsupported)
}

// Shutdown is a no-op: every session owns its own program process.
func (*Provider) Shutdown(context.Context) error { return nil }

// Complete refuses every single-completion request. The program runs agent
// sessions only; implementing agent.OneShotProvider this way keeps the
// generic one-shot lane from turning a session into a completion backend.
func (*Provider) Complete(context.Context, agent.OneShotRequest) (agent.OneShotResult, error) {
	return agent.OneShotResult{}, fmt.Errorf("antigravity: single completions are not offered; the program runs agent sessions only: %w", agent.ErrUnsupported)
}

var _ agent.OneShotProvider = (*Provider)(nil)
