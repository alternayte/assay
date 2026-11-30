# Factoree context tools

## What it does
Factoree uses Assay as an MCP context source with no wrapper (issue #22). Factoree calls a discover tool with `{ goal, topics, repository }` and reads `{ "items": [...] }` from the JSON text of the answer. It then calls a fetch tool with `{ ref }` and freezes the text of the answer with its SHA-256. Assay adds two MCP tools with this exact contract: `factoree_discover` and `factoree_fetch`. Both read with the visible set of the token user.

## Decisions
- The tool names are `factoree_discover` and `factoree_fetch`, with the `read` scope. The issue names them, and a Factoree operator sets these names on the context source.
- A `ref` is `item:<item ID>`. Only source items are refs. Claims and decisions are never items, so a claim status never hides inside an item.
- `factoree_fetch` returns plain text, not JSON: `# <version title>`, a blank line, `Source: <url>` when the item has a URL, a blank line, then the stored Markdown body of the current version, and one newline at the end. The body is the normalized Markdown that sync stores for every source, with code fenced. The output is never cut. Factoree caps the total.
- The fetch output is the same bytes for the same version of an item. It holds no time, no base URL and no visible-set data.
- `sourceVersion` is the hex SHA-256 of the fetch output, and `sizeBytes` is its length in bytes. Factoree uses the SHA-256 of the content as the version when it fetches without a discover, so both paths give the same version.
- `factoree_discover` searches with `goal` and the `topics`, joined with spaces, through the chunk search of Ask. Source code joins the search only for a how question, as in `search_context`. It groups the chunks by item in rank order and returns each item once. At most 50 items, the size of the fused list.
- Items whose part equals `repository`, case-insensitively, come first, in rank order. For a repository connection the part is the repository path, such as `acme/payments-api`. The other items follow in rank order. An empty `repository` ranks nothing first.
- An item whose entity is a decision with the status superseded or rejected is dropped. The status rule is the one of `get_decisions`: the current status claim, else superseded when a visible decision supersedes it. Both tools use one helper.
- `title` is the version title. `reason` names the heading path of the best chunk and the repository link. It holds no passage text.
- `notice` is a field at the top level of the discover output, outside `items`.
- An empty goal and empty topics give the user error "Give a goal or topics." A bad ref gives "Give a ref such as item:1234." A hidden item and a missing item give "The object does not exist."
- The fetch text is an exception to REQ-AGT-004: source text is outside an `excerpt` field, because Factoree reads the tool text as the file. `docs/mcp.md` and REQ-AGT-004 name the exception.
- Each call writes an audit entry through the same path as the other tools.
- REQ-AGT-002 and the tool table in `.build/SDD.md` add both tools. SCN-AGT-001 changes to eleven tools. SCN-AGT-008 covers discover and fetch. `docs/mcp.md` adds both rows and a Factoree section.

## Out
- Refs for knowledge pages, design pages or entities.
- A `maxCandidates` input. Factoree reads its own limit from the list.
- Versions older than the current version.
- Changes to `search_context` or `get_item`.

## How I know it works
- An MCP client lists eleven tools.
- `factoree_discover` with a goal about payment retries and `repository: acme/payments-api` returns items, each with `ref`, `sourceVersion`, `title`, `reason` and `sizeBytes`. Items of `acme/payments-api` come first. No ref appears twice.
- `factoree_fetch` with each ref returns text whose SHA-256 is the `sourceVersion` and whose length is `sizeBytes`. A second fetch returns the same bytes.
- The fetch output of a long item is not cut.
- A ref of an item outside the visible set gives the same error as a missing item, and discover never returns it.
- A decision item with the status superseded is not in the discover output.
