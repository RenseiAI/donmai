// Package afclient daemon_config.go — read/write ~/.donmai/daemon.yaml.
//
// The file is the source-of-truth for the daemon's project allowlist and
// credential configuration. The running daemon reloads on SIGHUP or restart;
// af project commands write atomically (tmp file + rename) to avoid corrupting
// the file while the daemon is live.
package afclient

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"gopkg.in/yaml.v3"
)

// ── daemon.yaml types ─────────────────────────────────────────────────────────

// CredentialHelperKind enumerates the supported per-project credential sources.
type CredentialHelperKind string

const (
	// CredentialHelperOSXKeychain uses the macOS osxkeychain git credential helper.
	CredentialHelperOSXKeychain CredentialHelperKind = "osxkeychain"
	// CredentialHelperSSH uses a filesystem SSH key for git authentication.
	CredentialHelperSSH CredentialHelperKind = "ssh"
	// CredentialHelperPAT stores the name of an env-var containing the PAT.
	CredentialHelperPAT CredentialHelperKind = "pat"
	// CredentialHelperGH delegates to the `gh` CLI via `gh auth status`.
	CredentialHelperGH CredentialHelperKind = "gh"
)

// CloneStrategy is the retired per-repository clone override. The key is
// still tolerated on read (see the deprecation notice in ReadDaemonYAML) but
// is never written and never influences behaviour. The constants stay so
// previously written values keep decoding to the same strings.
type CloneStrategy string

const (
	// CloneShallow performs a depth-1 clone (fast; no history).
	CloneShallow CloneStrategy = "shallow"
	// CloneFull performs a full clone (slower; full history).
	CloneFull CloneStrategy = "full"
	// CloneReference clones from an existing local mirror.
	CloneReference CloneStrategy = "reference-clone"
)

// CredentialHelper is the per-project credential configuration written into
// daemon.yaml under projects[].credentialHelper.
//
// Exactly one of the helper-specific fields is set, matching the Kind:
//   - osxkeychain: no extra fields needed; git handles it natively.
//   - ssh:         SSHKeyPath is the absolute path to the private key.
//   - pat:         EnvVarName is the env-var whose value is the PAT.
//   - gh:          no extra fields needed; `gh auth` is invoked.
//
// When Kind is empty the helper is unconfigured; the daemon will refuse work
// for this project until credentials are added via `donmai project credentials`.
type CredentialHelper struct {
	Kind       CredentialHelperKind `yaml:"kind,omitempty"       json:"kind,omitempty"`
	SSHKeyPath string               `yaml:"sshKeyPath,omitempty" json:"sshKeyPath,omitempty"`
	EnvVarName string               `yaml:"envVarName,omitempty" json:"envVarName,omitempty"`
}

// ProjectEntry is one entry in the daemon.yaml `projects` list.
//
// The yaml key for the repo URL is `repository`, matching the daemon-side
// reader (daemon.ProjectConfig). A past release renamed this from `repoUrl` to
// align writer + reader after a schema-drift bug where the writer emitted
// `repoUrl` but the reader looked for `repository`, causing
// `rensei daemon stats` to report `Projects: 0 allowed` after a successful
// `rensei project allow`. The Go field is still RepoURL for source-compat.
//
// On read, ProjectEntry tolerates the legacy `repoUrl` key for one cycle
// (see UnmarshalYAML below) so pre-fix files in the wild still load.
//
// The retired per-repository clone override is not modelled here. Files that
// still carry the key keep loading; ReadDaemonYAML logs one deprecation
// warning per process and the value is ignored. Writers never emit the key.
type ProjectEntry struct {
	// ID is the daemon-side project identifier. The daemon reader requires
	// projects[i].id (see daemon/config.go validateConfig); DeriveProjectID
	// derives it automatically from the repo URL when the caller does not
	// set one (DeriveProjectID).
	ID string `yaml:"id,omitempty" json:"id,omitempty"`
	// RepoURL is the canonical remote URL, e.g. "github.com/foo/bar".
	RepoURL string `yaml:"repository" json:"repository"`
	// CredentialHelper is the credential source for this project.
	// A nil pointer means no credentials are configured (--no-credentials).
	CredentialHelper *CredentialHelper `yaml:"credentialHelper,omitempty" json:"credentialHelper,omitempty"`
}

// RepositoryEntry is one normalized repository resource. Its ProjectID link
// does not grant project admission. The retired clone override is not
// modelled here; see ProjectEntry.
type RepositoryEntry struct {
	// ID is the durable repository-row identifier. It remains distinct from
	// PathID so consumers retain database metadata without confusing it for the
	// provider-opaque repository identity used by bound calls.
	ID string `yaml:"id" json:"id"`
	// PathID is the provider-opaque repository identity used to bind a resource
	// to calls. For example, a GitHub repository may use "github:owner/repo".
	PathID           string            `yaml:"pathId,omitempty"           json:"pathId,omitempty"`
	ProjectID        string            `yaml:"projectId"                  json:"projectId"`
	Source           string            `yaml:"source"                     json:"source"`
	Primary          bool              `yaml:"primary,omitempty"          json:"primary,omitempty"`
	CredentialHelper *CredentialHelper `yaml:"credentialHelper,omitempty" json:"credentialHelper,omitempty"`
}

// UnmarshalYAML accepts either the canonical `repository` key or the
// legacy `repoUrl` key. When the legacy key is found a
// one-line warning recommends the canonical spelling.
//
// The retired `cloneStrategy` key is not decoded: files that still carry it
// keep loading and the value is ignored. ReadDaemonYAML logs one deprecation
// warning per process, so this decoder stays silent.
func (p *ProjectEntry) UnmarshalYAML(node *yaml.Node) error {
	return p.decodeProject(node, true)
}

func (p *ProjectEntry) decodeProject(node *yaml.Node, warn bool) error {
	var raw struct {
		ID               string            `yaml:"id"`
		Repository       string            `yaml:"repository"`
		RepoURL          string            `yaml:"repoUrl"`
		CredentialHelper *CredentialHelper `yaml:"credentialHelper,omitempty"`
	}
	if err := node.Decode(&raw); err != nil {
		return err
	}
	p.ID = raw.ID
	p.CredentialHelper = raw.CredentialHelper
	switch {
	case raw.Repository != "":
		p.RepoURL = raw.Repository
	case raw.RepoURL != "":
		p.RepoURL = raw.RepoURL
		if !warn {
			return nil
		}
		slog.Warn(
			"daemon.yaml: legacy 'repoUrl' key on project entry; use 'repository' instead",
			"repoUrl", raw.RepoURL,
		)
	}
	return nil
}

// CapacityConfig holds the configurable capacity limits written into
// daemon.yaml under the `capacity` key. `poolMaxDiskGb` drives
// automatic LRU eviction of the workarea pool once the disk threshold is hit.
type CapacityConfig struct {
	// MaxConcurrentSessions is the maximum number of sessions the local
	// daemon accepts concurrently. 0 means do not accept new sessions.
	MaxConcurrentSessions int `yaml:"maxConcurrentSessions,omitempty" json:"maxConcurrentSessions,omitempty"`
	// PoolMaxDiskGb is the maximum total disk usage (in GiB) for the workarea
	// pool before the daemon starts LRU-evicting cold members.  0 means no limit.
	PoolMaxDiskGb int `yaml:"poolMaxDiskGb,omitempty" json:"poolMaxDiskGb,omitempty"`
}

// RepoKeeperYAML is the in-memory representation of the daemon.yaml
// `repoKeeper` block. Process-level: a change needs a drain-aware restart.
type RepoKeeperYAML struct {
	// Enabled gates keeper construction. Default off.
	Enabled bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// MaxDiskGb caps total mirror disk usage in GiB. 0 means no limit.
	MaxDiskGb int64 `yaml:"maxDiskGb,omitempty" json:"maxDiskGb,omitempty"`
	// FetchIntervalSeconds bounds how often a mirror is re-fetched.
	FetchIntervalSeconds int64 `yaml:"fetchIntervalSeconds,omitempty" json:"fetchIntervalSeconds,omitempty"`
	// AuthorizationWindowSeconds bounds how long a resolved authorization
	// is honored.
	AuthorizationWindowSeconds int64 `yaml:"authorizationWindowSeconds,omitempty" json:"authorizationWindowSeconds,omitempty"`
}

