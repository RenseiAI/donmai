package pi

import (
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/harnessstate"
)

// embeddedExtensions ships the donmai policy extension INSIDE the donmai
// binary. It is never fetched from the network (design §5.1). The materialized
// copy's SHA is verified against these bytes at handshake time.
//
//go:embed extensions/donmai-policy.ts
//go:embed extensions/donmai-notice-claim.ts
var embeddedExtensions embed.FS

const (
	// extensionFileName is the extension source file name, both embedded and
	// materialized.
	extensionFileName = "donmai-policy.ts"

	// noticeClaimFileName is the host-owned applied-receipt extension for
	// interactive sessions (extensions/donmai-notice-claim.ts). It loads by
	// explicit `-e` path exactly like the boundary extension — never by
	// workspace discovery — and only when its measured identity matches the
	// compiled embedder's trusted set.
	noticeClaimFileName = "donmai-notice-claim.ts"

	// piStateDir is the per-session pi state directory materialized inside the
	// worktree so the runner's worktree lifecycle owns it (design §2 step 1,
	// §5.3 env hygiene). The policy extension is written at its ROOT (not under
	// an auto-discovered extensions/ subdir): the harness loads it explicitly
	// with `pi --mode rpc -e <path> --no-extensions`, so keeping it out of any
	// auto-scan location prevents a double-load.
	piStateDir = harnessstate.PiStateDir

	// donmaiUIMarker is the extension_ui_request placeholder the policy
	// extension stamps on every trust-boundary round-trip. The pump dispatches
	// only requests carrying it (extensions/donmai-policy.ts DONMAI_UI_MARKER).
	donmaiUIMarker = "donmai-policy-v1"

	// handshakeKind / adjudicateKind / refusalKind are the discriminators
	// inside the JSON payload the extension puts in the extension_ui_request
	// `title` (extensions/donmai-policy.ts KIND_*). refusalKind carries a
	// refusal the extension reached on its own, so a call the Go side never
	// got to rule on still ends with a recorded outcome.
	handshakeKind  = "handshake"
	adjudicateKind = "adjudicate"
	refusalKind    = "refusal"

	// Provider-pin env vars the child extension reads to register the single
	// "donmai" provider (extensions/donmai-policy.ts). The API key rides
	// PiKeyEnvVar; these carry the non-secret routing pin. The context-window
	// pin is conditional: set only when the resolved profile carries a
	// positive ProviderConfig["contextWindow"]. A gateway session with no
	// window is refused at spawn instead (requireContextWindow); the gateway
	// lane pin below tells the extension which lane it is on, since it cannot
	// see the host itself. A non-gateway injected session without a window
	// registers with no window (the serving endpoint's own limit applies),
	// never on a guessed default. The output-token
	// pin is conditional the same way (ProviderConfig["maxOutputTokens"]),
	// but it has NO fallback: unset, the extension registers the model without
	// an output limit, so the serving endpoint's own limit applies. The thinking-level
	// pin carries the configured reasoning effort (thinkingLevelForEffort)
	// and is always exported, empty when none is configured, in which case
	// the extension registers no thinking-level map.
	piBaseURLEnvVar       = "DONMAI_PI_BASE_URL"
	piAPIEnvVar           = "DONMAI_PI_API"
	piModelEnvVar         = "DONMAI_PI_MODEL"
	piContextWindowEnvVar = "DONMAI_PI_CONTEXT_WINDOW"
	// piGatewayEnvVar marks the gateway lane for the child extension: "1"
	// when the endpoint binding names the gateway host, empty otherwise
	// (always exported, so an inherited value can never survive as a stale
	// lane mark — the same clearing discipline routingPreferencePinEnv
	// applies). The extension refuses a missing context window only on the
	// marked lane; it cannot see the host itself.
	piGatewayEnvVar       = "DONMAI_PI_GATEWAY"
	piOutputLimitEnvVar   = "DONMAI_PI_MAX_TOKENS"
	piThinkingLevelEnvVar = "DONMAI_PI_THINKING_LEVEL"
	piHandshakeEnvVar     = "DONMAI_PI_HANDSHAKE"

	// Per-token price pins (USD per million tokens) the child extension
	// reads to register the injected model's cost table
	// (extensions/donmai-policy.ts). Each is exported only when the
	// endpoint binding carries prices (spec.Endpoint.UnitPrices != nil);
	// absent, the extension registers a zero cost table and the Go mapper
	// suppresses the reported cost so it reads as absent, not $0.
	// piPricesBoundEnvVar is the presence flag: "1" when prices are
	// bound (even all-zero), absent otherwise, so the extension and the
	// mapper can tell an explicit zero price from no prices at all.
	piPricesBoundEnvVar     = "DONMAI_PI_PRICES_BOUND"
	piPriceInputEnvVar      = "DONMAI_PI_PRICE_INPUT"
	piPriceOutputEnvVar     = "DONMAI_PI_PRICE_OUTPUT"
	piPriceCacheReadEnvVar  = "DONMAI_PI_PRICE_CACHE_READ"
	piPriceCacheWriteEnvVar = "DONMAI_PI_PRICE_CACHE_WRITE"

	// Provider routing-preference pins (JSON-encoded string arrays) the
	// child extension reads to register the injected model's gateway
	// routing option (extensions/donmai-policy.ts). Each is exported only
	// for an openai-completions cell whose endpoint binding carries a
	// set preference; otherwise explicit clearing entries are exported
	// (each key present but empty) so a value inherited from the
	// spawning environment can never survive as a stale routing option
	// — the same clearing discipline unitPricePinEnv applies.
	piRoutingOrderEnvVar = "DONMAI_PI_ROUTING_ORDER"
	piRoutingOnlyEnvVar  = "DONMAI_PI_ROUTING_ONLY"

	// piHeadersDeclaredEnvVar marks, with "1", a session whose credential
	// file carries declared provider headers (providerHeadersPin), so the
	// extension fails its load instead of running without them. It carries
	// no header value. Exported only when headers are declared: no clearing
	// entry is needed, as both lanes build an exact child env refusing every
	// inherited DONMAI_PI_* name.
	piHeadersDeclaredEnvVar = "DONMAI_PI_HEADERS_DECLARED"

	// injectedExtensionsDir holds materialized agent.ExtensionDelivery
	// (Kind == ExtensionDeliveryInline) artifacts, one level under piStateDir
	// (ADR-2026-08-12 D1). Kept out of piStateDir's root so it never collides
	// with extensionFileName, and out of any auto-discovered location for the
	// same reason the boundary extension is: every entry loads by explicit
	// `-e` path with `--no-extensions` disabling discovery, so nothing here
	// is ever found by scanning.
	injectedExtensionsDir = "extensions-injected"

	// agentHomeDir holds the per-session PI_CODING_AGENT_DIR target, one
	// level under piStateDir and deliberately distinct from it — see
	// sessionLayout.agentHome's doc comment for why collapsing the two
	// breaks pi's own session-resume lookup.
	agentHomeDir = "agent-home"
)

