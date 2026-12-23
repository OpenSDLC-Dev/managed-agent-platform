- When a model returns an error without reporting usage and the session budget
  blocks a fallback, the gateway now records the first call's cost as unknown
  and closes its pending entry. Gateway usage and daily error counts also
  reflect the refusal sent to the caller (#994).
