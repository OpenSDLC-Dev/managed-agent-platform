---
status: archived
issue: "#400"
---

# Recover a committed lease renewal

An internal claim keeps the work ID on reclaim. Give each hand-out a database
generation that stays fixed through renewal, including for idle harvests held
in `starting`. Advance it when Claim sets the held state, using a trigger so
claims from older replicas also fence upgraded holders during rollout. Model
inference credentials keep their own expiry and generation rules.

Keep the lease timestamp check on renewal, assertion and settlement. Require
the claim generation as well. If a keeper's Extend times out, use its parent
context for one bounded read. Recover only a later, live expiry for the same
work ID, held state and generation. Use the remaining time on the database
clock to budget the next renewal, allowing for the read round trip after
acquiring a connection. A missing proof ends the turn.

Reproduce the failure before changing the keeper. Withhold the first renewal's
Postgres response until the client's deadline. Observe its committed expiry
from another connection before checking whether the holder can settle. Repeat
with a rival reclaim between commit and timeout, then check the old holder's
renewal and settlement and the new holder's ability to finish.

[Acceptance record](../HISTORY.md#plan-88--committed-lease-renewal)