// DaemonYAML is the in-memory representation of ~/.donmai/daemon.yaml.
// Only the fields relevant to the project command tree are modelled here;
// other top-level sections are retained as source text.
type DaemonYAML struct {
	// ProjectAdmissionVersion distinguishes the legacy repository-derived
	// contract (absent) from explicit v2 admission.
	ProjectAdmissionVersion int `yaml:"projectAdmissionVersion,omitempty"`
	// EnabledProjectIDs is the authoritative project-admission set. It is
	// independent of repository resources so a project can be enabled before
	// any repository is configured. It is authoritative only in v2.
	EnabledProjectIDs []string `yaml:"enabledProjectIds,omitempty"`
	// ProjectAdmissionMode is the machine owner's standing consent decision:
	// ProjectAdmissionModeEnumerated (default — admit only EnabledProjectIDs)
	// or ProjectAdmissionModeAllRouted (admit any project the orchestrator
	// routes to this machine). Empty reads as enumerated.
	ProjectAdmissionMode string `yaml:"projectAdmissionMode,omitempty"`
	// Repositories is the normalized zero-to-many repository-resource set.
	Repositories []RepositoryEntry `yaml:"repositories,omitempty"`
	// Projects contains repository resources. Multiple entries may share a
	// project ID.
	Projects []ProjectEntry `yaml:"projects,omitempty"`
	// Capacity holds the configurable resource limits for the daemon.
	Capacity CapacityConfig `yaml:"capacity,omitempty"`
	// RepoKeeper holds the per-host repository-keeper tunables. Process-level:
	// a change needs a drain-aware restart.
	RepoKeeper RepoKeeperYAML `yaml:"repoKeeper,omitempty"`
}

// ProjectAdmissionVersionV2 marks enabledProjectIds as authoritative.
const ProjectAdmissionVersionV2 = 2

// Project admission modes. Mirrors daemon.ProjectAdmissionMode* — this package
// cannot import daemon (daemon imports afclient), so the two constant pairs are
// pinned equal by TestProjectAdmissionModeConstantsMatchDaemon in the daemon
// package.
const (
	// ProjectAdmissionModeEnumerated admits only the enabled project ids.
	ProjectAdmissionModeEnumerated = "enumerated"
	// ProjectAdmissionModeAllRouted admits any project the orchestrator routes
	// to this machine, with no per-project entry.
	ProjectAdmissionModeAllRouted = "all-routed"
)

// NormalizeProjectAdmissionMode canonicalizes a mode string. Anything that is
// not recognizably "all-routed" reads as "enumerated": admission widens only on
// an explicit, correctly spelled opt-in.
func NormalizeProjectAdmissionMode(mode string) string {
	if strings.EqualFold(strings.TrimSpace(mode), ProjectAdmissionModeAllRouted) {
		return ProjectAdmissionModeAllRouted
	}
	return ProjectAdmissionModeEnumerated
}

// retiredCloneStrategyWarning names the retired per-repository clone
// override. The key is ignored; the warning tells operators to drop it.
// The message is composed per emission (see
// warnOnceRetiredCloneStrategy) so it can name the file and the count of
// affected entries.
const retiredCloneStrategyWarning = "'cloneStrategy' is retired and ignored; remove the key"

// retiredCloneStrategyWarnOnce guards the deprecation notice so a single
// process emits it at most once, no matter how many times the config is
// read (a status-style command may parse the file many times per run).
// Tests that need a fresh emission reset it via
// ResetRetiredCloneStrategyWarningForTest.
var retiredCloneStrategyWarnOnce sync.Once

// countRetiredCloneStrategyKeys reports how many entries under the
// projects and repositories sequences still carry the retired key. The
// typed decoder ignores the key, so detection runs on the raw mapping
// tree.
func countRetiredCloneStrategyKeys(data []byte) int {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return 0
	}
	root := &doc
	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		root = root.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		return 0
	}
	count := 0
	seen := make(map[int]struct{})
	for i := 0; i+1 < len(root.Content); i += 2 {
		key := root.Content[i]
		if key.Kind != yaml.ScalarNode {
			continue
		}
		if key.Value != "projects" && key.Value != "repositories" {
			continue
		}
		entries := root.Content[i+1]
		if entries.Kind == yaml.AliasNode && entries.Alias != nil {
			entries = entries.Alias
		}
		if entries.Kind != yaml.SequenceNode {
			continue
		}
		for _, entry := range entries.Content {
			item := entry
			if item.Kind == yaml.AliasNode && item.Alias != nil {
				item = item.Alias
			}
			if item.Kind != yaml.MappingNode {
				continue
			}
			for j := 0; j+1 < len(item.Content); j += 2 {
				if item.Content[j].Kind == yaml.ScalarNode && item.Content[j].Value == "cloneStrategy" {
					// One entry counts once even when reached through a
					// YAML alias that appears several times.
					if _, ok := seen[item.Content[j].Line]; !ok {
						seen[item.Content[j].Line] = struct{}{}
						count++
					}
					break
				}
			}
		}
	}
	return count
}

// warnOnceRetiredCloneStrategy logs the deprecation notice at most once
// per process, naming the file and the count of affected entries.
func warnOnceRetiredCloneStrategy(path string, count int) {
	if count <= 0 {
		return
	}
	retiredCloneStrategyWarnOnce.Do(func() {
		slog.Warn("daemon.yaml: "+retiredCloneStrategyWarning,
			"path", path,
			"entries", count,
		)
	})
}

// ResetRetiredCloneStrategyWarningForTest re-arms the once-per-process
// deprecation notice so tests can observe the emission in isolation from
// one another and from read order. Production code must not call it.
func ResetRetiredCloneStrategyWarningForTest() {
	retiredCloneStrategyWarnOnce = sync.Once{}
}

// ── default path ─────────────────────────────────────────────────────────────

// DefaultDaemonYAMLPath returns the canonical path to daemon.yaml, expanding ~.
func DefaultDaemonYAMLPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "~/.donmai/daemon.yaml"
	}
	return filepath.Join(home, ".donmai", "daemon.yaml")
}

// ── read / write ─────────────────────────────────────────────────────────────

// ReadDaemonYAML reads and parses daemon.yaml from path.
// If the file does not exist an empty DaemonYAML is returned without error,
// so callers can treat first-run as a no-op read followed by a write.
func ReadDaemonYAML(path string) (*DaemonYAML, error) {
	data, err := os.ReadFile(path) //nolint:gosec // caller-supplied path is intentional
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &DaemonYAML{}, nil
		}
		return nil, fmt.Errorf("read daemon config %q: %w", path, err)
	}
	var cfg DaemonYAML
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse daemon config %q: %w", path, err)
	}
	// The retired clone override is not part of the typed schema, so its
	// presence is detected on the raw document: one warning per process no
	// matter how many entries still carry the key or how often the file
	// is read.
	warnOnceRetiredCloneStrategy(path, countRetiredCloneStrategyKeys(data))
	cfg.normalizeProjectContract()
	return &cfg, nil
}

// WriteDaemonYAML atomically writes cfg to path (tmp file + rename).
// The parent directory is created with 0o700 if it does not exist.
//
// The writer patches known fields in the existing YAML tree, preserving
// unmodeled settings at the root and on retained project and repository rows.
//
// If the file does not exist a fresh document is written from cfg. Callers
// that want a fully-populated daemon.yaml should run the wizard first or
// hand-author the file before calling this writer.
func WriteDaemonYAML(path string, cfg *DaemonYAML) error {
	return writeDaemonYAML(path, cfg, nil)
}

