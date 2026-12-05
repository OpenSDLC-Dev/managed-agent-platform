---
status: archived
issue: "#1119"
---

# Recover an opening Messages stream error

The hundred-transcript dream failed in stage one when MiniMax sent an
`api_error` over HTTP 200. The SDK's HTTP retry loop had already returned.
The job log records the error and the missing stop reason. It does not
record the preceding frames of the failed request.

Replay the recorded error through the Messages adapter. Allow a bounded
retry before the answer starts, under the original context and stall guard.
Verify the successful answer, exhaustion, permanent failures, and a stream
that already started a content block. Exercise the hundred-transcript dream
against the configured endpoint.
