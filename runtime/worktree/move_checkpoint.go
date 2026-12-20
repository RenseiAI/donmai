package worktree

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/internal/gitexec"
)

// MoveCheckpointRefPrefix is the non-branch git ref namespace used to store
// session move checkpoints without mutating any work branch (ADR-2026-11-23 D5).
const MoveCheckpointRefPrefix = "refs/donmai/move-checkpoints/"

const (
	moveCheckpointTrailerMoveID     = "Donmai-Move-ID:"
	moveCheckpointTrailerWorkBranch = "Donmai-Work-Branch:"
	moveCheckpointTrailerBaseCommit = "Donmai-Base-Commit:"
	defaultMoveCheckpointGitTimeout = 60 * time.Second
)

// Sentinel errors for git move checkpoint operations.
var (
	// ErrInvalidMoveID is returned when a move identifier violates the strict
	// ref-safe allowlist.
	ErrInvalidMoveID = errors.New("runtime/worktree: invalid move id")
	// ErrMoveCheckpointDetachedHEAD is returned when a workarea repository has
	// a detached HEAD (no named work branch to restore on materialization).
	ErrMoveCheckpointDetachedHEAD = errors.New("runtime/worktree: detached HEAD cannot be checkpointed for move")
	// ErrMoveCheckpointPushFailed is returned when pushing a move checkpoint
	// commit to the remote fails.
	ErrMoveCheckpointPushFailed = errors.New("runtime/worktree: move checkpoint push failed")
	// ErrMoveCheckpointMaterializeFailed is returned when materializing a
	// successor workarea from a move checkpoint fails.
	ErrMoveCheckpointMaterializeFailed = errors.New("runtime/worktree: materialize from move checkpoint failed")
	// ErrMoveCheckpointDeleteFailed is returned when deleting a remote move
	// checkpoint ref fails.
	ErrMoveCheckpointDeleteFailed = errors.New("runtime/worktree: delete move checkpoint failed")
)

var moveIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// MoveCheckpointError is a typed error describing a git move checkpoint
// operation failure on a specific repository and ref.
type MoveCheckpointError struct {
	Op       string
	RepoPath string
	Remote   string
	Ref      string
	Detail   string
	Err      error
}

// Error implements error.
func (e *MoveCheckpointError) Error() string {
	if e == nil {
		return ""
	}
	base := fmt.Sprintf("runtime/worktree: move checkpoint %s", e.Op)
	if e.RepoPath != "" {
		base += fmt.Sprintf(" repo=%q", e.RepoPath)
	}
	if e.Ref != "" {
		base += fmt.Sprintf(" ref=%q", e.Ref)
	}
	if e.Detail != "" {
		return fmt.Sprintf("%s: %v (%s)", base, e.Err, e.Detail)
	}
	return fmt.Sprintf("%s: %v", base, e.Err)
}