// extensionSource returns the embedded extension bytes.
func extensionSource() []byte {
	b, err := embeddedExtensions.ReadFile("extensions/" + extensionFileName)
	if err != nil {
		// The embed is compiled in; a read error is a build-integrity bug, not
		// a runtime condition. Return nil so extensionSHA() yields a SHA that
		// can never match a real file — fail-closed.
		return nil
	}
	return b
}

// extensionSHA returns the lowercase hex sha256 of the embedded extension.
// This is the value the handshake must match — the extension hashes its own
// on-disk source (import.meta.url) and reports it; the two must agree.
func extensionSHA() string {
	sum := sha256.Sum256(extensionSource())
	return hex.EncodeToString(sum[:])
}

// noticeClaimSource returns the embedded applied-receipt extension bytes.
// Same fail-closed shape as extensionSource: a read error yields nil so
// noticeClaimSHA can never match a real file.
func noticeClaimSource() []byte {
	b, err := embeddedExtensions.ReadFile("extensions/" + noticeClaimFileName)
	if err != nil {
		return nil
	}
	return b
}

// noticeClaimSHA returns the lowercase hex sha256 of the embedded
// applied-receipt extension. This is the digest the trusted-extension set
// binds: a session loads this file only when its measured identity matches
// the compiled embedder's Options.TrustedExtensions entry.
func noticeClaimSHA() string {
	sum := sha256.Sum256(noticeClaimSource())
	return hex.EncodeToString(sum[:])
}

// verifyHandshakeSHA reports whether claimed matches the embedded extension's
// SHA, using a constant-time compare. An empty claim never matches (fail
// closed): a stale/absent extension cannot silently pass.
func verifyHandshakeSHA(claimed string) bool {
	if claimed == "" {
		return false
	}
	want := extensionSHA()
	return subtle.ConstantTimeCompare([]byte(claimed), []byte(want)) == 1
}

// verifyHandshakeToken reports whether claimed matches the per-session token
// the harness set in the child env (piHandshakeEnvVar), using a constant-time
// compare. An empty claim or empty want never matches (fail closed): the token
// proves the request comes from the child the harness actually spawned, with
// the env it set — an unrelated/foreign extension cannot forge it.
func verifyHandshakeToken(claimed, want string) bool {
	if claimed == "" || want == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(claimed), []byte(want)) == 1
}

