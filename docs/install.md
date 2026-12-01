# Install and operate Assay

Assay runs with Docker Compose on one machine, or with the Helm chart on Kubernetes. The Compose file has three services: `db` (PostgreSQL 17 with pgvector), `assay` (the web role: the UI, REST and MCP) and `worker` (the worker role: syncs and model jobs). The `demo` profile adds `fixtures`, the server of the synthetic Acme sources.

## Install

You need Docker Desktop with Compose v2. Run:

```sh
curl -fsSL https://github.com/alternayte/assay/releases/latest/download/install.sh | sh
```

The script does these steps:

1. It checks Docker, Compose v2 and the Docker daemon. If one is missing, it stops and names Docker Desktop.
2. It downloads `compose.yaml` and `env.example` from the release. It keeps a copy of itself as `install.sh` in the install directory.
3. On the first run only, it creates `.env` with a new secret key, a database password and a setup token.
4. It writes the release version to `.env`, pulls the image and starts the services. Assay binds to `127.0.0.1` only.
5. It waits until `/readyz` answers, then prints the URL and the setup token. This check does not use the proxy.

Open `/setup` and create the first admin with the setup token. Then add connections in Settings, Connections.

### Flags

| Flag | Use |
|---|---|
| `--dir DIR` | The install directory. Default: `~/.assay`. |
| `--port PORT` | The port on `127.0.0.1`. Default: `8080`. |
| `--version VER` | A release tag, such as `v1.0.0`. Default: the newest release. Each run writes the version to `.env`. |
| `--demo` | Also start the Acme fixture server. After setup, Assay creates the Acme connections. |
| `--no-demo` | Remove the Acme demo data, turn the demo off and stop the fixture server. Your own data stays. |
| `--down` | Stop Assay. The data stays. |

To pass flags through the pipe, use `sh -s --`, for example `... | sh -s -- --port 9090`.

`ASSAY_IMAGE` selects another image, for example a local build. `ASSAY_INSTALL_SRC` reads `compose.yaml` and `env.example` from a directory or URL instead of the release.

### The demo

With `--demo`, setup creates five connections to the fixture server:

- `acme-engineering`: the Confluence space ENG, shared with Everyone.
- `acme-restricted`: the Confluence space RST, visible to the first admin only. Its pages hold the canary word `CANARY-7Q4Z`. No other user sees it.
- `acme-jira`: the Jira projects PAY and REM, shared with Everyone.
- `acme-github`: five GitHub repositories with code, shared with Everyone. Three of them have no catalog data.
- `acme-azdo`: one Azure DevOps Server repository, shared with Everyone.

The fixture server also has a fake model API. To try answers and page summaries with no real model, add a model endpoint in Settings, Models, with the URL `http://fixtures:8090/v1` and the key `fake-key`.

### Remove the demo

Remove the demo data before you add your own sources. Use one of these ways:

- In Settings, Connections, select **Remove the demo**.
- Run the install script with `--no-demo`: `sh ~/.assay/install.sh --no-demo`. The script removes the demo data, sets `ASSAY_DEMO=false` and stops the fixture server.
- In the install directory, run `docker compose exec assay assay demo remove`.

Each way purges the five Acme connections with their items, entities, claims, review cards and pages. Users, groups, settings, model endpoints and registry records that people added stay. If you added a model endpoint for the fixture server, delete it in Settings, Models.

## Update

Run the install command again, or `sh ~/.assay/install.sh`. The script keeps the data and `.env`, except the version. It pulls the image of the newest release, or of the release that `--version` names, and restarts the `assay` and `worker` services. An install from before the `worker` service gets it on this run. Assay applies the database migrations at start.

The script starts one worker. To run more workers after it, run `docker compose up -d --scale worker=3` in the install directory. Run the command again after each update.

## Stop

```sh
sh ~/.assay/install.sh --down --dir ~/.assay
```

Or run `docker compose down` in the install directory. The data stays in the Docker volume `db`.

## Back up and restore

Back up the database and `.env`. Without the secret key in `.env`, Assay cannot read the stored tokens.

```sh
cd ~/.assay
docker compose exec -T db pg_dump -U assay -Fc assay > assay.dump
cp .env env.backup
```

To restore into an empty install:

```sh
cd ~/.assay
docker compose stop assay worker
docker compose exec -T db pg_restore -U assay -d assay --clean --if-exists < assay.dump
docker compose start assay worker
```

