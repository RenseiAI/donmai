# Changelog

All notable changes to the `donmai` binary are documented here.

Format: `## vX.Y.Z — YYYY-MM-DD` with subsections `Features`, `Fixes`, `Chores`. Unreleased work goes under `## [Unreleased]`.

---

## [Unreleased]

### Features

- A host can now stop a running session so that another host can continue it. The local control API does this with `POST /api/daemon/sessions/<id>/move-stop`:
  - The host saves the work of the session to a git checkpoint, rebuilds that checkpoint as the next host would, and compares both before it stops the session. A refusal leaves the session running
  - After the processes of the session have ended, the host compares the work folder once more, so files written during the exit are not lost. The request can set how long the processes have to exit (`exitGraceMs`, 5 seconds by default). A kill at the end of that time is always reported
  - A repository or work folder that was replaced or removed since the first comparison makes the move incomplete, and the reply names it. Checkpoints that a move keeps on the remote are listed in `keptCheckpoints`, with the command that removes each
  - Work that a checkpoint cannot carry refuses the move, for example unpublished branches. The reply lists ignored files and empty directories that stay behind
  - A session in a terminal is stopped with Ctrl-C only, and then with a signal. Nothing is typed into it
- `donmai host run --shutdown-timeout` sets how long the daemon waits for its background work and open connections when it stops, from above zero to 5 minutes. The default stays 5 seconds
- After a crash of the host the daemon reports the background sessions that died with it when it registers again, so that they can end at once and do not wait for a timeout. It never reports a session that it cannot prove dead. Servers that do not know the report ignore it

### Fixes

- A follow-up message to a finished QA or review session can now change its verdict. An answer that passes or rejects the work moves the work item, and the posted result and the routing feedback say the same. An answer without a verdict leaves the work item where it is. In QA and review work a rejection is no longer erased by a follow-up that only talks, breaks off or is stopped
- When a manifest gives several values for the same verdict, the most negative one counts. In a follow-up answer this also holds for several markers in one message
- A follow-up message whose session fails or asks to close no longer moves or closes the work item, except that a rejection in a QA or review follow-up still counts
- A resumed background session now recognizes a follow-up that starts with spaces or a tab, so a reply alone can complete the session without a pull request
- A session with several repositories no longer fails because a repository that it only read has no pull request. This holds only when Git proves that nothing was changed there and another repository has the session's own pull request
- A session that ends on a provider error without an answer, a tool call, a verdict, a pull request or a commit reports that error. It was reported as a session without changes, so it could not be resumed
- A conversation that ended together with the daemon is no longer lost. After a start, and then every hour, the daemon copies it out of the session's temporary folder before it removes the folder. Earlier runs of the same session are kept, and one damaged record no longer stops the others
- The clean-up after sessions deletes less than before when it cannot be sure:
  - When a session continues and its later run leaves no conversation behind, the copy of the earlier run stays until its own deadline, so a follow-up is still possible. This holds only for the same account and organization
  - A follow-up message keeps the launch files it needs when older conversations of the same session expire
  - The folder and the login files of a conversation record that this version cannot interpret stay. A folder in another spelling is recognized on volumes that ignore case
  - When the server refuses the registration or the first heartbeat of a start, the daemon still reads every session registry it has opened, so the files of living sessions stay. If one of these registries cannot be read, nothing is deleted
- A second delivery of a running session is refused before anything is written, and a session has only one start in work at a time
- The first heartbeat of a daemon without durable sessions no longer says `draining`. A server could hold back work until the next heartbeat
- A write to the relay goes out whole also when its caller gives up, so the connection stays usable and nothing has to be sent twice. Each write has its own limit of 30 seconds
- A refused start of the daemon ends its background work and closes its port before the command returns
- A panic in a background code-survival scan or graph extraction no longer ends the daemon and the sessions it runs. The job is reported as failed, or as partial when some of its results are complete
- Code-survival scans of Go repositories:
  - A module keeps its counts when one of its packages fails to type-check. Code with open type parameters is analyzed too. In such a module more symbols can count as reachable than are
  - The result of a partial scan says why it is partial. When the Go version is the reason, it names the version of the host and the one that built the scanner
  - A host with a newer Go uses the Go release that built the scanner when downloads are allowed
  - Every scan ends when its time is over (`DONMAI_CODE_SURVIVAL_RUN_TIMEOUT`, 15 minutes by default, 50 at most), now also in the standalone worker
- Project commands and `donmai host set` change only the section of `daemon.yaml` that they were asked to change. Comments, unknown keys, other sections and the Git settings of each project stay as they are. A section that uses anchors, aliases or merge keys is refused, and the message says what to write out
- A rerun of `donmai host setup` keeps every setting that you do not answer anew, including zero sessions, repository details and token references. A run without changes leaves the file as it is. Setup lists the projects that may run before it saves, and never takes a project away by itself
- The setup of a new host offers its default number of sessions, its region and the repositories it found also when it was started with some values already set
- The help of `host run` names the program it belongs to

## v0.73.43 — 2026-12-31

### Features

- Code-survival scans now share one slot across all organizations by default. Edit `capacity.maxConcurrentScans` in `daemon.yaml` to change the limit without restarting. `donmai host status` shows the limit and the running and waiting counts.

- Conversation details, resume previews and diagnostics now compare provider logins. Details and previews also show whether saved state is available. Native retries can follow failed launches back to the original conversation. Set `sessionConversation.maxInheritanceDepth` to limit the search (default 16, maximum 128).

### Fixes

- A message to a background session now counts as delivered only after the agent receives it. Messages that arrive during later turns also get a turn or a reason they could not be delivered. The server hears when a turn starts even if it switches between offering a list and a single message
- Continue an earlier conversation only with the account or key that it was really launched with. The login is now fixed when the agent starts. One that cannot be identified stays unknown, where it could be taken for the login of the host before:
  - Conversations recorded before this update name no login, because the old record could name the wrong one. A native follow-up of such a conversation is refused with `credential_unverified`, and an automatic one starts a new conversation from the briefing. A follow-up that requires the same account is refused in every mode
  - A follow-up that ends before its agent starts gives the conversation back at once, and the next one can name either session
  - A conversation counts as continued also when the daemon stopped before the follow-up started. When the same session is delivered again, a native follow-up is refused with `predecessor_already_resumed`, and an automatic one starts from the briefing
  - An interactive Claude Code session on the login of the host no longer inherits a key or a provider switch from the environment of the daemon
- Complete a follow-up to an ended background session when it only asks a question. The answer was followed by demands for a pull request, and the session ended as failed. This holds as long as the session leaves every checkout unchanged; once there is work, it has to be delivered as before. `checkoutInspectionTimeoutSeconds` in the stage budget limits the check of the checkouts (default ten seconds)
- Keep the conversation of a background session that the daemon started, so that a follow-up can continue it. The session's temporary folder, which can hold the agent's own files, was removed before the conversation was copied, and the copy was empty. An empty copy is now logged as a warning
- Fetch the branch of a continued pull request with the login that the clone used, also when the checkout was cloned with a single branch or through a mirror. A login is sent only to the host it belongs to. When the fetch fails, the error shows Git's own text without credentials
- Keep the limits of the host when `daemon.yaml` is saved:
  - A rerun of the setup wizard keeps the configured scan limit
  - `host set` changes only the limit it names and leaves the project sections as they are, including settings that the client does not know
  - A save that would also change another value, for example through a shared YAML anchor, is refused with the path of that value, and the file stays as it is. So is a save of a file with repeated anchors or keys
  - `donmai host status` shows scan counts as `unavailable` when the daemon does not report them. In the Go API, `RunningScans` and `WaitingScans` of `DaemonStatusResponse` are now pointers
- Try a code-survival scan again after a failure of the host, its login or the network. Every result closed the check for good. Now only a missing repository or a missing commit does. Scans run Git without a prompt and without the host's credential helpers and login headers; proxy and certificate settings still apply. A host without Git no longer offers scans
- End a session at once when another host takes it over while the runner reads its pull request. It could take one more turn before

### Chores

- `make ship`, `make release` and `make test-podman` give each package 20 minutes instead of Go's default of 10, so that a busy machine no longer turns the test gate red when no test has failed
- When a gate of `make ship` or `make release` is red, the output has up to 40 lines from anywhere in its log that report a failed test or package, a panic, a data race, or a compiler, vet or lint error, and then the last 40 lines as before. The whole log stays in a private directory on the same machine, and its path is printed. It was deleted before

## v0.73.42 — 2026-12-30

### Fixes

- Start a review session at the head commit of the pull request that it was dispatched to review, also when the session declares several repositories. The runner fetched and verified that commit but left the checkout on the default branch, so a session without a shell, or in a sandbox that cannot write `.git`, could not reach it: it reviewed nothing and ended with `agent declined to proceed`. A review whose checkout is not at that commit now ends as `worktree-provision` before an agent starts, so it can be dispatched again, and the error names the pull request and the commit. Work that is not a review keeps its branch point
- Publish a session's finished work also when the repository's pre-push hook is slow. The runner's own push at the end of a session now runs the hook first (`git push --dry-run`) and then uploads the commit that the hook accepted (`git push --no-verify`):
  - Git asks for a credential before the hook and uses it after the hook, so a token that expired in between was refused with HTTP 401. The upload is now a command of its own and asks again after the hook. If the remote still refuses the credential, the push is repeated once after ten seconds
  - The hook has its own limit of 30 minutes and the upload one of five. Before, 90 seconds covered everything, and a slower hook ended the push with `signal: killed`. The error now names the step whose limit ran out, and the end of a limit also ends the processes that the hook started, except those the hook moved to a process group of their own
  - A session that is cancelled or loses its ownership while the hook runs is no longer pushed. It ends as `operator-cancelled` or `lost-ownership`, not as `backstop-failed`, so its work item is not moved. The heartbeats and the watch over the ownership go on until the final push is over, also when the session's time runs out before, and the runner asks for the ownership once more right before the upload. A platform that refuses the question for less than 90 seconds, as while the worker registers again, does not end the push
  - Both steps name the same commit, and tags are not uploaded with it, also with `push.followTags` set. The hook now reads the commit id instead of `HEAD` as the local ref
  - When the push fails for good, the session's error and warnings name the patch file on the host that holds the work. The error of a session with several repositories, or of one that continues a pull request, now includes the reason of the failed push
  - A `git push` that the agent runs itself is still a single command. When its token expires during the hook, that push fails, and the runner's push at the end of the session delivers the work
- Save the work of a failed session on the remote also in a checkout with many files on a busy machine. The backup push to `refs/wip/…` had 20 seconds for everything and often ended while it staged the files, so that the work stayed on the host as a patch file:
  - Staging used an index without any record of the files, so git read every tracked file. It now starts from a copy of the checkout's index and reads only the files that changed. The local patch file is made the same way
  - Saving the state and pushing it now have a limit of two minutes each, and the warning names the limit that ran out. A push refused for its credential is repeated once, as above
- Commit a session's leftover work also when the repository's commit hooks are slow. The runner's own commit at the end of a session shared a limit of 90 seconds with other steps. It now has 30 minutes of its own, and a failure shows the end of the hook's output
- Watch the config file without the library that, on macOS, could close a file descriptor twice when the daemon stopped while the config directory changed. The second close could hit an unrelated file or socket. An edit still takes effect within half a second, and now also when the config file is a symbolic link and its target is edited
- End the start of a harness when the session is stopped or taken over meanwhile. The stop was noticed only after the start, which can take a minute or more, and a harness that did not come up made the session a failed start instead of a cancelled one
- Keep the first reason for ending a held session when a later attempt to end it gets no answer, as happens once the session's shim is gone. The diagnostics showed the later reason
- Do not ask the embedder to open a session's carrier a second time during startup when the first one is open and only the session's shim is slow to confirm it (`OnAdoptionPublished`)
- Tell the sender when the provider policy (`wake_inject`) refuses a message to a session whose harness takes messages while it runs, such as Pi or Claude Code. Such a message was acknowledged when it arrived and dropped later, so it counted as delivered. It is now reported with the reason `provider-policy-refused`, as for other harnesses, and never acknowledged. The same holds for recalled memory blocks, also in an interview; what a person types there is not affected
- Wait up to 60 seconds instead of 10 for the policy extension of a Pi session while its process runs and has reported no error, and log a warning after 10 seconds. On a busy machine a healthy session could fail to start. An extension that fails still ends the start at once, and `pi.handshakeTimeoutSeconds` still sets another limit
- Name the cause in the status report when a Pi session does not start because its policy extension was too slow in every attempt: `failureCode` is `policy-extension-slow-start`, and `failureMode` stays `spawn-failed`. No agent has run then, so the work can be started again on another host. A broken extension has no code
- Fix data races between the start of the daemon and the end of a session that it has just adopted: the spawner and the heartbeat were read while the start set them
- Keep the account of the default Claude login when a check reads the usage but not the account, or fails altogether. The daemon published such usage without an account, so that a signed-in host looked as if it had no login, and logged nothing. Such a check now counts as unanswered: the last usage stays published with its account, the check is tried again after a minute, and the cause is logged
- Give a Claude login one lasting account id. The id was a hash of the whole login status, which holds the expiry of the login and paths of the host, so that every new login and every other host looked like another account. It is now a hash of the organization and the address (`claude-v2-…`), and the `itemKey` of a Claude login starts with `v2:`. A login status without an organization or an address names no account, and a Claude login whose account is not known is not reported in the observations
- Reconnect sessions that lost their carriers together one after another. They refused each other before, and each refusal cost a wait. A session whose shim does not answer does not hold up the others
- Mask fine-grained GitHub tokens (`github_pat_`), AWS access key ids and JSON web tokens that stand alone in error output, and the whole of keys that contain an underscore. `SECRET_ACCESS_KEY=` and `SECRET_KEY=` lose their value too. All places that mask or refuse tokens now share one list of formats
- Deliver a message to a headless session whose harness takes none while it runs, such as Codex. It waits for the end of the running turn and starts the next one, also in a session with a plan that the host has approved. Before, it was never delivered and its sender was not told:
  - A delivered message that is offered again, also after a restart on the same host, starts no second turn. One whose turn was cut off is sent once more with a note that it may be a repeat
  - One that is not delivered is reported with a reason (new reasons `session_ended`, `wait_limit` and `empty_message`). `turn_unfinished` means that the agent got it, but the session ended during its turn
  - A server can list all waiting messages (`maxInjects` and `injects` of the heartbeat). They then wait as long as the turn runs. When it offers one at a time, a message waits three minutes at most, because it holds up the others
  - The agent sees who a message is from, the operator's first. It counts as the operator's only when the server says so in the new optional field `sender`
  - A recalled memory block goes along with the next message and starts no turn of its own
  - `wake_inject` and the session's budget apply to such turns. The result counts them as `messageTurns`; the runner sets no limit for them
- Do not end a session as lost when the server refuses a delivery report (HTTP 409), for example because the message has expired. The report is dropped, and the others are sent
- Name the reason and the time when a Codex session ends because the account's quota is used up. The result's `upstreamError` now has HTTP status 429, the code `usageLimitExceeded`, and as `resetAt` the time at which the account can be used again. Before, there was only an error text
- Give `upstreamError.resetAt` always as an RFC 3339 time in UTC. Some harnesses reported a unix timestamp in seconds or milliseconds; it is converted. A wait counts from the time of the error if its field says that it is in seconds. A value that cannot be read is left out
- Start no turn for a waiting message after the model provider refused a request because of a quota, also when the refusal names no reset time. The session then ends as failed, and the sender hears that the message was not delivered
- Start without waiting for a session whose shim does not answer. The other sessions waited for it for up to 30 seconds, and it was not reconnected when it answered later. It now shows as quarantined until its shim answers, and is then reconnected on its own

## v0.73.41 — 2026-12-24

### Fixes

- On Linux, the service starts again after a self-update. The daemon asks for that with exit code 3, but the systemd unit counted it as a clean exit and left the service stopped. An installed service keeps its unit file: run `host install` again, with the same options as before, to get the change
- Deliver the first message of a session that continues another one when the host approves the session's plan before launch:
  - A native resume with a message no longer fails at launch with `materialized Spec differs from host adaptation authority (fields: prompt, promptPlan)`. The host now compiles the plan with that message
  - When an automatic resume does not start, the fresh conversation starts from the briefing instead of being refused for the same reason. The plan covers both texts, and any other text is still refused
  - A fresh conversation that starts from a briefing receives it. It was dropped without an error, so an interactive session started idle and a headless one started its original task again
  - A briefing that is too long for the launch arguments is named by its path relative to the working directory. If its file cannot be written, the session starts with the briefing's opening and is told so
  - Restart the daemon after the update. Until then, a session that continues another one can be refused with the same error: a daemon of an older version has approved its plan with a different first message
- Deliver the next instruction of the runner, not the original task again, when it reaches the agent in a resumed session. This concerns harnesses that take no message while a session is live, such as Codex, in sessions without a plan that the host has approved. A session with an approved plan still refuses such an instruction. In both, the result now names a follow-up that did not arrive (`turnContinuations.notDelivered`)
- Do not drop an acknowledged message for a headless session whose harness cannot take it at that moment. The message wakes the session if the harness can resume it; otherwise its sender is told that it was not delivered (`message_delivery` notice, new reasons `session_not_ready` and `inject_in_flight`)
- Prove that the processes of a Claude or Codex login check have ended by reading their process group from the kernel instead of starting `ps`, which on a busy machine could take longer than the whole check. The same applies to stopping a Codex app server. A group that is still exiting when it refuses a signal gets two seconds to end; one that cannot be read is still never taken as ended
- A work item can say with the optional field `attendance` whether a person can answer the session's terminal: `attended` or `unattended`. An unattended Claude session that would stop at the workspace trust question now fails to start with the reason instead of waiting there unnoticed, and the start is tried again under the work item's `retry` policy. A work item without the field, or with a value this version does not know, is attended and starts as before
- An interactive Claude session no longer stops at the workspace trust question just because many sessions start at once. Each waits up to 20 seconds instead of one for its turn to write its trust entry, and a lock left by a process that has died is taken over at once. If the entry still cannot be written, a warning is logged and the session starts, so that a person can answer the question. A run that is marked as headless fails to start instead, with the reason (`agent.ErrWorkspaceTrustNotRecorded`)
- Wait up to about 30 seconds at startup for held sessions whose shims do not answer, before any session is adopted, instead of quarantining them after a few seconds
- Ask a session's shim who holds it before a starting daemon asks for it again after a lost answer, or dials it once more, so that a newer daemon keeps it

## v0.73.40 — 2026-12-23

### Features

- Tell embedders when a prepared session adoption is abandoned before it commits, through the optional `SessionShimConfig.OnAdoptionPreparationAbandoned` hook
- Let embedders choose how much of a re-adoption attempt is kept for that hook with `SessionShimReadoptionPolicy.AbandonedPreparationReserve`; leaving it zero keeps a quarter of the attempt, at most two seconds
- Hold released sessions for a session setup that an embedder installs after the daemon has started. The embedder announces it with `Options.SessionShimPendingSetup` and calls `AbandonSessionShimSetup` when none will follow. The hold survives failed installs and has an upper limit, ten minutes by default
- Say why a session ended that was only held: `SessionShimTerminalEvidence.EndReason` and the `ended` list in the session-shim diagnostics
- Let embedders decide whether a failed install is tried again within the call with `SessionShimConfig.RetryInstallFailure`
- `host install --process-priority interactive` runs the daemon and every process it spawns at the normal priority of an application. On macOS the launchd job gets `ProcessType=Interactive`; without it launchd runs the daemon and its sessions at utility CPU priority with throttled disk I/O. On Linux the default unit already has the normal priority, so the mode writes the same unit. `host status` recognizes the mode. The `default` service definition is unchanged; its help text now says that it is a reduced priority on macOS.

### Fixes

- Repeat a Claude session's model, effort, appended instructions and working directories in its follow-up turns. By itself the CLI drops the effort and the directories at once, and the model and the instructions after it compacts the conversation
- Keep a Claude session's limits in its follow-up turns: its allowed and disallowed tools, turn cap and MCP configuration now go to every process of the session. A follow-up turn that cannot repeat them is refused
- Keep the MCP servers of the host user's own Claude settings out of every Claude session that has tool limits, also when the session has no MCP server of its own
- A session that its shim ended without the daemon seeing it, for example at the orphan deadline after a lost connection, can be resumed. The daemon kept counting it as running until its next restart and refused with `predecessor_running`. It now drops the session's detail and credentials, and keeps its conversation, once the end is proven
- On macOS, `host install` says when it waits for the running daemon to stop. If it cannot load the new service definition, it says that the service is not loaded and prints the command to load it. It no longer reports success when launchd refuses because an operation is already in progress
- `host status` reads the daemon's process priority on macOS in every locale
- Keep one session's failed carrier activation from blocking every other session's re-adoption until a restart
- Keep one session that fails during a daemon's startup from ending every other session on the machine: it is quarantined or reconnected on its own, and an error that concerns all sessions is retried while they are held
- Renew the hold on released sessions while a slow startup pass is still adopting others
- Space a held session's re-adoptions at least one backoff apart, however the previous one ended
- Report a session's carrier as unbound from the moment its controller closes, and re-adopt a session whose committed adoption revision could not be retained
- A slow receiver no longer ends a live session. A heartbeat that was sent again because its receipt came late is answered twice, and the second receipt was taken for a protocol violation: the daemon dropped its connection to the session. A repeated receipt is now ignored; one for a heartbeat that was never sent is still refused
- Give each session one recovery owner: a failed rebind no longer leaves a session with nobody recovering it, and a successful one cancels a retry that was waiting. A rebind asked while an automatic attempt is running is now refused as in progress
- Dial a live session that stalled during startup once more, after every other session is answered, before quarantining it
- After losing the connection to a session's shim for any reason, the daemon connects again instead of leaving the session to end at its orphan deadline. It does not when the session has ended, when the shim's process is gone, or when another daemon has taken the session over
- Reconnect every session after all of an organization's connections drop at once: a session whose adoption was committed keeps it when the batch that follows is refused, so later batches no longer name an adoption the receiver has replaced
- Try a provider login check that got no answer again after a minute, up to three times in a row, instead of after five; a check that was answered, a rejected login included, keeps the five-minute interval
- Give a login check's provider process 30 seconds to start and answer, so a busy machine no longer reads as a login that does not answer, and never publish a Muse check that timed out as a rejected login
- Check each harness's logins independently, so a slow provider no longer delays the others, and never run two checks of one login at once
- Log a login check that got no answer: the harness, how long the check waited, and when the next try is
- Report a Codex login without a login file as not logged in and log it once until it changes, instead of warning about a missed answer at every check; a declared login home that does not exist is logged once too
- Let an on-demand scan take the result of a check of the same login that is already running, and never let a scan's check that got no answer clear a result that is still fresh
- Keep a declared login home's result while it is still fresh when a periodic check gets no answer, too
- Try a login that was verified before again every minute for as long as its checks get no answer, instead of only three times, and let the Codex usage read use the time the check has left instead of 3 seconds, so a busy machine is less likely to make a working login look unverified
- Name the cause when a login check gets no answer, as a fixed phrase without account data. A slow process listing no longer ends a Claude login or version check before its own limit, and a declared Claude login home keeps its result while it is still fresh when only the account name could not be read
- A stop of the daemon ends before launchd kills it. It waits up to 45 seconds for the sessions the daemon runs directly, then sends SIGTERM, gives them up to 10 seconds to record their final state, force-ends the rest, and only then exits. The daemon's HTTP API stays up for them until then. Before, a stop used the whole 60 seconds that launchd allows, so whether the sessions were told to stop was chance. `host stop` uses the same times, and its help states them. Sessions in their own shim process keep running, as before. For a long wait, run `host drain` first
- Several `launchd.Reload` or `host install` runs at the same time no longer wait a minute for each other's new job, or report that the service is not loaded although one of them has loaded it
- The launchd service definition asks for an exit timeout of 60 seconds instead of 630, which launchd cut to 60 anyway. Installed services need no reinstall
- A drain, an update or a restart preparation that arrives while the daemon stops is refused at once, and the answer says that the daemon is stopping (refusal cause `daemon_stopping` for the last two). Before, the request hung until the stop ended, and some callers only saw a dropped connection
- A stop no longer waits without limit for a session event that is still being recorded, and no longer reports an error because a helper process kept a finished session's output open
- Programs that embed the daemon can give `Server.StopDaemon` a deadline. The wait for running sessions is shortened to fit; the zero time keeps the usual times
- A second `Server.StopDaemon` call with an earlier deadline shortens a stop that is still waiting for sessions. It used to give up at its deadline while the first call went on waiting, so a program that then exited left its sessions no time to record their final state
- Programs that install a launchd service of their own can load it with `launchd.Reload`, which waits for the old job as `host install` does
- `host install` on macOS reports success only when launchd lists the service, also when launchd answers that it is "already" loaded

## v0.73.39 — 2026-12-20

### Chores

- Raise interactive websocket read limit and classify resume errors

## v0.73.37 — 2026-12-18

### Chores

- Bind shim incarnation IDs to kernel boots

## v0.73.36 — 2026-12-18

### Chores

- Resume an ended session's harness conversation as a successor
- Keep shim-held sessions alive while the successor waits for readiness
- Make successor-hold tests deterministic under load

## v0.73.35 — 2026-12-17

### Features

- Apply service speed on the claude and pi harnesses

### Fixes

- Drain never terminates sessions unless a deadline is requested

## v0.73.34 — 2026-12-17

### Features

- Carry a service-speed tier to the harness; apply it on codex

### Fixes

- Re-read the MCP gateway bearer file in interactive sessions
- Re-read the MCP gateway bearer file in headless sessions
- Keep re-adopted sessions on fresh runtime credentials
- Make base operating rules defer to role instructions

## v0.73.33 — 2026-12-15

### Fixes

- Security: bump golang.org/x/net to v0.64.0 (GO-2026-7051)
- Keep Codex quota identity paired with retained usage windows, and report a token-refresh failure as a failed auth check

## v0.73.32 — 2026-12-15

Tag not published (release signature check failed); superseded by v0.73.33.

### Fixes

- Security: bump golang.org/x/net to v0.64.0 (GO-2026-7051)
- Keep Codex quota identity paired with retained usage windows, and report a token-refresh failure as a failed auth check

## v0.73.31 — 2026-12-14

### Fixes

- Fail-closed interactive MCP readback for http_headers_helper_env_vars and inert unknown fields

## v0.73.30 — 2026-12-08

### Fixes

- Codex: read-only research sessions using the `donmai-read-shell` permission profile now also set `config.default_permissions = "donmai-read-shell"` on `thread/start` and `thread/resume`. Codex requires `default_permissions` whenever a config layer defines `[permissions]` profiles; omitting it let `thread/start` succeed via the request-level `permissions` field, then caused ChatGPT OAuth turns to fail workspace-requirements reload with `failed to load workspace requirements: invalid input parameter`. Launch-parameter rejections on `thread/start`, `thread/resume`, `turn/start`, and failed turns now also name the rejected launch parameter(s) in the session's terminal reason.

## v0.73.29 — 2026-12-05

### Chores

- Make the stalled-retry adoption test deterministic

## v0.73.28 — 2026-12-04

### Fixes

- Antigravity: the `/usage` JSON parser now reads the `command.data.groups[].buckets[]` usage envelope (`status: "SUCCESS"`, `command.name: "usage"`, `weekly` / `5h` / `five-hour` windows) alongside the existing top-level `quota` shape, tolerates leading non-JSON startup notices before the JSON object, and treats Unix epoch `reset_time` values (`1970-01-01T00:00:00Z`) on unused buckets as having no active reset instead of rejecting the bucket or emitting 1970. Separate model-group pools (such as `gemini` and `3p`) stay distinct in `Limits.Evidence` and are projected as separate `allowances` entries in the daemon's `subscription-login` observation report rather than collapsed together.
- A session on the Antigravity host sign-in that carries a provider policy block now passes the block's cell check when the block is for provider `google` and harness `antigravity`: the runner counts Google as the Antigravity harness's own company, as it already does for Gemini. Before, a launch with no endpoint binding could not establish its model company, so the runner refused every such launch as `provider-policy-invalid`. A block for another provider, another harness or another login type is still refused, and a bound endpoint's company still wins over the harness's own.
- Codex now counts a misspelled `Read` deny (`Read (x)`, `Read(x`, `Read*`, `read`, `READ`) as a `Read` deny, so beside a `Bash` deny it keeps the shell off instead of opening the read-only shell; a tool whose name only starts with `Read`, such as `ReadMcpResource`, is still another tool. Separately, on harnesses that enforce tool policy through the permission config instead of a flat deny list (Codex, Muse), the permission config now carries an interview session's tool denies (`AskUserQuestion`, `Write`, `Edit`, `Task`, `Bash`) on every translation path, from one definition, after the runner defaults, the work's own denies and any kit or skill denies. A human-controlled interview session, or one on a code-intelligence route other than native, had them only in its flat deny list. This changes no session's behaviour today: such a session is still refused before it starts, because its flat deny list cannot be delivered on those harnesses. It closes the case where the flat list would be dropped and the permission config would be the only enforcement.
- Codex: a read-only session whose lists also deny reading some paths (`Read(~/.ssh/**)`, `Read(/srv/**/.env*)`, ...) now keeps its read-only shell with those paths enforced, instead of losing the shell. v0.73.27 opened the read-only shell only when the deny list held no `Read` entry at all, so any path-scoped `Read` deny, such as a credential-path baseline, turned the shell off. Now, when a bare `Bash` deny meets lists that admit reading, every `Read(<path>)` deny is rendered into a Codex permission profile that extends `:read-only`, turns the network off and maps each path to `none`; thread/start, thread/resume and every turn/start select it with `permissions` instead of `sandbox` and `sandboxPolicy`. Paths keep the repository's path-rule meaning: `~/...` kept, `//...` and `/...` absolute, a relative path with `/` joined to the working directory, a relative path without `/` matched at any depth under it (`<cwd>/**/<glob>`), and each glob key paired with `<glob>/**` so a deny also covers what is beneath a matching directory. A `Read` deny the profile cannot express (a deny of every read, a misspelling, a pattern the repository's path rules reject such as `Read(][)`, a brace set, a character class, an escape, parentheses, a `**` inside a segment, `~user`, `:special`, a relative path without a working directory) still keeps the shell off. So does any `Read` path deny on a host other than macOS, where the profile's enforcement has not been checked yet, and the `Bash` line of the translation report names it. Sessions that do not get the read-only shell send exactly the parameters they sent before, and their path denies are still reported unsupported.

## v0.73.27 — 2026-12-03

### Features

- A control plane's `observations.policy` item for the Antigravity sign-in can carry `usageReadIntervalSeconds`, asking for a periodic sign-in and usage read. The longest value among the registrations that enable the item applies to the whole host; the host's `harness.antigravity.usageReadIntervalSeconds` can only slow it (the longer of the two) or switch it off (an explicit `0`). A value outside `0` or `300` to the maximum is treated as absent and logged, and the rest of the push applies. The value is persisted with the policy. A change never starts a read by itself: the next periodic read is one new interval after the daemon sees it, and the five-minute bound, the refusal record and a disabled item still hold. The local observation listing reports the interval in force and its source (`policy`, `host`, or empty) on the Antigravity item only, and `host observations` says it in plain words.

### Changes

- On a host where every registration has received an observations policy and none asks for an interval, `harness.antigravity.usageReadIntervalSeconds` alone no longer starts a periodic Antigravity read. A standalone host, or one with a registration that never received a policy, keeps the host value as before. `daemon.yaml` now keeps an explicit `usageReadIntervalSeconds: 0` when the daemon rewrites it: `AntigravityHarnessConfig.UsageReadIntervalSeconds` is now a pointer (`*int64`), a source-level change for programs that embed the daemon package.

### Fixes

- Read-only research sessions on Codex can read again. Since v0.73.18 a session whose tool lists deny `Bash` but allow reading had its Codex shell turned off, and Codex reads files only through its shell, so it could read nothing. A session whose lists deny `Bash`, deny no form of `Read`, and allow bare `Read` (or have no allow list, or allow `*`) now keeps the shell in a read-only sandbox with no network, whatever sandbox level it asked for. It works from local files only, because its shell has no network (no `gh`, no fetch); it can read any file the host user can read; it cannot write. Codex's requests to run a command outside the sandbox or to apply a patch are declined. The `tool_permission_translation` event lists the `Bash` deny as approximated, and the effective settings show shell on, sandbox read-only, network off. A session that denies any form of `Read`, or allows only a path-scoped `Read(...)`, `Grep` or `Glob`, still gets no shell.

## v0.73.26 — 2026-12-03

### Fixes

- **Upgrade note:** versions v0.72.68 through v0.73.25 could start a harness on Linux without the Landlock restriction; upgrade to v0.73.26.
- Stopping a launched session worker that was never adopted now waits for its whole process group to end, not only for the worker itself. A group member that ignores the termination signal is killed after the grace period instead of being left running while the stop reports success.
- On Linux, the confinement stage now holds one thread from its restriction through the exec of the harness. The restriction applies to the thread that makes it, and the exec could run on another thread, so a harness could occasionally start without its file rules or its signal and abstract-socket scopes.
- Setup no longer waits forever on `git remote get-url origin`, the command it uses to suggest a repository. The command now has a 10-second limit, runs with input closed and terminal prompts turned off, and is stopped together with any process it started when the limit passes. Setup then prints one line that says whether the command did not finish in time, git is not available, or there is no `origin` remote, suggests no repository, and goes on to the next question. A suggestion that is found is shown as before.
- On Linux, the confinement stage now checks, on the thread about to exec the harness, that its restriction is in force, instead of trusting the return value of the restriction call. It reads no_new_privs back and requires it set; on kernels with Landlock ABI 6 or later it also connects to an abstract unix socket it created before restricting itself and requires the kernel to refuse with EPERM. Any other result refuses the seat (`backend_absent`, exit code 2) and the harness does not start. The socket is close-on-exec and is closed before the exec, so the harness does not inherit it.

### Features