// sessionLayout describes where a session's pi state lives inside the
// worktree. All paths are under the per-session state root (confinement.go
// sessionStateRoot / the legacy in-checkout directory) so the runner's
// worktree lifecycle owns cleanup.
type sessionLayout struct {
	root      string // <cwd>/.pi
	extension string // <cwd>/.pi/donmai-policy.ts (loaded via -e; NOT auto-discovered)
	// injected is where INLINE agent.ExtensionDelivery entries are
	// materialized (ADR-2026-08-12 D1). It is a subdirectory of root so
	// cleanup stays workarea-owned exactly like the boundary extension file
	// (D1.3) — the same worktree lifecycle that removes .pi removes this too.
	// PATH-kind deliveries are never written here; the caller already owns
	// that file's lifecycle (D1: "the file already exists at a path the
	// runner can read").
	injected string // <cwd>/.pi/extensions-injected
	// agentHome is the per-session PI_CODING_AGENT_DIR target (config, auth,
	// model catalog — ADR-2026-08-12 D4). It is DELIBERATELY a subdirectory
	// of root rather than root itself: pi's own session lookup (`--session
	// <id>`) resolves local sessions by consulting BOTH the config/agent
	// directory and the session-storage directory, and pointing both env
	// vars at the exact same path breaks that lookup — a session written
	// under root fails to resolve on --session <id> when
	// PI_CODING_AGENT_DIR == PI_CODING_AGENT_SESSION_DIR == root (verified
	// against the real pinned binary: the collision reproduces "No session
	// found matching '<id>'" on resume even though the session file exists
	// on disk at the expected path — see the resume real-binary fixtures).
	// Kept apart, both isolation goals still hold: agentHome never leaks
	// into the invoking user's ~/.pi/agent, and root still carries session
	// storage exactly as it always did.
	agentHome string // <cwd>/.pi/agent-home
	// strict marks a confined session's layout. Every parent-side write
	// into it then refuses a working directory that is itself a symbolic
	// link, and injected extensions are written as fresh, unlinked copies
	// (state_fs.go): the confined set refuses any file hard-linked to a path
	// outside it, which a shared-cache hard link would be.
	strict bool
}

func newSessionLayout(cwd string) sessionLayout {
	root := filepath.Join(cwd, piStateDir)
	return sessionLayout{
		root:      root,
		extension: filepath.Join(root, extensionFileName),
		injected:  filepath.Join(root, injectedExtensionsDir),
		agentHome: filepath.Join(root, agentHomeDir),
	}
}

// materializeExtension writes the embedded policy extension into the session
// worktree so the harness can load it with `-e`. Returns the layout so the
// caller can point pi at it and later verify the handshake.
//
// Fail-closed: any write error is returned; the caller must NOT spawn a
// prompt when materialization fails. The provider pin (design §6) is delivered
// to the extension via env (piBaseURLEnvVar/piAPIEnvVar/piModelEnvVar) plus
// the session credential file (credentialFileEnvVar) — never written into
// the extension source itself — so the extension's on-disk source stays
// byte-identical to the embedded payload and its SHA verifies.
func materializeExtension(cwd string) (sessionLayout, error) {
	layout := newSessionLayout(cwd)
	if err := os.MkdirAll(layout.root, 0o700); err != nil {
		return layout, fmt.Errorf("pi: create state dir: %w", err)
	}
	// Keep every harness state dir out of `git status` for the checkout that
	// is about to run this session (runtime/harnessstate explains why that is
	// the difference between live harness state and something that reads as
	// deletable junk). The workarea provision step calls the same function, so
	// a fleet-provisioned session is already covered; this call is what covers
	// an INTERACTIVE seat attached to a checkout the runner never provisioned —
	// the shape the 2026-08-29 loss actually took.
	//
	// Deliberately best-effort: a session whose exclude file could not be
	// written is noisier, not broken, and refusing to spawn over git hygiene
	// would turn a cosmetic problem into a hard failure.
	_ = harnessstate.EnsureExcluded(cwd)
	// The boundary extension's bytes are BYTE-IDENTICAL across every session
	// this process spawns (it is compiled into the binary — extensionSource()
	// never varies), so every concurrent spawn is writing the same content to
	// a different session-local path. writeViaCache reuses a shared,
	// content-addressed blob via hardlink instead of re-encoding+writing the
	// same bytes per spawn (a cold-start optimization — see writeViaCache's
	// doc comment for why this changes nothing about correctness): the digest
	// verification below reads back whatever actually landed at
	// layout.extension and is unaffected by whether the write took the cache
	// path or the fresh-write fallback.
	if err := writeViaCache(extensionSHA(), extensionSource(), layout.extension, 0o600); err != nil {
		return layout, fmt.Errorf("pi: write policy extension: %w", err)
	}
	return layout, nil
}