## Corporate proxy and certificates

Set `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` in `.env`, or export them before the first run of the script. The script also reads the lowercase names `http_proxy`, `https_proxy` and `no_proxy`. `db` and `fixtures` must stay in `NO_PROXY`. All outbound requests of Assay use these settings.

For a proxy that inspects TLS, put the CA certificates in `ASSAY_EXTRA_CA_PEM` (PEM text) or in a file that `ASSAY_EXTRA_CA_FILE` names.

## Checks and logs

- `/healthz` tells that the process runs. `/readyz` tells that the database answers and the migrations are current. `/metrics` has Prometheus metrics.
- `docker compose exec assay assay doctor` checks the database version and extensions, the secret key, the proxy, the CA certificates, and the reachability and TLS of each connection and model endpoint. Settings, Diagnostics runs the same checks.
- Logs are JSON. They never hold `Authorization` headers, tokens or secrets.
- Set `OTEL_EXPORTER_OTLP_ENDPOINT` to export traces with OpenTelemetry.

## Rebuild the search index

`docker compose exec assay assay reindex` splits the current version of each item again. It rebuilds the passages, the chunks and the full-text index. Then it builds the embedding vectors of the new chunks when an embed model is set. Use it after an update that changes how Assay splits content, or when search results do not match the sources. The sources are not read again.

## Roles and replicas

`ASSAY_ROLE` selects the parts of the process: `web` serves the UI, REST and MCP; `worker` runs the sync and model jobs; `all` runs both. Several replicas of each role are safe. Compose runs `assay` with the role `web` and `worker` with the role `worker`.

A sync or reconcile run splits into parts, one per scope unit: a Confluence space, a Jira project, a repository or the Backstage catalog. Each part is a job, and any worker runs it. Each part keeps its own cursor, so a slow space does not hold back a fast one. A part that fails makes the run fail, and the other parts keep their progress. The run history shows each part and the worker that ran it.

The connection setting **Parts at the same time** (`parallelParts`, 1 to 32, 4 by default) sets how many parts of one connection run at once, across all workers. The connections share the `sync` workers: when a connection already runs a part, its next part waits while another connection waits with fewer running parts. The rate setting of a connection holds across all workers too: each request takes the next free slot in the database. When the source answers with `Retry-After`, every worker waits for that time.

Jobs run on seven queues. Each queue has its own workers in each worker process, so that the bulk of one queue never holds the others back.

| Queue | Jobs | Workers |
|---|---|---|
| `sync` | The parts of sync and reconcile runs. Each connection runs one sync at a time. More worker processes run more parts at once. | `ASSAY_SYNC_WORKERS`, 4 by default |
| `sync_control` | The sync schedule, the split of each run into parts, and the webhook reads. A part can run for hours, so these jobs never wait behind the parts. | Always 4. |
| `embed` | Embedding of new chunks. A plan job splits the pending chunks into ranges of 64, and each range job embeds one range. More worker processes embed more ranges at once. | `ASSAY_EMBED_WORKERS`, 4 by default |
| `extract` | Extraction. Extraction for an answer or a page runs before the jobs of an admin extraction. | `ASSAY_EXTRACT_WORKERS`, 4 by default |
| `design` | Design page builds and section regeneration. | `ASSAY_DESIGN_WORKERS`, 2 by default |
| `resolve` | Resolution of mentions, merges and conflicts. | Always 1. Two runs would make the same card twice. |
| `default` | Term drafts, the chunk hash fill, retention and the directory sync. | `ASSAY_JOB_WORKERS`, 10 by default |

Each value is a number from 1 to 100. To change one, add the line to `.env` and run the install script again. The speed of one part comes from the rate settings of its connection, not from the worker count. More extract workers make an admin extraction faster only up to the rate limit of the model provider.

## Sign-in with SSO

Users can sign in with the company identity provider through OpenID Connect. Entra ID is the first identity provider, and any OpenID Connect issuer works.