type capacityWriteIntent struct {
	block string
	key   string
	value int
}

// WriteDaemonYAMLWithCapacity edits one capacity or repoKeeper field in
// the host file, including explicit zero or false. Other sections stay untouched.
func WriteDaemonYAMLWithCapacity(path string, cfg *DaemonYAML, key string, value int) error {
	if cfg == nil {
		return fmt.Errorf("daemon config is required")
	}
	var field string
	var block string
	switch key {
	case "capacity.maxConcurrentSessions":
		block, field = "capacity", "maxConcurrentSessions"
	case "capacity.poolMaxDiskGb":
		block, field = "capacity", "poolMaxDiskGb"
	case "repoKeeper.enabled", "repoKeeper.maxDiskGb", "repoKeeper.fetchIntervalSeconds", "repoKeeper.authorizationWindowSeconds":
		block, field = "repoKeeper", strings.TrimPrefix(key, "repoKeeper.")
	default:
		return fmt.Errorf("unsupported capacity key %q", key)
	}
	if value < 0 {
		return fmt.Errorf("%s must be >= 0", key)
	}
	return writeDaemonYAML(path, cfg, &capacityWriteIntent{block: block, key: field, value: value})
}

func writeDaemonYAML(path string, cfg *DaemonYAML, intent *capacityWriteIntent) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create config dir %q: %w", dir, err)
	}

	data, err := mergeDaemonYAML(path, cfg, intent)
	if err != nil {
		return fmt.Errorf("merge daemon config: %w", err)
	}

	return replaceDaemonYAML(path, data)
}

func replaceDaemonYAML(path string, data []byte) error {
	// Atomic write: write to a sibling temp file then rename.
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write temp config %q: %w", tmp, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename temp config: %w", err)
	}
	return nil
}

func mergeDaemonYAML(path string, cfg *DaemonYAML, intent *capacityWriteIntent) ([]byte, error) {
	existing, readErr := os.ReadFile(path) //nolint:gosec // operator-supplied path
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return nil, fmt.Errorf("read existing config %q: %w", path, readErr)
	}
	root, err := parseHostDocument(existing)
	if err != nil {
		return nil, err
	}
	edits := sectionEdits{}
	if intent != nil {
		if err := editable(root, intent.block); err != nil {
			return nil, err
		}
		block := mappingValue(root, intent.block)
		if block != nil {
			copyBlock := *block
			copyBlock.Content = slices.Clone(block.Content)
			block = &copyBlock
		}
		if block == nil || block.ShortTag() == "!!null" {
			block = &yaml.Node{Kind: yaml.MappingNode}
		}
		if block.Kind != yaml.MappingNode {
			return nil, fmt.Errorf("%s: please write this entry out", intent.block)
		}
		if current := mappingValue(block, intent.key); current != nil && current.ShortTag() != "!!null" {
			var enabled bool
			var limit int
			if intent.key == "enabled" {
				if current.Decode(&enabled) == nil && enabled == (intent.value != 0) {
					return edits.render(existing, root, cfg, intent)
				}
			} else if current.Decode(&limit) == nil && limit == intent.value {
				return edits.render(existing, root, cfg, intent)
			}
		}
		upsertMappingKey(block, intent.key, capacityIntentNode(intent))
		edits[intent.block] = block
	} else {
		var current DaemonYAML
		if err := root.Decode(&current); err != nil {
			return nil, err
		}
		if cfg.ProjectAdmissionVersion == 0 {
			current.ProjectAdmissionVersion = 0
		}
		current.normalizeProjectContract()
		old, next := current.prepared(), cfg.prepared()
		before, err := encodeYAMLNode(old)
		if err != nil {
			return nil, err
		}
		after, err := encodeYAMLNode(next)
		if err != nil {
			return nil, err
		}
		for _, name := range []string{"capacity", "repoKeeper"} {
			b, a := mappingValue(before, name), mappingValue(after, name)
			if a == nil {
				continue
			}
			if b == nil {
				b = &yaml.Node{}
			}
			for i := 0; i < len(a.Content); i += 2 {
				if !sameYAML(mappingValue(b, a.Content[i].Value), a.Content[i+1]) {
					edits[name] = patchFields(mappingValue(root, name), b, a, true)
					break
				}
			}
		}
		if err := edits.projects(root, old, next); err != nil {
			return nil, err
		}
	}
	return edits.render(existing, root, cfg, intent)
}

// parseHostDocument retains source positions for section edits. Never decode
// unrelated sections into interface values to decide if a save is safe.
func parseHostDocument(data []byte) (*yaml.Node, error) {
	if bytes.ContainsAny(bytes.ReplaceAll(data, []byte("\r\n"), nil), "\r\u0085\u2028\u2029") {
		return nil, errors.New("document: unsupported line ending, please write this entry out")
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
		return &yaml.Node{Kind: yaml.MappingNode}, nil
	} else if err != nil {
		return nil, err
	}
	if err := dec.Decode(new(yaml.Node)); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, fmt.Errorf("parse trailing YAML: %w", err)
		}
		return nil, errors.New("cannot safely edit multiple YAML documents")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode || root.Style&yaml.FlowStyle != 0 || root.Anchor != "" {
		return nil, errors.New("expected a block mapping: please write this entry out")
	}
	return root, nil
}

func plain(n *yaml.Node) bool {
	return n.Kind != yaml.AliasNode && n.Anchor == "" && n.ShortTag() != "!!merge" && !slices.ContainsFunc(n.Content, func(child *yaml.Node) bool { return !plain(child) })
}

func inherited(n *yaml.Node, name string, seen map[*yaml.Node]bool) bool {
	if seen[n] {
		return false
	}
	seen[n] = true
	switch n.Kind {
	case yaml.AliasNode:
		return inherited(n.Alias, name, seen)
	case yaml.SequenceNode:
		return slices.ContainsFunc(n.Content, func(item *yaml.Node) bool { return inherited(item, name, seen) })
	case yaml.MappingNode:
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind == yaml.AliasNode {
				key = key.Alias
			}
			if key.Value == name || key.ShortTag() == "!!merge" && inherited(n.Content[i+1], name, seen) {
				return true
			}
		}
	}
	return false
}

func editable(root *yaml.Node, name string) error {
	found := false
	for i := 0; i < len(root.Content); i += 2 {
		k, v := root.Content[i], root.Content[i+1]
		aliased := k.Kind == yaml.AliasNode && k.Alias.Value == name
		shared := k.Value == name && (found || !plain(k) || !plain(v))
		found = found || k.Value == name
		merged := k.ShortTag() == "!!merge" && mappingValue(root, name) == nil && inherited(v, name, make(map[*yaml.Node]bool))
		if aliased || shared || merged {
			return fmt.Errorf("%s: please write this entry out", name)
		}
	}
	return nil
}

// Compare scalar text as well as tags. In particular, 001 and 1 are
// distinct identifiers even though they decode to the same integer.
func sameYAML(a, b *yaml.Node) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Kind == b.Kind && a.Anchor == b.Anchor && a.Value == b.Value && a.Tag == b.Tag && slices.EqualFunc(a.Content, b.Content, sameYAML)
}

func canAppendSection(body []byte, lines [][]byte, root *yaml.Node, name string) error {
	if len(body) > 0 && body[len(body)-1] != '\n' {
		return fmt.Errorf("%w; the file needs a newline at its end", unsafeSection(name))
	}
	if err := editable(root, name); err != nil {
		return err
	}
	if len(root.Content) != 0 && root.Content[0].Column != 1 {
		return fmt.Errorf("%w; cannot add a section when top-level keys are indented", unsafeSection(name))
	}
	for _, line := range lines {
		marker, _, _ := bytes.Cut(line, []byte("#"))
		if bytes.Equal(bytes.TrimRight(marker, " \r\n\t"), []byte("...")) {
			return fmt.Errorf("%w; cannot add a section when the file ends with ... on a separate line", unsafeSection(name))
		}
	}
	return nil
}

