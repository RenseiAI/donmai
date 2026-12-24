# `runtime/heartbeat/`

Per-session heartbeat to the platform `POST /api/sessions/<id>/lock-refresh` endpoint.

## What it does

```go
p, _ := heartbeat.New(heartbeat.Config{
    SessionID:  "sess-123",
    WorkerID:   "worker-1",
    IssueID:    "issue-uuid",
    BaseURL:    "https://platform.example.com",
    AuthToken:  bearerToken,
    HTTPClient: c,
})
_ = p.Start(ctx)
defer func() { _ = p.Stop() }()

// Runner watches this channel:
select {
case <-p.LostOwnership():
    // 3 consecutive ticks failed — abort the session
case <-doneCh:
    // session completed normally
}
```

## Failure-mode protocol (per F.1.1 §5)

- `Interval = 30s` (default), aligned with the worker-level heartbeat.
- Each tick performs **up to 3 inner HTTP attempts** with `1s/2s/4s` exponential backoff (mirrors `apiRequestWithError` in the legacy TS).
- After all inner attempts fail, the strike counter increments by 1.
- After **3 consecutive strikes** (default `StrikesUntilLost`), `LostOwnership()` channel closes; the loop exits.
- A success at any point resets the strike counter to 0.
- The first tick fires synchronously inside `Start()` so the platform mirror updates without the 30s lag.

## Endpoint shape (per F.1.1 §4 + legacy TS)

`POST /api/sessions/<id>/lock-refresh`

Body: `{"workerId":"...","issueId":"..."}` (matches `worker-runner.ts:749`).

Response: `{"refreshed": true}` (or 204 with no body).

A `refreshed: false` response is treated as a strike-eligible failure — it means the platform did not extend the lock and the session has likely been handed off.

## Messages for the session

The answer may offer one message: `"inject": {"deliveryId": "...", "text": "...", "kind": "user", "sender": {...}}`. The server offers the same one until the session settles it. `OnInject` hands it to the runner; returning true acknowledges it at once. Otherwise the runner settles it later:

- `AckInject(id)` when the message is delivered. It goes out as `ackedInject`, one per request, in order.
- `DeadLetterInject(id, reason)` when it will not be delivered. It goes out in `deadLetteredInjects`.

`Sync(ctx)` sends what is pending now and takes the next offer. Reports that are still pending go out in `Stop`.

The server may have settled a delivery another way before, for example because it expired. It should accept such a report and ignore it. If it answers with HTTP 409 instead, the reports are sent one by one, and a refused one is dropped. It is not a strike.

A consumer that can hold several messages sets `MaxInjects`, sent as `maxInjects`. A server that supports this then answers with `injects`, also when it is empty or has one entry:

- `injects` lists every message that is not settled, in the order to deliver them. `inject` is ignored.
- Its presence is the sign that a held message blocks no other one (`InjectsListed()`). Do not judge this by the number of messages.
- Acknowledgements go out together, as `ackedInjects`.
- `InjectStarted(id)` says that the turn with a message has begun. It goes out as `startedInjects` with every request until a report settles the message, and keeps the message from expiring. The server marks such a message with `started` when it offers it again.
- `expiredInjects` names deliveries the server has given up. `OnInjectsExpired` gets them; the consumer drops them and reports nothing. A message that is only missing from `injects` is still wanted.

`sender` is optional: `kind` (`operator`, `agent`, `platform`, `user_token`, `unknown`), `id`, and `name`, which is for display only. A missing or unknown kind never counts as the operator.

## Distinction from worker heartbeat

This package is the **per-session** heartbeat. The **worker-level** heartbeat is in `daemon/heartbeat.go` and uses `POST /api/workers/<id>/heartbeat`. They have separate cadences, separate failure modes, and serve different lifecycles.

## Tests

`pulser_test.go` (httptest-driven) covers: synchronous first tick, 3-strike trip, strike reset on success, `refreshed: false` counts as failure, idempotent `Stop`, ctx-cancel ends loop, `Start` rejects double-call, request body shape + auth header, validation of required fields.
