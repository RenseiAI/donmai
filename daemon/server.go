package daemon

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/stagewire"
)

const drainResponseWriteGrace = time.Second

// Server is the daemon's HTTP control API. It wraps a Daemon and exposes
// the endpoints consumed by `donmai daemon …` and `rensei daemon …`.
type Server struct {
	daemon *Daemon
	httpd  *http.Server

	mu      sync.Mutex
	started bool
	addr    string

	// stopAttemptTimeout and stopRetryDelay keep endpoint retries bounded. They
	// are test seams; zero values use the production defaults in stopTimeouts.
	stopAttemptTimeout time.Duration
	stopRetryDelay     time.Duration

	// stopCompletionActive fences the one asynchronous completion owner for this
	// daemon's single terminal generation. Concurrent /stop requests acknowledge
	// the already-owned transition instead of starting competing retry loops.
	stopCompletionActive bool
	stopCompletionStarts uint64       // guarded by mu; lifecycle observability/test seam
	stopAttemptResults   chan<- error // test seam; receives each completed attempt

	// kitReg is the in-process Kit registry serving /api/daemon/kits*
	// (Wave 9 A2). Lazily constructed via kitRegistryOrEmpty so test
	// servers built with NewServer get a default scan path automatically.
	// Tests inject a fake by assigning the field directly before serving.
	kitReg kitRegistryDoer

	// agentReg is the in-process AgentCard registry serving
	// /api/daemon/agents* (GO-3 / Wave 5). Lazily constructed via
	// agentCardRegistryOrDefault using the daemon's sessionDetailStore.
	// Tests inject a fake by assigning the field directly before serving.
	agentReg agentCardRegistry

	// daemonStarted gates every handler behind Daemon.Start having returned.
	// It is set at construction for the ordinary bind-after-start callers and
	// cleared by StartBeforeDaemon, which binds the listener first.
	//
	// It is an atomic, not a plain bool, for a reason beyond the obvious data
	// race: Daemon.Start publishes the spawner, the heartbeat, and the poller by
	// plain assignment, and handlers read them the same way. That is correct
	// only while the ordering guarantees it — a listener bound before Start has
	// no such ordering of its own. A handler that observes this flag set
	// synchronizes-with DaemonStarted, and therefore with everything Start
	// wrote before it.
	daemonStarted  atomic.Bool
	startupBarrier atomic.Pointer[controlStartupBarrier]
}

// NewServer builds an HTTP server for d. The handler is registered but the
// server is not yet listening — call Start to bind.
func NewServer(d *Daemon) *Server {
	s := &Server{daemon: d}
	s.daemonStarted.Store(true)
	mux := http.NewServeMux()
	s.register(mux)
	addr := fmt.Sprintf("%s:%d", d.opts.HTTPHost, d.opts.HTTPPort)
	s.httpd = &http.Server{
		Addr:              addr,
		Handler:           s.gateHandler(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
	}
	s.addr = addr
	return s
}

// Addr returns the address the server is bound to (after Start succeeds).
func (s *Server) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.addr
}

// Start binds the listener and serves in a goroutine. Errors during accept
// are reported via the returned channel — callers should select on it
// alongside their own shutdown signal.
func (s *Server) Start() (<-chan error, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.startLocked()
}

func (s *Server) startLocked() (<-chan error, error) {
	if s.started {
		return nil, errors.New("server already started")
	}
	host, port, err := ResolveControlBind(s.daemon.opts.HTTPHost, s.daemon.opts.HTTPPort, s.daemon.opts.HTTPPort != 0)
	if err != nil {
		return nil, fmt.Errorf("control listener configuration: %w", err)
	}
	s.httpd.Addr = net.JoinHostPort(host, strconv.Itoa(port))
	listener, err := net.Listen("tcp", s.httpd.Addr)
	if err != nil {
		return nil, fmt.Errorf("listen %q: %w", s.httpd.Addr, err)
	}
	s.addr = listener.Addr().String()
	// Observe the daemon's own process priority now, off the request path, so
	// the first /status does not pay for the probe.
	warmProcessPriorityStatus()
	// Publish the address that was really bound, before anything can be
	// spawned against it. Every worker this daemon starts is told this value,
	// and it is the only place the truth exists when the configured port is
	// ephemeral (0) or when this is a named instance deliberately not on the
	// well-known port.
	if s.daemon != nil {
		s.daemon.PublishControlAddr(s.addr)
		if local := s.daemon.localRuntime.Load(); local != nil {
			if err := local.publishEndpoint(context.Background()); err != nil {
				_ = listener.Close()
				return nil, err
			}
		}
	}
	errCh := make(chan error, 1)
	go func() {
		err := s.httpd.Serve(listener)
		if local := s.daemon.localRuntime.Load(); local != nil {
			local.beginStop()
		}
		if gate := s.startupBarrier.Load(); gate != nil {
			if poller := s.daemon.fenceControlStartup(gate); poller != nil {
				cancelCtx, cancel := context.WithCancel(context.Background())
				cancel()
				_ = poller.StopContext(cancelCtx)
			}
		}
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		close(errCh)
	}()
	s.started = true
	if s.startupBarrier.Load() == nil && s.daemon.localRuntime.Load() != nil {
		s.daemon.lifecycleMu.Lock()
		s.daemon.activateStartupPollingLocked()
		s.daemon.lifecycleMu.Unlock()
	}
	return errCh, nil
}

// StartBeforeDaemon binds the control listener BEFORE Daemon.Start has been
// called, and answers every request with 503 + Retry-After until DaemonStarted
// is called.
//
// It exists because "connection refused" and "still coming up" are the same
// signal to every caller, and they mean opposite things. A daemon whose
// registration is slow looks, from the outside, exactly like a daemon that
// crashed on boot or was never installed — so an operator, a health check, and
// a supervisor all have to guess, and the sensible guess ("it is gone") is the
// wrong one. Binding first replaces the guess with an answer.
//
// It does not by itself make the daemon ready any sooner. What it does is stop
// the wait from being indistinguishable from a failure.
func (s *Server) StartBeforeDaemon() (<-chan error, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return nil, errors.New("server already started")
	}
	gate, err := s.daemon.registerControlStartup(&s.daemonStarted)
	if err != nil {
		return nil, err
	}
	s.startupBarrier.Store(gate)
	s.daemonStarted.Store(false)
	errCh, err := s.startLocked()
	if err != nil {
		// A failed listener cannot authorize a later poll activation.
		s.daemon.fenceControlStartup(gate)
		return nil, err
	}
	return errCh, nil
}

// DaemonStarted opens the gate StartBeforeDaemon closed. Call it once
// Daemon.Start has RETURNED — not before, and not from another goroutine
// racing it, because this is the edge that publishes everything Start built to
// the handlers that read it.
func (s *Server) DaemonStarted() {
	if local := s.daemon.localRuntime.Load(); local != nil {
		if err := local.publishEndpoint(context.Background()); err != nil {
			slog.Error("local receiver publication refused", "error", err)
			return
		}
	}
	if gate := s.startupBarrier.Load(); gate != nil {
		s.daemon.publishControlStartup(gate)
		return
	}
	s.daemonStarted.Store(true)
}