1. Register an app at the identity provider. Set the redirect URI to `<ASSAY_BASE_URL>/api/auth/oauth/sso/callback`.
2. For Entra ID, turn on the groups claim with group IDs. For the directory sync, give the app the application permissions User.Read.All and GroupMember.Read.All.
3. In Settings, Sign-in, set the issuer URL, the client ID and the client secret. For Entra ID, the issuer is `https://login.microsoftonline.com/<tenant ID>/v2.0`.
4. Optionally, set an access group. Only its members can sign in.
5. In Settings, Groups, map IdP groups to Assay groups. The identity provider then sets the members.
6. Set the directory to Entra ID. A job reads the directory every 15 minutes by default. It deactivates leavers and sets the members of mapped groups.
7. Sign in with SSO as a user, and give that user the admin role. Then you can turn off password sign-in.

Each field has an environment variable: `ASSAY_OIDC_ISSUER`, `ASSAY_OIDC_CLIENT_ID`, `ASSAY_OIDC_CLIENT_SECRET`, `ASSAY_OIDC_BUTTON_LABEL`, `ASSAY_OIDC_ACCESS_GROUP`, `ASSAY_PASSWORD_SIGNIN`, `ASSAY_DIRECTORY_PROVIDER` and `ASSAY_DIRECTORY_INTERVAL`. A set variable wins, and Settings shows the field as locked. `ASSAY_DIRECTORY_GRAPH_URL` replaces the Microsoft Graph URL for a national cloud.

## Rotate the secret key

A running container keeps the environment that it started with. A change to `.env` takes effect only in a new container. These steps run the rekey in a new container and then start Assay again with the new key:

```sh
cd ~/.assay
printf 'ASSAY_SECRET_KEY_NEW=%s\n' "$(openssl rand -base64 32)" >> .env
docker compose stop assay worker
docker compose run --rm assay secrets rekey
new=$(sed -n 's/^ASSAY_SECRET_KEY_NEW=//p' .env)
sed -i.bak -e "s|^ASSAY_SECRET_KEY=.*|ASSAY_SECRET_KEY=$new|" -e '/^ASSAY_SECRET_KEY_NEW=/d' .env
rm .env.bak
docker compose up -d --force-recreate assay worker
```

1. The first two lines add a new key to `.env` as `ASSAY_SECRET_KEY_NEW`: 32 random bytes in base64.
2. `docker compose stop assay worker` stops Assay, so that no request or job uses the old key during the rekey.
3. `docker compose run --rm assay secrets rekey` encrypts all secrets again with the new key. If it fails, no secret changes.
4. The `sed` line sets `ASSAY_SECRET_KEY` to the new key and removes `ASSAY_SECRET_KEY_NEW`.
5. `docker compose up -d --force-recreate assay worker` starts Assay in new containers with the new key.

Keep a backup of the new `.env`.

A new key also gives a new OAuth signing key. Every MCP client that connected with OAuth must connect again.

## Kubernetes with Helm

The chart in `deploy/helm/assay` installs the same image on Kubernetes. It has a web Deployment with a Service and an optional Ingress, and a worker Deployment. The chart has no database. Assay needs PostgreSQL with the extensions pgvector, pg_trgm and unaccent.

Assay creates the extensions that are missing. On managed PostgreSQL, such as Azure Database for PostgreSQL, only an admin can create vector. There, an admin runs `CREATE EXTENSION vector; CREATE EXTENSION pg_trgm; CREATE EXTENSION unaccent;` in the Assay database before the first start, and Assay uses them. On Azure, first add `VECTOR`, `PG_TRGM` and `UNACCENT` to the server parameter `azure.extensions`.

```sh
helm install assay deploy/helm/assay \
  --set database.url='postgres://assay:PASSWORD@db.example.com:5432/assay' \
  --set baseURL=https://assay.example.com
```

- `database.existingSecret` names a Secret with the key `ASSAY_DATABASE_URL`, in place of `database.url`.
- With no `keys.existingSecret`, the chart generates the secret key and the setup token on install and keeps them on upgrade and uninstall. Read the setup token with `kubectl get secret assay-assay-keys -o jsonpath='{.data.ASSAY_SETUP_TOKEN}' | base64 -d`. Back up the secret key.
- `env`, `web.env` and `worker.env` set other variables, such as `ASSAY_SYNC_WORKERS` or `HTTPS_PROXY`.
- `worker.replicas` sets the number of workers. With `worker.autoscaling.enabled`, a KEDA ScaledObject scales the workers on the jobs that wait on the `sync`, `embed` and `extract` queues. KEDA must be installed in the cluster.

The chart of a release has the version of the release, and its image is the image of that release.
