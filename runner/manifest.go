package runner

// Turn-result manifest — the deterministic turn-outcome wire (W3).
//
// A session's terminal outcome (the QA/acceptance verdict, the PR/commit it
// produced, a short summary) historically reached the platform only by
// SCRAPING the agent's free-form final message for a `WORK_RESULT:<verdict>`
// marker (runner/loop.go scanWorkResult). That scrape is fragile: weaker
// tool-using models forget the marker, bury it mid-sentence, or emit it on a
// non-final turn, and the platform then derives `result=unknown` and stalls the
// SDLC chain.
//
// The manifest replaces the scrape with a structured artifact the agent WRITES
// to a known path — `.agent/turn-result.json` under the worktree — at the end
// of its turn. The runner reads + validates it FIRST (runner/loop.go resolution
// order); the marker scrape and the deterministic backstop remain as fallbacks
// for agents that did not (or could not) write the file. Writing a file is a
// far more reliable instruction for a weak tool user than "end your final
// message with exactly one marker on its own line".
//
// The schema is intentionally minimal + versioned. It carries exactly what the
// platform's `applyTurnManifest` consumes — the verdict, a summary, and the
// artifact references (PR url, commit sha) — and nothing the runner already
// captures more authoritatively (cost, provider session id, failure mode are
// runner-owned, not agent-owned). Additive fields bump nothing; a breaking
// change bumps `schemaVersion`.
//
// Canonical: donmai-architecture/ADR-2026-06-15-turn-result-manifest.md
// (boundary: shared) + 013-orchestrator-and-governor.md § "completion
// contracts".

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/RenseiAI/donmai/agent"
	"github.com/RenseiAI/donmai/runtime/state"
	"github.com/RenseiAI/donmai/runtime/workarea"
)

// ManifestFileName is the worktree-relative path (under .agent/) the agent
// writes its turn-result manifest to. Stable wire contract — the prompt
// templates instruct the agent to write exactly this path, and the runner
// reads exactly this path.
const ManifestFileName = "turn-result.json"

// ManifestSchemaVersion is the current manifest schema version. The runner
// rejects a manifest whose `schemaVersion` it does not recognise so a future
// breaking schema change cannot be silently mis-parsed by an older runner.
const ManifestSchemaVersion = 1

// ErrNoManifest is returned by [ParseManifest] when no manifest file exists at
// the expected path. It is a benign, expected condition — the runner falls
// through to the marker scrape + backstop — so callers MUST distinguish it from
// a genuine parse/validation failure (which signals a malformed file the agent
// DID write).
var ErrNoManifest = errors.New("runner: no turn-result manifest")

// ErrNoInlineManifest is returned by [ParseInlineManifest] when the agent's
// final message carries no recoverable inline manifest — either there is no
// `Intended manifest:` label, or the JSON after it does not parse / validate.
// Like [ErrNoManifest] it is a benign, expected condition: the caller degrades
// cleanly to the WORK_RESULT marker scrape rather than failing the turn. It
// mirrors ErrNoManifest so the inline tier behaves like the file tier.
var ErrNoInlineManifest = errors.New("runner: no inline turn-result manifest")

// inlineManifestLabelRE matches the `Intended manifest:` label some agents
// print next to the WORK_RESULT marker as a backstop when their tool policy
// removed the file-writing tool and they COULD NOT write
// `.agent/turn-result.json`. The balanced-brace scan that follows starts at
// the first `{` after the label.
//
// The label is LINE-ANCHORED with the same lineStartPrefix as the verdict
// markers (loop.go), so a label quoted mid-sentence is ignored. Between the
// line start and the label it tolerates the markdown lead-ins stage prompts
// render the line with: blockquote `>` markers, one list bullet (`-`, `*`,
// `+`, `1.`, `1)`), and bold/italic/inline-code markers (`**`, `__`, `*`,
// `_`, a backtick), also around the colon. Matched case-insensitively over
// ASCII only (asciiLower). A match is not a verdict on its own: the block must
// be a schema-valid manifest, and a printed block never RAISES a verdict that
// a manifest FILE set — whether that file was written this turn or an earlier
// one (applyTurnManifest, reapplyTurnManifest); against a file it only lowers
// or, when no verdict exists yet, sets. A verdict the runner itself took from
// an earlier printed block is different: that block was only ever the
// tool-restricted stage's backstop, so a later turn's anchored marker raises
// it like any marker-held verdict. Anchoring does not make prose harmless by
// itself — a line that starts with
// the label and carries a valid manifest object is read as one.
var inlineManifestLabelRE = regexp.MustCompile(lineStartPrefix +
	`(?:>[ \t]*)*(?:(?:[-*+]|[0-9]+[.)])[ \t]+)?[*_` + "`" + `]*` +
	`intended[ \t]+manifest[ \t]*[*_` + "`" + `]*[ \t]*:`)

