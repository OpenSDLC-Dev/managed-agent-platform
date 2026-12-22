- With limited networking and `allow_mcp_servers=false`, the platform checks
  percent-encoded MCP hosts as written and preserves that spelling in
  refusal messages. Enabling the flag preserves Gate permissions for these
  URLs. Replace literal Unicode hostnames in older declarations with ASCII
  A-labels and update pinned deployments before upgrading.
