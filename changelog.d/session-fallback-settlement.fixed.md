- If a session budget blocks a fallback after one or more upstream errors
  without usage data, the gateway closes the pending entry and records an
  unknown cost against the last model it called. Gateway usage and daily
  error counts reflect the refusal sent to the caller (#994).
