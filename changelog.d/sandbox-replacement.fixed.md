- Cloud sessions report a lost workspace and pause the affected threads
  before running another sandbox batch. Send a new message to each paused
  thread to continue. The interrupted calls are never replayed. Grading
  pauses on workspace loss. Earlier downloads remain available until a
  successful sandbox tool allows a new snapshot (#28).
- Stop all old Cloud executors before starting the migration. Upgrade the
  control plane and executors together so older binaries cannot create
  untracked workspaces. Keep any checkpoint storage available.