// gateHandler wraps the endpoint mux so a listener bound ahead of the daemon
// answers honestly instead of serving handlers against half-built state.
func (s *Server) gateHandler(mux http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !s.daemonStarted.Load() {
			if s.serveHeldSessionsDuringStartup(w, r) {
				return
			}
			writeStillStarting(w)
			return
		}
		if local := s.daemon.localRuntime.Load(); local != nil {
			if s.daemon.State() == StateStarting {
				http.Error(w, "local runtime is still starting", http.StatusServiceUnavailable)
				return
			}
			callback := strings.HasPrefix(r.URL.Path, localRuntimePrefix+"/api/sessions/")
			// A local worker's quota update carries its attempt
			// credential, never the operator one. It reaches the
			// handler like any other session callback, where the
			// attempt is verified against the session it names.
			_, usageCallback := sessionUsagePath(r.URL.Path)
			usageCallback = usageCallback && r.Method == http.MethodPost
			if r.Method != http.MethodGet && r.Method != http.MethodHead && !callback && !usageCallback && local.auth.VerifyOperator(localBearer(r)) != nil {
				http.Error(w, "operator authentication required", http.StatusUnauthorized)
				return
			}
		}
		mux.ServeHTTP(w, r)
	})
}

func writeStillStarting(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error":  "daemon is still starting",
		"status": "starting",
	})
}

// serveHeldSessionsDuringStartup answers the two routes an operator needs while
// a starting successor holds the sessions its predecessor released and waits
// for its control plane: the session list, which shows the held sessions
// (held: true), and stop for one held session, which cancels it locally. Both
// read only the hold's own state, never anything Start is still building; a
// stop keeps the ordinary control-token gate. Everything else still answers
// "starting".
func (s *Server) serveHeldSessionsDuringStartup(w http.ResponseWriter, r *http.Request) bool {
	if s.daemon == nil || !s.daemon.sessionShimHoldPending() {
		return false
	}
	const prefix = "/api/daemon/sessions/"
	switch {
	case r.URL.Path == "/api/daemon/sessions" && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, s.daemon.heldSessionHandles())
		return true
	case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, prefix) && strings.HasSuffix(r.URL.Path, "/stop"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix), "/stop")
		if id == "" || strings.Contains(id, "/") {
			return false
		}
		s.requireControlAuth(func(w http.ResponseWriter, _ *http.Request) {
			pending, err := s.daemon.cancelPendingSessionShim(id)
			switch {
			case !pending:
				writeStillStarting(w)
			case err != nil:
				writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error(), "sessionId": id})
			default:
				writeJSON(w, http.StatusOK, &afclient.DaemonActionResponse{OK: true, Message: "held session cancelled"})
			}
		})(w, r)
		return true
	}
	return false
}

// Shutdown gracefully shuts down the HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	// Serialize gate registration/bind with shutdown, but never join a poll
	// callback while holding either server or daemon lifecycle metadata locks.
	s.mu.Lock()
	poller := s.daemon.fenceControlStartup(s.startupBarrier.Load())
	started := s.started
	s.mu.Unlock()
	var pollErr error
	if local := s.daemon.localRuntime.Load(); local != nil {
		pollErr = waitCompletionContext(ctx, local.beginStop())
	}
	if poller != nil {
		pollErr = errors.Join(pollErr, poller.StopContext(ctx))
	}
	if !started {
		return pollErr
	}
	return errors.Join(pollErr, s.httpd.Shutdown(ctx))
}

// register wires endpoint handlers. The 14 endpoints from the acceptance
// criteria correspond to the daemonDoer methods in afcli/daemon.go plus
// the accept-work and pool/eviction endpoints.
func (s *Server) register(mux *http.ServeMux) {
	mux.HandleFunc("/api/daemon/status", s.method(http.MethodGet, s.handleStatus))
	mux.HandleFunc("/api/daemon/stats", s.method(http.MethodGet, s.handleStats))
	mux.HandleFunc("/api/daemon/pause", s.requireControlAuth(s.method(http.MethodPost, s.handlePause)))
	mux.HandleFunc("/api/daemon/resume", s.requireControlAuth(s.method(http.MethodPost, s.handleResume)))
	mux.HandleFunc("/api/daemon/stop", s.requireControlAuth(s.method(http.MethodPost, s.handleStop)))
	mux.HandleFunc("/api/daemon/drain", s.requireControlAuth(s.method(http.MethodPost, s.handleDrain)))
	mux.HandleFunc("/api/daemon/restart/prepare", s.requireControlAuth(s.method(http.MethodPost, s.handleRestartPrepare)))
	mux.HandleFunc(sessionShimAcceptanceRoute, s.handleSessionShimAcceptanceControl)
	mux.HandleFunc("/api/daemon/update", s.requireControlAuth(s.method(http.MethodPost, s.handleUpdate)))
	mux.HandleFunc("/api/daemon/capacity", s.requireControlAuth(s.method(http.MethodPost, s.handleSetCapacity)))
	mux.HandleFunc("/api/daemon/pool/stats", s.method(http.MethodGet, s.handlePoolStats))
	mux.HandleFunc("/api/daemon/pool/evict", s.requireControlAuth(s.method(http.MethodPost, s.handlePoolEvict)))
	mux.HandleFunc(localRuntimePrefix+"/", s.handleLocalRuntime)
	mux.HandleFunc("/api/daemon/sessions", s.requireControlAuth(s.handleSessions)) // GET=list, POST=accept
	// Per-session sub-routes. Spawned `donmai agent run` processes fetch
	// their full QueuedWork shape via GET <id>; the deterministic cancel
	// wire posts to <id>/stop to kill exactly one session + free its slot;
	// live workers post streamed quota updates to <id>/usage.
	// The path-pattern dispatch is custom because the stdlib mux only
	// supports prefix matching pre-Go 1.22 in this codebase, so the single
	// prefix handler multiplexes the shapes. The usage leaf bypasses the
	// blanket mutating gate on purpose: workers never hold the operator
	// control token, so handleSessionUsage enforces its own session-scoped
	// credential (the session's read credential, or the local attempt
	// credential) instead. Every other leaf keeps the gate.
	mux.HandleFunc("/api/daemon/sessions/", s.handleSessionSubrouteAuth)
	mux.HandleFunc("/api/daemon/heartbeat", s.method(http.MethodGet, s.handleHeartbeat))
	mux.HandleFunc("/api/daemon/observations", s.method(http.MethodGet, s.handleObservations))
	mux.HandleFunc("/api/daemon/observations/scan", s.requireControlAuth(s.method(http.MethodPost, s.handleObservationScan)))
	mux.HandleFunc("/api/daemon/doctor", s.method(http.MethodGet, s.handleDoctor))
	// providers (Wave 9)
	mux.HandleFunc("/api/daemon/gateway", s.method(http.MethodGet, s.handleGateway))

	mux.HandleFunc("/api/daemon/providers", s.method(http.MethodGet, s.handleListProviders))
	mux.HandleFunc("/api/daemon/providers/", s.handleGetProvider) // trailing slash → prefix matcher
	// routing (Wave 9)
	mux.HandleFunc("/api/daemon/routing/config", s.method(http.MethodGet, s.handleGetRoutingConfig))
	mux.HandleFunc("/api/daemon/routing/explain/", s.handleExplainRouting) // trailing slash → prefix matcher
	// kits (Wave 9)
	mux.HandleFunc("/api/daemon/kits", s.handleKitsCollection)
	mux.HandleFunc(kitRoutePrefix, s.requireControlAuth(s.handleKitDetail))
	mux.HandleFunc("/api/daemon/kit-sources", s.handleKitSourcesCollection)
	mux.HandleFunc(kitSourceRoutePrefix, s.requireControlAuth(s.handleKitSourceDetail))
	// workareas (Wave 9) — list, inspect, restore, and diff over the
	// on-disk archive registry plus active pool members.
	mux.HandleFunc("/api/daemon/workareas", s.handleWorkareasRoot)
	mux.HandleFunc("/api/daemon/workareas/", s.requireControlAuth(s.handleWorkareaItem))
	// capabilities (Stream H — pool-aware daemon advertises substrate).
	// GET /api/daemon/capabilities returns the provides[] set detected
	// at startup and sent to POST /api/workers/register.
	mux.HandleFunc("/api/daemon/capabilities", s.method(http.MethodGet, s.handleCapabilities))
	// agents (GO-3 / Wave 5) — AgentCard stubs synthesised from active
	// session-detail store entries. GET list + GET detail + 404 on miss.
	mux.HandleFunc("/api/daemon/agents", s.method(http.MethodGet, s.handleListAgents))
	mux.HandleFunc("/api/daemon/agents/", s.handleGetAgent) // trailing slash → prefix matcher
	mux.HandleFunc("/healthz", s.method(http.MethodGet, s.handleHealthz))
}

