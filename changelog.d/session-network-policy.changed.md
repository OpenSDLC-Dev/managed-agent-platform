- Cloud sessions keep their creation-time network policy across environment
  edits. Existing sessions take the policy in effect at upgrade. To apply a
  changed policy, start a new session.
- A new session reports conflicting credential hosts once at creation,
  including when idle. Credential rotation and revocation remain live.
