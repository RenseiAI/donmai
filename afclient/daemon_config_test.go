package afclient

import (
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestWriteDaemonYAML_PreservesFullShape is the regression test for the
// v0.4.1 follow-up: `rensei project allow <repo>` must NOT
// clobber unrelated top-level keys in daemon.yaml. The previous writer
// marshalled the partial DaemonYAML struct directly and dropped
// apiVersion / kind / machine / orchestrator / autoUpdate, leaving a file
// that the daemon refused to load on next read.
func TestWriteDaemonYAML_PreservesFullShape(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.yaml")

	original := `apiVersion: donmai.dev/v1
kind: LocalDaemon
machine:
  id: my-machine
  region: local
capacity:
  maxConcurrentSessions: 4
  maxVCpuPerSession: 2
  maxMemoryMbPerSession: 4096
  reservedForSystem:
    vCpu: 2
    memoryMb: 8192
orchestrator:
  url: https://platform.example.com
  authToken: rsk_live_xxx
autoUpdate:
  channel: stable
  schedule: nightly
  drainTimeoutSeconds: 600
projects:
  - id: existing
    repository: github.com/old/proj
`
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}

	cfg, err := ReadDaemonYAML(path)
	if err != nil {
		t.Fatalf("ReadDaemonYAML: %v", err)
	}
	cfg.AddOrUpdateProject(ProjectEntry{
		RepoURL: "github.com/foo/bar",
	})
	if err := WriteDaemonYAML(path, cfg); err != nil {
		t.Fatalf("WriteDaemonYAML: %v", err)
	}

	out, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read written: %v", err)
	}
	got := string(out)
	for _, want := range []string{
		"apiVersion: donmai.dev/v1",
		"kind: LocalDaemon",
		"id: my-machine",
		"region: local",
		"maxVCpuPerSession: 2",
		"reservedForSystem:",
		"url: https://platform.example.com",
		"authToken: rsk_live_xxx",
		"channel: stable",
		"schedule: nightly",
		"drainTimeoutSeconds: 600",
		"github.com/foo/bar",
		"github.com/old/proj",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("written daemon.yaml missing %q:\n%s", want, got)
		}
	}
}