// materializeAdditionalExtensions realizes spec.AdditionalExtensions
// (ADR-2026-08-12 D1) into an ordered list of load-ready paths, one per
// delivery, in the caller's declared order. It is the seam half of D1/D2:
//
//   - structural validation first (agent.ValidateExtensionDeliveries) — a
//     malformed entry denies before any filesystem work;
//   - PATH deliveries are read from the caller-supplied absolute path;
//     INLINE deliveries are written under layout.injected;
//   - every delivery — path or inline — is then READ BACK from wherever it
//     actually landed and its sha256 compared against the required Digest.
//     This is the TOCTOU rule (D2(b)): verification happens AFTER
//     materialization, against what is actually loadable, never against
//     Source or the caller's claim. Any failure — missing file, unreadable
//     path, digest mismatch — fails closed with a typed error and returns no
//     usable paths; there is no warn-and-strip path (D1.2).
//
// The caller is responsible for loading the boundary extension (the pi
// policy extension) FIRST and prepending it ahead of this list's output —
// this function only ever handles the additional deliveries themselves, so
// it cannot accidentally reorder or displace the boundary (D1: "the policy
// extension is always first and cannot be displaced, reordered, or disabled
// by a delivery").
func materializeAdditionalExtensions(layout sessionLayout, deliveries []agent.ExtensionDelivery) ([]string, error) {
	if len(deliveries) == 0 {
		return nil, nil
	}
	if err := agent.ValidateExtensionDeliveries(deliveries); err != nil {
		return nil, fmt.Errorf("pi: additional extension delivery: %w", err)
	}

	paths := make([]string, 0, len(deliveries))
	for _, d := range deliveries {
		var loadPath string
		switch d.Kind {
		case agent.ExtensionDeliveryPath:
			loadPath = d.Path
		case agent.ExtensionDeliveryInline:
			loadPath = filepath.Join(layout.injected, sanitizeInjectedBasename(d.ID, d.Basename))
			if layout.strict {
				// A confined session gets its own fresh copy, written
				// without following any link the seat may have planted
				// in its state. The shared cache below hard-links the
				// session file to a blob outside the session, and the
				// confinement refuses a writable set holding such a link
				// (ADR-2026-10-03 D2.3).
				if err := writeStateFile(layout, loadPath, d.Source, 0o600); err != nil {
					return nil, fmt.Errorf("pi: additional extension %q: materialize: %w", d.ID, err)
				}
			} else {
				if err := os.MkdirAll(layout.injected, 0o700); err != nil {
					return nil, fmt.Errorf("pi: additional extension %q: create injected-extensions dir: %w", d.ID, err)
				}
				// A capability pack admitted for one cell is typically
				// byte-identical across every session the fleet spawns
				// under that admission — the exact fan-out shape this
				// cache targets. Reuse the shared content-addressed cache
				// (writeViaCache), keyed on the ALREADY-VALIDATED digest
				// (agent.ValidateExtensionDeliveries ran above and
				// guarantees d.Digest is a well-formed lowercase sha256 hex
				// string, so it is safe to use directly as a cache
				// filename).
				if err := writeViaCache(d.Digest, d.Source, loadPath, 0o600); err != nil {
					return nil, fmt.Errorf("pi: additional extension %q: materialize: %w", d.ID, err)
				}
			}
		}

		// Verify AFTER materialization, against what is actually on disk —
		// the TOCTOU rule (D2(b)). A path delivery is read here for the
		// first time; an inline delivery is read back rather than trusted
		// from the bytes this process just wrote, so a concurrent rewrite of
		// either lands the same fail-closed outcome.
		loaded, err := os.ReadFile(loadPath) //nolint:gosec // G304: loadPath is either the caller's declared absolute Path (an operator-injected delivery, per D2(a) never workarea/network content) or a path this function just wrote under layout.injected; both are intentional, and the read is immediately digest-verified below rather than trusted.
		if err != nil {
			return nil, fmt.Errorf("pi: additional extension %q: read for verification: %w", d.ID, err)
		}
		if !d.VerifyDigest(loaded) {
			return nil, fmt.Errorf("pi: additional extension %q: digest mismatch — refusing to load unverified content", d.ID)
		}
		paths = append(paths, loadPath)
	}
	return paths, nil
}

// sanitizeInjectedBasename returns a filesystem-safe filename for an inline
// delivery's materialized artifact. agent.ValidateExtensionDelivery already
// rejects a Basename containing path separators or "."/".." before this is
// called; the id prefix additionally guarantees uniqueness across deliveries
// that happen to share a basename (agent.ValidateExtensionDeliveries already
// requires unique ids).
func sanitizeInjectedBasename(id, basename string) string {
	return id + "-" + filepath.Base(basename)
}

// --- Content-addressed materialization cache (cold-start hardening) ---
//
// A fleet spawns many sessions whose extension bytes are digest-IDENTICAL:
// the boundary extension always is (one embedded file, one binary), and an
// admitted capability pack usually is (the same grant produces the same
// tool list across every session it is admitted for). Rewriting the same
// bytes to a fresh per-session path on every single spawn is pure overhead
// at N-instance scale. The workarea cleanup rules (ADR-2026-08-12 D1.3) let a
// shared, content-addressed cache sit outside any one session's workarea —
// nothing about D1.3 requires the SOURCE of a session's materialized bytes to
// be a fresh write, only that the session-owned copy exists, is cleaned up by
// the session's own lifecycle, and is digest-verified before load. This cache
// changes ONLY the first of those (a hardlink from a shared blob instead of a
// fresh encode+write); the session-local file, its cleanup, and the
// mandatory post-materialization digest read-back (D2(b)'s TOCTOU rule) are
// completely unchanged — a cache hit and a cache miss produce an
// indistinguishable session-local file from the verifier's point of view.
//
// Digest, not content, is the cache key: agent.ExtensionDelivery.Digest is
// validated to be a well-formed lowercase sha256 hex string before this ever
// runs (agent.ValidateExtensionDeliveries), and the boundary extension's key
// is extensionSHA() — a value this package computes, never caller input. A
// hash collision producing a false cache hit is not a threat this cache
// introduces: even a poisoned or corrupted cache entry is caught by the
// unchanged post-write digest verification in the caller, because that
// verification reads back the session-local file, not the cache blob.

