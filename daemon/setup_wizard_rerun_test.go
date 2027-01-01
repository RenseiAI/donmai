package daemon

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/RenseiAI/donmai/afclient"
)

const wizardSettings = `
apiVersion: donmai.dev/v1
kind: LocalDaemon
machine: {id: example, region: west, extension: yes} # keep
capacity: {maxConcurrentSessions: 0, maxConcurrentScans: 3, maxVCpuPerSession: 6,
  maxMemoryMbPerSession: 9024, reservedForSystem: {vCpu: 3, memoryMb: 2048}, poolMaxDiskGb: 22,
  seatBudget: {cpus: 2, memoryMb: 3000, ioWeight: 50, mode: enforced}, seatQoS: utility}
orchestrator: {url: https://example.invalid, authToken: '${WIZARD_TEST_VALUE}'}
projectAdmissionVersion: 2
projectAdmissionMode: all-routed
enabledProjectIds: [sample/repo, extra]
repositories: [{id: custom, projectId: sample/repo, source: https://github.com/sample/repo.git,
  primary: true, pathId: custom-path, credentialHelper: {extension: keep},
  git: {credentialHelper: cache, sshKey: /keys/test}}]
projects: [{id: sample/repo, repository: https://github.com/sample/repo.git, git: {credentialHelper: cache, sshKey: /keys/test},
  credentialHelper: {extension: keep}}]
extra: {nested: true}
autoUpdate: {channel: beta, schedule: manual, drainTimeoutSeconds: 45,
  scheduled: true, signers: [{san: example, sanRegex: ^example$, issuer: test}], trustRootPath: /trust,
  cdnBase: https://example.invalid/files, managedTrust: {enabled: true}}
observability: {logFormat: json, logPath: /logs, metricsPort: 9001}
observations:
  items: [{kind: quota, slot: example, harness: codex, disabled: true, guardPercent: 42}]
modelAccess:
  default:
    matrix: {example: {cli: {allowed: true, host: example, model: small, enforce: cost}}}
    authOrder: [cli]
  workloads: {test: {authOrder: [cli]}}
keepFailedWorktrees: true
maxToolOutputBytes: 12345
quotaProbeHomes: {codex: [/probe]}
workarea: {archiveRoot: /archive, diffStreamingThreshold: 43}
kit: {scanPaths: [/kits]}
repoKeeper: {enabled: true, maxDiskGb: 19, fetchIntervalSeconds: 33, authorizationWindowSeconds: 77}
usagePing: {enabled: true, installationId: '0123456789abcdef0123456789abcdef', endpoint: https://example.invalid/count}
sessionScratch: {derive: false}
trust: {mode: attested, issuerSet: [example], actor: tester}
harness: {antigravity: {binaryPath: /bin/example, usageReadIntervalSeconds: 600}}
sessionConversation: {maxInheritanceDepth: 3, retentionDays: 12}
sessionShim: {enableAdoption: true, enableOwnership: true, enableHeadlessOwnership: true}
`

func checkWizardFixture(t *testing.T, v reflect.Value, path string, local bool) {
	t.Helper()
	for i := 0; i < v.NumField(); i++ {
		f := v.Type().Field(i)
		if !f.IsExported() || f.Tag.Get("yaml") == "-" {
			continue
		}
		key := path + "." + f.Name
		field := v.Field(i)
		if key == "Config.Capacity.MaxConcurrentSessions" || key == "Config.LocalRuntime" && !local || key == "Config.LocalRuntime.ModelCatalogRevision" || key == "Config.Orchestrator.AuthToken" && local {
			continue
		}
		if field.IsZero() || (field.Kind() == reflect.Slice || field.Kind() == reflect.Map) && field.Len() == 0 {
			t.Errorf("empty wizard fixture field %s", key)
			continue
		}
		if field.Kind() == reflect.Slice {
			field = field.Index(0)
		}
		if field = reflect.Indirect(field); field.Kind() == reflect.Struct {
			checkWizardFixture(t, field, key, local)
		}
	}
}

func TestWizardSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("WIZARD_TEST_VALUE", "resolved-marker")
	enter := strings.Repeat("\n", 24)
	local := wizardLocalSettings()
	legacy := strings.Replace(wizardSettings, "https://example.invalid, authToken: '${WIZARD_TEST_VALUE}'", "file:///queue", 1)
	older := strings.Replace(local, "v2", "v1", 1)
	withoutRepo := func(src string) string {
		before, row, found := strings.Cut(src, "  repositories: [")
		_, after, end := strings.Cut(row, "\n")
		if !found || !end {
			t.Fatal("missing local repository fixture")
		}
		return before + after
	}
	complete := enter[:11] + "sample/repo" + enter[:10] + "y\n"
	commented := func(source string) string {
		return strings.Replace(source, "[sample/repo, extra]", "\n  - ' sample/repo ' # source\n  - ' extra ' # retained", 1)
	}
	sparse := strings.Replace(wizardSettings, "channel: beta, ", "", 1)
	prefix := enter[:7]
	for _, tc := range []struct{ name, source, input string }{
		{"remote", wizardSettings, enter},
		{"implicit", sparse, enter},
		{"explicit", sparse, enter[:14] + " stable " + enter},
		{"endpoint", strings.Replace(wizardSettings, "https://example.invalid/count", "' https://example.invalid/count '", 1), enter},
		{"machine", strings.Replace(wizardSettings, "id: example,", "id: ' example ',", 1), enter},
		{"regionSpaces", strings.Replace(wizardSettings, "region: west", "region: ' west '", 1), enter},
		{"admission", strings.Replace(wizardSettings, "all-routed", "All-Routed", 1), enter},
		{"channel", strings.Replace(wizardSettings, "channel: beta", "channel: 'beta'", 1), enter},
		{"schedule", strings.Replace(wizardSettings, "schedule: manual", "schedule: 'manual'", 1), enter},
		{"cores", strings.Replace(wizardSettings, "vCpu: 3", "vCpu: 03", 1), enter},
		{"memory", strings.Replace(wizardSettings, "memoryMb: 2048", "memoryMb: 0x800", 1), enter},
		{"drain", strings.Replace(wizardSettings, "Seconds: 45", "Seconds: 045", 1), enter},
		{"ping", strings.Replace(wizardSettings, "usagePing: {enabled: true", "usagePing: {enabled: True", 1), enter},
		{"max", strings.Replace(wizardSettings, "Sessions: 0", "Sessions: 00", 1), enter},
		{"url", strings.Replace(wizardSettings, "url: https://example.invalid,", "url: 'https://example.invalid',", 1), enter},
		{"token", strings.Replace(wizardSettings, "authToken: '${WIZARD_TEST_VALUE}'", "authToken: ' ${WIZARD_TEST_VALUE} '", 1), enter},
		{"profile", strings.Replace(local, "harness: codex", "harness: 'codex'", 1), enter},
		{"repository", strings.Replace(local, "ownerRepo: sample/repo", "ownerRepo: 'sample/repo'", 1), enter},
		{"labelQuoted", strings.Replace(local, "label: tasks", "label: 'tasks'", 1), enter},
		{"ref", strings.Replace(local, "ref: main", "ref: 'main'", 1), enter},
		{"localCase", strings.Replace(local, "file:", "FILE:", 1), enter},
		{"legacyRemote", strings.Replace(legacy, "file:", "FiLe:", 1), prefix + "1\nhttps://example.invalid" + enter[:12] + "y\n"},
		{"remove", strings.Replace(commented(local), "# source", "# source\n  - sample/repo", 1), prefix + "1\nhttps://example.invalid" + enter[:12] + "y\n"},
		{"append", commented(wizardSettings), enter[:11] + "y\nexample.org/new" + enter},
		{"duplicate", commented(wizardSettings), enter[:11] + "y\nexample.org/extra" + enter},
		{"projectEOF", wizardSettings, "changed" + enter[:11]},
		{"noNewline", strings.TrimSpace(wizardSettings), enter},
		{"endMarker", wizardSettings + "...\n", enter},
		{"legacyLocal", legacy, complete},
		{"nullPolicy", legacy + "localRuntime: {executionSecurity: null}\n", complete},
		{"cancelReplace", older, enter[:9] + "y" + enter},
		{"switchKeep", strings.Replace(local, "file:///queue", "https://example.invalid, authToken: '${WIZARD_TEST_VALUE}'", 1), prefix + "2" + enter[:10] + "y\n"},
		{"switchPolicy", strings.Replace(strings.Replace(withoutRepo(older), "file:///queue", "https://example.invalid", 1), "network: open", "network: none", 1), prefix + "2" + enter[7:11] + "sample/repo" + enter[:10] + "y\n"},
		{"emptyLocal", legacy + "localRuntime: {}\n", complete},
		{"seedLocal", strings.Split(local, "  harness: codex")[0] + "  executionSecurity:" + strings.Split(local, "  executionSecurity:")[1], complete},
		{"local", local, enter},
		{"older", older, enter},
		{"keepIncomplete", legacy, enter[:9] + "n" + enter},
		{"policy", strings.Replace(withoutRepo(older), "network: open", "network: none", 1), complete},
		{"second", withoutRepo(local), complete},
		{"replace", older, enter[:9] + "y" + enter[:3] + "review" + enter[:9] + "y\n"},
		{"keep", older, enter[:9] + "n" + enter},
		{"zero", strings.Replace(wizardSettings, "maxConcurrentSessions: 0, ", "", 1), enter[:5] + "0" + enter},
		{"same", strings.Replace(wizardSettings, "id: example", "id:    example", 1), "example" + enter},
		{"region", wizardSettings, "\n  east  " + enter},
		{"skip", strings.Replace(wizardSettings, ", authToken: '${WIZARD_TEST_VALUE}'", "", 1), ""},
		{"environment", wizardSettings, ""},
		{"eof", wizardSettings, "changed\n"},
		{"lastEOF", wizardSettings, "changed" + enter[:18]},
		{"anchor", strings.Replace(wizardSettings, "machine:", "machine: &identity", 1) + "copy: *identity\n", enter},
		{"seed", "", ""},
		{"first", "", "host\nwest\ny\n1\n1024\n0\ny\n1\nhttps://example.invalid" + enter},
		{"envToken", strings.Replace(wizardSettings, ", authToken: '${WIZARD_TEST_VALUE}'", "", 1), enter},
		{"switchLocal", wizardSettings, prefix + "2\n\n\nsample/repo" + enter[:10] + "y\n"},
		{"switchRemote", local, prefix + "1\nhttps://example.invalid" + enter[:12] + "y\n"},
		{"decline", local, prefix + "1\nhttps://example.invalid" + enter},
		{"add", wizardSettings, enter[:11] + "y\nexample.org/new" + enter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(home, tc.name+".yaml")
			t.Setenv("DONMAI_DAEMON_TOKEN", "")
			if tc.name == "seed" {
				t.Setenv("DONMAI_ORCHESTRATOR_URL", "https://example.invalid")
			}
			savesToken := tc.name == "seed" || tc.name == "first" || tc.name == "envToken"
			if savesToken || tc.name == "skip" || tc.name == "environment" {
				t.Setenv("DONMAI_DAEMON_TOKEN", "resolved-marker")
			}
			if tc.source != "" {
				mustWrite(t, path, []byte(tc.source), 0o600)
			}
			existing, err := LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if tc.name == "local" || tc.name == "remote" {
				checkWizardFixture(t, reflect.ValueOf(*existing), "Config", tc.name == "local")
			}
			var out bytes.Buffer
			cfg, err := RunSetupWizard(WizardOptions{
				Existing: existing, ConfigPath: path, IsTTY: new(tc.input != ""), Stdin: strings.NewReader(tc.input), Stdout: &out,
				DetectGitRemote: func() string { return "" },
				LocalRuntimeResolver: setupResolverFixture{
					profiles: []LocalRuntimeSetupProfile{
						{Label: "Other", Harness: "claude-code", Model: "large", ModelAuthor: "example"},
						{Label: "Test", Harness: "codex", Model: "small", ModelAuthor: "example"},
					},
					repo: LocalGitHubRepository{RepositoryID: 42, OwnerRepo: "sample/repo", Ref: "main"},
				},
			})
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			got := string(data)
			if strings.Contains(out.String(), "resolved-marker") || !savesToken && strings.Contains(got, "resolved-marker") {
				t.Fatal("exposed expanded value")
			}
			if tc.name == "nullPolicy" {
				if err == nil || !strings.Contains(err.Error(), "executionSecurity") || got != tc.source || out.Len() != 0 {
					t.Error("did not reject null policy before setup")
				}
				return
			}
			if tc.name == "cancelReplace" || tc.name == "projectEOF" || tc.name == "noNewline" || tc.name == "endMarker" || tc.name == "anchor" || tc.name == "eof" || tc.name == "lastEOF" || tc.name == "decline" {
				if tc.name == "projectEOF" && strings.Contains(out.String(), "Project admission") {
					t.Error("continued after project EOF")
				}
				if (tc.name == "noNewline" || tc.name == "endMarker") && out.Len() != 0 {
					t.Error("prompted before checking editability")
				}
				if err == nil || got != tc.source || tc.name == "anchor" && (out.Len() != 0 || !strings.Contains(err.Error(), "line 4")) {
					t.Errorf("unsafe setup: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.name != "seed" && cfg.Capacity.MaxConcurrentSessions != 0 {
				t.Error("lost zero")
			}
			reloaded, err := LoadConfig(path)
			if err != nil || !reflect.DeepEqual(cfg, reloaded) {
				t.Fatal("setup result differs from next load")
			}
			if tc.name == "region" || tc.name == "remote" {
				if cfg.Orchestrator.AuthToken != "resolved-marker" || !strings.Contains(got, "${WIZARD_TEST_VALUE}") {
					t.Error("setup did not return resolved token with reference on disk")
				}
			}
			if savesToken {
				// The service that starts later does not have the variable.
				t.Setenv("DONMAI_DAEMON_TOKEN", "")
				later, err := LoadConfig(path)
				if err != nil || cfg.Orchestrator.AuthToken != "resolved-marker" || later.Orchestrator.AuthToken != "resolved-marker" {
					t.Errorf("token is missing without the variable: %v", err)
				}
				if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
					t.Errorf("settings file mode: %v", err)
				}
			}
			_, ids, _ := strings.Cut(got, "enabledProjectIds:")
			ids, _, _ = strings.Cut(ids, "repositories:")
			var invalid bool
			switch tc.name {
			case "legacyLocal", "emptyLocal", "seedLocal":
				invalid = cfg.APIVersion != LocalRuntimeConfigAPIVersion || cfg.LocalRuntime == nil || len(cfg.LocalRuntime.Repositories) != 1 || cfg.Orchestrator.AuthToken != ""
			case "legacyRemote":
				invalid = cfg.Orchestrator.URL != "https://example.invalid" || !strings.Contains(out.String(), "Save these changes?")
			case "remove":
				invalid = !strings.Contains(ids, "' sample/repo ' # source\n  - sample/repo\n  - ' extra ' # retained") || strings.Contains(got, "localRuntime:")
			case "append", "duplicate":
				invalid = !strings.Contains(ids, "' sample/repo ' # source\n  - ' extra ' # retained") || strings.Count(ids, "extra") != 1 || tc.name == "append" && strings.Count(ids, "- new") != 1
			case "explicit":
				invalid = !strings.Contains(got, "channel: stable")
			case "policy", "switchPolicy":
				invalid = cfg.LocalRuntime.ExecutionSecurity.Network != "none" || len(cfg.LocalRuntime.Repositories) != 1
			case "second":
				invalid = cfg.LocalRuntime.Model != "small" || len(cfg.LocalRuntime.Repositories) != 1
			case "replace":
				invalid = cfg.LocalRuntime.Repositories[0].Label != "review" || !strings.Contains(out.String(), "Replacing") || !strings.Contains(out.String(), "Save these changes?")
			case "keepIncomplete":
				invalid = got != tc.source || !strings.Contains(out.String(), "Missing") || !strings.Contains(out.String(), "Set up local work again? [Y/n]")
			case "local", "older", "keep":
				invalid = got != tc.source || !strings.Contains(out.String(), "Set up local work again? [y/N]") || strings.Contains(out.String(), "Native profile number") || !strings.Contains(out.String(), "tasks") || !strings.Contains(out.String(), "nothing changed")
			case "zero":
				invalid = !strings.Contains(got, "maxConcurrentSessions: 0")
			case "switchRemote":
				invalid = strings.Contains(got, "localRuntime:") || !strings.Contains(out.String(), "localRuntime") || !strings.Contains(got, "enabledProjectIds: [sample/repo, extra]")
			case "switchKeep":
				invalid = !localRuntimeRequested(cfg) || !strings.Contains(got, "extension: true") || strings.Contains(got, "authToken") || !strings.Contains(out.String(), "orchestrator.authToken")
			case "switchLocal":
				invalid = strings.Contains(got, "authToken") || !strings.Contains(out.String(), "authToken") || !strings.Contains(out.String(), "Save these changes?") || !strings.Contains(got, "localRuntime:")
			case "seed":
				invalid = strings.Contains(got, "${")
			case "envToken":
				invalid = !strings.Contains(out.String(), "DONMAI_DAEMON_TOKEN") || strings.Count(got, "extension: keep") != 2
			case "first":
				invalid = !strings.Contains(got, "maxConcurrentSessions: 0")
			case "add":
				invalid = !strings.Contains(got, "example.org/new") || strings.Count(got, "extension: keep") != 2
			default:
				want := tc.source
				if tc.name == "region" {
					want = strings.Replace(want, "west", "east", 1)
				}
				invalid = got != want
				if tc.name == "remote" && !strings.Contains(out.String(), "nothing changed") {
					t.Error("missing no-change message")
				}
			}
			if invalid {
				t.Error("unexpected file changes or missing confirmation")
			}
		})
	}
}

