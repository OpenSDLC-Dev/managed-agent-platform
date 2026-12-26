- Preserve explicit `5m` and `1h` cache lifetimes on compatible Kimi targets
  for Responses requests. Unsupported lifetimes and aliases without a
  compatible target return 400. The gateway also returns 400 for explicit
  `prompt_cache_retention` policies such as `24h` and `in_memory` (#902).
  Omitted lifetimes use the upstream default. Both lifetimes use the
  deployment's configured cache write price.
