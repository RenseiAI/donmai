package afcli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	afcreds "github.com/RenseiAI/donmai/afcli/credentials"
	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/daemon"
	"github.com/RenseiAI/donmai/internal/statepath"
	providerantigravity "github.com/RenseiAI/donmai/provider/harness/antigravity"
	providerclaude "github.com/RenseiAI/donmai/provider/harness/claude"
	providercodex "github.com/RenseiAI/donmai/provider/harness/codex"
	providermuse "github.com/RenseiAI/donmai/provider/harness/muse"
	"github.com/RenseiAI/donmai/runner"
	"github.com/RenseiAI/donmai/runtime/mcpheaders"
	"github.com/RenseiAI/donmai/runtime/statehome"
	"github.com/RenseiAI/donmai/runtime/workarea"
	"github.com/RenseiAI/donmai/runtime/worktree"
	"github.com/RenseiAI/donmai/tempown"
)

// applyDaemonControlAuth arms the host control-API gate on opts. The host
// control API requires a bearer token on mutating routes: mint it into the
// operator's state dir (0600) and hand it to both the server gate and the
// CLI resolver so they agree. The token does not travel in a spawned
// session's environment (runner-only env, stripped from every worker
// environment); a same-user, unsandboxed session can still read the file.
//
// The gate is always required here, so it fails closed: when the token
// cannot be minted or read (or its path does not resolve), the daemon still
// starts, but every mutating control route refuses with 503 until a restart
// finds a readable token. Read-only routes and the rest of the daemon keep
// working. The failure is logged loudly on errOut and through slog.
//
// It also states the token file on opts (Options.ControlTokenPath) beside
// the minted token: the spawner strips the path-override variable from
// every worker, so accept-time details carry the path to the worker's seat
// confinement explicitly instead (statedControlTokenPath).
func applyDaemonControlAuth(opts *daemon.Options, tokenPath string, errOut io.Writer) {
	opts.RequireControlToken = true
	token, err := afclient.EnsureControlToken(tokenPath)
	token = strings.TrimSpace(token)
	if err == nil && token == "" {
		err = fmt.Errorf("control token path unresolved (%s must be an absolute path)", afclient.ControlTokenFileEnv)
	}
	if err != nil {
		_, _ = fmt.Fprintf(errOut,
			"[daemon] ERROR control token unavailable: %v — mutating control routes are DISABLED (fail closed) "+
				"until the daemon restarts with a readable control token; read-only routes stay up\n", err)
		slog.Error("control token unavailable; mutating control routes disabled (fail closed)", "err", err)
		token = ""
	}
	opts.ControlToken = token
	opts.ControlTokenPath = statedControlTokenPath(tokenPath)
}

// statedControlTokenPath names the token file the daemon states to its
// seats: the file the kernel resolves the path to, symbolic links and ".."
// walked in order, never a lexical clean. With a symbolic link before a
// "..", the lexical spelling names a different file than the one the token
// was minted into and read from, and a seat denied that spelling could read
// the live token. A path that does not resolve (nothing minted there) is
// stated as given, so the seat still denies it.
func statedControlTokenPath(path string) string {
	if path == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}

func protectedRuntimeMCPHelperCommand(tokenFilePath string) (string, error) {
	executable, err := mcpheaders.ResolveExecutablePath()
	if err != nil {
		return "", err
	}
	return mcpheaders.BuildHelperCommand(executable, tokenFilePath)
}

// logRotateCheckInterval is how often a long-lived `host run` process
// re-checks the launchd-managed log files for rotation.
const logRotateCheckInterval = 6 * time.Hour

type terminalRuntimeCredentialSource interface {
	RuntimeCredentials() (workerID, runtimeToken string)
}

// terminalReceiverAuthorization resolves the daemon's current ephemeral runtime
// token for each outbox send. The token is returned only as an HTTP header value
// and is never written into the receiver registry or immutable status body.
func terminalReceiverAuthorization(source terminalRuntimeCredentialSource) workarea.ReceiverAuthorizationResolver {
	return func(ctx context.Context, _ string) (string, error) {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		workerID, token := source.RuntimeCredentials()
		if strings.TrimSpace(workerID) == "" && strings.TrimSpace(token) == "" {
			return "", errors.New("daemon runtime credentials are not available yet")
		}
		if strings.TrimSpace(token) == "" {
			return "", nil
		}
		return "Bearer " + token, nil
	}
}

