package runner

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/diagnostic"
	"github.com/RenseiAI/donmai/internal/gitexec"
	"github.com/RenseiAI/donmai/prompt"
	runtimeenv "github.com/RenseiAI/donmai/runtime/env"
	"github.com/RenseiAI/donmai/runtime/harnessstate"
	"github.com/RenseiAI/donmai/runtime/workarea"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

// ErrContinuePullRequestDiverged marks a continue-mode push the remote
// refused as a non-fast-forward: the pull request's head moved after
// dispatch, so pushing the session's commits would overwrite work the
// session cannot vouch for. The caller surfaces the typed reason instead
// of forcing the push.
var ErrContinuePullRequestDiverged = errors.New("runner: continued pull request head moved after dispatch")

// continueDraftState records whether the continued pull request was
// already a draft before the run's turn started. known is false when the
// draft lookup errored, so the delivery gate keeps today's behaviour.
type continueDraftState struct {
	draft bool
	known bool
}

// readContinueDraftAtStart reads whether the continued pull request is a
// draft right after the checkout, with the same draft lookup the delivery
// gate uses. A lookup error returns known=false, which keeps the gate's
// behaviour: only a proven pre-existing draft counts. callers pass the
// runner's configured lookup so tests observe the same stubbed read.
func readContinueDraftAtStart(ctx context.Context, lookup pullRequestDraftLookup, qw QueuedWork, declaration *workarea.NormalizedDeclaration, worktreePath string) (draft, known bool) {
	if lookup == nil {
		lookup = githubPullRequestDraft
	}
	readCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	url := continuePullRequestURL(readCtx, qw, declaration, worktreePath)
	if url == "" {
		return false, false
	}
	draft, err := lookup(readCtx, worktreePath, url)
	if err != nil {
		return false, false
	}
	return draft, true
}

// validateContinuePullRequest reports whether the session-spec record can
// drive a continue-mode run. Nil is ordinary branch work and is valid.
// A non-nil record requires a positive number, a usable branch name, and
// a full-length hex head commit.
func validateContinuePullRequest(cpr *prompt.ContinuePullRequest) error {
	if cpr == nil {
		return nil
	}
	if cpr.Number <= 0 {
		return fmt.Errorf("runner: continued pull request number must be positive, got %d", cpr.Number)
	}
	if err := validateRef(strings.TrimSpace(cpr.HeadRef)); err != nil {
		return fmt.Errorf("runner: continued pull request head ref: %w", err)
	}
	if !headSHARE.MatchString(strings.TrimSpace(cpr.HeadSha)) {
		return fmt.Errorf("runner: continued pull request head sha must be a full commit id")
	}
	return nil
}

// continuePullRequestBranch resolves the working branch for a continue-mode
// run: the pull request's head branch. Empty when not continuing.
func continuePullRequestBranch(cpr *prompt.ContinuePullRequest) string {
	if cpr == nil {
		return ""
	}
	return strings.TrimSpace(cpr.HeadRef)
}

// continueBranchName strips any leading refs/heads/ prefix from headRef.
func continueBranchName(headRef string) string {
	return strings.TrimPrefix(strings.TrimSpace(headRef), "refs/heads/")
}

// continueBranchRef returns the fully-qualified branch ref for a
// continued head branch name, so a fetch names the branch explicitly.
// A short name would let a same-named remote tag win, because git
// matches tags before branches when resolving a bare refspec.
func continueBranchRef(headRef string) string {
	return "refs/heads/" + continueBranchName(headRef)
}

// continueBranchTrackingRef returns the remote-tracking ref populated when
// fetching a continued pull request's head branch from origin.
func continueBranchTrackingRef(headRef string) string {
	return "refs/remotes/origin/" + continueBranchName(headRef)
}

// continueBranchFetchRefspec returns an explicit forced refspec that brings
// a remote branch into refs/remotes/origin/<branch> even when the local clone
// was created single-branch or never previously saw the PR head branch.
func continueBranchFetchRefspec(headRef string) string {
	return "+" + continueBranchRef(headRef) + ":" + continueBranchTrackingRef(headRef)
}

