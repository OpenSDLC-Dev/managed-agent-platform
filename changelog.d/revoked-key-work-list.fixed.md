- Listing work with a revoked environment key now returns a single
  `x-should-retry: false` header on the 401 response. Work polling keeps
  its existing response (#78).