// CheckSetupYAML rejects shared or ambiguous settings before prompting.
func CheckSetupYAML(data []byte) error {
	root, err := parseHostDocument(data)
	if err != nil {
		return fmt.Errorf("line 1: %w", err)
	}
	for i := 0; i < len(root.Content); i += 2 {
		k := root.Content[i]
		if k.Column != 1 || !plain(k) || !plain(root.Content[i+1]) {
			return fmt.Errorf("line %d: %s: write out anchors, aliases and indented keys before setup", k.Line, k.Value)
		}
	}
	if local := mappingValue(root, "localRuntime"); local != nil {
		if policy := mappingValue(local, "executionSecurity"); policy != nil && policy.ShortTag() == "!!null" {
			return fmt.Errorf("line %d: localRuntime.executionSecurity cannot be null", policy.Line)
		}
	}
	body := bytes.TrimPrefix(data, []byte("\ufeff"))
	return canAppendSection(body, bytes.SplitAfter(body, []byte("\n")), root, "setup")
}

// EditSetupYAML applies dotted field changes together. A nil value removes
// a field. Project and repository edits append rows to the authored lists.
func EditSetupYAML(path string, data []byte, changes map[string]any, validate func([]byte) error) error {
	root, err := parseHostDocument(data)
	if err != nil {
		return err
	}
	// Keep the original section positions, including removed keys.
	original := *root
	original.Content = slices.Clone(root.Content)
	edits := sectionEdits{}
	for _, key := range slices.Sorted(maps.Keys(changes)) {
		fields := strings.Split(key, ".")
		parent := root
		for _, field := range fields[:len(fields)-1] {
			child := mappingValue(parent, field)
			if child == nil || child.ShortTag() == "!!null" {
				child = &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}
				upsertMappingKey(parent, field, child)
			}
			if child.Kind != yaml.MappingNode {
				return unsafeSection(field)
			}
			parent = child
		}
		name := fields[len(fields)-1]
		old := mappingValue(parent, name)
		if changes[key] == nil {
			deleteMappingKey(parent, name)
		} else {
			var v *yaml.Node
			if ids, ok := changes[key].([]string); key == "enabledProjectIds" && ok {
				v = projectIDNodes(root, ids, nil)
			} else {
				v, err = encodeYAMLNode(changes[key])
				if err != nil {
					return err
				}
			}
			if v.Kind == yaml.ScalarNode && sameYAML(old, v) {
				continue
			}
			if old != nil {
				v.HeadComment, v.LineComment, v.FootComment = old.HeadComment, old.LineComment, old.FootComment
				if old.Kind == v.Kind {
					v.Style = old.Style
				}
				if key == "repositories" || key == "projects" {
					v.Content = append(old.Content, v.Content...)
				}
			}
			upsertMappingKey(parent, name, v)
		}
		edits[fields[0]] = mappingValue(root, fields[0])
	}
	if len(edits) == 0 {
		return nil
	}
	out, err := edits.render(data, &original, nil, nil)
	if err != nil {
		return err
	}
	if err = validate(out); err != nil {
		return err
	}
	current, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return err
	}
	if !bytes.Equal(current, data) {
		return errors.New("settings changed during setup")
	}
	return replaceDaemonYAML(path, out)
}

type sectionEdits map[string]*yaml.Node

func (edits sectionEdits) render(data []byte, root *yaml.Node, cfg *DaemonYAML, intent *capacityWriteIntent) ([]byte, error) {
	var out bytes.Buffer
	body := bytes.TrimPrefix(data, []byte("\ufeff"))
	out.Write(data[:len(data)-len(body)])
	lines := bytes.SplitAfter(body, []byte("\n"))
	cursor := 0

	emit := func(k, v *yaml.Node) error {
		if v == nil {
			return nil
		}

		if v.Kind == yaml.SequenceNode && len(v.Content) == 0 && k.LineComment != "" {
			v.LineComment, k.LineComment = k.LineComment, ""
		}
		section := yaml.Node{Kind: yaml.MappingNode, Content: []*yaml.Node{k, v}}
		enc := yaml.NewEncoder(&out)
		enc.SetIndent(2)
		return enc.Encode(&section)
	}
	for i := 0; i < len(root.Content); i += 2 {
		k := root.Content[i]
		v, changed := edits[k.Value]
		if !changed {
			continue
		}
		if err := editable(root, k.Value); err != nil {
			return nil, err
		}
		if k.Column != 1 || k.Line <= cursor || k.Line > len(lines) {
			return nil, fmt.Errorf("%s: please write this entry out", k.Value)
		}
		out.Write(bytes.Join(lines[cursor:k.Line-1], nil))
		end := len(lines)
		if i+2 < len(root.Content) {
			end = root.Content[i+2].Line - 1
		}
		if end < k.Line || end > len(lines) {
			return nil, unsafeSection(k.Value)
		}
		// Leave separator comments and the next key's head comments in place.
		for end >= k.Line+1 && (len(bytes.TrimSpace(lines[end-1])) == 0 || bytes.HasPrefix(lines[end-1], []byte("#")) || bytes.HasPrefix(lines[end-1], []byte("..."))) {
			end--
		}
		cursor = end
		key := *k
		key.HeadComment = ""
		key.FootComment = ""
		if err := emit(&key, v); err != nil {
			return nil, err
		}
	}
	out.Write(bytes.Join(lines[cursor:], nil))
	for _, name := range slices.Sorted(maps.Keys(edits)) {
		if mappingValue(root, name) == nil && edits[name] != nil {
			if err := canAppendSection(body, lines, root, name); err != nil {
				return nil, err
			}
			if err := emit(&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: name}, edits[name]); err != nil {
				return nil, err
			}
		}
	}
	if err := edits.verify(data, out.Bytes(), cfg, intent); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// Patch only fields whose typed values changed. A missing field in a
// partial limits struct means leave it alone.
func patchFields(raw, before, after *yaml.Node, partial bool) *yaml.Node {
	if raw == nil || raw.ShortTag() == "!!null" {
		return after
	}
	clone := *raw
	clone.Content = slices.Clone(raw.Content)
	raw = &clone
	for i := 0; i < len(before.Content) && !partial; i += 2 {
		name := before.Content[i].Value
		if mappingValue(after, name) == nil {
			deleteMappingKey(raw, name)
		}
	}
	for i := 0; i < len(after.Content); i += 2 {
		name, next := after.Content[i].Value, after.Content[i+1]
		old := mappingValue(before, name)
		if sameYAML(old, next) {
			continue
		}
		if old != nil && next.Kind == yaml.MappingNode {
			next = patchFields(mappingValue(raw, name), old, next, false)
		}
		upsertMappingKey(raw, name, next)
	}
	return raw
}

func (d DaemonYAML) prepared() DaemonYAML {
	d.Projects = append([]ProjectEntry{}, d.Projects...)
	for i := range d.Projects {
		d.Projects[i].normalizeID()
	}
	d.normalizeProjectContract()
	d.syncLegacyProjectProjection()
	return d
}

// RegisterDaemonSaveCheck installs the daemon's byte-only validation during
// package initialization. Client-only programs retain the decoded comparison.
// The return value is the previous check.
func RegisterDaemonSaveCheck(check func([]byte, []byte, DaemonYAML) error) func([]byte, []byte, DaemonYAML) error {
	var next *func([]byte, []byte, DaemonYAML) error
	if check != nil {
		next = &check
	}
	previous := daemonSaveCheck.Swap(next)
	if previous != nil {
		return *previous
	}
	return nil
}

var daemonSaveCheck atomic.Pointer[func([]byte, []byte, DaemonYAML) error]

func capacityIntentNode(intent *capacityWriteIntent) *yaml.Node {
	// repoKeeper.enabled is a boolean: author true/false so the daemon reader
	// decodes it. Every other key is an integer.
	if intent.block == "repoKeeper" && intent.key == "enabled" {
		value := "false"
		if intent.value != 0 {
			value = "true"
		}
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!bool", Value: value}
	}
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(intent.value)}
}

