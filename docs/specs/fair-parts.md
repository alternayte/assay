# Fair part slots

## What it does
Connections share the `sync` worker slots. When a connection already runs a part, its next part waits while another connection has queued parts and fewer running parts. A running part is never stopped. The next free slot goes to the connection that waits.

## Decisions
- `startPart` checks fairness under the advisory lock of the connection that it already takes — it already counts the running parts there.
- A part waits only when its connection runs at least one part — so each connection with queued parts keeps one part running and nothing deadlocks.
- The other connection counts only when it is under its own `parallelParts` and its run is queued or running — a part that its own cap holds back, or a stale part row, must not hold back anyone.
- A held part snoozes for `partWait` — River orders by `scheduled_at`, so the waiting part of the other connection takes the free slot.
- No new setting — the rule has no value to tune.
- The short sync jobs run on the `sync_control` queue from PR #28 — they no longer wait behind parts.

## Out
- Time slices that stop a long part. Delta connectors save their cursor only at the end of a part.
- Priorities or weights per connection.

## How I know it works
- With one `sync` slot and two connections with several parts each, the parts alternate between the connections in the run history.
- With one connection, it still runs `parallelParts` parts at once.