// Unwrap returns the underlying sentinel/cause error.
func (e *MoveCheckpointError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// ValidateMoveID validates moveID against a strict ref-safe allowlist so it
// can never perform git ref traversal, option injection, or path traversal.
func ValidateMoveID(moveID string) error {
	if !moveIDPattern.MatchString(moveID) ||
		strings.Contains(moveID, "..") ||
		strings.HasSuffix(moveID, ".") ||
		strings.HasSuffix(moveID, ".lock") {
		return fmt.Errorf("%w: %q", ErrInvalidMoveID, moveID)
	}
	return nil
}

// MoveCheckpointRef returns the canonical non-branch checkpoint ref for moveID.
func MoveCheckpointRef(moveID string) (string, error) {
	if err := ValidateMoveID(moveID); err != nil {
		return "", err
	}
	return MoveCheckpointRefPrefix + moveID, nil
}

// ValidateMoveCheckpointRef validates a full checkpoint ref and returns its
// embedded move ID.
func ValidateMoveCheckpointRef(ref string) (string, error) {
	if !strings.HasPrefix(ref, MoveCheckpointRefPrefix) {
		return "", fmt.Errorf("%w: ref must start with %q", ErrInvalidMoveID, MoveCheckpointRefPrefix)
	}
	moveID := strings.TrimPrefix(ref, MoveCheckpointRefPrefix)
	if err := ValidateMoveID(moveID); err != nil {
		return "", err
	}
	return moveID, nil
}

func validateMoveRemoteName(remote string) error {
	if !moveIDPattern.MatchString(remote) || strings.Contains(remote, "..") {
		return fmt.Errorf("runtime/worktree: invalid git remote name %q", remote)
	}
	return nil
}

// MoveCheckpointRepo records the pushed checkpoint commit and metadata for one
// repository inside a workarea.
type MoveCheckpointRepo struct {
	RepoPath      string   `json:"repoPath"`
	Remote        string   `json:"remote"`
	RemoteURL     string   `json:"remoteUrl,omitempty"`
	Branch        string   `json:"branch"`
	BaseCommitSHA string   `json:"baseCommitSha"`
	CheckpointSHA string   `json:"checkpointSha"`
	CheckpointRef string   `json:"checkpointRef"`
	IgnoredFiles  []string `json:"ignoredFiles,omitempty"`
}

// MoveCheckpointResult records every pushed repository checkpoint and every
// excluded file (ignored files and outside-repo root files) that did not cross.
type MoveCheckpointResult struct {
	MoveID     string               `json:"moveId"`
	Repos      []MoveCheckpointRepo `json:"repos"`
	NotCrossed []string             `json:"notCrossed,omitempty"`
}

// CreateMoveCheckpointOptions configures CreateMoveCheckpoint.
type CreateMoveCheckpointOptions struct {
	// Remote selects the git remote name to push to. Defaults to "origin".
	Remote string
	// ExtraNotCrossed lists additional paths known to have been left behind
	// outside any repository.
	ExtraNotCrossed []string
	// GitAuth, when non-nil, resolves the per-invocation URL-scoped HTTP
	// authorization header (matching Manager's publication auth seam). When
	// nil, CreateMoveCheckpoint falls back to any URL-scoped inherited
	// `http.<url>.extraHeader` entry from the process environment.
	GitAuth GitAuth
}

// DeleteMoveCheckpointOptions configures DeleteMoveCheckpointWithOptions.
type DeleteMoveCheckpointOptions struct {
	// GitAuth, when non-nil, resolves the per-invocation URL-scoped HTTP
	// authorization header for HTTPS remotes.
	GitAuth GitAuth
}

type discoveredWorkareaRepo struct {
	relPath string
	absPath string
}

// CreateMoveCheckpoint captures every repository under workareaRoot into one
// detached commit pushed to refs/donmai/move-checkpoints/<moveID> without
// mutating any work branch HEAD or real git index and without executing any
// repository-controlled git hooks, clean/smudge/process filters, fsmonitor, or
// config included via include.path/includeIf. Staged index state is preserved
// via a reachable second parent commit when the real index differs from HEAD.
// Ignored files inside each repository and files outside every repository
// under workareaRoot are excluded and listed in Result.NotCrossed.
//
// If pushing any repository fails, already-pushed refs from this call are
// deleted best-effort and a typed error wrapping ErrMoveCheckpointPushFailed
// is returned.
func CreateMoveCheckpoint(
	ctx context.Context,
	workareaRoot, moveID string,
	opts CreateMoveCheckpointOptions,
) (*MoveCheckpointResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	checkpointRef, err := MoveCheckpointRef(moveID)
	if err != nil {
		return nil, err
	}
	remote := strings.TrimSpace(opts.Remote)
	if remote == "" {
		remote = originRemote
	}
	if err := validateMoveRemoteName(remote); err != nil {
		return nil, err
	}
	absRoot, err := filepath.Abs(strings.TrimSpace(workareaRoot))
	if err != nil {
		return nil, fmt.Errorf("runtime/worktree: resolve workarea root: %w", err)
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return nil, fmt.Errorf("runtime/worktree: stat workarea root: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("runtime/worktree: workarea root %q is not a directory", absRoot)
	}

	repos, outsideFiles, err := discoverWorkareaRepos(absRoot)
	if err != nil {
		return nil, err
	}

	result := &MoveCheckpointResult{
		MoveID: moveID,
		Repos:  make([]MoveCheckpointRepo, 0, len(repos)),
	}
	notCrossedSet := make(map[string]struct{}, len(outsideFiles)+len(opts.ExtraNotCrossed))
	for _, f := range outsideFiles {
		notCrossedSet[f] = struct{}{}
	}
	for _, f := range opts.ExtraNotCrossed {
		if cleaned := normalizeRelListPath(f); cleaned != "" {
			notCrossedSet[cleaned] = struct{}{}
		}
	}

	var pushed []MoveCheckpointRepo
	rollback := func() {
		rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		for _, prev := range pushed {
			if prev.RemoteURL != "" {
				_ = DeleteMoveCheckpointWithOptions(rollbackCtx, prev.RemoteURL, moveID, DeleteMoveCheckpointOptions{
					GitAuth: opts.GitAuth,
				})
			}
		}
	}

	for _, repo := range repos {
		rec, pushErr := createRepoMoveCheckpoint(ctx, repo, remote, moveID, checkpointRef, opts.GitAuth)
		if pushErr != nil {
			rollback()
			return nil, pushErr
		}
		pushed = append(pushed, rec)
		result.Repos = append(result.Repos, rec)
		for _, ig := range rec.IgnoredFiles {
			if repo.relPath == "." {
				notCrossedSet[ig] = struct{}{}
			} else {
				notCrossedSet[repo.relPath+"/"+ig] = struct{}{}
			}
		}
	}

	if len(notCrossedSet) > 0 {
		result.NotCrossed = make([]string, 0, len(notCrossedSet))
		for path := range notCrossedSet {
			result.NotCrossed = append(result.NotCrossed, path)
		}
		slices.Sort(result.NotCrossed)
	}
	return result, nil
}

func discoverWorkareaRepos(absRoot string) ([]discoveredWorkareaRepo, []string, error) {
	if _, err := os.Lstat(filepath.Join(absRoot, ".git")); err == nil {
		return []discoveredWorkareaRepo{{relPath: ".", absPath: absRoot}}, nil, nil
	}
	var (
		repos   []discoveredWorkareaRepo
		outside []string
	)
	err := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if path == absRoot {
			return nil
		}
		rel, err := filepath.Rel(absRoot, path)
		if err != nil {
			return err
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			if _, statErr := os.Lstat(filepath.Join(path, ".git")); statErr == nil {
				repos = append(repos, discoveredWorkareaRepo{
					relPath: relSlash,
					absPath: path,
				})
				return filepath.SkipDir
			}
			return nil
		}
		outside = append(outside, relSlash)
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("runtime/worktree: scan workarea root: %w", err)
	}
	slices.SortFunc(repos, func(a, b discoveredWorkareaRepo) int {
		return strings.Compare(a.relPath, b.relPath)
	})
	slices.Sort(outside)
	return repos, outside, nil
}

func moveCheckpointHardenedConfig() []string {
	return []string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.bare=false",
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		"-c", "credential.helper=",
		"-c", "core.askPass=/usr/bin/false",
		"-c", "core.sshCommand=/usr/bin/ssh -F /dev/null -o BatchMode=yes -o ProxyCommand=none -o ProxyJump=none -o PermitLocalCommand=no",
		"-c", "http.proxy=",
		"-c", "https.proxy=",
		"-c", "protocol.allow=never",
		"-c", "protocol.file.allow=always",
		"-c", "protocol.http.allow=always",
		"-c", "protocol.https.allow=always",
		"-c", "protocol.ssh.allow=always",
		"-c", "submodule.recurse=false",
		"-c", "core.autocrlf=false",
		"-c", "core.safecrlf=false",
		"-c", "core.attributesFile=/dev/null",
		"-c", "diff.external=",
		"-c", "core.pager=cat",
	}
}

