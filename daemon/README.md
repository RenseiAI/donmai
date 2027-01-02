# `daemon/` — long-running agent-fleet daemon

> **Status:** Wave 6 / Phase F.2.8. Public package; the
> `donmai host …` CLI surface is in `afcli/host.go` (`donmai daemon …` is a hidden
> deprecated alias, removed in v0.58.0).
> **Architecture:** `donmai-architecture/004-sandbox-capability-matrix.md`
> §Local daemon mode + `011-local-daemon-fleet.md`.

The daemon is a single-machine, multi-project supervisor that:

1. Registers itself with the platform (`/api/workers/register`) and
   exchanges a one-time `rsp_live_*` token for a scoped runtime JWT.
2. Sends a periodic heartbeat (`/api/workers/<id>/heartbeat`) and polls
   for queued work (`/api/workers/<id>/poll`).
3. Accepts inbound `SessionSpec` payloads and spawns a worker child
   process per accepted session.
4. Exposes a localhost-only HTTP control API on `127.0.0.1:7734` for
   the `af` CLI and for the spawned worker children themselves.
5. Optionally self-updates by drain → fetch → verify → swap → restart.

## Code-survival scans

Each daemon process shares `capacity.maxConcurrentScans` across all poll
services. The default and minimum are 1. Waiting services take turns.
Edit `maxConcurrentScans: 1` under `capacity` in `daemon.yaml` to change the limit.
Changes apply without a restart. Lowering the limit lets running scans finish
before admitting more. `host status --json` reports `maxConcurrentScans`,
`runningScans` and `waitingScans`.

Each claim expires locally 50 minutes
after receipt, including queue time. Set `DONMAI_CODE_SURVIVAL_RUN_TIMEOUT`
in the daemon environment to limit execution after a scan gets the slot.
The standalone worker (`donmai worker start`) reads the same variable. A scan
that runs out of time sends no result, and the log names the variable.
The default of `15m` leaves room for three serial scans. A longer timeout
can leave queued claims without time to start. Invalid durations, values
above `50m` and nonpositive values trigger a warning and use the default.

On a host with a newer Go, a scan may fetch the Go version used to build
this program once through the machine’s own Go proxy settings. Go keeps
that version in its module cache. The download counts against the time of
the scan, `DONMAI_CODE_SURVIVAL_RUN_TIMEOUT`. To prevent this download, run
`go env -w GOTOOLCHAIN=local`. This setting applies to every use of Go
by that user.

## Spawn flow (F.2.8)

```
        ┌────────────────────┐
        │ platform.poll()    │  GET /api/workers/<id>/poll
        └──────────┬─────────┘
                   │ work[] item
                   ▼
        ┌────────────────────┐
        │ Daemon.AcceptWork  │
        │   WithDetail()     │
        └──────────┬─────────┘
                   │ stores SessionDetail
                   ▼
        ┌────────────────────┐
        │ WorkerSpawner.spawn│  exec.CommandContext(<af>, "agent", "run")
        │                    │  env: DONMAI_SESSION_ID=<id>,
        │                    │       DONMAI_REPOSITORY=<repo>, …
        └──────────┬─────────┘
                   │
                   ▼
        ┌────────────────────┐
        │ donmai agent run   │  GET 127.0.0.1:7734/api/daemon/sessions/<id>
        │   (afcli/agent_run)│  → SessionDetail with QueuedWork shape +
        │                    │     AuthToken + PlatformURL + WorkerID
        └──────────┬─────────┘
                   │ runner.Run(ctx, qw)
                   ▼
        ┌────────────────────┐
        │ runner orchestrator│  worktree → spawn provider → events →
        │                    │  tail recovery → result.Post
        └────────────────────┘
```

The `af` binary registered by `host install` doubles as both the
daemon supervisor (`donmai host run`) and the per-session worker
(`donmai agent run`) — the same binary, different subcommands. The
WorkerCommand defaults to `[<self-exe>, "agent", "run"]` resolved via
`os.Executable()`; operators rarely override this.

### `SessionDetail` lifecycle

- **Set**: `Daemon.AcceptWorkWithDetail` records the detail in an
  in-memory map keyed by session id when the poll loop dispatches a
  work item.
- **Read**: `GET /api/daemon/sessions/<id>` (handled by
  `daemon/server.go::handleSessionDetail`) returns the JSON payload
  to the spawned `donmai agent run` worker.
- **Delete**: the spawner emits `SessionEventEnded` when the worker
  child process exits; the daemon's listener removes the entry from
  the store so stale auth tokens do not linger in memory.

### Running host setup again

For individual settings, Enter keeps the file as written, including zero
sessions and token references. Type a value to set it explicitly. If the
file has no token, setup saves the one in `DONMAI_DAEMON_TOKEN`, because a
service started later does not have that variable. Adding a
repository again enables its original project without duplicating the entry.
Setup never takes a project away. When only listed projects may run, it shows
the list before it saves, including repositories of an earlier local queue. To
take one away, remove it from `enabledProjectIds` and `projects`.

For a local queue, setup shows the current profile, repositories and labels
and asks **Set up local work again?** The default is **no** for a complete
setup and **yes** if a profile or repository is missing. No keeps the entire
block unchanged. Yes runs the first-time questions and asks before replacing
the profile and all repositories, labels and base branches. Setup keeps an
authored execution policy and stops if it is invalid.

Setup preserves comments and unknown settings on retained entries. It asks
before removing a remote token or local runtime. With no changes or no
terminal, an existing file stays untouched.

### Project admission and repository resolution

Project admission is independent of repository resources:

```yaml
projectAdmissionVersion: 2
enabledProjectIds: [project-alpha]
repositories:
  - id: repo-alpha
    projectId: project-alpha
    source: https://example.invalid/acme/alpha.git
    primary: true
```

`enabledProjectIds` is authoritative in v2, including when empty.
`SessionSpec.projectId` is checked before repository selection. When work names
a repository, the daemon verifies that resource belongs to the same project;
it never chooses the first configured repository implicitly.

#### Admission mode — the machine owner's standing consent

`projectAdmissionMode` decides how `enabledProjectIds` is read:

```yaml
projectAdmissionVersion: 2
projectAdmissionMode: all-routed
```

| Mode | Meaning |
| --- | --- |
| `enumerated` (default) | Admit exactly the projects in `enabledProjectIds`. The owner consents once **per project**. |
| `all-routed` | Admit any project the orchestrator dispatches here. The owner consents **once**, to the routing itself. |

Absent, blank, and misspelled all read as `enumerated`, so admission only ever
widens on a correctly spelled opt-in; an unrecognized value additionally fails
config validation rather than being silently narrowed in place. Set it with
`donmai host project mode all-routed`, or answer the setup wizard's project-admission
question.

`all-routed` does not weaken the trust boundary. The daemon's registration token
is org-scoped, so the only work that can reach `AcceptWork` is work the
operator's own control plane routed to a pool this machine belongs to. What the
mode removes is the *second* enumeration of an intent the operator already
declared upstream when they routed the project here — not the consent itself.

The mode is hot-reloaded by the yaml watcher (`SetProjectAdmissionMode`), so a
change applies to the running daemon without a restart.

For one compatibility window, a config without `projectAdmissionVersion`
migrates legacy `projects[].{id,repository}` tuples into the enabled set and
normalized repository resources. V2 writes retain a legacy projection only for
enabled, repository-bearing projects.

#### Reporting admission upstream

Registration (`POST /api/workers/register`) carries `projectAdmissionVersion`,
`projectIds`, `daemonProjects`, and `projectAdmissionMode`.

The heartbeat carries the same admission state under one change-detector hash:
`allowlistHash` every beat, and `allowlist` + `enabledProjectIds` +
`projectAdmissionMode` only on the beats where that hash moves.

Reporting the enabled set and mode on the heartbeat — not registration alone —
is what lets an admission edit reach the orchestrator on the next beat. The
earlier contract hashed only the repository projection, so enabling a project
that had no repository resource produced an identical hash and an identical
payload; the orchestrator kept its stale copy until the daemon re-registered,
which only happens at process start. That is the "enable the project, then
restart the daemon" step, and it no longer exists.

`SessionDetail.repository` is resolved from normalized repository resources by
`PollItemToSessionDetail` (in `poll.go`). The runner uses this URL for `git clone`.

`SessionDetail.pullRequest` is the optional record for a session dispatched
against an existing pull request rather than a bare branch:
`{owner, repo, number, url, headSha, headRef, baseSha, baseRef, title, state,
localRef}`, forwarded opaquely. The runner's workarea provisioning checks
`owner`/`repo` against the cloned repository before issuing any git command,
then fetches `refs/pull/<number>/head` into `localRef` over the clone's own
remote and refuses the session — naming both commits — unless the fetched tip
is `headSha`. `PollItemToSessionDetail` rebuilds the detail field by field
rather than forwarding the poll item verbatim, so a new optional field reaches
the runner only once it is mirrored into that literal too.