// TurnManifest is the deterministic turn-outcome the agent writes to
// `.agent/turn-result.json`. It is the agent-owned half of the session
// completion contract (013-orchestrator-and-governor.md § "completion
// contracts"); the runner owns the rest of the terminal envelope (cost,
// failure classification, provider session id).
//
// It is a type ALIAS of [agent.TurnManifest] — the wire-canonical struct that
// rides [agent.Result.Manifest] to the platform. Aliasing keeps a single source
// of truth for the contract: the parse/validate surface here and the wire
// carrier in the agent package are the same type, so a field can never drift
// between "what the runner reads" and "what the poster sends".
//
// Verdict vocabulary ("passed" | "failed" | "blocked") matches the legacy
// WORK_RESULT marker so the platform consumes either channel uniformly.
type TurnManifest = agent.TurnManifest

// validVerdicts is the closed set the manifest schema accepts. Mirrors the
// WORK_RESULT marker vocabulary (loop.go) so both channels are interchangeable.
var validVerdicts = map[string]struct{}{
	"passed":  {},
	"failed":  {},
	"blocked": {},
}

// validReviewVerdicts is the closed set the manifest schema accepts for the
// optional structured review outcome on review work (runner/loop.go
// scanReviewVerdict reads the same values from a REVIEW_VERDICT marker).
var validReviewVerdicts = map[string]struct{}{
	"APPROVE":                {},
	"APPROVE_WITH_FOLLOWUPS": {},
	"REQUEST_CHANGES":        {},
}

