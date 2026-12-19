package conversation

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// PrivateCodexHomePrefix is the naming fence for daemon-owned per-session
// Codex homes. Orphan discovery enumerates only direct children with this
// prefix under approved roots.
const PrivateCodexHomePrefix = "donmai-codex-home-"

// OwnerManifestFile is the owner manifest written inside a private Codex
// home by the Codex provider.
const OwnerManifestFile = ".donmai-owner.json"

// maxSessionMetaLineBytes caps how many bytes orphan discovery reads from
// the first line of a rollout file so malformed or giant lines cannot OOM.
const maxSessionMetaLineBytes = 64 * 1024

const (
	defaultMaxOrphanHomes     = 2048
	defaultMaxRolloutsPerHome = 256
	maxOwnerManifestBytes     = 64 * 1024
)

// CodexDiscoveryStatus classifies the outcome of bounded Codex discovery.
type CodexDiscoveryStatus string

// Codex discovery outcome statuses.
const (
	CodexDiscoveryUnique       CodexDiscoveryStatus = "unique"
	CodexDiscoveryNotFound     CodexDiscoveryStatus = "not_found"
	CodexDiscoveryAmbiguous    CodexDiscoveryStatus = "ambiguous"
	CodexDiscoveryIncomplete   CodexDiscoveryStatus = "incomplete"
	CodexDiscoverySubagentOnly CodexDiscoveryStatus = "subagent_only"
	CodexDiscoveryLiveOwner    CodexDiscoveryStatus = "live_owner"
)

// CodexOrphanQuery bounds a Codex orphan discovery search.
type CodexOrphanQuery struct {
	SessionID              string
	Roots                  []string
	WorktreeRoot           string
	WorktreePaths          []string
	ExplicitCwd            string
	ExpectedConversationID string
	// AllowAnyCwdInSingleHome permits matching rollouts by uniqueness alone
	// when inspecting one caller-named home that provided no cwd or thread id.
	AllowAnyCwdInSingleHome bool
	MaxHomes                int
	MaxRolloutsPerHome      int
	// OwnerAlive reports whether a process recorded in .donmai-owner.json is
	// still running. Nil falls back to !ProcessGone(pid).
	OwnerAlive func(pid int, startedAt, startTicks int64, bootID string) bool
}

// CodexOrphanCandidate is one verified surviving top-level Codex rollout.
type CodexOrphanCandidate struct {
	CodexHome      string
	RolloutPath    string
	ConversationID string
	Cwd            string
	StartedAt      time.Time
	ModTime        time.Time
	Binding        string
	AccountProof   AccountProof
	PrivateHome    bool
}

// CodexOrphanResult is the structured result of bounded Codex discovery.
type CodexOrphanResult struct {
	Status          CodexDiscoveryStatus
	Candidate       *CodexOrphanCandidate
	TopLevelMatches int
	SubagentMatches int
	HomesScanned    int
	Truncated       bool
	TruncatedBy     string
	HomeCapLimit    int
	RolloutCapLimit int
	Reason          string
}

// CodexRolloutMeta is the parsed opening session_meta record of a rollout.
type CodexRolloutMeta struct {
	ID       string
	Cwd      string
	Started  time.Time
	Subagent bool
}

// hasPathTraversal reports whether any raw path element in p is "..".
func hasPathTraversal(p string) bool {
	for _, part := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if part == ".." {
			return true
		}
	}
	return false
}

// CanonicalPathAllowingMissingLeaf resolves symlinks on the longest existing
// ancestor of p and rejoins any non-existent trailing path elements. This
// lets historical worktree paths compare equal across platform aliases such
// as /var -> /private/var even after the worktree directory has been deleted.
func CanonicalPathAllowingMissingLeaf(p string) string {
	clean := filepath.Clean(strings.TrimSpace(p))
	if clean == "" || clean == "." {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved)
	}
	var tail []string
	cur := clean
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, len(tail)+1)
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

// SamePathAllowingMissingLeaf reports whether a and b refer to the same path
// even if one or both leaf directories have already been removed.
func SamePathAllowingMissingLeaf(a, b string) bool {
	if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
		return false
	}
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ca := CanonicalPathAllowingMissingLeaf(a)
	cb := CanonicalPathAllowingMissingLeaf(b)
	return ca != "" && ca == cb
}