func encodeYAMLNode(v any) (*yaml.Node, error) {
	var node yaml.Node
	return &node, node.Encode(v)
}

// upsertMappingKey replaces (or appends) the given key in the mapping node
// with the given value node.
func upsertMappingKey(mapping *yaml.Node, key string, value *yaml.Node) {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			mapping.Content[i+1] = value
			return
		}
	}
	mapping.Content = append(
		mapping.Content,
		&yaml.Node{Kind: yaml.ScalarNode, Value: key, Tag: "!!str"},
		value,
	)
}

// deleteMappingKey removes the given key (and its value) from the mapping node
// if present. Used to clear an opt-in key when the operator opts back out —
// leaving a stale `projectAdmissionMode: all-routed` behind would keep granting
// consent the operator just withdrew.
func deleteMappingKey(mapping *yaml.Node, key string) {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			mapping.Content = append(mapping.Content[:i], mapping.Content[i+2:]...)
			return
		}
	}
}

// ── project-list helpers ──────────────────────────────────────────────────────

// FindProject returns the index of the first ProjectEntry whose RepoURL
// matches repoURL, or -1 if not found.
func (d *DaemonYAML) FindProject(repoURL string) int {
	d.normalizeProjectContract()
	d.syncLegacyProjectProjection()
	for i, p := range d.Projects {
		if p.RepoURL == repoURL {
			return i
		}
	}
	return -1
}

// FindRepository returns the normalized repository-resource index by source.
func (d *DaemonYAML) FindRepository(source string) int {
	d.normalizeProjectContract()
	key := normalizeRepositoryEntrySource(source)
	for i, repository := range d.Repositories {
		if normalizeRepositoryEntrySource(repository.Source) == key {
			return i
		}
	}
	return -1
}

// RepositoryProjectEntries returns repository resources in the legacy table
// shape used by compatibility CLI renderers.
func (d *DaemonYAML) RepositoryProjectEntries() []ProjectEntry {
	d.syncLegacyProjectProjection()
	return append([]ProjectEntry(nil), d.Projects...)
}

// AddOrUpdateProject upserts a ProjectEntry by RepoURL.
// A matching repository retains its identity, source spelling and metadata.
func (d *DaemonYAML) AddOrUpdateProject(entry ProjectEntry) {
	explicitProjectID := entry.normalizeID()
	d.migrateProjectAdmissionV2()
	existingIndex := d.FindRepository(entry.RepoURL)
	if existingIndex >= 0 && !explicitProjectID {
		entry.ID = d.Repositories[existingIndex].ProjectID
	}
	if existingIndex >= 0 {
		old := &d.Repositories[existingIndex]
		old.ProjectID = entry.ID
		old.CredentialHelper = entry.CredentialHelper
	} else {
		d.Repositories = append(d.Repositories, RepositoryEntry{
			ID:               deriveRepositoryID(entry.ID, entry.RepoURL),
			ProjectID:        entry.ID,
			Source:           entry.RepoURL,
			CredentialHelper: entry.CredentialHelper,
		})
	}
	d.EnableProject(entry.ID)
	d.syncLegacyProjectProjection()
}

// SetRepositoryCredentialHelper updates a repository resource by source. A
// successful update migrates legacy project configuration to the v2 contract
// and refreshes the compatibility projection.
func (d *DaemonYAML) SetRepositoryCredentialHelper(source string, helper *CredentialHelper) bool {
	d.migrateProjectAdmissionV2()
	i := d.FindRepository(source)
	if i < 0 {
		return false
	}
	d.Repositories[i].CredentialHelper = helper
	d.syncLegacyProjectProjection()
	return true
}

// RemoveProject removes the entry matching repoURL.
// Returns true if an entry was removed, false if none matched.
func (d *DaemonYAML) RemoveProject(repoURL string) bool {
	d.migrateProjectAdmissionV2()
	i := d.FindRepository(repoURL)
	if i < 0 {
		return false
	}
	removedID := d.Repositories[i].ProjectID
	d.Repositories = append(d.Repositories[:i], d.Repositories[i+1:]...)
	for _, repository := range d.Repositories {
		if repository.ProjectID == removedID {
			d.syncLegacyProjectProjection()
			return true
		}
	}
	// Refresh the projection before DisableProject normalizes both lists.
	d.syncLegacyProjectProjection()
	d.DisableProject(removedID)
	d.syncLegacyProjectProjection()
	return true
}

// EnableProject adds id to the project-admission set idempotently.
func (d *DaemonYAML) EnableProject(id string) {
	d.migrateProjectAdmissionV2()
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	for _, existing := range d.EnabledProjectIDs {
		if existing == id {
			d.syncLegacyProjectProjection()
			return
		}
	}
	d.EnabledProjectIDs = append(d.EnabledProjectIDs, id)
	d.normalizeProjectContract()
	d.syncLegacyProjectProjection()
}

// DisableProject removes id from the project-admission set without deleting
// its repository resources.
func (d *DaemonYAML) DisableProject(id string) {
	id = strings.TrimSpace(id)
	d.migrateProjectAdmissionV2()
	filtered := make([]string, 0, len(d.EnabledProjectIDs))
	for _, existing := range d.EnabledProjectIDs {
		if existing != id {
			filtered = append(filtered, existing)
		}
	}
	d.EnabledProjectIDs = filtered
	d.syncLegacyProjectProjection()
}

// SetProjectAdmissionMode records the standing consent mode. Setting it also
// migrates the file to admission v2, because the mode is only meaningful once
// enabledProjectIds is authoritative.
func (d *DaemonYAML) SetProjectAdmissionMode(mode string) {
	d.migrateProjectAdmissionV2()
	d.ProjectAdmissionMode = NormalizeProjectAdmissionMode(mode)
}

// EffectiveProjectAdmissionMode returns the normalized standing consent mode.
func (d *DaemonYAML) EffectiveProjectAdmissionMode() string {
	return NormalizeProjectAdmissionMode(d.ProjectAdmissionMode)
}

// AdmitsAnyRoutedProject reports whether every routed project is admitted
// without a per-project entry.
func (d *DaemonYAML) AdmitsAnyRoutedProject() bool {
	return d.EffectiveProjectAdmissionMode() == ProjectAdmissionModeAllRouted
}

// IsProjectEnabled reports whether id is in the project-admission set.
func (d *DaemonYAML) IsProjectEnabled(id string) bool {
	id = strings.TrimSpace(id)
	d.normalizeProjectContract()
	for _, existing := range d.EnabledProjectIDs {
		if existing == id {
			return true
		}
	}
	return false
}

func (d *DaemonYAML) normalizeProjectContract() {
	legacy := d.ProjectAdmissionVersion == 0
	seen := make(map[string]struct{}, len(d.EnabledProjectIDs)+len(d.Projects))
	ids := make([]string, 0, len(d.EnabledProjectIDs)+len(d.Projects))
	add := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		ids = append(ids, id)
	}
	for _, id := range d.EnabledProjectIDs {
		add(id)
	}
	if legacy {
		for _, project := range d.Projects {
			projectID := project.ID
			if strings.TrimSpace(projectID) == "" {
				projectID = DeriveProjectID(project.RepoURL)
			}
			add(projectID)
		}
	}
	slices.Sort(ids)
	if ids == nil {
		ids = []string{}
	}
	d.EnabledProjectIDs = ids
	d.Repositories = normalizeRepositoryEntries(d.Repositories, d.Projects)
}

func (d *DaemonYAML) migrateProjectAdmissionV2() {
	d.normalizeProjectContract()
	d.ProjectAdmissionVersion = ProjectAdmissionVersionV2
}

func (p *ProjectEntry) trimID() { p.ID = strings.TrimSpace(p.ID) }

// normalizeID reports whether the caller supplied an explicit project ID.
func (p *ProjectEntry) normalizeID() bool {
	p.trimID()
	if p.ID != "" {
		return true
	}
	p.ID = DeriveProjectID(p.RepoURL)
	return false
}