The platform's QueuedWork wire shape historically carries a
`projectName` slug (e.g. `"smoke-alpha"`) with no separate repository
URL — slugs are not clonable. When the poll item arrives the daemon
runs the same matcher as `WorkerSpawner.findProjectLocked`
by `id`, by `repository`, or by URL-suffix. The matching
resource's `source` field is substituted into
`SessionDetail.repository`, and the canonical `id` is mirrored back
into `SessionDetail.projectName` so downstream code that reads
`DONMAI_PROJECT_ID` sees a stable value.

If no repository resource matches, the daemon falls back to whatever the
platform sent (preserving prior behaviour) and emits a Warn log
`no allowlist match for projectName, falling back to as-given repo
string` so the misconfiguration is visible. Downstream
`WorkerSpawner.AcceptWork` will then reject an unconfigured repository or
project/repository mismatch, but the explicit
log makes the resolution-time failure observable separately from
the spawn-time rejection.

### Per-session scratch directory (`TMPDIR`)

Every session the daemon launches runs with its own temp directory:
`TMPDIR`, `TMP` and `TEMP` point at it for the worker and every process
the worker starts. Everything a seat's tools leave in their temp
directory lands there and is deleted with the session, including Node's
`node-compile-cache` and tsx's `tsx-<uid>` cache, which both derive their
location from `os.tmpdir()`. Without this, the leftovers accumulate in the
host's shared per-user temp, which on macOS is `/var/folders/*/*/T`. macOS
empties that directory at boot, before any user process may start, and
with millions of files that cleanup delays login by minutes.

**Where the directory comes from.** The spawner decides once per launch,
reading the environment the worker will actually be started with. That
is the environment after the embedder's `OnPreSpawn` hook has run, which
is where an embedding product delivers its per-session values.

| Case | Directory | Notes |
|---|---|---|
| Declared | The value of `DONMAI_SESSION_TMPDIR` | It can come from the work item's env or `OnPreSpawn`. The hook runs last, so its value wins. A declared value always wins over the derived default. |
| Not declared, `sessionScratch.derive` on (the default) | `/tmp/<prefix><12 random hex digits>`, for example `/tmp/donmai-9f86d081884c` | `<prefix>` is `donmai-`, or the prefix an embedder pins in `SpawnerOptions.SessionTmpDerivedPrefix`. The worker is told the path through `DONMAI_SESSION_TMPDIR`, so a session always sees which directory it was given. |
| Not declared, `sessionScratch.derive` off | None | The worker inherits the daemon's own `TMPDIR`, `TMP` and `TEMP`, exactly as before derivation existed. This also covers a spawner built without the daemon and an empty prefix. |

**The setting.** Derivation is the daemon setting `sessionScratch.derive`
in `daemon.yaml`:

```yaml
sessionScratch:
  derive: false   # absent or true: derive; false: leave undeclared sessions on the daemon's TMPDIR
```

Set it with `donmai host set sessionScratch.derive 0` (or `1`). The
command writes the value explicitly and leaves every other key in the
file alone. Like `repoKeeper.*`, the setting is read once at daemon start,
so it takes effect after a restart with drained work. Off wins over an
embedder-pinned prefix. At every start the daemon logs the effective
value as `daemon: per-session scratch directories setting=sessionScratch.derive derive=<bool> prefix=<prefix>`.

The derived name is random, not taken from the session id. That way
nothing can create the path before the launch does, and two daemons
running the same session id never share a directory. To find which
session owns a directory, read its `.owner.json` marker, the record
described below, or the `session scratch directory bound` log line, which
names the session, the directory and its source (`declared` or
`derived`).

If the daemon was itself started inside another session, it inherits
that session's `DONMAI_SESSION_TMPDIR`. That copy never counts as a
declaration, on any layer: the daemon drops it from its own inherited
environment and from `SpawnerOptions.BaseEnv`, because it names the other
session's directory, not one of its own sessions'. (A standalone embedder
seeds `BaseEnv` from a snapshot of its process environment, and `BaseEnv`
is one map for every session, so it can never declare a per-session
directory anyway.)

**Known limitation.** Derived directories always live directly under
`/tmp`; the root is not configurable. A declared value is held to the same
rule.

**Rules a directory must meet.** A declared value must be:

- an absolute path that `filepath.Clean` leaves unchanged;
- a direct child of `/tmp` (`/private/tmp` is accepted);
- named only with characters from `[A-Za-z0-9._-]`;
- no longer than **63 bytes**. A unix socket path may be at most 104
  bytes on macOS, counting the terminating NUL, and tools create sockets
  under `TMPDIR` (tsx puts its IPC pipe at `TMPDIR/tsx-<uid>/<pid>.pipe`).
  The 63-byte limit leaves 40 bytes for the socket's own name.

If a path already exists, the daemon reuses it only when it is a real
directory (not a symlink), owned by the daemon's uid, with mode `0700`.
A value that breaks any of these rules refuses the launch with an error
that names the rule. The daemon never falls back to the shared temp. If
the work item itself declares a bad value, the launch is refused before
`OnPreSpawn` runs. If the bad value came from the hook, the launch is
refused after it, and `OnSpawnAborted` releases what the hook acquired.

**Lifecycle.** The daemon creates the directory with mode `0700` before
the worker starts, writes an ownership marker into it, and records it in
`<state home>/session-tmp-record/session-tmpdirs.json`. The directory is
removed when the session completes, fails or is stopped, and on the
reaper's terminal path. For a session owned by a session shim, it is
removed when the shim exits. After a crash, the daemon runs recovery in
the background at startup and hourly. It copies conversations before removing
scratch. A continued turn can add another directory for the same session.
Recovery retries previous directories until their recording processes and
sessions have ended and the open conversation of the session has been saved.
If the session starts again first, recovery keeps the earlier open record
for a separate copy unless both runs share the same conversation and state
path. In that case the new copy includes the earlier files. A process ID,
an end marker and a retention setting count only for the run they were
recorded for. Without proof of its own end a run stays open and keeps its
login files. A run that never reported a conversation cannot be recovered.
Without a recorded process ID an earlier run can leave its directory in
place indefinitely. Two daemons sharing one state home cannot coordinate
recovery. The sweep only removes recorded paths that still pass the checks
above. It never matches by name prefix.

### Tool output bound (`maxToolOutputBytes`)

Each worker's runner bounds one tool result before it retains or forwards
it: the session audit log (`.agent/events.jsonl`), the activity stream and
the pull request scan. A result larger than the bound is cut in the middle
around a marker that names the truncation (`[tool output truncated: N-byte
output exceeds the L-byte limit; showing head and tail]`), keeping the head
and the tail, and the seat keeps going. Oversize output never fails a turn
on its own; the session records a post-session warning, and a turn that
still dies afterwards names the oversize in its terminal reason.

The bound applies to the runner's copy only. The harness builds each tool
result from its own tool loop and has already handed the full output to
the model, so this setting does not shrink what the model sees.

| Setting | Default | Notes |
|---|---|---|
| `maxToolOutputBytes` in `daemon.yaml` | `262144` (256 KiB, `runner.DefaultMaxToolOutputBytes`) | Absent, zero or negative keeps the default. A positive value states `DONMAI_MAX_TOOL_OUTPUT_BYTES` in every spawned worker's environment; an embedder-composed `SpawnerOptions.BaseEnv` value keeps priority. Read at daemon start. |
| `donmai agent run --max-tool-output-bytes` | the value of `DONMAI_MAX_TOOL_OUTPUT_BYTES`, else `262144` | A value that is not a positive integer falls back to the default. Embedders set `runner.Options.MaxToolOutputBytes` directly. |

```yaml
maxToolOutputBytes: 524288   # absent: 262144 (256 KiB)
```

`DONMAI_MAX_TOOL_OUTPUT_BYTES` is host-owned: a work item's environment
cannot set it, so a session cannot lift the bound for itself.

### Antigravity login observation (`harness.antigravity`)