// manifestSchema is the JSON Schema the manifest is validated against, using
// the santhosh-tekuri/jsonschema/v6 pattern established in agent/oneshot.go
// (validateAgainstSchema). Keeping the contract as a schema — not just struct
// tags — lets a malformed agent-written file be rejected with a precise error
// rather than silently coerced (e.g. a string "1" schemaVersion, an unknown
// verdict, a missing required field).
//
// "findings" is deliberately absent: it is optional review detail, decoded
// tolerantly by [agent.TurnManifestFindings], and a value of the wrong shape
// must never cost the manifest its summary and verdicts.
const manifestSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "required": ["schemaVersion", "verdict"],
  "properties": {
    "schemaVersion": { "type": "integer", "minimum": 1 },
    "verdict": { "type": "string", "enum": ["passed", "failed", "blocked"] },
    "reviewVerdict": { "type": "string", "enum": ["APPROVE", "APPROVE_WITH_FOLLOWUPS", "REQUEST_CHANGES"] },
    "summary": { "type": "string" },
    "blockedReason": { "type": "string" },
    "pullRequestUrl": { "type": "string" },
    "pullRequest": false,
    "commitSha": { "type": "string" },
    "repositories": {
      "type": "array",
      "items": {
        "type": "object",
        "required": ["name"],
        "properties": {
          "name": { "type": "string", "minLength": 1 },
          "verdict": { "type": "string", "enum": ["passed", "failed", "blocked"] },
          "summary": { "type": "string" },
          "pullRequestUrl": { "type": "string" },
          "commitSha": { "type": "string" }
        }
      }
    }
  }
}`

// ParseManifest reads + validates the turn-result manifest at
// `<worktreePath>/.agent/turn-result.json`.
//
// Returns:
//   - ([*TurnManifest], nil) when the file exists, parses as JSON, validates
//     against [manifestSchema], and carries a recognised schemaVersion.
//   - (nil, [ErrNoManifest]) when no file exists — the benign "agent didn't
//     write one" case; the caller falls through to the marker scrape.
//   - (nil, error) for any genuine failure: read error, malformed JSON, schema
//     violation, or unrecognised schemaVersion. The agent DID write a file but
//     it is unusable — surface it so the resolution order falls through to the
//     scrape rather than swallowing a real problem silently.
//
// ParseManifest is pure aside from the single file read — no network, no
// mutation — so the resolution-order fork in loop.go is unit-testable in
// isolation.
func ParseManifest(worktreePath string) (*TurnManifest, error) {
	if strings.TrimSpace(worktreePath) == "" {
		return nil, fmt.Errorf("runner: ParseManifest: empty worktree path")
	}
	path := filepath.Join(worktreePath, state.AgentDirName, ManifestFileName)

	//nolint:gosec // G304: path is owned by the runner via the worktree manager.
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNoManifest
		}
		return nil, fmt.Errorf("runner: read turn-result manifest: %w", err)
	}

	return decodeManifest(raw)
}

// decodeManifest validates and decodes one manifest, written or printed.
func decodeManifest(raw []byte) (*TurnManifest, error) {
	if !validateManifestSchema(raw) {
		return nil, errors.New("runner: turn-result manifest failed schema validation")
	}

	var m TurnManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("runner: parse turn-result manifest: %w", err)
	}

	// Version gate: schema enforces minimum:1, but an older runner must reject
	// a FUTURE breaking version it cannot interpret rather than mis-read it.
	if m.SchemaVersion != ManifestSchemaVersion {
		return nil, fmt.Errorf(
			"runner: unsupported turn-result manifest schemaVersion %d (this runner supports %d)",
			m.SchemaVersion, ManifestSchemaVersion,
		)
	}

	var said manifestValues
	_ = json.Unmarshal(raw, &said)
	odd := said.Verdict.worst(&m.Verdict, validVerdicts)
	odd = said.ReviewVerdict.worst(&m.ReviewVerdict, validReviewVerdicts) || odd
	entries := manifestRepositoryEntries(&m)
	for i := range min(len(entries), len(said.Repositories)) {
		odd = said.Repositories[i].Verdict.worst(&entries[i].Verdict, validVerdicts) || odd
	}
	if odd && m.Verdict == "passed" && m.ReviewVerdict != "REQUEST_CHANGES" {
		return nil, errors.New("runner: turn-result manifest gives a verdict key a second value that is no verdict")
	}
	// Defensive: the schema enum already constrains verdict, but guard the
	// struct-level invariant too so a future schema relaxation can't leak an
	// unrecognised verdict into the resolution order.
	if _, ok := validVerdicts[m.Verdict]; !ok {
		return nil, fmt.Errorf("runner: turn-result manifest verdict %q is not one of passed/failed/blocked", m.Verdict)
	}
	if m.ReviewVerdict != "" {
		if _, ok := validReviewVerdicts[m.ReviewVerdict]; !ok {
			return nil, fmt.Errorf("runner: turn-result manifest reviewVerdict %q is not one of APPROVE/APPROVE_WITH_FOLLOWUPS/REQUEST_CHANGES", m.ReviewVerdict)
		}
	}
	if err := validateManifestRepositories(manifestRepositoryEntries(&m)); err != nil {
		return nil, err
	}
	m.Findings = NormalizeManifestFindings(m.Findings)
	return &m, nil
}

// manifestValues is every value a manifest gives for its keys, in any spelling:
// encoding/json ignores case and would keep the last one.
type manifestValues struct {
	SchemaVersion, Verdict, ReviewVerdict jsonValues
	Repositories                          []struct{ Verdict jsonValues }
}

type jsonValues []string

func (v *jsonValues) UnmarshalJSON(raw []byte) error {
	value := string(raw)
	_ = json.Unmarshal(raw, &value)
	*v = append(*v, value)
	return nil
}

// worst puts the most negative of several values in place of the last one. It
// reports whether one of them is no verdict.
func (v jsonValues) worst(kept *string, verdicts map[string]struct{}) (odd bool) {
	if len(v) < 2 {
		return false
	}
	*kept = ""
	for _, value := range v {
		if _, ok := verdicts[value]; ok {
			*kept = worse(*kept, value, true)
		} else {
			odd = true
		}
	}
	return odd
}

// ParseInlineManifest recovers a turn-result manifest from an `Intended
// manifest: { … }` JSON block the agent printed INLINE in its final message.
//
// Some stages run under a tool policy that removes the file-writing tool, so the
// agent CANNOT write `.agent/turn-result.json`. Their prompt has them print the
// manifest inline next to the WORK_RESULT marker as a backstop. Without this
// tier the runner would reduce that backstop to only the scraped marker verdict
// and lose the structured summary; this recovers the full manifest so the same
// structured outcome the file tier produces reaches the wire.
//
// It scans finalMessage for the (case-insensitive, whitespace-flexible)
// `Intended manifest:` label, extracts the FIRST balanced JSON object after it
// with a string-literal-aware brace scan (a `{`/`}` inside a JSON string value
// does NOT truncate the object), and validates the result through the SAME path
// the file tier uses ([validateManifestSchema] + the [ManifestSchemaVersion]
// guard + the verdict enum).
//
// Returns:
//   - ([*TurnManifest], nil) when a labelled, balanced, valid manifest is found.
//   - (nil, [ErrNoInlineManifest]) for every degrade case — no label, no
//     balanced object after the label, JSON that does not parse, a schema
//     violation, or an unrecognised schemaVersion. The caller MUST fall through
//     to the marker scrape on this sentinel; an inline backstop is best-effort
//     and must never fail the turn on bad text.
//
// Pure: no I/O, no mutation. A trailing WORK_RESULT marker (or any other prose)
// after the JSON object is tolerated — the balanced scan stops at the matching
// close brace and ignores the remainder.
func ParseInlineManifest(finalMessage string) (*TurnManifest, error) {
	loc := inlineManifestLabelRE.FindStringIndex(asciiLower(finalMessage))
	if loc == nil {
		return nil, ErrNoInlineManifest
	}

	raw, ok := extractBalancedJSONObject(finalMessage[loc[1]:])
	if !ok {
		return nil, ErrNoInlineManifest
	}

	m, err := decodeManifest([]byte(raw))
	if err != nil {
		return nil, ErrNoInlineManifest
	}
	return m, nil
}