func normalizeRepositoryEntries(v2 []RepositoryEntry, legacy []ProjectEntry) []RepositoryEntry {
	byKey := make(map[string]RepositoryEntry, len(v2)+len(legacy))
	order := make([]string, 0, len(v2)+len(legacy))
	add := func(repository RepositoryEntry, wins bool) {
		repository.ProjectID = strings.TrimSpace(repository.ProjectID)
		repository.Source = strings.TrimSpace(repository.Source)
		if repository.ProjectID == "" || repository.Source == "" {
			return
		}
		if repository.ID == "" {
			repository.ID = deriveRepositoryID(repository.ProjectID, repository.Source)
		}
		key := repository.ProjectID + "\x00" + normalizeRepositoryEntrySource(repository.Source)
		if _, exists := byKey[key]; exists && !wins {
			return
		}
		if _, exists := byKey[key]; !exists {
			order = append(order, key)
		}
		byKey[key] = repository
	}
	for _, project := range legacy {
		projectID := project.ID
		if strings.TrimSpace(projectID) == "" {
			projectID = DeriveProjectID(project.RepoURL)
		}
		add(RepositoryEntry{
			ID:               deriveRepositoryID(projectID, project.RepoURL),
			ProjectID:        projectID,
			Source:           project.RepoURL,
			CredentialHelper: project.CredentialHelper,
		}, false)
	}
	for _, repository := range v2 {
		add(repository, true)
	}
	slices.Sort(order)
	out := make([]RepositoryEntry, 0, len(order))
	for _, key := range order {
		out = append(out, byKey[key])
	}
	return out
}

func normalizeRepositoryEntrySource(source string) string {
	return strings.ToLower(strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(source), "/"), ".git"))
}

func deriveRepositoryID(projectID, source string) string {
	sum := sha256.Sum256([]byte(projectID + "\x00" + normalizeRepositoryEntrySource(source)))
	return fmt.Sprintf("repo-%x", sum[:6])
}

func (d *DaemonYAML) syncLegacyProjectProjection() {
	if d.ProjectAdmissionVersion != ProjectAdmissionVersionV2 {
		return
	}
	enabled := make(map[string]struct{}, len(d.EnabledProjectIDs))
	for _, id := range d.EnabledProjectIDs {
		enabled[id] = struct{}{}
	}
	projects := make([]ProjectEntry, 0, len(d.Repositories))
	for _, repository := range d.Repositories {
		if _, ok := enabled[repository.ProjectID]; !ok {
			continue
		}
		projects = append(projects, ProjectEntry{
			ID:               repository.ProjectID,
			RepoURL:          repository.Source,
			CredentialHelper: repository.CredentialHelper,
		})
	}
	d.Projects = projects
}

// derivedIDCleanRE matches any character outside [a-z0-9-] for sanitisation.
var derivedIDCleanRE = regexp.MustCompile(`[^a-z0-9-]`)

// derivedIDRepeatRE collapses runs of "-" produced by the cleanup pass.
var derivedIDRepeatRE = regexp.MustCompile(`-+`)

// DeriveProjectID returns a stable, daemon-acceptable id derived from a
// repo URL. The daemon validates that projects[i].id is non-empty; the CLI
// did not historically write this field, so daemon.yaml files written by
// `rensei project allow` were rejected at next read with
// "projects[0].id is required".
//
// Heuristics:
//   - github.com/foo/bar  → "foo-bar"
//   - https://github.com/foo/bar.git → "foo-bar"
//   - git@github.com:foo/bar.git → "foo-bar"
//   - bare path "bar" → "bar"
//
// Output is lowercased, ASCII-safe (a-z0-9-) and trimmed of leading/trailing
// hyphens. An empty input yields "project".
func DeriveProjectID(repoURL string) string {
	s := strings.ToLower(strings.TrimSpace(repoURL))
	if s == "" {
		return "project"
	}
	// Strip trailing .git
	s = strings.TrimSuffix(s, ".git")
	// Convert SSH-style git@host:owner/repo to host/owner/repo.
	if i := strings.Index(s, "@"); i >= 0 && strings.Contains(s, ":") && !strings.Contains(s, "://") {
		s = strings.Replace(s[i+1:], ":", "/", 1)
	}
	// Strip protocol.
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	// Take the last two path segments (owner/repo) when present.
	parts := strings.Split(s, "/")
	if len(parts) >= 2 {
		s = parts[len(parts)-2] + "-" + parts[len(parts)-1]
	} else {
		s = parts[len(parts)-1]
	}
	// Sanitise to a-z0-9-
	s = derivedIDCleanRE.ReplaceAllString(s, "-")
	s = derivedIDRepeatRE.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if s == "" {
		return "project"
	}
	return s
}

// The legacy projection has no repository ID. A project may own several
// repositories, so its ID alone cannot identify a row.
type projectAddress struct{ project, source string }

type projectRows struct {
	byID      map[string]*yaml.Node
	byAddress map[projectAddress]*yaml.Node
}

func rowIdentity(row *yaml.Node, repositories bool) (string, projectAddress, error) {
	var id, project, source string
	if repositories {
		var r RepositoryEntry
		if err := row.Decode(&r); err != nil {
			return "", projectAddress{}, err
		}
		id, project, source = strings.TrimSpace(r.ID), strings.TrimSpace(r.ProjectID), r.Source
	} else {
		var p ProjectEntry
		if err := p.decodeProject(row, false); err != nil {
			return "", projectAddress{}, err
		}
		p.normalizeID()
		project, source = p.ID, p.RepoURL
	}
	return id, projectAddress{project, normalizeRepositoryEntrySource(source)}, nil
}

func indexProjectRows(list *yaml.Node, repositories bool) (projectRows, error) {
	rows := projectRows{make(map[string]*yaml.Node), make(map[projectAddress]*yaml.Node)}
	if list.Kind == yaml.AliasNode {
		list = list.Alias
	}
	for _, row := range list.Content {
		id, key, err := rowIdentity(row, repositories)
		if err != nil {
			return rows, err
		}
		if rows.byAddress[key] != nil || rows.byID[id] != nil {
			return rows, fmt.Errorf("ambiguous repository identity at line %d: delete one of the two rows", row.Line)
		}
		if id != "" {
			rows.byID[id] = row
		}
		rows.byAddress[key] = row
	}
	return rows, nil
}

func projectIDNodes(root *yaml.Node, wanted []string, legacy []ProjectEntry) *yaml.Node {
	ids := &yaml.Node{Kind: yaml.SequenceNode, Tag: "!!seq"}
	pending := make(map[string]bool)
	for _, id := range wanted {
		pending[strings.TrimSpace(id)] = true
	}
	if list := mappingValue(root, "enabledProjectIds"); list != nil {
		for _, n := range list.Content {
			id := strings.TrimSpace(n.Value)
			if pending[id] {
				ids.Content = append(ids.Content, n)
				delete(pending, id)
			}
		}
	}
	for _, p := range legacy {
		if pending[p.ID] {
			ids.Content = append(ids.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: p.ID})
			delete(pending, p.ID)
		}
	}
	for _, id := range wanted {
		id = strings.TrimSpace(id)
		if pending[id] {
			ids.Content = append(ids.Content, &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: id})
			delete(pending, id)
		}
	}
	return ids
}

