package codesurvival

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/internal/paniclog"
	"github.com/RenseiAI/donmai/tempown"
)

// ClaimTimeout is the time the daemon allows for queueing and running a scan,
// and the longest run time that can be configured. It fits in the one-hour claim.
const ClaimTimeout = 50 * time.Minute

const runTimeoutEnv = "DONMAI_CODE_SURVIVAL_RUN_TIMEOUT"

// resultPostTimeout bounds the result POST within the scan deadline.
const resultPostTimeout = 30 * time.Second

// Workarea is an acquired, isolated clone destination on the box's filesystem.
// The executor clones into Path and calls Release when done; Release(destroy)
// scrubs the credential by removing the worktree (the credential lives only in
// the clone URL / git remote config, never elsewhere).
type Workarea struct {
	// Path is the absolute directory the repo is cloned into.
	Path string
	// Release tears the workarea down (rm -rf), scrubbing the credential. Called
	// best-effort in a defer; must tolerate being called once.
	Release func()
}

// WorkareaProvider acquires an isolated workarea for a scan. The default
// provider uses tempown.MkdirTemp + os.RemoveAll; tests inject a stub.
type WorkareaProvider func() (Workarea, error)

// defaultWorkareaProvider creates a fresh temp dir under the OS temp root and
// returns a Release that removes it.
func defaultWorkareaProvider() (Workarea, error) {
	dir, err := tempown.MkdirTemp("", tempown.PrefixCodeSurvival)
	if err != nil {
		return Workarea{}, fmt.Errorf("codesurvival: acquire workarea: %w", err)
	}
	return Workarea{
		Path:    dir,
		Release: func() { _ = os.RemoveAll(dir) },
	}, nil
}

// Executor runs code-survival scans. Build via NewExecutor. Safe for concurrent
// use across batch items: every method holds only per-call state.
type Executor struct {
	git           gitRunner
	workareas     WorkareaProvider
	httpClient    *http.Client
	logger        *slog.Logger
	workerVersion string
	returnErrors  bool
	runTimeout    time.Duration
	// poolProviderID stamps ScanExecutorInfo.poolProviderId (e.g. "e2b",
	// "local"). Empty falls back to "unknown".
	poolProviderID string
	// tsRunner runs the baked ts-morph reachability subprocess (RW4). Defaults to
	// execTSRunner; tests inject a golden-fixture runner.
	tsRunner tsRunner
	// wCold is the soft down-weight applied to cold surviving lines (RW4). 0
	// falls back to defaultWCold (0.25). A future batch-item override threads
	// through here.
	wCold float64
	// goReachability lets tests stub the (expensive, filesystem-bound) Go pass.
	// nil falls back to analyzeGoReachability.
	goReachability func(ctx context.Context, log *slog.Logger, repoPath string, survivingByFile map[string][]int) reachabilityResult
	goVersions     func(ctx context.Context, dir string, loaded bool, selected string) (host, scanner string)
	// now is injectable for deterministic tests.
	now func() time.Time
}

// Options configures NewExecutor.
type Options struct {
	// GitRunner overrides the default exec.CommandContext("git", …) runner.
	GitRunner gitRunner
	// WorkareaProvider overrides the default temp-dir provider.
	WorkareaProvider WorkareaProvider
	// HTTPClient overrides http.DefaultClient for the result POST.
	HTTPClient *http.Client
	// Logger overrides slog.Default().
	Logger *slog.Logger
	// CallerLogsFailures hands diagnostics to the caller as one error per
	// incomplete job, including skipped scans and failed result delivery.
	CallerLogsFailures bool
	// WorkerVersion stamps ScanExecutorInfo.workerVersion.
	WorkerVersion string
	// PoolProviderID stamps ScanExecutorInfo.poolProviderId.
	PoolProviderID string
	// TSRunner overrides the default ts-morph subprocess runner (RW4 tests).
	TSRunner tsRunner
	// WCold overrides the default cold-line down-weight (0.25).
	WCold float64
	// GoReachability overrides the default Go reachability pass (RW4 tests).
	GoReachability func(ctx context.Context, log *slog.Logger, repoPath string, survivingByFile map[string][]int) reachabilityResult
}