// readBoundedCodexSessionMeta reads only the first line of path up to
// maxSessionMetaLineBytes without following symlinks and parses its
// session_meta record.
func readBoundedCodexSessionMeta(path string) (CodexRolloutMeta, fileIdentity, []byte, bool) {
	f, fid, err := openRegularNoFollow(path)
	if err != nil {
		return CodexRolloutMeta{}, fileIdentity{}, nil, false
	}
	defer func() { _ = f.Close() }()

	lr := io.LimitReader(f, maxSessionMetaLineBytes+1)
	reader := bufio.NewReaderSize(lr, 8192)
	rawLine, err := reader.ReadBytes('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return CodexRolloutMeta{}, fileIdentity{}, nil, false
	}
	if len(rawLine) == 0 || len(rawLine) > maxSessionMetaLineBytes {
		return CodexRolloutMeta{}, fileIdentity{}, nil, false
	}
	trimmed := bytes.TrimSpace(rawLine)
	if len(trimmed) == 0 {
		return CodexRolloutMeta{}, fileIdentity{}, nil, false
	}
	var line struct {
		Type      string `json:"type"`
		Timestamp string `json:"timestamp"`
		Payload   struct {
			ID             string          `json:"id"`
			Timestamp      string          `json:"timestamp"`
			Cwd            string          `json:"cwd"`
			Source         json.RawMessage `json:"source"`
			ParentThreadID string          `json:"parent_thread_id"`
		} `json:"payload"`
	}
	if json.Unmarshal(trimmed, &line) != nil || line.Type != "session_meta" {
		return CodexRolloutMeta{}, fileIdentity{}, nil, false
	}
	id := strings.TrimSpace(line.Payload.ID)
	if id == "" || strings.ContainsAny(id, `/\`) || strings.Contains(id, "..") {
		return CodexRolloutMeta{}, fileIdentity{}, nil, false
	}
	meta := CodexRolloutMeta{
		ID:       id,
		Cwd:      strings.TrimSpace(line.Payload.Cwd),
		Subagent: strings.TrimSpace(line.Payload.ParentThreadID) != "" || isCodexSubagentSource(line.Payload.Source),
	}
	for _, stamp := range []string{line.Payload.Timestamp, line.Timestamp} {
		if t, perr := time.Parse(time.RFC3339Nano, stamp); perr == nil {
			meta.Started = t
			break
		}
	}
	return meta, fid, trimmed, true
}

func isCodexSubagentSource(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false
	}
	if bytes.Contains(trimmed, []byte(`"subagent"`)) {
		return true
	}
	var asString string
	if json.Unmarshal(trimmed, &asString) == nil {
		return strings.EqualFold(strings.TrimSpace(asString), "subagent")
	}
	var asObj map[string]json.RawMessage
	if json.Unmarshal(trimmed, &asObj) == nil {
		if _, ok := asObj["subagent"]; ok {
			return true
		}
	}
	return false
}

type codexOwnerManifestShape struct {
	OwnerIdentity struct {
		PID        int    `json:"pid"`
		StartedAt  int64  `json:"startedAt"`
		StartTicks int64  `json:"startTicks"`
		BootID     string `json:"bootId"`
	} `json:"ownerIdentity"`
	OwnerPID      int `json:"ownerPid"`
	ChildIdentity struct {
		PID        int    `json:"pid"`
		StartedAt  int64  `json:"startedAt"`
		StartTicks int64  `json:"startTicks"`
		BootID     string `json:"bootId"`
	} `json:"childIdentity"`
}

// PrivateCodexHomeHasLiveOwner reports whether home carries a verified
// .donmai-owner.json manifest whose owner or child process is still alive.
func PrivateCodexHomeHasLiveOwner(home string, alive func(pid int, startedAt, startTicks int64, bootID string) bool) bool {
	raw, err := readOwnedFileInDir(filepath.Clean(home), OwnerManifestFile, maxOwnerManifestBytes)
	if err != nil {
		return false
	}
	var m codexOwnerManifestShape
	if json.Unmarshal(raw, &m) != nil {
		return false
	}
	check := func(pid int, startedAt, startTicks int64, bootID string) bool {
		if pid <= 0 {
			return false
		}
		if alive != nil {
			return alive(pid, startedAt, startTicks, bootID)
		}
		return !ProcessGone(pid)
	}
	if check(m.OwnerIdentity.PID, m.OwnerIdentity.StartedAt, m.OwnerIdentity.StartTicks, m.OwnerIdentity.BootID) {
		return true
	}
	if check(m.ChildIdentity.PID, m.ChildIdentity.StartedAt, m.ChildIdentity.StartTicks, m.ChildIdentity.BootID) {
		return true
	}
	if m.OwnerIdentity.PID <= 0 && check(m.OwnerPID, 0, 0, "") {
		return true
	}
	return false
}

// DiscoverCodexOrphan searches only daemon-owned private Codex homes
// (`donmai-codex-home-*`) directly beneath query.Roots for a unique matching
// top-level rollout. It never follows symlinks, never reads ambient homes,
// rejects subagent-only matches, and refuses ambiguity.
func DiscoverCodexOrphan(query CodexOrphanQuery) CodexOrphanResult {
	maxHomes := query.MaxHomes
	if maxHomes <= 0 {
		maxHomes = defaultMaxOrphanHomes
	}
	maxRollouts := query.MaxRolloutsPerHome
	if maxRollouts <= 0 {
		maxRollouts = defaultMaxRolloutsPerHome
	}
	seenHomes := make(map[string]struct{})
	var topLevel []CodexOrphanCandidate
	var subagentCount int
	var homesScanned int
	var homeCapHit bool
	var rolloutCapHit bool

	for _, root := range query.Roots {
		if homeCapHit {
			break
		}
		root = strings.TrimSpace(root)
		if root == "" || !filepath.IsAbs(root) || hasPathTraversal(root) {
			continue
		}
		resolvedRoot, err := filepath.EvalSymlinks(filepath.Clean(root))
		if err != nil {
			continue
		}
		entries, err := os.ReadDir(resolvedRoot)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, PrivateCodexHomePrefix) || strings.Contains(name, "..") {
				continue
			}
			if entry.Type()&fs.ModeSymlink != 0 || !entry.IsDir() {
				continue
			}
			homePath := filepath.Join(resolvedRoot, name)
			if !within(resolvedRoot, homePath) {
				continue
			}
			if _, dup := seenHomes[homePath]; dup {
				continue
			}
			if err := verifyOwnedDir(homePath); err != nil {
				continue
			}
			if homesScanned >= maxHomes {
				homeCapHit = true
				break
			}
			seenHomes[homePath] = struct{}{}
			homesScanned++

			matched, subagents, homeRolloutCapped := scanCodexHomeRollouts(homePath, true, query)
			subagentCount += subagents
			topLevel = append(topLevel, matched...)
			if homeRolloutCapped {
				rolloutCapHit = true
			}
		}
	}

	return finalizeCodexDiscovery(topLevel, subagentCount, homesScanned, homeCapHit, rolloutCapHit, maxHomes, maxRollouts, query)
}

// DiscoverCodexOrphanInHome inspects one already-validated Codex home for a
// unique matching top-level rollout without following symlinks.
func DiscoverCodexOrphanInHome(home string, query CodexOrphanQuery) CodexOrphanResult {
	maxRollouts := query.MaxRolloutsPerHome
	if maxRollouts <= 0 {
		maxRollouts = defaultMaxRolloutsPerHome
	}
	cleanHome := filepath.Clean(home)
	privateHome := strings.HasPrefix(filepath.Base(cleanHome), PrivateCodexHomePrefix)
	matched, subagents, rolloutCapHit := scanCodexHomeRollouts(cleanHome, privateHome, query)
	return finalizeCodexDiscovery(matched, subagents, 1, false, rolloutCapHit, 0, maxRollouts, query)
}

func finalizeCodexDiscovery(
	topLevel []CodexOrphanCandidate,
	subagentCount, homesScanned int,
	homeCapHit, rolloutCapHit bool,
	maxHomes, maxRollouts int,
	query CodexOrphanQuery,
) CodexOrphanResult {
	truncated := homeCapHit || rolloutCapHit
	var truncatedBy string
	switch {
	case homeCapHit && rolloutCapHit:
		truncatedBy = "home_and_rollout_cap"
	case homeCapHit:
		truncatedBy = "home_cap"
	case rolloutCapHit:
		truncatedBy = "rollout_cap"
	}

	if len(topLevel) > 1 {
		return CodexOrphanResult{
			Status:          CodexDiscoveryAmbiguous,
			TopLevelMatches: len(topLevel),
			SubagentMatches: subagentCount,
			HomesScanned:    homesScanned,
			Truncated:       truncated,
			TruncatedBy:     truncatedBy,
			HomeCapLimit:    maxHomes,
			RolloutCapLimit: maxRollouts,
			Reason:          fmt.Sprintf("found %d matching top-level codex conversations; refusing to guess", len(topLevel)),
		}
	}
	if truncated {
		var reason string
		switch truncatedBy {
		case "home_and_rollout_cap":
			reason = fmt.Sprintf("codex orphan discovery scan truncated at home cap (%d) and rollout-per-home cap (%d); refusing incomplete result", maxHomes, maxRollouts)
		case "home_cap":
			reason = fmt.Sprintf("codex orphan discovery scan truncated at home cap (%d); refusing incomplete result", maxHomes)
		default:
			reason = fmt.Sprintf("codex orphan discovery scan truncated at rollout-per-home cap (%d); refusing incomplete result", maxRollouts)
		}
		return CodexOrphanResult{
			Status:          CodexDiscoveryIncomplete,
			TopLevelMatches: len(topLevel),
			SubagentMatches: subagentCount,
			HomesScanned:    homesScanned,
			Truncated:       true,
			TruncatedBy:     truncatedBy,
			HomeCapLimit:    maxHomes,
			RolloutCapLimit: maxRollouts,
			Reason:          reason,
		}
	}
	switch {
	case len(topLevel) == 0 && subagentCount > 0:
		return CodexOrphanResult{
			Status:          CodexDiscoverySubagentOnly,
			SubagentMatches: subagentCount,
			HomesScanned:    homesScanned,
			Reason:          "only subagent codex rollout(s) matched; no top-level conversation found",
		}
	case len(topLevel) == 0:
		return CodexOrphanResult{
			Status:       CodexDiscoveryNotFound,
			HomesScanned: homesScanned,
		}
	}
	cand := topLevel[0]
	if cand.PrivateHome && PrivateCodexHomeHasLiveOwner(cand.CodexHome, query.OwnerAlive) {
		return CodexOrphanResult{
			Status:          CodexDiscoveryLiveOwner,
			TopLevelMatches: 1,
			SubagentMatches: subagentCount,
			HomesScanned:    homesScanned,
			Reason:          "candidate private codex home still has a live owner process",
		}
	}
	if cand.PrivateHome {
		cand.AccountProof = VerifyPrivateCodexHomeCredential(cand.CodexHome)
	} else {
		cand.AccountProof = AccountProof{Status: AccountProofMissing}
	}
	return CodexOrphanResult{
		Status:          CodexDiscoveryUnique,
		Candidate:       &cand,
		TopLevelMatches: 1,
		SubagentMatches: subagentCount,
		HomesScanned:    homesScanned,
	}
}

func scanCodexHomeRollouts(home string, privateHome bool, query CodexOrphanQuery) ([]CodexOrphanCandidate, int, bool) {
	if !filepath.IsAbs(home) || hasPathTraversal(home) {
		return nil, 0, false
	}
	cleanHome := filepath.Clean(home)
	root, err := os.OpenRoot(cleanHome)
	if err != nil {
		return nil, 0, false
	}
	info, lerr := root.Lstat("sessions")
	_ = root.Close()
	if lerr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return nil, 0, false
	}
	sessionsDir := filepath.Clean(filepath.Join(cleanHome, "sessions"))
	if !strings.HasPrefix(sessionsDir, cleanHome+string(filepath.Separator)) {
		return nil, 0, false
	}
	maxRollouts := query.MaxRolloutsPerHome
	if maxRollouts <= 0 {
		maxRollouts = defaultMaxRolloutsPerHome
	}

	var matched []CodexOrphanCandidate
	var subagents int
	var scanned int
	var rolloutCapHit bool

	_ = filepath.WalkDir(sessionsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // unreadable entries are skipped during discovery.
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		name := d.Name()
		if !strings.HasPrefix(name, "rollout-") || !strings.HasSuffix(name, ".jsonl") {
			return nil
		}
		if !within(home, path) {
			return nil
		}
		if scanned >= maxRollouts {
			rolloutCapHit = true
			return fs.SkipAll
		}
		scanned++

		meta, fid, rawLine, ok := readBoundedCodexSessionMeta(path)
		if !ok {
			return nil
		}
		if !strings.HasSuffix(name, "-"+meta.ID+".jsonl") {
			return nil
		}
		if !codexRolloutMatchesQuery(meta, query) {
			return nil
		}
		if meta.Subagent {
			subagents++
			return nil
		}
		finfo, ierr := d.Info()
		if ierr != nil {
			return nil //nolint:nilerr // vanished file is skipped.
		}
		binding := computeCandidateBinding(HarnessCodex, StateKindCodexHome, home, path, meta.ID, fid, rawLine)
		matched = append(matched, CodexOrphanCandidate{
			CodexHome:      home,
			RolloutPath:    path,
			ConversationID: meta.ID,
			Cwd:            meta.Cwd,
			StartedAt:      meta.Started,
			ModTime:        finfo.ModTime(),
			Binding:        binding,
			PrivateHome:    privateHome,
		})
		return nil
	})
	return matched, subagents, rolloutCapHit
}

func codexRolloutMatchesQuery(meta CodexRolloutMeta, query CodexOrphanQuery) bool {
	if query.ExpectedConversationID != "" && meta.ID != query.ExpectedConversationID {
		return false
	}
	if query.ExplicitCwd != "" {
		return SamePathAllowingMissingLeaf(meta.Cwd, query.ExplicitCwd)
	}
	if len(query.WorktreePaths) > 0 {
		for _, wp := range query.WorktreePaths {
			if SamePathAllowingMissingLeaf(meta.Cwd, wp) {
				return true
			}
		}
		if query.ExpectedConversationID != "" {
			// Guard against attaching another session's worktree when
			// matching by thread id alone.
			if query.WorktreeRoot != "" && meta.Cwd != "" && belongsToDifferentWorktreeSession(meta.Cwd, query.WorktreeRoot, query.SessionID) {
				return false
			}
			return true
		}
		return false
	}
	if query.ExpectedConversationID != "" {
		return true
	}
	return query.AllowAnyCwdInSingleHome
}

func belongsToDifferentWorktreeSession(cwd, worktreeRoot, sessionID string) bool {
	if sessionID == "" {
		return false
	}
	canonCwd := CanonicalPathAllowingMissingLeaf(cwd)
	canonRoot := CanonicalPathAllowingMissingLeaf(worktreeRoot)
	if canonCwd == "" || canonRoot == "" {
		return false
	}
	if filepath.Dir(canonCwd) == canonRoot && filepath.Base(canonCwd) != sessionID {
		return true
	}
	return false
}

// computeCandidateBinding derives a deterministic opaque token binding the
// canonical home, rollout path, thread id, inode identity, and session_meta
// header so claim-time rediscovery proves the candidate has not changed since
// preview.
func computeCandidateBinding(harness, stateKind, home, rolloutPath, conversationID string, fid fileIdentity, firstLine []byte) string {
	h := sha256.New()
	writePart := func(s string) {
		_, _ = h.Write([]byte(s))
		_, _ = h.Write([]byte{0})
	}
	writePart(harness)
	writePart(stateKind)
	writePart(filepath.Clean(home))
	writePart(filepath.Clean(rolloutPath))
	writePart(conversationID)
	writePart(fmt.Sprintf("%d:%d:%d", fid.dev, fid.ino, fid.size))
	_, _ = h.Write(firstLine)
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}