// TestWriteDaemonYAML_FreshFileEmitsCanonicalKeys covers the no-pre-existing-
// file path: the writer is allowed to emit a brand new daemon.yaml that uses
// the canonical `repository` key (not the legacy `repoUrl`).
func TestWriteDaemonYAML_FreshFileEmitsCanonicalKeys(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.yaml")
	cfg := &DaemonYAML{
		Projects: []ProjectEntry{{RepoURL: "github.com/foo/bar"}},
	}
	if err := WriteDaemonYAML(path, cfg); err != nil {
		t.Fatalf("WriteDaemonYAML: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	got := string(raw)
	if !strings.Contains(got, "repository:") {
		t.Errorf("missing canonical repository key:\n%s", got)
	}
	if strings.Contains(got, "repoUrl:") {
		t.Errorf("legacy repoUrl key emitted:\n%s", got)
	}
}

// TestWriteDaemonYAML_StableYAMLShape parses the written file as yaml and
// asserts the top-level keys appear in a sane order (no panic, valid yaml).
func TestWriteDaemonYAML_StableYAMLShape(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.yaml")
	cfg := &DaemonYAML{Projects: []ProjectEntry{{RepoURL: "github.com/a/b"}}}
	if err := WriteDaemonYAML(path, cfg); err != nil {
		t.Fatalf("write: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var node yaml.Node
	if err := yaml.Unmarshal(data, &node); err != nil {
		t.Fatalf("invalid yaml: %v\n%s", err, data)
	}
}

// TestWriteDaemonYAML_PopulatesProjectID confirms that a project entry written
// without an explicit ID gets a derived id, satisfying the daemon reader's
// `projects[i].id is required` validation.
func TestWriteDaemonYAML_PopulatesProjectID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.yaml")
	cfg := &DaemonYAML{
		Projects: []ProjectEntry{
			{RepoURL: "github.com/foo/bar"},
			{RepoURL: "https://github.com/foo/baz.git"},
			{RepoURL: "git@github.com:foo/qux.git"},
		},
	}
	if err := WriteDaemonYAML(path, cfg); err != nil {
		t.Fatalf("WriteDaemonYAML: %v", err)
	}
	loaded, err := ReadDaemonYAML(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	wants := []string{"foo-bar", "foo-baz", "foo-qux"}
	if len(loaded.Projects) != len(wants) {
		t.Fatalf("Projects = %d, want %d", len(loaded.Projects), len(wants))
	}
	for i, want := range wants {
		if loaded.Projects[i].ID != want {
			t.Errorf("Projects[%d].ID = %q, want %q", i, loaded.Projects[i].ID, want)
		}
	}
}

// TestWriteDaemonYAML_PreservesExistingProjectID covers the upsert path
// with an explicit id: the existing id must not be overwritten by the
// derive-default path.
func TestWriteDaemonYAML_PreservesExistingProjectID(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.yaml")
	cfg := &DaemonYAML{
		Projects: []ProjectEntry{
			{ID: "explicit-id", RepoURL: "github.com/foo/bar"},
		},
	}
	if err := WriteDaemonYAML(path, cfg); err != nil {
		t.Fatalf("WriteDaemonYAML: %v", err)
	}
	loaded, err := ReadDaemonYAML(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if got := loaded.Projects[0].ID; got != "explicit-id" {
		t.Errorf("Projects[0].ID = %q, want explicit-id", got)
	}
}

// TestDeriveProjectID covers the URL-shape heuristic.
func TestDeriveProjectID(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in, want string
	}{
		{"github.com/foo/bar", "foo-bar"},
		{"https://github.com/foo/bar", "foo-bar"},
		{"https://github.com/foo/bar.git", "foo-bar"},
		{"git@github.com:foo/bar.git", "foo-bar"},
		{"BAR", "bar"},
		{"", "project"},
		{"https://example.com/My_Repo.Name", "example-com-my-repo-name"},
	}
	for _, c := range cases {
		if got := DeriveProjectID(c.in); got != c.want {
			t.Errorf("DeriveProjectID(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestDaemonYAML_ProjectAdmissionIsIndependentOfRepositories(t *testing.T) {
	cfg := &DaemonYAML{
		ProjectAdmissionVersion: ProjectAdmissionVersionV2,
		EnabledProjectIDs:       []string{},
		Projects: []ProjectEntry{
			{ID: "alpha", RepoURL: "example.com/acme/one"},
			{ID: "alpha", RepoURL: "example.com/acme/two"},
		},
	}
	if cfg.IsProjectEnabled("alpha") {
		t.Fatal("repository resources must not imply admission in an explicit v2 config")
	}
	cfg.EnableProject("alpha")
	if !cfg.IsProjectEnabled("alpha") {
		t.Fatal("EnableProject did not admit alpha")
	}
	cfg.DisableProject("alpha")
	if cfg.IsProjectEnabled("alpha") {
		t.Fatal("DisableProject did not remove alpha")
	}
	if len(cfg.Repositories) != 2 {
		t.Fatalf("DisableProject removed repository resources: %+v", cfg.Repositories)
	}
	if len(cfg.Projects) != 0 {
		t.Fatalf("disabled project leaked into legacy projection: %+v", cfg.Projects)
	}
}

func TestReadDaemonYAML_MigratesLegacyRepositoryProjects(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	if err := os.WriteFile(path, []byte("projects:\n  - id: alpha\n    repository: example.com/acme/alpha\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	cfg, err := ReadDaemonYAML(path)
	if err != nil {
		t.Fatalf("ReadDaemonYAML: %v", err)
	}
	if !cfg.IsProjectEnabled("alpha") {
		t.Fatalf("EnabledProjectIDs = %v, want legacy alpha migrated", cfg.EnabledProjectIDs)
	}
}

// TestWriteDaemonYAML_DoesNotDuplicateProjects confirms upserting an existing
// project rewrites in-place rather than appending.
func TestWriteDaemonYAML_DoesNotDuplicateProjects(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.yaml")

	original := `machine:
  id: m
orchestrator:
  url: https://platform.example.com
projects:
  - id: bar
    repository: github.com/foo/bar
`
	if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadDaemonYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AddOrUpdateProject(ProjectEntry{
		RepoURL: "github.com/foo/bar",
	})
	if err := WriteDaemonYAML(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := ReadDaemonYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Projects) != 1 {
		t.Errorf("Projects = %d, want 1", len(loaded.Projects))
	}
	if loaded.Projects[0].RepoURL != "github.com/foo/bar" {
		t.Errorf("RepoURL not preserved: %q", loaded.Projects[0].RepoURL)
	}
}

func TestWriteDaemonYAMLRepositoryPathIDRoundTrips(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	cfg := &DaemonYAML{
		ProjectAdmissionVersion: ProjectAdmissionVersionV2,
		EnabledProjectIDs:       []string{"project-1"},
		Repositories: []RepositoryEntry{{
			ID:        "repository-row-123",
			PathID:    "github:acme/widgets",
			ProjectID: "project-1",
			Source:    "https://example.test/acme/widgets.git",
		}},
	}
	if err := WriteDaemonYAML(path, cfg); err != nil {
		t.Fatalf("WriteDaemonYAML: %v", err)
	}
	loaded, err := ReadDaemonYAML(path)
	if err != nil {
		t.Fatalf("ReadDaemonYAML: %v", err)
	}
	if len(loaded.Repositories) != 1 {
		t.Fatalf("Repositories = %d, want 1", len(loaded.Repositories))
	}
	if got := loaded.Repositories[0].PathID; got != "github:acme/widgets" {
		t.Errorf("Repositories[0].PathID = %q, want github:acme/widgets", got)
	}
}

func TestWriteDaemonYAMLWithCapacity_ExplicitZero(t *testing.T) {
	cases := []struct{ name, seed string }{
		{"fresh", ""},
		{"omitted", "unknown: retained\n"},
		{"null", "capacity: null\nunknown: retained\n"},
		{"positive", "capacity: {maxConcurrentSessions: 3, maxVCpuPerSession: 6}\nunknown: retained\n"},
		{"merge", "defaults: &defaults {maxConcurrentSessions: 3, maxVCpuPerSession: 6}\ncapacity: {<<: *defaults}\nunknown: retained\n"},
		{"alias", "defaults: &defaults {maxConcurrentSessions: 3, maxVCpuPerSession: 6}\ncapacity: *defaults\nunknown: retained\n"},
	}
	for _, key := range []string{"capacity.maxConcurrentSessions", "capacity.poolMaxDiskGb"} {
		for _, tc := range cases {
			t.Run(key+"/"+tc.name, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "daemon.yaml")
				if tc.seed != "" {
					if err := os.WriteFile(path, []byte(tc.seed), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				cfg, err := ReadDaemonYAML(path)
				if err != nil {
					t.Fatal(err)
				}
				err = WriteDaemonYAMLWithCapacity(path, cfg, key, 0)
				if tc.name == "merge" || tc.name == "alias" {
					requireRefusal(t, path, tc.seed, "capacity", err)
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var decoded map[string]any
				if err := yaml.Unmarshal(data, &decoded); err != nil {
					t.Fatal(err)
				}
				capacity, ok := decoded["capacity"].(map[string]any)
				if !ok {
					t.Fatalf("capacity missing: %s", data)
				}
				if v, exists := capacity[strings.TrimPrefix(key, "capacity.")]; !exists || v != 0 {
					t.Fatalf("explicit zero missing: %s", data)
				}
				if strings.Contains(tc.seed, "unknown") && decoded["unknown"] != "retained" {
					t.Fatalf("unknown lost: %s", data)
				}
				if strings.Contains(tc.seed, "maxVCpu") && capacity["maxVCpuPerSession"] != 6 {
					t.Fatalf("capacity unknown lost: %s", data)
				}
				if strings.Contains(tc.seed, "defaults:") && decoded["defaults"].(map[string]any)["maxConcurrentSessions"] != 3 {
					t.Fatalf("shared anchor changed: %s", data)
				}
			})
		}
	}
}

func TestWriteDaemonYAMLWithCapacity_ValidationBeforeWrite(t *testing.T) {
	for _, tc := range []struct {
		key       string
		value     int
		nilConfig bool
	}{
		{"capacity.maxConcurrentSessions", -1, false}, {"capacity.poolMaxDiskGb", -1, false}, {"capacity.maxVCpuPerSession", 0, false}, {"maxConcurrentSessions", 0, false}, {"capacity.maxConcurrentSessions", 0, true},
	} {
		t.Run(tc.key+"/"+strconv.Itoa(tc.value)+"/"+strconv.FormatBool(tc.nilConfig), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "not-created", "daemon.yaml")
			cfg := &DaemonYAML{}
			if tc.nilConfig {
				cfg = nil
			}
			if err := WriteDaemonYAMLWithCapacity(path, cfg, tc.key, tc.value); err == nil {
				t.Fatal("invalid intent accepted")
			}
			if _, err := os.Stat(filepath.Dir(path)); !os.IsNotExist(err) {
				t.Fatalf("invalid write created directory: %v", err)
			}
		})
	}
}

func TestWriteDaemonYAML_GenericCapacityOmissionPreserved(t *testing.T) {
	for _, seed := range []string{"unknown: retained\n", "capacity: null\n", "capacity: {maxConcurrentSessions: null}\n"} {
		t.Run(seed, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := ReadDaemonYAML(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Capacity.PoolMaxDiskGb = 9
			if err := WriteDaemonYAML(path, cfg); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			var decoded map[string]any
			if err := yaml.Unmarshal(data, &decoded); err != nil {
				t.Fatal(err)
			}
			capacity := decoded["capacity"].(map[string]any)
			if value, exists := capacity["maxConcurrentSessions"]; exists && value != nil {
				t.Fatalf("unrelated write authored limit: %s", data)
			}
			if capacity["poolMaxDiskGb"] != 9 {
				t.Fatalf("disk write missing: %s", data)
			}
		})
	}
}

func TestWriteDaemonYAMLWithCapacity_Anchors(t *testing.T) {
	cases := []struct {
		name, seed string
	}{
		{name: "owned_scalar", seed: "capacity: {maxConcurrentSessions: &limit 3, maxVCpuPerSession: 6}\nobserver: {limit: *limit}\n"},
		{name: "borrowed_scalar", seed: "defaults: {limit: &limit 3}\ncapacity: {maxConcurrentSessions: *limit, maxVCpuPerSession: 6}\nobserver: {limit: *limit}\n"},
		{name: "owned_capacity_mapping", seed: "capacity: &limits {maxConcurrentSessions: 3, maxVCpuPerSession: 6}\nobserver: *limits\n"},
		{name: "borrowed_capacity_mapping", seed: "defaults: &limits {maxConcurrentSessions: 3, maxVCpuPerSession: 6}\ncapacity: *limits\nobserver: *limits\n"},
		{name: "owned_scalar_in_owned_mapping", seed: "capacity: &limits {maxConcurrentSessions: &limit 3, maxVCpuPerSession: 6}\nobserver: {limit: *limit}\nother: *limits\n"},
	}
	for _, key := range []string{"capacity.maxConcurrentSessions", "capacity.poolMaxDiskGb"} {
		field := strings.TrimPrefix(key, "capacity.")
		for _, value := range []int{0, 5} {
			for _, tc := range cases {
				t.Run(key+"/"+tc.name+"/"+strconv.Itoa(value), func(t *testing.T) {
					path := filepath.Join(t.TempDir(), "daemon.yaml")
					seed := strings.ReplaceAll(tc.seed, "maxConcurrentSessions", field) + "unknown: retained\n"
					if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
						t.Fatal(err)
					}
					cfg, err := ReadDaemonYAML(path)
					if err != nil {
						t.Fatal(err)
					}
					err = WriteDaemonYAMLWithCapacity(path, cfg, key, value)
					requireRefusal(t, path, seed, "capacity", err)
				})
			}
		}
	}
}

// A capacity edit changes one value and leaves the project sections as they
// are, whichever valid form they have.
func TestWriteDaemonYAMLWithCapacity_ProjectSections(t *testing.T) {
	for _, tc := range []struct{ name, projects string }{
		{"empty lists left out", "projectAdmissionVersion: 2\nprojectAdmissionMode: all-routed\n"},
		{"default mode written out", "projectAdmissionVersion: 2\nprojectAdmissionMode: enumerated\nenabledProjectIds: [p2, p1]\n"},
		{"repositories without projects", "projectAdmissionVersion: 2\nenabledProjectIds: [p1]\nrepositories:\n  - projectId: p1\n    repository: https://github.com/example/repo\n"},
		{"older project without id", "projects:\n  - repoUrl: github.com/example/repo\n"},
		{"project with a git helper", "projects:\n  - id: p1\n    repository: github.com/example/repo\n    git:\n      credentialHelper: helper\n"},
	} {
		for _, key := range []string{"capacity.maxConcurrentSessions", "capacity.poolMaxDiskGb", "repoKeeper.maxDiskGb"} {
			t.Run(tc.name+"/"+key, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "daemon.yaml")
				before := "machine:\n  id: host-a\ncapacity:\n  poolMaxDiskGb: 7\n  other: kept\nrepoKeeper:\n  maxDiskGb: 7\n" + tc.projects
				if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
					t.Fatal(err)
				}
				cfg, err := ReadDaemonYAML(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := WriteDaemonYAMLWithCapacity(path, cfg, key, 0); err != nil {
					t.Fatal(err)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var want, got map[string]any
				if err := errors.Join(yaml.Unmarshal([]byte(before), &want), yaml.Unmarshal(raw, &got)); err != nil {
					t.Fatal(err)
				}
				block, field, _ := strings.Cut(key, ".")
				want[block].(map[string]any)[field] = 0
				if !reflect.DeepEqual(got, want) {
					t.Errorf("saved %v, want %v", got, want)
				}
			})
		}
	}
}

// The two definitions differ only as text, so comparing values cannot tell
// which one an alias took after the save.
func TestWriteDaemonYAML_RefusesRepeatedAnchorInProjects(t *testing.T) {
	const before = "first: &n 01\nprojects: [{id: &n 1, repository: github.com/example/repo}]\nmachine: {id: *n}\ncapacity: {poolMaxDiskGb: 7}\n"
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadDaemonYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = WriteDaemonYAML(path, cfg); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != before {
		t.Fatalf("save: %v %s", err, data)
	}
	if err = WriteDaemonYAMLWithCapacity(path, cfg, "capacity.poolMaxDiskGb", 9); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != strings.Replace(before, "Gb: 7", "Gb: 9", 1) {
		t.Fatalf("set: %v %s", err, data)
	}
}

func requireRefusal(t *testing.T, path, seed, section string, err error) {
	t.Helper()
	data, readErr := os.ReadFile(path)
	if err == nil || !strings.Contains(err.Error(), section) || !strings.Contains(err.Error(), "please write this entry out") || readErr != nil || string(data) != seed {
		t.Fatalf("expected unchanged refusal for %s: %v, %s", section, err, data)
	}
}

func TestWriteDaemonYAML_AnchoredCapacityOmission(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	seed := "capacity: {maxConcurrentSessions: &limit 3, maxVCpuPerSession: 6}\nobserver: {limit: *limit}\n"
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadDaemonYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Capacity.MaxConcurrentSessions = 0
	cfg.Capacity.PoolMaxDiskGb = 9
	requireRefusal(t, path, seed, "capacity", WriteDaemonYAML(path, cfg))
}

func TestPartialHostSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	seed := "capacity: {maxConcurrentSessions: 3, poolMaxDiskGb: 4}\nrepoKeeper: {enabled: yes, maxDiskGb: 50.0, fetchIntervalSeconds: 20}\n"
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := DaemonYAML{Capacity: CapacityConfig{PoolMaxDiskGb: 9}, RepoKeeper: RepoKeeperYAML{FetchIntervalSeconds: 30}}
	if err := WriteDaemonYAML(path, &cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != strings.NewReplacer("Gb: 4", "Gb: 9", "Seconds: 20", "Seconds: 30").Replace(seed) {
		t.Fatalf("%v %s", err, data)
	}
}

// slogWarningCapture holds the log output emitted through the default
// slog logger while a test runs. warnOnceRetiredCloneStrategy logs via
// the package-level slog.Warn, so tests swap the default handler.
type slogWarningCapture struct {
	buf *bytes.Buffer
}

func (c *slogWarningCapture) text() string { return c.buf.String() }

func (c *slogWarningCapture) count() int {
	return bytes.Count(c.buf.Bytes(), []byte(retiredCloneStrategyWarning))
}

// captureSlogWarnings swaps the default slog logger for a text handler over
// a buffer and restores it when the test ends. It also re-arms the
// once-per-process retired-key notice so each test observes the emission
// in isolation from read order.
func captureSlogWarnings(t *testing.T) *slogWarningCapture {
	t.Helper()
	ResetRetiredCloneStrategyWarningForTest()
	capture := &slogWarningCapture{buf: &bytes.Buffer{}}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(capture.buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return capture
}

// TestReadDaemonYAML_RetiredCloneStrategyKeyLoadsWithOneWarning is the
// retirement test for the dead per-repository clone override: a file that
// still carries the key on many entries loads successfully, the value is
// ignored (the typed schema no longer models it), and exactly one deprecation warning is logged per process no matter how
// many entries carry the key or how often the file is read.
func TestReadDaemonYAML_RetiredCloneStrategyKeyLoadsWithOneWarning(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.yaml")
	body := []byte(`machine:
  id: m
orchestrator:
  url: https://platform.example.com
projects:
  - id: one
    repository: github.com/foo/one
    cloneStrategy: shallow
  - id: two
    repository: github.com/foo/two
    cloneStrategy: full
repositories:
  - id: repo-one
    projectId: one
    source: github.com/foo/one
    cloneStrategy: shallow
`)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	warnings := captureSlogWarnings(t)
	cfg, err := ReadDaemonYAML(path)
	if err != nil {
		t.Fatalf("ReadDaemonYAML with retired key: %v", err)
	}
	if len(cfg.Projects) != 2 {
		t.Fatalf("Projects = %d, want 2 (retired key must not drop entries)", len(cfg.Projects))
	}
	if got := warnings.count(); got != 1 {
		t.Fatalf("deprecation warnings = %d, want exactly 1", got)
	}
	if !strings.Contains(warnings.text(), "cloneStrategy") {
		t.Errorf("warning should name the retired key, got:\n%s", warnings.text())
	}
	// An unchanged section keeps even retired keys.
	if err := WriteDaemonYAML(path, cfg); err != nil {
		t.Fatalf("WriteDaemonYAML: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, body) {
		t.Errorf("unchanged sections rewritten:\n%s", raw)
	}
	// Editing projects retires the key only in that section.
	cfg.Projects[0].CredentialHelper = &CredentialHelper{Kind: CredentialHelperGH}
	if err := WriteDaemonYAML(path, cfg); err != nil {
		t.Fatal(err)
	}
	if raw, err = os.ReadFile(path); err != nil || bytes.Count(raw, []byte("cloneStrategy")) != 1 {
		t.Fatalf("%v %s", err, raw)
	}
	// The untouched repository still triggers the warning.
	remaining := captureSlogWarnings(t)
	if _, err := ReadDaemonYAML(path); err != nil {
		t.Fatalf("ReadDaemonYAML after rewrite: %v", err)
	}
	if got := remaining.count(); got != 1 {
		t.Errorf("warnings on remaining key = %d, want 1", got)
	}
}

// TestReadDaemonYAML_NoRetiredCloneStrategyKeyIsQuiet pins the other half:
// a file without the retired key loads with no deprecation warning.
func TestReadDaemonYAML_NoRetiredCloneStrategyKeyIsQuiet(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.yaml")
	body := []byte(`machine:
  id: m
orchestrator:
  url: https://platform.example.com
projects:
  - id: one
    repository: github.com/foo/one
`)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	warnings := captureSlogWarnings(t)
	if _, err := ReadDaemonYAML(path); err != nil {
		t.Fatalf("ReadDaemonYAML: %v", err)
	}
	if got := warnings.count(); got != 0 {
		t.Errorf("warnings = %d, want 0", got)
	}
}

// TestReadDaemonYAML_RetiredCloneStrategyWarnsOncePerProcess proves the
// deprecation notice fires at most once per process no matter how many
// times the config is read, and that the single emission names the file
// and the count of affected entries.
func TestReadDaemonYAML_RetiredCloneStrategyWarnsOncePerProcess(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.yaml")
	body := []byte(`machine:
  id: m
orchestrator:
  url: https://platform.example.com
projects:
  - id: one
    repository: github.com/foo/one
    cloneStrategy: shallow
  - id: two
    repository: github.com/foo/two
    cloneStrategy: full
repositories:
  - id: repo-one
    projectId: one
    source: github.com/foo/one
    cloneStrategy: shallow
`)
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	warnings := captureSlogWarnings(t)
	for i := 0; i < 5; i++ {
		if _, err := ReadDaemonYAML(path); err != nil {
			t.Fatalf("ReadDaemonYAML #%d: %v", i, err)
		}
	}
	if got := warnings.count(); got != 1 {
		t.Fatalf("deprecation warnings across 5 reads = %d, want exactly 1", got)
	}
	text := warnings.text()
	if !strings.Contains(text, path) {
		t.Errorf("warning should name the file %q, got:\n%s", path, text)
	}
	if !strings.Contains(text, "entries=3") {
		t.Errorf("warning should report the entry count (entries=3), got:\n%s", text)
	}
	// A second file with the key still warns only once per process: the
	// first emission already fired above.
	other := filepath.Join(dir, "daemon-other.yaml")
	if err := os.WriteFile(other, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadDaemonYAML(other); err != nil {
		t.Fatalf("ReadDaemonYAML(other): %v", err)
	}
	if got := warnings.count(); got != 1 {
		t.Errorf("deprecation warnings after second file = %d, want still 1", got)
	}
}

func TestSaveAmbiguousRows(t *testing.T) {
	for _, seed := range []string{
		"projects: [{id: p, repository: a}, {id: p, repository: A.git}]",
		"repositories: [{id: r, projectId: p, source: a}, {id: r, projectId: p, source: b}]",
		"repositories: [{id: r, projectId: p, source: a}, {id: s, projectId: p, source: A.git}]",
	} {
		path := filepath.Join(t.TempDir(), "daemon.yaml")
		if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := ReadDaemonYAML(path)
		if err != nil {
			t.Fatal(err)
		}
		cfg.EnableProject("p")
		err = WriteDaemonYAML(path, cfg)
		data, readErr := os.ReadFile(path)
		if err == nil || !strings.Contains(err.Error(), "ambiguous") || readErr != nil || string(data) != seed {
			t.Errorf("expected ambiguity and unchanged file, got %v, %q", err, data)
		}
	}
}

func TestSaveProjectRowFields(t *testing.T) {
	for _, tc := range []struct {
		name, fields string
	}{
		{"local", "credentialHelper: {kind: gh}"},
		{"merged", "<<: {credentialHelper: {kind: gh}}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			seed := "projectAdmissionVersion: 2\nrepositories:\n  - id: stable\n    projectId: p\n    source: old\n    primary: yes # keep\n    extra: kept\n    " + tc.fields + "\n"
			if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := ReadDaemonYAML(path)
			if err != nil {
				t.Fatal(err)
			}
			cfg.Repositories[0].Source = "new"
			cfg.Repositories[0].CredentialHelper = nil
			err = WriteDaemonYAML(path, cfg)
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.name == "merged" {
				requireRefusal(t, path, seed, "repositories", err)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Contains(data, []byte("primary: yes # keep")) || !bytes.Contains(data, []byte("extra: kept")) || !bytes.Contains(data, []byte("source: new")) || bytes.Contains(data, []byte("credentialHelper")) {
				t.Errorf("unexpected edit: %s", data)
			}
		})
	}
}

func TestSaveKeeperFields(t *testing.T) {
	for _, action := range []string{"ordinary", "explicit", "alias", "coupled"} {
		t.Run(action, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			seed := "repoKeeper:\n  enabled: yes # switch\n  maxDiskGb: 50.0 # limit\n  authorizationWindowSeconds: 60 # window\n  fetchIntervalSeconds: 20\n"
			switch action {
			case "alias":
				seed = "base: &base {enabled: on, extra: kept, fetchIntervalSeconds: 20}\nrepoKeeper: *base\n"
			case "coupled":
				seed = "repoKeeper: {fetchIntervalSeconds: &seconds 20}\nprojects: [{id: p, repository: a, extra: *seconds, <<: {cloneStrategy: full}}]\n"
			}
			if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := ReadDaemonYAML(path)
			if err != nil {
				t.Fatal(err)
			}
			if action == "ordinary" {
				cfg.RepoKeeper.FetchIntervalSeconds = 30
				err = WriteDaemonYAML(path, cfg)
			} else {
				if action == "explicit" {
					cfg.Capacity.PoolMaxDiskGb = 42
					cfg.RepoKeeper.MaxDiskGb = 9
				}
				err = WriteDaemonYAMLWithCapacity(path, cfg, "repoKeeper.fetchIntervalSeconds", 30)
			}
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if action == "coupled" || action == "alias" {
				requireRefusal(t, path, seed, "repoKeeper", err)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := ReadDaemonYAML(path)
			if err != nil {
				t.Fatal(err)
			}
			if got.RepoKeeper.FetchIntervalSeconds != 30 || !got.RepoKeeper.Enabled || got.Capacity.PoolMaxDiskGb != 0 {
				t.Errorf("wrong edit: %s", data)
			}
			for _, line := range []string{"enabled: yes # switch", "maxDiskGb: 50.0 # limit", "authorizationWindowSeconds: 60 # window"} {
				if !bytes.Contains(data, []byte(line)) {
					t.Errorf("missing %s", line)
				}
			}
		})
	}
}

func TestLegacyProjectWarning(t *testing.T) {
	warnings := captureSlogWarnings(t)
	var entry ProjectEntry
	if err := yaml.Unmarshal([]byte("repoUrl: a"), &entry); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warnings.text(), "use 'repository' instead") || strings.Contains(warnings.text(), "next write") {
		t.Errorf("unexpected advice: %s", warnings.text())
	}
}

func TestSaveAuthoredOrder(t *testing.T) {
	const seed = `projectAdmissionVersion: 2
repoKeeper: {enabled: off}
enabledProjectIds: &ids [' z ', p] # order
observer: *ids
repositories:
  - {id: last, projectId: z, source: z, git: &settings {sshKey: shared}}
  - {id: first, projectId: p, source: p, git: *settings}
`
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadDaemonYAML(path)
	if err != nil {
		t.Fatal(err)
	}
	if err = WriteDaemonYAMLWithCapacity(path, cfg, "repoKeeper.enabled", 0); err != nil {
		t.Fatal(err)
	}
	cfg.SetProjectAdmissionMode("all-routed")
	if err = WriteDaemonYAML(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{"enabled: off", "&ids [' z ', p] # order", "observer: *ids", "git: &settings", "git: *settings", "projectAdmissionMode: all-routed"} {
		if !bytes.Contains(data, []byte(fragment)) {
			t.Errorf("missing %q in %s", fragment, data)
		}
	}
}

func TestSaveSectionBoundaries(t *testing.T) {
	for _, seed := range []string{"{extra: retained}\n", "extra: retained\n...\n", "&key capacity: {}\n", "capacity: {extra: {x: &v 1}}\n", "capacity: {extra: {<<: {x: 1}}}\n"} {
		path := filepath.Join(t.TempDir(), "daemon.yaml")
		if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
			t.Fatal(err)
		}
		err := WriteDaemonYAMLWithCapacity(path, &DaemonYAML{}, "capacity.maxConcurrentSessions", 0)
		data, readErr := os.ReadFile(path)
		if err == nil || readErr != nil || string(data) != seed {
			t.Errorf("expected refusal for %q, got %v %s", seed, err, data)
		}
	}
}

func TestSaveProjectMove(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	const seed = "projects: [{repoUrl: p, git: {sshKey: 001}, extra: 002, credentialHelper: {kind: gh, opaque: 003}}]\n"
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := ReadDaemonYAML(path)
	if err != nil || cfg.Projects[0].ID != "" {
		t.Fatalf("reader changed ID: %v %+v", err, cfg)
	}
	cfg.DisableProject("p")
	if err = WriteDaemonYAML(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || bytes.Contains(data, []byte("repoUrl")) || !bytes.Contains(data, []byte("source: p")) {
		t.Fatalf("%v %s", err, data)
	}
	cfg.EnableProject("p")
	if err = WriteDaemonYAML(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"sshKey: 001", "extra: 002", "opaque: 003"} {
		if bytes.Count(data, []byte(field)) != 2 {
			t.Errorf("lost %s in %s", field, data)
		}
	}
}

func TestSaveLegacySettings(t *testing.T) {
	const seed = "projectAdmissionVersion: 2\nenabledProjectIds: [a]\nrepositories: [{id: 001, projectId: a, source: a}]\nprojectAdmissionMode: all-routed\n"
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	if err := os.WriteFile(path, []byte(seed+"projects: [{id: p, repository: p}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := DaemonYAML{Projects: []ProjectEntry{{RepoURL: "q"}}}
	if err := WriteDaemonYAML(path, &cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || !bytes.HasPrefix(data, []byte(seed)) || !bytes.Contains(data, []byte("id: q")) {
		t.Fatalf("%v %s", err, data)
	}
}

func TestRejectWrongHostResult(t *testing.T) {
	const seed = "projectAdmissionVersion: 2\nenabledProjectIds: [a]\nprojectAdmissionMode: all-routed\ncapacity: {maxConcurrentSessions: 0, extra: 001}\nnote: kept\nrepositories: [{id: 001, projectId: a, source: x/a, primary: true, git: {sshKey: ga}, credentialHelper: {kind: gh}, extra: 001}]\n"
	for _, tc := range []struct{ name, section, from, to string }{
		{"missing", "repositories", strings.Split(seed, "repositories: ")[1], "[]\n"},
		{"git", "repositories", "sshKey: ga", "sshKey: gb"},
		{"id", "repositories", "id: 001", "id: 1"},
		{"enabled", "enabledProjectIds", "[a]", "[a,b]"},
		{"consent", "projectAdmissionMode", "all-routed", "all-routed"},
		{"unknown", "repositories", ", extra: 001}]", "}]"},
		{"spelling", "capacity", "extra: 001", "extra: 1"},
		{"primary", "repositories", "primary: true", "primary: false"},
		{"pause", "capacity", "maxConcurrentSessions: 0, ", ""},
		{"helper", "repositories", "kind: gh", "kind: ssh"},
		{"untouched", "note", "kept", "lost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg DaemonYAML
			if err := yaml.Unmarshal([]byte(seed), &cfg); err != nil {
				t.Fatal(err)
			}
			edits := sectionEdits{"repositories": nil, "capacity": nil, "enabledProjectIds": nil, "projectAdmissionMode": nil}
			if tc.name == "consent" {
				cfg.SetProjectAdmissionMode("enumerated")
			}
			err := edits.verify([]byte(seed), []byte(strings.Replace(seed, tc.from, tc.to, 1)), &cfg, nil)
			if err == nil || !strings.Contains(err.Error(), tc.section) || !strings.Contains(err.Error(), "please write this entry out") {
				t.Fatalf("wrong result accepted or misdiagnosed: %v", err)
			}
		})
	}
}

func TestRejectWrongHostResultWithDecodeError(t *testing.T) {
	for _, tc := range []struct{ section, seed string }{
		{"repositories", "repositories: [{id: ra, projectId: a, source: x/a, git: nonsense}, {id: rb, projectId: b, source: x/b, git: {sshKey: kept}}]\n"},
		{"capacity", "capacity: {maxConcurrentScans: many, extra: kept}\n"},
	} {
		t.Run(tc.section, func(t *testing.T) {
			var cfg DaemonYAML
			if err := yaml.Unmarshal([]byte(tc.seed), &cfg); err != nil {
				t.Fatal(err)
			}
			out := strings.Replace(tc.seed, "kept", "lost", 1)
			err := sectionEdits{tc.section: nil}.verify([]byte(tc.seed), []byte(out), &cfg, nil)
			if err == nil || !strings.Contains(err.Error(), tc.section) {
				t.Fatalf("wrong result accepted or misdiagnosed: %v", err)
			}
		})
	}
}

func TestEditSetupYAML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "daemon.yaml")
	data := []byte("machine: {id: old, keep: true}\nlocalRuntime: {}\n")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	invalid := errors.New("invalid")
	err := EditSetupYAML(path, data, map[string]any{"machine.id": "new", "localRuntime": nil}, func([]byte) error { return invalid })
	got, readErr := os.ReadFile(path)
	if !errors.Is(err, invalid) || readErr != nil || !bytes.Equal(got, data) {
		t.Fatal("failed validation must leave the file untouched")
	}
}