// neutralizeLocalRepoConfig reads the repository's local config key names
// WITH --includes (so include.path and includeIf directives are expanded)
// without executing any hooks, filters, or fsmonitor, and builds `-c`
// overrides neutralizing every filter/diff/merge/remote helper key that could
// otherwise cause git to execute session-controlled commands during local
// inspection commands. Remote push/fetch/delete additionally execute from a
// fresh daemon-owned temporary bare repository so no session-written config is
// ever loaded for network/remote operations.
func neutralizeLocalRepoConfig(ctx context.Context, repoAbs string) ([]string, error) {
	base := moveCheckpointHardenedConfig()
	listArgs := append(append([]string{}, base...), "-C", repoAbs, "config", "--local", "--includes", "--name-only", "--list")
	out, err := runMoveGit(ctx, "", "", nil, nil, listArgs...)
	if err != nil {
		return nil, fmt.Errorf("inspect local git config: %w (%s)", err, gitDetail(out))
	}
	extra := make([]string, 0, 16)
	seen := make(map[string]struct{})
	addOverride := func(k, v string) {
		token := k + "=" + v
		if _, dup := seen[token]; dup {
			return
		}
		seen[token] = struct{}{}
		extra = append(extra, "-c", token)
	}

	for _, rawKey := range strings.Split(string(out), "\n") {
		key := strings.TrimSpace(rawKey)
		if key == "" {
			continue
		}
		lower := strings.ToLower(key)
		switch {
		case strings.HasPrefix(lower, "filter."):
			rest := key[len("filter."):]
			if idx := strings.LastIndex(rest, "."); idx > 0 {
				driver := rest[:idx]
				attr := strings.ToLower(rest[idx+1:])
				switch attr {
				case "clean", "smudge", "process":
					addOverride(key, "")
					addOverride("filter."+driver+".required", "false")
				case "required":
					addOverride(key, "false")
				}
			}
		case strings.HasPrefix(lower, "diff.") &&
			(strings.HasSuffix(lower, ".textconv") || strings.HasSuffix(lower, ".command") || strings.HasSuffix(lower, ".external")):
			addOverride(key, "")
		case strings.HasPrefix(lower, "merge.") && strings.HasSuffix(lower, ".driver"):
			addOverride(key, "")
		case (strings.HasPrefix(lower, "remote.") && strings.HasSuffix(lower, ".proxy")) ||
			lower == "http.proxy" || lower == "https.proxy" || lower == "core.editor" || lower == "core.sshcommand":
			addOverride(key, "")
		}
	}
	return append(base, extra...), nil
}

func withGitConfig(config []string, args ...string) []string {
	out := make([]string, 0, len(config)+len(args))
	out = append(out, config...)
	out = append(out, args...)
	return out
}

func resolveMoveCheckpointAuth(ctx context.Context, gitAuth GitAuth, remoteURL string) (dialURL, authHeader string, err error) {
	dialURL = strings.TrimSpace(remoteURL)
	if dialURL == "" {
		return "", "", nil
	}
	if gitAuth != nil {
		header, _, authErr := gitAuth(ctx, dialURL)
		if authErr != nil {
			return "", "", fmt.Errorf("resolve move checkpoint git auth: %w", authErr)
		}
		if header != "" && !validPublicationAuthHeader(header) {
			return "", "", errors.New("invalid move checkpoint git authorization header")
		}
		if clean, stripped := gitexec.CleanURL(dialURL); stripped {
			dialURL = clean
		}
		return dialURL, header, nil
	}
	header, inheritErr := inheritedPublicationAuthHeader(dialURL)
	if inheritErr != nil {
		return "", "", inheritErr
	}
	return dialURL, header, nil
}