// terminalReplayLoops is the daemon side of the exactly-one-record
// contract: the lease loop drains lease-bound terminal records and the
// standalone loop drains leaseless ones, through one sender that resolves
// each record's own receiver key per attempt. Extracted so the wiring test
// pins that both loops run (a dropped loop strands every terminal of its
// kind with no error anywhere). The caller can register the remaining
// daemon workers on the returned group and join them all after cancellation.
func startTerminalReplayLoops(ctx context.Context, leaseManager *worktree.Manager, auth workarea.ReceiverAuthorizationResolver) *sync.WaitGroup {
	wg := new(sync.WaitGroup)
	leaseSender := leaseManager.TerminalStatusHTTPSender(
		&http.Client{Timeout: workarea.DefaultTerminalResultReplayTimeout},
		auth,
	)
	wg.Go(func() {
		leaseManager.RunTerminalResultReplayer(ctx, workarea.TerminalResultReplayOptions{
			OnError: func(err error) { slog.Warn("terminal status replay failed", "err", err) },
		}, leaseSender)
	})
	// The standalone loop drains the records that have no terminal
	// workarea lease: every terminal status a shim-owned seat
	// persisted before its first send, plus the
	// worker_exited_without_result fallback. Same sender — each
	// record resolves its own receiver key per attempt.
	wg.Go(func() {
		leaseManager.RunStandaloneOutboxReplayer(ctx, workarea.TerminalResultReplayOptions{
			OnError: func(err error) { slog.Warn("standalone terminal status replay failed", "err", err) },
		}, leaseSender)
	})
	return wg
}

// forwardArchiveRootToRegistry adapts the manager's provider-neutral
// archive spec to the daemon registry's commit call. Every field is
// forwarded, including Quiesced: the caller-side no-writer evidence the
// manager assembled from the live session flag and the durable lease
// snapshot (see Manager.leaseWriterQuiesced) reaches the committed
// manifest as CaptureQuiesced, so operators can distinguish a quiesced
// capture from one whose caller could not prove the ordinary writers
// gone. Dropping Quiesced here would silently relabel quiesced
// captures as unquiesced — strictly worse labeling, never a refusal —
// and is pinned by TestForwardArchiveRootToRegistryCarriesQuiescence.
func forwardArchiveRootToRegistry(archiveRegistry *daemon.WorkareaArchiveRegistry) worktree.ArchiveRootFunc {
	return func(ctx context.Context, spec worktree.ArchiveRootSpec) (*workarea.TerminalArchiveReference, error) {
		return archiveRegistry.CommitArchiveRoot(ctx, daemon.WorkareaRootArchiveSpec{
			AcquisitionID: spec.AcquisitionID, WorkareaID: spec.WorkareaID, SessionID: spec.SessionID,
			WorkareaRoot: spec.WorkareaRoot, SelectedPath: spec.SelectedPath,
			TerminalResultID: spec.TerminalResultID, Quiesced: spec.Quiesced,
		})
	}
}

// rotateDaemonLogs size-checks the launchd-managed daemon log files
// (daemon.log / daemon-error.log) and rotates any that exceed
// daemon.DefaultLogRotateMaxBytes. Best-effort: failures are reported to
// errOut and otherwise ignored — rotation must never block the daemon.
func rotateDaemonLogs(errOut io.Writer) {
	for _, path := range []string{statehome.LogPath(), statehome.ErrorLogPath()} {
		rotated, err := daemon.RotateLogIfOver(path, daemon.DefaultLogRotateMaxBytes)
		if err != nil {
			_, _ = fmt.Fprintf(errOut, "[daemon] log rotation failed for %s: %v\n", path, err)
			continue
		}
		if rotated {
			_, _ = fmt.Fprintf(errOut, "[daemon] rotated %s (previous generation at %s.1)\n", path, path)
		}
	}
}

