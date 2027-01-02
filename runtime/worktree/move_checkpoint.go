package worktree

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/RenseiAI/donmai/internal/gitexec"
	"github.com/RenseiAI/donmai/internal/movebudget"
)

// MoveCheckpointRefPrefix is the non-branch git ref namespace used to store
// session move checkpoints without mutating any work branch (ADR-2026-11-23 D5).
const MoveCheckpointRefPrefix = "refs/donmai/move-checkpoints/"

const (
	moveCheckpointTrailerIntent     = "Donmai-Intent-To-Add:"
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
	RepoPath      string `json:"repoPath"`
	Remote        string `json:"remote"`
	RemoteURL     string `json:"remoteUrl,omitempty"`
	Branch        string `json:"branch"`
	BaseCommitSHA string `json:"baseCommitSha"`
	CheckpointSHA string `json:"checkpointSha"`
	CheckpointRef string `json:"checkpointRef"`
	// AlternateCheckpointRef is present when publication could not be confirmed.
	AlternateCheckpointRef string   `json:"alternateCheckpointRef,omitempty"`
	IgnoredFiles           []string `json:"ignoredFiles,omitempty"`
	pushUnconfirmed        bool
	pushFailed             bool // also set when pushUnconfirmed is
	// Compare content, not the random attempt and timestamps in commit IDs.
	indexTree, workTree, diskTree, intent string
}

// MoveCheckpointResult records every pushed repository checkpoint and every
// excluded file (ignored files and outside-repo root files) that did not cross.
type MoveCheckpointResult struct {
	MoveID     string               `json:"moveId"`
	Repos      []MoveCheckpointRepo `json:"repos"`
	NotCrossed []string             `json:"notCrossed,omitempty"`
	// KeptCheckpoints are references of the first capture whose content differs
	// from the final one. Repos names only what a successor restores.
	KeptCheckpoints []KeptMoveCheckpoint `json:"-"`
}

// CreateMoveCheckpointOptions configures CreateMoveCheckpoint.
type CreateMoveCheckpointOptions struct {
	// Workarea pins the original directory across both captures when supplied.
	Workarea *os.File
	// Folders is filled by the first capture and compared by the final one.
	Folders *HeldFolders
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
	config  []string
	sparse  []string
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
// Every draft must reproduce the source files and Git state locally before
// publication. Empty folders are listed alongside ignored files. Populated
// submodules and non-ignored nested checkouts prevent publication.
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
	result, err := PublishMoveCheckpoint(ctx, workareaRoot, moveID, opts)
	if err != nil && result != nil {
		return nil, errors.Join(err, result.Rollback(ctx, opts.GitAuth))
	}
	return result, err
}

// PublishMoveCheckpoint leaves rollback to the caller so it can release the
// session first. Even on error, roll back any non-nil result.
func PublishMoveCheckpoint(ctx context.Context, workareaRoot, moveID string, opts CreateMoveCheckpointOptions) (*MoveCheckpointResult, error) {
	return publishMoveCheckpoint(ctx, workareaRoot, moveID, opts, nil)
}

// RefreshMoveCheckpoint replays the hardened capture after exit. On error
// the returned checkpoint still identifies the original recovery points.
func RefreshMoveCheckpoint(ctx context.Context, root string, first MoveCheckpointResult, opts CreateMoveCheckpointOptions) (MoveCheckpointResult, error) {
	first.Repos = slices.Clone(first.Repos)
	final, err := publishMoveCheckpoint(ctx, root, first.MoveID, opts, &first)
	if err != nil {
		return first, err
	}
	return *final, nil
}

// CheckWorkarea verifies that the path still names the held directory.
func (opts CreateMoveCheckpointOptions) CheckWorkarea(path string) error {
	if opts.Workarea == nil {
		return nil
	}
	held, err := opts.Workarea.Stat()
	if err != nil {
		return err
	}
	current, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !current.IsDir() || !os.SameFile(held, current) {
		return errors.New("original work folder unavailable or replaced")
	}
	return nil
}

