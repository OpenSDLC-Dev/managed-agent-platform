- Worker heartbeats now return `Invalid bearer token` and `Cache-Control: no-store`
  for unknown or expired Bearer credentials. Retry hints stay unchanged (#78).