func (edits sectionEdits) projects(root *yaml.Node, old, next DaemonYAML) error {
	v2 := next.ProjectAdmissionVersion == ProjectAdmissionVersionV2
	upgrade := v2 && old.ProjectAdmissionVersion != next.ProjectAdmissionVersion
	if upgrade {
		edits["projectAdmissionVersion"] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!int", Value: strconv.Itoa(next.ProjectAdmissionVersion)}
	}
	mode := strings.TrimSpace(old.ProjectAdmissionMode)
	invalid := mode != "" && !strings.EqualFold(mode, old.EffectiveProjectAdmissionMode())
	if v2 && (old.EffectiveProjectAdmissionMode() != next.EffectiveProjectAdmissionMode() ||
		invalid && old.ProjectAdmissionMode != next.ProjectAdmissionMode) {
		edits["projectAdmissionMode"] = nil
		if next.AdmitsAnyRoutedProject() {
			edits["projectAdmissionMode"] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: ProjectAdmissionModeAllRouted}
		}
	}
	if v2 && (upgrade || !slices.Equal(old.EnabledProjectIDs, next.EnabledProjectIDs)) {
		var legacy []ProjectEntry
		if upgrade {
			legacy = old.Projects
		}
		edits["enabledProjectIds"] = projectIDNodes(root, next.EnabledProjectIDs, legacy)
	}
	var authored struct{ Projects, Repositories yaml.Node }
	if err := root.Decode(&authored); err != nil {
		return err
	}
	projects, err := indexProjectRows(&authored.Projects, false)
	if err != nil {
		return fmt.Errorf("projects: %w", err)
	}
	rewriteProjects := !reflect.DeepEqual(old.Projects, next.Projects) || missingID(&authored.Projects)
	var repos projectRows
	if v2 {
		repos, err = indexProjectRows(&authored.Repositories, true)
		if err != nil {
			return fmt.Errorf("repositories: %w", err)
		}
		// The prepared mirror omits disabled projects. Inspect the stored
		// rows too, both for removals and for resources that need to move.
		move := false
		enabled := make(map[string]bool, len(next.EnabledProjectIDs))
		for _, id := range next.EnabledProjectIDs {
			enabled[id] = true
		}
		retained := make(map[projectAddress]bool, len(next.Repositories))
		for _, r := range next.Repositories {
			retained[projectAddress{r.ProjectID, normalizeRepositoryEntrySource(r.Source)}] = true
		}
		for key := range projects.byAddress {
			kept := retained[key]
			if !kept {
				rewriteProjects = true
			}
			if kept && repos.byAddress[key] == nil && !enabled[key.project] {
				move = true
			}
		}
		if upgrade || !reflect.DeepEqual(old.Repositories, next.Repositories) || missingID(&authored.Repositories) || rewriteProjects && move {
			if err := editRows(edits, root, "repositories", "projects", next.Repositories, repos, projects); err != nil {
				return err
			}
		}
	}
	if !rewriteProjects {
		return nil
	}
	return editRows(edits, root, "projects", "repositories", next.Projects, projects, repos)
}

func missingID(list *yaml.Node) bool {
	for _, row := range list.Content {
		var r struct{ ID string }
		if row.Decode(&r) != nil || strings.TrimSpace(r.ID) == "" {
			return true
		}
	}
	return false
}

func editRows[T ProjectEntry | RepositoryEntry](edits sectionEdits, root *yaml.Node, name, source string, entries []T, rows, mirror projectRows) error {
	if err := editable(root, name); err != nil {
		return err
	}
	list := &yaml.Node{Kind: yaml.SequenceNode}
	retained := map[*yaml.Node]*yaml.Node{}
	// Reserve exact matches before considering a project ID change.
	wanted := make(map[projectAddress]bool)
	if projects, ok := any(entries).([]ProjectEntry); ok {
		for _, p := range projects {
			wanted[projectAddress{p.ID, normalizeRepositoryEntrySource(p.RepoURL)}] = true
		}
	}
	var added []*yaml.Node
	for _, entry := range entries {
		next, err := encodeYAMLNode(entry)
		if err != nil {
			return err
		}
		id, key, err := rowIdentity(next, name == "repositories")
		if err != nil {
			return err
		}
		raw := rows.byID[id]
		if raw == nil {
			raw = rows.byAddress[key]
		}
		if raw == nil && name == "projects" {
			// A project ID may change while the repository stays the same.
			for addr, candidate := range rows.byAddress {
				if addr.source == key.source && !wanted[addr] {
					if raw != nil {
						return fmt.Errorf("%s: ambiguous repository at line %d", name, max(raw.Line, candidate.Line))
					}
					raw = candidate
				}
			}
		}
		// Reuse the same field patch for a move. Strip the old identity
		// before decoding the destination type, leaving extension nodes intact.
		moved := raw == nil
		if moved {
			raw = mirror.byAddress[key]
			if raw == nil {
				added = append(added, next)
				continue
			}
			if err := editable(root, source); err != nil {
				return err
			}
		}
		if retained[raw] != nil {
			return fmt.Errorf("%s: ambiguous match", name)
		}
		row := *raw
		row.Content = slices.Clone(raw.Content)
		deleteMappingKey(&row, "cloneStrategy")
		if moved {
			for _, field := range []string{"id", "projectId", "pathId", "source", "primary", "repository", "repoUrl"} {
				deleteMappingKey(&row, field)
			}
		}
		var typed T
		if err := row.Decode(&typed); err != nil {
			return err
		}
		switch v := any(&typed).(type) {
		case *ProjectEntry:
			v.trimID()
		case *RepositoryEntry:
			v.ProjectID = strings.TrimSpace(v.ProjectID)
			v.Source = strings.TrimSpace(v.Source)
		}
		before, err := encodeYAMLNode(typed)
		if err != nil {
			return err
		}
		if name == "projects" && !sameYAML(mappingValue(before, "repository"), mappingValue(next, "repository")) {
			deleteMappingKey(&row, "repoUrl")
		}
		retained[raw] = patchFields(&row, before, next, false)
	}
	// Retained rows keep file order, followed by moved rows and new entries.
	for _, section := range []string{name, source} {
		current := mappingValue(root, section)
		if current == nil {
			continue
		}
		for _, row := range current.Content {
			if kept := retained[row]; kept != nil {
				list.Content = append(list.Content, kept)
			}
		}
	}
	list.Content = append(list.Content, added...)
	if _, err := indexProjectRows(list, name == "repositories"); err != nil {
		return err
	}
	edits[name] = list
	return nil
}