// method wraps a handler with a method check.
func (s *Server) method(want string, fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != want {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		fn(w, r)
	}
}

// ── handlers ──────────────────────────────────────────────────────────────

func (s *Server) handleStatus(w http.ResponseWriter, _ *http.Request) {
	cfg := s.daemon.Config()
	statusName := daemonStatus(s.daemon)
	enabledProjectIDs := safeEnabledProjectIDs(cfg)
	appliedIDs := appliedProjectIDs(s.daemon, cfg)
	limit, running, waiting := processScans.status()
	resp := afclient.DaemonStatusResponse{
		MaxConcurrentScans:      limit,
		RunningScans:            &running,
		WaitingScans:            &waiting,
		ProjectAdmissionVersion: ProjectAdmissionVersionV2,
		Status:                  statusName,
		Version:                 s.daemon.EffectiveVersion(),
		MachineID:               safeMachineID(cfg),
		PID:                     os.Getpid(),
		UptimeSeconds:           int64(time.Since(s.daemon.StartedAt()).Seconds()),
		ActiveSessions:          countActive(s.daemon),
		MaxSessions:             safeMaxSessions(cfg),
		ProjectsAllowed:         len(appliedIDs),
		EnabledProjectIDs:       enabledProjectIDs,
		AppliedProjectIDs:       appliedIDs,
		ProjectAdmissionMode:    cfg.EffectiveProjectAdmissionMode(),
		Projects:                buildProjectStatusRows(s.daemon, cfg, enabledProjectIDs, appliedIDs),
		SessionShim:             s.daemon.SessionShimDiagnostics(),
		ProcessPriority:         daemonProcessPriorityStatus(),
		SeatBudget:              seatBudgetReportWithQoS(s.daemon.daemonSeatBudget(), s.daemon.daemonSeatQoS()),
		Confinement:             confinementStatus(),
		DrainMode:               s.daemon.DrainMode(),
		AutoUpdateDeferral:      s.daemon.autoUpdateDeferral(),
		Timestamp:               time.Now().UTC().Format(time.RFC3339),
	}
	writeJSON(w, http.StatusOK, &resp)
}

func buildProjectStatusRows(d *Daemon, cfg *Config, enabledIDs, appliedIDs []string) []afclient.DaemonProjectStatus {
	enabled := make(map[string]struct{}, len(enabledIDs))
	applied := make(map[string]struct{}, len(appliedIDs))
	all := make(map[string]struct{}, len(enabledIDs)+len(appliedIDs))
	for _, id := range enabledIDs {
		enabled[id] = struct{}{}
		all[id] = struct{}{}
	}
	for _, id := range appliedIDs {
		applied[id] = struct{}{}
		all[id] = struct{}{}
	}
	repositoryCount := make(map[string]int)
	primaryRepository := make(map[string]string)
	if cfg != nil {
		for _, repository := range cfg.Repositories {
			all[repository.ProjectID] = struct{}{}
			repositoryCount[repository.ProjectID]++
			if repository.Primary {
				primaryRepository[repository.ProjectID] = repository.ID
			}
		}
	}
	ids := make([]string, 0, len(all))
	for id := range all {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	rows := make([]afclient.DaemonProjectStatus, 0, len(ids))
	for _, id := range ids {
		row := afclient.DaemonProjectStatus{
			ProjectID:           id,
			Desired:             "disabled",
			Applied:             "absent",
			Connection:          "pending",
			RepositoryCount:     repositoryCount[id],
			PrimaryRepositoryID: primaryRepository[id],
		}
		if _, ok := enabled[id]; ok {
			row.Desired = "enabled"
		}
		if _, ok := applied[id]; ok {
			row.Applied = "ready"
			row.Connection = "healthy"
		}
		if _, ok := enabled[id]; ok && row.RepositoryCount == 0 {
			row.Warnings = append(row.Warnings, "no repository resources configured")
		}
		if d != nil && d.State() == StateDraining {
			row.Connection = "draining"
		}
		rows = append(rows, row)
	}
	return rows
}

func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	cfg := s.daemon.Config()
	enabledProjectIDs := safeEnabledProjectIDs(cfg)
	appliedIDs := appliedProjectIDs(s.daemon, cfg)
	withPool := r.URL.Query().Get("pool") == "true"
	byMachine := r.URL.Query().Get("byMachine") == "true"

	resp := afclient.DaemonStatsResponse{
		ProjectAdmissionVersion: ProjectAdmissionVersionV2,
		Capacity: afclient.MachineCapacity{
			MaxConcurrentSessions: safeMaxSessions(cfg),
			MaxVCpuPerSession:     safeMaxVCPU(cfg),
			MaxMemoryMbPerSession: safeMaxMem(cfg),
			ReservedVCpu:          safeReservedVCPU(cfg),
			ReservedMemoryMb:      safeReservedMem(cfg),
		},
		ActiveSessions:       countActive(s.daemon),
		QueueDepth:           0,
		Timestamp:            time.Now().UTC().Format(time.RFC3339),
		WorkerID:             s.daemon.WorkerID(),
		Registration:         buildRegistrationStats(s.daemon),
		AllowedProjects:      safeProjectRepos(cfg),
		EnabledProjectIDs:    enabledProjectIDs,
		AppliedProjectIDs:    appliedIDs,
		ProjectAdmissionMode: cfg.EffectiveProjectAdmissionMode(),
		RepoKeeper:           s.daemon.repoKeeperStats(),
	}
	if withPool {
		stats, err := s.poolStats(r.Context())
		if err == nil {
			resp.Pool = redactPoolStats(stats)
		}
	}
	if byMachine {
		// Single-machine fleet — emit just our own machine entry.
		resp.ByMachine = []afclient.MachineStats{{
			ID:             safeMachineID(cfg),
			Region:         safeRegion(cfg),
			Status:         daemonStatus(s.daemon),
			Version:        s.daemon.EffectiveVersion(),
			ActiveSessions: countActive(s.daemon),
			Capacity:       resp.Capacity,
			UptimeSeconds:  int64(time.Since(s.daemon.StartedAt()).Seconds()),
			LastSeenAt:     time.Now().UTC().Format(time.RFC3339),
		}}
	}
	writeJSON(w, http.StatusOK, &resp)
}

// repoKeeperSetKeys are the process-level keeper keys accepted by POST
// /api/daemon/capacity. They persist to daemon.yaml and need a drain-aware
// restart; the daemon acknowledges but does not hot-reload them.
var repoKeeperSetKeys = map[string]struct{}{
	"repoKeeper.enabled":                    {},
	"repoKeeper.maxDiskGb":                  {},
	"repoKeeper.fetchIntervalSeconds":       {},
	"repoKeeper.authorizationWindowSeconds": {},
}

