- Administrators can [switch Cloud sandbox backends](https://github.com/OpenSDLC-Dev/managed-agent-platform/blob/main/docs/ARCHITECTURE.md#switching-the-cloud-sandbox-backend)
  after stopping all executors. The target must be empty of Platform sandboxes.
  Switching revokes old Cloud Gate tokens and keeps checkpoints and downloads.
  Allow one additional PostgreSQL connection per executor for the switch lock. (#28)
