# Ask depth

## What it does
Ask gives a deep answer to a question about how something works: a walkthrough in headed steps, with a citation on each sentence. Other questions keep the short answer. The answer shows a control that asks the same question again in the other depth. A deep answer is still one model call, so it returns in seconds, not minutes.

## Decisions
- One model call with more context. No tool loop — Assay is not an agent orchestrator (SDD section 1), and Factoree runs its own loop over MCP.
- The request body of `POST /api/v1/ask` gets an optional `depth`: `short` or `deep`. Without it, a how question gets `deep` and other questions get `short` — the default must fix the shallow answers without a setting.
- The how rule widens `howWords` with "walk me through", "explain", "how is … built" and "what happens when". The same rule still adds source code to the search — one rule, one meaning.
- The answer event carries `depth`. The UI shows "Explain in depth" under a short answer and "Short answer" under a deep answer. The control asks the same text in a new thread with the other depth — an earlier answer is never evidence, so it does not carry over.
- A deep context holds up to 25 chunks, against 10 for a short context.
- The chunks just before and after the best chunk of each of the 5 best items join a deep context — a walkthrough needs the sections around a hit.
- The design page of the first of up to 3 named entities that has one joins a deep context. Without such an entity, Assay uses the design page of the repository of the best code chunk. Its sections are an orientation block that the model cannot cite (REQ-ASK-005).
- Up to 8 passages that the design page sections cite join the sources as normal `[S..]` sources — the model must cite evidence, not the page.
- The deep prompt drops the 120-word summary limit. It asks for a short summary, then headed steps in order. ASD-STE100 and a citation on each sentence stay — evidence first.
- A deep answer has a limit of 2500 output tokens. A short answer keeps 600.
- Each turn of a thread chooses its depth with the same rule.
- Deep answers count against the monthly budget of the answer function. They have no budget of their own — one cost control per function.
- The stored flags of a question record its depth, for the questions to improve list and eval.

## Out
- An MCP ask tool. MCP agents use `search_context`, `get_item`, `get_design_page` and the Factoree tools.
- A tool loop or multi-step retrieval.
- A design page or a knowledge page as citable evidence.
- A depth setting per user or per connection.

## How I know it works
- "How does the payment retry work?" against the Acme corpus returns a deep answer with headed steps. The fake endpoint receives up to 25 sources, the design page orientation of `acme/payments-api`, and passages that the design page cites.
- "Who owns the payments API?" returns a short answer, and the fake endpoint receives at most 10 sources.
- `depth: "short"` on a how question gives a short answer. `depth: "deep"` on an owner question gives a deep answer.
- "Explain in depth" under a short answer opens a new thread with a deep answer to the same text.
- A citation of the orientation block is removed. A citation of a passage that the design page cites stays.
- A deep answer's request to the fake endpoint sets max_tokens to 2500.
- A design page of a repository outside the visible set never reaches the context.