// applyRepoKeeperSet persists one repoKeeper.* key to the in-memory config.
// It reports false when no config is loaded. The running keeper never
// re-reads these — they take effect on a drain-aware restart.
func (d *Daemon) applyRepoKeeperSet(key string, n int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.config == nil {
		return false
	}
	switch key {
	case "repoKeeper.enabled":
		d.config.RepoKeeper.Enabled = n == 1
	case "repoKeeper.maxDiskGb":
		d.config.RepoKeeper.MaxDiskGb = n
	case "repoKeeper.fetchIntervalSeconds":
		d.config.RepoKeeper.FetchIntervalSeconds = n
	case "repoKeeper.authorizationWindowSeconds":
		d.config.RepoKeeper.AuthorizationWindowSeconds = n
	default:
		return false
	}
	return true
}

// applySessionScratchDerive mirrors a `host set sessionScratch.derive`
// change into the in-memory config, so a later daemon-side config write
// keeps it. The running spawner never re-reads it: it takes effect on a
// drain-aware restart. Reports false when no config is loaded.
func (d *Daemon) applySessionScratchDerive(on bool) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.config == nil {
		return false
	}
	d.config.SessionScratch.Derive = &on
	return true
}

// applyUsagePingEnabled mirrors a `host set usagePing.enabled` change
// into the live config. Enabling never mints here — the id comes from
// daemon.yaml (minted by setup or by the CLI's set path). Reports
// false when no config is loaded.
func (d *Daemon) applyUsagePingEnabled(enabled bool) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.config == nil {
		return false
	}
	d.config.UsagePing.Enabled = enabled
	if !enabled {
		d.config.UsagePing.InstallationID = ""
		d.config.UsagePing.Endpoint = ""
	}
	return true
}

// applyUsagePingEndpoint mirrors a `host set usagePing.endpoint`
// change into the live config. Reports false when no config is loaded.
func (d *Daemon) applyUsagePingEndpoint(endpoint string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.config == nil {
		return false
	}
	d.config.UsagePing.Endpoint = endpoint
	return true
}

// repoKeeperStats returns the daemon's secret-free keeper snapshot for
// daemon stats, or nil when the keeper is disabled. No scope values or
// remote URLs ever appear here.
func (d *Daemon) repoKeeperStats() *afclient.RepoKeeperStats {
	d.mu.RLock()
	keeper := d.repoKeeper
	d.mu.RUnlock()
	if keeper == nil {
		return nil
	}
	return keeper.Stats()
}

func (s *Server) handlePause(w http.ResponseWriter, _ *http.Request) {
	if !s.daemon.Pause() {
		writeJSON(w, http.StatusConflict, &afclient.DaemonActionResponse{OK: false, Message: fmt.Sprintf("cannot pause while daemon is %s", s.daemon.State())})
		return
	}
	writeJSON(w, http.StatusOK, &afclient.DaemonActionResponse{OK: true, Message: "paused"})
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	if err := s.daemon.ResumeContext(r.Context()); err != nil {
		writeJSON(w, http.StatusConflict, &afclient.DaemonActionResponse{OK: false, Message: fmt.Sprintf("cannot resume while daemon is %s", s.daemon.State())})
		return
	}
	writeJSON(w, http.StatusOK, &afclient.DaemonActionResponse{OK: true, Message: "resumed"})
}

func (s *Server) handleRestartPrepare(w http.ResponseWriter, r *http.Request) {
	if body, err := io.ReadAll(io.LimitReader(r.Body, 1)); err != nil || len(body) != 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "restart preflight accepts no request body"})
		return
	}
	result, err := s.daemon.PrepareRestart(r.Context())
	if err != nil {
		writeRestartPreflightRefusal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, &result)
}

func writeRestartPreflightRefusal(w http.ResponseWriter, err error) {
	cause := restartPreflightRefusalCause(err)
	count, blocking := directOwnedSessionRefusal(err)
	slog.Warn("daemon restart preflight refused", "cause", cause, "err", err)
	writeJSON(w, http.StatusConflict, &afclient.DaemonRestartPreflightRefusal{
		Error:               "daemon restart preflight refused",
		Code:                afclient.DaemonRestartPreflightRefusalCode,
		Cause:               cause,
		DirectOwnedSessions: count,
		BlockingSessions:    blocking,
	})
}

func (s *Server) handleStop(w http.ResponseWriter, _ *http.Request) {
	// "stopping" acknowledges transition ownership, not completed shutdown.
	// There is exactly one completion goroutine per daemon terminal generation;
	// duplicate requests observe that owner rather than starting racing retries.
	s.mu.Lock()
	if s.daemon.State() == StateStopped {
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, &afclient.DaemonActionResponse{OK: true, Message: "stopped"})
		return
	}
	if s.stopCompletionActive {
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, &afclient.DaemonActionResponse{OK: true, Message: "stopping"})
		return
	}
	s.stopCompletionActive = true
	s.stopCompletionStarts++
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, &afclient.DaemonActionResponse{OK: true, Message: "stopping"})
	attemptTimeout, retryDelay := s.stopTimeouts()
	go s.completeStop(attemptTimeout, retryDelay)
}

func (s *Server) completeStop(attemptTimeout, retryDelay time.Duration) {
	// stopCompletionActive intentionally remains set after this routine returns.
	// A daemon has one terminal stop generation; even an unrecoverable attempt
	// must not let a later request create a second completion owner for it.
	for {
		ctx, cancel := context.WithTimeout(context.Background(), attemptTimeout)
		err := s.daemon.Stop(ctx)
		cancel()
		if s.stopAttemptResults != nil {
			select {
			case s.stopAttemptResults <- err:
			default:
			}
		}
		if err == nil {
			return
		}
		var incomplete *DrainIncompleteError
		switch {
		case errors.As(err, &incomplete):
			slog.Warn("daemon stop incomplete; retaining completion owner for retry", "activeSessions", incomplete.ActiveSessions, "spawnReservations", incomplete.SpawnReservations)
		case !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled):
			slog.Warn("daemon stop failed; daemon remains draining", "err", err)
			return
		default:
			slog.Warn("daemon stop phase exceeded attempt deadline; retaining completion owner for retry", "err", err)
		}
		time.Sleep(retryDelay)
	}
}

func (s *Server) stopTimeouts() (attempt, retry time.Duration) {
	attempt, retry = s.stopAttemptTimeout, s.stopRetryDelay
	if attempt <= 0 {
		attempt = StopTimeout
	}
	if retry <= 0 {
		retry = time.Second
	}
	return attempt, retry
}

