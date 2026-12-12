- Cloud memory writes and edits now confirm their contents in the same
  transaction as the tool result. A shell command with writable memory also
  waits for sync. An unconfirmed write returns a tool error and the executor
  continues with the remaining calls (#626). A closed in-place dream can no
  longer write through its old sandbox after releasing the store (#631).
