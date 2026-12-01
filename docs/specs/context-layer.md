# Context layer for agents and scaled workers

## What it does
More worker replicas add real embed capacity, and model calls keep one rate per endpoint across all processes. Agents ask what changed since their last call, read an item or an entity as it was at a past time, and report a wrong claim over MCP. An admin creates service accounts for agents that act for a team and not for one person.

## Decisions
- A model endpoint gets the optional setting `rate_per_second` in Settings, Models — an empty value means no limit, which fits a self-hosted endpoint.
- Each model request reserves a slot with `UPDATE model_endpoint_rates SET next_at = greatest(next_at, now()) + interval RETURNING next_at` — the same reservation as `connection_rates`, so N processes send at most the set rate in total.
- A 429 or 503 with Retry-After moves `next_at` of the endpoint to that time, for every process — the 30-second cap in `internal/models/gateway.go` goes, because the provider sets the wait.
- No shared concurrency limit for model calls — sync-scale rejects a distributed semaphore, and the rate bounds the load.
- An embed plan job reads the pending chunk IDs of a space with keyset paging and inserts one `embed_range` job per range of 64 chunks — River hands each job to one process, so ranges need no row locks.
- An `embed_range` job is unique by space and first chunk ID while it is unfinished — a second plan run adds no duplicate work.
- The plan job runs on chunk insert and every minute, and it is unique while unfinished — new chunks get a range quickly, and plans never overlap.
- A space becomes active when the plan finds no pending chunk and no `embed_range` job of the space is unfinished — activation must wait for all ranges.
- The vector copy for a chunk text hash in the same space stays, inside the range job.
- `ASSAY_EMBED_SHARDS` goes. `ASSAY_EMBED_WORKERS` stays the per-process size of the `embed` queue — more replicas now mean more parallel ranges. Compose, the Helm values and docs/install.md drop the shard variable.
- The KEDA query counts available `embed_range` jobs with the other queues — queue depth now shows the real embed backlog.
- MCP tool `get_changes` (`read` scope) takes `since` (RFC 3339, at most 90 days back), and an optional `entity_key` or `connection_id` — 90 days is the limit of `/api/v1/updates`.
- `get_changes` returns changed items with their entity, new terms, new conflicts and decided cards, in time order, with `next` set to the time of the last change returned — the agent passes `next` as `since` and misses nothing.
- `get_changes` uses the queries of `internal/review/updates.go` with an item-level output, and keeps the 4,000-token limit with `truncated: true`.
- `get_changes` lists a change only one minute after its time — a row carries the start time of its transaction, so a late commit could fall behind a cursor already returned.
- `get_item` takes `as_of`. It returns the version whose `created_at` is the newest at or before `as_of`, split into passages at read time — only the current version has stored passages.
- `get_entity` takes `as_of`. It returns the claims with `created_at <= as_of` and `retracted_at` null or after `as_of` — claims already carry both times.
- A claim shows under `as_of` only when it has visible evidence now — a retracted claim has lost its evidence, and its source stays deleted as with a tombstone.
- Aliases, the page and freshness stay current under `as_of` — Assay keeps no history of them.
- A tombstoned item has no `as_of` read — tombstone deletes its versions on purpose, and the same error as for a hidden item applies.
- MCP tool `report_problem` (`propose` scope) takes `claim_id`, `problem` (wrong_value, outdated, not_here), `reason`, `value` and `source` — it calls the existing `review.Report`, so the card and its review are the same as from the UI.
- `report_problem` records `via: "mcp"` and the OAuth client in the audit entry — reviewers see that an agent reported it.
- A service account is an auth-all user with the member role and a row in `service_accounts (user_id, owner_id, created_at)` — auth-all already has users, keys and session hooks, so no upstream change is needed.
- An admin creates it in Settings, Users, with a name and an active owner — accountability stays with a person, as in Rovo agent accounts and Entra Agent ID.
- Its email is generated in the reserved `service.invalid` domain, and it has no password — no mail reaches it and no one can reset its password.
- A `BeforeSessionCreate` hook refuses a session for a service account. Invites, reset links, role changes and SSO directory sync refuse or skip it — it cannot sign in by any path.
- A service account is not in Everyone. `VisibleSet` applies the built-in group only to users without a `service_accounts` row — an agent gets explicit grants, not the grants of all staff.
- An admin adds a service account to groups, and creates and revokes its access tokens with the `read` and `propose` scopes. The service account owns its tokens, so they keep working when the owner is deactivated. Settings, Users then shows that the owner is inactive.
- The audit log and the stored proposer of a card are the service account, not the owner.
- A service account cannot use OAuth on `/mcp`, because OAuth needs a sign-in. It uses access tokens only.
- docs/mcp.md lists `get_changes`, `report_problem`, `as_of` and service account tokens.

## Out
- Agent-written notes — a model's own text would become evidence for claims, and that is circular sourcing.
- `as_of` on search — chunks of old versions are not kept.
- Splitting one sync part across processes — one part already runs at the connection's concurrency under the shared rate.
- MCP resource subscriptions or push — `get_changes` with `next` covers polling agents.
- A token-per-minute limit for model endpoints.

## How I know it works
- With `rate_per_second` 2 on the fake endpoint and 3 worker containers, the fake endpoint log shows at most 2 requests per second.
- The fake endpoint returns 429 with Retry-After 60 once. No process calls that endpoint for 60 seconds.
- With 10,000 pending chunks and 3 workers with `ASSAY_EMBED_WORKERS=4`, `SELECT count(*) FROM river_job WHERE kind = 'embed_range' AND state = 'running'` returns 12, and no chunk gets two vector rows.
- The space becomes active only after the last range job ends.
- `get_changes` with `since` one hour ago lists an Acme page edited 10 minutes ago. A second call with `since` set to `next` returns no change.
- `get_item` with `as_of` before an edit returns the old text of the Acme page. `get_entity` with `as_of` before a claim existed does not list that claim.
- `report_problem` on a claim creates a correction card that shows in Review with the source MCP.
- A service account in the group Payments reads Payments items over MCP and gets the hidden-item error for other items. After its owner is deactivated, its token still works.
- `just ci` passes.
