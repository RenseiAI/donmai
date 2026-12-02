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
//  1. Only the installed program. The program is the configured path or
//     "agy" on PATH, named agy or antigravity, run as found. The adapter
//     never downloads, bundles, copies, patches, wraps or changes it.
//  2. Only the protocol. The adapter speaks ACP over the child's pipes and
//     makes no network call of its own. No provider host name and no
//     address appears in this package.
//  3. Never the program's files. The adapter opens nothing under the
//     program's configuration or data directories. Everything comes over
//     the protocol; the program's log goes to the session's state
//     directory through the documented --log-file flag. File reads the
//     program asks for are served from the session working directory only.
//  4. Never sign-in material. The adapter handles no credential of the
//     program's and relays no sign-in code or link. When the program
//     reports that sign-in is required, the session ends with a
//     *ConditionError of kind ConditionSignInRequired carrying only the
//     advertised method ids and a fixed instruction. authenticate is called
//     only for the documented key method on an own-key session, never for a
//     personal sign-in.
//  5. Honest identity. initialize sends the embedding binary's own name and
//     version (Options.ClientInfo); another product's name is refused.
//  6. No environment tricks. The child environment is the session's
//     environment as given. On host sign-in the adapter removes the
//     variables in hostSignInStrippedEnv so an ambient key never replaces
//     the user's sign-in. It sets no variable of its own, and refuses a
//     session environment that sets one of refusedExplicitEnv or an AGY_
//     variable.
//  7. Agent sessions only. There is no single-completion path: every use
//     of the program is a session with its tools and prompt intact.
//  8. One person per sign-in. The adapter has no notion of accounts,
//     profiles or rotation.
//  9. The program's bypass flag is passed only when the session's
//     effective tool approval level is bypass, and the launch record
//     (SystemSubtypeLaunch) shows it.
//
// # What is implemented
//
// A Headless session of one turn: initialize, session/new in the session
// working directory, session/prompt with the session prompt, streamed
// message, thought, tool-call and plan updates mapped to agent events,
// session/cancel on Stop, and exactly one terminal event. Quota and
// suspension notices, which the program delivers as ordinary message text
// or error answers, end the session with a typed condition and are never
// retried. Permission requests are refused unless the session runs at the
// bypass level.
//
// Not implemented yet, and declared absent in the manifest: interactive
// sessions, message injection and steering, resume, MCP servers, tool
// policy rendering, model and effort selection, sub-agent events, usage
// reading and cost.
package antigravity