func createRepoMoveCheckpoint(
	ctx context.Context,
	repo discoveredWorkareaRepo,
	remote, moveID, checkpointRef string,
	gitAuth GitAuth,
) (MoveCheckpointRepo, error) {
	repoConfig, err := neutralizeLocalRepoConfig(ctx, repo.absPath)
	if err != nil {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "harden-config",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}

	baseOut, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(repoConfig, "-C", repo.absPath, "rev-parse", "--verify", "HEAD^{commit}")...)
	if err != nil {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "rev-parse-head",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   gitDetail(baseOut),
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}
	baseSHA := strings.TrimSpace(string(baseOut))
	if !branchTipSHA(baseSHA) {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "rev-parse-head",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   baseSHA,
			Err:      fmt.Errorf("%w: invalid HEAD commit sha", ErrMoveCheckpointPushFailed),
		}
	}

	baseTreeOut, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(repoConfig, "-C", repo.absPath, "rev-parse", "--verify", baseSHA+"^{tree}")...)
	if err != nil {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "rev-parse-base-tree",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   gitDetail(baseTreeOut),
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}
	baseTreeSHA := strings.TrimSpace(string(baseTreeOut))

	branchOut, branchErr := runMoveGit(ctx, "", "", nil, nil, withGitConfig(repoConfig, "-C", repo.absPath, "symbolic-ref", "--quiet", "--short", "HEAD")...)
	branch := strings.TrimSpace(string(branchOut))
	if branchErr != nil || branch == "" {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "symbolic-ref",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   gitDetail(branchOut),
			Err:      ErrMoveCheckpointDetachedHEAD,
		}
	}
	if err := ValidateBranchBaseRef(branch); err != nil {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "validate-branch",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}

	remoteURLOut, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(repoConfig, "-C", repo.absPath, "remote", "get-url", "--", remote)...)
	if err != nil {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "remote-url",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   gitDetail(remoteURLOut),
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}
	remoteURL := strings.TrimSpace(string(remoteURLOut))
	if !safePublicationRepository(remoteURL) {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "remote-url",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   "unsupported remote URL scheme",
			Err:      ErrMoveCheckpointPushFailed,
		}
	}

	dialURL, authHeader, err := resolveMoveCheckpointAuth(ctx, gitAuth, remoteURL)
	if err != nil {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "resolve-auth",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}

	objDirOut, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(repoConfig, "-C", repo.absPath, "rev-parse", "--git-path", "objects")...)
	if err != nil {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "objects-dir",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   gitDetail(objDirOut),
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}
	objectsDir := strings.TrimSpace(string(objDirOut))
	if !filepath.IsAbs(objectsDir) {
		objectsDir = filepath.Join(repo.absPath, objectsDir)
	}

	ignoredOut, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(repoConfig, "-C", repo.absPath, "ls-files", "--others", "--ignored", "--exclude-standard", "-z")...)
	if err != nil {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "list-ignored",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   gitDetail(ignoredOut),
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}
	var ignoredFiles []string
	for _, entry := range strings.Split(string(ignoredOut), "\x00") {
		if cleaned := normalizeRelListPath(entry); cleaned != "" {
			ignoredFiles = append(ignoredFiles, cleaned)
		}
	}
	slices.Sort(ignoredFiles)

	tmpDir, err := os.MkdirTemp("", "donmai-move-idx-*")
	if err != nil {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "temp-index",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	// Snapshot the predecessor's real index tree read-only (write-tree reads
	// .git/index without mutating it or running filters) so staged changes are
	// faithfully preserved alongside unstaged working-tree edits.
	commitEnv := []string{
		"GIT_AUTHOR_NAME=Donmai Move Checkpoint",
		"GIT_AUTHOR_EMAIL=checkpoint@donmai.local",
		"GIT_COMMITTER_NAME=Donmai Move Checkpoint",
		"GIT_COMMITTER_EMAIL=checkpoint@donmai.local",
	}
	var stagedCommitSHA string
	if stagedTreeOut, stErr := runMoveGit(ctx, "", "", commitEnv, nil, withGitConfig(repoConfig, "-C", repo.absPath, "write-tree")...); stErr == nil {
		stagedTreeSHA := strings.TrimSpace(string(stagedTreeOut))
		if branchTipSHA(stagedTreeSHA) && stagedTreeSHA != baseTreeSHA {
			stagedCommitOut, scErr := runMoveGit(ctx, "", "", commitEnv, nil, withGitConfig(repoConfig, "-C", repo.absPath, "commit-tree", stagedTreeSHA, "-p", baseSHA, "-m", "donmai move checkpoint staged index")...)
			if scErr != nil {
				return MoveCheckpointRepo{}, &MoveCheckpointError{
					Op:       "commit-staged-tree",
					RepoPath: repo.relPath,
					Remote:   remote,
					Ref:      checkpointRef,
					Detail:   gitDetail(stagedCommitOut),
					Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, scErr),
				}
			}
			stagedCommitSHA = strings.TrimSpace(string(stagedCommitOut))
		}
	}

	tmpIndex := filepath.Join(tmpDir, "index")
	idxEnv := append([]string{"GIT_INDEX_FILE=" + tmpIndex}, commitEnv...)

	// Build the temporary index without invoking `git add` or clean/smudge
	// filters: seed from baseSHA, hash raw working-tree bytes with
	// `hash-object --no-filters -w`, and update the temp index via
	// `update-index --cacheinfo` / `--force-remove`.
	if err := stageWorkingTreeWithoutFilters(ctx, repo.absPath, baseSHA, repoConfig, idxEnv); err != nil {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "stage-working-tree",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}

	treeOut, err := runMoveGit(ctx, "", "", idxEnv, nil, withGitConfig(repoConfig, "-C", repo.absPath, "write-tree")...)
	if err != nil {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "write-tree",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   gitDetail(treeOut),
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}
	treeSHA := strings.TrimSpace(string(treeOut))
	if !branchTipSHA(treeSHA) {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "write-tree",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   treeSHA,
			Err:      fmt.Errorf("%w: invalid tree sha", ErrMoveCheckpointPushFailed),
		}
	}

	commitMsg := formatMoveCheckpointCommitMessage(moveID, branch, baseSHA)
	commitArgs := []string{"-C", repo.absPath, "commit-tree", treeSHA, "-p", baseSHA}
	if stagedCommitSHA != "" {
		commitArgs = append(commitArgs, "-p", stagedCommitSHA)
	}
	commitArgs = append(commitArgs, "-m", commitMsg)
	commitOut, err := runMoveGit(ctx, "", "", idxEnv, nil, withGitConfig(repoConfig, commitArgs...)...)
	if err != nil {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "commit-tree",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   gitDetail(commitOut),
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}
	checkpointSHA := strings.TrimSpace(string(commitOut))
	if !branchTipSHA(checkpointSHA) {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "commit-tree",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   checkpointSHA,
			Err:      fmt.Errorf("%w: invalid checkpoint commit sha", ErrMoveCheckpointPushFailed),
		}
	}

	// Push from a fresh daemon-owned temporary bare repository borrowing the
	// workarea's objects via GIT_ALTERNATE_OBJECT_DIRECTORIES so NO session-
	// written .git/config, include.path, or includeIf can ever be loaded during
	// the remote push, and explicitly pin --receive-pack=git-receive-pack.
	pushRepoDir := filepath.Join(tmpDir, "push.git")
	baseCfg := moveCheckpointHardenedConfig()
	if out, initErr := runMoveGit(ctx, "", "", nil, nil, withGitConfig(baseCfg, "init", "--bare", "--", pushRepoDir)...); initErr != nil {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "push-init",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   gitDetail(out),
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, initErr),
		}
	}

	refspec := checkpointSHA + ":" + checkpointRef
	pushEnv := []string{"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + objectsDir}
	if out, err := runMoveGit(ctx, dialURL, authHeader, pushEnv, nil, withGitConfig(baseCfg, "-C", pushRepoDir, "push", "--no-verify", "--receive-pack=git-receive-pack", "--", dialURL, refspec)...); err != nil {
		return MoveCheckpointRepo{}, &MoveCheckpointError{
			Op:       "push",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   gitDetail(out),
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}

	return MoveCheckpointRepo{
		RepoPath:      repo.relPath,
		Remote:        remote,
		RemoteURL:     dialURL,
		Branch:        branch,
		BaseCommitSHA: baseSHA,
		CheckpointSHA: checkpointSHA,
		CheckpointRef: checkpointRef,
		IgnoredFiles:  ignoredFiles,
	}, nil
}

// stageWorkingTreeWithoutFilters populates the temporary index referenced by
// idxEnv from baseSHA plus every tracked modification/deletion and non-ignored
// untracked file in repoAbs without executing clean/smudge/process filters.
func stageWorkingTreeWithoutFilters(
	ctx context.Context,
	repoAbs, baseSHA string,
	repoConfig, idxEnv []string,
) error {
	if out, err := runMoveGit(ctx, "", "", idxEnv, nil, withGitConfig(repoConfig, "-C", repoAbs, "read-tree", baseSHA)...); err != nil {
		return fmt.Errorf("read-tree %s: %w (%s)", baseSHA, err, gitDetail(out))
	}

	stageOut, err := runMoveGit(ctx, "", "", idxEnv, nil, withGitConfig(repoConfig, "-C", repoAbs, "ls-files", "--stage", "-z")...)
	if err != nil {
		return fmt.Errorf("ls-files --stage: %w (%s)", err, gitDetail(stageOut))
	}
	for _, record := range strings.Split(string(stageOut), "\x00") {
		if record == "" {
			continue
		}
		meta, relPath, found := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !found || len(fields) != 3 || !filepath.IsLocal(relPath) {
			return fmt.Errorf("invalid index entry %q", record)
		}
		origMode, origOID := fields[0], fields[1]
		if origMode == "160000" {
			// Preserve submodule gitlink as-is without recursing into it.
			continue
		}
		fullPath := filepath.Join(repoAbs, filepath.FromSlash(relPath))
		info, statErr := os.Lstat(fullPath)
		if os.IsNotExist(statErr) {
			if out, rmErr := runMoveGit(ctx, "", "", idxEnv, nil, withGitConfig(repoConfig, "-C", repoAbs, "update-index", "--force-remove", "--", relPath)...); rmErr != nil {
				return fmt.Errorf("remove deleted path %q from temp index: %w (%s)", relPath, rmErr, gitDetail(out))
			}
			continue
		}
		if statErr != nil {
			return fmt.Errorf("stat tracked path %q: %w", relPath, statErr)
		}
		if err := stagePathIfChanged(ctx, repoAbs, relPath, fullPath, info, origMode, origOID, repoConfig, idxEnv); err != nil {
			return err
		}
	}

	otherOut, err := runMoveGit(ctx, "", "", idxEnv, nil, withGitConfig(repoConfig, "-C", repoAbs, "ls-files", "--others", "--exclude-standard", "-z")...)
	if err != nil {
		return fmt.Errorf("ls-files --others: %w (%s)", err, gitDetail(otherOut))
	}
	for _, relPath := range strings.Split(string(otherOut), "\x00") {
		if relPath == "" {
			continue
		}
		if !filepath.IsLocal(relPath) {
			return fmt.Errorf("invalid untracked path %q", relPath)
		}
		fullPath := filepath.Join(repoAbs, filepath.FromSlash(relPath))
		info, statErr := os.Lstat(fullPath)
		if os.IsNotExist(statErr) || (statErr == nil && info.IsDir()) {
			continue
		}
		if statErr != nil {
			return fmt.Errorf("stat untracked path %q: %w", relPath, statErr)
		}
		if err := stagePathIfChanged(ctx, repoAbs, relPath, fullPath, info, "", "", repoConfig, idxEnv); err != nil {
			return err
		}
	}
	return nil
}

func stagePathIfChanged(
	ctx context.Context,
	repoAbs, relPath, fullPath string,
	info os.FileInfo,
	origMode, origOID string,
	repoConfig, idxEnv []string,
) error {
	var (
		newMode string
		newOID  string
	)
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(fullPath)
		if err != nil {
			return fmt.Errorf("readlink %q: %w", relPath, err)
		}
		newMode = "120000"
		oidOut, err := runMoveGit(ctx, "", "", idxEnv, []byte(target), withGitConfig(repoConfig, "-C", repoAbs, "hash-object", "--no-filters", "-w", "--stdin")...)
		if err != nil {
			return fmt.Errorf("hash symlink %q: %w (%s)", relPath, err, gitDetail(oidOut))
		}
		newOID = strings.TrimSpace(string(oidOut))
	case info.Mode().IsRegular():
		newMode = "100644"
		if info.Mode().Perm()&0o111 != 0 {
			newMode = "100755"
		}
		if origMode != "" && origOID != "" {
			probeOut, err := runMoveGit(ctx, "", "", idxEnv, nil, withGitConfig(repoConfig, "-C", repoAbs, "hash-object", "--no-filters", "--", relPath)...)
			if err != nil {
				return fmt.Errorf("hash tracked file %q: %w (%s)", relPath, err, gitDetail(probeOut))
			}
			probeOID := strings.TrimSpace(string(probeOut))
			if newMode == origMode && probeOID == origOID {
				return nil
			}
		}
		oidOut, err := runMoveGit(ctx, "", "", idxEnv, nil, withGitConfig(repoConfig, "-C", repoAbs, "hash-object", "--no-filters", "-w", "--", relPath)...)
		if err != nil {
			return fmt.Errorf("write object for %q: %w (%s)", relPath, err, gitDetail(oidOut))
		}
		newOID = strings.TrimSpace(string(oidOut))
	default:
		// Ignore sockets/FIFOs/devices.
		return nil
	}

	if !branchTipSHA(newOID) {
		return fmt.Errorf("invalid blob sha %q for %q", newOID, relPath)
	}
	if newMode == origMode && newOID == origOID {
		return nil
	}
	cacheInfo := newMode + "," + newOID + "," + relPath
	if out, err := runMoveGit(ctx, "", "", idxEnv, nil, withGitConfig(repoConfig, "-C", repoAbs, "update-index", "--add", "--cacheinfo", cacheInfo)...); err != nil {
		return fmt.Errorf("update-index %q: %w (%s)", relPath, err, gitDetail(out))
	}
	return nil
}

