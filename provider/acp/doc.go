// Package acp is a client for the Agent Client Protocol (ACP): the
// JSON-RPC 2.0 protocol a client speaks over a child process's standard
// input and output to drive a coding agent.
//
// # Specification
//
// The package implements protocol version 1 as published in the ACP
// schema release schema-v1.35.0 (github.com/agentclientprotocol/
// agent-client-protocol, tag commit 113475040e7bd277517bfb6807b60a1eb2dad139,
// files schema/v1/schema.json and schema/v1/meta.json) and the protocol
// pages at agentclientprotocol.com/protocol (overview, initialization,
// session setup, prompt turn, tool calls, file system, terminals, session
// modes, config options, session list, cancellation, extensibility,
// transports). The draft version 2 schema in the same release is not
// implemented.
//
// # Version negotiation
//
// The initialization page says: "The initialize request MUST include the
// latest protocol version the Client supports. If the Agent supports the
// requested version, it MUST respond with the same version. Otherwise, the
// Agent MUST respond with the latest version it supports. If the Client does
// not support the version specified by the Agent in the initialize response,
// the Client SHOULD close the connection and inform the user about it."
//
// [Client.Initialize] therefore offers [ProtocolVersion] (1), accepts an
// answer of exactly 1, records it, and otherwise closes the connection and
// returns a *[VersionError].
//
// # Shape
//
// A [Client] runs over any reader and writer pair ([NewClient]); [Start]
// launches an *exec.Cmd the caller built and wires its pipes. The client:
//
//   - frames newline-delimited JSON-RPC messages, bounded by
//     [Options.MaxMessageBytes], and correlates responses by id, in any order;
//   - calls the agent's methods (initialize, authenticate, session/new,
//     session/load, session/resume, session/list, session/close,
//     session/set_mode, session/set_config_option, session/prompt) and sends
//     session/cancel and $/cancel_request;
//   - delivers session/update notifications in arrival order to
//     [Options.OnUpdate], typed where the schema variant is known and kept as
//     raw JSON (and counted) where it is not;
//   - answers session/request_permission through the caller's
//     [Options.RequestPermission] function;
//   - serves fs/read_text_file, fs/write_text_file and terminal/* only when
//     the caller supplies a handler, and advertises each capability only
//     then;
//   - advertises the subagents capability only when [Options.Subagents] is
//     set, and types the agent's subagent_update announcements and the
//     "session" content of its tool calls whether or not it was advertised;
//   - reads the older model listing of a session (models in the session/new,
//     session/load and session/resume results) and calls session/set_model,
//     which the version 1 schema of this release no longer defines; see
//     [SessionState.Models];
//   - answers any other agent request with "method not found", reports
//     unknown notifications and malformed frames, and keeps running.
//
// The client holds no credentials and no product identity of its own: the
// caller passes [Options.ClientInfo], and any secret an agent needs reaches
// it through the environment of the command the caller builds. A nil
// cmd.Env passes the caller's whole environment to the agent, so build it
// explicitly. The agent's standard error is discarded unless the caller
// sets cmd.Stderr (see [Start]).
//
// # Callbacks and concurrency
//
// [Options.OnUpdate], [Options.OnUnknown] and [Options.OnProtocolError] run
// on the goroutine that reads the connection: they must not block, and
// must not wait on a call to the same client. Request handlers
// (permission, file, terminal) each run on their own goroutine. A panic in
// any callback is recovered: a request gets a JSON-RPC internal error, and
// the panic is reported as a *[CallbackPanicError]; the connection stays
// open. [Client.Close] and [Process.Shutdown] cancel handler contexts and
// wait for the handlers to return.
//
// # Stopping a turn
//
// For a clean stop call [Client.Cancel] and keep waiting on
// [Client.Prompt]: the agent answers with stop reason "cancelled". If the
// context passed to Prompt ends first, Prompt sends session/cancel and
// returns at once; the agent's cancelled answer arrives later and is
// counted in [Stats].LateResponses.
//
// # Steering a turn
//
// The specification defines nothing for a session/prompt sent during a
// turn. For an agent that documents such a prompt as steering the running
// turn, [Client.Steer] sends one and reports one of three outcomes by wire
// order: answered before the turn (delivered), never written
// ([ErrNotSent]), or written and not answered before the turn's own answer
// ([ErrUnanswered]). A prompt that was written may reach an agent whose turn
// has just ended, which may then run it as a turn of its own, so an
// unanswered steering prompt must not be sent again automatically. Once the
// turn's answer has been read no steering prompt is written for it. A
// session/cancel sent afterwards ([Client.TakeUnansweredSteers]) is best
// effort: the agent may already have run the prompt, or may not read the
// cancel.
//
// # Faults and logging
//
// A session/update of a known kind with a body that does not match the
// schema is not delivered; the client reports it to OnProtocolError as an
// *[UpdateDecodeError] carrying the raw update. *[FrameError] and
// *[RPCError] strings carry agent text, which during sign-in can include a
// URL or a code: callers must not log them at default levels.
package acp