The daemon reports the host's Antigravity sign-in as a `subscription-login`
observation (harness `antigravity`, provider `google-antigravity`). It learns
it only from the adapter's documented usage read, `agy -p "/usage"
--output-format json`, run in a daemon-owned temporary directory: the daemon
opens none of the program's files, makes no network call of its own and
never runs the program any other way. Finding the program (the configured
path, else `agy` on `PATH` when the daemon started) never runs it.

What may start a read:

- an observations scan: the local rescan (`POST /api/daemon/observations/scan`)
  or a control plane's `observations.scan` host mutation. The scan waits for
  the read at most its per-kind time limit (25 s) on the read's own slot, so
  a hung program holds the scan until then; when the read has not ended by
  that limit, the scan reports the item `unknown` with `scan_timeout`. A
  read the scan itself started runs under that limit: a program that does
  not answer is killed there. A scan that finds a read already running (one
  a session start or the periodic read started) joins it and gives up at
  its own limit, but that read is not killed then: it runs on to the
  adapter's own usage time limit (`antigravity.DefaultUsageTimeout`, 60 s),
  and what it records reaches later reports;
- an Antigravity session starting (in the background);
- the periodic read, only while an interval is in force (see "Periodic
  read interval" below). It first asks one interval after the daemon
  starts, or later if another trigger started the program in between (see
  the settings table below).

Nothing reads at daemon start, on a heartbeat, or when another harness's
session starts. Whatever the trigger:

- **one read at a time.** A trigger that finds a read running joins it.
- **at most one read per five minutes** (the host observation contract lets
  subscription usage refresh at most every five minutes). A trigger inside
  that window starts nothing, and the item keeps the last reading. Only the
  local rescan may read sooner, and only while no refusal is in force. The
  daemon records each program start (`<state home>/antigravity/last-start.json`,
  for example `{"version":1,"startedAt":"2026-12-03T10:00:00.123456789Z"}`),
  so the window holds across restarts; a file it cannot read counts as a
  start when the daemon loads it, and a recorded start later than that
  load (the clock was ahead) counts as the load time.
- **a refused account is never read again without being asked.** When the
  program reports the account suspended, verification required or
  subscription required, the daemon records the refusal
  (`<state home>/antigravity/login-refused.json`, for example
  `{"version":1,"condition":"suspended","refusedAt":"2026-12-03T10:00:00Z"}`)
  and no trigger runs the program, across restarts too, a plain local
  rescan included: the item keeps reporting the refusal and the rescan's
  mark carries `"refused": true`. Only a local rescan whose body sets
  `"retryRefused": true` runs it, at most once per five minutes while the
  refusal holds, and it clears the refusal only when its read returns a
  verdict (signed in, or sign-in required); a read that hangs, crashes or
  answers nothing readable leaves the refusal in force and recorded. A
  control plane's `observations.scan` can never ask for a retry: the field
  is not part of the mutation and is ignored there. A refusal file the
  daemon cannot read holds a refusal of unknown condition.

  **Clearing a refusal:** fix the account with the provider, then run
  `donmai host observations --rescan --retry-refused` (the CLI refuses
  `--retry-refused` without `--rescan`). The local API body is
  `{"kinds": ["subscription-login"], "retryRefused": true}`; both fields
  are optional, and `retryRefused` defaults to false. The CLI marks the
  login `REFUSED`. Without the flag it says the program was not run again;
  with it, a refusal still in force is reported as still refused; and when
  `daemon.yaml` disables the item it says so instead, since no scan runs
  the program then.
- **a disabled item is never read.** See below.
- every read ends with the daemon: stopping the daemon kills the program's
  process group and removes its usage directory, and no read starts after
  the stop. A read a scan started is bounded by the scan's per-kind limit;
  a read a session start or the periodic read started is bounded by the
  adapter's own usage time limit (`antigravity.DefaultUsageTimeout`, 60 s),
  even when a scan joins it.

**Stopping the daemon from running the program.** Disable the item, in
`daemon.yaml`:

```yaml
observations:
  items:
    - kind: subscription-login
      slot: default
      harness: antigravity
      disabled: true
```

While `daemon.yaml` disables the item no trigger runs the program, the
local rescan included; the item is still reported from what is already
known, with no new read.

Pushed policy is per tenant: one tenant's policy never stops another
tenant's read. Pushed policy stops reads only when the daemon holds at least
one registration (its own once registered, each one an embedder wires
through `ApplyObservationMutations`, and each one with a pushed or
persisted policy), every one of them has a policy (pushed, or persisted
from an earlier push), and none of those policies enables the item. A
registration that has never received a policy
does not stop reads, a persisted policy the daemon cannot read counts as
governed with nothing enabled, and a standalone daemon with no registration
reads.

**Periodic read interval.** A tenant can ask for a periodic read with
`usageReadIntervalSeconds` on its `observations.policy` item for this login
(kind `subscription-login`, slot `default`, harness `antigravity`), and the
host can state its own value in `daemon.yaml`. The sign-in is one account on
the host, so there is one interval for the host, never one per tenant:

- the **pushed interval** is the longest value among the registrations whose
  policy enables the item. A value on a disabled item, or on any other item,
  counts for nothing. The value must be written as a plain integer of
  seconds: `0` (no interval asked) or `300` up to `9223372036`. Anything
  else (below 300, negative, above the maximum, or not a plain integer, such
  as `300.0`, `3e2` or `"300"`) is never rounded: the daemon treats it as
  absent for that item, logs a warning, and applies the rest of the push.
  The value is part of the persisted policy, so after a restart the daemon
  computes the interval from it without waiting for a new push; the
  persisted policy is decoded again at every daemon start, so the warning
  for a refused value repeats at each start until a new push replaces it. A
  policy file written before the field existed loads as before.
- with a pushed interval, the host can slow the read or switch it off, never
  speed it up: host key absent, the pushed interval; host `0`, no periodic
  read; host `300` or more, the longer of the two.
- with no pushed interval and **every registration governed** (each one has
  a pushed or persisted policy), there is no periodic read. **A host value
  alone does not start one on such a host.** It did before this rule. For
  the operator: on a host where every registration is governed and none
  pushes an interval, `harness.antigravity.usageReadIntervalSeconds` does
  not start a periodic read, and the listing shows none.
- with no pushed interval and no registration at all, or at least one
  registration that has never received a policy, the host value alone
  decides, as on a standalone daemon: absent or `0`, no periodic read; `300`
  or more, that interval.

The floor stays 300 seconds whatever is sent, at most one program start per
five minutes across all triggers, a refused account stays unread, and a
disabled item is never read, whatever the interval. A disabled item (in
`daemon.yaml`, or by every registration's policy) has no periodic read, and
the listing shows none. A change of the interval never starts a read by
itself: it restarts the wait, so the next periodic read is one full new
interval after the daemon sees the change (the daemon looks at least once a
minute). Reads on demand and at session start are unchanged.

The local listing (`GET /api/daemon/observations`, the scan response, and
`donmai host observations`) reports the interval in force on the Antigravity
login's mark only: `usageReadIntervalSeconds` (`0`: no periodic read) and
`usageReadIntervalSource`: `policy` (a pushed value decided), `host` (the host
value decided, including an explicit `0` and a host value longer than the
pushed one), or empty (nobody asked for one). It never names a tenant or a
registration, and the daemon tells no control plane the interval in force.
`donmai host observations` says, for the login, "a periodic read runs every
N seconds, set by policy", "... set by this host's configuration", or that
the periodic read is switched off on this host; it says nothing when nobody
asked for one. Its `--json` output carries the two fields as the daemon
sends them.

| Setting | Default | Notes |
|---|---|---|
| `harness.antigravity.binaryPath` in `daemon.yaml` | absent: the program found as `agy` on `PATH` when the daemon started | Must be absolute. The daemon's usage read runs it, and the daemon states it as `DONMAI_ANTIGRAVITY_PROGRAM` in every spawned worker's environment, so a session's provider runs the same program; an embedder-composed `SpawnerOptions.BaseEnv` value keeps priority, and a work item cannot set it (host-owned). The adapter still refuses a program not named `agy` or `antigravity`. Read at daemon start. |
| `harness.antigravity.usageReadIntervalSeconds` in `daemon.yaml` | absent: no local opinion | The host's say in the periodic read interval (see "Periodic read interval" above). Absent: a pushed interval applies; on a standalone or never-governed host, no periodic read. `0`: no periodic read, whatever is pushed. `300` or more: slows a pushed interval to this one, and alone sets the interval on a standalone host or one with a registration that never received a policy; on a host where every registration is governed and none asks for an interval, it does not start a periodic read. At most `9223372036` (the longest duration the daemon holds); anything else is refused. A rewrite of `daemon.yaml` keeps an explicit `0`. The periodic read asks one interval after the latest of: the daemon's start, the moment the poller saw the interval in force change, its own last ask, and the last program start by any trigger. An ask counts even when it ran nothing (inside the five-minute window, under a refusal, or joining a read already running). With the item disabled no interval is in force, so the poller does not ask at all. Read at daemon start. |
| `Options.AntigravityStateDir` (embedders) | empty: the refusal and the last program start are kept in memory only | `donmai daemon run` sets `<state home>/antigravity`. |

```yaml
harness:
  antigravity:
    binaryPath: /usr/local/bin/agy   # absent: agy on PATH
    usageReadIntervalSeconds: 3600   # absent: no local opinion; 0: no periodic read
