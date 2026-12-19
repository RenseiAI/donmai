// Package antigravity is the harness adapter for the Antigravity
// command-line agent (`agy`). It runs a session by launching the user's own
// installed program as `agy acp` and speaking the Agent Client Protocol
// (JSON-RPC over the child's standard input and output) through
// provider/acp. One program process serves one session.
//
// # Integration rules
//
// The provider permits running the unmodified program through its
// supported interfaces, and suspends access for integrations that do
// otherwise. These rules bind this package and anyone who changes it; each
// is held by a test in this package.
//
//  1. Only the installed program. The program is the configured absolute
//     path or "agy" on PATH in an absolute directory, named agy or
//     antigravity, resolved once at construction with symbolic links
//     evaluated, and launched by that absolute path. A program inside the
//     session working directory is refused. A link or wrapper named agy is
//     the user's own installation choice: it is accepted and its target is
//     recorded in the launch record. The adapter never downloads, bundles,
//     copies, patches or changes the program.
//  2. Only the protocol. The adapter speaks ACP over the child's pipes and
//     makes no network call of its own. No provider host name and no
//     address appears in this package.
//  3. Never the program's files. The adapter opens nothing under the
//     program's configuration or data directories. Everything comes over
//     the protocol; the program's log goes to the session's state
//     directory through the documented --log-file flag. File reads the
//     program asks for are served from the session working directory only.
//  4. Never sign-in material. The adapter handles no credential of the
//     program's and relays no sign-in code or link. Sign-in required is
//     decided only by the program's authentication-required error: the
//     session then ends with a *ConditionError of kind
//     ConditionSignInRequired carrying only the advertised method ids and a
//     fixed instruction. Text never decides sign-in and never cancels a
//     turn. On host sign-in, a link in the program's text that carries two
//     or more authorization parameters (plain or URL-encoded) or a device
//     code parameter is shown as SignInLinkPlaceholder in assistant text,
//     reasoning, tool-call titles and plan entries, and the protocol payload
//     is not attached to those events; the turn continues. A link with a
//     single authorization parameter stays. Tool input and output, and the
//     files the program writes, are the user's work and are untouched.
//     authenticate is called only for the documented key method on an
//     own-key session, never for a personal sign-in.
//  5. Honest identity. initialize sends the embedding binary's own name and
//     version (Options.ClientInfo); another product's name is refused. A
//     model is chosen only from the values the program offers this client
//     (ChooseModel), so no model offered only to other clients is asked for.
//  6. No environment tricks. The child environment is the session's
//     environment as given. On host sign-in the adapter removes the
//     variables in hostSignInStrippedEnv so an ambient key never replaces
//     the user's sign-in. It sets no variable of its own. The inherited
//     process environment supplies home and configuration locations; a
//     session environment that sets a home, profile, configuration-location
//     or code-injection variable is refused with *EnvironmentRefusedError
//     (see refusedExplicitEnv), and a session PATH entry must be absolute and
//     outside the session working directory. Working-directory comparisons
//     use real paths, so a link cannot hide either side, and a path that
//     cannot be resolved is refused.
//  7. Agent sessions only. There is no single-completion path: every use
//     of the program is a session with its tools and prompt intact. The
//     program's own sub-agents are projected read-only: the adapter sends
//     nothing for a child session and never starts one. The one use
//     outside a session is the documented usage read,
//     `agy -p "/usage" --output-format json`, a command that reports quota
//     and runs no model turn.
//  8. One person per sign-in. The adapter has no notion of accounts,
//     profiles or rotation, and a session cannot point the program at
//     another sign-in through its environment (rule 6).
//  9. The program's bypass flag is passed only when the session's
//     effective tool approval level is bypass and its tool policy carries
//     no entry, and the launch record (SystemSubtypeLaunch) shows it. The
//     deny entries are answered first on every permission request, a
//     request the policy would ask a person about is refused, and no level
//     above bypass is declared until a fixture of the exact program proves
//     one.
//
// # What is implemented
//
// A Headless session of one turn: initialize, session/new in the session
// working directory, session/prompt with the session prompt, streamed
// message, thought, tool-call and plan updates mapped to agent events,
// session/cancel on Stop (repeated until the turn ends, then a kill at the
// caller's deadline), and exactly one terminal event in every case. Each
// turn runs under Options.TurnTimeout. The session never waits on its
// consumer; once it has ended, each undelivered event waits at most
// StopGrace for a reader and is then dropped. Once the program has exited,
// its standard error is read for at most 200 ms more, so a process it
// started that keeps standard error open does not hold the stop.
//
// Quota, suspension, account verification and subscription refusals end
// the session with a typed condition and are never retried, on this
// sign-in or another (the refusal table is in refusals.go). A quota
// condition carries its reset time when the program's report names one.
// They are read from structured signals first: the code and data
// of an error answer. Message text counts only when the turn's whole
// content is one short message that is the notice itself, starting with the
// provider's suspension sentence, or with the provider's code followed by
// a colon or nothing, or a JSON error object carrying the code; that
// message is then replaced by the condition. Not caught: a
// notice followed by another message in the same turn, a notice split
// across two message ids, or a notice inside a longer reply; such a turn
// ends as the program reports it.
//
// Tool policy and context: permission requests, and the file reads the
// adapter serves, are answered from the session's resolved tool policy, deny
// entries first (permissions.go). Calls the program runs without asking are
// not checked, so the tool policy is reported approximated unless the
// session runs at bypass with nothing to enforce. Under a scoped entry, a
// request the adapter cannot read whole is refused: input keys it does not
// list, a shell expansion or escape, text outside ASCII in a command or a
// host, a percent-encoded host. Entries matched on a tool name rely on a
// field the protocol does not define, so they are unproven against the real
// program. The adapter resolves symbolic links in the file reads it serves,
// and serves the bytes of the file it checked. Accepted residual risks,
// named in the launch record: symbolic links in the program's own requests;
// hard links; a synonym flag (git push -f under a --force entry); the same
// words in another order (git push origin main --force under a git push
// --force entry), since a command entry of several words matches only when
// those words come first and in that order; shell output written to a file
// (>, >>, tee) under an Edit entry; a shell fetch such as curl under a
// WebFetch entry; text fed to an interpreter; cat of a denied file. Every
// permission request is answered from the tool policy, because the protocol
// carries no marker for "the provider wants a person"; such a marker is a
// condition of adding any provider-key cell. The program's --sandbox is
// passed when the session asks for a sandbox and is reported approximated;
// MCP servers (when hook_context allows) and appended instructions (when the
// program advertises the protocol's system prompt append) go through
// session/new (context.go). The launch record's Rendering reports each
// channel applied, approximated or unsupported; the workspace rule file,
// skills and hooks are unsupported.
//
// A program that lacks a capability the session needs: what the program
// supports is known only after initialize. Appended instructions without
// sessionCapabilities.systemPrompt, an HTTP MCP server without
// mcpCapabilities.http, an MCP server whose headers come from a helper
// command, or a transport the adapter does not pass end Spawn and Resume
// with the shared typed delivery refusal (code delivery_unsupported:
// *agent.PromptAdaptationError on the instructions' prompt channel,
// *agent.ToolAdaptationError on the MCP server channel) naming the
// capability, wrapped with agent.ErrSpawnFailed. The program is stopped
// and reaped first; no session is opened and nothing is dropped. Both
// receipts the session's adaptation recorded are recorded again with
// decision "denied", since no session started; on the refused channel's
// receipt its entries are denied too (unsupported.go).
//
// Steering and waking: the manifest declares agent.NoticeDeliveryACP, carried
// by Handle.Inject. A message injected while the turn runs is sent as a
// second session/prompt, which the program documents as steering that turn
// rather than starting a new one; a message injected before the turn starts
// waits for it. It is not queued for a later turn and the turn is not
// cancelled for it. Inject has three outcomes, judged by the order in which
// the answers are read off the wire:
//
//   - delivered (nil): the program answered the steering prompt without an
//     error before it answered the turn;
//   - not delivered (agent.ErrNoTurnRunning, with agent.ErrUnsupported): the
//     message was never written, because no turn could take it (the session
//     is idle, stopping or ended, or the turn's own answer had already been
//     read) or the write failed. A handle runs one turn, so waking an idle
//     session is Resume, which the runner does only where the session's
//     policy allows a wake (wake_inject). This is the only outcome after
//     which the message may be sent again;
//   - delivery unknown (agent.ErrDeliveryUnknown): the message was written
//     and the program did not answer it before the turn's answer, or the
//     caller stopped waiting. The program may have folded it into the turn
//     or run it as a turn of its own. The outcome is final: the message is
//     never sent again automatically.
//
// A program that refuses the steering prompt with an error is reported with
// that error. The runner reports a message that was not delivered, or whose
// delivery is unknown, to its sender as a notice whose text begins with
// agent.MessageNotDeliveredPhrase ("message not delivered") or
// agent.MessageDeliveryUnknownPhrase ("message delivery unknown"); a client
// matches on that prefix, since the notice's code and delivery id are not
// carried over the activity wire today. When a steering prompt is left unanswered by the end of its
// turn, the session sends session/cancel before it shuts the program down;
// that is best effort, and stops a turn the program started for the
// message only if the program reads the cancel in time. The program's
// answer order for a steering prompt is unproven against the real program
// and the first live session will capture it: the manifest therefore marks
// the harness unstable and its notice channel approximated, and the tests
// that rely on the stub's order are named TestSteeringStubOrder_.
//
// Resume: Resume reopens the program session the InitEvent named in a new
// program process, launched exactly as Spawn launches one (the same program,
// environment rules and login type; nothing chooses or changes a sign-in),
// with session/resume when initialize advertises it, else session/load, and
// runs the spec's prompt as its turn. A resumed session is treated as a new
// one: the same checks refuse it before the program starts, its permission
// requests are answered from the same tool policy, and session/resume or
// session/load carries the MCP servers and appended instructions session/new
// would, since the new process has none of the old one's MCP connections.
// History session/load replays is not projected as events. A program that advertises neither fails Resume with
// agent.ErrUnsupported and no new session is started in its place; an
// unknown id fails with agent.ErrSessionNotFound.
//
// What a launch's initialize answer said about reopening is remembered, by
// the Provider and in memory only, for the program session it opened, when
// the answer advertised neither method: a later Resume of that session is
// refused with the same error before the program starts, after the same
// checks, so the end-of-session steering fallback and each wake of an idle
// session no longer start the program only to read that answer again. Only
// such session ids are kept, never an answer about sign-in, nothing on disk
// and nothing shared with another Provider; a session the Provider does not
// know (a resume in a new process, say) starts the program and asks. The
// memory is bounded at maxRememberedNoReopen (256) ids, oldest forgotten
// first, because a Provider may outlive many sessions in an embedder; a
// forgotten id costs one launch that asks again. A program updated during
// the session to advertise reopening is seen only once that session is
// forgotten or in a new process.
//
// Model and effort: the program names effort inside the model name. A
// session that asks for a model or an effort has it mapped by ChooseModel
// to one of the values the program offered at session/new, set when it is
// not already current, and recorded (SystemSubtypeModelSelection, then the
// applied effort). The program may offer its models through a model
// configuration option (session/set_config_option) or the protocol's older
// model list (session/set_model); a readable configuration option wins
// when both are offered. Effort clamps to the nearest offered level and is
// never refused. A model the chosen surface does not offer ends the
// session before its turn with ConditionModelNotEntitled; no other model is
// tried and nothing is retried. A program that offers no model selection,
// or only one that cannot be read, is not a refusal: the session runs on
// the program's default and the record says ModelSelectionUnsupported,
// with what was asked and any read failure. A model with effort variants asked without an effort
// keeps the current variant, else takes the one nearest to medium.
// Single-completion use stays
// refused (rule 7), so ChooseModel has no other caller yet.
//
// Sub-agents: the adapter advertises the protocol's subagents capability.
// A tool call whose content references a child session the program
// announced becomes a SubagentEvent, and the child's own tool calls carry
// that call's id as their parent. A child's tool-call ids are emitted
// prefixed with the child's session id ("%" and "/" percent-escaped) and
// "/", so a child that repeats its parent's or another child's ids cannot
// collide with them; see subagents. The root session's ids are passed
// through unchanged, so one root id that itself reads <child>/<id> could
// still equal a child's; this is accepted. Only the root session's
// own updates feed the turn's text, final message and cost. An
// announcement counts only when made on the root or an announced
// descendant and never names the root; updates from any other session are
// dropped and counted, never mapped as the root's.
//
// Accounting: the protocol carries no usage counts, so they are never
// reported. The cost is the root session's latest cumulative cost when the
// program reports one in US dollars (ResultEvent.ObservedCostUsd); a child's
// cost is never added, and nothing is converted or estimated. Each session
// ends with an agent.SystemSubtypeUsageAccounting record saying which
// figures were reported. This record is the adapter's evidence for the
// cost-accuracy support axis.
//
// Usage reading and the login check: Provider.ReadUsage runs the usage
// read once, through the same program, environment and refusals as a
// session launch, bounded by Options.UsageTimeout, and maps only the
// report shapes listed at parseUsageReport to usage windows (weekly and
// five-hour per model group); anything else is unrecognized, never zero
// or unlimited. Provider.CheckLogin reports signed in, not signed in or
// unknown from that same read, with only harness, verdict and time. Neither
// retries or repeats; how often to call them is the caller's decision.
//
// Selection: the manifest declares ExplicitSelectionOnly, so the runner never
// offers this harness as a default routing candidate. A session reaches it
// only by naming it, as its harness or as its legacy provider. Nobody has
// yet driven the real program through a runner, and a host may have the
// program installed without having asked for it; until that is proven,
// sessions nobody aimed at the program never land on it. Removing the
// declaration is a deliberate, reviewed change.
//
// Interactive sessions: when Spec.Interactive is non-nil, the adapter
// launches donmai's own hidden console subcommand (`harness-console
// antigravity`) under a PTY through provider/harness/ptycli. The console
// itself launches the user's installed program as `agy acp` over pipes
// using the exact same binary resolution, flags and environment rules as a
// headless session; the program never sees a terminal. The console renders
// a sanitized line-oriented chat interface on the PTY, drives multi-turn
// session/prompt and mid-turn steering, puts policy-ask permission
// requests to the attending person with approval markers, replays
// session/load history marked as history without re-emitting it as
// new-turn events, emits structured agent events as NDJSON on a dedicated
// inherited descriptor, and accepts runner notices over a control
// descriptor. The manifest's SupportsInteractivePTY flag therefore means
// that donmai hosts an interactive terminal for this harness while still
// speaking only ACP to the program.
package antigravity
