- When an Agent version cursor is used with another Agent, resume before
  the original snapshot time. Same-Agent pagination and older cursors
  continue by version number. New snapshots use the write time after
  waiting for Agent or roster locks.