func TestWizardFirstStartRegistration(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("DONMAI_DAEMON_FORCE_STUB", "")
	t.Setenv("DONMAI_DAEMON_REAL_REGISTRATION", "")
	t.Setenv("DONMAI_DAEMON_TOKEN", "rsk_live_"+"synthetic")
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == RegisterEndpoint {
			calls.Add(1)
		}
		http.Error(w, "test refusal", http.StatusForbidden)
	}))
	defer srv.Close()
	t.Setenv("DONMAI_ORCHESTRATOR_URL", srv.URL)
	d := New(Options{ConfigPath: filepath.Join(dir, "daemon.yaml"), JWTPath: filepath.Join(dir, "daemon.jwt"), SkipWizard: true, HTTPHost: "127.0.0.1"})
	if err := d.Start(t.Context()); err == nil {
		_ = d.Stop(t.Context())
		t.Fatal("start bypassed registration refusal")
	} else if calls.Load() != 1 || !strings.Contains(err.Error(), "register:") {
		t.Fatalf("registration calls = %d, start error = %v", calls.Load(), err)
	}
}

func TestWizardWithoutPath(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_TOKEN", "")
	t.Setenv("WIZARD_TEST_VALUE", "resolved-marker")
	cfg := DefaultConfig()
	cfg.Orchestrator.AuthToken = "${WIZARD_TEST_VALUE}"
	for _, path := range []string{"", filepath.Join(t.TempDir(), "absent.yaml")} {
		got, err := RunSetupWizard(WizardOptions{SkipWizard: true, Existing: cfg, ConfigPath: path})
		if err != nil || got == nil || got.Orchestrator.AuthToken != "resolved-marker" || cfg.Orchestrator.AuthToken != "${WIZARD_TEST_VALUE}" {
			t.Error("expected resolution in a copy")
		}
	}
}

