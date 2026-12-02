package agent

// oneshot.go — the one-shot / structured-completion lane (Phase 4a).
//
// See 02-two-axis-architecture.md §2.4 + §3.5. A one-shot is a non-interactive,
// optionally schema-constrained completion: "give me a JSON value matching this
// schema, prefer the user's subscription (≈$0), no agent loop." It is the shared
// primitive behind KG-extraction and arch-intel drift (which today each hand-roll
// their own single-turn LLM call) — Phase 5 re-homes them onto this lane.
//
// Two strictness postures, chosen by the resolved (auth, cell) — never a
// per-provider default (§3.5):
//
//   - SUBSCRIPTION / BringsOwnAuth cells deliver SOFT JSON via SpawnComplete:
//     drive the harness to terminal, append the schema instruction, then
//     validate-repair-drop on !SchemaOK. Cheap, not server-enforced. This is the
//     accepted KG posture (ADR-2026-06-03: parse-or-drop). Any HarnessProvider
//     gets this lane for free — that is what SpawnComplete provides.
//   - KEYED (byok/metered) cells deliver STRICT native structured: the raw
//     harness sets the protocol's structured primitive (responseSchema /
//     json_schema / response_format) and the model is constrained server-side.
//     Such a harness implements OneShotProvider.Complete DIRECTLY (Phase 4b).
//
// Per-token coalescing is a non-issue here: SpawnComplete reads to terminal and
// returns Structured; it never rides streaming deltas, so the "providers drop
// partial deltas" anti-spam rule is preserved — AssistantTextEvent already
// carries complete-message chunks.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// Message is one turn in a one-shot request. Role is "user" or "assistant"
// (empty defaults to "user"). Kept minimal — the one-shot consumers (KG,
// arch-intel) are single-prompt; multi-turn is supported but rarely needed.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// OneShotRequest is a schema-constrained, non-interactive completion request.
// Endpoint is the resolved (company, model, host, auth) binding — the same
// binding currency the interactive Spawn path uses (Spec.Endpoint). A nil
// Endpoint falls back to the harness/env default, mirroring Spec.
type OneShotRequest struct {
	System   string    `json:"system,omitempty"`
	Messages []Message `json:"messages"`
	// Model names the model to run when no Endpoint is bound; when Endpoint is
	// set, Endpoint.Model wins. Lets a caller request a one-shot against a model
	// id without constructing a full EndpointBinding (the KG-extraction case).
	Model          string           `json:"model,omitempty"`
	Endpoint       *EndpointBinding `json:"endpoint,omitempty"`
	Effort         EffortLevel      `json:"effort,omitempty"`
	ResponseSchema json.RawMessage  `json:"responseSchema,omitempty"` // nil => free text
	MaxTokens      int              `json:"maxTokens,omitempty"`      // honored by native Complete; CLI harnesses self-limit
}

// OneShotResult is the projection of a completion onto a (text, structured)
// pair. Structured is populated iff ResponseSchema was set; SchemaOK reports
// whether it extracted AND validated — false means the caller retries, repairs,
// or drops (the bounded-injection-to-a-junk-node posture). Cost is nil for
// BringsOwnAuth cells (the user's own subscription/login pays — nothing metered
// to attribute).
type OneShotResult struct {
	Text          string          `json:"text"`
	Structured    json.RawMessage `json:"structured,omitempty"`
	SchemaOK      bool            `json:"schemaOk"`
	Cost          *CostData       `json:"cost,omitempty"`
	TransportUsed TransportKind   `json:"transportUsed,omitempty"`
}

