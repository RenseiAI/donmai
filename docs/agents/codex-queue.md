# Interactive Codex queue experiment

**Do not build unattended delivery on the queue alone.** On `codex-cli 0.179.0`,
a stale target ran work outside the visible conversation. An acknowledgement
also gave no guarantee of progress after Esc. Delivery would need to track
the visible thread, respect pauses and reconcile uncertain submissions.

| Experiment | Expected | Observed | Result |
| --- | --- | --- | --- |
| Idle | Prompt start, visible message, intact draft and matching ID | Within one second the UI showed the message beside the unsent draft and `userMessage.clientId` matched. The draft survived completion. | Pass |
| Busy | Wait for `sleep 60` without interrupting it | The command completed (59,883 ms) and the queued turn was running at the next one-second sample. | Pass |
| Permission | No approval forwarded, question stays open, message waits | No server request on the fresh client in six seconds. The echo question stayed visible and the ID stayed queued. | Pass |
| Esc | Check for automatic delivery and explicit restart | Neither message started unaided (about 10 seconds before restart for the first, five for the second). One `thread/queue/start` drained both in order. | Fail for automatic delivery |
| `/new` | Old target accepts but leaves message pending | `thread/started` reported a different `thread.id`. The old target accepted **and completed** the turn while the new UI showed none of its text. | Fail |
| Lost reply | Recover the ID in `thread/queue/list` or `thread/read` | Some immediate disconnects left neither trace over five seconds. One reached history as `userMessage.clientId` and appeared in the rollout's `event_msg` / `item_completed` record. | Fail for reliable recovery |

## Repeat locally

From an already trusted checkout with a logged-in CLI, run
`go run scripts/codex-queue.go --live` on Unix. This consumes model turns.
The script requires explicit opt-in and exits if `CI` is set. It opens a
private app-server and a 120×40 `ptyhost` terminal (`TERM=xterm-256color`).
It prints screen keywords, pending IDs and turn items for the original thread.

Start fresh per row. Enter one command per line, use `status` to sample again
and finish with `exit`. Stop at unexpected prompts. No approval is needed.

1. Enter `draft`, then `idle`. Look for both `violetdraft` and `idlestone`.
2. Enter `sleep`, then `busy` during the command. Sample through completion.
3. Enter `permission`, wait for the amber echo question, then enter `pending`.
4. Enter `sleep`, then `before` while working. Enter `esc`, wait for interruption, then `after`. Sample for five seconds before `start`.
5. Complete `idle`, enter `new`, wait for a different thread, then enter `old`.
6. Enter `lost` to close immediately after writing. Repeat in fresh sessions, including after an `idle` turn. Missing evidence cannot distinguish a dropped write from delayed processing.
