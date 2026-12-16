- A self-hosted worker now completes a graceful stop that races with starting
  a tool, so the work item no longer stays in `stopping` after the conflict.