// handleDrain closes admission and waits for directly-owned sessions to finish.
//
// timeoutSeconds is an explicit terminate-after deadline: only a value > 0
// asks the daemon to stop the sessions still running once it elapses. A zero or
// missing value waits for as long as the sessions run and never terminates
// anything — there is no default deadline. The request context bounds only the
// response: a client that disconnects ends its own wait, the daemon stays
// draining, and no session is terminated on its account.
func (s *Server) handleDrain(w http.ResponseWriter, r *http.Request) {
	var body afclient.DaemonDrainRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSON(w, http.StatusBadRequest, &afclient.DaemonActionResponse{OK: false, Message: "invalid drain request: " + err.Error()})
		return
	}
	mode, err := NormalizeDrainMode(body.Mode)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, &afclient.DaemonActionResponse{OK: false, Message: err.Error()})
		return
	}
	if mode == afclient.DrainModeDirectOwned && body.TimeoutSeconds > 0 {
		writeJSON(w, http.StatusBadRequest, &afclient.DaemonActionResponse{
			OK:      false,
			Message: "direct_owned drain mode never terminates sessions and rejects timeoutSeconds > 0",
		})
		return
	}
	var terminateAfter time.Duration
	writeDeadline := time.Time{} // no deadline: the wait is as long as the sessions run
	if body.TimeoutSeconds > 0 {
		terminateAfter = time.Duration(body.TimeoutSeconds) * time.Second
		writeDeadline = time.Now().Add(terminateAfter + drainResponseWriteGrace)
	}
	_ = http.NewResponseController(w).SetWriteDeadline(writeDeadline)
	if err := s.daemon.DrainWithMode(r.Context(), mode, terminateAfter); errors.Is(err, errDaemonStopping) {
		writeJSON(w, http.StatusConflict, &afclient.DaemonActionResponse{OK: false, Message: "cannot drain: " + err.Error()})
		return
	} else if err != nil {
		writeJSON(w, http.StatusConflict, &afclient.DaemonActionResponse{OK: false, Message: "drain incomplete: " + err.Error()})
		return
	}
	message := "drained (no terminate deadline)"
	if mode == afclient.DrainModeDirectOwned {
		message = "drained direct-owned sessions"
	} else if terminateAfter > 0 {
		message = fmt.Sprintf("drained (timeout %s)", terminateAfter)
	}
	writeJSON(w, http.StatusOK, &afclient.DaemonActionResponse{OK: true, Message: message})
}

func (s *Server) handleUpdate(w http.ResponseWriter, r *http.Request) {
	var body afclient.DaemonUpdateRequest
	if r.Body != nil {
		dec := json.NewDecoder(io.LimitReader(r.Body, 65536))
		if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"ok":    false,
				"error": "invalid update request body: " + err.Error(),
			})
			return
		}
	}
	updateOpts := UpdateOptions{
		TargetVersion: body.TargetVersion,
		AllowRollback: body.AllowRollback,
		RollbackOverride: HeadlessRollbackOverride{
			Allow:          body.AllowStrandHeadless,
			StrandSessions: body.StrandHeadlessSessions,
		},
	}
	// The route crosses the durable preflight synchronously. A 2xx response may
	// say "update initiated" only after the exact planned-stop authorization is
	// already safe; an asynchronous preflight would let the caller race a swap or
	// service-manager action ahead of durability.
	attempt, err := s.daemon.beginUpdateWithOptions(r.Context(), false, updateOpts)
	if err != nil {
		var guardErr *HeadlessRollbackGuardError
		if errors.As(err, &guardErr) {
			slog.Warn("daemon update rollback guard refused",
				"targetVersion", guardErr.TargetVersion,
				"minVersion", guardErr.MinVersion,
				"liveSessions", guardErr.LiveSessions,
				"missingSessions", guardErr.MissingSessions,
				"overrideRequested", guardErr.OverrideRequested,
			)
			writeJSON(w, http.StatusConflict, map[string]any{
				"ok":              false,
				"error":           guardErr.Error(),
				"targetVersion":   guardErr.TargetVersion,
				"minVersion":      guardErr.MinVersion,
				"liveSessions":    guardErr.LiveSessions,
				"missingSessions": guardErr.MissingSessions,
			})
			return
		}
		writeRestartPreflightRefusal(w, err)
		return
	}
	updateCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Minute)
	go func() {
		defer cancel()
		if _, err := attempt.runWithOptions(updateCtx, updateOpts); err != nil {
			slog.Warn("daemon update failed; daemon remains draining", "err", err)
		}
	}()
	writeJSON(w, http.StatusOK, &afclient.DaemonActionResponse{OK: true, Message: "update initiated"})
}

func (s *Server) handleSetCapacity(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Key   string `json:"key"`
		Value string `json:"value"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, &afclient.SetCapacityResponse{
			OK: false, Message: "invalid body: " + err.Error(),
		})
		return
	}
	// The usage-count consent rides the same endpoint: `host set
	// usagePing.*` persists to daemon.yaml in the CLI and notifies the
	// running daemon here so the change takes effect without a
	// restart. The endpoint is a free-form string (not an integer),
	// so this branch runs before integer parsing.
	if strings.HasPrefix(body.Key, "usagePing.") {
		s.handleSetUsagePing(w, body.Key, body.Value)
		return
	}
	n, err := strconv.Atoi(body.Value)
	if err != nil || n < 0 {
		writeJSON(w, http.StatusBadRequest, &afclient.SetCapacityResponse{
			OK: false, Key: body.Key, Value: body.Value, Message: "value must be non-negative integer",
		})
		return
	}
	if body.Key == SessionScratchDeriveKey {
		if n > 1 {
			writeJSON(w, http.StatusBadRequest, &afclient.SetCapacityResponse{
				OK: false, Key: body.Key, Value: body.Value, Message: SessionScratchDeriveKey + " must be 0 or 1",
			})
			return
		}
		if !s.daemon.applySessionScratchDerive(n == 1) {
			writeJSON(w, http.StatusInternalServerError, &afclient.SetCapacityResponse{
				OK: false, Key: body.Key, Value: body.Value, Message: "daemon has no loaded config",
			})
			return
		}
		writeJSON(w, http.StatusOK, &afclient.SetCapacityResponse{
			OK: true, Key: body.Key, Value: body.Value, Message: "persisted; restart the daemon with drained work for it to take effect",
		})
		return
	}
	if _, ok := repoKeeperSetKeys[body.Key]; ok {
		if body.Key == "repoKeeper.enabled" && n > 1 {
			writeJSON(w, http.StatusBadRequest, &afclient.SetCapacityResponse{
				OK: false, Key: body.Key, Value: body.Value, Message: "repoKeeper.enabled must be 0 or 1",
			})
			return
		}
		if !s.daemon.applyRepoKeeperSet(body.Key, int64(n)) {
			writeJSON(w, http.StatusInternalServerError, &afclient.SetCapacityResponse{
				OK: false, Key: body.Key, Value: body.Value, Message: "daemon has no loaded config",
			})
			return
		}
		writeJSON(w, http.StatusOK, &afclient.SetCapacityResponse{
			OK: true, Key: body.Key, Value: body.Value, Message: "persisted; restart the daemon with drained work for it to take effect",
		})
		return
	}

	switch body.Key {
	case "capacity.poolMaxDiskGb":
		// Persist to in-memory config; the CLI also writes daemon.yaml directly.
		s.daemon.mu.Lock()
		if s.daemon.config != nil {
			s.daemon.config.Capacity.PoolMaxDiskGb = n
		}
		s.daemon.mu.Unlock()
	case "capacity.maxConcurrentSessions":
		s.daemon.mu.Lock()
		if s.daemon.config != nil {
			s.daemon.config.Capacity.MaxConcurrentSessions = n
		}
		spawner := s.daemon.Spawner()
		s.daemon.mu.Unlock()
		if spawner != nil {
			if err := spawner.SetMaxConcurrentSessions(n); err != nil {
				writeJSON(w, http.StatusBadRequest, &afclient.SetCapacityResponse{
					OK: false, Key: body.Key, Value: body.Value, Message: err.Error(),
				})
				return
			}
		}
	default:
		writeJSON(w, http.StatusBadRequest, &afclient.SetCapacityResponse{
			OK: false, Key: body.Key, Value: body.Value, Message: "unknown key",
		})
		return
	}

	writeJSON(w, http.StatusOK, &afclient.SetCapacityResponse{
		OK: true, Key: body.Key, Value: body.Value, Message: "applied",
	})
}