func validateManifestRepositories(repositories []agent.TurnManifestRepository) error {
	seen := make(map[string]struct{}, len(repositories))
	for _, repository := range repositories {
		if repository.Name == "" {
			return errors.New("runner: turn-result repository name is empty")
		}
		if _, duplicate := seen[repository.Name]; duplicate {
			return fmt.Errorf("runner: turn-result repository %q is duplicated", repository.Name)
		}
		seen[repository.Name] = struct{}{}
		if repository.Verdict != "" {
			if _, ok := validVerdicts[repository.Verdict]; !ok {
				return fmt.Errorf("runner: turn-result repository %q verdict %q is invalid", repository.Name, repository.Verdict)
			}
		}
	}
	return nil
}

func manifestRepositoryEntries(manifest *TurnManifest) []agent.TurnManifestRepository {
	if manifest == nil || manifest.Repositories == nil {
		return nil
	}
	return *manifest.Repositories
}

// extractBalancedJSONObject returns the FIRST balanced `{ … }` object in s,
// starting the scan at the first `{`. The scan is string-literal-aware: braces
// inside a JSON string value (and escaped quotes within it) do NOT affect the
// nesting depth, so a `}` in a summary string cannot truncate the object early.
// Returns (object, true) on the matched object, (\"\", false) when there is no
// opening brace or the object never closes (unbalanced).
func extractBalancedJSONObject(s string) (string, bool) {
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return "", false
	}

	depth := 0
	inString := false
	escaped := false
	for i := start; i < len(s); i++ {
		c := s[i]
		if inString {
			switch {
			case escaped:
				// Previous byte was a backslash; this byte is consumed as the
				// escaped char (handles \" and \\) and ends the escape.
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[start : i+1], true
			}
		}
	}
	return "", false
}

// compiledManifestSchema compiles the manifest JSON Schema once.
var compiledManifestSchema = sync.OnceValues(func() (*jsonschema.Schema, error) {
	schemaDoc, err := jsonschema.UnmarshalJSON(strings.NewReader(manifestSchema))
	if err != nil {
		return nil, err
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("runner://turn-manifest-schema", schemaDoc); err != nil {
		return nil, err
	}
	return c.Compile("runner://turn-manifest-schema")
})

// validateManifestSchema reports whether raw validates against the manifest
// JSON Schema. A malformed schema or instance returns false (fail-closed —
// an unparseable instance can't certify anything). Mirrors
// agent/oneshot.go::validateAgainstSchema.
func validateManifestSchema(raw json.RawMessage) bool {
	instDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(raw))
	if err != nil {
		return false
	}
	sch, err := compiledManifestSchema()
	return err == nil && sch.Validate(instDoc) == nil
}

