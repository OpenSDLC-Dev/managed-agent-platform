---
status: archived
issue: "#547"
---

# web_fetch document results

Successful `web_fetch` calls emit one `document` block in `agent.tool_result`.
Use the reader's page title when available and carry its capped text under
`source` with `type: text` and `media_type: text/plain`. The September 2
recording (`sessT.events.after-outcome`, event 47) settles the block choice.
The [Sessions Events reference](https://platform.claude.com/docs/en/api/beta/sessions/events)
and anthropic-sdk-go v1.70.1 define the block and its optional title.

Keep the reader's markdown and metadata in the document body. Extract the title
from the reader's leading metadata when present. Preserve the empty-output
placeholder, output cap, text errors, URL provenance, and fetch accounting.

Replay the document as-is over Anthropic Messages. Convert plain-text document
sources to their original body text inside tool results at the OpenAI Chat
Completions and Gemini adapters. Both adapters previously rejected those blocks.
Continue to reject other unsupported document sources at those boundaries.
Grading and Dream transcripts read the same page text that older events carry.

Acceptance requires a failing executor contract test against the previous text
shape, the recorded document fields and text in a persisted result on Postgres,
and adapter tests that verify the next upstream request can carry the result.