// handleSetUsagePing applies one usagePing.* key to the live config.
// The CLI already persisted the change to daemon.yaml; this mirrors it
// into memory so the scheduler loop picks it up without a restart.
// Disabling additionally cancels any queued attempt state.
func (s *Server) handleSetUsagePing(w http.ResponseWriter, key, value string) {
	switch key {
	case "usagePing.enabled":
		n, err := strconv.Atoi(value)
		if err != nil || (n != 0 && n != 1) {
			writeJSON(w, http.StatusBadRequest, &afclient.SetCapacityResponse{
				OK: false, Key: key, Value: value, Message: "usagePing.enabled must be 0 or 1",
			})
			return
		}
		if !s.daemon.applyUsagePingEnabled(n == 1) {
			writeJSON(w, http.StatusInternalServerError, &afclient.SetCapacityResponse{
				OK: false, Key: key, Value: value, Message: "daemon has no loaded config",
			})
			return
		}
		if n == 0 {
			cancelUsagePing(DefaultUsagePingStatePath())
		}
		writeJSON(w, http.StatusOK, &afclient.SetCapacityResponse{
			OK: true, Key: key, Value: value, Message: "applied",
		})
	case "usagePing.endpoint":
		endpoint := strings.TrimSpace(value)
		if endpoint != "" && !strings.HasPrefix(endpoint, "https://") {
			writeJSON(w, http.StatusBadRequest, &afclient.SetCapacityResponse{
				OK: false, Key: key, Value: value, Message: "usagePing.endpoint must be an https URL or empty",
			})
			return
		}
		if !s.daemon.applyUsagePingEndpoint(endpoint) {
			writeJSON(w, http.StatusInternalServerError, &afclient.SetCapacityResponse{
				OK: false, Key: key, Value: value, Message: "daemon has no loaded config",
			})
			return
		}
		writeJSON(w, http.StatusOK, &afclient.SetCapacityResponse{
			OK: true, Key: key, Value: value, Message: "applied",
		})
	default:
		writeJSON(w, http.StatusBadRequest, &afclient.SetCapacityResponse{
			OK: false, Key: key, Value: value, Message: "unknown key",
		})
	}
}

func (s *Server) handlePoolStats(w http.ResponseWriter, r *http.Request) {
	stats, err := s.poolStats(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, &afclient.WorkareaPoolStats{
			Members:   []afclient.WorkareaPoolMember{},
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		})
		return
	}
	redacted := redactPoolStats(stats)
	writeJSON(w, http.StatusOK, redacted)
}

func (s *Server) handlePoolEvict(w http.ResponseWriter, r *http.Request) {
	if s.daemon.opts.EvictHandler == nil {
		writeJSON(w, http.StatusNotImplemented, &afclient.EvictPoolResponse{
			Evicted: 0,
			Message: "pool eviction handler not wired (WorkareaProvider wiring pending)",
		})
		return
	}
	var req afclient.EvictPoolRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid body: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.RepoURL == "" {
		http.Error(w, "repoUrl is required", http.StatusBadRequest)
		return
	}
	resp, err := s.daemon.opts.EvictHandler.Evict(r.Context(), req)
	if err != nil {
		http.Error(w, "evict failed: "+err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// sessionUsagePath reports whether path targets a session usage
// update (/api/daemon/sessions/<id>/usage with a non-empty id) and
// returns the session id. The usage leaf is the one subroute a worker
// may call with its own session-scoped credential instead of the
// operator control token, so the auth dispatcher recognizes it before
// the mutating gate runs. Method matching stays with the callers:
// only POSTs take the session-scoped path.
func sessionUsagePath(path string) (string, bool) {
	const prefix = "/api/daemon/sessions/"
	tail, ok := strings.CutPrefix(path, prefix)
	if !ok {
		return "", false
	}
	id, ok := strings.CutSuffix(tail, "/usage")
	if !ok || id == "" || strings.Contains(id, "/") {
		return "", false
	}
	return id, true
}

// handleSessionSubrouteAuth is the registered prefix handler for
// /api/daemon/sessions/. It steers the usage leaf to its own
// session-scoped auth and holds every other leaf behind the control
// gate, so a worker's quota update never needs the operator token
// while stop and accept keep it.
func (s *Server) handleSessionSubrouteAuth(w http.ResponseWriter, r *http.Request) {
	if id, ok := sessionUsagePath(r.URL.Path); ok && r.Method == http.MethodPost {
		s.handleSessionUsage(w, r, id)
		return
	}
	// The runner reports its conversation with its own session credential,
	// like the usage leaf; reading the record stays behind the control gate.
	if id, ok := conversationPath(r.URL.Path, "conversation"); ok && r.Method == http.MethodPost {
		s.handleConversationCapture(w, r, id)
		return
	}
	s.requireControlAuth(s.handleSessionSubroute)(w, r)
}

// handleSessionSubroute multiplexes the per-session paths under the
// /api/daemon/sessions/ prefix:
//
//	GET  /api/daemon/sessions/<id>       → handleSessionDetail
//	POST /api/daemon/sessions/<id>/stop  → handleSessionStop
//	POST /api/daemon/sessions/<id>/usage → handleSessionUsage
//
// A single prefix handler is used because the stdlib mux only supports
// prefix matching pre-Go 1.22 in this codebase. The path tail is parsed
// here so each leaf handler sees a clean session id. The usage leaf
// only reaches this multiplexer for non-POST methods (a GET on the
// usage path answers 405 from the leaf); usage POSTs are steered to
// the leaf directly by handleSessionSubrouteAuth.
func (s *Server) handleSessionSubroute(w http.ResponseWriter, r *http.Request) {
	const prefix = "/api/daemon/sessions/"
	tail := strings.TrimPrefix(r.URL.Path, prefix)
	if id, ok := strings.CutSuffix(tail, "/stop"); ok {
		s.handleSessionStop(w, r, id)
		return
	}
	if id, ok := strings.CutSuffix(tail, "/move-stop"); ok {
		s.handleSessionMoveStop(w, r, id)
		return
	}
	if id, ok := strings.CutSuffix(tail, "/usage"); ok {
		s.handleSessionUsage(w, r, id)
		return
	}
	if id, ok := conversationPath(r.URL.Path, "conversation/diagnose"); ok {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleConversationDiagnose(w, r, id)
		return
	}
	if id, ok := conversationPath(r.URL.Path, "conversation"); ok {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.handleConversationRecord(w, r, id)
		return
	}
	if id, ok := conversationPath(r.URL.Path, "resume"); ok {
		s.handleSessionResume(w, r, id)
		return
	}
	s.handleSessionDetail(w, r, tail)
}

// sessionDetailAuthenticated reports whether r carries a credential that
// authorizes the full session-detail payload for id: the operator control
// token (or the local protected-operator alternative the mutating gate
// already honors), or the per-session read credential the daemon stated in
// the spawned worker's environment at accept time. An empty id never
// authenticates.
func (s *Server) sessionDetailAuthenticated(r *http.Request, id string) bool {
	if s.daemon == nil || id == "" {
		return false
	}
	mode, want := controlAuthState(s.daemon)
	if mode == controlAuthOpen {
		// Legacy open mode (tests, harnesses): no credential exists to
		// check, so the detail read stays available.
		return true
	}
	bearer := controlBearer(r)
	if bearer == "" {
		return false
	}
	if mode == controlAuthEnforced {
		if subtle.ConstantTimeCompare([]byte(bearer), []byte(want)) == 1 {
			return true
		}
		if local := s.daemon.localRuntime.Load(); local != nil && local.auth != nil &&
			local.auth.VerifyOperator(bearer) == nil {
			return true
		}
	}
	// controlAuthUnavailable falls through: no operator credential
	// exists to present, so only the per-session credential can pass.
	if store := s.daemon.sessionDetails; store != nil {
		return store.verifySessionReadToken(id, bearer)
	}
	return false
}

// handleSessionDetail handles GET /api/daemon/sessions/<id> — the
// detail endpoint a spawned `donmai agent run` process reads on startup
// to recover its full QueuedWork shape. Localhost-only (the daemon
// binds to 127.0.0.1); 404s on unknown ids; 405s on non-GET methods.
//
// The payload carries per-session credentials, so the read is gated:
// a caller presenting the operator control token (or the local
// protected-operator alternative) receives the full detail, while any
// other caller receives the same shape with every credential field
// cleared. Unknown ids 404 before either branch so the gate never
// confirms or denies the existence of a session it cannot name.
//
// (F.2.8 — daemon wire-up.)
func (s *Server) handleSessionDetail(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	if local := s.daemon.localRuntime.Load(); local != nil {
		projection, err := local.authenticate(r.Context(), id, localBearer(r))
		if err != nil {
			http.Error(w, "attempt authentication required", http.StatusUnauthorized)
			return
		}
		detail, err := local.detail(projection)
		if err != nil {
			http.Error(w, "local session detail is held for recovery", http.StatusServiceUnavailable)
			return
		}
		writeJSON(w, http.StatusOK, detail)
		return
	}
	detail, ok := s.daemon.SessionDetail(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error":     "session not found",
			"sessionId": id,
		})
		return
	}
	// The resume locator is projected onto a copy: detail is the session's own
	// stored value, and the endpoint must not mutate it.
	projected := *detail
	if key, found := s.daemon.sessionResumeKey(projected.SessionID, projected.OrganizationID); found {
		projected.ResumeKey = key
	}
	if status, found := s.daemon.launchingSessionStatus(projected.SessionID, projected.OrganizationID); found {
		projected.State = status.State
		projected.StatusReason = status.StatusReason
		projected.WorkspacePrep = status.WorkspacePrep
	}
	if !s.sessionDetailAuthenticated(r, id) {
		writeJSON(w, http.StatusOK, redactSessionDetail(&projected))
		return
	}
	writeJSON(w, http.StatusOK, &projected)
}

// handleSessionStop handles POST /api/daemon/sessions/<id>/stop — the
// deterministic per-session cancel route (Guard 3 hard out-of-band leg). A 200
// acknowledges an exact generation still owned by the daemon, including cleanup
// in progress; capacity is released asynchronously only after process-group
// reaping and synchronous Ended delivery. A 404 means the spawner is
// uninitialised, the ID was never present, or its generation was already
// released. The established JSON response shape and "stopped" message remain
// unchanged for wire compatibility. Returns 405 on non-POST methods.
// Localhost-only (the daemon binds to 127.0.0.1).
func (s *Server) handleSessionStop(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	if local := s.daemon.localRuntime.Load(); local != nil {
		if err := local.requestStop(r.Context(), id); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		s.daemon.StopSession(id)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "stop requested"})
		return
	}
	if !s.daemon.StopSession(id) {
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error":     "session not found",
			"sessionId": id,
		})
		return
	}
	writeJSON(w, http.StatusOK, &afclient.DaemonActionResponse{OK: true, Message: "stopped"})
}