- The daemon observes the host's Antigravity sign-in like the other harness logins: a `subscription-login` item (harness `antigravity`, provider `google-antigravity`) read through the adapter's documented usage command in observations scans and when an Antigravity session starts, and periodically only when `harness.antigravity.usageReadIntervalSeconds` is set (no default interval; at least 300). One read runs at a time and at most one per five minutes; an account the program refuses is not read again, across restarts, until a person fixes it and runs `host observations --rescan --retry-refused` (the local scan request's new optional `retryRefused` field); a disabled item is never read. `harness.antigravity.binaryPath` names the program for the daemon's read and, through `DONMAI_ANTIGRAVITY_PROGRAM`, for every session's provider.

## v0.73.25 — 2026-12-03

### Chores

- Run the smoke suite in the merge queue against the queued commit
- Antigravity harness: refuse a resume the program ruled out without starting it again
- Activity rows carry a message-delivery notice's code and data
- Test RunUpdate installation through the real verifier with isolated trust
- Setup tells a native check that did not finish apart from a missing install, and retries it once
- Merge-queue smokes: the drift guard no longer reports a match as a miss

## v0.73.24 — 2026-12-03

### Features

- A launch can carry an optional `coordinationGuidance` block that the runner renders verbatim in the system prompt, after the operating rules and before the repository-specific and kit sections. An absent or empty block leaves the system prompt byte-identical. The block has no size limit and is never evaluated as a template. A launch with a receipted operational payload takes the block only from inside that payload.
- The token budget takes two optional settings from the session's stage budget: `cacheReadWeight` (default 0.1) and `cacheWriteWeight` (default 1.0), each from 0 to 100. The budget report states the weights used. A weight outside that range is rejected and its default stands.

### Changes

- Cache writes now count at full weight toward the token cap by default (`cacheWriteWeight` 1.0); they counted as nothing before, so an existing session that rebuilds its cache reaches the same cap sooner. Cache reads keep their default weight of 0.1 (`cacheReadWeight`).

### Fixes

- The model gateway no longer reports an abnormal model turn as a clean finish. A Chat Completions reply whose upstream finish reason is an error, unknown or missing is now served as a 502 error; a streamed one ends with an error object and `finish_reason: "error"`, on a chunk of its own after any content. A stream that stopped before any finish reason ends with a terminal whose message says the stream ended without a finish reason, so a client that retries transient stream drops retries it; an abnormal finish the upstream reported does not read as such a drop. A Responses reply with an error, unknown or missing finish is never `completed`: it is `failed` with an error object (or `response.failed` when streamed), or a 502 when the upstream reply cannot be represented. Finish values that OpenAI-compatible providers document are matched without regard to case and read as their documented class: for example `eos` as a stop, `model_length` as a length truncation, `sensitive` as a content filter. The raw value of an unrecognized finish is logged once per reply or stream.

## v0.73.23 — 2026-12-02

### Chores

- Harness adapters can drive agents over the Agent Client Protocol
- The Gemini loop runs the shared conformance suite and offers only tools it can run
- Attach access-program evidence to subscription-login observations

## v0.73.22 — 2026-12-02

### Chores

- Relicense under the Apache License, Version 2.0
- Adapters report cache writes per lifetime, and the opencode adapter reports cache use
- The live step heartbeat carries cache reads and both cache-write lifetimes

## v0.73.21 — 2026-12-01

### Features

- Attach access programs to selected-login quota probe

### Chores

- Encode public access-program evidence in subscription logins
- Report declared login slots in host scans

## v0.73.20 — 2026-11-30

### Fixes

- Mark Claude slot unknown when its identity read expires

## v0.73.19 — 2026-11-29

### Fixes

- Preserve an explicitly empty findings list in the posted turn manifest

## v0.73.18 — 2026-11-28

### Features

- Emit event model v2 plans, reasoning and progress ids
- Add gitignore-style path rules that fail closed
- Translation report and effective-settings echo

### Fixes

- Match tool-permission denies by their Claude meaning in the approval bridge
- Forward turn-result review findings to the control plane
- Readable file changes, moderation and tool results
- Enforce path-scoped Read/Edit/Write denies through toolpolicy
- Enforce Claude-grammar tool denies and allows through toolpolicy

### Chores

- Bump the actions group across 1 directory with 2 updates
- Single update origin with opt-in scheduled pull and link-time default
- Materialize negotiated documents in execution workarea
- Consume heartbeat update defaults below host-local configuration
- Add read-only catalog access-program probe
- Bound tool output the Gemini harness hands the model; keep the runner oversize warning for harness-bounded results
- Scan declared login homes and retain each result locally

## v0.73.17 — 2026-11-25

### Chores

- Add atomic managed update policy storage and validation
- Scope usage and status reads to one selected config home
- Bind the isolated quota probe to its selected login and deadline
- Wake idle hook-delivered interactive sessions; bound the MCP HTTP transport
- Verify long role delivery at the runner and harness boundary

## v0.73.16 — 2026-11-25

### Chores

- Report per-session chat readiness on the session status wire

## v0.73.15 — 2026-11-24

### Chores

- Preserve successful turn result when isolated config cleanup fails
- Pi handshake: retry one slow start, classify broken extensions

## v0.73.14 — 2026-11-24

### Features

- Expose a Go reader for replaying the current run’s local session journal and following live events.

## v0.73.13 — 2026-11-24

### Features

- Honour a profile-declared cyber access program per turn
- Shared tool presentation rules for every harness
- Normalized instructions, translation report, effective settings

### Fixes

- Keep a completed turn's result when MCP cleanup is contained

### Chores

- Preserve provider metering evidence for probed logins
- Auto-recovered session work
- Expose per-session chat readiness and prove hook delivery
- Harden transcript-tail redaction for failed sessions
- Report a failed turn's provider error instead of the last progress note

## v0.73.12 — 2026-11-23

### Chores

- The fast lane's `local-verify` status read-back now retries for about 35 seconds instead of reading the eventually consistent combined status once.

## v0.73.11 — 2026-11-21

### Features

- Handle event model v2 kinds

## v0.73.10 — 2026-11-21

### Features

- Event model v2 kinds and item ids

### Fixes

- Send reasoning effort as turn/start effort

### Chores

- Publish subscription plan definitions in capability catalog
- Withdraw the flat subscription plan catalog
- SubscriptionProviders catalog section

## v0.73.9 — 2026-11-16

### Fixes

- Fit the requested output into the context window

## v0.73.8 — 2026-11-15

### Features

- A work item can ask a human-controlled session to start in bypass permission mode with the optional `startPermissionMode` field. The only value is `"bypass"`. It is honoured only when the work item's `executionSecurity` section already stamps `toolApproval` at `"bypass"`: the Claude interactive lane then starts with `--permission-mode bypassPermissions` (it still passes `--allow-dangerously-skip-permissions`, so the operator can leave the mode), and the Muse interactive lane starts with `--approval-mode never`. Without the field, or under a stricter `toolApproval` level, or without the section, the session starts in the CLI default mode as before and the runner logs why at info level. Autonomous sessions are unchanged. The field is part of the operational payload and its digest; a work item without it projects and hashes exactly as before. The request is also bound into the prepared-harness authority digest when set; plans compiled without it keep their digest. Any other present value, including the empty string, is refused before spawn exactly as a malformed `executionSecurity` section is: `execution_security_unresolvable`, reported as a terminal session failure (failure mode `execution-security`, reason naming `startPermissionMode`) instead of being requeued. JSON `null` reads as absent.

## v0.73.7 — 2026-11-13

### Fixes

- A continue-mode turn that ends abnormally (the harness exits or is killed, reports a failed result, or ends on a provider or harness error) now records that cause as the terminal reason with its stable failure mode (`silent-exit`, `provider-error`) instead of the "continued pull request is still a draft" contract message, on every turn including continuation turns. The draft message is kept for a turn that completed normally and delivered no code. A continuation turn that dies after the continued pull request already carries the session's delivered code still completes, with the death recorded as a post-session warning.
- The runner truncates an oversized tool result around a marker before it retains or forwards it (audit log, activity stream, pull request scan), keeping the head and the tail; the seat keeps going and the session records a warning, and a turn that still dies names the oversize in its terminal reason. The bound applies to the runner's copy: the harness has already handed the full result to the model. The default is 256 KiB (`runner.DefaultMaxToolOutputBytes`); operators set `maxToolOutputBytes` in the daemon configuration (stated to each worker as `DONMAI_MAX_TOOL_OUTPUT_BYTES`, read by `agent run --max-tool-output-bytes`), and embedders set `runner.Options.MaxToolOutputBytes`.
- E2B template publisher: build `donmai-worker-node-pg` at 8 vCPU / 8 GiB instead of 16 GiB. The E2B account refuses any sandbox above 8192 MiB (`400: Memory can't be higher than 8192 MiB`), so the node-pg build has failed on every release since the template first shipped in v0.73.3, failing the publisher and the release train stages behind it. The memory request now comes from the repository variable `E2B_NODE_PG_MEMORY_MB` and defaults to 8192, so it can be raised without a code change once E2B lifts the account limit. Type checks in this template should use a 6 GiB heap (`NODE_OPTIONS=--max-old-space-size=6144`) instead of 12 GiB. The base and Go templates are unchanged.
- E2B node-pg template: the Postgres build-time smoke now passes on a builder that runs systemd. With the memory request accepted, the build failed next at `pg-start` with `Job for postgresql@17-main.service failed`: as root under systemd, `pg_ctlcluster 17 main start` hands the start to `systemctl`, and the server then refused to start as the unprivileged sandbox account because the default TLS key belongs to the `postgres` account. `pg-start` and the smoke's stop calls now pass `--skip-systemctl-redirect`, the cluster sets `ssl = off` (local trust connections only, as before) and its `start.conf` is `manual`, so systemd never starts the cluster at boot and `pg-start` stays the only way it comes up.

### Chores

- E2B template publisher: the `donmai-worker-node-pg` build and verification steps are now non-fatal. A release can ship without the node-pg template: the publisher run concludes success, and the release train continues, when only that template fails. The failure is not silent. The run carries a workflow warning annotation and a job summary line (`NOT PUBLISHED` or `FAILED VERIFICATION`) naming the failed step. Nothing consumes the template yet; anything that starts to must check the publisher summary for its release. The base and Go template steps stay fatal.

## v0.73.6 — 2026-11-12

### Features

- Add `runtime/depprep`, a session-independent entry point that prepares a plain checkout's dependencies through the kit dependency-store entries that select it. Any caller, including a non-agent executor in another Go module, calls `New(Config)` and `Prepare(ctx, Request)`. Without a keeper it runs a two-phase frozen install (fetch, then an offline install) into a per-run cache under the caller's scratch directory, with an environment built from nothing, install-time package code off unless a confiner is supplied, the 60-second online floor and 15-second reserve, and nine closed error codes. A leaf no entry selects returns `not_applicable` and runs nothing. The runner's own install is unchanged.
- Kit manifests (`api = "donmai.dev/v2"`) gain three dependency-store keys: `versions` (a semver range of package-manager versions an entry covers), `[provide.dependency_store.no_code] env` (settings that make every phase run no package code) and `[provide.dependency_store.credentials] config_env` (the variable that names the per-run credential file). A kit may now declare one manager more than once when the `versions` ranges are disjoint, for example pnpm `>=9 <10` and `>=10 <11`; overlapping ranges within a kit are a validation error, and across kits they conflict unless the composition lock selects one. Composition now keys entries by manager and range, and carries each installed kit package's verified root so a package-owned path resolves against it. Daemons built before this change reject a manifest carrying the new keys.
- The daemon's kit registry is now an entry source for `runtime/depprep` (`KitRegistry.Entries`). For a checkout it returns the dependency-store entries of every enabled kit that supports the host OS and declares an entry whose lockfiles the checkout holds, whether or not the kit's detect rules match, so a plain JavaScript repository with `package.json` and `pnpm-lock.yaml` and no `tsconfig.json` gets the TypeScript kit's pnpm entries. The registry selects nothing: `Prepare` picks the manager (the leaf's `packageManager` decides within an ecosystem) and then the entry whose `versions` range covers the pinned version, or the version the entry's version command reports, or fails with `toolchain_mismatch`. Manifest validation and selection now share one `versions` range grammar, in which a pre-release belongs to its release line (`10.0.0-rc.1` is covered by `>=10 <11`, not by `>=9 <10`) and npm x-ranges (`9.x`, `*`) are accepted.

### Fixes

- Raise the Go toolchain to 1.26.11, which fixes GO-2026-6859 (HTTP/1 server crash from a `MaxBytesReader` header race in `net/http`); the `Go vuln scan` check passes again. Toolchain pins in `go.mod`, the Makefile, the signing-integration workflow, the worker, E2B and upgrade-acceptance images, and the contributor docs move together.
- Kit hooks: a relative `post_acquire` or `pre_release` path (a single token with a path separator, such as `bin/setup.sh`) now runs the file inside the kit's verified package, never the repository's file of that name. Before, `sh -c bin/setup.sh` ran in the repository worktree: a repository without that file failed provisioning, and a repository with one had its own script run in the kit's name. An absolute path, a path that escapes the package (`..` or a symlink), a missing file, or a relative path in a manifest with no verified package root (a flat, non-package kit) is refused at composition with `ErrHookPathInvalid`. Inline shell text (a command with arguments, `make setup`, `npm ci`, a bare word with no separator) is unchanged and still runs in the repository. A kit that relied on a hook naming the repository's own script must use inline text such as `sh ./bin/setup.sh`, or ship the script in its package.

## v0.73.5 — 2026-11-11

### Chores

- Allow redelivery to replace a never-spawned preflight receipt

## v0.73.4 — 2026-11-10

### Features

- Add `host doctor temp`: reports the user temp folder by producer (donmai artefacts, codex homes, donmai caches, shared tool caches) with sampled counts and sizes, flat-directory warnings and a boot-cleanup estimate; `--fix` removes donmai artefacts whose owner is gone, and `--fix --include-tool-caches` removes shared tool caches after confirmation with no seat running. The report and fix are a Go API (`tempdoctor`) an embedding product can wrap.
- Record the owning process in the name of every temp artefact probes, harness sessions and the runner create, and reclaim them at daemon start and hourly once the owner is gone.

### Fixes

- Reclaim codex homes that no codex process ever used once their owner is confirmed dead, instead of holding them for the 24-hour unverified floor.

## v0.73.3 — 2026-11-06

### Chores

- Report applied reasoning effort after successful turn admission
- Add node-pg E2B worker template with pnpm, Postgres 17 and pgvector
- Archive bounded redacted failed-session transcript tails

## v0.73.2 — 2026-11-05

### Fixes

- Report uncached input tokens at the harness boundary

### Chores

- Bump golang.org/x/tools
- Preserve explicit reasoning tiers and refuse unsupported values
- Bump the actions group across 1 directory with 2 updates
- Surface record-only approval-review and branch-change observations
- Make failed dependency preparation an explicit recovery handoff
- Bump VT evaluation spike to Ghostty v1.4.0

## v0.73.1 — 2026-11-04

### Features

- Deliver card skills natively to Codex through the session's private Codex home, confirmed by the app-server's skill listing before the thread starts, with a prompt fallback for any skill it does not confirm
- `host watch` names the dispatched card on a running session card: the work line reads `<repo> · <stage> · <role> (<card handle>)` when the work item names a card, the handle is sanitised and bounded like the stage text, the `/` filter matches it, and sessions without a card render unchanged

### Fixes

- Record the Codex headless working directory as an untrusted project, so a repository's Codex project config no longer reaches the thread

## v0.73.0 — 2026-11-03

### Features

- Wire 1.0: stages, cards and native skills on the runner

### Chores

- Cover remaining host notifications with record-only mappings

## v0.72.96 — 2026-11-03

### Chores

- Carry dispatch trace context through runner posters and relay attach
- Harden scan and release compiler gates
- Carry adapter-applied effort through the activity transport
- Capture bounded safe request-shape diagnostics for failed first turns
- Report applied effort from final headless launch configuration

## v0.72.95 — 2026-11-01

### Chores

- Define workarea writer quiescence across disposition and archive
- Stream Muse intermediate output and refresh wire schema
- Consume consented host upgrade requests through the existing updater
- Session proxy-first, env key ignored in session
- Make merge-group flake handling explicit and testable

## v0.72.94 — 2026-10-31

### Fixes

- Admit the canonical Muse harness selector

### Chores

- Preserve terminal evidence for failed and stopped sessions
- Show terminal diagnostics in session detail output
- Add Go toolchain E2B worker template at 4 vCPU / 8 GiB
- Add guarded repair for legacy acquisition-store identity drift
- Carry structured headless failure evidence to terminal status
- Expose Pi transcripts to failed-session evidence archiving
- Harden blocked classification against narrative pull request URLs
- Add dismissible contextual host watch help overlay
- Add mouse selection and detail navigation to host watch

## v0.72.93 — 2026-10-27

### Chores

- Host watch authenticated lifecycle actions with stop confirmation
- Capture terminal transcript descriptors from stopped session handle
- Nudge once when a development turn ends on a narration-only message
- Render host watch capacity strip, shared status roles, and attach hint
- Add deterministic Host Watch card filtering
- Carry optional park reason through session detail JSON
- Raise Go toolchain to 1.26.10 and x/net to v0.60.0

## v0.72.92 — 2026-10-27

### Chores

- Define and enforce engine-control child-env deny policy
- Emit typed subscription-window exhaustion claim refusal
- Tolerate volume device renumber in workarea acquisition-store identity
- Define a secret-free execution-event journal health snapshot

## v0.72.91 — 2026-10-26

### Chores

- Claude sessions report compactions, re-inject launch context, disable host-local auto memory
- Add explicit unlimited stage duration contract (-1 lifts stage cap under the safety ceiling)
- Backstop: 261c3950-c73c-4f3a-8bf9-cfa7bc9f9790
- Pin preflight registration requests to accepted contract version
- Add typed Agent Card discovery failure
- Recover stale snapshots without blocking claims
- Record explicit-base launch SHA through runner to status
- Consume typed pre-execution refusal evidence fail closed

## v0.72.90 — 2026-10-25

### Chores

- Define and strictly validate the versioned inference-usage atom on llm_call
- Define and generate the evidence-backed harness capability matrix v2
- Publish Claude interactive statusline USD as live cost-only usage
- Compile authority-bound native code-intelligence realization facts

## v0.72.89 — 2026-10-24

### Chores

- Host watch: render typed summaries for model calls and context notices
- Host watch: name sessions by display handle
- Prove registration-token rotations before adopting them
- Re-land failed-session checkpoints with secret filtering
- Record Linux process start time as Unix nanoseconds
- Report a degraded seat boundary below the scope-layer floor
- Interactive Pi host-owned applied-receipt claim channel
- Hold healthy harnesses through control-plane outages instead of reaping on silence
- Add explicit endpoint protocol selection with an OpenAI qualified manifest
- Complete the Responses gateway surface: codec, native upstream and per-surface isolation
- Export daemon quota snapshot and quota-probe binary resolver for embedders
- Thread the dispatch-target span-ingest capability from poll item to runner

## v0.72.88 — 2026-10-23

### Chores

- Wire top-level poll duration into the stage budget
- Map the full reasoning-effort ladder and refuse unknown values
- Bump the go-minor-patch group with 11 updates
- Bump the actions group across 1 directory with 9 updates
- Pre-trusted harness hooks for activity telemetry
- Measure the upstream snapshot-authority build lane; keep HOLD verdict
- Harden default-on provider routing gate and its tests
- Executor-owned per-session scratch directories
- Persist the filtered reconcile set so stale catalog rows drop from disk
- Accept custom work type names; template, model-access keys and routing reward follow the role
- Lint on the release toolchain floor; bound the darwin rename descriptor

## v0.72.87 — 2026-10-22

### Fixes

- Terminal workarea archive release no longer fails on Linux with `committed archive size mismatch` and leaves the lease release-pending. The post-commit re-read, the idempotent retry over an existing archive, and session-root restore compared the tree's allocated blocks with the size sampled at commit, and allocation can change after commit without any byte changing (delayed allocation, preallocation). Integrity is now proved by the tree digest alone, which covers every entry's path, mode, size and content, so a truncated or rewritten archive is still refused. The manifest `sizeBytes` remains disk accounting.

## v0.72.86 — 2026-10-22

### Features

- `linear list-issues` defaults to the slim row (id, title, status, project, sortOrder, parent, labels) at page size 50, with `--fields a,b` and `--full` opting into more, and `linear get-issue` takes `--fields`. The output envelope echoes the effective field set. Retry-After backoff on rate-limited (429) and temporarily unavailable (503) responses now sleeps at least the server-supplied delay, plus bounded upward jitter, at most twice, before exiting with the preserved upstream error. `--full` and `--fields` cannot be combined.

## v0.72.85 — 2026-10-22

### Chores

- Advance interactive step to stopped on pre-PTY failures
- Pin invalid-byte replacement in TOML launch-string tests
- Bundle the gated consumer with its carrier-installed latch
- Pin isolated fixture for pi live-binary adaptation probes
- Expose committed workarea archive identity to recovery clients
- Scope session pattern kills to the session worktree and process group
- Runner posts current-step status beacons to the session progress endpoint
- Pin the agent-run wiring for the interactive Muse terminal mode
- Export Go module cache to seats; record preparation time on the session result
- Keep archive release retries and workarea restore idempotent

## v0.72.84 — 2026-10-22

### Chores

- Fix ETXTBSY flakes from executing freshly written test fixtures
- Session shim: a lineage held past the re-adoption window continues instead of withdrawing

## v0.72.83 — 2026-10-21

### Chores

- Hold durable output batches on the adoption gate during re-adoption
- Report the host CLI login check on the heartbeat quota field
- Revert "Hold durable output batches on the adoption gate during re-adoption"
- Interactive terminal mode for the Muse harness
- Render stream progress as an in-place indicator, not lines
- Hold durable output batches on carrier install during re-adoption
- Pin role forwarding at every completion decision point
- Target session backstop push-back at the configured repository
- End option parsing before the positional PTY seed prompt
- Report the serving provider and attempts per model call
- Refuse gateway pi sessions with no configured context window
- Harden keeper mirror store: poison refusal, credential-free argv, cross-process locks and leases
- Linux seat refusal proof for pi harness under mount-namespace backend
- Runner asks the platform for the provider by default
- Advance interactive session lifecycle past spawning
- Encode interactive launch strings as valid TOML basic strings
- Provision live-binary adaptation probes for the pi harness
- Render the tool lookup cache as an exact file allow
- Harden restore ledger sidecars against symlink redirection
- Print prompt refusal code, reason and next step instead of bare conflict
- Runner defers failure-side tracker transition for retry-eligible attempts
- Clamp dispatched budget durations through one shared helper
- Cap proactive token-refresh waits and gate refresh on wall-clock expiry
- Name the lock-refresh status in lost-ownership results; count step-heartbeat auth rejections
- Tick the hanging-CLI heartbeat once before forking the helper

## v0.72.82 — 2026-10-19

### Features

- Honor roles for custom work completion

### Chores

- Name the loopback live proof as the write-proxy check in its comment
- Add three showcase workflow examples and script recordings
- Bound consecutive pi output-limit turns
- Redact commit identity diagnostics and verify brand rejection
- Add structured tracker list filters and archive options
- Surface Codex diagnostics in session activity
- Spike alternate snapshot authority behind the terminal seam
- Default PTY children to a UTF-8 locale when none is set

## v0.72.81 — 2026-10-18

### Chores

- Preserve failed session work on reserved remote refs
- Revert "Preserve failed session work on reserved remote refs"

## v0.72.80 — 2026-10-17

### Fixes

- Emit per-step token usage and cost deltas

### Chores

- Add clone commit co-author hook
- Score routing rewards by session work type
- Stream live conversation events from interactive harness transcripts

## v0.72.79 — 2026-10-16

### Fixes

- Expose nullable issue estimates
- Add attribution trailers to backstop commits

## v0.72.78 — 2026-10-15

### Chores

- Declare interactive native tool-policy delivery for the claude harness
- Seeded-trust hardening: crash sweep, lock interop, pi/codex checks, live-CLI smoke
- Backstop: b257b597-8def-4587-8ad5-f8528d3b46a1
- Serve harness: inline MCP grant policy, approval decline path, read-only proof, usage and auth typing
- Revert the pre-spawn execution security report gate until the controller accepts it

## v0.72.77 — 2026-10-15

### Chores

- Constrain repository dependency preparation before spawn
- Runner submits its execution security report before spawn and waits for acceptance
- Gateway Responses inbound surface for interactive code-backed sessions
- Serve every post-loss retry from the adoption interposer

## v0.72.76 — 2026-10-15

### Chores

- Map Codex app-server notifications and guard protocol drift
- Use cumulative statusline cost for Claude session spend
- Derive subagent event capabilities from executed fixtures
- Preserve usage evidence across empty final results
- Test dependent git calls in a single pi response
- Preserve Linear proxy errors and bound Retry-After retries
- Carry optional commit co-author metadata through session contracts
- Confine the serve harness, add its host-session matrix cells, map the effort ladder
- Forward dispatch trace context in session heartbeats
- Refuse multiline retired config values before line deletion
- Include redacted output tails in interactive PTY failures
- Forward dispatch trace context in activity and token-delta posts
- Own the harness resume token; restore as a state machine that never silently starts fresh
- Stabilize parallel harness readiness under spawn churn
- Add opt-in anonymous weekly usage count at host setup

## v0.72.75 — 2026-10-14

### Features

- `linear create-issue` accepts `--assignee <user ID|name|email|me>` and `--priority 0-4`, and `linear update-issue` accepts the same `--assignee` spellings with `--assignee null` clearing the assignment. Assignee names, emails, and `me` resolve through the configured transport (direct API key or hosted proxy) and unknown values fail before any mutation runs.

## v0.72.74 — 2026-10-13

### Chores

- Pin provider routing env after repo config; clean up seeded trust at session end
- Rename systemd unit to brand-neutral default with in-place migration
- Terminal outbox hardening: resume-stable key, prune, quarantine, local delivery, exactly-once
- Upgrade acceptance follow-ups: live halves, posture stale check, wider triggers, worktree image
- Stop finished seat scopes at disposal; monotonic launch epochs; pre-spawn bus check; batched read-back
- Three-axis seat state in heartbeats and terminal receipts
- Harness context and compaction notices feed the usage series
- Carry session identity on adopted and quarantined shim handles; dedupe the session list by id
- Add MSP harness over serve host (generated types, session and turn lifecycle, event mapping)
- Keep the fake scope binary from writing .tmp into the package directory

## v0.72.73 — 2026-10-12

### Chores

- Report host interactive token totals from the native session file at exit
- Seed workspace trust and route gateway bearer for unattended interactive sessions
- Stop the service-mode first-run wizard from crash-looping fresh hosts
- Wire the per-host repository keeper into the daemon
- Probe that the shim's transient scope is creatable; surface scope failures

## v0.72.72 — 2026-10-11

### Features

- `agent run` no longer preserves a failed session's worktree by default: once the rescue has archived the session's unpublished work as a patch, the worktree is torn down, so disk use stays bounded to live sessions. Operators who need failed worktrees on disk for post-mortem recovery can opt back in with `keepFailedWorktrees: true` in the daemon configuration (or `--preserve-worktree` for one worker); successful sessions are still always torn down. Sessions without a repository have no checkout for the rescue to archive, so their worktrees are torn down with nothing preserved — opt back in to keep them.
- Workarea archives skip regenerable dependency and build-output directories (`node_modules`, `.next`, `dist`, `target`) at capture time, but only when the enclosing checkout ignores them and they hold no tracked files: tracked source, uncommitted source and git metadata are always copied. The skipped paths are recorded on the archive manifest's `excluded` list (visible on the inspect surface), and the archive digest and size cover the filtered tree.

## v0.72.71 — 2026-10-09

### Features

- The claude harness attests the `session-root-v1` multi-repository workarea protocol for declarations whose repositories are all mutable. Every declared mutable repository path is granted as an additional directory (`--add-dir`), session working directory first, in headless and interactive sessions alike, so the agent can work in each writable repository while its working directory stays the selected one. A declaration that carries a read-only repository is still refused on this harness. Interactive claude sessions now pass `--add-dir <working directory>` as headless sessions already did, with or without a declaration.

### Fixes

- Admission checks every entry of a repository declaration, not only the singular repository: each declared source must be a repository configured for the session's own project, and that project must be enabled on this machine. An entry that is unconfigured, configured only for another project, or configured for a project this machine has not enabled is refused, as are a bare repository name and a project id given as a declared source.
- The daemon's project matcher no longer matches a repository by suffix across hosts or paths: `https://elsewhere.example/x/github.com/acme/web` no longer matches a project configured as `github.com/acme/web`. The same repository in another spelling (scheme, user, `.git` suffix, letter case, scp-style ssh, `owner/name`) still matches, and a project id or a bare repository name still routes the singular repository field.

## v0.72.70 — 2026-10-09

### Features

- `host watch` is redesigned. Every session card has the same width and height (issue and title, project and work type, model and harness, state with elapsed time plus turns and cost when reported, and the last activity), so columns align at any terminal width; unreported values read unknown, never zero. Selection keeps the selected card in place, the header shows the host's occupied and total session slots, and enter opens a detail pane with the session's full identity, freshness and paths (esc returns to the stream). Data that existed but showed as missing is now filled in: tail catch-up reads every session each tick, a quiet run's last activity comes from its journal, elapsed time falls back to the admission time, and the session list carries the issue identifier.
- The session shim splits into a transport-neutral core with a headless profile: a headless entry supervises an already-running runner process with no PTY, its records carry workload `headless` at schema 2 while interactive records stay byte-identical, and its tombstone records the headless exit. The launch contract's process epoch now advances past prior incarnations, and a start whose record publish fails returns instead of waiting on a serve loop that never started.
- The conformance suite gains a history-loaded resume check, and the generated matrix a computed resume qualification per harvested adapter version.

### Fixes

- `host watch` scoped to the current repository shows its sessions again: clone URLs (HTTPS or SSH, with or without `.git`, any case) and the `owner/name` scope derived from the working directory are normalized to the same form before they are compared. `--all` still shows every session on the host.
- Seat confinement on macOS names every read operation in composer read denies, so a denied path nested inside the writable set stays unreadable. The confinement profile version moves on, so a record taken under the old profile reads as stale.
- Seat confinement denies the daemon's control token at the path the daemon actually uses when the token-file override is set: the daemon states the kernel-resolved token path on each session's detail and the worker passes it to the confinement spec, instead of resolving it from an environment variable spawned workers never receive.

### Chores

- Retire the dead per-repository clone override: `cloneStrategy` is no longer written and is ignored on load with one deprecation warning, and `project allow --clone-strategy` is a hidden no-op until its removal in v0.73.0.
- Stabilize the wake harness and three gate flakes.

## v0.72.69 — 2026-10-08

### Features

- The viewer sanitizer offers OSC 52 clipboard sets to viewers through a new `Options.OnClipboard` hook, so a viewer can put a copied selection on its own clipboard under its own policy, for example behind a copy preview. The sanitized stream is unchanged and still strips every OSC 52. Queries, clears, unknown selection targets, invalid base64 or UTF-8 and control-only texts are never offered, control characters other than tab and line breaks are removed, and one trailing line break is dropped. `DecodeClipboardSet` and `ClipboardSequence` are exported for viewers.
- `host watch` redesign. Session cards are five rows in one fixed order: issue id and title, project (repository) and work type, model and harness, state with elapsed time (plus turns and cost when the harness reports them), and the age and text of the last activity. Every card in the grid has the same width, derived from the terminal width only, and the same height, so columns line up at any width; text is measured and truncated in terminal cells, including wide characters and emoji. Selection uses a heavy frame and a `▸` marker in a reserved cell, so the selected card never moves. Each pane keeps the rows its split allocates, so the stream boundary and the help row stay put when the grid is sparse. `enter` swaps the stream for the selected session's full detail (every identity axis, freshness signal and path) and `esc` returns. The header adds the host's occupied/total session slots.
- The runner records the dispatched issue title in `state.json` (`issueTitle`) so local readers can show it.

### Fixes

- A session's terminal title no longer leaks into the prompt line of attached viewers. The sanitizer keeps a UTF-8 continuation byte inside an OSC, DCS, APC, PM or SOS string as payload instead of reading it as a string terminator, so a title such as Claude Code's `✳ <session name>` stays a title instead of being drawn as text where the cursor sits.
- The sanitizer is hardened against encoded C1 controls: C1 controls encoded as UTF-8 are stripped in ground state, as raw C1 controls already were, and the strings it passes are re-emitted in 7-bit form so a UTF-8 terminal always closes them.
- The sanitizer strips modes and queries that make a viewer's terminal write input on its own: enabling in-band resize (`?2048`) or colour-scheme (`?2031`) reports, the DEC locator sequences, the kitty keyboard and modifier-options queries, XTGETTCAP and every other non-Sixel DCS, S8C1T, and the DECREQTPARM, XTSMGRAPHICS, DECRQCRA, DECRQPSR, DECRQTSR and DECRQUPSS requests.
- `host watch` no longer shows sessions as "not reported" for seconds after attaching to a busy host: every session's journal is caught up each tail tick instead of one session's slice at a time.
- A quiet session's last-activity age comes from its run's journal modification time instead of reading "never" until its next event, and a session's age falls back to the daemon's admission time before the runner writes its start.
- An interactive session's journal, which holds only system notices, no longer reports a measured zero tool count.
- Plain `host watch` output (pipes, `--plain`) no longer carries a colored stream footer, and agent output is stripped of terminal escapes before it reaches the stream.

### Chores

- Deflake the failed-publication rollback heartbeat test under load.
- Bump the dev-only `source-map-js` dependency of the TypeScript credentials client to 1.2.2 (GHSA-68fv-2mgg-jv7q).

## v0.72.68 — 2026-10-08

### Features

