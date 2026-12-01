# AGENTS.md

## What this is
Assay is a self-hosted company intelligence platform that connects knowledge from business and technical systems and links each fact to its source passage.
People use the web app, and AI agents use MCP and REST with the permissions of their user.

## Run
- `just setup` installs the pinned tools into bin/ and the web packages.
- `just dev` builds the web app and runs `go run ./cmd/assay serve`. It needs ASSAY_DATABASE_URL and ASSAY_SECRET_KEY.
- `go run ./cmd/assay help` lists the operator commands.
- `sh scripts/install.sh` installs the Compose stack. ASSAY_IMAGE selects a local image.
- `deploy/helm/assay` is the Helm chart. `just helm` lints it and `just helm-smoke` installs it into kind.

## Test
- `just test` runs the unit and integration tests against PostgreSQL in testcontainers. Docker must run. ASSAY_TEST_POSTGRES_IMAGE selects another image, such as `pgvector/pgvector:pg16`, the oldest supported version.
- `just e2e`, `just smoke` and `just bench` run the browser, install and benchmark layers.
- `just contract` and `just bench` select tests from files with the build tag contract or bench.
- `just gen` regenerates sqlc code, the OpenAPI document and the TypeScript client after a query or route change.
- `just ci` is the gate. It writes reports to tmp/reports, or to the private build directory when it exists.

## Stack rules
- The install targets are Docker Compose and the Helm chart. A change to install or scaling updates both.
- One Go binary serves the API, the embedded SPA, MCP and the workers. ASSAY_ROLE selects which parts run.
- PostgreSQL with pgvector, pg_trgm and unaccent is the only datastore. Jobs run on River. No Redis, queue, search engine or blob store.
- Each feature owns its SQL in `internal/<feature>/queries.sql`. Add the file to `sqlc.yaml`. No shared repository layer.
- Migrations live in `internal/app/migrations`. auth-all applies its own units from the library at start.
- Users, sessions, roles and bearer tokens come from github.com/alternayte/auth-all. When it lacks a capability, open an upstream issue. Do not fork it or build a parallel system.
- Only the auth-all routes in the allowlist of `internal/app/http.go` are served.
- Routes use huma and return the error envelope of `internal/api`. Role checks use api.Require.
- The SPA calls the API only through the generated client in `web/src/api/client.ts`.
- Every scenario test name carries its scenario ID: TestSCN_AREA_NNN_words in Go, "SCN-AREA-NNN words" in Playwright.
- Integration tests get a fresh migrated database from testkit.DB or testkit.Start.
- Model calls use OpenAI-compatible HTTP and the OpenRouter Decisions API. No AI framework. Tests call only the fake endpoint.
- Connectors are read-only. The connector HTTP client sends only GET and HEAD. The only exceptions are the token POST to the Entra token URL in `internal/connectors/entra` and the installation token POST to the GitHub App token URL in `internal/connectors/github`.
- The repository is public. Code, fixtures, tests and commit messages use only the synthetic Acme corpus.
- Dependencies are pinned and use MIT-compatible licences only.
- All UI copy lives in `web/src/copy/en.json` and follows ASD-STE100.
- Every UI value comes from the tokens in `web/src/styles.css`. Follow its direction sentence.

## Domain words
- connection: one configured source system with a token, a scope and a visibility.
- pause: stops the sync and reconcile runs of a connection. Its content stays visible. Avoid: hide, disable.
- visible set: the connections a user owns or that are shared with one of the user's groups. Every content query filters by it.
- Everyone: the built-in group that holds all active users. It has no member rows.
- registry: the built-in connection where members write records for things and terms.
- item: one source object, such as a page, an issue or a file. Each content change is a new version.
- passage: one block of an item. Its identity is the hash of its normalized text.
- chunk: a run of passages inside one top-level section, used for search.
- entity: a thing with a provider-qualified key and aliases.
- unnamed entity: a proposed entity that resolve makes from a description that matches no entity, keyed by connection, type and description. Avoid: unnamed thing.
- term: an entity of type term. Synonyms and acronyms are its aliases.
- claim: a subject, a predicate and an object, backed by evidence rows.
- evidence: a link from a claim to a passage quote. It is current or stale.
- tombstone: the delete of an item that no longer exists in its source.
- restricted item: a source item that the source restricts below the scope of its connection, such as a Confluence page with a read restriction or a Jira issue with a security level. Assay skips it with the reason restricted. Avoid: private item, secured item.
- part: one scope unit of a sync run, with its own job and cursor. Avoid: shard, partition.
- decision: a typed model call that returns probabilities, not text.
- band: the confidence level of a decision, calibrated from reviewer outcomes.
- auto-apply: acting on High decisions without review, enabled per decision kind once precision is earned.
- card: one item in the review queue.
- occurrence: one place where the question of a card was found: an item, a passage hash, a claim index and a quote. Avoid: instance, hit.
- page: a knowledge page for one entity, cached per visibility key.
- contract: an api, operation, event or data model that Assay parses from a spec file or infers from code. Avoid: interface, spec.
- data model: an entity of type data_model, which is one schema, message, type or table with its fields. Avoid: schema entity, model.
- design page: the generated page of a repository, system or multi-repository service that says what the code does, how and why, with diagrams. Avoid: design doc.
- component: one section unit of a design page, found from the code structure. It is not an entity. Avoid: module, subsystem.
- digest: the internal summary of a component that later generation steps read in place of the code. Avoid: component summary.
- pinned section: a design page section with a human version, which regeneration never overwrites. Avoid: locked section, manual section.
- service account: a user of kind service that cannot sign in, has a named human owner, and reads only through the groups an admin adds it to. Avoid: bot, machine user, agent account.