// applyTurnManifest reads the agent-written turn-result manifest and folds it
// onto the terminal envelope, taking PRECEDENCE over the scraped WORK_RESULT
// marker (the verdict, summary, and PR url the manifest carries override the
// stream-observed values). It is the FIRST tier of the verdict resolution
// order (manifest → marker scrape → backstop); see runner/loop.go step 10·M.
//
// Same-turn precedence is file-wins: a turn that writes a manifest file while
// its own marker says otherwise is governed by the file — the prompts declare
// the file authoritative and the marker only the backstop, and the structured
// channel exists precisely because the scrape is fragile. Only a PRINTED
// block yields to the turn's own marker, and only to avoid RAISING it: a
// printed passed block never upgrades the turn's own anchored failed marker,
// while a printed failed block still lowers (or sets) it.
//
// The merge:
//   - Verdict → res.WorkResult and obs.workResult. "blocked" maps to
//     obs.blocked (+ obs.blockedReason) so the existing classifyBlocked fork
//     in loop.go treats a manifest-declared decline identically to a scraped
//     "WORK_RESULT:blocked" marker — no second classification path to keep in
//     sync.
//   - Summary → res.Summary (the agent's structured summary beats the
//     terminal-event message, which codex leaves empty).
//   - PullRequestURL → res.PullRequestURL + obs.pullRequestURL (so the blocked
//     fork's "PR-producing session is never blocked" guard sees a manifest PR).
//   - CommitSHA → res.CommitSHA ONLY when the runner has not already captured a
//     head sha; the runner's post-backstop git capture is authoritative.
//
// Best-effort, never fatal: ErrNoManifest (the common case — the agent wrote
// no file) falls through to the INLINE tier; any other file error logs at warn
// and falls through to the scraped marker. Mutates res + obs in place.
//
// Resolution order for the structured manifest: the written file FIRST, then —
// when no file exists — an `Intended manifest: { … }` block recovered from the
// agent's final message (the same text the marker scan reads). This inline tier
// exists for stages whose tool policy removed the file-writing tool: they cannot
// write the file but their prompt has them print the manifest inline as a
// backstop. The WORK_RESULT marker scrape remains the FINAL fallback below — any
// inline-parse degrade (ErrNoInlineManifest) is a silent no-op so a bad inline
// block never fails the turn.
func (r *Runner) applyTurnManifest(worktreePath string, qw QueuedWork, res *Result, obs *streamObservation) {
	m, fromFile := r.resolveTurnManifest(worktreePath, qw, obs.lastAssistantText, true)
	if m == nil {
		return
	}
	if !fromFile && raisesVerdict(obs.verdict(), m.Verdict) {
		r.logger.Info("printed turn-result manifest would raise the turn's own marker verdict; ignored",
			"sessionId", qw.SessionID,
			"markerVerdict", obs.verdict(),
			"printedVerdict", m.Verdict,
		)
		return
	}
	foldTurnManifest(m, res, obs)
	// Record which channel the envelope's manifest came from: a later turn's
	// anchored marker may raise a printed verdict but never a filed one
	// (reapplyTurnManifest).
	res.manifestPrinted = !fromFile
}

// manifestStamp identifies the manifest file at one moment so the runner can
// tell whether a follow-up turn rewrote it. An unchanged file keeps both its
// content and its mtime, and any rewrite, even one with identical content,
// moves the mtime.
type manifestStamp struct {
	exists  bool
	modNano int64
	content string
}

// stampManifest returns the current manifestStamp of
// `<worktreePath>/.agent/turn-result.json`. A missing or unreadable file stamps
// as absent. A named pipe does not wait for a writer.
func stampManifest(worktreePath string) manifestStamp {
	if strings.TrimSpace(worktreePath) == "" {
		return manifestStamp{}
	}
	//nolint:gosec // G304: path is owned by the runner via the worktree manager.
	f, err := os.OpenFile(filepath.Join(worktreePath, state.AgentDirName, ManifestFileName), os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return manifestStamp{}
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return manifestStamp{}
	}
	content, err := io.ReadAll(f)
	if err != nil {
		return manifestStamp{}
	}
	return manifestStamp{exists: true, modNano: info.ModTime().UnixNano(), content: string(content)}
}