```

What the item reports, from the latest read the daemon recorded:

| The program | Item |
|---|---|
| answered with a usage report the adapter recognizes | readiness `ready`, that read's usage windows; billing `allowance` when at least one window is under 100 % used, else `unknown` (every window used up, or no windows) |
| answered with its sign-in-required error | readiness `unavailable`, reason `login_refused`, no windows |
| refused the account (suspended, verification required, subscription required) | readiness `unavailable`, reason `login_refused`, no windows, until a local rescan clears it |
| did not finish, crashed, or answered with anything else | readiness `unknown`, no windows |
| had not ended when a scan's time limit passed | in that scan's report: readiness `unknown`, reason `scan_timeout`, with the windows and billing of the latest recorded read (a read still running has recorded nothing yet, so a joined read leaves the earlier read's) |
| is not found | no item, as for any harness that is not installed; a full scan marks an earlier item gone |

The item is host-scoped (the program reports no stable account identity)
and carries no plan, path, address or credential. A usage bucket name the
encoder refuses as a window id drops that reading's windows, never the item.

## HTTP control API

Localhost-only (binds 127.0.0.1). Endpoints:

| Method + Path                          | Purpose |
|----------------------------------------|---------|
| `GET    /api/daemon/status`            | Daemon lifecycle state, desired enabled IDs, applied project IDs, sessions |
| `GET    /api/daemon/stats`             | Capacity envelope, worker stats, enabled/applied project IDs |
| `POST   /api/daemon/pause`             | Stop accepting new work |
| `POST   /api/daemon/resume`            | Resume accepting work |
| `POST   /api/daemon/stop`              | Graceful stop |
| `POST   /api/daemon/drain`             | Drain in-flight work |
| `POST   /api/daemon/restart/prepare`   | Enter draining and obtain the closed planned-restart permission response |
| `POST   /api/daemon/session-shim/acceptance/<action>` | Dormant bearer-authenticated installed-artifact fault control; absent unless explicitly configured |
| `POST   /api/daemon/update`            | Trigger manual update check |
| `POST   /api/daemon/capacity`          | Update a config key (e.g. `capacity.poolMaxDiskGb`) |
| `GET    /api/daemon/pool/stats`        | Workarea pool snapshot |
| `POST   /api/daemon/pool/evict`        | Evict pool members |
| `GET    /api/daemon/sessions`          | List active session handles (incl. selected-repository `worktreePath`, additive `workareaRoot`, project, and repository enrichment) |
| `POST   /api/daemon/sessions`          | Accept a session (test entrypoint) |
| `GET    /api/daemon/sessions/<id>`     | **F.2.8** — per-session detail for the spawned worker |
| `POST   /api/daemon/sessions/<id>/move-stop` | Prepare, publish a checkpoint for `moveId`, then stop. Optional `timeoutMs` bounds the entire move (positive integer milliseconds, default 180000). The daemon refuses an unknown work folder before Prepare and requires a shim advertising group exit proof. A known folder without a repository moves successfully. The reply lists all files left behind in `notCrossed`, including files written during exit. Optional `finalCaptureReserveMs` limits optional transcript work to leave time for the final checkpoint. It must be nonnegative and below `timeoutMs`. Zero or omission selects the smaller of 20000 and half the timeout in whole milliseconds. The result reports the selected reserve, including on incomplete moves. Explicit `stopBoundMs` and `ptyQuietIntervalMs` cannot exceed it. Optional `exitGraceMs` (nonnegative, default 5000) is the time all processes of the session have to exit after the first TERM of the move. Neither the end of the run nor a stop request shortens it. The result reports the grace that fitted into the timeout and the reserve. A forced kill sets `escalatedToSignal` and a warning that files may be half written. A terminal session sets both as soon as it needs TERM. An older shim keeps its own waits, and the warning says so. Expiry before Commit aborts the move. An unconfirmed stop retains the checkpoint for recovery. The repositories that count are those that the first capture finds. If one of them, or the work folder, was replaced or is gone at the final capture, or if a repository is new, the move is incomplete (500, no `terminalStatus`) and names it. See "Checkpoints that a move keeps" below. |
| `POST   /api/daemon/sessions/<id>/stop`| Per-session kill: terminate one session + free its slot (200 on stop, 404 if unknown). Siblings unaffected — the HOL-isolation cancel path. During a move, a stop before Commit ends the session and refuses the move. A later one waits for the end of the move |
| `POST   /api/daemon/sessions/<id>/conversation` | The session's runner reports its harness conversation (session credential); see "Native resume of an ended session" |
| `GET    /api/daemon/sessions/<id>/conversation` | The durable conversation record, readable after the session ends |
| `GET    /api/daemon/sessions/<id>/conversation/diagnose` | Non-mutating resume diagnostics reporting discovery, historical/current identity, liveness, retention, and workspace outcomes |
| `POST   /api/daemon/sessions/<id>/resume` | Preflight (dry run only): what a successor claimed now would get, native or briefed (lossy) |
| `GET    /api/daemon/heartbeat`         | Most-recent heartbeat payload |
| `GET    /api/daemon/doctor`            | Aggregated health snapshot |
| `GET    /healthz`                      | Liveness probe |

`POST /api/daemon/restart/prepare` accepts no caller body or fence id. It
returns `session-shim-restart-preflight-v1` with state `prepared` only after
every non-empty authority scope durably acknowledges one immutable correlation
snapshot, or `not_required` after the drained daemon proves the snapshot is
empty. Any malformed/unknown success body, `409`, timeout, or transport failure
is a refusal: the caller must not invoke the service manager. Partial retries
reuse the daemon-minted preparation id and exact per-scope bytes. An explicit
`POST /api/daemon/resume` durably abandons only this controller's local stop
authorization before reopening admission; it never consumes external holds.

The session-shim acceptance route is disabled by default and returns the same
404 as an absent route unless `DONMAI_SESSION_SHIM_ACCEPTANCE_TOKEN_FILE` names
an absolute, private regular file. Even when enabled, each fault mutation binds
to an exact lifecycle already adopted by this daemon. The route returns no
evidence: installed acceptance must independently re-observe daemon/doctor,
heartbeat, process, and viewer-wire effects. The standalone target-owned
mutator and its closed command protocol live in
`cmd/session-shim-acceptance-mutator/`.

`POST /api/daemon/drain` closes admission and waits for directly-owned
sessions to finish on their own. Its optional body is
`{"mode": "all" | "direct_owned", "timeoutSeconds": N}`. Omitting `mode` or
passing `"all"` closes all new admission. Passing `mode: "direct_owned"`
rejects `timeoutSeconds > 0` with 400, never terminates sessions, reports
`drainMode: "direct_owned"` in `GET /api/daemon/status`, keeps admitting
shim-selected launches while refusing direct-path launches with a retryable
admission error, keeps the poll claim gate closed unless shim ownership is
live for both headless and interactive work (avoiding claim-then-NACK churn),
and returns 200 once direct-owned sessions and direct-path spawn reservations
are empty (ignoring shim-owned sessions). In `"all"` mode,
`N > 0` is an explicit terminate-after deadline: once it elapses, the sessions
still running are asked to stop (SIGTERM, then SIGKILL after the cooperative
window). A zero or missing `timeoutSeconds` has no deadline: the drain waits
for as long as the sessions run and never terminates anything. The wait is
bound to the request only for the response. A client that disconnects ends its
own wait, the daemon stays draining, and no session is terminated. While a
drain waits, the lifecycle accepts these transitions:

| From | Request | To | Effect on the waiting drain |
|------|---------|----|-----------------------------|
| running, paused, draining | `drain` | draining | a newer drain replaces an older wait and its deadline |
| draining (drain waiting) | `pause` | paused | wait cancelled; pending termination withdrawn |
| draining | `resume` | running | wait cancelled; pending termination withdrawn |
| draining | `stop` | stopped | wait ends; stop owns termination and the drain deadline never fires |
| draining | `restart/prepare`, `update` | draining | wait ends; that operation owns draining and the drain deadline never fires |

`POST /api/daemon/update` crosses the same preflight synchronously before it
reports that an update was initiated. If preflight refuses with
`direct_owned_sessions`, both `POST /api/daemon/restart/prepare` and
`POST /api/daemon/update` restore the prior admission state and report
`directOwnedSessions` plus up to 50 sorted `blockingSessions` entries
(`{sessionId, mode, directOwnershipReason}`). Scheduled auto-updates deferred
by direct-owned sessions hold `direct_owned` drain, report `since` and
`blockingSessions` on `autoUpdateDeferral`, retry when the residual set empties
or on the next tick, and yield immediately to operator `pause`/`resume` or
release withdrawal. Once an operator cancels a deferred update via `pause` or
`resume`, that deferred release version stays suppressed on subsequent
scheduled ticks so the scheduler does not undo the operator's action; scheduled
updates re-arm automatically when a newer release appears in the manifest (or
after the release is withdrawn), or the operator can apply the release directly
via `POST /api/daemon/update`. Update success, failure, or absence after
preflight leaves the daemon draining until that explicit resume path runs.

`GET /api/daemon/sessions` reports `ownership` (`"shim"` or `"direct"`) on
every active session handle and, for direct-owned sessions, the closed
`directOwnershipReason` recorded at launch (`ownership_disabled`,
`composition_pending`, `mode_not_eligible`, `kill_scope_unavailable`, or
`legacy_launcher_declined`).

Both `GET /api/daemon/status` and `GET /api/daemon/doctor` carry the same
additive `sessionShim` diagnostic: configured ownership mode, adoption
completion/time, occupied slots, every adopted shim/process/controller
correlation sourced from its authenticated live Hello, durable forwarded
sequence, and every quarantined capacity charge. The projection is deliberately
secret-free: no paths, output bytes, prompts, host/controller ids, tokens,
credentials, or opaque composing receipts are exposed.

Both also carry an additive `processPriority` object (omitted by a daemon that
predates it, and on an OS that cannot observe it): `mode` is what the running
process observably has (`default`, `interactive` or `background`; `unknown`
when the observation failed; on Linux `default` and `interactive` are the same
priority, so the configured one of the two is reported), `configuredMode` is the mode saved by the last explicit
`host install --process-priority`, and `warning` says so when the two disagree,
for example after a reinstall that has not restarted the daemon, or when the
daemon was started from a terminal, which does not use the saved mode. The
observation is taken once at start, off the request path, and cached.

Both also carry an additive `seatBudget` object (omitted by a daemon that
predates it): `mode` is the posture each seat runs under (`enforced` |
`best-effort` | `none`) with the values (`cpus`, `memoryMb`) and a short
human `detail` line. On Linux an enforced seat is confined in a transient
systemd scope (CPU quota, CPU weight, memory max, seat-survives-OOM
policy), on the user bus (`--user`) for per-user installs and the system
bus for system installs; the quota is the binding CPU limit (no core
pinning: identical pin ranges across seats shared 2 cores of 6 budgeted,
and user services never get the cpuset controller delegated). The scope
needs systemd 252 or newer (249 rejects it and delegates no CPU controller
to user managers) plus permission for the daemon user to create a transient
scope: a reachable user manager (enable lingering for the daemon user so it
answers without an active session), or system-scope rights where the manager
permits it. The launch gate verifies creation permission up front — a host
whose manager refuses the scope on every reachable bus reports no backend,
so the launch is refused with the missing backend named instead of dying
past the gate. A scope that still fails at launch surfaces the manager's own
message (for example "Interactive authentication required") on the accept
error through the launch's preserved child log. Without a usable systemd there is
no enforcement backend, so the seat runs unconfined and reports `none`
with the backend named as the reason. On macOS the seat carries
worker-cap environment (`GOMAXPROCS`, `MAKEFLAGS`,
`CMAKE_BUILD_PARALLEL_LEVEL`, `NINJAFLAGS`, `CARGO_BUILD_JOBS`) composed
with the
installed process-priority mode. Configured per host under
`capacity.seatBudget: { cpus, memoryMb, ioWeight, mode }` in `daemon.yaml`
(`mode` is `auto` by default: enforced on Linux, best-effort elsewhere).
Omitting the block disables budgeting and leaves every seat exactly as
before; in particular a single-seat host derives no limits. Each session
handle on `GET /api/daemon/sessions` and each session result carries the
same block for the seat it ran under.

For an externally composed session-shim, the outbound
`POST /api/workers/<id>/heartbeat` carries a separate authority-bound
`sessionShim` projection. Alongside the stable host, controller, adoption
revision, and quarantine set, it includes the five live proof-v2 readiness
facts: durable carrier acknowledgement, proof-v1 writer closure, encrypted
original-credential retention, the remaining-validity consume gate, and
adopted-candidate recovery. All five values are sampled from the configured
readiness resolver on every beat and must be true. Declaring the
`durable_carrier_proof_v2` capability is not readiness evidence. Missing,
malformed, changed, or non-exactly-echoed readiness fails the beat closed; older
JSON readers may ignore the additive keys.

### Checkpoints that a move keeps

`keptCheckpoints` in the reply, also in the body of a refused (400, 404, 409) or incomplete (500) move, lists references that the move leaves on the remote because they can be the only copy of some work. Each entry has `moveId`, `repoPath`, `remote`, `remoteUrl`, `ref`, `sha` and `reason`, and the text of the reply repeats them.

* After a move whose files changed while the session ended, the state from before that end stays under `refs/donmai/move-checkpoints/recovery-<random>`. List all of them for one repository with `git ls-remote <remoteUrl> 'refs/donmai/move-checkpoints/recovery-*'`.
* After an incomplete move (500) its checkpoint stays, under the same name or under `recovery-<random>`. A later state of some repositories can be there as well; the reply names both.
* After a refused move the checkpoint is deleted, unless a folder was replaced or is gone since. Then it stays under `refs/donmai/move-checkpoints/<moveId>`, and the next move needs another `moveId`.

Nothing removes these references automatically. Remove one with `git push --force-with-lease=<ref>:<sha> <remoteUrl> --delete <ref>`, which the text of the reply contains ready to copy. It removes only the named commit. Use `remoteUrl`, because a remote can have another address for pushes. Later move replies for the same session repeat them until the daemon restarts.

Known limits: what a session did before the first capture, such as replacing a repository, is its own state. Work that is written and deleted in the same folder between the two captures is in neither. Ignored nested checkouts are only listed in `notCrossed`. A folder above the work folder that is renamed away and back is not noticed, and neither is the main repository of a linked worktree if it lies outside the work folder. What a process outside the session writes below the top folder of a repository after the final capture has read it, a new checkout included, can be missed. If something creates or deletes files directly in the work folder, a repository folder, a folder between them or a Git directory while the final capture reads, the capture is repeated, up to four times; if that still happens in the last one, the move is incomplete. The clean-up of the runner itself can use one or two of these repetitions.

### Native resume of an ended session

A session's harness conversation can be continued by a new, linked
successor after the session has ended (ADR-2026-11-23, amendment
2026-12-17). The successor is a new session with its own id and worktree on
the predecessor's branch; it resumes the harness's own conversation rather
than a summary of it.

**Capture.** Right after the harness starts, the runner posts the
conversation's locator to `POST /api/daemon/sessions/<id>/conversation`
with the session's own runtime credential: harness (`codex` or `claude-code`),
`conversationId` (the codex thread id, or the Claude session id), the state
location (`stateKind` `codex-home` with the session's private `CODEX_HOME`,
or `claude-config` with the config directory the CLI reads), the per-session
credential files the host must delete, `cwd`, `branch`, the account or key
identity (`credential.kind` `host-login` or `api-key`, and a fingerprint:
a digest of the key, or of the login's ACCOUNT identity — never the login
folder's path and never a token), and the harness process (its pid and OS
start identity, pinned while it runs; an interactive PTY session reports
its child's pid this way). The account is read from the session's own
login link when its state location holds one (a private `CODEX_HOME`'s
`auth.json`), else from this host's login file: codex
`<CODEX_HOME or ~/.codex>/auth.json` (its account id and the user its id
token names), Claude `<CLAUDE_CONFIG_DIR or ~>/.claude.json`
(`oauthAccount`). Another account logged into the same folder is another
credential. Interactive Claude sessions now launch on an explicit
`--session-id`, carried on the handle and the init event, so they are
captured too. An interactive codex TUI creates its thread on its first
turn, so its capture waits for it: the thread the named app-server reported,
otherwise the newest top-level rollout under the session's `CODEX_HOME`
whose `session_meta` names the session's cwd and started after the session
did. The runner re-checks every 10 seconds and once more when the run ends.
A private per-session `CODEX_HOME` declares its login link and gateway
bearer; the operator's own codex home declares none.

**Retention.** When the session ends the daemon copies the conversation
files (the codex rollouts of that thread; the Claude transcript and its
sidechain directory) into `~/.donmai/conversations/<id>/state/`,
deletes the declared credential files (codex `auth.json` and the MCP gateway
fallback bearer; a Claude config directory declares none) — a record that
names no account yet first records the account from its own login link,
durably, before the file goes — and keeps the
copy for the configured retention:

```yaml
sessionConversation:
  retentionDays: 30   # default; 0 or absent = 30, negative keeps nothing past the next sweep
