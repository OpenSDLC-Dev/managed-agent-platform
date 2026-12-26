- Listing or polling work with a revoked environment key returns a 401
  with `Cache-Control: no-store`. Only the list also sends
  `x-should-retry: false` (#78).