// MaterializeMoveCheckpointSpec configures MaterializeFromMoveCheckpoint.
type MaterializeMoveCheckpointSpec struct {
	// TargetDir is the clean directory into which the repository is
	// materialized.
	TargetDir string
	// RemoteURL is the git remote URL or bare remote path containing the
	// checkpoint ref.
	RemoteURL string
	// MoveID is the move identifier. Optional when CheckpointRef is supplied.
	MoveID string
	// CheckpointRef is the full ref (refs/donmai/move-checkpoints/<move-id>).
	// Derived from MoveID when empty.
	CheckpointRef string
	// WorkBranch overrides the work branch name to restore. When empty, the
	// branch name is read from the checkpoint commit's Donmai-Work-Branch
	// trailer.
	WorkBranch string
	// ExpectedBaseCommitSHA, when non-empty, requires the checkpoint's base
	// commit (first parent) to match this exact SHA.
	ExpectedBaseCommitSHA string
	// GitAuth, when non-nil, resolves the per-invocation URL-scoped HTTP
	// authorization header for HTTPS remotes.
	GitAuth GitAuth
}

// MaterializeMoveCheckpointResult describes a freshly materialized successor
// repository restored from a move checkpoint.
type MaterializeMoveCheckpointResult struct {
	TargetDir     string `json:"targetDir"`
	Branch        string `json:"branch"`
	BaseCommitSHA string `json:"baseCommitSha"`
	CheckpointSHA string `json:"checkpointSha"`
	CheckpointRef string `json:"checkpointRef"`
}