// daemonRegistryBuilder is the production registry-construction seam
// daemonProviderView calls — the same "package-level var a test replaces"
// idiom bindWorkerGatewayForAgentRun (agent_run.go) already uses in this
// package. Tests substitute a small, always-successful registry (a fake
// provider with a complete manifest) so
// TestDaemonProviderViewAppliesConfiguredDecorator can observe the compiled
// receipt deterministically, without depending on any external harness
// binary (claude/codex/pi/…) being installed in the test/CI environment —
// BuildDecoratedAgentRunRegistry's real ctor list probes every one of them.
var daemonRegistryBuilder = BuildDecoratedAgentRunRegistry

// lookAntigravityProgram finds the Antigravity program on PATH. It never
// runs it. The package's tests replace it for the whole package, so no
// test resolves a program installed on the machine running it.
var lookAntigravityProgram = func() (string, error) {
	return exec.LookPath(providerantigravity.DefaultProgram)
}

// ResolveQuotaProbeBinaries resolves the harness CLIs the daemon's live
// quota probes shell out to, keyed by harness. A harness with no binary
// on PATH is absent from the map, which leaves its probe disabled: the
// daemon reports no verdict for a harness it cannot read, rather than a
// false one. The muse entry resolves through the harness's own shared
// resolver, so the probe and the harness constructor never disagree
// about which binary they see. An embedding binary that constructs its
// own daemon may pass the result as Options.QuotaProbeBinaries.
func ResolveQuotaProbeBinaries() map[string]string {
	out := map[string]string{}
	if path, err := exec.LookPath("codex"); err == nil && path != "" {
		out["codex"] = path
	}
	if path, err := exec.LookPath("claude"); err == nil && path != "" {
		out["claude"] = path
	}
	if path, err := providermuse.ResolveMuseBinary(""); err == nil && path != "" {
		out["muse"] = path
	}
	// The daemon's Antigravity slot reads this program on demand and at
	// session start, and periodically only while an interval is in force
	// (from a pushed policy or the host value); a configured
	// harness.antigravity.binaryPath takes precedence over it.
	if path, err := lookAntigravityProgram(); err == nil && path != "" {
		out["antigravity"] = path
	}
	return out
}

// daemonProviderView constructs the daemon's own in-process AgentRuntime
// registry — the same registry shape `donmai agent run` rebuilds per-session
// — and wraps it as a runner.ProviderView, applying
// cfg.AgentSpecExtensionDecorator identically to how runAgentRun decorates
// its own per-session registry (decorateRegistryProviders). Extracted as its
// own function (rather than inlined in newDaemonRunCmd's RunE) so a test can
// call it directly and assert BEHAVIORALLY that a configured decorator
// changes what PreflightExecution compiles — see
// daemon_provider_view_test.go, which pins the wiring this function performs
// (a regression here previously stayed green: reverting the decorator
// plumbing left every existing test passing because none of them exercised
// this exact call path).
//
// Startup use: the daemon builds this registry once so the local
// /api/daemon/providers* HTTP surface can introspect it. Probes that fail
// (e.g. ollama not running) emit WARN logs but do not block daemon start.
func daemonProviderView(cfg Config, logger *slog.Logger) (*runner.ProviderView, error) {
	providerReg := daemonRegistryBuilder(logger, cfg.AgentSpecExtensionDecorator)
	return runner.NewProviderViewWithOptions(providerReg, runner.ProviderViewOptions{
		Decorator:                              cfg.AgentSpecExtensionDecorator,
		CapabilityRealizations:                 cfg.CapabilityRealizations,
		ProtectedRuntimeMCPSelector:            cfg.ProtectedRuntimeMCPSelector,
		ProtectedRuntimeMCPV2Selector:          cfg.ProtectedRuntimeMCPV2Selector,
		ProtectedRuntimeMCPDualSelectionPolicy: cfg.ProtectedRuntimeMCPDualSelectionPolicy,
		PlatformMCPBridge:                      cfg.PlatformMCPBridge,
	})
}

var runDaemonLeaseReaper = (*worktree.Manager).RunTerminalLeaseReaper

