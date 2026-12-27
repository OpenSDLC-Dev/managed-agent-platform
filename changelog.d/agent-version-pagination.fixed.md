- When an Agent version cursor is used with another Agent, resume before
  the source snapshot time and keep that cutoff on subsequent pages.
  Local and legacy cursors still use version numbers. New snapshots
  use the write time after waiting for Agent or roster locks.
