---
status: archived
---

# Sessions directory attribution

[Platform #1103](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/1103) supplies the data for [Console #311](https://github.com/OpenSDLC-Dev/managed-agent-console/issues/311). The signed-in Claude Sessions list filters by a creator's stable ID. The public SDK at v1.70.1 has no such list predicate.

1. Serve a cookie-authenticated workspace directory to the same roles that can read Sessions. Reuse the public list's status projection, ordering and keyset pagination. Apply creator and exact-ID predicates before the page boundary. Scope creator choices to sessions in the selected workspace.
2. Attribute a browser or owned-key creation to the recorded principal. A scheduled deployment is attributed to the deployment. Missing audit data stays unknown. Changing a deployment's initiator cannot rewrite its creator history. Labels come from workspace resources or the recorded identity and never confer authority.
3. Exercise two workspaces, different creators, missing attribution, archived sessions, both cursor directions and the unchanged public response. Console reads reported list cost when available. The owner retained the pricing and budget decisions in [#1102](https://github.com/OpenSDLC-Dev/managed-agent-platform/issues/1102).
