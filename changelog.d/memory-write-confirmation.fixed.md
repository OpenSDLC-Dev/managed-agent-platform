- Cloud memory writes and edits now confirm their contents in the same
  transaction as the tool result. A shell command with writable memory also
  waits for sync, even on timeout or nonzero exit. An unconfirmed write
  returns a tool error. If a remote change still cannot reach the sandbox
  after a second sync, the remaining sandbox tools report that they did
  not run (#626). Closing an in-place dream prevents its old sandbox from
  writing after the store has been released (#631).
- After a lost reply to a cloud `bash`, `write` or `edit`, the executor
  pauses the affected thread and reports that the tool may have run.
  Check the outcome before sending another message. For a paused child,
  include its `session_thread_id` on the new `user.message` (#396).