- Publish subscription quota on the daemon heartbeat: a quota poller reads each installed harness's host login once per 5-minute interval (a short-lived codex app-server `account/rateLimits/read` with the host login projected, a short-lived claude `get_usage` control request with no model turn) into the per-account snapshot cache, and live sessions report their streamed rate-limit updates (codex `account/rateLimits/updated`, claude `rate_limit_event`) to `POST /api/daemon/sessions/<id>/usage`, where they merge by window id onto the probe snapshot. A worker authenticates its own session's update with the per-session credential stated in its spawn environment (or its attempt credential on a local runtime) — never the operator control token — so the update route stays closed to any caller that cannot name its session. The heartbeat `quota` field carries one entry per account with windows, each with an `authCheck` (`harness`, `ok`, `checkedAt`) stamped with the probe time. Only a read the harness answered records a verdict: the codex login refusal is the app-server's -32600 answer (a backend fetch failure records nothing), and the claude verdict comes from the host login check; a read that never reached the harness keeps the previous one.
- Linux seat confinement: a mount-namespace backend renders the seat boundary as a bubblewrap mount tree (a tmpfs root with read-only system binds, the session's writable set, and a fresh `/dev` and `/proc`) plus a Landlock stage that refuses reads outside the allowlist and TCP connects outside declared loopback ports. Each seat runs in its own PID namespace, so no outside process is visible to it and stopping the launcher stops every process inside. The backend needs bubblewrap, unprivileged user namespaces and Landlock ABI 2 or later; a host without them refuses the seat (`namespace_unavailable` or `backend_absent`) instead of running it unconfined.
- Per-seat CPU and memory budgets: `capacity.seatBudget: { cpus, memoryMb, ioWeight, mode }` in `daemon.yaml` divides host capacity across concurrent seats. On Linux each seat runs in a transient systemd scope (systemd 252 or newer) with a CPU quota and memory limit; on macOS seats carry worker-cap environment (`GOMAXPROCS` and the build-tool parallelism settings). Host status, session handles and session results report the budget as `enforced`, `best-effort` or `none`. Omitting the block leaves seats unchanged.
- Embedders can opt in to stalled-model-request retries (`runner.Options.ProviderStallTimeout`, off by default): when no model output follows a tool result within the window, the hung request is aborted and the turn retried with backoff, up to `ProviderStallRetries`, instead of the idle watchdog ending the seat as no-progress.

### Fixes

- Seat confinement denies seats the daemon control token on macOS and Linux: reads and writes of the token are refused, as is listing its directory, the state home and the directories between the state home and the work area.
- Harness child environments are built from an allowlist of process context (search path, home, scratch, locale, terminal, TLS trust paths and credential-free proxy settings) on both the headless and interactive lanes. Session credentials reach the harness through owner-only files in the session state root, removed at session end, and the worker drops its per-session read credential from its own environment once bootstrap succeeds.
- Credentials are redacted from unauthenticated control API responses: repository URLs on the stats, heartbeat, doctor, pool, workarea and session list routes, and on credential-free session-detail reads, are served without their userinfo. The session usage route checks the caller's credential before it looks up the session.
- A timed-out quota probe stops its whole process group, so a forked CLI child cannot outlive it.
- A transiently refused PTY start (`EPERM` or `EAGAIN` under heavy spawn load) is retried a bounded number of times instead of failing the spawn.

### Chores

- Deflake the durable output batch frame-age test and the shim-spawn tests: the frame-age bound is measured only over recorded output frames, and the shim-spawn harness no longer needs a shell binary.

## v0.72.67 — 2026-10-08

### Fixes

- Seat credentials are no longer passed on child process command lines. Fleet child workers receive the provisioning token through their environment, and the Claude MCP gateway header helper reads its fallback bearer from an owner-only file beside its config instead of carrying it in the helper text.
- When control auth is enforced, the daemon's control API now requires the control token to read session detail (`GET /api/daemon/sessions/<id>`); credentials are redacted from responses to callers without it. A spawned worker reads its own session's detail with a per-session read credential (`DONMAI_SESSION_READ_TOKEN`) that names only that session and carries no operator privilege.

### Chores

- Deflake the repeated ring-miss attach test: each bounce now waits for the replacement host leg to bind before injecting the next fault.

## v0.72.66 — 2026-10-07

### Features

- Add subscription quota window types, mappers and the per-account login check for the codex and claude harnesses (not yet published on the daemon heartbeat): shared window types with sparse merge in `agent`, app-server `account/rateLimits` mappers under the codex harness, and stream-json `rate_limit_event` mappers under the claude harness. The heartbeat gains an optional `quota` field backed by a per-account snapshot cache, but nothing fills the cache yet, so every beat still omits `quota`. Each entry will carry an `authCheck` (`harness`, `ok`, `checkedAt`) recording the latest login check for its harness, stamped with the probe time and omitted until a probe has run. Ported from the MIT-licensed t3code provider usage-limits modules; see the per-package LICENSE-t3code notes.
- Daemon service process-priority modes: `host install --process-priority default|background`. `background` runs the daemon and every process it spawns at the lowest CPU priority with throttled disk I/O (launchd `ProcessType=Background` with the low-priority I/O keys; systemd `Nice=19` with idle CPU and I/O scheduling); `default` leaves the service definition unchanged. An explicit mode is saved and kept by later installs that omit the flag, and `host status`, `GET /api/daemon/status` and `GET /api/daemon/doctor` report the mode the running daemon actually has. Existing installs are unchanged until `host install` is re-run.
- A run that ends on a provider error checkpoints its own work onto a dedicated `wip/<session-id>` branch without rewriting the session branch, and its terminal result is marked resumable with the checkpoint branch and head on the status wire. Nothing is pushed when the session left no work of its own or owes no commit.

### Fixes

- A run that continues an existing pull request no longer counts a second pull-request URL seen in tool output (for example `gh pr list`, or a sibling pull request quoted in review comments) as its reported pull request. A turn that stops early without new work now gets the continuation prompt instead of failing the delivery gate with "no new commit since dispatch".
- The continued pull-request delivery backstop is stricter: a continued pull request counts as delivered only when it gains a non-merge commit of the session's own outside the seat scratch set (`.agent`, `.pi`, `.scratch`), so a base-branch merge alone no longer passes, and a continued run that commits scratch paths fails while its pushed history is left for review. Seat scratch is also excluded from checkout-local `git status`.

## v0.72.65 — 2026-10-05

### Features

- Confine pi seat reads to the workarea on macOS: with `DONMAI_PI_CONFINEMENT_READ=workarea` the seat profile refuses file contents and directory listings outside the session, the runtime and toolchain paths, pi's install, git's user config and `DONMAI_PI_CONFINEMENT_READ_PATHS`, so a `find /` from a seat fails fast instead of walking the disk. The read scope denies file contents and extended attributes together (a compressed file keeps its contents in attributes) and keeps package data (`/opt/homebrew/var`, `/usr/local/var`) and terminal devices closed; the Xcode licence record and xcrun's lookup cache stay readable so `/usr/bin/git`, `cc` and cgo run. The self-test gains a read-scope pass (probe set v5); confined sessions also bind `GOPATH` and the pnpm store per session.
- Confined pi seats can run `pnpm install`: `XDG_RUNTIME_DIR` is bound to a per-session owner-only directory, where pnpm 12.8.2 and later keep the store lock (older pnpm 12 locks under `/tmp`, which confinement denies; run `brew upgrade pnpm`). Under the read scope seats also read `~/.npmrc` (secret-bearing: registry tokens) and pnpm's global config.
- A passing confinement self-test is cached under the host state home for 24 hours, keyed by backend and OS build, probe set, harness and worker executables and host directories, so later seats skip the ~14 s probe run.

## v0.72.64 — 2026-10-05

### Chores

- Carry pi and Claude cache tokens to the status post; keep Responses gateway pins injected

## v0.72.63 — 2026-10-05

### Chores

- Add review verdict instruction to QA prompt template
- Report running usage totals on the step heartbeat
- Enforce explicit zero sub-agent cap and count the Agent delegation tool
- Keep gateway Gemini slugs on the injected provider so effort applies
- Force Claude effort env only on stamped headless sessions
- Report the endpoint status, error code and reset time on a failed session
- Carry the delegating tool-call id on sub-agent events
- Agent run: jittered running-ack backoff, conflict-after-landing logging
- Route unlisted built-in model pins through the injected provider
- Deflake TestRun_StepHeartbeatsCarryNonDecreasingUsage under -race
- Pin the loopback deny over IPv6 and the hostname, deny the activity pasteboard service
- Let a refused founding declaration roll back so another composition can found
- Block host injected-provider key from session env; pin spec-key mirror
- Correct founding-refusal docs and cover refused-then-accepted plus other-org founding
- Stream interactive pi transcript turns and tool calls to the activity feed
- Runner continues a named pull request instead of opening a new one
- Pin keyless catalog-miss fallback through prepare with no injected key
- Emit typed sub-agent lifecycle events and spans for native delegation tools
- Check commit authors, committers and co-author trailers for leaks
- Use the bound base URL when it differs from the built-in provider URL
- Allow rotating the credential refresher registration token
- Carry cache-write and reasoning tokens in run cost and status post
- Install repository dependencies before agent spawn
- Detect diverged continued branch with a typed ancestry check
- Decode the stop pending reason string and report delivered stops cleanly
- Report session tool-call count on the terminal result
- Route gateway-bound Codex sessions through a private model-provider block
- Run pi shell and file-write tools one at a time
- Emit typed sub-agent lifecycle for native task delegations
- Keep work identifiers out of backstop surfaces in public repos
- Compare the gateway-projected env in the headless session check
- Route reasoning effort and cost by model family
- Document sequential overrides re-enabling narrowed built-in tools
- Scrub all tracker-id shapes from public recovery surfaces
- Confine pi seats in both spawn modes; relocate session state
- Fetch the continued branch by its full ref so a same-named tag cannot shadow it
- Refuse headless resume on a different gateway route
- Report real injected-provider cost from bound per-token prices

## v0.72.62 — 2026-10-04

### Fixes

- A declared read-only context repository that fails to clone no longer
  fails the session: it is skipped with a warning on the result, recorded in
  the workarea's durable declaration, and left out of the sandbox policy. A
  writable or selected repository that fails to clone still fails the
  session, and a cache seed that cannot be built falls back to unseeded
  clones (recording no seed on the workarea).
- `DONMAI_SIBLING_REPOS` entries become read-only context leaves under the
  session root on an executor that attests `session-root-v1` and
  `isolated-read-only-v1`, so a failed sibling clone is skipped and recorded
  like any context repository. Eligibility is exact: only a plain
  single-repository headless item with no base ref, pull request, cache
  seed, shared workarea, or full-access sandbox derives the declaration
  (a ref-bearing item still derives); anything else keeps the clone beside
  the session worktree, now bounded by a timeout and locked across
  processes. A work item that declares its own repositories ignores the
  variable, with a warning.

- A turn that ends on a progress note with the session's pull request still
  a draft is now continued instead of being recorded as passed; a rework run
  that continues an existing pull request counts as delivered only once the
  pull request gains a commit. A session still in either state when its
  continuations run out ends failed, its error naming "pull request still
  draft" or "no new commit". A verdict the agent gave in any turn still ends
  the session as before, so an intentional draft or a rework that needed no
  change is not second-guessed.
- Harnesses that cannot take follow-up prompts, and sessions with a negative
  continuation limit, now end not delivered right away when the turn's only
  result is a draft pull request or a rework pull request with no new commit,
  instead of completing.
- A turn that ends on a model provider error a retry cannot fix (marked not
  retryable, or a 4xx other than 408, 409 and 429) now ends at once with the
  error recorded, where the runner used to spend its bounded retries on it.
  Network errors, 408, 409, 429, 5xx and context-overflow errors keep their
  retries; a status is read only from structured fields or a strictly
  anchored text form, never from a port or a number in prose; and a verdict
  the turn gave before the error still decides the turn.
- Continuations for a draft pull request, or a rework with no new commit, now
  have their own bound (`TurnContinuationUndeliveredLimit`, default 10): a
  session that keeps working but neither pushes to its pull request nor marks
  it ready ends not delivered well before the overall ceiling. A turn that
  pushes a commit of the session's own to the pull request starts the count
  again, so a session that keeps pushing is never cut off by it. A rework
  counts as having a new commit only when the pull request's head is the
  session's own commit, not someone else's push.

## v0.72.61 — 2026-10-03

### Chores

- Default unrecognised effort level to the model default on Claude seats
- Preserve unknown top-level keys across daemon config writes
- Point no-PR steering nudge back at task PR-body and turn-result requirements
- Generate harness support page from live declarations

## v0.72.60 — 2026-10-02

### Fixes

- Interactive initial prompts up to 32 KiB now spawn on harnesses that
  carry the seed as a spawned argument instead of failing before start;
  harnesses that type the seed into the live terminal keep the 1,023-byte
  canonical-mode bound.

## v0.72.59 — 2026-10-02

### Fixes

- Honor caller cancellation when code-intelligence warm completion is also ready, while preserving the shared warm for other callers.
- Keep Git fetches outside worktree registration changes while allowing independent branch fetches to run concurrently.

## v0.72.58 — 2026-10-01

### Fixes

- Treat a tag as released when any duplicate run succeeded

### Chores

- Show agent cards and observed model identity separately
- Keep archive staging private and unify tracker operations
- Bound cancellation during owned Codex login cleanup
- Honor explicit zero session capacity

## v0.72.57 — 2026-09-30

### Fixes

- The session token budget is enforced during the run, not only when a turn
  ends. The runner meters the usage a harness reports for each model call as
  the call completes. At four fifths of `maxTokens` it asks the agent to wrap
  up (commit, push, open the pull request, write the turn result): mid-turn
  on a harness with a steer channel, otherwise as the next follow-up prompt.
  At the cap it stops the session at the next turn boundary, never cutting
  off a running tool call, and starts no further turn.
- A session whose pull request was verified and whose turn result passed
  before a budget cap stopped it ends `completed` with `budgetBreach` on the
  terminal status, instead of failing as `budget-exceeded`. A session that
  fails at a cap carries `budgetBreach` too.
- The reported cost counts every turn once. `inputTokens`, `outputTokens` and
  `totalCostUsd` on the terminal status come from the budget meter, including
  follow-up turns and the model calls of a turn stopped at the cap, so they
  equal `budgetReport.observedTokens`.

## v0.72.56 — 2026-09-30

### Fixes

- Refuse duplicate code-intelligence parameter keys before binding

### Chores

- Retire the retired CLI harness adapter
- Gate mutating host control routes behind a per-install bearer token
- Dispatch via native harness providers

## v0.72.55 — 2026-09-29

### Features

- Host watch uses a responsive session grid, a compact host header, and an
  adjustable card/stream split. Cards retain issue and project context,
  label session state and freshness, and keep overflow selection visible.
- Negotiated terminal continuation checkpoints preserve parser, screen, and
  history state for compatible viewers. The additive protocol carries bounded
  checkpoints and a contiguous output suffix; legacy viewers retain their
  existing output behavior.
- Linear label commands support native label groups, group membership, and
  single-select groups while preserving existing label identities.
- Linear comment reads include author identity and revision metadata, support
  selecting one comment, and require complete pagination. Hosted consumers can
  negotiate a strict no-fallback contract for these reads and label operations.

### Fixes

- Creating or reusing a Linear blocker verifies the directed blocking
  relation before reporting success. Relation and notice failures return
  contextual errors that preserve the completed steps.
- Publication inspection isolates Git from executable ambient configuration
  and checks both staged and unstaged changes before permitting cleanup.
  Uncertain or transformed workspaces are retained conservatively.
- Session commits preserve the configured author identity without appending
  issue identifiers.
- Host log following continues after reaching the current end of a file, so
  later records appear without restarting the command.
- Host setup and drain documentation describe configuration and resumable
  draining accurately. Embedded setup flows use the configured binary name.
- Turn continuations are bounded by progress instead of a fixed count. A
  turn is productive when it made at least one tool call; a productive turn
  resets the count, so an agent that ends its turns early with a plan
  sentence but keeps working between them is no longer failed after its
  third continuation. `Options.TurnContinuationLimit` (default 3) now bounds
  the consecutive continuation prompts whose turns made no tool call, and
  the new `Options.TurnContinuationCeiling` (default 50; negative removes
  it) bounds continuation prompts in total. The session's duration and token
  budgets still apply to every follow-up turn. Provider-error retries keep
  their total bound of `TurnContinuationLimit`. The exhaustion failure mode
  names the bound: `continuations-unproductive` or `continuations-ceiling`
  (replacing `continuations-exhausted`). `turnContinuations` on the terminal
  status adds `unproductive` (the streak at the end of the session) and
  `ceiling`.

### Chores

- The drift Action uses the verified v0.72.53 analyzer and an immutable
  v1.0.1 Action commit, enabling complete assessment of larger pull requests.
- Interactive readiness test failures include bounded terminal and process
  diagnostics without relaxing the existing readiness deadline.
- While the fast lane is on, `make ship` lands a change from a worktree on
  `main` as one commit. It runs the local gates, with the test suite in a
  Linux podman container (`make test-podman`) and the release contract tests
  whenever release-path files change. It then posts the `local-verify`
  attestation and fast-forwards `main`. It never tags or publishes.
- `make release` is the daily release train. When `main` has commits since
  the last tag, it:
  - prepares the CHANGELOG section;
  - lands that commit through the same gated, attested path;
  - tags it with a signed tag;
  - watches the release, worker-image and E2B runs and the Homebrew cask.

  It is non-interactive and safe to re-run after a failure. When there is
  nothing new, it checks that the latest release finished: its publisher
  runs, the GitHub release and the cask. It prints "nothing to release" only
  when they are all complete, and fails otherwise.
- Both commands require the organization `FAST_LANE` variable to be `on`, with
  no repository variable of that name. They read it again before `main` moves
  and before tagging. `DRY_RUN=1` previews either one without changing
  anything.

## v0.72.54 — 2026-09-28

### Fixes

- For work that owes a pull request, the runner accepts a pull request URL
  only after it verifies, with `git ls-remote` and the credential the session
  already pushes with, that the pull request is on the session's own
  repository and its head is the session branch or the checkout's HEAD. A URL
  that merely appears in the conversation, such as an example quoted in the
  task prompt, no longer ends the session as completed with the "open a pull
  request" nudge and the backstop skipped. The GitHub CLI is not needed;
  https, credential-bearing https, `ssh://` and scp-like remotes are all
  recognised, and a pull request head that lags a push is re-read on the next
  check instead of being refused for good.
- A turn that ends before the work is done gets follow-up turns. A clean turn
  end with no turn-result manifest, no verified pull request and no verdict
  gets a short "continue the task" prompt; a turn that ended on a model
  provider error is retried after a short wait instead of being nudged. A
  blocked or failed verdict is never continued. Each count is bounded by
  `Options.TurnContinuationLimit` (default 3; a negative value keeps the
  single nudge). A turn still unfinished at the bound fails the session as
  `continuations-exhausted` or `provider-error`, with the count in the error;
  on an exhausted continuation limit the backstop still makes its
  open-pull-request attempt. The counts are reported as `turnContinuations`
  on the terminal status. The pi harness now reports an assistant message
  that ended with stop reason `error` as a provider-error observation.
- Before teardown, the runner archives work that no remote holds
  (uncommitted and untracked changes and unpushed commits in each mutable
  checkout) as a patch plus a JSON sidecar under `Options.RescueDir` (default:
  a `rescue` directory beside the worktree parent), and the log names the
  file. The patch must reproduce the working tree when applied to its base;
  when it cannot be written or proven, the workarea is kept instead of
  deleted. A session keeps its newest 5 archives, and other sessions'
  archives are never pruned.

## v0.72.53 — 2026-09-28

### Fixes

- Native architecture assessment fetches paginated file metadata when a pull
  request exceeds the file list returned by `gh pr view`. Strict assessments
  still reject missing pages, duplicate paths, and incomplete patches instead
  of reporting a clean result.

### Chores

- Release tags can be pinned to one dedicated tagging identity. With the
  `RELEASE_TAG_CREATOR`, `RELEASE_TAGGER_EMAIL`, and `RELEASE_TAG_SIGNERS`
  variables set, the release, worker-image, and E2B publishers accept only a
  tag signed by a pinned SSH key under the pinned tagger email, in addition to
  GitHub's own signature verification. Unset pins keep the current policy.
- The release workflow has a switchable fast lane. When the `FAST_LANE`
  variable is `on` and the tagged commit carries a successful `local-verify`
  status, the remote smoke re-run is skipped; every signing, notarization,
  provenance, and publication step still runs.

## v0.72.52 — 2026-09-28

### Fixes

- An environment-only `DONMAI_KIT_TRUST_MODE=permissive` now warns and keeps
  the default signature gate. To deliberately allow unsigned kits, configure
  `trust.mode: permissive` in `daemon.yaml` or use the audited
  `kit install --allow-unsigned` override for a single installation. Explicit
  YAML policy continues to take precedence over the environment.
- Linear issue updates include the resulting priority in their output,
  including an explicit zero returned by the tracker.

### Chores

- Pull requests that change release packaging run the hermetic signing
  integration with the same pinned GoReleaser version used for releases.

## v0.72.51 — 2026-09-28

### Features

- The runner reads the session's stamped execution-security levels
  (`executionSecurity` on queued work: `version`, `levels`, `sources`, the
  `sha256:` digest of the canonical levels, and optional `parentSessionId`,
  `rulesetRevision` and `resolvedAt`) with a closed decoder on every lane. It
  verifies the digest, binds the stamp into the prepared-harness authority
  digest, renders the levels per exact harness and session mode, and refuses
  before any side effect what a harness cannot render
  (`execution_security_unrenderable`) or a malformed or null stamp
  (`execution_security_unresolvable`). Such a refusal is reported as a
  terminal failure (`failureMode: execution-security`) carrying a typed
  `executionSecurityRefusal`; the work is NACKed back onto the queue only
  when that terminal report cannot be delivered. Stamped work records, per
  dimension, the level achieved, its enforcing layers and the tool and
  network deny-baseline status; work without the section produces exactly
  the plans and receipts it did before. Every harness renders index 0 only
  for now.
- Registration publishes the host's `executionSecurityEnforcement`
  attestation (index 0 on every substrate dimension unless the embedder
  attests more), on every registration path.
- Reasoning effort accepts `max` above `xhigh`. Each session records the
  effort it was spawned with, once, before any turn output: an activity
  context marker (`contextKey: reasoningEffort`, whose value is the level,
  `not-configured` or `unrecognized`) and `reasoningEffort` in `state.json`.

### Fixes

- The runner no longer imposes a hardcoded headless allow list when no allow
  list is configured; configured lists and the always-on deny entries still
  apply, as do the built-in destructive-command denies. gemini-direct still
  offers its full native tool set when no allow list bounds it.
- Registrations no longer advertise a `sandbox` capability unless an
  isolation boundary is attested; an embedder-supplied `sandbox` tag is
  dropped otherwise.
- A configured reasoning effort reaches the model unchanged on every harness
  and session mode, and no harness picks a level when none is configured.
  pi ran `xhigh` at `high` and dropped `max` to its own `medium` default; it
  now sends both as configured, and on Chat Completions sends no reasoning
  effort when none is configured. Claude and Codex interactive sessions now pass the effort.
  Every Claude spawn fixes `CLAUDE_CODE_EFFORT_LEVEL` to the configured
  level, or `auto` when none is configured, so a saved user setting or an
  inherited variable no longer overrides it. gemini maps `max` to the model
  family's highest level or budget instead of the medium default. A model profile without a `mode` keeps
  the resolved profile's effort.
- The runner resolves the turn verdict again after every follow-up turn,
  whether steering or memory inject. A turn-result manifest written during
  the follow-up now supplies the verdict and summary; before, it was ignored,
  and the session reported completed with no verdict and the follow-up's
  bare pull request URL as its summary. An earlier manifest still speaks for
  the session: its summary beats the follow-up's closing text, and a
  follow-up marker can only lower its verdict to failed or blocked, never
  raise it. An agent-reported block never relabels a failure the runner
  recorded itself.
- `WORK_RESULT` and `AGENT_BLOCKED:` markers count only at the start of a
  line, after optional blanks or an opening HTML-comment fence, so prose
  that quotes a marker no longer sets the verdict. Within one message the
  first anchored marker wins; across turns the latest message with a marker
  decides. `WORK_RESULT: blocked` is a verdict of its own, a blocked
  follow-up takes the blocked path even with no manifest, and its reason
  comes from the message's first anchored `AGENT_BLOCKED:` line. Matching
  folds ASCII case only. An `Intended manifest:` block counts only when its
  label starts a line (markdown lead-ins allowed) and never raises a
  standing verdict. A marker written after prose on the same line is no
  longer a runner verdict.

## v0.72.50 — 2026-09-27

### Features

- Install kits from Git through the CLI with explicit source kind, URL and
  optional branch or fully qualified ref. Unsupported kinds and incomplete
  source options fail before sending an install request.

### Fixes

- The worker image and the e2b sandbox template install Claude Code 2.1.283
  (was 2.1.232) and Codex 0.157.1 (was 0.147.0). Current Claude models reject
  Claude Code older than 2.1.280 with an HTTP 400, so claude sessions on those
  models failed at their first model request on either substrate. CI's real Codex MCP
  fixture moves to 0.157.1 with them, and a new worker test fails when the two
  images pin different Claude Code or Codex versions, or when the images' Codex
  pin differs from the version that fixture exercises.
- Constrain legacy signature-bundle reads to bounded regular files and reject
  linked or special files before verification and persistence. Missing bundles
  remain unsigned and valid released signatures retain their trust behavior.

### Chores

- Join native Codex MCP fixture writers before removing their temporary homes,
  so background plugin clones cannot race test cleanup.

## v0.72.49 — 2026-09-27

### Fixes

- pi sessions no longer run under a fixed 16384-token output cap. The output
  limit is configuration: a dispatch carries it as the resolved profile's
  top-level `maxOutputTokens`, the harness passes it to the policy extension,
  and the extension registers it as the model's limit. Precedence is explicit:
  a positive top-level value wins, then the model profile's
  `maxOutputTokens`, then `providerConfig.maxOutputTokens`; a zero or
  non-numeric provider-config value never disables a configured limit, and a
  fractional one is ignored rather than truncated. With no limit configured,
  the model is registered with none and the serving endpoint's own limit
  applies on the OpenAI-style protocols. A cell the injected provider would
  serve over the Anthropic Messages or Gemini protocol, which cannot omit the
  limit, is refused at spawn with a typed configuration error naming
  `maxOutputTokens`, instead of failing on its first request. No default is
  ever applied.
- The gemini harness reads the same `maxOutputTokens` provider-config key, so
  once a dispatch carries the resolved profile's top-level limit, its
  per-response output cap becomes that configured value instead of its
  turns-based guard.
- A pi tool call that the runtime refused before execution, because its
  assistant message stopped on the output-token limit, is recorded as that
  refusal and surfaced as a `tool_call_refused_output_limit` event, which the
  activity stream forwards as a context marker, instead of as a missing policy
  ruling that failed the whole run. An unruled call that is not explained that
  way still fails the run as before.
- Stage token budgets count a harness's running-total usage once. A steered
  session whose second result repeated the first result's tokens was measured
  at nearly double its real spend and could fail a token cap it never
  reached. Harnesses that report per-result usage keep their accounting.
- The backstop publishes the committed work (`HEAD`) to the session's own
  branch, whatever the agent left checked out, and names that branch to
  `gh pr create` with `--head`. It never pushes any other remote branch: an
  agent that switched to its own branch, checked out a shared branch by name,
  or left a detached HEAD no longer causes a failed PR step, a push onto a
  branch the session does not own, or unpublished work. The force retry,
  which never took effect, is removed; a session branch that moved on the
  remote now fails the backstop with git's reason instead.
- Keep registration project IDs, repositories, and admission mode current after
  configuration reloads and persisted project mutations. Serialize credential
  operations, coalesce reloads, preserve the last good declaration on failed
  writes, and join in-progress adoption before host shutdown completes.
- Defer initial work polling until initialization completes and the control
  HTTP server is ready for child session-detail requests. Preserve recovery
  diagnostics and prevent canceled, closed, or stopped startup from starting
  a late poller.

### Chores

- Include warmup and main-run rates in firehose throughput failures while
  preserving the existing throughput and data-integrity requirements.
- Synchronize the real PTY output-batch fixture on observed frames instead of
  assuming that shell writes and PTY reads have identical boundaries.
- Scope the Homebrew install instructions to macOS and direct Linux users to
  Go installation or release archives.
- Consume the published drift-check Action by immutable commit in this
  repository's pull-request workflow.

## v0.72.48 — 2026-09-27

### Features

- Linear issue reads expose native manual ranks separately from numeric
  priority. `linear list-issues --order-by manual` uses native server-side
  ordering across cursor pages, while existing default ordering remains
  unchanged.
- A checksum-pinned native drift-check Action assesses complete PR diffs,
  emits a check annotation and summary, and posts a sanitized comment when
  the workflow token permits it. Fork tokens retain truthful read-only
  behavior; Marketplace publication is a separate step.

### Fixes

- Keep session-shim final-screen service alive after terminal completion,
  without delaying the business result. Owning CLI processes now retain their
  shim listeners until controller detach, explicit shutdown, or the bounded
  final-screen window; handshakes cannot reopen a closed listener.
- Refuse wake and restart mutations after the daemon observes terminal exit,
  while retaining final-screen snapshot reads during terminal listener delivery.

### Chores

- Document a fortnightly themed-release-note cadence alongside ordinary
  releases, and add a thirty-day retrospective with verified contributor
  credit.
- Reconcile README examples with the shipped host commands and distinguish
  persistent daemon setup from the standalone issue orchestrator.

## v0.72.47 — 2026-09-26

### Fixes

- pi harness now routes a gateway-hosted model by the binding's serving host
  rather than the model slug's author segment: for a gateway-hosted model
  that pi's own built-in catalog lists, the session uses pi's built-in
  gateway provider natively; every other gateway-hosted model stays on the
  injected provider instead of failing the pre-spawn catalog check. A key is
  mirrored onto a vendor's own environment variable only when the binding's
  base URL is that vendor's own serving host, never a proxy or look-alike
  host, so a gateway key can no longer reach a vendor's endpoint.

## v0.72.46 — 2026-09-26

### Fixes

- e2b worker template and worker image now install pi 0.80.10 (Node 22) so pi
  sessions on on-demand sandboxes are admitted.

## v0.72.45 — 2026-09-26

### Features

- Add `arch assess --require-diff` for automated native assessments. Missing
  GitHub access, failed patch retrieval, missing per-file patch sections, and
  unsupported legacy shims fail instead of yielding a metadata-only result.
  Existing callers retain the default fallback behavior.
- Document standalone repository configuration, queue limitations, and server
  URL selection.

### Fixes

- Preserve bounded, redacted Codex app-server diagnostics by joining stderr
  capture before announcing process exit and collecting setup errors after
  cleanup finishes.

### Chores

- Add private security reporting guidance, a code of conduct, bug/feature/harness
  issue forms, a pull-request template, and public contributor-credit guidance.
- Synchronize the OpenCode permission fixture on observable decision events
  before injecting the terminal result.

## v0.72.44 — 2026-09-23

### Features

- Let a supervising daemon declare injected environment variable names
  (`DONMAI_INJECTED_ENV_KEYS`, names only) so per-session credentials cross the
  inherited-env blocklist into the harness child. The declaration is
  runner-only, stripped from work-item and dotenv input, and can never
  re-admit runner-only names, isolation invariants, or a session's gateway
  upstream credentials. (#662)
- Add capability realization selection: a selection codec, a standalone
  selection producer, and a dual realization selection consumer that verifies
  the selected realization against the host receipt and isolates protected
  materialization per work item. (#651, #653, #654, #655)
- Add protected MCP v2 execution-cell codecs and carry v2 materializations
  through preflight. (#648, #649)
- Add a refreshable protected MCP header helper bound at spawn, with a
  native-proved refreshable Codex MCP profile. (#650)
- Add parameter-bound realization contracts and prepare parameter-bound native
  capability delivery. (#644, #645)
- Prepare the native code-intelligence policy projection. (#647)
- Report durable pre-spawn denials as typed, correlated nacks. (#646)
- Transport the poll claim-attempt proof and reject ambiguous work-proof
  bindings. (#643)

### Fixes

- Fail closed when the CLI MCP config writer is given a protected header
  helper it cannot realize, so a saved MCP OAuth token can no longer act as a
  second authorization authority. (#663)
- Restore orphan tracking after controller loss, serialize the adoption
  handoff, and replay retained exits. (#652)

## v0.72.43 — 2026-09-16

### Features

- Add exact named MCP capability evidence and optional protected runtime MCP
  acknowledgement. Runtime endpoint and authorization digests are persisted in
  a v3 host receipt and independently revalidated by the child before MCP
  configuration or provider spawn, while unselected work retains its existing
  receipt path. (#637, #638)
- Expose synchronous code-intelligence server refresh so embedders can observe
  local edits with the existing runner and six-tool MCP surface. (#633)
- Expose fenced carrier-loss recovery for adopted session shims. Recovery is
  bound to the current controller reference and reuses the existing bounded
  re-adoption owner without eagerly stopping the harness. (#634)

### Fixes

- Scope protected runtime MCP selection to the exact capability, harness,
  adapter profile, and prompt mode. Mixed registries may safely carry the same
  provider-neutral capability for Pi and Codex without selecting the wrong
  realization. (#640)
- Forward the immutable capability-realization registry into receipt-bearing
  child preflight so host compilation, runner construction, and early child
  admission resolve the same evidence. (#636)
- Harden local workarea archive roots before archive, list, restore, or manifest
  access. Broad permissions are tightened, while symlinked, foreign-owned, or
  replaced roots are refused. (#631)
- Resolve code-index roots and selected subtrees physically before MCP server
  construction, rejecting direct and chained symlink escapes outside the
  configured repository root. (#632)
- Update `google.golang.org/grpc` to v1.83.1 to address GO-2026-6348, an
  HTTP/2 DATA-frame fragmentation heap-exhaustion advisory reachable through
  Sigstore/Rekor verification, together with its required
  `google.golang.org/genproto/googleapis/rpc` companion revision. (#642)

### Chores

- Add a mandatory real Codex 0.154.0 fixture that exercises production
  interactive MCP configuration and five direct loopback tool calls without a
  model turn; CI requires one pass and zero skips. (#639)
- Make wake and redelivery fixtures wait for exact terminal raw-mode readiness
  before sending control bytes. (#635)

## v0.72.42 — 2026-09-15

### Features

- Create native Linear documents from Markdown with `linear create-document`.
  The command exposes all sixteen native creation fields and six parent types,
  returns the native URL and persisted parent, and provides an optional typed
  creation hook for embedders. File content becomes a native document body.
- Interactive sessions receive a conversational operating protocol. Dispatched
  work retains its structured result and delivery obligations.
- Fetch and verify a dispatched pull request head before starting its workarea.
  Repository identity, exact head and recorded base are checked before execution.

### Fixes

- Document creation refuses redirects and ambiguous automatic retries. Issue
  lookup must match the requested identifier or UUID before mutation, and a
  successful acknowledgement must include the native sync identifier.
- Daemon embedders can authorize runtime workers through an organization-bound
  ownership callback. Missing or refused ownership fails before registration.
- Session shim adoption preserves typed snapshot errors, synchronizes teardown,
  and ignores expired stall timers after the corresponding input was answered.
- Codex shutdown waits for owned processes and handles exited Linux children
  without treating zombies as running agents.
- A tool call missing its recorded policy ruling reports a nonfatal error;
  verified execution of an explicitly denied call still aborts the session.
- A dispatched stage budget sets the non-interactive session duration, bounded
  to twenty-four hours; work without a budget retains the existing default.

### Chores

- Make parallel race tests and lost-acknowledgement delivery checks deterministic
  while retaining completion-before-status assertions and retry coverage.

## v0.72.41 — 2026-09-13

### Fixes

- **Restored workareas remain visible through archive inspection.** Archive list
  and show read restored source from its durable manifest after the original
  worktree has moved, while incomplete or divergent recovery evidence remains
  unavailable.
- **Prepared host specs retain admitted session environment.** The canonical
  operational projection now carries a defensively copied environment into
  trusted preflight decorators, keeping host compilation aligned with spawn
  without exposing runtime bearer fields or changing payloads that omit env.

## v0.72.40 — 2026-09-13

### Features

- **Applied runtime configuration now participates in host preflight
  acknowledgement.** Admission-bound requirements are materialized, read back,
  and registered in the same receipt before credentials or process spawn.
  Generation-fenced, root-confined cleanup protects newer artifacts, and the
  closed host v2 contract plus Pi v6 profile distinguish applied configuration
  from historical receipts.

## v0.72.39 — 2026-09-13

### Fixes

- **Safe capability fixture preflight.** Duplicate or malformed capability
  declarations are rejected before any fixture runs; unique inputs execute
  once and evidence retains canonical ordering.
- **Workarea restore client deadlines.** Restore client requests use a two-minute
  timeout while honoring cancellation and shorter caller deadlines; ordinary
  client requests retain their existing ten-second timeout.

## v0.72.38 — 2026-09-13

### Features

- **Capability realization catalogs now derive eligibility from executed
  fixture evidence.** Generation binds the exact declaration, observation,
  fixture producer source, release gate, and measured evidence tier into a
  canonical realization row and separate capability axis. Artifact rendering
  revalidates those rows and refuses caller-authored or contradictory
  eligibility, while runtime decoding performs no fixture execution. (#606)
- **Pi's interactive realization profile advances to v5.** Complete downstream
  realizations can bind a server/transport identity alongside native tools;
  old v4 receipts refuse instead of silently inheriting the wider surface, and
  the coarse delivery and evidence claims remain unchanged. (#606)

## v0.72.37 — 2026-09-13

### Fixes

- **Interactive cleanup now preserves unpublished project work.** Completed
  sessions retain their workarea when project files, ignored source, stashes,
  local branches or tags, notes, or other local-only references have not been
  published. Clean workareas whose project state is exactly published still
  release normally. (#604)

## v0.72.36 — 2026-09-13

### Features

- **Pre-spawn receipts now bind registered authority to applied runtime
  evidence.** Exact fixture, binary, artifact, tool-surface, adapter, recipe,
  entry, runtime, and plan identities survive durable registration and
  byte-identical replay, while changed or incomplete evidence is refused before
  credentials or execution begin. (#602)

## v0.72.35 — 2026-09-12

### Fixes

- **Read-only reviews now preserve their terminal verdict.** Review work that
  owes a verdict rather than repository changes no longer receives a tail
  commit-and-pull-request prompt or automatic publication recovery. Development
  and inflight work retain their existing publication obligations.

## v0.72.34 — 2026-09-12

### Fixes

- **Authored workflows now own optional post-session tracker mutations.** The
  production agent runner no longer performs its legacy implicit status or
  diagnostic-comment writes after a session ends, while terminal result,
  verdict, failure, and evidence publication remain intact. (#598)

## v0.72.33 — 2026-09-12

### Fixes

- **Daemon heartbeats now preserve an explicit empty project-admission set.**
  Disabling the final project sends `enabledProjectIds: []`, allowing the
  remote admission mirror to clear instead of treating the update as omitted.
  (#595)
- **Pi tool policies now treat unsupported tool names as non-matching instead
  of implicit wildcards.** Foreign disallow entries no longer block Pi's
  built-ins, while foreign-only allowlists remain closed and explicit
  wildcards and known Pi patterns retain their intended behavior. (#596)

## v0.72.32 — 2026-09-11

### Fixes

- Preserve the typed terminal outcome on completion requests so unsuccessful
  work cannot be mistaken for a successful completion when summaries are
  synthesized.

## v0.72.31 — 2026-09-11

### Fixes

- **Public stop clients now recognize durable pre-session dispatch
  reconciliation receipts without inventing runtime lifecycle identity.**
  Safe conflict responses that omit retry guidance retain their bounded code
  and refusal while remaining conservatively non-retryable. (#591)

---

## v0.72.30 — 2026-09-11

### Features

- **Pi can recover from authenticated SDK pre-execution refusals under an exact
  measured runtime and startup closure.** Receipt admission requires the
  reviewed no-autoload artifact, exact same-process extensions and child
  environment, and a closed schema/origin/tool identity; legacy, tampered, or
  startup-injected sessions retain the existing fatal unadjudicated path.
  (#589)

---

## v0.72.29 — 2026-09-11

### Fixes

- **Fatal provider failures after successful turns are preserved.** A
  non-recoverable provider error during a memory follow-up now latches failed
  status through finalization, while recoverable tool-result errors still
  complete normally. (#588)

---

## v0.72.28 — 2026-09-11

### Features

- **Capability realizations now bind to observed tool artifacts, preserving
  exact registration evidence through the worker boundary.** (#585)
- **Worker registration now preserves capability tags and structured probe
  output across the registration boundary.** (#583)
- **The Pi interactive tool-lifecycle profile advances to v4; exact-profile v3
  receipts are rejected. Omitted realization metadata preserves the existing
  v1 serialization.** (#585)

### Fixes

- **Typed startup adoption conflicts are retained as per-lineage quarantine
  records, allowing unrelated lineages to continue composing.** (#587)
- **Session-shim adoption retries now reprepare when the authenticated
  controller generation floor advances, preserving the existing fence and
  preventing stale handoff replay.** (#580)
- **Founding poll reconciliation now defers until the session shim has a
  durable founding declaration, avoiding premature recovery claims.** (#579)

### Chores

- **Recovery fixtures now exercise real Pi injection and Codex PTY clients.**
  (#577, #578)
- **Recovery regression handshakes and operational-payload provenance fixtures
  are synchronized with the current protocol.** (#582)
- **The E2B release workflow now verifies the embedded worker binary version.**
  (#513)
- **The session directory dump is ignored and worktree-root resolution is
  robust when scripts are invoked through a symlink.** (#514, #515)

---

## v0.72.27 — 2026-09-09

### Fixes

- Keep reconciled adoption receipts synchronized across organizations so a later session launch uses the verified revision for every served scope.
- Reconcile failed session activation through the existing ownership-loss and terminal-evidence paths. Retain capacity until the exact process incarnation is durably resolved, and reopen admission only after the matching recovery heartbeat is acknowledged.

---

## v0.72.26 — 2026-09-09

### Features

- **Share rejected-work reporting with embedders.** `daemon.NackRejectedWork` sends the original poll item with the caller's worker credentials through the same NACK transport and typed rejection mapping used by the primary daemon. Embedded poll loops can report admission failures without duplicating the wire contract.

---

## v0.72.25 — 2026-09-09

### Fixes

- **Keep durable terminal output moving under network latency.** Optional bounded output batches send consecutive frames before waiting for their contiguous durable acknowledgement. Exact-byte replay, partial-failure recovery, and non-output ordering barriers remain enforced; existing single-frame consumers remain supported. Embedders must enable the batch callback to use this path.
- **Apply repository sandbox authority before admission comparison.** Autonomous work with a repository declaration now reconciles its workspace-write sandbox before the early prepared-harness equality check. Work without a declaration retains autonomous full access, and genuine authority drift still refuses the spawn.

---

## v0.72.24 — 2026-09-08

### Fixes

- **Recover expired runtime credentials.** Credential renewal continues when the receiver reports recovery while the daemon still holds an adopted session. A renewed credential reaches heartbeat, polling, and the on-disk cache without granting new-work admission or bypassing adoption checks.

---

## v0.72.23 — 2026-09-07

### Fixes

- Slow durable persistence now pauses the PTY reader instead of dropping the carrier: the controller degrades and holds under a 32 MiB / 120 s budget, the 10-minute drop bound re-adopts the lineage under its own typed cause instead of quarantining it as socket-unreachable, every daemon-side ending re-dials before it withdraws, and the recovered-carrier streak is cleared. Back-pressure is visible on the daemon status surface and a `.flow` sidecar. (#559)
- Heartbeat recovery no longer depends on shim readiness; platform persistence stalls are bounded (streak, then one re-adoption look, then quarantine only if unreachable) instead of quarantined outright; reconciliation pacing is narrowed to the two refusal causes. (#557)
- Boot tolerates dead lineages and refused commits: a stale record is declared at its exact incarnation instead of dropped, a completeness refusal naming lineages only the control plane knows is answered by declaring them, a quarantined lineage releases its staged Snapshot so carrier activation never fails host-wide, records for scopes this host no longer serves are skipped, and the installer returns a typed durability refusal instead of exiting. (#558)
- Omitted-lineage refusals carry the reported arm; the generation guard applies to the adopted arm only, so quarantined and preparing lineages this daemon declared are answerable, and a corrupt registry file no longer seeds an empty organization scope. (#565)
- A prepare timeout for one new lineage no longer withdraws the host's published readiness; the launch retries the preparation on a fresh dial, bounded, and a later success restores readiness without a daemon restart. (#562)
- Spawned workers learn the daemon's real control address for default and named instances, and a failed preflight names the address it dialled. (#560)
- Lifecycle teardown honours rollout retention so a resumable harness home is never deleted; the resume key is recorded with the shim and survives republish, controller loss and terminal publication. (#555)
- `session.wake` and `session.restart-harness` mutations for a wedged seat: a clear-line prefix that is safe on canonical and raw-mode seats, a per-session rung ledger (check, write, commit) that re-writes a half-applied interrupt on redelivery, and an ordering guard. (#563)
- A shim that vanished without a tombstone (SIGKILL, OOM, power loss) is attested absent from two separated readings plus a socket dial re-taken immediately before the destructive step, and its recovery obligation is discharged; the record is kept as a `.absent` sidecar until the control plane accepts, so a refusal or daemon restart never strands the lineage; discharges are capped per pass. (#561)
- A relay's planned restart (`relay-restarting` control, 1012 close with a redial hint, or a 503 carrying `Retry-After`) re-dials instead of ending the leg, on attach v1, v2 and the degraded lane; a bare 503 stays an ordinary dial failure. Startup re-adoption waits out one relay drain window (`StartupRelayDrainWindow`, default 90 s) with floor-spaced dials before any quarantine, a pass-wide waiting budget shortens waits but never itself condemns a lineage, and an announced floor cannot collapse the ladder. (#564)

### Notes

- Rolling back to v0.72.22 after resume keys are recorded quarantines every live session carrying one (closed-field record decode). A refused absent discharge followed by a rollback needs `<digest>.absent` renamed back to `<digest>.json` before starting the old daemon.

## v0.72.22 — 2026-09-06

### Features

- **The stub harness's interactive profile now declares the tool-policy
  RESTRICTION channels satisfied by construction, instead of denying every
  launch that carries an allow/deny-list.** The interactive child is a
  scripted fake agent with no tool registry, no MCP client, and no shell — an
  agent that can invoke nothing has already honoured a deny-list, and the
  empty set of invocable tools is also a subset of every allow-list. A new
  `no_tool_surface` delivery marks this: not a synonym for `unsupported` and
  not a downgrade, the restriction is honoured in full by construction, and it
  applies only to the two restriction channels (allowed tools, disallowed
  tools / permission config) on a harness whose child has no tool-invocation
  surface at all — the grant channels (tool plugins, MCP servers, MCP tool
  names, tool hooks) stay `unsupported` and keep denying, since "the child has
  no tools" is a reason a mount request cannot be honoured, never a reason to
  claim it was. The received policy rides to the child and is printed as the
  first line of its own transcript, before the scenario's own output, so a
  session that received no policy sets nothing and prints nothing — the
  presence of the line is the evidence. (#552)

### Fixes

- **A failed shim launch now keeps its child's captured log instead of
  deleting the one artifact that explains the failure.** A launched shim's
  stdout/stderr is captured to a digest-named file beside its discovery
  record; previously every pre-adoption failure path unlinked it, so the file
  that would explain a spawn-failed seat was gone at the exact moment it
  became the answer. The file is now renamed to a `.log.failed` sibling
  instead, redacted once more before being retained, and a bounded tail (last
  12 lines, at most 2 KiB) — also redacted — rides out on the launch error so
  the diagnosis reaches an operator with no filesystem access to the host.
  Retained `.failed` logs are swept 24 hours after creation. A launch that
  succeeds and is adopted is unaffected: no `.failed` file is left behind, and
  its live log is still unlinked by ordinary terminal cleanup. (#553)

---

## v0.72.21 — 2026-09-05

### Features

- **The `stub` harness gains a second spawn mode: a real PTY child running a
  deterministic script instead of a model.** `Spec.Interactive != nil` now
  routes through the shared `provider/harness/ptycli` driver that `claude`,
  `codex`, `pi` and `shell` already use, so a stub session is indistinguishable
  from a real one to everything upstream of the child — same `ptyhost` plumbing
  and geometry, same session-shim adoption, same ring/recorder/attach surface,
  same `SIGTERM` → grace → `SIGKILL` escalation, same coarse `Init`/`Result`
  mapping. Nothing new was written to spawn a PTY; that was the point. The
  child is `provider/harness/stub/stubagent`, shipped as the hidden
  `stub-agent` subcommand of this binary rather than a separate artifact, so an
  integration environment cannot end up running a fake agent from one build
  against a daemon from another. `Spawn` reads `SupportsInteractivePTY` off the
  live manifest rather than branching on a hardcoded `true`, so flipping the
  declaration back off returns the provider to headless-only instead of leaving
  a PTY spawn the manifest no longer claims. Headless mode is unchanged. (#550)

- **The interactive stub session's behaviour is a deterministic scenario
  script.** `DONMAI_STUB_SCENARIO` (inline JSON) or `DONMAI_STUB_SCENARIO_FILE`
  (a path) supplies it; with neither set the child runs a real but uneventful
  session — announce, idle, exit 0. A step is one of `print`, `idle`, `a2a`,
  `awaitInput`, `exit` or `hang` and must set **exactly one** action: setting
  none or several, an unknown field, or a duration written as a JSON number
  (which would silently read as nanoseconds) is refused at parse time, because
  a step that silently picks one of two requested actions is a scenario that
  does not mean what it says. `DONMAI_STUB_EXIT_CODE`, `DONMAI_STUB_HANG_FOR`,
  `DONMAI_STUB_STOP_MODE`, `DONMAI_STUB_OUTPUT_RATE` and `DONMAI_STUB_SEED`
  override whichever source supplied the base, so one file covers a family of
  fault cases without being rewritten, and the result is revalidated — an
  override is not a second chance to be invalid. Callers holding a `Spec` can
  pass the scenario through the typed `ProviderConfig` (`stub.scenario`,
  `stub.scenarioFile`) instead of composing `Env` themselves, and it is then
  validated in the parent at spawn rather than forwarded to the child on trust:
  a child that exits because its scenario was garbage is otherwise
  indistinguishable, at the session layer, from one that was asked to exit. An
  `a2a` step writes one marked line carrying a real `a2a.Message`, so a
  consumer asserts against the protocol type rather than a shape invented here,
  and its message id is derived from (scenario name, seed, step index) rather
  than from a clock or a random source — which is what makes two runs of one
  scenario byte-identical. (#550)

- **`stop.mode` makes a refused stop a first-class fault control.** `respond`
  acknowledges and exits with `stop.exitCode`, `slow` acknowledges, waits, then
  exits, and `ignore` acknowledges and **keeps running**, so the parent's grace
  window expires and escalates to `SIGKILL`. `ignore` is the RED control for
  any assertion that a cooperative stop succeeded. Every mode, `ignore`
  included, prints its notice when the signal is observed, so a transcript can
  tell "refused the stop" apart from "never received the stop" — without that
  line, a stop assertion also passes against a stop path that does nothing at
  all. (#550)

- **A scenario file is read under a bound, in the parent.** The path must be a
  regular file — `os.ReadFile` on a FIFO blocks until a writer appears, which
  for a pipe nobody opens is forever, and an unbounded read inside `Spawn` is
  an unbounded `Spawn` — and it must be at most `MaxScenarioFileBytes` (1 MiB),
  enforced both by the stat and by the read itself, since a file can grow
  between the two. An inline scenario wins, and when one is present the file is
  never opened. Every refusal names the path it refused. (#550)

### Fixes

- **`golang.org/x/crypto` moves to v0.56.0, closing two SSH denial-of-service
  advisories that were reachable from the Git kit fetcher.** `GO-2026-6355`
  (a deadlocked established channel) and `GO-2026-6354` (a deadlocked undecided
  channel) both trace through `daemon.gitKitFetcher.Fetch` →
  `git.PlainCloneContext` → `ssh.NewClientConn`, so installing a kit from a Git
  remote over SSH ran through the affected code. Both are fixed in
  `golang.org/x/crypto` v0.56.0 (from v0.54.0); `golang.org/x/text` moves
  v0.40.0 → v0.41.0 because the new `x/crypto` requires it, and nothing else in
  the module graph changes. `govulncheck` now reports no reachable
  vulnerabilities. (#551)

### Chores

- **A new push to an open pull request now cancels that workflow's superseded
  run.** `ci.yml` and `security-scan.yml` gain a `concurrency` group keyed by
  workflow name and ref, so stacked pushes on one branch stop burning duplicate
  CI minutes on runs that are already obsolete. Pushes to the default branch
  are deliberately unaffected: the group still queues and coalesces them rather
  than cancelling, since a cancelled run reports as `cancelled` rather than a
  real pass or fail. (#549)

---

## v0.72.20 — 2026-09-04

### Fixes

- A durable acknowledgement that is merely SLOW no longer costs a live session
  its controller. While an acknowledgement the controller sent is still
  outstanding, a stalled socket reader is held open instead of failing closed at
  the event-backlog stall deadline — an outstanding acknowledgement is evidence
  that the consumer is waiting, not gone. The hold is bounded absolutely by the
  daemon's own resolved lineage-live re-adoption window — the two are one
  configured value, so a deployment that sets a 20-minute window gets a
  20-minute bound (`sessionshim.DurableAckAmbiguityBound`, 10m, is only the
  default; it is floored at the resolved stall deadline). Reaching the bound
  re-enters the ordinary re-adoption pipeline and only its outcome settles the
  lineage; consecutive cycles that each run the bound out reduce that run to a
  single attempt rather than skipping it. `Controller.StreamEndCause` now
  reports whether the controller dropped its own connection or the peer went
  away. Previously the reader failed closed after 30s, the daemon read its own
  back-pressure as the shim's socket going away, and the lineage was withdrawn
  `socket_unreachable` with no re-adoption at all.

  **Requires a control plane that accepts the `durable_ack_timeout` quarantine
  reason.** A lineage withdrawn on this path is now published under the new
  closed-registry reason `sessionshim.QuarantineDurableAckTimeout` =
  `durable_ack_timeout` rather than `socket_unreachable`, because the socket was
  reachable throughout. A composing control plane whose adoption-batch schema
  validates the reason against a strict enum will reject the WHOLE batch commit
  until it accepts the new value — deploy that side first. The reason is
  deliberately not terminal: it withdraws controller authority, does not kill
  the shim, and keeps the lineage visible and capacity-charged until an ordinary
  terminal receipt or a group-reaped tombstone reconciles it.
- A fresh v2 carrier dial now accepts a signed carrier boundary that is ahead of
  the caller's local durable acknowledgement floor. The two cursors are
  independent by contract — the external carrier owns the durable journal high
  water, the local sidecar owns an fsync-backed acknowledgement floor, and the
  carrier is legitimately ahead by every frame it journaled but had not yet
  acknowledged back. An abrupt exit of a composing daemon freezes that window
  permanently, and the old equality precondition then refused the carrier's own
  successfully admitted reservation. Only the reverse skew still refuses, now
  with a typed `attachclient.V2CarrierCursorDriftError` naming both cursors, and
  a fresh leg is seeded from the signed boundary that every pre-active
  contiguity assertion is already phrased against.
- The startup adoption pass no longer quarantines a lineage on the first
  ambiguous refusal. A durable-adoption refusal classified as carrier cursor
  drift now gets a bounded re-prepared re-dial — three attempts with a doubling
  backoff, a fresh carrier proof each time — before any quarantine. A lineage
  whose proof still does not reconcile is quarantined as before, with the reason
  unchanged and the detail carrying both cursors and the number of dials spent.

  **Scope: this repairs drift only for a lineage that negotiated no carrier
  epoch.** By the time a re-prepare runs the handshake is over: the shim has
  committed one generation, one resume cursor, and one exact extension set, and
  the adoption ADR's D15.3 says no carrier commit occurs before `Adopted` echoes
  the prepared value. No `Adopted` frame will ever echo a *second* carrier
  epoch, because the echo was already frozen against the first `Welcome` and
  there is no second `Welcome` to send. But the same ADR's D10 matrix requires a
  conforming authority to answer boundary drift by "reprepare at a strictly
  greater carrier epoch", and says a later preparation "allocates a strictly
  greater value" — so for a lineage whose committed adoption carries an epoch
  there is no answer this path can accept.

  Such a lineage is therefore **not re-prepared at all**. It goes straight to
  quarantine with `ErrSessionShimCarrierEpochBoundDriftNeedsHandshake`, spending
  no abandonment and minting no successor reservation for a refusal that is
  already certain. Repairing that case needs a second handshake and is its own
  change. The bind keeps its own extension check as defence in depth
  (`ErrSessionShimRepreparedCarrierEpochSupersedes`, naming the differing
  extension key and both values), because committing a superseding epoch would
  publish an activation naming the epoch the authority was just told to abandon
  — the "reactivating its incumbent" the retained-candidate abandonment
  correction forbids.

  **A re-prepare supersedes a reservation that is admitted and pre-active, and
  this side has no verb to burn it.** Abandonment is control-authenticated and
  belongs to the authority that minted it, so the contract is now explicit
  rather than assumed. `SessionShimAdoptionPreparation` carries `Cause` and
  `Attempt`: a re-ask arrives as `carrier_cursor_drift`, which is the daemon
  declaring that an earlier reservation for the lineage is outstanding and
  stale — and it is only ever sent for a lineage with no committed carrier epoch,
  per the scope above. The authority disposes of it as **`preparing_reprepare`** — the
  adoption ADR's one abandonment cause whose source is a `preparing` handoff and
  which may keep or change the controller; that ADR states the obligation
  directly, that an admitted `preparing` handoff has no retained Snapshot replay
  and must abandon before reprepare. `carrier_cursor_drift` is a *prepare* cause
  on a different axis from the abandonment vocabulary, so the mapping is named
  rather than left to guess: drift maps to `preparing_reprepare` and to nothing
  else. A predecessor that already reached `receipt_stored` is **not** that
  case — the same ADR calls a same-controller `receipt_stored` handoff with
  changed bytes a changed-replay conflict, not permission to abandon and
  resample — so an authority in that state answers
  `ErrSessionShimAdoptionPrepareConflict`; that is a refusal, not a failure, so
  the pass spends none of its remaining budget on it and quarantines with the
  conflict as the detail.

  A re-prepared answer is now applied through the same validation the handshake
  applies (`sessionshim.ResolvePreparedAdoption`, which both paths call) and is
  then required to agree with the controller that is already adopted —
  generation, cursor, and negotiated extensions alike. The first preparation is
  answered inside the handshake, where all three still have a `Welcome` to
  travel on; a re-prepare has none of that, so an answer resolving different
  values is refused rather than silently dropped — dropping it would bind the
  new receipt to the previous proof's cursor, generation, and carrier epoch.
- Adoption's transient-dial retry re-dials the already-prepared candidate
  instead of preparing again. Preparation runs inside the handshake, after Hello
  authentication and before the Welcome write, so the failure this retry exists
  for happens after preparation has already succeeded; re-asking would mint a
  second reservation for a lineage whose first one is admitted and undisposed.
  Retries are also capped at a 2s dial timeout (the first attempt keeps the
  caller's own), because the pass walks records sequentially and every later
  lineage waits behind the current one: one hung record now costs at most
  5+2+2s of the pass rather than three full timeouts. Only the *record* is
  bounded — the pass is not. N hung records still cost 9N seconds serially, so
  against a 90s shim orphan deadline that is roughly ten of them (roughly six
  without the cap, roughly eighteen before this change added retries at all).
  An aggregate pass budget, or dialing independent lineages concurrently, has
  its own ordering and capacity consequences and belongs in its own ADR.
- Adoption no longer reports a stalled shim as an unreachable socket. The
  classifier's predicate asked only whether an error had a `Timeout` method —
  which every `net.OpError` and `os.PathError` has — and never called it, so any
  error the network stack produced became `socket_unreachable`, including a
  write timeout on an already-established socket to a process that had just been
  proved alive. `socket_unreachable` is now reserved for the endpoint answering
  (connect refused, or the socket gone); a timeout or a mid-handshake hang-up is
  treated as transient and the dial is retried, bounded, before the record is
  classified at all.

---

## v0.72.19 — 2026-09-03

### Fixes

- The daemon heartbeat keeps beating when the shim readiness resolver fails.
  Readiness is now tri-state (ready / not-ready / unknown) with a staleness
  bound, so a resolver error degrades the reported state instead of stalling
  the whole heartbeat. A host that has been withdrawn now beats as draining
  with zero capacity rather than dropping out of the heartbeat entirely, and
  each heartbeat cadence makes at most one resolver call.
- Re-adoption after a carrier loss can now run in an opt-in lineage-live
  window bounded by observed liveness: an escalating, capped keepalive
  extends the shim's orphan clock for as long as the shim is observed alive.
  When the window is exhausted, the lineage is withdrawn unconditionally
  after its exhaustion hook runs. Carrier bind state and a rebind seam are
  now exposed, and the configured keepalive interval is floored at 250ms.
- Shared-parent worktree sessions now refresh the requested base ref before the
  session branch is created, and record the branch point (`BaseRef`, `BaseSHA`,
  and the fetch duration) on the provision receipt. Set `SkipBaseFetch` to keep
  the previous purely-local behaviour — for offline hosts, or when the caller
  already refreshed the parent.
- Sessions launched concurrently against one parent clone no longer fail with
  `cannot lock ref 'refs/remotes/origin/<ref>'`. Concurrent provisions of the
  same base ref share a single `git fetch`; that shared fetch runs on its own
  context, so one session cancelling its launch no longer fails the others.
  Fetches of *different* refs on one parent still run concurrently — Git locks
  remote-tracking refs individually, so they do not contend.
- Every Git operation that mutates a shared parent clone (`worktree add`,
  `worktree remove` on teardown, and conflict cleanup) is serialized per parent,
  under a key that treats absolute, relative, and symlinked spellings of one
  parent as the same repository.
- A base ref under `refs/tags/` is now rejected with `ErrInvalidBaseRef` instead
  of silently resolving to a same-named branch. `refs/heads/`, `refs/remotes/`
  and `origin/` spellings normalize to the same branch as before.
- A session whose base commit cannot be resolved after checkout is torn down
  rather than left behind, and a failure of that cleanup is reported alongside
  the original error rather than discarded.
- New session branches created by the shared-parent strategy do not configure an
  automatic upstream; callers that need to push must set one explicitly.

---

## v0.72.18 — 2026-09-02

### Fixes

- **A single oversized Snapshot, or a consumer that is momentarily behind, no
  longer severs a live session's carrier.** Observed twice in one day on
  production hosts: a session-shim controller re-adopted a lineage whose harness
  had a long screen history, the resume Snapshot exceeded the controller's
  in-flight budget, the controller dropped its shim connection, nothing
  re-adopted the shim, and a healthy seat was quarantined and later reaped. Two
  independent paths could produce that, and both are fixed at the design level
  rather than by raising a cap. (1) A Snapshot larger than one shimwire message
  was refused by the framer at the shim, which closed the connection carrying
  it; the shim now bounds an oversized Snapshot before writing it, keeping the
  newest scrollback lines that fit and dropping the oldest — the live screen is
  never touched, and the shortening is announced in the shim's log. (2) Reaching
  the controller's event-backlog budget was a fail-closed verdict on the
  connection; it is now a back-pressure high-water mark — the socket reader
  stalls, which stalls the shim's output pump, and the shim's ring does the job
  it exists for (evict and declare an explicit Gap). The reader still fails
  closed past a bounded 30s stall deadline, because it is the only goroutine
  that can deliver a durable heartbeat receipt and a consumer that has STOPPED
  must not park it forever — but a consumer that is merely BEHIND keeps its
  carrier. No wire change: a bounded Snapshot is an ordinary canonical Screen
  that every receiver, including a released selected-v2 one, already decodes,
  and the bound is deterministic so one host sequence never carries two
  different payloads — declared normatively as ADR-2026-08-17 §D5.1, with the
  cross-version caveat that a selected-v2 controller sees a more aggressively
  trimmed screen than a selected-v3 one because the ceiling applies to a
  base64-inflated control message rather than raw frame bytes. The stall
  deadline is CUMULATIVE, not a per-call idle timer: it is anchored on the
  backlog when the consumer first falls behind, and cleared once the consumer
  has taken a whole budget's worth of BYTES. Measuring progress in bytes rather
  than in queue depth is what keeps a healthy high-volume carrier — one draining
  a heavy build log against a saturating producer, so its queue never reaches
  empty — from being refused alongside a consumer that hands back one small
  frame every few seconds. `sessionshim.AdoptOptions` /
  `daemon.SessionShimConfig` gain an additive `EventBacklogStallDeadline` knob,
  clamped up to a floor above the durable-heartbeat receipt wait bound so it
  cannot be tuned back into the drop it replaced. (#533)

### Chores

- **Three non-blocking review nits from #533 landed with this prep.** The
  `eventBacklogStallDeadline` comment in `sessionshim/controller.go` and the
  `daemon/README.md` runbook now state that the bound is a throughput bound
  (budget / deadline, about 273 KiB/s at the 8 MiB / 30 s defaults — a
  tighter deadline RAISES the required drain rate, it does not loosen it),
  and that worst-case time from first-behind to fail-closed is about 2x the
  deadline while time-to-refusal after the consumer actually stops stays
  <= 1x. `shimwire.MaxSnapshotResultBytes`, exported with zero consumers, is
  deleted; `shimwire.SnapshotResultMessageBytes` is now pinned against the
  length of a real `EncodeSnapshotResult` output for two payload sizes. The
  README runbook line about `SessionShimConfig.EventBacklogStallDeadline` now
  states the 7 s clamp (`eventBacklogStallFloor` =
  `heartbeatReceiptWaitBound` + 2 s). (#533)

---

## v0.72.17 — 2026-09-02

### Fixes

- **A quarantined session whose tombstone is handed over now republishes the
  host's durable projection, so the receiver's quarantine set advances with
  the daemon's.** Accepting the terminal evidence resolved the lineage's
  obligation on the receiver, but nothing there pruned the host row's
  quarantine snapshot — only a batch moves it — and the daemon withdrew the
  lineage locally without publishing one. The next heartbeat then carried
  `quarantined=[]` against a row still holding `[X]` at the same adoption
  revision, was refused stale, and demoted the host to draining on every
  beat until a restart republished. The handoff now publishes the complete
  projection the moment the lineage leaves quarantine, every republish rings
  one immediate heartbeat (detached, so a republish inside the beat's own
  projection build cannot wait on the lane it is ringing), and the
  every-mutation-publishes guard now watches the withdrawal as well as the
  upsert. (#532)
- **A live shim whose controller stream ended because the daemon's durable
  carrier refused is re-adopted before it is quarantined.** A carrier
  restart made every durable append fail, the daemon closed its controller,
  and the disconnect path quarantined the lineage `socket_unreachable` at once
  with nothing ever dialling it again — so a healthy harness was reaped at
  the shim's orphan deadline for a fault at neither end. The daemon now runs
  the same pipeline the startup pass runs (dial, prepare, durable adoption,
  complete batch, carrier activation) for exactly that identity, bounded by
  `SessionShimConfig.Readoption`: `Attempts` (default 3), `Backoff` before
  the second attempt, doubling after (default 5 s), and `AttemptTimeout`
  bounding each attempt end to end (default 15 s); `Disabled` keeps the
  previous disposition. The shim's orphan clock starts the moment the
  controller stream ends and only an accepted Welcome disarms it, so the
  whole window has to end before the orphan deadline. That deadline is
  whatever the daemon resolves: fifteen minutes standalone; the one
  composing deployment known today declares an external release threshold
  AND sets `Orphan.Deadline` explicitly to 90 s, so 90 s is what it is
  actually held to. A composition that instead LEAVES `Orphan.Deadline`
  zero gets the derived `threshold − grace − margin − one margin of
  headroom` — 115 s for the tightest threshold known (three minutes) — and
  the window is held below that too. The default policy's worst case is
  `3 × 15 s + (5 s + 10 s) = 60 s`, strictly inside all three, and a test
  computes the derived deadline and asserts it rather than quoting it —
  `SessionShimReadoptionPolicy.WorstCaseWindow()` computes the same
  arithmetic for any policy so an embedder can check its own against its
  own deadline. Without the per-attempt bound an attempt would run under
  the launch path's publication timeout (four 30 s callback timeouts in a
  composed deployment), and three attempts would take up to 375 s. On success
  the lineage stays adopted under a strictly newer generation and the shim
  disarms its orphan clock; the lost entry stays in the adopted set for the
  whole window, so a batch or heartbeat projection built meanwhile still
  presents the lineage adopted at the generation the receiver holds; a
  re-adoption whose batch is refused restores the lost entry and leaves no
  batch published; a lineage that cannot be re-adopted inside the bound is
  quarantined exactly as before. Streams the shim itself ended keep the
  previous disposition. `sessionshim.AdoptOptions.Filter` restricts one
  adoption pass to the identities it names; a daemon-level regression test
  now adopts two lineages, loses the carrier under only one, and pins that
  the other's controller and controller generation come out exactly as they
  went in — nothing about it is ever dialled. (#532)
- **`Daemon.ScheduleSessionShimReconciliation(scope, cause)` is exported** so
  a heartbeat lane the daemon does not own — a composition serving several
  scopes beats each on its own lane — can arm the bounded
  reconcile-and-republish pass on a revision-stale refusal for that scope,
  the same pass the daemon's own lane arms. At most one pass runs per scope
  at a time; a scope with no retained authority receipt is refused with a
  warning. (#532)

---

## v0.72.16 — 2026-09-02

### Fixes

- **Seats and sandboxes keep their real GitHub auth on branch-pinned work:
  the runner no longer exports the worker's control-plane bearer as
  `GH_TOKEN` on ref-bearing work items.** `QueuedWork.AuthToken` is the
  worker's runtime bearer for heartbeat, result post, and session preflight
  — never a GitHub token — yet a queued `Ref` made the runner copy it into
  `GH_TOKEN`, where the env composer's Spec-wins precedence let it clobber
  the seat's real `gh` auth (or a provisioner-stamped short-lived git token
  in a sandbox). Every `gh` call on such a run then failed with 401 while
  presenting the control-plane bearer to api.github.com — and with
  interactive items about to carry a ref for branch-pinned checkouts, every
  such seat would have hit it. The export is removed for every work type and
  mode; GitHub access continues to come from the host environment and the
  credential snapshot, and a ref only pins the checkout. Pinned at the
  env-build and composer layers, and the teardown backstop is pinned as
  unreachable for interactive work items. (#530)

---

## v0.72.15 — 2026-09-02

### Fixes

- **A launched worker whose discovery record is merely slow to publish is no
  longer abandoned while it is still alive and running un-adopted — and if
  the daemon does give up on it, it now stops the worker instead of leaving
  it running.** The wait for the discovery record now continues past the
  ordinary launch deadline for as long as the launched process stays alive,
  instead of giving up on a bound sized for an unloaded host's cold start; a
  process that dies still ends the wait immediately with a definite failure.
  If the extended wait is exhausted with the process still alive, the daemon
  now stops it (by process group, since no controller or durable record was
  ever published for it to release through) and reaps it before returning
  the failure, rather than leaving an unrecoverable, un-adopted process
  running to completion on its own. A refused stop signal is now classified
  by re-checking whether the process has actually exited rather than treated
  as a failure outright, and a launch that can be neither probed nor safely
  signalled now refuses to signal an unverified process identity instead of
  guessing. (#528)

---

## v0.72.14 — 2026-09-02

### Fixes

- **An interactive launch whose adoption-batch commit answer was lost (a
  transport error, a client deadline, or a server error after the request
  went out) no longer strands the host with a session that has no process
  and nothing left to release it.** The daemon now resolves the ambiguity
  from inside the launch instead of leaving it to an asynchronous pass that
  could never see the session: it re-drives the batch commit once on a
  bounded budget, and if that does not land on a definite outcome, it stops
  the harness, records and publishes the lineage quarantined, and consumes
  the resulting termination proof to discharge the session's recovery
  obligation — all off the daemon's sequential accept path, so sibling
  launches, heartbeats, and local control requests are no longer blocked for
  the multi-minute duration of the resolution. (#526)

---

## v0.72.13 — 2026-09-02

### Fixes

- **Stage-budget limits set only through the legacy top-level field are now
  honored during preflight, not just at spawn, and can no longer silently
  overwrite an already-admitted budget.** The compatibility mirror for stage
  budgets is now forwarded into daemon preflight and reconciled through one
  shared constructor on both the preflight and spawned-agent paths; work
  carrying an admitted execution receipt now rejects a missing, added, or
  changed legacy value instead of having it silently overwrite the
  authoritative budget, while work with no receipt can still adopt the
  legacy value as before. (#499)

- **A `codex` session's remote plugin catalog is now cached and reused
  across sessions instead of being re-fetched cold on every single launch,
  and abandoned session homes left behind by a crash or daemon restart are
  now reclaimed instead of accumulating forever.** Only the shared,
  content-hashed plugin catalog is reused — everything else in a session's
  isolated home stays exactly as isolated as before. Reclamation only ever
  deletes what this feature itself created and can prove it created,
  preserves whatever a session needs to resume, and fails closed (treats a
  directory as still in use) whenever it cannot fully prove otherwise,
  including for the one session type that carries no verifiable process
  identity at all. (#506)

- **A single stalled or refused step in the session-shim daemon path no
  longer takes down more than the session it belongs to.** A session whose
  adoption record appeared just after the daemon's launch deadline used to
  hang forever with capacity consumed; the daemon now polls briefly past the
  deadline and adopts on identity match. A refused adoption-batch commit
  used to strand the whole host — every poll returning an error until a
  manual restart; it now retries a definite refusal with bounded backoff
  and, on exhaustion, presents the affected session as quarantined rather
  than dropping it silently. A durable-adoption failure for one session used
  to abort startup for every other session on the host; it now quarantines
  just that one session and lets the rest compose normally. (#507)

- **A closed-source-content violation involving a real contributor's
  filesystem path is now blocking on any changed file, not just visible in
  a non-gating report.** The repository's boundary linter already correctly
  flagged tracked linter-cache blobs carrying a real absolute path, but that
  scan was report-only, so the finding printed into logs nobody gated on and
  the content shipped anyway. Changed files are now scanned and blocked on
  this one violation class as part of every pull request and push to
  `main`. (#519)

- **A gateway or local-serving cell whose vendor identity differs from its
  model's actual author no longer gets falsely denied before spawn.**
  Receipt-bearing admission required the endpoint's vendor-surface identity
  (which wire dialect a request is spoken to) to equal the model's author,
  but those only coincide for first-party direct cells — every gateway,
  OpenAI-compatible aggregator, and local-serving cell legitimately diverges
  and was rejected outright before ever reaching the harness. A vendor
  identity substituted after admission is still denied via the existing
  payload-digest check. (#520)

- **A daemon that loses an adoption-batch commit's answer no longer strands
  itself at a stale revision.** When the control plane's reply to a commit
  was lost after the commit itself succeeded, bounded reconciliation kept
  re-preparing and kept hearing "the expected revision changed" — because it
  had, by exactly the batch this daemon sent — until it gave up and served
  every heartbeat and credential receipt against a superseded revision,
  unusable until authority state was hand-edited. The daemon now recognizes
  an advance that is exactly one step past its last commit, whose digest
  matches the batch it just sent, and adopts the control plane's echoed
  receipt as its own outcome instead of re-committing or stalling. A restart
  that re-presents a still-live session at a higher generation and gets
  refused for that one session now quarantines only that session instead of
  aborting the whole host's startup with durable sessions off. A durable-write
  receipt that merely arrives late is now retried instead of dropping the
  connection and reaping two otherwise-healthy sessions; the default
  control-plane-stall grace before a session is treated as truly orphaned
  widens from 90 seconds to 15 minutes, and is now tunable on an installed
  host. (#522)

- **A relay-stamped system-attributed carriage return can no longer be
  mistaken for a literal newline by a client's paste-detection heuristic.**
  When an upstream connection stalled and then flushed queued frames
  back-to-back, a bare CR/LF written on behalf of the daemon itself could
  land in the same read as user-typed output, and pacing enforced only at
  send time was lost. Writes attributed to the daemon are now paced at the
  actual write boundary with a keystroke-scale gap, and any dangling
  bracketed-paste region is closed first so the daemon's own bytes never
  land inside an abandoned paste. Human input is never delayed by this.
  (#523)

- **A pinned `<provider>/<model>` selection for the pi harness no longer
  fails on its first turn.** pi accepts a provider-prefixed model pin to
  select one of its own built-in providers, but the harness always forwarded
  the full prefixed string as the wire model id to its injected default
  provider, which a direct-hosted endpoint rejects as an unrecognized code.
  A pin naming one of pi's documented built-in providers is now routed
  natively with the bare model id and its credential mirrored onto that
  provider's own environment variable; a launch-time preflight now also
  denies spawn with an actionable error when the resolved provider/model
  pair isn't actually in pi's own catalog, instead of failing on the first
  turn after the process is already running. (#524)

### Chores

- **The linter cache directory is no longer tracked in the repository.** The
  ignore rule previously matched the wrong directory name, so
  machine-specific, path-embedding cache blobs were being committed on every
  run; the rule now matches the directory golangci-lint actually writes to,
  and the already-tracked blobs have been removed from tracking (working
  trees are unaffected). (#505, #521)

## v0.72.12 — 2026-08-31

### Fixes

- **Forced re-registration after a lost worker registration no longer
  publishes stale capacity for a session-shim-attested daemon.** Registration
  capacity used to zero out only when the caller explicitly requested
  auth-only recovery, so a daemon that had already composed durable sessions
  after boot could re-register with a nonzero capacity while its session-shim
  attestation was still enabled — a claimable slot the platform's auth-only
  guard correctly refuses, looping the re-registration instead of recovering.
  Capacity now derives from the same session-shim option that governs the
  attestation itself, so any session-shim-attested registration — forced or
  not — publishes zero capacity until adoption completes. (#495)

- **The codex bootstrap app-server's stderr is captured instead of
  discarded, so a crash during spawn is diagnosable from the log alone.**
  Named interactive sessions spawn a bootstrap `codex app-server` process
  that a PTY client attaches to over a local socket; when that process died
  mid-startup, the client only observed a dropped socket and exited clean,
  hiding the real cause. Its stderr is now held in a bounded, redacted ring
  buffer (last 64KiB, tail-excerpted) shared with the headless app-server,
  surfaced in a structured, level-differentiated line on every exit — logged
  exactly once per process — and attached as a bounded excerpt to
  spawn/lifecycle errors. Values shaped like bearer tokens, API keys, and
  donmai's own machine-token format are redacted before anything is logged
  or returned. (#496)

- **Named codex interactive sessions no longer fail spawn when the naming
  read-back races the rollout flush.** The read-back verification issued
  right after naming a session's thread could land before codex's
  app-server had finished flushing that thread's rollout metadata to disk;
  the resulting transient error was treated as a spawn failure and killed
  the session seconds after start, most reproducibly on hosts with slow
  disk I/O. That specific error shape now gets a bounded exponential-backoff
  retry; any other error, including an unrelated failure with the same error
  code, still fails immediately, and an exhausted retry surfaces the genuine
  underlying error with the attempt count folded in for diagnosis. (#497)

## v0.72.11 — 2026-08-31

### Fixes

- **Interactive sessions with kit or extension tools configured no longer
  fail at spawn with a tool-lifecycle receipt mismatch.** The daemon's
  preflight compiled a `ToolLifecycleReceipt` without ever applying the
  embedder's additional-extension decorator (the seam kit-provided tools and
  a2a tool registration append onto a spec's additional extensions), while
  the real spawn's own receipt recompute did apply it — so any embedder that
  registered the decorator saw the two entry points disagree and the session
  refused to start, ~2s in, on a receipt the preflight had already admitted.
  Both compile sites now derive additional extensions through one shared
  reconciliation constructor, matching the existing pattern used for the
  resolved model profile and the repository-authority sandbox override. The
  runner's own prepared-source self-check also logs a structured line naming
  the drifting field(s) on this failure class, so it stays diagnosable from
  the runner log alone. (#493)

## v0.72.10 — 2026-08-30

### Fixes

- **The attach client recovers from a stale PTY epoch instead of treating
  every stale rejection as terminal.** A transient network blip that minted a
  fresh epoch on the relay side used to end the host leg immediately, even
  when the local process still held valid authority. Every token refresh is
  now bound to the immutable spawn-time authority and the local PTY epoch
  (epoch 0 remains a valid legacy value); a same-epoch stale rejection is
  retried under a finite, capped backoff window, redialing with fresh
  authority, while a confirmed successor or foreign-session grant still ends
  the leg right away. (#490)

- **A receipt-bearing session that fails preflight for a known reason keeps
  that reason even when the receipt itself fails to persist.** A denied
  preflight's typed reason used to be discarded whenever the durable audit
  write of the adaptation receipt failed, surfacing only a generic
  persistence error to the caller. The daemon now preserves the original
  typed denial alongside the persistence failure, and NACKs gain an
  additive, versioned reason field that the daemon advertises only for the
  one denial it actually produces; unrelated authority or tool-lifecycle
  mismatches from the preflight reconciliation path stay outside that closed
  reason. (#491)

---

## v0.72.9 — 2026-08-30

### Fixes

- **Fresh named codex interactive sessions no longer fail with "No saved
  session found".** The interactive launch treated any session name as a
  signal to resume; since the platform names every session, every fresh codex
  spawn tried to resume a thread that had never existed. Fresh sessions now
  launch a new app-server thread and name it before the first turn; resuming
  is gated behind an explicit attach signal that requires a thread id and
  proves the target exists before any side effect, failing closed with a
  typed error otherwise. Teardown of named sessions no longer reports a
  spurious cleanup failure. (#487)

- **Receipt-bearing spawns with a declared repository no longer refuse with a
  tool/lifecycle adaptation mismatch.** The daemon's execution preflight never
  saw the repository-driven sandbox settings the spawn path applied, so the
  persisted adaptation receipt disagreed with the spawn-time application. Both
  lanes now derive the repository sandbox through one shared reconciliation,
  and adaptation mismatches name the differing fields (digests only). (#485)

- **Session-shim child output is captured instead of discarded.** Shim-hosted
  session processes wrote stdout/stderr to /dev/null, hiding every spawn-time
  error. Output now lands in a digest-named, size-capped, credential-redacted
  per-session log under the daemon state home, cleaned up with the session's
  other artifacts and maintained across daemon restarts. (#485)

---

## v0.72.8 — 2026-08-30

### Features

- **Session names reach native harnesses.** One optional canonical
  `sessionName` is carried through queued work, daemon session detail, runner
  translation, and `agent.Spec`; fresh sessions are projected into the native
  Claude and Pi `--name` startup flags, and Codex app-server threads are named
  before their first turn (named interactive Codex sessions use a bounded
  per-session Unix-socket app-server with native `resume --remote` attach).
  Empty names and existing native resume targets are unchanged. (#480)

- **The public Go client and `agent chat` CLI can carry an idempotency key and
  read durable prompt receipts.** `ChatSessionRequest` accepts an optional
  `IdempotencyKey`, exposed as `agent chat`'s new `--idempotency-key` flag for
  safe prompt retries. `ChatSessionResponse` gains typed `DeliveryTier`,
  `Disposition`, `IdempotencyKey`, `Code`, `Error`, `RecoveryAction`, and
  `MissingFields` fields, so callers can read a durable receipt's delivery tier
  and terminal disposition (e.g. `held`) instead of only a `delivered` boolean;
  `agent chat`'s status line now prints the response's disposition when
  present. Server behavior is unchanged. (#481)

### Fixes

- **Preflight and spawn now build the harness authority from the same
  inputs.** The daemon's execution preflight compiled its prepared harness from
  the operational payload alone, while the spawn path also applied the session
  detail's sibling `modelProfile`/`resolvedProfile` (model, effort, provider
  config, endpoint, credential id). The first receipt-bearing interactive spawn
  therefore failed `ApplyPreparedHarness` with an authority-digest mismatch.
  Both lanes now call one shared `runner.ReconcileResolvedProfile`, and the
  preflight forwards the sibling fields. `ApplyPreparedHarness` reports an
  `AuthorityDriftError` naming the drifting projection fields (digests only,
  never raw values). The digest algorithm is unchanged, so receipts persisted by
  earlier daemons stay valid; a child binary older than this release cannot read
  the new per-field digests, so do not roll a daemon back across this version
  while receipt-bearing sessions are active. (#482)

---

## v0.72.7 — 2026-08-30

### Features

- **Donmai now ships a standards-native A2A v1 client and CLI.** The public
  `a2a` package implements strict JSON-RPC v1 task, message, artifact, Agent
  Card, tenant, extension-negotiation, error, and polling contracts. Standalone
  users can run `donmai a2a send|get|list|cancel` against an explicit Agent Card
  or embedder-provided peer, with per-request authorization and native protocol
  JSON output. Embedders opt in explicitly, so platform-specific directory and
  inbox extensions can coexist without shadowing the formal operations or the
  embedder's root initialization and authority setup.

### Fixes

- **Interactive Pi sessions protect their harness state throughout the live
  session.** Checkout-local state is excluded from normal git status and
  backstop commits, while destructive headless commands that target the active
  session-state directory fail closed. A session can no longer delete the
  files its own harness is still using and continue indefinitely without a
  terminal fact.

---

## v0.72.6 — 2026-08-30

### Fixes

- **Direct runner launches now publish the platform-minted session MCP bearer
  through the generic token-file rail.** When no provisioning daemon already
  owns `MCP_GATEWAY_TOKEN_FILE`, the runner creates a private mode-0600
  bootstrap file for the session and removes it at teardown. Existing refreshed
  files remain authoritative, worker/runtime bearers are never projected onto
  the session rail, and bearer bytes remain absent from child environment
  values and serialized work payloads.

---

## v0.72.5 — 2026-08-30

### Fixes

- **Interactive Codex sessions now use their platform-minted session MCP
  authority exclusively.** Each on-platform PTY launch receives a private,
  lifecycle-bound `CODEX_HOME` with an explicit empty MCP baseline;
  file-backed Codex login is projected into it without copying the operator's
  configuration, explicit environment auth is seeded through Codex's own login
  command into an ephemeral private file store, and keyring/ambiguous auto
  storage fails before spawn because it cannot be projected to another home
  safely. Multiple nonempty session/ambient auth sources are refused as
  ambiguous; after seeding, every recognized Codex auth variable is blanked for
  both readback and PTY so the verified private store is the sole authority.
  The worktree is marked untrusted for Codex config loading while
  retaining repository access. Codex's own list readback must contain exactly
  the requested server names, and each server's strict `mcp get` readback must
  match its complete transport, headers, timeouts, status, and empty tool-filter
  authority before the PTY starts. Ambient user, project, plugin, or managed
  config can therefore neither add another server nor merge fields into the
  runner-authored `/api/mcp/<sessionId>` server. The private
  home is removed on preflight failure, spawn failure, child exit,
  cancellation, or stop. Claude's existing per-session
  `--mcp-config --strict-mcp-config` boundary is unchanged.

## v0.72.4 — 2026-08-30

### Fixes

- **A live session can no longer delete the harness state directory it is
  running out of.** A seat ran `git status`, saw the harness's own session
  state directory reported as untracked, deleted it, and the live session ran
  on against paths that no longer existed — no error, no terminal event, just
  "Working…" forever. Both halves of that are closed, because either one alone
  leaves the loss reachable. Enforcement: the bash adjudicator now refuses, as
  a built-in rule no allow pattern can override, any command that deletes or
  moves away the session state directory or anything inside it —
  `rm`/`rmdir`/`unlink`/`shred`, a `mv` whose source is inside it, a `find`
  rooted at it with a deleting action, and a forced `git clean` that names it
  or sweeps the whole worktree. Compound one-liners are split into segments
  first: the observed loss hid its deletion in the third of four. The refusal
  text says what the directory is and that the harness reads it for the
  session's life, so the model learns the constraint rather than just hitting a
  wall. Motive: materializing a session's state now appends the state directory
  to the checkout's own git exclude file, resolved through `git rev-parse
  --git-path info/exclude` so a linked worktree gets the file git actually
  reads — idempotent however many sessions start, never touching the tracked
  `.gitignore`, a silent no-op outside a git checkout, and best-effort, because
  git hygiene must not be able to fail a spawn. Stated limit: the adjudicator
  runs only on the headless lane; the interactive PTY lane has no round trip by
  design, so there the exclude — not the deny — is what keeps the directory
  from reading as deletable junk.

- **Every harness's state directory is excluded at provision, and the backstop
  unstages all of them.** Two lists were deciding what counts as harness state
  and neither knew about the other: the backstop's top-level unstage list named
  exactly one directory, and the git exclude named exactly one other. Every
  other checkout-resident state directory — the project-local configuration a
  harness CLI writes into its working directory — was eligible for a backstop
  commit AND showed up as untracked junk, which is the condition that got a
  live session's storage deleted. `runtime/harnessstate` is now the single
  source of truth: one table whose rows carry who writes each directory and
  what is lost with it. The backstop's top-level exclude list is that table,
  the runner's state-directory constant is that table's runner row, and the pi
  harness's own constant is its pi row, so the names cannot drift. The exclude
  writer iterates the whole table and the workarea provision step calls it, so
  a session's state is quiet in `git status` for every harness, not just the
  one that happened to be fixed. `.donmai` is deliberately not in the table: it
  is the repository's own tracked configuration and a session may legitimately
  edit and commit it — only its generated code-index subdirectory is excluded,
  and that rule stays where it already lives. A repository-free session still
  invokes no git at all: provision skips the exclusion for the empty strategy,
  and the writer answers "not a checkout" structurally, by a `.git` lookup up
  the tree, before it would spawn anything.

## v0.72.3 — 2026-08-29

### Fixes

- **A quarantined session-shim lineage that ends now leaves through its own
  terminal evidence, and the daemon publishes the projection change that
  removal makes.** The installed-artifact acceptance seam's helper is a real
  mini-shim lineage: it owns a real child process group, reaps that group on
  the way out, verifies the exact recorded incarnation is gone, and publishes a
  real terminal tombstone before withdrawing its discovery record. Clearing
  that quarantine therefore routes through the ordinary tombstone reconcile —
  the lineage is reported as `shim_terminal_tombstone` terminal evidence and
  the recovery obligation resolves — instead of staging an `abandoned`
  disposition. An abandoned obligation is a shim-absent attestation: it closes
  what the daemon owes the composer and never what the session owes the fence,
  so a lineage cleared that way held its session's release predicate forever
  and that session could never terminalize. The cleared-disposition machinery
  is retained for composers that use it; nothing in the daemon produces it now.
- **Tombstone reconciliation no longer drops sibling state or publishes
  nothing.** Withdrawing one terminalized incarnation kept the durable
  forwarded high-water of any lineage that still shares its lifecycle identity
  — previously the whole identity's high-water went with the sibling, and a
  surviving session's fence correlation regressed to zero. The acceptance clear
  republishes the projection it changed, because a heartbeat that disagrees
  with the last committed batch demotes the host to draining.
- **Every adoption-batch section is ordered at the one place every batch passes
  through.** The tombstoned section was ordered by nothing but append order,
  which the receiver refuses as soon as one lifecycle identity has two terminal
  incarnations.
- **A terminal observation the daemon already made durable is no longer thrown
  away when its acknowledgement cannot be delivered.** The cursor
  acknowledgement is the SHIM's replay position, and a shim that published Exit
  and then closed has nothing left to replay; failing to deliver it used to
  abort the consume loop before the terminal outcome was reported, leaving a
  session quarantined `socket_unreachable` with its harness already reaped —
  which §D10 calls unresolved rather than ended, and which no later stop could
  reach.
- **A reaped harness leaves its proof even when the host stops waiting.** The
  shim now publishes its tombstone BEFORE the best-effort delivery that follows
  it (the selected-v3 pump flush and the durable-ack wait), and the runner's
  grace for that finalization is derived from the shim's own bound instead of
  being a second number picked beside it. The two were equal, so the wait could
  expire in the same instant the tombstone was about to be written: the process
  exited, a provably-reaped harness left no proof at all, and no live shim
  remained to run the orphan clock.
- **A sibling incarnation's tombstone no longer releases a live lineage.** The
  claim-release predicate now requires every lineage this daemon holds for an
  identity to be proven, not just some lineage of it, and the registry no
  longer writes the identity-only tombstone alias while another incarnation of
  that identity is still live — a v1 reader could otherwise conclude a running
  session's harness group had been reaped.
- **One tombstone is reported once, and a NON-OWNING reconcile pass never waits
  for the pass that owns the report.** The reconcile runs from every occupancy
  and heartbeat surface; concurrent passes serialize per incarnation, a
  committed handoff is never re-committed, and a refused one backs off instead
  of being re-POSTed on every poll. A pass that does not own the handoff used to
  block for the tombstone settle window while the owner's own bound is the
  platform callback timeout — a heartbeat surface stalled on a remote round trip
  it could not shorten. It now skips the lineage instead. The pass that DOES own
  the handoff still runs the report synchronously, and must: the lineage stays
  listed as quarantined until its terminal evidence is durably accepted, because
  the composer's obligation for it is active until then and the completeness set
  it checks each batch against is the quarantined section. Withdrawing early
  would make every batch composed during the round trip report a live obligation
  as terminal. The per-incarnation handoff mark is also dropped once the proof
  is off disk, instead of being retained for the daemon's life.
- **Owning the handoff mark is no longer taken as proof the lineage is still
  there to hand over.** A reconcile pass reads the tombstone BEFORE it claims
  the mark — a registry round trip must not run under the shim lock — and the
  owner's success path disposes the proof and then forgets the mark, since
  nothing can rediscover a lineage whose tombstone is off disk. A pass
  descheduled between its own fetch and its claim therefore woke to an empty
  mark map, claimed a lineage that had already left the quarantine projection,
  and committed the stale tombstone it was still holding a second time. The
  handoff now re-reads the quarantine projection — the source of truth for what
  may still be reported — under the lock before it reports anything, and
  releases the claim with no report and no retry when the incarnation is gone.
- **A published terminal proof freezes the acknowledgement rail instead of
  closing it.** The tombstone is written before the courtesy waits that follow
  it, and one of those waits is for the controller's acknowledgement of the
  Exit sequence — so refusing every acknowledgement from the instant the proof
  landed made the shim refuse the exact receipt it was waiting for. Every
  terminal exit then burned the full flush bound, and the controller acted on
  the refusal. An acknowledgement at or below the frozen terminal sequence is
  now honoured normally (it is precisely the cursor an adopting controller
  resumes from); only a claim BEYOND it — a sequence the reaped harness can
  never have allocated — is refused `exited`.
- **A terminal refusal no longer drops the connection the shim is still
  flushing its Exit on.** Both the controller read loop and the daemon's
  off-path cursor acknowledger treated `exited` as a dead socket and closed.
  The Exit HostFrame that ends the session travels on that same connection, so
  closing it diverted the lineage out of the terminal path and into the
  disconnect path: no lifecycle end was emitted — the only thing that clears
  the per-session detail cache — and the fallback republished a whole adoption
  batch that flipped the host out of adoption completeness until its next beat.
  A genuine persistence failure still drops the connection, because the cursor
  may never claim a sequence the shim did not durably store.
- **The identity-only tombstone alias is decided from this identity's own two
  files.** It used to scan and decode the whole registry on every tombstone
  write, under the shim's record lock on the terminal path: one unreadable file
  belonging to an unrelated session suppressed the alias for everyone, a DEAD
  sibling's tombstone counted as evidence of a LIVE sibling, and the cost of
  finalizing one shim grew with every other session on the host.
- **The incarnation-scoped release pre-check is strictly incarnation-scoped.**
  It consulted only the per-correlation proofs, so a tombstone naming this exact
  incarnation in the scalar field was refused and the pre-check answered
  `reconcile` for sessions the predicate it guards would have released. The
  scalar adopted receipt names no shim id and no epoch, and the set the
  pre-check enumerates is the set of lineages that REMAIN live for the identity
  — a terminalizing path drops its own entry before it asks — so a receipt can
  never be an answer there: every member of a non-empty remaining set is a
  sibling whose harness is still running. The receipt keeps its admissibility
  where the release predicate already grants it, on the path taken when no other
  live lineage is left.
- **The acceptance clear's own deadline is strictly larger than the longest
  wait one reconcile pass can spend inside it.** It equalled the tombstone
  settle window exactly, leaving zero margin: one contended pass consumed the
  whole budget and the clear then reported a timeout for a lineage that was
  reconciling correctly. The bound now counts the TWO callback round trips one
  pass can make — host identity, then the terminal evidence handoff — each
  bounded separately.
- **A durable terminal handoff releases its in-flight mark however it leaves.**
  The mark was cleared by the explicit calls below each exit, and the reconcile
  runs on control-API handler goroutines where a panic raised inside a
  downstream callback is recovered rather than fatal — so a panicking resolver
  or evidence hook left the mark set for the daemon's whole life, every later
  pass skipped the lineage, and it stayed projected quarantined and charged
  against capacity forever. The release is a defer now, and a pass that reported
  its evidence but withdrew nothing (the row left by another route mid-handoff)
  no longer disposes the on-disk proof, which is then the only artifact left
  that can prove the incarnation ended.
- **A batch receipt can no longer fabricate a cleared disposition.** The daemon
  has no producer for the cleared/abandoned disposition any more, but the
  receipt's echo of it is still copied and retained — so the exact-echo
  validation is retained with it. An abandoned disposition is the one outcome
  that closes an obligation with no terminal proof behind it, and a retained
  field nothing validates is a field a receiver can invent for free.
- **Every tombstone disposal withdraws the discovery record first.** A shim
  publishes its tombstone and then removes its record, so a crash between the
  two leaves both on disk by design; disposing the proof first collapses
  "terminal, proven" into "a record whose process is gone", which is classified
  as stale and left unresolved with no evidence remaining to reach the other
  conclusion. The quarantine reconcile disposed without withdrawing at all, and
  the startup adoption path disposed without withdrawing either.
- **A shim that refuses a late acknowledgement because its terminal proof is
  published no longer costs a quarantine publication.** That refusal is a fact
  about the lifecycle, not a broken socket: it now arrives as the actionable
  `sessionshim.ErrShimExited` sentinel, and the disconnect path consumes any
  terminal proof BEFORE it publishes. Measured on an installed host, reading it
  as a transport failure published a quarantine for a lineage whose tombstone
  was already on disk, which drew a heartbeat 409
  `SESSION_SHIM_ADOPTION_REVISION_STALE`, armed commit-outcome reconciliation
  and needed a second publication to undo — 26 seconds of churn to reach an
  outcome the shim had already handed over.
- **A quarantined lineage's terminal evidence no longer carries an adoption
  correlation.** The obligation the composer holds for a quarantined lineage is
  quarantined-kind and resolves on lifecycle identity plus shim id and process
  epoch; attaching a retained adoption receipt asked the receiver for the
  adopted-kind predicate instead, which matches nothing once the lineage has
  been reported quarantined. Measured on an installed host: the terminal
  observation committed while the obligation stayed `active`, after which every
  complete batch was refused `adoption_batch_live_lineage_omitted` and the host
  could not recover.

**LOCK-STEP.** These changes move the terminal handoff onto the exact
shim/process incarnation, and a downstream binary that embeds this library
composes its own carrier close on top of it. Before shipping this, that binary
must close its carrier by shim id AND process epoch, never by lifecycle
identity alone: one identity can hold a terminalized lineage and a live one at
the same time, and an identity-scoped close reaches the wrong one. Release the
embedding binary in lock step with this library.

## v0.72.2 — 2026-08-28

### Fixes

- **Blocked terminal execution facts now land in runner-owned order, and
  `pr.opened` facts fail closed to declaration-authorized GitHub identity.**
  A blocked run now emits `session.blocked` before any terminal `pr.opened`
  and before the sole `session.ended` record, so deliberate agent refusal is
  preserved as an explicit terminal fact instead of being inferred later. In
  the same terminal sequence, the runner emits `pr.opened` only when the
  declaration authorizes the canonical GitHub repository slug and the provider
  supplies the complete pull request identity (number, repository, URL, base
  branch, and head branch). Retargeted local checkouts and foreign Git origins
  no longer count as authority; when that proof is absent or incomplete, the
  runner keeps only the URL in terminal completion metadata and omits
  `pr.opened` entirely.

## v0.72.1 — 2026-08-28

### Features

- **Runtime execution events can be durably journaled and uploaded when the
  composing control plane explicitly advertises support.** The runner writes
  normalized, secret-free event records to a state-home journal before a
  background uploader sends bounded batches. Unacknowledged records survive
  process restarts and worktree deletion, transient failures retry without
  blocking provider output, permanent record failures are quarantined with
  crash-safe acknowledgement recovery, and terminal shutdown performs a
  bounded drain. The path remains off unless queued work includes the additive
  `execution-event-ingest` capability, preserving mixed-version behavior for
  standalone and older compositions.
- **Pi interactive profile v3 now declares
  `pi_additional_extension_registration`.** Real bare-PTY conformance proves
  the extension's registered tool and one safe invocation/receipt; MCP
  delivery remains `unsupported` (unchanged).

## v0.72.0 — 2026-08-28

### Features

- **An acceptance-cleared quarantine is reported as an explicit abandoned
  disposition instead of silently vanishing from the projection.** The
  adoption batch gains a top-level `cleared` section, sibling to
  adopted/quarantined/tombstoned: each entry names a currently-quarantined
  unterminated lineage by its exact lifecycle identity and carries
  `disposition: "abandoned"` (the only admissible value — absence of evidence
  proves unobservability, never death) plus a closed reason token. Previously
  the token-gated acceptance quarantine-clear dropped the helper from the
  daemon's quarantine projection and the next published batch simply OMITTED
  the lineage; the control plane, still holding an active recovery obligation,
  refused the batch as incomplete, the next heartbeat disagreed with the last
  committed set, and the host was demoted to draining permanently. The clear
  now stages the entry, publishes it through `cleared`
  (reason `acceptance_clear_without_terminal_evidence`), keeps projecting the
  lineage quarantined on the heartbeat while the commit is in flight, and
  forgets it locally only after the batch receipt echoes the cleared entry
  exactly — a receipt that fails to echo is refused and the lineage stays
  projected and staged for the next publish. The production remover is
  unchanged: terminal evidence still leaves through the tombstone lane, and
  genuine omission is still refused.

### Fixes

- **An ambiguous adoption-batch commit reconciles instead of stranding the
  daemon one revision behind forever.** A batch commit that failed with a
  transport error, deadline, or 5xx was treated exactly like a decoded
  refusal: roll back and keep beating the last-committed projection. When the
  control plane had actually stamped the batch (the request applied; only the
  answer was lost), the daemon then presented a superseded adoption revision
  on every beat, the control plane refused each one with the closed
  revision-stale conflict, and every clear/republish retry was refused with
  it — permanently. Commit failures are now classified: a decoded refusal
  keeps today's rollback exactly, while an outcome-unknown failure (the new
  `ErrSessionShimCommitOutcomeUnknown` sentinel a composing `OnAdoptionBatch`
  wraps transport/deadline/5xx failures in; context deadline/cancellation and
  `net.Error` chains classify without it) schedules a bounded reconciliation:
  one credential refresh through the ONE refresher learns the control plane's
  committed revision (the refresh receipt already carries it), and the
  COMPLETE current batch republishes through the existing publish path at
  that authority — a staged cleared entry rides the republished batch and
  still drops only on a confirmed exact echo. A beat answered with the closed
  revision-stale conflict now arms the same reconciliation instead of
  skipping forever. The heartbeat presents the last-committed projection
  until the republish confirms; a reconciliation republish is a commit
  attempt, never an announcement. The loop's bounds are derived, not chosen
  (attempts = the adoption-publication pipeline depth; backoff = the
  per-callback bound), and exhaustion leaves the daemon serving and beating
  the last-committed projection. The new `SessionShimScopeAuthority(scope)`
  getter exposes a clone of the retained non-secret scope receipt so a
  composer can re-resolve its expected revision after a revision-stale
  refusal or an ambiguous commit.
- **A refused restart preflight names its cause on the wire, once.** The 409
  refusal kept the single closed top-level code `restart_preflight_refused`
  but carried no cause, so a caller could not tell a correct fence refusal
  from any other preflight failure — and the client then appended the
  server's fixed message to its own identical prefix, printing
  "daemon restart preflight refused: daemon restart preflight refused". The
  refusal body gains an additive closed `cause` token derived structurally
  from the refusing stage (`restart_fence_refused` for the durable-fence /
  acceptance-fence-acknowledgement stage; each remaining stage gets its own
  snake_case token; an unmapped stage answers the closed top-level code
  itself, never an open string), the refusal log line carries it, and the
  client error prints the prefix and the cause exactly once
  (`daemon restart preflight refused (restart_fence_refused)`).
- **A failed dynamic adoption publication rolls back to the last-committed
  projection and keeps the heartbeat alive.** A launch-time adoption raises the
  recovery barrier and drops the carrier-activation flag for the attempt; when
  the durable batch then failed, nothing restored that state — the heartbeat
  projection erred with "carrier activation is not complete" forever, every
  beat was skipped, admission stayed closed, and the host was stranded with no
  repair channel (ready-looking platform row, claims disabled, beats silent).
  The failure path now restores the exact pre-attempt posture (projection
  flags, pending-ack bookkeeping, readiness fence, lifecycle/spawner) when
  nothing durable committed, rings one immediate correcting beat that
  re-attests the state the control plane last acknowledged, and reopens
  admission on the same committed base. A publication whose batch DID commit
  but could not complete locally keeps admission latched closed as before, but
  the heartbeat lane is restored so the committed truth stays attested.
- **The durable adoption publication runs on its own budget, not the launch
  clock's remainder.** The batch prepare inherited whatever one or two seconds
  discovery and handshake left of the launch timeout and died on "context
  deadline exceeded" while its own retry policy still held a full budget. The
  publication pipeline (durable adoption, batch prepare, batch commit, carrier
  activation) now gets a bound derived from the existing per-callback bound
  times the pipeline depth; a claim that still cannot complete inside that
  budget NACKs through the same rollback, leaving the daemon beating and
  claimable.

## v0.71.0 — 2026-08-27

### Breaking

- **`SessionShimConfig.AcquireRecoveryScopes` receives the founding primary
  receipt.** The callback is now
  `func(ctx context.Context, attestation SessionShimHostAttestation, primary SessionShimScopeCredentialReceipt) ([]SessionShimScopeCredentialReceipt, error)`.
  `primary` is the primary scope's receipt exactly as the founding round trip
  resolved it (`Scope`, `WorkerHostID`, `AdoptionRevision`): the registration
  on the inline path, the declaring refresh on a deferred install. It is
  non-secret; embedders retain it for their own host-authority lookups instead
  of re-deriving it. Embedders that set the hook must add the third parameter.

### Fixes

- **The founding declaration resolves session-shim host authority, and nothing
  else may.** A deferred composition install demanded proof-v2 readiness inside
  the very refresh that first presented its attestation, and an embedder whose
  readiness resolver answers for the primary host could not answer before that
  refresh's receipt existed. The only other way to learn the host id was to
  present the attestation outside the credential refresher's lock, which raced
  the running lanes: the control plane saw the posture flip-flop, answered an
  attestation conflict, and revoked the losing credential. The readiness check
  is now deferred for the founding refresh alone — it runs once the primary
  receipt is retained and handed to the embedder — and every other refresh
  checks readiness before adopting, exactly as before.
- **An install abandoned mid-window no longer leaves the daemon refusing all
  work.** While a composition install is pending, the daemon already presents
  the composed attestation, so a poll tick or heartbeat projection resolve
  could consult the embedder's readiness resolver before the founding receipt
  existed and withdraw admission (spawner paused, state recovering, every
  `AcceptWork` refused). A successful install self-heals through the
  acknowledged heartbeat; a failed one rolled back the identity but left the
  withdrawal standing. The rollback now restores the admission its own window
  closed.
- **An install that fails after the control plane accepted its attestation
  withdraws it.** The rollback re-declares the stand-down as soon as the
  declaring round trip was accepted, not only once the receipts and readiness
  behind it had also succeeded. A refresher left presenting a composition for a
  daemon that is standing down was the same flip-flop from the other side.

---

## v0.70.0 — 2026-08-27

### Breaking

- **A composed session-shim configuration may now be installed after `New`.**
  `Daemon.InstallSessionShimComposition` and `Server.StartBeforeDaemon` are new
  public surface, and `SessionShimOwnsSession` reports ownership through the
  live generation rather than a captured answer. Embedders that still pass
  `Options.SessionShim` to `New` keep today's semantics exactly — the inline
  path is unchanged, including its startup safety checks.

### Features

- **Daemon readiness no longer waits on the durable-session composition.**
  Readiness used to sit behind work whose duration the host does not control: a
  registration round trip, and a startup adoption pass whose failure aborted
  `Start` outright. On a healthy host that is a second; on a slow or wedged
  control plane it is a timeout, and every caller polling for ready — service
  installers most of all — inherited the wait.

  The control listener now answers before the daemon has started, so "still
  coming up" and "nothing is there" stop being indistinguishable, and a
  composition can be installed on a daemon that is already serving. The
  sequence is install → declare → adopt → announce: the declaration comes
  first because host authority resolves from credential receipts that do not
  exist until a round trip has happened, so adopting before declaring cannot
  work.

  Nothing announces the shim as active before the adoption pass completes, and
  new sessions are not handed to a shim while a composition is still pending —
  a host that came up fast must not claim to have recovered work it has not
  counted yet.

### Fixes

- **A late-published adoption revision no longer strands the claim lane.**
  Publishing an adoption revision raises an admission fence that only an exact
  acknowledged heartbeat clears. The reopening switch handled a daemon that was
  recovering, paused, or draining, but not one that was already running —
  every prior path reached the fence through `recovering`, so the case had
  never existed. A composition installed after startup never leaves `running`,
  so the daemon came up faster and then silently stopped claiming work.

- **Declaring a session-shim attestation can no longer mint a competing worker
  identity.** The declaration went through the runtime-token refresh, which
  falls back to a full re-registration on a missing endpoint — the documented
  mutual-eviction shape — to deliver an optional capability. It now uses a
  represent-only path with no such fallback.

---

## v0.69.2 — 2026-08-27

### Fixes

- **Successful `agent stop --json` responses now retain their durable receipt.**
  The optional nested receipt preserves its version, kind, storage-session
  identity, mutation identity, intent revision, terminal disposition, and
  idempotent-replay bit while the top-level session id remains the public id.
  Older servers that omit the receipt remain compatible.

  Receipt fields use the same bounded atom and secret-rejection policy as typed
  conflict receipts. Malformed or secret-bearing success content fails decode
  without reflecting the raw response.

  This is client projection only; downstream release and live idempotency
  acceptance remain separate.

---

## v0.69.1 — 2026-08-27

### Fixes

- **`agent stop` now preserves typed conflict receipts.** JSON callers receive
  the bounded stop-refusal fields before the command returns its nonzero exit,
  including retry and reconciliation metadata. Existing callers can still use
  `errors.Is(err, ErrConflict)`, while human output names the disposition
  instead of reducing every HTTP 409 response to a generic conflict.

  Error bodies are size-limited, parsed into a strict allowlist, and rejected
  when malformed, non-JSON, or secret-bearing; arbitrary response content is
  never retained or echoed.

---

## v0.69.0 — 2026-08-26

### Breaking

- **`SessionShimHostAttestation.Supported` is now `SessionShimSupportState`,
  not `bool`.** Embedders constructing the tuple move `Supported: true` to
  `Supported: daemon.SessionShimSupported`, and read it back through
  `Supports()` / `StandsDown()` rather than comparing to a boolean. The minor
  version moves rather than the patch because this does not compile for a
  downstream embedder without that edit.

  The type exists because a host needs to say three different things, and a
  `bool` can only say two. Absent (the zero value) stays absent: it marshals to
  no key at all, so a daemon that never had a session shim sends byte-identical
  registration requests. The new third state is an explicit stand-down.

### Features

- **A host can declare that it has no session shim.** A daemon whose durable-
  session composition degrades used to register in silence, which a control
  plane that had already recorded the host as shim-enabled could not
  distinguish from a daemon too old to speak the wire. It answered the
  registration with a conflict, `daemon start` failed, the service manager
  restarted it, and the control port never bound again — a permanent crash
  loop, entered by the first degraded boot after the feature had ever worked.

  `Options.SessionShimStandDown` makes the absence explicit on both the primary
  and per-organization registration lanes, and drops a cached credential minted
  under shim support so the declaration is not bottled up until that cache
  expires.

---

## v0.68.16 — 2026-08-26

### Features

- **Public session clients now preserve the work-before-working boundary.**
  `starting` is a first-class active status for session lists and watch
  surfaces, without being rendered as `working`. `timed_out` is a first-class
  terminal status, so stream and detail watchers stop instead of polling
  forever. Human and JSON output retain both values, the detail timeline names
  them distinctly, and unknown future status strings still decode without
  being discarded.

---

## v0.68.15 — 2026-08-26

### Features

- **A lineage this daemon can no longer see is now reportable.** There are two
  facts a daemon can hold about a shim that is gone, and only one of them is a
  tombstone. A shim that exits cleanly writes its own terminal record — exit
  code, last sequence, positive proof it reaped its harness process group. A
  shim that is SIGKILLed, or whose registry record is removed underneath it,
  writes nothing, and the lineage it left behind could not be reported at all:
  not tombstoned, because manufacturing a tombstone would forge the reap proof a
  claim release depends on, and not dropped either, because a complete adoption
  batch that omits a lineage the composer still holds is refused — along with
  every batch after it. `SessionShimAbsentAttestation` reports only what was
  checked: the recorded `(pid, start time)` pair is proven not to be running,
  and the registry record is gone. It is strictly weaker than a tombstone and
  the report path enforces that — evidence carrying both proofs is refused, and
  a partial attestation is refused outright rather than downgraded. The
  acceptance quarantine clear now attests before it forgets a lineage, and keeps
  the quarantine if that report is refused.

### Fixes

- **Quarantining a session no longer takes its host out of service.** The
  platform compares a heartbeat's quarantine set against the snapshot the last
  adoption-batch commit stored, byte for byte, and demotes a host whose beat
  disagrees. Two of the four places that change this daemon's quarantine set
  published the result and two did not — including the ordinary path where an
  adopted controller's stream ends without a terminal observation. A dropped
  socket therefore added a quarantined session the platform had never been told
  about, every following heartbeat was refused, and the host sat draining with
  its claims disabled until that shim happened to be tombstoned. The projection
  is now republished wherever it changes, and a test fails if a new call site
  changes it without publishing. The republish also retains its own receipt:
  committing a batch advances the host's adoption revision, the heartbeat
  attests the revision this daemon believes it is at, and discarding the receipt
  would trade one divergence for another.

---

## v0.68.14 — 2026-08-25

### Fixes

- **A busy session no longer loses its own control channel.** Selected-v3
  acknowledged every forwarded host frame through an fsync-backed round trip to
  the shim, on the same goroutine that drained the stream — capping the daemon
  at roughly one frame per fsync. The controller's priority event queue is
  bounded and fail-closed by design, so a consumer that fell behind did not slow
  the stream down: the socket reader dropped the connection. One dense terminal
  redraw was enough. The daemon then kept publishing the session as adopted
  against a socket it could no longer write to, so every later input, resize, and
  acknowledgement failed with "use of closed network connection" while the
  harness stayed alive and unreachable. A session adopted at startup hit this
  first, because it attaches to a harness that is already producing. The durable
  cursor is now persisted off the frame path: it still advances only on the
  shim's exact receipt, and a coalesced acknowledgement replays more after a
  restart, never less.
- **Dropping an adopted controller releases ownership.** A consumer that closed
  its own connection — a durable carrier refusing a frame, a sequence that did
  not advance — returned without releasing the session, leaving a dead entry in
  the adopted map for the life of the process. Those paths now take the same
  release the ordinary disconnect takes: the session is visibly quarantined,
  still charged against capacity while its harness runs, and writes are refused
  honestly instead of failing against a closed socket. A consumer whose
  connection ended can no longer evict a replacement controller that already
  owns the same session.
- **The daemon is no longer the first thing to give up on a burst.** The
  controller bounded its undrained event backlog by FRAME COUNT (192) while the
  shim bounds its own output ring by PAYLOAD BYTES (8 MiB). Both numbers answer
  the same question — how much host output may be in flight before this system
  admits it has lost some — and they were orders of magnitude apart, so the
  controller collapsed on volume the shim absorbs by design and the Gap the ring
  exists to declare became unreachable. The backlog is now bounded in payload
  bytes by `sessionshim.EventBacklogBudget`, which is defined AS the shim's ring
  budget, with a test that fails if the two ever diverge. Past the budget the
  reader still fails closed — it is the only goroutine that can receive a
  durable heartbeat receipt and must never park behind a consumer waiting on
  one — and hosts that run many sessions at once can lower the per-session
  budget through `SessionShimConfig.EventBacklogBudget`.
- **The acceptance seam can actually evict the shim's ring.** The seam exists to
  drive the ring past eviction so the real recovery path — one declared Gap, its
  exact recovery Snapshot, a continued sequence — is observable, but its own
  volume is about 50 KB of frames against an 8 MiB ring: 0.6%, so nothing was
  ever evicted and the run proved nothing while appearing to pass. Nobody could
  see it while the daemon's controller was collapsing first. A session launched
  while the acceptance-control seam is armed now carries a ring sized from the
  seam's own guaranteed volume, through the one optional key in the launch
  contract. It is never a default: without the private token file that makes the
  acceptance route exist, the launch environment is byte-for-byte unchanged.
- **A fail-closed stream drop says why.** Every such decision in the controller's
  read loop closed the socket silently, which left the reason invisible at every
  later caller. Each one now logs the session and the exact reason before
  closing.

## v0.68.13 — 2026-08-25

### Fixes

- **A session shim adopted after startup no longer waits out a heartbeat
  interval.** Publishing an adoption dynamically raises the recovery barrier,
  and that barrier clears only on an acknowledged heartbeat — so a host that had
  already finished carrier activation kept claiming no new work, and did not
  read as adoption-complete to its control plane, until the periodic ticker
  happened to fire (up to 30s by default). The daemon now rings one immediate
  beat the moment activation completes, collapsing that window to a single round
  trip. Embedders that own a scope's own heartbeat lane can do the same through
  the new optional `SessionShimConfig.OnAdoptionActivated` hook, and
  `HeartbeatService.SendNow` sends exactly one out-of-band beat without starting
  or racing the periodic loop. (#426)

### Chores

- **The repository-free recovery guard proves a completed run.** The
  regression test now drives the provider stub through a successful
  tool-using turn rather than a silent failure, asserts the terminal status
  and the absence of a steering resume fallback, and gives each
  version-control command fixture its own marker and verified executable
  mode so neither one can mask the other. (#425)

## v0.68.12 — 2026-08-24

### Fixes

- **Composed Snapshot emission can bind exact shim authority.** Embedders can
  request one active emitting Snapshot through the complete session-shim
  identity, shim, process-epoch, and controller-generation reference while the
  existing identity-only API remains compatible. (#420)

## v0.68.11 — 2026-08-24

### Fixes

- **Dynamic session-shim publication is globally ordered and heartbeat-gated.**
  Concurrent launches serialize adoption, scope-batch publication, and exact
  candidate activation; already-active carriers are retained without a second
  activation, and local work admission reopens only after every changed scope
  echoes its current adoption revision on heartbeat.
- **Attach-v2 separates durable activation from local mutation authority.** A
  composing publisher can collect the complete remote `carrier_active` set
  before explicitly releasing Input, Resize, and Kill callbacks, while existing
  one-call activation remains compatible. Session-shim carrier callbacks can
  also bind mutations to the exact current shim incarnation and controller
  generation rather than an identity alone.

## v0.68.10 — 2026-08-24

### Features

- **Daemon embedders can supply one orchestrator HTTP client.** The exact
  caller-owned client now carries registration, runtime-token refresh and
  re-registration, heartbeat, and poll traffic without imposing transport or
  TLS policy; nil retains every existing OSS client default.

## v0.68.9 — 2026-08-24

### Features

- **Composed poll services can share the daemon's exact claim gate.** The
  public `PollClaimGate` callback delegates to the daemon's live host-status and
  proof-readiness authority, so independently constructed poll loops suspend
  before requesting work and reopen only through the existing recovery path.

## v0.68.8 — 2026-08-24

### Features

- **Attach-v2 fresh candidate composition is claims-bound.** A public candidate
  helper derives the carrier boundary and resolved boundary only from the
  authenticated proof, emits the exact optional `controller_unforwarded` gap,
  and sends the mandatory Snapshot without requiring callers to parse the
  bearer or duplicate proof fields.
- **Adopted attach-v2 recovery can use a Relay-retained candidate.** The explicit
  `server_retained` resume state carries no raw Snapshot; it retains the exact
  original proof-v2 bearer, PTY/carrier epochs, and bounded cursor/gap evidence,
  and fails closed unless both the proof and Relay's candidate cursor match.

## v0.68.7 — 2026-08-24

_v0.68.6 published its versioned worker image and E2B target, but the binary
publisher stopped in mandatory smoke before creating a GitHub release or
updating Homebrew. This patch carries the binary release forward with the
repository-free workarea, live readiness, and installed-service acceptance
support required by the corrected release lane._

### Features

- **Installed-artifact session-shim restart acceptance has a dormant,
  authenticated target control.** A Linux/systemd-user mutator can prepare the
  private bearer, drive real gap, incompatible-quarantine, and one-shot restart
  fence conditions, and clean up its target-owned state. The daemon route stays
  indistinguishable from absent unless an absolute private token file is
  configured, binds every mutation to an adopted lifecycle, and returns no
  acceptance evidence; external fixtures must independently re-observe every
  effect. (#409)

### Fixes

- **Hosted heartbeats carry live proof-v2 readiness.** The authority-bound
  `sessionShim` projection now includes the independently resolved durable
  acknowledgement, proof-v1 closure, retained-credential, remaining-validity,
  and adopted-candidate recovery facts. Missing or changed facts fail closed;
  a capability declaration is never treated as readiness evidence. (#402)
- **Repository-free sessions receive a deterministic empty workarea.** The
  local runner creates an isolated flat directory without invoking Git, while
  repository-backed clones and negotiated shared/declaration layouts keep
  their existing strategies. (#410)

## v0.68.6 — 2026-08-24

_v0.68.5 published its versioned worker image and E2B target, but the binary
publisher stopped in mandatory smoke before creating a GitHub release or
updating Homebrew. This patch repairs that startup failure and carries the
binary release forward._

### Features

- **Linear issues can move between projects without replacement records.** The
  update command resolves a destination project by name, slug, or UUID within
  the issue team, composes project and status in one mutation, and reports the
  resulting project while preserving every unspecified issue field. (#387)
- **Negotiated session-root workareas are active.** Versioned workarea client
  projections expose the root, selected repository working directory, and
  repository metadata for multi-repository workareas while preserving existing
  flat layouts and released client types. (#384)
- **Durable session-shim recovery requires proof-v2 authority.** New admission
  binds the exact proof capability, bearer, receipt, PTY epoch, and cursor.
  Consumed recovery reuses the original bearer, candidate, and staged Snapshot
  without issuing a second one. (#395)

### Fixes

- **Daemon startup handles missing and invalid config before recovery
  authority.** A missing config uses the documented empty archive setting,
  while read, parse, or validation errors return before lease recovery, replay,
  or reaper authority is constructed. (#401, #404)
- **Release tags require authorized creation, immutable refs, and verified
  signatures.** Binary, worker-image, and E2B-template publishers fail before
  build unless the required protection rules are active and GitHub verifies
  the annotated tag signature at its exact commit. (#388)
- **Restored archived workareas validate repository metadata.** Restore derives
  selected and repository paths from the copied, digest-verified declaration.
  Unsafe leaves, paths outside the restored session root, and manifest or
  declaration mismatches are rejected before publication. (#392)
- **Attach v2 preserves the released omitted-field resume shape.** Callers that
  omit both proof schema and authority retain the frozen proof-v1
  `same_handoff` behavior. Supplying only one field, or an unknown explicit
  value, remains a closed validation error. (#398)
- **Proof-v2 readiness is resolved at every new-work edge.** Claim polling,
  direct admission, and carrier activation each re-read all five durable
  readiness facts. A withdrawal enters the existing recovering, zero-capacity,
  heartbeat-acknowledged reopen path. (#398)
- **Selected-v3 recovery releases buffered PTY progress only after a durable
  acknowledgement advances.** Equal, ahead, failed-persistence, and timed-out
  Heartbeats cannot open the Hello output barrier. A successful durable put
  opens it before the reply write so a lost response cannot deadlock locally
  committed recovery. (#398)

### Chores

- **Parallel poll tests no longer race on process-global log capture.** The
  daemon fixture serializes temporary default-logger use and restores the prior
  logger after each control. (#385)
- **GitHub workflows declare least-privilege permissions.** Workflow and job
  token grants are explicit for code scanning, publishing, and read-only
  verification lanes. (#386)
- **Release preparation verifies the configured SSH signing key before tag
  push.** The preflight confirms that the key is registered to the active
  GitHub account and verifies the candidate tag with a pinned OpenSSH verifier.
  (#394)

## v0.68.5 — 2026-08-23

_v0.68.4 was tagged, but its publishers stopped before build and no release
artifacts were created. This patch carries those changes forward._

### Features

- **Linear issues can move between projects without replacement records.** The
  update command resolves a destination project by name, slug, or UUID within
  the issue team, composes project and status in one mutation, and reports the
  resulting project while preserving every unspecified issue field. (#387)
- **Negotiated session-root workareas are active.** Versioned workarea client
  projections expose the root, selected repository working directory, and
  repository metadata for multi-repository workareas while preserving existing
  flat layouts and released client types. (#384)
- **Durable session-shim recovery requires proof-v2 authority.** New admission
  binds the exact proof capability, bearer, receipt, PTY epoch, and cursor.
  Consumed recovery reuses the original bearer, candidate, and staged Snapshot
  without issuing a second one. (#395)

### Fixes

- **Release tags require authorized creation, immutable refs, and verified
  signatures.** Binary, worker-image, and E2B-template publishers fail before
  build unless the required protection rules are active and GitHub verifies
  the annotated tag signature at its exact commit. (#388)
- **Restored archived workareas validate repository metadata.** Restore derives
  selected and repository paths from the copied, digest-verified declaration.
  Unsafe leaves, paths outside the restored session root, and manifest or
  declaration mismatches are rejected before publication. (#392)
- **Attach v2 preserves the released omitted-field resume shape.** Callers that
  omit both proof schema and authority retain the frozen proof-v1
  `same_handoff` behavior. Supplying only one field, or an unknown explicit
  value, remains a closed validation error. (#398)
- **Proof-v2 readiness is resolved at every new-work edge.** Claim polling,
  direct admission, and carrier activation each re-read all five durable
  readiness facts. A withdrawal enters the existing recovering, zero-capacity,
  heartbeat-acknowledged reopen path. (#398)
- **Selected-v3 recovery releases buffered PTY progress only after a durable
  acknowledgement advances.** Equal, ahead, failed-persistence, and timed-out
  Heartbeats cannot open the Hello output barrier. A successful durable put
  opens it before the reply write so a lost response cannot deadlock locally
  committed recovery. (#398)

### Chores

- **Parallel poll tests no longer race on process-global log capture.** The
  daemon fixture serializes temporary default-logger use and restores the prior
  logger after each control. (#385)
- **GitHub workflows declare least-privilege permissions.** Workflow and job
  token grants are explicit for code scanning, publishing, and read-only
  verification lanes. (#386)
- **Release preparation verifies the configured SSH signing key before tag
  push.** The preflight confirms that the key is registered to the active
  GitHub account and verifies the candidate tag with a pinned OpenSSH verifier.
  (#394)

## v0.68.4 — 2026-08-23

### Features

- **Linear issues can move between projects without replacement records.** The
  update command resolves a destination project by name, slug, or UUID within
  the issue team, composes project and status in one mutation, and reports the
  resulting project while preserving every unspecified issue field. (#387)

### Fixes

- **Release tags now require authorized creation, immutable refs, and verified
  signatures.** All binary, worker-image, and E2B publishers fail before build
  unless separate creation and no-bypass immutability rulesets are active and
  GitHub verifies the annotated tag signature at the exact commit. (#388)

### Chores

- **Parallel poll tests no longer race on process-global log capture.** The
  daemon test fixture serializes its temporary default logger and restores the
  prior logger after each control. (#385)
- **GitHub workflows declare least-privilege permissions.** Workflow and job
  token grants are explicit for code scanning, publishing, and read-only
  verification lanes. (#386)

## v0.68.3 — 2026-08-23

### Features

- **Selected-v3 recovery binds a local ACK floor to carrier-owned proof.** The
  shim fsyncs an incarnation-bound mode-`0600` acknowledgement sidecar before
  confirming durable Heartbeat progress. Cold preparation exposes exact
  `LocalResumeFrom` and authenticated `LastHostSeq`; a proof-resolved
  `PreparedAdoption.ResumeFrom` may raise but never regress that local floor.
  Selected v2 ignores the sidecar completely, including corrupt bytes. (#383)
- **Attach v2 carries exact durable-carrier proof correlation.** Its strict host
  claim parser now requires stable store authority, proof revision/digest,
  distinct carrier boundary N and resolved boundary/last host K, reservation
  request identity/digest, and the reserved candidate epoch. The closed gap
  vocabulary adds proof-only `controller_unforwarded` while the existing helper
  retains `ring_evicted` as its source-compatible default. (#383)

### Fixes

- **Pre-active recovery cannot replay ordinary frames or lose the Hello tail.**
  Selected-v3 proof preparation holds the PTY host sequence allocator at K.
  The mandatory Snapshot is allocated atomically as K+1 before queued Output,
  Resize, Marker, or Exit can advance. When K>N, attach v2 accepts only Gap
  N+1..K followed by Snapshot K+1/atSeq K; K=N accepts no invented gap. (#383)
- **Pending and active carrier reconnects retain different truthful cursors.**
  A receipt-stored reconnect retains pre-stage AckSeq N plus its exact optional
  gap and staged Snapshot, without requesting another Snapshot. An active
  reconnect may validate current persisted AckSeq L after ordinary progress
  without freezing at the original proof boundary. (#383)

## v0.68.2 — 2026-08-23

### Features

- **Session-shim controllers have immutable process-scoped identity.** Each
  daemon resolves one high-entropy controller id exactly once at construction,
  or accepts an explicit exact override. The correlation stays independent of
  registration, credential refresh, stable host authority, and every shim's
  own controller generation. (#381)
- **Selected local-wire v2 proxies fresh authoritative PTY snapshots.** The
  read-only operation returns exact shim-owned encoded screen bytes and
  `at_seq` without allocating output sequence. The emitting operation calls the
  shim-owned PTY host once and returns the exact interactive-attach frame:
  delivered once in host-stream order before Exit, or sequence-zero with
  `at_seq == Exit.seq` after Exit. Request ids, modes, generations, immutable
  retries, and the bounded per-connection ledger remain explicit. This release
  ships the OSS protocol and composition boundary; it does not claim downstream
  carrier activation. (#381)
- **Selected-v1 shims remain locally owned through the v2 overlap.** A newer
  daemon still adopts and controls a released v1 shim without sending a v2
  message. A carrier requiring fresh authoritative snapshots instead receives
  typed `authoritative_snapshot_unsupported` evidence while the live shim
  remains capacity-charged; no daemon cache or reconstructed screen substitutes
  for the missing capability. (#381)

### Fixes

- **Controller identity cannot alias credentials.** Stable host ids, worker
  registration ids, the comparison-only runtime-token `jti`, and the literal
  `daemon` are refused as controller sources. Initial, cached, refreshed, and
  re-registered credentials are checked before they become visible to daemon
  state, service lanes, callbacks, or the credential cache; decoded token claims
  never become authentication authority. (#381)
- **Snapshot results fail closed unless their exact disposition is proven.**
  The controller now verifies request id, mode, generation, screen format and
  encoding, emitted frame bytes, live sequence law, and ordered immutable Exit
  before accepting a result. Changed replay, duplicate delivery, stale
  generation, malformed bytes, and live/direct Exit-order disagreement close
  instead of fabricating continuity. The durable event consumer starts before
  carrier takeover, so replay beyond its bounded event buffer and an emitted
  snapshot advance one monotonic durable cursor before adoption completes.
  (#381)
- **Quarantine keeps the trustworthy controller generation.** Selected-v1
  carrier incompatibility reports the committed generation, and a pre-commit
  refusal after authenticated Hello reports that Hello generation. Explicit
  zero is reserved for discovery with no trustworthy Hello. The value is
  preserved through status, heartbeat, adoption batch, and restart-fence
  projections. (#381)

## v0.68.1 — 2026-08-22

### Features

- **Planned restarts have one daemon-owned permission edge.** The localhost
  control API now exposes a no-body restart preflight that enters draining,
  closes admission, settles in-progress launches, refuses uncovered
  direct-owned sessions, and freezes one server-identified correlation snapshot
  across partial retries. Only the closed `prepared` or `not_required` response
  permits a service-manager action; callers never supply a fence or preparation
  id. A matching public client method lets embedding binaries consume the same
  fail-closed contract. (#379)
- **Session-shim state is visible without exposing session content.** Status and
  doctor now report ownership mode, adoption completion and time, occupied
  slots, adopted shim/process/controller correlations, durable forwarded
  sequence, and every quarantined capacity charge. Paths, quarantine detail,
  output, prompts, credentials, tokens, host/controller ids, and opaque
  composing receipts are excluded. (#379)

### Fixes

- **Restart permission cannot outlive its durable hold.** Every initial or
  cached permission revalidates the complete frozen scope set immediately before
  success. Exact stores retain byte-exact requests and a non-empty immutable
  revision; legacy stores keep their source-compatible semantic acknowledgement
  and optional revision; standalone daemons keep a revision-less local held
  intent. Missing, changed, reconciled, or expired authority refuses the restart
  without resnapshotting, reminting, or consuming an external hold. (#379)
- **Updates cannot race or bypass restart preparation.** The update endpoint
  transfers one lifecycle lease from synchronous preflight into update
  initiation, so resume cannot abandon authorization in between. A failed,
  unavailable, or no-op update remains draining until explicit resume durably
  abandons only the controller-local stop authorization; external holds remain
  intact. The bounded local audit marker contains no fence, cursor, host
  authority, session correlation, or credential material and is never used as
  recovery authority by a replacement controller. (#379)

## v0.68.0 — 2026-08-22

### Features

- **Restart fences can carry exact durable acknowledgements.** Composing
  stores may opt into an additive exact-fence interface that receives one
  immutable ordered request and must echo its bytes with a non-empty durable
  revision. Reordered, partial, changed, or revision-less acknowledgements are
  refused. The v0.67 fence-store interface and standalone nil-store behavior
  remain available for existing embedders. (#376)
- **Fence and launch identity can be composed per organization.** Session specs
  carry their organization identity, host authority may be resolved per
  organization, and hosted callers can request one exact fence per organization
  without collapsing duplicate shim incarnations. Every covered session carries
  process epoch, controller generation, and the last durably carrier-forwarded
  output sequence, plus shim id when available; malformed quarantine may omit
  the shim id. Partial retries reuse the original exact request bytes. The
  legacy single-fence method remains available. (#376, #378)
- **Adoption exposes fail-closed durable composition points.** A per-session
  preparation hook runs only after authenticated Hello supplies the exact
  shim/process/current-generation correlation; the shim must echo the exact
  proposed generation and extensions in Adopted. Optional per-session callbacks
  can rehydrate durable carriers, followed by one complete per-organization
  adopted/quarantined/tombstoned batch. When `PrepareAdoptionBatch` is
  configured it must return a non-empty expected revision; when
  `OnAdoptionBatch` is configured it must return a non-empty durable receipt.
  When both are configured both conditions hold before adoption is reported
  complete. Nil hooks preserve standalone behavior. (#378)

### Fixes

- **Observed output is no longer mistaken for durable carriage.** The existing
  session-event callback remains observation-only. A separate acknowledged
  carrier hook advances the forwarded cursor only after successful durable
  handoff; a failed handoff closes controller authority before a later frame can
  leap over the gap. (#376)
- **Duplicate shim incarnations keep independent terminal proof.** Tombstones
  are persisted by lifecycle identity, shim id, and process epoch while retaining
  safe legacy reads when only one proof exists. A terminal incarnation no longer
  hides a different live duplicate, and claim release requires positive proof
  for every correlation covered by the fence. Tombstone publication must also
  finish withdrawing the matching live record before proof disposal. (#378)
- **Ambiguous control and restart paths fail closed.** A bare session stop that
  matches multiple organization-scoped shims cannot fall through to a colliding
  direct child; malformed unknown-organization quarantine cannot be relabelled
  as controller-owned; and a tombstone for the wrong correlation cannot release
  even a single covered session. (#378)

## v0.67.1 — 2026-08-22

### Fixes

- **Session-shim selection now happens before pre-spawn resource acquisition.**
  Default-off and non-interactive sessions no longer invoke an embedder's
  credential/resource hook once for the shim offer and again for the direct
  fallback. A selected session with no launcher or no returned shim handle
  fails closed instead of silently becoming a daemon-owned child. Custom
  launchers retain their previous combined-decision behavior unless they opt
  into the stable selector. (#374)
- **Shim-owned sessions deliver an ordinary, exactly-once lifecycle.** A shim
  launched by the daemon emits one start after controller publication and one
  end only after the immutable shim exit observation, allowing existing
  credential and session-detail cleanup listeners to release their resources.
  Controller disconnect alone never fabricates a terminal event. (#374)
- **Controller gaps stay capacity-visible until exact terminal proof.** An
  unexpected controller-stream close moves the live shim into a deduplicated,
  capacity-consuming quarantine. Only a group-reaped tombstone matching the
  lifecycle identity, shim id, and process epoch removes that charge. The same
  process-epoch correlation now rides quarantine/status/heartbeat and restart-
  fence projections, and mismatched fence acknowledgements are refused. (#374)

## v0.67.0 — 2026-08-22

### Features

- **Per-session shim ownership and restart adoption foundation.** Interactive
  sessions can be owned by a separate, versioned `session-shim-v1` process
  while the daemon acts as a generation-fenced controller. The foundation
  includes the bounded secret-free registry, adoption/quarantine accounting,
  replay-gap honesty, terminal tombstones, orphan bounds, restart-fence seam,
  daemon/worker production wiring, and post-adoption stop/input/resize/output
  paths. Adoption and ownership remain default-off until the installed-service
  restart smoke and composing-plane fence integration pass. (#372)
- **Ref-bearing runs provision the requested existing branch.** A queued base
  `Ref` is validated and checked out directly; the runner scopes `GH_TOKEN` to
  ref-bearing runs and skips creating a duplicate pull request, allowing an
  autonomous repair session to add commits to an existing review branch. (#368)
- **Heartbeat load averages.** Daemon host telemetry now reports the one-,
  five-, and fifteen-minute load averages alongside existing CPU and memory
  samples. (#369)

### Fixes

- **An ambient `DONMAI_API_URL` can no longer outrank the runner's canonical
  platform origin.** The headless `codex app-server` child was started at
  `Provider` construction, from the ambient `os.Environ`, before any session
  existed — so a host- or credential-snapshot-injected origin beat the
  runner-owned one for every session that `Provider` served. Process start and
  the initialize handshake now defer to the first headless `Spawn`/`Resume`, and
  the child environment is composed with that session's `Spec.Env` as an
  explicit layer above the inherited parent. `DONMAI_API_URL` is additionally
  reserved on the canonical agent-env blocklist, so a credential snapshot can
  never author the platform origin. (#370)

### Chores

- **Keep `session-root-v1` dormant until the full protocol is negotiated.** A
  runner-level V16 control now prevents legacy work items from activating the
  session-owned multi-repository layout before producer/executor negotiation,
  the durable declaration record, refusal semantics, and enforceable read-only
  authority exist. (#371)

### Operator-visible behaviour changes

- **Plaintext HTTP to a non-loopback platform origin is now rejected.**
  `internal/linear.NewProxiedClient` validates and canonicalizes its origin in
  the constructor, before any request is built: userinfo, a path, a query, a
  fragment, a trailing delimiter, an empty or out-of-range port, and `http://`
  against anything other than a loopback host all fail closed with
  `ErrInvalidPlatformURL`. `http://127.0.0.1:3010` and friends still work — the
  local `donmai host` loopback and test servers are unaffected — but an operator
  who was pointing `donmai linear` at a **remote** origin over plaintext `http`
  must switch it to `https`. The request carries a platform bearer, so that
  origin was never safe to use unencrypted. The rejection names the *source*
  that supplied the origin and never echoes the value, because an origin can
  carry a bearer in its userinfo or query.
- **Provider registry construction no longer spawns a `codex app-server`
  process.** Daemon-startup provider introspection and any other registry build
  now only probe for the `codex` binary; nothing is executed. A missing binary
  is still `agent.ErrProviderUnavailable` at construction, so an uninstalled
  codex is skipped exactly as before, but a *failing initialize handshake* now
  surfaces later — at the first `Spawn`, as `agent.ErrSpawnFailed` wrapping
  `agent.ErrProviderUnavailable` — instead of at registry build. Operators
  reading startup logs to confirm codex health should read the first session's
  spawn result instead.
- **One `codex` Provider serves one session's environment.** The child's
  environment layer is frozen at start, so a later `Spawn`/`Resume` whose
  `Spec.Env` materially differs is refused with a value-free error naming the
  diverging keys, rather than silently served the first session's
  `DONMAI_SESSION_ID` and `DONMAI_API_URL`. `donmai agent run` builds one
  Provider per session, so this does not fire in normal operation; it is a
  fail-closed guard for embedders that pool Providers. Same-environment resume
  and the interactive PTY spawn mode are unaffected.

---

## v0.66.0 — 2026-08-20

### Features

- **W3C trace-context propagation through the dispatch pipeline.** `QueuedWork` now carries `traceparent`/`tracestate`/`sessionStorageId`/`sessionPublicId`/`trackerSessionId` from the platform's dispatch chokepoint through `PollWorkItem` → `SessionDetail` → `prompt.QueuedWork`; the runner's span processor reuses a valid incoming `traceparent` (strict 00- trace-id/parent-id validation, non-zero, lowercase) and emits the three session-id join keys as span attributes, joining a dispatch receipt, runner spans, activity rows, and the relay room in one trace. Older platforms omit the fields and older runners ignore them. (#355 follow-on)

### Fixes

- **MCP gateway bearer is seeded before spawn and the harness falls back when the live file is absent.** The pre-spawn rail injected `MCP_GATEWAY_TOKEN_FILE` with no seed and the harness removed the static `Authorization` header when the env was set, so every platform tool call ENOENT'd from spawn until the first refresh (~7h). `SessionSpec` now carries `mcpAuthToken`/`mcpAuthTokenExpiresAt` and the daemon atomically seeds the token file before env injection, starting the refresher from the real expiry; the `clijsonl` MCP config emits a `headersHelper` that tries the live file first and falls back to the baked spawn-time bearer when absent or empty.
- **Worktree golangci-lint cache isolated per worktree.** Parallel lint runs no longer share one cache directory and poison each other; `go.work` trap documented. (#364)
- **Linear sub-issue pagination.** Paginates beyond one upstream page while preserving order. (#359)

### Chores

- **Deps:** bump `go-git` security patch (#361).
- **Lint:** enforce allowlist import boundaries with `depguard` (#363).
- **Release:** harness-smoke gate required before publish (#360).
- **Formatting:** `gofumpt` clean.

---

## v0.65.0 — 2026-08-17

### Features

- **Headless sandbox runs can request full network/metadata access via a new
  wire field.** `QueuedWork` gains an optional `permissionProfile` field
  (`"autonomous"` or `"workspace-write"`); absent, empty, or
  `"workspace-write"` preserves the existing hardcoded sandbox behavior
  byte-for-byte. `"autonomous"` resolves to the sandbox's existing
  full-access tier, previously unreachable from the wire, letting headless
  autonomous runs perform git network/metadata operations (fetch,
  cherry-pick) without hitting an unanswerable sandbox-escalation review. An
  unrecognized value is fail-safe: it logs a warning and falls back to
  workspace-write rather than failing closed. The field also flows into the
  admission receipt's exact-adaptation digest. (#355)

### Fixes

- **A relay restart no longer permanently silences an attached session.** The
  interactive-attach protocol treats a relay's `ring-miss` control as a safe,
  designed repair path — reset to a fresh snapshot and resume — but the
  host-side attach client was instead classifying `ring-miss` (and an
  internal degraded-lane rewind failure against its own retained ring) as a
  fatal error, ending the host run and silencing viewing/driver-pen input for
  the rest of the session after a single relay bounce. A new error type
  reclassifies both call sites as reset-and-retry: the client drops its
  resume position and re-attaches on a dedicated, slower backoff (default
  ceiling 60s) separate from normal reconnect backoff. Genuinely fatal cases
  (auth, stale epoch) are unchanged. Adds a test helper for simulating a
  relay restart. (#356)

## v0.64.0 — 2026-08-16

### Features

- **The gateway MCP auth header can follow a live token file.** When the
  session environment carries `MCP_GATEWAY_TOKEN_FILE`, the CLI-harness MCP
  config resolves the gateway `Authorization` header from that file at use
  time instead of baking the spawn-time bearer forever; absent the variable,
  the config is byte-identical to before. A control-plane daemon that
  refreshes the token file can now keep a session's MCP surface alive for
  the session's whole life (#353).

### Chores

- Raise the Go toolchain floor to 1.26.6 — six reachable standard-library
  vulnerabilities fixed; every independent pin site (go.mod, release
  dry-run, both worker image stages) moves together (#352).

## v0.63.0 — 2026-08-16

### Fixes

- **A control-plane `contextWindow` on the resolved profile now reaches the
  pi extension instead of being silently clamped to the built-in default.**
  The resolved-profile wire type gains an additive `contextWindow` field;
  the dispatch bridge injects it into `ProviderConfig["contextWindow"]`
  (explicit provider config wins, a model-profile `context` supersedes
  both); the pi provider exports it to the extension environment as
  `DONMAI_PI_CONTEXT_WINDOW` for both the headless and interactive lanes;
  and the embedded policy extension reads it — falling back to its previous
  hardcoded 200000 only when unset. A 1M-context model driven through pi
  now runs at its native window. (#350)

## v0.62.0 — 2026-08-15

### Fixes

- **Advisory extension deliveries no longer fail spawns on harnesses that
  cannot load them.** A `Spec.AdditionalExtensions` batch where every
  `ExtensionDelivery.Required` is false now projects a non-required
  tool-lifecycle entry: on a harness profile whose `tool_plugin` channel is
  unsupported, the batch is recorded on the receipt (`Outcome: denied`,
  `Required: false`), stripped from the adapted Spec, and the spawn proceeds
  degraded-but-honest instead of being refused with `cannot apply required
  entry "additional-extensions"`. A batch carrying any load-bearing
  (`Required: true`) delivery still denies closed exactly as before — the
  fail-closed rule for granted capabilities applies unchanged.
  `ApplyPreparedHarness` reproduces the identical receipt-keyed drop on the
  child side, so host and worker can never disagree about what was dropped.
  (#348)

## v0.61.0 — 2026-08-15

### Features

- **`Daemon.UpdateSessionRuntimeCredentials(prevWorkerID, workerID, authToken)`
  exposes the scoped session-credential update to embedding binaries.** A
  binary that runs more than one worker identity on a single daemon process
  owns re-registration for the identities the daemon itself does not hold, and
  had no way to reach those identities' stored session details. The new method
  re-stamps exactly the sessions attributed to `prevWorkerID` and reports how
  many it updated; passing both the superseded and the settled worker id is
  what carries sessions onto a new identity when a refresh falls back to a full
  re-registration instead of orphaning them on the retired one. The daemon's
  own registration is already wired to the same scoped update internally.

### Fixes

- **A runtime-credential refresh no longer overwrites the sessions of other
  worker identities.** One daemon process can serve several worker identities
  — a host admitted to more than one organisation holds a registration per
  organisation, each refreshing its runtime token on its own schedule while
  every identity's sessions share the daemon's one session-detail store. The
  refresh swept that store unconditionally, so one identity's routine refresh
  stamped its own worker id and bearer onto every other identity's sessions;
  those children then presented the wrong identity on each subsequent platform
  call and were rejected for the rest of their lives, while the refreshing
  identity's own sessions looked healthy. The refresh is now scoped to the
  identity being refreshed.

### Chores

- **A red harness smoke now blocks the release publish.** `release.yml` ran
  GoReleaser with nothing between a `v*` tag push and a published Homebrew
  cask, so a broken harness protocol could ride a tag straight to
  `brew upgrade donmai`. A `harness-smoke` job the release job `needs:` checks
  out the exact tagged ref, builds the binary from it, and runs the full
  donmai-smokes suite; guard steps assert the daemon-lifecycle and pi
  real-binary lanes actually report PASS rather than quietly SKIP.

- **Worker-image PR builds are isolated from the release layer cache.** Both
  the untrusted `pull_request` build and the trusted tag build shared one
  persistent BuildKit sticky disk under the same implicit cache key, so a PR
  build could seed layers the release build would silently reuse. PR builds now
  use an ephemeral builder that keeps no state, the release build is pinned to
  its own never-before-used cache key, and `worker/Dockerfile` pins its npm
  globals to exact versions so the resolved version is part of the cache key.

---

## v0.57.12 — 2026-08-11

### Fixes

- **Headless Codex host-session routes now inherit the authenticated CLI
  session without weakening MCP isolation.** The app-server intentionally
  runs under a private `CODEX_HOME`, but that also hid the host's ChatGPT login
  and made every subscription-backed model call fail with a 401. A
  per-session constructor hint now enables host auth only when the
  authoritative harness is Codex and `authMode=host-session`; the private home
  pins file auth but defers both the host credential link and app-server start
  until the selected headless spawn path, while retaining its own
  `config.toml` and exact MCP activation proof. Keyed routes,
  unknown/non-Codex explicit
  harnesses, and daemon introspection keep the credential-free default.

- **Codex 0.147 lifecycle synchronization no longer floods agent activity.**
  Routine MCP startup and thread-settings notifications, plus echoed user
  message items, are consumed as protocol bookkeeping. Failed or cancelled
  MCP startups remain visible as bounded system events without publishing the
  app-server's free-form error text.

- **Headless Codex waits for capability MCPs before the first turn.** Codex
  reloads `mcp_servers` asynchronously, so a successful config write/read could
  race `thread/start` and leave A2A, memory, knowledge-graph, and code-intel
  tools unavailable for that turn. Donmai now polls Codex's paginated MCP
  inventory and requires every requested server's completed initialize metadata
  before opening or resuming a thread. A server removed from the preceding
  Donmai-managed set must also leave the inventory; Codex-owned ambient entries
  outside the isolated config do not block activation. Startup timeout or
  inventory failure is a bounded, typed pre-thread denial.

- **Headless Codex MCP calls no longer cancel for lack of a user response.**
  MCP tool approval is internal to Codex rather than part of the app-server's
  command/file JSON-RPC approval bridge. Each requested server now carries
  `default_tools_approval_mode = "approve"` in the isolated config, and exact
  config readback must preserve that seed before the first turn.

- **Code-intel MCP warm-up no longer creates cache-only backstop PRs.** The
  generated `.donmai/code-index/` tree is excluded from deterministic
  backstop commits while source-owned `.donmai` configuration remains eligible.

---

## v0.57.11 — 2026-08-10

### Fixes

- **MCP tool-name requirement now follows mount-channel deliverability.**
  Tool names narrow the tool surface of the mounted servers. When a harness
  delivers the mount boundary itself but auto-discovers tools (so a name
  filter is undeliverable), the adaptation walk previously fail-closed the
  whole spawn with `delivery_unsupported` — blocking headless dispatch on
  such harnesses one gate after the v0.57.10 designator fix. Such harnesses
  now record a truthful denied entry on the adaptation receipt and proceed:
  the surface stays bounded by the mounts. Harnesses that cannot deliver the
  mount channel either (external-attach providers, where nothing is
  controlled) keep the fatal denial — an unapplicable name policy there
  means zero MCP control.

---

## v0.57.10 — 2026-08-10

### Fixes

- **Headless codex sessions no longer die at spawn when an agent card's
  permissions use tool designators.** Codex consumes a structured
  `PermissionConfig` rather than a flat allowlist, so the runner bridges card
  `AllowedTools`/`DisallowedTools` designators (`Bash(git *)`, `Bash(*)`,
  `Read`) into `AllowPatterns`/`DisallowPatterns` verbatim — and the codex
  approval bridge consumes that grammar natively. Tool/lifecycle adaptation
  validation, however, required every pattern to compile as a raw regular
  expression; `Bash(*)` does not (`*` immediately after `(`), so adaptation
  fail-closed EVERY headless codex spawn with `malformed_tool_lifecycle_plan`
  before delivery (measured 5/5 on a fleet host, 2026-08-10). Validation now
  recognizes the tool-designator grammar ahead of its regex fallback —
  accepting exactly what the consumer accepts. Input that is neither a
  designator nor a valid regex still fails closed. (#309)

---

## v0.57.9 — 2026-08-09

### Features

- **A pool can now admit "every project routed here" as a single consent
  decision, and admission state travels on every heartbeat.** Admission is
  enforced once, in `WorkerSpawner.isProjectAllowedLocked`
  (`resolveProjectForSpecLocked` → `AcceptWork`); until now the only knob was
  `enabledProjectIds`, a pure enumeration with no "all" semantics, so an
  operator who wanted a pool to serve every one of their projects still had to
  retype that project list a second time, per machine, forever — invisible
  until dispatch landed on a host that had not enumerated it, silently
  re-queued, and reported the daemon as offline. A new `daemon.yaml`
  `projectAdmissionMode` adds `all-routed` alongside the default `enumerated`:
  absent, blank, or misspelled all still read as `enumerated`, and an
  unrecognized value now fails config validation outright rather than
  silently deny-all. `all-routed` does not widen the trust boundary — the
  daemon's registration token is already org-scoped, so only work the
  operator's own control plane routed to a pool this machine belongs to can
  reach `AcceptWork`; the mode only removes the second enumeration of an
  intent already declared upstream.

  Separately, admission state used to reach the orchestrator only at
  registration: the heartbeat hashed just the repository projection, so
  enabling a project with no repository resource left that hash
  byte-identical, and the orchestrator kept a stale admission set until the
  daemon's next process restart — the "enable the project, then restart the
  daemon" step operators kept hitting. `admissionHash` now covers mode +
  `enabledProjectIds` + entries under one change detector and travels on
  every heartbeat. SMOKE-GAP: the all-routed admission path has no coverage
  in `donmai-smokes` yet.

### Fixes

- **KG extraction no longer boots an agent to produce one JSON object.** The
  fleet's constrained triple extraction ran on the harness's AGENTIC invocation
  — `claude -p --output-format stream-json --verbose
  --dangerously-skip-permissions --add-dir <cwd> --permission-mode
  bypassPermissions --append-system-prompt` — which loads the full built-in tool
  set, starts every MCP server the host has configured, discovers project memory
  up from the working directory, and keeps the agent's own system prompt with
  the extraction instructions merely appended to it. `--max-turns 1` capped the
  loop; it did not avoid paying to stand it up. In the fleet that cold start
  exceeded the 120-second per-observation deadline on EVERY observation: each
  batch ended `succeeded=0 failed=N` with `emit context: context deadline
  exceeded`, and no graph nodes were ever written.

  The claude harness now implements the one-shot completion lane directly
  (`agent.OneShotProvider`), and the emitter routes through `agent.Complete` —
  the strategy resolver — instead of calling `agent.SpawnComplete`, the
  agent-harness projection, by hand. A one-shot is now one process, one
  completion: `claude -p --output-format json --max-turns 1 --strict-mcp-config
  --no-session-persistence --system-prompt <text> --tools ""`, run in a
  temporary directory. No tools (so no agent step is reachable), no MCP servers,
  no project memory, and the caller's text REPLACES the agent system prompt
  rather than appending to it. Measured end to end against the real CLI: **~7–8s
  per observation**, versus a blown 120s deadline before.

  Three details are load-bearing beyond the speed:

  - **The timeout was not the bug and was not raised.** 120s stays, now as a
    ceiling for a stuck process rather than a budget the happy path approaches.
  - **No new credential requirement.** The lane passes no `--bare` (which would
    force an API key and refuse to read a login) and no `--setting-sources`
    override, so a host authenticated by its own subscription — the reason
    extraction runs on the fleet at all — keeps working unchanged.
  - **Success is read from `is_error`, nothing else.** A completion against a
    nonexistent model exits 0 with `subtype:"success"` and `is_error:true`; a
    reader trusting the exit code or the subtype would hand the caller an
    apology sentence as a successful extraction.

- **A malformed extraction emit now gets one bounded repair retry instead of
  failing straight to a hole in the graph.** An emit the parser cannot read is
  re-asked ONCE, with the parse error and the offending output quoted back —
  showing a model its own output is what makes the second attempt converge. A
  second failure is terminal for that observation and carries BOTH attempts'
  parse errors into the posted result, so the reason travels with the count. The
  retry is bounded at one on purpose: a model failing twice is failing
  structurally, and looping would spend the whole batch's budget on one
  observation. A first-attempt EMIT error (provider fault, deadline) is not
  retried at all — a repair retry fixes output shape, not transport.

- **A dispatched codex interactive session no longer stops on approval
  prompts.** Seeding startup trust got the session past its opening modals; it
  then parked on the next one. Three review classes were still live, and a
  session with nobody at the keyboard cannot answer any of them: the command
  approval ("Would you like to run the following command?"), the sandbox's own
  escalation review for a command that touches the network or writes outside
  the workspace, and one MCP review per distinct tool name ("Allow the
  `<server>` MCP server to run tool `"<tool>"`?"). The second is the one that
  cost the most to find — it survives switching the session to full access from
  inside the TUI, because the SANDBOX, not the approval policy, is what raises
  it.

  The interactive launch now seeds all three as process-local `--config`
  overrides, alongside the existing trust seeds and on the same terms — nothing
  is read from or written to the operator's codex home:

  - `approval_policy = "never"`,
  - `sandbox_mode = "danger-full-access"`,
  - `mcp_servers."<name>".default_tools_approval_mode = "approve"`, for the
    servers this spawn itself requested and no others.

  Config keys rather than the equivalent `--yolo` /
  `--dangerously-bypass-approvals-and-sandbox` flags, for the reason the hooks
  seed avoids `--disable`: a renamed flag would turn into a harness that cannot
  spawn at all. Note `"auto"` is not the auto-approving variant of
  `default_tools_approval_mode` — a session configured with it still stopped on
  the tool review; `"approve"` is the one that pre-answers it.

  Isolation for a dispatched session belongs to the environment the platform
  provisioned around it, not to a second sandbox inside the CLI that only knows
  how to ask a human. `DONMAI_CODEX_APPROVALS=inherit` restores codex's own
  prompting for an attended terminal; an unrecognized value fails the spawn
  rather than silently guessing. The headless app-server lane, whose approvals
  ride the JSON-RPC bridge, is untouched. Measured against codex-cli 0.146.0
  under a PTY with a fresh codex home.

## v0.57.8 — 2026-08-09

### Fixes

- **The kg-extraction executor now speaks contract v2, so staged work actually
  runs.** The coordinator has staged `contractVersion: 2` items since
  2026-06-13; this worker still declared 1 and refused every item at the version
  gate before doing any work. Nothing noticed for two months because no worker
  advertised the capability, so no item was ever handed over — the first host to
  advertise it rejected every batch it claimed. The worker now decodes the real
  v2 shape end to end:

  - edges carry the optional `confidence` label and discrete `confidenceScore`
    through to the posted result instead of dropping them on unmarshal (both are
    passthrough — the coordinator owns that vocabulary and its defaulting);
  - the `Convention` and `Deviation` node types are accepted, so nodes the emit
    schema asks the model for are no longer silently dropped by the worker's
    closed-set validation;
  - `semantically_similar_to` needs no change here — the relation name is a free
    string, and the emit prompt and JSON-Schema ride on the wire.

  A real work item, generated from the coordinator's own dispatcher, is checked
  in as `kgextract/testdata/platform_v2_work_item.json` and decoded by the test
  suite, so the next contract move fails in CI rather than in one host's log.

- **A refused kg-extraction item now becomes a visible failed result instead of
  disappearing.** On a contract-version rejection the executor returned an error
  and POSTed nothing, so the coordinator's row for that batch stayed `pending`
  forever while its claim key suppressed every re-stage of the same stable batch
  id for an hour — the failure was visible only in the host's log file. The
  executor now POSTs a terminal `status:"error"` result before returning, so the
  refusal is reported where it can be seen. The cross-tenant org-claim rejection
  deliberately still posts nothing: that guard fires precisely because the item's
  result-auth token does not claim the item's org, so it must not be used.

## v0.57.7 — 2026-08-09

### Features

- **The resident daemon can now claim and run kg-extraction work.** Until now
  only the standalone `donmai worker start` process advertised the
  kg-extraction capability and ran its executor; the daemon poll path did
  neither, so an operator running the daemon had no way to serve that lane. The
  daemon now decodes the `kgExtractWork[]` lane, executes each claimed item off
  the poll goroutine (bounded concurrency, joined on shutdown), and advertises
  the capability at registration.

  Advertisement and execution are welded together: the capability tag and the
  handler come from one value (`kgextract.NewLane`), `NewPollService` fills a
  nil handler with the default lane, and the registration tag list is derived
  from the lanes the poll service runs. A worker can no longer advertise a lane
  it cannot execute — which would be worse than silence, since claiming pops
  the item off the coordinator's queue and no other worker would ever see it.

### Fixes

- **An interactive session no longer reports its exit line as a summary.**
  `Result.Summary` carried a synthesized "interactive session ended (exit N)"
  for every interactive session — a lifecycle fact in a field consumers read as
  the agent's account of the work, which downstream readers then had to
  recognise and discard. The exit detail still travels on `Result.Error`, the
  session-ended activity event, and the log line; a session with nothing
  substantive to say now leaves `Summary` empty.
- **A codex interactive session no longer parks on startup reviews nobody is
  there to answer.** The codex TUI holds modal reviews before it reads a
  keystroke — "Do you trust the contents of this directory?" for a workspace
  it has not seen, and "N hooks are new or changed" for hooks the checked-out
  repo ships — and neither times out, so an unattended session sat on them
  until its wall clock killed it, having produced nothing that explained why.
  The interactive launch now seeds the answers the platform is entitled to
  give as process-local `--config` overrides: the session workspace is
  pre-trusted (both the given path and its symlink-resolved form, since codex
  matches a project entry by exact path), and the hooks feature is turned off
  for the process. Hooks are deliberately NOT marked trusted — they are repo
  content, not platform-provisioned, and trusting one grants command execution
  outside the sandbox — so this takes codex's own third option, continue
  without trusting, deterministically instead of by an unmade keystroke. Set
  `DONMAI_CODEX_HOOKS=inherit` to restore codex's hook handling for an
  attended terminal. Nothing writes to the operator's codex home, and the
  seeded `projects` table shadows rather than widens ambient trust, so a
  session's trusted set is exactly the workspace it was given. A workspace
  that cannot be resolved to an absolute path now fails the spawn with an
  error naming the missing trust rather than hanging on the review. Requested
  MCP servers need no seed (codex starts configured servers with no approval
  step), and the headless app-server lane is deliberately untouched: it has no
  modal to block on, and trusting its working directory would admit a
  project-level `.codex/config.toml` into the effective configuration the
  isolated `CODEX_HOME` boundary exists to keep exclusive.

## v0.57.6 — 2026-08-08

### Features

- **Every harness now DECLARES how a message reaches a session that is already
  running.** `agent.NoticeDelivery` names the mechanism per harness — `hook`,
  `mcp-rpc`, `http-session`, `acp`, `rpc-steer`, `resume-inject`,
  `in-box-loop`, `pty-notice`, or `none` — and every in-tree manifest answers,
  each verified against that harness's own CLI rather than assumed. The zero
  value is UNDECLARED, deliberately not `none`, so a new harness cannot inherit
  an answer by omission in either direction. A session that something upstream
  must be able to reach (`Spec.RequiresLiveNotice`) is now REFUSED at admission
  on a harness that declares `none` or declares nothing, with a typed
  `SpecAdmissionError`, instead of launching an agent nobody can reach whose
  messages a lower layer drops while reporting success. The PTY notice was
  retargeted onto the same axis: `TryWriteNotice` is permitted only where the
  harness declared `pty-notice`, acks fire when bytes reach the terminal rather
  than on buffer, and an un-placeable payload now dead-letters observably
  (rides back on the lock refresh with a reason token) instead of holding the
  single in-flight slot for the life of the session.
- **Messages can be delivered into a LIVE Claude turn, over the harness's
  declared `hook` channel.** Until now live delivery was implemented for
  exactly one harness — `shell`, via the PTY notice — and `shell` has no agent
  behind its terminal, so for the harness interactive sessions actually run,
  live delivery was dead by construction and every runtime inject aimed at it
  was dead-lettered as channel-not-driven. The harness now gets a private drop
  directory and a five-line POSIX hook installed via `--settings` as a JSON
  string, so nothing lands in a tree the agent could read, edit, or commit; the
  claim on a pending message is a rename, and that rename is itself the
  forced-continuation loop guard. Routing is keyed on the manifest's declared
  mechanism, never on a harness name.

  **What is and is not proven.** The transport is deterministic and was
  re-verified independently: `{"decision":"block"}` forces a continuation on
  the real CLI, the reason text enters the conversation, the re-fire carries
  `stop_hook_active=true`, and the loop guard suppresses it. What is NOT
  deterministic is what the agent then does with the delivered text — that is
  model behaviour, and an independent re-run of the live acceptance assertion
  passed 1 of 2. Treat this as a working channel, not as a guarantee that an
  injected instruction is acted on.

  Two further limits, stated rather than papered over. A Stop hook fires when a
  turn ENDS, so this reaches a session that is WORKING; a session idle at an
  empty prompt has already fired its last Stop and is reached by the durable
  mailbox instead. And the mailbox remains the floor — a message offered and
  never collected, or offered to a session that exposed no channel, dead-letters
  with an actionable reason, while one held when the session ends is left
  unacked for requeue. `agent.NoticeChannel.Consumed` answers from the
  recipient's own transcript record, so a hook that overruns its timeout (whose
  output the CLI discards silently) is never reported as delivered.
- **`agent/conformance` is now a runnable certification suite, not a 63-line
  seed.** A harness author can run their own adapter against it: it imports
  `agent` plus the standard library, needs no network and no credentials beyond
  the author's own harness binary. The pure event-sequence checks
  (`CheckSingleInit`, `CheckTerminalContract`, `CheckCompleteAssistantTexts`,
  and the `CheckEventContract` composite) still take a drained `[]agent.Event`
  and are unchanged for existing callers; on top sits `Run(ctx, Subject)
  -> Report`, which drives a live adapter and awards capability tiers.

  Tiers are earned, never declared, and honesty is mechanized rather than
  documented: a not-applicable result without a reason is rewritten into a
  failure, a not-applicable never earns its tier, and every report carries
  `Report.Unverified` naming the rows the suite has no check for — so a green
  report cannot be read as full certification. Driven-ness is asked PER CHANNEL
  against the seam that actually carries it, so a harness cannot be credited
  for a channel it does not drive: the `Handle.Inject` rail is evidence for
  `mcp-rpc`/`http-session`/`acp`/`rpc-steer`/`in-box-loop` only, `pty-notice`
  is proven through the same interactive seam the runner drives, and a
  declarable mechanism missing from the table is a failure rather than a
  default.
- **The runner prefers a session-scoped bearer for the platform MCP gateway.**
  That gateway's `Authorization` header is written ONCE into an MCP config file
  at spawn and nothing ever rewrites it — not the daemon's runtime-credential
  refresh, not the harness — so when the chosen bearer's lifetime is shorter
  than the session's, the harness's platform tools silently vanish mid-session
  with no error surfaced. The work item now carries optional `mcpAuthToken` /
  `mcpAuthTokenExpiresAt` fields (additive and `omitempty` on both
  `daemon.PollWorkItem` and `daemon.SessionDetail`; the daemon is a pure
  forwarder and never parses, validates, or logs the value), and the gateway
  header prefers that token when present.

  **What this version alone changes: nothing, unless the server you connect to
  stamps the field.** The worker bearer remains the fallback, that fallback is
  PERMANENT rather than a migration shim — it is what keeps a self-hosted
  platform that mints no session token working — and a platform that sends
  nothing gets byte-identical behaviour to v0.57.5. Equally, a downstream
  binary that embeds `donmai` only starts honouring the field once it ships a
  build embedding THIS version; until then its sessions keep receiving the
  worker bearer. The expiry hint is advisory only: the runner logs it once at
  spawn when a gateway is actually mounted and never branches on it. The token
  is used for the gateway header and nothing else — heartbeat, result-post,
  activity-post, and the session preflight fetch still use `AuthToken`.

### Fixes

- **Three harnesses could not spawn at all in a platform-connected session, and
  WHICH harnesses mount the implicit MCP gateway has changed.** The runner
  injects a per-session platform MCP gateway on the caller's behalf whenever
  platform credentials are present. Since the unified-admission work, an MCP
  entry a harness cannot deliver DENIES the spawn rather than being silently
  stripped — correct for a server the caller asked for, wrong for one the
  runner added by itself — and the gateway's exemption was written against a
  hardcoded harness NAME (`shell`). Every other harness whose tool/lifecycle
  profile declares no MCP delivery was therefore handed a gateway its own
  adapter then refused: `pi`, `ollama`, and `agy-cli` failed with `spawn
  failed: tool/lifecycle adaptation denied (delivery_unsupported,
  channel=mcp_server)`.

  The exemption is now the DECLARED `MCPDelivery` of the harness's mode-scoped
  tool/lifecycle profile, read off the live manifest — the same field the
  adapter consults to admit or deny the `mcp-servers` requirement, so the runner
  can no longer ask for a channel the adapter will refuse. Measured across the
  whole fleet in autonomous mode, the gateway is now emitted for **claude,
  codex, gemini, amp, opencode and stub**, and omitted for **agy-cli, ollama,
  pi and shell**. Read this as a change in gateway coverage, not only as a
  crash fix. Deliberately not over-corrected: an MCP server the CALLER
  requested — an agent-card entry, or the code-intel plugin — is still never
  filtered; it stays in the spec and denies loudly on a harness that cannot
  deliver it.

### Chores

- **`worker` and `fleet` are now marked deprecated, and `fleet scale` is
  gone.** Both legacy process-supervision command trees (only ever registered
  in the standalone binary, never by an embedder) now carry a Cobra
  `Deprecated` marker naming `host` as the replacement and a concrete removal
  version (`v0.59.0`) rather than an unfalsifiable "next release" promise.
  `fleet scale` — a subcommand that has only ever returned an error — is
  deleted outright rather than deprecated.
- **The host-watch dashboard now has an exported constructor,
  `afcli.NewHostWatchCmd`.** A composing downstream binary can construct it
  directly instead of relocating the alias-registered `fleet-watch` command
  off root, which previously dragged that command's `Hidden` and
  `Deprecated` fields along with it.
- **The hidden `daemon` and `fleet-watch` aliases are still present and still
  work.** Their removal remains scheduled for **v0.58.0** and this patch
  release does not perform it, because the precondition recorded at
  `hostAliasRemovalVersion` is still unmet: service units written by earlier
  builds invoke `<host-binary> daemon run`, a unit already on disk is only
  rewritten by re-running `host install`, and no release path yet forces or
  verifies that re-install. Deleting the aliases first would stop the service
  on every machine that has not re-installed.
- **The closed-source-reference guard is now the vendored `guard-b` linter.**
  It replaces `scripts/leak-guard.sh`, whose own self-test fixtures were
  literal banned strings (the file tripped its own rules and needed a
  whole-file allowlist entry). `scripts/guard-b-lint.sh` and its self-test are
  vendored byte-for-byte from the architecture corpus with a provenance header
  pinning the source commit, and `scripts/check-guard-b-vendor-drift.sh` fails
  CI if this copy drifts. The blocking scans are scoped to NEW content only
  (staged changes, a pull request's commits, the squash message, the push
  range); the full tracked-tree `--all` scan runs separately and NON-BLOCKING
  as `make guard-report`, because the rules surface a large pre-existing
  residue across dozens of files that predates the guard — 209 hits when it
  was vendored, 201 as of this release. `.guard-allowlist`'s header documents
  that residue and the path to curating it to zero.
- **Five closed-source references were curated out of this file's own
  history.** Because `--staged` scans whole staged files, `CHANGELOG.md`'s
  pre-guard residue failed `make guard` the moment the file was touched at
  all, so no release edit could pass the gate until they were dealt with. A
  closed control-plane endpoint path, a closed environment-variable name, and
  three references to a closed downstream repository are rewritten to describe
  the behaviour instead. None is allowlisted: an allowlist entry asserts the
  hit is legitimate, and these are exactly the content this repository must
  not carry.
- **Build-tag-gated test files can no longer rot unnoticed.** Six `_test.go`
  files sat behind `//go:build` tags no target ever supplied, which excludes
  them from `go build ./...` and `go test ./...` outright — not run, not
  compiled, not even syntax-checked. `internal/testregistration` now walks
  every `_test.go` for custom build tags and fails `make test` unless each tag
  appears in a literal `-tags` flag in the Makefile or a workflow (literal, not
  behind a variable, because the guard must read the text the toolchain really
  receives), and `make test-tagged` type-checks all six. `tparallel` is also
  enabled, catching a parent test whose `defer` teardown fires while a
  `t.Parallel()` subtest is still paused; its style half is excluded because it
  fires on correct tests and a guard people learn to scroll past stops
  guarding.
- **Stop-hook steering of an interactive Claude session is now measured rather
  than assumed.** A build-tagged PTY spike drives the same `ptyhost.Spawn` path
  interactive sessions use, with the negative control wired in as a peer test:
  an identical session whose hook returns nothing must produce no artefact and
  must still show the hook fired, so the green run is believable. It records
  that `decision:block` does force a continuation, that `stop_hook_active`
  flips true on the re-fire so the loop is guardable, that a per-hook `timeout`
  is enforced and the block discarded silently, that `--settings` accepts a
  JSON string and merges with the base sources, and that the workspace-trust
  modal still parks a session on an untrusted directory even under
  `--dangerously-skip-permissions`.

## v0.57.5 — 2026-08-07

### Fixes

- **A machine now has one stable identity.** The daemon resolves the
  `machineId` it registers with from an operator override, else a
  domain-separated hash of the OS-native machine identifier, else a value
  persisted in the machine-local state directory — never from the hostname.
  The hostname travels as a human-readable label only. A machine whose name
  resolves differently depending on the network it is attached to previously
  presented itself as a separate host per name form, splitting its capacity
  across duplicate registrations; it now presents one identity that survives
  renames, network changes, and reinstalls.
- **Concurrent worker registrations no longer evict one another.** A rejected
  heartbeat or poll (HTTP 401 or 404) now refreshes credentials and
  re-presents the EXISTING registration wherever the orchestrator still has
  it, instead of treating "worker not found" as proof the registration is gone
  and minting a replacement. A daemon serving several organizations had each
  lane's fresh registration retire the previous one, producing a new
  registration every heartbeat interval and stranding sessions owned by the
  retired one. Full re-registration is now a last resort and is rate-limited
  by a minimum interval; transport failures, timeouts, and 5xx responses are
  retried and never re-register.
- **Embedded command examples name the binary that is running.** Twelve leaf
  commands hardcoded a literal binary name in their `Example` blocks while
  their descriptions correctly used the templated name each factory is given,
  so a CLI embedding these commands printed copy-pasteable examples naming a
  binary its users do not have.

### Chores

- **A scheduler concurrency test no longer depends on wall-clock luck.** It
  inferred concurrency from whether two sleeps overlapped in real time and
  failed 20 of 50 isolated runs; it now synchronizes on a rendezvous the
  scheduler actually guarantees, and additionally asserts the in-flight bound
  and exactly-once attempt accounting. No production code changed.

---

## v0.57.4 — 2026-08-06

### Features

- **Harness admission is authoritative and fail closed.** Execution cells now
  name an exact supported harness before work begins, split raw Gemini and
  Ollama harness identities from provider endpoint selection, and pin OpenCode
  to the selected generic endpoint.
- **Harness adaptation follows the whole session lifecycle.** Tool, MCP,
  prompt, and policy configuration is refreshed truthfully across interactive
  and headless execution while preserving prompt safeguards and PTY command
  authority.

### Fixes

- **Codex and OpenCode configuration is isolated per owned session.** Managed
  configuration is created, refreshed, and removed without overwriting user
  state or another concurrent session.
- **Generated harness capability artifacts match the authoritative manifests.**
  Admission, selection, and published matrix data now describe the same
  supported harness contracts.

---

## v0.57.3 — 2026-08-05

### Fixes

- **Linear project discovery stays within the upstream query complexity
  budget.** Project catalogs now paginate in bounded batches while preserving
  complete catalog traversal and team membership data. Structured GraphQL
  errors returned with non-success HTTP statuses also retain their actionable
  server message.

---

## v0.57.2 — 2026-08-05

### Fixes

- **Reconnect snapshots no longer display terminal-title control payloads.**
  Donmai now filters OSC 0, 1, and 2 title controls before bytes enter the
  headless snapshot emulator, while preserving byte-exact live output,
  recordings, non-title OSC controls, terminal query responses, Unicode, and
  behavior across chunk boundaries.

---

## v0.57.1 — 2026-08-04

### Features

- **Keyless release signatures and build provenance for every shipped
  archive.** Release artifacts and `checksums.txt` now receive Sigstore
  keyless signatures with published certificates, while separate build
  attestations record the source commit and workflow that built each artifact.
- **Linear routing catalogs.** `linear list-teams` and `linear list-projects`
  provide deterministic, exhaustively paginated routing data, including stable
  membership rows for projects shared by multiple teams.

### Fixes

- **Blocker resolution fails closed.** Relation reads now reject malformed,
  incomplete, unknown, or truncated data instead of treating an issue as
  unblocked.
- **Linear label operations are scoped and safe.** Unknown requested labels
  stop create and update operations before mutation; team-scoped label catalogs
  include only applicable team and workspace labels; and `apply-label --create`
  creates an applicable team label, handles a concurrent duplicate safely, and
  uses additive label updates.
- **Interactive Claude sessions retain their composed system-prompt append,**
  while content-as-data safety instructions are applied after base or override
  prompt selection so a system override cannot replace them.
- **Linear issue listings paginate beyond one upstream page** while preserving
  output order and rejecting malformed, cyclic, oversized, or truncated page
  data.
- **Daemon control listeners reject non-loopback binds before opening a
  socket,** including through direct library use.
- **Release signing now operates on final artifacts deterministically.**
  Developer ID signing and notarization happen before archive and checksum
  creation, and signing certificates are registered for release publication.

### Chores

- Retired the obsolete AF-TUI and AgentFactory names from user-facing text,
  while preserving compatibility-only identifiers and historical references
  where they remain part of an existing contract.

---

## v0.57.0 — 2026-08-03

### Features

- **New top-level `host` noun — the commands for *this machine*.** `host` owns
  the local daemon's lifecycle (`install`, `uninstall`, `setup`, `run`,
  `status`, `logs`, `doctor`, `pause`, `resume`, `update`, `drain`, `stop`,
  `stats`, `evict`, `set`) alongside this machine's workarea pool, the
  providers and kits installed on it, project admission, and the local
  live-session dashboard (`provider`, `kit`, `workarea`, `project`, `watch`) —
  20 leaves, pinned by test so a future silent drop fails the build.
- **`afcli.NewHostCmd(ds, cfg)` is exported.** A composing downstream binary
  consumes one factory instead of hand-assembling an equivalent tree, and
  later additions to `host` reach it without a second edit. Each parent gets a
  fresh tree built from the same constructors: a `cobra.Command` carries a
  single parent pointer, so one shared instance would corrupt `CommandPath()`
  and every usage string rendered from it.
- **`fleet-watch` is now `host watch`** — it has always been a this-host
  dashboard. `fleet-watch` is retained as a hidden alias.

### Chores

- **`daemon` is now a hidden deprecated alias of `host`**, carrying the
  identical lifecycle leaves, so every existing `daemon <verb>` invocation
  keeps working. Its `Deprecated` string names a concrete removal version,
  **v0.58.0**, rather than "the next release". Alias descendants are
  deliberately not cobra-`Deprecated` — that would empty `daemon --help`;
  instead each prints the notice to **stderr** naming the exact replacement
  path, so `daemon status --json | jq` still parses.
- **Upgrade hazard for the v0.58.0 alias removal.**
  `installer/{launchd,systemd}.DaemonSubcommand` now registers
  `<host-binary> host run` instead of `daemon run`. Service units written by
  earlier builds still invoke `daemon run` and keep working for the whole alias
  window, but a unit already on disk is only rewritten by a re-run of
  `host install` — so the removal release must force (or verify) a re-install
  first, or the service stops on every machine that has not re-installed. The
  precondition is documented at the removal-version constant.
- User-facing strings swept to the new noun: install/uninstall/pause/stop help,
  the doctor "service is not installed" error, the daemon-unreachable hint
  (which also pointed at a `daemon start` subcommand that has never existed),
  the agent worker's provider-probe hint, `README.md`, `daemon/README.md`, and
  the standalone credentials doc.

---

## v0.56.6 — 2026-08-03

### Features

- **Daemon honours control-plane host status in the claim path.** The daemon
  already received and stored the host-status signal on every heartbeat
  response, but nothing consulted it before claiming new work. The poll loop
  now suspends claiming the moment the control plane reports the bound pool
  as paused, draining, disabled, or deleted; in-flight sessions and the
  heartbeat loop are untouched, and claiming resumes automatically once
  status returns to ok. An unrecognised status (including one that carries
  its own re-registration path) is deliberately not treated as a claim gate,
  so a newer server can never take a working daemon offline.
- **Daemon reports its own lifecycle status on the heartbeat.** The daemon
  computed its idle/busy/draining status on every heartbeat, but the value
  was dropped before reaching the wire — the struct actually marshalled onto
  the request body had no field for it. The heartbeat body now carries an
  optional `status` field.
- **`pool.deleted` is now handled** instead of falling through to the
  unsupported-operation default and NACKing on every heartbeat. It now
  records the host status immediately, so claiming suspends without waiting
  for the next heartbeat, and ACKs applied.

### Fixes

- **Interactive sessions honour `Spec.Autonomous`.** The interactive REPL
  spawn path discarded every `agent.Spec` field except the prompt, so it
  silently fell back to the CLI's default permission mode instead of mapping
  `Autonomous` to the same permission flag the headless spawn path has always
  used. Interactive and headless sessions built from an identical `Spec` now
  agree on permission posture. **Behaviour change:** interactive sessions
  dispatched with `Autonomous: true` now run under the same widened
  permission mode headless sessions already used.
- **Git auth headers are scoped to the remote they authenticate.**
  `internal/gitexec.HardenedEnv` injected the per-invocation credential as a
  bare `http.extraHeader`, which git applies to *every* HTTP(S) remote — and,
  because it travels via `GIT_CONFIG_*`, to every descendant process too
  (submodule fetches, `go mod download`, npm/pnpm git dependencies, pip VCS
  installs, SwiftPM). Besides offering the credential to unrelated hosts, this
  broke operations that should have succeeded: attaching *any* credential to an
  anonymous clone of a *public* repository makes the forge authenticate it, so a
  stale token turned a working clone into `remote: Invalid username or token`.
  The header is now emitted as `http.<remote>.extraHeader`, and an inherited
  unscoped `http.extraHeader` is reset to the empty list on every invocation so
  a stale ambient credential can no longer outrank the one an operation intends
  to use. A header that cannot be scoped (no remote, an SSH/scp-style remote, a
  local path) is dropped and logged rather than broadcast. `HardenedEnv` now
  takes a `gitexec.Auth{Header, RemoteURL}` in place of a bare header string;
  the package is module-private, so no downstream embedder API changes.

---

## v0.56.5 — 2026-07-31

### Features

- **Repository warm host (`donmai code host`).** A long-lived HTTP process mode
  serving the frozen six-tool code-intelligence contract at
  `POST /v1/tools/call` through the existing native engine. Workareas are keyed
  by exact immutable bindings (`orgId`, `projectId`, `repositoryPathId`,
  `revisionKind`, `revision`); the bounded pool single-flights warming, issues
  ref-counted leases, and evicts only idle LRU/TTL entries. Opaque repository
  IDs resolve solely through an operator-owned repository catalogue — clone
  sources and Git credentials never arrive in request JSON or JWT claims, and
  embedded HTTP(S) URL credentials are rejected. HS256 bearer JWTs are verified
  fail-closed against configured issuer, audience, expiry, signature,
  invocation subject, and every binding claim, with a defense-in-depth
  held-lease binding equality check. `CODE_INTEL_HOST_JWT_SECRET` is blocked
  from forwarded agent and Git child-process environments (#243).
- **Path-ID warm-host catalogs and a Git auth seam.** Generated daemon
  repository entries now carry `pathId`, and warm-host catalogs are required
  and indexed by `pathId` — the database row `id` is retained as metadata only.
  A new `GitFactory.GitAuth` seam forwards `afcli.Config.CodeHostGitAuth` into
  clone and fetch operations, injecting credentials only as an in-memory
  `http.extraHeader`; static credential-helper and SSH-key configuration
  remains supported. Composing binaries must populate `RepositoryEntry.PathID`
  and set `CodeHostGitAuth` from their runtime-JWT token resolver (#244).
- **Outbound host relay tunnel client.** New public
  `github.com/RenseiAI/donmai/hostrelay` host-relay-v1 wire codec plus a strict
  outbound-only WSS client for a single workload connection, with bounded
  forwarding, deadlines, cancellation, liveness pings, and no replay on
  disconnect. Optionally wired into `donmai code host` behind identity flags and
  exactly one of `--relay-token-env` or `--relay-token-file`; local host
  signing-secret env names are rejected as tunnel-token inputs. No inbound
  listener is introduced (#245).

### Chores

- Dependency maintenance: Go module `go-minor-patch` group bumped across 10
  updates (#183) and the GitHub Actions group across 9 updates (#201).

---

## v0.56.0 — 2026-07-27

### Features

- **Reusable prompt-experiment driver.** New OSS-pure `eval/experiment`
  package: bounded arm/experiment identity, SHA-256-bound process-local
  prompt variants, balanced-matrix preplanning, deterministic shared
  perturbations, and a fail-closed context-reset seam. `eval/codeintel`
  becomes a consumer of the shared matrix (#226).

### Fixes

- **Interactive sessions never receive the batch work prompt.** An
  interactive-mode session with no seed prompt used to fall through to the
  development work-type template ("Start work on …") against its synthetic
  session anchor, so the hosted agent immediately self-reported blocked.
  Interactive builds now produce an empty user prompt (harness starts idle
  awaiting attached input); a provided seed prompt is delivered verbatim;
  batch/interview prompts are byte-identical to before (#228).
- **Interactive heartbeat loss degrades instead of killing (F1).** For
  `sessionClass=interactive`, heartbeat strike-out and post-wake
  `refreshed=false` no longer terminate the session: the pulser logs a loud
  degrade, keeps ticking through the outage, and resumes cleanly on
  recovery. Non-interactive sessions keep fail-fast behavior. The launchd
  installer also emits the durability keys (`ExitTimeOut` covering the
  drain window, `AbandonProcessGroup`, `KeepAlive{Crashed}`,
  `LegacyTimers`) (#222).
- **opencode ETXTBSY flake closed at the root**: the fake CLI fixture is
  built once in `TestMain`, eliminating the fork/execve descriptor window
  (#225).

### Chores

- CI: worker-image PR builds cut from ~7m35s to ~49s (cross-compile from
  `BUILDPLATFORM`, docs path filters) (#224); skip counts reported and the
  duplicate govulncheck run removed (#227).

---

## v0.55.0 — 2026-07-26

### Features

- **Worker-local translating gateway (M1).** A `ModelEndpoint` host that
  presents an openai-chat surface on a loopback-only bind (#212), now bound as
  a per-agent-run gateway session by the worker (#219). The gateway executes a
  chosen capability cell; it never chooses one. Upstream credentials stay with
  the worker — `DONMAI_GATEWAY_UPSTREAM_API_KEY` and
  `DONMAI_GATEWAY_UPSTREAM_BASE_URL` are blocklisted from child environments.
- **pi harness.** Greenfield pi adapter with an explicit trust boundary (#206),
  registered in the agent-run constructor list (#214).
- **opencode Lane B.** Serve/HTTP adapter (#205) with the resolved-profile
  `preferServer` hint threaded into the constructor (#209).
- **Canonical credential blocklist.** `blocklist.json` is generated as the
  cross-repo single source of truth for worker-only env names (#210).
- **Matrix integrity.** `binaryPins` section with opencode version-pin
  enforcement (#203); terminal-event conformance contract wired onto the
  claude/codex/stub harnesses (#204).
- **Cells smoked.** The opencode `openai×direct` (#218) and
  `openai×gateway` (#221) capability cells flipped `smoked: true` on accrued
  green smoke history.

### Fixes

- **Gateway hardening.** Upstream base-URL validation, inherited-environment
  blocklist filtering at every `ComposeChildEnv` site, and classified upstream
  error responses instead of raw transport/provider detail (#220).
- **pi protocol.** Speak the real pi 0.80.10 RPC + extension protocol (#215);
  thread the resolved endpoint into the runner spec (#216).
- **opencode.** Lane-B SSE frames wrap payloads in `data` (#211).
- **Prompt hardening.** Injection guards + stale runner-line removal in
  `system_base.tmpl` (#207) and `system_base.yaml` (#208).

### Chores

- Linear command family extracted into `afcli/linearcmd` (#213); docs path
  updates (#217).

---

## v0.54.1 — 2026-07-23

### Fixes

- **Truthful stop acknowledgement during natural cleanup.** `StopSession` now
  returns an idempotent acknowledgement for a generation still owned in the
  registry during natural cleanup, instead of a false `404 session not found`
  from the daemon and HTTP stop endpoint, without signaling, canceling, or
  altering classification. Truly absent or released generations still return
  not-found. (#198)
- **opencode adapter contract and flag fixes.** Successful `opencode run`
  sessions no longer emit a spurious `spawn_no_result` error after the terminal
  result event; the unsupported permission-skip flag was replaced with
  `--auto`; the default endpoint port now matches opencode's actual default
  (4096). Adds a shared terminal-event conformance check. (#199)

### Chores

- CI: every job now sets `timeout-minutes`. (#200)
- Security: bump indirect `google.golang.org/grpc` to 1.82.1
  (GHSA xDS RBAC / HTTP/2 fixes; dependabot alert 18).

---

## v0.54.0 — 2026-07-20

### Features

- **Durable terminal-workarea leases.** Successful sessions can retain their
  exact workarea under a bounded, crash-recoverable lease until semantic result
  acknowledgement or expiry. The daemon persists canonical lease, receiver,
  immutable status-outbox, release, reaper, and quarantine authority; status
  payloads expose only a path-free four-field projection, and restart replay
  resolves fresh ephemeral authorization without persisting bearer tokens.

---

## v0.53.0 — 2026-07-20

### Features

- **Per-session credential-socket capabilities.** The Go and TypeScript
  credential clients can send an optional `HELLO.capability`, resolved from an
  explicit option or `DONMAI_CREDENTIAL_CAPABILITY`, while continuing to omit
  the field for legacy clients and servers. The capability control variable is
  blocklisted from credential snapshots and updates.
- **Credential requirement metadata.** Daemon poll, resolved-profile,
  session-detail, and spawn-spec wires now carry ordered, non-secret
  `credentialRequirements` groups plus the resolved `harness` and
  `servingHost`. All fields are additive and omitted when absent; explicit
  empty requirement lists and group/name ordering remain distinguishable while
  decoding and are forwarded without normalization.
- **Interactive session initial prompts.** Carries the optional `initialPrompt`
  field through daemon polling into the runner and writes it exactly once as the
  first PTY input for interactive sessions. Delivery remains cancellable on
  ownership loss and does not change headless or interview prompt construction.
- **Classified interactive occupancy.** Registration and heartbeat payloads can
  report additive `activeInteractiveCount` alongside total active sessions,
  counting both current interactive mode and its legacy interview alias while
  preserving absent-versus-zero compatibility for older embedders.

### Fixes

- **Aborted spawn and session-detail cleanup.** Adds the public
  `SpawnerOptions.OnSpawnAborted` rollback hook with exact ownership semantics:
  pre-spawn failures retain their own cleanup, process-start failures roll back
  once with the returned wrapped error, and successful starts transfer cleanup
  to `SessionEventEnded`. `AcceptWorkWithDetail` validates matching session ids,
  rejects duplicate active deliveries before replacing their detail, and uses
  generation-owned rollback so a rejected attempt cannot delete a live or later
  session's detail.
- **Data-free credential frame diagnostics.** Wrong handshake frames and
  unknown post-handshake frames now produce fixed Go and TypeScript diagnostics
  that never interpolate peer-controlled frame types or reflected capability
  material.
- **Interactive attach reconnection.** The runner can re-read a rotating attach
  token from `ATTACH_TOKEN_FILE` for every relay dial attempt, so a reconnect is
  not stranded after the initial short-lived token expires. A missing or
  unreadable file may fall back to the static token during startup or atomic
  refresh races, with deduplicated warnings. An existing empty, malformed, or
  oversized file fails explicitly instead of silently presenting stale auth,
  and degraded auth refresh retries are bounded.
- **Interactive attach child-environment isolation.** Runner-owned `ATTACH_URL`,
  `ATTACH_TOKEN`, and `ATTACH_TOKEN_FILE` controls are removed from every
  provider process, PTY child, and model-invoked tool subprocess, including
  explicit per-session environment overrides, while remaining available to the
  runner's host-side attach leg.

### Chores

- **Adaptive PTY firehose race gate.** Sizes the race-mode backpressure volume
  from a bounded warmup throughput probe instead of a machine-specific fixed
  byte count, retaining all existing pressure and memory assertions.
- **Secret-safe credential metadata tests.** Verifies ordered credential
  requirements directly instead of serializing session-detail fixtures that
  also contain secret-bearing authentication fields.
- **Faster hosted CI.** Migrates repository workflows to Blacksmith runners
  without changing their test, security, release, or image-build responsibilities.
- **Reproducible release automation.** Pins the Blacksmith worker-image actions
  to reviewed immutable commits; makes every publisher share one strict SemVer
  tag grammar and prove a detached checkout at the tag's peeled commit; passes
  the verified tag explicitly to GoReleaser; prevents manual retries and
  prerelease tags from moving GitHub Latest, the GHCR `latest` image, or E2B
  `default`; skips the Homebrew publisher for every prerelease and manual retry
  so older tags cannot roll back the stable cask; publishes an E2B
  `donmai-worker:<version>` target for every release; and anchors GoReleaser
  publication to the exact commit it built.
- **Go 1.25.12 release floor.** Raises the module and worker-image toolchain to
  Go 1.25.12 and makes every Go-using workflow consume the canonical `go.mod`
  version instead of carrying independent floating or stale versions.

---

## v0.52.1 — 2026-07-15

### Chores

- **Interactive-attach viewertest harness.** Adds an OSS viewer-side test
  harness for the interactive attach path: a `viewertest` package with a
  screen-decode driver and Screen-assert helpers over the attach VT feed, plus a
  `vtfixture` fixture TUI and viewer-driven `snapshot_request` support in the
  attach test client. Test infrastructure only — no changes to shipped runtime
  behavior.

---

## v0.52.0 — 2026-07-14

### Features

- **Outbound interactive attach and PTY hosting.** Adds the
  versioned attach wire, stateful terminal sanitizer and snapshots, bounded PTY
  host, outbound attach client, interactive runner loop, and registry-declared
  Claude Code, Codex, and shell PTY harness modes without introducing an inbound
  listener into the OSS daemon.

### Fixes

- **Deterministic interactive terminal environment.** PTY children now receive
  `TERM=xterm-256color` and `COLORTERM=truecolor` regardless of the launching
  process's terminal environment, while explicit per-session overrides remain
  authoritative.

---

## v0.51.0 — 2026-07-12

### Features

- **Hard per-session daemon mutation.** Heartbeats now apply `session.kill`
  mutations by sending `SIGKILL` to the daemon-owned worker process group,
  preserving sibling sessions and reporting applied or failed mutation ACKs on
  the next heartbeat. Repeated kills of a known, already-ended session are
  idempotent; unknown session IDs fail closed instead of signaling arbitrary
  processes.

---

## v0.50.3 — 2026-07-10

### Features

- **Explicit project admission.** Daemon configuration now keeps the set of
  enabled projects separate from repository resources, allowing a project to
  be admitted before any repository is configured and allowing multiple
  repositories to belong to one project. Existing configurations migrate to
  the versioned contract while preserving repository credentials and stable
  project identifiers.

### Chores

- **Reliable release snapshots.** Local release dry-runs now skip the
  production signing pipe explicitly, matching GoReleaser v2 behavior while
  leaving tag-pushed release signing unchanged.

---

## v0.39.0 — 2026-06-11

### Features

- **Durable CI wait — runner half (ADR-2026-06-10-durable-ci-wait.md).** Agent
  sessions no longer wait for remote CI; the orchestration layer owns the CI
  wait. The runner now captures the worktree's head commit at envelope-build
  time (after tail recovery and the backstop) into the already-typed
  `Result.CommitSHA`, and the terminal status post carries additive
  `commitSha` + `pullRequestUrl` fields so the platform can correlate CI
  completion events to the session's pushed head. The development prompt
  contract is redefined: `WORK_RESULT:passed` means local verification green
  (tests/typecheck/lint) + branch pushed + PR open — remote CI is explicitly
  excluded, and a new hard rule forbids in-process wake-ups that expect to
  outlive the final message. Additive wire fields; old platforms ignore them.

### Security

- **Kit installs now default to `signed-by-allowlist` (BREAKING).** The
  daemon's kit trust gate no longer defaults to `permissive`: with no
  `trust:` block in `daemon.yaml`, only kits whose sigstore signature
  verifies AND whose signer (Fulcio SAN) appears in `trust.issuerSet`
  install. Unsigned/unverified kits are rejected (HTTP 403) with an error
  spelling out every remediation path; `signed-by-allowlist` with an empty
  `issuerSet` fail-closes installs (the kit surface stays readable) instead
  of silently accepting any validly-signed kit. Operators who knowingly
  accept unsigned-kit risk can opt out per install
  (`donmai kit install --allow-unsigned`, audit-logged) or globally via
  `trust.mode: permissive` / `DONMAI_KIT_TRUST_MODE=permissive` (logs a
  prominent warning per gated install). Also fixed: SAN-only
  `trust.issuerSet` entries were dropped as malformed (sigstore-go requires
  issuer criteria), so a configured allowlist could never match — entries
  now match the SAN exactly with the OIDC issuer wildcarded; and a verifier
  construction failure now keeps the configured trust mode (fail-closed)
  instead of downgrading to a permissive verifier. The trust-gate 403
  detail now reaches `donmai kit install` output, which appends the
  allowlist/override/permissive guidance. Closes the "operator installs
  attacker kit → arbitrary shell execution" gap (CWE-494). See
  `daemon/README.md` § "Kit install trust gate".

- **dmk_ machine token no longer travels in a URL query string.** The
  dashboard claim link printed on `daemon install` now carries the token in
  the URL fragment (`<dashboard>/claim#token=…`) instead of
  `…/api/auth/claim?token=…`. Fragments are never sent over the wire, keeping
  the secret out of server access logs, proxy logs, and Referer headers.
  Requires the paired dashboard release that serves the `/claim`
  fragment-exchange page.

### Fixes

- **Daemon runtime-token churn is now quiet.** Three-part fix for the
  unbounded daemon-error.log growth: (1) a proactive token refresher re-mints
  the runtime JWT before expiry (lead 5m, retry 1m), so the hourly reactive
  401→refresh cycle on BOTH the heartbeat and poll paths becomes a rare
  backstop; (2) any refresh now fans fresh credentials out to both loops
  (`SetCredentials`), eliminating the duplicate second refresh per expiry;
  routine "rejected — refreshing" lines demoted Warn→Info and the
  `[runtime-token]` trigger event renamed `401`→`refresh-requested`;
  (3) `daemon run` rotates `daemon.log`/`daemon-error.log` at 10 MiB
  (copy-truncate, one `.1` generation) at boot and every 6h.
- **Activity toolOutput truncation no longer drops trailing PR URLs.** The
  forwarded tool-output cap is raised 500 → 2000 chars
  (`DefaultMaxToolOutputChars`), switches from head-only to middle-elision
  truncation (head + tail survive — `gh pr create` prints the PR URL last),
  and is now overridable per poster via `Config.MaxToolOutputChars`
  (negative disables the cap).
- **`arch assess` explains diff-fetch degrades.** When the GitHub CLI is
  missing (or the PR diff fetch fails), the metadata-only fallback now prints
  WHY to stderr — including the `gh` install instructions — instead of silently
  emitting zero observations.

### Changes

- **Arch-drift seam is contract-only.** Removed the `LaneAdapter` reference
  implementation from `afclient/codeintel` — per
  ADR-2026-06-07-intelligence-implementation-is-platform, OSS ships the
  `ModelAdapter` interface, request/response types, and `DriftVerdictSchema`
  only; drift implementations live with the intelligence owner.
- **Governor queue: legacy `agentfactory:governor:queue` dual-write/dual-read
  removed.** The debrand transition window is over — `Enqueue` writes only the
  canonical `donmai:governor:queue` key and `Peek` no longer falls back to the
  legacy key.

---

## v0.13.0 — 2026-06-02

### Changes

- **Memory inject is now platform-gated per project — no worker config.**
  Removed the `MEMORY_INJECT_ENABLED` env gate. The runner wires the heartbeat
  `OnInject` hook whenever the provider supports message injection (claude);
  whether a block is delivered is decided entirely by the platform (it only
  returns an `inject` on the lock-refresh response when the project's memory
  config has runtime-inject enabled). Daemons/TUIs need zero local config —
  a tenant toggles memory in project settings on the platform. Pairs with
  platform PR #203.

---

## v0.12.0 — 2026-06-02

### Features

- **Agent memory runtime inject (Wave 3).** Deliver platform-computed memory
  blocks into a running session via the per-session lock-refresh heartbeat →
  `handle.Inject` (claude `--resume`, between-turn). Adds `refreshResponse.inject`
  + `refreshRequest.ackedInject` echo to the pulser; the runner drains injects at
  the post-terminal seam through a shared `injectDirective` helper. Env-gated by
  `MEMORY_INJECT_ENABLED` (default off). Pairs with platform PR #202.
- **Dispatch-time memory fold.** New `memoryBlock` field threaded through
  PollWorkItem → SessionDetail → QueuedWork → prompt builder, folded under an
  `# Agent Memory` heading. Works for all providers (not just claude).

---

## v0.7.7 — 2026-05-12

Patch — schema fix for `ListWorkflowStates`.

### Fixes

- **`queryListWorkflowStates` $teamId — `String!` → `ID!`.** Linear's
  schema rejects `String!` at the `filter: { team: { id: { eq: $teamId } } }`
  position with `Variable $teamId of type String! used in position
  expecting type ID.`. The error surfaced for the first time once
  v0.7.6's CLI Linear proxy started normalizing Linear-side GraphQL
  errors back to the caller — every `rensei linear update-issue --state`
  (which resolves a state name → ID via this query) was failing as
  "server error" before the normalization. Sibling queries
  (`queryListSubIssues`, `queryListBacklogIssues`) already used `ID!`;
  this one was the outlier.

---

## v0.7.6 — 2026-05-12

CLI Linear proxy support — `linear` subcommands can now authenticate via
a downstream-embedder's platform login session instead of requiring a
`LINEAR_API_KEY` env var. Per
donmai-architecture/ADR-2026-05-12-cli-linear-proxy.

### Features

- **`linear.Client.ProxyMode` + `linear.NewProxiedClient(baseURL, rskToken)`** —
  the Linear GraphQL client gains a proxy-mode toggle. When `ProxyMode`
  is true the `Authorization` header switches from raw `<APIKey>` (Linear-
  direct semantics) to `Bearer <APIKey>` (platform proxy semantics), and
  `NewProxiedClient` composes a `BaseURL` that targets the embedder's
  own GraphQL proxy route. All query/mutation strings and
  response decoders are unchanged — `linear.Linear` callers don't care
  which mode they got.
- **`afcli.newLinearCmd(ds)` accepts a DataSource factory.** Matches every
  other afcli command that touches an embedder's API. Resolution order
  inside `newLinearClient`:
    1. `LINEAR_API_KEY` / `LINEAR_ACCESS_TOKEN` env → direct path.
    2. Authenticated `*afclient.Client` from `ds()` (rsk_ token + base URL)
       → `linear.NewProxiedClient`.
    3. Neither → actionable error pointing the user at the env var or
       `rensei login` + `rensei project trackers connect-linear`.
- **`afclient.CredentialsFromDataSource(ds)`** — pure helper that recovers
  `(baseURL, token, ok)` from a DataSource. Returns ok=false for
  unauthenticated or non-Client DataSources; callers degrade gracefully.

### Chores

- `afcli/commands.go:76` now passes `ds` to `newLinearCmd`. This is the
  one-line closure of the structural bypass that motivated the ADR.

---

## v0.7.5 — 2026-05-12

Activity-poster wire-format extension that lets the platform reconstruct
Layer 6 hook events from daemon-emitted tool calls (per
donmai-architecture/ADR-2026-05-12-cross-process-hook-bus-bridge),
plus a daemon-readiness fix and a launchd KeepAlive change.

### Features

- **`runtime/activity` carries toolUseId / isError / durationMs / providerName** —
  the wire payload to `POST /api/sessions/<id>/activity` now includes the
  four fields the platform-side bridge needs to reconstruct
  `pre-tool-use` / `post-tool-use` / `tool-use-error` hook events. The
  daemon-internal `agent.ToolUseEvent` / `agent.ToolResultEvent` already
  carried `ToolUseID` and `IsError` — `mapEvent` was stripping them. The
  poster tracks per-tool-use start times in a `sync.Map` keyed on
  `ToolUseID` so paired result events get a real wall-clock `DurationMs`.
  `ProviderName` is threaded from `qw.resolvedProvider()` at poster
  construction.

### Fixes

- **Daemon: never report ready while the spawner is silently NACKing** —
  fixes a window where a host install would report `af daemon stats` as
  healthy/idle even though every claimed session was being NACK'd
  immediately because of an allowlist mismatch. The readiness probe now
  observes the spawner's NACK rate and surfaces a degraded status.
- **Installer: KeepAlive only on failure** — launchd was respawning the
  daemon on user-initiated `af host stop`. The plist now sets
  `KeepAlive: { SuccessfulExit: false }` so a clean stop sticks; a crash
  still relaunches.

---

## v0.7.2 — 2026-05-08

Bug-fix roll-up after v0.7.1: three afclient corrections for the platform's
`/api/public/session-activities` endpoint (so unauthenticated CLI calls reach
the public branch and authenticated ones don't double-feed `sessionHash`),
plus daemon hardening — install/uninstall now wipes `~/.rensei/daemon.jwt`
to break re-register loops on stale tokens, and rejected work is NACK'd
instead of silently dropped.

### Fixes

- **`afclient.GetActivities` targets `/api/public/session-activities`** — the
  previous path was `/api/sessions/<id>/activities`, which routes through the
  authenticated tree and 404s for the public CLI flow.
- **`sessionHash` only on unauthenticated GetActivities** — when the caller
  has a `rsk_` token, omitting `sessionHash` lets the platform take the
  `rsk_`-scoped read path. Authenticated callers were sending both, so the
  server applied the public-hash filter inside the rsk_ branch and silently
  returned empty.
- **Unauthenticated GetActivities passes `sessionHash`** — the inverse of
  the above for the no-`rsk_` branch. Public CLI calls without a token now
  carry the hash so the platform's public hash-keyed lookup succeeds.
- **Daemon NACKs rejected work + silences misleading allowlist WARN** —
  when the daemon refuses a session for allowlist reasons it now NACKs the
  work back to the queue (instead of leaving it claimed-but-unrun) and the
  WARN that read like a fatal error has been clarified.
- **Daemon wipes cached JWT on install/uninstall** — removes
  `~/.rensei/daemon.jwt` so a re-install on a stale machine doesn't loop on
  a JWT minted for a worker_id the platform no longer knows. A downstream
  embedder's `host install` already had this behaviour; the upstream `af daemon
  install` now matches.

### Tests

- **`test(afcli): stop tests from clobbering the developer's launchd
  domain`** — `go test ./...` on macOS could previously `bootout` the
  developer's real `dev.rensei.daemon` LaunchAgent because install/uninstall
  tests took the ServiceManager path. Tests now pass
  `--skip-service-manager` (the v0.7.1 hidden flag) explicitly and only the
  ServiceManager-specific suite exercises the real launchd domain.

### Docs

- **`af provider --help` no longer leaks roadmap commentary** — the Long
  help text was carrying a "TODO: per-Provider-Family registries" note that
  surfaced in user-visible CLI output.

---

## v0.7.0 — 2026-05-07

### Features

- **Daemon HTTP control API for the four operator surfaces (Wave 9)** — Provider, Kit, Workarea, and Routing surfaces now ship as canonical OSS endpoints under `/api/daemon/*`, joining the pre-existing seven daemon lifecycle routes. New endpoints: `GET /api/daemon/providers`, `GET /api/daemon/providers/<id>`, `GET /api/daemon/kits`, `GET /api/daemon/kits/<id>`, `GET /api/daemon/kits/<id>/verify-signature`, `POST /api/daemon/kits/<id>/{install,enable,disable}`, `GET /api/daemon/kit-sources`, `POST /api/daemon/kit-sources/<name>/{enable,disable}`, `GET /api/daemon/workareas`, `GET /api/daemon/workareas/<id>`, `POST /api/daemon/workareas/<archiveID>/restore`, `GET /api/daemon/workareas/<idA>/diff/<idB>`, `GET /api/daemon/routing/config`, `GET /api/daemon/routing/explain/<sessionID>`. Localhost-only auth model (no bearer). Contract locked in `donmai-architecture/ADR-2026-05-07-daemon-http-control-api.md`.
- **`af provider` / `af kit` / `af workarea` / `af routing` Cobra command trees** — First-class top-level commands on the `af` binary, sourced from the new daemon HTTP surface. `provider list/show`, `kit list/show/install/enable/disable/verify/sources`, `workarea list/show/restore/diff`, `routing show/explain`. Each delegates to the local daemon at `127.0.0.1:7734` (overridable via the daemon-URL environment variable) and renders through the new `afview/` package.
- **New public package `afview/`** — Houses surface-specific composed renderers (`afview/provider`, `afview/kit`, `afview/workarea`, `afview/routing`). Joins `afclient`/`afcli`/`worker` as the fourth public package. Both binaries (af and rensei) import the same renderers; no forks. Plain-text fallbacks for each surface's list/detail views are what `rensei-smokes` pins against.
- **21 new `afclient` types** — Provider/Kit/Workarea/Routing wire types live in `afclient/{provider,kit,workarea,routing}_types.go` matching the daemon's `/api/daemon/*` namespace. Notable shapes: `ListProvidersResponse.PartialCoverage` flag (honest about agent-runtime-only coverage in this wave), `WorkareaSummary.Kind` discriminating active pool members vs on-disk archives, structured `WorkareaDiffEntry` with per-path SHA-256 hashes + size + mode + symlink target, `RoutingDecision` + `RoutingTraceStep` for per-session decision explain.
- **8 new exported `afcli` factories** — `NewProviderCmd`, `NewKitCmd`, `NewWorkareaCmd`, `NewRoutingCmd` and their backing private helpers, exported via `afcli/exports.go` so downstream binaries can graft the canonical command trees under their own parent commands. The rensei binary uses these to expose `rensei host {provider,kit,workarea}` and `rensei routing` without forking.
- **Workarea diff streaming** — `GET /api/daemon/workareas/<idA>/diff/<idB>` switches between a single JSON envelope and NDJSON streaming based on entry count vs the daemon's configured threshold (default 1000, `daemon.yaml` key `workarea.diffStreamingThreshold`). Both shapes carry the same `WorkareaDiffEntry` per-path payload; consumers discriminate via `Content-Type`. The afclient method consumes both into a unified `WorkareaDiffResult`.
- **Workarea archive restore** — `POST /api/daemon/workareas/<archiveID>/restore` materialises an archive into a fresh active pool member with a NEW id (archives are immutable). Conflicts on `IntoSessionID` → 409; pool saturation → 503 with Retry-After; corrupted archive → 400.
- **Daemon-side Kit registry** — Minimal in-process Kit registry that scans `~/.rensei/kits/*.kit.toml` per `005-kit-manifest-spec.md`'s § Daemon kit registry. Multi-path support via `daemon.yaml` `kit.scanPaths` override. Malformed manifests log warnings and are excluded; empty registry returns `{kits: []}` with HTTP 200. Enable/disable state persisted to `<scanPath>/.state.json`.
- **Daemon-side routing trace store** — In-memory ring buffer (default 50) of recent routing decisions plus per-session lookup keyed on `SessionID` for `routing explain`. Hookable `RecordDecision` seam for the future cross-provider scheduler. Default Thompson-Sampling weights `{Cost: 0.7, Latency: 0.3}` per `004-sandbox-capability-matrix.md`.
- **`runner.ProviderView` adapter** — Widens `runner.Registry` for HTTP surface use. Surfaces the in-process AgentRuntime registry as the `agent-runtime` Provider Family entries; documented `partialCoverage: true` flag honestly reports the other seven Provider Families return empty until per-family registries land.

### Fixes

- **None specific to this release.** Wave 9 was a structural refactor; earlier observability bug (`auditClientFromConfig` delegating to the daemon-targeted client) was caught in a downstream embedder's parallel cleanup and is fixed there.

### Chores

- **`daemon.Version` bumped to `0.7.0`** — reported in registration and status payloads; was last bumped to `0.5.5` and drifted out of sync with the git tag during v0.6.0.
- **New error sentinels** — `ErrConflict`, `ErrUnavailable`, `ErrBadRequest`, `ErrUnimplemented` in `afclient/errors.go` for HTTP 409 / 503 / 400 / staged-implementation cases.

---

## v0.6.0 — 2026-05-06

### Features

- **Ollama agent-runtime provider (full real impl)** — Local-first provider against `http://localhost:11434/api/chat` with `stream=true`. Stateless: `Resume` and `Inject` return `ErrUnsupported`; `Stop` cancels the in-flight request via context. Probe is `GET /api/tags`; missing daemon → registry warn-and-skip. 25 unit/integration tests via httptest fake. Capabilities conservative (no tool plugins, no resume, no MCP).
- **Gemini native agent-runtime provider (full real impl)** — Against Google's `generativelanguage.googleapis.com/v1beta/models/<model>:streamGenerateContent?alt=sse`. Spec translation builds `Contents` + `systemInstruction` + `GenerationConfig`; event mapping handles text parts, finishReason/usageMetadata terminals, promptFeedback.blockReason errors. Auth via `GEMINI_API_KEY` or `GOOGLE_API_KEY`. 26 tests.
- **Amp + OpenCode providers (registration-only)** — Both upstream APIs lack the stability today for a real runner. Constructors probe their env/endpoint and register cleanly; `Spawn` returns `ErrSpawnFailed` with a clear "runner not yet shipped" message. The contract has the architectural hooks so real impls drop in without contract change once Sourcegraph/SST stabilize. 20 tests across the two.
- **Daemon protocol: `machineId` on register, `maxSessions` on heartbeat** — Aligns with the platform's `worker_hosts` schema. `RegisterRequest.MachineID` populated from daemon config; `HeartbeatPayload.MaxSessions` populated via new `Daemon.maxConcurrentSessions()` getter that reads `Config.Capacity.MaxConcurrentSessions` under `d.mu.RLock()`.
- **Tool-use capability surface declared on every provider** — Adds `AcceptsAllowedToolsList` and `AcceptsMcpServerSpec` to `agent.Capabilities`. Each provider declares the flags honestly: claude (true/true), codex (false/true — MCP via `config/batchWrite`), stub (true/true — exercises gating), ollama / gemini / amp / opencode (false/false). Runner `spec_translation` strips `Spec.MCPServers` and `Spec.AllowedTools` for providers that declare false (warn-and-ignore). New `runner/spec_translation_test.go` and `afcli/tooluse_matrix_test.go`.

### Fixes

- **Data race: `handleSetCapacity` vs heartbeat read of `Capacity.MaxConcurrentSessions`** — The local control API's `POST /api/daemon/capacity` writes the field under `d.mu.Lock()`, but the heartbeat closure captured the underlying pointer and read it without the lock. Routed through new `Daemon.maxConcurrentSessions()` getter. Caught by CI's `-race` detector — the race was real (operator-driven capacity change racing with the next heartbeat tick).

### Features (foundation-tool-use)

- **v2 contract tool-use surface declared on every provider** — Adds the two forward-declared flags from `donmai-architecture/002-provider-base-contract.md` §"Tool-use surface" to `agent.Capabilities`: `AcceptsAllowedToolsList` (provider honors `Spec.AllowedTools` end-to-end) and `AcceptsMcpServerSpec` (provider honors `Spec.MCPServers` end-to-end). Each of the seven providers declares the flags **honestly against what its impl already delivers**: claude (true/true — already wired via `--allowedTools` + `--mcp-config`), codex (false/true — MCP via `config/batchWrite`, AllowedTools dropped because codex routes per-tool permission through the approval bridge), stub (true/true — exercises every gating branch), ollama / gemini / amp / opencode (false/false). Runner spec-translation strips `MCPServers` when `!SupportsToolPlugins || !AcceptsMcpServerSpec` and `AllowedTools` when `!AcceptsAllowedToolsList`, matching the existing warn-and-ignore semantics for capability-gated fields. New tests: `runner/spec_translation_test.go` (gating matrix), `afcli/tooluse_matrix_test.go` (registry-level capability table guard), per-provider capability assertions extended in claude/codex/gemini/ollama/amp/opencode/stub. No upstream API change — Claude already passes the equivalent of `tools[]` via its CLI's `--allowedTools` + MCP stdio bridge; the contract addition is the explicit declaration that providers cannot lie about it.

### Features (v0.5.5)

- **Phase 2 daemon-side stage-prompt scaffolding** — Closes the runner-side gap left by the platform PR #154 that introduced `agent.dispatch_stage`. The daemon's `PollWorkItem` and `SessionDetail` now decode + forward five new wire fields the platform's `QueuedStageWork` extension carries: `stagePrompt` (pre-rendered user-prompt body), `stageId` (canonical stage identifier), `stageBudget` (`{maxDurationSeconds, maxSubAgents, maxTokens}`), `stageLifecycle` (opaque map for the platform to resolve native target states on success/failure), `stageSourceEventId` (CloudEvent correlation id). The runner's `prompt.Builder.Build` now SHORT-CIRCUITS the embedded user-template renderer when `qw.StagePrompt` is non-empty: the platform-rendered prompt is used verbatim with a stage-context preamble (`<stage>development</stage>` / `<stageBudget …/>` / `<stageSourceEventId>…</stageSourceEventId>`) so the agent can self-identify which stage instance it is operating. Cardinal rule 1 holds: when `StagePrompt` is empty the renderer falls back to the legacy `PromptContext` / `Body` / per-work-type-template path (development / qa / research). New env vars `AGENTFACTORY_STAGE_ID` / `AGENTFACTORY_STAGE_MAX_*` surface the stage context to spawned sub-agents. Each `runner.Run` logs one `[runner-stage] sid=… stageId=… mode=stage|legacy` line for grep-driven correlation.

- **Sub-agent budget enforcement at runtime** — New `runner/budget.go` package adds a per-session `BudgetEnforcer` that tracks wall-clock, Task tool invocations, and token usage against the queue payload's `stageBudget`. Wall-clock enforcement uses a `context.WithDeadline` derived from the run start; Task counting matches `Task` and `*__Task` (MCP-namespaced) tool names case-insensitively; token counting sums `InputTokens + OutputTokens` from every per-turn `ResultEvent.Cost` (and the terminal one). On any cap breach the runner: cleanly stops the provider, classifies the failure as `FailureBudgetExceeded` (new `runner/failure.go` constant via `budget.go`), records the breach reason (`max-duration-seconds` / `max-sub-agents` / `max-tokens`) on `Result.BudgetReport`, and posts WORK_RESULT with the breach detail. `BudgetReport` is non-nil on every Run (with `.Enforced=false` for legacy work) so dashboards can distinguish "no budget" from "budget OK". Disabled-enforcer (legacy `agent.dispatch_to_queue` path with no `stageBudget`) is a no-op; cardinal rule 1 holds.

- **Runtime-token refresh probe** — Closes the 5-min `401 → re-register → 404` cycle described. The daemon's `OnReregister` callback (used by both `HeartbeatService` and `PollService`) now routes through new `daemon/runtime_token.go::RefreshRuntimeToken` which **probes `POST /api/workers/<id>/refresh-token` first** with the registration token — preserving the workerId — and only falls back to the existing full `Register(ForceReregister=true)` call (which mints a new workerId, the original bug) when the platform returns 404 / 405 (endpoint not deployed). Once the platform-side companion ships, the daemon picks up the refresh path automatically with no further changes. New `[runtime-token] event=… workerId=… reason=…` structured log line attests which path was taken on every cycle (event values: `401` / `auth-failure-detected` / `refresh` / `refresh.unavailable` / `refresh.error` / `reregister` / `reregister.error`). 401 classification now distinguishes the platform's specific `Runtime token expired` message (`reason=runtime-token-expired`) from generic 401 (`reason=unauthorized`) and 404 (`reason=worker-not-found`) so operators see at a glance which trigger fired the cycle. `RegistrationTokenSwapped=true` flag on the refresh result surfaces when re-register burned the workerId — the operationally noisy signal originally documented.

- **`daemon.Version` bumped to `0.5.5`** — bundles all three above; reported in registration / status payloads.

### Features (v0.5.4)

- **Runner WORK_RESULT → Linear state-transition wiring** — The Go runner now closes the Wave 6 Phase F.2.5 gap that left dev sessions in `Backlog` after a passing implementation. New `runner/sdlc.go` ports the `WORK_TYPE_COMPLETE_STATUS` / `WORK_TYPE_FAIL_STATUS` tables from `donmai-libraries/packages/linear/src/types.ts` and the post-session decision tree from `packages/core/src/orchestrator/event-processor.ts:300-450`. New `runner/contracts.go` ports the per-workType completion contract; development / inflight / coordination / inflight-coordination now require a `WORK_RESULT:passed|failed` marker. New `runner/post_session.go` implements step 11b of the run loop — parses the marker, resolves the target Linear status, and POSTs `updateIssueStatus` to the platform's `/api/issue-tracker-proxy` endpoint via the worker bearer token. Unknown markers post a diagnostic comment instead of stalling the issue. Failures surface as `Result.PostSessionWarnings` + `Result.LinearStatusTransition` (best-effort; a failed transition does NOT change the session's terminal status). Acceptance work continues to defer to the merge worker when a merge-queue adapter is configured (`shouldDeferAcceptanceTransition`). The development prompt template now includes the WORK_RESULT marker requirement so agents emit it on every dev session.
- **Result poster gains `UpdateIssueStatus` + `CreateIssueComment`** — `result/issue_status.go` exposes the platform's issue-tracker-proxy via two thin methods on `Poster`. Same retry/backoff/permanent-vs-transient classification as the existing `Post` path; reuses the worker bearer token and platform URL the runner already has (no new credential surface).

### Features

- **Daemon registers against the real platform** — `daemon/registration.go` and `daemon/heartbeat.go` now target the platform's `POST /api/workers/register` and `POST /api/workers/<id>/heartbeat` endpoints (was: non-existent `/v1/daemon/register` and `/v1/daemon/heartbeat`). Registration token is sent in `Authorization: Bearer`, not in the body. Wire shape: request `{hostname, capacity, version, projects?}`; response `{workerId, heartbeatInterval (ms), pollInterval (ms), runtimeToken, runtimeTokenExpiresAt}`. Heartbeat body is `{activeCount, load?}`. Stub-vs-real switch now accepts both `rsp_live_*` (legacy) and `rsk_live_*` prefixes. Runtime-token expiry (1h TTL, no refresh endpoint) is handled by re-register-on-401/404 with credential swap inside `HeartbeatService`.
- **Daemon version bumped to `0.4.0-dev`** — replaces `0.3.10-sidecar` reported by the bash heartbeat shim that shipped for the 2026-05-01 demo.

### Fixes (v0.5.3 hotfix bucket)

- **Runner heartbeat sends Linear `issueId`, not empty `IssueLockID`** — `runner/loop.go` now constructs `heartbeat.Config{IssueID: qw.IssueID, ...}` instead of sourcing it from `qw.IssueLockID` — a field the platform's poll response never populated, so the runner's `/api/sessions/<id>/lock-refresh` body was always `{"workerId":"...","issueId":""}` and the platform handler returned `400 "workerId and issueId are required"`. Result: 100% of v0.5.0+ heartbeats failed; sessions tripped `LostOwnership` after 3 strikes (~90s on the default 30s interval) on every real run. v0.5.1's child-output capture is what made the failure visible in `daemon-error.log`. Removed the unused `IssueLockID` wire field from `runner.QueuedWork`, `daemon.PollWorkItem`, `daemon.SessionDetail`, and the daemon→runner copy in `afcli/agent_run.go` — there is no separate "lock id" concept on the platform; `issue:lock:{linearIssueId}` is the canonical key. New `TestRunLoop_HeartbeatBodyIncludesIssueID` regression captures the bug.

### Fixes (v0.5.2 hotfix bucket)

- **Daemon resolves `projectName` to repository URL via allowlist** — When the platform's poll response carries a `projectName` slug (e.g. `"smoke-alpha"`) with no separate repository field — the canonical wire shape per the live Redis QueuedWork — the daemon's `pollItemToSessionDetail` / `pollItemToSessionSpec` now look up the matching `daemon.yaml` allowlist entry and substitute `p.Repository` (the GitHub URL) into `SessionDetail.repository`. The runner uses this URL for `git clone`. Before this fix the slug was forwarded unchanged, producing the v0.5.1 failure mode `runner.Run: git clone: exit status 128 (fatal: repository 'smoke-alpha' does not exist)`. Match logic mirrors `WorkerSpawner.findProjectLocked` — by `id`, `repository`, or URL-suffix. When no allowlist entry matches, the daemon falls back to whatever was on the wire and emits a Warn log so operators see the misconfiguration.

### Fixes (v0.5.1 hotfix bucket)

- **Spawn child stdout/stderr default to slog** — `daemon.New` now installs default `StdoutPrefixWriter` / `StderrPrefixWriter` on the spawner that emit one slog record per child line: stdout → INFO, stderr → WARN, both tagged with `sessionID` and `stream` attributes and prefixed `[child stdout|stderr sessionID=<id>]` in the message. v0.5.0 dropped child output to `io.Discard` by default, leaving operators flying blind between `runner.Run()` start and a `status=failed` post. Callers passing their own writers via `SpawnerOptions` retain priority.
- **`af agent run` provider probe failures are visible** — Every provider construction or registration failure now logs at WARN with `provider=<name>` and `err=<...>`. If every probe fails, an ERROR record fires (`no providers available`) so the misconfiguration surfaces instead of silently producing a session that fails resolution at runtime.
- **Default plist + systemd PATH includes `~/.local/bin`** — Both the macOS launchd plist (`installer/launchd`) and Linux systemd unit (`installer/systemd`) now prepend the invoking user's `~/.local/bin` to PATH so user-local installs of provider CLIs (e.g. the upstream `claude` curl|sh installer) are visible to the daemon. Resolves at install time from `os.UserHomeDir()` (or `SUDO_USER` for system-scope systemd units).

---

## v0.3.0 — 2026-04-30

### Features

- **Public `installer/` package — launchd + systemd in-process** — Port of the legacy TS daemon installers to Go. `installer/launchd/` and `installer/systemd/` generate plist/unit files that register `<host-binary> daemon run` (subcommand pattern, single-binary OSS UX). Public package importable by downstream binaries (`rensei`); replaces the previous shell-out to a Node `rensei-daemon` binary.
- **Public `daemon/` package — full HTTP server + lifecycle ops** — Port of the legacy TS daemon runtime (~1.6K LOC across registration, heartbeat, worker-spawner, auto-update, config, setup-wizard, types). 14 HTTP endpoints (status, stats, pause, resume, stop, drain, update, capacity, pool/stats, pool/evict, sessions, heartbeat, doctor, healthz). Includes drain semantics, JWT-derived tenancy, and TTY-aware setup wizard. Importable by downstream binaries.
- **`af daemon run` subcommand** — Long-running daemon entry point on port 7734; replaces the deprecated `@renseiai/daemon` Node package as the canonical service binary. Inherited by `rensei daemon run` via `afcli.RegisterCommands`.
- **`af daemon install / uninstall / doctor` rewired in-process** — Calls into the new Go installer rather than `exec.Command("rensei-daemon", …)`. No Node.js dependency on the install path.

### Chores

- **Acceptance discipline: binary-distribution gate** — Hard Rule 7 added to `migration-coordinator.yaml`: any "wire / install / register a binary" issue requires fresh-machine smoke verification at Acceptance, not just CI green.

---

## v0.2.2 — 2026-04-30

### Features

- **`af daemon install / uninstall / doctor` wiring** — OSS mirror of the daemon shell-out work: `exec.Command` calls into the underlying `rensei-daemon` (or equivalent) binary, forwarding stdin/stdout/stderr and passthrough flags.
- **`af logs analyze`** — `af-analyze-logs` ported to Go; full pattern catalog parity with the legacy TS implementation.
- **`af linear`** — `af-linear` CLI ported to Go; covers issue CRUD, comments, sub-issues, relations, and deployment checks.
- **`af orchestrator`** — `af-orchestrator` ported to Go.
- **`af admin {cleanup, queue, merge-queue}`** — Admin commands ported to Go from the legacy TS CLI.
- **`af code` and `af arch`** — Shell-out bridges that compose with the existing `pnpm af-code` / `pnpm af-arch` toolchains, completing Phase D parity.

### Chores

- **README authored** — Full README with command surface map.
- **RELEASING.md and CHANGELOG.md established** — Tag-driven GoReleaser release flow documented; this changelog established.

---

## v0.2.1 — 2026-04-29

### Chores

- **CI: drop Windows target** — Remove Windows from goreleaser cross-compile matrix; the binary only targets darwin and linux.

---

## v0.2.0 — 2026-04 (cycle 2)

### Features

- **`af governor start` in-process** — Governor scan/dispatch loop runs inside the binary; no longer shells out to an external `agentfactory` binary. Includes PID file, daemonize, and signal-handler primitives.
- **Linear GraphQL client** — Internal Linear client for governor scan loop, porting the TypeScript reference implementation to Go.
- **Redis queue client** — Internal Redis client wrapper for governor dispatch.
- **`af daemon` command tree** — 12 subcommands covering daemon install/uninstall/start/stop/status/doctor and pool management.
- **`af project` commands** — `af project allow`, `project credentials`, `project list`, `project remove`.
- **`afclient` types for Machine/Daemon/Pool/Workarea/Sandbox/Kit** — Expanded API type surface for downstream consumers.
- **Dashboard SandboxProvider column + filter** — Dashboard now shows and filters by sandbox provider.
- **`RegisterRequest.CapabilitiesTyped`** — Typed capabilities field added to the worker registration protocol.
- **`af admin` commands** — `af admin cleanup`, `admin queue`, `admin merge-queue` ported to Go from TypeScript CLI.
- **`af logs analyze`** — `af-analyze-logs` ported to Go.
- **`af linear` commands** — Full `af-linear` CLI ported to Go.
- **`af code` and `af arch`** — `af-code` and `af-arch` shell-out bridges ported to Go (Phase D parity).
- **`af orchestrator`** — `af-orchestrator` command ported to Go.
- **tui-components v0.2.0 Theme migration** — Migrated to the updated `Theme` struct.

### Fixes

- **gocritic / staticcheck lint cleanup** — Resolve `ifElseChain → switch`, `deprecatedComment`, `S1011` across new packages.

---

## v0.1.3 — 2026-02

_Earlier cycle-1 releases. See git log for full history._

### Features

- Initial `af dashboard` TUI with fleet status view
- `af status` inline output
- `af agent list / status / stop / chat / reconnect`
- `af fleet` subcommands
- `af queue` subcommands
- Worker protocol: register, poll, heartbeat

---

## v0.1.0 — 2026-01

### Features

- **Initial release** — `af` binary scaffolded with Cobra CLI framework, Bubble Tea TUI, and `afclient` API client. Covers `dashboard`, `status`, and `agent` commands against the AgentFactory coordinator API.
- **Public library surface** — `afclient`, `afcli`, and `worker` packages are importable by downstream consumers.
- **Cross-platform builds** — darwin/amd64, darwin/arm64, linux/amd64, linux/arm64 via goreleaser.
