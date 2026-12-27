- When an Agent version cursor is used with another Agent, resume before
  the source snapshot time and keep that cutoff on subsequent pages.
  Local and legacy cursors still use version numbers. New snapshots
  use the write time after waiting for Agent or roster locks. Archiving
  an Agent after a concurrent update preserves the order of both writes.
  Malformed version list queries return 400 to keep the cutoff intact.
  Before migration 0092, drain Agent writes and pause Dream starts.
  The index build can delay deployment changes through a waiting
  Agent update. Drain version list traffic and switch API replicas
  together. Older replicas return 400 for new cursors. On rollback,
  discard partial results and restart at the first page. Recheck
  any cross-Agent selection.