// piExtCacheDirEnvVar overrides the shared materialization cache directory —
// primarily for tests; operators who want it elsewhere (e.g. a tmpfs) may set
// it too. Unset defaults to a fixed subdirectory of os.TempDir(), deliberately
// OUTSIDE every session's workarea so no single session's cleanup removes
// bytes another live session may still be linking against.
const piExtCacheDirEnvVar = "DONMAI_PI_EXT_CACHE_DIR"

// extensionCache is a content-addressed store of materialized extension
// bytes, keyed by sha256 hex digest. Safe for concurrent use by any number of
// goroutines spawning sessions in parallel. It deliberately does NOT memoize
// its directory (no sync.Once): the env override is re-read and MkdirAll
// re-run on every call, both idempotent and cheap relative to a process
// spawn, which keeps DONMAI_PI_EXT_CACHE_DIR honest for a caller that sets it
// per-test rather than at process start (a memoized directory would make the
// override race the first caller instead of always winning).
type extensionCache struct{}

var globalExtensionCache = &extensionCache{}

// dirPath resolves (and ensures) the cache directory.
func (c *extensionCache) dirPath() (string, error) {
	dir := os.Getenv(piExtCacheDirEnvVar)
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "donmai-pi-ext-cache")
	}
	//nolint:gosec // G703: dir is an operator/test-configured cache-directory
	// override (DONMAI_PI_EXT_CACHE_DIR), not request- or session-derived
	// input; unset defaults to a fixed os.TempDir() subpath this package
	// controls.
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// blobPath returns the cache blob path for digest, and whether a regular
// file already exists there.
func (c *extensionCache) blobPath(digest string) (path string, hit bool) {
	dir, err := c.dirPath()
	if err != nil || digest == "" {
		return "", false
	}
	// digest is always caller-validated (sha256 hex, fixed charset/length)
	// before reaching here; filepath.Base is cheap defense-in-depth, not the
	// only guard.
	path = filepath.Join(dir, filepath.Base(digest))
	fi, statErr := os.Stat(path)
	return path, statErr == nil && fi.Mode().IsRegular()
}

// populate best-effort publishes destPath's just-written bytes into the
// cache under digest, via hardlink-then-atomic-rename so a concurrent reader
// never observes a partially-written blob. Every failure is swallowed: the
// per-session materialization this backs up has ALREADY succeeded by the
// time populate runs, so a cache-population failure can only cost a future
// spawn's fast path, never today's correctness.
func (c *extensionCache) populate(digest, destPath string) {
	dir, err := c.dirPath()
	if err != nil || digest == "" {
		return
	}
	blob := filepath.Join(dir, filepath.Base(digest))
	if fi, statErr := os.Stat(blob); statErr == nil && fi.Mode().IsRegular() {
		return // already populated (by this call or a concurrent one)
	}
	tmp := blob + ".tmp-" + strconv.FormatInt(time.Now().UnixNano(), 36) + "-" + strconv.Itoa(os.Getpid())
	if err := os.Link(destPath, tmp); err != nil {
		return // best-effort: e.g. cross-device; the fresh write already succeeded
	}
	if err := os.Rename(tmp, blob); err != nil {
		_ = os.Remove(tmp)
	}
}

// writeViaCache materializes content at destPath, reusing the shared cache
// when a byte-identical blob already exists under digest: a hardlink
// replaces a full write. On any cache miss or cache-path failure it falls
// back to a normal write and best-effort populates the cache for the next
// caller. Correctness NEVER depends on the cache — only the caller's
// mandatory post-write digest verification (unchanged by this function) does
// — so a hardlink failure, a missing/corrupt blob, or a disabled cache
// directory degrade to "no caching", never to a wrong result.
//
// destPath must not exist, or must be safe to overwrite (matches
// os.WriteFile's overwrite semantics): any pre-existing file at destPath is
// removed first so os.Link (which fails on an existing target) behaves the
// same as os.WriteFile would have.
func writeViaCache(digest string, content []byte, destPath string, perm os.FileMode) error {
	if err := os.Remove(destPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("pi: replace %s: %w", destPath, err)
	}
	if blob, hit := globalExtensionCache.blobPath(digest); hit {
		if err := os.Link(blob, destPath); err == nil {
			return nil
		}
		// Fall through to a fresh write on any link failure (cross-device,
		// blob vanished between Stat and Link, permission, …).
	}
	if err := os.WriteFile(destPath, content, perm); err != nil {
		return err
	}
	globalExtensionCache.populate(digest, destPath)
	return nil
}