// OneShotProvider is the completion lane for providers that satisfy a one-shot
// request WITHOUT driving an agent session. It deliberately carries only the
// completion verb.
//
// Two shapes qualify:
//
//   - a pure direct-API completion (e.g. a future Anthropic Messages
//     forced-tool one-shot), and
//   - a CLI harness that has a genuinely NON-AGENTIC print mode — the claude
//     CLI's `-p --output-format json --tools "" --max-turns 1` invocation is
//     one process, no tools, no workspace, no agent loop. That is a different
//     thing from SpawnComplete's MaxTurns=1 projection, which still boots the
//     full agent harness (tool definitions, MCP servers, project memory) and
//     merely caps its turns. See provider/harness/claude/oneshot.go.
//
// The remaining session harnesses (codex, opencode, stub) do
// NOT implement it and ride SpawnComplete; the direct in-box harnesses (Gemini,
// Ollama) deliver STRICT structured natively by honoring Spec.ResponseSchema
// inside their existing Spawn — so SpawnComplete already yields native-strict
// output for them without a separate Complete method.
type OneShotProvider interface {
	Complete(ctx context.Context, req OneShotRequest) (OneShotResult, error)
}

// Complete is the public one-shot entry point — the strategy resolver of
// 02-two-axis-architecture.md §3.5. A provider that implements OneShotProvider
// (pure direct-API one-shot) is used directly; every HarnessProvider otherwise
// rides SpawnComplete, which delivers strict output when the harness honors
// Spec.ResponseSchema (Caps.NativeJSONMode — gemini/ollama/codex) and soft output
// (prompt-instructed, validate-repair-drop) otherwise. Callers (KG, arch-intel)
// should call Complete, not SpawnComplete, so the strategy stays config-resolved.
func Complete(ctx context.Context, h HarnessProvider, req OneShotRequest) (OneShotResult, error) {
	if osp, ok := h.(OneShotProvider); ok {
		return osp.Complete(ctx, req)
	}
	return SpawnComplete(ctx, h, req)
}

// SpawnComplete gives any HarnessProvider the one-shot lane for free: spawn an
// interactive session, drive it to terminal, and project the assistant output
// onto a OneShotResult. Native-JSON harnesses (raw) override with a direct
// Complete(); codex stays on this path but threads Spec.ResponseSchema as
// turn/start outputSchema (native strict); everything else (claude-code,
// opencode, stub) rides this soft path.
//
// SOFT JSON: when req.ResponseSchema is set, the schema instruction is appended
// to the prompt and the collected text is run through extractAndValidate. A
// !SchemaOK result is NOT an error — it is the documented validate-repair-drop
// signal returned on the OneShotResult for the caller to handle.
//
// A session that ends with a failure ResultEvent, an ErrorEvent, or no terminal
// event at all IS an error (distinct from a successful-but-unparseable result).
// An ErrorEvent that says the session continues (SessionContinues) is not.
func SpawnComplete(ctx context.Context, h HarnessProvider, req OneShotRequest) (OneShotResult, error) {
	spec := specFromOneShot(req)
	sess, err := h.Spawn(ctx, spec)
	if err != nil {
		return OneShotResult{}, fmt.Errorf("oneshot: spawn: %w", err)
	}
	// Always stop the session, even if ctx was cancelled mid-drive — give Stop
	// its own bounded, non-cancelled context so cleanup (SIGTERM→grace→SIGKILL)
	// actually runs rather than returning instantly on the dead parent ctx.
	defer func() {
		stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = sess.Stop(stopCtx)
	}()

	var text strings.Builder
	var cost *CostData
	var sawResult bool
	var failErr error
	events := sess.Events()
drain:
	for {
		// Honor ctx during the drive so a hung/buggy harness that never closes
		// its event channel can't pin Complete forever — on cancel we return
		// ctx.Err() and the deferred Stop still tears the session down.
		select {
		case <-ctx.Done():
			return OneShotResult{}, ctx.Err()
		case ev, open := <-events:
			if !open {
				break drain
			}
			switch e := ev.(type) {
			case AssistantTextEvent:
				// Complete-message chunks only (the provider anti-spam rule
				// already guarantees this) — safe to concatenate without delta
				// coalescing.
				text.WriteString(e.Text)
			case ResultEvent:
				sawResult = true
				cost = e.Cost
				if !e.Success {
					failErr = fmt.Errorf("oneshot: session failed: %s", strings.Join(e.Errors, "; "))
				}
				// The terminal result ends the one-shot. A harness that keeps
				// its event channel open after the result (to accept a steering
				// message) must not pin the completion until the context ends;
				// the deferred Stop releases the session.
				break drain
			case ErrorEvent:
				// An error the session continues past is not its failure.
				if !e.SessionContinues {
					failErr = fmt.Errorf("oneshot: session error: %s", e.Message)
				}
			}
		}
	}
	if failErr != nil {
		return OneShotResult{}, failErr
	}
	if !sawResult {
		return OneShotResult{}, fmt.Errorf("oneshot: session ended without a terminal result event")
	}

	return ProjectOneShot(req, text.String(), cost, h.Manifest().Caps.Transport), nil
}