func waitForDaemonWorkers(wg *sync.WaitGroup, started bool, shutdownTimeout time.Duration) {
	// A refused start must leave no workers touching the caller's state.
	if !started {
		wg.Wait()
		return
	}

	// Filesystem cleanup and log rotation can outlast cancellation.
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(shutdownTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		slog.Warn("timed out waiting for daemon background workers to exit")
	}
}

// newDaemonRunCmd constructs the `host run` subcommand. This is the
// long-running entry point registered by the launchd plist / systemd unit.
//
// The installer registers `<host-binary> host run` as the service entrypoint; this
// command is what runs on those service managers.
//
// cfg is threaded through (rather than just cfg.HostBinaryVersion, the only
// field this command used before) so cfg.AgentSpecExtensionDecorator reaches
// the daemon's own provider registry — see BuildDecoratedAgentRunRegistry's
// doc comment for why the daemon's preflight compiler (ProviderView.
// PreflightExecution) must apply the identical embedder decorator
// newAgentRunCmd's per-session registry already applies, or the two never
// agree on a receipt-bearing session's ToolLifecycleReceipt.
func newDaemonRunCmd(cfg Config) *cobra.Command {
	bin := binaryName(cfg)
	hostVersion := cfg.HostBinaryVersion
	var (
		configPath      string
		jwtPath         string
		host            string
		port            int
		skipWizard      bool
		standaloneCreds string
		shutdownTimeout time.Duration
	)

	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run the daemon (long-running entry point)",
		Long: "Start the long-running " + bin + " daemon process.\n\n" +
			"This is the service entry point registered by `host install` —\n" +
			"the launchd plist (macOS) and systemd unit (Linux) call this\n" +
			"subcommand. It loads ~/.donmai/daemon.yaml, registers with the\n" +
			"orchestrator, starts the heartbeat loop, and serves the local\n" +
			"control HTTP API on 127.0.0.1:7734.\n\n" +
			"Run interactively for development with `--skip-wizard` to bypass\n" +
			"the first-run setup. SIGTERM / SIGINT triggers a graceful drain.",
		SilenceUsage: true,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			bindHost, bindPort, err := daemon.ResolveControlBind(host, port, cmd.Flags().Changed("port"))
			if err != nil {
				return fmt.Errorf("daemon control listener: %w", err)
			}
			host = bindHost
			port = bindPort
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			if shutdownTimeout <= 0 || shutdownTimeout > 5*time.Minute {
				return errors.New("--shutdown-timeout must be > 0 and <= 5m")
			}
			// Resolve the optional CLI path before any startup reader or writer.
			// Daemon.New resolves its own options later, after these consumers.
			if configPath == "" {
				configPath = daemon.DefaultConfigPath()
			}

			// Rotate the launchd-managed log files before anything writes
			// to them this run, then re-check periodically for long-lived
			// processes. launchd appends to daemon.log / daemon-error.log
			// forever with no rotation of its own; without this they grow
			// unbounded (tens of MB of routine token-refresh and poll
			// chatter). Best-effort: rotation failures must never block
			// daemon start. (systemd installs log to the journal; the
			// files don't exist there and this is a no-op.)
			rotateDaemonLogs(cmd.ErrOrStderr())

			// Substitute the well-known DefaultHTTPPort here when the
			// operator did not pass `--port`. Leaving zero through to
			// daemon.New would bind an ephemeral port — correct for
			// tests but wrong for the service-managed `donmai host run`
			// entry point operators reach via launchd / systemd, which
			// must bind 7734 so the `donmai host …` CLI surface (and the
			// installed plist health checks) can find the daemon.
			// (Wave 12 / C3 — port-7734 default lives in the cobra
			// layer, not the runtime.)
			if port == 0 {
				port = daemon.DefaultHTTPPort
			}

			// Standalone-creds wiring (Lane K). When `af` is running
			// outside of a credential-managing controller (no daemon credential pipeline,
			// no platform session), agents inherit credentials from
			// the af process per the precedence:
			//   1. existing process env
			//   2. ${gitRoot}/.env.local (parsed once at startup)
			//
			// Auto-detect mode: absence of DONMAI_DAEMON_JWT means we
			// are NOT being driven by an external credential socket
			// and should seed env from the local source. Operators
			// can pin the mode via --standalone-creds=on|off.
			errOut := cmd.ErrOrStderr()
			localSource, lsErr := afcreds.LoadLocalSource(resolveStandaloneGitRoot())
			if lsErr != nil {
				_, _ = fmt.Fprintf(errOut, "[creds] LoadLocalSource: %v (continuing with process env only)\n", lsErr)
				localSource = nil
			}
			mode := resolveStandaloneCredsMode(standaloneCreds, os.Getenv("DONMAI_DAEMON_JWT") != "")
			spawnerOpts := daemon.SpawnerOptions{}
			if mode && localSource != nil {
				spawnerOpts.BaseEnv = localSource.MergeIntoBaseEnv(nil)
				_, _ = fmt.Fprintf(
					errOut,
					"[creds] standalone mode active — merging process env + %s into spawner BaseEnv\n",
					displayEnvLocalPath(localSource),
				)
			} else if localSource != nil {
				// Diagnostic-only: load but don't seed. The daemon's
				// own externally driven credential pipeline owns
				// agent env in this mode.
				slog.Debug(
					"standalone creds disabled — LocalSource loaded read-only",
					"envLocalPath", localSource.EnvLocalPath(),
					"fileEnvKeyCount", len(localSource.FileEnvKeys()),
				)
			}

			// Preserve the established malformed-config refusal before any startup
			// migration, provider construction or terminal authority can run.
			if _, err := workareaArchiveRoot(configPath); err != nil {
				return fmt.Errorf("load workarea archive configuration: %w", err)
			}
			if _, err := daemon.PrepareLocalRuntimeConfig(configPath); err != nil {
				return fmt.Errorf("prepare local execution-security configuration: %w", err)
			}
			// An interactive first run must persist its selected mode before
			// constructing mode-specific registries. When setup is skipped, leave
			// the absent config to Daemon.Start's existing in-memory default path:
			// a stub-only default can intentionally have no orchestrator URL and
			// cannot be reloaded as an authored config before startup.
			configured, err := daemon.LoadConfig(configPath)
			if err != nil {
				return fmt.Errorf("load startup configuration: %w", err)
			}
			if configured == nil {
				skipFirstRunWizard := skipWizard
				if !skipFirstRunWizard {
					if setupWizardTTYOverride != nil {
						skipFirstRunWizard = !*setupWizardTTYOverride
					} else {
						skipFirstRunWizard = daemon.ShouldSkipWizard()
					}
				}
				if !skipFirstRunWizard {
					if _, err = daemon.RunSetupWizard(daemon.WizardOptions{
						Context: cmd.Context(), ConfigPath: configPath, SkipWizard: skipWizard,
						BinaryName:           binaryName(cfg),
						LocalRuntimeResolver: localSetupResolverFactory(), Stdin: cmd.InOrStdin(),
						Stdout: cmd.OutOrStdout(), IsTTY: setupWizardTTYOverride,
					}); err != nil {
						return fmt.Errorf("first-run setup: %w", err)
					}
				}
			}
			var providerView daemon.ProviderRegistry
			var d *daemon.Daemon
			localOptions, localProviders, err := newLocalRuntimeComposition(configPath, func() *daemon.Config {
				if d == nil {
					return nil
				}
				return d.Config()
			}, spawnerOpts.BaseEnv)
			if err != nil {
				return fmt.Errorf("construct local runtime: %w", err)
			}
			switch {
			case localProviders != nil:
				if cfg.AgentSpecExtensionDecorator != nil {
					return errors.New("local runtime does not yet admit additional extension decorators")
				}
				providerView = localProviders
			case localOptions != nil:
				// A fresh-host seed (file queue URL with an explicit
				// policy but no harness or repository profile yet)
				// reaches composition before any operator ran setup.
				// Refuse with the operator action before the daemon
				// starts any runtime, heartbeat, or poller — Daemon.Start
				// repeats the same refusal for callers that bypass this
				// entry point. The typed refusal maps to the
				// no-restart setup exit below.
				return afclient.ErrNeedsSetup
			default:
				providerView, err = daemonProviderView(cfg, slog.Default())
				if err != nil {
					return fmt.Errorf("construct daemon provider view: %w", err)
				}
			}
			preflightStore := daemon.NewFileExecutionPreflightStore(statepath.Resolve("adaptation-receipts", "/tmp/.donmai/adaptation-receipts"))
			if localOptions != nil {
				preflightStore = daemon.NewFileExecutionPreflightStore(localOptions.QueueRoot + ".preflight")
			}
			daemonOpts := daemon.Options{
				LocalRuntime:                            localOptions,
				SetupLocalRuntimeResolver:               localSetupResolverFactory(),
				BinaryName:                              binaryName(cfg),
				ConfigPath:                              configPath,
				JWTPath:                                 jwtPath,
				HTTPHost:                                host,
				HTTPPort:                                port,
				SkipWizard:                              skipWizard,
				ProviderRegistry:                        providerView,
				ExecutionPreflightStore:                 preflightStore,
				ProtectedRuntimeMCPHelperCommandBuilder: protectedRuntimeMCPHelperCommand,
				SpawnerOptions:                          spawnerOpts,
				Version:                                 hostVersion,
				// The real, filesystem-scanning/process-signalling sweep —
				// only the production entry point configures this seam; see
				// Options.CodexOrphanSweeper's doc comment.
				CodexOrphanSweeper: providercodex.SweepOrphans,
				// The real temp janitor for owner-tagged probe, session and
				// runner leftovers; see Options.TempJanitor's doc comment.
				TempJanitor: tempown.Sweep,
				// The real seeded-trust crash sweep — only the production
				// entry point configures this seam; see
				// Options.TrustLedgerSweeper's doc comment.
				TrustLedgerSweeper: providerclaude.SweepSeededTrustForConfigHome,
				// The live quota probes — resolved from PATH so a host
				// without an installed harness simply leaves that
				// harness unprobed. See Options.QuotaProbeBinaries.
				QuotaProbeBinaries: ResolveQuotaProbeBinaries(),
				// Pushed observation policy survives a restart here.
				ObservationPolicyDir: statehome.StateDir("observation-policy"),
				AntigravityStateDir:  statehome.StateDir("antigravity"),
			}
			applyDaemonControlAuth(&daemonOpts, controlTokenPath(), errOut)
			d = daemon.New(daemonOpts)

			// Reconcile terminal authorities before the daemon admits work. Receiver
			// endpoints are resolved from the separate registry on every replay;
			// no bearer is persisted by this public implementation.
			// The two replay loops below are the daemon side of the
			// exactly-one-record contract (see the runner's standalone
			// persist and the standalone replayer's doc comment): the
			// lease loop drains lease-bound records, the standalone loop
			// drains leaseless ones, and each terminal body lives in
			// exactly one of them. startTerminalReplayLoops owns the
			// wiring so the replay-loop test pins it.
			archiveRoot, err := workareaArchiveRoot(configPath)
			if err != nil {
				return fmt.Errorf("load workarea archive configuration: %w", err)
			}
			worktreeParent := statepath.Resolve("worktrees", "/tmp/.donmai/worktrees")
			archiveRegistry := daemon.NewWorkareaArchiveRegistry(daemon.WorkareaArchiveOptions{Root: archiveRoot, WorktreeParent: worktreeParent})
			leaseManager, err := worktree.NewManager(worktree.Options{
				ParentDir:   worktreeParent,
				Logger:      slog.Default(),
				ArchiveRoot: forwardArchiveRootToRegistry(archiveRegistry),
			})
			if err != nil {
				return fmt.Errorf("terminal lease recovery authority: %w", err)
			}
			ctx, cancel := context.WithCancel(cmd.Context())
			bgWG := startTerminalReplayLoops(ctx, leaseManager, terminalReceiverAuthorization(d))
			started := false
			defer func() {
				cancel()
				waitForDaemonWorkers(bgWG, started, shutdownTimeout)
			}()

			bgWG.Go(func() {
				runDaemonLeaseReaper(leaseManager, ctx, workarea.ReaperOptions{
					OnError: func(err error) { slog.Warn("terminal lease reaping failed", "err", err) },
				})
			})
			bgWG.Go(func() {
				cleanup := func() {
					if _, err := leaseManager.CleanupTerminalQuarantines(ctx, workarea.SchedulerOptions{
						BatchSize: workarea.DefaultReaperBatchSize, Concurrency: workarea.DefaultReaperConcurrency,
						AttemptTimeout: workarea.DefaultReleaseAttemptTimeout,
					}); err != nil && ctx.Err() == nil {
						slog.Warn("terminal quarantine cleanup failed", "err", err)
					}
				}
				cleanup()
				ticker := time.NewTicker(workarea.DefaultReaperInterval)
				defer ticker.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-ticker.C:
						cleanup()
					}
				}
			})

			// Periodic rotation re-check for long-lived daemon processes —
			// the boot-time rotation above only helps across restarts.
			bgWG.Go(func() {
				tick := time.NewTicker(logRotateCheckInterval)
				defer tick.Stop()
				for {
					select {
					case <-ctx.Done():
						return
					case <-tick.C:
						rotateDaemonLogs(cmd.ErrOrStderr())
					}
				}
			})

			out := cmd.OutOrStdout()

			// Bind the control listener BEFORE the daemon starts. Registration
			// is a network round trip whose duration this host does not own,
			// and until the port answers, every caller — an operator, a health
			// check, the service manager — sees "connection refused", which is
			// also what a daemon that failed to boot looks like. Binding first
			// turns that silence into a 503 that says "starting": the same
			// wait, but no longer indistinguishable from a failure.
			//
			// The gate is not cosmetic. Handlers read state Start publishes by
			// plain assignment, so the listener must refuse to reach them until
			// DaemonStarted has run.
			srv := daemon.NewServer(d)
			errCh, err := srv.StartBeforeDaemon()
			if err != nil {
				return fmt.Errorf("daemon HTTP server start: %w", err)
			}
			_, _ = fmt.Fprintf(out, "[daemon] http listening on %s (starting)\n", srv.Addr())

			if err := d.Start(ctx); err != nil {
				shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), shutdownTimeout)
				defer shutdownCancel()
				if shutdownErr := srv.Shutdown(shutdownCtx); shutdownErr != nil {
					slog.Warn("daemon HTTP server shutdown failed", "err", shutdownErr)
				}
				// Shutdown can race Serve before it registers the bound listener.
				// Wait for Serve to close it within the same shutdown budget.
				select {
				case <-errCh:
				case <-shutdownCtx.Done():
					slog.Warn("timed out waiting for daemon HTTP server to exit")
				}
				return fmt.Errorf("daemon start: %w", err)
			}
			started = true
			srv.DaemonStarted()
			_, _ = fmt.Fprintf(out, "[daemon] state -> %s\n", d.State())
			// Print the worker id only after Start() completes registration so
			// the value is the live, platform-assigned id (or a clearly-marked
			// stub fallback). Previously the log fired with a stub
			// WorkerID like "worker-<host>-stub" before any real registration
			// had a chance to run, misleading operators into thinking the
			// daemon was registered when it was not.
			if line := formatStartupWorkerLine(d.WorkerID()); line != "" {
				_, _ = fmt.Fprintln(out, line)
			}

			// Wait for signal or HTTP error.
			sigCh := make(chan os.Signal, 1)
			signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)
			defer signal.Stop(sigCh)

			select {
			case sig := <-sigCh:
				_, _ = fmt.Fprintf(out, "[daemon] received %s, draining...\n", sig)
			case err := <-errCh:
				if err != nil {
					_, _ = fmt.Fprintf(errOut, "[daemon] http server error: %v\n", err)
				}
			case <-d.Done():
				_, _ = fmt.Fprintln(out, "[daemon] stop requested")
			}

			if err := srv.StopDaemon(time.Time{}); err != nil {
				return fmt.Errorf("daemon stop: %w", err)
			}
			_, _ = fmt.Fprintln(out, "[daemon] stopped")
			return nil
		},
	}

	cmd.Flags().StringVar(&configPath, "config", "", "Path to daemon.yaml (default: ~/.donmai/daemon.yaml)")
	cmd.Flags().StringVar(&jwtPath, "jwt-path", "", "Path to cached JWT (default: ~/.donmai/daemon.jwt)")
	cmd.Flags().StringVar(&host, "host", "", "HTTP bind host or host:port (loopback only; default: 127.0.0.1)")
	cmd.Flags().IntVar(&port, "port", 0, "HTTP bind port (default: 7734)")
	cmd.Flags().DurationVar(&shutdownTimeout, "shutdown-timeout", 5*time.Second,
		"Limit failed-start HTTP shutdown and normal-stop background worker exit (> 0 and <= 5m). Choose a value that fits within service-manager stop deadlines.")
	cmd.Flags().BoolVar(&skipWizard, "skip-wizard", false, "Skip the first-run setup wizard")
	cmd.Flags().StringVar(&standaloneCreds, "standalone-creds", "auto",
		"Standalone credential mode (on|off|auto). When on, donmai seeds child agent env from process env + ${gitRoot}/.env.local. When auto, on is selected when DONMAI_DAEMON_JWT is unset (i.e. not running under a downstream embedder's credential pipeline).")

	return cmd
}

