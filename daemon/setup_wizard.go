package daemon

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"

	"github.com/RenseiAI/donmai/afclient"
	"github.com/RenseiAI/donmai/internal/statepath"
	"github.com/RenseiAI/donmai/internal/usageping"
	"github.com/RenseiAI/donmai/runtime/worktree"
)

const (
	// gitRemoteSuggestionTimeout bounds the "git remote get-url origin" call
	// that suggests a repository. The command only reads local git config,
	// so it normally answers in milliseconds, but a cold first start of the
	// system git on macOS has been seen to take more than 5 seconds, and a
	// healthy machine must keep its suggestion. A real hang (a stale network
	// mount, a broken install) is cut at 10 seconds: setup stops git and its
	// process group, says so in one line, and goes on with no suggestion.
	// A git stuck in an uninterruptible system call (a hung network mount)
	// cannot be ended by any signal, so waiting for it can still block
	// there; the limit covers every hang a signal can end.
	gitRemoteSuggestionTimeout = 10 * time.Second
	// gitRemoteSuggestionWaitDelay is how long setup waits for git's output
	// pipes to close after stopping it, before it moves on regardless.
	gitRemoteSuggestionWaitDelay = 200 * time.Millisecond
)

var errGitRemoteUnfinished = errors.New("did not finish")

// LocalRuntimeSetupProfile is a native host-login route discovered by the
// embedding CLI. Its catalog revision is empty for a built-in model pairing.
type LocalRuntimeSetupProfile struct {
	Label, Harness, Model, ModelAuthor, ModelCatalogRevision string
}

// LocalRuntimeSetupResolver supplies observed host and GitHub facts. Setup
// never derives immutable repository identity or model catalog authority from
// unverified text.
type LocalRuntimeSetupResolver interface {
	Profiles(context.Context) ([]LocalRuntimeSetupProfile, error)
	Repository(context.Context, string) (LocalGitHubRepository, error)
}

// LocalRuntimeSetupBranchVerifier is the additive local new-branch setup seam.
// Implementations verify repository.Ref as an actual branch under the observed
// immutable repository identity; a tag/SHA or missing branch cannot substitute.
// It does not alter the existing resolver's metadata/model methods.
type LocalRuntimeSetupBranchVerifier interface {
	VerifyBaseBranch(context.Context, LocalGitHubRepository) error
}

// WizardOptions configure the interactive setup wizard.
type WizardOptions struct {
	Context              context.Context
	LocalRuntimeResolver LocalRuntimeSetupResolver
	// Existing supplies starting values or a previously loaded configuration.
	Existing *Config
	// BinaryName is the invoking command name used in completion guidance.
	// Empty defaults to the standalone OSS binary name, donmai.
	BinaryName string
	// ConfigPath is where to write the resulting config. Empty means do not
	// persist.
	ConfigPath string
	// Stdin is the TTY input. Defaults to os.Stdin.
	Stdin io.Reader
	// Stdout is where prompts are printed. Defaults to os.Stdout.
	Stdout io.Writer
	// IsTTY overrides the auto-detected TTY status. When false (and not
	// explicitly set true), the wizard returns the default config without
	// prompting.
	IsTTY *bool
	// SkipWizard, when true, returns DefaultConfig (or Existing) without
	// prompting. Mirrors the DONMAI_DAEMON_SKIP_WIZARD env var.
	SkipWizard bool
	// SkipPing, when true, leaves the anonymous usage ping disabled
	// without prompting. Mirrors the `host setup --no-ping` flag: the
	// wizard asks exactly one default-no question, and this skips it.
	// Tests inject it directly.
	SkipPing bool
	// CPUCount overrides runtime.NumCPU() (test injection).
	CPUCount int
	// MemoryMB overrides total-memory detection (test injection). 0 means
	// "use a sensible default".
	MemoryMB int
	// DetectGitRemote returns the cwd's git remote URL or "" if none. Tests
	// inject a stub. Nil runs "git remote get-url origin" in the working
	// directory, bounded by gitRemoteSuggestionTimeout.
	DetectGitRemote func() string
	// gitRemoteTimeout overrides gitRemoteSuggestionTimeout (test injection).
	gitRemoteTimeout time.Duration
}

// ServiceModeStdin reports whether the process runs under a service manager
// with no terminal attached: stdin is /dev/null (a character device that is
// not a terminal) or is otherwise not a terminal at all. A mode-bit test
// alone reads /dev/null as a terminal because /dev/null IS a character
// device, so a service-mode start whose stdin is /dev/null ran the
// interactive wizard and failed on its first required answer instead of
// taking the non-interactive path.
func ServiceModeStdin() bool {
	return !term.IsTerminal(int(os.Stdin.Fd())) //nolint:gosec // G115: a file descriptor fits in int on every supported platform.
}

// ShouldSkipWizard returns true when the wizard should be bypassed:
//   - stdin is not a terminal (including the service-mode /dev/null
//     case — see ServiceModeStdin), OR
//   - DONMAI_DAEMON_SKIP_WIZARD is set.
func ShouldSkipWizard() bool {
	if os.Getenv("DONMAI_DAEMON_SKIP_WIZARD") != "" {
		return true
	}
	return ServiceModeStdin()
}

