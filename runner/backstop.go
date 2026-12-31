package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/diagnostic"
	"github.com/RenseiAI/donmai/internal/gitexec"
	runtimeenv "github.com/RenseiAI/donmai/runtime/env"
	"github.com/RenseiAI/donmai/runtime/harnessstate"
	"github.com/RenseiAI/donmai/runtime/workarea"
)

// ============================================================================
// Path-exclude data tables (verbatim port from
// donmai-libraries/packages/core/src/orchestrator/session-backstop.ts:57-95).
// ============================================================================
//
// Most entries below mirror the legacy TS shouldExcludeFromBackstop tables.
// Donmai's Go-native code-intel MCP adds one Go-only generated-cache path;
// unlike source-owned .donmai configuration, that index must never enter a
// backstop commit merely because the MCP server warmed at session startup.

// excludeDirAnyDepth lists directory names that disqualify a path at
// any depth. Mirrors EXCLUDE_DIR_ANY_DEPTH from the legacy TS.
var excludeDirAnyDepth = []string{
	// Node / JS
	"node_modules",
	".next",
	".nuxt",
	"dist",
	".turbo",
	// Python
	"__pycache__",
	".venv",
	// Go
	"go-build",
	".gocache",
	"gocache",
	".golangci-lint-cache",
	// General
	".cache",
}

// excludeDirTopLevel lists directory names that disqualify a path
// only when they are the top-level component. The legacy TS
// EXCLUDE_DIR_TOP_LEVEL named only `.agent` — the runner's own state
// dir — which left every OTHER harness's checkout-resident state
// (session storage, project-local CLI config) eligible for a backstop
// commit purely because nothing had thought to list it.
//
// The list now comes from runtime/harnessstate, the single source of
// truth shared with the provision-time git exclude. Two lists that must
// agree about what "harness state" means will eventually disagree; one
// list cannot.
var excludeDirTopLevel = harnessstate.Dirs()

// excludeExtensions is the set of file extensions (with leading dot)
// that disqualify a path. Mirrors EXCLUDE_EXTENSIONS.
var excludeExtensions = []string{".pyc", ".tmp", ".log"}

// excludeBasenamePrefixes is the set of basename prefixes that
// disqualify a path. Mirrors EXCLUDE_BASENAME_PREFIXES.
var excludeBasenamePrefixes = []string{"__debug_bin"}

// excludePathPrefixes is the set of exact path-prefixes (relative to
// the worktree root, with trailing slash stripped) that disqualify a
// path. Mirrors EXCLUDE_PATH_PREFIXES.
var excludePathPrefixes = []string{
	"target/debug/",
	"target/release/",
	".donmai/code-index/",
	// Skills a harness materializer wrote into the checkout for this
	// session (.agents/skills/donmai-<id>/): session machinery, never
	// project content. The project's own .agents/skills/ stays committable.
	harnessstate.InTreeSkillPathPrefix,
}

// wipSecretBasenames are exact secret-bearing basenames that must never
// enter a remote WIP checkpoint: the checkpoint stages the whole tree
// (including files the agent chose not to commit) and pushes it to a
// ref no review ever opens, so a checked-in secret there is invisible
// and world-fetchable on public repositories. Exact names keep the rule
// auditable next to the deny patterns below.
var wipSecretBasenames = map[string]bool{
	".envrc":           true,
	".npmrc":           true,
	".pypirc":          true,
	".netrc":           true,
	".git-credentials": true,
	".yarnrc.yml":      true,
	".pgpass":          true,
}

// wipSecretEnvExamples are safe .env siblings that must NOT be excluded:
// example/sample/template files carry placeholders, not secrets.
var wipSecretEnvExamples = map[string]bool{
	".env.example":  true,
	".env.sample":   true,
	".env.template": true,
}

// wipSecretDirAnyDepth lists directory names that disqualify a path at
// any depth from a WIP checkpoint: credential stores (cloud CLIs, SSH,
// container and cluster config) and harness-state
// dirs. Harness state must match at ANY depth (not just the top level):
// a nested <subdir>/.pi/ holds the spawn transcript with the full
// environment, and the scratch-index checkpoint cannot rely on the
// provision-time info/exclude write that covers only the checkout root.
var wipSecretDirAnyDepth = map[string]bool{
	".aws":    true,
	".ssh":    true,
	".gnupg":  true,
	".docker": true,
	".kube":   true,
}