// reapplyTurnManifest re-resolves the turn verdict after ONE follow-up turn
// (memory inject or tail steering). before is the manifest file's stamp taken
// just before that follow-up turn started; followUp is its observation.
//
// A follow-up turn changes the picture the earlier resolution saw, and the
// verdict follows the NEWEST signal, with one guard — an earlier FILE verdict
// can be lowered by the follow-up but never raised:
//
//  1. The manifest FILE was (re)written during the follow-up and is present
//     on disk: it is the agent's latest structured word and is folded like the
//     first turn's, so its verdict and summary beat the follow-up's terminal
//     prose (often just the PR URL the steering prompt asked for). A file the
//     follow-up deleted is not a rewrite.
//  2. The follow-up only PRINTED a line-anchored inline `Intended manifest`
//     block: it is folded unless it would RAISE the standing verdict
//     (standingVerdict) — whatever set it: an earlier manifest file, an
//     earlier turn's anchored marker, or the follow-up's own first anchored
//     marker. A printed block sets the verdict only when none exists yet.
//     (A printed stale verdict the follow-up's own marker raises below is
//     the exception that proves the marker's standing: the block is ignored
//     here, then the marker governs in step 3.)
//  3. Otherwise any earlier manifest (res.Manifest) is STALE, but still the
//     agent's authoritative structured verdict (the prompts say the file wins
//     and the marker is only the backstop) — with one asymmetry by source:
//     a FILE verdict may be superseded by the follow-up's own line-anchored
//     marker only to LOWER it — a stale "passed" gives way to a follow-up
//     "failed" or "blocked" — while a PRINTED verdict (res.manifestPrinted,
//     the tool-restricted stage's backstop) yields to the follow-up's marker
//     in EITHER direction: a later turn's anchored marker raises a printed
//     verdict exactly as it raises a marker-held one, so a passing re-check
//     after a memory-inject follow-up is reported as passed. The superseded
//     manifest is dropped so its verdict is never posted. In every other case
//     (no follow-up verdict, the same one, "unknown", or an upgrade of a
//     file verdict) the earlier manifest is folded again and posted.
//  4. No manifest at all: the follow-up's marker verdict is the turn's newest.
//     passed/failed/unknown already reached the envelope through applyTo; a
//     blocked verdict is routed to the blocked fork here.
//
// The fold never touches Status, FailureMode or Error: a failure the runner
// recorded is never cleared by an agent manifest.
func (r *Runner) reapplyTurnManifest(worktreePath string, qw QueuedWork, res *Result, obs *streamObservation, followUp streamObservation, before manifestStamp) {
	rewritten := stampManifest(worktreePath) != before
	stale := res.Manifest
	stalePrinted := stale != nil && res.manifestPrinted
	followUpVerdict := followUp.verdict()
	if fresh, fromFile := r.resolveTurnManifest(worktreePath, qw, followUp.lastAssistantText, rewritten); fresh != nil {
		standing := standingVerdict(res, obs, stale, followUpVerdict)
		if fromFile || !raisesVerdict(standing, fresh.Verdict) {
			foldTurnManifest(fresh, res, obs)
			res.manifestPrinted = !fromFile
			return
		}
		r.logger.Info("printed turn-result manifest in the follow-up would raise the standing verdict; ignored",
			"sessionId", qw.SessionID,
			"standingVerdict", standing,
			"printedVerdict", fresh.Verdict,
		)
	}
	if stale == nil {
		if followUpVerdict == "blocked" {
			markFollowUpBlocked(res, obs, followUp)
		}
		return
	}
	if stalePrinted && raisesVerdict(stale.Verdict, followUpVerdict) {
		r.logger.Info("printed turn-result manifest yields to the follow-up turn's own higher verdict; keeping the follow-up verdict",
			"sessionId", qw.SessionID,
			"manifestVerdict", stale.Verdict,
			"followUpVerdict", followUpVerdict,
		)
		res.Manifest = nil
		res.manifestPrinted = false
		res.WorkResult = followUpVerdict
		obs.workResult = followUpVerdict
		return
	}
	if !lowersVerdict(stale.Verdict, followUpVerdict) {
		foldTurnManifest(stale, res, obs)
		return
	}
	r.logger.Info("turn-result manifest predates the follow-up turn's own lower verdict; keeping the follow-up verdict",
		"sessionId", qw.SessionID,
		"manifestVerdict", stale.Verdict,
		"followUpVerdict", followUpVerdict,
	)
	res.Manifest = nil
	res.manifestPrinted = false
	if followUpVerdict == "blocked" {
		markFollowUpBlocked(res, obs, followUp)
		return
	}
	res.WorkResult = followUpVerdict
	obs.workResult = followUpVerdict
}

