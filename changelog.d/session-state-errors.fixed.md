- Send `Cache-Control: no-store` for recorded session creation and
  state errors. Session reads, event sends and streams return 400 for a
  malformed session ID on management requests. A missing session and a
  Worker without access still get 404.
  A session budget refusal identifies the first rejected event and
  distinguishes an unconfirmed cost from an exhausted budget (#78).