// shouldExcludeFromWIPCheckpoint reports whether a staged path must be
// dropped from a remote WIP checkpoint before it is committed and
// pushed. It layers the secret deny-list over the shared backstop
// excludes: everything the backstop would never commit (build output,
// harness state at the top level) is also dropped here, and on top of
// that the secret patterns below apply — every consumer that stages the
// whole tree into a scratch index and pushes it (the provider-error
// wip/<session> branch checkpoint and the failed-session reserved-ref
// checkpoint share createWIPCheckpoint) gets both.
//
// `path` is relative to the worktree root, with forward slashes (git's
// --name-only output uses forward slashes on every platform).
func shouldExcludeFromWIPCheckpoint(path string) bool {
	if path == "" {
		return false
	}
	if shouldExcludeFromBackstop(path) {
		return true
	}
	parts := strings.Split(path, "/")
	basename := parts[len(parts)-1]
	// Lower once: every rule below compares case-insensitively, so
	// .ENV, .NPMRC and Credentials.JSON are handled exactly like
	// their lowercase twins.
	lower := strings.ToLower(basename)
	// Harness-state, credential-store and dotenv dirs at any depth: each table
	// entry matched as a whole path component, so a directory that
	// merely shares a prefix (".pi-cache") stays ordinary project
	// content. Components are lowered too: git preserves case and tools
	// and Windows checkouts produce .AWS, .SSH or .PI, which hold the
	// same secrets and transcripts as their lowercase twins. The tables
	// themselves stay lowercase, so lowering the component before the
	// lookup is exactly a case-insensitive match. A component literally
	// named ".env" is a dotenv dir (svc/.env/production) and is excluded
	// for the same reason as the .env files themselves.
	for _, part := range parts[:len(parts)-1] {
		lowerPart := strings.ToLower(part)
		if lowerPart == ".env" {
			return true
		}
		if harnessstate.IsStateDir(lowerPart) {
			return true
		}
		if wipSecretDirAnyDepth[lowerPart] {
			return true
		}
	}
	if wipSecretBasenames[lower] {
		return true
	}
	// A basename that starts with a denied basename is a copy of it
	// (.npmrc.bak, .envrc.backup): copies of secrets are secrets.
	for denied := range wipSecretBasenames {
		if strings.HasPrefix(lower, denied) {
			return true
		}
	}
	// .env and .env.* carry secrets; the example/sample/template
	// siblings carry placeholders and stay committable. Compared on the
	// lowered name: tools and Windows checkouts produce .ENV,
	// .Env.local and the like, and git preserves the case. Only the
	// first dotted segment after ".env." decides: a dotted copy of a
	// placeholder sibling (.env.example.backup) stays committable, while
	// anything else (.env.local.backup, .env.foo.bar) fails closed to
	// excluded, so a backup of a secret file cannot leak through the
	// invisible ref.
	if lower == ".env" {
		return true
	}
	if rest, ok := strings.CutPrefix(lower, ".env."); ok {
		name, _, _ := strings.Cut(rest, ".")
		return !wipSecretEnvExamples[".env."+name]
	}
	// .env-<name> variants (.env-prod, .env-production) carry secrets
	// like their dotted siblings; unlike the dotted family they have no
	// placeholder convention, so every one is excluded.
	if strings.HasPrefix(lower, ".env-") {
		return true
	}
	// Editor backup copies (.env~, .env.local~): a backup of a secret
	// file is a secret file.
	if strings.HasSuffix(lower, "~") && (lower == ".env~" || strings.HasPrefix(lower, ".env.") || strings.HasPrefix(lower, ".env-")) {
		return true
	}
	// Private keys and credential bundles, matched case-insensitively
	// so KEY.PEM or Credentials.JSON cannot slip through.
	for _, ext := range []string{".pem", ".key", ".p12", ".pfx"} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	// Private-key files are id_<type> (id_rsa, id_ed25519, id_ecdsa,
	// id_dsa, ...): match the whole family, not just the two common
	// types, so a less common key type cannot leak.
	if strings.HasPrefix(lower, "id_") {
		return true
	}
	// A bare "credentials" file (the AWS credentials-file format lives
	// at exactly that name) and any *credentials*.json bundle.
	if lower == "credentials" {
		return true
	}
	if strings.HasSuffix(lower, ".json") {
		trimmed := strings.TrimSuffix(lower, ".json")
		if strings.Contains(trimmed, "credentials") || strings.HasPrefix(trimmed, "service-account") {
			return true
		}
	}
	// Infrastructure state carries secrets by design: variable files hold
	// passwords and keys, state files hold whole resource bodies.
	for _, ext := range []string{".tfvars", ".tfstate"} {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

// backstopMaxFiles is the upper bound on the number of files the
// backstop will auto-commit. Beyond this we abort rather than create
// a polluted PR. Mirrors BACKSTOP_MAX_FILES.
const backstopMaxFiles = 200

// backstopUnstageBatch caps the number of paths passed to one
// `git reset HEAD --` invocation when unstaging matched files.
// Keeps us under ARG_MAX. Mirrors BACKSTOP_UNSTAGE_BATCH.
const backstopUnstageBatch = 100

const (
	// maxNoChangesMessageBytes bounds the formatted no_changes terminal
	// message so long agent explanations stay concise on terminal status
	// payloads while remaining well under MaxHeadlessFailureTailBytes.
	maxNoChangesMessageBytes = 500

	// defaultNoChangesMessage is used when a session ends with zero commits
	// beyond its base branch and produced no final message text.
	defaultNoChangesMessage = "no changes to deliver: session branch has no commits beyond base"

	noChangesMessagePrefix   = "no changes to deliver: "
	noChangesTruncatedSuffix = "..."
)

// formatNoChangesMessage builds the terminal message for a no_changes
// delivery outcome. It redacts secret-shaped tokens first, prefixes the
// agent's last message text, and truncates cleanly on a UTF-8 rune boundary
// when the text exceeds maxNoChangesMessageBytes. An empty message falls
// back to defaultNoChangesMessage.
func formatNoChangesMessage(agentText string) string {
	clean := strings.TrimSpace(diagnostic.Redact(agentText))
	clean = strings.ToValidUTF8(clean, string(utf8.RuneError))
	clean = strings.TrimSpace(clean)
	if clean == "" {
		return defaultNoChangesMessage
	}
	msg := noChangesMessagePrefix + clean
	if len(msg) <= maxNoChangesMessageBytes {
		return msg
	}
	keep := maxNoChangesMessageBytes - len(noChangesTruncatedSuffix)
	return strings.TrimRightFunc(truncateOnRuneBoundary(msg, keep), unicode.IsSpace) + noChangesTruncatedSuffix
}

// noChangesAgentText selects the best available final assistant message text
// for a no_changes outcome: Result.Summary first (stamped from the latest
// turn's terminal message or assistant text), then the latest turn's
// lastAssistantText, then the first turn's lastAssistantText.
func noChangesAgentText(res *Result, lastTurn, firstTurn streamObservation) string {
	if res != nil && strings.TrimSpace(res.Summary) != "" {
		return res.Summary
	}
	if strings.TrimSpace(lastTurn.lastAssistantText) != "" {
		return lastTurn.lastAssistantText
	}
	return firstTurn.lastAssistantText
}

// backstopBaseCandidates returns ordered git rev-parse candidates for the
// session branch's base commit so the backstop can count commits ahead of
// base before pushing or calling the forge.
func backstopBaseCandidates(worktreePath string, qw QueuedWork, res *Result) []string {
	var candidates []string
	add := func(ref string) {
		ref = strings.TrimSpace(ref)
		if ref == "" {
			return
		}
		for _, existing := range candidates {
			if existing == ref {
				return
			}
		}
		candidates = append(candidates, ref)
	}

	// 1. Explicit dispatch BaseRef (prefer the remote tracking ref so a
	// local base branch the agent committed onto does not mask new commits).
	if baseRef := strings.TrimSpace(qw.BaseRef); baseRef != "" {
		if !strings.HasPrefix(baseRef, "refs/") && !strings.HasPrefix(baseRef, "origin/") {
			add("refs/remotes/origin/" + baseRef)
			add("refs/heads/" + baseRef)
		}
		add(baseRef)
	}

	// 2. Provision-time launch base SHA when recorded.
	if res != nil && strings.TrimSpace(res.BaseSHA) != "" {
		add(res.BaseSHA)
	}

	// 3. Remote default branch (origin/HEAD) — the base gh pr create targets
	// when --base is omitted.
	add("refs/remotes/origin/HEAD")

	// 4. Provision-time checkout base recorded for this worktree.
	if res != nil && strings.TrimSpace(worktreePath) != "" {
		cleanWT := filepath.Clean(worktreePath)
		for _, target := range res.rescueTargets {
			if target.base != "" && filepath.Clean(target.path) == cleanWT {
				add(target.base)
				break
			}
		}
	}

	// 5. Common remote and local default branches when origin/HEAD is absent.
	add("refs/remotes/origin/main")
	add("refs/remotes/origin/master")
	add("refs/heads/main")
	add("refs/heads/master")

	return candidates
}

// resolveBackstopBaseCommit resolves the first valid commit object from
// backstopBaseCandidates. Returning the validated commit SHA ensures
// downstream rev-list calls never pass an unvalidated ref name.
func resolveBackstopBaseCommit(ctx context.Context, worktreePath string, id gitIdentity, qw QueuedWork, res *Result) (string, bool) {
	for _, candidate := range backstopBaseCandidates(worktreePath, qw, res) {
		out, err := runGit(ctx, worktreePath, id, "rev-parse", "--verify", "--quiet", candidate+"^{commit}")
		if err != nil {
			continue
		}
		sha := strings.TrimSpace(out)
		if headSHARE.MatchString(sha) {
			return sha, true
		}
	}
	return "", false
}

// commitsBeyondBase reports how many commits HEAD has beyond the session
// branch's resolved base commit (`git rev-list --count <base>..HEAD`).
// Returns (0, false) when the base commit cannot be resolved or git fails,
// so callers fail open rather than misclassifying real work as no_changes.
func commitsBeyondBase(ctx context.Context, worktreePath string, id gitIdentity, qw QueuedWork, res *Result) (int, bool) {
	baseSHA, ok := resolveBackstopBaseCommit(ctx, worktreePath, id, qw, res)
	if !ok {
		return 0, false
	}
	out, err := runGit(ctx, worktreePath, id, "rev-list", "--count", baseSHA+"..HEAD")
	if err != nil {
		return 0, false
	}
	count, err := strconv.Atoi(strings.TrimSpace(out))
	if err != nil {
		return 0, false
	}
	return count, true
}

// shouldExcludeFromBackstop reports whether a staged path should be
// unstaged before the backstop commits. Verbatim port of
// session-backstop.ts::shouldExcludeFromBackstop. Exported via
// the lower-case identifier so tests in the same package can
// exercise the decision table.
//
// `path` is relative to the worktree root, with forward slashes
// (git's --name-only output uses forward slashes on every platform).
func shouldExcludeFromBackstop(path string) bool {
	if path == "" {
		return false
	}
	parts := strings.Split(path, "/")
	basename := parts[len(parts)-1]

	// Directory names anywhere in the path.
	for _, part := range parts {
		for _, ex := range excludeDirAnyDepth {
			if part == ex {
				return true
			}
		}
	}

	// Top-level-only directory names. Index 0 is the top-level
	// component; require parts.length > 1 so we don't exclude a
	// file *named* like a state dir.
	if len(parts) > 1 {
		for _, ex := range excludeDirTopLevel {
			if parts[0] == ex {
				return true
			}
		}
	}

	// Extension match (on basename).
	if dotIdx := strings.LastIndex(basename, "."); dotIdx > 0 {
		ext := basename[dotIdx:]
		for _, ex := range excludeExtensions {
			if ext == ex {
				return true
			}
		}
	}

	// Basename prefix match.
	for _, prefix := range excludeBasenamePrefixes {
		if strings.HasPrefix(basename, prefix) {
			return true
		}
	}

	// Exact path-prefix match. The legacy TS treats an entry like
	// "target/debug/" as also matching the bare prefix "target/debug"
	// (no trailing slash); replicate by stripping the trailing slash
	// before comparison.
	for _, prefix := range excludePathPrefixes {
		bare := strings.TrimRight(prefix, "/")
		if path == bare || strings.HasPrefix(path, prefix) {
			return true
		}
	}
	return false
}

// ============================================================================
// Backstop runner
// ============================================================================

// shouldBackstop reports whether stage 2 of tail recovery
// (deterministic backstop) should run for this Result. Today's rule:
// run when the result envelope has no PR URL yet and the session is
// either completed-but-pr-less or failed-recoverable.
//
// Sessions classified as "lost-ownership" or "timeout" skip backstop
// because the daemon has already lost the right to push from this
// worker.
//
// workType gates the chain on the legacy name-keyed contract's PR
// obligation; the session paths use shouldBackstopFor with the session's
// resolved contract. Result sensitivity is independent: QA/review work needs
// a verdict to drive its transition but legitimately owes no commit, branch,
// or PR.
func shouldBackstop(res *Result, workType string, role ...string) bool {
	return shouldBackstopFor(res, RequiresPRURL(workType, role...))
}

// shouldBackstopFor is shouldBackstop for a session whose completion
// contract is already resolved: requiresPR is that contract's PR obligation.
func shouldBackstopFor(res *Result, requiresPR bool) bool {
	if res == nil {
		return false
	}
	// Contract gate: only work that explicitly owes a PR may enter the
	// deterministic git backstop.
	if !requiresPR {
		return false
	}
	switch res.FailureMode {
	case FailureLostOwnership, FailureTimeout, FailureProviderResolve, FailureAgentBlocked, FailureOperatorCancelled, FailureNoChanges:
		// FailureContinuationsUnproductive and FailureContinuationsCeiling
		// are deliberately absent: a session whose turn never finished
		// still gets the open-PR attempt, so a real pull request the
		// verifier could not confirm is recovered and the work is pushed
		// rather than left only on this host.
		// FailureAgentBlocked: the agent deliberately declined — there is
		// no in-progress work to commit, and an empty-branch backstop PR
		// would misrepresent a reasoned refusal as abandoned work.
		// FailureOperatorCancelled: the platform deterministically stopped
		// the session — the worker has lost the right to push (same posture
		// as lost-ownership) and the cancel is intentional, so an empty
		// backstop PR would misrepresent a deliberate cancel as abandoned
		// work. Mirrors FailureAgentBlocked routing.
		return false
	}
	// If the agent already produced a PR, nothing to do.
	return res.PullRequestURL == ""
}

// backstopVisibility is the repository-visibility gate for the backstop's
// public surfaces (commit message, PR title/body). Only
// backstopVisibilityPrivate keeps the tracker identifier; every other
// value — public or unknown — uses the redacted format so a private
// tracker identifier never leaks into a public repository.
type backstopVisibility string

const (
	backstopVisibilityPublic  backstopVisibility = "PUBLIC"
	backstopVisibilityPrivate backstopVisibility = "PRIVATE"
	backstopVisibilityUnknown backstopVisibility = "UNKNOWN"
)

// runBackstop executes the deterministic git workflow when the agent
// failed to commit/push/PR. Returns a [agent.BackstopReport]
// describing what happened so the caller can attach it to the
// Result.
//
// Steps:
//
//  1. `git status --porcelain` — snapshot uncommitted state.
//  2. `git add -A` — stage everything.
//  3. Enumerate staged files; unstage any matching the path-exclude
//     list above (verbatim port).
//  4. Safety cap: abort when the staged count exceeds
//     [backstopMaxFiles].
//  5. `git commit -m "Backstop: <session-id>"` (skipped when nothing
//     remains staged).
//  6. Push HEAD to refs/heads/<session branch> on origin — the work,
//     whatever is checked out, to the branch the session owns; never any
//     other remote branch, and never forced. The repository's pre-push hook
//     runs first, with its own time limit (see publishHead).
//  7. `gh pr create --head <session branch>` — return the URL.
//
// Errors at any step short-circuit and are recorded on
// BackstopReport.Diagnostics; the caller decides whether to surface
// them as Result.FailureMode = FailureBackstop.

// parseBackstopVisibility normalizes `gh repo view` output. Anything that
// is not an explicit PRIVATE — including empty output and future values —
// maps to UNKNOWN so callers fail safe to the redacted format.
func parseBackstopVisibility(out string) backstopVisibility {
	switch strings.ToUpper(strings.TrimSpace(out)) {
	case string(backstopVisibilityPrivate):
		return backstopVisibilityPrivate
	case string(backstopVisibilityPublic):
		return backstopVisibilityPublic
	default:
		return backstopVisibilityUnknown
	}
}

// resolveBackstopVisibility determines repository visibility via
// `gh repo view --json visibility`. Callers resolve it once per backstop
// run, before composing any public surface, and reuse it for the commit
// message and the PR title/body. Any failure (gh missing,
// unauthenticated, not a GitHub repository) returns UNKNOWN, which
// renders with the public (redacted) format.
func resolveBackstopVisibility(ctx context.Context, worktreePath string) backstopVisibility {
	if strings.TrimSpace(worktreePath) == "" {
		return backstopVisibilityUnknown
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := runGh(lookupCtx, worktreePath, "repo", "view", "--json", "visibility", "-q", ".visibility")
	if err != nil {
		return backstopVisibilityUnknown
	}
	return parseBackstopVisibility(out)
}

// trackerIDPattern matches any tracker-identifier-shaped token: a letter
// followed by letters/digits, a hyphen, then digits — matched
// case-insensitively so a lowercase copy scrubs too. It is deliberately
// broader than this run's own identifier format: public surfaces must
// carry no such token at all, not just this session's.
var trackerIDPattern = regexp.MustCompile(`(?i)\b[A-Z][A-Z0-9]+-\d+\b`)

// spaceBeforeSeparatorPattern collapses the gap a scrubbed token leaves
// before a separator ("Follow-up to : x" → "Follow-up to: x").
var spaceBeforeSeparatorPattern = regexp.MustCompile(`\s+([:,;—–-])`)

// emptyParensPattern removes brackets a scrubbed token empties
// ("(ABC-99)" → "()").
var emptyParensPattern = regexp.MustCompile(`\(\s*\)|\[\s*\]`)

// scrubTrackerIDs removes every tracker-identifier-shaped token from s and
// tidies the gaps the removal leaves: collapsed whitespace, no space before
// a leftover separator, no emptied parens, no leading or trailing
// separators. A string without such a token is returned unchanged.
func scrubTrackerIDs(s string) string {
	if !trackerIDPattern.MatchString(s) {
		return s
	}
	s = trackerIDPattern.ReplaceAllString(s, "")
	s = spaceBeforeSeparatorPattern.ReplaceAllString(s, "$1")
	s = emptyParensPattern.ReplaceAllString(s, "")
	s = strings.Join(strings.Fields(s), " ")
	return strings.Trim(s, ":—–-,; ")
}

// backstopCommitMessage composes the backstop commit message. Private
// repositories keep the tracker identifier for correlation; public or
// unknown-visibility repositories carry only the session id, kept verbatim
// as the correlation key with the PR body (which carries the same raw
// session id). The session id is never a tracker identifier, so it is not
// scrubbed — only the title path strips identifier-shaped tokens.
func backstopCommitMessage(qw QueuedWork, vis backstopVisibility) string {
	if vis == backstopVisibilityPrivate && qw.IssueIdentifier != "" {
		return fmt.Sprintf("Backstop: %s (%s)", qw.IssueIdentifier, qw.SessionID)
	}
	return fmt.Sprintf("Backstop: %s", qw.SessionID)
}

// backstopCommitArgs validates attribution again at the commit boundary and
// keeps every trailer in its own argv value, without shell interpretation.
func backstopCommitArgs(qw QueuedWork, message string) []string {
	args := []string{"commit", "-m", message}
	name, email := ValidateCoAuthorPair(qw.SessionID, qw.CoAuthorName, qw.CoAuthorEmail)
	if name != "" {
		args = append(args, "--trailer", "Co-Authored-By: "+name+" <"+email+">")
	}
	return append(args, "--trailer", "Agent-Session: "+qw.SessionID)
}

// backstopPRTitle composes the backstop PR title. Private repositories
// keep the tracker identifier prefix; public or unknown-visibility
// repositories use a neutral title with no tracker identifier — the
// session's title with every tracker-id-shaped token scrubbed, or the
// fallback when nothing remains.
func backstopPRTitle(qw QueuedWork, vis backstopVisibility) string {
	if vis == backstopVisibilityPrivate {
		title := commitSubject(qw)
		if qw.IssueIdentifier != "" && !strings.Contains(title, qw.IssueIdentifier) {
			title = qw.IssueIdentifier + ": " + title
		}
		return title
	}
	title := scrubTrackerIDs(strings.TrimSpace(qw.Title))
	if title == "" {
		title = "Auto-recovered session work"
	}
	return title
}

// backstopPRBody composes the backstop PR body. It carries only the
// session id — never the tracker identifier — on every visibility, so
// the body needs no visibility branch.
func backstopPRBody(qw QueuedWork) string {
	return fmt.Sprintf(
		"## Summary\n\nAuto-recovered by the runner backstop for session %s.\n\n"+
			"The agent finished without opening a pull request. The backstop "+
			"committed pending changes (excluding build artifacts) and opened "+
			"this PR so the work is not lost.",
		qw.SessionID,
	)
}

//nolint:gocyclo,funlen // step ordering is the package's contract; splitting hides intent
func (r *Runner) runBackstop(ctx context.Context, qw QueuedWork, branch string, res *Result, allowedRepositories map[string]struct{}) agent.BackstopReport {
	// Keep the completion contract at the mutation boundary too. Normal callers
	// use shouldBackstop, but a future direct caller must not turn verdict-only
	// review output into a commit, push, or PR.
	if !qw.requiresPR() {
		return agent.BackstopReport{}
	}
	report := agent.BackstopReport{Triggered: true}
	// The commit and the push run the repository's hooks and have limits of
	// their own; the steps before, between and after them each get
	// backstopStepTimeout.
	backstopCtx := ctx
	ctx, stepsCancel := withLimit(backstopCtx, backstopStepTimeout)
	defer stepsCancel()
	worktreePath := res.WorktreePath
	if worktreePath == "" {
		report.Diagnostics = "backstop skipped — no worktree path on result"
		return report
	}

	// Validate before constructing the session-derived git identity too: a NUL
	// in the session id would otherwise fail subprocess environment setup first.
	if qw.SessionID == "" || strings.ContainsFunc(qw.SessionID, func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}) {
		report.Diagnostics = "invalid session trailer"
		return report
	}

	// Single-source the git identity through buildSessionEnv so backstop
	// commits carry the SAME author as the agent's own in-box commits: a
	// provisioner-stamped GIT_AUTHOR_*/GIT_COMMITTER_* identity wins when
	// present, otherwise the session-derived default is used. Either way
	// this beats whatever the cloud sandbox's git global config says (often
	// absent). runGit appends these overrides AFTER os.Environ() so the chosen
	// identity is authoritative for the commit subprocess.
	sessionEnv := buildSessionEnv(qw)
	id := gitIdentity{
		Name:  sessionEnv["GIT_AUTHOR_NAME"],
		Email: sessionEnv["GIT_AUTHOR_EMAIL"],
	}

	// 1. Sanity check that the worktree has uncommitted changes.
	statusOut, err := runGit(ctx, worktreePath, id, "status", "--porcelain")
	if err != nil {
		report.Diagnostics = fmt.Sprintf("git status failed: %v", err)
		return report
	}
	hasUncommitted := strings.TrimSpace(statusOut) != ""

	// 2. Stage everything.
	if hasUncommitted {
		if _, err := runGit(ctx, worktreePath, id, "add", "-A"); err != nil {
			report.Diagnostics = fmt.Sprintf("git add -A failed: %v", err)
			return report
		}
	}

	// 3. Enumerate staged files and unstage anything excluded.
	stagedOut, err := runGit(ctx, worktreePath, id,
		"-c", "core.quotePath=false",
		"diff", "--cached", "--name-only",
	)
	if err != nil {
		report.Diagnostics = fmt.Sprintf("git diff --cached failed: %v", err)
		return report
	}
	staged := strings.Split(strings.TrimSpace(stagedOut), "\n")
	staged = filterEmpty(staged)
	toUnstage := make([]string, 0, len(staged))
	sessionDocuments := sessionDocumentPrefix(res, worktreePath)
	for _, p := range staged {
		if shouldExcludeFromBackstop(p) || underSessionDocuments(sessionDocuments, p) {
			toUnstage = append(toUnstage, p)
		}
	}
	for i := 0; i < len(toUnstage); i += backstopUnstageBatch {
		end := i + backstopUnstageBatch
		if end > len(toUnstage) {
			end = len(toUnstage)
		}
		batch := toUnstage[i:end]
		args := append([]string{"reset", "HEAD", "--"}, batch...)
		// Best-effort: a path unknown to git fails the command but we
		// keep going — subsequent safety checks catch any residue.
		_, _ = runGit(ctx, worktreePath, id, args...)
	}

	// 4. Re-check staged count post-filter.
	stagedAfterOut, _ := runGit(ctx, worktreePath, id,
		"-c", "core.quotePath=false",
		"diff", "--cached", "--name-only",
	)
	stagedAfter := filterEmpty(strings.Split(strings.TrimSpace(stagedAfterOut), "\n"))
	if len(stagedAfter) > backstopMaxFiles {
		// Reset the index to leave a clean slate.
		_, _ = runGit(ctx, worktreePath, id, "reset", "HEAD")
		report.Diagnostics = fmt.Sprintf(
			"backstop aborted — %d files staged exceeds safety cap (%d)",
			len(stagedAfter), backstopMaxFiles,
		)
		return report
	}

	// 5. Commit when there's something to commit.
	// Visibility is resolved before composing any public surface so a
	// private work identifier never reaches a public repository's
	// commit message, PR title, or PR body. Only PRIVATE keeps the
	// identifier; PUBLIC and UNKNOWN (including every gh failure) use
	// the redacted format. Continue mode returns before any PR is
	// opened, so defer the gh visibility lookup until the new-PR path
	// actually needs it.
	var vis backstopVisibility
	visibilityResolved := false
	resolveVis := func() backstopVisibility {
		if !visibilityResolved {
			vis = resolveBackstopVisibility(ctx, worktreePath)
			visibilityResolved = true
		}
		return vis
	}
	if len(stagedAfter) > 0 {
		commitMsg := backstopCommitMessage(qw, resolveVis())
		args := backstopCommitArgs(qw, commitMsg)
		if err := runGitStep(backstopCtx, worktreePath, id, "the commit, which runs the repository's commit hooks,",
			backstopHookTimeout, args...); err != nil {
			report.Diagnostics = fmt.Sprintf("git commit of the session's work failed: %v", err)
			return report
		}
	}
	ctx, checksCancel := withLimit(backstopCtx, backstopStepTimeout)
	defer checksCancel()

	// 6. Publish the work to the SESSION branch, and only there. `branch` is
	// the branch the runner owns for this session (the dispatched branch, or
	// agent/<session>). The commit above landed on whatever is CHECKED OUT,
	// which an agent may have changed: its own new branch, a shared branch it
	// checked out by name (`git checkout develop` tracks origin/develop), a
	// branch that tracks a differently named remote branch, or a detached
	// HEAD. Whatever it is, HEAD is what carries the work, so HEAD is pushed
	// to refs/heads/<session branch> — never to the checked-out branch's own
	// name or its upstream, either of which can be a branch this session does
	// not own. No -u: the checked-out branch's tracking configuration is left
	// alone, and a detached HEAD has none to set.
	//
	// There is deliberately no force retry. A session branch that moved on
	// the remote (a branch name reused across attempts at the same work)
	// holds work this session cannot vouch for; a non-fast-forward fails the
	// backstop with git's own explanation instead of overwriting it.
	if branch == "" {
		report.Diagnostics = "backstop refused to push: no session branch to publish to"
		return report
	}
	if branch == "main" || branch == "master" {
		report.Diagnostics = "backstop refused to push from main/master"
		return report
	}

	// 5b. Empty-diff gate: before pushing or calling the forge, verify that
	// HEAD has at least one commit beyond the session's base (after any
	// auto-commit above). Continue-mode runs own their own delivery check
	// against the continued pull request's head and never open a new PR here.
	if qw.ContinuePullRequest == nil {
		if ahead, ok := commitsBeyondBase(ctx, worktreePath, id, qw, res); ok && ahead == 0 {
			report.NoChanges = true
			report.DeliveryOutcome = agent.DeliveryOutcomeNoChanges
			report.Diagnostics = formatNoChangesMessage(res.Summary)
			if r.logger != nil {
				r.logger.Info("backstop skipped push and pull request creation: session branch has no commits beyond base",
					"sessionId", qw.SessionID, "branch", branch)
			}
			return report
		}
	}
	if cur, _ := runGit(ctx, worktreePath, id, "branch", "--show-current"); strings.TrimSpace(cur) != branch && r.logger != nil {
		checkedOut := strings.TrimSpace(cur)
		if checkedOut == "" {
			checkedOut = "(detached HEAD)"
		}
		r.logger.Info("backstop publishing the checked-out work to the session branch",
			"sessionId", qw.SessionID, "sessionBranch", branch, "checkedOut", checkedOut)
	}
	if err := publishHead(backstopCtx, worktreePath, id, branch); err != nil {
		// Continue-mode divergence is typed: the pull request's head moved
		// after dispatch, so the push is refused rather than forced. The
		// typed flag tells the platform the run needs a fresh dispatch,
		// not a retry of the same head. The ancestry probe (not the push
		// output) decides: a remote head that is not an ancestor of the
		// session's HEAD is divergence, while a policy rejection of an
		// otherwise fast-forward push is not.
		if qw.ContinuePullRequest != nil && continueHeadDiverged(backstopCtx, worktreePath, branch, r.continueFetchOptions(qw)) {
			report.ContinueDiverged = true
			report.Diagnostics = fmt.Sprintf("%s: continued pull request #%d branch %q moved after dispatch; refusing to push: %v", ErrContinuePullRequestDiverged, qw.ContinuePullRequest.Number, branch, err)
			return report
		}
		report.Diagnostics = fmt.Sprintf("git push of the work to session branch %q failed: %v", branch, err)
		return report
	}
	report.Pushed = true
	ctx, pullRequestCancel := withLimit(backstopCtx, backstopStepTimeout)
	defer pullRequestCancel()

	// 7. Open a PR via the gh CLI. Continue-mode never opens one: the
	// run's pull request is the continued one, already seeded on the
	// envelope before the backstop ran. The pushed branch IS that pull
	// request's head, so report the envelope URL without creating anything.
	if qw.ContinuePullRequest != nil {
		report.PRURL = res.PullRequestURL
		return report
	}
	prTitle := backstopPRTitle(qw, resolveVis())
	prBody := backstopPRBody(qw)
	// --head names the session branch just pushed, so gh never infers the
	// head from the checked-out branch — which may be one this session does
	// not own. An "already exists" PR recovered below is therefore always the
	// session branch's own PR.
	prArgs := []string{"pr", "create", "--head", branch, "--title", prTitle, "--body", prBody}
	if qw.BaseRef != "" {
		prArgs = append(prArgs, "--base", qw.BaseRef)
	}
	// Target the work item's configured repository explicitly so gh never
	// infers the owner from the host's local git/gh identity (whose user
	// may differ from the org that owns the project repository).
	repoSlug := backstopRepositorySlug(qw)
	prArgs = backstopRepoArgs(prArgs, repoSlug)
	prOut, err := runGh(ctx, worktreePath, prArgs...)
	if err != nil {
		// `gh pr create` fails ("a pull request for branch ... already
		// exists:\n<url>") when the branch already has an open PR — e.g. the
		// agent pushed and opened one but its URL never surfaced in the event
		// stream, or a prior backstop already created it. gh prints the
		// existing PR's URL in that failure output (runGh uses CombinedOutput,
		// so stderr is in prOut). An existing PR satisfies the completion
		// contract, so recover the URL and report success rather than a
		// pushed-but-no-PR failure that would reclassify the session failed.
		if u := scanPRURL(prOut); u != "" {
			report.PRURL = u
			report.PRCreated = true
			report.PullRequest = lookupGitHubPullRequest(ctx, worktreePath, report.PRURL, allowedRepositories, repoSlug)
			return report
		}
		report.Diagnostics = fmt.Sprintf("gh pr create failed (delivery failed; work completed, pushed to %q): %v\noutput: %s", branch, err, prOut)
		return report
	}
	if u := scanPRURL(prOut); u != "" {
		report.PRURL = u
		report.PRCreated = true
	} else {
		// gh pr create prints the URL on its own line; if the regex
		// didn't match, surface the raw output for diagnostics.
		report.PRURL = strings.TrimSpace(prOut)
		report.PRCreated = true
	}
	report.PullRequest = lookupGitHubPullRequest(ctx, worktreePath, report.PRURL, allowedRepositories, repoSlug)
	return report
}

// runBackstopForRepository runs runBackstop with an explicit repository slug
// overriding the qw-derived one: the declared path threads the declared
// mutable source's slug, the legacy path the work item's configured
// repository. An empty override keeps the qw-derived slug.
func runBackstopForRepository(ctx context.Context, r *Runner, qw QueuedWork, branch string, res *Result, allowedRepositories map[string]struct{}, repoSlug string) agent.BackstopReport {
	if strings.TrimSpace(repoSlug) != "" {
		qw.Repository = slugAsRepository(repoSlug)
	}
	return r.runBackstop(ctx, qw, branch, res, allowedRepositories)
}

// slugAsRepository renders a "owner/repo" slug as a repository address
// githubRepositorySlug accepts, so the explicit-slug override flows
// through the same normalization as a dispatched repository value.
func slugAsRepository(slug string) string {
	return "https://github.com/" + strings.TrimSpace(slug)
}

func (r *Runner) runDeclaredBackstops(
	ctx context.Context,
	qw QueuedWork,
	branch string,
	res *Result,
	declaration workarea.NormalizedDeclaration,
	repositoryPaths map[string]string,
) agent.BackstopReport {
	aggregate := agent.BackstopReport{}
	anyMutablePR := false
	anyNoChanges := false
	allMissingNoChanges := true
	manifestByName := make(map[string]agent.TurnManifestRepository)
	if res.Manifest != nil {
		for _, repository := range manifestRepositoryEntries(res.Manifest) {
			manifestByName[repository.Name] = repository
		}
	}
	for _, repository := range declaration.Repositories {
		if repository.Authority != workarea.RepositoryMutable {
			continue
		}
		allowedRepositories := pullRequestAuthorityForDeclaredSource(repository.Source.Repository)
		repositoryResult := *res
		repositoryResult.WorktreePath = repositoryPaths[repository.Name]
		repositoryResult.BackstopReport = nil
		repositoryResult.PullRequestURL = manifestByName[repository.Name].PullRequestURL
		if repository.Name == declaration.Selected.Name && repositoryResult.PullRequestURL == "" {
			repositoryResult.PullRequestURL = res.PullRequestURL
		}
		report := agent.BackstopReport{PRURL: repositoryResult.PullRequestURL}
		// The declared path passes the slug of the declared mutable
		// repository's source (the value feeding
		// pullRequestAuthorityForDeclaredSource above): the backstop's gh
		// calls target that repository explicitly, never the host identity.
		declaredSlug := workarea.CanonicalGitHubRepositorySource(repository.Source.Repository)
		if declaredSlug == "" {
			declaredSlug = githubRepositorySlug(repository.Source.Repository)
		}
		if shouldBackstopFor(&repositoryResult, qw.requiresPR()) {
			report = runBackstopForRepository(ctx, r, qw, branch, &repositoryResult, allowedRepositories, declaredSlug)
		} else if report.PRURL != "" {
			report.PullRequest = lookupGitHubPullRequest(ctx, repositoryResult.WorktreePath, report.PRURL, allowedRepositories, declaredSlug)
		}
		aggregate.Repositories = append(aggregate.Repositories, agent.RepositoryBackstopReport{Name: repository.Name, Report: report})
		aggregate.Triggered = aggregate.Triggered || report.Triggered
		aggregate.Pushed = aggregate.Pushed || report.Pushed
		aggregate.PRCreated = aggregate.PRCreated || report.PRCreated
		aggregate.ContinueDiverged = aggregate.ContinueDiverged || report.ContinueDiverged
		aggregate.UnfilledFields = append(aggregate.UnfilledFields, report.UnfilledFields...)
		if report.PRURL != "" {
			anyMutablePR = true
		} else {
			if report.NoChanges {
				anyNoChanges = true
			} else {
				allMissingNoChanges = false
			}
		}
		if report.Diagnostics != "" {
			if aggregate.Diagnostics != "" {
				aggregate.Diagnostics += "; "
			}
			aggregate.Diagnostics += repository.Name + ": " + report.Diagnostics
		}
		if repository.Name == declaration.Selected.Name && report.PRURL != "" {
			aggregate.PRURL = report.PRURL
			if res.PullRequestURL == "" {
				res.PullRequestURL = report.PRURL
			}
			if report.PullRequest != nil {
				aggregate.PullRequest = report.PullRequest
			}
		}
	}
	if !anyMutablePR && anyNoChanges && allMissingNoChanges {
		aggregate.NoChanges = true
		aggregate.DeliveryOutcome = agent.DeliveryOutcomeNoChanges
	}
	return aggregate
}

type ghPullRequestView struct {
	Number      int    `json:"number"`
	URL         string `json:"url"`
	BaseRefName string `json:"baseRefName"`
	HeadRefName string `json:"headRefName"`
	IsDraft     bool   `json:"isDraft"`
}

// ghPullRequestViewFields is the field list of the runner's one `gh pr view`
// query, shared by the pr.opened fact and the draft read.
const ghPullRequestViewFields = "number,url,baseRefName,headRefName,isDraft"

// firstRepoSlug returns the first non-empty repository slug, or "". Keeps
// the variadic `gh pr view` plumbing terse at every call site.
func firstRepoSlug(slugs []string) string {
	for _, slug := range slugs {
		if strings.TrimSpace(slug) != "" {
			return strings.TrimSpace(slug)
		}
	}
	return ""
}

// viewGitHubPullRequest runs the runner's `gh pr view` query for prURL in
// the checkout. repoSlug is forwarded as --repo for argv provenance, but gh
// resolves a pull request from its URL and ignores --repo for URL selectors,
// so the flag is inert there; the authorization check against
// allowedRepositories in lookupGitHubPullRequest is the load-bearing gate.
// Empty keeps today's checkout inference.
func viewGitHubPullRequest(ctx context.Context, worktreePath, prURL string, repoSlug ...string) (ghPullRequestView, error) {
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	args := []string{"pr", "view", prURL, "--json", ghPullRequestViewFields}
	if slug := firstRepoSlug(repoSlug); slug != "" {
		args = append(args, "--repo", slug)
	}
	out, err := runGh(lookupCtx, worktreePath, args...)
	if err != nil {
		return ghPullRequestView{}, fmt.Errorf("gh pr view: %w: %s", err, firstLine(out))
	}
	var view ghPullRequestView
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		return ghPullRequestView{}, fmt.Errorf("gh pr view: decode: %w", err)
	}
	return view, nil
}

// lookupGitHubPullRequest reads the complete PR projection after gh created
// or detected a URL. The URL-only completion contract remains valid when this
// best-effort metadata query cannot run; only the normalized pr.opened fact is
// omitted in that case. repoSlug is forwarded to `gh pr view` for argv
// provenance (inert for URL selectors; see viewGitHubPullRequest); the
// allowedRepositories check is the load-bearing gate. Empty keeps today's
// inference.
func lookupGitHubPullRequest(ctx context.Context, worktreePath, prURL string, allowedRepositories map[string]struct{}, repoSlug ...string) *agent.PullRequestFact {
	if strings.TrimSpace(worktreePath) == "" || strings.TrimSpace(prURL) == "" || len(allowedRepositories) == 0 {
		return nil
	}
	view, err := viewGitHubPullRequest(ctx, worktreePath, prURL, repoSlug...)
	if err != nil {
		return nil
	}
	return pullRequestFactFromGitHubViewAuthorized(view, allowedRepositories)
}

func pullRequestFactFromGitHubView(view ghPullRequestView) *agent.PullRequestFact {
	repository, number, err := parseCanonicalGitHubPullRequestURL(view.URL)
	if err != nil || number != view.Number {
		return nil
	}
	fact := &agent.PullRequestFact{
		Provider: "github", Number: view.Number, Repository: repository,
		URL: view.URL, BaseBranch: view.BaseRefName, HeadBranch: view.HeadRefName,
	}
	if err := agent.ValidatePullRequestFact(*fact); err != nil {
		return nil
	}
	return fact
}

func pullRequestFactFromGitHubViewAuthorized(view ghPullRequestView, allowedRepositories map[string]struct{}) *agent.PullRequestFact {
	fact := pullRequestFactFromGitHubView(view)
	if fact == nil {
		return nil
	}
	return authorizePullRequestFact(fact, allowedRepositories)
}

func authorizePullRequestFact(fact *agent.PullRequestFact, allowedRepositories map[string]struct{}) *agent.PullRequestFact {
	if fact == nil || !pullRequestRepositoryAllowed(fact.Repository, allowedRepositories) {
		return nil
	}
	return fact
}

func pullRequestRepositoryAllowed(repository string, allowedRepositories map[string]struct{}) bool {
	if len(allowedRepositories) == 0 {
		return false
	}
	_, ok := allowedRepositories[normalizeGitHubRepositorySlug(repository)]
	return ok
}

func pullRequestAuthorityForDeclaredSource(source string) map[string]struct{} {
	slug := workarea.CanonicalGitHubRepositorySource(source)
	if slug == "" {
		return nil
	}
	return map[string]struct{}{slug: {}}
}

func normalizeGitHubRepositorySlug(repository string) string {
	s := strings.TrimSpace(repository)
	if s == "" {
		return ""
	}
	s = strings.TrimSuffix(s, ".git")
	parts := strings.Split(strings.Trim(s, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return strings.ToLower(parts[0] + "/" + parts[1])
}

func parseCanonicalGitHubPullRequestURL(raw string) (string, int, error) {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", 0, fmt.Errorf("parse GitHub pull request URL: %w", err)
	}
	if parsed.Scheme != "https" {
		return "", 0, fmt.Errorf("GitHub pull request URL must use https")
	}
	if parsed.User != nil {
		return "", 0, fmt.Errorf("GitHub pull request URL must not include userinfo")
	}
	if !strings.EqualFold(parsed.Hostname(), "github.com") || parsed.Hostname() == "" {
		return "", 0, fmt.Errorf("GitHub pull request URL must target github.com")
	}
	if parsed.Port() != "" {
		return "", 0, fmt.Errorf("GitHub pull request URL must not include a port")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", 0, fmt.Errorf("GitHub pull request URL must not include query or fragment")
	}
	parts := strings.Split(parsed.EscapedPath(), "/")
	if len(parts) != 5 || parts[0] != "" || parts[1] == "" || parts[2] == "" || parts[3] != "pull" || parts[4] == "" {
		return "", 0, fmt.Errorf("GitHub pull request URL must match /<owner>/<repo>/pull/<number>")
	}
	number, err := strconv.Atoi(parts[4])
	if err != nil || number <= 0 {
		return "", 0, fmt.Errorf("GitHub pull request URL must end with a positive pull request number")
	}
	return parts[1] + "/" + parts[2], number, nil
}

// declaredPullRequests maps each declared repository to the pull request known
// for it.
func declaredPullRequests(res *Result, declaration workarea.NormalizedDeclaration) map[string]string {
	known := make(map[string]string)
	if res != nil && res.Manifest != nil {
		for _, repository := range manifestRepositoryEntries(res.Manifest) {
			known[repository.Name] = repository.PullRequestURL
		}
	}
	if res != nil && res.BackstopReport != nil {
		for _, repository := range res.BackstopReport.Repositories {
			if repository.Report.PRURL != "" {
				known[repository.Name] = repository.Report.PRURL
			}
		}
	}
	if res != nil && res.PullRequestURL != "" {
		known[declaration.Selected.Name] = res.PullRequestURL
	}
	return known
}

func missingMutablePullRequests(res *Result, declaration workarea.NormalizedDeclaration) []string {
	known := declaredPullRequests(res, declaration)
	var missing []string
	for _, repository := range declaration.Repositories {
		if repository.Authority == workarea.RepositoryMutable && known[repository.Name] == "" {
			missing = append(missing, repository.Name)
		}
	}
	return missing
}

// gitIdentity carries the GIT_AUTHOR_*/GIT_COMMITTER_* values the
// backstop injects into every git subprocess so commits carry the
// agent's session identity regardless of the sandbox's git global config
// (which is absent in most cloud runners).
type gitIdentity struct {
	Name  string
	Email string
}

// envOverrides returns the four GIT_* env vars as KEY=VALUE strings
// suitable for appending to os.Environ(). Later entries in a process
// environment WIN on Linux/macOS (exec(3) uses the last value for a
// duplicated key when the libc getenv/putenv implementation is used, and
// Go's os/exec passes the slice directly to execve — so appending after
// os.Environ() guarantees the override wins over any inherited value).
func (id gitIdentity) envOverrides() []string {
	if id.Name == "" && id.Email == "" {
		return nil
	}
	return []string{
		"GIT_AUTHOR_NAME=" + id.Name,
		"GIT_AUTHOR_EMAIL=" + id.Email,
		"GIT_COMMITTER_NAME=" + id.Name,
		"GIT_COMMITTER_EMAIL=" + id.Email,
	}
}

// runGit invokes the git binary in cwd with the supplied args and
// returns the combined stdout+stderr trimmed of trailing whitespace.
// The caller chooses ctx; a cancelled ctx aborts the subprocess.
//
// id carries the GIT_AUTHOR_*/GIT_COMMITTER_* overrides that are
// appended AFTER os.Environ() so they WIN over any stale inherited
// values (later entries in an exec env override earlier ones). This is
// the fix for the cloud-runner NO-OP: simply setting cmd.Env =
// os.Environ() is equivalent to leaving it nil (Go inherits the process
// env either way), so the agent-session identity built by buildSessionEnv
// never reached backstop commits. Now the identity is threaded explicitly.
func runGit(ctx context.Context, cwd string, id gitIdentity, args ...string) (string, error) {
	out, err := gitCommand(ctx, cwd, id, args...).CombinedOutput()
	return strings.TrimRight(string(out), " \n\t"), err
}

// gitCommand builds the git subprocess runGit runs, so a caller that needs
// more control (a WaitDelay) keeps the same environment.
func gitCommand(ctx context.Context, cwd string, id gitIdentity, args ...string) *exec.Cmd {
	//nolint:gosec // G204: args come from runner-controlled call sites.
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = cwd
	// Append identity overrides AFTER os.Environ() so they WIN, then run the
	// result through gitexec.HardenedEnv to add the headless non-interactive
	// baseline (GIT_TERMINAL_PROMPT=0, GCM_INTERACTIVE=never). The backstop runs
	// in the daemon's workarea under launchd, where a credential/passphrase
	// prompt would hang the push forever; the baseline makes git fail fast
	// instead. suppress/header are off here — the backstop reuses whatever
	// credential the agent session left in the cloned remote (the worktree
	// manager's GitAuth seam is the chokepoint for per-invocation auth at
	// clone time). HardenedEnv with (false, "") appends only the two
	// non-interactive vars, so the identity overrides remain the last identity
	// entries and still win.
	cmd.Env = gitexec.HardenedEnv(runtimeenv.FilterRunnerOnly(append(os.Environ(), id.envOverrides()...)), false, gitexec.Auth{})
	return cmd
}

// captureHeadSHA returns the worktree's current HEAD commit sha via
// `git rev-parse HEAD`. It is the runner's correlation-key capture for
// the orchestration-owned durable CI wait
// (ADR-2026-06-10-durable-ci-wait.md): the sha is stamped onto
// Result.CommitSHA at envelope-build time — after tail recovery and the
// backstop, both of which may add commits — so the platform can bind CI
// completion events to this session's pushed head.
//
// The output is validated against the hex object-name shape (40 chars
// for SHA-1 repos, 64 for SHA-256) so a git error message or an
// unborn-HEAD diagnostic is never stamped onto the wire field.
func captureHeadSHA(ctx context.Context, worktreePath string) (string, error) {
	out, err := runGit(ctx, worktreePath, gitIdentity{}, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD: %w (output: %s)", err, out)
	}
	sha := strings.TrimSpace(out)
	if !headSHARE.MatchString(sha) {
		return "", fmt.Errorf("git rev-parse HEAD: unexpected output %q", sha)
	}
	return sha, nil
}

// headSHARE matches a full git object name: 40 lowercase hex chars
// (SHA-1) or 64 (SHA-256 repos).
var headSHARE = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

// runGh invokes the gh binary similarly to runGit. Kept distinct so
// PATH-lookup failures surface with the right binary name in the
// diagnostic message.
func runGh(ctx context.Context, cwd string, args ...string) (string, error) {
	//nolint:gosec // G204: args come from runner-controlled call sites.
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Dir = cwd
	cmd.Env = runtimeenv.FilterRunnerOnly(cmd.Environ())
	out, err := cmd.CombinedOutput()
	return strings.TrimRight(string(out), " \n\t"), err
}

// backstopRepositorySlug resolves the "owner/repo" slug the backstop's gh
// calls target: the work item's configured repository (qw.Repository),
// which names the org-owned project repository, never the host machine's
// local git or gh identity. gh without --repo resolves the repository
// from the checkout's remotes and ambient auth, so on a host whose
// personal fork or user differs from the project owner that inference
// points at a repository that does not exist and the push-back fails.
// "" means the work item names no usable GitHub repository; callers
// omit --repo then and keep today's behavior.
func backstopRepositorySlug(qw QueuedWork) string {
	return githubRepositorySlug(qw.Repository)
}

// backstopRepoArgs appends the explicit repository selector to a gh argv
// when the work item names one. Empty stays empty: gh keeps its checkout
// inference, and non-GitHub work never fabricates a github.com target.
func backstopRepoArgs(args []string, slug string) []string {
	slug = strings.TrimSpace(slug)
	if slug == "" {
		return args
	}
	return append(args, "--repo", slug)
}

// filterEmpty returns in with empty / whitespace-only entries removed.
// Used when splitting `git diff --cached --name-only` output, which
// emits a trailing empty entry when the diff is empty.
func filterEmpty(in []string) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}