func publishMoveCheckpoint(ctx context.Context, workareaRoot, moveID string, opts CreateMoveCheckpointOptions, first *MoveCheckpointResult) (*MoveCheckpointResult, error) {
	cleanup := ctx
	if _, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = movebudget.Phase(ctx, 4)
		defer cancel()
	}
	checkpointRef, err := MoveCheckpointRef(moveID)
	if err != nil {
		return nil, err
	}
	remote := opts.Remote
	if remote == "" {
		remote = originRemote
	}
	if err := validateMoveRemoteName(remote); err != nil {
		return nil, err
	}
	if workareaRoot == "" {
		return nil, errors.New("empty move workarea root")
	}
	if err := opts.CheckWorkarea(workareaRoot); err != nil {
		return nil, err
	}
	absRoot, err := filepath.Abs(workareaRoot)
	if err != nil {
		return nil, fmt.Errorf("runtime/worktree: resolve workarea root: %w", err)
	}
	absRoot, err = filepath.EvalSymlinks(absRoot)
	if err != nil {
		return nil, fmt.Errorf("resolve workarea links: %w", err)
	}
	if err := opts.CheckWorkarea(absRoot); err != nil {
		return nil, err
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return nil, fmt.Errorf("runtime/worktree: stat workarea root: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("runtime/worktree: workarea root %q is not a directory", absRoot)
	}

	repos, _, err := discoverWorkareaRepos(ctx, absRoot)
	if err != nil {
		return nil, err
	}
	// Only the first capture says which folders count.
	check := func() error { return nil }
	if opts.Folders != nil && first == nil {
		if err := opts.Folders.hold(absRoot, repos); err != nil {
			return nil, err
		}
		check = opts.Folders.Check
	}
	if opts.Folders != nil && first != nil {
		if check, err = opts.Folders.watch(); err != nil {
			return nil, err
		}
	}
	if first != nil {
		known := make([]string, len(first.Repos))
		for i, repo := range first.Repos {
			known[i] = repo.RepoPath
		}
		if err := sameMoveRepos(known, discoveredRepoPaths(repos)); err != nil {
			return nil, err
		}
	}

	result := &MoveCheckpointResult{
		MoveID: moveID,
		Repos:  make([]MoveCheckpointRepo, 0, len(repos)),
	}
	if len(repos) == 0 {
		if err := checkMoveSurroundings(ctx, absRoot); err != nil {
			return nil, &MoveCheckpointError{Op: "preflight", RepoPath: ".", Err: errors.Join(ErrMoveCheckpointPushFailed, err, ctx.Err())}
		}
	}
	// Prepare every draft before publishing the first reference.
	tmp, err := os.MkdirTemp("", "donmai-move-*")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	for i := range repos {
		repo := &repos[i]
		repo.config, err = neutralizeLocalRepoConfig(ctx, repo.absPath)
		r := moveRepository{repo.absPath, repo.config}
		if err == nil {
			err = r.checkHistory(ctx)
		}
		if err == nil {
			repo.sparse, err = r.checkFiles(ctx)
		}
		if err != nil {
			return nil, &MoveCheckpointError{Op: "preflight", RepoPath: repo.relPath, Err: errors.Join(ErrMoveCheckpointPushFailed, err, ctx.Err())}
		}
	}
	var pushes []*movePush
	remotes := make(map[string]bool)
	for _, repo := range repos {
		push, err := prepareRepoMoveCheckpoint(ctx, repo, remote, moveID, checkpointRef, opts.GitAuth, tmp)
		if err != nil {
			return nil, errors.Join(err, ctx.Err())
		}
		if remotes[push.record.RemoteURL] {
			return nil, &MoveCheckpointError{Op: "preflight", RepoPath: repo.relPath, Err: fmt.Errorf("%w: two repositories share a remote, move them separately", ErrMoveCheckpointPushFailed)}
		}
		remotes[push.record.RemoteURL] = true
		pushes = append(pushes, push)
	}
	// Nothing below reads files into a draft. Search again: a repository that
	// appeared since the first search is in no draft and in no list.
	after, outsideFiles, err := discoverWorkareaRepos(ctx, absRoot)
	if err != nil {
		return nil, errors.Join(check(), err)
	}
	if err := sameMoveRepos(discoveredRepoPaths(repos), discoveredRepoPaths(after)); err != nil {
		return nil, err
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
	for _, push := range pushes {
		rec := push.record
		for _, ig := range rec.IgnoredFiles {
			if rec.RepoPath == "." {
				notCrossedSet[ig] = struct{}{}
			} else {
				notCrossedSet[rec.RepoPath+"/"+ig] = struct{}{}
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
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := opts.CheckWorkarea(workareaRoot); err != nil {
		return nil, err
	}
	// Until the folders are shown to be the same, this capture must not
	// replace or retire any reference.
	if err := check(); err != nil {
		return nil, err
	}
	if first != nil {
		changed, err := moveCheckpointChanged(first, result, pushes)
		if err != nil {
			return nil, err
		}
		if !changed {
			return first, nil
		}
		// With no repositories only the final list of local files changes.
		if len(pushes) == 0 {
			return result, nil
		}
	}
	for i, push := range pushes {
		if err := push.rehearse(); err != nil {
			return nil, &MoveCheckpointError{Op: "rehearse", RepoPath: repos[i].relPath, Err: errors.Join(ErrMoveCheckpointPushFailed, err, ctx.Err())}
		}
	}
	if first != nil {
		return replaceMoveCheckpoint(cleanup, first, result, pushes, opts.GitAuth)
	}
	for _, push := range pushes {
		err := push.publish("", "")
		push.record.pushFailed = err != nil
		result.Repos = append(result.Repos, *push.record)
		if err != nil {
			return result, errors.Join(err, ctx.Err())
		}
	}
	return result, nil
}

func moveCheckpointChanged(first, result *MoveCheckpointResult, pushes []*movePush) (bool, error) {
	if len(pushes) != len(first.Repos) {
		return false, errors.New("move repository set changed")
	}
	changed := !slices.Equal(first.NotCrossed, result.NotCrossed)
	for i, push := range pushes {
		old, next := first.Repos[i], push.record
		if old.RepoPath != next.RepoPath || old.RemoteURL != next.RemoteURL || old.CheckpointRef != next.CheckpointRef || !branchTipSHA(old.CheckpointSHA) {
			return false, errors.New("move repository or destination changed")
		}
		if old.Branch != next.Branch || !old.sameContent(next) || !slices.Equal(old.IgnoredFiles, next.IgnoredFiles) {
			changed = true
		}
	}
	return changed, nil
}

func (old MoveCheckpointRepo) sameContent(next *MoveCheckpointRepo) bool {
	return old.BaseCommitSHA == next.BaseCommitSHA && old.indexTree == next.indexTree &&
		old.workTree == next.workTree && old.diskTree == next.diskTree && old.intent == next.intent
}

// A lease protects the canonical ref. The same atomic transaction gives
// the old commit a recovery ref, even if the reply is lost or another
// repository subsequently fails. Only retire those refs after all pushes, and
// only where the final commit holds the same content: what the first one alone
// holds can be work that was lost while the session ended.
func replaceMoveCheckpoint(ctx context.Context, first, result *MoveCheckpointResult, pushes []*movePush, auth GitAuth) (*MoveCheckpointResult, error) {
	backupID := "recovery-" + rand.Text()
	backup := MoveCheckpointRefPrefix + backupID
	for i, push := range pushes {
		old := &first.Repos[i]
		if err := push.publish(old.CheckpointSHA, backup); err != nil {
			// A timed-out push can still advance the primary after this
			// probe. Only the backup proves the atomic update landed.
			if push.locate(ctx, backup, old.CheckpointSHA) == backup {
				old.CheckpointRef = backup
				result.Repos = append(result.Repos, *push.record)
			} else {
				old.AlternateCheckpointRef = backup
			}
			// The caller gets first back. The final states that did reach
			// the remote can hold work that first does not.
			for _, final := range result.Repos {
				first.KeptCheckpoints = append(first.KeptCheckpoints, keepMoveCheckpoint(first.MoveID, final, "final state of this repository, but the move is incomplete"))
			}
			return nil, fmt.Errorf("replacement failed (alternate recovery ref %s): %w", backup, err)
		}
		old.CheckpointRef = backup
		result.Repos = append(result.Repos, *push.record)
	}
	// Cleanup is leased and best effort, as for an aborted first publish.
	backups := MoveCheckpointResult{MoveID: backupID}
	for i, push := range pushes {
		old := first.Repos[i]
		if old.sameContent(push.record) {
			backups.Repos = append(backups.Repos, old)
		} else {
			result.KeptCheckpoints = append(result.KeptCheckpoints, keepMoveCheckpoint(first.MoveID, old, "state before the session ended, different from the final one"))
		}
	}
	if err := backups.Rollback(ctx, auth); err != nil {
		slog.Warn("move checkpoint recovery ref cleanup failed", "error", err)
	}
	return result, nil
}

func discoverWorkareaRepos(ctx context.Context, absRoot string) ([]discoveredWorkareaRepo, []string, error) {
	if _, err := os.Lstat(filepath.Join(absRoot, ".git")); err == nil {
		return []discoveredWorkareaRepo{{relPath: ".", absPath: absRoot}}, nil, nil
	}
	var (
		repos   []discoveredWorkareaRepo
		outside []string
	)
	empty := map[string]bool{}
	err := filepath.WalkDir(absRoot, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if path == absRoot {
			return nil
		}
		rel, err := filepath.Rel(absRoot, path)
		if err != nil {
			return err
		}
		delete(empty, filepath.Dir(rel))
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
			} else if !os.IsNotExist(statErr) {
				return statErr
			}
			empty[relSlash] = true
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
	for path := range empty {
		outside = append(outside, path)
	}
	slices.Sort(outside)
	return repos, outside, nil
}

func moveCheckpointHardenedConfig() []string {
	return []string{
		"-c", "core.hooksPath=/dev/null",
		"-c", "core.bare=false",
		"-c", "core.fsmonitor=false",
		"-c", "core.untrackedCache=false",
		// A split index would write its shared part into the Git directory.
		"-c", "core.splitIndex=false",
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
	listArgs := append(append([]string{}, base...), "-C", repoAbs, "config", "--includes", "--name-only", "--list")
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

func moveSSHLogin(remote *url.URL) bool {
	_, password := remote.User.Password()
	return remote.Scheme == "ssh" && !password && remote.User.Username() != "" &&
		!strings.ContainsAny(remote.User.Username(), ":@\\/\x00\r\n")
}

func resolveMoveCheckpointAuth(ctx context.Context, gitAuth GitAuth, remoteURL string) (dialURL, authHeader string, err error) {
	dialURL = remoteURL
	if dialURL == "" {
		return "", "", nil
	}
	// A validated scp-style remote carries an SSH login. For URL syntax
	// allow only a passwordless SSH login, never HTTP authorization.
	if !filepath.IsAbs(dialURL) && strings.Contains(dialURL, "://") {
		parsed, parseErr := url.Parse(dialURL)
		if parseErr != nil || (parsed.User != nil && !moveSSHLogin(parsed)) {
			return "", "", errors.New("move checkpoint requires a remote URL without credentials; supply Git authorization separately")
		}
	}
	if gitAuth != nil {
		header, _, authErr := gitAuth(ctx, dialURL)
		if authErr != nil {
			return "", "", fmt.Errorf("resolve move checkpoint git auth: %w", authErr)
		}
		if header != "" && !validPublicationAuthHeader(header) {
			return "", "", errors.New("invalid move checkpoint git authorization header")
		}
		return dialURL, header, nil
	}
	header, inheritErr := inheritedPublicationAuthHeader(dialURL)
	if inheritErr != nil {
		return "", "", inheritErr
	}
	return dialURL, header, nil
}

// Only ignore queries see the daemon's Git configuration. Run them in the
// work repository so conditional includes see the same gitdir as the user.
func moveIgnoredPaths(ctx context.Context, repo string, paths []byte) (map[string]bool, error) {
	// Prefix every path so Git cannot parse a leading colon as pathspec magic.
	var literal bytes.Buffer
	for name := range bytes.SplitSeq(paths, []byte{0}) {
		if len(name) > 0 {
			literal.WriteString("./")
			literal.Write(name)
			literal.WriteByte(0)
		}
	}
	env := slices.DeleteFunc(moveCheckpointGitEnv("", "", nil), func(v string) bool {
		return strings.HasPrefix(v, "GIT_CONFIG_NOSYSTEM=") || strings.HasPrefix(v, "GIT_CONFIG_SYSTEM=") || strings.HasPrefix(v, "GIT_CONFIG_GLOBAL=")
	})
	for _, key := range []string{"GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_GLOBAL", "XDG_CONFIG_HOME"} {
		if v, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+v)
		}
	}
	query := func(stdin []byte, args ...string) ([]byte, error) {
		cfg := withGitConfig(moveCheckpointHardenedConfig(), "-C", repo)
		out, err := runMoveGitEnv(ctx, env, stdin, true, append(cfg, args...)...)
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 1 && len(out) == 0 {
			return nil, nil
		}
		return out, err
	}
	out, err := query(nil, "config", "--includes", "--show-scope", "--path", "-z", "--get-all", "core.excludesFile")
	if err != nil {
		return nil, fmt.Errorf("read core.excludesFile: %w", err)
	}
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if home := os.Getenv("HOME"); xdg == "" && home != "" {
		xdg = filepath.Join(home, ".config")
	}
	user := os.DevNull
	if xdg != "" {
		user = filepath.Join(xdg, "git", "ignore")
	}
	effective, explicit, configured := user, false, len(out) > 0
	for len(out) != 0 {
		scope, rest, ok := bytes.Cut(out, []byte{0})
		value, tail, found := bytes.Cut(rest, []byte{0})
		if !ok || !found {
			return nil, errors.New("invalid core.excludesFile")
		}
		// An empty setting disables global excludes, but repository
		// ignore rules must still run.
		effective = os.DevNull
		if len(value) > 0 {
			effective = filepath.Clean(string(value))
		}
		if string(scope) == "system" || string(scope) == "global" {
			user, explicit = effective, true
		}
		out = tail
	}

	// Git silently accepts missing excludes. Verify both files, then union
	// Git's normal answer with its answer without a local override.
	ignored := make(map[string]bool)
	for _, path := range slices.Compact([]string{effective, user}) {
		if !filepath.IsAbs(path) {
			return nil, errors.New("expected absolute excludes path")
		}
		info, statErr := os.Stat(filepath.Clean(path))
		switch {
		case os.IsNotExist(statErr) && !explicit && path == user && (effective != user || !configured):
			if path != effective {
				continue
			}
		case statErr != nil:
			return nil, fmt.Errorf("read excludes: %w", statErr)
		case path != os.DevNull && (!info.Mode().IsRegular() || info.Mode().Perm()&0o444 == 0):
			return nil, errors.New("excludes must be a readable regular file")
		}
		if statErr == nil && path != os.DevNull {
			if _, err := os.ReadFile(filepath.Clean(path)); err != nil {
				return nil, fmt.Errorf("read excludes: %w", err)
			}
		}
		if len(paths) == 0 {
			continue
		}
		args := []string{"-c", "core.excludesFile=" + path, "check-ignore", "--no-index", "-z", "--stdin"}
		matches, err := query(literal.Bytes(), args...)
		if err != nil {
			return nil, fmt.Errorf("check ignored paths: %w", err)
		}
		for _, name := range bytes.Split(matches, []byte{0}) {
			ignored[strings.TrimPrefix(string(name), "./")] = true
		}
	}
	return ignored, nil
}

func movePushDetail(out []byte, remote, header string) string {
	detail := strings.ReplaceAll(strings.TrimSpace(string(out)), remote, "remote")
	if header != "" {
		_, value, _ := strings.Cut(header, ":")
		for _, secret := range strings.Fields(value) {
			detail = strings.ReplaceAll(detail, secret, "[redacted]")
			if decoded, err := base64.StdEncoding.DecodeString(secret); err == nil {
				if _, password, ok := strings.Cut(string(decoded), ":"); ok && password != "" {
					detail = strings.ReplaceAll(detail, password, "[redacted]")
				}
			}
		}
	}
	detail = regexp.MustCompile(`(?i)(https?|ssh)://[^[:space:]]+`).ReplaceAllString(detail, "remote")
	return detail[:min(len(detail), 512)]
}

type movePush struct {
	rehearse func() error
	record   *MoveCheckpointRepo
	publish  func(expected, backup string) error
	locate   func(context.Context, string, string) string
}

func prepareRepoMoveCheckpoint(
	ctx context.Context,
	repo discoveredWorkareaRepo,
	remote, moveID, checkpointRef string,
	gitAuth GitAuth, tempRoot string,
) (*movePush, error) {
	repoConfig := repo.config
	var ignoredFiles []string
	baseOut, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(repoConfig, "-C", repo.absPath, "rev-parse", "--verify", "HEAD^{commit}")...)
	if err != nil {
		return nil, &MoveCheckpointError{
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
		return nil, &MoveCheckpointError{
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
		return nil, &MoveCheckpointError{
			Op:       "rev-parse-base-tree",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   gitDetail(baseTreeOut),
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}
	baseTreeSHA := strings.TrimSpace(string(baseTreeOut))

	branchOut, branchErr := runMoveGit(ctx, "", "", nil, nil, withGitConfig(repoConfig, "-C", repo.absPath, "symbolic-ref", "--quiet", "HEAD")...)
	branch, local := strings.CutPrefix(strings.TrimSpace(string(branchOut)), "refs/heads/")
	if branchErr != nil || !local || branch == "" {
		return nil, &MoveCheckpointError{
			Op:       "symbolic-ref",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   gitDetail(branchOut),
			Err:      ErrMoveCheckpointDetachedHEAD,
		}
	}
	if err := ValidateBranchBaseRef(branch); err != nil {
		return nil, &MoveCheckpointError{
			Op:       "validate-branch",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}

	remoteURLOut, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(repoConfig, "-C", repo.absPath, "remote", "get-url", "--", remote)...)
	if err != nil {
		return nil, &MoveCheckpointError{
			Op:       "remote-url",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   gitDetail(remoteURLOut),
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}
	remoteURL := strings.TrimSuffix(string(remoteURLOut), "\n")
	if !safePublicationRepository(remoteURL) {
		return nil, &MoveCheckpointError{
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
		return nil, &MoveCheckpointError{
			Op:       "resolve-auth",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}

	objDirOut, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(repoConfig, "-C", repo.absPath, "rev-parse", "--git-path", "objects")...)
	if err != nil {
		return nil, &MoveCheckpointError{
			Op:       "objects-dir",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   gitDetail(objDirOut),
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}
	objectsDir := strings.TrimSuffix(string(objDirOut), "\n")
	if !filepath.IsAbs(objectsDir) {
		objectsDir = filepath.Join(repo.absPath, objectsDir)
	}

	tmpDir, err := os.MkdirTemp(tempRoot, "index-*")
	if err != nil {
		return nil, &MoveCheckpointError{
			Op:       "temp-index",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}

	// write-tree refreshes the index cache. Copy the worktree-specific
	// index, leaving a missing index absent so Git uses its empty tree.
	const privateIndex = "staged.index"
	pathOut, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(repoConfig, "-C", repo.absPath, "rev-parse", "--path-format=absolute", "--git-path", "index")...)
	if err != nil {
		return nil, &MoveCheckpointError{Op: "locate-index", RepoPath: repo.relPath, Ref: checkpointRef, Err: errors.Join(ErrMoveCheckpointPushFailed, err)}
	}
	data, err := os.ReadFile(filepath.Clean(strings.TrimSuffix(string(pathOut), "\n")))
	if err == nil {
		var root *os.Root
		root, err = os.OpenRoot(tmpDir)
		if err == nil {
			err = errors.Join(root.WriteFile(privateIndex, data, 0o600), root.Close())
		}
	} else if os.IsNotExist(err) {
		err = nil
	}
	if err != nil {
		return nil, &MoveCheckpointError{Op: "copy-index", RepoPath: repo.relPath, Ref: checkpointRef, Err: errors.Join(ErrMoveCheckpointPushFailed, err)}
	}
	commitEnv := []string{
		"GIT_AUTHOR_NAME=Donmai Move Checkpoint",
		"GIT_AUTHOR_EMAIL=checkpoint@donmai.local",
		"GIT_COMMITTER_NAME=Donmai Move Checkpoint",
		"GIT_COMMITTER_EMAIL=checkpoint@donmai.local",
	}
	var stagedCommitSHA string
	stagedTreeOut, stErr := runMoveGit(ctx, "", "", []string{"GIT_INDEX_FILE=" + filepath.Join(tmpDir, privateIndex)}, nil, withGitConfig(repoConfig, "-C", repo.absPath, "write-tree")...)
	stagedTreeSHA := strings.TrimSpace(string(stagedTreeOut))
	if stErr != nil || !branchTipSHA(stagedTreeSHA) {
		return nil, &MoveCheckpointError{Op: "write-staged-tree", RepoPath: repo.relPath, Remote: remote, Ref: checkpointRef, Detail: gitDetail(stagedTreeOut), Err: errors.Join(ErrMoveCheckpointPushFailed, stErr)}
	}
	if stagedTreeSHA != baseTreeSHA {
		stagedCommitOut, scErr := runMoveGit(ctx, "", "", commitEnv, nil, withGitConfig(repoConfig, "-C", repo.absPath, "commit-tree", stagedTreeSHA, "-p", baseSHA, "-m", "donmai move checkpoint staged index")...)
		if scErr != nil {
			return nil, &MoveCheckpointError{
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

	tmpIndex := filepath.Join(tmpDir, "index")
	idxEnv := append([]string{"GIT_INDEX_FILE=" + tmpIndex}, commitEnv...)

	// Push from a fresh daemon-owned temporary bare repository borrowing the
	// workarea's objects via GIT_ALTERNATE_OBJECT_DIRECTORIES so NO session-
	// written .git/config, include.path, or includeIf can ever be loaded during
	// the remote push, and explicitly pin --receive-pack=git-receive-pack.
	pushRepoDir := filepath.Join(tmpDir, "push.git")
	baseCfg := moveCheckpointHardenedConfig()
	if out, initErr := runMoveGit(ctx, "", "", nil, nil, withGitConfig(baseCfg, "init", "--bare", "--", pushRepoDir)...); initErr != nil {
		return nil, &MoveCheckpointError{
			Op:       "push-init",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   gitDetail(out),
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, initErr),
		}
	}

	// Use the isolated Git directory for built-in attribute conversions
	// without loading any filter drivers from the session repository.
	hashEnv := []string{"GIT_DIR=" + pushRepoDir, "GIT_WORK_TREE=" + repo.absPath, "GIT_OBJECT_DIRECTORY=" + objectsDir}
	var intent bytes.Buffer
	if err := stageWorkingTreeWithoutFilters(ctx, repo.absPath, stagedTreeSHA, repoConfig, idxEnv, hashEnv, &ignoredFiles, &intent); err != nil {
		return nil, &MoveCheckpointError{
			Op:       "stage-working-tree",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Err:      fmt.Errorf("%w: %w", ErrMoveCheckpointPushFailed, err),
		}
	}

	treeOut, err := runMoveGit(ctx, "", "", idxEnv, nil, withGitConfig(repoConfig, "-C", repo.absPath, "write-tree")...)
	if err != nil {
		return nil, &MoveCheckpointError{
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
		return nil, &MoveCheckpointError{
			Op:       "write-tree",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   treeSHA,
			Err:      fmt.Errorf("%w: invalid tree sha", ErrMoveCheckpointPushFailed),
		}
	}

	commitMsg := formatMoveCheckpointCommitMessage(moveID, branch, baseSHA) + "Attempt: " + rand.Text() + "\n"
	if intent.Len() != 0 {
		commitMsg += moveCheckpointTrailerIntent + " " + base64.StdEncoding.EncodeToString(intent.Bytes()) + "\n"
	}
	commitArgs := []string{"-C", repo.absPath, "commit-tree", treeSHA, "-p", baseSHA}
	if stagedCommitSHA != "" {
		commitArgs = append(commitArgs, "-p", stagedCommitSHA)
	}
	commitArgs = append(commitArgs, "-F", "-")
	commitOut, err := runMoveGit(ctx, "", "", idxEnv, []byte(commitMsg), withGitConfig(repoConfig, commitArgs...)...)
	if err != nil {
		return nil, &MoveCheckpointError{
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
		return nil, &MoveCheckpointError{
			Op:       "commit-tree",
			RepoPath: repo.relPath,
			Remote:   remote,
			Ref:      checkpointRef,
			Detail:   checkpointSHA,
			Err:      fmt.Errorf("%w: invalid checkpoint commit sha", ErrMoveCheckpointPushFailed),
		}
	}

	refspec := checkpointSHA + ":" + checkpointRef
	pushEnv := []string{"GIT_ALTERNATE_OBJECT_DIRECTORIES=" + objectsDir}
	rec := MoveCheckpointRepo{
		RepoPath:      repo.relPath,
		Remote:        remote,
		RemoteURL:     dialURL,
		Branch:        branch,
		BaseCommitSHA: baseSHA,
		CheckpointSHA: checkpointSHA,
		CheckpointRef: checkpointRef,
		IgnoredFiles:  ignoredFiles,
		indexTree:     stagedTreeSHA,
		workTree:      treeSHA,
		intent:        intent.String(),
	}
	source, err := scanMoveSource(ctx, repo.absPath, &rec)
	if err != nil {
		return nil, &MoveCheckpointError{Op: "scan", RepoPath: repo.relPath, Err: errors.Join(ErrMoveCheckpointPushFailed, err, ctx.Err())}
	}
	return &movePush{
		record: &rec,
		rehearse: func() error {
			return rehearseMove(ctx, repo, filepath.Join(tmpDir, "replay"), objectsDir, &rec, source)
		},
		locate: func(probe context.Context, backup, sha string) string {
			ref, _ := locateMoveCheckpoint(probe, baseCfg, dialURL, authHeader, checkpointRef, backup, sha)
			return ref
		},
		publish: func(expected, backup string) error {
			args := withGitConfig(baseCfg, "-C", pushRepoDir, "push", "--force-with-lease="+checkpointRef+":"+expected, "--no-verify", "--receive-pack=git-receive-pack")
			if backup != "" {
				args = append(args, "--atomic", "--force-with-lease="+backup+":")
			}
			args = append(args, "--", dialURL, refspec)
			if backup != "" {
				args = append(args, expected+":"+backup)
			}
			if out, err := runMoveGit(ctx, dialURL, authHeader, pushEnv, nil, args...); err != nil {
				rec.pushUnconfirmed = ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded)
				return &MoveCheckpointError{Op: "push", RepoPath: repo.relPath, Remote: remote, Ref: checkpointRef, Detail: movePushDetail(out, dialURL, authHeader), Err: errors.Join(ErrMoveCheckpointPushFailed, err)}
			}
			return nil
		},
	}, nil
}

// stageWorkingTreeWithoutFilters populates the temporary index referenced by
// idxEnv from stagedTree plus every tracked modification/deletion and non-ignored
// untracked file in repoAbs without executing clean/smudge/process filters.
func stageWorkingTreeWithoutFilters(
	ctx context.Context,
	repoAbs, stagedTree string,
	repoConfig, idxEnv, hashEnv []string,
	omitted *[]string, intent *bytes.Buffer,
) error {
	if out, err := runMoveGit(ctx, "", "", idxEnv, nil, withGitConfig(repoConfig, "-C", repoAbs, "read-tree", stagedTree)...); err != nil {
		return fmt.Errorf("read-tree %s: %w (%s)", stagedTree, err, gitDetail(out))
	}

	// Hash regular files in bounded batches. Passing argv preserves arbitrary
	// filenames, including newlines. Feed the resulting entries to Git as NUL records.
	var paths, modes []string
	var size int
	flush := func() error {
		if len(paths) == 0 {
			return nil
		}
		args := withGitConfig(moveCheckpointHardenedConfig(), "-C", repoAbs, "hash-object", "-w", "--")
		out, err := runMoveGit(ctx, "", "", hashEnv, nil, append(args, paths...)...)
		if err != nil {
			return fmt.Errorf("hash working files: %w (%s)", err, gitDetail(out))
		}
		oids := strings.Fields(string(out))
		if len(oids) != len(paths) {
			return errors.New("unexpected hash-object result count")
		}
		var entries bytes.Buffer
		for i, oid := range oids {
			if !branchTipSHA(oid) {
				return fmt.Errorf("invalid blob sha for %q", paths[i])
			}
			fmt.Fprintf(&entries, "%s %s\t%s\x00", modes[i], oid, paths[i])
		}
		if out, err := runMoveGit(ctx, "", "", idxEnv, entries.Bytes(), withGitConfig(repoConfig, "-C", repoAbs, "update-index", "-z", "--index-info")...); err != nil {
			return fmt.Errorf("update temporary index: %w (%s)", err, gitDetail(out))
		}
		paths, modes, size = paths[:0], modes[:0], 0
		return nil
	}
	modeConfig, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(repoConfig, "-C", repoAbs, "config", "--local", "--no-includes", "--type=bool", "--default=true", "--get", "core.filemode")...)
	if err != nil {
		return fmt.Errorf("read core.filemode: %w", err)
	}
	trustMode := strings.TrimSpace(string(modeConfig)) == "true"
	stage := func(relPath, fullPath, indexMode string, info os.FileInfo) error {
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(fullPath)
			if err != nil {
				return err
			}
			out, err := runMoveGit(ctx, "", "", idxEnv, []byte(target), withGitConfig(repoConfig, "-C", repoAbs, "hash-object", "--no-filters", "-w", "--stdin")...)
			if err != nil {
				return fmt.Errorf("hash symlink: %w", err)
			}
			oid := strings.TrimSpace(string(out))
			if !branchTipSHA(oid) {
				return fmt.Errorf("invalid symlink hash for %q", relPath)
			}
			_, err = runMoveGit(ctx, "", "", idxEnv, nil, withGitConfig(repoConfig, "-C", repoAbs, "update-index", "--add", "--cacheinfo", "120000,"+oid+","+relPath)...)
			return err
		}
		if info.Mode().IsRegular() {
			mode := "100644"
			if info.Mode().Perm()&0o111 != 0 {
				mode = "100755"
			}
			if !trustMode && (indexMode == "100644" || indexMode == "100755") {
				mode = indexMode
			}
			paths = append(paths, relPath)
			modes = append(modes, mode)
			size += len(relPath) + 1
			if size >= 64<<10 || len(paths) >= 1024 {
				return flush()
			}
		}
		return ctx.Err()
	}

	// A tree does not retain the real index's skip-worktree bits.
	flags, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(repoConfig, "-C", repoAbs, "ls-files", "-t", "-z")...)
	if err != nil {
		return fmt.Errorf("read sparse paths: %w", err)
	}
	sparse := map[string]bool{}
	indexed := map[string]bool{}
	for _, entry := range strings.Split(string(flags), "\x00") {
		if path, ok := strings.CutPrefix(entry, "S "); ok {
			sparse[path] = true
		}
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
		indexed[relPath] = true
		origMode := fields[0]
		if origMode == "160000" {
			// Preserve submodule gitlink as-is without recursing into it.
			continue
		}
		fullPath := filepath.Join(repoAbs, filepath.FromSlash(relPath))
		info, statErr := movePathInfo(repoAbs, relPath)
		if os.IsNotExist(statErr) || errors.Is(statErr, syscall.ENOTDIR) || (statErr == nil && info.IsDir()) {
			if os.IsNotExist(statErr) && sparse[relPath] {
				continue
			}
			if out, rmErr := runMoveGit(ctx, "", "", idxEnv, nil, withGitConfig(repoConfig, "-C", repoAbs, "update-index", "--force-remove", "--", relPath)...); rmErr != nil {
				return fmt.Errorf("remove deleted path %q from temp index: %w (%s)", relPath, rmErr, gitDetail(out))
			}
			continue
		}
		if statErr != nil {
			return fmt.Errorf("stat tracked path %q: %w", relPath, statErr)
		}
		if err := stage(relPath, fullPath, origMode, info); err != nil {
			return err
		}
	}

	// The temporary index lacks intent-to-add entries. They must appear
	// among the untracked files we actually stage to be replayable.
	otherOut, err := runMoveGit(ctx, "", "", idxEnv, nil, withGitConfig(repoConfig, "-C", repoAbs, "ls-files", "--others", "-z")...)
	if err != nil {
		return fmt.Errorf("ls-files --others: %w (%s)", err, gitDetail(otherOut))
	}
	ignored, err := moveIgnoredPaths(ctx, repoAbs, otherOut)
	if err != nil {
		return err
	}
	available := make(map[string]bool)
	for _, relPath := range strings.Split(string(otherOut), "\x00") {
		if relPath == "" {
			continue
		}
		if !filepath.IsLocal(relPath) {
			return fmt.Errorf("invalid untracked path %q", relPath)
		}
		if ignored[relPath] {
			*omitted = append(*omitted, strings.TrimSuffix(relPath, "/"))
			continue
		}
		fullPath := filepath.Join(repoAbs, filepath.FromSlash(relPath))
		info, statErr := movePathInfo(repoAbs, relPath)
		// Git lists an independent nested checkout as one directory.
		if statErr == nil && info.IsDir() {
			return fmt.Errorf("nested checkout %q, move it separately", relPath)
		}
		if os.IsNotExist(statErr) {
			continue
		}
		if statErr != nil {
			return fmt.Errorf("stat untracked path %q: %w", relPath, statErr)
		}
		if err := stage(relPath, fullPath, "", info); err != nil {
			return err
		}
		available[relPath] = info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0
	}
	for _, entry := range strings.Split(string(flags), "\x00") {
		if len(entry) > 2 && !indexed[entry[2:]] {
			if !available[entry[2:]] {
				return fmt.Errorf("intent-to-add path %q is missing or ignored; clear the intent with git reset -- <path> before moving", entry[2:])
			}
			intent.WriteString(entry[2:])
			intent.WriteByte(0)
		}
	}
	return flush()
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
	CheckpointRef          string
	AlternateCheckpointRef string
	// WorkBranch overrides the work branch name to restore. When empty, the
	// branch name is read from the checkpoint commit's Donmai-Work-Branch
	// trailer.
	WorkBranch string
	// ExpectedBaseCommitSHA, when non-empty, requires the checkpoint's base
	// commit (first parent) to match this exact SHA.
	ExpectedBaseCommitSHA string
	// ExpectedCheckpointSHA pins a receipt to the recorded draft when supplied.
	ExpectedCheckpointSHA string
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
	results, err := materializeMoveRepos(ctx, spec.TargetDir, []MaterializeMoveCheckpointSpec{spec})
	if err != nil {
		return nil, err
	}
	return &results[0], nil
}

type moveCheckout func() (*MaterializeMoveCheckpointResult, error)

// Fetch and verify every receipt before touching any destination. Keep the
// staging directory on the same volume so the completed checkout can be moved.
func materializeMoveRepos(ctx context.Context, root string, specs []MaterializeMoveCheckpointSpec) ([]MaterializeMoveCheckpointResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	parent := filepath.Dir(root)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if _, err := os.Stat(parent); !os.IsNotExist(err) {
			if err != nil {
				return nil, err
			}
			break
		}
		next := filepath.Dir(parent)
		if next == parent {
			return nil, ErrMoveCheckpointMaterializeFailed
		}
		parent = next
	}
	staging, err := os.MkdirTemp(parent, ".move-fetch-*")
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err)
	}
	defer func() { _ = os.RemoveAll(staging) }()
	var checkouts []moveCheckout
	for i, spec := range specs {
		checkout, err := fetchMoveRepo(ctx, spec, filepath.Join(staging, fmt.Sprint(i)))
		if err != nil {
			return nil, err
		}
		checkouts = append(checkouts, checkout)
	}
	out := make([]MaterializeMoveCheckpointResult, 0, len(specs))
	for _, checkout := range checkouts {
		result, err := checkout()
		if err != nil {
			return nil, err
		}
		out = append(out, *result)
	}
	rollbackRoot := root
	if parent != filepath.Dir(root) {
		rollbackRoot = parent
	}
	var installed []moveEntry
	for i, result := range out {
		staged := filepath.Join(staging, fmt.Sprint(i))
		if err := installMoveCheckout(ctx, root, staged, result.TargetDir, &installed, i+1 < len(out)); err != nil {
			rollbackErr := rollbackMoveEntries(context.WithoutCancel(ctx), rollbackRoot, installed)
			return nil, &MoveCheckpointError{Op: "install", Ref: result.CheckpointRef, Err: errors.Join(ErrMoveCheckpointMaterializeFailed, err, rollbackErr)}
		}
	}
	return out, nil
}

func checkMoveParents(ctx context.Context, root, target string) error {
	rel, err := filepath.Rel(root, target)
	if err != nil || !filepath.IsLocal(rel) {
		return errors.New("invalid move checkout path")
	}
	if rel == "." {
		return nil
	}
	for component := range strings.SplitSeq(rel, string(filepath.Separator)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := os.Lstat(root)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return errors.New("move checkout parent is not a directory")
		}
		root = filepath.Join(root, component)
	}
	return nil
}

func fetchMoveRepo(ctx context.Context, spec MaterializeMoveCheckpointSpec, targetDir string) (moveCheckout, error) {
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

	remoteURL := spec.RemoteURL
	if !safePublicationRepository(remoteURL) {
		return nil, &MoveCheckpointError{
			Op:     "materialize",
			Ref:    checkpointRef,
			Detail: "unsupported or empty remote URL",
			Err:    ErrMoveCheckpointMaterializeFailed,
		}
	}

	dialURL, authHeader, err := resolveMoveCheckpointAuth(ctx, spec.GitAuth, remoteURL)
	if err != nil {
		return nil, &MoveCheckpointError{
			Op:  "resolve-auth",
			Ref: checkpointRef,
			Err: fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
		}
	}

	destination, err := filepath.Abs(spec.TargetDir)
	if err != nil || spec.TargetDir == "" {
		return nil, ErrMoveCheckpointMaterializeFailed
	}
	cfg := moveCheckpointHardenedConfig()

	if err := os.Mkdir(targetDir, 0o750); err != nil {
		return nil, errors.Join(ErrMoveCheckpointMaterializeFailed, err)
	}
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
			Detail: movePushDetail(out, dialURL, authHeader),
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
		}
	}
	if alt := spec.AlternateCheckpointRef; alt != "" {
		if _, err := ValidateMoveCheckpointRef(alt); err != nil {
			return nil, err
		}
		checkpointRef, err = locateMoveCheckpoint(ctx, cfg, dialURL, authHeader, checkpointRef, alt, spec.ExpectedCheckpointSHA)
		if err != nil {
			return nil, &MoveCheckpointError{Op: "locate", Ref: spec.CheckpointRef, Err: errors.Join(ErrMoveCheckpointMaterializeFailed, err)}
		}
	}
	fetchSpec := checkpointRef + ":" + checkpointRef
	if out, err := runMoveGit(ctx, dialURL, authHeader, nil, nil, withGitConfig(cfg, "-C", targetDir, "fetch", "--no-tags", "--upload-pack=git-upload-pack", "--", originRemote, fetchSpec)...); err != nil {
		return nil, &MoveCheckpointError{
			Op:     "fetch",
			Remote: originRemote,
			Ref:    checkpointRef,
			Detail: movePushDetail(out, dialURL, authHeader),
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
		}
	}

	return resolveMoveCheckout(ctx, spec, targetDir, destination, checkpointRef)
}

func resolveMoveCheckout(ctx context.Context, spec MaterializeMoveCheckpointSpec, targetDir, destination, checkpointRef string) (moveCheckout, error) {
	cfg := moveCheckpointHardenedConfig()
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

	if spec.ExpectedCheckpointSHA != "" && !strings.EqualFold(spec.ExpectedCheckpointSHA, checkpointSHA) {
		return nil, &MoveCheckpointError{Op: "verify-checkpoint", Ref: checkpointRef, Err: ErrMoveCheckpointMaterializeFailed}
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
	msgOut, msgErr := runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "-C", targetDir, "log", "-1", "--format=%P%n%B", checkpointSHA)...)
	if msgErr != nil {
		return nil, &MoveCheckpointError{Op: "read-checkpoint", Ref: checkpointRef, Err: errors.Join(ErrMoveCheckpointMaterializeFailed, msgErr)}
	}
	parentLine, message, ok := strings.Cut(string(msgOut), "\n")
	parents := strings.Fields(parentLine)
	if !ok || len(parents) < 1 || len(parents) > 2 || parents[0] != baseSHA || (len(parents) == 2 && !branchTipSHA(parents[1])) {
		return nil, &MoveCheckpointError{Op: "verify-parents", Ref: checkpointRef, Err: ErrMoveCheckpointMaterializeFailed}
	}
	if workBranch == "" {
		workBranch = parseMoveCheckpointTrailer(message, moveCheckpointTrailerWorkBranch)
	}
	if err := ValidateBranchBaseRef(workBranch); err != nil {
		return nil, &MoveCheckpointError{
			Op:  "validate-branch",
			Ref: checkpointRef,
			Err: fmt.Errorf("%w: %w", ErrMoveCheckpointMaterializeFailed, err),
		}
	}

	result := &MaterializeMoveCheckpointResult{TargetDir: destination, Branch: workBranch, BaseCommitSHA: baseSHA, CheckpointSHA: checkpointSHA, CheckpointRef: checkpointRef}
	return func() (*MaterializeMoveCheckpointResult, error) {
		return restoreMoveRepo(ctx, targetDir, result, message, len(parents) == 2)
	}, nil
}

func restoreMoveRepo(ctx context.Context, targetDir string, result *MaterializeMoveCheckpointResult, message string, staged bool) (*MaterializeMoveCheckpointResult, error) {
	checkpointSHA, checkpointRef := result.CheckpointSHA, result.CheckpointRef
	baseSHA, workBranch := result.BaseCommitSHA, result.Branch
	cfg := moveCheckpointHardenedConfig()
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
	indexArgs := withGitConfig(cfg, "-C", targetDir, "reset", "--mixed", baseSHA)
	if staged {
		indexArgs = withGitConfig(cfg, "-C", targetDir, "read-tree", checkpointSHA+"^2^{tree}")
	}
	if out, err := runMoveGit(ctx, "", "", nil, nil, indexArgs...); err != nil {
		return nil, &MoveCheckpointError{Op: "restore-index", Ref: checkpointRef, Detail: gitDetail(out), Err: errors.Join(ErrMoveCheckpointMaterializeFailed, err)}
	}
	if encoded := parseMoveCheckpointTrailer(message, moveCheckpointTrailerIntent); encoded != "" {
		paths, err := base64.StdEncoding.DecodeString(encoded)
		if err == nil {
			_, err = runMoveGit(ctx, "", "", nil, paths, withGitConfig(cfg, "-C", targetDir, "--literal-pathspecs", "add", "-N", "--pathspec-from-file=-", "--pathspec-file-nul")...)
		}
		if err != nil {
			return nil, &MoveCheckpointError{Op: "restore-intent", Ref: checkpointRef, Err: errors.Join(ErrMoveCheckpointMaterializeFailed, err)}
		}
	}
	if _, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "-C", targetDir, "update-ref", "-d", checkpointRef)...); err != nil {
		return nil, &MoveCheckpointError{Op: "remove-checkpoint-ref", Ref: checkpointRef, Err: errors.Join(ErrMoveCheckpointMaterializeFailed, err)}
	}
	if err := ctx.Err(); err != nil {
		return nil, errors.Join(ErrMoveCheckpointMaterializeFailed, err)
	}
	return result, nil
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
	absRoot, err := filepath.Abs(targetRoot)
	if err != nil || targetRoot == "" {
		return nil, fmt.Errorf("%w: invalid target root", ErrMoveCheckpointMaterializeFailed)
	}
	specs := make([]MaterializeMoveCheckpointSpec, 0, len(checkpoint.Repos))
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
		specs = append(specs, MaterializeMoveCheckpointSpec{
			TargetDir:              repoTarget,
			RemoteURL:              repo.RemoteURL,
			MoveID:                 checkpoint.MoveID,
			CheckpointRef:          repo.CheckpointRef,
			AlternateCheckpointRef: repo.AlternateCheckpointRef,
			WorkBranch:             repo.Branch,
			ExpectedBaseCommitSHA:  repo.BaseCommitSHA,
			ExpectedCheckpointSHA:  repo.CheckpointSHA,
			GitAuth:                auth,
		})
	}
	return materializeMoveRepos(ctx, absRoot, specs)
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
	return deleteMoveCheckpoint(ctx, remoteURL, moveID, opts, "")
}

