# Standalone configuration

Donmai has separate configuration for a repository, its local daemon, and
optional network services. These settings are not interchangeable.

## Repository configuration: `.donmai/config.yaml`

The local `donmai orchestrator` reads this optional file from the enclosing git
repository root. A missing file is allowed; invalid YAML or an invalid `kind`
fails startup. The file contains repository and project settings, not secrets.

This minimal example selects one Linear project and checks the git remote:

```yaml
apiVersion: v1
kind: RepositoryConfig
repository: github.com/example/my-app # Replace with your origin repository.
allowedProjects:
  - My Project # Exact Linear project name.
```

From that repository, with `LINEAR_API_KEY` configured:

```bash
donmai orchestrator --project "My Project" --dry-run
```

The dry run queries Linear and reports dispatch candidates without launching
agents. It still requires the Linear credential. `donmai orchestrator` currently
uses Linear; the `donmai github` commands do not select a different tracker for
this orchestrator.

### Every repository key

| Key | Omitted value | Meaning |
| --- | --- | --- |
| `apiVersion` | Empty string | Use `v1`. The current parser reads this value but does not validate the version. |
| `kind` | Invalid | Must be exactly `RepositoryConfig`. |
| `repository` | Empty string | Expected git `origin`; accepts HTTPS, SSH, or `github.com/owner/repo` notation. `--repo` overrides it. Empty means no remote-match check. |
| `allowedProjects` | Empty list | Linear project names this repository permits. Mutually exclusive with nonempty `projectPaths`. |
| `projectPaths` | Empty map | Project-name-to-path/settings map; its keys become the allowed project names. See below. |
| `sharedPaths` | Empty list | Shared directory metadata. The local orchestrator does not enforce it as a filesystem boundary. |
| `packageManager` | Empty string | Repository package-manager metadata, inherited by project entries. |
| `buildCommand` | Empty string | Build-command metadata, inherited by project entries. |
| `testCommand` | Empty string | Test-command metadata, inherited by project entries. |
| `validateCommand` | Empty string | Validation-command metadata, inherited by project entries. |
| `linearCli` | Empty string | CLI-command metadata. It does not replace the local orchestrator's native Linear client. |

The current local orchestrator consumes the repository match and project-name
selection. It parses the path and command metadata above but does not use it to
change the agent working directory, enforce path isolation, or run build/test
commands. Setting those keys alone does not add those behaviors.

Unknown YAML keys are currently ignored. A file loading successfully does not
prove that an additional setting is implemented. There are no implicit build,
test, validation, or package-manager defaults in this parser.

### Monorepo project entries

Use `projectPaths` instead of `allowedProjects`:

```yaml
apiVersion: v1
kind: RepositoryConfig
repository: github.com/example/my-app
packageManager: pnpm
buildCommand: pnpm build
testCommand: pnpm test
validateCommand: pnpm lint
sharedPaths: [packages/shared]
linearCli: donmai linear
projectPaths:
  Web:
    path: apps/web
    testCommand: pnpm test:web # Overrides the repository value.
  API: apps/api # String shorthand for an entry containing only path.
```

Each object entry accepts `path`, `packageManager`, `buildCommand`, `testCommand`,
and `validateCommand`. An omitted `path` is an empty string. Empty or omitted
command/package-manager values inherit the repository value. The parser does
not check that these paths exist or that these commands succeed.

`--project` selects one permitted project; without it, the orchestrator scans
the configured project names. If neither project setting is present, any
explicit `--project` is permitted, but omitting `--project` fails with “no project
specified.” An empty allowlist does not automatically discover every project.

## Queue choices and `REDIS_URL`

`donmai admin queue` and `donmai admin merge-queue` operate on a Redis-backed
queue. They require `REDIS_URL`, for example `redis://127.0.0.1:6379/0` for a
Redis instance you operate locally. They neither start Redis nor select a local
file queue. Use the URL for the queue you intend to inspect; mutating commands
can remove or requeue work.

```bash
REDIS_URL=redis://127.0.0.1:6379/0 donmai admin queue list
```

The setup wizard's “Local file queue (single-user)” choice writes a `file://`
orchestrator URL in the daemon configuration. **The current daemon does not
consume work from that directory:** this URL selects stub registration, and the
work poller starts only for a real remote registration. Do not rely on this
option for an unattended issue-to-agent workflow yet.

The local `donmai orchestrator` separately launches its chosen harness directly
from Linear issues; it does not enqueue those dispatches in Redis or the
wizard's directory. Local `code` commands need neither Redis nor a daemon.

