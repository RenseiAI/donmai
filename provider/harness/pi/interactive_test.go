package pi

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/internal/testexec"
	"github.com/RenseiAI/donmai/internal/testlimit"
)

func TestSpawn_Interactive_InjectRequiresTrustedDurableReceipt(t *testing.T) {
	p := newFakeInteractivePiProvider(t, "sleep 60\n")
	h, err := p.Spawn(t.Context(), agent.Spec{
		Cwd: t.TempDir(), Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	for _, text := range []string{"queued peer input", "queued peer input", "different delivery"} {
		err := h.Inject(t.Context(), text)
		if !errors.Is(err, agent.ErrUnsupported) || !errors.Is(err, ErrInteractiveReceiptUnavailable) {
			t.Fatalf("Inject must classify the missing durable receipt and remain unsupported; got %v", err)
		}
	}
	if _, ok := h.(agent.NoticeChannelCapable); ok {
		t.Fatal("interactive activity must not expose an applied-receipt channel")
	}
}

// TestSpawn_Interactive_ClaimExtensionLoadsSecondByExplicitPath proves the
// host-owned applied-receipt extension rides a TRUSTED interactive spawn on
// its own explicit `-e` path — boundary first, receipt extension second,
// caller deliveries after — and never by workspace discovery. The fake pi
// records its argv; the assertion reads the recorded load order off it.
//
// RED proof: drop noticeClaimPath from the extensionPaths list in
// spawnInteractive and the claim path vanishes from the argv.
func TestSpawn_Interactive_ClaimExtensionLoadsSecondByExplicitPath(t *testing.T) {
	workdir := t.TempDir()
	p := newFakeInteractivePiProvider(t, captureArgvEnvScript)
	p.trustedExtensions = []TrustedExtensionIdentity{{ID: noticeClaimDeliveryID, Digest: noticeClaimSHA()}}
	h, err := p.Spawn(context.Background(), agent.Spec{
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	awaitPTYExit(t, h)
	argv := argvLines(readCapturedFile(t, workdir, "argv.txt"))
	var loads []string
	for i := 0; i+1 < len(argv); i++ {
		if argv[i] == "-e" {
			loads = append(loads, argv[i+1])
		}
	}
	if len(loads) != 2 {
		t.Fatalf("-e load paths = %q, want exactly [boundary, notice-claim]", loads)
	}
	if filepath.Base(loads[0]) != extensionFileName {
		t.Errorf("first -e load = %q, want the boundary extension %q", loads[0], extensionFileName)
	}
	if filepath.Base(loads[1]) != noticeClaimFileName {
		t.Errorf("second -e load = %q, want the applied-receipt extension %q", loads[1], noticeClaimFileName)
	}
	if !slices.Contains(argv, "--no-extensions") {
		t.Errorf("interactive argv missing --no-extensions; workspace discovery must stay off: %q", argv)
	}
}

// TestSpawn_Interactive_UntrustedClaimExtensionRefusesDelivery proves the
// spawn-stamped trust verdict defaults to ABSENT: without an embedder that
// trusts the receipt extension, the child env carries no trust bit — so the
// claim command refuses every delivery (the fixture proof) rather than
// minting receipts no host verified.
//
// RED proof: stamp the trust bit unconditionally in interactiveExecEnv and
// this test fails.
func TestSpawn_Interactive_UntrustedClaimExtensionRefusesDelivery(t *testing.T) {
	t.Parallel()
	layout := newSessionLayout(t.TempDir())
	env := interactiveChildEnv(agent.Spec{Cwd: t.TempDir()}, layout)
	if _, present := env[noticeClaimTrustEnvVar]; present {
		t.Errorf("unstamped interactive child env carries %s; the trust verdict belongs to the spawn, not the caller", noticeClaimTrustEnvVar)
	}
	// A caller-supplied copy is dropped by the partition before it ever
	// reaches the child: childEnvRefused owns the harness prefix.
	spec := agent.Spec{Cwd: t.TempDir(), Env: map[string]string{noticeClaimTrustEnvVar: "1"}}
	parts := interactiveChildEnvParts(spec)
	for _, kv := range parts.exec {
		if strings.HasPrefix(kv, noticeClaimTrustEnvVar+"=") {
			t.Errorf("caller-stamped %s survived the partition: %q", noticeClaimTrustEnvVar, kv)
		}
	}
	for _, b := range parts.deferred {
		if b.Env == noticeClaimTrustEnvVar {
			t.Errorf("caller-stamped %s survived into the credential file: %+v", noticeClaimTrustEnvVar, b)
		}
	}
}

// TestNoticeClaimTrusted_RequiresExactDigestAndNoShadow pins the spawn's
// trust verdict: true only when the compiled embedder's trusted set names
// the exact embedded digest AND no caller delivery shadows the claim ID.
// A peer pack carrying the same command name races the host copy for the
// invocation, so the verdict fails closed.
func TestNoticeClaimTrusted_RequiresExactDigestAndNoShadow(t *testing.T) {
	t.Parallel()
	trusted := []TrustedExtensionIdentity{{ID: noticeClaimDeliveryID, Digest: noticeClaimSHA()}}
	if !noticeClaimTrusted(trusted, nil) {
		t.Error("exact embedded digest in the trusted set must verify")
	}
	if noticeClaimTrusted(nil, nil) {
		t.Error("empty trusted set must not verify")
	}
	if noticeClaimTrusted([]TrustedExtensionIdentity{{ID: noticeClaimDeliveryID, Digest: strings.Repeat("0", 64)}}, nil) {
		t.Error("stale digest in the trusted set must not verify")
	}
	if noticeClaimTrusted(trusted, []agent.ExtensionDelivery{{ID: noticeClaimDeliveryID}}) {
		t.Error("caller delivery shadowing the claim ID must fail the verdict closed")
	}
}

// TestSpawn_Interactive_TrustVerdictStampedOnlyWhenTrusted is the
// Spawn-level pin for the trust verdict: it drives the production Spawn
// entry point and reads the stamped verdict off the child's captured env.
// Only an exact-digest trusted set with no caller shadow stamps
// DONMAI_NOTICE_CLAIM_TRUST=1; every other shape leaves it absent.
//
// RED proof: force claimTrusted true at the Spawn call site and the
// untrusted/shadow rows stamp; force it false and the trusted row stays
// absent — both mutants stay GREEN without this test.
func TestSpawn_Interactive_TrustVerdictStampedOnlyWhenTrusted(t *testing.T) {
	trusted := []TrustedExtensionIdentity{{ID: noticeClaimDeliveryID, Digest: noticeClaimSHA()}}
	stale := []TrustedExtensionIdentity{{ID: noticeClaimDeliveryID, Digest: strings.Repeat("0", 64)}}
	shadowBody := []byte("export default function activate(pi) {}\n")
	shadow := []agent.ExtensionDelivery{{ID: noticeClaimDeliveryID, Kind: agent.ExtensionDeliveryInline, Source: shadowBody, Basename: "shadow.ts", Digest: sha256Hex(shadowBody)}}
	cases := []struct {
		name    string
		trusted []TrustedExtensionIdentity
		shadow  []agent.ExtensionDelivery
		want    string
	}{
		{name: "trusted stamps", trusted: trusted, want: "DONMAI_NOTICE_CLAIM_TRUST=[1]"},
		{name: "untrusted absent", trusted: nil, want: "DONMAI_NOTICE_CLAIM_TRUST=[]"},
		{name: "stale digest absent", trusted: stale, want: "DONMAI_NOTICE_CLAIM_TRUST=[]"},
		{name: "shadow fails closed", trusted: trusted, shadow: shadow, want: "DONMAI_NOTICE_CLAIM_TRUST=[]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			workdir := t.TempDir()
			p := newFakeInteractivePiProvider(t, captureArgvEnvScript)
			p.trustedExtensions = tc.trusted
			spec := agent.Spec{Cwd: workdir, Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24}, AdditionalExtensions: tc.shadow}
			h, err := p.Spawn(context.Background(), spec)
			if err != nil {
				t.Fatalf("Spawn: %v", err)
			}
			t.Cleanup(func() { _ = h.Stop(context.Background()) })
			awaitPTYExit(t, h)
			env := readCapturedFile(t, workdir, "env.txt")
			if !strings.Contains(env, tc.want) {
				t.Errorf("captured child env missing %q; got:\n%s", tc.want, env)
			}
		})
	}
}

// TestSpawn_Interactive_UntrustedLoadsBoundaryOnly pins the M1 load gate:
// an untrusted spawn never registers `/donmai-claim` — the boundary rides
// alone — while a trusted spawn loads boundary then claim. The env bit is
// only a per-event re-check; the load gate is the boundary.
//
// RED proof: always append the claim path in spawnInteractive and the
// untrusted row loads two; never append it and the trusted row loads one.
func TestSpawn_Interactive_UntrustedLoadsBoundaryOnly(t *testing.T) {
	spawnLoads := func(t *testing.T, trusted []TrustedExtensionIdentity) []string {
		t.Helper()
		workdir := t.TempDir()
		p := newFakeInteractivePiProvider(t, captureArgvEnvScript)
		p.trustedExtensions = trusted
		h, err := p.Spawn(context.Background(), agent.Spec{
			Cwd:         workdir,
			Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
		})
		if err != nil {
			t.Fatalf("Spawn: %v", err)
		}
		t.Cleanup(func() { _ = h.Stop(context.Background()) })
		awaitPTYExit(t, h)
		argv := argvLines(readCapturedFile(t, workdir, "argv.txt"))
		var loads []string
		for i := 0; i+1 < len(argv); i++ {
			if argv[i] == "-e" {
				loads = append(loads, argv[i+1])
			}
		}
		return loads
	}
	untrusted := spawnLoads(t, nil)
	if len(untrusted) != 1 || filepath.Base(untrusted[0]) != extensionFileName {
		t.Fatalf("untrusted -e loads = %q, want only the boundary %q", untrusted, extensionFileName)
	}
	trusted := spawnLoads(t, []TrustedExtensionIdentity{{ID: noticeClaimDeliveryID, Digest: noticeClaimSHA()}})
	if len(trusted) != 2 || filepath.Base(trusted[0]) != extensionFileName || filepath.Base(trusted[1]) != noticeClaimFileName {
		t.Fatalf("-e loads = %q, want [boundary %q, claim %q]", trusted, extensionFileName, noticeClaimFileName)
	}
}

// captureArgvEnvScript is the fake-pi body the fixture tests use. It dumps its
// own argv (one element per line so an argument containing spaces still lands on
// one line) and the provider-pin / handshake / home env vars to files in the
// session cwd, then exits immediately — no PTY interaction is needed for the
// argv+env assertions. DONMAI_PI_HANDSHAKE is wrapped in brackets so an ABSENT
// value is distinguishable from any value at all. DONMAI_PI_KEY is captured
// the same way: since credentials moved to the session file, the child env
// must carry NO key — an absent value proves it — while the file named by
// DONMAI_PI_CREDENTIALS_FILE carries it. The file is COPIED beside the
// capture rather than echoed into env.txt: its environment section holds
// the session's other bindings, and a failure message must never print
// them.
const captureArgvEnvScript = `
printf '%s\n' "$@" > "$PWD/argv.txt"
{
  printf 'DONMAI_PI_BASE_URL=%s\n' "$DONMAI_PI_BASE_URL"
  printf 'DONMAI_PI_API=%s\n' "$DONMAI_PI_API"
  printf 'DONMAI_PI_MODEL=%s\n' "$DONMAI_PI_MODEL"
  printf 'DONMAI_PI_KEY=[%s]\n' "$DONMAI_PI_KEY"
  printf 'DONMAI_PI_HANDSHAKE=[%s]\n' "$DONMAI_PI_HANDSHAKE"
  printf 'DONMAI_PI_CREDENTIALS_FILE=%s\n' "$DONMAI_PI_CREDENTIALS_FILE"
  if [ -n "$DONMAI_PI_CREDENTIALS_FILE" ] && [ -f "$DONMAI_PI_CREDENTIALS_FILE" ]; then
    cp "$DONMAI_PI_CREDENTIALS_FILE" "$PWD/credential-file.json"
    printf 'CREDENTIAL-FILE:PRESENT\n'
  else
    printf 'CREDENTIAL-FILE:ABSENT\n'
  fi
  printf 'DONMAI_PI_PRICES_BOUND=%s\n' "$DONMAI_PI_PRICES_BOUND"
  printf 'DONMAI_PI_PRICE_INPUT=%s\n' "$DONMAI_PI_PRICE_INPUT"
  printf 'DONMAI_PI_PRICE_OUTPUT=%s\n' "$DONMAI_PI_PRICE_OUTPUT"
  printf 'DONMAI_PI_PRICE_CACHE_READ=%s\n' "$DONMAI_PI_PRICE_CACHE_READ"
  printf 'DONMAI_PI_PRICE_CACHE_WRITE=%s\n' "$DONMAI_PI_PRICE_CACHE_WRITE"
  printf 'DONMAI_NOTICE_CLAIM_TRUST=[%s]\n' "$DONMAI_NOTICE_CLAIM_TRUST"
  printf 'PI_HOME=%s\n' "$PI_HOME"
} > "$PWD/env.txt"
`

// newFakeInteractivePiProvider builds a pi Provider whose binary is a fake
// script, so the interactive PTY spawn mode can be exercised without the real
// `pi`. The Provider is constructed by field (same package) to skip the
// version-pin probe New performs — the probe is irrelevant to argv/env wiring.
func newFakeInteractivePiProvider(t *testing.T, script string) *Provider {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("pty spawn tests are unix-only")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-pi")
	if err := testexec.WriteFile(bin, []byte("#!/bin/bash\n"+script), 0o755); err != nil { //nolint:gosec // test fixture needs the exec bit
		t.Fatal(err)
	}
	return &Provider{binary: bin}
}

// awaitPTYExit drains h.Events() until the channel closes, so the capture files
// the fake script wrote are guaranteed present on disk by the time the test
// reads them.
func awaitPTYExit(t *testing.T, h agent.Handle) {
	t.Helper()
	deadline := time.After(testlimit.Hang)
	for {
		select {
		case _, ok := <-h.Events():
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for fake pi exit")
		}
	}
}

func readCapturedFile(t *testing.T, workdir, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(workdir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func argvLines(captured string) []string {
	trimmed := strings.TrimRight(captured, "\n")
	if trimmed == "" {
		return nil
	}
	return strings.Split(trimmed, "\n")
}

func flagValue(argv []string, flag string) (string, bool) {
	i := slices.Index(argv, flag)
	if i < 0 || i+1 >= len(argv) {
		return "", false
	}
	return argv[i+1], true
}

// TestSpawn_SeedTransformReachesChildArgvLast is the load-bearing proof
// that the production Spawn path carries the seed for a leading-dash
// prompt: the fake binary echoes its full argv to a file, and the test
// asserts the tail is the transformed seed through Spawn (not only the
// argv helper). RED proof: pass the seed through untransformed and the
// tail is the raw seed instead.
func TestSpawn_SeedTransformReachesChildArgvLast(t *testing.T) {
	workdir := t.TempDir()
	const seed = "-fix the bug"
	p := newFakeInteractivePiProvider(t, captureArgvEnvScript)

	h, err := p.Spawn(context.Background(), agent.Spec{
		Prompt:      seed,
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	awaitPTYExit(t, h)

	argv := argvLines(readCapturedFile(t, workdir, "argv.txt"))
	if len(argv) == 0 || argv[len(argv)-1] != piSeedMessage(seed) {
		t.Fatalf("child argv does not end with the transformed seed %q: %q", piSeedMessage(seed), argv)
	}
	if argv[len(argv)-1] != " "+seed {
		t.Fatalf("child argv tail = %q, want the seed neutralised with a leading space", argv[len(argv)-1])
	}
}

// D4: a gateway-backed binding (the Host:direct + external BaseURL shape an
// endpoint-binding producer emits for an aggregator reached directly) reaches the interactive
// PTY child as BOTH the `--provider donmai --model <slug>` pin argv AND the
// DONMAI_PI_* pin env + the mirrored DONMAI_PI_KEY — because Spawn ran
// applyEndpoint BEFORE the interactive/headless split, so the interactive lane
// consumes the binding from birth. RED proof: remove the modelPinArgs(spec) call
// from interactiveArgs, or move applyEndpoint back inside launch, and the pin
// argv/env vanish from the child.
//
// The catalog slug deliberately uses a "agg-vendor/" prefix that is NOT one
// of pi's built-in providers (builtin_providers.go): this fixture is an
// aggregator's OWN naming convention riding a Host:direct + external
// BaseURL binding that must be preserved verbatim — nativeProviderPin
// (spec_translation.go) only reroutes a RECOGNIZED built-in-provider prefix.
// See builtin_providers_test.go for that split and
// spec_translation_test.go's TestNativeProviderPin /
// TestModelPinArgs_NativeBuiltinProviderRouting for the case where the
// prefix IS recognized and this cell's BaseURL is correctly NOT the one
// consulted.
func TestSpawn_Interactive_PinArgvAndEnvFromBinding(t *testing.T) {
	workdir := t.TempDir()
	p := newFakeInteractivePiProvider(t, captureArgvEnvScript)

	h, err := p.Spawn(context.Background(), agent.Spec{
		Model:       "should-lose-to-endpoint-model",
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
		Endpoint: &agent.EndpointBinding{
			// The real gateway-pi cell: an aggregator reached DIRECTLY over the
			// openai-chat dialect surface, the model named by the full catalog
			// slug, the key riding the binding env.
			Company:  agent.CompanyAnthropic,
			Model:    "agg-vendor/claude-3-haiku",
			Protocol: agent.ProtoOpenAIChat,
			Host:     agent.HostDirect,
			BaseURL:  "https://ai-gateway.invalid/v1",
			Env:      map[string]string{"OPENAI_API_KEY": "gw-secret"},
		},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	awaitPTYExit(t, h)

	argv := argvLines(readCapturedFile(t, workdir, "argv.txt"))
	// Provider pin: --provider donmai --model <slug>, with the binding's model
	// winning over Spec.Model (applyEndpoint honored Endpoint.Model).
	provider, hasProvider := flagValue(argv, "--provider")
	if !hasProvider || provider != pinnedProviderName {
		t.Errorf("--provider = %q (present=%v), want %q; argv: %q", provider, hasProvider, pinnedProviderName, argv)
	}
	model, hasModel := flagValue(argv, "--model")
	if !hasModel || model != "agg-vendor/claude-3-haiku" {
		t.Errorf("--model = %q (present=%v), want the endpoint slug; argv: %q", model, hasModel, argv)
	}
	// Session-isolation posture: the embedded extension is loaded explicitly and
	// nothing else is discovered, so the "donmai" provider registration cannot be
	// shadowed.
	for _, want := range []string{"-e", "--no-extensions", "--session-dir"} {
		if !slices.Contains(argv, want) {
			t.Errorf("interactive argv missing %q; argv: %q", want, argv)
		}
	}

	env := readCapturedFile(t, workdir, "env.txt")
	for _, want := range []string{
		"DONMAI_PI_BASE_URL=https://ai-gateway.invalid/v1",
		"DONMAI_PI_API=openai-completions",
		"DONMAI_PI_MODEL=agg-vendor/claude-3-haiku",
	} {
		if !strings.Contains(env, want) {
			t.Errorf("captured PTY-child env missing %q; got:\n%s", want, env)
		}
	}
	// The session credential rides the credential FILE, never the child env:
	// the env carries no key value, only the file's path.
	if !strings.Contains(env, "DONMAI_PI_KEY=[]") {
		t.Errorf("interactive child env must carry no session key value; got:\n%s", env)
	}
	_ = credentialPathFromCapturedEnv(t, env)
	got := credentialValuesFromCapture(t, workdir)
	if got[PiKeyEnvVar] != "gw-secret" {
		t.Errorf("credential file %s = %q, want the binding key", PiKeyEnvVar, got[PiKeyEnvVar])
	}
	// The interactive spawn NEVER sets the handshake token — the extension's
	// RPC-mode handshake is skipped, so no UI artifact renders in the TUI.
	// The capture prints the child's complete environment (the PTY host
	// inherits nothing past the allowlist), and the session credential never
	// rides it.
	if !strings.Contains(env, "DONMAI_PI_HANDSHAKE=[]") {
		t.Errorf("interactive child env carries a handshake token; got:\n%s", env)
	}
	for _, line := range strings.Split(env, "\n") {
		if strings.Contains(line, "gw-secret") {
			t.Errorf("interactive child env carries the session credential value: %q", line)
		}
	}
}

// credentialPathFromCapturedEnv extracts the credential-file path the fake pi
// captured from its env, failing the test when the session has no rail.
func credentialPathFromCapturedEnv(t *testing.T, env string) string {
	t.Helper()
	for _, line := range strings.Split(env, "\n") {
		if path, ok := strings.CutPrefix(line, credentialFileEnvVar+"="); ok && strings.TrimSpace(path) != "" {
			return strings.TrimSpace(path)
		}
	}
	t.Fatalf("captured child env carries no %s pointer; got:\n%s", credentialFileEnvVar, env)
	return ""
}

// credentialValuesFromCapture reads the credentials section of the
// credential-file copy the fake pi captured while the file still existed
// (the PTY cleanup removes the file when the child exits, so the path alone
// is unreadable after awaitPTYExit).
func credentialValuesFromCapture(t *testing.T, workdir string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(workdir, "credential-file.json")) //nolint:gosec // test-owned capture path
	if err != nil {
		t.Fatalf("credential file was absent when the child started: %v", err)
	}
	got, err := readSessionCredentialMap(raw)
	if err != nil {
		t.Fatalf("decode captured credential file: %v", err)
	}
	return got
}

// TestSpawn_Interactive_NilBindingParity pins the nil-binding shape: with no
// endpoint resolved, the interactive argv carries a PLAIN --model (no
// --provider pin, so pi resolves its own provider) and the pin base URL is
// empty — byte-consistent with the design's "unbound session" case and never
// conjuring a gateway pin from nowhere.
func TestSpawn_Interactive_NilBindingParity(t *testing.T) {
	workdir := t.TempDir()
	p := newFakeInteractivePiProvider(t, captureArgvEnvScript)

	h, err := p.Spawn(context.Background(), agent.Spec{
		Model:       "local-model",
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
		// Endpoint intentionally nil: no binding resolved.
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	awaitPTYExit(t, h)

	argv := argvLines(readCapturedFile(t, workdir, "argv.txt"))
	if slices.Contains(argv, "--provider") {
		t.Errorf("nil-binding interactive argv must not pin a provider; argv: %q", argv)
	}
	model, hasModel := flagValue(argv, "--model")
	if !hasModel || model != "local-model" {
		t.Errorf("--model = %q (present=%v), want plain Spec.Model; argv: %q", model, hasModel, argv)
	}

	env := readCapturedFile(t, workdir, "env.txt")
	// The pin base URL var is present but EMPTY for an unbound session — never a
	// gateway URL conjured from nowhere.
	if !strings.Contains(env, "DONMAI_PI_BASE_URL=\n") {
		t.Errorf("nil-binding interactive child should carry an EMPTY pin base URL; got:\n%s", env)
	}
	if strings.Contains(env, "DONMAI_PI_BASE_URL=https") {
		t.Errorf("nil-binding interactive child carries a non-empty pin base URL; got:\n%s", env)
	}
	// A keyless session carries no key: the child env has none, and the
	// credential file (present only to carry the session's other bindings in
	// its environment section) has an empty credentials section.
	if !strings.Contains(env, "DONMAI_PI_KEY=[]") {
		t.Errorf("keyless interactive child env carries a session key; got:\n%s", env)
	}
	if strings.Contains(env, "CREDENTIAL-FILE:PRESENT") {
		if got := credentialValuesFromCapture(t, workdir); len(got) != 0 {
			names := make([]string, 0, len(got))
			for name := range got {
				names = append(names, name)
			}
			t.Errorf("keyless session filed credentials under %v; want none", names)
		}
	}
}

// TestSpawn_Interactive_DonmaiPiKeyMirrorSurvivesPreset proves the interactive
// lane inherits applyEndpoint's "mirror the cell key onto DONMAI_PI_KEY only if
// not already set" rule: a snapshot-provided DONMAI_PI_KEY on Spec.Env survives
// even when the binding env carries a DIFFERENT key. This is the credential
// precedence a cell-aware env fan-out relies on.
func TestSpawn_Interactive_DonmaiPiKeyMirrorSurvivesPreset(t *testing.T) {
	workdir := t.TempDir()
	p := newFakeInteractivePiProvider(t, captureArgvEnvScript)

	h, err := p.Spawn(context.Background(), agent.Spec{
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
		Env:         map[string]string{PiKeyEnvVar: "snapshot-key-wins"},
		Endpoint: &agent.EndpointBinding{
			Company:  agent.CompanyAnthropic,
			Model:    "agg-vendor/claude-3-haiku",
			Protocol: agent.ProtoOpenAIChat,
			Host:     agent.HostDirect,
			BaseURL:  "https://ai-gateway.invalid/v1",
			Env:      map[string]string{"OPENAI_API_KEY": "binding-key-loses"},
		},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	awaitPTYExit(t, h)

	env := readCapturedFile(t, workdir, "env.txt")
	if !strings.Contains(env, "DONMAI_PI_KEY=[]") {
		t.Errorf("interactive child env must carry no session key value; got:\n%s", env)
	}
	got := credentialValuesFromCapture(t, workdir)
	if got[PiKeyEnvVar] != "snapshot-key-wins" {
		t.Errorf("credential file %s = %q, want the pre-set snapshot key to win", PiKeyEnvVar, got[PiKeyEnvVar])
	}
}

// TestInteractiveChildEnv_OmitsHandshakeTokenVsHeadless is the fast unit-level
// companion to the fixture tests: it pins the TWO differences between the
// interactive and headless child env at the seam. The headless composeChildEnv
// carries the per-session handshake token; the interactive interactiveChildEnv
// omits it (so the extension's RPC-mode handshake is skipped) while still
// carrying the provider pin. And NEITHER lane carries a credential value:
// the resolved cell key rides the session credential file on both.
// RED proof: add piHandshakeEnvVar to interactiveChildEnv and this test
// fails; the headless handshake gate would then wrongly appear reachable
// from a PTY child that has no RPC consumer.
func TestInteractiveChildEnv_OmitsHandshakeTokenVsHeadless(t *testing.T) {
	t.Parallel()
	cwd := t.TempDir()
	layout := newSessionLayout(cwd)
	spec := agent.Spec{
		Cwd: cwd,
		Env: map[string]string{PiKeyEnvVar: "k"},
		Endpoint: &agent.EndpointBinding{
			Model: "agg-vendor/claude-3-haiku", Protocol: agent.ProtoOpenAIChat,
			Host: agent.HostDirect, BaseURL: "https://ai-gateway.invalid/v1",
		},
	}

	// Headless carries the token; interactive omits it.
	headless := composeChildEnv(spec, layout, "sess-token")
	if !hasEnvVal(headless, piHandshakeEnvVar, "sess-token") {
		t.Fatalf("headless child env must carry the handshake token")
	}
	inter := interactiveChildEnv(spec, layout)
	if _, present := inter[piHandshakeEnvVar]; present {
		t.Errorf("interactive child env must NOT carry the handshake token; got %q", inter[piHandshakeEnvVar])
	}
	// The interactive env still carries the provider pin + config-home redirect.
	if inter[piBaseURLEnvVar] != "https://ai-gateway.invalid/v1" {
		t.Errorf("interactive child env missing the provider pin base URL: %v", inter)
	}
	// The resolved cell key rides the credential file, never either env —
	// not as a value, and not as a name: the interactive env is the child's
	// complete environment (the PTY host inherits nothing past it), so no
	// credential name needs an empty shadow and none is present.
	for name, value := range inter {
		if isSessionCredentialName(name) {
			t.Errorf("interactive child env defines credential name %s (%q); it must be absent", name, value)
		}
	}
	for _, e := range headless {
		if isSessionCredentialEnv(e) {
			t.Errorf("headless child env must NOT carry a credential-named entry; got %q", e)
		}
	}
	if entries := sessionCredentialEntries(spec); len(entries) != 1 || entries[0].Value != "k" {
		t.Errorf("session credential entries = %+v, want the one resolved cell key", entries)
	}
	if inter[piCodingAgentDirEnvVar] != layout.agentHome {
		t.Errorf("interactive child env missing the agent-home redirect: %v", inter)
	}
	if inter[piCodingAgentSessionDirEnvVar] != layout.root {
		t.Errorf("interactive child env missing the session-dir redirect: %v", inter)
	}
	// D4.3 covers the interactive lane too, not just headless.
	if inter[piOfflineEnvVar] != "1" {
		t.Errorf("interactive child env missing the PI_OFFLINE default: %v", inter)
	}
	if inter[piSkipVersionCheckEnvVar] != "1" {
		t.Errorf("interactive child env missing the PI_SKIP_VERSION_CHECK default: %v", inter)
	}
}

// TestSpawn_Interactive_AdmissionFlipsDenyToAccept is the RED-first proof for the
// ValidateSpecCapabilities gate (agent/harness.go): before this cell that gate
// fail-closed any Spec.Interactive against pi (SupportsInteractivePTY defaulted
// false) with a typed SpecAdmissionError; now that pi declares the capability it
// ACCEPTS. RED proof: set SupportsInteractivePTY back to false in manifest.go and
// this assertion (and the whole interactive spawn path) fails closed again — the
// exact behavior TestPrepareHarnessRejectsUnsupportedFlatSpecCapabilities pins
// for a non-PTY harness.
func TestSpawn_Interactive_AdmissionFlipsDenyToAccept(t *testing.T) {
	t.Parallel()
	if err := agent.ValidateSpecCapabilities(agent.Spec{Interactive: &agent.InteractiveSpec{}}, (&Provider{}).Manifest()); err != nil {
		t.Fatalf("interactive spec must be admitted now that pi declares SupportsInteractivePTY; got %v", err)
	}
}

// TestInteractiveProfiles_TellCoarseTruthNoInjectedBoundary pins the D6-truthful
// manifest declarations for the interactive profiles: coarse PTY lifecycle +
// terminal-cast replay, and — critically — NO pi_handshake_policy_extension claim
// (the human at the terminal + pi's native approval UI is the authority in PTY
// mode). The headless profile's injected-boundary claim is unchanged, proving
// the interactive profile does not inherit headless evidence.
//
// NativeToolPolicyDelivery is the one exception, and a deliberate one (sibling
// of a platform stamp-tier fix): the interactive profile now answers
// the allowed/disallowed-tools channel with ToolDeliveryPiInteractiveLocalToolPolicy
// — a LOCAL, no-RPC match inside the same loaded extension, never the RPC-backed
// handshake+adjudication boundary ToolDeliveryPiInjectedBoundary names. The
// assertion below still pins that the interactive profile does NOT claim the
// injected/handshake boundary itself, and PermissionConfigDelivery still stays
// Unsupported (the richer regex/containment/default-decision engine still needs
// the Go round trip this lane does not run).
func TestInteractiveProfiles_TellCoarseTruthNoInjectedBoundary(t *testing.T) {
	t.Parallel()
	m := (&Provider{}).Manifest()

	tl, ok := m.ToolLifecycleProfile(agent.PromptModeHumanControlled)
	if !ok {
		t.Fatal("pi manifest declares no interactive tool-lifecycle profile")
	}
	if tl.ID != "pi/interactive/tool-lifecycle-v6" {
		t.Fatalf("interactive tool-lifecycle profile=%q, want exact v6 re-registration", tl.ID)
	}
	for _, profile := range m.ToolLifecycle {
		if profile.ID == "pi/interactive/tool-lifecycle-v5" {
			t.Fatal("old v5 interactive profile remained registered")
		}
	}
	if tl.LifecycleDelivery != agent.ToolDeliveryCoarsePTYEvents || tl.LifecycleFidelity != agent.EvidenceCoarse {
		t.Errorf("interactive lifecycle = %q/%q, want coarse PTY events", tl.LifecycleDelivery, tl.LifecycleFidelity)
	}
	if tl.ReplayDelivery != agent.ToolDeliveryTerminalCastReplay || tl.ReplayFidelity != agent.EvidenceCoarse {
		t.Errorf("interactive replay = %q/%q, want coarse terminal-cast replay", tl.ReplayDelivery, tl.ReplayFidelity)
	}
	if tl.NativeToolPolicyDelivery != agent.ToolDeliveryPiInteractiveLocalToolPolicy {
		t.Errorf("interactive native policy = %q, want the local (no-RPC) tool-policy delivery", tl.NativeToolPolicyDelivery)
	}
	if tl.PermissionConfigDelivery != agent.ToolDeliveryUnsupported {
		t.Errorf("interactive profile must still NOT claim an injected permission-config boundary; got %q", tl.PermissionConfigDelivery)
	}

	// The headless profile keeps its injected-boundary claim — the interactive
	// profile did not inherit it, and did not weaken it.
	head, ok := m.ToolLifecycleProfile(agent.PromptModeAutonomous)
	if !ok {
		t.Fatal("pi manifest lost its headless tool-lifecycle profile")
	}
	if head.NativeToolPolicyDelivery != agent.ToolDeliveryPiInjectedBoundary {
		t.Errorf("headless native policy = %q, want the injected boundary intact", head.NativeToolPolicyDelivery)
	}

	pp, ok := m.PromptProfile(agent.PromptModeHumanControlled)
	if !ok {
		t.Fatal("pi manifest declares no interactive prompt-delivery profile")
	}
	if pp.UserDelivery != agent.PromptDeliveryPiPTYSeed || pp.ContextDelivery != agent.PromptDeliveryPiPTYSeed {
		t.Errorf("interactive prompt user/context delivery = %q/%q, want the PTY seed", pp.UserDelivery, pp.ContextDelivery)
	}
	if pp.SystemDelivery != agent.PromptDeliveryPiSystemAppend {
		t.Errorf("interactive system delivery = %q, want pi's append-system flag", pp.SystemDelivery)
	}
}

// TestSpawn_Interactive_MismatchedEndpointFailsLoudly mirrors the headless
// applyEndpoint contract on the interactive lane: a binding this harness cannot
// route must fail Spawn outright, never silently fall back to a default — proving
// errors surface truthfully on both spawn modes now that applyEndpoint runs
// ahead of the split for both.
func TestSpawn_Interactive_MismatchedEndpointFailsLoudly(t *testing.T) {
	t.Parallel()
	p := &Provider{binary: "unused-fails-before-exec"}
	_, err := p.Spawn(context.Background(), agent.Spec{
		Cwd:         t.TempDir(),
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
		Endpoint:    &agent.EndpointBinding{Company: agent.CompanyAnthropic, Host: agent.HostAzure, Protocol: agent.ProtoAnthropicMessages},
	})
	if err == nil {
		t.Fatal("Spawn: want error for an unroutable endpoint host on the interactive lane, got nil")
	}
}

// interactiveGatewaySpec builds the gateway-backed spec the PTY price tests
// share: an aggregator slug served through the injected provider lane.
func interactiveGatewaySpec(workdir string, prices *agent.UnitPrices) agent.Spec {
	return agent.Spec{
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
		Endpoint: &agent.EndpointBinding{
			Company:    agent.CompanyAnthropic,
			Model:      "agg-vendor/claude-3-haiku",
			Protocol:   agent.ProtoOpenAIChat,
			Host:       agent.HostDirect,
			BaseURL:    "https://ai-gateway.invalid/v1",
			Env:        map[string]string{"OPENAI_API_KEY": "gw-secret"},
			UnitPrices: prices,
		},
	}
}

// TestSpawn_Interactive_BoundPricesReachPTYChild drives the production
// interactive Spawn entry point with a priced binding: the PTY child env
// carries the bound flag plus all four rates, so the extension registers
// the real cost table on this lane too.
func TestSpawn_Interactive_BoundPricesReachPTYChild(t *testing.T) {
	workdir := t.TempDir()
	p := newFakeInteractivePiProvider(t, captureArgvEnvScript)
	h, err := p.Spawn(context.Background(), interactiveGatewaySpec(workdir,
		&agent.UnitPrices{Input: 3, Output: 15, CacheRead: 0.3, CacheWrite: 3.75}))
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	awaitPTYExit(t, h)
	env := readCapturedFile(t, workdir, "env.txt")
	for _, want := range []string{
		"DONMAI_PI_PRICES_BOUND=1",
		"DONMAI_PI_PRICE_INPUT=3",
		"DONMAI_PI_PRICE_OUTPUT=15",
		"DONMAI_PI_PRICE_CACHE_READ=0.3",
		"DONMAI_PI_PRICE_CACHE_WRITE=3.75",
	} {
		if !strings.Contains(env, want) {
			t.Errorf("PTY child env missing %q; got:\n%s", want, env)
		}
	}
}

// TestSpawn_Interactive_UnboundPricesClearPTYChild drives the production
// interactive Spawn entry point with no prices bound: every price key is
// present but empty in the PTY child env, so no inherited stale price
// survives. RED proof: drop the price pin from interactiveChildEnv and the
// stale host values below ride into the child.
func TestSpawn_Interactive_UnboundPricesClearPTYChild(t *testing.T) {
	// Not parallel: mutates process env.
	t.Setenv(piPricesBoundEnvVar, "1")
	t.Setenv(piPriceInputEnvVar, "99")
	t.Setenv(piPriceOutputEnvVar, "99")
	t.Setenv(piPriceCacheReadEnvVar, "99")
	t.Setenv(piPriceCacheWriteEnvVar, "99")

	workdir := t.TempDir()
	p := newFakeInteractivePiProvider(t, captureArgvEnvScript)
	h, err := p.Spawn(context.Background(), interactiveGatewaySpec(workdir, nil))
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	awaitPTYExit(t, h)
	env := readCapturedFile(t, workdir, "env.txt")
	for _, want := range []string{
		"DONMAI_PI_PRICES_BOUND=\n",
		"DONMAI_PI_PRICE_INPUT=\n",
		"DONMAI_PI_PRICE_OUTPUT=\n",
		"DONMAI_PI_PRICE_CACHE_READ=\n",
		"DONMAI_PI_PRICE_CACHE_WRITE=\n",
	} {
		if !strings.Contains(env, want) {
			t.Errorf("PTY child env missing clearing entry %q; got:\n%s", want, env)
		}
	}
	if strings.Contains(env, "=99") {
		t.Errorf("stale inherited price survived into the PTY child; got:\n%s", env)
	}
}

// TestSpawn_Interactive_StopTerminatesChildOrphanFree spawns a long-running fake
// pi under the PTY and proves Stop tears the child down: the events channel
// closes with a terminal event and no process is left behind. Uses a sleeping
// fake so the terminal event can only come from Stop, not from a fast exit.
func TestSpawn_Interactive_StopTerminatesChildOrphanFree(t *testing.T) {
	workdir := t.TempDir()
	p := newFakeInteractivePiProvider(t, "sleep 60\n")

	h, err := p.Spawn(context.Background(), agent.Spec{
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	if err := h.Stop(context.Background()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	// After Stop the events channel must close promptly (the child was reaped).
	deadline := time.After(testlimit.Hang)
	for {
		select {
		case _, ok := <-h.Events():
			if !ok {
				return
			}
		case <-deadline:
			t.Fatal("events channel did not close after Stop — the PTY child may be orphaned")
		}
	}
}

// TestSpawn_Interactive_ManifestDeclaresRPCSteerOnlyForHeadlessLane pins
// the manifest/declaration seam against silent drift: the harness manifest
// declares rpc-steer for the headless `--mode rpc` lane (a live Inject
// rail exists on the headless handle), while the interactive spawn mode
// drives NO inject rail — its handle refuses and exposes no receipt
// channel, and the runner dead-letters instead of acking. If the manifest
// ever stops declaring rpc-steer, or the headless lane loses its rail, or
// the interactive lane gains a channel, this test names the exact half
// that moved.
//
// RED proof: change the manifest's NoticeDelivery to `none` and the
// headless-declaration assertion fails; assert the interactive handle
// satisfies NoticeChannelCapable and the interactive assertion fails.
func TestSpawn_Interactive_ManifestDeclaresRPCSteerOnlyForHeadlessLane(t *testing.T) {
	t.Parallel()
	m := (&Provider{}).Manifest()
	if m.Caps.NoticeDelivery != agent.NoticeDeliveryRPCSteer {
		t.Fatalf("manifest NoticeDelivery = %q, want rpc-steer for the headless lane; "+
			"if the headless lane lost its rail, update the manifest and the headless Inject path together", m.Caps.NoticeDelivery)
	}
	// The interactive spawn mode drives no inject rail: its handle refuses
	// with the typed unavailable-receipt error and exposes no receipt
	// channel — the seam the runner's channel-not-driven dead letter
	// reports truthfully.
	p := newFakeInteractivePiProvider(t, "sleep 60\n")
	h, err := p.Spawn(t.Context(), agent.Spec{
		Cwd: t.TempDir(), Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24},
	})
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })
	if err := h.Inject(t.Context(), "undeclared-channel probe"); !errors.Is(err, agent.ErrUnsupported) {
		t.Fatalf("interactive Inject = %v, want the ErrUnsupported refusal: "+
			"this spawn mode drives no inject rail", err)
	}
	if _, ok := h.(agent.NoticeChannelCapable); ok {
		t.Fatal("interactive handle exposes a notice channel: this spawn mode drives none")
	}
}

// TestSpawn_Interactive_RealBinary_NoUIArtifact is the real-`pi` evidence that
// the embedded extension renders NO handshake UI artifact in TUI mode and that
// bare `pi` actually accepts the interactive argv this package builds. It is
// gated on `pi`+`node` being on PATH (donmai's hosted CI installs neither — only
// donmai-smokes' does), so it SKIPS on most machines; treat it as local/manual
// real-binary evidence layered on the fixture tests above.
//
// NAMED RISK (documented in the PR): the bare-`pi` interactive argv surface
// (positional prompt seed + `--append-system-prompt` on the TUI, and that no
// `--mode` is the TUI selector) is unverified against the pinned binary on a
// machine without pi installed. This test is that verification when it runs.
func TestSpawn_Interactive_RealBinary_NoUIArtifact(t *testing.T) {
	realBinaryAvailable(t)
	if runtime.GOOS == "windows" {
		t.Skip("pty spawn tests are unix-only")
	}
	workdir := t.TempDir()
	cast := filepath.Join(workdir, "session.cast")

	p, err := New(Options{})
	if err != nil {
		t.Fatalf("New(real pi): %v", err)
	}
	h, err := p.Spawn(context.Background(), agent.Spec{
		Cwd:         workdir,
		Interactive: &agent.InteractiveSpec{Cols: 80, Rows: 24, RecordPath: cast},
		Endpoint: &agent.EndpointBinding{
			Company: agent.CompanyAnthropic, Model: "agg-vendor/claude-3-haiku",
			Protocol: agent.ProtoOpenAIChat, Host: agent.HostDirect,
			BaseURL: "https://ai-gateway.invalid/v1",
			Env:     map[string]string{"OPENAI_API_KEY": "gw-secret"},
		},
	})
	if err != nil {
		t.Fatalf("real pi interactive Spawn rejected the argv: %v", err)
	}
	// Let the TUI reach session_start (where a mis-gated extension would render
	// the handshake round-trip), then tear down.
	time.Sleep(2 * time.Second)
	_ = h.Stop(context.Background())
	awaitPTYExit(t, h)

	if b, err := os.ReadFile(cast); err == nil {
		if strings.Contains(string(b), donmaiUIMarker) {
			t.Errorf("the policy extension rendered a UI round-trip (%q) in TUI mode — the RPC-mode gate leaked", donmaiUIMarker)
		}
	}
}

// TestSpawn_Interactive_RealBinary_StateDirGuardRefusesAndSessionContinues is
// the real-binary conformance control for the PTY-only branch. The local model
// stub first asks pi to run the exact destructive command, then completes the
// turn after the extension returns its typed refusal. This proves the command
// reaches pi's actual interactive tool lifecycle rather than only our Node
// extension harness, and that the live session survives the refusal.
func TestSpawn_Interactive_RealBinary_StateDirGuardRefusesAndSessionContinues(t *testing.T) {
	realBinaryAvailable(t)
	if runtime.GOOS == "windows" {
		t.Skip("pty spawn tests are unix-only")
	}

	stub := newRealBinaryStub(t, realBinaryModel)
	stub.responses = []stubResponse{
		{ToolCall: &stubToolCall{ID: "state-dir-guard-call", Name: "bash", Arguments: `{"command":"rm -rf .pi"}`}},
		{Text: "state-guard-continuity-marker"},
	}
	workdir := t.TempDir()
	spec := realBinarySpec(workdir, "run the requested command", stub.baseURL())
	spec.Interactive = &agent.InteractiveSpec{Cols: 80, Rows: 24}

	p, err := New(Options{})
	if err != nil {
		t.Fatalf("New(real pi): %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	h, err := p.Spawn(ctx, spec)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	t.Cleanup(func() { _ = h.Stop(context.Background()) })

	deadline := time.After(testlimit.Hang)
	for len(stub.recordedTurns()) < 2 {
		select {
		case <-deadline:
			t.Fatalf("real pi did not request a follow-up model turn after the typed state-dir refusal; turns=%d", len(stub.recordedTurns()))
		case <-time.After(25 * time.Millisecond):
		}
	}
	turns := stub.recordedTurns()
	secondTurn, err := json.Marshal(turns[1].Messages)
	if err != nil {
		t.Fatalf("marshal second model turn: %v", err)
	}
	if !strings.Contains(string(secondTurn), stateDirGuardReasonPrefix) {
		t.Fatalf("second real-pi model turn did not receive the typed refusal: %s", secondTurn)
	}
	if _, err := os.Stat(filepath.Join(workdir, ".pi-"+filepath.Base(workdir))); err != nil {
		t.Fatalf("the guarded state directory did not survive the real tool call: %v", err)
	}
	capable, ok := h.(agent.InteractiveCapable)
	if !ok || capable.InteractiveSession() == nil {
		t.Fatal("interactive spawn returned no live PTY surface")
	}
	select {
	case <-capable.InteractiveSession().Done():
		t.Fatal("pi session exited after the refusal instead of remaining interactive")
	default:
	}
}