// specFromOneShot translates a OneShotRequest into the interactive Spec
// SpawnComplete drives. The schema is delivered TWO ways so one path fits every
// harness: (1) Spec.ResponseSchema — honored natively (STRICT, server-enforced)
// by NativeJSONMode harnesses (gemini/ollama/codex); (2) a soft prompt instruction
// appended for harnesses that have no JSON-schema flag (the CLI/pty harnesses,
// validate-repair-drop). Setting both is safe: a native harness reads
// Spec.ResponseSchema and the redundant instruction only reinforces it; a soft
// harness ignores Spec.ResponseSchema and relies on the instruction. MaxTurns is
// pinned to 1: a one-shot is a single completion, not an agent loop.
func specFromOneShot(req OneShotRequest) Spec {
	prompt := OneShotPrompt(req)
	one := 1
	spec := Spec{
		Prompt:             prompt,
		SystemPromptAppend: req.System,
		Autonomous:         true,
		Effort:             req.Effort,
		MaxTurns:           &one,
		// An explicitly empty allow list: a one-shot is a single completion,
		// so a harness whose tool surface follows the allow list offers it no
		// tools. (nil would mean "unconfigured", which offers the harness's
		// native surface below an allow-gated toolApproval level.)
		AllowedTools:   []string{},
		Model:          req.Model,          // bare model id (when no Endpoint bound)
		ResponseSchema: req.ResponseSchema, // native-strict for NativeJSONMode harnesses
	}
	if req.Endpoint != nil {
		spec.Endpoint = req.Endpoint
		if req.Endpoint.Model != "" {
			spec.Model = req.Endpoint.Model // a bound endpoint's model wins
		}
	}
	return spec
}

// OneShotPrompt renders a OneShotRequest into the single prompt string a
// one-shot delivers to the model: the flattened turn list, plus the soft
// schema instruction when ResponseSchema is set.
//
// It is EXPORTED because there are now two lanes that must produce byte-identical
// prompts for the same request: SpawnComplete (via specFromOneShot) drives an
// interactive harness, and a harness that implements OneShotProvider over its
// own non-agentic CLI mode (provider/harness/claude/oneshot.go) builds argv +
// stdin directly. Sharing this function is what keeps the two from drifting —
// a prompt difference between the lanes would silently change model behavior
// depending on which lane a caller happened to resolve to.
func OneShotPrompt(req OneShotRequest) string {
	prompt := flattenMessages(req.Messages)
	if len(req.ResponseSchema) > 0 {
		if prompt != "" {
			prompt += "\n\n"
		}
		prompt += schemaInstruction(req.ResponseSchema)
	}
	return prompt
}

// ProjectOneShot builds the OneShotResult for a completed one-shot from its raw
// assistant text. It carries text/cost/transport through and, when
// req.ResponseSchema is set, runs the validate-repair-drop extraction that
// populates Structured + SchemaOK.
//
// Exported for the same reason as OneShotPrompt: an OneShotProvider
// implementation must project its output exactly as SpawnComplete does, so a
// caller sees the same OneShotResult semantics no matter which lane ran. A
// !SchemaOK result is NOT an error — it is the documented drop signal.
func ProjectOneShot(req OneShotRequest, text string, cost *CostData, transport TransportKind) OneShotResult {
	out := OneShotResult{
		Text:          text,
		Cost:          cost,
		TransportUsed: transport,
	}
	if len(req.ResponseSchema) > 0 {
		out.Structured, out.SchemaOK = extractAndValidate(out.Text, req.ResponseSchema)
	}
	return out
}