func TestWizardStartingValues(t *testing.T) {
	t.Setenv("DONMAI_DAEMON_TOKEN", "")
	const url = "https://example.invalid"
	const repo = "https://github.com/sample/repo.git"
	enter := strings.Repeat("\n", 24)
	run := func(t *testing.T, existing *Config) *Config {
		t.Helper()
		answers := enter
		if existing == nil {
			// First setup requires an explicit orchestrator URL.
			answers = enter[:8] + url + enter
		}
		cfg, err := RunSetupWizard(WizardOptions{
			Existing: existing, IsTTY: new(true),
			Stdin: strings.NewReader(answers), Stdout: &bytes.Buffer{},
			DetectGitRemote: func() string { return repo },
		})
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	t.Run("partial", func(t *testing.T) {
		fresh := run(t, nil)
		start := &Config{ProjectAdmissionMode: ProjectAdmissionModeAllRouted}
		start.Orchestrator.URL = url
		got := run(t, start)
		if got.Capacity.MaxConcurrentSessions != fresh.Capacity.MaxConcurrentSessions {
			t.Errorf("sessions = %d, want %d", got.Capacity.MaxConcurrentSessions, fresh.Capacity.MaxConcurrentSessions)
		}
		if got.Machine.Region != "home-network" {
			t.Errorf("region = %q, want home-network", got.Machine.Region)
		}
		if len(got.Repositories) != 1 || got.Repositories[0].Source != "github.com/sample/repo" {
			t.Error("detected repository missing")
		}
		if got.ProjectAdmissionMode != ProjectAdmissionModeAllRouted {
			t.Errorf("admission = %q, want all-routed", got.ProjectAdmissionMode)
		}
	})

	t.Run("loaded", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "daemon.yaml")
		mustWrite(t, path, []byte("machine: {id: example}\norchestrator: {url: "+url+"}\ncapacity: {maxConcurrentSessions: 0}\n"), 0o600)
		loaded, err := LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		got := run(t, loaded)
		if got.Capacity.MaxConcurrentSessions != 0 || got.Machine.Region != "" || len(got.Repositories) != 0 {
			t.Errorf("sessions = %d, region = %q, repositories = %d", got.Capacity.MaxConcurrentSessions, got.Machine.Region, len(got.Repositories))
		}
	})
}