// RunSetupWizard runs the interactive first-run wizard (or returns the
// non-interactive default when stdin is not a TTY).
func RunSetupWizard(opts WizardOptions) (*Config, error) {
	skip := opts.SkipWizard
	if !skip {
		if opts.IsTTY != nil {
			skip = !*opts.IsTTY
		} else {
			skip = ShouldSkipWizard()
		}
	}
	if skip {
		return BuildDefaultConfigFromExisting(opts.Existing, opts.ConfigPath)
	}
	var data []byte
	var stored Config
	if opts.ConfigPath != "" {
		raw, err := os.ReadFile(filepath.Clean(opts.ConfigPath))
		if err == nil {
			if err := afclient.CheckSetupYAML(raw); err != nil {
				return nil, err
			}
			cfg, authored, err := decodeHostConfig(raw, opts.ConfigPath)
			if err != nil {
				return nil, err
			}
			// Local runtime defaults project the intake names over the authored list.
			stored = *cfg
			applyDefaultsWithCapacityPresence(cfg, authored.Capacity.MaxConcurrentSessions != nil)
			cfg.EnabledProjectIDs, cfg.ProjectAdmissionMode = stored.EnabledProjectIDs, stored.ProjectAdmissionMode
			opts.Existing, data = cfg, raw
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	// Loading a config fills MaxVCpuPerSession even when the caller loads it.
	newHost := opts.Existing == nil || (data == nil && opts.Existing.Machine.ID == "" &&
		opts.Existing.Capacity.MaxVCpuPerSession == 0)

	binaryName := strings.TrimSpace(opts.BinaryName)
	if binaryName == "" {
		binaryName = "donmai"
	}

	in := opts.Stdin
	if in == nil {
		in = os.Stdin
	}
	out := opts.Stdout
	if out == nil {
		out = os.Stdout
	}
	r := bufio.NewReader(in)
	ctx := opts.Context
	if ctx == nil {
		ctx = context.Background()
	}

	cpu := opts.CPUCount
	if cpu == 0 {
		cpu = runtime.NumCPU()
	}
	mem := opts.MemoryMB
	if mem == 0 {
		mem = 16 * 1024 // 16 GB default for the heuristics; not life-critical.
	}

	wln := func(msg string) { _, _ = fmt.Fprintln(out, msg) }
	wf := func(format string, args ...any) { _, _ = fmt.Fprintf(out, format, args...) }

	wln("\nLet's get your machine working.")

	// [1/6] Machine identity
	wln("\n[1/6] Machine identity")
	defaultID := DeriveDefaultMachineID()
	defaultRegion := "home-network"
	if opts.Existing != nil {
		if opts.Existing.Machine.ID != "" {
			defaultID = opts.Existing.Machine.ID
		}
		if !newHost || opts.Existing.Machine.Region != "" {
			defaultRegion = opts.Existing.Machine.Region
		}
	}
	machineID, machineIDTyped, err := promptDefault(r, out, "Machine ID (auto-generated)", defaultID)
	if err != nil {
		return nil, err
	}
	region, regionTyped, err := promptDefault(r, out, "Region (helps the scheduler with latency)", defaultRegion)
	if err != nil {
		return nil, err
	}
	if !confirmYes(r, out, "  Continue?", true) {
		return nil, errors.New("setup wizard cancelled by user")
	}

	// [2/6] Capacity
	wln("\n[2/6] Capacity")
	wf("  Detected: %d cores, %d MB RAM\n", cpu, mem)
	defaultReservedCores := minOf(4, cpu/4)
	defaultReservedMem := minOf(16384, mem/4)
	defaultMaxSess := defaultMaxSessions(cpu)
	if opts.Existing != nil {
		if opts.Existing.Capacity.ReservedForSystem.VCpu > 0 {
			defaultReservedCores = opts.Existing.Capacity.ReservedForSystem.VCpu
		}
		if opts.Existing.Capacity.ReservedForSystem.MemoryMb > 0 {
			defaultReservedMem = opts.Existing.Capacity.ReservedForSystem.MemoryMb
		}
		if !newHost || opts.Existing.Capacity.MaxConcurrentSessions > 0 {
			defaultMaxSess = opts.Existing.Capacity.MaxConcurrentSessions
		}
	}
	reservedCores, reservedCoresTyped, err := promptInt(r, out, "Reserve cores for system", defaultReservedCores)
	if err != nil {
		return nil, err
	}
	reservedMem, reservedMemTyped, err := promptInt(r, out, "Reserve memory MB for system", defaultReservedMem)
	if err != nil {
		return nil, err
	}
	maxSess, maxSessTyped, err := promptInt(r, out, "Max concurrent sessions", defaultMaxSess)
	if err != nil {
		return nil, err
	}
	if !confirmYes(r, out, "  Continue?", true) {
		return nil, errors.New("setup wizard cancelled by user")
	}

	// [3/6] Orchestrator
	wln("\n[3/6] Orchestrator")
	wln("  Where do work assignments come from?")
	wln("  > 1. Remote orchestrator           — register with a platform you configure")
	wln("    2. Local file queue (single-user) — for solo dev, no network")
	wasLocal := localRuntimeRequested(opts.Existing)
	choiceDefault := "1"
	if wasLocal {
		choiceDefault = "2"
	}
	choiceStr, _, err := promptDefault(r, out, "Choice", choiceDefault)
	if err != nil {
		return nil, err
	}
	choice, err := strconv.Atoi(choiceStr)
	if err != nil || (choice != 1 && choice != 2) {
		return nil, errors.New("orchestrator choice must be 1 or 2")
	}
	var orchestratorURL string
	var urlTyped, tokenTyped bool
	authToken := ""
	if opts.Existing != nil {
		authToken = opts.Existing.Orchestrator.AuthToken
	}
	switch choice {
	case 2:
		queue := statepath.Resolve("queue", "/tmp/.donmai/queue")
		orchestratorURL = "file://" + queue
		if wasLocal {
			orchestratorURL = opts.Existing.Orchestrator.URL
			queue, err = localQueueRoot(orchestratorURL)
			if err != nil {
				return nil, err
			}
		}
		wf("  Using local file queue at %s\n", queue)
		authToken = ""
	case 1:
		// No vendor default — the operator supplies the orchestrator URL.
		def := ""
		if opts.Existing != nil && !wasLocal {
			def = opts.Existing.Orchestrator.URL
		}
		orchestratorURL, urlTyped, err = promptDefault(r, out, "Orchestrator URL", def)
		if err != nil {
			return nil, err
		}
		if orchestratorURL == "" || strings.HasPrefix(strings.ToLower(orchestratorURL), "file:") {
			return nil, errors.New("remote orchestrator URL must be nonempty and must not use file mode")
		}
		// A service started later does not have this variable, so the token
		// itself is saved. A token or reference in the file stays as written.
		if envTok := os.Getenv("DONMAI_DAEMON_TOKEN"); authToken == "" && envTok != "" {
			authToken, tokenTyped = envTok, true
			wln("  Using registration token from DONMAI_DAEMON_TOKEN env var")
		} else {
			question := "Registration token (rsp_live_...)"
			if authToken != "" {
				question = "Registration token (Enter keeps existing token)"
			}
			var tok string
			tok, tokenTyped, err = promptDefault(r, out, question, "")
			if err != nil {
				return nil, err
			}
			if tokenTyped {
				authToken = tok
			}
		}
	}
	if !confirmYes(r, out, "  Continue?", true) {
		return nil, errors.New("setup wizard cancelled by user")
	}

	switching := wasLocal != (choice == 2)
	removeLocal := switching && wasLocal
	existingLocal := choice == 2 && data != nil && (wasLocal || stored.LocalRuntime != nil)
	initializeLocal := choice == 2
	if existingLocal {
		var missing []string
		local := stored.LocalRuntime
		if local == nil || local.Harness == "" || strings.TrimSpace(local.Model) == "" {
			missing = append(missing, "native profile")
		} else {
			wf("  Profile: %s (%s/%s)\n", local.Harness, local.ModelAuthor, local.Model)
		}
		if local == nil || len(local.Repositories) == 0 {
			missing = append(missing, "repository and issue label")
		} else {
			for _, repo := range local.Repositories {
				wf("  %s, label %q, ref %q\n", repo.OwnerRepo, repo.Label, repo.Ref)
			}
		}
		if len(missing) > 0 {
			wf("  Missing: %s\n", strings.Join(missing, ", "))
		}
		initializeLocal, _, err = confirmAnswer(r, out, "  Set up local work again?", len(missing) > 0)
		if err != nil {
			return nil, err
		}
	}
	var localRuntime *LocalRuntimeConfig
	if initializeLocal {
		localRuntime, err = configureLocalRuntime(ctx, r, out, opts, data == nil)
		if err != nil {
			return nil, fmt.Errorf("configure local runtime: %w", err)
		}
	}

	// [4/6] Project allowlist
	wln("\n[4/6] Project allowlist")
	configured := stored
	if data == nil && opts.Existing != nil {
		configured = *opts.Existing
	}
	configured.LocalRuntime = nil
	projects := configured.EffectiveProjectConfigs()
	originalCount := len(projects)
	ids := slices.Clone(configured.EnabledProjectIDs)
	enabled := configured.EffectiveEnabledProjectIDs()
	var selected []string
	addProject := func(repo string, detected bool) error {
		if repo == "" {
			return nil
		}
		key := setupRepositoryKey(repo)
		if detected && !strings.HasPrefix(repo, "ssh://") {
			repo = remoteToRepository(repo)
		}
		// Every stored project with this repository is the selected one.
		var matches []string
		for _, p := range projects {
			if setupRepositoryKey(p.Repository) == key {
				matches = append(matches, p.ID)
			}
		}
		isEnabled := func(id string) bool { return slices.Contains(enabled, id) }
		if detected && slices.ContainsFunc(matches, isEnabled) {
			return nil
		}
		if detected {
			add, _, err := confirmAnswer(r, out, fmt.Sprintf("  Detected: %s  [add?]", repo), newHost)
			if err != nil || !add {
				return err
			}
		}
		if len(matches) == 0 {
			id := setupProjectID(repo, projects)
			projects = append(projects, ProjectConfig{ID: id, Repository: repo})
			matches = []string{id}
		}
		selected = append(selected, matches...)
		for _, id := range matches {
			if !isEnabled(id) {
				enabled = append(enabled, id)
				ids = append(ids, id)
			}
		}
		return nil
	}
	var admissionTyped bool
	if choice != 2 {
		if err := addProject(suggestedGitRemote(out, opts), true); err != nil {
			return nil, err
		}
		add, _, err := confirmAnswer(r, out, "  Add another project?", false)
		if err != nil {
			return nil, err
		}
		if add {
			repo, _, err := promptDefault(r, out, "Repository (e.g. github.com/org/repo)", "")
			if err != nil {
				return nil, err
			}
			if err := addProject(repo, false); err != nil {
				return nil, err
			}
		}
	}
	// Standing consent, asked ONCE, at the only moment the machine owner is
	// already thinking about what this machine is for. The alternative — the
	// enumerated default — means re-answering this same question for every
	// project, forever, on every machine.
	//
	// An existing config keeps whatever it already chose: a re-run of the
	// wizard must never silently widen a machine the owner deliberately
	// narrowed.
	admissionDefaultAllRouted := true
	if opts.Existing != nil {
		admissionDefaultAllRouted = normalizeProjectAdmissionMode(opts.Existing.ProjectAdmissionMode) == ProjectAdmissionModeAllRouted
	}
	admissionMode := ProjectAdmissionModeEnumerated
	if choice != 2 {
		wln("\n  Project admission")
		wln("    all-routed  any project your organization routes to this machine runs here")
		wln("    enumerated  only projects you allow on this machine, one by one")
		var all bool
		all, admissionTyped, err = confirmAnswer(r, out, "  Accept any project routed to this machine?", admissionDefaultAllRouted)
		if err != nil {
			return nil, err
		}
		if all {
			admissionMode = ProjectAdmissionModeAllRouted
		}
		// Setup adds projects and never takes one away, so show what will run.
		// Older files admit every entry under projects as well.
		if !all && len(enabled) > 0 {
			wf("  Projects that may run here: %s\n", strings.Join(enabled, ", "))
			wln("  To take one away, remove it from enabledProjectIds and projects in the settings file.")
		} else if !all {
			wln("  No project may run here yet.")
		}
	} else {
		wln("  Local intake is limited to the configured GitHub repository and issue label.")
	}
	if !confirmYes(r, out, "  Continue?", true) {
		return nil, errors.New("setup wizard cancelled by user")
	}

	// [5/6] Auto-update
	wln("\n[5/6] Auto-update")
	defChannel := string(ChannelStable)
	defSchedule := string(ScheduleNightly)
	defDrain := 600
	if opts.Existing != nil {
		if opts.Existing.AutoUpdate.Channel != "" {
			defChannel = string(opts.Existing.AutoUpdate.Channel)
		}
		if opts.Existing.AutoUpdate.Schedule != "" {
			defSchedule = string(opts.Existing.AutoUpdate.Schedule)
		}
		if opts.Existing.AutoUpdate.DrainTimeoutSeconds > 0 {
			defDrain = opts.Existing.AutoUpdate.DrainTimeoutSeconds
		}
	}
	channelStr, channelStrTyped, err := promptDefault(r, out, "Channel (stable/beta/main)", defChannel)
	if err != nil {
		return nil, err
	}
	scheduleStr, scheduleStrTyped, err := promptDefault(r, out, "Schedule (nightly/on-release/manual)", defSchedule)
	if err != nil {
		return nil, err
	}
	drain, drainTyped, err := promptInt(r, out, "Drain timeout seconds", defDrain)
	if err != nil {
		return nil, err
	}

	channel := UpdateChannel(channelStr)
	switch channel {
	case ChannelStable, ChannelBeta, ChannelMain:
	default:
		channel = ChannelStable
	}
	schedule := UpdateSchedule(scheduleStr)
	switch schedule {
	case ScheduleNightly, ScheduleOnRelease, ScheduleManual:
	default:
		schedule = ScheduleNightly
	}
	if !confirmYes(r, out, "  Continue?", true) {
		return nil, errors.New("setup wizard cancelled by user")
	}

	// [6/6] Anonymous usage count — the one default-no question. An
	// opt-in mints a cryptographically random installation id (not a
	// machine or organization identifier) and records it with the
	// version and OS only. No hostnames, no repository names, no IPs
	// stored. The receiver endpoint is an operations decision: until
	// the operator configures one, consent alone sends nothing.
	usagePing := UsagePingConfig{}
	if opts.Existing != nil {
		usagePing = opts.Existing.UsagePing
	}
	var pingTyped, endpointTyped bool
	if !opts.SkipPing {
		wln("\n[6/6] Anonymous usage count")
		wln("  Count this installation in the public usage numbers?")
		wln("  Sends a random installation id and the version once a week, nothing else.")
		enabled, answered, err := confirmAnswer(r, out, "  Count this installation?", usagePing.Enabled)
		if err != nil {
			return nil, err
		}
		pingTyped = answered
		if enabled {
			id := usagePing.InstallationID
			if !usageping.ValidateInstallationID(id) {
				var err error
				id, err = usageping.MintInstallationID()
				if err != nil {
					return nil, err
				}
			}
			def := strings.TrimSpace(usagePing.Endpoint)
			var endpoint string
			endpoint, endpointTyped, err = promptDefault(r, out, "Usage-count endpoint (https URL, empty disables sending)", def)
			if err != nil {
				return nil, err
			}
			if !endpointTyped {
				endpoint = usagePing.Endpoint
			}
			if endpointTyped && endpoint != "" && !strings.HasPrefix(endpoint, "https://") {
				return nil, errors.New("usage-count endpoint must be https")
			}
			if endpoint == "" {
				wln("  No endpoint configured: consent is recorded but no ping will be sent.")
			}
			usagePing = UsagePingConfig{Enabled: true, InstallationID: id, Endpoint: endpoint}
		} else if answered {
			endpointTyped = true
			// Opting out clears the id and the endpoint: a disabled ping
			// keeps no identifier and no destination at all, and
			// re-enabling mints a fresh one. A previously configured
			// endpoint-only record is dropped with notice so the
			// operator knows a later opt-in needs the URL again.
			if strings.TrimSpace(usagePing.Endpoint) != "" {
				wln("  Previously configured usage-count endpoint cleared.")
			}
			usagePing = UsagePingConfig{}
		}
	}

	if data != nil {
		old := &stored
		changes := setupChanges{}
		changes.set("machine.id", machineID, machineIDTyped)
		changes.set("machine.region", region, regionTyped)
		changes.set("capacity.maxConcurrentSessions", maxSess, maxSessTyped)
		changes.set("capacity.reservedForSystem.vCpu", reservedCores, reservedCoresTyped)
		changes.set("capacity.reservedForSystem.memoryMb", reservedMem, reservedMemTyped)
		changes.set("autoUpdate.channel", channel, channelStrTyped)
		changes.set("autoUpdate.schedule", schedule, scheduleStrTyped)
		changes.set("autoUpdate.drainTimeoutSeconds", drain, drainTyped)
		changes.set("orchestrator.url", orchestratorURL, urlTyped || switching)
		changes.set("orchestrator.authToken", authToken, tokenTyped)
		changes.set("usagePing.enabled", usagePing.Enabled, pingTyped)
		changes.set("usagePing.endpoint", usagePing.Endpoint, endpointTyped)
		changes.set("usagePing.installationId", usagePing.InstallationID, pingTyped)
		var removed []string
		if switching && choice == 2 && old.Orchestrator.AuthToken != "" {
			removed = append(removed, "orchestrator.authToken")
			changes["orchestrator.authToken"] = nil
		}
		switch {
		case initializeLocal:
			changes["apiVersion"] = LocalRuntimeConfigAPIVersion
			changes["localRuntime.harness"] = localRuntime.Harness
			changes["localRuntime.model"] = localRuntime.Model
			changes["localRuntime.modelAuthor"] = localRuntime.ModelAuthor
			changes["localRuntime.repositories"] = localRuntime.Repositories
			if old.LocalRuntime != nil && old.LocalRuntime.ModelCatalogRevision != "" {
				changes["localRuntime.modelCatalogRevision"] = nil
			}
			if old.LocalRuntime == nil || old.LocalRuntime.ExecutionSecurity == nil {
				changes["localRuntime.executionSecurity"] = localRuntime.ExecutionSecurity
			}
		case removeLocal && old.LocalRuntime != nil:
			changes["apiVersion"], changes["localRuntime"] = "donmai.dev/v1", nil
			removed = append(removed, "localRuntime")
		}
		if choice == 1 {
			changes.set("projectAdmissionMode", admissionMode, admissionTyped)
			if added := projects[originalCount:]; len(added) > 0 {
				changes["projects"] = added
				if old.ProjectAdmissionVersion == ProjectAdmissionVersionV2 {
					changes["repositories"] = normalizeRepositories(nil, added)
				}
			}
		}
		if !slices.Equal(ids, old.EnabledProjectIDs) {
			changes["enabledProjectIds"] = ids
		}
		if len(changes) == 0 {
			wln("Setup complete: nothing changed.")
			return LoadConfig(opts.ConfigPath)
		}
		if existingLocal && initializeLocal {
			wln("  Replacing the local profile, repositories, issue labels and base branches.")
		}
		if switching || initializeLocal {
			if len(removed) > 0 {
				wf("  Removing incompatible settings: %s\n", strings.Join(removed, ", "))
			}
			if !confirmYes(r, out, "  Save these changes?", false) {
				return nil, errors.New("setup wizard cancelled by user")
			}
		}
		err = afclient.EditSetupYAML(opts.ConfigPath, data, changes, func(out []byte) error {
			next, _, err := decodeHostConfig(out, opts.ConfigPath)
			if err != nil {
				return err
			}
			admitted := next.EffectiveEnabledProjectIDs()
			for _, id := range selected {
				if !slices.Contains(admitted, id) {
					return fmt.Errorf("setup would leave selected project %q disabled", id)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		wf("Setup complete. Config written to %s\n", opts.ConfigPath)
		return LoadConfig(opts.ConfigPath)
	}
	cfg := &Config{
		APIVersion:              "donmai.dev/v1",
		Kind:                    "LocalDaemon",
		ProjectAdmissionVersion: ProjectAdmissionVersionV2,
		ProjectAdmissionMode:    admissionMode,
		EnabledProjectIDs:       projectIDsFromRepositories(projects),
		Repositories:            normalizeRepositories(nil, projects),
		Machine:                 MachineConfig{ID: machineID, Region: region},
		Capacity: CapacityConfig{
			MaxConcurrentSessions: maxSess,
			MaxVCpuPerSession:     4,
			MaxMemoryMbPerSession: 8192,
			ReservedForSystem: ReservedSystemSpec{
				VCpu:     reservedCores,
				MemoryMb: reservedMem,
			},
		},
		Orchestrator: OrchestratorConfig{URL: orchestratorURL, AuthToken: authToken},
		AutoUpdate: AutoUpdateConfig{
			Channel:             channel,
			Schedule:            schedule,
			DrainTimeoutSeconds: drain,
		},
		UsagePing: usagePing,
	}
	// The wizard always prompts for the channel, so its result is an
	// explicit host-local override even when the operator accepts stable.
	cfg.autoUpdateChannelAuthored = strings.TrimSpace(string(channel)) != ""
	if choice == 2 {
		cfg.APIVersion = LocalRuntimeConfigAPIVersion
		cfg.LocalRuntime = localRuntime
		if err := ValidateLocalExecutionSecurity(cfg); err != nil {
			return nil, err
		}
	}
	if opts.Existing != nil {
		cfg.Capacity.MaxConcurrentScans = opts.Existing.Capacity.MaxConcurrentScans
		// Preserve per-session caps from existing config when present.
		if opts.Existing.Capacity.MaxVCpuPerSession > 0 {
			cfg.Capacity.MaxVCpuPerSession = opts.Existing.Capacity.MaxVCpuPerSession
		}
		if opts.Existing.Capacity.MaxMemoryMbPerSession > 0 {
			cfg.Capacity.MaxMemoryMbPerSession = opts.Existing.Capacity.MaxMemoryMbPerSession
		}
	}
	applyDefaultsWithCapacityPresence(cfg, true)
	if err := validateConfig(cfg); err != nil {
		return nil, fmt.Errorf("validate setup config: %w", err)
	}

	if opts.ConfigPath != "" {
		if err := WriteConfig(opts.ConfigPath, cfg); err != nil {
			return nil, fmt.Errorf("write config: %w", err)
		}
		wf("Setup complete. Config written to %s\n", opts.ConfigPath)
	}
	wf("  Status: %s host status\n", binaryName)
	wf("  Logs:   %s host logs\n", binaryName)
	wf("  Stop:   %s host stop\n", binaryName)

	return setupResult(opts.ConfigPath, cfg)
}

type setupChanges map[string]any

func (changes setupChanges) set(name string, after any, typed bool) {
	if typed {
		changes[name] = after
	}
}

func setupResult(path string, cfg *Config) (*Config, error) {
	if path != "" {
		return LoadConfig(path)
	}
	resolved := *cfg
	resolved.Orchestrator.AuthToken = substituteEnvVars(cfg.Orchestrator.AuthToken)
	if token := os.Getenv("DONMAI_DAEMON_TOKEN"); token != "" {
		resolved.Orchestrator.AuthToken = token
	}
	return &resolved, nil
}

func validLocalIssueSelection(label, ref string) bool {
	return label != "" && len(label) <= 128 && strings.TrimSpace(label) == label && ref != "" && len(ref) <= 256 && strings.TrimSpace(ref) == ref && !strings.Contains(ref, "..") && !strings.ContainsAny(ref, " \t\r\n")
}

func configureLocalRuntime(ctx context.Context, r *bufio.Reader, out io.Writer, opts WizardOptions, inMemory bool) (*LocalRuntimeConfig, error) {
	if opts.LocalRuntimeResolver == nil {
		return nil, errors.New("local setup requires a native profile and GitHub repository resolver")
	}
	var previous *LocalRuntimeConfig
	policy := InitialLocalExecutionSecurity()
	if opts.Existing != nil {
		if opts.Existing.APIVersion != "donmai.dev/v1" && opts.Existing.APIVersion != LocalRuntimeConfigAPIVersion {
			return nil, errors.New("unknown existing config schema; local setup refuses to guess a migration")
		}
		previous = opts.Existing.LocalRuntime
		if previous != nil && previous.ExecutionSecurity != nil {
			policy = previous.ExecutionSecurity
		}
	}
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	profiles, err := opts.LocalRuntimeResolver.Profiles(ctx)
	if err != nil {
		return nil, fmt.Errorf("discover native profiles: %w", err)
	}
	if len(profiles) == 0 {
		return nil, errors.New("no installed and authenticated native harness with a built-in host-login model")
	}
	defaultChoice := 1
	_, _ = fmt.Fprintln(out, "\n  Installed and authenticated native profiles:")
	for i, profile := range profiles {
		if profile.Label == "" || (profile.Harness != "codex" && profile.Harness != "claude-code") || profile.Model == "" || profile.ModelAuthor == "" || profile.ModelCatalogRevision != "" {
			return nil, errors.New("native profile resolver returned an invalid built-in pairing")
		}
		_, _ = fmt.Fprintf(out, "    %d. %s (%s, %s/%s)\n", i+1, profile.Label, profile.Harness, profile.ModelAuthor, profile.Model)
		if previous != nil && previous.Harness == profile.Harness && previous.Model == profile.Model && previous.ModelAuthor == profile.ModelAuthor && previous.ModelCatalogRevision == profile.ModelCatalogRevision {
			defaultChoice = i + 1
		}
	}
	choice, _, err := promptInt(r, out, "Native profile number", defaultChoice)
	if err != nil {
		return nil, err
	}
	if choice < 1 || choice > len(profiles) {
		return nil, errors.New("native profile number is out of range")
	}
	selected := profiles[choice-1]

	defaultRepo := ""
	hasRepo := previous != nil && len(previous.Repositories) > 0
	if hasRepo {
		defaultRepo = previous.Repositories[0].OwnerRepo
	} else if remote := remoteToRepository(suggestedGitRemote(out, opts)); strings.HasPrefix(remote, "github.com/") {
		defaultRepo = strings.TrimPrefix(remote, "github.com/")
	}
	ownerRepo, _, err := promptDefault(r, out, "GitHub owner/repository", defaultRepo)
	if err != nil {
		return nil, err
	}
	if ownerRepo == "" || strings.ContainsAny(ownerRepo, " \t\r\n") {
		return nil, errors.New("GitHub owner/repository is required")
	}
	repository, err := opts.LocalRuntimeResolver.Repository(ctx, ownerRepo)
	if err != nil {
		return nil, fmt.Errorf("verify GitHub repository: %w", err)
	}
	if repository.RepositoryID <= 0 || repository.OwnerRepo == "" || repository.Ref == "" {
		return nil, errors.New("GitHub repository metadata lacks immutable ID, canonical name, or default ref")
	}
	if inMemory && hasRepo && previous.Repositories[0].RepositoryID != repository.RepositoryID {
		return nil, errors.New("existing GitHub repository ID changed")
	}
	labelDefault := "donmai"
	refDefault := repository.Ref
	if hasRepo {
		labelDefault = previous.Repositories[0].Label
		if ownerRepo == defaultRepo && previous.Repositories[0].Ref != "" {
			refDefault = previous.Repositories[0].Ref
		}
	}
	label, _, err := promptDefault(r, out, "Issue label to watch", labelDefault)
	if err != nil {
		return nil, err
	}
	ref, _, err := promptDefault(r, out, "Base branch for new PRs", refDefault)
	if err != nil {
		return nil, err
	}
	if !validLocalIssueSelection(label, ref) {
		return nil, errors.New("GitHub issue label or ref is invalid")
	}
	repository.Label, repository.Ref = label, ref
	verifier, ok := opts.LocalRuntimeResolver.(LocalRuntimeSetupBranchVerifier)
	if !ok {
		return nil, errors.New("local setup requires verified GitHub base-branch support")
	}
	if err = worktree.ValidateBranchBaseRef(ref); err != nil {
		return nil, err
	}
	if err = verifier.VerifyBaseBranch(ctx, repository); err != nil {
		return nil, fmt.Errorf("verify GitHub base branch: %w", err)
	}
	repositories := []LocalGitHubRepository{repository}
	// Callers supplying defaults without a settings file retain their additional sources.
	if inMemory && hasRepo {
		for _, configured := range previous.Repositories[1:] {
			if !validLocalIssueSelection(configured.Label, configured.Ref) {
				return nil, errors.New("configured GitHub issue label or ref is invalid")
			}
			observed, err := opts.LocalRuntimeResolver.Repository(ctx, configured.OwnerRepo)
			if err != nil {
				return nil, fmt.Errorf("verify configured GitHub repository: %w", err)
			}
			if observed.RepositoryID != configured.RepositoryID || observed.RepositoryID <= 0 || observed.OwnerRepo == "" || observed.Ref == "" {
				return nil, errors.New("configured GitHub repository identity changed or metadata is incomplete")
			}
			configured.OwnerRepo = observed.OwnerRepo
			if err = worktree.ValidateBranchBaseRef(configured.Ref); err != nil {
				return nil, err
			}
			if err = verifier.VerifyBaseBranch(ctx, configured); err != nil {
				return nil, fmt.Errorf("verify configured GitHub base branch: %w", err)
			}
			repositories = append(repositories, configured)
		}
	}
	if err := validateLocalRepositories(repositories); err != nil {
		return nil, err
	}
	_, _ = fmt.Fprintln(out, "\n  Local execution security (explicit policy):")
	_, _ = fmt.Fprintf(out, "    toolApproval: %s\n    fileRead: %s\n    fileWrite: %s\n    network: %s\n    credentials: %s\n    isolation: %s\n", policy.ToolApproval, policy.FileRead, policy.FileWrite, policy.Network, policy.Credentials, policy.Isolation)
	_, _ = fmt.Fprintln(out, "  host-user is uncontained. ambient-host-login lets the harness use logins available to this OS user.")
	for _, configured := range repositories {
		_, _ = fmt.Fprintf(out, "  GitHub intake: %s (repository ID %d), label %q, ref %q\n", configured.OwnerRepo, configured.RepositoryID, configured.Label, configured.Ref)
	}
	return &LocalRuntimeConfig{ExecutionSecurity: policy, Harness: selected.Harness, Model: selected.Model, ModelAuthor: selected.ModelAuthor, ModelCatalogRevision: selected.ModelCatalogRevision, Repositories: repositories}, nil
}

// FreshHostQueueURL is the file-queue URL a fresh host seeds when the
// operator never authored a config: the local file-queue root under the
// host state home. Exported so `host install` seeds the same URL the
// non-interactive first-run path does.
func FreshHostQueueURL() string {
	return "file://" + statepath.Resolve("queue", "/tmp/.donmai/queue")
}

// FreshHostConfig returns the seed config a fresh host starts from: the
// local file queue plus the explicit execution-security seed the startup
// migration would apply. No harness or repository profile — `host setup`
// adds those. The seed loads under validateConfig and starts without the
// interactive wizard; composition refuses with the operator action until
// setup completes.
func FreshHostConfig() *Config {
	cfg := DefaultConfig()
	cfg.APIVersion = LocalRuntimeConfigAPIVersion
	cfg.Orchestrator.URL = FreshHostQueueURL()
	cfg.LocalRuntime = &LocalRuntimeConfig{ExecutionSecurity: InitialLocalExecutionSecurity()}
	applyDefaults(cfg)
	return cfg
}

// BuildDefaultConfigFromExisting returns a default Config (or the existing
// one) and optionally persists it to configPath.
//
// A fresh host whose operator never authored a config gets a config the
// daemon can actually load: DefaultConfig carries an empty orchestrator URL
// (no vendor default — the operator configures it explicitly), which
// validateConfig refuses. Seeding the local file-queue URL plus the
// explicit execution-security seed the startup migration would apply keeps
// a service-mode start on a fresh host out of the crash loop: with no
// harness or repository profile the file queue still refuses at
// composition time, but with a typed error the operator can act on, not a
// reopened prompt.
func BuildDefaultConfigFromExisting(existing *Config, configPath string) (*Config, error) {
	if configPath != "" {
		if loaded, err := LoadConfig(configPath); err != nil || loaded != nil {
			return loaded, err
		}
	}
	cfg := existing
	if cfg == nil {
		// No config file on disk and no explicit non-file orchestrator
		// URL (env or otherwise): seed the fresh-host file queue (with
		// its explicit execution policy) instead of an empty URL no
		// authored config could ever load. An explicit URL keeps the
		// plain default so stub and platform paths behave as before —
		// the seed decision reads the operator's URL, never a bare
		// env-empty default, so ambient process env alone cannot flip
		// a fresh host back to an in-memory default the next restart
		// cannot see. An explicit stub-mode opt-in (stubModeRequested)
		// also keeps the plain default: the operator asked for the stub
		// daemon, which needs no queue profile, and a service unit
		// never sets it — so a fresh unit still takes the seed.
		if explicitOrchestratorURL() == "" && !stubModeRequested() {
			cfg = FreshHostConfig()
		} else {
			cfg = DefaultConfig()
		}
	}
	if localRuntimeRequested(cfg) {
		if err := ValidateLocalExecutionSecurity(cfg); err != nil {
			return nil, err
		}
	}
	// In-memory seeds and explicit stubs without a loadable URL stay process-only.
	if existing != nil || cfg.Orchestrator.URL == "" && stubModeRequested() {
		return setupResult("", cfg)
	}
	if configPath != "" {
		if err := WriteConfig(configPath, cfg); err != nil {
			return nil, fmt.Errorf("write default config: %w", err)
		}
	}
	return setupResult(configPath, cfg)
}

// explicitOrchestratorURL reports the operator's explicit non-file
// orchestrator URL from the process environment, or "" when none is
// configured. Empty (or a file: URL, which selects the local queue,
// never the stub/platform path) means the non-interactive first run
// seeds the fresh-host file queue. A remote URL keeps the plain default
// so stub registration and platform polling behave as before.
func explicitOrchestratorURL() string {
	raw := strings.TrimSpace(os.Getenv("DONMAI_ORCHESTRATOR_URL"))
	if raw == "" || strings.HasPrefix(strings.ToLower(raw), "file:") {
		return ""
	}
	return raw
}

// ── prompt helpers ───────────────────────────────────────────────────────

func promptDefault(r *bufio.Reader, w io.Writer, question, def string) (string, bool, error) {
	_, _ = fmt.Fprintf(w, "  %s [%s]: ", question, def)
	line, err := readLine(r)
	if line == "" {
		return def, false, err
	}
	return line, true, err
}

func promptInt(r *bufio.Reader, w io.Writer, question string, def int) (int, bool, error) {
	s, typed, err := promptDefault(r, w, question, strconv.Itoa(def))
	if err != nil || !typed {
		return def, false, err
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return def, false, nil
	}
	return n, true, nil
}

func confirmYes(r *bufio.Reader, w io.Writer, question string, defaultYes bool) bool {
	yes, _, _ := confirmAnswer(r, w, question, defaultYes)
	return yes
}

// confirmAnswer distinguishes accepting the default from an explicit opt-out.
func confirmAnswer(r *bufio.Reader, w io.Writer, question string, defaultYes bool) (yes, answered bool, err error) {
	hint := "[Y/n]"
	if !defaultYes {
		hint = "[y/N]"
	}
	_, _ = fmt.Fprintf(w, "%s %s: ", question, hint)
	line, err := readLine(r)
	if err != nil {
		return false, false, err
	}
	if line == "" {
		return defaultYes, false, nil
	}
	return strings.HasPrefix(strings.ToLower(line), "y"), true, nil
}

func readLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// suggestedGitRemote returns the remote URL setup may suggest. When there is
// none it prints one line that says why, and setup goes on without one.
func suggestedGitRemote(out io.Writer, opts WizardOptions) string {
	if opts.DetectGitRemote != nil {
		if remote := opts.DetectGitRemote(); remote != "" {
			return remote
		}
		_, _ = fmt.Fprintln(out, "  No repository suggested: no git remote named origin was found here.")
		return ""
	}
	limit := opts.gitRemoteTimeout
	if limit <= 0 {
		limit = gitRemoteSuggestionTimeout
	}
	remote, err := detectGitRemote(limit)
	switch {
	case errors.Is(err, exec.ErrNotFound):
		_, _ = fmt.Fprintln(out, "  No repository suggested: git is not available.")
	case errors.Is(err, errGitRemoteUnfinished):
		_, _ = fmt.Fprintf(out, "  No repository suggested: %q did not finish within %s.\n", "git remote get-url origin", limit)
	case err != nil || remote == "":
		_, _ = fmt.Fprintln(out, "  No repository suggested: no git remote named origin was found here.")
	}
	return remote
}

// detectGitRemote runs "git remote get-url origin" in the working directory
// under limit. On the limit it stops git's whole process group and returns
// errGitRemoteUnfinished.
func detectGitRemote(limit time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "remote", "get-url", "origin")
	// Stdin stays nil, which os/exec connects to the null device: git reads
	// end of input and never waits on the user. Git asks for credentials on
	// the terminal itself, not on stdin, so GIT_TERMINAL_PROMPT=0 is what
	// stops that prompt. get-url only reads config: it contacts no remote
	// (no askpass or credential helper runs) and opens no editor, and git
	// starts no pager because stdout is a pipe, so nothing else is set. The
	// rest of the environment is kept so url.<base>.insteadOf in the user's
	// config still rewrites the URL as before.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	configureSessionProcessGroup(cmd)
	cmd.Cancel = func() error { return killSessionProcessGroup(cmd) }
	cmd.WaitDelay = gitRemoteSuggestionWaitDelay
	raw, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", fmt.Errorf("git remote get-url origin %w within %s", errGitRemoteUnfinished, limit)
		}
		return "", fmt.Errorf("git remote get-url origin: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

// setupRepositoryKey compares transport spellings without changing stored sources or IDs.
func setupRepositoryKey(source string) string {
	_, rest, hasScheme := strings.Cut(source, "://")
	if hasScheme {
		source = rest
	}
	host, path, _ := strings.Cut(source, "/")
	if _, rest, ok := strings.Cut(host, "@"); ok {
		host = rest
	}
	if !hasScheme {
		host = strings.Replace(host, ":", "/", 1)
	}
	return normalizeRepositorySource(strings.ToLower(host + "/" + path))
}

// setupProjectID names a new project after its repository, with as much of the
// path as it takes to differ from the stored projects.
func setupProjectID(repo string, projects []ProjectConfig) string {
	source := strings.TrimRight(repo, "/")
	id := source
	for end := len(source); end > 0; {
		end = strings.LastIndex(source[:end], "/")
		id = source[end+1:]
		if !slices.ContainsFunc(projects, func(p ProjectConfig) bool { return p.ID == id }) {
			break
		}
	}
	return id
}

// remoteToRepository normalises a git remote URL to "host/org/repo" form.
func remoteToRepository(remote string) string {
	out := remote
	out = strings.TrimPrefix(out, "git@")
	out = strings.TrimPrefix(out, "https://")
	out = strings.TrimPrefix(out, "http://")
	// First colon → slash (ssh hosts).
	if i := strings.Index(out, ":"); i >= 0 {
		out = out[:i] + "/" + out[i+1:]
	}
	out = strings.TrimSuffix(out, ".git")
	return out
}

func minOf(a, b int) int {
	if a < b {
		return a
	}
	return b
}
