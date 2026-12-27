- When an Agent version cursor is used with another Agent, resume before
  the source snapshot time and keep that cutoff on subsequent pages.
  Local and legacy cursors still use version numbers. New snapshots
  use the write time after waiting for Agent or roster locks. Archiving
  an Agent after a concurrent update preserves the order of both writes.
  Malformed version list queries return 400 to keep the cutoff intact.