func mappingValue(mapping *yaml.Node, key string) *yaml.Node {
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func unsafeSection(name string) error {
	return fmt.Errorf("%s would change: please write this entry out", name)
}

// Compare the joined resources, never the incidental order or completeness
// of the compatibility mirror. Keep admission independent of local runtime.
func (d DaemonYAML) meaning() DaemonYAML {
	d.normalizeProjectContract()
	d.ProjectAdmissionMode = d.EffectiveProjectAdmissionMode()
	d.Projects = nil
	for i := range d.Repositories {
		d.Repositories[i].ID = strings.TrimSpace(d.Repositories[i].ID)
	}
	return d
}

// Build the expectation from the request and the original file, independently
// of which sections the editor decided to splice.
func expectedSave(old DaemonYAML, cfg *DaemonYAML, intent *capacityWriteIntent) (DaemonYAML, error) {
	if intent != nil {
		switch intent.key {
		case "maxConcurrentSessions":
			old.Capacity.MaxConcurrentSessions = intent.value
		case "poolMaxDiskGb":
			old.Capacity.PoolMaxDiskGb = intent.value
		case "enabled":
			old.RepoKeeper.Enabled = intent.value != 0
		case "maxDiskGb":
			old.RepoKeeper.MaxDiskGb = int64(intent.value)
		case "fetchIntervalSeconds":
			old.RepoKeeper.FetchIntervalSeconds = int64(intent.value)
		case "authorizationWindowSeconds":
			old.RepoKeeper.AuthorizationWindowSeconds = int64(intent.value)
		}
	} else {
		next := cfg.prepared()
		if next.ProjectAdmissionVersion == ProjectAdmissionVersionV2 {
			old.ProjectAdmissionVersion = next.ProjectAdmissionVersion
			old.ProjectAdmissionMode = next.ProjectAdmissionMode
			old.EnabledProjectIDs = next.EnabledProjectIDs
			old.Repositories = next.Repositories
		}
		// A retained legacy row derives its repository ID from the authored
		// project ID, including any whitespace. The reader keeps that spelling.
		old.Projects = cfg.Projects
		if next.ProjectAdmissionVersion == ProjectAdmissionVersionV2 {
			old.Projects = nil
		}
		// omitempty leaves zero-valued settings out of this overlay.
		limits, err := encodeYAMLNode(DaemonYAML{Capacity: next.Capacity, RepoKeeper: next.RepoKeeper})
		if err != nil {
			return old, err
		}
		if err := limits.Decode(&old); err != nil {
			return old, err
		}
	}
	return old.meaning(), nil
}

// Use the same field decoders without emitting legacy warnings during
// comparison. The YAML decoder resolves top-level merges into these nodes.
func saveReading(root *yaml.Node) (DaemonYAML, bool, error) {
	var d DaemonYAML
	var sections map[string]yaml.Node
	if err := root.Decode(&sections); err != nil {
		return d, false, err
	}
	var projects []yaml.Node
	for name, dst := range map[string]any{
		"projects":                &projects,
		"repositories":            &d.Repositories,
		"projectAdmissionVersion": &d.ProjectAdmissionVersion,
		"projectAdmissionMode":    &d.ProjectAdmissionMode,
		"enabledProjectIds":       &d.EnabledProjectIDs,
		"capacity":                &d.Capacity,
		"repoKeeper":              &d.RepoKeeper,
	} {
		if node, ok := sections[name]; ok {
			if err := node.Decode(dst); err != nil {
				return d, false, fmt.Errorf("%w: %w", unsafeSection(name), err)
			}
		}
	}
	for i := range projects {
		if projects[i].ShortTag() == "!!null" {
			continue
		}
		var p ProjectEntry
		if err := p.decodeProject(&projects[i], false); err != nil {
			return d, false, fmt.Errorf("%w: %w", unsafeSection("projects"), err)
		}
		d.Projects = append(d.Projects, p)
	}
	var capacity struct {
		Sessions *int `yaml:"maxConcurrentSessions"`
	}
	if n, ok := sections["capacity"]; ok {
		if err := n.Decode(&capacity); err != nil {
			return d, false, err
		}
	}
	return d, capacity.Sessions != nil, nil
}

func (edits sectionEdits) verify(data, out []byte, cfg *DaemonYAML, intent *capacityWriteIntent) error {
	before, err := parseHostDocument(data)
	if err != nil {
		return err
	}
	after, err := parseHostDocument(out)
	if err != nil {
		return fmt.Errorf("%w: %w", unsafeSection("document"), err)
	}
	// Compare untouched key/value pairs in order, without following aliases.
	untouched := func(root *yaml.Node) []*yaml.Node {
		var nodes []*yaml.Node
		for i := 0; i < len(root.Content); i += 2 {
			if _, changed := edits[root.Content[i].Value]; !changed {
				nodes = append(nodes, root.Content[i:i+2]...)
			}
		}
		return nodes
	}
	a, b := untouched(before), untouched(after)
	for i, n := range a {
		if i >= len(b) || !sameYAML(n, b[i]) {
			return unsafeSection(a[i-i%2].Value)
		}
	}
	if len(b) > len(a) {
		return unsafeSection(b[len(a)].Value)
	}
	if cfg == nil {
		// Setup supplies its own full-schema validator. Check every edited node
		// against the requested tree in addition to the untouched pairs above.
		for name, want := range edits {
			if !sameYAML(mappingValue(after, name), want) {
				return unsafeSection(name)
			}
		}
		return nil
	}
	old, wasExplicit, err := saveReading(before)
	if err != nil {
		return err
	}
	got, nowExplicit, err := saveReading(after)
	if err != nil {
		return err
	}
	explicit := wasExplicit || intent != nil && intent.key == "maxConcurrentSessions" || intent == nil && cfg.Capacity.MaxConcurrentSessions != 0
	if explicit != nowExplicit {
		return unsafeSection("capacity")
	}
	want, err := expectedSave(old, cfg, intent)
	if err != nil {
		return err
	}
	got = got.meaning()
	switch {
	case want.ProjectAdmissionVersion != got.ProjectAdmissionVersion:
		return unsafeSection("projectAdmissionVersion")
	case want.ProjectAdmissionMode != got.ProjectAdmissionMode:
		return unsafeSection("projectAdmissionMode")
	case !slices.Equal(want.EnabledProjectIDs, got.EnabledProjectIDs):
		return unsafeSection("enabledProjectIds")
	case !reflect.DeepEqual(want.Repositories, got.Repositories):
		return unsafeSection("repositories/projects")
	case want.Capacity != got.Capacity:
		return unsafeSection("capacity")
	case want.RepoKeeper != got.RepoKeeper:
		return unsafeSection("repoKeeper")
	}
	for name := range edits {
		switch name {
		case "capacity", "repoKeeper":
			if !sameYAML(extras(mappingValue(before, name), name), extras(mappingValue(after, name), name)) {
				return unsafeSection(name)
			}
		case "projects", "repositories":
			if err := verifyRows(before, after, name); err != nil {
				return err
			}
		}
	}
	if check := daemonSaveCheck.Load(); check != nil {
		if err := (*check)(data, out, want); err != nil {
			return fmt.Errorf("cannot safely save config: %w", err)
		}
	}
	return nil
}

// Keep extension nodes intact, including the entire git subtree and any
// fields nested beside the credential helper's known settings.
func extras(n *yaml.Node, name string) *yaml.Node {
	if n == nil || n.Kind != yaml.MappingNode {
		return nil
	}
	fields := map[string][]string{
		"capacity":         {"maxConcurrentSessions", "poolMaxDiskGb"},
		"repoKeeper":       {"enabled", "maxDiskGb", "fetchIntervalSeconds", "authorizationWindowSeconds"},
		"projects":         {"id", "repository", "repoUrl", "cloneStrategy"},
		"repositories":     {"id", "source", "projectId", "pathId", "primary", "cloneStrategy"},
		"credentialHelper": {"kind", "sshKeyPath", "envVarName"},
	}
	result := &yaml.Node{Kind: yaml.MappingNode}
	for i := 0; i < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if slices.Contains(fields[name], k.Value) {
			continue
		}
		if (name == "projects" || name == "repositories") && k.Value == "credentialHelper" {
			v = extras(v, k.Value)
			if v == nil {
				continue
			}
		}
		result.Content = append(result.Content, k, v)
	}
	if len(result.Content) == 0 {
		return nil
	}
	return result
}

func verifyRows(before, after *yaml.Node, name string) error {
	other := "projects"
	if name == "projects" {
		other = "repositories"
	}
	index := func(section string) (projectRows, error) {
		list := mappingValue(before, section)
		if list == nil {
			list = &yaml.Node{}
		}
		return indexProjectRows(list, section == "repositories")
	}
	rows, err := index(name)
	if err != nil {
		return err
	}
	mirror, err := index(other)
	if err != nil {
		return err
	}
	list := mappingValue(after, name)
	if list == nil {
		return nil
	}
	var wanted projectRows
	if name == "projects" {
		wanted, err = indexProjectRows(list, false)
		if err != nil {
			return err
		}
	}
	for _, row := range list.Content {
		id, key, err := rowIdentity(row, name == "repositories")
		if err != nil {
			return err
		}
		old := rows.byID[id]
		if old == nil {
			old = rows.byAddress[key]
		}
		if old == nil && name == "projects" {
			for addr, r := range rows.byAddress {
				if addr.source == key.source && wanted.byAddress[addr] == nil {
					old = r
				}
			}
		}
		source := name
		if old == nil {
			old = mirror.byAddress[key]
			source = other
		}
		prev := extras(old, source)
		if source == "projects" && name == "repositories" && prev != nil {
			deleteMappingKey(prev, "primary")
			deleteMappingKey(prev, "pathId")
			if len(prev.Content) == 0 {
				prev = nil
			}
		}
		if !sameYAML(prev, extras(row, name)) {
			return unsafeSection(name)
		}
	}
	return nil
}