// projectSessionLabels fills a listed session's display labels (issue
// identifier, stage, card) from its stored detail. The detail is read only
// when a label is missing; stage and card are copied, never aliased.
func projectSessionLabels(handle *SessionHandle, detailOf func(string) (*SessionDetail, bool)) {
	if handle.IssueIdentifier != "" && handle.Stage != nil && handle.Card != nil {
		return
	}
	detail, ok := detailOf(handle.SessionID)
	if !ok || detail == nil {
		return
	}
	if handle.IssueIdentifier == "" {
		handle.IssueIdentifier = detail.IssueIdentifier
	}
	labels := stagewire.Fields{Stage: detail.Stage, Card: detail.Card}.CloneFields()
	if handle.Stage == nil {
		handle.Stage = labels.Stage
	}
	if handle.Card == nil {
		handle.Card = labels.Card
	}
}

// handleSessions multiplexes GET (list active sessions) and POST (accept work).
func (s *Server) handleSessions(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		handles := s.daemon.ActiveSessions()
		// The inbound spec a session runs under may resolve to an
		// operator-configured repository URL carrying embedded
		// credentials. The list is display-only (cloning reads the
		// credentialed detail), so serve the redacted form.
		for i := range handles {
			handles[i].Repository = redactRepositoryURL(handles[i].Repository)
			// The issue identifier, stage and card are known from
			// admission, before the runner writes any state; project them
			// so a local reader can label the session from the start.
			projectSessionLabels(&handles[i], s.daemon.SessionDetail)
		}
		writeJSON(w, http.StatusOK, handles)
	case http.MethodPost:
		if s.daemon.localRuntime.Load() != nil {
			http.Error(w, "local work must enter through authenticated issue intake", http.StatusForbidden)
			return
		}
		var spec SessionSpec
		if err := json.NewDecoder(r.Body).Decode(&spec); err != nil {
			http.Error(w, "invalid body: "+err.Error(), http.StatusBadRequest)
			return
		}
		handle, err := s.daemon.AcceptWork(spec)
		if err != nil {
			var drainErr *DirectOwnedDrainAdmissionError
			if errors.As(err, &drainErr) {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{
					"error":     drainErr.Error(),
					"code":      "direct_owned_drain_active",
					"retryable": true,
				})
				return
			}
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusAccepted, handle)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleHeartbeat(w http.ResponseWriter, _ *http.Request) {
	heartbeat := s.daemon.heartbeatService()
	if heartbeat == nil {
		writeJSON(w, http.StatusOK, &HeartbeatPayload{})
		return
	}
	last := heartbeat.LastPayload()
	// The allowlist projects operator-configured repository URLs, which
	// may carry embedded credentials. The serving copy is userinfo-
	// redacted; the heartbeat's stored payload (also POSTed upstream)
	// is never rewritten.
	if last.Allowlist != nil {
		redacted := make([]ProjectAllowlistEntry, len(last.Allowlist))
		copy(redacted, last.Allowlist)
		for i := range redacted {
			redacted[i].Repository = redactRepositoryURL(redacted[i].Repository)
		}
		last.Allowlist = redacted
	}
	writeJSON(w, http.StatusOK, &last)
}