// flattenMessages renders a turn list into a single prompt string. A single
// message is returned verbatim (the common KG/arch-intel single-turn case);
// multi-turn is rendered "role: content" separated by blank lines.
func flattenMessages(msgs []Message) string {
	if len(msgs) == 1 {
		return msgs[0].Content
	}
	parts := make([]string, 0, len(msgs))
	for _, m := range msgs {
		role := m.Role
		if role == "" {
			role = "user"
		}
		parts = append(parts, role+": "+m.Content)
	}
	return strings.Join(parts, "\n\n")
}

// schemaInstruction is the soft-JSON directive appended to the prompt for CLI
// harnesses. It asks for a raw JSON value, no prose, no code fences.
func schemaInstruction(schema json.RawMessage) string {
	return "Respond ONLY with a single JSON value that conforms to this JSON Schema. " +
		"Output no prose, no explanation, and no Markdown code fences — just the raw JSON:\n" +
		string(schema)
}

// extractAndValidate extracts the first balanced JSON value from free text and,
// when a schema is provided, validates it. Returns (rawJSON, true) only when a
// well-formed JSON value was found AND (no schema, or the value validates).
// On any failure it returns (nil, false) — the validate-repair-drop signal.
func extractAndValidate(text string, schema json.RawMessage) (json.RawMessage, bool) {
	extracted, ok := extractJSONValue(text)
	if !ok {
		return nil, false
	}
	if len(schema) == 0 {
		return extracted, true
	}
	if !validateAgainstSchema(extracted, schema) {
		return nil, false
	}
	return extracted, true
}

// extractJSONValue finds the first balanced, VALID top-level JSON object or
// array in a string, tolerating surrounding prose and Markdown code fences
// (models often wrap JSON despite instructions). Each candidate opener (`{` or
// `[`) is scanned with string/escape awareness so a brace inside a string never
// throws off the depth count; a candidate that fails to balance or fails
// json.Valid is a FALSE START (e.g. a `{` quoted in leading prose), so the scan
// advances to the next opener and retries rather than giving up.
func extractJSONValue(text string) (json.RawMessage, bool) {
	for off := 0; off < len(text); {
		rel := strings.IndexAny(text[off:], "{[")
		if rel < 0 {
			return nil, false
		}
		start := off + rel
		if candidate, ok := scanBalancedJSON(text, start); ok {
			return candidate, true
		}
		off = start + 1 // false start — retry from the next opener
	}
	return nil, false
}

// scanBalancedJSON scans from a candidate opener at text[start] to its matching
// close, respecting string literals and escapes, and returns the substring iff
// it balances AND is valid JSON. Returns (nil, false) on an unbalanced run or a
// balanced-but-invalid candidate so the caller can retry from the next opener.
func scanBalancedJSON(text string, start int) (json.RawMessage, bool) {
	open := text[start]
	closeCh := byte('}')
	if open == '[' {
		closeCh = ']'
	}
	depth := 0
	inStr := false
	esc := false
	for i := start; i < len(text); i++ {
		c := text[i]
		if inStr {
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case open:
			depth++
		case closeCh:
			depth--
			if depth == 0 {
				candidate := text[start : i+1]
				if json.Valid([]byte(candidate)) {
					return json.RawMessage(candidate), true
				}
				return nil, false
			}
		}
	}
	return nil, false
}

// validateAgainstSchema reports whether instance validates against the given
// JSON Schema. A malformed schema or instance returns false (fail-closed for
// the SchemaOK signal — an unparseable schema can't certify anything).
func validateAgainstSchema(instance, schema json.RawMessage) bool {
	schemaDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(schema))
	if err != nil {
		return false
	}
	c := jsonschema.NewCompiler()
	if err := c.AddResource("oneshot://response-schema", schemaDoc); err != nil {
		return false
	}
	sch, err := c.Compile("oneshot://response-schema")
	if err != nil {
		return false
	}
	instDoc, err := jsonschema.UnmarshalJSON(bytes.NewReader(instance))
	if err != nil {
		return false
	}
	return sch.Validate(instDoc) == nil
}