// NewExecutor constructs an Executor, filling in production defaults for any
// nil collaborator.
func NewExecutor(opts Options) *Executor {
	e := &Executor{
		git:            opts.GitRunner,
		workareas:      opts.WorkareaProvider,
		httpClient:     opts.HTTPClient,
		logger:         opts.Logger,
		workerVersion:  opts.WorkerVersion,
		returnErrors:   opts.CallerLogsFailures,
		poolProviderID: opts.PoolProviderID,
		tsRunner:       opts.TSRunner,
		wCold:          opts.WCold,
		goReachability: opts.GoReachability,
		goVersions: func(ctx context.Context, dir string, loaded bool, selected string) (string, string) {
			if selected == "" {
				// The limit only stops a go command that hangs.
				selected = goToolchainVersion(ctx, dir, loaded, 10*time.Second)
			}
			return selected, runtime.Version()
		},
		now: time.Now,
	}
	if e.git == nil {
		e.git = execGitRunner{}
	}
	if e.workareas == nil {
		e.workareas = defaultWorkareaProvider
	}
	if e.httpClient == nil {
		e.httpClient = http.DefaultClient
	}
	if e.logger == nil {
		e.logger = slog.Default()
	}
	if e.workerVersion == "" {
		e.workerVersion = "dev"
	}
	if e.poolProviderID == "" {
		e.poolProviderID = "unknown"
	}
	if e.tsRunner == nil {
		e.tsRunner = execTSRunner{}
	}
	if e.wCold <= 0 {
		e.wCold = defaultWCold
	}
	if e.goReachability == nil {
		e.goReachability = analyzeGoReachability
	}
	// Leave the daemon time for three serial runs within one claim.
	e.runTimeout = 15 * time.Minute
	if raw := os.Getenv(runTimeoutEnv); raw != "" {
		if d, err := time.ParseDuration(raw); err == nil && d > 0 && d <= ClaimTimeout {
			e.runTimeout = d
		} else {
			e.logger.Warn("code-survival: invalid "+runTimeoutEnv+", using the default", "default", e.runTimeout, "maximum", ClaimTimeout)
		}
	}
	return e
}