// MaterializeFromMoveCheckpoint creates a fresh successor repository in
// spec.TargetDir from the remote move checkpoint ref, restores the work branch
// under its original name at the original base commit, and replays all
// checkpointed changes (staged index state, unstaged modifications, deletions,
// and non-ignored untracked files) using hardened git execution with hooks,
// filters, and fsmonitor disabled.
func MaterializeFromMoveCheckpoint(
	ctx context.Context,
	spec MaterializeMoveCheckpointSpec,
) (*MaterializeMoveCheckpointResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	checkpointRef := strings.TrimSpace(spec.CheckpointRef)
	if checkpointRef == "" {
		var err error
		checkpointRef, err = MoveCheckpointRef(spec.MoveID)
		if err != nil {
			return nil, err
		}
	} else if _, err := ValidateMoveCheckpointRef(checkpointRef); err != nil {
		return nil, err
	}

	remoteURL := strings.TrimSpace(spec.RemoteURL)
	if !safePublicationRepository(remoteURL) {
		return nil, &MoveCheckpointError{
			Op:     "materialize",
			Remote: remoteURL,
			Ref:    checkpointRef,
			Detail: "unsupported or empty remote URL",
			Err:    ErrMoveCheckpointMaterializeFailed,
		}
	}

	dialURL, authHeader, err := resolveMoveCheckpointAuth(ctx, spec.GitAuth, remoteURL)
	if err != nil {
		return nil, &MoveCheckpointError{
			Op:     "resolve-auth",
			Remote: remoteURL,
			Ref:    checkpointRef,
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
		}
	}

	targetDir, err := filepath.Abs(strings.TrimSpace(spec.TargetDir))
	if err != nil || targetDir == "" {
		return nil, &MoveCheckpointError{
			Op:  "materialize",
			Ref: checkpointRef,
			Err: fmt.Errorf("%w: invalid target directory", ErrMoveCheckpointMaterializeFailed),
		}
	}
	if err := ensureCleanTargetDir(targetDir); err != nil {
		return nil, &MoveCheckpointError{
			Op:  "materialize",
			Ref: checkpointRef,
			Err: fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
		}
	}

	cfg := moveCheckpointHardenedConfig()

	if out, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "init", "--", targetDir)...); err != nil {
		return nil, &MoveCheckpointError{
			Op:     "init",
			Ref:    checkpointRef,
			Detail: gitDetail(out),
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
		}
	}
	if out, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "-C", targetDir, "remote", "add", originRemote, "--", dialURL)...); err != nil {
		return nil, &MoveCheckpointError{
			Op:     "remote-add",
			Remote: originRemote,
			Ref:    checkpointRef,
			Detail: gitDetail(out),
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
		}
	}
	fetchSpec := checkpointRef + ":" + checkpointRef
	if out, err := runMoveGit(ctx, dialURL, authHeader, nil, nil, withGitConfig(cfg, "-C", targetDir, "fetch", "--no-tags", "--upload-pack=git-upload-pack", "--", originRemote, fetchSpec)...); err != nil {
		return nil, &MoveCheckpointError{
			Op:     "fetch",
			Remote: originRemote,
			Ref:    checkpointRef,
			Detail: gitDetail(out),
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
		}
	}

	chkOut, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "-C", targetDir, "rev-parse", "--verify", checkpointRef+"^{commit}")...)
	if err != nil {
		return nil, &MoveCheckpointError{
			Op:     "resolve-checkpoint",
			Ref:    checkpointRef,
			Detail: gitDetail(chkOut),
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
		}
	}
	checkpointSHA := strings.TrimSpace(string(chkOut))
	if !branchTipSHA(checkpointSHA) {
		return nil, &MoveCheckpointError{
			Op:     "resolve-checkpoint",
			Ref:    checkpointRef,
			Detail: checkpointSHA,
			Err:    fmt.Errorf("%w: invalid checkpoint commit sha", ErrMoveCheckpointMaterializeFailed),
		}
	}

	baseOut, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "-C", targetDir, "rev-parse", "--verify", checkpointSHA+"^1^{commit}")...)
	if err != nil {
		return nil, &MoveCheckpointError{
			Op:     "resolve-base",
			Ref:    checkpointRef,
			Detail: gitDetail(baseOut),
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
		}
	}
	baseSHA := strings.TrimSpace(string(baseOut))
	if !branchTipSHA(baseSHA) {
		return nil, &MoveCheckpointError{
			Op:     "resolve-base",
			Ref:    checkpointRef,
			Detail: baseSHA,
			Err:    fmt.Errorf("%w: invalid base commit sha", ErrMoveCheckpointMaterializeFailed),
		}
	}
	if expected := strings.TrimSpace(spec.ExpectedBaseCommitSHA); expected != "" && !strings.EqualFold(expected, baseSHA) {
		return nil, &MoveCheckpointError{
			Op:     "verify-base",
			Ref:    checkpointRef,
			Detail: fmt.Sprintf("got %s, want %s", baseSHA, expected),
			Err:    ErrMoveCheckpointMaterializeFailed,
		}
	}

	workBranch := strings.TrimSpace(spec.WorkBranch)
	if workBranch == "" {
		msgOut, msgErr := runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "-C", targetDir, "log", "-1", "--format=%B", checkpointSHA)...)
		if msgErr == nil {
			workBranch = parseMoveCheckpointTrailer(string(msgOut), moveCheckpointTrailerWorkBranch)
		}
	}
	if err := ValidateBranchBaseRef(workBranch); err != nil {
		return nil, &MoveCheckpointError{
			Op:  "validate-branch",
			Ref: checkpointRef,
			Err: fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
		}
	}

	// Restore the work branch at its original base commit, replay the
	// checkpoint working tree, and restore the exact staged index tree (if
	// parent 2 recorded staged changes) or reset the index back to baseSHA.
	if out, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "-C", targetDir, "checkout", "-B", workBranch, baseSHA)...); err != nil {
		return nil, &MoveCheckpointError{
			Op:     "checkout-branch",
			Ref:    checkpointRef,
			Detail: gitDetail(out),
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
		}
	}
	if out, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "-C", targetDir, "read-tree", "-u", "--reset", checkpointSHA)...); err != nil {
		return nil, &MoveCheckpointError{
			Op:     "replay-tree",
			Ref:    checkpointRef,
			Detail: gitDetail(out),
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
		}
	}
	if stagedOut, stagedErr := runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "-C", targetDir, "rev-parse", "--verify", "--quiet", checkpointSHA+"^2^{tree}")...); stagedErr == nil {
		stagedTree := strings.TrimSpace(string(stagedOut))
		if branchTipSHA(stagedTree) {
			if out, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "-C", targetDir, "read-tree", stagedTree)...); err != nil {
				return nil, &MoveCheckpointError{
					Op:     "restore-staged-index",
					Ref:    checkpointRef,
					Detail: gitDetail(out),
					Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
				}
			}
		} else if out, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "-C", targetDir, "reset", "--mixed", baseSHA)...); err != nil {
			return nil, &MoveCheckpointError{
				Op:     "reset-index",
				Ref:    checkpointRef,
				Detail: gitDetail(out),
				Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
			}
		}
	} else if out, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "-C", targetDir, "reset", "--mixed", baseSHA)...); err != nil {
		return nil, &MoveCheckpointError{
			Op:     "reset-index",
			Ref:    checkpointRef,
			Detail: gitDetail(out),
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
		}
	}
	_, _ = runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "-C", targetDir, "update-ref", "-d", checkpointRef)...)

	return &MaterializeMoveCheckpointResult{
		TargetDir:     targetDir,
		Branch:        workBranch,
		BaseCommitSHA: baseSHA,
		CheckpointSHA: checkpointSHA,
		CheckpointRef: checkpointRef,
	}, nil
}

