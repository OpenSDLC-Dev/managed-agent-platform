- A worker heartbeat that fails its lease precondition now returns HTTP 412
  with `x-should-retry: false`, matching the recorded response to a second
  claim on active work (#78).