// providerPinEnv builds the non-secret routing-pin env the child extension
// reads to register the single "donmai" provider (design §6). The API key is
// NOT here — it rides the session credential file (credentialFileEnvVar)
// the extension reads at load. Under a gateway cell the baseURL is the local
// gateway binding, so
// pi inherits the whole mesh through one pin.
//
// The context-window pin (piContextWindowEnvVar) is appended only when the
// resolved profile carries a positive ProviderConfig["contextWindow"] — the
// key the dispatch bridge produces for both the resolvedProfile and
// modelProfile wire shapes. Without it the extension refuses to register
// only on the gateway lane (piGatewayEnvVar, which it reads because it
// cannot see the host itself): a gateway session with no window is refused
// at spawn (requireContextWindow) before the child ever starts, so the pin
// is never asked to cover a missing gateway value here. A non-gateway
// injected session without a window registers with no window, and the
// serving endpoint's own limit applies.
//
// The output-token pin (piOutputLimitEnvVar) follows the same rule from
// ProviderConfig["maxOutputTokens"]. An output limit is configuration the
// dispatch supplies, never a value this package invents: without it the
// extension registers the model with no output limit at all, and the serving
// endpoint's own limit applies. (pi then sends no cap on the OpenAI-style
// protocols. The protocols that cannot omit it are refused at spawn instead —
// requireOutputLimit — never given a default.)
func providerPinEnv(spec agent.Spec) []string {
	ep := spec.Endpoint
	model := spec.Model
	baseURL := ""
	api := "openai-completions"
	if ep != nil {
		baseURL = ep.BaseURL
		api = piAPIForProtocol(ep.Protocol)
		if ep.Model != "" {
			model = ep.Model
		}
	}
	// The injected "donmai" provider's registered model.id must always be
	// the WIRE model code — whichever routing modelPinArgs chose for
	// --provider/--model (pi's own built-in provider natively, or this
	// injected one). A "<builtin-provider>/" prefix is pi's OWN --model
	// syntax, not a wire model code, so nativeProviderPin strips it (the
	// upstream API rejects the prefixed string with a 400) — except on an
	// aggregator endpoint, whose wire model code IS the whole
	// "<author>/<model>" slug, which nativeProviderPin keeps intact.
	_, model, _ = nativeProviderPin(model, ep)
	out := []string{
		piBaseURLEnvVar + "=" + baseURL,
		piAPIEnvVar + "=" + api,
		piModelEnvVar + "=" + model,
	}
	// The gateway lane mark rides every spawn, set or clearing, so an
	// inherited value can never survive as a stale lane: "1" exactly when
	// the binding names the gateway host, empty otherwise.
	gateway := ""
	if ep != nil && ep.Host == agent.HostGateway {
		gateway = "1"
	}
	out = append(out, piGatewayEnvVar+"="+gateway)
	if cw := positiveProviderConfigInt(spec, "contextWindow"); cw > 0 {
		out = append(out, piContextWindowEnvVar+"="+strconv.Itoa(cw))
	}
	if maxOut := positiveProviderConfigInt(spec, "maxOutputTokens"); maxOut > 0 {
		out = append(out, piOutputLimitEnvVar+"="+strconv.Itoa(maxOut))
	}
	// The thinking level rides to the extension as well as the --model
	// suffix (modelPinArgs): pi treats xhigh and max as opt-in per model and
	// clamps a request for either down to high unless the model's
	// thinkingLevelMap lists it. The extension registers the configured
	// level for the injected model so the provider receives it unchanged.
	// Always exported — empty when no effort is configured — so a value
	// inherited from the spawning environment can never stand in for one.
	out = append(out, piThinkingLevelEnvVar+"="+thinkingLevelForEffort(spec.Effort))
	// The service-speed pin (speed.go): the provider's own request field,
	// merged into each request by the extension. Always exported.
	out = append(out, speedPinEnv(spec))
	out = append(out, unitPricePinEnv(spec)...)
	out = append(out, routingPreferencePinEnv(spec)...)
	if providerHeadersPin(spec) != nil {
		out = append(out, piHeadersDeclaredEnvVar+"=1")
	}
	return out
}

// providerHeadersPin builds the credential file's provider-headers section
// from the declared headers (agent.ProviderHTTPHeadersEnv), or nil when none
// are declared. The extension sets them as pi's documented
// ProviderConfig.headers (Record<string, string>) on the injected provider.
// pi resolves those values like apiKey, so each one is escaped
// (piConfigLiteral) to reach the wire as written. A native pin
// (nativeProviderPin) also names its built-in provider, which the extension
// gives the same headers as a header-only override that keeps pi's models.
// prepare refuses a malformed declaration before this runs.
func providerHeadersPin(spec agent.Spec) *sessionProviderHeaders {
	headers, err := agent.ProviderHTTPHeadersFromEnv(spec.Env)
	if err != nil || len(headers) == 0 {
		return nil
	}
	pin := &sessionProviderHeaders{Headers: make(map[string]string, len(headers))}
	for _, h := range headers {
		pin.Headers[h.Name] = piConfigLiteral(h.Value)
	}
	if provider, _, native := nativeProviderPin(spec.Model, spec.Endpoint); native {
		pin.NativeProvider = provider
	}
	return pin
}

// piConfigLiteral escapes value for pi's config-value resolution, which runs
// a leading "!" as a shell command and reads "$NAME" from the environment:
// "$$" is a literal "$" and "$!" a literal "!" (pi docs/models.md).
func piConfigLiteral(value string) string {
	escaped := strings.ReplaceAll(value, "$", "$$")
	if strings.HasPrefix(escaped, "!") {
		escaped = "$" + escaped
	}
	return escaped
}

