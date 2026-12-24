# Outage hold for healthy harnesses

A healthy local harness is never reaped on silence. Reaping on a timer applies
only when the host has positive evidence the session should end, not merely
because the control plane could not be reached.

## Contract reference

This document is the OSS-canonical text proposed for the architecture ADR
`ADR-2026-10-21-outage-hold.md` (status: proposed, boundary: shared,
synchronized-mirror; the platform keeps a Mirrored stub pointing at the OSS
file as its canonical pointer). The ADR has not been published yet — a
donmai session cannot publish to the architecture corpus — so reviewers check
the contract here: field names, sentinel wrapping rules, and the platform
mirror placeholder below are the exact terms the ADR will carry verbatim.

## Unreachable versus released

The daemon distinguishes two facts that used to share one outcome:

- **Control plane unreachable or unhealthy**: timeouts, 5xx, connection
  refused, relay draining, or any refusal the carrier never examined. These
  carry no fact about the lineage behind them.
- **Control plane says the lineage is released or ended**: a decisive,
  authenticated answer for this lineage (`ErrSessionShimLineageReleased`
  returned wrapped with `%w` from `OnAdoption`/`OnAdoptionV2`), the composing
  layer releasing it through `LineageLive` or `ReadoptionHeldPastWindow`, the
  discovery record going away or a terminal tombstone appearing, an explicit
  stop or shutdown, a session duration quota expiring, or a credential the
  hold must never extend expiring on its own schedule
  (`ErrSessionShimCredentialExpired`, likewise wrapped).

Only the second list, a requested stop, or a quota ends the harness. The
first list keeps it running.

## During an outage

While the hold is armed (`SessionShimConfig.ReadoptionHeldPastWindow` plus
`SessionShimConfig.LineageLive`) and the lineage stays observable and held:

- keepalive continues, extending the shim's orphan clock for one further
  deadline per honoured exchange, gated on the same held-past-window
  conjunction — the moment the composing layer lets go the extensions stop;
- re-adoption retries past the bounded window or attempt budget that would
  otherwise quarantine: a lineage-live window continues in place with the
  keepalive still armed and the backoff still capped, and a spent
  fixed-attempt budget holds with the keepalive running and capped backoff;
- re-adoptions of one session stay at least one `Backoff` apart, counted from
  the end of the previous one, whether it succeeded, was refused, failed, or
  timed out, and across the end of a window or attempt budget;
- harness output stays buffered on the host in the shim ring and the
  controller backlog, both bounded by payload bytes; overflow evicts oldest
  first and declares an explicit gap, and crossing the stall deadline
  publishes the carrier as degraded while holding rather than dropping;
- the session stays adopted and locally observable through the local session
  list (`AdoptedSessionShims`, `AdoptedSessionShimBindings`) and host watch,
  and remains locally attachable.

No authority is loosened while held: an unreachable control plane never grants
anything new, and credentials still expire on their own schedule.

## On return

When the carrier returns, the next re-adoption replays from the durable
resume cursor, so no buffered output is lost. The platform reconciles state
from the complete adoption projection the daemon publishes.

## Transition table

Every state times every event to the next state; the code that closes each
row is named. Lineage-live continuation and the fixed-attempt hold share one
authority (`ReadoptionHeldPastWindow` with `LineageLive`) and one set of
decisive exits.

| State | Event | Next state | Code |
|---|---|---|---|
| adopted, carrier bound | carrier fault, shim observable and held past bound | holding (continued window / fixed hold), keepalive running, retrying | `readoptSessionShimAfterCarrierLoss`, `holdFixedAttemptsPastBudget` |
| holding | carrier returns, re-adoption commits | adopted, carrier bound | `readoptSessionShimOnce` |
| holding | shim unobservable (record gone or tombstone) | withdrawn, quarantined under dead-shim reason | `readoptSessionShimAttempt`, `sessionShimIncarnationStillLive` |
| holding | composing layer stops holding (`LineageLive`/`ReadoptionHeldPastWindow` false) | withdrawn under the ordinary bound outcome (window exhaustion with hook, or spent budget), keepalive stops at once | `readoptSessionShimAttempt`, `startSessionShimOrphanKeepaliveWhile`, `sessionShimWindowExhausted` |
| holding | decisive released answer | withdrawn, quarantined at once | `isSessionShimDecisiveRelease` |
| holding | explicit stop or daemon shutdown | released by the stop path / `readoptionShutdown`, keepalive stopped | `StopAdoptedSessionShim`, `readoptionShutdown` |
| holding | credential expiry | withdrawn, quarantined at once | `isSessionShimDecisiveRelease` |
| holding | duration quota reached (signalled via release or stop) | withdrawn, harness reaps on ordinary deadline | composing layer release or stop path |
| holding | outage persists | holding | `readoptSessionShimWithinLivenessWindow` window continuation, `holdFixedAttemptsPastBudget` |

## Who owns recovery

A live adopted session always has exactly one recovery owner. A bind that
commits replaces the controller, and any retry still pending for the replaced
one is cancelled.

