# Restricted items

## What it does
Assay does not store an item that the source restricts below the scope of the connection. The Confluence connector skips a page with a read restriction on the page or on one of its ancestors. The Jira connector skips an issue with a security level. A skipped item shows in the run history with the reason `restricted`. A stored item that becomes restricted becomes a tombstone on the next sync or reconcile that sees it.

## Decisions
- Any read restriction skips the page, whatever users or groups it names — Assay cannot check the readers without identity mapping, so the rule is strict.
- Confluence reads the read restrictions of the page and of each ancestor, on Data Center and on Cloud — the restrictions API does not return inherited restrictions (Atlassian KB, 2026-08-28).
- The restrictions of an ancestor are read once per part and cached for that part — siblings share ancestors, so this keeps the extra requests low.
- An ancestor whose restrictions answer 404 or 403 adds no restriction — it is in the trash or hidden from the token, and Confluence applies an ancestor restriction to each descendant, so a restriction that excluded the token would hide the page too (issue #32).
- Space permissions stay with the connection-level model — the visibility confirmation already says that the groups can read the scope.
- Jira asks for the `security` field in Fetch and skips the issue when it is set — the field is on Data Center and on Cloud, and needs no admin permission.
- `Fetch` returns `SkipError{Reason: "restricted"}` — `fetchOne` then tombstones a stored version, as for every skip.
- Reconcile does not list restricted items — Confluence leaves out pages whose restrictions (own or ancestor) are set, and Jira adds `level is EMPTY` to its JQL. A restriction added without an edit then becomes a tombstone at the next reconcile.
- Delta and webhook reads still fetch an issue that gained a security level — Fetch sees the field and the stored version goes at once.
- No setting turns this off — a connection that must show restricted content needs per-item permissions, which is a later feature.

## Out
- Per-item permission lists, identity mapping and group sync. A new issue holds them.
- GitHub, GitLab, Bitbucket and Azure DevOps repository access. The token scope of the connection controls it.
- Jira project permission schemes. The connection scope and token control them.

## How I know it works
- The leak suite plants a canary in a Confluence page with a read restriction, in a child page of a restricted page, and in a Jira issue with a security level. No REST route, MCP tool or screen returns the canary to any user.
- A sync of the fixture connection lists those items under Skipped with the reason `restricted` in the run history.
- A page whose parent is in the trash, or hidden from the token, syncs, and the sync does not fail.
- A restriction added to a stored page without an edit removes the page after "Reconcile now".
- README, docs/security.md and docs/connectors.md describe the per-connection model, the `restricted` skip and the token advice.