```

A polled work item's `harnessStateRetentionDays` sets the period for that
session (a resume directive's own `retentionDays` wins over it). The
configured period bounds how long the codex orphan sweep keeps a private
`CODEX_HOME` that holds session state; when that sweep deletes such a
home's login link it first records the login's account identity (kind and
fingerprint only) in the home's `donmai-account.json`, and keeps the link if
it cannot, so a later adoption still knows the account. An hourly sweep removes records past
retention, and closes as `failed` a record that never saw an end when this
host can prove the harness process is gone. Without that proof the record
stays open and a resume refuses.

**Resume is a claim.** A successor is an ordinary session whose claimed
work item or session spec carries a resume directive; the daemon applies
it as part of that one admission, so a successor is never launched twice
(once by a client, once by the control plane's queue):

```jsonc
"resume": {
  "predecessorSessionId": "<ended session>",
  "mode": "auto",                 // auto (default) | native | lossy
  "conversationId": "<thread>",   // optional: the conversation expected
  "retentionDays": 30,            // optional: this successor's own retention
  "prompt": "...",                // optional: first new user turn of a native resume
  "briefing": "...",              // optional: the carry-over a lossy continuation starts from
  "requireSameAccount": false,    // optional: refuse every mode, lossy included, on another account
  "adopt": { ... }                // optional: see "Sessions that ended before capture"
}
```

`briefing` is the initial prompt of a successor this host runs lossy: the
first user turn of an interactive session (or the user prompt of a headless
one) when the claim carries none — a briefing larger than the harness's
launch input is written to `<worktree>/.agent/resume-briefing.md` and the
first turn points to it, so its size never fails the spawn — whether `auto` degraded a failed
native precondition at the claim or the harness did not start the native
resume afterwards. A native resume never receives it. `requireSameAccount`
is set by a control plane where a provider's terms forbid carrying a
session to another account: the successor is then refused in every mode
(`credential_mismatch`, or `credential_unverified` when either account is
unknown or the predecessor has no record) unless this host's current
account is the one the predecessor recorded. The preflight accepts
`requireSameAccount` too.

The successor's credential identity is computed from the claim's own env
(an API key there) or the account of this host's current login for the
harness; one that cannot be identified is `credential_unverified`. Native
needs: the predecessor ended (or proven dead: its pinned harness process is
gone or its pid now names another process, or the session shim's tombstone
proves it reaped the harness — how an interactive session a daemon restart
killed is resumed), a retained readable copy
within retention holding the expected conversation, a supported harness
(codex and Claude, headless and interactive), the same harness on the
successor, the same account or key, and no other successor having resumed
it already. Reason codes: `state_missing`, `state_expired`,
`unsupported_harness`, `harness_mismatch`, `credential_mismatch`,
`credential_unverified`, `predecessor_running`,
`predecessor_liveness_unproven`, `predecessor_already_resumed`, and
`harness_resume_unconfirmed` (below). `native` refuses the claim on any of
them: the session never starts, and a polled claim is reported terminal
(`failureMode: native-resume-refused`, reason codes in `error`) instead of
being NACKed, since the state lives on this host only. `auto` starts the
session fresh (lossy) and records the reasons; a running or unproven
predecessor refuses in every mode.

A predecessor resumes at most once: a native admission claims it for the
successor (an idempotency key on the predecessor id; a re-delivered claim
of the same successor is accepted, a failed admission releases its own
claim). For a native launch the daemon copies (never moves) the retained
conversation into the successor's staging directory and sets
`detail.nativeResume`; the successor's adapter copies it into its own fresh
home and resumes the conversation by id, with the directive's `prompt` as
the first new user turn (it is delivered only that way; without one the
session's ordinary prompt stands). A work item's `targetWorkerHostId` pins
the claim to one host: a host that knows its worker host id and is not the
target NACKs it. Every status post the session makes (the running posts
and the terminal one) carries `resumeOutcome: {mode, reasons[{code,
message}], conversationId?}`, so a control plane that dropped an early
report still learns it; a harness that does not confirm the resume turns
it into `lossy` with `harness_resume_unconfirmed`. The outcome (`requestedMode`, `mode`, `reasons`,
`conversationId`, `predecessorSessionId`) is on the session's detail
(`GET /api/daemon/sessions/<id>`, field `resume`) and on its conversation
view (`resume`; the predecessor's view names `resumedBy`). The runner checks
the credential identity again before starting the harness: a mismatch, or a
harness that cannot load the conversation, fails a `native` successor and
starts an `auto` one fresh. The successor's own capture records
`resumedFrom` only when the harness reports the requested conversation; an
`auto` resume the harness did not start, or that came up on another
conversation, records `resumeReasons` with `harness_resume_unconfirmed`
instead.

**Preflight.** `POST /api/daemon/sessions/<predecessor>/resume` (control
credential) answers what a successor claimed now would get and changes
nothing; it requires `dryRun: true` (anything else is a 400):

```jsonc
{
  "mode": "auto",
  "dryRun": true,
  "harness": "codex",                  // optional: the predecessor's
  "conversationId": "<thread>",        // optional
  "credential": {"kind": "api-key", "fingerprint": "..."},  // optional: this host's own
  "adopt": { ... }                     // optional
}
```

The response carries `predecessorSessionId`, `requestedMode`, `mode`,
`refused`, `reasons`, `harness`, `conversationId`, `branch`, `dryRun`,
`credentialSource` (`request` or `host`), `resumedBy`, and the predecessor's
liveness as this host can prove it: `predecessor` (`running`, `ended` or
`unknown`) with `predecessorEvidence`. Only positive evidence is `ended`:
`recorded_end` (this host observed the session end), `process_gone` (no
process has the recorded harness pid), `pid_reused` (the pid now names
another process) or `shim_reaped` (the session shim's tombstone proves it
reaped the harness). `running_here` is `running`. A session this host never
saw or holds no record of (`no_record`), an unended record without proof
(`no_proof`) and a record adopted from surviving state (`adopted_state`) are
`unknown`; a caller must treat them as unproven whatever `mode` and the
status say (a lossy answer for an unknown predecessor is not proof that it
ended). Status: 200, 409 for a native refusal, 400 malformed.

An interactive codex successor stages the rollout into its own private
`CODEX_HOME` (never the predecessor's `auth.json`; it gets this host's
login fresh) and runs `codex resume <thread-id>` in its new worktree.

**Login and saved state.** Conversation details and resume previews report
`loginStatus` as `match`, `different`, or `unknown` when either login cannot
be verified. The daemon never substitutes its current login for a missing
session login. `savedStateAvailable` means the retained state is readable
and unexpired. A launch receipt alone cannot provide saved state.

When a later run of a session leaves no files of the same conversation, the
copy of the earlier run stays, until the earlier of both deadlines and only if
both runs used the same known login and organization. It lacks the turns of the later run, and
the daemon logs a warning.

If a native successor fails before capture, `inheritedFrom` names the
predecessor that supplies the conversation. Set
`sessionConversation.maxInheritanceDepth` to limit the number of failed
launches followed (1–128, default 16 when omitted or zero). Exceeding
the limit returns `inheritance_depth_exhausted`.

**Sessions that ended before capture.** With no record for the
predecessor, the daemon adopts surviving codex state: the directive's (or
preflight's) `adopt: {codexHome, conversationId?, cwd?, branch?}`, or else the resume key the session shim recorded for an
interactive codex session (its live record or its tombstone). Adoption
needs `codexHome` to be an absolute, present, readable directory under the
user's home or temp directory, holding a readable rollout of the thread; otherwise the resume reports
`state_missing`. An adoption at claim captures and ends the session like
any other (retaining the rollout, deleting a private home's login link). The
credential identity is the account read from a private home's login link
(only its account identity, before anything deletes it). The operator's own
codex home holds the host's current login rather than the account the
session ran as, and a link that is gone or names no account proves
nothing: those are `credential_unverified`, which `native` refuses and
`auto` continues lossy.

## Auto-update signing

Auto-update is **opt-in and fail-closed**: the binary ships with no default
CDN (`autoUpdate` only runs when the operator configures a CDN base), and the
daemon refuses every binary swap unless signature verification passes against
an operator-pinned signer allowlist.

CDN layout per channel (`stable` | `beta` | `main`):

```
<cdnBase>/<channel>/latest.json                              # {version, sha256, releasedAt}
<cdnBase>/<channel>/<version>/donmai-daemon-<arch>-<os>      # binary
<cdnBase>/<channel>/<version>/donmai-daemon-<arch>-<os>.sigstore  # sigstore bundle JSON
```

The update flow is drain → fetch manifest → download binary + bundle →
SHA-256 integrity check against the manifest → sigstore bundle verification →
swap → restart. Verification (see `auto_update_verifier.go`) checks that:

1. the bundle's attested artifact digest matches the downloaded binary,
2. the signing certificate chains to the trust root — the embedded public
   Sigstore production root by default (shared with kit verification,
   `kit_trust.go`), or an operator-supplied root via
   `autoUpdate.trustRootPath` for private sigstore deployments,
3. the certificate identity matches one of the pinned
   `autoUpdate.signers` entries — `issuer` (exact) plus `san` (exact) or
   `sanRegex` (for CI identities whose SAN embeds the release ref).

If `autoUpdate.signers` is empty — the out-of-the-box state — every swap is
refused with `sig-rejected: no update signers configured`. There is
deliberately no identity-less mode: "any keyless signer the public trust
root validates" is not an acceptable policy for swapping the daemon binary.

Release pipelines produce the bundle with keyless signing, e.g.:

```bash
cosign sign-blob --yes --new-bundle-format \
  --bundle donmai-daemon-arm64-darwin.sigstore donmai-daemon-arm64-darwin