func workareaArchiveRoot(configPath string) (string, error) {
	daemonConfig, err := daemon.LoadConfig(configPath)
	if err != nil {
		return "", err
	}
	if daemonConfig == nil {
		return "", nil
	}
	return daemonConfig.Workarea.ArchiveRoot, nil
}

// resolveStandaloneCredsMode returns true when donmai should seed agent
// env from the LocalSource. Behaviour by flag value:
//
//   - "on"   → always seed.
//   - "off"  → never seed (a downstream embedder or other credential pipeline owns env).
//   - "auto" → seed iff !daemonJWTPresent (no DONMAI_DAEMON_JWT in env).
//
// Unknown values fall back to "auto" with a slog.Warn — operators get a
// surfaced misconfiguration but the daemon does not refuse to start.
func resolveStandaloneCredsMode(flagValue string, daemonJWTPresent bool) bool {
	switch strings.ToLower(strings.TrimSpace(flagValue)) {
	case "on", "true", "yes", "1":
		return true
	case "off", "false", "no", "0":
		return false
	case "", "auto":
		return !daemonJWTPresent
	default:
		slog.Warn("--standalone-creds: unknown value, falling back to auto", "value", flagValue)
		return !daemonJWTPresent
	}
}

// resolveStandaloneGitRoot returns the gitRoot used to locate the
// daemon's .env.local. Falls back to the current working directory when
// `git rev-parse` is unavailable (which is the common case for the
// launchd / systemd entry point — they run from `/` and have no git
// state). Returning "" makes LocalSource skip the file lookup entirely,
// which is the desired behaviour.
func resolveStandaloneGitRoot() string {
	if root, err := gitRoot(); err == nil && root != "" {
		return root
	}
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	// Only return the cwd when an .env.local actually exists there;
	// otherwise leave it empty so we don't spuriously stat a file in
	// `/` or similar.
	if _, err := os.Stat(cwd + "/.env.local"); err == nil {
		return cwd
	}
	return ""
}

// displayEnvLocalPath returns a human-readable path label for the
// startup [creds] log line — falls back to "(no .env.local)" when the
// local source did not parse a file.
func displayEnvLocalPath(s *afcreds.LocalSource) string {
	if s == nil || s.EnvLocalPath() == "" {
		return "(no .env.local)"
	}
	return s.EnvLocalPath()
}

// formatStartupWorkerLine returns the post-Start `[daemon] worker-id ...`
// line, or "" when no worker id has been assigned yet. Stub registrations
// (worker id ending in `-stub`) are annotated so operators do not mistake
// them for a successful platform registration.
func formatStartupWorkerLine(workerID string) string {
	if workerID == "" {
		return ""
	}
	if strings.HasSuffix(workerID, "-stub") {
		return fmt.Sprintf("[daemon] worker-id %s (stub registration, not registered with platform)", workerID)
	}
	return fmt.Sprintf("[daemon] worker-id %s", workerID)
}
