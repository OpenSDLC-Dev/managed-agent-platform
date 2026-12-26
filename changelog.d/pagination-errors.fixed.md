- Invalid page tokens now return the recorded error messages on the
  environment, vault, vault credential, skill version and memory version
  lists. The environment and skill version lists also send
  `x-should-retry: false` on the recorded pagination errors (#78).
  The memories list sends `Cache-Control: no-store` for an empty
  `path_prefix`, a nonpositive integer `depth`, an unknown or malformed
  store ID, or a forward page token used at a different depth.
