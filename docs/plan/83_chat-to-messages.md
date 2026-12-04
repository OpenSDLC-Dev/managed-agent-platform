---
status: archived
issue: "#905"
---

# Chat Completions over Anthropic Messages

For a chat deployment, use the credential's OpenAI endpoint when available
and otherwise try its Messages endpoint. Keep the catalogue's priority,
weight, retry and credential rules. Embeddings and rerank require OpenAI.

Translate text, images, tool calls and tool results at the gateway boundary.
Apply the serving profile's checks to the request as translated. If a field
cannot be represented, keep eligible native attempts or give the caller a
field-specific 400 before admission. Supply the alias output limit when the
client omits one, following the Responses route.

Return one Chat Completions choice, preserving the public alias, finish reason
and token usage. Stream deltas incrementally with stable tool indices and an
optional usage chunk before [DONE]. Keep Messages signatures private and
record usage under the inbound Chat Completions endpoint. Tool turns use
disabled thinking so ordinary OpenAI clients can replay them. Explicit
reasoning with tools requires a native attempt.

Verify with the pinned OpenAI client against a controlled Messages upstream,
including tool history, native fallback, unsupported fields, early and late
errors, cache accounting and streamed completion.