func (s *Server) handleDoctor(w http.ResponseWriter, _ *http.Request) {
	cfg := s.daemon.Config()
	heartbeat := s.daemon.heartbeatService()
	report := map[string]any{
		"state":           string(s.daemon.State()),
		"version":         Version,
		"configLoaded":    cfg != nil,
		"machineId":       safeMachineID(cfg),
		"workerId":        s.daemon.WorkerID(),
		"projectCount":    safeProjectsLen(cfg),
		"orchestratorUrl": safeOrchestratorURL(cfg),
		"heartbeat":       heartbeat != nil && heartbeat.IsRunning(),
		"sessionShim":     s.daemon.SessionShimDiagnostics(),
		"timestamp":       time.Now().UTC().Format(time.RFC3339),
	}
	if priority := daemonProcessPriorityStatus(); priority != nil {
		report["processPriority"] = priority
	}
	report["confinement"] = confinementStatus()
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func (s *Server) poolStats(ctx context.Context) (*afclient.WorkareaPoolStats, error) {
	if s.daemon.opts.PoolStatsProvider == nil {
		return &afclient.WorkareaPoolStats{
			Members:   []afclient.WorkareaPoolMember{},
			Timestamp: time.Now().UTC().Format(time.RFC3339),
		}, nil
	}
	return s.daemon.opts.PoolStatsProvider.Stats(ctx)
}

// ── helpers ───────────────────────────────────────────────────────────────

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func mapState(s State) afclient.DaemonStatus {
	switch s {
	case StateRunning:
		return afclient.DaemonReady
	case StateStarting, StateRecovering:
		return afclient.DaemonDraining
	case StatePaused:
		return afclient.DaemonPaused
	case StateDraining:
		return afclient.DaemonDraining
	case StateUpdating:
		return afclient.DaemonUpdating
	case StateStopped:
		return afclient.DaemonStopped
	default:
		return afclient.DaemonStopped
	}
}

// daemonStatus is the source of truth for status reporting. It composes
// `mapState(d.State())` with the spawner's `IsAccepting()` flag so the
// reported status can never claim `ready` while the spawner is silently
// NACKing every claim with "not accepting new work (paused or draining)".
//
// The two sources can diverge because Drain() flips spawner.accepting
// directly without going through Daemon.Pause(); a paused-then-resumed
// state restoration that forgets to resume the spawner used to leave
// `d.state == Running` and `spawner.accepting == false` indefinitely
// (precedent: post-auto-update on a 24h-uptime daemon, May 2026).
func daemonStatus(d *Daemon) afclient.DaemonStatus {
	state := mapState(d.State())
	if state != afclient.DaemonReady {
		return state
	}
	if spawner := d.Spawner(); spawner != nil && !spawner.IsAccepting() {
		// Spawner won't take work — the closest honest state is "paused".
		// Don't synthesise a new status code; reuse the existing one
		// callers already know how to render.
		return afclient.DaemonPaused
	}
	return state
}

func countActive(d *Daemon) int { return d.spawnerActiveCount() }

func safeMachineID(c *Config) string {
	if c == nil {
		return ""
	}
	return c.Machine.ID
}

func safeRegion(c *Config) string {
	if c == nil {
		return ""
	}
	return c.Machine.Region
}

func safeMaxSessions(c *Config) int {
	if c == nil {
		return 0
	}
	return c.Capacity.MaxConcurrentSessions
}

func safeMaxVCPU(c *Config) int {
	if c == nil {
		return 0
	}
	return c.Capacity.MaxVCpuPerSession
}

func safeMaxMem(c *Config) int {
	if c == nil {
		return 0
	}
	return c.Capacity.MaxMemoryMbPerSession
}

func safeReservedVCPU(c *Config) int {
	if c == nil {
		return 0
	}
	return c.Capacity.ReservedForSystem.VCpu
}

func safeReservedMem(c *Config) int {
	if c == nil {
		return 0
	}
	return c.Capacity.ReservedForSystem.MemoryMb
}

func safeProjectsLen(c *Config) int {
	if c == nil {
		return 0
	}
	return len(c.EffectiveEnabledProjectIDs())
}

func safeEnabledProjectIDs(c *Config) []string {
	if c == nil {
		return nil
	}
	return c.EffectiveEnabledProjectIDs()
}

func appliedProjectIDs(d *Daemon, c *Config) []string {
	if d != nil {
		if spawner := d.Spawner(); spawner != nil {
			return spawner.AllEnabledProjectIDs()
		}
	}
	if c == nil {
		return nil
	}
	return c.EffectiveEnabledProjectIDs()
}

func safeOrchestratorURL(c *Config) string {
	if c == nil {
		return ""
	}
	// Served on the credential-free doctor route: an operator-configured
	// URL with a user:token@ authority is served userinfo-redacted.
	return redactRepositoryURL(c.Orchestrator.URL)
}

// safeProjectRepos routes the allowlist through redactRepositoryURLs so
// the served list has exactly one redaction point: every future caller
// that needs the same shape reuses this helper instead of growing a
// second list path.
func safeProjectRepos(c *Config) []string {
	if c == nil {
		return nil
	}
	projects := c.EffectiveProjectConfigs()
	if len(projects) == 0 {
		return nil
	}
	raw := make([]string, 0, len(projects))
	for _, p := range projects {
		raw = append(raw, p.Repository)
	}
	return redactRepositoryURLs(raw)
}

// redactPoolStats returns a copy of stats with embedded credentials
// dropped from every pool member repository URL. The snapshot may come
// from a downstream provider the daemon does not control, so the
// redaction happens here, at the serving boundary. The copy keeps the
// provider's snapshot untouched: a provider returning a shared or cached
// pointer must never have its live state rewritten, and concurrent reads
// must not race on the same backing array.
func redactPoolStats(stats *afclient.WorkareaPoolStats) *afclient.WorkareaPoolStats {
	if stats == nil {
		return nil
	}
	out := *stats
	if stats.Members != nil {
		out.Members = make([]afclient.WorkareaPoolMember, len(stats.Members))
		copy(out.Members, stats.Members)
		for i := range out.Members {
			out.Members[i].Repository = redactRepositoryURL(out.Members[i].Repository)
		}
	}
	return &out
}

// buildRegistrationStats summarises the daemon's registration / heartbeat /
// poll subsystem state for DaemonStatsResponse. Returns nil when no
// heartbeat has been started (e.g. SkipRegistration mode).
func buildRegistrationStats(d *Daemon) *afclient.DaemonRegistrationStats {
	stats := &afclient.DaemonRegistrationStats{}
	if d == nil {
		return stats
	}
	if heartbeat := d.heartbeatService(); heartbeat != nil {
		stats.HeartbeatRunning = heartbeat.IsRunning()
		last := heartbeat.LastPayload()
		stats.LastHeartbeatAt = last.SentAt
		if last.Status != "" {
			stats.Status = string(last.Status)
		}
	}
	if d.poller != nil {
		stats.PollRunning = d.poller.IsRunning()
	}
	if stats.Status == "" {
		// Derive a reasonable fallback so consumers always see something.
		switch d.State() {
		case StateRunning:
			if d.WorkerID() == "" {
				stats.Status = "unregistered"
			} else {
				stats.Status = "idle"
			}
		case StateDraining:
			stats.Status = "draining"
		case StatePaused:
			stats.Status = "paused"
		default:
			stats.Status = string(d.State())
		}
	}
	// Mirror `daemonStatus()`: when the spawner won't accept work, surface
	// "paused" regardless of where the upstream status came from
	// (heartbeat-reported `idle` or `running`, or the fallback above).
	// Same divergence root cause — Drain() flips spawner.accepting
	// directly without going through Daemon.Pause(), and a forgotten
	// Resume after restore-to-Running used to leave operators staring at
	// `idle` while every claim NACKed.
	if spawner := d.Spawner(); spawner != nil && !spawner.IsAccepting() {
		switch stats.Status {
		case "idle", "busy", "running", string(RegistrationDraining):
			// keep "draining" — it's a more specific true statement.
			if stats.Status != string(RegistrationDraining) {
				stats.Status = "paused"
			}
		}
	}
	return stats
}