```

and operators pin the workflow identity in `daemon.yaml`:

```yaml
autoUpdate:
  channel: stable
  schedule: nightly
  drainTimeoutSeconds: 600
  scheduled: true
  cdnBase: https://updates.example.com
  signers:
    - sanRegex: ^https://github\.com/<org>/<repo>/\.github/workflows/release\.yml@refs/tags/v.+$
      issuer: https://token.actions.githubusercontent.com
```

`autoUpdate.cdnBase` names the update origin (the `<cdnBase>` above).
Empty is the default and disables every check: the scheduled loop never
starts, the manual endpoint's updater reports up-to-date without a
request, and nothing is ever dialed by default. A non-empty value must
be an `http(s)` URL with a host. Scheduled pull needs all four: `scheduled: true`,
a `nightly` or `on-release` schedule, a configured `cdnBase` (or link-time
default), and at least one `signers` entry (the operator's local consent
to swap, independent of any platform request). Configuring `cdnBase` alone
(as needed for consented push upgrades) never starts background pulls:
`scheduled` is off by default. A downstream build may set the default origin
at link time with `-ldflags "-X github.com/RenseiAI/donmai/daemon.UpdateCDNBase=<origin>"`;
an explicit `cdnBase` always wins.

### Managed update-trust transport (heartbeat adapter)

An embedder can opt one heartbeat into managed trust projections without
touching daemon enrollment, persistence, or verification. Enabling
`ManagedUpdateTrustEnabled` with a positive `ManagedUpdateTrustResponseBudgetBytes`
and an `OnManagedUpdateTrustObservation` callback sends
`managedUpdateTrust:{version:1,enabled:true}` on every beat; every completed
beat (including the auth-refresh retry) then delivers one observation:
`configured` with the exact policy bytes and digest, `unconfigured` (the
coordinator carries no opinion), or `refused`. Configured needs an
acknowledged 2xx from the configured orchestrator origin and a digest equal
to the lowercase SHA-256 of the decoded `policyJson` bytes; anything else
refuses without policy bytes while host-status/mutation delivery and the
next beat continue. Disabled keeps the exact legacy wire. The adapter holds
no persistent state and never validates signing roots.

## Scheduled checks

When the config opts in, `Start` owns one cancellable, non-overlapping
scheduled-update loop; `Stop` cancels it and joins the in-flight attempt,
so every exit releases scheduler ownership and a never-settling fetch
terminates within the attempt bound (drain timeout plus a 5-minute run
budget; each request still carries its own 60-second client bound).
Cadence: `nightly` checks at 03:00 local time; `on-release` polls the
manifest hourly (the fleet contract's release notification needs
SaaS/webhook delivery, which an OSS host has no channel for — the hourly
poll is the local approximation with the same observable contract).
`manual` never schedules; the manual `POST /api/daemon/update` endpoint
is unchanged. Editing `daemon.yaml` takes effect without a restart: the
watcher adopts `autoUpdate` live, so setting `scheduled: false`, clearing `cdnBase`, selecting
`manual`, or removing `signers` stops the loop and the next tick is
inert.

Each tick checks the manifest BEFORE entering `Update`: an unchanged
release performs no lifecycle transition and the machine never drains.
Only a strictly newer release enters the reused `Update` path (restart
preflight, fail-closed verification, swap). The scheduler adds no new
lifecycle state; every outcome below reuses the existing
running/draining/updating states:

| Trigger | Result | End state |
|---|---|
| up-to-date manifest | no lifecycle step | running (never drained) |
| pre-check (manifest) failure | check failed before entering Update | running (never drained) |
| newer release, preflight refused | update refused before any binary download | draining (explicit resume required) |
| Update-phase timeout or failure after entering Update | update error | draining (explicit resume required) |
| invalid signature | swap refused fail-closed | draining (explicit resume required) |
| failed restart preflight | swap refused | draining (explicit resume required) |
| newer signed release | swap applied, restart requested (exit 3); scheduler takes no further ticks | draining until the supervisor restarts into the new binary |

A failed, timed-out, or refused attempt never resumes: the daemon stays
draining until explicit resume, so a failure cannot silently undo a
deliberately drained host.

## Anonymous usage count (opt-in)

The weekly installation count is **opt-in and off by default**: the
binary ships with no receiver endpoint, and with none configured the
ping is inert — consent alone never dials any default infrastructure.
The update checker gains no new traffic.

`host setup` asks one default-no question: "Count this installation
in the public usage numbers? Sends a random installation id and the
version once a week, nothing else." Answering yes mints a
cryptographically random installation id (not a machine, host, or
organization identifier) and records it with the binary version and
OS only. No hostnames, no repository names, no IPs stored. Pass
`host setup --no-ping` to skip the question and leave the count off.

The payload is exactly `{installationId, version, os}` over HTTPS
POST to the operator-configured endpoint; unknown fields and
oversize/invalid values are rejected, and repeated reports from the
same installation in the counting window are idempotent. At most one
attempt runs per seven days; the next eligible time is persisted
before transmission so response loss or a restart cannot cause a
retry storm. No request at all runs when disabled; disabling cancels
queued work and prevents future transmission.

`daemon.yaml` reference:

```yaml
usagePing:
  enabled: true             # default false — no request runs when false
  installationId: <32 hex> # random id minted at opt-in, cleared on opt-out
  endpoint: https://example.invalid/usage  # empty disables sending