// lowersVerdict reports whether moving from verdict from to verdict to lowers
// it: only a "passed" can be lowered, to "failed" or "blocked".
func lowersVerdict(from, to string) bool {
	return from == "passed" && (to == "failed" || to == "blocked")
}

// raisesVerdict reports whether replacing the standing verdict with next would
// raise it: a move to "passed" from any set, non-passing verdict. A printed
// `Intended manifest` block may never do that — only an anchored marker in a
// later turn or a manifest file rewritten on disk can raise a verdict — so
// the guard gates the printed-block tier in applyTurnManifest (against the
// turn's own marker) and reapplyTurnManifest step 2 (against the standing
// verdict). Step 3 is the marker's own tier, not the block's: there a later
// anchored marker raises a verdict the runner took from a printed block.
func raisesVerdict(standing, next string) bool {
	return next == "passed" && standing != "" && standing != "passed"
}

// standingVerdict is the turn verdict that stands after a follow-up turn
// WITHOUT any block the follow-up printed: an earlier manifest (lowered by the
// follow-up's own anchored marker when that marker lowers a file verdict),
// else the follow-up's own anchored marker, else the verdict earlier turns'
// markers set. A printed stale verdict is deliberately NOT lowered here: the
// follow-up's marker raises it in step 3 instead, so the standing value keeps
// the printed verdict and the step-2 never-raise guard still ignores a fresh
// printed block that would raise it.
func standingVerdict(res *Result, obs *streamObservation, stale *TurnManifest, followUpVerdict string) string {
	switch {
	case stale != nil && lowersVerdict(stale.Verdict, followUpVerdict):
		return followUpVerdict
	case stale != nil:
		return stale.Verdict
	case followUpVerdict != "":
		return followUpVerdict
	case obs.blocked:
		return "blocked"
	default:
		return res.WorkResult
	}
}

// markFollowUpBlocked routes a follow-up turn's blocked verdict into the
// caller's blocked fork: any earlier passed/failed no longer describes the
// turn, and the decline rides obs.blocked (with the follow-up's reason).
func markFollowUpBlocked(res *Result, obs *streamObservation, followUp streamObservation) {
	res.WorkResult = ""
	obs.workResult = ""
	obs.blocked = true
	obs.close = followUp.close
	if followUp.blockedReason != "" {
		obs.blockedReason = followUp.blockedReason
	}
}

// resolveTurnManifest returns the validated manifest for this turn — the
// written file first (only when readFile is set), else an inline `Intended
// manifest` block recovered from finalText — or nil when neither yields a
// usable manifest. fromFile reports that the manifest was read from a file
// present on disk (not a printed block). Logs every outcome except the common
// "no manifest at all" case.
func (r *Runner) resolveTurnManifest(worktreePath string, qw QueuedWork, finalText string, readFile bool) (m *TurnManifest, fromFile bool) {
	err := ErrNoManifest
	if readFile {
		m, err = ParseManifest(worktreePath)
	}
	fromFile = err == nil
	if err != nil {
		if !errors.Is(err, ErrNoManifest) {
			r.logger.Warn("turn-result manifest unusable; falling back to marker scrape",
				"sessionId", qw.SessionID,
				"err", err,
			)
			return nil, false
		}
		// No file. Try to recover an inline manifest the agent printed in its
		// final message (a backstop for tool-restricted stages that cannot write
		// the file). On any degrade, fall through to the marker scrape.
		m, err = ParseInlineManifest(finalText)
		if err != nil {
			return nil, false
		}
		r.logger.Info("inline turn-result manifest recovered from final message (no file written)",
			"sessionId", qw.SessionID,
			"verdict", m.Verdict,
			"hasPR", m.PullRequestURL != "",
		)
	} else {
		r.logger.Info("turn-result manifest applied (overrides marker scrape)",
			"sessionId", qw.SessionID,
			"verdict", m.Verdict,
			"hasPR", m.PullRequestURL != "",
		)
	}
	if err := validateManifestDeclaration(qw, m); err != nil {
		r.logger.Warn("turn-result manifest repository projection unusable; falling back to marker scrape",
			"sessionId", qw.SessionID, "err", err)
		return nil, false
	}
	return m, fromFile
}