// Handle rejects invalid claims and returns attempt errors without posting.
// By default it logs delivery failures and returns nil after attempting to
// post. CallerLogsFailures hands incomplete outcomes to the caller for logging.
// Every scan runs under the configured run time, whoever starts it.
func (e *Executor) Handle(parent context.Context, item BatchWorkItem) (err error) {
	ctx, cancel := context.WithTimeout(parent, e.runTimeout)
	defer cancel()
	var diagnostic string
	defer func() {
		if v := recover(); v != nil {
			err = fmt.Errorf("codesurvival: %w", paniclog.Error(v))
		}
		if err != nil && diagnostic != "" {
			err = fmt.Errorf("%w (reachability: %s)", err, diagnostic)
		}
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() != nil && parent.Err() == nil {
			err = fmt.Errorf("%w; the scan used its %s, set %s to allow up to %s", err, e.runTimeout, runTimeoutEnv, ClaimTimeout)
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	// In caller-logged mode emit only the final outcome, after delivery.
	log := e.logger
	if e.returnErrors {
		log = slog.New(slog.DiscardHandler)
	}
	log = log.With(
		"batchJobId", item.BatchJobID,
		"workType", item.WorkType,
		"attributionId", item.AttributionID,
		"checkpoint", item.Checkpoint,
		"prRepo", item.PRRepo,
		"prNumber", item.PRNumber,
	)

	// Reject an unknown contract major before doing any work.
	if item.ContractVersion != CodeSurvivalContractVersion {
		log.Warn("code-survival: contract version mismatch; rejecting",
			"itemVersion", item.ContractVersion, "workerVersion", CodeSurvivalContractVersion)
		return fmt.Errorf("codesurvival: unsupported contract version %d (worker speaks %d)",
			item.ContractVersion, CodeSurvivalContractVersion)
	}

	// (a) Re-verify the JWT org claim (cross-tenant guard). Reject + audit on
	// mismatch; never clone.
	if err := verifyOrgClaim(item.ResultAuth, item.OrgID); err != nil {
		log.Warn("code-survival: org claim re-verification failed; rejecting (cross-tenant guard)",
			"orgId", item.OrgID, "err", err)
		return fmt.Errorf("codesurvival: org claim rejected: %w", err)
	}

	res, scanErr := e.scan(ctx, log, item, &diagnostic)

	// Cancellation can interrupt any stage, including workarea cleanup.
	if err := ctx.Err(); err != nil {
		return err
	}
	if scanErr != nil {
		return scanErr
	}
	incomplete := res.Status == StatusSkipped || res.Status == StatusFailed
	detail := ""
	if res.SkipReason != nil {
		detail = fmt.Sprintf(" (scan %s: %s)", res.Status, *res.SkipReason)
	}
	if err := e.postResult(ctx, log, item, res); err != nil {
		// Transport errors can include the result address.
		if cause := ctx.Err(); cause != nil {
			return fmt.Errorf("codesurvival: result POST interrupted%s: %w", detail, cause)
		}
		if e.returnErrors {
			return fmt.Errorf("codesurvival: result POST failed%s", detail)
		}
		log.Warn("code-survival: result POST failed (non-fatal)" + detail)
		return nil
	}
	if e.returnErrors {
		if incomplete {
			if res.SkipReason != nil {
				return fmt.Errorf("codesurvival: scan %s: %s", res.Status, *res.SkipReason)
			}
			return fmt.Errorf("codesurvival: scan %s", res.Status)
		}
		outcome := completionLogger(e.logger, res, diagnostic)
		outcome.Info("code-survival: scan complete", "batchJobId", item.BatchJobID, "status", res.Status)
	}
	return nil
}

func completionLogger(log *slog.Logger, res CodeSurvivalScanResult, diagnostic string) *slog.Logger {
	if diagnostic != "" {
		log = log.With("reachability", diagnostic)
	}
	if res.SkipReason == nil {
		return log
	}
	log = log.With("reason", *res.SkipReason)
	if *res.SkipReason == SkipGoNewerThanScanner {
		tc := res.Executor.Toolchains
		log = log.With("guidance", fmt.Sprintf("this host uses Go %s, this program was built with Go %s, so the Go analysis was not possible; use a release built with Go %s or newer.", tc.Go, tc.GoScanner, tc.Go))
	}
	return log
}

// Any posted result closes the check. Return attempt failures separately.
func (e *Executor) scan(ctx context.Context, log *slog.Logger, item BatchWorkItem, diagnostic *string) (CodeSurvivalScanResult, error) {
	base := e.baseResult(ctx, item)
	if ctx.Err() != nil {
		return base, nil
	}

	// (b) Acquire workarea + clone the repo deep enough to reach mergeSha.
	wa, err := e.workareas()
	if err != nil {
		return base, errors.New("codesurvival: workarea_failed")
	}
	// (f) Scrub credential + release workarea on every exit path.
	defer wa.Release()

	if item.GitCredential.CloneURL == "" {
		log.Warn("code-survival: missing clone url; skipping", "skipReason", SkipRepoGone)
		base.Status = StatusSkipped
		base.SkipReason = ptr(SkipRepoGone)
		return base, nil
	}

	if err := e.clone(ctx, wa.Path, item.GitCredential.CloneURL); err != nil {
		if ctx.Err() != nil {
			return base, nil
		}
		if !errors.Is(err, errRepoGone) {
			return base, err
		}
		log.Warn("code-survival: clone failed; skipping", "skipReason", SkipRepoGone)
		base.Status = StatusSkipped
		base.SkipReason = ptr(SkipRepoGone)
		return base, nil
	}

	// Scrub the credential from the cloned remote so it never lingers on disk
	// for the duration of the (potentially slow) blame pass. The injected token
	// lives in the remote URL written by `git clone`; rewrite it to the bare
	// HTTPS URL. Best-effort — Release() still rm -rf's the whole tree.
	e.scrubRemoteCredential(ctx, log, wa.Path, item.PRRepo)

	// Git accepts some empty HTTP responses as a successful empty clone.
	head, err := e.git.run(ctx, wa.Path, "rev-parse", "HEAD")
	if errors.Is(err, errGitInterrupted) {
		return base, errGitInterrupted
	}
	if err != nil || strings.TrimSpace(head) == "" {
		return base, errors.New("codesurvival: empty_clone")
	}
	base.HeadSha = strings.TrimSpace(head)

	// Verify the clone can actually reach mergeSha. A force-push / rewrite /
	// too-shallow clone trips shallow_history.
	if _, err := e.git.run(ctx, wa.Path, "cat-file", "-e", item.MergeSha+"^{commit}"); err != nil {
		if ctx.Err() != nil {
			return base, nil
		}
		if errors.Is(err, errGitInterrupted) {
			return base, errGitInterrupted
		}
		log.Warn("code-survival: merge sha unreachable; skipping",
			"skipReason", SkipShallowHistory, "mergeSha", item.MergeSha)
		base.Status = StatusSkipped
		base.SkipReason = ptr(SkipShallowHistory)
		return base, nil
	}

	// (c) diff-tree + blame survival pass.
	scan := scanPrSurvival(ctx, e.git, wa.Path, item.MergeSha)
	if ctx.Err() != nil {
		return base, nil
	}
	if scan.interrupted {
		return base, errGitInterrupted
	}
	if scan.diffTreeFailed {
		// diff-tree could not list the merge's files even though cat-file said
		// the commit exists — treat as shallow/rewritten history.
		log.Warn("code-survival: diff-tree failed; skipping",
			"skipReason", SkipShallowHistory, "err", scan.errorMessage)
		base.Status = StatusSkipped
		base.SkipReason = ptr(SkipShallowHistory)
		return base, nil
	}

	// (d) compute survival rate via the ported computeSurvivalRate.
	rate := computeSurvivalRate(survivalRateInput{
		linesTotalAtMerge: scan.linesTotalAtMerge,
		linesSurviving:    scan.linesSurviving,
	})
	base.Survival = ScanSurvival{
		LinesTotalAtMerge: rate.linesTotalAtMerge,
		LinesSurviving:    rate.linesSurviving,
		SurvivalRatePct:   rate.survivalRatePct,
	}
	base.Status = scan.status

	// (RW4) Reachability / hot-path weighting. Runs ON TOP of survival, over the
	// SAME clone. NEVER hard-fails survival: any degradation collapses to
	// status:partial + hotWeighted=null with survival preserved intact.
	*diagnostic = e.applyReachability(ctx, log, &base, wa.Path, scan.survivingByFile)
	if ctx.Err() != nil {
		return base, nil
	}

	completionLogger(log, base, *diagnostic).Info("code-survival: scan complete",
		"status", base.Status,
		"linesTotalAtMerge", base.Survival.LinesTotalAtMerge,
		"linesSurviving", base.Survival.LinesSurviving,
		"filesScanned", len(scan.filesScanned),
		"filesMissing", len(scan.filesMissing),
		"hotWeighted", base.HotWeighted != nil,
		"perSymbol", len(base.PerSymbol),
	)
	return base, nil
}

// Recover at the pass boundary so a panic cannot prevent version reporting
// or hide the result of the other pass.
func runReachabilityPass(run func() reachabilityResult) (result reachabilityResult) {
	defer func() {
		if v := recover(); v != nil {
			result = reachabilityResult{partial: true, diagnostic: paniclog.Error(v).Error()}
		}
		if result.partial && result.reason == "" {
			result.reason = SkipReachabilityError
		}
	}()
	return run()
}

// applyReachability runs the per-language reachability passes over the clone,
// classifies the surviving lines, and populates base.HotWeighted + base.PerSymbol.
//
// Mixed-language PRs (both .go and .ts present) run BOTH passes; classification
// unions them per file. Graceful degradation contract:
//   - If survival already produced no surviving lines, there is nothing to weight
//     — leave hotWeighted=null/perSymbol=[] and do not downgrade an OK survival.
//   - If ANY relevant pass degraded (toolchain absent, timeout, crash, parse
//     fail, partial), the result is status:partial + hotWeighted=null +
//     perSymbol=[]. Survival counts are untouched.
//   - Reachability NEVER sets status:failed; survival owns hard-fail (RW3).
func (e *Executor) applyReachability(ctx context.Context, log *slog.Logger, base *CodeSurvivalScanResult, repoPath string, survivingByFile map[string][]int) (diagnostic string) {
	defer func() {
		if v := recover(); v != nil {
			base.Status = StatusPartial
			base.SkipReason = ptr(SkipReachabilityError)
			base.HotWeighted = nil
			base.PerSymbol = []ScanSymbolBreakdown{}
			diagnostic = paniclog.Error(v).Error()
		}
	}()
	var gr, tr reachabilityResult
	hasGo := len(goFiles(survivingByFile)) > 0
	if hasGo {
		gr = runReachabilityPass(func() reachabilityResult {
			return e.goReachability(ctx, log, repoPath, survivingByFile)
		})
	}

	host, scanner := e.goVersions(ctx, repoPath, gr.loadedGo, gr.goVersion)
	tc := &base.Executor.Toolchains
	tc.Go = strings.TrimPrefix(host, "go")
	tc.GoScanner = strings.TrimPrefix(scanner, "go")
	tc.Node = nodeToolchainVersion(ctx)
	if gr.partial && gr.sourceRejected && newerGo(host, scanner) {
		gr.reason = SkipGoNewerThanScanner
	}
	if len(survivingByFile) == 0 {
		return ""
	}
	if len(tsFiles(survivingByFile)) > 0 {
		tr = runReachabilityPass(func() reachabilityResult {
			return analyzeTSReachability(ctx, log, e.tsRunner, repoPath, survivingByFile)
		})
	} else if !hasGo {
		base.Status = StatusPartial
		base.SkipReason = ptr(SkipLanguageNotSupported)
		return ""
	}

	diagnostic = gr.diagnostic
	if tr.diagnostic != "" {
		diagnostic = strings.TrimSpace(diagnostic + " " + tr.diagnostic)
	}
	// A failed pass takes precedence over a successful but broader analysis.
	switch {
	case gr.partial:
		base.SkipReason = ptr(gr.reason)
		if tr.partial {
			diagnostic = strings.TrimSpace(diagnostic + " ts: " + string(tr.reason))
		}
	case tr.partial:
		base.SkipReason = ptr(tr.reason)
	case gr.reason != "":
		base.SkipReason = ptr(gr.reason)
	}
	if gr.partial || tr.partial {
		// Survival preserved; reachability is best-effort and degraded.
		log.Info("code-survival: reachability degraded; reporting partial with survival intact")
		base.Status = StatusPartial
		base.HotWeighted = nil
		base.PerSymbol = []ScanSymbolBreakdown{}
		return
	}

	cls := classifySurvivingLines(survivingByFile, gr, tr)
	hw := computeHotWeighted(cls, base.Survival.LinesTotalAtMerge, e.wCold)
	base.HotWeighted = &hw
	base.PerSymbol = cls.perSymbol
	if base.PerSymbol == nil {
		base.PerSymbol = []ScanSymbolBreakdown{}
	}
	// Reachability succeeded: a pure-survival OK stays OK (status already set by
	// the survival pass; reachability success never downgrades it).
	return diagnostic
}

// baseResult builds the result skeleton shared by every exit path: the contract
// version, echoed identifiers, RW3-null reachability fields, an empty (never
// nil) perSymbol slice, and executor info.
func (e *Executor) baseResult(ctx context.Context, item BatchWorkItem) CodeSurvivalScanResult {
	gitVer := ""
	if v, err := e.git.run(ctx, "", "--version"); err == nil {
		gitVer = strings.TrimSpace(strings.TrimPrefix(v, "git version "))
	}
	return CodeSurvivalScanResult{
		ContractVersion: CodeSurvivalContractVersion,
		AttributionID:   item.AttributionID,
		Checkpoint:      item.Checkpoint,
		MergeSha:        item.MergeSha,
		HeadSha:         "",
		Status:          StatusFailed, // overwritten on success/skip
		SkipReason:      nil,
		Survival:        ScanSurvival{},
		HotWeighted:     nil,                     // populated by RW4 applyReachability on success
		PerSymbol:       []ScanSymbolBreakdown{}, // never nil → serializes as []
		Provider:        nil,                     // not yet attributed
		WorkType:        nil,                     // not yet attributed
		Executor: ScanExecutorInfo{
			PoolProviderID: e.poolProviderID,
			WorkerVersion:  e.workerVersion,
			Toolchains:     ScanToolchains{Git: gitVer},
		},
	}
}

// clone clones cloneURL into dst deep enough to reach the merge SHA. It does
// NOT use --depth 1 (the merge SHA must be reachable; the merge parent's blame
// must resolve). Mirrors the in-box clone path: the credential is
// already injected into cloneURL by the platform at dispatch.
func (e *Executor) clone(ctx context.Context, dst, cloneURL string) error {
	// Full-history clone (no --depth) so `git blame <mergeSha>` and the merge's
	// ancestry resolve. A bandwidth optimisation (--shallow-since / partial
	// clone) is a future tuning knob; correctness first.
	out, err := e.git.run(ctx, "", "clone", cloneURL, dst)
	if err == nil {
		return nil
	}
	return cloneFailure(out, err)
}

var errRepoGone = errors.New("codesurvival: repo_gone")

// Trust only Git's final diagnostic. Remote text can echo repository names,
// and Git can omit the response body that explains a temporary 403.
func cloneFailure(out string, err error) error {
	if errors.Is(err, exec.ErrNotFound) {
		return errors.New("codesurvival: git_missing")
	}
	if out == "" {
		out = err.Error()
	}
	out = strings.ToLower(strings.TrimSpace(out))
	last := out[strings.LastIndexByte(out, '\n')+1:]
	switch {
	case strings.HasSuffix(last, "returned error: 403"):
		return errors.New("codesurvival: forbidden")
	case strings.HasSuffix(last, "returned error: 429"):
		return errors.New("codesurvival: rate_limited")
	case strings.HasPrefix(last, "fatal: authentication failed"), strings.HasSuffix(last, "returned error: 401"):
		return errors.New("codesurvival: authentication_failed")
	case last == "fatal: repository not found",
		strings.HasPrefix(last, "fatal: repository '") && strings.HasSuffix(last, "' not found"),
		strings.HasPrefix(last, "fatal: unable to access '") &&
			strings.HasSuffix(last, "': the requested url returned error: 404"):
		return errRepoGone
	default:
		return errors.New("codesurvival: clone_failed")
	}
}

// scrubRemoteCredential rewrites the origin remote URL to the credential-free
// HTTPS form so the injected token does not linger in .git/config during the
// blame pass. Best-effort — the workarea Release() rm -rf is the hard scrub.
func (e *Executor) scrubRemoteCredential(ctx context.Context, log *slog.Logger, repoPath, prRepo string) {
	if prRepo == "" {
		return
	}
	bare := "https://github.com/" + prRepo + ".git"
	if _, err := e.git.run(ctx, repoPath, "remote", "set-url", "origin", bare); err != nil {
		log.Debug("code-survival: remote credential scrub failed (non-fatal)")
	}
}

// postResult POSTs the CodeSurvivalScanResult to item.ResultEndpoint with
// item.ResultAuth as the bearer token.
func (e *Executor) postResult(parentCtx context.Context, log *slog.Logger, item BatchWorkItem, res CodeSurvivalScanResult) error {
	if item.ResultEndpoint == "" {
		return errors.New("codesurvival: no result endpoint")
	}
	payload, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("marshal result: %w", err)
	}

	ctx, cancel := context.WithTimeout(parentCtx, resultPostTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, item.ResultEndpoint, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimPrefix(item.ResultAuth, "Bearer "))

	resp, err := e.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("POST: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode >= 300 {
		return fmt.Errorf("non-2xx: %d", resp.StatusCode)
	}
	log.Debug("code-survival: result posted", "status", string(res.Status))
	return nil
}

// ptr returns a pointer to v. Used for the nullable contract fields.
func ptr[T any](v T) *T { return &v }