// continuePullRequestURL builds the run's pull request URL from the session
// repository and the continued number. It resolves the repository the same
// way the verifier does — the declared selected source, else the dispatched
// repository, else the checkout's origin remote — and returns "" when the
// repository is not on GitHub, so a non-GitHub checkout never fabricates a
// github.com URL.
func continuePullRequestURL(ctx context.Context, qw QueuedWork, declaration *workarea.NormalizedDeclaration, worktreePath string) string {
	if qw.ContinuePullRequest == nil || qw.ContinuePullRequest.Number <= 0 {
		return ""
	}
	repository := ""
	if declaration != nil {
		repository = githubRepositorySlug(declaration.Selected.Source.Repository)
	} else {
		repository = githubRepositorySlug(qw.Repository)
	}
	if repository == "" && strings.TrimSpace(worktreePath) != "" {
		originCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		if origin, err := gitStdout(originCtx, worktreePath, nil, "remote", "get-url", "origin"); err == nil {
			repository = githubRepositorySlug(origin)
		}
		cancel()
	}
	if repository == "" {
		return ""
	}
	return fmt.Sprintf("https://github.com/%s/pull/%d", repository, qw.ContinuePullRequest.Number)
}

// ContinuationOutcomeNoOp marks a completed continue-mode run whose
// passed turn left the continued pull request with no new deliverable
// work: no new commit, or only merges or scratch files since dispatch.
const ContinuationOutcomeNoOp = "no_op"

// ContinuationOutcomeFixedInPlace marks a completed continue-mode run
// whose passed turn left the run's own delivered code on a pull request
// that was already a draft before the run started.
const ContinuationOutcomeFixedInPlace = "fixed_in_place"

type continueFetchOptions struct {
	wt        *worktree.Manager
	repoURL   string
	sessionID string
}