// MaterializeWorkareaFromMoveCheckpoint materializes every repository recorded
// in checkpoint into targetRoot, preserving relative repository paths for
// multi-repository workareas.
func MaterializeWorkareaFromMoveCheckpoint(
	ctx context.Context,
	targetRoot string,
	checkpoint *MoveCheckpointResult,
	gitAuth ...GitAuth,
) ([]MaterializeMoveCheckpointResult, error) {
	if checkpoint == nil {
		return nil, fmt.Errorf("%w: nil move checkpoint", ErrMoveCheckpointMaterializeFailed)
	}
	var auth GitAuth
	if len(gitAuth) > 0 {
		auth = gitAuth[0]
	}
	absRoot, err := filepath.Abs(strings.TrimSpace(targetRoot))
	if err != nil || absRoot == "" {
		return nil, fmt.Errorf("%w: invalid target root", ErrMoveCheckpointMaterializeFailed)
	}
	if err := os.MkdirAll(absRoot, 0o750); err != nil {
		return nil, fmt.Errorf("%w: create target root: %w", ErrMoveCheckpointMaterializeFailed, err)
	}
	out := make([]MaterializeMoveCheckpointResult, 0, len(checkpoint.Repos))
	for _, repo := range checkpoint.Repos {
		repoTarget := absRoot
		if repo.RepoPath != "" && repo.RepoPath != "." {
			if !filepath.IsLocal(repo.RepoPath) {
				return nil, fmt.Errorf("%w: non-local repo path %q", ErrMoveCheckpointMaterializeFailed, repo.RepoPath)
			}
			repoTarget = filepath.Join(absRoot, filepath.FromSlash(repo.RepoPath))
			rel, relErr := filepath.Rel(absRoot, repoTarget)
			if relErr != nil || !filepath.IsLocal(rel) {
				return nil, fmt.Errorf("%w: repo path %q escapes target root", ErrMoveCheckpointMaterializeFailed, repo.RepoPath)
			}
		}
		res, err := MaterializeFromMoveCheckpoint(ctx, MaterializeMoveCheckpointSpec{
			TargetDir:             repoTarget,
			RemoteURL:             repo.RemoteURL,
			MoveID:                checkpoint.MoveID,
			CheckpointRef:         repo.CheckpointRef,
			WorkBranch:            repo.Branch,
			ExpectedBaseCommitSHA: repo.BaseCommitSHA,
			GitAuth:               auth,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, *res)
	}
	return out, nil
}

// DeleteMoveCheckpoint deletes refs/donmai/move-checkpoints/<moveID> from
// remoteURL (for example on move-chain end) using hardened git execution.
// Deleting an already-absent ref is idempotent and returns nil.
func DeleteMoveCheckpoint(ctx context.Context, remoteURL, moveID string) error {
	return DeleteMoveCheckpointWithOptions(ctx, remoteURL, moveID, DeleteMoveCheckpointOptions{})
}

// DeleteMoveCheckpointWithOptions deletes refs/donmai/move-checkpoints/<moveID>
// from remoteURL using hardened git execution and optional per-invocation
// URL-scoped GitAuth credentials.
func DeleteMoveCheckpointWithOptions(
	ctx context.Context,
	remoteURL, moveID string,
	opts DeleteMoveCheckpointOptions,
) error {
	if ctx == nil {
		ctx = context.Background()
	}
	checkpointRef, err := MoveCheckpointRef(moveID)
	if err != nil {
		return err
	}
	remoteURL = strings.TrimSpace(remoteURL)
	if !safePublicationRepository(remoteURL) {
		return &MoveCheckpointError{
			Op:     "delete",
			Remote: remoteURL,
			Ref:    checkpointRef,
			Detail: "unsupported or empty remote URL",
			Err:    ErrMoveCheckpointDeleteFailed,
		}
	}

	dialURL, authHeader, err := resolveMoveCheckpointAuth(ctx, opts.GitAuth, remoteURL)
	if err != nil {
		return &MoveCheckpointError{
			Op:     "resolve-auth",
			Remote: remoteURL,
			Ref:    checkpointRef,
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointDeleteFailed, err),
		}
	}

	cfg := moveCheckpointHardenedConfig()

	lsOut, err := runMoveGit(ctx, dialURL, authHeader, nil, nil, withGitConfig(cfg, "ls-remote", "--upload-pack=git-upload-pack", "--", dialURL, checkpointRef)...)
	if err != nil {
		return &MoveCheckpointError{
			Op:     "delete-probe",
			Remote: dialURL,
			Ref:    checkpointRef,
			Detail: gitDetail(lsOut),
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointDeleteFailed, err),
		}
	}
	if strings.TrimSpace(string(lsOut)) == "" {
		return nil
	}

	tmpDir, err := os.MkdirTemp("", "donmai-move-del-*")
	if err != nil {
		return &MoveCheckpointError{
			Op:     "delete-init",
			Remote: dialURL,
			Ref:    checkpointRef,
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointDeleteFailed, err),
		}
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	if out, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "init", "--bare", "--", tmpDir)...); err != nil {
		return &MoveCheckpointError{
			Op:     "delete-init",
			Remote: dialURL,
			Ref:    checkpointRef,
			Detail: gitDetail(out),
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointDeleteFailed, err),
		}
	}
	if out, err := runMoveGit(ctx, dialURL, authHeader, nil, nil, withGitConfig(cfg, "-C", tmpDir, "push", "--no-verify", "--receive-pack=git-receive-pack", "--", dialURL, ":"+checkpointRef)...); err != nil {
		return &MoveCheckpointError{
			Op:     "delete",
			Remote: dialURL,
			Ref:    checkpointRef,
			Detail: gitDetail(out),
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointDeleteFailed, err),
		}
	}
	return nil
}

