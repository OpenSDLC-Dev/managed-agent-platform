- Agent create and update now accept JSON `null` for the matching web tool's
  optional settings and omit them in resolved configs. Invalid domain lists
  and nonpositive fetch limits report the affected field. Other non-null
  settings remain unsupported and return HTTP 400 (#481).
- Duplicate keys within a built-in toolset configuration object now return
  HTTP 400. Separate entries for the same tool still merge by field.