// foldTurnManifest merges a validated manifest onto the envelope and the
// stream observation. See applyTurnManifest for the field-by-field contract.
// It deliberately never touches res.Status, res.FailureMode or res.Error: those
// are runner-observed facts, and an agent-authored manifest must not clear a
// failure the runner recorded.
func foldTurnManifest(m *TurnManifest, res *Result, obs *streamObservation) {
	// Carry the validated manifest VERBATIM on the envelope so the poster can
	// post the structured object to the platform's applyTurnManifest route
	// (idempotent by content hash). runner.TurnManifest is a type alias of
	// agent.TurnManifest, so this assigns directly.
	res.Manifest = m

	switch m.Verdict {
	case "blocked":
		// A manifest-declared decline drives the same signal the marker scan
		// would. The verdict itself ("blocked") is NOT a QA work-result — leave
		// res.WorkResult unset for it (mirrors scanWorkResult, which never
		// returns "blocked" into obs.workResult; loop.go's scanVerdict
		// routes the decline through obs.blocked instead).
		obs.blocked = true
		if m.BlockedReason != "" && obs.blockedReason == "" {
			obs.blockedReason = m.BlockedReason
		}
	default:
		// "passed" | "failed" — the QA/acceptance verdict the platform
		// transitions on. Override the scraped marker on both the envelope and
		// the observation (so any later re-apply of obs stays consistent).
		res.WorkResult = m.Verdict
		obs.workResult = m.Verdict
	}

	if m.Summary != "" {
		res.Summary = m.Summary
	}
	// Structured review outcome rides next to the pass/fail verdict so
	// graders, the scorecard and reviewer calibration can read it without
	// scraping prose. Additive: empty when the agent gave no review verdict.
	if m.ReviewVerdict != "" {
		res.ReviewVerdict = m.ReviewVerdict
		obs.reviewVerdict = m.ReviewVerdict
	}
	if m.PullRequestURL != "" {
		res.PullRequestURL = m.PullRequestURL
		obs.pullRequestURL = m.PullRequestURL
	}
	// Advisory: the runner's own post-backstop git rev-parse is the
	// authoritative head sha (it runs AFTER tail recovery + backstop, which may
	// add commits). Only adopt the manifest sha when the runner has nothing.
	if m.CommitSHA != "" && res.CommitSHA == "" {
		res.CommitSHA = m.CommitSHA
	}
}

func validateManifestDeclaration(qw QueuedWork, manifest *TurnManifest) error {
	if qw.RepositoryDeclaration == nil {
		if len(manifestRepositoryEntries(manifest)) != 0 {
			return errors.New("runner: per-repository turn result requires a negotiated repository declaration")
		}
		return nil
	}
	declaration, err := qw.RepositoryDeclaration.Normalize()
	if err != nil {
		return err
	}
	mutable := make(map[string]struct{})
	for _, repository := range declaration.Repositories {
		if repository.Authority == workarea.RepositoryMutable {
			mutable[repository.Name] = struct{}{}
		}
	}
	repositoryResults := manifestRepositoryEntries(manifest)
	if len(repositoryResults) == 0 {
		if len(mutable) == 1 {
			if _, selectedIsMutable := mutable[declaration.Selected.Name]; selectedIsMutable {
				return nil
			}
		}
		return errors.New("runner: scalar turn result cannot represent every mutable repository in this declaration")
	}
	seen := make(map[string]struct{}, len(repositoryResults))
	for _, repository := range repositoryResults {
		if _, isMutable := mutable[repository.Name]; !isMutable {
			return fmt.Errorf("runner: turn-result repository %q is undeclared or read-only", repository.Name)
		}
		seen[repository.Name] = struct{}{}
	}
	for name := range mutable {
		if _, present := seen[name]; !present {
			return fmt.Errorf("runner: turn-result omitted mutable repository %q", name)
		}
	}
	return nil
}