| Owner | Event | Next owner |
|---|---|---|
| controller's consumer | connection ends, no rebind running | automatic re-adoption |
| automatic re-adoption, waiting | explicit rebind asked | the rebind |
| automatic re-adoption, attempting or withdrawing | explicit rebind asked | unchanged; the rebind is refused as in progress |
| automatic re-adoption | replacement installed | the replacement's consumer |
| automatic re-adoption | bound spent, session not held | none; the session is withdrawn and quarantined |
| explicit rebind | the old connection ends, or a retry comes due | unchanged; both wait for the rebind |
| explicit rebind | commits a replacement | the replacement's consumer; the old retry is cancelled |
| explicit rebind | fails, times out, or is cancelled | the release or retry that waited, at once; otherwise the old controller's consumer |
| replacement's consumer | the old connection ends late | unchanged |
| any | daemon shutdown | shutdown; waits end and nothing is withdrawn |

The code is in `session_shim_recovery_owner.go`.

## Taking sessions over at startup

A daemon that starts finds the sessions its predecessor released. It holds them
over their local socket before its first call to the control plane, adopts them,
and asks the embedder to activate their carriers. An error costs the session it
belongs to, and nothing else:

| What fails | What happens |
|---|---|
| a held shim does not answer | the others do not wait for it: the adoption pass leaves it out and publishes it as quarantined (`socket_unreachable`). After the setup the daemon keeps asking the shim and adopts the session as soon as it answers, unless its deadline passes first |
| the answer to a hold is lost, or a shim does not answer the first dials of the adoption pass | the shim is asked who holds the session; one that a newer daemon has is left to it |
| preparing or adopting one session | that session is quarantined, after one more try if its preparation failed; the others continue |
| activating one carrier | the session stays adopted; its carrier is asked for once more on its own, and after the setup it goes through the ordinary re-adoption for at most one orphan deadline |
| the terminal evidence of one ended session | its evidence stays on disk and is delivered later |
| an organization that this daemon does not serve | its sessions are quarantined |
| the registry, the readiness check, or the batch of a served organization | every session is let go and held again at once, and the setup is tried again |

The last kind is logged as an error each time, shown as `setupFailure` in the
session-shim diagnostics, and retried for most of one orphan deadline before it
is returned. A typed refusal (`SessionShimFoundingRefused`,
`SessionShimDurabilityRefused`) and an invalid configuration are returned at once.

### A setup that arrives after Start

An embedder that installs its session setup after `Start` announces it, because
the daemon cannot know the registry before:

```go
daemon.Options{
	SessionShimStandDown: true,
	SessionShimPendingSetup: &daemon.SessionShimPendingSetup{
		RegistryDir: dir,    // the one the setup will use
		Orphan:      policy, // the one the setup will use
		LineageLive: lineageLive,
		HoldLimit:   10 * time.Minute,
	},
}
```

`Start` then holds every released session before it registers. The hold ends in
one of three ways:

- `InstallSessionShimComposition` succeeds. A failed install changes nothing: it
  can be called again, also with another configuration. One call spends at most a
  third of the orphan deadline on retries of its own, and
  `SessionShimConfig.RetryInstallFailure` can refuse them.
- `AbandonSessionShimSetup` says that no setup will follow. Each session is then
  back on its ordinary orphan deadline. Call it on every path on which the daemon
  keeps running without an install, because a held session uses capacity. A
  process that is about to exit need not call it: a stop ends no hold, so the next
  daemon can still take the sessions.
- `HoldLimit` is reached. A session that is still held is ended, and the reason is
  kept beside the registry for a week. It is listed as `ended` in the diagnostics
  and delivered as `SessionShimTerminalEvidence.EndReason`, a sentence meant for
  the person whose session it was. The limit counts from the start of the daemon
  and, for a session without a controller since, from the loss of its last
  controller, so a chain of restarts does not extend it.

Stopping the daemon ends no hold early: a session keeps the time from its last
renewal, in which the next daemon can take it. A session that a newer daemon has
taken over is left to that daemon.

## Configuration

The hold is opt-in and inert by default: a nil `ReadoptionHeldPastWindow`
keeps the bounded behaviour exactly. Arming it requires both
`ReadoptionHeldPastWindow` and `LineageLive` on the session-shim config, in
either re-adoption mode. A fixed-attempt hold runs on the default backoff cap
and the derived keepalive interval (`BackoffCap`/`KeepaliveInterval` stay
refused in fixed mode). Declaring an external release threshold with the hold
(in either mode) requires `LineageLive`, so the extension continues only while
the daemon still holds the lineage.

`SessionShimReadoptionPolicy.AbandonedPreparationReserve` is the part of each
attempt's timeout kept for the optional `OnAdoptionPreparationAbandoned` hook.
Zero keeps a quarter of the effective attempt timeout, at most two seconds. A
configured value is used as given, and startup refuses one that is not below
the effective attempt timeout or that exceeds `CallbackTimeout`.

## Platform mirror (placeholder)

The platform extension — the composing control plane's wiring of
`ReadoptionHeldPastWindow` (no stop requested, no duration quota spent, no
external release while the answer stays true), the mapping of the platform's
released/ended answer onto `ErrSessionShimLineageReleased`, and downstream
reconciliation of the complete adoption projection — lives in the platform's
Mirrored stub pointing at the OSS-canonical ADR above. Until that stub is
published, this section is its verbatim source.
