- If an MCP call may have reached its server but its reply is lost, the
  affected thread pauses for new user input. Reconnecting or reclaiming
  work does not send that call a second time (#396).
