- A temporary MCP credential lookup failure now retries twice before
  dispatch. A lasting outage reports a connection failure and resumes the
  waiting turn. Expiring the discovery deadline during a lookup no longer
  strands other threads (#408).