// unitPricePinEnv exports the endpoint binding's optional per-token prices
// (USD per million tokens) to the child extension. A non-nil value exports
// the bound flag plus all four rates — including explicit zeros — so the
// extension registers them and pi computes the real per-turn cost. Negative
// or non-finite rates are refused: the entry is dropped and prices count as
// unbound rather than inventing a value the dispatch did not carry.
//
// When no prices are bound the pin exports explicit clearing entries
// (each price key present but empty): child env composes by layering
// overrides over the inherited parent (spec_translation.go composeChildEnv
// appends this pin last; the interactive lane layers it as PTY overrides),
// so omitting the keys here would let a DONMAI_PI_PRICE_* value inherited
// from the spawning environment survive and register as a stale price. The
// mapper suppresses the reported cost on this lane (absent, not $0).
func unitPricePinEnv(spec agent.Spec) []string {
	prices := endpointUnitPrices(spec)
	if prices == nil {
		return []string{
			piPricesBoundEnvVar + "=",
			piPriceInputEnvVar + "=",
			piPriceOutputEnvVar + "=",
			piPriceCacheReadEnvVar + "=",
			piPriceCacheWriteEnvVar + "=",
		}
	}
	return []string{
		piPricesBoundEnvVar + "=1",
		piPriceInputEnvVar + "=" + strconv.FormatFloat(prices.Input, 'g', -1, 64),
		piPriceOutputEnvVar + "=" + strconv.FormatFloat(prices.Output, 'g', -1, 64),
		piPriceCacheReadEnvVar + "=" + strconv.FormatFloat(prices.CacheRead, 'g', -1, 64),
		piPriceCacheWriteEnvVar + "=" + strconv.FormatFloat(prices.CacheWrite, 'g', -1, 64),
	}
}

// routingPreferencePinEnv exports the endpoint binding's optional
// provider routing preference (ordered candidates and an exclusive
// allow-list) to the child extension as JSON-encoded string arrays. It is
// exported only for an openai-completions cell whose binding carries a set
// preference: the serving gateway honors the routing option on chat
// requests, and pi's request builder applies it only on that protocol — on
// any other protocol (anthropic-messages, openai-responses,
// google-generative-ai) the extension would have no routing option to
// register against, so exporting it would promise a routing the session
// cannot keep. On every other cell the pin exports explicit clearing
// entries (each routing key present but empty): child env composes by
// layering overrides over the inherited parent (spec_translation.go
// composeChildEnv appends this pin last; the interactive lane layers it as
// PTY overrides), so omitting the keys here would let a
// DONMAI_PI_ROUTING_* value inherited from the spawning environment
// survive and route as a stale preference.
//
// An entry that is not a JSON array of non-empty strings — including a
// list with a blank or over-long slug — fails closed to clearing: the
// session runs unpinned rather than routing on a value the dispatch did
// not carry in a usable shape.
func routingPreferencePinEnv(spec agent.Spec) []string {
	cleared := []string{piRoutingOrderEnvVar + "=", piRoutingOnlyEnvVar + "="}
	if spec.Endpoint == nil || piAPIForProtocol(spec.Endpoint.Protocol) != "openai-completions" {
		return cleared
	}
	pref := spec.Endpoint.RoutingPreference
	if pref.IsZero() {
		return cleared
	}
	order, ok := encodeRoutingSlugs(pref.Order)
	if !ok {
		return cleared
	}
	only, ok := encodeRoutingSlugs(pref.Only)
	if !ok {
		return cleared
	}
	return []string{piRoutingOrderEnvVar + "=" + order, piRoutingOnlyEnvVar + "=" + only}
}

// encodeRoutingSlugs renders slugs as a JSON array, or ok=false when any
// entry is unusable: empty/blank, over-long, or carrying characters
// outside the gateway's slug alphabet. A nil or empty list encodes as an
// empty array (the other list still constrains the request); callers
// reject a preference whose lists are BOTH empty before reaching here
// (RoutingPreference.IsZero).
func encodeRoutingSlugs(slugs []string) (string, bool) {
	cleaned := make([]string, 0, len(slugs))
	for _, slug := range slugs {
		slug = strings.TrimSpace(slug)
		if slug == "" || len(slug) > 64 || !isRoutingSlug(slug) {
			return "", false
		}
		cleaned = append(cleaned, slug)
	}
	if len(cleaned) == 0 {
		return "[]", true
	}
	raw, err := json.Marshal(cleaned)
	if err != nil {
		return "", false
	}
	return string(raw), true
}

// isRoutingSlug reports whether slug uses only the gateway provider-name
// alphabet: letters, digits, hyphen, underscore, dot, and slash (slugs
// may be plain names or "author/name" shapes).
func isRoutingSlug(slug string) bool {
	for _, r := range slug {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.', r == '/':
		default:
			return false
		}
	}
	return true
}

// endpointUnitPrices returns the endpoint binding's per-token prices, or
// nil when none are bound. Invalid rates (negative, NaN, +Inf) fail closed
// to nil so no invented price ever reaches the extension.
func endpointUnitPrices(spec agent.Spec) *agent.UnitPrices {
	if spec.Endpoint == nil || spec.Endpoint.UnitPrices == nil {
		return nil
	}
	p := *spec.Endpoint.UnitPrices
	for _, rate := range []float64{p.Input, p.Output, p.CacheRead, p.CacheWrite} {
		if math.IsNaN(rate) || math.IsInf(rate, 0) || rate < 0 {
			return nil
		}
	}
	return &p
}