// Rollback removes only this publication attempt's refs. A slow remote
// shares the same deadline with all the other repositories.
func (r *MoveCheckpointResult) Rollback(ctx context.Context, auth GitAuth) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(15 * time.Second)
	}
	cleanup, cancel := context.WithDeadline(context.WithoutCancel(ctx), deadline)
	defer cancel()
	errs := make([]error, len(r.Repos))
	var wg sync.WaitGroup
	for i, repo := range r.Repos {
		wg.Go(func() {
			reason := "could not verify or remove checkpoint"
			if branchTipSHA(repo.CheckpointSHA) {
				err := deleteMoveCheckpoint(cleanup, repo.RemoteURL, r.MoveID, DeleteMoveCheckpointOptions{GitAuth: auth}, repo.CheckpointSHA)
				if err == nil {
					return
				}
				if errors.Is(err, errMoveRefAbsent) {
					if !repo.pushUnconfirmed {
						return
					}
					reason = "push unconfirmed, checkpoint may still appear"
				}
			}
			errs[i] = fmt.Errorf("repository %q: %s at %s (attempt %s); retry with another move id or remove this reference", repo.RepoPath, reason, repo.CheckpointRef, repo.CheckpointSHA)
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

var errMoveRefAbsent = errors.New("checkpoint absent")

func deleteMoveCheckpoint(ctx context.Context, remoteURL, moveID string, opts DeleteMoveCheckpointOptions, own string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	checkpointRef, err := MoveCheckpointRef(moveID)
	if err != nil {
		return err
	}
	if !safePublicationRepository(remoteURL) {
		return &MoveCheckpointError{
			Op:     "delete",
			Ref:    checkpointRef,
			Detail: "unsupported or empty remote URL",
			Err:    ErrMoveCheckpointDeleteFailed,
		}
	}

	dialURL, authHeader, err := resolveMoveCheckpointAuth(ctx, opts.GitAuth, remoteURL)
	if err != nil {
		return &MoveCheckpointError{
			Op:  "resolve-auth",
			Ref: checkpointRef,
			Err: fmt.Errorf("%w: %w", ErrMoveCheckpointDeleteFailed, err),
		}
	}

	cfg := moveCheckpointHardenedConfig()

	probe := func() error {
		lsOut, err := runMoveGit(ctx, dialURL, authHeader, nil, nil, withGitConfig(cfg, "ls-remote", "--upload-pack=git-upload-pack", "--", dialURL, checkpointRef)...)
		if err != nil {
			return &MoveCheckpointError{
				Op:     "delete-probe",
				Remote: originRemote,
				Ref:    checkpointRef,
				Detail: movePushDetail(lsOut, dialURL, authHeader),
				Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointDeleteFailed, err),
			}
		}
		if len(lsOut) == 0 || (own == "" && len(bytes.TrimSpace(lsOut)) == 0) {
			return errMoveRefAbsent
		}
		if own != "" && strings.TrimSuffix(string(lsOut), "\n") != own+"\t"+checkpointRef {
			return ErrMoveCheckpointDeleteFailed
		}
		return nil
	}
	if err := probe(); err != nil {
		if own == "" && errors.Is(err, errMoveRefAbsent) {
			return nil
		}
		return err
	}

	tmpDir, err := os.MkdirTemp("", "donmai-move-del-*")
	if err != nil {
		return &MoveCheckpointError{
			Op:     "delete-init",
			Remote: originRemote,
			Ref:    checkpointRef,
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointDeleteFailed, err),
		}
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	if out, err := runMoveGit(ctx, "", "", nil, nil, withGitConfig(cfg, "init", "--bare", "--", tmpDir)...); err != nil {
		return &MoveCheckpointError{
			Op:     "delete-init",
			Remote: originRemote,
			Ref:    checkpointRef,
			Detail: movePushDetail(out, dialURL, authHeader),
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointDeleteFailed, err),
		}
	}
	args := withGitConfig(cfg, "-C", tmpDir, "push", "--no-verify", "--receive-pack=git-receive-pack")
	if own != "" {
		args = append(args, "--force-with-lease="+checkpointRef+":"+own)
	}
	if out, err := runMoveGit(ctx, dialURL, authHeader, nil, nil, append(args, "--", dialURL, ":"+checkpointRef)...); err != nil {
		if own != "" && errors.Is(probe(), errMoveRefAbsent) {
			return nil
		}
		return &MoveCheckpointError{
			Op:     "delete",
			Remote: originRemote,
			Ref:    checkpointRef,
			Detail: movePushDetail(out, dialURL, authHeader),
			Err:    fmt.Errorf("%w: %w", ErrMoveCheckpointDeleteFailed, err),
		}
	}
	return nil
}

// Record identities before publishing a checkout. Rollback must not remove
// files added to it later, or replacements at the same paths.
type moveEntry struct {
	path     string
	info     fs.FileInfo
	previous fs.FileInfo
}

func rollbackMoveEntries(ctx context.Context, root string, entries []moveEntry) error {
	var failures []error
	// Restore owner access on our own read-only checkouts before unlinking children.
	for _, entry := range entries {
		if entry.previous == nil || entry.previous.Mode().Perm()&0o700 == 0o700 {
			continue
		}
		if err := checkMoveParents(ctx, root, entry.path); err != nil {
			return err
		}
		info, err := os.Lstat(entry.path)
		if err == nil && os.SameFile(info, entry.info) {
			if err := os.Chmod(entry.path, entry.info.Mode().Perm()&0o700); err != nil {
				failures = append(failures, err)
			}
		}
	}
	for _, entry := range slices.Backward(entries) {
		if err := checkMoveParents(ctx, root, entry.path); err != nil {
			failures = append(failures, err)
			continue
		}
		info, err := os.Lstat(entry.path)
		if err == nil && !os.SameFile(info, entry.info) {
			err = errors.New("move rollback found a replaced entry")
		}
		if err == nil {
			err = os.Remove(entry.path)
		}
		if err == nil && entry.previous != nil {
			mode := entry.previous.Mode().Perm()
			if err = os.Mkdir(entry.path, mode); err == nil {
				err = os.Chmod(entry.path, mode)
			}
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func makeMoveParents(ctx context.Context, dir string, installed *[]moveEntry) error {
	var missing []string
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := os.Lstat(dir)
		if err == nil {
			if !info.IsDir() {
				return errors.New("move checkout parent is not a directory")
			}
			break
		}
		if !os.IsNotExist(err) || dir == filepath.Dir(dir) {
			return err
		}
		missing = append(missing, dir)
		dir = filepath.Dir(dir)
	}
	for _, path := range slices.Backward(missing) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.Mkdir(path, 0o750); err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		*installed = append(*installed, moveEntry{path: path, info: info})
	}
	return nil
}

func installMoveCheckout(ctx context.Context, root, staged, targetDir string, installed *[]moveEntry, track bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var pending []moveEntry
	if track {
		err := filepath.WalkDir(staged, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(staged, path)
			if err != nil {
				return err
			}
			pending = append(pending, moveEntry{path: filepath.Join(targetDir, rel), info: info})
			return nil
		})
		if err != nil {
			return err
		}
	}
	// An earlier repository can itself have restored a symlink.
	if err := checkMoveParents(ctx, root, targetDir); err != nil {
		return err
	}
	info, err := os.Lstat(targetDir)
	switch {
	case os.IsNotExist(err):
		if err := makeMoveParents(ctx, filepath.Dir(targetDir), installed); err != nil {
			return err
		}
	case err != nil:
		return err
	case !info.IsDir():
		return fmt.Errorf("target path %q exists and is not a directory", targetDir)
	default:
		entries, err := os.ReadDir(targetDir)
		if err != nil {
			return err
		}
		if len(entries) > 0 {
			return fmt.Errorf("target directory %q is not empty", targetDir)
		}
		if err := os.Chmod(staged, info.Mode().Perm()); err != nil {
			return err
		}
		if len(pending) > 0 {
			pending[0].previous = info
		}
	}
	if err := checkMoveParents(ctx, root, targetDir); err != nil {
		return err
	}
	// POSIX rename can atomically replace an existing empty directory.
	if info == nil {
		err = os.Rename(staged, targetDir)
	} else {
		err = syscall.Rename(staged, targetDir)
	}
	if err == nil {
		*installed = append(*installed, pending...)
	} else if info != nil {
		// A failed rename must leave staging writable for cleanup.
		return errors.Join(err, os.Chmod(staged, info.Mode().Perm()|0o700))
	}
	return err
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
	cleaned := filepath.ToSlash(filepath.Clean(raw))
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
		"GIT_NO_REPLACE_OBJECTS=1", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C",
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
	return runMoveGitEnv(ctx, moveCheckpointGitEnv(remoteURL, authHeader, extraEnv), stdin, false, args...)
}

func runMoveGitEnv(ctx context.Context, env []string, stdin []byte, strict bool, args ...string) ([]byte, error) {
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
	configureMoveGitCancellation(cmd)
	cmd.WaitDelay = 250 * time.Millisecond
	// Never inherit ambient process cwd .git/config; callers pass explicit -C or target paths.
	cmd.Dir = "/"
	cmd.Env = env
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
		if runCtx.Err() != nil {
			err = errors.Join(err, runCtx.Err())
		}
		return combined.Bytes(), err
	}
	if bytes.Contains(stderr.Bytes(), []byte("warning: could not open directory")) {
		return nil, errors.New("unreadable folder, check directory permissions before moving")
	}
	if strict && stderr.Len() != 0 {
		return nil, errors.New("git reported a warning while checking ignores")
	}
	return stdout.Bytes(), nil
}

// Query both names together. The fetched object is checked again before checkout.
func locateMoveCheckpoint(ctx context.Context, cfg []string, url, header, primary, backup, sha string) (string, error) {
	if !branchTipSHA(sha) {
		return "", errors.New("expected checkpoint SHA required")
	}
	out, err := runMoveGit(ctx, url, header, nil, nil, withGitConfig(cfg, "ls-remote", "--upload-pack=git-upload-pack", "--", url, primary, backup)...)
	if err != nil {
		return "", err
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		oid, ref, ok := strings.Cut(line, "\t")
		if ok && (ref == primary || ref == backup) && strings.EqualFold(oid, sha) {
			return ref, nil
		}
	}
	return "", errors.New("neither recovery ref matches the expected checkpoint SHA")
}
