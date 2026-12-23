- When a model returns an error without reporting usage and a fallback fails
  the session budget check, the gateway now records the first call's cost
  as unknown. It leaves no pending charge for that call (#994).
