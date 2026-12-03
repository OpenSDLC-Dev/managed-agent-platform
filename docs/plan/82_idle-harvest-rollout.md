---
status: archived
issue: "#587"
---

# Rolling upgrades of idle output collection

Reserve a distinct internal queue kind for pending idle snapshots. A legacy
executor polling `outputs_harvest` must leave the backlog for an upgraded
executor, including after a claimant crashes. Keep one live harvest per
session across producers so an evaluating outcome can take over exactly once.

During the walk, preserve the active-harvest fence that deployed tool executors
already check. Use the existing `outputs_harvest` / `starting` combination
for an upgraded executor's lease. Legacy harvest claimants only take queued
or expired active rows. A capable claimant recognizes and recovers its expired
lease. Promotion returns a normal queued grading harvest to all executors.
Keep archive markers visible to deployed reapers.

Check a single idle fold through publication, mixed-version deduplication,
expired claims and stale lease rejection, tool admission, grading takeover,
archive cleanup and worker-wire isolation on PostgreSQL.
