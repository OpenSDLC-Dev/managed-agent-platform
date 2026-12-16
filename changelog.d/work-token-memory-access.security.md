- The API now enforces memory store access for self-hosted work tokens.
  Workers can still list and read memories on `read_only` stores. Creating,
  updating, or deleting memories requires `read_write` on that store.