```

Manage it without the wizard:

```bash
donmai host set usagePing.enabled 1   # opt in (mints an id); 0 clears it and stops sending
donmai host set usagePing.endpoint https://example.invalid/usage
donmai host set usagePing.endpoint ""  # clear the endpoint; no ping is sent
```

The count reports opted-in installations per week, not organizations
or people: the random id can count reporting installations but
cannot deduplicate them further.

## Kit install trust gate

Kit installs (`donmai host kit install`, `POST /api/daemon/kits/<id>/install`)
prefer complete `donmai.dev/kit-package/v1` packages. The daemon authenticates
the canonical descriptor first, verifies the exact path/digest/size/mode
inventory in a private same-filesystem staging directory, and atomically
activates an immutable package digest through a durable registry generation.
Failures leave the prior generation active. Flat manifest installs remain a
compatibility path and are labeled `legacy-manifest-*`; their signature does
not authenticate payload files. The trust policy lives in `daemon.yaml`'s
top-level `trust` block:

```yaml
trust:
  mode: signed-by-allowlist        # permissive | signed-by-allowlist | attested
  issuerSet:
    - kit-publisher@example.com    # Fulcio SAN identities you trust
  actor: ops@example.com           # audit identity for trust overrides
```

**The default mode is `signed-by-allowlist`** — only kits whose signature
verifies AND whose signer identity (Fulcio SAN) appears in `trust.issuerSet`
install. Unsigned or unverified kits are rejected with HTTP 403 and an error
that spells out the remediation paths. `signed-by-allowlist` with an empty
`issuerSet` is treated as a misconfiguration: the kit surface stays readable
but installs are blocked until the operator populates the allowlist or
explicitly opts out.

Opting out (accepting that unsigned kits can execute arbitrary shell
commands):

- **Per install** — `donmai host kit install <id> --allow-unsigned` sends
  `trustOverride: "allowed-this-once"`; the bypass is audit-logged with the
  kit id, signer, and configured `trust.actor`.
- **Globally** — set `trust.mode: permissive` in `daemon.yaml`. Permissive
  mode logs a prominent warning on every gated install. Setting
  `DONMAI_KIT_TRUST_MODE=permissive` alone leaves the signed-by-allowlist
  default in force and logs a warning.

`donmai host kit verify <id>` shows one of `package-verified`,
`package-signed-unverified`, `legacy-manifest-verified`,
`legacy-manifest-unverified`, or `unsigned`, plus the signer and package digest
when applicable. These states are deliberately not interchangeable.

Target-aware session preflight now retains every command as the structured
`(kit id, local name, package digest)` identity and resolves generic aliases
for the exact OS, work type, and repository path scope. Multiple overlapping
claims fail before kit-controlled provisioning or command execution. An
operator can select one exact claimant with the RFC 8785 canonical lock at
`<first kit.scanPaths entry>/.composition.lock.json`; keeping this authority in
the daemon's private store prevents the target repository from selecting its
own command owner. Platform-supplied lifecycle demands remain authoritative,
but their exact `id@version` selections undergo the same local ownership
preflight. The resolved in-memory demand carries the qualified commands,
generic bindings, and canonical `compositionDigest`; structured session logs
currently emit that digest plus command and binding counts. Durable result
evidence for the full command plan remains future work. Legacy manifests use
their exact manifest-content digest for stable identity without upgrading
their trust state.

Signed owner/catalog delegation ingestion and signed catalog snapshot/TUF
synchronization remain separate fail-closed prerequisites before broader
catalog expansion. A verified package claim still covers package bytes and
atomic activation only; it does not imply catalog freshness.

## Operator runbook — debugging a stuck session

When a session appears wedged in the dashboard:

1. **Daemon log** — `donmai host logs --follow` (default
   `~/.donmai/daemon.log`). Look for the `worker spawner` lines
   showing `pid=…` and the matching `[child stdout sessionID=<id>]`
   (INFO) and `[child stderr sessionID=<id>]` (WARN) records from
   the spawned `donmai agent run` worker. Spawn output is wired to slog
   by default as of v0.5.1 — earlier daemons drained
   child stdio silently.
2. **Session detail** —
   `curl http://127.0.0.1:7734/api/daemon/sessions/<id>` to confirm
   the detail is recorded. A 404 here means the daemon never
   accepted the work (look for poll errors in the daemon log) or
   the session has already terminated and been cleaned up.
3. **`donmai agent run` log** — the worker child writes its own slog
   output to stderr. The daemon's spawner captures both streams
   under `[child stdout|stderr sessionID=<id>]`; the same lines
   appear inline in `donmai host logs` and in the control plane's
   session-activity stream.