// positiveProviderConfigInt reads a token count (context window, output
// limit) from Spec.ProviderConfig[key]. JSON decoding yields float64 for
// numbers, so int/int64/float64 are all accepted (the gemini harness's
// intFromProviderConfig idiom). Missing, non-numeric, fractional, or
// non-positive returns 0: the caller omits the pin. A fractional count is
// rejected rather than truncated — 1.9 must not become a 1-token limit — which
// is the same rule the extension applies (Number.isInteger).
func positiveProviderConfigInt(spec agent.Spec, key string) int {
	var n int
	switch v := spec.ProviderConfig[key].(type) {
	case int:
		n = v
	case int64:
		n = int(v)
	case float64:
		if v != math.Trunc(v) {
			return 0
		}
		n = int(v)
	}
	if n < 0 {
		return 0
	}
	return n
}

// ContextWindowRequiredError refuses a gateway session before any child
// starts when its model would be served by the injected provider and no
// context window is configured. The extension registers the model with no
// default (extensions/donmai-policy.ts): running on a guessed window would
// silently clamp a resolved 1M-context model — or oversell a smaller one —
// so the remedy is configuration, never a fallback: a positive
// contextWindow on the model's resolved profile.
type ContextWindowRequiredError struct {
	// Model is the model id the session pinned.
	Model string
}

func (e *ContextWindowRequiredError) Error() string {
	return fmt.Sprintf("pi: model %q is served through a gateway, which needs an explicit context window, and none is configured: set a positive contextWindow on the model's resolved profile (no default is applied)", e.Model)
}

// requireContextWindow returns a *ContextWindowRequiredError when the spec's
// model is served by the injected provider over a gateway binding and the
// spec carries no positive ProviderConfig["contextWindow"]. A model pi
// serves through one of its built-in providers is never refused here: pi's
// own catalog carries that model's window. Mirrors requireOutputLimit.
func requireContextWindow(spec agent.Spec) error {
	if !injectedProviderSelected(spec) {
		return nil
	}
	if spec.Endpoint == nil || spec.Endpoint.Host != agent.HostGateway {
		return nil
	}
	if positiveProviderConfigInt(spec, "contextWindow") > 0 {
		return nil
	}
	return &ContextWindowRequiredError{Model: spec.Model}
}

// OutputLimitRequiredError refuses a session before any child starts when its
// model would be served by the injected provider over a protocol that cannot
// express "no output limit", and no limit is configured. The extension then
// registers the model without maxTokens (there is deliberately no default), and
// pi's request builders for these protocols send the missing limit as null —
// which the Anthropic Messages API rejects on every request, because it has no
// server-side default. The Gemini API is refused on the same grounds: that it
// accepts the null is unverified. The remedy is configuration, never a
// fallback: a positive maxOutputTokens on the model's resolved profile.
type OutputLimitRequiredError struct {
	// Model is the model id the session pinned.
	Model string
	// API is the pi protocol the injected provider would speak.
	API string
}

func (e *OutputLimitRequiredError) Error() string {
	return fmt.Sprintf("pi: model %q is served over the %s protocol, which needs an explicit per-response output-token limit, and none is configured: set a positive maxOutputTokens on the model's resolved profile (no default is applied)", e.Model, e.API)
}

// outputLimitRequiredAPIs are the pi protocols whose requests cannot omit the
// output limit (see OutputLimitRequiredError). openai-completions and
// openai-responses simply send no limit, so the serving endpoint's own applies.
var outputLimitRequiredAPIs = map[string]bool{
	"anthropic-messages":   true,
	"google-generative-ai": true,
}

// requireOutputLimit returns an *OutputLimitRequiredError when the spec's model
// is served by the injected provider over a protocol that needs an explicit
// output limit and the spec carries no positive ProviderConfig
// ["maxOutputTokens"]. A model pi serves through one of its built-in
// providers is never refused here: pi's own catalog carries that model's
// limit.
func requireOutputLimit(spec agent.Spec) error {
	if !injectedProviderSelected(spec) {
		return nil
	}
	api := piAPIForProtocol(spec.Endpoint.Protocol)
	if !outputLimitRequiredAPIs[api] || positiveProviderConfigInt(spec, "maxOutputTokens") > 0 {
		return nil
	}
	return &OutputLimitRequiredError{Model: spec.Model, API: api}
}

// piAPIForProtocol maps a donmai WireProtocol to pi's pi-ai api name.
func piAPIForProtocol(p agent.WireProtocol) string {
	switch p {
	case agent.ProtoAnthropicMessages:
		return "anthropic-messages"
	case agent.ProtoOpenAIChat:
		return "openai-completions"
	case agent.ProtoOpenAIResponses:
		return "openai-responses"
	case agent.ProtoGeminiGenerate:
		return "google-generative-ai"
	default:
		return "openai-completions"
	}
}