## Token budget cache weights

A session can carry a token cap (`maxTokens`) in its stage budget. The runner
meters input and output tokens one for one, plus cache use at two weights.
Both weights are optional fields of the same stage budget the session arrives
with; the runner has no local setting for them.

| Field | Default | Meaning |
|---|---|---|
| `cacheReadWeight` | `0.1` | Each cache-read token counts as this many tokens against the cap. |
| `cacheWriteWeight` | `1.0` | Each cache-write token (either lifetime) counts as this many tokens against the cap. |

- An absent field uses its default. An explicit `0` leaves that bucket out of
  the cap and is accepted.
- A weight is applied to millionths and each bucket is rounded down, in integer
  arithmetic. The default `0.1` meters exactly one token per ten cache reads.
- A weight that is negative, not a number, or above `100` is rejected: the
  default for that weight stands, so a bad value never loosens the cap, and the
  rejection is listed in the budget report.
- The session's budget report (`budgetReport.cacheWeights`) states the weights
  the meter used (`cacheRead`, `cacheWrite`) and any rejected value
  (`rejected`).
- Before this setting, cache writes were not counted. They now count in full by
  default, so a session that rebuilds a cache reaches its cap sooner.

## What the global `--url` means

`--url` selects the server base URL for API-backed commands. Precedence is an
explicit `--url`, then `WORKER_API_URL`, then `http://localhost:3000`. The default
is a client setting: the binary does not start a server on port 3000 for you.
Use a compatible server you operate when invoking commands that need that API.

This setting is distinct from the daemon's localhost control API (port 7734 by
default) and from the daemon's configured `orchestrator.url`, which is the
assignment source selected during host setup. Changing the global `--url` does
not configure either service.

The six native `donmai code` commands run against the local checkout and do not
need `--url`, credentials, or a running daemon. Optional semantic-search API keys
enable network-backed enhancements; without them the native lexical search
remains available. See the [code-intelligence MCP contract](CODE-INTELLIGENCE-MCP-CONTRACT.md)
for the local agent-facing server.

`donmai arch assess` also does not use `--url`. Its native diff retrieval uses
the GitHub CLI, so install `gh` and authenticate it for PR access. In the current
default mode, fetch failures warn on stderr and can return an empty assessment
with exit code 0. An empty result after such a warning is not proof that a PR
was checked.

For automated checks, use strict native assessment:

```bash
donmai arch assess https://github.com/example/my-app/pull/123 --require-diff
```

Strict mode returns exit code 2 when metadata or patches cannot be fetched, a
changed file has no matching patch section, or a legacy arch shim is selected.
It keeps exit code 1 for a triggered drift gate and 0 for a completed ungated
assessment. It requires GitHub access, but no other service or account.

## Headless session-shim ownership (`daemon.yaml`)

By default, non-interactive (headless, dispatched) seats run as direct children
of the daemon. An operator can opt a host into shim-owned headless seats in
`daemon.yaml`:

```yaml
sessionShim:
  enableAdoption: true
  enableOwnership: true
  enableHeadlessOwnership: true
```

All three switches default to `false`. When `enableHeadlessOwnership` is `false`
(the default), headless seats take the direct spawn path unchanged with no
additional launch contract, files, or goroutines.

When both `enableOwnership` and `enableHeadlessOwnership` are `true`:

- **Linux (systemd):** a headless seat launches under the headless shim profile
  only when the host can create a transient systemd scope (`systemd-run
  --scope`). If no transient-scope placement is available, the seat falls back
  to direct ownership rather than failing to launch.
- **macOS (launchd):** a headless seat launches under the headless shim profile
  when the switch is enabled (enabling the switch acknowledges that the host's
  launchd plist carries `AbandonProcessGroup=true` and passes the launchd
  smoke).
- **Other operating systems or service managers:** headless seats always use
  direct ownership.

### Rollout guard

Keep `sessionShim.enableHeadlessOwnership` **off** (`false`) on any host whose
control plane has not yet deployed the consumer side for shim-owned headless
seats:

- terminal-status idempotency;
- lease and terminal acceptance from a replacement registration;
- fence consumption over headless rows.

Enabling the switch before those control-plane capabilities are deployed can
leave surviving headless seats unable to renew leases or finalize cleanly across
a daemon replacement.

For provider credentials, see [standalone credentials](agents/CREDENTIALS-STANDALONE.md).
For daemon configuration and its control API, see the [daemon manual](../daemon/README.md).