var githubFineGrainedPATRE = regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]+\b`)

// stripGitCredentials removes credentials from git output before it becomes
// part of a session's terminal reason: explicit runtime tokens/headers,
// fine-grained GitHub PATs, and everything diagnostic.Redact masks (URL
// userinfo, Authorization/Bearer headers, standard provider token prefixes).
func stripGitCredentials(raw string, extraSecrets ...string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	for _, secret := range extraSecrets {
		if secret = strings.TrimSpace(secret); len(secret) >= 4 {
			s = strings.ReplaceAll(s, secret, "[REDACTED]")
		}
	}
	s = githubFineGrainedPATRE.ReplaceAllString(s, "[REDACTED]")
	s = diagnostic.Redact(s)
	return strings.TrimSpace(s)
}

// formatGitFailureDetail returns a bounded, credential-stripped suffix
// (": <detail>") suitable for appending to a wrapped git error, or "" when
// git produced no output.
func formatGitFailureDetail(out string, extraSecrets ...string) string {
	detail := stripGitCredentials(out, extraSecrets...)
	if detail == "" {
		return ""
	}
	const maxDetail = 512
	if len(detail) > maxDetail {
		detail = detail[:maxDetail] + "…"
	}
	return ": " + detail
}

func basicAuthHeader(user, password string) (header, encoded string) {
	encoded = base64.StdEncoding.EncodeToString([]byte(user + ":" + password))
	return "Authorization: Basic " + encoded, encoded
}

func inheritedGitAuthHeader(originURL string, env []string) string {
	scopedKey, scoped := gitexec.ExtraHeaderConfigKey(originURL)
	if !scoped {
		return ""
	}
	kv := make(map[string]string, len(env))
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok {
			kv[k] = v
		}
	}
	count, err := strconv.Atoi(strings.TrimSpace(kv["GIT_CONFIG_COUNT"]))
	if err != nil || count <= 0 || count > 128 {
		return ""
	}
	var scopedVal, unscopedVal string
	for i := range count {
		key := kv[fmt.Sprintf("GIT_CONFIG_KEY_%d", i)]
		val := kv[fmt.Sprintf("GIT_CONFIG_VALUE_%d", i)]
		switch {
		case key == scopedKey:
			scopedVal = val
		case strings.EqualFold(key, "http.extraHeader"):
			unscopedVal = val
		}
	}
	valid := func(h string) bool {
		const prefix = "Authorization:"
		return len(h) > len(prefix) && strings.EqualFold(h[:len(prefix)], prefix) &&
			strings.TrimSpace(h[len(prefix):]) != "" && !strings.ContainsAny(h, "\x00\r\n")
	}
	if valid(scopedVal) {
		return scopedVal
	}
	if valid(unscopedVal) {
		return unscopedVal
	}
	return ""
}

func isGitHubHost(host string, env []string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	if idx := strings.LastIndex(h, ":"); idx > 0 {
		h = h[:idx]
	}
	if h == "github.com" {
		return true
	}
	for _, entry := range env {
		if k, v, ok := strings.Cut(entry, "="); ok && k == "GH_HOST" {
			ghHost := strings.ToLower(strings.TrimSpace(v))
			if ghHost != "" && h == ghHost {
				return true
			}
		}
	}
	return false
}

func envLookup(env []string, key string) string {
	prefix := key + "="
	val := ""
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			val = strings.TrimPrefix(entry, prefix)
		}
	}
	return strings.TrimSpace(val)
}

// resolveContinueFetchAuth derives a URL-scoped HTTP authorization header for
// fetching a continued pull request branch when worktree.Manager.GitAuth is
// not engaged (for example in remote sandbox containers where auth arrives via
// repo URL userinfo, inherited GIT_CONFIG_* http.extraHeader, or GH_TOKEN /
// GITHUB_TOKEN). Local SSH/file remotes or remotes with no applicable sandbox
// credential return a zero gitexec.Auth so local credential helpers stay intact.
func resolveContinueFetchAuth(originURL, repoURL string, env []string) (gitexec.Auth, []string) {
	originURL = strings.TrimSpace(originURL)
	if originURL == "" {
		originURL = strings.TrimSpace(repoURL)
	}
	if _, scoped := gitexec.ExtraHeaderConfigKey(originURL); !scoped {
		return gitexec.Auth{}, nil
	}
	originParsed, err := url.Parse(originURL)
	if err != nil {
		return gitexec.Auth{}, nil
	}
	cleanOrigin, _ := gitexec.CleanURL(originURL)

	// 1. Dispatched repoURL carries embedded userinfo while origin's URL on
	// disk was cleaned during clone.
	if originParsed.User == nil && strings.TrimSpace(repoURL) != "" {
		if repoParsed, parseErr := url.Parse(strings.TrimSpace(repoURL)); parseErr == nil && repoParsed.User != nil {
			if cleanRepo, _ := gitexec.CleanURL(repoURL); strings.EqualFold(cleanRepo, cleanOrigin) {
				user := repoParsed.User.Username()
				pass, hasPass := repoParsed.User.Password()
				if user != "" || hasPass {
					header, encoded := basicAuthHeader(user, pass)
					return gitexec.Auth{Header: header, RemoteURL: cleanOrigin}, []string{pass, encoded, header}
				}
			}
		}
	}

	// 2. Inherited GIT_CONFIG_* Authorization header (scoped or unscoped,
	// re-scoped to cleanOrigin because gitexec.HardenedEnv clears unscoped
	// http.extraHeader).
	if header := inheritedGitAuthHeader(cleanOrigin, env); header != "" {
		return gitexec.Auth{Header: header, RemoteURL: cleanOrigin}, []string{header}
	}

	// 3. Sandbox GitHub token (GH_TOKEN or GITHUB_TOKEN) for GitHub HTTPS
	// remotes that carry no embedded userinfo.
	if originParsed.User == nil && isGitHubHost(originParsed.Host, env) {
		token := envLookup(env, "GH_TOKEN")
		if token == "" {
			token = envLookup(env, "GITHUB_TOKEN")
		}
		if token != "" {
			header, encoded := basicAuthHeader("x-access-token", token)
			return gitexec.Auth{Header: header, RemoteURL: cleanOrigin}, []string{token, encoded, header}
		}
	}

	return gitexec.Auth{}, nil
}

func fetchContinueBranch(ctx context.Context, worktreePath, headRef string, opts continueFetchOptions) (string, []string, error) {
	branch := continueBranchName(headRef)
	if opts.wt != nil && opts.wt.HasGitAuth() {
		out, err := opts.wt.FetchBranch(ctx, worktreePath, opts.repoURL, opts.sessionID, branch)
		return strings.TrimRight(string(out), " \n\t"), nil, err
	}
	originURL := ""
	if rawOrigin, err := gitStdout(ctx, worktreePath, nil, "remote", "get-url", "origin"); err == nil {
		originURL = strings.TrimSpace(rawOrigin)
	}
	baseEnv := runtimeenv.FilterRunnerOnly(os.Environ())
	auth, secrets := resolveContinueFetchAuth(originURL, opts.repoURL, baseEnv)
	//nolint:gosec // G204: arguments are validated runner-controlled git fetch args.
	cmd := exec.CommandContext(ctx, "git", "fetch", "--no-tags", "origin", "--", continueBranchFetchRefspec(branch))
	cmd.Dir = worktreePath
	cmd.Env = gitexec.HardenedEnv(baseEnv, auth.Header != "", auth)
	out, err := cmd.CombinedOutput()
	return strings.TrimRight(string(out), " \n\t"), secrets, err
}

func (r *Runner) checkoutContinuePullRequest(ctx context.Context, worktreePath string, qw QueuedWork) error {
	return checkoutContinuePullRequestWithOptions(ctx, worktreePath, qw.ContinuePullRequest, continueFetchOptions{
		wt:        r.wt,
		repoURL:   qw.Repository,
		sessionID: qw.SessionID,
	})
}

// checkoutContinuePullRequest checks out the pull request's head branch at
// exactly the dispatched head commit. The worktree is cloned at the remote
// default branch, so the branch may exist only on the remote: fetch it
// first, then check it out at the pinned commit. A checkout whose HEAD is
// not the pinned commit fails the session rather than running against a
// head nobody chose.
func checkoutContinuePullRequest(ctx context.Context, worktreePath string, cpr *prompt.ContinuePullRequest) error {
	return checkoutContinuePullRequestWithOptions(ctx, worktreePath, cpr, continueFetchOptions{})
}

func checkoutContinuePullRequestWithOptions(ctx context.Context, worktreePath string, cpr *prompt.ContinuePullRequest, opts continueFetchOptions) error {
	headRef := continueBranchName(cpr.HeadRef)
	headSha := strings.TrimSpace(cpr.HeadSha)
	if out, secrets, err := fetchContinueBranch(ctx, worktreePath, headRef, opts); err != nil {
		return fmt.Errorf("runner: fetch continued pull request branch %q: %w%s", headRef, err, formatGitFailureDetail(out, secrets...))
	}
	// Prove the fetched head IS the dispatched head before checking it
	// out: a stale HeadSha would otherwise check out a commit the remote
	// no longer serves as the branch head while looking like success.
	remoteHead, err := runGit(ctx, worktreePath, gitIdentity{}, "rev-parse", "--verify", "--end-of-options", continueBranchTrackingRef(headRef)+"^{commit}")
	if err != nil {
		return fmt.Errorf("runner: resolve continued pull request branch %q: %w%s", headRef, err, formatGitFailureDetail(remoteHead))
	}
	if !strings.EqualFold(strings.TrimSpace(remoteHead), headSha) {
		return fmt.Errorf("runner: continued pull request branch %q is %s, want dispatched head %s; refusing to run against a moved head", headRef, strings.TrimSpace(remoteHead), headSha)
	}
	if out, err := runGit(ctx, worktreePath, gitIdentity{}, "checkout", "-B", headRef, headSha); err != nil {
		return fmt.Errorf("runner: checkout continued pull request branch %q at %s: %w%s", headRef, headSha, err, formatGitFailureDetail(out))
	}
	head, err := captureHeadSHA(ctx, worktreePath)
	if err != nil {
		return fmt.Errorf("runner: read continued pull request checkout: %w", err)
	}
	if !strings.EqualFold(head, headSha) {
		return fmt.Errorf("runner: continued pull request checkout is %s, want dispatched head %s", head, headSha)
	}
	return nil
}

type continueRangeInspection struct {
	commitCount   int
	hasCodeChange bool
	// hasMergeChange reports that a merge commit changed a non-scratch
	// path against every parent — its own conflict resolution or
	// additions. It only matters under a dispatch-declared merge
	// allowance (see deliversUnder); without one, merges alone never
	// deliver.
	hasMergeChange bool
	// mergeOnly reports that every commit in the range is a merge: no
	// non-merge commit of the session's own. A clean merge of the base
	// branch lands here — the merge changed nothing against every
	// parent by construction — and only a dispatch-declared clean-merge
	// intent lets it deliver.
	mergeOnly bool
	// mergeAbsorbs reports that a merge-only range brought in history
	// the from commit did not already reach: some commit reachable from
	// to but not from from lies outside the session's own range. A real
	// merge of the base does; a merge built so that every parent was
	// already merged absorbs nothing and is a no-op, like an empty
	// commit.
	mergeAbsorbs bool
	scratchPaths []string
}

func (i continueRangeInspection) delivers() bool {
	return i.hasCodeChange && len(i.scratchPaths) == 0
}

// deliversUnder reports whether the inspected range delivers the work
// under the dispatch-declared delivery policy. Without an allowance
// this is delivers: at least one non-merge code change and no scratch
// path. With the merge allowance, a merge that carries the run's own
// resolution also delivers — the merge commit itself changed a
// non-scratch path against every parent — while the scratch rule
// still applies, so a merge that only carries runner scratch stays
// undelivered. With the clean-merge intent, a pushed merge-only range
// delivers even when the merge is clean: merging IS the task, so the
// merge commit itself is the delivery — while the commit-count,
// no-new-commit and scratch rules still apply, so an empty range, a
// non-merge no-op commit, or a merge that absorbed nothing never rides
// it. Nil is today's behaviour.
func (i continueRangeInspection) deliversUnder(policy *prompt.DeliveryPolicy) bool {
	if len(i.scratchPaths) > 0 {
		return false
	}
	if i.hasCodeChange {
		return true
	}
	if policy.AllowsMerges() && i.hasMergeChange {
		return true
	}
	return policy.AllowsCleanMerge() && i.mergeOnly && i.mergeAbsorbs && i.commitCount > 0
}

// inspectContinueRange classifies the commits the session added between from
// and to for the continued-pull-request delivery gate: every commit reachable
// from to but not from from, nor from any remote-tracking branch other than
// branch's own (the pull request's head branch, which the session pushes to).
// A side branch the session committed on and merged in is its work; the base
// branch, or any other published branch it merged, is someone else's.
// Delivery requires at least one non-merge commit of the session's that
// changes a path outside the runner scratch set; any of its commits adding or
// modifying a scratch path is reported separately so the caller can fail
// without rewriting history. Removing a scratch path is cleanup, not a scratch
// commit, and a merge counts only for what it changed against every parent.
func inspectContinueRange(ctx context.Context, worktreePath, branch, from, to string) (continueRangeInspection, error) {
	from = strings.TrimSpace(from)
	to = strings.TrimSpace(to)
	if from == "" || to == "" || strings.EqualFold(from, to) {
		return continueRangeInspection{}, nil
	}
	commits, err := continueRangeCommits(ctx, worktreePath, branch, from, to)
	if err != nil {
		return continueRangeInspection{}, err
	}
	if len(commits) == 0 {
		return continueRangeInspection{}, nil
	}
	nonMerges, err := continueRangeCommits(ctx, worktreePath, branch, from, to, "--no-merges")
	if err != nil {
		return continueRangeInspection{}, err
	}
	nonMergeSet := make(map[string]struct{}, len(nonMerges))
	for _, commit := range nonMerges {
		nonMergeSet[commit] = struct{}{}
	}
	inspection := continueRangeInspection{commitCount: len(commits), mergeOnly: len(nonMerges) == 0}
	if inspection.mergeOnly {
		// Every commit reachable from to but not from from, published
		// or not: more than the session's own range means the merges
		// brought in history from elsewhere. Equal means they absorbed
		// nothing, so the range is a no-op.
		reachable, countErr := gitStdout(ctx, worktreePath, nil, "rev-list", "--count", to, "--not", from)
		if countErr != nil {
			return continueRangeInspection{}, fmt.Errorf("runner: count continued pull request history: %w", countErr)
		}
		total, parseErr := strconv.Atoi(strings.TrimSpace(reachable))
		if parseErr != nil {
			return continueRangeInspection{}, fmt.Errorf("runner: count continued pull request history: %w", parseErr)
		}
		inspection.mergeAbsorbs = total > len(commits)
	}
	scratchSet := map[string]struct{}{}
	for _, commit := range commits {
		changes, pathErr := continueCommitChanges(ctx, worktreePath, commit)
		if pathErr != nil {
			return continueRangeInspection{}, pathErr
		}
		// A merge is judged only by what it changed against every
		// parent (its own resolution): continueCommitChanges already
		// narrows merges that way, so a merge that only absorbed the
		// base branch reports no change here.
		_, isNonMerge := nonMergeSet[commit]
		for _, change := range changes {
			switch {
			case !isContinueScratchPath(change.path):
				if isNonMerge {
					inspection.hasCodeChange = true
				} else {
					inspection.hasMergeChange = true
				}
			case !change.deleted:
				scratchSet[change.path] = struct{}{}
			}
		}
	}
	if len(scratchSet) > 0 {
		inspection.scratchPaths = make([]string, 0, len(scratchSet))
		for path := range scratchSet {
			inspection.scratchPaths = append(inspection.scratchPaths, path)
		}
		sort.Strings(inspection.scratchPaths)
	}
	return inspection, nil
}

// continueRangeCommits lists the session's commits between from and to (see
// inspectContinueRange). With no branch every remote-tracking branch is
// excluded, so a pushed head reads as nothing new: the check fails closed.
func continueRangeCommits(ctx context.Context, worktreePath, branch, from, to string, flags ...string) ([]string, error) {
	args := append([]string{"rev-list", "--reverse"}, flags...)
	args = append(args, to, "--not", from)
	if branch = strings.TrimPrefix(strings.TrimSpace(branch), "refs/heads/"); branch != "" {
		args = append(args, "--exclude=origin/"+branch)
	}
	args = append(args, "--remotes")
	out, err := gitStdout(ctx, worktreePath, nil, args...)
	if err != nil {
		return nil, fmt.Errorf("runner: list continued pull request commits: %w", err)
	}
	return filterEmpty(strings.Split(strings.TrimSpace(out), "\n")), nil
}

// continueChange is one path a commit changed, and whether the commit
// deleted it.
type continueChange struct {
	path    string
	deleted bool
}

// continueCommitChanges lists the paths commit itself changed. --cc keeps a
// non-merge commit's diff as is and narrows a merge to the paths it changed
// against every parent (its own conflict resolution or additions).
func continueCommitChanges(ctx context.Context, worktreePath, commit string) ([]continueChange, error) {
	out, err := gitStdout(ctx, worktreePath, nil, "diff-tree", "--no-commit-id", "--name-status", "-z", "-r", "--cc", "--root", commit)
	if err != nil {
		return nil, fmt.Errorf("runner: list continued pull request paths for %s: %w", commit, err)
	}
	fields := strings.Split(strings.Trim(out, "\x00\n"), "\x00")
	changes := make([]continueChange, 0, len(fields)/2)
	for i := 0; i+1 < len(fields); i += 2 {
		status, path := strings.TrimSpace(fields[i]), fields[i+1]
		if status == "" || path == "" {
			continue
		}
		changes = append(changes, continueChange{path: path, deleted: strings.Trim(status, "D") == ""})
	}
	return changes, nil
}

// continueScratchDirs are the top-level directories a continued pull
// request must never gain a commit in: the runner's own state, the pi
// harness's session storage and the seat scratch. harnessstate also lists
// the Claude Code and Codex CLI directories, which the backstop never
// auto-commits; a repository may track those as project content (agent
// settings, skills), so a commit the agent made there is delivered work.
var continueScratchDirs = []string{harnessstate.RunnerStateDir, harnessstate.PiStateDir, harnessstate.SeatScratchDir}

// isContinueScratchPath reports whether path sits under one of
// continueScratchDirs. Only the first path component decides, so a nested
// directory that merely shares the name stays ordinary project content.
func isContinueScratchPath(path string) bool {
	top, rest, nested := strings.Cut(strings.TrimSpace(path), "/")
	return nested && rest != "" && slices.Contains(continueScratchDirs, top)
}

// continueDiverged reports whether a backstop report carries the typed
// continue-mode divergence signal (see runBackstop). A declared session's
// aggregate report folds every repository's flag into its own, so the
// top-level flag is enough.
func continueDiverged(report *agent.BackstopReport) bool {
	if report == nil {
		return false
	}
	if report.ContinueDiverged {
		return true
	}
	for _, repository := range report.Repositories {
		if repository.Report.ContinueDiverged {
			return true
		}
	}
	return false
}

// continueHeadDiverged probes whether the continued head branch moved on
// the remote after dispatch: it fetches the head ref, then asks whether
// the fetched head is an ancestor of the session's HEAD. A remote head
// that is not an ancestor means the push would not fast-forward, so the
// refusal is divergence; a remote head that IS an ancestor means some
// other policy refused an otherwise fast-forward push. A failed probe
// (fetch or ancestry check erroring for any other reason) reports false:
// divergence must be proven, never assumed from an unreadable remote.
func continueHeadDiverged(ctx context.Context, worktreePath, headRef string) bool {
	if strings.TrimSpace(headRef) == "" || strings.TrimSpace(worktreePath) == "" {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, _, err := fetchContinueBranch(probeCtx, worktreePath, headRef, continueFetchOptions{}); err != nil {
		return false
	}
	_, err := runGit(probeCtx, worktreePath, gitIdentity{}, "merge-base", "--is-ancestor", continueBranchTrackingRef(headRef), "HEAD")
	if err == nil {
		return false
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return true
	}
	return false
}