func ensureCleanTargetDir(targetDir string) error {
	info, err := os.Stat(targetDir)
	if os.IsNotExist(err) {
		return os.MkdirAll(targetDir, 0o750)
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("target path %q exists and is not a directory", targetDir)
	}
	entries, err := os.ReadDir(targetDir)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("target directory %q is not empty", targetDir)
	}
	return nil
}

func formatMoveCheckpointCommitMessage(moveID, branch, baseSHA string) string {
	var b strings.Builder
	b.WriteString("donmai move checkpoint\n\n")
	b.WriteString(moveCheckpointTrailerMoveID + " " + moveID + "\n")
	if branch != "" {
		b.WriteString(moveCheckpointTrailerWorkBranch + " " + branch + "\n")
	}
	b.WriteString(moveCheckpointTrailerBaseCommit + " " + baseSHA + "\n")
	return b.String()
}

func parseMoveCheckpointTrailer(message, prefix string) string {
	for _, line := range strings.Split(message, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, prefix) {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
		}
	}
	return ""
}

func normalizeRelListPath(raw string) string {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return ""
	}
	cleaned = filepath.ToSlash(filepath.Clean(cleaned))
	if cleaned == "." || cleaned == "" {
		return ""
	}
	return cleaned
}

func moveCheckpointGitEnv(remoteURL, authHeader string, extraEnv []string) []string {
	base := []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + os.Getenv("HOME"),
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
		"GCM_INTERACTIVE=never",
		"SSH_ASKPASS=/usr/bin/false",
		"GIT_SSH_COMMAND=/usr/bin/ssh -F /dev/null -o BatchMode=yes -o ProxyCommand=none -o ProxyJump=none -o PermitLocalCommand=no",
		"GIT_NO_REPLACE_OBJECTS=1",
	}
	if socket := os.Getenv("SSH_AUTH_SOCK"); socket != "" {
		base = append(base, "SSH_AUTH_SOCK="+socket)
	}
	if ca := os.Getenv("GIT_SSL_CAINFO"); filepath.IsAbs(ca) {
		base = append(base, "GIT_SSL_CAINFO="+ca)
	}
	env := gitexec.HardenedEnv(base, true, gitexec.Auth{
		Header:    authHeader,
		RemoteURL: remoteURL,
	})
	env = append(env, "GIT_ASKPASS=/usr/bin/false")
	if len(extraEnv) > 0 {
		env = append(env, extraEnv...)
	}
	return env
}

func runMoveGit(ctx context.Context, remoteURL, authHeader string, extraEnv []string, stdin []byte, args ...string) ([]byte, error) {
	runCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		runCtx, cancel = context.WithTimeout(ctx, defaultMoveCheckpointGitTimeout)
		defer cancel()
	}
	gitBin, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("runtime/worktree: git executable unavailable: %w", err)
	}
	cmd := exec.CommandContext(runCtx, gitBin, args...) //nolint:gosec // git binary is fixed; callers strictly validate refs, remotes, and paths
	// Never inherit ambient process cwd .git/config; callers pass explicit -C or target paths.
	cmd.Dir = "/"
	cmd.Env = moveCheckpointGitEnv(remoteURL, authHeader, extraEnv)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		var combined bytes.Buffer
		combined.Write(stdout.Bytes())
		if stderr.Len() > 0 {
			if combined.Len() > 0 {
				combined.WriteByte('\n')
			}
			combined.Write(stderr.Bytes())
		}
		return combined.Bytes(), err
	}
	return stdout.Bytes(), nil
}
