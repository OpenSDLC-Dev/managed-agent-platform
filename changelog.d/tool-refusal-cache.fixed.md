- Prevent caching tool name, MCP server name length and non-ASCII MCP URL
  errors on Agent and session create and update. The same applies to
  Unicode names in a vault credential's allowed hosts. Retry hints stay
  unchanged (#1238).
