# GitHub App authentication

## What it does
A GitHub connection authenticates with a personal access token or with a GitHub App installation. With an app, the connection has its own rate limit and reads as the app, not as a person. An admin installs the app on the organisation with read-only permissions: Contents, Metadata, Pull requests and Issues. The connection form asks for the client ID, the installation ID and the private key in place of the token.

## Decisions
- The JWT is RS256, `iat` 60 seconds in the past, `exp` at most 10 minutes ahead, `iss` the client ID — GitHub docs prefer the client ID (accessed 2026-12-01).
- The connector posts the JWT to `POST /app/installations/{id}/access_tokens` and caches the installation token until 5 minutes before it expires — the token lives 1 hour.
- A separate token client sends that POST, only to that exact URL — the same pattern as the Entra token client; the GET-only connector client does every read.
- AGENTS.md and docs/security.md name the GitHub installation token URL as the second POST exception — the user approved the rule change.
- The private key is encrypted with `ASSAY_SECRET_KEY` like the token, and no route returns it.
- `Repos` reads `GET /installation/repositories` and `User` shows the installation account — an installation token cannot call `/user` or `/user/repos`.
- Enterprise Server uses the same paths under the connection base URL `/api/v3`.
- A token refusal of the token endpoint pauses the connection with a message that names the app credentials — retry cannot fix a wrong key.

## Out
- Webhooks delivered by the app. The webhooks per repository or organisation keep working.
- The GitHub App manifest flow. The admin creates the app in GitHub.
- GitHub App authentication for any other connector.

## How I know it works
- A test token client sends one POST, only to the token URL of the fixture, and refuses every other URL and method (like SCN-CON-014).
- A GitHub connection with app credentials against the fixture lists the installation repositories and syncs their files.
- A token that expires in the fixture makes the connector get a new one without a failed request.
- The connection form switches between token and app, and the detail page shows the installation account.