4. **Provider logs** — when the runner reaches step 8 (`spawn
   provider`), the per-provider subprocess is the next layer
   (`claude` JSONL on stdout, `codex` JSON-RPC over stdio). The
   provider package's README explains how to capture those streams
   (`PROVIDER_DEBUG=1` for claude, `CODEX_LOG_LEVEL=debug` for
   codex).
5. **Platform-side state** —
   `curl https://platform.example.com/api/sessions/<id>` (with bearer auth)
   to confirm the platform sees the session in the expected state.
   A divergence between the daemon's view (still active) and the
   platform's view (already terminal) usually indicates a missed
   `result.Post` — re-run `donmai host stats` to see whether the
   poller has retried.
6. **Worktree state** — by default a failed session's worktree is torn
   down once the rescue has archived its unpublished work as a patch
   under the sibling `rescue/` directory (`<session>/<stamp>/…patch` plus
   a JSON sidecar describing how to re-apply it). Apply the patch onto a
   fresh checkout of the recorded base to recover the work. Sessions
   without a repository have no checkout for the rescue to archive, so
   their worktrees are torn down with nothing preserved. Set
   `keepFailedWorktrees: true` in `daemon.yaml` to keep failed sessions'
   worktrees on disk instead (read at daemon start, so restart the daemon
   after changing it): `~/.donmai/worktrees/<sessionId>/.agent/`
   then still contains the per-session `state.json` snapshot and the
   `events.jsonl` audit log. Look here when the agent emitted no
   visible output but the session is marked failed.

7. **A session-shim launch that failed before adoption** — a shim child's
   stdout/stderr is captured to a digest-named `<hash>.log` beside its
   discovery record in the shim registry directory. When the launch fails
   before the session is ever adopted, that file is **kept**, renamed to
   `<hash>.log.failed`, rather than unlinked — it is usually the only record
   of why the child died (a tool/lifecycle adaptation refusal, a provider
   that could not start, a credential the runner refused). A bounded,
   redacted tail of it also rides out on the launch error itself, so it
   reaches the control plane's failure reason without filesystem access to
   the host. Retained logs are swept after 24 hours, at the start of a later
   launch. A launch that IS adopted keeps no `.failed` file; its live log is
   unlinked by the ordinary terminal cleanup.

### Adopted session-shim carriers — back-pressure and the control-plane wedge

When a session-shim carrier's consumer falls behind, the controller's socket
reader stalls rather than dropping the connection (`sessionshim.EventBacklogBudget`
is a back-pressure high-water mark, not a kill threshold). The stall propagates:
the shim's output pump blocks writing to a socket nobody is draining.

**Accepted trade — a stalled carrier delays every shim→controller REPLY for that
one session.** `shimwire.Writer` serialises every message behind a single mutex
so a torn message cannot desynchronise the length framing, and the shim's output
pump and its control replies share one writer. The shim's `readControl` goroutine
keeps reading and keeps ACTING immediately — input reaches the PTY, a `Resize`
is applied, a `Stop` starts terminating the harness — but anything it has to
WRITE back queues behind the blocked pump: durable heartbeat receipts, snapshot
results, error frames, and the terminal `Exit` frame itself. Each of those can
wait up to `sessionshim`'s stall deadline (120s by default,
`SessionShimConfig.EventBacklogStallDeadline`, clamped to a 7s floor —
`eventBacklogStallFloor = heartbeatReceiptWaitBound + 2s` — so an override
cannot be tuned back into the drop this mechanism replaced).

The deadline is a THROUGHPUT bound, not a latency one: to keep resetting its
own clock, the consumer must sustain at least `budget / deadline`, about
273 KiB/s at the 32 MiB budget / 120s deadline defaults — a TIGHTER deadline
RAISES the drain rate a consumer must sustain, it does not make the carrier
more forgiving. Because the clock anchors on the backlog when the consumer
first falls behind rather than resetting per call, worst-case wall time from
"first fell behind" to DEGRADED is about 2x the deadline.

Concretely, a `Stop` into a stalled carrier takes effect at once but its exit
observation may not surface for up to that deadline, and `Controller.Heartbeat`
returns `ErrHeartbeatReceiptPending` in the meantime (which keeps the connection
and is retried, by design).

**Crossing the stall deadline is not a drop.** It publishes the carrier as
DEGRADED — a `streamBackPressure: "degraded"` entry on that session in
`/api/daemon/status`, plus a repeating log line carrying bytes in flight and
stall duration — and keeps stalling. Only `SessionShimConfig.EventBacklogDropBound`
(10 minutes by default, clamped up to the stall deadline) still fails closed.

Even then the harness is RETAINED (`carrierLost=false`) and the drop is
classified as a DAEMON-SIDE ending (`shimStreamConsumerStalled`), so it takes the
re-adoption path first — the same one a carrier loss takes — and a re-adopted
controller arrives with an empty backlog, which is also the recovery. Only if
every attempt fails does the lineage withdraw, and then under
`durable_ack_timeout`. It never publishes `socket_unreachable`: that is a claim
about a socket, this ending observed nothing about the socket at all, and it is
the reason a control plane terminalizes on. Both refinements in
`classifyShimStreamEnd` are selected by typed sentinel (`errors.Is`), never by
matching error text.

That ordering is the fix for a measured incident. Seven interactive seats were
lost in one day on hosts whose durable consumer stalled for tens of seconds on a
slow datastore path: every lost seat was output-heavy, so the in-flight budget
filled in seconds and a 30-second no-progress rule dropped a carrier whose socket
was reachable and whose harness was alive throughout. Minutes of no progress over
a durable path is a slow write, not a dead peer.

The stall reaches the harness. A controller that stops reading stalls the shim's
output pump; the shim's PTY host then stops reading the master (`ptyhost`
`OutputFlowControl`, installed by `sessionshim.Start`), so the harness blocks in
`write(2)` exactly as it would against any terminal whose reader fell behind.
Nothing is dropped, nothing is reordered, and the shim's ring is not driven to
evict — which is what used to force a Gap and a large replay on the next resume.

That last clause is true **while the consumer recovers inside the bound**, which
is the case this is built for. It is not true at the drop. By the time the gate
engages, roughly `budget + socket buffers + subscriber queue` (~40 MiB at
defaults) has flowed through the shim's 8 MiB ring, so the ring floor is well
ahead of the durable cursor; if the drop bound is crossed, the re-adoption
resumes from the composing carrier's cursor, which the ring can no longer serve,
and the stream continues with an explicit ATTRIBUTED Gap (§D5). That is a
transcript hole, and it is the correct disposition — vastly better than a dead
seat — but anyone tuning the drop bound should know the hold is lossless and the
drop is not.
The shim's own pause is bounded too (`ptyhost.DefaultOutputPauseBound`, 15
minutes, deliberately longer than the controller's drop bound) so a consumer that
neither drains nor disconnects cannot hold a live harness forever; while it is
paused the shim publishes a `<digest>.flow` sidecar beside its discovery record.
The sidecar is a separate file rather than a record field on purpose: the §D6
record is decoded with `DisallowUnknownFields`, so a new field in it would make
every older daemon quarantine a healthy live shim.

Symptom to recognise in the log: repeated
`durable heartbeat persistence receipt is still pending` on one session with no
`controller dropped its shim connection` line — that is a consumer that is behind,
being absorbed, not a broken socket. Its escalation is
`durable consumer is not draining; holding the carrier under back-pressure`,
repeating once per stall deadline with current numbers, and its resolution is
`durable consumer resumed draining; carrier back-pressure released`.

What separates "behind" from "stopped" is **bytes taken, not queue depth**. The
deadline's clock is anchored when the carrier first falls behind and is cleared
once the consumer has taken a whole backlog budget's worth of bytes. A carrier
draining a heavy build log keeps resetting it however saturated the queue stays,
because it is moving real volume; a carrier handing back one small frame every
few seconds never earns the reset and is refused. Queue emptiness is deliberately
NOT the test: a saturating producer means the queue never reaches zero no matter
how fast the consumer runs, so an emptiness test would drop exactly the healthy
high-volume carriers this mechanism exists to protect. When a session IS refused,
the error names both numbers — bytes taken and bytes owed — so the log says which
of the two cases it was.

## Failure modes the daemon classifies (high-level)

| Symptom | Where it surfaces |
|---|---|
| WorkerCommand falls through to `/bin/sh` stub | `worker spawner` warn line in daemon log |
| Daemon HTTP unreachable from worker child | `donmai agent run preflight` error, exit code 2 |
| Session detail expired between fetch attempts | `donmai agent run preflight` error, exit code 2 |
| Provider probe failed at runner startup | `donmai agent run` Warn log "claude provider unavailable" — falls through to stub if the session asked for stub; otherwise the runner's `Resolve` fails with `FailureProviderResolve` |
| Worker child exited with non-zero | `SessionEventEnded` with `ExitErr` non-nil; daemon emits the failure to its log |

See `runner/README.md` for the runner-level failure-mode table that
the daemon receives via `result.Post` payloads.

## Tests

```bash
# Unit + smoke
go test -race ./daemon/...

# F.2.8 wire-path integration test (requires git on PATH)
go test -tags=f28_integration ./afcli/...
```