func TestWizardRepeatRepository(t *testing.T) {
	for _, custom := range []bool{false, true} {
		name := "generated"
		if custom {
			name = "custom"
		}
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			const base = "machine: {id: example}\norchestrator: {url: https://example.invalid}\nprojectAdmissionVersion: 2\n"
			source := base
			id := "repo"
			if custom {
				id = "chosen"
				source += "repositories: [{id: own, projectId: chosen, source: github.com/sample/repo.git, primary: true}]\n"
			}
			mustWrite(t, path, []byte(source), 0o600)
			enter := strings.Repeat("\n", 20)
			for _, answer := range []struct{ remote, input string }{
				{"git@github.com:sample/repo.git", "y"},
				{"", "y\ngithub.com/Sample/repo"},
			} {
				_, err := RunSetupWizard(WizardOptions{ConfigPath: path, IsTTY: new(true), Stdin: strings.NewReader(enter[:11] + answer.input + enter), Stdout: &bytes.Buffer{}, DetectGitRemote: func() string { return answer.remote }})
				if err != nil {
					t.Fatal(err)
				}
			}
			cfg, err := afclient.ReadDaemonYAML(path)
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.Repositories) != 1 || !reflect.DeepEqual(cfg.EnabledProjectIDs, []string{id}) || custom && (cfg.Repositories[0].ID != "own" || !cfg.Repositories[0].Primary) {
				t.Error("repository duplicated or original project not enabled")
			}
			cfg.EnableProject("another")
			if err := afclient.WriteDaemonYAML(path, cfg); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func wizardLocalSettings() string {
	return strings.Replace(strings.Replace(wizardSettings, "v1", "v2", 1), "orchestrator: {url: https://example.invalid, authToken: '${WIZARD_TEST_VALUE}'}", "orchestrator: {url: file:///queue}", 1) + `
localRuntime:
  harness: codex
  model: small
  modelAuthor: example
  repositories: [{repositoryId: 42, ownerRepo: sample/repo, label: tasks, ref: main, extension: true}]
  executionSecurity: {toolApproval: bypass, fileRead: host, fileWrite: host, network: open, credentials: ambient-host-login, isolation: host-user}
`
}

func TestWizardRepositoryAdmission(t *testing.T) {
	const base = "machine: {id: example}\norchestrator: {url: https://example.invalid}\n"
	const repo = "https://github.com/sample/repo.git"
	const row = "repositories: [{id: own, projectId: chosen, source: " + repo + ", primary: true}]\n"
	const current = base + "projectAdmissionVersion: 2\n" + row
	local := strings.Replace(wizardLocalSettings(), "all-routed", "enumerated", 1)
	older := strings.Replace(local, "projectAdmissionVersion: 2\n", "", 1)
	retired := strings.Replace(local, "enabledProjectIds: [sample/repo", "enabledProjectIds: [retired/repo", 1)
	remote := strings.Repeat("\n", 7) + "1\nhttps://example.invalid"
	twice := strings.Replace(current, "]\n", ", {id: two, projectId: second, source: git@github.com:sample/repo.git}]\n", 1)
	enter := strings.Repeat("\n", 20)
	typed := func(source string) string { return enter[:11] + "y\n" + source + enter }
	for _, tc := range []struct {
		name, source, remote, input string
		want                        []string
	}{
		{"detected", current, "git@github.com:sample/repo.git", enter[:11] + "y" + enter, []string{"chosen"}},
		{"detectedSSH", current, "ssh://git@github.com/sample/repo", enter[:11] + "y" + enter, []string{"chosen"}},
		{"ssh", current, "", typed("ssh://git@GitHub.com/Sample/repo/"), []string{"chosen"}},
		{"switch", local, "", enter[:7] + "1\nhttps://example.invalid" + enter[:3] + "y\n" + repo + enter[:9] + "y\n", []string{"extra", "sample/repo"}},
		// Setup never takes a project away by itself. It lists what will run.
		{"switchOlder", older, "", remote + enter[:12] + "y\n", []string{"extra", "sample/repo"}},
		{"switchRetired", retired, "", remote + enter[:12] + "y\n", []string{"extra", "retired/repo"}},
		{"sameRepository", twice, "", typed("git@github.com:sample/repo.git"), []string{"chosen", "second"}},
		{"sameName", strings.ReplaceAll(current, "chosen", "repo"), "", typed("https://gitlab.com/other/repo"), []string{"other/repo"}},
		{"legacy", base + row, "", typed(repo), []string{"chosen"}},
		{"enabled", base + "projects: [{id: chosen, repository: " + repo + "}]\n", "", typed(repo), []string{"chosen"}},
		{"otherHost", current, "", typed("https://gitlab.com/sample/repo"), []string{"repo"}},
		// The decoder trims IDs. A selection that cannot round-trip must not be saved.
		{"disabled", current, "", typed("github.com/sample/ other"), []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.yaml")
			mustWrite(t, path, []byte(tc.source), 0o600)
			var out bytes.Buffer
			_, err := RunSetupWizard(WizardOptions{ConfigPath: path, IsTTY: new(true), Stdin: strings.NewReader(tc.input), Stdout: &out, DetectGitRemote: func() string { return tc.remote }})
			if strings.HasPrefix(tc.name, "switch") {
				for _, id := range tc.want {
					if _, line, _ := strings.Cut(out.String(), "Projects that may run here: "); !strings.Contains(strings.SplitN(line, "\n", 2)[0], id) {
						t.Errorf("did not show %s", id)
					}
				}
			}
			if tc.name == "disabled" {
				if err == nil || !strings.Contains(err.Error(), "disabled") {
					t.Fatal("expected refusal before saving a disabled project")
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if tc.name == "enabled" || tc.name == "disabled" {
				if data, err := os.ReadFile(path); err != nil || string(data) != tc.source {
					t.Fatal("unexpected settings rewrite")
				}
			}
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			wantCount := 1
			if tc.name == "otherHost" || tc.name == "sameRepository" || tc.name == "sameName" {
				wantCount = 2
			}
			if got := cfg.EffectiveEnabledProjectIDs(); !reflect.DeepEqual(got, tc.want) || len(cfg.Repositories) != wantCount || !slices.ContainsFunc(cfg.Repositories, func(r RepositoryConfig) bool { return r.Source == repo }) {
				t.Errorf("got %d repositories and enabled %v, want %d and %v", len(cfg.Repositories), got, wantCount, tc.want)
			}
		})
	}
}

// Files without projectAdmissionVersion admit every entry under projects too,
// so the instruction has to name both places.
func TestWizardTakeProjectAway(t *testing.T) {
	for _, version := range []string{"", "projectAdmissionVersion: 2\n"} {
		path := filepath.Join(t.TempDir(), "daemon.yaml")
		mustWrite(t, path, []byte("machine: {id: example}\norchestrator: {url: https://example.invalid}\n"+version), 0o600)
		enter := strings.Repeat("\n", 20)
		var out bytes.Buffer
		if _, err := RunSetupWizard(WizardOptions{ConfigPath: path, IsTTY: new(true), Stdin: strings.NewReader(enter[:11] + "y\nhttps://github.com/sample/repo" + enter), Stdout: &out, DetectGitRemote: func() string { return "" }}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "Projects that may run here: repo\n") {
			t.Fatal("did not show the project")
		}
		_, hint, _ := strings.Cut(out.String(), "remove it from ")
		hint, _, _ = strings.Cut(hint, " in the settings file")
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var file map[string]any
		if err := yaml.Unmarshal(data, &file); err != nil {
			t.Fatal(err)
		}
		for key := range strings.SplitSeq(hint, " and ") {
			delete(file, key)
		}
		if data, err = yaml.Marshal(file); err != nil {
			t.Fatal(err)
		}
		mustWrite(t, path, data, 0o600)
		cfg, err := LoadConfig(path)
		if err != nil || len(cfg.EffectiveEnabledProjectIDs()) != 0 {
			t.Errorf("version %q: following the instruction left %v enabled: %v", version, cfg.EffectiveEnabledProjectIDs(), err)
		}
	}
}
